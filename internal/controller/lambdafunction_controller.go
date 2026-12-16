/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	awsv1alpha1 "github.com/konfig-io/konfig-konector/api/v1alpha1"
	lambdahelper "github.com/konfig-io/konfig-konector/internal/aws/lambda"
)

var requeueLambdaPolling = ctrl.Result{RequeueAfter: 5 * time.Second}

// LambdaFunctionAWSAPI is the subset of the Lambda SDK client used by this
// controller (via the lambdahelper package). *awslambda.Client satisfies it.
type LambdaFunctionAWSAPI interface {
	GetFunction(ctx context.Context, params *awslambda.GetFunctionInput, optFns ...func(*awslambda.Options)) (*awslambda.GetFunctionOutput, error)
	CreateFunction(ctx context.Context, params *awslambda.CreateFunctionInput, optFns ...func(*awslambda.Options)) (*awslambda.CreateFunctionOutput, error)
	UpdateFunctionConfiguration(ctx context.Context, params *awslambda.UpdateFunctionConfigurationInput, optFns ...func(*awslambda.Options)) (*awslambda.UpdateFunctionConfigurationOutput, error)
	UpdateFunctionCode(ctx context.Context, params *awslambda.UpdateFunctionCodeInput, optFns ...func(*awslambda.Options)) (*awslambda.UpdateFunctionCodeOutput, error)
	PutFunctionConcurrency(ctx context.Context, params *awslambda.PutFunctionConcurrencyInput, optFns ...func(*awslambda.Options)) (*awslambda.PutFunctionConcurrencyOutput, error)
	DeleteFunctionConcurrency(ctx context.Context, params *awslambda.DeleteFunctionConcurrencyInput, optFns ...func(*awslambda.Options)) (*awslambda.DeleteFunctionConcurrencyOutput, error)
	DeleteFunction(ctx context.Context, params *awslambda.DeleteFunctionInput, optFns ...func(*awslambda.Options)) (*awslambda.DeleteFunctionOutput, error)
}

// LambdaFunctionReconciler reconciles LambdaFunction objects.
type LambdaFunctionReconciler struct {
	client.Client
	Scheme       *runtime.Scheme
	LambdaClient LambdaFunctionAWSAPI
}

// +kubebuilder:rbac:groups=aws.konfig.io,resources=lambdafunctions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=aws.konfig.io,resources=lambdafunctions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=aws.konfig.io,resources=lambdafunctions/finalizers,verbs=update

func (r *LambdaFunctionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	fn := &awsv1alpha1.LambdaFunction{}
	if err := r.Get(ctx, req.NamespacedName, fn); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var scopeErr error
	if ctx, scopeErr = withProviderScope(ctx, fn); scopeErr != nil {
		return ctrl.Result{}, scopeErr
	}

	if !fn.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(fn, awsv1alpha1.FinalizerName) {
			if shouldAbandon(fn) {
				logger.Info("abandoning AWS resource per deletion policy annotation")
				controllerutil.RemoveFinalizer(fn, awsv1alpha1.FinalizerName)
				return ctrl.Result{}, r.Update(ctx, fn)
			}
			if err := lambdahelper.DeleteFunction(ctx, r.LambdaClient, fn.Spec.FunctionName); err != nil && !lambdahelper.IsNotFound(err) {
				logger.Error(err, "failed to delete Lambda function")
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(fn, awsv1alpha1.FinalizerName)
			return ctrl.Result{}, r.Update(ctx, fn)
		}
		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(fn, awsv1alpha1.FinalizerName) {
		controllerutil.AddFinalizer(fn, awsv1alpha1.FinalizerName)
		if err := r.Update(ctx, fn); err != nil {
			return ctrl.Result{}, err
		}
		// Return and let the update event drive the next reconcile: creating the
		// AWS resource in this pass races the stale-cache reconcile queued by the
		// finalizer update and produces duplicate creates (AlreadyExists).
		return ctrl.Result{Requeue: true}, nil
	}

	result, err := r.reconcileFunction(ctx, fn)
	if err != nil {
		var notReady *dependencyNotReady
		if errors.As(err, &notReady) {
			logger.Info("waiting for dependency", "reason", err.Error())
			return requeueDependency, nil
		}
		logger.Error(err, "reconcile error")
		_ = r.setCondition(ctx, fn, awsv1alpha1.ConditionReady, metav1.ConditionFalse, awsv1alpha1.ReasonError, err.Error())
		return ctrl.Result{}, err
	}
	return result, nil
}

func (r *LambdaFunctionReconciler) reconcileFunction(ctx context.Context, fn *awsv1alpha1.LambdaFunction) (ctrl.Result, error) {
	roleArn, err := r.resolveRole(ctx, fn)
	if err != nil {
		return ctrl.Result{}, err
	}

	createIn := r.buildInput(fn, roleArn)
	// shortcut: removing spec.vpcConfig does not detach the function from its
	// VPC (that needs an explicit empty VpcConfig); detaching would also strip
	// VPC settings made out of band on functions that never declared vpcConfig.
	if fn.Spec.VpcConfig != nil {
		if createIn.SubnetIDs, err = resolveSubnetIDs(ctx, r.Client, fn.Namespace, fn.Spec.VpcConfig.SubnetRefs); err != nil {
			return ctrl.Result{}, err
		}
		if createIn.SecurityGroupIDs, err = resolveSGIDs(ctx, r.Client, fn.Namespace, fn.Spec.VpcConfig.SecurityGroupRefs); err != nil {
			return ctrl.Result{}, err
		}
	}

	if fn.Status.FunctionARN != "" {
		existing, err := lambdahelper.GetFunction(ctx, r.LambdaClient, fn.Spec.FunctionName)
		if err != nil && !lambdahelper.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		if err == nil && existing != nil {
			fn.Status.State = string(existing.State)
			if existing.CodeSha256 != nil {
				fn.Status.CodeSha256 = *existing.CodeSha256
			}

			if existing.State == types.StatePending {
				_ = r.setCondition(ctx, fn, awsv1alpha1.ConditionReady, metav1.ConditionFalse, "Provisioning", "Lambda function is Pending")
				return requeueLambdaPolling, nil
			}

			if fn.Status.ObservedGeneration != fn.Generation {
				return r.applyUpdate(ctx, fn, existing, createIn)
			}

			fn.Status.ObservedGeneration = fn.Generation
			now := metav1.Now()
			fn.Status.LastSyncTime = &now
			return requeueResult(), r.setCondition(ctx, fn, awsv1alpha1.ConditionReady, metav1.ConditionTrue, awsv1alpha1.ReasonSynced, "Lambda function active")
		}
	}

	created, err := lambdahelper.CreateFunction(ctx, r.LambdaClient, createIn)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("create Lambda function: %w", err)
	}
	if created.FunctionArn != nil {
		fn.Status.FunctionARN = *created.FunctionArn
	}
	fn.Status.State = string(created.State)
	// CreateFunction applied the whole spec: without this the first Active
	// pass would re-send the same config and code as an update.
	fn.Status.ObservedGeneration = fn.Generation
	_ = r.setCondition(ctx, fn, awsv1alpha1.ConditionReady, metav1.ConditionFalse, "Provisioning", "Lambda function is Pending")
	return requeueLambdaPolling, nil
}

// conditionLambdaUpdate records how far a spec update has got, so each step
// runs once even though the reconcile requeues while Lambda applies it. Its
// ObservedGeneration ties it to one generation; it is removed once converged.
const (
	conditionLambdaUpdate     = "UpdateInProgress"
	lambdaUpdateConfigApplied = "ConfigurationApplied"
	lambdaUpdateCodeApplied   = "CodeApplied"
)

// applyUpdate pushes a changed spec to an existing function one step per pass:
// configuration, then code, then reserved concurrency. Lambda rejects a second
// update with ResourceConflictException (409) while LastUpdateStatus is
// InProgress, so each step waits (by requeueing) for the previous one to finish.
func (r *LambdaFunctionReconciler) applyUpdate(ctx context.Context, fn *awsv1alpha1.LambdaFunction, existing *types.FunctionConfiguration, createIn lambdahelper.CreateFunctionInput) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if existing.LastUpdateStatus == types.LastUpdateStatusInProgress {
		logger.Info("waiting for Lambda update to finish", "lastUpdateStatus", existing.LastUpdateStatus)
		return requeueLambdaPolling, nil
	}
	conflict := func(step string, err error) (ctrl.Result, error) {
		if lambdahelper.IsConflict(err) {
			logger.Info("Lambda update in progress, retrying", "step", step)
			return requeueLambdaPolling, nil
		}
		return ctrl.Result{}, fmt.Errorf("%s: %w", step, err)
	}

	stage := ""
	if c := meta.FindStatusCondition(fn.Status.Conditions, conditionLambdaUpdate); c != nil && c.ObservedGeneration == fn.Generation {
		stage = c.Reason
	}
	if stage != "" && existing.LastUpdateStatus == types.LastUpdateStatusFailed {
		// Our last step failed in Lambda (e.g. ENI creation denied): report it
		// and start over from the configuration step on the next pass.
		meta.RemoveStatusCondition(&fn.Status.Conditions, conditionLambdaUpdate)
		return ctrl.Result{}, fmt.Errorf("lambda update failed (%s): %s", existing.LastUpdateStatusReasonCode, aws.ToString(existing.LastUpdateStatusReason))
	}

	switch stage {
	case "":
		if err := lambdahelper.UpdateFunctionConfiguration(ctx, r.LambdaClient, createIn); err != nil {
			return conflict("update Lambda config", err)
		}
		return requeueLambdaPolling, r.setCondition(ctx, fn, conditionLambdaUpdate, metav1.ConditionTrue, lambdaUpdateConfigApplied, "configuration sent; waiting before code update")
	case lambdaUpdateConfigApplied:
		if err := lambdahelper.UpdateFunctionCode(ctx, r.LambdaClient, createIn); err != nil {
			return conflict("update Lambda code", err)
		}
		return requeueLambdaPolling, r.setCondition(ctx, fn, conditionLambdaUpdate, metav1.ConditionTrue, lambdaUpdateCodeApplied, "code sent; waiting before final steps")
	}

	if fn.Spec.ReservedConcurrency != nil {
		rc := *fn.Spec.ReservedConcurrency
		if rc == -1 {
			if err := lambdahelper.DeleteReservedConcurrency(ctx, r.LambdaClient, fn.Spec.FunctionName); err != nil {
				return conflict("delete reserved concurrency", err)
			}
		} else {
			if err := lambdahelper.SetReservedConcurrency(ctx, r.LambdaClient, fn.Spec.FunctionName, rc); err != nil {
				return conflict("set reserved concurrency", err)
			}
		}
	}

	meta.RemoveStatusCondition(&fn.Status.Conditions, conditionLambdaUpdate)
	fn.Status.ObservedGeneration = fn.Generation
	now := metav1.Now()
	fn.Status.LastSyncTime = &now
	return requeueResult(), r.setCondition(ctx, fn, awsv1alpha1.ConditionReady, metav1.ConditionTrue, awsv1alpha1.ReasonSynced, "Lambda function active")
}

func (r *LambdaFunctionReconciler) resolveRole(ctx context.Context, fn *awsv1alpha1.LambdaFunction) (string, error) {
	if fn.Spec.RoleArn != "" {
		return fn.Spec.RoleArn, nil
	}
	if fn.Spec.RoleRef != nil {
		return resolveIAMRoleARN(ctx, r.Client, fn.Namespace, *fn.Spec.RoleRef)
	}
	return "", fmt.Errorf("either roleArn or roleRef must be set")
}

func (r *LambdaFunctionReconciler) buildInput(fn *awsv1alpha1.LambdaFunction, roleArn string) lambdahelper.CreateFunctionInput {
	in := lambdahelper.CreateFunctionInput{
		FunctionName: fn.Spec.FunctionName,
		RoleArn:      roleArn,
		Description:  fn.Spec.Description,
		Timeout:      fn.Spec.Timeout,
		MemorySize:   fn.Spec.MemorySize,
		Environment:  fn.Spec.Environment,
		Tags:         fn.Spec.Tags,
	}
	if fn.Spec.Code.ImageURI != "" {
		in.ImageURI = fn.Spec.Code.ImageURI
	} else if fn.Spec.Code.S3 != nil {
		in.S3Bucket = fn.Spec.Code.S3.S3Bucket
		in.S3Key = fn.Spec.Code.S3.S3Key
		in.S3ObjectVersion = fn.Spec.Code.S3.S3ObjectVersion
	}
	if fn.Spec.Runtime != "" {
		in.Runtime = types.Runtime(fn.Spec.Runtime)
	}
	in.Handler = fn.Spec.Handler
	if fn.Spec.Architecture != "" {
		in.Architecture = types.Architecture(fn.Spec.Architecture)
	}
	in.EphemeralStorageMB = fn.Spec.EphemeralStorageSize
	in.Layers = fn.Spec.Layers
	if fn.Spec.DeadLetterConfig != nil {
		in.DeadLetterTargetARN = fn.Spec.DeadLetterConfig.TargetARN
	}
	if fn.Spec.TracingConfig != nil {
		in.TracingMode = fn.Spec.TracingConfig.Mode
	}
	if fn.Spec.LoggingConfig != nil {
		in.LogFormat = fn.Spec.LoggingConfig.LogFormat
		in.LogGroup = fn.Spec.LoggingConfig.LogGroup
		in.SystemLogLevel = fn.Spec.LoggingConfig.SystemLogLevel
		in.ApplicationLogLevel = fn.Spec.LoggingConfig.ApplicationLogLevel
	}
	for _, fsc := range fn.Spec.FileSystemConfigs {
		in.FileSystemConfigs = append(in.FileSystemConfigs, lambdahelper.LambdaFileSystemConfig{
			ARN:            fsc.ARN,
			LocalMountPath: fsc.LocalMountPath,
		})
	}
	if fn.Spec.SnapStart != nil {
		in.SnapStartApplyOn = fn.Spec.SnapStart.ApplyOn
	}
	if fn.Spec.ImageConfig != nil {
		in.ImageCommand = fn.Spec.ImageConfig.Command
		in.ImageEntryPoint = fn.Spec.ImageConfig.EntryPoint
		in.ImageWorkingDir = fn.Spec.ImageConfig.WorkingDirectory
	}
	return in
}

func (r *LambdaFunctionReconciler) setCondition(ctx context.Context, obj *awsv1alpha1.LambdaFunction, condType string, status metav1.ConditionStatus, reason, message string) error {
	meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: obj.Generation,
		Reason:             reason,
		Message:            message,
	})
	if err := persistStatus(ctx, r.Client, obj); err != nil {
		log.FromContext(ctx).Error(err, "failed to update status condition")
		return err
	}
	return nil
}

func (r *LambdaFunctionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return newKindController(mgr, &awsv1alpha1.LambdaFunction{}).
		Complete(r)
}

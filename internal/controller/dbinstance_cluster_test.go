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
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsrds "github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	awsv1alpha1 "github.com/konfig-io/konfig-konector/api/v1alpha1"
)

const testAuroraClusterID = "my-aurora"

// auroraClusterCR is a DBCluster CR in the given AWS status.
func auroraClusterCR(status string) *awsv1alpha1.DBCluster {
	return &awsv1alpha1.DBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "aurora", Namespace: "default"},
		Spec: awsv1alpha1.DBClusterSpec{
			DBClusterIdentifier: testAuroraClusterID,
			Engine:              "aurora-postgresql",
		},
		Status: awsv1alpha1.DBClusterStatus{Status: status},
	}
}

// auroraMemberCR is a DBInstance that joins the "aurora" DBCluster CR. It
// carries only instance-level fields: the cluster owns credentials and storage.
func auroraMemberCR(mutate ...func(*awsv1alpha1.DBInstance)) *awsv1alpha1.DBInstance {
	db := &awsv1alpha1.DBInstance{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "my-db",
			Namespace:  "default",
			Finalizers: []string{awsv1alpha1.FinalizerName},
		},
		Spec: awsv1alpha1.DBInstanceSpec{
			DBInstanceIdentifier: "my-db",
			DBInstanceClass:      "db.r6g.large",
			Engine:               "aurora-postgresql",
			DBClusterRef:         "aurora",
			SkipFinalSnapshot:    true,
		},
	}
	for _, m := range mutate {
		m(db)
	}
	return db
}

func TestDBInstanceClusterMember(t *testing.T) {
	req := ctrl.Request{NamespacedName: k8stypes.NamespacedName{Name: "my-db", Namespace: "default"}}

	t.Run("create joins the cluster and sends no cluster-owned fields", func(t *testing.T) {
		ctx := context.Background()
		scheme := dbInstanceScheme(t)
		f := &fakeDBInstanceAPI{
			describe: describeNotFound,
			create: func(_ context.Context, _ *awsrds.CreateDBInstanceInput) (*awsrds.CreateDBInstanceOutput, error) {
				return &awsrds.CreateDBInstanceOutput{DBInstance: &rdstypes.DBInstance{
					DBInstanceArn:    aws.String(testDBInstanceARN),
					DBInstanceStatus: aws.String("creating"),
				}}, nil
			},
		}
		// No password Secret exists: a cluster member must not look one up.
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&awsv1alpha1.DBInstance{}).
			WithObjects(auroraMemberCR(), auroraClusterCR("available")).Build()
		r := &DBInstanceReconciler{Client: c, Scheme: scheme, RDSClient: f}

		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if !f.createCalled {
			t.Fatal("expected CreateDBInstance to be called")
		}
		in := f.createInput
		if got := aws.ToString(in.DBClusterIdentifier); got != testAuroraClusterID {
			t.Errorf("DBClusterIdentifier = %q, want %q", got, testAuroraClusterID)
		}
		if in.MasterUsername != nil || in.MasterUserPassword != nil {
			t.Errorf("master credentials sent for a cluster member: user=%v password set=%v", in.MasterUsername, in.MasterUserPassword != nil)
		}
		if in.AllocatedStorage != nil {
			t.Errorf("AllocatedStorage = %d, want unset for a cluster member", aws.ToInt32(in.AllocatedStorage))
		}
		if in.MultiAZ != nil || in.StorageEncrypted != nil || in.DeletionProtection != nil {
			t.Errorf("cluster-owned flags sent: MultiAZ=%v StorageEncrypted=%v DeletionProtection=%v", in.MultiAZ, in.StorageEncrypted, in.DeletionProtection)
		}
		if aws.ToString(in.DBInstanceClass) != "db.r6g.large" || aws.ToString(in.Engine) != "aurora-postgresql" {
			t.Errorf("instance fields lost: class=%q engine=%q", aws.ToString(in.DBInstanceClass), aws.ToString(in.Engine))
		}
	})

	t.Run("create waits while the cluster is not available", func(t *testing.T) {
		ctx := context.Background()
		scheme := dbInstanceScheme(t)
		f := &fakeDBInstanceAPI{describe: describeNotFound}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&awsv1alpha1.DBInstance{}).
			WithObjects(auroraMemberCR(), auroraClusterCR("creating")).Build()
		r := &DBInstanceReconciler{Client: c, Scheme: scheme, RDSClient: f}

		res, err := r.Reconcile(ctx, req)
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if f.createCalled {
			t.Error("expected CreateDBInstance NOT to be called before the cluster is available")
		}
		if res.RequeueAfter == 0 {
			t.Error("expected a requeue while waiting for the cluster")
		}
	})

	t.Run("create waits while the cluster CR does not exist", func(t *testing.T) {
		ctx := context.Background()
		scheme := dbInstanceScheme(t)
		f := &fakeDBInstanceAPI{describe: describeNotFound}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&awsv1alpha1.DBInstance{}).
			WithObjects(auroraMemberCR()).Build()
		r := &DBInstanceReconciler{Client: c, Scheme: scheme, RDSClient: f}

		res, err := r.Reconcile(ctx, req)
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if f.createCalled {
			t.Error("expected CreateDBInstance NOT to be called without the cluster CR")
		}
		if res.RequeueAfter == 0 {
			t.Error("expected a requeue while waiting for the cluster CR")
		}
	})

	t.Run("modify sends no cluster-owned fields", func(t *testing.T) {
		ctx := context.Background()
		scheme := dbInstanceScheme(t)
		f := &fakeDBInstanceAPI{
			describe: func(_ context.Context, _ *awsrds.DescribeDBInstancesInput) (*awsrds.DescribeDBInstancesOutput, error) {
				return availableDescribeOutput(), nil
			},
			modify: func(_ context.Context, _ *awsrds.ModifyDBInstanceInput) (*awsrds.ModifyDBInstanceOutput, error) {
				return &awsrds.ModifyDBInstanceOutput{}, nil
			},
		}
		db := auroraMemberCR(func(db *awsv1alpha1.DBInstance) {
			db.Generation = 2
			db.Status.ObservedGeneration = 1
		})
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&awsv1alpha1.DBInstance{}).
			WithObjects(db, auroraClusterCR("available")).Build()
		r := &DBInstanceReconciler{Client: c, Scheme: scheme, RDSClient: f}

		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if !f.modifyCalled {
			t.Fatal("expected ModifyDBInstance to be called on a generation change")
		}
		in := f.modifyInput
		if in.AllocatedStorage != nil || in.MultiAZ != nil || in.DeletionProtection != nil {
			t.Errorf("cluster-owned fields sent on modify: AllocatedStorage=%v MultiAZ=%v DeletionProtection=%v", in.AllocatedStorage, in.MultiAZ, in.DeletionProtection)
		}
		if aws.ToString(in.DBInstanceClass) != "db.r6g.large" {
			t.Errorf("DBInstanceClass = %q, want db.r6g.large", aws.ToString(in.DBInstanceClass))
		}
	})

	t.Run("delete skips the final snapshot even when skipFinalSnapshot is false", func(t *testing.T) {
		ctx := context.Background()
		scheme := dbInstanceScheme(t)
		f := &fakeDBInstanceAPI{
			delete: func(_ context.Context, _ *awsrds.DeleteDBInstanceInput) (*awsrds.DeleteDBInstanceOutput, error) {
				return &awsrds.DeleteDBInstanceOutput{}, nil
			},
		}
		now := metav1.Now()
		db := auroraMemberCR(func(db *awsv1alpha1.DBInstance) {
			db.DeletionTimestamp = &now
			db.Spec.SkipFinalSnapshot = false
		})
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&awsv1alpha1.DBInstance{}).
			WithObjects(db).Build()
		r := &DBInstanceReconciler{Client: c, Scheme: scheme, RDSClient: f}

		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if !f.deleteCalled {
			t.Fatal("expected DeleteDBInstance to be called")
		}
		// RDS rejects a final snapshot for a cluster member: the cluster owns backups.
		if !aws.ToBool(f.deleteInput.SkipFinalSnapshot) {
			t.Error("expected SkipFinalSnapshot=true for a cluster member")
		}
		if f.deleteInput.FinalDBSnapshotIdentifier != nil {
			t.Errorf("expected no FinalDBSnapshotIdentifier, got %q", aws.ToString(f.deleteInput.FinalDBSnapshotIdentifier))
		}
	})
}

func TestDBInstanceStandaloneModifyStillSendsStorage(t *testing.T) {
	// Guards the standalone path: the cluster-member change must not drop
	// AllocatedStorage or MultiAZ for ordinary instances.
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: k8stypes.NamespacedName{Name: "my-db", Namespace: "default"}}
	scheme := dbInstanceScheme(t)
	f := &fakeDBInstanceAPI{
		describe: func(_ context.Context, _ *awsrds.DescribeDBInstancesInput) (*awsrds.DescribeDBInstancesOutput, error) {
			return availableDescribeOutput(), nil
		},
		modify: func(_ context.Context, _ *awsrds.ModifyDBInstanceInput) (*awsrds.ModifyDBInstanceOutput, error) {
			return &awsrds.ModifyDBInstanceOutput{}, nil
		},
	}
	db := dbInstanceCR(func(db *awsv1alpha1.DBInstance) {
		db.Generation = 2
		db.Status.ObservedGeneration = 1
	})
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&awsv1alpha1.DBInstance{}).
		WithObjects(db, dbPasswordSecret()).Build()
	r := &DBInstanceReconciler{Client: c, Scheme: scheme, RDSClient: f}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !f.modifyCalled {
		t.Fatal("expected ModifyDBInstance to be called")
	}
	if aws.ToInt32(f.modifyInput.AllocatedStorage) != 20 {
		t.Errorf("AllocatedStorage = %v, want 20", f.modifyInput.AllocatedStorage)
	}
	if f.modifyInput.MultiAZ == nil {
		t.Error("MultiAZ unset, want explicit value for a standalone instance")
	}
}

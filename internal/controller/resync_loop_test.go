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
	"fmt"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsecr "github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	awsv1alpha1 "github.com/konfig-io/konfig-konector/api/v1alpha1"
)

// steadyECR is an ECR in which every repository already exists and is in
// sync: a reconcile only describes it and stamps status.lastSyncTime.
type steadyECR struct{ describes atomic.Int64 }

func (f *steadyECR) DescribeRepositories(_ context.Context, in *awsecr.DescribeRepositoriesInput, _ ...func(*awsecr.Options)) (*awsecr.DescribeRepositoriesOutput, error) {
	f.describes.Add(1)
	time.Sleep(60 * time.Millisecond) // a realistic AWS round trip
	name := in.RepositoryNames[0]
	return &awsecr.DescribeRepositoriesOutput{Repositories: []ecrtypes.Repository{{
		RepositoryName: aws.String(name),
		RepositoryArn:  aws.String("arn:aws:ecr:us-east-1:123456789012:repository/" + name),
		RepositoryUri:  aws.String("123456789012.dkr.ecr.us-east-1.amazonaws.com/" + name),
	}}}, nil
}

func (f *steadyECR) CreateRepository(context.Context, *awsecr.CreateRepositoryInput, ...func(*awsecr.Options)) (*awsecr.CreateRepositoryOutput, error) {
	return nil, fmt.Errorf("unexpected CreateRepository")
}

func (f *steadyECR) DeleteRepository(context.Context, *awsecr.DeleteRepositoryInput, ...func(*awsecr.Options)) (*awsecr.DeleteRepositoryOutput, error) {
	return &awsecr.DeleteRepositoryOutput{}, nil
}

var _ = Describe("a kind with many in-sync objects under a real manager", func() {
	It("goes quiet between resyncs instead of reconciling on its own lastSyncTime writes", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:  scheme.Scheme,
			Metrics: metricsserver.Options{BindAddress: "0"},
		})
		Expect(err).NotTo(HaveOccurred())
		ecr := &steadyECR{}
		Expect((&ECRRepositoryReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), ECRClient: ecr}).SetupWithManager(mgr)).To(Succeed())
		go func() {
			defer GinkgoRecover()
			Expect(mgr.Start(ctx)).To(Succeed())
		}()

		// Enough objects that one pass over all of them takes longer than a
		// second (25 x 60ms). Two passes over the same object then never fall
		// in the same second, so each one writes a new lastSyncTime.
		const n = 25
		var objs []*awsv1alpha1.ECRRepository
		for i := 0; i < n; i++ {
			o := &awsv1alpha1.ECRRepository{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("steady-%02d", i), Namespace: "default"},
				Spec:       awsv1alpha1.ECRRepositorySpec{RepositoryName: fmt.Sprintf("steady-%02d", i)},
			}
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			objs = append(objs, o)
		}
		DeferCleanup(func() {
			for _, o := range objs {
				cur := &awsv1alpha1.ECRRepository{}
				if k8sClient.Get(context.Background(), client.ObjectKeyFromObject(o), cur) == nil {
					cur.Finalizers = nil
					_ = k8sClient.Update(context.Background(), cur)
					_ = k8sClient.Delete(context.Background(), cur)
				}
			}
		})

		Eventually(func() bool {
			for _, o := range objs {
				cur := &awsv1alpha1.ECRRepository{}
				if k8sClient.Get(ctx, client.ObjectKeyFromObject(o), cur) != nil || cur.Status.ARN == "" {
					return false
				}
			}
			return true
		}, 30*time.Second, 200*time.Millisecond).Should(BeTrue(), "all repositories reconciled once")

		// Everything is in sync and the resync interval is minutes away: the
		// controller must now be idle.
		time.Sleep(3 * time.Second)
		before := ecr.describes.Load()
		time.Sleep(8 * time.Second)
		calls := ecr.describes.Load() - before
		fmt.Fprintf(GinkgoWriter, "IDLE-WINDOW describes=%d total=%d\n", calls, ecr.describes.Load())
		Expect(calls).To(BeNumerically("<=", 2), "no AWS calls while every object is in sync and no resync is due")
	})
})

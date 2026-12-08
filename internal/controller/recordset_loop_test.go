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
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsroute53 "github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	awsv1alpha1 "github.com/konfig-io/konfig-konector/api/v1alpha1"
)

// loopRoute53 is an in-memory zone that stores and returns names the way
// Route53 does: "*" comes back as "\052". Names starting with "amnesia" are
// never listed, so the controller upserts them on every pass; every upsert
// returns a new change ID, as Route53 does.
type loopRoute53 struct {
	mu      sync.Mutex
	records map[string]types.ResourceRecordSet
	writes  map[string]int
	changes int
}

func (f *loopRoute53) ListResourceRecordSets(_ context.Context, in *awsroute53.ListResourceRecordSetsInput, _ ...func(*awsroute53.Options)) (*awsroute53.ListResourceRecordSetsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &awsroute53.ListResourceRecordSetsOutput{}
	name := aws.ToString(in.StartRecordName)
	if rrs, ok := f.records[name]; ok && !strings.HasPrefix(name, "amnesia") {
		rrs.Name = aws.String(strings.ReplaceAll(name, "*", `\052`))
		out.ResourceRecordSets = append(out.ResourceRecordSets, rrs)
	}
	return out, nil
}

func (f *loopRoute53) ChangeResourceRecordSets(_ context.Context, in *awsroute53.ChangeResourceRecordSetsInput, _ ...func(*awsroute53.Options)) (*awsroute53.ChangeResourceRecordSetsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rrs := *in.ChangeBatch.Changes[0].ResourceRecordSet
	f.records[aws.ToString(rrs.Name)] = rrs
	f.writes[aws.ToString(rrs.Name)]++
	f.changes++
	return &awsroute53.ChangeResourceRecordSetsOutput{ChangeInfo: &types.ChangeInfo{Id: aws.String(fmt.Sprintf("/change/C%d", f.changes))}}, nil
}

var _ = Describe("RecordSet controller under a real manager", func() {
	It("writes a wildcard record once and slows down a reconcile that keeps rewriting its own status", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:  scheme.Scheme,
			Metrics: metricsserver.Options{BindAddress: "0"},
		})
		Expect(err).NotTo(HaveOccurred())
		r53 := &loopRoute53{records: map[string]types.ResourceRecordSet{}, writes: map[string]int{}}
		Expect((&RecordSetReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Route53Client: r53}).SetupWithManager(mgr)).To(Succeed())
		go func() {
			defer GinkgoRecover()
			Expect(mgr.Start(ctx)).To(Succeed())
		}()

		newRS := func(k8sName, dnsName string) *awsv1alpha1.RecordSet {
			rs := testRecordSet(awsv1alpha1.HostedZoneRef{ID: "Z123"})
			rs.ObjectMeta = metav1ObjectMeta(k8sName)
			rs.Spec.Name, rs.Spec.Type, rs.Spec.Records = dnsName, "CNAME", []string{"nlb.example.net"}
			return rs
		}
		const wildcard, amnesia = "*.pb.example.com.", "amnesia.example.com."
		objs := []*awsv1alpha1.RecordSet{newRS("loop-wildcard", wildcard), newRS("loop-amnesia", amnesia)}
		for _, o := range objs {
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
		}
		DeferCleanup(func() {
			for _, o := range objs {
				cur := &awsv1alpha1.RecordSet{}
				if k8sClient.Get(context.Background(), client.ObjectKeyFromObject(o), cur) == nil {
					cur.Finalizers = nil
					_ = k8sClient.Update(context.Background(), cur)
					_ = k8sClient.Delete(context.Background(), cur)
				}
			}
		})

		writes := func(name string) int {
			r53.mu.Lock()
			defer r53.mu.Unlock()
			return r53.writes[name]
		}
		Eventually(func() int { return writes(wildcard) }, 10*time.Second, 100*time.Millisecond).Should(BeNumerically(">=", 1))

		// Let any loop run for a while, then count.
		time.Sleep(5 * time.Second)

		Expect(writes(wildcard)).To(Equal(1), "a wildcard record that is already right must not be rewritten")
		// Delays double from 5ms, so about 11 passes fit in the first 5-6 seconds;
		// an undamped status-echo loop makes hundreds.
		Expect(writes(amnesia)).To(BeNumerically("<", 20), "a reconcile that rewrites its own status must back off")
	})
})

func metav1ObjectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: "default"}
}

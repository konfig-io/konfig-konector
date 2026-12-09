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

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	awsv1alpha1 "github.com/konfig-io/konfig-konector/api/v1alpha1"
)

// These specs run the DBInstance CRD's CEL rules in a real API server.
var _ = Describe("DBInstance cluster membership validation", func() {
	ctx := context.Background()

	create := func(name string, db *awsv1alpha1.DBInstance) error {
		db.Name, db.Finalizers = name, nil
		db.Spec.DBInstanceIdentifier = name
		err := k8sClient.Create(ctx, db)
		if err == nil {
			DeferCleanup(func() { _ = k8sClient.Delete(context.Background(), db) })
		}
		return err
	}

	It("accepts a cluster member with only instance-level fields", func() {
		Expect(create("cel-member-ok", auroraMemberCR())).To(Succeed())
	})

	It("still accepts a standalone instance", func() {
		Expect(create("cel-standalone-ok", dbInstanceCR())).To(Succeed())
	})

	It("rejects a standalone instance without master credentials and storage", func() {
		db := dbInstanceCR(func(db *awsv1alpha1.DBInstance) {
			db.Spec.MasterUsername = ""
			db.Spec.MasterUserPasswordRef = nil
			db.Spec.AllocatedStorage = 0
		})
		err := create("cel-standalone-bare", db)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
		Expect(err.Error()).To(ContainSubstring("masterUsername, masterUserPasswordRef and allocatedStorage are required"))
	})

	DescribeTable("rejects cluster-owned fields on a cluster member",
		func(name string, mutate func(*awsv1alpha1.DBInstance)) {
			err := create(name, auroraMemberCR(mutate))
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
			Expect(err.Error()).To(ContainSubstring("managed by the DB cluster"))
		},
		Entry("masterUsername", "cel-m-user", func(db *awsv1alpha1.DBInstance) { db.Spec.MasterUsername = "admin" }),
		Entry("masterUserPasswordRef", "cel-m-pw", func(db *awsv1alpha1.DBInstance) {
			db.Spec.MasterUserPasswordRef = &awsv1alpha1.SecretRef{Name: "db-creds", Key: "password"}
		}),
		Entry("allocatedStorage", "cel-m-storage", func(db *awsv1alpha1.DBInstance) { db.Spec.AllocatedStorage = 20 }),
		Entry("multiAZ", "cel-m-multiaz", func(db *awsv1alpha1.DBInstance) { db.Spec.MultiAZ = true }),
		Entry("backupRetentionPeriod", "cel-m-backup", func(db *awsv1alpha1.DBInstance) { db.Spec.BackupRetentionPeriod = 7 }),
		Entry("vpcSecurityGroupRefs", "cel-m-sg", func(db *awsv1alpha1.DBInstance) {
			db.Spec.VPCSecurityGroupRefs = []awsv1alpha1.SecurityGroupRef{{ID: "sg-123"}}
		}),
		Entry("iops", "cel-m-iops", func(db *awsv1alpha1.DBInstance) { db.Spec.Iops = aws.Int32(3000) }),
	)

	It("does not let dbClusterRef be added, changed or removed after creation", func() {
		member := auroraMemberCR()
		Expect(create("cel-member-immutable", member)).To(Succeed())

		cur := &awsv1alpha1.DBInstance{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(member), cur)).To(Succeed())
		cur.Spec.DBClusterRef = "other-cluster"
		err := k8sClient.Update(ctx, cur)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "change: got %v", err)

		standalone := dbInstanceCR()
		Expect(create("cel-standalone-immutable", standalone)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(standalone), cur)).To(Succeed())
		cur.Spec.DBClusterRef = "aurora"
		cur.Spec.MasterUsername, cur.Spec.MasterUserPasswordRef, cur.Spec.AllocatedStorage = "", nil, 0
		err = k8sClient.Update(ctx, cur)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "add: got %v", err)
	})
})

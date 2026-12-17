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

package exporters

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/konfig-io/konfig-konector/internal/export"
)

// auroraMember is what DescribeDBInstances returns for an Aurora cluster
// member: the cluster-owned settings are reported on the instance too.
func auroraMember(clusterID string) rdstypes.DBInstance {
	return rdstypes.DBInstance{
		DBInstanceIdentifier:             aws.String("app-db-1"),
		DBInstanceClass:                  aws.String("db.r6g.large"),
		Engine:                           aws.String("aurora-postgresql"),
		EngineVersion:                    aws.String("16.4"),
		DBClusterIdentifier:              aws.String(clusterID),
		MasterUsername:                   aws.String("admin"),
		DBName:                           aws.String("app"),
		AllocatedStorage:                 aws.Int32(1),
		MaxAllocatedStorage:              aws.Int32(100),
		StorageType:                      aws.String("aurora"),
		StorageEncrypted:                 aws.Bool(true),
		KmsKeyId:                         aws.String("arn:aws:kms:us-east-1:1:key/abc"),
		Iops:                             aws.Int32(3000),
		StorageThroughput:                aws.Int32(125),
		MultiAZ:                          aws.Bool(true),
		BackupRetentionPeriod:            aws.Int32(7),
		PreferredBackupWindow:            aws.String("03:00-04:00"),
		VpcSecurityGroups:                []rdstypes.VpcSecurityGroupMembership{{VpcSecurityGroupId: aws.String("sg-1")}},
		Endpoint:                         &rdstypes.Endpoint{Port: aws.Int32(5432)},
		IAMDatabaseAuthenticationEnabled: aws.Bool(true),
		EnabledCloudwatchLogsExports:     []string{"postgresql"},
		CopyTagsToSnapshot:               aws.Bool(true),
		DeletionProtection:               aws.Bool(true),
		PubliclyAccessible:               aws.Bool(false),
		PreferredMaintenanceWindow:       aws.String("sun:05:00-sun:06:00"),
	}
}

func newTestOptions() *export.Options {
	return &export.Options{Namespace: "default", Index: export.NewRefIndex()}
}

func TestDBInstanceExportClusterMember(t *testing.T) {
	opts := newTestOptions()
	opts.Index.Add("App_Cluster", "app-cluster-cr")

	inst, ok := dbInstanceCR(auroraMember("App_Cluster"), opts)
	if !ok {
		t.Fatal("aurora member was skipped")
	}
	s := inst.Spec

	if s.DBClusterRef != "app-cluster-cr" {
		t.Errorf("dbClusterRef = %q, want the exported DBCluster CR name", s.DBClusterRef)
	}
	// Every field the CEL rule forbids on a member must be unset, or the
	// exported manifest is rejected at apply time.
	if s.MasterUsername != "" || s.MasterUserPasswordRef != nil || s.AllocatedStorage != 0 ||
		s.MaxAllocatedStorage != nil || s.DBName != "" || s.StorageType != "" || s.StorageEncrypted ||
		s.KMSKeyID != "" || s.Iops != nil || s.StorageThroughput != nil || s.MultiAZ ||
		s.BackupRetentionPeriod != 0 || s.PreferredBackupWindow != "" || len(s.VPCSecurityGroupRefs) != 0 ||
		s.Port != 0 || s.EngineVersion != "" || s.EnableIAMDatabaseAuthentication != nil ||
		len(s.EnabledCloudwatchLogsExports) != 0 || s.CopyTagsToSnapshot != nil || s.DeletionProtection {
		t.Errorf("cluster-owned fields left set on a member: %+v", s)
	}
	// Instance-level settings are kept.
	if s.DBInstanceClass != "db.r6g.large" || s.Engine != "aurora-postgresql" ||
		s.PreferredMaintenanceWindow != "sun:05:00-sun:06:00" {
		t.Errorf("instance-level fields lost: %+v", s)
	}
}

func TestDBInstanceExportClusterMemberUnindexedCluster(t *testing.T) {
	inst, ok := dbInstanceCR(auroraMember("App_Cluster"), newTestOptions())
	if !ok {
		t.Fatal("aurora member was skipped")
	}
	if want := export.CRName("App_Cluster"); inst.Spec.DBClusterRef != want {
		t.Errorf("dbClusterRef = %q, want %q", inst.Spec.DBClusterRef, want)
	}
}

func TestDBInstanceExportSkipsNonAuroraClusterMember(t *testing.T) {
	// Multi-AZ DB cluster, DocumentDB and Neptune instances also carry a
	// DBClusterIdentifier, but the DBCluster CRD models Aurora only.
	for _, engine := range []string{"postgres", "mysql", "docdb", "neptune"} {
		i := auroraMember("c")
		i.Engine = aws.String(engine)
		if _, ok := dbInstanceCR(i, newTestOptions()); ok {
			t.Errorf("engine %s: member of a non-Aurora cluster was exported", engine)
		}
	}
}

func TestDBInstanceExportStandaloneUnchanged(t *testing.T) {
	i := auroraMember("")
	i.DBClusterIdentifier = nil
	i.Engine = aws.String("postgres")
	i.AllocatedStorage = aws.Int32(20)

	inst, ok := dbInstanceCR(i, newTestOptions())
	if !ok {
		t.Fatal("standalone instance was skipped")
	}
	s := inst.Spec
	if s.DBClusterRef != "" || s.MasterUsername != "admin" || s.MasterUserPasswordRef == nil ||
		s.AllocatedStorage != 20 || !s.MultiAZ || s.Port != 5432 || !s.DeletionProtection {
		t.Errorf("standalone spec changed: %+v", s)
	}
}

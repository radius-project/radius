/*
Copyright 2023 The Radius Authors.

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

package docdb

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/docdb"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const region = "us-west-2"

func newCluster(t *testing.T) (*Cluster, *fakeAPI) {
	api := newFakeAPI(awsfake.NewCloudControl())
	return NewCluster(api), api
}

func Test_Options(t *testing.T) {
	cluster, instance := NewCluster(nil), NewInstance(nil)
	require.Equal(t, clusterType, cluster.TypeName())
	require.Equal(t, instanceType, instance.TypeName())
	require.Equal(t, "DBClusterIdentifier", cluster.Options().NameProperty)
	require.Equal(t, "DBInstanceIdentifier", instance.Options().NameProperty)
	for _, o := range []native.Options{cluster.Options(), instance.Options()} {
		require.Zero(t, o.CreateTimeout+o.UpdateTimeout+o.DeleteTimeout, "UCP waits native.DefaultTimeout, because a restore from a large snapshot can take hours")
		require.Positive(t, o.ReadyTimeout, "an update or delete of a busy cluster or instance waits for it to be available")
	}

	options := &docdb.Options{}
	inRegion("eu-west-2")(options)
	require.Equal(t, "eu-west-2", options.Region)

	id, err := cluster.Identifier(map[string]any{"DBClusterIdentifier": "App-DocDB"})
	require.NoError(t, err)
	require.Equal(t, "app-docdb", id)
}

func Test_Cluster_Restore(t *testing.T) {
	t.Run("from a snapshot", func(t *testing.T) {
		h, api := newCluster(t)
		api.snapshots = []string{"snap-1"}
		id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{
			"DBClusterIdentifier": "Restored",
			"SnapshotIdentifier":  "snap-1",
			"Port":                27018,
			"Tags":                tags("team", "a"),
		}})
		require.NoError(t, err)
		require.Equal(t, "restored", id)
		require.Contains(t, api.calls, "RestoreDBClusterFromSnapshot")
		require.Equal(t, "snap-1", api.store.Resource(clusterType, "restored")["SnapshotIdentifier"])
	})

	t.Run("to a point in time", func(t *testing.T) {
		h, api := newCluster(t)
		addClusters(api.store, "source")
		_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{
			"DBClusterIdentifier":       "copy",
			"SourceDBClusterIdentifier": "source",
			"UseLatestRestorableTime":   true,
		}})
		require.NoError(t, err)
		require.Contains(t, api.calls, "RestoreDBClusterToPointInTime")
	})

	t.Run("a restore that sets what the restore can't take", func(t *testing.T) {
		h, api := newCluster(t)
		_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{
			"DBClusterIdentifier":   "restored",
			"SnapshotIdentifier":    "snap-1",
			"MasterUserPassword":    "secret-value",
			"BackupRetentionPeriod": 7,
		}})
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.Contains(t, failure.Message, "BackupRetentionPeriod, MasterUserPassword")
		require.NotContains(t, failure.Message, "secret-value")
		require.Empty(t, api.calls)

		_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{
			"DBClusterIdentifier":       "copy",
			"SourceDBClusterIdentifier": "source",
			"EngineVersion":             "5.0",
		}})
		require.ErrorAs(t, err, &failure)
		require.Contains(t, failure.Message, "EngineVersion")
	})

	t.Run("AWS rejects the create", func(t *testing.T) {
		h, api := newCluster(t)
		api.errs["CreateDBCluster"] = fault("InvalidParameterValue")
		_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{"DBClusterIdentifier": "app"}})
		require.ErrorContains(t, err, "InvalidParameterValue")
	})

	t.Run("a property of the wrong type", func(t *testing.T) {
		h, _ := newCluster(t)
		for _, properties := range []map[string]any{
			{"DBClusterIdentifier": "app", "Port": "not a number"},
			{"DBClusterIdentifier": "app", "SnapshotIdentifier": "s", "Port": "not a number"},
			{"DBClusterIdentifier": "app", "SourceDBClusterIdentifier": "s", "Port": "not a number"},
		} {
			_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
			require.ErrorContains(t, err, "failed to read the properties")
		}
	})
}

// deployed creates the cluster and waits until it is available after its create and first backup, as UCP's create and
// a later request would see it.
func deployed(t *testing.T, h *Cluster, properties map[string]any) {
	identifier, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
	require.NoError(t, err)
	waitAvailable(t, func() (string, error) {
		cluster, err := h.describe(t.Context(), region, identifier)
		return aws.ToString(cluster.Status), err
	})
}

// deployedInstance is deployed for an instance.
func deployedInstance(t *testing.T, h *Instance, properties map[string]any) {
	identifier, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
	require.NoError(t, err)
	waitAvailable(t, func() (string, error) {
		instance, err := h.describe(t.Context(), region, identifier)
		return aws.ToString(instance.DBInstanceStatus), err
	})
}

// waitAvailable reads the status until it is available twice in a row, as after a new cluster's first backup, and
// fails the test after a few reads.
func waitAvailable(t *testing.T, status func() (string, error)) {
	t.Helper()
	available := 0
	for range 6 {
		s, err := status()
		require.NoError(t, err)
		if s != "available" {
			available = 0
			continue
		}
		if available++; available == 2 {
			return
		}
	}
	require.Fail(t, "the resource never became available")
}

func Test_Cluster_Update(t *testing.T) {
	t.Run("logs and removed values", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app", "DeletionProtection": true, "EnableCloudwatchLogsExports": []any{"audit"}})
		current, err := h.Read(t.Context(), native.RegionScope(region), "app")
		require.NoError(t, err)

		desired := map[string]any{"DBClusterIdentifier": "app", "EnableCloudwatchLogsExports": []any{"profiler"}, "EngineVersion": "5.0"}
		err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "app", Current: current, Desired: desired, Patch: jsondiff.Patch{
			{Type: jsondiff.OperationRemove, Path: "/DeletionProtection"},
			{Type: jsondiff.OperationReplace, Path: "/EnableCloudwatchLogsExports/0", Value: "profiler"},
			{Type: jsondiff.OperationRemove, Path: "/PreferredBackupWindow"},
			{Type: jsondiff.OperationReplace, Path: "/EngineVersion", Value: "5.0"},
		}})
		require.NoError(t, err)
		stored := api.store.Resource(clusterType, "app")
		require.Equal(t, false, stored["DeletionProtection"], "a removed value AWS can't clear goes back to its default")
		require.Equal(t, []any{"profiler"}, stored["EnableCloudwatchLogsExports"])
		require.Equal(t, "5.0", stored["EngineVersion"])
	})

	t.Run("a cluster AWS no longer has", func(t *testing.T) {
		h, _ := newCluster(t)
		err := h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "gone", Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/Port", Value: 1}}})
		require.ErrorIs(t, err, native.ErrNotFound)
	})

	t.Run("a value of the wrong type", func(t *testing.T) {
		h, _ := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		err := h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "app", Desired: map[string]any{"Port": "x"}, Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/Port", Value: "x"}}})
		require.ErrorContains(t, err, "failed to read the properties")
	})
}

func Test_LogChanges(t *testing.T) {
	changes := logChanges([]string{"audit", "profiler"}, []any{"profiler", "slow"})
	require.Equal(t, []string{"slow"}, changes.EnableLogTypes)
	require.Equal(t, []string{"audit"}, changes.DisableLogTypes)
	none := logChanges([]string{"audit"}, nil)
	require.Empty(t, none.EnableLogTypes)
	require.Equal(t, []string{"audit"}, none.DisableLogTypes)
}

func Test_Cluster_Delete(t *testing.T) {
	t.Run("Delete takes a final snapshot", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), "app"))
		require.Len(t, api.snapshots, 1)
		require.Contains(t, api.snapshots[0], "app-final-")
	})

	t.Run("a 63-character identifier gets a snapshot name DocumentDB accepts", func(t *testing.T) {
		h, api := newCluster(t)
		identifier := "a" + strings.Repeat("b", 62)
		deployed(t, h, map[string]any{"DBClusterIdentifier": identifier})
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), identifier))
		require.Len(t, api.snapshots, 1)
		require.Len(t, api.snapshots[0], 63)
	})

	t.Run("a snapshot name that exists fails the delete and keeps the cluster", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		api.snapshots = []string{"taken"}
		err := h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", "taken")
		require.ErrorContains(t, err, "DBClusterSnapshotAlreadyExistsFault")
		require.NotNil(t, api.store.Resource(clusterType, "app"))
	})

	t.Run("a cluster in another state", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		api.errs["DeleteDBCluster"] = fault("InvalidDBClusterStateFault")
		err := h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", "snap")
		require.ErrorContains(t, err, "InvalidDBClusterStateFault", "a cluster that isn't deleting keeps AWS's error")
	})

	t.Run("a cluster another product owns", func(t *testing.T) {
		h, api := newCluster(t)
		api.store.Put(clusterType, "app", map[string]any{"DBClusterIdentifier": "app", "Engine": "neptune"})
		var other *native.OtherProductError
		require.ErrorAs(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", "snap"), &other)
		require.Empty(t, api.snapshots)
	})

	t.Run("a cluster that disappears while deleting", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		api.errs["DeleteDBCluster"] = fault("InvalidDBClusterStateFault")
		api.goneAfterDelete = true
		api.calls = nil
		err := h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", "snap")
		require.Contains(t, api.calls, "DeleteDBCluster")
		require.ErrorIs(t, err, native.ErrNotFound, "the cluster is gone, so the delete is done")
	})
}

func Test_Cluster_ReadErrors(t *testing.T) {
	h, api := newCluster(t)
	deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})

	api.errs["ListTagsForResource"] = errors.New("throttled")
	_, err := h.Read(t.Context(), native.RegionScope(region), "app")
	require.ErrorContains(t, err, "throttled")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "throttled")

	api.errs["DescribeDBClusters"] = errors.New("unavailable")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "unavailable")
	_, err = h.Progress(t.Context(), native.RegionScope(region), "app", native.OperationCreate)
	require.ErrorContains(t, err, "unavailable")
}

// emptyAPI returns no clusters or instances for a lookup by identifier, which AWS does when a filter matches nothing.
type emptyAPI struct {
	*fakeAPI
}

func (e emptyAPI) DescribeDBClusters(ctx context.Context, in *docdb.DescribeDBClustersInput, _ ...func(*docdb.Options)) (*docdb.DescribeDBClustersOutput, error) {
	return &docdb.DescribeDBClustersOutput{}, nil
}

func (e emptyAPI) DescribeDBInstances(ctx context.Context, in *docdb.DescribeDBInstancesInput, _ ...func(*docdb.Options)) (*docdb.DescribeDBInstancesOutput, error) {
	return &docdb.DescribeDBInstancesOutput{}, nil
}

func Test_EmptyDescribe(t *testing.T) {
	api := emptyAPI{newFakeAPI(awsfake.NewCloudControl())}
	_, err := NewCluster(api).Read(t.Context(), native.RegionScope(region), "app")
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = NewInstance(api).Read(t.Context(), native.RegionScope(region), "app-1")
	require.ErrorIs(t, err, native.ErrNotFound)
}

func Test_ListPages(t *testing.T) {
	h, api := newCluster(t)
	deployed(t, h, map[string]any{"DBClusterIdentifier": "one"})
	api.store.Put(clusterType, "aurora", map[string]any{"DBClusterIdentifier": "aurora", "Engine": "aurora-postgresql"})
	paged := &pagedAPI{fakeAPI: api}
	list, err := NewCluster(paged).List(t.Context(), native.RegionScope(region))
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, "one", list[0].Identifier)
	require.Equal(t, 2, paged.pages, "List reads every page")
}

// pagedAPI returns the clusters a lookup by filter finds on a second page.
type pagedAPI struct {
	*fakeAPI
	pages int
}

func (p *pagedAPI) DescribeDBClusters(ctx context.Context, in *docdb.DescribeDBClustersInput, opts ...func(*docdb.Options)) (*docdb.DescribeDBClustersOutput, error) {
	p.pages++
	if in.Marker == nil {
		return &docdb.DescribeDBClustersOutput{Marker: aws.String("next")}, nil
	}
	return p.fakeAPI.DescribeDBClusters(ctx, &docdb.DescribeDBClustersInput{}, opts...)
}

func Test_Instance_Errors(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	addClusters(api.store, "app")
	h := NewInstance(api)

	api.errs["CreateDBInstance"] = fault("DBClusterNotFoundFault")
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{"DBInstanceIdentifier": "one"}})
	require.ErrorContains(t, err, "DBClusterNotFoundFault")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{"DBInstanceIdentifier": "one", "PromotionTier": "x"}})
	require.ErrorContains(t, err, "failed to read the properties")
	delete(api.errs, "CreateDBInstance")

	deployedInstance(t, h, map[string]any{"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app"})
	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "one", Desired: map[string]any{"PromotionTier": "x"}, Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/PromotionTier"}}})
	require.NoError(t, err, "PromotionTier isn't a property of the type, so it is ignored")
	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "gone", Patch: jsondiff.Patch{}})
	require.ErrorIs(t, err, native.ErrNotFound)

	api.errs["DeleteDBInstance"] = fault("InvalidDBInstanceState")
	require.ErrorContains(t, h.Delete(t.Context(), native.RegionScope(region), "one"), "InvalidDBInstanceState")
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(region), "gone"), native.ErrNotFound)

	api.errs["ListTagsForResource"] = errors.New("throttled")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "throttled")
	api.errs["DescribeDBInstances"] = errors.New("unavailable")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "unavailable")
	_, err = h.Progress(t.Context(), native.RegionScope(region), "one", native.OperationCreate)
	require.ErrorContains(t, err, "unavailable")
}

// Test_Cluster_UpdatesEveryUpdatableProperty checks that Update applies every property the schema lets a deploy
// change, so UCP never records a change AWS didn't get. Any other property must be create-only, which UCP rejects.
func Test_Cluster_UpdatesEveryUpdatableProperty(t *testing.T) {
	require.ElementsMatch(t, nativetest.Updatable(t, schema(t, "aws-docdb-dbcluster.json")), append(slices.Clone(modifiable), "Tags"))
}

// Test_Instance_UpdatesEveryUpdatableProperty is Test_Cluster_UpdatesEveryUpdatableProperty for instances.
func Test_Instance_UpdatesEveryUpdatableProperty(t *testing.T) {
	require.ElementsMatch(t, nativetest.Updatable(t, schema(t, "aws-docdb-dbinstance.json")), append(slices.Clone(modifiableInstance), "Tags"))
}

// Test_Instance_RemovedDefaults checks that a removed property with an AWS default goes back to it, and one without
// is left as AWS has it.
func Test_Instance_RemovedDefaults(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	addClusters(api.store, "app")
	h := NewInstance(api)
	deployedInstance(t, h, map[string]any{
		"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app", "AutoMinorVersionUpgrade": false,
		"EnablePerformanceInsights": true, "PreferredMaintenanceWindow": "sun:05:00-sun:05:30",
	})
	api.calls = nil

	err := h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "one", Desired: map[string]any{}, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationRemove, Path: "/AutoMinorVersionUpgrade"},
		{Type: jsondiff.OperationRemove, Path: "/EnablePerformanceInsights"},
		{Type: jsondiff.OperationRemove, Path: "/PreferredMaintenanceWindow"},
	}})
	require.NoError(t, err)
	require.Equal(t, []string{"DescribeDBInstances", "ModifyDBInstance"}, api.calls)
	got := api.store.Resource(instanceType, "one")
	require.Equal(t, true, got["AutoMinorVersionUpgrade"])
	require.Equal(t, false, got["EnablePerformanceInsights"])
	require.Equal(t, "sun:05:00-sun:05:30", got["PreferredMaintenanceWindow"], "the window has no default, so AWS keeps it")
}

// Test_Instance_CertificateRotationRestart checks that a change of only the CA certificate sends the template's
// CertificateRotationRestart, which is write-only and so not in the patch when it didn't change. Without it, DocumentDB
// restarts the instance whatever the template says.
func Test_Instance_CertificateRotationRestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		api := newFakeAPI(awsfake.NewCloudControl())
		addClusters(api.store, "app")
		h := NewInstance(api)
		properties := map[string]any{"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app", "CACertificateIdentifier": "rds-ca-2019", "CertificateRotationRestart": restart}
		deployedInstance(t, h, properties)

		desired := map[string]any{"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app", "CACertificateIdentifier": "rds-ca-rsa2048-g1", "CertificateRotationRestart": restart}
		require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "one", Desired: desired, Patch: jsondiff.Patch{
			{Type: jsondiff.OperationReplace, Path: "/CACertificateIdentifier", Value: "rds-ca-rsa2048-g1"},
		}}))
		require.NotNil(t, api.lastModifyInstance.CertificateRotationRestart, "restart %v", restart)
		require.Equal(t, restart, *api.lastModifyInstance.CertificateRotationRestart)
	}

	api := newFakeAPI(awsfake.NewCloudControl())
	addClusters(api.store, "app")
	h := NewInstance(api)
	deployedInstance(t, h, map[string]any{"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app"})
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "one", Desired: map[string]any{"CACertificateIdentifier": "rds-ca-rsa2048-g1"}, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationAdd, Path: "/CACertificateIdentifier", Value: "rds-ca-rsa2048-g1"},
	}}))
	require.Nil(t, api.lastModifyInstance.CertificateRotationRestart, "a template without the flag leaves DocumentDB's default")
}

func Test_SnapshotName(t *testing.T) {
	at := time.Date(2026, 11, 5, 5, 27, 51, 0, time.UTC)
	h := NewCluster(nil)
	h.now = func() time.Time { return at }
	name := func(identifier string) string {
		token, err := h.DeleteToken(t.Context(), native.RegionScope("us-west-2"), identifier)
		require.NoError(t, err)
		return token
	}

	require.Equal(t, "app-docdb-final-20261105-052751", name("app-docdb"), "a name that fits is unchanged")
	fits := strings.Repeat("a", 41)
	require.Equal(t, fits+"-final-20261105-052751", name(fits), "41 characters fit")

	long := "a" + strings.Repeat("b", 62)
	got := name(long)
	require.Len(t, got, 63)
	require.True(t, strings.HasPrefix(got, "a"+strings.Repeat("b", 31)+"-"))
	require.True(t, strings.HasSuffix(got, "-final-20261105-052751"), "the time stays")
	require.True(t, validSnapshotName(got))

	other := "a" + strings.Repeat("b", 61) + "c"
	require.NotEqual(t, got, name(other), "identifiers that start the same get different names")

	hyphen := strings.Repeat("a", 31) + "-" + strings.Repeat("b", 31)
	require.True(t, validSnapshotName(name(hyphen)), "a hyphen at the cut isn't doubled: %s", name(hyphen))

	h.now = func() time.Time { return at.Add(time.Second) }
	require.NotEqual(t, got, name(long), "each delete gets its own name")

	saved := long + "-final-20261105-052751"
	require.Equal(t, got, snapshotName(saved), "a long name an older version saved is shortened the same way")
	require.Equal(t, got, snapshotName(got))
}

func Test_Fake_SnapshotNameRules(t *testing.T) {
	for _, tt := range []struct {
		name  string
		valid bool
	}{
		{"a", true},
		{"app-final-1", true},
		{strings.Repeat("a", 63), true},
		{strings.Repeat("a", 64), false},
		{"1app", false},
		{"app--final", false},
		{"app-", false},
		{"app_final", false},
	} {
		require.Equal(t, tt.valid, validSnapshotName(tt.name), tt.name)
	}
}

// Test_Fake_RecreatedDropsQueuedChanges checks that a cluster or instance created with the identifier of a deleted
// one doesn't take the changes the deleted one left for its maintenance window.
func Test_Fake_RecreatedDropsQueuedChanges(t *testing.T) {
	t.Run("instance", func(t *testing.T) {
		ctx := t.Context()
		f := newFakeAPI(awsfake.NewCloudControl())
		require.NoError(t, onReadyInstance(nil, modifyInstance(&docdb.ModifyDBInstanceInput{DBInstanceClass: aws.String("db.r6g.large")}))(ctx, f))
		_, err := describeInstance(ctx, f, "app-1")
		require.NoError(t, err)
		_, err = f.DeleteDBInstance(ctx, &docdb.DeleteDBInstanceInput{DBInstanceIdentifier: aws.String("app-1")})
		require.NoError(t, err)
		_, err = describeInstance(ctx, f, "app-1")
		require.NoError(t, err)
		_, err = describeInstance(ctx, f, "app-1")
		require.ErrorContains(t, err, "DBInstanceNotFound")

		require.NoError(t, createInstance(ctx, f, nil))
		_, err = describeInstance(ctx, f, "app-1")
		require.NoError(t, err)
		require.NoError(t, modifyInstance(&docdb.ModifyDBInstanceInput{PromotionTier: aws.Int32(2), ApplyImmediately: aws.Bool(true)})(ctx, f))
		i, err := describeInstance(ctx, f, "app-1")
		require.NoError(t, err)
		require.Equal(t, "db.t3.medium", aws.ToString(i.DBInstanceClass))
	})

	t.Run("cluster", func(t *testing.T) {
		ctx := t.Context()
		f := newFakeAPI(awsfake.NewCloudControl())
		require.NoError(t, onReadyCluster(nil, modifyCluster(&docdb.ModifyDBClusterInput{EngineVersion: aws.String("8.0.1")}))(ctx, f))
		_, err := describeCluster(ctx, f, "app")
		require.NoError(t, err)
		require.NoError(t, deleteCluster(&docdb.DeleteDBClusterInput{SkipFinalSnapshot: aws.Bool(true)})(ctx, f))
		_, err = describeCluster(ctx, f, "app")
		require.NoError(t, err)
		_, err = describeCluster(ctx, f, "app")
		require.ErrorContains(t, err, "DBClusterNotFoundFault")

		require.NoError(t, readyCluster(ctx, f, nil))
		require.NoError(t, modifyCluster(&docdb.ModifyDBClusterInput{BackupRetentionPeriod: aws.Int32(7), ApplyImmediately: aws.Bool(true)})(ctx, f))
		c, err := describeCluster(ctx, f, "app")
		require.NoError(t, err)
		require.Equal(t, "8.0.0", aws.ToString(c.EngineVersion))
	})
}

// Test_Fake_RejectedModifyQueuesNothing checks that a modify the Failer rejects before it takes effect leaves no
// change for the maintenance window.
func Test_Fake_RejectedModifyQueuesNothing(t *testing.T) {
	ctx := t.Context()
	f := newFakeAPI(awsfake.NewCloudControl())
	require.NoError(t, onReadyInstance(nil, func(context.Context, *fakeAPI) error { return nil })(ctx, f))

	f.failer.FailOn(0, errors.New("throttled"), false)
	require.ErrorContains(t, modifyCluster(&docdb.ModifyDBClusterInput{EngineVersion: aws.String("8.0.1")})(ctx, f), "throttled")
	f.failer.FailOn(0, errors.New("throttled"), false)
	require.ErrorContains(t, modifyInstance(&docdb.ModifyDBInstanceInput{DBInstanceClass: aws.String("db.r6g.large")})(ctx, f), "throttled")
	require.Empty(t, f.pending)
}

// busyStatuses are statuses of a cluster or instance that become available again on their own, from the DocumentDB
// Developer Guide, and one DocumentDB may add later.
var busyStatuses = []string{
	"backing-up", "configuring-log-exports", "creating", "failing-over", "maintenance", "migrating", "modifying",
	"rebooting", "renaming", "resetting-master-credentials", "starting", "upgrading", "a-status-added-later",
}

// settledStatuses are statuses of a cluster or instance that don't become available without someone acting, so a
// change keeps AWS's error rather than waiting.
var settledStatuses = []string{
	"failed", "inaccessible-encryption-credentials", "incompatible-network", "incompatible-parameters",
	"incompatible-restore", "migration-failed", "restore-error", "stopped", "stopping", "storage-full",
}

func requireNotReady(t *testing.T, err error, reason string) {
	t.Helper()
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, reason)
}

func requireNotNotReady(t *testing.T, err error) {
	t.Helper()
	var notReady *native.NotReady
	require.False(t, errors.As(err, &notReady), "%v", err)
}

// retriedFault returns DocumentDB's error code after the SDK sent the call three times (see awsapi.Retried).
func retriedFault(code string) error {
	return &retry.MaxAttemptsError{Attempt: 3, Err: fault(code)}
}

// created creates the cluster and waits for the create as UCP does, until a read shows it available. DocumentDB
// backs a new cluster up right after that.
func created(t *testing.T, h *Cluster) {
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{"DBClusterIdentifier": "app"}})
	require.NoError(t, err)
	for range 5 {
		progress, err := h.Progress(t.Context(), native.RegionScope(region), "app", native.OperationCreate)
		require.NoError(t, err)
		if progress.Done {
			return
		}
	}
	require.Fail(t, "the create never finished")
}

func updateRetention(t *testing.T, h *Cluster) error {
	return h.Update(t.Context(), native.UpdateRequest{
		Scope:      native.RegionScope(region),
		Identifier: "app",
		Current:    map[string]any{"DBClusterIdentifier": "app", "BackupRetentionPeriod": 1},
		Desired:    map[string]any{"DBClusterIdentifier": "app", "BackupRetentionPeriod": 7},
		Patch:      jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/BackupRetentionPeriod", Value: 7}},
	})
}

// Test_Cluster_Busy checks that DocumentDB's rule that it modifies or deletes a cluster only while it is available
// makes an update or delete of a busy cluster wait (native.NotReady) without changing AWS, and that a cluster that
// won't become available on its own, or a call AWS may have taken, keeps AWS's error.
func Test_Cluster_Busy(t *testing.T) {
	const token = "app-final-20261211-120000"

	for _, status := range busyStatuses {
		t.Run("a cluster that is "+status+" waits and AWS gets no call", func(t *testing.T) {
			h, api := newCluster(t)
			deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
			api.holdStatus(clusterType, "app", status)
			api.calls = nil

			requireNotReady(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", token), `the DocumentDB cluster "app" is `+status)
			requireNotReady(t, updateRetention(t, h), `the DocumentDB cluster "app" is `+status)
			require.NotContains(t, api.calls, "DeleteDBCluster")
			require.NotContains(t, api.calls, "ModifyDBCluster")
			require.Empty(t, api.snapshots)
		})
	}

	for _, status := range settledStatuses {
		t.Run("a cluster that is "+status+" keeps AWS's error", func(t *testing.T) {
			h, api := newCluster(t)
			deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
			api.holdStatus(clusterType, "app", status)

			err := h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", token)
			requireNotNotReady(t, err)
			require.ErrorContains(t, err, "InvalidDBClusterStateFault")
			err = updateRetention(t, h)
			requireNotNotReady(t, err)
			require.ErrorContains(t, err, "InvalidDBClusterStateFault")
		})
	}

	t.Run("an available cluster is deleted with one snapshot", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", token))
		require.Equal(t, []string{token}, api.snapshots)
	})

	t.Run("a cluster AWS is already deleting counts as deleted", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		api.holdStatus(clusterType, "app", "deleting")
		require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", token))
		require.Empty(t, api.snapshots)
	})

	t.Run("a delete right after the create waits for the first backup, then takes one snapshot", func(t *testing.T) {
		h, api := newCluster(t)
		created(t, h)
		requireNotReady(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", token), "is backing-up")
		require.Empty(t, api.snapshots)

		require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", token), "the backup ended, so the same delete goes ahead")
		require.Equal(t, []string{token}, api.snapshots)
	})

	t.Run("an update right after the create waits for the first backup", func(t *testing.T) {
		h, api := newCluster(t)
		created(t, h)
		requireNotReady(t, updateRetention(t, h), "is backing-up")
		require.EqualValues(t, 1, api.store.Resource(clusterType, "app")["BackupRetentionPeriod"])

		require.NoError(t, updateRetention(t, h))
		require.EqualValues(t, 7, api.store.Resource(clusterType, "app")["BackupRetentionPeriod"])
	})

	t.Run("a backup that starts between the read and the call makes it wait", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		api.calls = nil
		api.backupBefore = "DeleteDBCluster"
		requireNotReady(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", token), "is backing-up")
		require.Contains(t, api.calls, "DeleteDBCluster", "AWS rejected the delete")
		require.Empty(t, api.snapshots)

		api.calls = nil
		api.backupBefore = "ModifyDBCluster"
		requireNotReady(t, updateRetention(t, h), "is backing-up")
		require.Contains(t, api.calls, "ModifyDBCluster", "AWS rejected the update")
	})

	t.Run("a retried call AWS rejects keeps its error", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		api.backupBefore = "DeleteDBCluster"
		api.errs["DeleteDBCluster"] = retriedFault("InvalidDBClusterStateFault")
		err := h.DeleteWithToken(t.Context(), native.RegionScope(region), "app", token)
		requireNotNotReady(t, err)
		require.True(t, awsapi.Retried(err), "an earlier attempt may have started the delete, which reads as backing-up")

		api.backupBefore = "ModifyDBCluster"
		api.errs["ModifyDBCluster"] = retriedFault("InvalidDBClusterStateFault")
		err = updateRetention(t, h)
		requireNotNotReady(t, err)
		require.ErrorContains(t, err, "InvalidDBClusterStateFault")
	})

	t.Run("a value the update can't send fails without waiting", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		api.holdStatus(clusterType, "app", "backing-up")
		err := h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "app", Desired: map[string]any{"Port": "x"}, Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/Port", Value: "x"}}})
		require.ErrorContains(t, err, "failed to read the properties")
	})

	t.Run("a tag-only update of a busy cluster is sent", func(t *testing.T) {
		h, api := newCluster(t)
		deployed(t, h, map[string]any{"DBClusterIdentifier": "app"})
		api.holdStatus(clusterType, "app", "backing-up")
		api.calls = nil
		err := h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "app", Desired: map[string]any{"Tags": tags("team", "a")}, Patch: jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/Tags", Value: tags("team", "a")}}})
		require.NoError(t, err)
		require.Contains(t, api.calls, "AddTagsToResource")
	})
}

// Test_Instance_Busy is Test_Cluster_Busy for an instance, which DocumentDB also modifies or deletes only while it is
// available.
func Test_Instance_Busy(t *testing.T) {
	newInstance := func(t *testing.T) (*Instance, *fakeAPI) {
		api := newFakeAPI(awsfake.NewCloudControl())
		addClusters(api.store, "app")
		h := NewInstance(api)
		deployedInstance(t, h, map[string]any{"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app"})
		api.calls = nil
		return h, api
	}
	update := func(t *testing.T, h *Instance) error {
		return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "one", Desired: map[string]any{"DBInstanceClass": "db.r6g.large"}, Patch: jsondiff.Patch{
			{Type: jsondiff.OperationReplace, Path: "/DBInstanceClass", Value: "db.r6g.large"},
		}})
	}

	for _, status := range busyStatuses {
		t.Run("an instance that is "+status+" waits and AWS gets no call", func(t *testing.T) {
			h, api := newInstance(t)
			api.holdStatus(instanceType, "one", status)
			requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), "one"), `the DocumentDB instance "one" is `+status)
			requireNotReady(t, update(t, h), `the DocumentDB instance "one" is `+status)
			require.NotContains(t, api.calls, "DeleteDBInstance")
			require.NotContains(t, api.calls, "ModifyDBInstance")
		})
	}

	for _, status := range settledStatuses {
		t.Run("an instance that is "+status+" keeps AWS's error", func(t *testing.T) {
			h, api := newInstance(t)
			api.holdStatus(instanceType, "one", status)
			err := h.Delete(t.Context(), native.RegionScope(region), "one")
			requireNotNotReady(t, err)
			require.ErrorContains(t, err, "InvalidDBInstanceState")
			err = update(t, h)
			requireNotNotReady(t, err)
			require.ErrorContains(t, err, "InvalidDBInstanceState")
		})
	}

	t.Run("an instance AWS is already deleting counts as deleted", func(t *testing.T) {
		h, api := newInstance(t)
		api.holdStatus(instanceType, "one", "deleting")
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), "one"))
	})

	t.Run("a backup that starts between the read and the call makes it wait", func(t *testing.T) {
		h, api := newInstance(t)
		api.backupBefore = "DeleteDBInstance"
		requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), "one"), "is backing-up")
		require.Contains(t, api.calls, "DeleteDBInstance", "AWS rejected the delete")

		api.backupBefore = "ModifyDBInstance"
		requireNotReady(t, update(t, h), "is backing-up")
		require.Contains(t, api.calls, "ModifyDBInstance", "AWS rejected the update")

		require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), "one"), "the backup ended, so the delete goes ahead")
	})

	t.Run("a retried call AWS rejects keeps its error", func(t *testing.T) {
		h, api := newInstance(t)
		api.backupBefore = "DeleteDBInstance"
		api.errs["DeleteDBInstance"] = retriedFault("InvalidDBInstanceState")
		err := h.Delete(t.Context(), native.RegionScope(region), "one")
		requireNotNotReady(t, err)
		require.ErrorContains(t, err, "InvalidDBInstanceState")

		api.backupBefore = "ModifyDBInstance"
		api.errs["ModifyDBInstance"] = retriedFault("InvalidDBInstanceState")
		err = update(t, h)
		requireNotNotReady(t, err)
		require.ErrorContains(t, err, "InvalidDBInstanceState")
	})
}

// failingReread is a DocumentDB API whose reads fail after the first, as when the read after AWS rejected a change
// fails.
type failingReread struct {
	*fakeAPI
	reads int
}

func (f *failingReread) DescribeDBClusters(ctx context.Context, in *docdb.DescribeDBClustersInput, opts ...func(*docdb.Options)) (*docdb.DescribeDBClustersOutput, error) {
	if f.reads++; f.reads > 1 {
		return nil, errors.New("unavailable")
	}
	return f.fakeAPI.DescribeDBClusters(ctx, in, opts...)
}

func (f *failingReread) DescribeDBInstances(ctx context.Context, in *docdb.DescribeDBInstancesInput, opts ...func(*docdb.Options)) (*docdb.DescribeDBInstancesOutput, error) {
	if f.reads++; f.reads > 1 {
		return nil, errors.New("unavailable")
	}
	return f.fakeAPI.DescribeDBInstances(ctx, in, opts...)
}

// Test_BusyRereadFails checks that an update AWS rejects for the state of a cluster or instance keeps AWS's error when
// the read after it fails, because nothing shows the resource is busy.
func Test_BusyRereadFails(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	addClusters(api.store, "app")
	api.store.Put(instanceType, "one", map[string]any{"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app", "Engine": Engine})

	api.errs["ModifyDBCluster"] = fault("InvalidDBClusterStateFault")
	err := updateRetention(t, NewCluster(&failingReread{fakeAPI: api}))
	requireNotNotReady(t, err)
	require.ErrorContains(t, err, "InvalidDBClusterStateFault")

	api.errs["ModifyDBInstance"] = fault("InvalidDBInstanceState")
	err = NewInstance(&failingReread{fakeAPI: api}).Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "one", Desired: map[string]any{"DBInstanceClass": "db.r6g.large"}, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationReplace, Path: "/DBInstanceClass", Value: "db.r6g.large"},
	}})
	requireNotNotReady(t, err)
	require.ErrorContains(t, err, "InvalidDBInstanceState")
}

// Test_Instance_BusyCertificateRotation checks that a busy instance's CA change that sends CertificateRotationRestart,
// which is write-only and so missing from what UCP's worker would send, is marked so UCP answers 409 instead of
// waiting, before the call and after DocumentDB rejects it. A CA change without it can wait.
func Test_Instance_BusyCertificateRotation(t *testing.T) {
	rotate := func(t *testing.T, h *Instance, restart *bool) error {
		desired := map[string]any{"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app", "CACertificateIdentifier": "rds-ca-rsa2048-g1"}
		if restart != nil {
			desired["CertificateRotationRestart"] = *restart
		}
		return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "one", Desired: desired, Patch: jsondiff.Patch{
			{Type: jsondiff.OperationReplace, Path: "/CACertificateIdentifier", Value: "rds-ca-rsa2048-g1"},
		}})
	}
	newInstance := func(t *testing.T) (*Instance, *fakeAPI) {
		api := newFakeAPI(awsfake.NewCloudControl())
		addClusters(api.store, "app")
		h := NewInstance(api)
		deployedInstance(t, h, map[string]any{"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app", "CACertificateIdentifier": "rds-ca-2019"})
		return h, api
	}
	notReadyOf := func(t *testing.T, err error) *native.NotReady {
		t.Helper()
		var notReady *native.NotReady
		require.ErrorAs(t, err, &notReady)
		return notReady
	}
	noRestart := false

	h, api := newInstance(t)
	api.holdStatus(instanceType, "one", "backing-up")
	require.True(t, notReadyOf(t, rotate(t, h, &noRestart)).WriteOnly, "the worker wouldn't send CertificateRotationRestart")
	require.False(t, notReadyOf(t, rotate(t, h, nil)).WriteOnly, "without CertificateRotationRestart the worker sends the same call")
	require.NotContains(t, api.calls, "ModifyDBInstance")

	h, api = newInstance(t)
	api.backupBefore = "ModifyDBInstance"
	require.True(t, notReadyOf(t, rotate(t, h, &noRestart)).WriteOnly, "a backup that starts after the read marks it too")
}

// Test_DeleteRetriedRereadFails checks that a delete DocumentDB rejected for its state after the SDK retried it is
// an unknown outcome when the read that would show whether an earlier attempt started it fails, rather than the
// read's error, which UCP would take as AWS changing nothing.
func Test_DeleteRetriedRereadFails(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	addClusters(api.store, "app")
	api.store.Put(instanceType, "one", map[string]any{"DBInstanceIdentifier": "one", "DBClusterIdentifier": "app", "Engine": Engine})
	requireUnknown := func(t *testing.T, err error) {
		t.Helper()
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome)
		require.Contains(t, failure.Message, "whether an earlier attempt started the delete")
	}

	api.errs["DeleteDBCluster"] = retriedFault("InvalidDBClusterStateFault")
	requireUnknown(t, NewCluster(&failingReread{fakeAPI: api}).DeleteWithToken(t.Context(), native.RegionScope(region), "app", "app-final"))
	api.errs["DeleteDBInstance"] = retriedFault("InvalidDBInstanceState")
	requireUnknown(t, NewInstance(&failingReread{fakeAPI: api}).Delete(t.Context(), native.RegionScope(region), "one"))

	api.errs["DeleteDBInstance"] = fault("InvalidDBInstanceState")
	err := NewInstance(&failingReread{fakeAPI: api}).Delete(t.Context(), native.RegionScope(region), "one")
	require.ErrorContains(t, err, "unavailable", "a delete the SDK sent once changed nothing, so the read's error stays")
}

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
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/docdb"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
)

// Test_Replay_ClusterAndInstance creates a cluster and an instance in it, updates both, and deletes them, against
// AWS's recorded responses. Deleting the cluster takes a final snapshot, which the recording deletes afterwards.
func Test_Replay_ClusterAndInstance(t *testing.T) {
	s := awsreplay.New(t, "testdata/cluster-and-instance.json")
	api := docdb.NewFromConfig(s.Config(t.Context()))
	run := s.Input("RADIUS_REC_RUN")
	password := "Rec-" + run + "-Pw1"
	s.Scrub(password)
	tags := tags("radius-recording", run)
	name := "radius-rec-" + run

	cluster := NewCluster(api)
	cluster.now = func() time.Time { return time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC) }
	properties := map[string]any{
		"DBClusterIdentifier":   name,
		"DBSubnetGroupName":     s.Input("RADIUS_REC_DOCDB_SUBNET_GROUP"),
		"VpcSecurityGroupIds":   []any{s.Input("RADIUS_REC_SECURITY_GROUP")},
		"MasterUsername":        "radius",
		"MasterUserPassword":    password,
		"EngineVersion":         "5.0",
		"BackupRetentionPeriod": 1,
		"Tags":                  tags,
	}
	clusterRun := nativetest.Lifecycle{
		Handler:    cluster,
		Session:    s,
		Properties: properties,
		Want:       with(properties, map[string]any{"MasterUserPassword": nil, "EngineVersion": "5.0.0"}),
		Poll:       time.Minute,
		Update:     with(properties, map[string]any{"BackupRetentionPeriod": 2, "MasterUserPassword": nil, "EngineVersion": nil}),
		WantUpdated: with(properties, map[string]any{
			"BackupRetentionPeriod": 2, "MasterUserPassword": nil, "EngineVersion": "5.0.0",
		}),
	}

	instance := NewInstance(api)
	instanceProperties := map[string]any{
		"DBInstanceIdentifier": name + "-1",
		"DBClusterIdentifier":  name,
		"DBInstanceClass":      "db.t3.medium",
		"Tags":                 tags,
	}
	instanceRun := nativetest.Lifecycle{
		Handler:     instance,
		Session:     s,
		Properties:  instanceProperties,
		Update:      with(instanceProperties, map[string]any{"PreferredMaintenanceWindow": "sun:10:00-sun:10:30"}),
		WantUpdated: with(instanceProperties, map[string]any{"PreferredMaintenanceWindow": "sun:10:00-sun:10:30"}),
		Poll:        time.Minute,
	}

	// The instance needs the cluster, so the cluster's lifecycle runs around it: create the cluster, then the
	// instance's whole lifecycle, then update and delete the cluster.
	clusterRun.Between = func() { instanceRun.Run(t) }
	clusterRun.Run(t)
}

// Test_Replay_Rejected checks how the handlers report DocumentDB's errors to their calls that change AWS, against
// hand-written responses: the password error AWS returned to a CreateDBCluster in us-west-2, and codes and messages
// from the DocumentDB API reference's Common Errors page. DocumentDB answers a value it can't take with a 400 whose
// code, such as InvalidParameterValue, the SDK's model doesn't list, so the SDK leaves its fault unknown. Each handler
// passes the error through awsapi.Rejected, so UCP answers 400 with AWS's message and knows AWS changed nothing,
// instead of answering 500, which the deployment engine retries. Throttling and AWS's own failures stay retryable, and
// so does a call whose earlier attempt may have reached AWS.
func Test_Replay_Rejected(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from DocumentDB's error responses; recording it needs AWS to fail on purpose")
	}
	s := awsreplay.New(t, "testdata/rejected.json")
	api := docdb.NewFromConfig(s.Config(t.Context()))
	cluster, instance := NewCluster(api), NewInstance(api)
	ctx := t.Context()
	const id, instanceID = "radius-rec-rej", "radius-rec-rej-1"
	properties := map[string]any{"DBClusterIdentifier": id, "MasterUsername": "radius", "MasterUserPassword": "Abcdefg 1"}
	createCluster := func(properties map[string]any) error {
		_, err := cluster.Create(ctx, native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: properties})
		return err
	}
	update := func(h native.Handler, identifier string, current map[string]any, desired map[string]any) error {
		patch, err := jsondiff.Compare(current, desired)
		require.NoError(t, err)
		return h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(awsreplay.Region), Identifier: identifier, Current: current, Desired: desired, Patch: patch})
	}

	requireRejected(t, createCluster(properties), "InvalidParameterValue", "is not a valid password")
	requireRejected(t, createCluster(map[string]any{"DBClusterIdentifier": id, "SnapshotIdentifier": "radius-rec-snap", "EngineVersion": "5.0"}), "InvalidParameterValue", "")
	requireRejected(t, createCluster(map[string]any{
		"DBClusterIdentifier": id, "SourceDBClusterIdentifier": "radius-rec-src", "RestoreToTime": "2026-11-05T12:00:00Z", "UseLatestRestorableTime": true,
	}), "InvalidParameterCombination", "")

	err := createCluster(properties)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled, "UCP answers a throttle with 429, which the deployment engine retries: %v", err)
	require.False(t, failure.ClientError, "throttling isn't the request's fault")
	require.Equal(t, native.OutcomeRejected, failure.Outcome)

	err = createCluster(properties)
	require.ErrorContains(t, err, "InternalFailure")
	require.False(t, errors.As(err, &failure), "a 5xx stays AWS's error, which UCP answers with 500, and may have applied: %v", err)
	require.Equal(t, native.OutcomeUnknown, records.OutcomeOf(awsapi.StartError(err)))

	s.LoseResponse("CreateDBCluster")
	err = createCluster(properties)
	require.ErrorAs(t, err, &failure)
	require.False(t, failure.ClientError, "AWS denied the retry, but the first attempt created the cluster: %v", err)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)

	current := map[string]any{"DBClusterIdentifier": id, "MasterUsername": "radius", "MasterUserPassword": "Abcdefg-1"}
	requireRejected(t, update(cluster, id, current, properties), "InvalidParameterValue", "is not a valid password")
	requireRejected(t, cluster.DeleteWithToken(ctx, native.RegionScope(awsreplay.Region), id, id+"--final"), "InvalidParameterValue", "")

	_, err = instance.Create(ctx, native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: map[string]any{
		"DBInstanceIdentifier": instanceID, "DBClusterIdentifier": id, "DBInstanceClass": "db.t2.nano",
	}})
	requireRejected(t, err, "InvalidParameterValue", "")
	currentInstance := map[string]any{"DBInstanceIdentifier": instanceID, "DBClusterIdentifier": id, "DBInstanceClass": "db.t3.medium"}
	requireRejected(t, update(instance, instanceID, currentInstance, with(currentInstance, map[string]any{"PreferredMaintenanceWindow": "sun:10:00-sun:10:10"})), "InvalidParameterValue", "")
	requireRejected(t, instance.Delete(ctx, native.RegionScope(awsreplay.Region), instanceID), "InvalidParameterCombination", "")
}

// requireRejected requires err to be a client failure that applied nothing, which UCP answers with 400 and AWS's
// message, naming code and containing message.
func requireRejected(t *testing.T, err error, code string, message string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError, "%v", err)
	require.False(t, failure.Throttled, "%v", err)
	require.Equal(t, native.OutcomeRejected, failure.Outcome, "%v", err)
	require.Equal(t, native.OutcomeRejected, records.OutcomeOf(awsapi.StartError(err)))
	require.Contains(t, failure.Message, code)
	require.Contains(t, failure.Message, message)
}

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

package handlers

import (
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
)

// Test_Replay_Retries checks how a handler from All reports an error the SDK got after retrying a call, against RDS's
// error responses: a 4xx after an attempt AWS didn't answer with a 4xx, such as a 5xx whose stop AWS may have applied,
// leaves the outcome unknown, and a 4xx on every attempt is a call AWS rejected, which is not the request's fault when
// AWS throttled it. A tenant database create is sent again only after throttling, so a 5xx leaves its outcome
// unknown. A failed read before the create sends nothing, so it applied none of it.
func Test_Replay_Retries(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from RDS's error responses; recording it needs AWS to fail on purpose")
	}
	s := awsreplay.New(t, "testdata/retries.json")
	all := retrying(t, s)
	tenants, streams := all["AWS::RDS::TenantDatabase"], all["AWS::RDS::DBClusterActivityStream"]
	require.NotNil(t, tenants)
	require.NotNil(t, streams)
	create := func() error {
		_, err := tenants.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{
			"DBInstanceIdentifier": s.Input("RADIUS_REC_ORACLE_CDB_INSTANCE"),
			"TenantDBName":         "pdbrec",
			"MasterUsername":       "admin",
			"MasterUserPassword":   "Abc@12345678",
		}})
		return err
	}

	err := create()
	var failure *native.Failure
	require.Error(t, err)
	require.False(t, errors.As(err, &failure), "RDS sends a create once after a 5xx, which leaves the outcome unknown: %v", err)
	require.Contains(t, err.Error(), "ServiceUnavailable")

	require.ErrorAs(t, create(), &failure)
	require.False(t, failure.ClientError, "throttling isn't the request's fault")
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome, "AWS throttled every attempt, so none applied")
	require.Contains(t, failure.Message, "AWS limited the rate of calls, so it changed nothing. Deploy again later")

	require.ErrorAs(t, create(), &failure)
	require.True(t, failure.ClientError, "AWS answered every attempt with a 4xx, so none applied")
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "InvalidParameterValue")

	require.ErrorAs(t, create(), &failure)
	require.False(t, failure.ClientError, "throttling isn't the request's fault")
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome, "a failed read of the instance sends no create, however the SDK retried it")
	require.Contains(t, failure.Message, "Throttling")
	require.NotContains(t, failure.Message, "earlier attempt", "the read before the create changed nothing")

	requireUnknown(t, streams.(native.Resetter).Reset(t.Context(), awsreplay.Region, s.Input("RADIUS_REC_AURORA_CLUSTER_ARN")),
		"InvalidDBClusterStateFault", "an earlier attempt may have reached AWS")
}

// Test_Replay_BusyDocDBCluster checks how the DocumentDB cluster handler from All reports AWS rejecting a delete or an
// update because the cluster is busy, against DocumentDB's error responses. DocumentDB backs a new cluster up right
// after it is available, and rejects a delete, whose final snapshot needs an available cluster, until the backup ends.
// A call the SDK sent once changed nothing, so UCP waits for the cluster (native.NotReady). After a retry, an earlier
// attempt may have started the delete, which also reads as backing-up while it takes the snapshot, so the outcome is
// unknown.
func Test_Replay_BusyDocDBCluster(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from DocumentDB's error responses; recording it needs a backup to start between two calls")
	}
	s := awsreplay.New(t, "testdata/docdbbusy.json")
	clusters := retrying(t, s)["AWS::DocDB::DBCluster"]
	require.NotNil(t, clusters)
	identifier := s.Input("RADIUS_REC_DOCDB_CLUSTER")
	deleteCluster := func() error {
		return clusters.(native.DeletePreparer).DeleteWithToken(t.Context(), awsreplay.Region, identifier, identifier+"-final-20261211-120000")
	}

	var notReady *native.NotReady
	require.ErrorAs(t, deleteCluster(), &notReady, "AWS answered the one attempt with a 4xx, so the delete waits")
	require.Equal(t, `the DocumentDB cluster "radius-rec-busy" is backing-up, and DocumentDB changes or deletes it only while it is available`, notReady.Reason)

	err := deleteCluster()
	require.False(t, errors.As(err, &notReady), "an earlier attempt may have started the delete: %v", err)
	requireUnknown(t, awsapi.StartError(err), "InvalidDBClusterStateFault", "an earlier attempt may have reached AWS")

	err = clusters.Update(t.Context(), native.UpdateRequest{
		Region:     awsreplay.Region,
		Identifier: identifier,
		Current:    map[string]any{"DBClusterIdentifier": identifier, "BackupRetentionPeriod": 1},
		Desired:    map[string]any{"DBClusterIdentifier": identifier, "BackupRetentionPeriod": 7},
		Patch:      jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/BackupRetentionPeriod", Value: 7}},
	})
	require.ErrorAs(t, err, &notReady, "a backup that started after the read makes the update wait")
	require.Contains(t, notReady.Reason, "is backing-up")
}

// Test_Replay_BusyNeptuneEndpoint checks how the Neptune custom endpoint handler from All reports AWS rejecting a delete
// or a create because the endpoint's cluster or a member instance is busy, against Neptune's error responses. A call
// the SDK sent once changed nothing, so UCP waits for the cluster or instance (native.NotReady). After a retry, an
// earlier attempt may have started the delete, so the outcome is unknown.
func Test_Replay_BusyNeptuneEndpoint(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from Neptune's error responses; recording it needs a backup to start between two calls")
	}
	s := awsreplay.New(t, "testdata/neptunebusy.json")
	endpoints := retrying(t, s)["AWS::Neptune::DBClusterEndpoint"]
	require.NotNil(t, endpoints)
	cluster, endpoint := s.Input("RADIUS_REC_NEPTUNE_CLUSTER"), s.Input("RADIUS_REC_NEPTUNE_ENDPOINT")

	var notReady *native.NotReady
	require.ErrorAs(t, endpoints.Delete(t.Context(), awsreplay.Region, endpoint), &notReady, "AWS answered the one attempt with a 4xx, so the delete waits")
	require.Equal(t, `the Neptune cluster "radius-rec-graph" is backing-up, and Neptune changes its custom endpoints only while it is available`, notReady.Reason)

	err := endpoints.Delete(t.Context(), awsreplay.Region, endpoint)
	require.False(t, errors.As(err, &notReady), "an earlier attempt may have started the delete: %v", err)
	requireUnknown(t, awsapi.StartError(err), "InvalidDBClusterStateFault", "an earlier attempt may have reached AWS")

	id, err := endpoints.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{
		"DBClusterEndpointIdentifier": "radius-rec-other",
		"DBClusterIdentifier":         cluster,
		"EndpointType":                "READER",
		"StaticMembers":               []any{cluster + "-1"},
	}})
	require.ErrorAs(t, err, &notReady, "a backup that started after the read makes the create wait")
	require.Contains(t, notReady.Reason, "is backing-up")
	require.Empty(t, id, "AWS made nothing")

	id, err = endpoints.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{
		"DBClusterEndpointIdentifier": "radius-rec-members",
		"DBClusterIdentifier":         cluster,
		"EndpointType":                "READER",
		"StaticMembers":               []any{cluster + "-1"},
	}})
	require.ErrorAs(t, err, &notReady, "a member that started rebooting after the read makes the create wait")
	require.Equal(t, `the Neptune DB instance "radius-rec-graph-1" is rebooting, and Neptune creates or changes a custom endpoint only while its members are available`, notReady.Reason)
	require.Empty(t, id, "AWS made nothing")
}

// Test_Replay_BusyTenantDatabase checks how the RDS tenant database handler from All reports RDS rejecting a create or
// a delete with InvalidDBInstanceState, against RDS's error responses. RDS changes one tenant database of an instance at
// a time, and the SDK sent the call once, so AWS changed nothing, and UCP waits (native.NotReady) when the instance then
// reads as busy, or as available while another tenant database changes.
func Test_Replay_BusyTenantDatabase(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from RDS's error responses; recording it needs a change to start between two calls")
	}
	s := awsreplay.New(t, "testdata/rdstenantbusy.json")
	tenants := retrying(t, s)["AWS::RDS::TenantDatabase"]
	require.NotNil(t, tenants)
	instance := s.Input("RADIUS_REC_ORACLE_CDB_INSTANCE")
	properties := map[string]any{"DBInstanceIdentifier": instance, "TenantDBName": "pdbtwo", "MasterUsername": "admin", "ManageMasterUserPassword": true}

	var notReady *native.NotReady
	id, err := tenants.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: properties})
	require.ErrorAs(t, err, &notReady, "a backup that started after the read makes the create wait")
	require.Equal(t, `the DB instance "radius-rec-cdb" is backing-up, and RDS changes its tenant databases only while it is available`, notReady.Reason)
	require.Empty(t, id, "AWS made nothing")

	_, err = tenants.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: properties})
	require.ErrorAs(t, err, &notReady, "another tenant database changing makes the create wait")
	require.Equal(t, `the tenant database "PDBREC" of the DB instance "radius-rec-cdb" is modifying, and RDS changes one tenant database of an instance at a time`, notReady.Reason)

	err = tenants.(native.DeletePreparer).DeleteWithToken(t.Context(), awsreplay.Region, instance+"|pdbrec", instance+"-pdbrec-final")
	require.ErrorAs(t, err, &notReady, "the delete waits too")
	require.Contains(t, notReady.Reason, "is backing-up")
}

// Test_Replay_BusyActivityStream checks how the RDS activity stream handler from All reports AWS rejecting a stop or a
// start because the Aurora cluster is busy, against RDS's error responses. A call the SDK sent once changed nothing, so
// UCP waits for the cluster (native.NotReady). After a retry, an earlier attempt may have started the stop, which
// restarts the cluster, so the outcome is unknown.
func Test_Replay_BusyActivityStream(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from RDS's error responses; recording it needs a backup to start between two calls")
	}
	s := awsreplay.New(t, "testdata/rdsstreambusy.json")
	streams := retrying(t, s)["AWS::RDS::DBClusterActivityStream"]
	require.NotNil(t, streams)
	arn := s.Input("RADIUS_REC_AURORA_CLUSTER_ARN")

	var notReady *native.NotReady
	require.ErrorAs(t, streams.(native.Resetter).Reset(t.Context(), awsreplay.Region, arn), &notReady, "AWS answered the one attempt with a 4xx, so the stop waits")
	require.Equal(t, `the Aurora DB cluster "radius-rec-das" is backing-up, and RDS starts or stops its activity stream only while it is available`, notReady.Reason)

	err := streams.(native.Resetter).Reset(t.Context(), awsreplay.Region, arn)
	require.False(t, errors.As(err, &notReady), "an earlier attempt may have started the stop: %v", err)
	requireUnknown(t, err, "InvalidDBClusterStateFault", "an earlier attempt may have reached AWS")

	id, err := streams.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{
		"ResourceArn": arn,
		"Mode":        "async",
		"KmsKeyId":    s.Input("RADIUS_REC_KMS_KEY_ID"),
	}})
	require.ErrorAs(t, err, &notReady, "a backup that started after the read makes the start wait")
	require.Contains(t, notReady.Reason, "is backing-up")
	require.Empty(t, id)
}

// Test_Replay_BusyDAXCluster checks how the DAX cluster handler from All reports AWS rejecting a delete or an update
// because the cluster is modifying, against DAX's error responses. A call the SDK sent once changed nothing, so UCP
// waits for the cluster (native.NotReady). After a retry, an earlier attempt may have started the delete, so the
// outcome is unknown.
func Test_Replay_BusyDAXCluster(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from DAX's error responses; recording it needs a change to start between two calls")
	}
	s := awsreplay.New(t, "testdata/daxbusy.json")
	clusters := retrying(t, s)["AWS::DAX::Cluster"]
	require.NotNil(t, clusters)
	name := s.Input("RADIUS_REC_DAX_CLUSTER")

	var notReady *native.NotReady
	require.ErrorAs(t, clusters.Delete(t.Context(), awsreplay.Region, name), &notReady, "AWS answered the one attempt with a 4xx, so the delete waits")
	require.Equal(t, `the DAX cluster "radius-rec-dax" is modifying, and DAX changes or deletes it only while it is available`, notReady.Reason)

	err := clusters.Delete(t.Context(), awsreplay.Region, name)
	require.False(t, errors.As(err, &notReady), "an earlier attempt may have started the delete: %v", err)
	requireUnknown(t, awsapi.StartError(err), "InvalidClusterStateFault", "an earlier attempt may have reached AWS")

	err = clusters.Update(t.Context(), native.UpdateRequest{
		Region:     awsreplay.Region,
		Identifier: name,
		Current:    map[string]any{"ClusterName": name},
		Desired:    map[string]any{"ClusterName": name, "Description": "new"},
		Patch:      jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/Description", Value: "new"}},
	})
	require.ErrorAs(t, err, &notReady, "a change that started after the read makes the update wait")
	require.Contains(t, notReady.Reason, "is modifying")
}

// Test_Replay_Throttles checks that handlers from All that build their own failure from AWS's error report a throttle
// as a throttled failure, which UCP answers with 429, against each service's throttling response. AWS answers a
// throttle before it acts on a call, so the outcome follows the attempts: rejected when AWS throttled every attempt,
// and unknown after an attempt that may have reached AWS.
func Test_Replay_Throttles(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from each service's API reference; recording it needs AWS to throttle on purpose")
	}
	s := awsreplay.New(t, "testdata/throttles.json")
	all := retrying(t, s)
	ctx := t.Context()
	create := func(typeName string, properties map[string]any) (string, error) {
		return all[typeName].Create(ctx, native.CreateRequest{Region: awsreplay.Region, Properties: properties, ClientToken: "4f0f9f43-2c5e-4b8e-9a51-6f5e2f0c1a7d"})
	}

	application := map[string]any{"Platform": "GCM", "Name": "radius-rec-throttle", "PlatformCredential": "not-a-firebase-key"}
	identifier, err := create("AWS::SNS::PlatformApplication", application)
	require.Equal(t, "GCM|radius-rec-throttle", identifier, "AWS may have created the application")
	requireThrottled(t, err, native.OutcomeRejected)
	_, err = create("AWS::SNS::PlatformApplication", application)
	requireThrottled(t, err, native.OutcomeUnknown)

	credentials := map[string]any{"VoiceConnectorId": "abcdefghijklmnopqrstuv", "Credentials": []any{map[string]any{"Username": "radius-rec-1", "Password": "Throttle-Pass-1234"}}}
	identifier, err = create("AWS::Chime::VoiceConnectorTerminationCredentials", credentials)
	require.Empty(t, identifier, "AWS throttled every attempt of the Put, so it set no credentials")
	requireThrottled(t, err, native.OutcomeRejected)
	identifier, err = create("AWS::Chime::VoiceConnectorTerminationCredentials", credentials)
	require.NotEmpty(t, identifier, "the first attempt of the Put may have set the credentials")
	requireThrottled(t, err, native.OutcomeUnknown)

	environment := map[string]any{"AppId": "d1a2b3c4d5e6f7", "EnvironmentName": "radiusrec"}
	_, err = create("AWS::Amplify::BackendEnvironment", environment)
	requireThrottled(t, err, native.OutcomeRejected)
	_, err = create("AWS::Amplify::BackendEnvironment", environment)
	requireThrottled(t, err, native.OutcomeUnknown)
	// A create AWS rejects on the only attempt made nothing, so the handler doesn't read whether one made the
	// environment. After a 500, the read is throttled, so UCP can't tell, and keeps the record.
	_, err = create("AWS::Amplify::BackendEnvironment", environment)
	require.ErrorContains(t, err, "BadRequestException")
	require.Equal(t, native.OutcomeRejected, records.OutcomeOf(awsapi.StartError(err)))
	_, err = create("AWS::Amplify::BackendEnvironment", environment)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)

	err = all["AWS::OpenSearchService::VpcEndpoint"].Delete(ctx, awsreplay.Region, "aos-0123456789abcdef")
	requireThrottled(t, err, native.OutcomeRejected)
	require.NotContains(t, err.Error(), "earlier attempt", "the read before the delete changed nothing, however the SDK retried it")
}

// Test_Replay_ThrottledRemoval checks a Chime Voice credentials update whose delete of a username AWS throttles,
// against Chime SDK Voice's responses, with the attempts RecordAttempts keeps. The SDK retries a 503 but not
// ThrottledClientException, so after a 503 the throttle answers the second attempt, and the message says the first
// may have reached AWS, so the outcome is unknown. A throttle on the only attempt deleted nothing, so it is rejected.
// Either way it is a throttle, not the request's fault, the alias still owns the usernames of the last deploy, because
// AWS confirmed no delete, and claims none of the update's, and the handler sends no Put.
func Test_Replay_ThrottledRemoval(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from Chime SDK Voice's API reference; recording it needs AWS to throttle on purpose")
	}
	s := awsreplay.New(t, "testdata/throttledremoval.json")
	h := retrying(t, s)["AWS::Chime::VoiceConnectorTerminationCredentials"]
	const vc = "abcdefghijklmnopqrstuv"
	current := map[string]any{"VoiceConnectorId": vc, "Credentials": []any{map[string]any{"Username": "ana"}, map[string]any{"Username": "bo"}}}
	desired := map[string]any{"VoiceConnectorId": vc, "Credentials": []any{
		map[string]any{"Username": "bo", "Password": "Throttle-Pass-1234"}, map[string]any{"Username": "cy", "Password": "Throttle-Pass-5678"},
	}}
	patch, err := jsondiff.Compare(current, desired)
	require.NoError(t, err)
	update := func() error {
		return h.Update(t.Context(), native.UpdateRequest{Region: awsreplay.Region, Identifier: vc + "|radius-5af6bf50e9a1", Current: current, Desired: desired, Patch: patch, Owned: []map[string]any{current}})
	}
	owned := func(err error) []map[string]any {
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		return failure.Owned
	}

	err = update()
	requireThrottled(t, err, native.OutcomeUnknown)
	require.Contains(t, err.Error(), "an earlier attempt may have reached AWS")
	require.Equal(t, []map[string]any{current}, owned(err), "the delete may have applied, so the alias still owns ana, and not cy")
	err = update()
	requireThrottled(t, err, native.OutcomeRejected)
	require.NotContains(t, err.Error(), "earlier attempt")
	require.Equal(t, []map[string]any{current}, owned(err))
}

// retrying returns the handlers from All, by type name, with clients that replay s and make up to 3 attempts at a
// call without waiting between them.
func retrying(t *testing.T, s *awsreplay.Session) map[string]native.Handler {
	t.Helper()
	cfg := s.Config(t.Context())
	cfg.RetryMaxAttempts = 3
	cfg.Retryer = func() aws.Retryer {
		return retry.NewStandard(func(o *retry.StandardOptions) {
			o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		})
	}
	out := map[string]native.Handler{}
	for _, h := range All(cfg) {
		out[h.TypeName()] = h
	}
	return out
}

// requireThrottled requires err to be a throttled failure with outcome, which UCP answers with 429, not as the
// request's fault.
func requireThrottled(t *testing.T, err error, outcome native.Outcome) {
	t.Helper()
	var failure *native.Failure
	require.True(t, errors.As(err, &failure), "%v", err)
	require.True(t, failure.Throttled, "%v", err)
	require.False(t, failure.ClientError, "throttling isn't the request's fault")
	require.Equal(t, outcome, failure.Outcome, "%v", err)
	require.Contains(t, failure.Message, "AWS limited the rate of calls")
	if outcome == native.OutcomeUnknown {
		require.Contains(t, failure.Message, "an earlier attempt may have reached AWS")
	}
}

// requireUnknown requires err to be a failure whose outcome is unknown, which UCP answers with 500 and whose values it
// keeps as possibly applied, naming AWS's code and saying why.
func requireUnknown(t *testing.T, err error, code string, why string) {
	t.Helper()
	var failure *native.Failure
	require.True(t, errors.As(err, &failure), "%v", err)
	require.False(t, failure.ClientError)
	require.False(t, failure.Conflict)
	require.False(t, failure.Throttled)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.Contains(t, failure.Message, code)
	require.Contains(t, failure.Message, why)
}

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

package neptune

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/neptune"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// Test_Replay_ClusterEndpoint creates a custom endpoint of a Neptune cluster over one of its instances, changes its
// type, and deletes it, against AWS's responses.
func Test_Replay_ClusterEndpoint(t *testing.T) {
	s := awsreplay.New(t, "testdata/clusterendpoint.json")
	api := neptune.NewFromConfig(s.Config(t.Context()))
	run := s.Input("RADIUS_REC_RUN")

	properties := map[string]any{
		"DBClusterEndpointIdentifier": "radius-rec-" + run,
		"DBClusterIdentifier":         s.Input("RADIUS_REC_NEPTUNE_CLUSTER"),
		"EndpointType":                "READER",
		"StaticMembers":               []any{s.Input("RADIUS_REC_NEPTUNE_INSTANCE")},
		"Tags":                        tags("radius-recording", run),
	}
	nativetest.Lifecycle{
		Handler:     NewClusterEndpoint(api),
		Session:     s,
		Properties:  properties,
		Want:        with(properties, map[string]any{"Status": "available"}),
		Update:      with(properties, map[string]any{"EndpointType": "ANY"}),
		WantUpdated: with(properties, map[string]any{"EndpointType": "ANY", "Status": "available"}),
		Poll:        15 * time.Second,
	}.Run(t)
}

// Test_Replay_RejectedCreate creates an endpoint over a DB instance that isn't in the cluster. Neptune answers 400 with
// InvalidParameterValue, which the SDK doesn't model, so it reports no client fault; the handler must still report the
// create as a rejected client failure, so UCP answers 400 and drops the record.
func Test_Replay_RejectedCreate(t *testing.T) {
	s := awsreplay.New(t, "testdata/rejectedcreate.json")
	api := neptune.NewFromConfig(s.Config(t.Context()))
	_, err := NewClusterEndpoint(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: map[string]any{
		"DBClusterEndpointIdentifier": "radius-rec-reads",
		"DBClusterIdentifier":         s.Input("RADIUS_REC_NEPTUNE_CLUSTER"),
		"EndpointType":                "READER",
		"StaticMembers":               []any{"radius-rec-graph-9"},
	}})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "InvalidParameterValue")
}

// Test_Replay_BusyMember creates a custom endpoint whose static member is rebooting, then changes it to exclude that
// member while it reboots again, and deletes it, against AWS's responses. Neptune takes both calls, so the handler
// doesn't wait for a member (see memberStates). To record it, create a Neptune cluster with two instances, export the
// cluster, one instance to reboot, and RADIUS_REC_RUN, and set RADIUS_REC_SETUP_PROFILE to an AWS profile that can
// reboot the instance, so the recording itself can run with only the type's declared permissions. The reboots and
// the waits for them aren't recorded.
func Test_Replay_BusyMember(t *testing.T) {
	s := awsreplay.New(t, "testdata/busymember.json")
	h := NewClusterEndpoint(neptune.NewFromConfig(s.Config(t.Context())))
	cluster, member, run := s.Input("RADIUS_REC_NEPTUNE_CLUSTER"), s.Input("RADIUS_REC_NEPTUNE_INSTANCE"), s.Input("RADIUS_REC_RUN")
	id := "radius-rec-" + run
	reboot := rebooter(t, s, member)
	deleteOnFailure(t, s, h, id)

	properties := map[string]any{
		"DBClusterEndpointIdentifier": id,
		"DBClusterIdentifier":         cluster,
		"EndpointType":                "ANY",
		"StaticMembers":               []any{member},
		"Tags":                        tags("radius-recording", run),
	}
	reboot()
	got, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: properties})
	require.NoError(t, err, "Neptune takes a static member that is rebooting")
	require.Equal(t, id, got)
	waitEndpoint(t, s, h, id, native.OperationCreate)

	excluded := with(properties, map[string]any{"StaticMembers": nil, "ExcludedMembers": []any{member}})
	reboot()
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{
		Scope: native.RegionScope(awsreplay.Region), Identifier: id, Current: properties, Desired: excluded,
		Patch: jsondiff.Patch{
			{Type: jsondiff.OperationRemove, Path: "/StaticMembers"},
			{Type: jsondiff.OperationAdd, Path: "/ExcludedMembers", Value: []any{member}},
		},
	}), "Neptune takes an excluded member that is rebooting")
	waitEndpoint(t, s, h, id, native.OperationUpdate)
	read, err := h.Read(t.Context(), native.RegionScope(awsreplay.Region), id)
	require.NoError(t, err)
	require.Equal(t, []any{member}, read["ExcludedMembers"])
	require.Equal(t, []any{}, read["StaticMembers"])

	require.NoError(t, h.Delete(t.Context(), native.RegionScope(awsreplay.Region), id))
	waitEndpoint(t, s, h, id, native.OperationDelete)
}

// rebooter returns a function that, when recording, reboots the DB instance and waits until it reads as rebooting,
// with the AWS profile RADIUS_REC_SETUP_PROFILE names, or the default credentials when it is unset. Its calls aren't
// recorded, and it does nothing when replaying.
func rebooter(t *testing.T, s *awsreplay.Session, instance string) func() {
	if !s.Recording() {
		return func() {}
	}
	api := setupAPI(t)
	return func() {
		_, err := api.RebootDBInstance(t.Context(), &neptune.RebootDBInstanceInput{DBInstanceIdentifier: aws.String(instance)})
		require.NoError(t, err)
		for range 60 {
			out, err := api.DescribeDBInstances(t.Context(), &neptune.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(instance)})
			require.NoError(t, err)
			if aws.ToString(out.DBInstances[0].DBInstanceStatus) == "rebooting" {
				return
			}
			time.Sleep(2 * time.Second)
		}
		t.Fatalf("%s never read as rebooting", instance)
	}
}

// deleteOnFailure deletes the endpoint id with h when a recording fails before the test deletes it.
func deleteOnFailure(t *testing.T, s *awsreplay.Session, h *ClusterEndpoint, id string) {
	if !s.Recording() {
		return
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		ctx, cancel := awsreplay.CleanupContext(t)
		defer cancel()
		if err := h.Delete(ctx, native.RegionScope(awsreplay.Region), id); err != nil && !errors.Is(err, native.ErrNotFound) {
			t.Errorf("failed to delete the endpoint %s after the recording failed, so delete it in AWS: %v", id, err)
		}
	})
}

// waitEndpoint reads the endpoint's progress until op is done, or for a delete until the endpoint is gone.
func waitEndpoint(t *testing.T, s *awsreplay.Session, h *ClusterEndpoint, id string, op native.Operation) {
	t.Helper()
	for range 80 {
		p, err := h.Progress(t.Context(), native.RegionScope(awsreplay.Region), id, op)
		if op == native.OperationDelete && errors.Is(err, native.ErrNotFound) {
			return
		}
		require.NoError(t, err)
		if p.Done {
			require.Nil(t, p.Failure)
			return
		}
		s.Wait(15 * time.Second)
	}
	t.Fatalf("the %s of %s never finished", op, id)
}

// setupAPI returns a Neptune client whose calls aren't recorded, with the AWS profile RADIUS_REC_SETUP_PROFILE names,
// or the default credentials when it is unset, for a recording's setup.
func setupAPI(t *testing.T) *neptune.Client {
	cfg, err := config.LoadDefaultConfig(t.Context(), config.WithRegion(awsreplay.Region), config.WithSharedConfigProfile(os.Getenv("RADIUS_REC_SETUP_PROFILE")))
	require.NoError(t, err)
	return neptune.NewFromConfig(cfg)
}

// Test_Replay_ClusterBusy creates and changes a custom endpoint while its cluster is modifying, and deletes it while
// the cluster is backing-up, against AWS's responses. Neptune takes each call, so the handler doesn't wait for a busy
// cluster before a call (see busyEndpoint). Each step first reads the cluster through the handler, so the cassette
// shows its status. To record it, create a Neptune cluster with one instance, export the cluster and RADIUS_REC_RUN,
// and set RADIUS_REC_SETUP_PROFILE to an AWS profile that can create and delete endpoints and cluster snapshots, so the
// recording itself can run with only the type's declared permissions. The setup makes the cluster modifying by
// creating and deleting another endpoint, and backing-up by taking a cluster snapshot; its calls aren't recorded.
func Test_Replay_ClusterBusy(t *testing.T) {
	s := awsreplay.New(t, "testdata/clusterbusy.json")
	h := NewClusterEndpoint(neptune.NewFromConfig(s.Config(t.Context())))
	cluster, run := s.Input("RADIUS_REC_NEPTUNE_CLUSTER"), s.Input("RADIUS_REC_RUN")
	id, other, snapshot := "radius-rec-"+run, "radius-rec-"+run+"-other", "radius-rec-"+run+"-snap"
	busy := clusterBusier(t, s, cluster, other, snapshot)
	deleteOnFailure(t, s, h, id)
	requireCluster := func(want string) {
		t.Helper()
		c, err := h.cluster(t.Context(), awsreplay.Region, cluster)
		require.NoError(t, err)
		require.Equal(t, want, aws.ToString(c.Status))
	}

	properties := map[string]any{
		"DBClusterEndpointIdentifier": id,
		"DBClusterIdentifier":         cluster,
		"EndpointType":                "ANY",
		"Tags":                        tags("radius-recording", run),
	}
	busy("create")
	requireCluster("modifying")
	got, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: properties})
	require.NoError(t, err, "Neptune takes a create while the cluster is modifying")
	require.Equal(t, id, got)
	waitEndpoint(t, s, h, id, native.OperationCreate)

	busy("delete")
	requireCluster("modifying")
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{
		Scope: native.RegionScope(awsreplay.Region), Identifier: id, Current: properties, Desired: with(properties, map[string]any{"EndpointType": "READER"}),
		Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/EndpointType", Value: "READER"}},
	}), "Neptune takes a change while the cluster is modifying")
	waitEndpoint(t, s, h, id, native.OperationUpdate)

	busy("snapshot")
	requireCluster("backing-up")
	require.NoError(t, h.Delete(t.Context(), native.RegionScope(awsreplay.Region), id), "Neptune takes a delete while the cluster is backing-up")
	waitEndpoint(t, s, h, id, native.OperationDelete)
}

// clusterBusier returns a function that, when recording, makes the cluster busy and waits until it reads so: "create"
// creates the endpoint other and "delete" deletes it, which leave the cluster modifying, and "snapshot" takes the
// cluster snapshot snapshot, which leaves it backing-up. Its calls aren't recorded, and it does nothing when replaying.
// When recording, the test's cleanup deletes the endpoint and the snapshot.
func clusterBusier(t *testing.T, s *awsreplay.Session, cluster string, other string, snapshot string) func(step string) {
	if !s.Recording() {
		return func(string) {}
	}
	api := setupAPI(t)
	t.Cleanup(func() {
		ctx, cancel := awsreplay.CleanupContext(t)
		defer cancel()
		// The test deletes the other endpoint, so it is usually gone. A snapshot costs money until it is deleted.
		_, err := api.DeleteDBClusterEndpoint(ctx, &neptune.DeleteDBClusterEndpointInput{DBClusterEndpointIdentifier: aws.String(other)})
		if err != nil && !awsapi.HasCode(err, "DBClusterEndpointNotFoundFault") {
			t.Errorf("failed to delete the endpoint %s after the recording, so delete it in AWS: %v", other, err)
		}
		_, err = api.DeleteDBClusterSnapshot(ctx, &neptune.DeleteDBClusterSnapshotInput{DBClusterSnapshotIdentifier: aws.String(snapshot)})
		if err != nil && !awsapi.HasCode(err, "DBClusterSnapshotNotFoundFault") {
			t.Errorf("failed to delete the cluster snapshot %s after the recording, so delete it in AWS: %v", snapshot, err)
		}
	})
	return func(step string) {
		var err error
		want := "modifying"
		switch step {
		case "create":
			_, err = api.CreateDBClusterEndpoint(t.Context(), &neptune.CreateDBClusterEndpointInput{
				DBClusterIdentifier: aws.String(cluster), DBClusterEndpointIdentifier: aws.String(other), EndpointType: aws.String("ANY"),
			})
		case "delete":
			for range 60 {
				out, describeErr := api.DescribeDBClusterEndpoints(t.Context(), &neptune.DescribeDBClusterEndpointsInput{DBClusterEndpointIdentifier: aws.String(other)})
				require.NoError(t, describeErr)
				if aws.ToString(out.DBClusterEndpoints[0].Status) == "available" {
					break
				}
				time.Sleep(5 * time.Second)
			}
			_, err = api.DeleteDBClusterEndpoint(t.Context(), &neptune.DeleteDBClusterEndpointInput{DBClusterEndpointIdentifier: aws.String(other)})
		case "snapshot":
			want = "backing-up"
			_, err = api.CreateDBClusterSnapshot(t.Context(), &neptune.CreateDBClusterSnapshotInput{
				DBClusterIdentifier: aws.String(cluster), DBClusterSnapshotIdentifier: aws.String(snapshot),
			})
		}
		require.NoError(t, err)
		for range 60 {
			out, err := api.DescribeDBClusters(t.Context(), &neptune.DescribeDBClustersInput{DBClusterIdentifier: aws.String(cluster)})
			require.NoError(t, err)
			if aws.ToString(out.DBClusters[0].Status) == want {
				return
			}
			time.Sleep(time.Second)
		}
		t.Fatalf("the cluster %s never read as %s", cluster, want)
	}
}

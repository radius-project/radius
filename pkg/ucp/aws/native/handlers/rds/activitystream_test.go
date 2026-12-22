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

package rds

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

func Test_InRegion(t *testing.T) {
	opts := rds.Options{}
	inRegion("eu-west-2")(&opts)
	require.Equal(t, "eu-west-2", opts.Region)
}

func Test_ActivityStream_Identifier(t *testing.T) {
	h := NewActivityStream(newFakeAPI(awsfake.NewCloudControl()))
	id, err := h.Identifier(map[string]any{"ResourceArn": arnPrefix + "cluster:App-Aurora"})
	require.NoError(t, err)
	require.Equal(t, clusterArn, id, "RDS stores a cluster's ARN in lowercase")

	id, err = h.Identifier(map[string]any{})
	require.NoError(t, err)
	require.Empty(t, id)

	for _, value := range []string{arnPrefix + "db:app-oracle", "app-aurora", arnPrefix + "cluster:", "arn:aws:kms:us-west-2:123456789012:cluster:app"} {
		_, err := h.Identifier(map[string]any{"ResourceArn": value})
		var failure *native.Failure
		require.ErrorAs(t, err, &failure, value)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
	}
}

func Test_ActivityStream_Equivalent(t *testing.T) {
	tests := []struct {
		path     string
		template any
		aws      any
		want     bool
		recorded bool
	}{
		{"ResourceArn", arnPrefix + "cluster:APP-AURORA", clusterArn, true, false},
		{"ResourceArn", arnPrefix + "cluster:other", clusterArn, false, false},
		{"KmsKeyId", keyID, keyArn, true, false},
		{"KmsKeyId", keyArn, keyID, true, false},
		{"KmsKeyId", "other-key", keyArn, false, false},
		{"KmsKeyId", "alias/app-das", keyArn, false, true},
		{"KmsKeyId", "arn:aws:kms:us-west-2:123456789012:alias/app-das", keyID, false, true},
		{"Mode", "ASYNC", "async", false, false},
		{"KmsKeyId", 1, keyArn, false, false},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, streamEquivalent(tt.path, tt.template, tt.aws), "%s %v %v", tt.path, tt.template, tt.aws)
		require.Equal(t, tt.recorded, sameAlias(tt.path, tt.template, tt.aws), "%s %v %v", tt.path, tt.template, tt.aws)
	}
}

// startedStream returns a handler whose fake has the cluster app-aurora with a started stream.
func startedStream(t *testing.T) (*ActivityStream, *fakeAPI) {
	store := awsfake.NewCloudControl()
	addCluster(store, "app-aurora")
	api := newFakeAPI(store)
	h := NewActivityStream(api)
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: stream})
	require.NoError(t, err)
	progress, err := h.Progress(t.Context(), native.RegionScope(region), clusterArn, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "starting", Waiting: "started"}, progress)
	progress, err = h.Progress(t.Context(), native.RegionScope(region), clusterArn, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	return h, api
}

func setCluster(api *fakeAPI, status string) {
	setStoreCluster(api.store, status)
}

func Test_ActivityStream_Reset(t *testing.T) {
	t.Run("stops the stream and waits until it is stopped", func(t *testing.T) {
		h, _ := startedStream(t)
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), clusterArn))
		progress, err := h.Progress(t.Context(), native.RegionScope(region), clusterArn, native.OperationDelete)
		require.NoError(t, err)
		require.Equal(t, native.Progress{State: "stopping", Waiting: "stopped"}, progress)
		_, err = h.Progress(t.Context(), native.RegionScope(region), clusterArn, native.OperationDelete)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.ErrorIs(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn), native.ErrNotFound, "a stopped stream is not found")
	})

	t.Run("a stream AWS is already stopping needs no call", func(t *testing.T) {
		h, api := startedStream(t)
		require.NoError(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn))
		api.errs["StopActivityStream"] = fmt.Errorf("unexpected call")
		require.NoError(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn))
	})

	t.Run("a cluster AWS is deleting stops its stream, so no call is needed", func(t *testing.T) {
		h, api := startedStream(t)
		setCluster(api, "deleting")
		api.errs["StopActivityStream"] = fmt.Errorf("unexpected call")
		require.NoError(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn))
		progress, err := h.Progress(t.Context(), native.RegionScope(region), clusterArn, native.OperationDelete)
		require.NoError(t, err)
		require.False(t, progress.Done, "the delete waits until the cluster is gone")
		api.store.Remove(clusterType, "app-aurora")
		_, err = h.Progress(t.Context(), native.RegionScope(region), clusterArn, native.OperationDelete)
		require.ErrorIs(t, err, native.ErrNotFound)
	})

	t.Run("a cluster that won't be available on its own fails the delete", func(t *testing.T) {
		h, api := startedStream(t)
		setCluster(api, "stopped")
		require.ErrorContains(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn), "InvalidDBClusterStateFault")
	})

	t.Run("a stop AWS rejects for a stop that started since the read succeeds", func(t *testing.T) {
		h, api := startedStream(t)
		api.errs["StopActivityStream"] = fault("InvalidDBClusterStateFault")
		s := api.store.Resource(activityStreamType, clusterArn)
		s["Status"] = "stopping"
		describe := h.api
		h.api = stopRace{API: describe, before: func() { api.store.Put(activityStreamType, clusterArn, s) }}
		require.NoError(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn))
	})

	t.Run("a retried stop whose check read is throttled has an unknown outcome", func(t *testing.T) {
		h, api := startedStream(t)
		api.errs["StopActivityStream"] = &retry.MaxAttemptsError{Attempt: 2, Err: fault("InvalidDBClusterStateFault")}
		h.api = throttledClusterReread{API: api, reads: new(int)}
		var failure *native.Failure
		require.ErrorAs(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn), &failure)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome, "an earlier attempt may have started the stop")
		require.True(t, failure.Throttled)
		require.Contains(t, failure.Message, "whether an earlier attempt started the stop")
	})

	t.Run("a cluster that is gone is not found", func(t *testing.T) {
		h, api := startedStream(t)
		api.store.Remove(clusterType, "app-aurora")
		require.ErrorIs(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn), native.ErrNotFound)
		_, err := h.Read(t.Context(), native.RegionScope(region), clusterArn)
		require.ErrorIs(t, err, native.ErrNotFound)
	})
}

// stopRace calls before ahead of StopActivityStream, as when another stop starts between the handler's read and its
// call.
type stopRace struct {
	API
	before func()
}

func (s stopRace) StopActivityStream(ctx context.Context, in *rds.StopActivityStreamInput, opts ...func(*rds.Options)) (*rds.StopActivityStreamOutput, error) {
	s.before()
	return s.API.StopActivityStream(ctx, in, opts...)
}

// throttledClusterReread throttles every read of the cluster after the handler's first.
type throttledClusterReread struct {
	API
	reads *int
}

func (d throttledClusterReread) DescribeDBClusters(ctx context.Context, in *rds.DescribeDBClustersInput, opts ...func(*rds.Options)) (*rds.DescribeDBClustersOutput, error) {
	*d.reads++
	if *d.reads > 1 {
		return nil, throttling()
	}
	return d.API.DescribeDBClusters(ctx, in, opts...)
}

func Test_ActivityStream_Progress(t *testing.T) {
	h, api := startedStream(t)
	stopped := api.store.Resource(activityStreamType, clusterArn)
	api.store.Remove(activityStreamType, clusterArn)
	_, err := h.Progress(t.Context(), native.RegionScope(region), clusterArn, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a stream that didn't start reads as absent, so the next deploy starts it")

	stopped["Status"] = "stopping"
	api.store.Put(activityStreamType, clusterArn, stopped)
	_, err = h.Progress(t.Context(), native.RegionScope(region), clusterArn, native.OperationUpdate)
	require.ErrorIs(t, err, native.ErrNotFound, "a stream something is stopping reads as absent")

	api.errs["DescribeDBClusters"] = fault("ThrottlingException")
	_, err = h.Progress(t.Context(), native.RegionScope(region), clusterArn, native.OperationCreate)
	require.ErrorContains(t, err, "ThrottlingException")
}

func Test_ActivityStream_CreateAndUpdate(t *testing.T) {
	store := awsfake.NewCloudControl()
	addCluster(store, "app-aurora")
	api := newFakeAPI(store)
	h := NewActivityStream(api)

	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(stream, map[string]any{"ResourceArn": arnPrefix + "db:app"})})
	require.Error(t, err, "a DB instance's ARN is rejected before any call")
	require.Zero(t, store.Count(activityStreamType))

	setCluster(api, "stopped")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: stream})
	require.ErrorContains(t, err, "InvalidDBClusterStateFault", "AWS's error reaches the user")

	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: clusterArn, Desired: stream}))
}

func Test_ActivityStream_List(t *testing.T) {
	h, api := startedStream(t)
	for i := range 120 {
		addCluster(api.store, fmt.Sprintf("other-%03d", i))
	}
	resources, err := h.List(t.Context(), native.RegionScope(region))
	require.NoError(t, err)
	require.Len(t, resources, 1, "only clusters with a started stream are listed")
	require.Equal(t, clusterArn, resources[0].Identifier)
	require.Equal(t, map[string]any{
		"ResourceArn":       clusterArn,
		"Mode":              "async",
		"KmsKeyId":          keyID,
		"KinesisStreamName": "aws-rds-das-cluster-" + resourceID("app-aurora"),
	}, resources[0].Properties)

	api.errs["DescribeDBClusters"] = fault("ThrottlingException")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "ThrottlingException")
}

// emptyDescribe returns no clusters, as for an identifier AWS doesn't match.
type emptyDescribe struct {
	API
}

func (emptyDescribe) DescribeDBClusters(context.Context, *rds.DescribeDBClustersInput, ...func(*rds.Options)) (*rds.DescribeDBClustersOutput, error) {
	return &rds.DescribeDBClustersOutput{}, nil
}

func Test_ActivityStream_ReadEdges(t *testing.T) {
	h, api := startedStream(t)
	require.Empty(t, streamProperties(&types.DBCluster{}), "fields AWS leaves empty are left out")

	h.api = emptyDescribe{API: api}
	_, err := h.Read(t.Context(), native.RegionScope(region), clusterArn)
	require.ErrorIs(t, err, native.ErrNotFound)

	h.api = stopRace{API: api, before: func() { api.store.Remove(clusterType, "app-aurora") }}
	api.errs["StopActivityStream"] = fault("InvalidDBClusterStateFault")
	require.ErrorIs(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn), native.ErrNotFound, "a cluster deleted since the read is not found")
}

// busyClusterStatuses are statuses of an Aurora cluster that become available again on their own, from "Viewing DB
// cluster status" in the Aurora User Guide, and one RDS may add later.
var busyClusterStatuses = []string{
	"backing-up", "backtracking", "creating", "failing-over", "maintenance", "migrating", "modifying", "preparing-data-migration",
	"promoting", "renaming", "resetting-master-credentials", "starting", "update-iam-db-auth", "upgrading", "a-status-added-later",
}

// unwaitedClusterStatuses are statuses of an Aurora cluster that don't become available without someone acting, or
// that can last more than a day while the cluster works, so AWS decides.
var unwaitedClusterStatuses = []string{
	"cloning-failed", "inaccessible-encryption-credentials", "inaccessible-encryption-credentials-recoverable",
	"incompatible-parameters", "migration-failed", "stopped", "stopping", "storage-optimization", "upgrade-failed",
}

func requireStreamNotReady(t *testing.T, err error, reason string) {
	t.Helper()
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, reason)
}

func requireStreamAWSError(t *testing.T, err error) {
	t.Helper()
	var notReady *native.NotReady
	require.False(t, errors.As(err, &notReady), "%v", err)
	require.ErrorContains(t, err, "InvalidDBClusterStateFault")
}

// streamCalls counts the stream calls that reach the API, and runs before, when set, ahead of each.
type streamCalls struct {
	API
	calls  *[]string
	before func()
}

func countStreamCalls(api API) (*streamCalls, *[]string) {
	calls := &[]string{}
	return &streamCalls{API: api, calls: calls}, calls
}

func (c *streamCalls) StartActivityStream(ctx context.Context, in *rds.StartActivityStreamInput, opts ...func(*rds.Options)) (*rds.StartActivityStreamOutput, error) {
	*c.calls = append(*c.calls, "StartActivityStream")
	if c.before != nil {
		c.before()
	}
	return c.API.StartActivityStream(ctx, in, opts...)
}

func (c *streamCalls) StopActivityStream(ctx context.Context, in *rds.StopActivityStreamInput, opts ...func(*rds.Options)) (*rds.StopActivityStreamOutput, error) {
	*c.calls = append(*c.calls, "StopActivityStream")
	if c.before != nil {
		c.before()
	}
	return c.API.StopActivityStream(ctx, in, opts...)
}

// newStreamCluster returns a handler whose fake has the cluster app-aurora without a stream.
func newStreamCluster() (*ActivityStream, *fakeAPI) {
	store := awsfake.NewCloudControl()
	addCluster(store, "app-aurora")
	api := newFakeAPI(store)
	return NewActivityStream(api), api
}

func createStream(t *testing.T, h *ActivityStream) (string, error) {
	return h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: stream})
}

func Test_ActivityStream_ReadyTimeout(t *testing.T) {
	require.Equal(t, readyTimeout, NewActivityStream(nil).Options().ReadyTimeout, "a start or stop while the cluster is busy waits")
}

// Test_ActivityStream_Busy checks that a start or stop of the stream while its Aurora cluster is busy, or while the
// stream is still stopping or starting, waits (native.NotReady) without a call to AWS, and that a cluster that won't
// become available on its own, or a call AWS may have taken, keeps AWS's error.
func Test_ActivityStream_Busy(t *testing.T) {
	for _, status := range busyClusterStatuses {
		t.Run("a cluster that is "+status+" waits and AWS gets no call", func(t *testing.T) {
			h, api := startedStream(t)
			counted, calls := countStreamCalls(api)
			h.api = counted
			setCluster(api, status)
			requireStreamNotReady(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn), `the Aurora DB cluster "app-aurora" is `+status)

			h, api = newStreamCluster()
			h.api = counted
			counted.API = api
			setCluster(api, status)
			id, err := createStream(t, h)
			requireStreamNotReady(t, err, `the Aurora DB cluster "app-aurora" is `+status)
			require.Empty(t, id)
			require.Empty(t, *calls)
		})
	}

	for _, status := range unwaitedClusterStatuses {
		t.Run("a cluster that is "+status+" keeps AWS's error", func(t *testing.T) {
			h, api := startedStream(t)
			setCluster(api, status)
			requireStreamAWSError(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn))

			h, api = newStreamCluster()
			setCluster(api, status)
			_, err := createStream(t, h)
			requireStreamAWSError(t, err)
		})
	}

	t.Run("a stream that is starting waits for the stop", func(t *testing.T) {
		h, api := newStreamCluster()
		free := api.holdStream(clusterArn, types.ActivityStreamStatusStarting)
		requireStreamNotReady(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn), `the activity stream of the Aurora DB cluster "app-aurora" is starting, and RDS stops it only once that finishes`)
		free()
		_, err := h.Read(t.Context(), native.RegionScope(region), clusterArn)
		require.NoError(t, err)
		require.NoError(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn), "the stream started, so the stop goes ahead")
	})

	t.Run("a stream that is stopping waits for the start", func(t *testing.T) {
		h, api := startedStream(t)
		require.NoError(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn))
		free := api.holdStream(clusterArn, types.ActivityStreamStatusStopping)
		_, err := createStream(t, h)
		requireStreamNotReady(t, err, `the activity stream of the Aurora DB cluster "app-aurora" is stopping, and RDS starts it only once that finishes`)
		free()
		_, err = h.Read(t.Context(), native.RegionScope(region), clusterArn)
		require.ErrorIs(t, err, native.ErrNotFound, "the stream stopped")
		_, err = createStream(t, h)
		require.NoError(t, err, "the stream stopped, so the start goes ahead")
	})

	t.Run("a cluster that becomes busy between the read and the call waits", func(t *testing.T) {
		h, api := startedStream(t)
		counted, calls := countStreamCalls(api)
		counted.before = func() { setCluster(api, "backing-up") }
		h.api = counted
		requireStreamNotReady(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn), "is backing-up")
		require.Equal(t, []string{"StopActivityStream"}, *calls, "AWS rejected the stop")

		h, api = newStreamCluster()
		counted.API, counted.before = api, func() { setCluster(api, "backing-up") }
		h.api = counted
		id, err := createStream(t, h)
		requireStreamNotReady(t, err, "is backing-up")
		require.Empty(t, id)
		require.Equal(t, []string{"StopActivityStream", "StartActivityStream"}, *calls, "AWS rejected the start")
	})

	t.Run("a retried call AWS rejects keeps its error", func(t *testing.T) {
		h, api := startedStream(t)
		setCluster(api, "available")
		api.errs["StopActivityStream"] = &retry.MaxAttemptsError{Attempt: 2, Err: fault("InvalidDBClusterStateFault")}
		counted, _ := countStreamCalls(api)
		counted.before = func() { setCluster(api, "modifying") }
		h.api = counted
		requireStreamAWSError(t, h.Reset(t.Context(), native.RegionScope(region), clusterArn))

		h, api = newStreamCluster()
		api.errs["StartActivityStream"] = &retry.MaxAttemptsError{Attempt: 2, Err: fault("InvalidDBClusterStateFault")}
		counted.API, counted.before = api, func() { setCluster(api, "modifying") }
		h.api = counted
		_, err := createStream(t, h)
		requireStreamAWSError(t, err)
	})

	t.Run("a failed read before the start sends it, so AWS decides", func(t *testing.T) {
		h, api := newStreamCluster()
		h.api = throttledClusterRead{API: api, reads: new(int), throttle: func(n int) bool { return n == 1 }}
		_, err := createStream(t, h)
		require.NoError(t, err)
	})

	t.Run("a failed read after AWS rejects the start keeps AWS's error", func(t *testing.T) {
		h, api := newStreamCluster()
		counted, _ := countStreamCalls(api)
		counted.before = func() { setCluster(api, "backing-up") }
		h.api = throttledClusterRead{API: counted, reads: new(int), throttle: func(n int) bool { return n > 1 }}
		_, err := createStream(t, h)
		requireStreamAWSError(t, err)
	})
}

// throttledClusterRead throttles the reads of the cluster that throttle picks, by their number from 1.
type throttledClusterRead struct {
	API
	reads    *int
	throttle func(n int) bool
}

func (d throttledClusterRead) DescribeDBClusters(ctx context.Context, in *rds.DescribeDBClustersInput, opts ...func(*rds.Options)) (*rds.DescribeDBClustersOutput, error) {
	*d.reads++
	if d.throttle(*d.reads) {
		return nil, throttling()
	}
	return d.API.DescribeDBClusters(ctx, in, opts...)
}

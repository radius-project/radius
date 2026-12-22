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
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/neptune"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// busyClusterStatuses are other statuses of a cluster that become available again on its own, from the RDS family's
// cluster status list, and one Neptune may add later. The fake rejects endpoint calls in them, because no run showed
// Neptune taking one.
var busyClusterStatuses = []string{"failing-over", "maintenance", "rebooting", "upgrading", "a-status-added-later"}

// unwaitedClusterStatuses are statuses of a cluster that don't become available without someone acting, or that can
// last more than a day while the cluster works, so AWS decides.
var unwaitedClusterStatuses = []string{"stopped", "stopping", "failed", "upgrade-failed", "inaccessible-encryption-credentials", "incompatible-parameters", "storage-optimization"}

func requireNotReady(t *testing.T, err error, reason string) {
	t.Helper()
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, reason)
}

func requireNotNotReady(t *testing.T, err error) {
	t.Helper()
	var notReady *native.NotReady
	require.Error(t, err)
	require.False(t, errors.As(err, &notReady), "%v", err)
}

// retriedFault returns Neptune's error code after the SDK sent the call three times (see awsapi.Retried).
func retriedFault(code string) error {
	return &retry.MaxAttemptsError{Attempt: 3, Err: fault(code)}
}

// requireAWSError requires AWS's error with the code, not NotReady.
func requireAWSError(t *testing.T, err error, code string) {
	t.Helper()
	requireNotNotReady(t, err)
	require.ErrorContains(t, err, code)
}

// recordCalls records the name of each call that changes AWS.
func recordCalls(api *fakeAPI) *[]string {
	calls := &[]string{}
	api.before = func(call string) { *calls = append(*calls, call) }
	return calls
}

// busyBefore makes the cluster graph read as maintenance when call reaches AWS, as maintenance that starts between the
// handler's read and its call, and records the calls.
func busyBefore(api *fakeAPI, call string) *[]string {
	calls := &[]string{}
	api.before = func(c string) {
		*calls = append(*calls, c)
		if c == call {
			api.clusterStatus["graph"] = "maintenance"
		}
	}
	return calls
}

// modifyType changes the endpoint reads to ANY, and the tags too when withTags is true.
func modifyType(t *testing.T, h *ClusterEndpoint, withTags bool) error {
	desired := with(endpoint, map[string]any{"EndpointType": "ANY"})
	patch := jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/EndpointType", Value: "ANY"}}
	if withTags {
		desired["Tags"] = tags("team", "b")
		patch = append(patch, jsondiff.Operation{Type: jsondiff.OperationReplace, Path: "/Tags", Value: desired["Tags"]})
	}
	return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "reads", Current: endpoint, Desired: desired, Patch: patch})
}

// retag changes only the endpoint's tags.
func retag(t *testing.T, h *ClusterEndpoint) error {
	desired := with(endpoint, map[string]any{"Tags": tags("team", "b")})
	return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "reads", Current: endpoint, Desired: desired, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationReplace, Path: "/Tags", Value: desired["Tags"]},
	}})
}

func Test_Options_ReadyTimeout(t *testing.T) {
	require.Equal(t, readyTimeout, NewClusterEndpoint(nil).Options().ReadyTimeout, "a call while the endpoint or its cluster is busy waits")
}

// Test_BusyCluster checks that the handler sends a create, update, or delete of an endpoint whose cluster is busy, so
// Neptune decides: it takes them while the cluster is backing-up or modifying, and when it rejects one for the cluster's
// state, the call waits (native.NotReady). A cluster that won't become available on its own keeps AWS's error.
func Test_BusyCluster(t *testing.T) {
	for _, status := range takenClusterStates {
		t.Run("a cluster that is "+status+" takes the calls", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			api.clusterStatus["graph"] = status
			calls := recordCalls(api)

			_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
			require.NoError(t, err)
			require.NoError(t, modifyType(t, h, true))
			for range 2 {
				_, err = h.Read(t.Context(), native.RegionScope(region), "reads")
				require.NoError(t, err)
			}
			require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), "reads"))
			require.Equal(t, []string{"CreateDBClusterEndpoint", "AddTagsToResource", "RemoveTagsFromResource", "ModifyDBClusterEndpoint", "DeleteDBClusterEndpoint"}, *calls)
		})
	}

	for _, status := range busyClusterStatuses {
		t.Run("a cluster that is "+status+" waits once Neptune rejects the call", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			api.clusterStatus["graph"] = status
			calls := recordCalls(api)

			id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
			requireNotReady(t, err, `the Neptune cluster "graph" is `+status)
			require.Empty(t, id, "AWS made nothing")
			requireNotReady(t, modifyType(t, h, false), `the Neptune cluster "graph" is `+status)
			requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), "reads"), `the Neptune cluster "graph" is `+status)
			require.Equal(t, []string{"CreateDBClusterEndpoint", "ModifyDBClusterEndpoint", "DeleteDBClusterEndpoint"}, *calls, "Neptune rejected each call")

			// Tags go before the modify, so the update waits before any call.
			*calls = nil
			requireNotReady(t, modifyType(t, h, true), `the Neptune cluster "graph" is `+status)
			require.Empty(t, *calls, "the tags don't change before the modify waits")
		})
	}

	for _, status := range unwaitedClusterStatuses {
		t.Run("a cluster that is "+status+" keeps AWS's error", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			api.clusterStatus["graph"] = status

			_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
			requireAWSError(t, err, "InvalidDBClusterStateFault")
			requireAWSError(t, modifyType(t, h, false), "InvalidDBClusterStateFault")
			requireAWSError(t, h.Delete(t.Context(), native.RegionScope(region), "reads"), "InvalidDBClusterStateFault")
		})
	}

	t.Run("a tag-only update of an endpoint whose cluster is busy is sent", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		api.clusterStatus["graph"] = "maintenance"
		calls := recordCalls(api)
		require.NoError(t, retag(t, h))
		require.Equal(t, []string{"AddTagsToResource", "RemoveTagsFromResource"}, *calls)
	})
}

// Test_BusyEndpoint checks that an update or delete of an endpoint that is creating or modifying, such as after a
// change made outside Radius, waits without a call to AWS, and that an inactive endpoint isn't waited for.
func Test_BusyEndpoint(t *testing.T) {
	for _, status := range []string{"creating", "modifying", "a-status-added-later"} {
		t.Run("an endpoint that is "+status+" waits and AWS gets no call", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			api.held["reads"] = status
			calls := recordCalls(api)

			requireNotReady(t, modifyType(t, h, false), `the Neptune custom endpoint "reads" is `+status)
			requireNotReady(t, retag(t, h), `the Neptune custom endpoint "reads" is `+status)
			requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), "reads"), `the Neptune custom endpoint "reads" is `+status)
			require.Empty(t, *calls)
		})
	}

	t.Run("an inactive endpoint keeps AWS's error", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		api.held["reads"] = "inactive"
		requireAWSError(t, h.Delete(t.Context(), native.RegionScope(region), "reads"), "InvalidDBClusterEndpointStateFault")
	})

	t.Run("the busy endpoint is deleted once it is free", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		free := api.hold(false, "reads", "modifying")
		requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), "reads"), "is modifying")
		free()
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), "reads"))
	})
}

// Test_BusyAfterRead checks that a cluster or endpoint that becomes busy between the handler's read and its call makes
// the call wait after AWS rejects it, as long as the SDK sent it once and nothing changed before it.
func Test_BusyAfterRead(t *testing.T) {
	t.Run("a create waits", func(t *testing.T) {
		h, api := newHandler()
		calls := busyBefore(api, "CreateDBClusterEndpoint")
		id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: endpoint})
		requireNotReady(t, err, `the Neptune cluster "graph" is maintenance`)
		require.Empty(t, id, "AWS made nothing")
		require.Equal(t, []string{"CreateDBClusterEndpoint"}, *calls, "AWS rejected the create")
	})

	for _, call := range []string{"ModifyDBClusterEndpoint", "DeleteDBClusterEndpoint"} {
		t.Run("a "+call+" waits", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			calls := busyBefore(api, call)
			if call == "ModifyDBClusterEndpoint" {
				requireNotReady(t, modifyType(t, h, false), "is maintenance")
			} else {
				requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), "reads"), "is maintenance")
			}
			require.Equal(t, []string{call}, *calls, "AWS rejected the call")
		})
	}

	t.Run("a tag call the endpoint's modify rejects waits", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		api.before = func(call string) {
			if call == "AddTagsToResource" {
				api.held["reads"] = "modifying"
			}
		}
		requireNotReady(t, retag(t, h), `the Neptune custom endpoint "reads" is modifying`)
	})

	t.Run("a modify after the tags changed fails instead of waiting", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		busyBefore(api, "ModifyDBClusterEndpoint")
		err := modifyType(t, h, true)
		requireNotNotReady(t, err)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomePartial, failure.Outcome, "AWS changed the tags")
	})

	t.Run("a retried call AWS rejects keeps its error", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		for _, call := range []string{"CreateDBClusterEndpoint", "ModifyDBClusterEndpoint", "DeleteDBClusterEndpoint"} {
			api.errs[call] = retriedFault("InvalidDBClusterStateFault")
		}
		busyBefore(api, "ModifyDBClusterEndpoint")
		requireAWSError(t, modifyType(t, h, false), "InvalidDBClusterStateFault")

		delete(api.clusterStatus, "graph")
		busyBefore(api, "DeleteDBClusterEndpoint")
		requireAWSError(t, h.Delete(t.Context(), native.RegionScope(region), "reads"), "InvalidDBClusterStateFault")

		delete(api.clusterStatus, "graph")
		busyBefore(api, "CreateDBClusterEndpoint")
		id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
		requireAWSError(t, err, "InvalidDBClusterStateFault")
		require.Equal(t, "other", id, "an earlier attempt may have made the endpoint")
	})

	t.Run("a failed read after AWS's rejection keeps AWS's error", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		failing := &failingClusterRead{fakeAPI: api}
		h = NewClusterEndpoint(failing)
		api.before = func(call string) {
			api.clusterStatus["graph"] = "maintenance"
			failing.fail = true
		}
		requireAWSError(t, modifyType(t, h, false), "InvalidDBClusterStateFault")

		failing.fail = false
		delete(api.clusterStatus, "graph")
		id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
		requireAWSError(t, err, "InvalidDBClusterStateFault")
		require.Equal(t, "other", id)
	})
}

// failingClusterRead is a Neptune API whose cluster reads fail once fail is set.
type failingClusterRead struct {
	*fakeAPI
	fail bool
}

func (f *failingClusterRead) DescribeDBClusters(ctx context.Context, in *neptune.DescribeDBClustersInput, opts ...func(*neptune.Options)) (*neptune.DescribeDBClustersOutput, error) {
	if f.fail {
		return nil, fault("ThrottlingException")
	}
	return f.fakeAPI.DescribeDBClusters(ctx, in, opts...)
}

// Test_DeleteRetriedRereadFails checks that a delete Neptune rejected for the endpoint's or cluster's state after the
// SDK retried it is an unknown outcome when the read that would show whether an earlier attempt started it fails,
// while one the SDK sent once keeps the read's error.
func Test_DeleteRetriedRereadFails(t *testing.T) {
	for _, code := range invalidState {
		h, api := newHandler()
		created(t, h, endpoint)
		api.errs["DeleteDBClusterEndpoint"] = retriedFault(code)
		api.before = func(call string) {
			if call == "DeleteDBClusterEndpoint" {
				api.errs["DescribeDBClusterEndpoints"] = fault("AccessDenied")
			}
		}
		var failure *native.Failure
		require.ErrorAs(t, h.Delete(t.Context(), native.RegionScope(region), "reads"), &failure, code)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome, code)
		require.Contains(t, failure.Message, "whether an earlier attempt started the delete")

		delete(api.errs, "DescribeDBClusterEndpoints")
		api.errs["DeleteDBClusterEndpoint"] = fault(code)
		requireAWSError(t, h.Delete(t.Context(), native.RegionScope(region), "reads"), "AccessDenied")
	}
}

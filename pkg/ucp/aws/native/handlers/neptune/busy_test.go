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

// busyClusterStatuses are statuses of a cluster that become available again on its own, from the RDS family's cluster
// status list, and one Neptune may add later.
var busyClusterStatuses = []string{"backing-up", "failing-over", "maintenance", "modifying", "rebooting", "upgrading", "a-status-added-later"}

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

// busyBefore makes the cluster graph read as backing-up when call reaches AWS, as a backup that starts between the
// handler's read and its call, and records the calls.
func busyBefore(api *fakeAPI, call string) *[]string {
	calls := &[]string{}
	api.before = func(c string) {
		*calls = append(*calls, c)
		if c == call {
			api.clusterStatus["graph"] = "backing-up"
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
	return h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: "reads", Current: endpoint, Desired: desired, Patch: patch})
}

// retag changes only the endpoint's tags.
func retag(t *testing.T, h *ClusterEndpoint) error {
	desired := with(endpoint, map[string]any{"Tags": tags("team", "b")})
	return h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: "reads", Current: endpoint, Desired: desired, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationReplace, Path: "/Tags", Value: desired["Tags"]},
	}})
}

func Test_Options_ReadyTimeout(t *testing.T) {
	require.Equal(t, readyTimeout, NewClusterEndpoint(nil).Options().ReadyTimeout, "a call while the endpoint or its cluster is busy waits")
}

// Test_BusyCluster checks that a create, update, or delete of an endpoint whose cluster is busy waits (native.NotReady)
// without a call to AWS, and that a cluster that won't become available on its own keeps AWS's error.
func Test_BusyCluster(t *testing.T) {
	for _, status := range busyClusterStatuses {
		t.Run("a cluster that is "+status+" waits and AWS gets no call", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			api.clusterStatus["graph"] = status
			calls := recordCalls(api)

			id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
			requireNotReady(t, err, `the Neptune cluster "graph" is `+status)
			require.Empty(t, id, "AWS made nothing")
			requireNotReady(t, modifyType(t, h, true), `the Neptune cluster "graph" is `+status)
			requireNotReady(t, h.Delete(t.Context(), region, "reads"), `the Neptune cluster "graph" is `+status)
			require.Empty(t, *calls, "the tags don't change before the modify waits")
		})
	}

	for _, status := range unwaitedClusterStatuses {
		t.Run("a cluster that is "+status+" keeps AWS's error", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			api.clusterStatus["graph"] = status

			_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
			requireAWSError(t, err, "InvalidDBClusterStateFault")
			requireAWSError(t, modifyType(t, h, false), "InvalidDBClusterStateFault")
			requireAWSError(t, h.Delete(t.Context(), region, "reads"), "InvalidDBClusterStateFault")
		})
	}

	t.Run("a tag-only update of an endpoint whose cluster is busy is sent", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		api.clusterStatus["graph"] = "backing-up"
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
			requireNotReady(t, h.Delete(t.Context(), region, "reads"), `the Neptune custom endpoint "reads" is `+status)
			require.Empty(t, *calls)
		})
	}

	t.Run("an inactive endpoint keeps AWS's error", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		api.held["reads"] = "inactive"
		requireAWSError(t, h.Delete(t.Context(), region, "reads"), "InvalidDBClusterEndpointStateFault")
	})

	t.Run("the busy endpoint is deleted once it is free", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		free := api.hold(api.held, "reads", "modifying")
		requireNotReady(t, h.Delete(t.Context(), region, "reads"), "is modifying")
		free()
		require.NoError(t, h.Delete(t.Context(), region, "reads"))
	})
}

// Test_BusyAfterRead checks that a cluster or endpoint that becomes busy between the handler's read and its call makes
// the call wait after AWS rejects it, as long as the SDK sent it once and nothing changed before it.
func Test_BusyAfterRead(t *testing.T) {
	t.Run("a create waits", func(t *testing.T) {
		h, api := newHandler()
		calls := busyBefore(api, "CreateDBClusterEndpoint")
		id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: endpoint})
		requireNotReady(t, err, `the Neptune cluster "graph" is backing-up`)
		require.Empty(t, id, "AWS made nothing")
		require.Equal(t, []string{"CreateDBClusterEndpoint"}, *calls, "AWS rejected the create")
	})

	for _, call := range []string{"ModifyDBClusterEndpoint", "DeleteDBClusterEndpoint"} {
		t.Run("a "+call+" waits", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			calls := busyBefore(api, call)
			if call == "ModifyDBClusterEndpoint" {
				requireNotReady(t, modifyType(t, h, false), "is backing-up")
			} else {
				requireNotReady(t, h.Delete(t.Context(), region, "reads"), "is backing-up")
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
		requireAWSError(t, h.Delete(t.Context(), region, "reads"), "InvalidDBClusterStateFault")

		delete(api.clusterStatus, "graph")
		busyBefore(api, "CreateDBClusterEndpoint")
		id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
		requireAWSError(t, err, "InvalidDBClusterStateFault")
		require.Equal(t, "other", id, "an earlier attempt may have made the endpoint")
	})

	t.Run("a failed read after AWS's rejection keeps AWS's error", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		failing := &failingClusterRead{fakeAPI: api}
		h = NewClusterEndpoint(failing)
		api.before = func(call string) {
			api.clusterStatus["graph"] = "backing-up"
			failing.fail = true
		}
		requireAWSError(t, modifyType(t, h, false), "InvalidDBClusterStateFault")

		failing.fail = false
		delete(api.clusterStatus, "graph")
		id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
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
		require.ErrorAs(t, h.Delete(t.Context(), region, "reads"), &failure, code)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome, code)
		require.Contains(t, failure.Message, "whether an earlier attempt started the delete")

		delete(api.errs, "DescribeDBClusterEndpoints")
		api.errs["DeleteDBClusterEndpoint"] = fault(code)
		requireAWSError(t, h.Delete(t.Context(), region, "reads"), "AccessDenied")
	}
}

// busyMemberStatuses are statuses of a DB instance that become available again on its own, such as one the template
// creates alongside the endpoint, and one Neptune may add later.
var busyMemberStatuses = []string{"creating", "backing-up", "rebooting", "modifying", "upgrading", "a-status-added-later"}

// unwaitedMemberStatuses are statuses of a DB instance that don't become available without someone acting, or in which
// AWS decides.
var unwaitedMemberStatuses = []string{"stopped", "stopping", "failed", "storage-full", "incompatible-parameters", "inaccessible-encryption-credentials", "insufficient-capacity", "storage-optimization"}

// setMembers changes the endpoint reads to the static members, and the tags too when withTags is true.
func setMembers(t *testing.T, h *ClusterEndpoint, withTags bool, members ...any) error {
	desired := with(endpoint, map[string]any{"StaticMembers": members})
	patch := jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/StaticMembers", Value: members}}
	if withTags {
		desired["Tags"] = tags("team", "b")
		patch = append(patch, jsondiff.Operation{Type: jsondiff.OperationReplace, Path: "/Tags", Value: desired["Tags"]})
	}
	return h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: "reads", Current: endpoint, Desired: desired, Patch: patch})
}

// Test_BusyMember checks that a create or update that sends a member instance that is busy waits (native.NotReady)
// without a call that changes AWS, and that one that won't become available on its own keeps AWS's error.
func Test_BusyMember(t *testing.T) {
	for _, status := range busyMemberStatuses {
		t.Run("a member that is "+status+" waits and AWS gets no call", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			api.instanceStatus["graph-3"] = status
			calls := recordCalls(api)

			id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{
				"DBClusterEndpointIdentifier": "other", "DBClusterIdentifier": "Graph", "StaticMembers": []any{"graph-1", "Graph-3"},
			})})
			requireNotReady(t, err, `the Neptune DB instance "graph-3" is `+status)
			require.Empty(t, id, "AWS made nothing")
			requireNotReady(t, setMembers(t, h, true, "graph-3"), `the Neptune DB instance "graph-3" is `+status)
			err = h.Update(t.Context(), native.UpdateRequest{
				Region: region, Identifier: "reads", Current: endpoint,
				Desired: with(endpoint, map[string]any{"StaticMembers": nil, "ExcludedMembers": []any{"graph-3"}}),
				Patch: jsondiff.Patch{
					{Type: jsondiff.OperationRemove, Path: "/StaticMembers"},
					{Type: jsondiff.OperationAdd, Path: "/ExcludedMembers", Value: []any{"graph-3"}},
				},
			})
			requireNotReady(t, err, `the Neptune DB instance "graph-3" is `+status)
			require.Empty(t, *calls, "the tags don't change before the modify waits")
		})
	}

	for _, status := range unwaitedMemberStatuses {
		t.Run("a member that is "+status+" keeps AWS's error", func(t *testing.T) {
			h, api := newHandler()
			created(t, h, endpoint)
			api.instanceStatus["graph-3"] = status
			_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{
				"DBClusterEndpointIdentifier": "other", "StaticMembers": []any{"graph-3"},
			})})
			requireAWSError(t, err, "InvalidDBInstanceState")
			requireAWSError(t, setMembers(t, h, false, "graph-3"), "InvalidDBInstanceState")
		})
	}

	t.Run("a busy instance that isn't sent as a member is no reason to wait", func(t *testing.T) {
		h, api := newHandler()
		api.instanceStatus["graph-3"] = "rebooting"
		created(t, h, endpoint)
		require.NoError(t, modifyType(t, h, true), "the modify sends no members")

		h, api = newHandler()
		api.instanceStatus["graph-3"] = "rebooting"
		created(t, h, endpoint)
		require.NoError(t, setMembers(t, h, false, "graph-2"))
	})

	t.Run("a failed read of the instances sends the call, so AWS decides", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		api.errs["DescribeDBInstances"] = fault("AccessDenied")
		require.NoError(t, setMembers(t, h, false, "graph-3"))
		api.instanceStatus["graph-1"] = "rebooting"
		_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{"DBClusterEndpointIdentifier": "other"})})
		requireAWSError(t, err, "InvalidDBInstanceState")
	})
}

// Test_BusyMemberAfterRead checks that a member instance that becomes busy between the handler's read and its call makes
// the call wait after AWS rejects it, as long as the SDK sent it once and nothing changed before it.
func Test_BusyMemberAfterRead(t *testing.T) {
	rebootBefore := func(api *fakeAPI, call string) {
		api.before = func(c string) {
			if c == call {
				api.instanceStatus["graph-3"] = "rebooting"
			}
		}
	}

	t.Run("a create waits", func(t *testing.T) {
		h, api := newHandler()
		rebootBefore(api, "CreateDBClusterEndpoint")
		id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{"StaticMembers": []any{"graph-3"}})})
		requireNotReady(t, err, `the Neptune DB instance "graph-3" is rebooting`)
		require.Empty(t, id, "AWS made nothing")
	})

	t.Run("a modify waits", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		rebootBefore(api, "ModifyDBClusterEndpoint")
		requireNotReady(t, setMembers(t, h, false, "graph-3"), `the Neptune DB instance "graph-3" is rebooting`)
	})

	t.Run("a modify after the tags changed fails instead of waiting", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		rebootBefore(api, "ModifyDBClusterEndpoint")
		err := setMembers(t, h, true, "graph-3")
		requireAWSError(t, err, "InvalidDBInstanceState")
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomePartial, failure.Outcome, "AWS changed the tags")
	})

	t.Run("a retried call AWS rejects keeps its error", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		api.errs["ModifyDBClusterEndpoint"] = retriedFault("InvalidDBInstanceState")
		rebootBefore(api, "ModifyDBClusterEndpoint")
		requireAWSError(t, setMembers(t, h, false, "graph-3"), "InvalidDBInstanceState")

		delete(api.instanceStatus, "graph-3")
		api.errs["CreateDBClusterEndpoint"] = retriedFault("InvalidDBInstanceState")
		rebootBefore(api, "CreateDBClusterEndpoint")
		_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{
			"DBClusterEndpointIdentifier": "other", "StaticMembers": []any{"graph-3"},
		})})
		requireAWSError(t, err, "InvalidDBInstanceState")
	})

	t.Run("a failed read after AWS's rejection keeps AWS's error", func(t *testing.T) {
		h, api := newHandler()
		created(t, h, endpoint)
		failing := &failingInstanceRead{fakeAPI: api, from: 2}
		h = NewClusterEndpoint(failing)
		rebootBefore(api, "ModifyDBClusterEndpoint")
		requireAWSError(t, setMembers(t, h, false, "graph-3"), "InvalidDBInstanceState")

		delete(api.instanceStatus, "graph-3")
		failing.reads = 0
		rebootBefore(api, "CreateDBClusterEndpoint")
		_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(endpoint, map[string]any{
			"DBClusterEndpointIdentifier": "other", "StaticMembers": []any{"graph-3"},
		})})
		requireAWSError(t, err, "InvalidDBInstanceState")
	})
}

// failingInstanceRead is a Neptune API whose reads of DB instances fail from the from-th read on, counting from 1, and
// read as available before it.
type failingInstanceRead struct {
	*fakeAPI
	from  int
	reads int
}

func (f *failingInstanceRead) DescribeDBInstances(ctx context.Context, in *neptune.DescribeDBInstancesInput, opts ...func(*neptune.Options)) (*neptune.DescribeDBInstancesOutput, error) {
	f.reads++
	if f.reads >= f.from {
		return nil, fault("ThrottlingException")
	}
	return &neptune.DescribeDBInstancesOutput{}, nil
}

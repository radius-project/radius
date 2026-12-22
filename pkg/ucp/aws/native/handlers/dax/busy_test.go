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

package dax

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

func requireNotReady(t *testing.T, err error, reason string) {
	t.Helper()
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, reason)
}

// requireStateFault requires DAX's InvalidClusterStateFault, not NotReady.
func requireStateFault(t *testing.T, err error) {
	t.Helper()
	var notReady *native.NotReady
	require.False(t, errors.As(err, &notReady), "%v", err)
	require.ErrorContains(t, err, "InvalidClusterStateFault")
}

// retriedFault returns DAX's error code after the SDK sent the call three times (see awsapi.Retried).
func retriedFault(code string) error {
	return &retry.MaxAttemptsError{Attempt: 3, Err: fault(code)}
}

// describe changes the cluster's description, and its tags too when withTags is true.
func describe(t *testing.T, h *Cluster, identifier string, withTags bool) error {
	desired := with(cluster, map[string]any{"Description": "new"})
	patch := jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/Description", Value: "new"}}
	if withTags {
		desired["Tags"] = map[string]any{"team": "b"}
		patch = append(patch, jsondiff.Operation{Type: jsondiff.OperationReplace, Path: "/Tags", Value: desired["Tags"]})
	}
	return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: identifier, Current: cluster, Desired: desired, Patch: patch})
}

func newDeployed(t *testing.T) (*Cluster, *fakeAPI, string) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewCluster(api)
	identifier := deploy(t, h, cluster)
	api.calls = nil
	return h, api, identifier
}

func Test_Options_ReadyTimeout(t *testing.T) {
	require.Equal(t, readyTimeout, NewCluster(nil).Options().ReadyTimeout, "an update or delete of a busy cluster waits")
}

// Test_Busy checks that DAX's rule that it changes or deletes a cluster only while it is available makes an update or
// delete of a busy cluster wait (native.NotReady) without changing AWS, and that a call AWS may have taken keeps AWS's
// error.
func Test_Busy(t *testing.T) {
	for _, status := range []string{"creating", "modifying", "a-status-added-later"} {
		t.Run("a cluster that is "+status+" waits", func(t *testing.T) {
			h, api, identifier := newDeployed(t)
			api.held[identifier] = status

			requireNotReady(t, describe(t, h, identifier, true), `the DAX cluster "app-dax" is `+status)
			require.Equal(t, []string{"DescribeClusters"}, api.calls, "the update sends nothing")

			requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), identifier), `the DAX cluster "app-dax" is `+status)
			require.NotNil(t, api.store.Resource(clusterType, identifier), "AWS rejected the delete")
		})
	}

	t.Run("the busy cluster is deleted once it is free", func(t *testing.T) {
		h, api, identifier := newDeployed(t)
		free := api.hold(identifier, "modifying")
		requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), identifier), "is modifying")
		free()
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), identifier))
		progress, err := h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationDelete)
		require.NoError(t, err)
		require.Equal(t, "deleting", progress.State)
	})

	t.Run("a cluster that becomes busy between the read and the update waits", func(t *testing.T) {
		h, api, identifier := newDeployed(t)
		api.before = func(call string) {
			if call == "UpdateCluster" {
				api.held[identifier] = "modifying"
			}
		}
		requireNotReady(t, describe(t, h, identifier, false), "is modifying")
		require.Contains(t, api.calls, "UpdateCluster", "AWS rejected the update")
	})

	t.Run("an update after the tags changed fails instead of waiting", func(t *testing.T) {
		h, api, identifier := newDeployed(t)
		api.before = func(call string) {
			if call == "UpdateCluster" {
				api.held[identifier] = "modifying"
			}
		}
		err := describe(t, h, identifier, true)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomePartial, failure.Outcome, "AWS changed the tags")
	})

	t.Run("a retried call AWS rejects keeps its error", func(t *testing.T) {
		h, api, identifier := newDeployed(t)
		api.errs["UpdateCluster"] = retriedFault("InvalidClusterStateFault")
		api.errs["DeleteCluster"] = retriedFault("InvalidClusterStateFault")
		api.before = func(call string) {
			if call == "UpdateCluster" || call == "DeleteCluster" {
				api.held[identifier] = "modifying"
			}
		}
		requireStateFault(t, describe(t, h, identifier, false))
		delete(api.held, identifier)
		requireStateFault(t, h.Delete(t.Context(), native.RegionScope(region), identifier))
	})

	t.Run("a tag change of a deleting cluster fails without waiting", func(t *testing.T) {
		h, api, identifier := newDeployed(t)
		api.held[identifier] = "deleting"
		desired := with(cluster, map[string]any{"Tags": map[string]any{"team": "b"}})
		err := h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: identifier, Current: cluster, Desired: desired, Patch: jsondiff.Patch{
			{Type: jsondiff.OperationReplace, Path: "/Tags", Value: desired["Tags"]},
		}})
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.Contains(t, failure.Message, "this cluster is deleting")
	})

	t.Run("an update AWS rejects while the cluster reads available keeps AWS's error", func(t *testing.T) {
		h, api, identifier := newDeployed(t)
		api.errs["UpdateCluster"] = fault("InvalidClusterStateFault")
		requireStateFault(t, describe(t, h, identifier, false))
	})

	t.Run("a failed read after AWS rejects the update keeps AWS's error", func(t *testing.T) {
		h, api, identifier := newDeployed(t)
		api.before = func(call string) {
			if call == "UpdateCluster" {
				api.held[identifier] = "modifying"
				api.errs["DescribeClusters"] = errors.New("throttled")
			}
		}
		requireStateFault(t, describe(t, h, identifier, false))
	})
}

// Test_Busy_AvailabilityZones checks that a busy cluster's change of nodes that sends the template's AvailabilityZones,
// which are write-only and so missing from what UCP's worker would send, is marked so UCP answers 409 instead of
// waiting, before any call and after DAX rejects the first one. Without zones, the change of nodes can wait.
func Test_Busy_AvailabilityZones(t *testing.T) {
	scale := func(t *testing.T, h *Cluster, identifier string, zones []any, withTags bool) error {
		desired := with(cluster, map[string]any{"ReplicationFactor": 2, "AvailabilityZones": zones})
		if zones == nil {
			delete(desired, "AvailabilityZones")
		}
		patch := jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/ReplicationFactor", Value: 2}}
		if withTags {
			desired["Tags"] = map[string]any{"team": "b"}
			patch = append(patch, jsondiff.Operation{Type: jsondiff.OperationReplace, Path: "/Tags", Value: desired["Tags"]})
		}
		return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: identifier, Current: cluster, Desired: desired, Patch: patch})
	}
	notReadyOf := func(t *testing.T, err error) *native.NotReady {
		t.Helper()
		var notReady *native.NotReady
		require.ErrorAs(t, err, &notReady)
		return notReady
	}
	zones := []any{"us-west-2a", "us-west-2b"}

	h, api, identifier := newDeployed(t)
	api.held[identifier] = "modifying"
	require.True(t, notReadyOf(t, scale(t, h, identifier, zones, false)).WriteOnly, "the worker wouldn't send AvailabilityZones")
	require.False(t, notReadyOf(t, scale(t, h, identifier, nil, false)).WriteOnly, "without zones the worker sends the same call")
	require.False(t, notReadyOf(t, describe(t, h, identifier, false)).WriteOnly, "an update without a change of nodes sends no zones")

	h, api, identifier = newDeployed(t)
	api.before = func(call string) {
		if call == "TagResource" {
			api.held[identifier] = "modifying"
		}
	}
	require.True(t, notReadyOf(t, scale(t, h, identifier, zones, true)).WriteOnly, "the operation the worker would resend includes the change of nodes")
}

// Test_Delete_RetriedRereadFails checks that a delete DAX rejected for the cluster's state after the SDK retried it is
// an unknown outcome when the read that would show whether an earlier attempt started it fails.
func Test_Delete_RetriedRereadFails(t *testing.T) {
	h, api, identifier := newDeployed(t)
	api.errs["DeleteCluster"] = retriedFault("InvalidClusterStateFault")
	api.errs["DescribeClusters"] = errors.New("throttled")
	var failure *native.Failure
	require.ErrorAs(t, h.Delete(t.Context(), native.RegionScope(region), identifier), &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.Contains(t, failure.Message, "whether an earlier attempt started the delete")

	api.errs["DeleteCluster"] = fault("InvalidClusterStateFault")
	require.ErrorContains(t, h.Delete(t.Context(), native.RegionScope(region), identifier), "throttled", "a delete the SDK sent once changed nothing")
}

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

package awsproxy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
)

const (
	// membersType is a handler whose resource is some members of a parent others add members to too, such as
	// certificates a template adds to a listener. AWS assigns its identifier, so a lost create is sent again.
	membersType = "AWS::Test::Members"
	membersPath = providers + "AWS.Test/Members/app-members"
)

// rejectsEmpty is a scoped handler whose Create rejects a member of "" before any call, as a real handler rejects a
// value AWS can't take, except for a create UCP sends again from a lost create's record.
type rejectsEmpty struct {
	native.Handler
	native.ScopedReader
	native.ScopedDeleter
}

func (h rejectsEmpty) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if !request.FromRecord && slices.Contains(awsapi.Strings(request.Properties, "Members"), "") {
		return "", awsapi.Empty("Members/*", "set a member")
	}
	return h.Handler.Create(ctx, request)
}

// validatesEmpty is rejectsEmpty with a Validate that rejects the template before UCP saves anything for it.
type validatesEmpty struct {
	rejectsEmpty
}

func (h validatesEmpty) Validate(properties map[string]any) error {
	if slices.Contains(awsapi.Strings(properties, "Members"), "") {
		return awsapi.Empty("Members/*", "set a member")
	}
	return nil
}

const membersSchema = `{"typeName": "AWS::Test::Members", "properties": {"Parent": {"type": "string"}, "Members": {"type": "array", "items": {"type": "string"}}}, "primaryIdentifier": ["/properties/Id"], "readOnlyProperties": ["/properties/Id"], "createOnlyProperties": ["/properties/Parent"]}`

func init() {
	// membersType has a CloudFormation type, so the region's route can switch between Cloud Control and the native
	// handler.
	harnessSchemas[membersType] = `{"primaryIdentifier": ["/properties/Parent"]}`
}

// withMembers registers handler, made from a scoped fake, for membersType, which the region serves natively.
func (h *nativeHarness) withMembers(wrap func(rejectsEmpty) native.Handler) *nativefake.Handler {
	h.t.Helper()
	h.cc.Identifiers[membersType] = "Parent"
	fake := nativefake.New(membersType, h.cc)
	fake.Opts.Recovery = native.RecoverByResend
	scoped := fake.Scoped("Members")
	handler := wrap(rejectsEmpty{Handler: scoped, ScopedReader: scoped.(native.ScopedReader), ScopedDeleter: scoped.(native.ScopedDeleter)})
	registry, err := native.NewRegistry(schemas.Catalog{Native: map[string]string{membersType: membersSchema}}, handler)
	require.NoError(h.t, err)
	h.native = registry
	h.provisioningTypes[membersType] = cftypes.ProvisioningTypeNonProvisionable
	return fake
}

// deleteEventually deletes path until it doesn't get 409, and requires the delete to succeed.
func (h *nativeHarness) deleteEventually(path string) {
	h.t.Helper()
	resp := h.delete(path, testOwner)
	for range 5 {
		h.finish()
		if resp.status != http.StatusConflict {
			break
		}
		resp = h.delete(path, testOwner)
	}
	require.Contains(h.t, []int{http.StatusAccepted, http.StatusNoContent}, resp.status, resp.raw)
	require.Nil(h.t, h.record(path))
}

// Test_Native_RejectedResendKeepsLostMembers loses a create that adds member a to a parent that has member b, added
// outside Radius, then deploys a template with a, b, and "", which the handler rejects before any call. The record
// must keep only the lost create's members, so the DELETE removes a and leaves b. With a Validate, the template is
// rejected before UCP saves it; without one, UCP puts back the pending values the rejected resend replaced. When
// Cloud Control serves the region by the time of the retry, the native handler that started the create still serves
// it, and checks it.
func Test_Native_RejectedResendKeepsLostMembers(t *testing.T) {
	for name, tc := range map[string]struct {
		wrap func(rejectsEmpty) native.Handler
		// untouched is true when the PUT is rejected before UCP saves the record.
		untouched bool
		// switchRoute makes Cloud Control serve the region after the lost create.
		switchRoute bool
	}{
		"rejected by Create":   {wrap: func(h rejectsEmpty) native.Handler { return h }},
		"rejected by Validate": {wrap: func(h rejectsEmpty) native.Handler { return validatesEmpty{h} }, untouched: true},
		"rejected by Validate after the region moves to Cloud Control": {
			wrap: func(h rejectsEmpty) native.Handler { return validatesEmpty{h} }, untouched: true, switchRoute: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newNativeHarness(t)
			fake := h.withMembers(tc.wrap)
			h.cc.Put(membersType, "p1", map[string]any{"Parent": "p1", "Members": []any{"b"}})

			h.loseCreate(fake, membersPath, map[string]any{"Parent": "p1", "Members": []any{"a"}})
			h.requireCreateKept(membersPath)
			if tc.switchRoute {
				h.provisioningTypes[membersType] = cftypes.ProvisioningTypeFullyMutable
			}
			before := h.record(membersPath)
			resp := h.put(membersPath, map[string]any{"Parent": "p1", "Members": []any{"a", "b", ""}})
			require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
			require.Contains(t, resp.message(), "Members/* can't be empty")
			if tc.untouched {
				require.Equal(t, before, h.record(membersPath), "the PUT saves nothing")
			}
			require.Equal(t, []any{"a"}, h.record(membersPath).Properties.PendingLastApplied["Members"], "the record keeps the lost create's members")

			h.deleteEventually(membersPath)
			require.Equal(t, []any{"b"}, h.cc.Resource(membersType, "p1")["Members"], "the member added outside Radius stays")
		})
	}
}

// Test_Native_LostCreateLeavesOutsideMember loses a create that adds a and b to a parent that has b, added outside
// Radius. The type's identifier is generated, so the read before the create finds the parent by the template's Parent.
// The create owns only a, so the DELETE leaves b.
func Test_Native_LostCreateLeavesOutsideMember(t *testing.T) {
	h := newNativeHarness(t)
	fake := h.withMembers(func(h rejectsEmpty) native.Handler { return h })
	h.cc.Put(membersType, "p1", map[string]any{"Parent": "p1", "Members": []any{"b"}})

	h.loseCreate(fake, membersPath, map[string]any{"Parent": "p1", "Members": []any{"a", "b"}})
	h.requireCreateKept(membersPath)
	require.Equal(t, []map[string]any{{"Parent": "p1", "Members": []any{"a"}}}, h.record(membersPath).Properties.OwnedMembers)

	h.deleteEventually(membersPath)
	require.Equal(t, []any{"b"}, h.cc.Resource(membersType, "p1")["Members"], "the member added outside Radius stays")
}

// Test_Native_ResendReadFailureKeepsLostMembers loses a create that adds a, then deploys a and c, but the read before
// UCP sends the create again fails with a server error, so the create is never sent. The record keeps only the lost
// create's members, so the DELETE sends the create again with a alone and removes only a.
func Test_Native_ResendReadFailureKeepsLostMembers(t *testing.T) {
	h := newNativeHarness(t)
	fake := h.withMembers(func(h rejectsEmpty) native.Handler { return h })
	h.cc.Put(membersType, "p1", map[string]any{"Parent": "p1", "Members": []any{"b"}})
	h.loseCreate(fake, membersPath, map[string]any{"Parent": "p1", "Members": []any{"a"}})

	fake.Errors["Read"] = nativefake.ServerError("InternalFailure", "unavailable")
	resp := h.put(membersPath, map[string]any{"Parent": "p1", "Members": []any{"a", "c"}})
	require.Equal(t, http.StatusInternalServerError, resp.status, resp.raw)
	delete(fake.Errors, "Read")
	require.False(t, slices.ContainsFunc(fake.Calls(), func(c nativefake.Call) bool { return c.Method == "Create" }), "the create isn't sent")
	h.requireCreateKept(membersPath)
	require.Equal(t, []any{"a"}, h.record(membersPath).Properties.PendingLastApplied["Members"], "the record keeps the lost create's members")

	h.deleteEventually(membersPath)
	creates := slices.DeleteFunc(fake.Calls(), func(c nativefake.Call) bool { return c.Method != "Create" })
	require.Len(t, creates, 1)
	require.Equal(t, []any{"a"}, creates[0].Properties["Members"], "the DELETE sends the lost create's members again")
	require.Equal(t, []any{"b"}, h.cc.Resource(membersType, "p1")["Members"], "the member added outside Radius stays")
}

// Test_Native_CloudControlCreateNotValidatedNatively loses a create Cloud Control started, then deploys again after
// the region moves to the native handler. Cloud Control still serves the record's create, so the native handler's
// Validate doesn't apply to the PUT.
func Test_Native_CloudControlCreateNotValidatedNatively(t *testing.T) {
	h := newNativeHarness(t)
	h.withMembers(func(h rejectsEmpty) native.Handler { return validatesEmpty{h} })
	h.provisioningTypes[membersType] = cftypes.ProvisioningTypeFullyMutable
	properties := map[string]any{"Parent": "p1", "Members": []any{"a", ""}}
	h.cc.Errors = map[string]error{"CreateResource": errors.New("connection reset")}
	resp := h.put(membersPath, properties)
	require.GreaterOrEqual(t, resp.status, http.StatusInternalServerError, resp.raw)
	h.cc.Errors = nil
	require.Empty(t, h.record(membersPath).Properties.Handler, "Cloud Control started the create")
	token := h.record(membersPath).Properties.ClientToken
	require.NotEmpty(t, token)

	h.provisioningTypes[membersType] = cftypes.ProvisioningTypeNonProvisionable
	h.cc.Calls()
	resp = h.put(membersPath, properties)
	require.NotContains(t, resp.raw, "can't be empty", "the native handler doesn't serve the PUT")
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, resp.status, resp.raw)
	retried := slices.DeleteFunc(h.cc.Calls(), func(c awsfake.Call) bool { return c.Operation != "CreateResource" })
	require.Len(t, retried, 1, "Cloud Control gets the create again")
	require.Equal(t, token, retried[0].ClientToken, "with the record's client token")
	h.finish()
	require.Empty(t, h.record(membersPath).Properties.Handler, "Cloud Control finished the create")
}

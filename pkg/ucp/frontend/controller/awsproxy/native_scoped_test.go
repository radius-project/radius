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
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/aws/schemas"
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

// Test_Native_RejectedResendKeepsLostMembers loses a create that adds member a to a parent that has member b, added
// outside Radius, then deploys a template with a, b, and "", which the handler rejects before any call. The record
// must keep only the lost create's members, so the DELETE removes a and leaves b. With a Validate, the template is
// rejected before UCP saves it; without one, UCP puts back the pending values the rejected resend replaced.
func Test_Native_RejectedResendKeepsLostMembers(t *testing.T) {
	for name, tc := range map[string]struct {
		wrap func(rejectsEmpty) native.Handler
		// untouched is true when the PUT is rejected before UCP saves the record.
		untouched bool
	}{
		"rejected by Create":   {func(h rejectsEmpty) native.Handler { return h }, false},
		"rejected by Validate": {func(h rejectsEmpty) native.Handler { return validatesEmpty{h} }, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newNativeHarness(t)
			h.cc.Identifiers[membersType] = "Parent"
			fake := nativefake.New(membersType, h.cc)
			fake.Opts.Recovery = native.RecoverByResend
			scoped := fake.Scoped("Members")
			handler := tc.wrap(rejectsEmpty{Handler: scoped, ScopedReader: scoped.(native.ScopedReader), ScopedDeleter: scoped.(native.ScopedDeleter)})
			schema := `{"typeName": "AWS::Test::Members", "properties": {"Parent": {"type": "string"}, "Members": {"type": "array", "items": {"type": "string"}}}, "primaryIdentifier": ["/properties/Id"], "readOnlyProperties": ["/properties/Id"], "createOnlyProperties": ["/properties/Parent"]}`
			registry, err := native.NewRegistry(schemas.Catalog{HandWritten: map[string]string{membersType: schema}}, handler)
			require.NoError(t, err)
			h.native = registry
			h.cc.Put(membersType, "p1", map[string]any{"Parent": "p1", "Members": []any{"b"}})

			h.loseCreate(fake, membersPath, map[string]any{"Parent": "p1", "Members": []any{"a"}})
			h.requireCreateKept(membersPath)
			before := h.record(membersPath)
			resp := h.put(membersPath, map[string]any{"Parent": "p1", "Members": []any{"a", "b", ""}})
			require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
			if tc.untouched {
				require.Equal(t, before, h.record(membersPath), "the PUT saves nothing")
			}
			require.Contains(t, resp.message(), "Members/* can't be empty")
			require.Equal(t, []any{"a"}, h.record(membersPath).Properties.PendingLastApplied["Members"], "the record keeps the lost create's members")

			for range 5 {
				resp = h.delete(membersPath, testOwner)
				h.finish()
				if resp.status != http.StatusConflict {
					break
				}
			}
			require.Contains(t, []int{http.StatusAccepted, http.StatusNoContent}, resp.status, resp.raw)
			require.Nil(t, h.record(membersPath))
			require.Equal(t, []any{"b"}, h.cc.Resource(membersType, "p1")["Members"], "the member added outside Radius stays")
		})
	}
}

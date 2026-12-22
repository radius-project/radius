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

package grafana

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/grafana"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
)

// recordedHandler returns the handler for a replay test.
func recordedHandler(t *testing.T, s *awsreplay.Session) *WorkspaceServiceAccount {
	return NewWorkspaceServiceAccount(grafana.NewFromConfig(s.Config(t.Context())))
}

// waitProgress reads the progress of op on the service account until it is done, and returns its last error.
func waitProgress(t *testing.T, s *awsreplay.Session, h *WorkspaceServiceAccount, identifier string, op native.Operation) error {
	for range 60 {
		p, err := h.Progress(t.Context(), native.RegionScope(awsreplay.Region), identifier, op)
		if err != nil || p.Done {
			return err
		}
		s.Wait(5 * time.Second)
	}
	return errors.New("the operation didn't finish")
}

// Test_Replay_WorkspaceServiceAccount makes a service account in a workspace, reads it, sends the create again as UCP
// does after a lost response, finds it by name, and deletes it, against AWS's recorded responses. Every property is
// create-only, so there is no update step, and the read matches the template, so a redeploy of it sends nothing.
// The create sent again fails with 409 because the name is taken, and Find finds the service account.
func Test_Replay_WorkspaceServiceAccount(t *testing.T) {
	s := awsreplay.New(t, "testdata/workspaceserviceaccount.json")
	h := recordedHandler(t, s)
	properties := map[string]any{
		"WorkspaceId": s.Input("RADIUS_REC_GRAFANA_WORKSPACE_ID"),
		"Name":        "radius-rec-viewer",
		"GrafanaRole": "VIEWER",
	}
	request := native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: properties}
	identifier, err := h.Create(t.Context(), request)
	require.NoError(t, err)
	t.Cleanup(func() {
		if s.Recording() && t.Failed() {
			_ = h.Delete(context.WithoutCancel(t.Context()), native.RegionScope(awsreplay.Region), identifier)
		}
	})
	require.NoError(t, waitProgress(t, s, h, identifier, native.OperationCreate))

	// AWS returns the role as Grafana keeps it, Viewer, which UCP compares in any case.
	got, err := h.Read(t.Context(), native.RegionScope(awsreplay.Region), identifier)
	require.NoError(t, err)
	role, _ := got["GrafanaRole"].(string)
	require.True(t, strings.EqualFold(role, "VIEWER"), "GrafanaRole is %q", role)
	got["GrafanaRole"] = properties["GrafanaRole"]
	require.Equal(t, with(properties, map[string]any{"Id": strings.TrimPrefix(identifier, properties["WorkspaceId"].(string)+"|"), "IsDisabled": "false"}), got)

	// AWS answers a taken name with 409 ConflictException, which UCP answers with 409, and Find finds the service
	// account.
	_, err = h.Create(t.Context(), request)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "already exists")
	found, err := h.Find(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, identifier, found)

	require.NoError(t, h.Delete(t.Context(), native.RegionScope(awsreplay.Region), identifier))
	require.ErrorIs(t, waitProgress(t, s, h, identifier, native.OperationDelete), native.ErrNotFound)
	_, err = h.Read(t.Context(), native.RegionScope(awsreplay.Region), identifier)
	require.ErrorIs(t, err, native.ErrNotFound)
}

// Test_Replay_WorkspaceServiceAccountErrors runs AWS's errors through the SDK: a create in a workspace that doesn't
// exist, which AWS answers with 404, must be rejected, so UCP answers 400, and a read or a delete in that workspace
// reads as not found.
func Test_Replay_WorkspaceServiceAccountErrors(t *testing.T) {
	s := awsreplay.New(t, "testdata/workspaceserviceaccounterrors.json")
	h := recordedHandler(t, s)
	properties := map[string]any{"WorkspaceId": "g-0000000000", "Name": "radius-rec-viewer", "GrafanaRole": "VIEWER"}

	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: properties})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.False(t, failure.Conflict)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "doesn't exist")
	require.NotErrorIs(t, err, native.ErrNotFound, "a create in a missing workspace is AWS's rejection, not a missing resource")

	_, err = h.Read(t.Context(), native.RegionScope(awsreplay.Region), "g-0000000000|2")
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(awsreplay.Region), "g-0000000000|2"), native.ErrNotFound)
}

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
)

// publishedFixture saves the resource and creates the held operation's status.
func publishedFixture(t *testing.T) (*httpFixture, wire.Operation, func(string, any) (int, []byte)) {
	t.Helper()
	h := newHTTPFixture(t, "PUT", nil)
	m := h.m
	call := func(suffix string, input any) (int, []byte) {
		response := h.post(t, verifiedTokenContext(t, m.now, "dynamic-rp"), suffix, input)
		return response.Code, response.Body.Bytes()
	}
	held := wire.Operation{Envelope: m.env, Attempt: m.attempt, Work: m.work}
	code, body := call("save", wire.Save{Operation: held, CreateOnly: true,
		Object: wire.Object{ID: resourceID, Data: json.RawMessage(`{"id":"` + resourceID + `","provisioningState":"Accepted"}`)}})
	require.Equal(t, http.StatusOK, code, string(body))
	code, body = call("status/create", held)
	require.Equal(t, http.StatusOK, code, string(body))
	return h, held, call
}

func storedStatus(t *testing.T, m *serviceFixture) statusmanager.Status {
	t.Helper()
	read, err := m.store.GetOperation(t.Context(), m.env.RecordID, m.env.OperationID)
	require.NoError(t, err)
	id, err := m.service.statusID(read.Operation.Approval.ResourceID, read.Operation.AsyncOperationID)
	require.NoError(t, err)
	obj, err := m.db.Get(t.Context(), id)
	require.NoError(t, err)
	var status statusmanager.Status
	require.NoError(t, reencode(obj.Data, &status))
	return status
}

func storedState(t *testing.T, m *serviceFixture) (v1.ProvisioningState, string) {
	t.Helper()
	obj, err := m.db.Get(t.Context(), resourceID)
	require.NoError(t, err)
	var resource struct {
		ProvisioningState v1.ProvisioningState `json:"provisioningState"`
	}
	require.NoError(t, reencode(obj.Data, &resource))
	return resource.ProvisioningState, obj.ETag
}

func TestHTTPReclaimCompletesPublishedTerminalStatus(t *testing.T) {
	for _, tc := range []struct {
		state v1.ProvisioningState
		want  model.OperationStatus
	}{
		{v1.ProvisioningStateSucceeded, model.OperationSucceeded},
		{v1.ProvisioningStateFailed, model.OperationFailed},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			h, held, call := publishedFixture(t)
			m := h.m
			// The holder publishes terminal state and status, then stops before Complete.
			code, body := call("state", wire.State{Operation: held, Target: resourceID, State: tc.state})
			require.Equal(t, http.StatusOK, code, string(body))
			code, body = call("status/update", wire.Status{Operation: held, State: tc.state})
			require.Equal(t, http.StatusOK, code, string(body))
			m.now = m.now.Add(5 * time.Minute)

			for range 2 {
				code, body = call("claim", wire.ClaimRequest{Envelope: m.env, Work: m.work})
				require.Equal(t, http.StatusOK, code, string(body))
				var claim wire.ClaimResult
				require.NoError(t, json.Unmarshal(body, &claim))
				require.Equal(t, "completed", claim.Outcome, "a published result must not run the controller again")
				require.Empty(t, claim.Attempt.ID)
				require.JSONEq(t, `{"state":"`+string(tc.state)+`"}`, string(claim.Result))
			}
			read, err := m.store.GetOperation(t.Context(), m.env.RecordID, m.env.OperationID)
			require.NoError(t, err)
			require.Equal(t, tc.want, read.Operation.Status)
			state, _ := storedState(t, m)
			require.Equal(t, tc.state, state)
			require.Equal(t, tc.state, storedStatus(t, m).Status)
		})
	}
}

func TestHTTPReclaimWithoutPublishedResultRunsAgain(t *testing.T) {
	h, _, call := publishedFixture(t)
	m := h.m
	m.now = m.now.Add(5 * time.Minute)
	code, body := call("claim", wire.ClaimRequest{Envelope: m.env, Work: m.work})
	require.Equal(t, http.StatusOK, code, string(body))
	var claim wire.ClaimResult
	require.NoError(t, json.Unmarshal(body, &claim))
	require.Equal(t, "acquired", claim.Outcome)
	require.Greater(t, claim.Attempt.Generation, m.attempt.Generation)
}

func TestHTTPQueueWaitExceededSettlesTerminalFailure(t *testing.T) {
	h, _, call := publishedFixture(t)
	m := h.m
	limit := time.Minute
	m.changeRecord(t, func(r *model.Record) { r.Approval.QueueWaitLimit = &limit })
	m.changeOperation(t, func(op *model.Operation) { op.Status, op.Lease = model.OperationQueued, nil })
	m.now = m.now.Add(time.Hour - time.Second)

	for range 2 {
		code, body := call("claim", wire.ClaimRequest{Envelope: m.env, Work: m.work})
		require.Equal(t, http.StatusForbidden, code, string(body))
		var failure v1.ErrorResponse
		require.NoError(t, json.Unmarshal(body, &failure))
		require.Equal(t, v1.CodeQueueWaitLimitExceeded, failure.Error.Code)
	}
	status := storedStatus(t, m)
	require.Equal(t, v1.ProvisioningStateFailed, status.Status)
	require.NotNil(t, status.Error)
	require.Equal(t, v1.CodeQueueWaitLimitExceeded, status.Error.Code)
	state, _ := storedState(t, m)
	require.Equal(t, v1.ProvisioningStateFailed, state)
}

// expireQueueWait returns the held operation to the queue past its limit.
func expireQueueWait(t *testing.T, m *serviceFixture) {
	t.Helper()
	limit := time.Minute
	m.changeRecord(t, func(r *model.Record) { r.Approval.QueueWaitLimit = &limit })
	m.changeOperation(t, func(op *model.Operation) { op.Status, op.Lease = model.OperationQueued, nil })
	m.now = m.now.Add(time.Hour - time.Second)
}

func claimFailure(t *testing.T, m *serviceFixture, call func(string, any) (int, []byte)) (int, string) {
	t.Helper()
	code, body := call("claim", wire.ClaimRequest{Envelope: m.env, Work: m.work})
	var failure v1.ErrorResponse
	require.NoError(t, json.Unmarshal(body, &failure), string(body))
	require.NotNil(t, failure.Error, string(body))
	return code, failure.Error.Code
}

func TestHTTPQueueWaitSettlementFailureIsRetryable(t *testing.T) {
	h, _, call := publishedFixture(t)
	m := h.m
	expireQueueWait(t, m)

	m.db.saveErr = errors.New("database unavailable")
	code, errCode := claimFailure(t, m, call)
	require.Equal(t, http.StatusInternalServerError, code, "an unsettled expiry must not be reported as final")
	require.Equal(t, v1.CodeInternal, errCode)
	require.Equal(t, v1.ProvisioningStateAccepted, storedStatus(t, m).Status)

	m.db.saveErr = nil
	code, errCode = claimFailure(t, m, call)
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, v1.CodeQueueWaitLimitExceeded, errCode)
	require.Equal(t, v1.ProvisioningStateFailed, storedStatus(t, m).Status)
}

func TestHTTPQueueWaitRecoveryLeavesNewerResource(t *testing.T) {
	h, _, call := publishedFixture(t)
	m := h.m
	expireQueueWait(t, m)
	// An earlier delivery failed the resource but not the status; a newer PUT
	// then saved its own Accepted resource.
	obj, err := m.db.Get(t.Context(), resourceID)
	require.NoError(t, err)
	require.NoError(t, m.service.patch(t.Context(), obj, map[string]any{"provisioningState": v1.ProvisioningStateFailed}))
	obj, err = m.db.Get(t.Context(), resourceID)
	require.NoError(t, err)
	require.NoError(t, m.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: resourceID},
		Data: json.RawMessage(`{"id":"` + resourceID + `","provisioningState":"Accepted","newer":true}`)}, database.WithETag(obj.ETag)))
	_, newerETag := storedState(t, m)

	code, errCode := claimFailure(t, m, call)
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, v1.CodeQueueWaitLimitExceeded, errCode)
	require.Equal(t, v1.ProvisioningStateFailed, storedStatus(t, m).Status)
	state, etag := storedState(t, m)
	require.Equal(t, v1.ProvisioningStateAccepted, state, "a duplicate delivery must not fail newer work")
	require.Equal(t, newerETag, etag)
}

func TestHTTPQueueWaitRecoveryFailsVersionLeftByReleasedAttempt(t *testing.T) {
	h, held, call := publishedFixture(t)
	m := h.m
	code, body := call("state", wire.State{Operation: held, Target: resourceID, State: v1.ProvisioningStateUpdating})
	require.Equal(t, http.StatusOK, code, string(body))
	code, body = call("release", held)
	require.Equal(t, http.StatusOK, code, string(body))
	expireQueueWait(t, m)

	code, errCode := claimFailure(t, m, call)
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, v1.CodeQueueWaitLimitExceeded, errCode)
	state, _ := storedState(t, m)
	require.Equal(t, v1.ProvisioningStateFailed, state)
}

func TestHTTPStateRejectsStaleETag(t *testing.T) {
	h, held, call := publishedFixture(t)
	m := h.m
	before, etag := storedState(t, m)
	code, body := call("state", wire.State{Operation: held, Target: resourceID, State: v1.ProvisioningStateDeleting, ETag: "stale"})
	require.Equal(t, http.StatusConflict, code, string(body))
	after, unchanged := storedState(t, m)
	require.Equal(t, before, after)
	require.Equal(t, etag, unchanged)

	code, body = call("state", wire.State{Operation: held, Target: resourceID, State: v1.ProvisioningStateDeleting, ETag: etag})
	require.Equal(t, http.StatusOK, code, string(body))
	var result wire.Object
	require.NoError(t, json.Unmarshal(body, &result))
	state, current := storedState(t, m)
	require.Equal(t, v1.ProvisioningStateDeleting, state)
	require.Equal(t, current, result.ETag)
	require.NotEqual(t, etag, current)
}

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/queue"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
)

type httpFixture struct {
	m       *serviceFixture
	r       *readFixture
	handler *Handler
}

// newHTTPFixture serves a mutation and a read fixture through one handler that
// authenticates callers with the real context identity.
func newHTTPFixture(t *testing.T, method string, queues map[string]queue.Client) *httpFixture {
	t.Helper()
	f := &httpFixture{m: newServiceFixture(t, method), r: newReadFixture(t)}
	f.m.options.Queues = queues
	identity := f.m.useContextIdentity(t)
	f.r.options.Identity = identity
	f.r.rebuild(t)
	var err error
	f.handler, err = NewHandler(f.m.service, f.r.reader, identity)
	require.NoError(t, err)
	return f
}

// post sends input, either raw JSON text or a value to encode, to the route.
func (f *httpFixture) post(t *testing.T, ctx context.Context, suffix string, input any) *httptest.ResponseRecorder {
	t.Helper()
	body, ok := input.(string)
	if !ok {
		data, err := json.Marshal(input)
		require.NoError(t, err)
		body = string(data)
	}
	return serveJSON(f.handler, ctx, suffix, []byte(body))
}

// serveJSON posts a JSON body to a data access route on the handler.
func serveJSON(h http.Handler, ctx context.Context, suffix string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", wire.Path+"/"+suffix, bytes.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	h.ServeHTTP(out, req)
	return out
}

func TestHTTPQueueUsesActualTokenIdentityAndCurrentHolder(t *testing.T) {
	q := &recordingQueue{}
	h := newHTTPFixture(t, "PUT", map[string]queue.Client{holder: q})
	m := h.m
	call := func(component, suffix string, input any) *httptest.ResponseRecorder {
		ctx := t.Context()
		if component != "" {
			ctx = verifiedTokenContext(t, m.now, component)
		}
		return h.post(t, ctx, suffix, input)
	}
	held := wire.Operation{Envelope: m.env, Attempt: m.attempt, Work: m.work}
	request := wire.Enqueue{Operation: held, Timeout: time.Minute}
	require.Equal(t, 401, call("", "enqueue", request).Code)
	require.Equal(t, 403, call("applications-rp", "enqueue", request).Code)
	require.Equal(t, 404, call("dynamic-rp", "enqueue", request).Code)
	require.Zero(t, q.calls)
	require.Equal(t, 200, call("dynamic-rp", "status/create", held).Code)
	require.Equal(t, 200, call("dynamic-rp", "enqueue", request).Code)
	require.Equal(t, 1, q.calls)
	require.Equal(t, 200, call("dynamic-rp", "release", held).Code)
	response := call("dynamic-rp", "claim", wire.ClaimRequest{Envelope: m.env, Work: m.work})
	require.Equal(t, 200, response.Code, response.Body.String())
	require.Equal(t, 403, call("dynamic-rp", "enqueue", request).Code)
	require.Equal(t, 1, q.calls)
	claimInput := wire.ClaimRequest{Envelope: m.env, Work: m.work}
	claimInput.Work.Input.APIVersion = "2099-01-01"
	require.Equal(t, 409, call("dynamic-rp", "claim", claimInput).Code)
}

func TestHTTPHeldLeaseLifecycle(t *testing.T) {
	h := newHTTPFixture(t, "PUT", nil)
	m := h.m
	ctx := verifiedTokenContext(t, m.now, "dynamic-rp")
	call := func(suffix string, input any) *httptest.ResponseRecorder { return h.post(t, ctx, suffix, input) }
	old := wire.Operation{Envelope: m.env, Attempt: m.attempt, Work: m.work}
	require.Equal(t, 200, call("release", old).Code)
	response := call("claim", wire.ClaimRequest{Envelope: m.env, Work: m.work})
	require.Equal(t, 200, response.Code, response.Body.String())
	var claim wire.ClaimResult
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &claim))
	require.Greater(t, claim.Attempt.Generation, m.attempt.Generation)
	held := wire.Operation{Envelope: m.env, Attempt: claim.Attempt, Work: m.work}
	require.Equal(t, 403, call("extend", old).Code)
	require.Equal(t, 200, call("extend", held).Code)
	require.Equal(t, 200, call("complete", wire.Complete{Operation: held, State: execution.OperationSucceeded, Result: json.RawMessage(`{"done":true}`)}).Code)
	response = call("claim", wire.ClaimRequest{Envelope: m.env, Work: m.work})
	require.Equal(t, 200, response.Code, response.Body.String())
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &claim))
	require.Equal(t, "completed", claim.Outcome)
	require.Equal(t, json.RawMessage(`{"done":true}`), claim.Result)
	require.Zero(t, m.db.saves)
}

func TestHTTPHandlerAuthenticatesAndDispatches(t *testing.T) {
	h := newHTTPFixture(t, "PUT", nil)
	f, m := h.r, h.m
	save := wire.Save{Operation: wire.Operation{Envelope: m.env, Attempt: m.attempt, Work: m.work},
		Object: wire.Object{ID: resourceID, Data: json.RawMessage(`{"output":true}`)}, CreateOnly: true}
	require.Equal(t, http.StatusUnauthorized, h.post(t, t.Context(), "save", save).Code)
	require.Equal(t, http.StatusUnauthorized, h.post(t, t.Context(), "unknown", save).Code)
	require.Zero(t, m.db.saves)
	ctx := verifiedTokenContext(t, m.now, "dynamic-rp")
	require.Equal(t, http.StatusOK, h.post(t, ctx, "save", save).Code)
	require.Equal(t, http.StatusConflict, h.post(t, ctx, "save", save).Code)
	require.Equal(t, http.StatusOK, h.post(t, ctx, "status/create", save.Operation).Code)
	require.Equal(t, http.StatusOK, h.post(t, ctx, "get", wire.Read{Target: readResource}).Code)
	require.Equal(t, http.StatusOK, h.post(t, ctx, "get", wire.Read{Target: readTarget,
		Parent: &wire.Operation{Envelope: f.env, Attempt: f.attempt, Work: f.work}}).Code)
	m.revoke(t)
	require.Equal(t, http.StatusForbidden, h.post(t, ctx, "status/create", save.Operation).Code)
	require.Equal(t, 3, m.db.saves)
}

func TestHTTPHandlerRejectsAmbiguousRequestsBeforeStorage(t *testing.T) {
	h := newHTTPFixture(t, "PUT", nil)
	ctx := verifiedTokenContext(t, h.m.now, "dynamic-rp")
	for _, body := range []string{`null`, `{}`, `{"target":"x","caller":"ucp"}`, `{"target":"x","target":"y"}`, `{} {}`} {
		require.Equal(t, http.StatusBadRequest, h.post(t, ctx, "get", body).Code, body)
	}
	// A missing or malformed operation is rejected before any storage write.
	for _, body := range []string{
		`{"object":{"id":"` + resourceID + `","data":{}},"createOnly":true}`,
		`{"envelope":{"recordId":"invalid","operationId":"invalid"},"object":{"id":"` + resourceID + `","data":{}},"createOnly":true}`,
	} {
		w := h.post(t, ctx, "save", body)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "partially completed")
	}
	require.Zero(t, h.r.backend.reads)
	require.Zero(t, h.m.db.saves)
}

func TestHTTPHandlerBackendErrorsAreSharedAndRedacted(t *testing.T) {
	h := newHTTPFixture(t, "PUT", nil)
	h.r.backend.override, h.r.backend.err = true, &database.ErrNotFound{ID: "secret-backend-details"}
	w := h.post(t, verifiedTokenContext(t, h.r.now, "dynamic-rp"), "get", `{"target":"`+readResource+`"}`)
	require.Equal(t, http.StatusNotFound, w.Code)
	var response v1.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Equal(t, v1.CodeNotFound, response.Error.Code)
	require.NotContains(t, w.Body.String(), "secret-backend-details")
}

// TestHTTPClaimLosingConcurrentOperationWriteIsRetryable reproduces a worker
// claim racing another write to the released operation: the claim reads the
// queued operation, then loses its conditional save. UCP must answer 409
// Conflict (which the worker retries) without changing the operation, and the
// next claim acquires the work.
func TestHTTPClaimLosingConcurrentOperationWriteIsRetryable(t *testing.T) {
	h := newHTTPFixture(t, "PUT", nil)
	m := h.m
	ctx := verifiedTokenContext(t, m.now, "dynamic-rp")
	call := func(suffix string, input any) *httptest.ResponseRecorder { return h.post(t, ctx, suffix, input) }
	require.Equal(t, 200, call("release", wire.Operation{Envelope: m.env, Attempt: m.attempt, Work: m.work}).Code)
	m.authority.beforeSave = func() {
		m.authority.beforeSave = nil
		m.changeOperation(t, func(*execution.Operation) {})
	}
	response := call("claim", wire.ClaimRequest{Envelope: m.env, Work: m.work})
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	var failure v1.ErrorResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &failure))
	require.Equal(t, v1.CodeConflict, failure.Error.Code)
	read, err := m.store.GetOperation(t.Context(), m.env.RecordID, m.env.OperationID)
	require.NoError(t, err)
	require.Equal(t, execution.OperationQueued, read.Operation.Status, "the losing claim wrote nothing")

	response = call("claim", wire.ClaimRequest{Envelope: m.env, Work: m.work})
	require.Equal(t, 200, response.Code, response.Body.String())
	var claim wire.ClaimResult
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &claim))
	require.Equal(t, "acquired", claim.Outcome)
	require.Greater(t, claim.Attempt.Generation, m.attempt.Generation)
}

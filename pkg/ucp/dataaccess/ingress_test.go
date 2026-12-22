// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess_test

import (
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/frontend/server"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/queue"
	inmemqueue "github.com/radius-project/radius/pkg/components/queue/inmemory"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	internal "github.com/radius-project/radius/pkg/ucp/internal/dataaccess"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
	"github.com/stretchr/testify/require"
)

const (
	applicationsRP = "applications-rp"
	ingressPath    = "/planes/radius/local/resourceGroups/G/providers/Applications.Core/containers/Web"
	ingressVersion = "2023-10-01-preview"
	ingressBody    = `{"properties":{"application":"/app"}}`
	containerWrite = "Applications.Core/containers/write"
)

// harness runs UCP's real component data-access handler, execution store and verifier behind
// HTTP. Only the token check is a test double: it maps a bearer token to the identity UCP's
// authenticator would install.
type harness struct {
	now    time.Time
	state  database.Client
	store  *executionstore.Store
	router *executionstore.ConfiguredRouter
	ucp    *httptest.Server
	// queued receives the operations UCP queues for applications-rp.
	queued *inmemqueue.Client
	// beforeClaim runs inside UCP just before it serves a claim.
	beforeClaim func()
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{now: time.Now().UTC().Truncate(time.Second), state: inmemory.NewClient(), queued: inmemqueue.NewNamedQueue(t.Name())}
	now := func() time.Time { return h.now }
	h.store = executionstore.NewStore(inmemory.NewClient(), now)
	identity, err := internal.NewContextIdentity("radius-system")
	require.NoError(t, err)
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	service, err := internal.NewService(internal.Options{
		Database: h.state, Reader: h.store.Reader, Inventory: h.store, Identity: identity,
		Catalog: catalog, Location: "global", Now: now,
		Queues: map[string]queue.Client{applicationsRP + ".radius-system.svc": h.queued},
	})
	require.NoError(t, err)
	owners := []executionstore.ComponentOwnership{
		{Component: applicationsRP + ".radius-system.svc", Namespaces: []string{"Applications.Core"}},
		{Component: "dynamic-rp.radius-system.svc", Namespaces: []string{"Contoso.Example"}},
	}
	h.router, err = executionstore.NewConfiguredRouter("ucp.radius-system.svc", owners)
	require.NoError(t, err)
	backends, err := internal.NewBackends(h.router, owners, map[string]database.Client{
		applicationsRP + ".radius-system.svc": h.state, "dynamic-rp.radius-system.svc": inmemory.NewClient(),
	})
	require.NoError(t, err)
	component, err := internal.NewComponentService(backends, service, identity)
	require.NoError(t, err)
	readAuthority, err := executionstore.NewDependencyReadAuthority(executionstore.DependencyReadOptions{
		Store: h.store, Identity: identity, Router: h.router, Dependencies: dependency.NewResolver(),
		Now: now, ComponentMode: authz.ModeEnforce,
	})
	require.NoError(t, err)
	reader, err := internal.NewResourceReader(h.state, readAuthority)
	require.NoError(t, err)
	handler, err := internal.NewHandler(service, reader, identity)
	require.NoError(t, err)
	componentHandler, err := internal.NewComponentHandler(component, identity, handler)
	require.NoError(t, err)
	h.ucp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if caller, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer token-for-"); ok {
			ctx = authz.WithIdentity(ctx, authz.Identity{Component: caller, Namespace: "radius-system"})
		}
		if r.URL.Path == dataaccess.Path+"/claim" && h.beforeClaim != nil {
			h.beforeClaim()
		}
		componentHandler.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(h.ucp.Close)
	return h
}

// newTokenClient returns the real data-access client for origin, presenting component's token.
func newTokenClient(t *testing.T, origin, component string) *dataaccess.Client {
	t.Helper()
	tokens := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokens, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokens, "ucp", "token"), []byte("token-for-"+component), 0o600))
	client, err := dataaccess.NewClient(origin, authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: "radius-system", TokenDirectory: tokens,
	})
	require.NoError(t, err)
	return client
}

// client returns the real data-access client authenticated to the harness as component.
func (h *harness) client(t *testing.T, component string) *dataaccess.Client {
	return newTokenClient(t, h.ucp.URL, component)
}

// queue records an approved container write of target and assigns its queued operation to component.
func (h *harness) queue(t *testing.T, target, component string) dataaccess.Operation {
	t.Helper()
	work := model.RoutedWork{ResourceID: target, Action: containerWrite, Input: model.Input{
		Method: http.MethodPut, Path: target, APIVersion: ingressVersion, Body: []byte(ingressBody),
	}}
	envelope := h.enqueue(t, model.Approval{
		Subject: "user", Submitter: "bicep-de.radius-system.svc", Application: "/app", Environment: "/env", TemplateDigest: "sha256:fixture",
	}, work, component)
	return dataaccess.Operation{Envelope: envelope, Work: work}
}

// direct records a user's approved direct write of ingressPath, as UCP binds one, and returns
// its queued operation assigned to applications-rp.
func (h *harness) direct(t *testing.T, method, action, body string) model.Envelope {
	t.Helper()
	input := model.Input{Method: method, Path: ingressPath, APIVersion: ingressVersion, Body: []byte(body)}
	return h.enqueue(t, model.Approval{Subject: "user", Submitter: applicationsRP + ".radius-system.svc", Direct: true},
		model.RoutedWork{ResourceID: strings.ToLower(ingressPath), Action: action, Input: input}, applicationsRP)
}

// enqueue records approval of work and queues its operation, bound to work's input, for component.
func (h *harness) enqueue(t *testing.T, approval model.Approval, work model.RoutedWork, component string) model.Envelope {
	t.Helper()
	bound := []model.ActionTarget{{Action: work.Action, Target: work.ResourceID}}
	approval.Actions, approval.Targets, approval.Bounds, approval.Routes = []string{work.Action}, []string{work.ResourceID}, bound, bound
	record, etag, err := h.store.CreateRecord(t.Context(), approval, h.now.Add(time.Hour))
	require.NoError(t, err)
	binding, err := model.BindInput(strings.ToLower(work.ResourceID), work.Action, component+".radius-system.svc", work.Input)
	require.NoError(t, err)
	op, _, err := h.store.CreateOperation(t.Context(), record.ID, etag, binding)
	require.NoError(t, err)
	return op.Envelope()
}

// claim acquires op's lease for component, as UCP's claim would.
func (h *harness) claim(t *testing.T, op dataaccess.Operation, component string) dataaccess.Operation {
	t.Helper()
	claim, err := h.store.ClaimOperation(t.Context(), op.Envelope, component+".radius-system.svc", op.Work, time.Minute)
	require.NoError(t, err)
	require.Equal(t, executionstore.ClaimAcquired, claim.Outcome)
	op.Attempt = claim.Attempt()
	return op
}

func (h *harness) status(t *testing.T, envelope model.Envelope) model.OperationStatus {
	t.Helper()
	read, err := h.store.GetOperation(t.Context(), envelope.RecordID, envelope.OperationID)
	require.NoError(t, err)
	return read.Operation.Status
}

type dispatched struct {
	called bool
	held   dataaccess.Operation
	header string
	arm    *v1.ARMRequestContext
}

// frontend builds applications-rp's frontend server with the ingress in front of controller.
// caller is the component the provider's authentication middleware verified.
func (h *harness) frontend(t *testing.T, caller string, controller http.HandlerFunc) http.Handler {
	t.Helper()
	ingress, err := dataaccess.NewFrontendIngress(h.client(t, applicationsRP), applicationsRP)
	require.NoError(t, err)
	srv, err := server.New(t.Context(), server.Options{
		ServiceName: applicationsRP, Location: "global", Ingress: ingress,
		Configure: func(r chi.Router) error {
			r.HandleFunc("/*", controller)
			return nil
		},
	})
	require.NoError(t, err)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := authz.WithIdentity(r.Context(), authz.Identity{Component: caller, Namespace: "radius-system"})
		srv.Handler.ServeHTTP(w, r.WithContext(ctx))
	})
}

// provider is frontend with a controller that records what it was dispatched.
func (h *harness) provider(t *testing.T, caller string) (http.Handler, *dispatched) {
	t.Helper()
	seen := &dispatched{}
	return h.frontend(t, caller, func(w http.ResponseWriter, r *http.Request) {
		seen.called = true
		seen.held, _ = dataaccess.OperationFromContext(r.Context())
		seen.header = r.Header.Get(model.EnvelopeHeader)
		seen.arm = v1.ARMRequestContextFromContext(r.Context())
		w.WriteHeader(http.StatusCreated)
	}), seen
}

// serve sends a request for ingressPath with the given body and envelope header to handler.
func serve(t *testing.T, handler http.Handler, method, body, envelope string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, ingressPath+"?api-version="+ingressVersion, strings.NewReader(body))
	if envelope != "" {
		r.Header.Set(model.EnvelopeHeader, envelope)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func header(t *testing.T, envelope model.Envelope) string {
	t.Helper()
	value, err := envelope.MarshalHeader()
	require.NoError(t, err)
	return value
}

func TestFrontendIngressClaimsAndDispatchesAVerifiedEnvelope(t *testing.T) {
	h := newHarness(t)
	envelope := h.queue(t, ingressPath, applicationsRP).Envelope
	handler, seen := h.provider(t, "ucp")

	w := serve(t, handler, http.MethodPut, ingressBody, header(t, envelope))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.True(t, seen.called)
	require.Equal(t, envelope, seen.held.Envelope, "the controller runs under the sole held operation")
	require.NotZero(t, seen.held.Attempt.Generation)
	require.Empty(t, seen.header, "the envelope header is not passed to the controller")
	read, err := h.store.GetOperation(t.Context(), envelope.RecordID, envelope.OperationID)
	require.NoError(t, err)
	require.Equal(t, model.OperationSucceeded, read.Operation.Status, "a synchronous success completes its operation")
	require.Equal(t, read.Operation.AsyncOperationID, seen.arm.OperationID.String(), "the ARM operation ID is UCP's persisted ID")
}

// A direct record, which UCP issues for a user's own write of one resource, names the owning
// provider as both submitter and assignee. Each direct write is its own operation, so writes that follow one another, as
// the regression suite's create, update, delete and recreate of a secret store do, all reach the
// provider's store even while the earlier operations are still held.
func TestFrontendIngressAdmitsDirectWritesOfTheSameResource(t *testing.T) {
	h := newHarness(t)
	store := dataaccess.NewComponentStore(h.client(t, applicationsRP))
	handler := h.frontend(t, "ucp", func(w http.ResponseWriter, r *http.Request) {
		existing, err := store.Get(r.Context(), ingressPath)
		if err != nil && !errors.Is(err, &database.ErrNotFound{ID: ingressPath}) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		obj := &database.Object{Metadata: database.Metadata{ID: ingressPath}, Data: map[string]any{}}
		switch {
		case existing == nil && r.Method == http.MethodDelete:
		case existing == nil:
			err = store.Save(r.Context(), obj, database.WithCreateOnly())
		case r.Method == http.MethodDelete:
			err = store.Delete(r.Context(), ingressPath, database.WithETag(existing.ETag))
		default:
			err = store.Save(r.Context(), obj, database.WithETag(existing.ETag))
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	const containerDelete = "Applications.Core/containers/delete"
	for i, step := range []struct{ method, action, body string }{
		{http.MethodPut, containerWrite, ingressBody},
		{http.MethodPut, containerWrite, `{"properties":{"application":"/app","env":"x"}}`},
		{http.MethodDelete, containerDelete, ""},
		{http.MethodPut, containerWrite, ingressBody},
		{http.MethodDelete, containerDelete, ""},
	} {
		envelope := h.direct(t, step.method, step.action, step.body)
		w := serve(t, handler, step.method, step.body, header(t, envelope))
		require.Equal(t, http.StatusOK, w.Code, "step %d: %s", i, w.Body.String())
		require.Equal(t, model.OperationSucceeded, h.status(t, envelope), "step %d", i)
		_, err := h.state.Get(t.Context(), ingressPath)
		if step.method == http.MethodDelete {
			require.ErrorIs(t, err, &database.ErrNotFound{ID: ingressPath}, "step %d", i)
		} else {
			require.NoError(t, err, "step %d", i)
		}
	}
}

// An asynchronous PATCH runs through the real client's held lifecycle: UCP saves the resource
// under the claimed operation and queues it as the provider's PATCH operation with its input.
func TestFrontendIngressStartsAsyncPatch(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.state.Save(t.Context(), &database.Object{
		Metadata: database.Metadata{ID: ingressPath}, Data: map[string]any{"name": "web"},
	}))
	client := h.client(t, applicationsRP)
	const patch = `{"properties":{"application":"/app","env":"x"}}`
	handler := h.frontend(t, "ucp", func(w http.ResponseWriter, r *http.Request) {
		existing, err := h.state.Get(r.Context(), ingressPath)
		require.NoError(t, err)
		_, err = client.StartHeldAsync(r.Context(), dataaccess.Object{ID: ingressPath, Data: []byte(patch)}, existing.ETag, time.Minute)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	envelope := h.direct(t, http.MethodPatch, containerWrite, patch)
	w := serve(t, handler, http.MethodPatch, patch, header(t, envelope))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	saved, err := h.state.Get(t.Context(), ingressPath)
	require.NoError(t, err)
	require.Equal(t, "x", saved.Data.(map[string]any)["properties"].(map[string]any)["env"])

	message, err := h.queued.Dequeue(t.Context(), queue.QueueClientConfig{})
	require.NoError(t, err)
	var request ctrl.Request
	require.NoError(t, json.Unmarshal(message.Data, &request))
	require.Equal(t, v1.OperationType{Type: "Applications.Core/containers", Method: v1.OperationPatch}.String(), request.OperationType)
	require.Equal(t, http.MethodPatch, request.Execution.Work.Input.Method)
	require.JSONEq(t, patch, string(request.Execution.Work.Input.Body))
}

func TestFrontendIngressReleasesARejectedRequestsOperation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handoff bool
		code    int
		want    model.OperationStatus
		retried bool
	}{
		{name: "rejected without hand-off", code: http.StatusServiceUnavailable, want: model.OperationQueued, retried: true},
		{name: "rejected after hand-off", handoff: true, code: http.StatusInternalServerError, want: model.OperationQueued},
		{name: "synchronous success", code: http.StatusOK, want: model.OperationSucceeded},
		{name: "implicit synchronous success", want: model.OperationSucceeded},
		{name: "accepted after hand-off", handoff: true, code: http.StatusAccepted, want: model.OperationQueued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			client := h.client(t, applicationsRP)
			calls := 0
			handler := h.frontend(t, "ucp", func(w http.ResponseWriter, r *http.Request) {
				calls++
				if tc.handoff {
					_, err := client.StartHeldAsync(r.Context(), dataaccess.Object{ID: ingressPath, Data: []byte(ingressBody)}, "", time.Minute)
					require.NoError(t, err)
				}
				if tc.code != 0 {
					w.WriteHeader(tc.code)
				}
			})

			envelope := h.direct(t, http.MethodPut, containerWrite, ingressBody)
			w := serve(t, handler, http.MethodPut, ingressBody, header(t, envelope))
			require.Equal(t, max(tc.code, http.StatusOK), w.Code, w.Body.String())
			require.Equal(t, tc.want, h.status(t, envelope))
			if !tc.retried {
				return
			}

			// The caller's retry of the same callback runs the controller again and gets its
			// error, rather than a conflict or a replayed success.
			w = serve(t, handler, http.MethodPut, ingressBody, header(t, envelope))
			require.Equal(t, tc.code, w.Code, w.Body.String())
			require.Equal(t, 2, calls)
			require.Equal(t, model.OperationQueued, h.status(t, envelope))
		})
	}
}

func TestFrontendIngressDoesNotDispatchCompletedWork(t *testing.T) {
	h := newHarness(t)
	op := h.queue(t, ingressPath, applicationsRP)
	handler, seen := h.provider(t, "ucp")
	// The operation completes between the provider's verification and its claim, as a duplicate
	// delivery would observe.
	h.beforeClaim = func() {
		h.beforeClaim = nil
		held := h.claim(t, op, applicationsRP)
		_, err := h.store.CompleteOperation(t.Context(), held.Envelope, applicationsRP+".radius-system.svc", held.Attempt,
			model.OperationSucceeded, json.RawMessage(`{"name":"web"}`))
		require.NoError(t, err)
	}

	w := serve(t, handler, http.MethodPut, ingressBody, header(t, op.Envelope))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"name":"web"}`, w.Body.String())
	require.False(t, seen.called)
}

func TestFrontendIngressDeniesWithoutReachingTheController(t *testing.T) {
	for _, tt := range []struct {
		name, caller, assignee, body string
		direct                       bool
		header                       func(model.Envelope) string
		code                         string
	}{
		{name: "missing envelope", header: func(model.Envelope) string { return "" }, code: v1.CodeOperationNotAssigned},
		{name: "malformed envelope", header: func(model.Envelope) string { return "v=1;recordId=nope" }, code: v1.CodeOperationNotAssigned},
		{name: "oversize envelope", code: v1.CodeOperationNotAssigned, header: func(e model.Envelope) string {
			return "v=1;recordId=" + e.RecordID + ";operationId=" + e.OperationID + ";" + strings.Repeat("x", model.MaxEnvelopeHeaderBytes)
		}},
		{name: "caller is not UCP", caller: "dynamic-rp", code: v1.CodeAuthorizationFailed},
		{name: "operation assigned to another component", assignee: "dynamic-rp", code: v1.CodeOperationNotAssigned},
		{name: "body differs from the approved input", body: `{"properties":{"application":"/evil"}}`, code: v1.CodeOperationInputMismatch},
		{name: "body differs from the approved direct input", direct: true, body: `{"properties":{"application":"/evil"}}`, code: v1.CodeOperationInputMismatch},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			var envelope model.Envelope
			if tt.direct {
				envelope = h.direct(t, http.MethodPut, containerWrite, ingressBody)
			} else {
				envelope = h.queue(t, ingressPath, cmp.Or(tt.assignee, applicationsRP)).Envelope
			}
			handler, seen := h.provider(t, cmp.Or(tt.caller, "ucp"))
			value := header(t, envelope)
			if tt.header != nil {
				value = tt.header(envelope)
			}
			claims := 0
			h.beforeClaim = func() { claims++ }

			w := serve(t, handler, http.MethodPut, cmp.Or(tt.body, ingressBody), value)
			require.Equal(t, authz.StatusForCode(tt.code), w.Code, w.Body.String())
			var response v1.ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response), w.Body.String())
			require.NotNil(t, response.Error, w.Body.String())
			require.Equal(t, tt.code, response.Error.Code)
			require.False(t, seen.called, "the controller must not run")
			require.Zero(t, claims, "a denied request never claims")
			require.Equal(t, model.OperationQueued, h.status(t, envelope))
		})
	}
}

func TestFrontendIngressPassesReadsThrough(t *testing.T) {
	handler, seen := newHarness(t).provider(t, "ucp")
	w := serve(t, handler, http.MethodGet, "", "")
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.True(t, seen.called)
	require.Empty(t, seen.held.Envelope.OperationID)
}

func TestFrontendIngressRequiresAClient(t *testing.T) {
	_, err := dataaccess.NewFrontendIngress(nil, applicationsRP)
	require.Error(t, err)
	_, err = dataaccess.NewFrontendIngress(newTokenClient(t, "http://ucp:9444", applicationsRP), "Not A Component")
	require.Error(t, err)
}

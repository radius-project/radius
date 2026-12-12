// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	internal "github.com/radius-project/radius/pkg/ucp/internal/dataaccess"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
	"github.com/stretchr/testify/require"
)

const (
	appsScope      = "/planes/radius/local/resourcegroups/g"
	containerID    = appsScope + "/providers/Applications.Core/containers/web"
	otherID        = appsScope + "/providers/Applications.Core/containers/other"
	applicationsRP = "applications-rp"
)

// applicationsRPHarness runs the real UCP data-access handler, execution
// store and verifier behind HTTP, and calls it with the real client. Only the
// token check is a test double: it maps a fixed bearer token to the identity
// UCP's authenticator would install.
type applicationsRPHarness struct {
	now       time.Time
	state     database.Client
	store     *executionstore.Store
	server    *httptest.Server
	operation dataaccess.Operation
}

func newApplicationsRPHarness(t *testing.T) *applicationsRPHarness {
	t.Helper()
	h := &applicationsRPHarness{now: time.Now().UTC().Truncate(time.Second), state: inmemory.NewClient()}
	now := func() time.Time { return h.now }
	h.store = executionstore.NewStore(inmemory.NewClient(), now)
	identity, err := internal.NewContextIdentity("radius-system")
	require.NoError(t, err)
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	service, err := internal.NewService(internal.Options{
		Database: h.state, Reader: h.store.Reader, Inventory: h.store, Identity: identity,
		Catalog: catalog, Location: "global", Now: now,
	})
	require.NoError(t, err)
	router, err := executionstore.NewConfiguredRouter("ucp.radius-system.svc", []executionstore.ComponentOwnership{
		{Component: applicationsRP + ".radius-system.svc", Namespaces: []string{"Applications.Core"}},
		{Component: "dynamic-rp.radius-system.svc", Namespaces: []string{"Contoso.Example"}},
	})
	require.NoError(t, err)
	readAuthority, err := executionstore.NewDependencyReadAuthority(executionstore.DependencyReadOptions{
		Store: h.store, Identity: identity, Router: router, Dependencies: dependency.NewResolver(),
		Now: now, ComponentMode: authz.ModeEnforce,
	})
	require.NoError(t, err)
	reader, err := internal.NewResourceReader(h.state, readAuthority)
	require.NoError(t, err)
	handler, err := internal.NewHandler(service, reader, identity)
	require.NoError(t, err)
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		component, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer token-for-")
		ctx := r.Context()
		if ok {
			ctx = authz.WithIdentity(ctx, authz.Identity{Component: component, Namespace: "radius-system"})
		}
		handler.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(h.server.Close)
	h.operation = h.assign(t, containerID, "PUT", applicationsRP)
	return h
}

// assign records an approved deployment of target and lets component claim its operation.
func (h *applicationsRPHarness) assign(t *testing.T, target, method, component string) dataaccess.Operation {
	t.Helper()
	action := "Applications.Core/containers/write"
	work := model.RoutedWork{ResourceID: target, Action: action, Input: model.Input{
		Method: method, Path: target, APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{"application":"/app"}}`),
	}}
	record, etag, err := h.store.CreateRecord(t.Context(), model.Approval{
		Subject: "user", Submitter: "bicep-de.radius-system.svc", Application: "/app", Environment: "/env",
		TemplateDigest: "sha256:fixture", Actions: []string{action}, Targets: []string{target},
		Bounds: []model.ActionTarget{{Action: action, Target: target}}, Routes: []model.ActionTarget{{Action: action, Target: target}},
	}, h.now.Add(time.Hour))
	require.NoError(t, err)
	holder := component + ".radius-system.svc"
	binding, err := model.BindInput(strings.ToLower(target), action, holder, work.Input)
	require.NoError(t, err)
	op, _, err := h.store.CreateOperation(t.Context(), record.ID, etag, binding)
	require.NoError(t, err)
	claim, err := h.store.ClaimOperation(t.Context(), op.Envelope(), holder, work, time.Minute)
	require.NoError(t, err)
	return dataaccess.Operation{Envelope: op.Envelope(), Attempt: claim.Attempt(), Work: work}
}

// client returns the real data-access client authenticated as component.
func (h *applicationsRPHarness) client(t *testing.T, component string) *dataaccess.Client {
	t.Helper()
	tokens := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokens, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokens, "ucp", "token"), []byte("token-for-"+component), 0o600))
	client, err := dataaccess.NewClient(h.server.URL, authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: "radius-system", TokenDirectory: tokens,
	})
	require.NoError(t, err)
	return client
}

func (h *applicationsRPHarness) stored(t *testing.T, id string) *database.Object {
	t.Helper()
	obj, err := h.state.Get(t.Context(), id)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	}
	require.NoError(t, err)
	return obj
}

func requireDenied(t *testing.T, err error, codes ...string) {
	t.Helper()
	var remote *dataaccess.RemoteError
	require.ErrorAs(t, err, &remote)
	require.Contains(t, []int{http.StatusForbidden, http.StatusConflict}, remote.Status, remote.Error())
	if len(codes) != 0 {
		require.Contains(t, codes, remote.Details.Code, remote.Error())
	}
}

func TestApplicationsRPAssignedWriteSucceeds(t *testing.T) {
	h := newApplicationsRPHarness(t)
	rp := h.client(t, applicationsRP)

	saved, err := rp.Save(t.Context(), dataaccess.Save{Operation: h.operation, CreateOnly: true,
		Object: dataaccess.Object{ID: containerID, Data: json.RawMessage(`{"properties":{"provisioningState":"Accepted"}}`)}})
	require.NoError(t, err)
	require.NotEmpty(t, saved.ETag)

	got, err := rp.Get(t.Context(), dataaccess.Read{Target: containerID})
	require.NoError(t, err)
	require.Equal(t, saved.ETag, got.ETag)

	_, err = rp.Save(t.Context(), dataaccess.Save{Operation: h.operation, ETag: saved.ETag,
		Object: dataaccess.Object{ID: containerID, Data: json.RawMessage(`{"properties":{"provisioningState":"Updating"}}`)}})
	require.NoError(t, err)

	require.NoError(t, rp.SetState(t.Context(), dataaccess.State{Operation: h.operation, Target: containerID, State: "Succeeded"}))
	stored := h.stored(t, containerID)
	require.NotNil(t, stored)
	require.Contains(t, string(mustJSON(t, stored.Data)), `"provisioningState":"Succeeded"`)
}

func TestApplicationsRPUnassignedWritesAreDeniedAndLeaveStateUnchanged(t *testing.T) {
	h := newApplicationsRPHarness(t)
	rp := h.client(t, applicationsRP)
	saved, err := rp.Save(t.Context(), dataaccess.Save{Operation: h.operation, CreateOnly: true,
		Object: dataaccess.Object{ID: containerID, Data: json.RawMessage(`{"properties":{"value":"original"}}`)}})
	require.NoError(t, err)
	before := mustJSON(t, h.stored(t, containerID))

	tamper := func(edit func(*dataaccess.Operation)) dataaccess.Operation {
		op := h.operation
		op.Work.Input.Body = append([]byte(nil), op.Work.Input.Body...)
		edit(&op)
		return op
	}
	rogueBody := json.RawMessage(`{"properties":{"value":"rogue"}}`)

	cases := []struct {
		name   string
		caller string
		save   dataaccess.Save
		// code is the denial; empty only where the server rejects without a stable code.
		code string
	}{
		{name: "rogue component presents applications-rp's operation", caller: "dynamic-rp",
			save: dataaccess.Save{Operation: h.operation, ETag: saved.ETag, Object: dataaccess.Object{ID: containerID, Data: rogueBody}}, code: "OperationNotAssigned"},
		{name: "unauthenticated caller", caller: "not-a-component",
			save: dataaccess.Save{Operation: h.operation, ETag: saved.ETag, Object: dataaccess.Object{ID: containerID, Data: rogueBody}}, code: "InvalidAuthenticationInfo"},
		{name: "assigned operation writes an unassigned deployment", caller: applicationsRP,
			save: dataaccess.Save{Operation: h.operation, CreateOnly: true, Object: dataaccess.Object{ID: otherID, Data: rogueBody}}, code: "GrantScopeExceeded"},
		{name: "routed input differs from the approved input", caller: applicationsRP,
			save: dataaccess.Save{Operation: tamper(func(op *dataaccess.Operation) { op.Work.Input.Body = []byte(`{"properties":{"application":"/evil"}}`) }),
				ETag: saved.ETag, Object: dataaccess.Object{ID: containerID, Data: rogueBody}}, code: "OperationInputMismatch"},
		{name: "stale attempt generation", caller: applicationsRP,
			save: dataaccess.Save{Operation: tamper(func(op *dataaccess.Operation) { op.Attempt.Generation++ }),
				ETag: saved.ETag, Object: dataaccess.Object{ID: containerID, Data: rogueBody}}, code: "OperationNotAssigned"},
		{name: "operation not bound", caller: applicationsRP,
			save: dataaccess.Save{ETag: saved.ETag, Object: dataaccess.Object{ID: containerID, Data: rogueBody}}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := h.client(t, tt.caller).Save(t.Context(), tt.save)
			require.Error(t, err)
			if tt.code != "" {
				var remote *dataaccess.RemoteError
				require.ErrorAs(t, err, &remote)
				require.Equal(t, tt.code, remote.Details.Code, remote.Error())
			}
			require.JSONEq(t, string(before), string(mustJSON(t, h.stored(t, containerID))))
			require.Nil(t, h.stored(t, otherID))
		})
	}

	t.Run("rogue delete", func(t *testing.T) {
		err := h.client(t, "dynamic-rp").Delete(t.Context(), dataaccess.Target{Operation: h.operation, Target: containerID, ETag: saved.ETag})
		requireDenied(t, err, "OperationNotAssigned")
		require.JSONEq(t, string(before), string(mustJSON(t, h.stored(t, containerID))))
	})
	t.Run("rogue state change", func(t *testing.T) {
		err := h.client(t, "dynamic-rp").SetState(t.Context(), dataaccess.State{Operation: h.operation, Target: containerID, State: "Failed"})
		requireDenied(t, err, "OperationNotAssigned")
		require.JSONEq(t, string(before), string(mustJSON(t, h.stored(t, containerID))))
	})
	t.Run("revoked deployment", func(t *testing.T) {
		record, etag, err := h.store.GetRecord(t.Context(), h.operation.Envelope.RecordID)
		require.NoError(t, err)
		_, err = h.store.EndRecord(t.Context(), record.ID, etag, model.RecordRevoked)
		require.NoError(t, err)
		_, err = rp.Save(t.Context(), dataaccess.Save{Operation: h.operation, ETag: saved.ETag,
			Object: dataaccess.Object{ID: containerID, Data: rogueBody}})
		requireDenied(t, err, "ExecutionRecordNotActive")
		require.JSONEq(t, string(before), string(mustJSON(t, h.stored(t, containerID))))
	})
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return data
}

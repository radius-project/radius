// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/to"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
	"github.com/stretchr/testify/require"
)

const callbackSubmitter = "bicep-de.radius-system.svc"

// callbackWork stands in for the user, work resolver and policy adapters, which have no
// production implementation yet. It approves one container write.
type callbackWork struct{ bounds executionstore.WorkBounds }

func (callbackWork) Initiator(context.Context) (authorization.Identity, bool) {
	return authorization.Identity{Principal: api.Principal{
		Type: to.Ptr(api.PrincipalTypeUser), Issuer: to.Ptr("kubernetes:cluster-id"), Subject: to.Ptr("alice"),
	}}, true
}

func (callbackWork) Component(context.Context) (string, bool) { return callbackSubmitter, true }

func (w callbackWork) Resolve(ctx context.Context, _ api.Principal) (authorization.Identity, error) {
	identity, _ := w.Initiator(ctx)
	return identity, nil
}

func (w callbackWork) Expand(context.Context, *http.Request) (executionstore.DeploymentPlan, error) {
	return executionstore.DeploymentPlan{
		Bounds: w.bounds, Requests: []executionstore.Route{{Method: http.MethodPut, Path: ingressPath}},
		ExpiresAt: time.Now().Add(time.Hour),
	}, nil
}

func (w callbackWork) Callback(context.Context, executionstore.CallbackWork) (executionstore.WorkBounds, []authorization.Check, error) {
	return w.bounds, nil, nil
}

func (callbackWork) EvaluateChecks(_ func() (authorization.Identity, error), checks []authorization.Check) (authorization.CheckEvaluation, error) {
	decisions := make([]authorization.Decision, len(checks))
	for i, check := range checks {
		decisions[i] = authorization.Decision{Check: check, Allowed: true}
	}
	return authorization.CheckEvaluation{Mode: api.UserAuthorizationModeEnforce, Decisions: decisions}, nil
}

// rootAnchor creates and claims the submitter's root operation, which a callback must name
// together with its lease attempt.
func (h *harness) rootAnchor(t *testing.T, recordID string) executionstore.CallbackAnchor {
	t.Helper()
	record, etag, err := h.store.GetRecord(t.Context(), recordID)
	require.NoError(t, err)
	bound := record.Approval.Bounds[0]
	work := model.RoutedWork{ResourceID: bound.Target, Action: bound.Action,
		Input: model.Input{Method: http.MethodPut, Path: bound.Target, APIVersion: ingressVersion, Body: []byte(`{"properties":{}}`)}}
	binding, err := model.BindInput(bound.Target, bound.Action, callbackSubmitter, work.Input)
	require.NoError(t, err)
	op, _, err := h.store.CreateOperation(t.Context(), record.ID, etag, binding)
	require.NoError(t, err)
	held := h.claim(t, dataaccess.Operation{Envelope: op.Envelope(), Work: work}, "bicep-de")
	return executionstore.CallbackAnchor{Envelope: held.Envelope, Attempt: held.Attempt}
}

// roundTripper serves UCP's outbound request with the provider's handler.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A header-bound callback in enforce passes B13's binder in UCP's Radius proxy, crosses the B12
// envelope transport and is verified and claimed by the provider's ingress. Providers install the
// ingress only in enforce; in dryRun they keep the direct path and take no envelope.
func TestRoutedCallbackReachesProviderIngress(t *testing.T) {
	h := newHarness(t)
	work := callbackWork{bounds: executionstore.WorkBounds{
		Application:    "/planes/radius/local/resourceGroups/G/providers/Applications.Core/applications/app",
		Environment:    "/planes/radius/local/resourceGroups/G/providers/Applications.Core/environments/env",
		TemplateDigest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}}
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	now := func() time.Time { return h.now }

	// Root records have no execution route: B17's preflight-bound approval issues them.
	authority, err := executionstore.NewAuthority(executionstore.AuthorityOptions{
		Store: h.store, Catalog: catalog, Identities: work, Subjects: work, Work: work, Policy: work,
		Submitter: callbackSubmitter, Now: now, ComponentMode: authz.ModeEnforce,
	})
	require.NoError(t, err)
	record, err := authority.Issue(t.Context(), httptest.NewRequest(http.MethodPut, ingressPath, nil))
	require.NoError(t, err)

	runtime := executionstore.NewRuntime(executionstore.RuntimeOptions{
		ComponentMode: authz.ModeEnforce, Store: h.store, Catalog: catalog,
		Subjects: work, Work: work, Policy: work, Router: h.router, Dependencies: dependency.NewResolver(),
		Submitter: callbackSubmitter, Now: now,
		// Provider-write isolation is verified by the revocation gate, not exercised here.
		IsolationReadiness: func(context.Context) error { return nil },
	})
	provider, seen := h.provider(t, "ucp")
	transport, err := executionstore.NewEnvelopeTransport(roundTripper(func(r *http.Request) (*http.Response, error) {
		forwarded := httptest.NewRequestWithContext(t.Context(), r.Method, r.URL.RequestURI(), r.Body)
		forwarded.Header = r.Header.Clone()
		w := httptest.NewRecorder()
		provider.ServeHTTP(w, forwarded)
		return w.Result(), nil
	}), "radius-system", []string{applicationsRP, "dynamic-rp"})
	require.NoError(t, err)

	submitter := authz.WithIdentity(t.Context(), authz.Identity{Component: "bicep-de", Namespace: "radius-system"})
	callback := httptest.NewRequestWithContext(submitter, http.MethodPut,
		"http://"+applicationsRP+".radius-system.svc"+ingressPath+"?api-version="+ingressVersion, strings.NewReader(ingressBody))
	anchor := h.rootAnchor(t, record.ID)
	attemptHeader, err := model.FormatAttemptHeader(anchor.Attempt)
	require.NoError(t, err)
	callback.Header.Set(model.EnvelopeHeader, header(t, anchor.Envelope))
	callback.Header.Set(executionstore.AttemptHeader, attemptHeader)
	callback.Header.Set(executionstore.RecordHeader, record.ID)
	bound, denied := runtime.BindProxyRequest(callback, ingressPath)
	require.Nil(t, denied)
	response, err := transport.RoundTrip(bound)
	require.NoError(t, err)
	defer response.Body.Close()

	require.Equal(t, http.StatusCreated, response.StatusCode)
	require.True(t, seen.called)
	require.Equal(t, record.ID, seen.held.Envelope.RecordID)
	require.Empty(t, seen.header, "the envelope header is not passed to the controller")
	// The provider claimed the operation UCP bound. A leased operation belongs to its holder, so UCP
	// never terminalizes it from the provider's HTTP response; the provider's ingress completed its
	// synchronous success before answering.
	require.Equal(t, model.OperationSucceeded, h.status(t, seen.held.Envelope))
}

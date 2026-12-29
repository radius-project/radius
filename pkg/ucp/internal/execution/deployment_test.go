/*
Copyright 2026 The Radius Authors.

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

package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
)

const (
	deploymentTarget     = authorityScope + "/providers/Microsoft.Resources/deployments/app"
	deploymentAPIVersion = "2020-10-01"
	deploymentBody       = `{"properties":{"mode":"Incremental","template":{"resources":{}}}}`
)

// deploymentRuntime returns an enforcing runtime whose work adapter expands a
// deployment PUT into the deployment itself and one container, and whose
// router assigns deployments to the submitter, as the chart's bicep-de owner
// entry does.
func deploymentRuntime(t *testing.T) (*authorityFixture, *Runtime) {
	t.Helper()
	f, r := enforcedRuntime(t)
	f.plan.Requests = []Route{{Method: http.MethodPut, Path: deploymentTarget}, {Method: http.MethodPut, Path: authorityTarget}}
	r.options.Router = &routerFake{owners: map[string]string{
		"applications.core/containers":    testOwner,
		"microsoft.resources/deployments": f.component,
	}}
	return f, r
}

func deploymentRequest(ctx context.Context, path, body string) *http.Request {
	return httptest.NewRequest(http.MethodPut, "http://bicep-de"+path+"?api-version="+deploymentAPIVersion, strings.NewReader(body)).WithContext(ctx)
}

func deploymentTransport(t *testing.T) (*recordingTransport, http.RoundTripper) {
	t.Helper()
	next := &recordingTransport{}
	transport, err := NewEnvelopeTransport(next, "radius-system", []string{"applications-rp", "dynamic-rp", "bicep-de"})
	require.NoError(t, err)
	return next, transport
}

func routedOp(req *http.Request) *model.Operation {
	bound, ok := req.Context().Value(routedOperationKey{}).(routedOperation)
	if !ok {
		return nil
	}
	return bound.op
}

func applyResponse(t *testing.T, response rest.Response) *httptest.ResponseRecorder {
	t.Helper()
	require.NotNil(t, response)
	w := httptest.NewRecorder()
	require.NoError(t, response.Apply(t.Context(), w, httptest.NewRequest(http.MethodPut, "/", nil)))
	return w
}

func storedRecords(t *testing.T, s *Store) map[string]model.Record {
	t.Helper()
	records := map[string]model.Record{}
	require.NoError(t, s.each(t.Context(), model.RecordType, func(obj database.Object) error {
		var r model.Record
		require.NoError(t, obj.As(&r))
		records[r.ID] = r
		return nil
	}))
	return records
}

// bindDeployment binds a deployment PUT and returns its record and operation.
func bindDeployment(t *testing.T, r *Runtime, ctx context.Context, path string) (*model.Record, *model.Operation) {
	t.Helper()
	out, response := bindProxy(r, deploymentRequest(ctx, path, deploymentBody))
	require.Nil(t, response)
	op := routedOp(out)
	require.NotNil(t, op)
	record, _, err := r.options.Store.GetRecord(t.Context(), op.RecordID)
	require.NoError(t, err)
	return record, op
}

func TestDeploymentApprovalBindsRootRecord(t *testing.T) {
	f, r := deploymentRuntime(t)
	alice := requestHeaderContext(t, t.Context(), "alice")
	next, transport := deploymentTransport(t)

	// An inbound envelope makes the PUT a callback, so a forged one is
	// denied rather than stripped and approved as a new deployment.
	forged := deploymentRequest(alice, deploymentTarget, deploymentBody)
	forged.Header.Set(model.EnvelopeHeader, "forged")
	out, response := bindProxy(r, forged)
	require.Nil(t, out)
	requireHTTPCode(t, applyResponse(t, response), http.StatusForbidden, v1.CodeOperationNotAssigned)
	require.Empty(t, storedRecords(t, r.options.Store))

	req := deploymentRequest(alice, deploymentTarget, deploymentBody)
	out, response = bindProxy(r, req)
	require.Nil(t, response)
	require.Empty(t, out.Header.Values(RecordHeader))
	op := routedOp(out)
	require.NotNil(t, op)

	_, err := transport.RoundTrip(out)
	require.NoError(t, err)
	var env model.Envelope
	require.NoError(t, json.Unmarshal(mustDecodeHeader(t, next.req.Header.Get(model.EnvelopeHeader)), &env))
	require.Equal(t, op.Envelope(), env)
	forwarded, err := io.ReadAll(next.req.Body)
	require.NoError(t, err)
	require.Equal(t, deploymentBody, string(forwarded))

	read := stored(t, r.options.Store, env)
	require.Equal(t, f.component, read.Operation.Approval.AssignedComponent)
	require.Equal(t, strings.ToLower(deploymentTarget), read.Operation.Approval.ResourceID)
	require.Equal(t, "Microsoft.Resources/deployments/write", read.Operation.Approval.Action)
	require.Equal(t, model.OperationQueued, read.Operation.Status)

	record := read.Record
	identity, ok := authorization.IdentityFromContext(alice)
	require.True(t, ok)
	subject, err := encodeSubject(identity.Principal)
	require.NoError(t, err)
	require.Equal(t, subject, record.Approval.Subject)
	require.Equal(t, f.component, record.Approval.Submitter)
	require.Empty(t, record.Approval.ParentRecordID)
	require.Nil(t, record.Approval.Provenance)
	require.Equal(t, f.plan.ExpiresAt, record.ExpiresAt)
	require.Equal(t, f.bounds.TemplateDigest, record.Approval.TemplateDigest)
	require.True(t, slices.ContainsFunc(record.Approval.Bounds, func(b model.ActionTarget) bool {
		return b.Action == "Microsoft.Resources/deployments/write" && model.SameID(b.Target, deploymentTarget)
	}))
	// The user overlay saw every expanded check, including the deployment.
	require.Len(t, f.policyChecks, 2)
}

func TestDeploymentBoundIdentity(t *testing.T) {
	_, r := deploymentRuntime(t)
	action := "Microsoft.Resources/deployments/write"
	target := deploymentTarget + "-sk"
	for _, tc := range []struct {
		name   string
		action string
		target string
		want   bool
	}{
		{"exact", action, target, true},
		{"ASCII case", strings.ToUpper(action), strings.ToUpper(target), true},
		{"long s action", strings.Replace(action, "deployments", "deployment\u017f", 1), target, false},
		{"long s target", action, deploymentTarget + "-\u017fk", false},
		{"Kelvin canonical target", action, deploymentTarget + "-s\u212a", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bound := model.ActionTarget{Action: tc.action, Target: tc.target}
			approval := model.Approval{
				Actions: []string{bound.Action},
				Targets: []string{bound.Target},
				Bounds:  []model.ActionTarget{bound},
				Routes:  []model.ActionTarget{bound},
			}
			got, ok := plannedRoute(r.options.Catalog, approval, authorization.Check{Permission: action, Target: target})
			require.Equal(t, tc.want, ok)
			if ok {
				require.Equal(t, bound, got)
			}
		})
	}
}

func TestDeploymentApprovalEnvelopeMismatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*http.Request)
	}{
		{"tampered body", func(req *http.Request) {
			req.Body = io.NopCloser(strings.NewReader(`{"properties":{"mode":"Complete"}}`))
		}},
		{"other destination", func(req *http.Request) { req.URL.Host = "applications-rp" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r := deploymentRuntime(t)
			next, transport := deploymentTransport(t)
			out, response := bindProxy(r, deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, deploymentBody))
			require.Nil(t, response)
			tc.change(out)
			_, err := transport.RoundTrip(out)
			require.ErrorIs(t, err, ErrEnvelopeBindingMismatch)
			require.Nil(t, next.req)
		})
	}
}

// Every header-less PUT that can reach the deployment engine on a radius
// plane is either bound or rejected; it is never forwarded unbound.
func TestDeploymentApprovalTrigger(t *testing.T) {
	candidates := map[string]*http.Request{
		"mixed case": deploymentRequest(t.Context(), "/Planes/Radius/local/ResourceGroups/dev/Providers/microsoft.resources/Deployments/app", deploymentBody),
		"escaped name": httptest.NewRequest(http.MethodPut,
			"http://bicep-de"+authorityScope+"/providers/Microsoft.Resources/deployments/a%2Fb?api-version="+deploymentAPIVersion, strings.NewReader(deploymentBody)),
		"escaped namespace": httptest.NewRequest(http.MethodPut,
			"http://bicep-de"+authorityScope+"/providers/Microsoft%2EResources/deployments/app?api-version="+deploymentAPIVersion, strings.NewReader(deploymentBody)),
		"extra query": httptest.NewRequest(http.MethodPut,
			"http://bicep-de"+deploymentTarget+"?api-version="+deploymentAPIVersion+"&x=1", strings.NewReader(deploymentBody)),
		"no api-version":   httptest.NewRequest(http.MethodPut, "http://bicep-de"+deploymentTarget, strings.NewReader(deploymentBody)),
		"plane scoped":     deploymentRequest(t.Context(), "/planes/radius/local/providers/Microsoft.Resources/deployments/app", deploymentBody),
		"trailing slash":   deploymentRequest(t.Context(), deploymentTarget+"/", deploymentBody),
		"deployment child": deploymentRequest(t.Context(), deploymentTarget+"/operations/x", deploymentBody),
	}
	for name, req := range candidates {
		t.Run(name, func(t *testing.T) {
			_, r := deploymentRuntime(t)
			out, response := bindProxy(r, req.WithContext(requestHeaderContext(t, t.Context(), "alice")))
			require.True(t, response != nil || routedOp(out) != nil, "forwarded unbound")
		})
	}

	unchanged := map[string]*http.Request{
		"delete":      httptest.NewRequest(http.MethodDelete, "http://bicep-de"+deploymentTarget+"?api-version="+deploymentAPIVersion, nil),
		"get":         httptest.NewRequest(http.MethodGet, "http://bicep-de"+deploymentTarget+"?api-version="+deploymentAPIVersion, nil),
		"post":        httptest.NewRequest(http.MethodPost, "http://bicep-de"+deploymentTarget+"/cancel?api-version="+deploymentAPIVersion, nil),
		"other plane": httptest.NewRequest(http.MethodPut, "http://bicep-de/planes/aws/aws/accounts/1/regions/r/providers/Microsoft.Resources/deployments/app?api-version="+deploymentAPIVersion, nil),
	}
	for name, req := range unchanged {
		t.Run(name, func(t *testing.T) {
			f, r := deploymentRuntime(t)
			req = req.WithContext(requestHeaderContext(t, t.Context(), "alice"))
			out, response := bindProxy(r, req)
			require.Nil(t, response)
			require.Same(t, req, out)
			require.Empty(t, storedRecords(t, f.store))
		})
	}
}

func TestDeploymentApprovalMissingAdapters(t *testing.T) {
	for _, tc := range []struct {
		adapter string
		remove  func(*Runtime)
	}{
		{AdapterStore, func(r *Runtime) { r.options.Store = nil }},
		{AdapterCatalog, func(r *Runtime) { r.options.Catalog = nil }},
		{AdapterWork, func(r *Runtime) { r.options.Work = nil }},
		{AdapterSubmitter, func(r *Runtime) { r.options.Submitter = "" }},
		{AdapterRouter, func(r *Runtime) { r.options.Router = nil }},
	} {
		t.Run(tc.adapter, func(t *testing.T) {
			f, r := deploymentRuntime(t)
			tc.remove(r)
			var missing *MissingAdaptersError
			require.ErrorAs(t, r.Missing(APIIssue), &missing)
			require.Equal(t, []string{tc.adapter}, missing.Missing)
			_, response := bindProxy(r, deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, deploymentBody))
			requireHTTPCode(t, applyResponse(t, response), http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable)
			require.Empty(t, storedRecords(t, f.store))
		})
	}
}

// The user overlay applies to issuance only when it is on, and a request that
// is not issued persists nothing.
func TestDeploymentApprovalIssueOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		ctx         func(*testing.T) context.Context
		change      func(*authorityFixture, *Runtime)
		status      int
		code        string
		evaluations int
	}{
		{name: "no user policy", change: func(_ *authorityFixture, r *Runtime) { r.options.Policy = nil }},
		{name: "user policy disabled", change: func(f *authorityFixture, _ *Runtime) {
			f.mode, f.denied = api.UserAuthorizationModeDisabled, true
		}},
		{name: "user policy dry run would deny", change: func(f *authorityFixture, _ *Runtime) {
			f.mode, f.denied = api.UserAuthorizationModeDryRun, true
		}, evaluations: 1},
		{name: "user policy allows", change: func(*authorityFixture, *Runtime) {}, evaluations: 1},
		{name: "user policy denies", change: func(f *authorityFixture, _ *Runtime) { f.denied = true },
			status: http.StatusForbidden, code: v1.CodeAuthorizationFailed, evaluations: 1},
		{name: "user policy stale", change: func(f *authorityFixture, _ *Runtime) {
			f.policyErr = authorization.ErrAuthorizationUnavailable
		}, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "preflight fails", change: func(f *authorityFixture, _ *Runtime) { f.workErr = errors.New("preflight failed") },
			status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "invalid bounds", change: func(f *authorityFixture, _ *Runtime) { f.plan.Bounds.TemplateDigest = "" },
			status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded},
		{name: "submitter without anchor", ctx: func(t *testing.T) context.Context { return componentContext(t.Context(), "bicep-de") },
			change: func(*authorityFixture, *Runtime) {}, status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		{name: "other component caller", ctx: func(t *testing.T) context.Context { return componentContext(t.Context(), "applications-rp") },
			change: func(*authorityFixture, *Runtime) {}, status: http.StatusUnauthorized, code: v1.CodeInvalidAuthenticationInfo},
		{name: "unauthenticated caller", ctx: func(t *testing.T) context.Context { return t.Context() },
			change: func(*authorityFixture, *Runtime) {}, status: http.StatusUnauthorized, code: v1.CodeInvalidAuthenticationInfo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := deploymentRuntime(t)
			tc.change(f, r)
			ctx := requestHeaderContext(t, t.Context(), "alice")
			if tc.ctx != nil {
				ctx = tc.ctx(t)
			}
			out, response := bindProxy(r, deploymentRequest(ctx, deploymentTarget, deploymentBody))
			require.Equal(t, tc.evaluations, f.evaluations)
			if tc.code != "" {
				requireHTTPCode(t, applyResponse(t, response), tc.status, tc.code)
				require.Empty(t, storedRecords(t, f.store))
				return
			}
			require.Nil(t, response)
			require.NotNil(t, routedOp(out))
			require.Len(t, storedRecords(t, f.store), 1)
		})
	}
}

// The deployment must be owned by the submitter; UCP checks this before it
// issues, so nothing is persisted.
func TestDeploymentApprovalRequiresSubmitterOwner(t *testing.T) {
	for _, tc := range []struct {
		name   string
		router ComponentRouter
		status int
		code   string
	}{
		{"owner is not the submitter", &routerFake{owners: map[string]string{"microsoft.resources/deployments": testOwner}},
			http.StatusForbidden, v1.CodeGrantScopeExceeded},
		{"unowned", &routerFake{}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable},
		{"router fails", &routerFake{err: errors.New("router unavailable")}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := deploymentRuntime(t)
			r.options.Router = tc.router
			_, response := bindProxy(r, deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, deploymentBody))
			requireHTTPCode(t, applyResponse(t, response), tc.status, tc.code)
			require.Empty(t, storedRecords(t, f.store))
			require.Zero(t, f.evaluations)
		})
	}
}

// A record issued for work that does not include the deployment itself is
// revoked rather than left active and unbound.
func TestDeploymentApprovalRevokesUnboundRecord(t *testing.T) {
	f, r := deploymentRuntime(t)
	f.plan.Requests = []Route{{Method: http.MethodPut, Path: authorityTarget}}
	_, response := bindProxy(r, deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, deploymentBody))
	requireHTTPCode(t, applyResponse(t, response), http.StatusForbidden, v1.CodeGrantScopeExceeded)
	records := storedRecords(t, f.store)
	require.Len(t, records, 1)
	for _, record := range records {
		require.Equal(t, model.RecordRevoked, record.Status)
	}
}

func TestDeploymentApprovalSupersedes(t *testing.T) {
	f, r := deploymentRuntime(t)
	other := authorityScope + "/providers/Microsoft.Resources/deployments/other"
	f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: other})
	alice := requestHeaderContext(t, t.Context(), "alice")
	bob := requestHeaderContext(t, t.Context(), "bob")
	tick := func() { *f.now = f.now.Add(time.Second) }

	first, firstOp := bindDeployment(t, r, alice, deploymentTarget)
	tick()
	bobs, _ := bindDeployment(t, r, bob, deploymentTarget)
	tick()
	otherRecord, _ := bindDeployment(t, r, alice, other)
	tick()
	second, _ := bindDeployment(t, r, alice, deploymentTarget)

	records := storedRecords(t, f.store)
	require.Equal(t, model.RecordRevoked, records[first.ID].Status)
	require.Equal(t, model.OperationCancelled, stored(t, f.store, firstOp.Envelope()).Operation.Status)
	for _, id := range []string{second.ID, bobs.ID, otherRecord.ID} {
		require.Equal(t, model.RecordActive, records[id].Status, id)
	}

	// Retries converge on one active record per deployment and initiator.
	for range 3 {
		tick()
		bindDeployment(t, r, alice, deploymentTarget)
	}
	active := 0
	for _, record := range storedRecords(t, f.store) {
		if record.Status == model.RecordActive && record.Approval.Subject == second.Approval.Subject {
			active++
		}
	}
	require.Equal(t, 2, active, "one for each of alice's deployments")
}

// getFailingDB fails reads of deployment approvals, which a claim needs.
type getFailingDB struct{ database.Client }

func (d getFailingDB) Get(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
	if strings.Contains(id, "/providers/"+deploymentApprovalType+"/") {
		return nil, errors.New("read failed")
	}
	return d.Client.Get(ctx, id, opts...)
}

func TestDeploymentApprovalSupersedeFailureRevokes(t *testing.T) {
	f, r := deploymentRuntime(t)
	r.options.Store = NewStore(getFailingDB{inmemory.NewClient()}, func() time.Time { return *f.now })
	_, response := bindProxy(r, deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, deploymentBody))
	requireHTTPCode(t, applyResponse(t, response), http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	records := storedRecords(t, r.options.Store)
	require.Len(t, records, 1)
	for _, record := range records {
		require.Equal(t, model.RecordRevoked, record.Status)
	}
}

// A stored approval that names another deployment or an invalid record blocks
// the claim rather than being overwritten, and the new record is revoked.
func TestDeploymentApprovalInvalidClaimBlocks(t *testing.T) {
	f, r := deploymentRuntime(t)
	alice := requestHeaderContext(t, t.Context(), "alice")
	first, op := bindDeployment(t, r, alice, deploymentTarget)
	want := deploymentApproval{Subject: first.Approval.Subject, Submitter: first.Approval.Submitter,
		ResourceID: op.Approval.ResourceID, Action: op.Approval.Action}
	key, err := want.key()
	require.NoError(t, err)
	for name, stored := range map[string]deploymentApproval{
		"other deployment": {Subject: want.Subject, Submitter: want.Submitter, ResourceID: want.ResourceID + "x", Action: want.Action, RecordID: first.ID},
		"invalid record":   {Subject: want.Subject, Submitter: want.Submitter, ResourceID: want.ResourceID, Action: want.Action, RecordID: "x"},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, f.store.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: stored}))
			_, response := bindProxy(r, deploymentRequest(alice, deploymentTarget, deploymentBody))
			requireHTTPCode(t, applyResponse(t, response), http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
			require.Equal(t, []string{first.ID}, activeRoots(t, f.store, first.Approval.Subject))
		})
	}
}

// Component dryRun observes the approval: it expands and checks the
// deployment, persists nothing and always forwards the request unbound.
func TestDeploymentApprovalDryRun(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      func(*authorityFixture, *Runtime)
		evaluations int
	}{
		{"allowed", func(*authorityFixture, *Runtime) {}, 1},
		{"user policy would deny", func(f *authorityFixture, _ *Runtime) { f.denied = true }, 1},
		{"user policy stale", func(f *authorityFixture, _ *Runtime) { f.policyErr = authorization.ErrAuthorizationUnavailable }, 0},
		{"preflight fails", func(f *authorityFixture, _ *Runtime) { f.workErr = errors.New("preflight failed") }, 0},
		{"missing adapter", func(_ *authorityFixture, r *Runtime) { r.options.Work = nil }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := deploymentRuntime(t)
			r.options.ComponentMode = authz.ModeDryRun
			tc.change(f, r)
			next, transport := deploymentTransport(t)
			req := deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, deploymentBody)
			out, response := bindProxy(r, req)
			require.Nil(t, response)
			require.Same(t, req, out)
			require.Nil(t, routedOp(out))
			require.Equal(t, tc.evaluations, f.evaluations)
			require.Empty(t, storedRecords(t, f.store))

			_, err := transport.RoundTrip(out)
			require.NoError(t, err)
			require.Empty(t, next.req.Header.Values(model.EnvelopeHeader))
			forwarded, err := io.ReadAll(next.req.Body)
			require.NoError(t, err)
			require.Equal(t, deploymentBody, string(forwarded))
		})
	}

	t.Run("oversized body is forwarded intact", func(t *testing.T) {
		f, r := deploymentRuntime(t)
		r.options.ComponentMode = authz.ModeDryRun
		body := `{"x":"` + strings.Repeat("a", int(model.MaxRoutedBodyBytes)) + `"}`
		req := deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, body)
		out, response := bindProxy(r, req)
		require.Nil(t, response)
		require.Equal(t, 0, f.evaluations)
		forwarded, err := io.ReadAll(out.Body)
		require.NoError(t, err)
		require.True(t, bytes.Equal([]byte(body), forwarded))
	})
}

func TestPreviewPersistsNothing(t *testing.T) {
	f, a := newAuthorityFixture(t)
	a.options.ComponentMode = authz.ModeDryRun
	ctx := requestHeaderContext(t, t.Context(), "alice")
	a.options.Identities = ContextIdentities{}

	f.mode, f.denied = api.UserAuthorizationModeDryRun, true
	user, code := a.Preview(ctx, authorityRequest().WithContext(ctx))
	require.Equal(t, UserWouldDeny, user.Outcome)
	require.Empty(t, code)

	f.mode = api.UserAuthorizationModeEnforce
	user, code = a.Preview(ctx, authorityRequest().WithContext(ctx))
	require.Equal(t, UserDenied, user.Outcome)
	require.Equal(t, v1.CodeAuthorizationFailed, code)

	f.workErr = errors.New("preflight failed")
	_, code = a.Preview(ctx, authorityRequest().WithContext(ctx))
	require.Equal(t, v1.CodeAuthorizationUnavailable, code)
	f.workErr = ErrMalformedDeployment
	_, code = a.Preview(ctx, authorityRequest().WithContext(ctx))
	require.Equal(t, v1.CodeInvalid, code)
	f.workErr = &UnusablePlaneError{Plane: "local"}
	_, code = a.Preview(ctx, authorityRequest().WithContext(ctx))
	require.Equal(t, CodeExecutionAdapterUnavailable, code)

	f.workErr, f.mode, f.plan.Requests, f.plan.Reads = nil, api.UserAuthorizationModeDisabled, nil, nil
	logged, logs := observedContext(ctx)
	_, code = a.Preview(logged, authorityRequest().WithContext(ctx))
	require.Equal(t, v1.CodeGrantScopeExceeded, code)
	previews := logs.FilterMessage("Execution approval preview").All()
	require.Len(t, previews, 1)
	require.Equal(t, ReasonPlanEmpty, previews[0].ContextMap()[authz.LogFieldReason])
	require.Equal(t, callerForLog(ctx), previews[0].ContextMap()[authz.LogFieldCaller])
	require.Contains(t, callerForLog(ctx), "alice")
	require.Empty(t, storedRecords(t, f.store))
}

func TestDeploymentApprovalOff(t *testing.T) {
	f, r := deploymentRuntime(t)
	r.options.ComponentMode = authz.ModeOff
	req := deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, deploymentBody)
	out, response := bindProxy(r, req)
	require.Nil(t, response)
	require.Same(t, req, out)
	require.Nil(t, routedOp(out))
	require.Empty(t, storedRecords(t, f.store))
	require.Zero(t, f.evaluations)
}

func TestDeploymentApprovalStatus(t *testing.T) {
	_, r := deploymentRuntime(t)
	require.Empty(t, r.Status().Missing[APIIssue])
	require.Equal(t, []string{AdapterCatalog, AdapterRouter, AdapterStore, AdapterSubmitter, AdapterWork},
		NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce}).Status().Missing[APIIssue])
}

// A deployment approval activates the enforce epoch like every other
// execution API: it fails closed while an unconfirmed non-enforce latch is
// set and issues nothing.
func TestDeploymentApprovalRequiresEnforceEpoch(t *testing.T) {
	f, r := deploymentRuntime(t)
	token := serveNonEnforce(t, r.options.Store)
	alice := requestHeaderContext(t, t.Context(), "alice")

	_, response := bindProxy(r, deploymentRequest(alice, deploymentTarget, deploymentBody))
	require.NotNil(t, response, "a deployment is not forwarded while the latch is set")
	rec := httptest.NewRecorder()
	require.NoError(t, response.Apply(alice, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
	requireHTTPCode(t, rec, http.StatusServiceUnavailable, CodeExecutionModeFenced)
	require.NotContains(t, rec.Body.String(), token)
	require.Empty(t, storedRecords(t, f.store))
	require.Zero(t, f.evaluations)

	r.options.Store.WithNonEnforceConfirmation(token)
	record, _ := bindDeployment(t, r, alice, deploymentTarget)
	require.NotNil(t, record)
}

// A deployment whose caller spelling differs from the canonical escaping of
// the forwarded path is denied before approval, as a named callback is.
func TestDeploymentApprovalRejectsNonCanonicalEscapedPath(t *testing.T) {
	f, r := deploymentRuntime(t)
	alice := requestHeaderContext(t, t.Context(), "alice")
	req := deploymentRequest(alice, deploymentTarget, deploymentBody)
	escaped := strings.Replace(req.URL.EscapedPath(), "/deployments/app", "/deployments/%61pp", 1)

	_, response := r.BindProxyRequest(req, escaped)
	require.NotNil(t, response)
	rec := httptest.NewRecorder()
	require.NoError(t, response.Apply(alice, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
	requireHTTPCode(t, rec, http.StatusConflict, v1.CodeOperationInputMismatch)
	require.Empty(t, storedRecords(t, f.store))
	require.Zero(t, f.evaluations)
}

// Expand failures keep their public classes on the proxy path: a locally
// malformed deployment is a sanitized 400 and an unusable plane is a typed
// 503 naming only the plane. Neither creates a record.
func TestDeploymentApprovalExpandErrorClasses(t *testing.T) {
	const secret = "s3cr3t-value"
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"malformed", fmt.Errorf("%w: parameter %q", ErrMalformedDeployment, secret), http.StatusBadRequest, v1.CodeInvalid},
		{"unusable plane", fmt.Errorf("%w: %s", &UnusablePlaneError{Plane: "local"}, secret), http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := deploymentRuntime(t)
			f.workErr = tc.err
			alice := requestHeaderContext(t, t.Context(), "alice")
			_, response := bindProxy(r, deploymentRequest(alice, deploymentTarget, deploymentBody))
			require.NotNil(t, response)
			rec := httptest.NewRecorder()
			require.NoError(t, response.Apply(alice, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
			requireHTTPCode(t, rec, tc.status, tc.code)
			require.NotContains(t, rec.Body.String(), secret)
			require.Empty(t, storedRecords(t, f.store))
		})
	}
}

// A deployment approval checks isolation readiness before reading the body
// and validates the route before activating, so neither an unavailable
// isolation check nor a malformed deployment starts an enforce epoch.
func TestDeploymentApprovalDoesNotActivateEarly(t *testing.T) {
	for name, tc := range map[string]struct {
		ready   func(context.Context) error
		escaped func(*http.Request) string
		status  int
		code    string
	}{
		"isolation unavailable": {nil, func(req *http.Request) string { return req.URL.EscapedPath() },
			http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable},
		"malformed route": {isolationReady, func(req *http.Request) string {
			return strings.Replace(req.URL.EscapedPath(), "/deployments/app", "/deployments/%61pp", 1)
		}, http.StatusConflict, v1.CodeOperationInputMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			_, r := deploymentRuntime(t)
			r.options.Store = NewStore(inmemory.NewClient(), time.Now)
			r.options.IsolationReadiness = tc.ready
			alice := requestHeaderContext(t, t.Context(), "alice")
			req := deploymentRequest(alice, deploymentTarget, deploymentBody)
			_, response := r.BindProxyRequest(req, tc.escaped(req))
			requireHTTPCode(t, applyResponse(t, response), tc.status, tc.code)
			_, err := r.options.Store.db.Get(t.Context(), model.FenceKey())
			require.ErrorIs(t, err, &database.ErrNotFound{}, "no enforce epoch was activated")
			require.Empty(t, storedRecords(t, r.options.Store))
		})
	}
}

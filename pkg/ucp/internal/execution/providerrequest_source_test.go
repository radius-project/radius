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
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

// sourceProviderHarness is newProviderHarness under a controller source
// record: the deployment engine holds the record's source root, and
// applications-rp holds the engine's callback for authorityTarget.
func sourceProviderHarness(t *testing.T) (*providerHarness, *stubVerifier) {
	t.Helper()
	f, r, record, _, anchor := bindSourceRoot(t)
	v := r.options.Controller.Verifier.(*stubVerifier)
	next := &recordingTransport{}
	transport, err := NewEnvelopeTransport(next, "radius-system", []string{"applications-rp", "dynamic-rp", "bicep-de"})
	require.NoError(t, err)
	h := &contractHarness{f: f, r: r, next: next, transport: transport, submitter: componentContext(t.Context(), "bicep-de")}
	r.options.Router.(*routerFake).owners["radius.security/secrets"] = secretComponent
	envs := &fakeEnvironments{recipes: map[string]RecipeRegistration{
		strings.ToLower(providerEnvironment + " Applications.Core/containers default"): {Kind: "bicep", TemplatePath: recipeTemplatePath},
	}}
	r.options.Environments = envs
	held := claimRouted(t, h, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
	f.plan = DeploymentPlan{
		Bounds: WorkBounds{
			TemplateDigest:  "sha256:" + strings.Repeat("e", 64),
			ExpansionDigest: "sha256:" + strings.Repeat("f", 64),
		},
		Requests:  []Route{{Method: http.MethodPut, Path: recipeDeploymentPath}, {Method: http.MethodPut, Path: recipeResource}},
		ExpiresAt: f.now.Add(time.Hour),
	}
	*next = recordingTransport{}
	return &providerHarness{contractHarness: h, record: record, envs: envs, rp: componentContext(t.Context(), "applications-rp"), held: held}, v
}

// A provider holding an operation under a controller source may request its
// resource's recipe. The nested record keeps the source's provenance and
// policy generation, so UCP rechecks the source for it as for the parent,
// and the engine runs it as the nested record's source root.
func TestProviderRequestRecipeUnderControllerSource(t *testing.T) {
	h, v := sourceProviderHarness(t)
	h.next.status = http.StatusCreated
	calls := v.calls.Load()
	out, status, code := h.send(t, h.recipePut(t, declaration()))
	require.NotNil(t, out, "%d %s", status, code)
	require.Greater(t, v.calls.Load(), calls+1, "UCP verifies the source for the parent and the nested record")

	op := routedOp(out)
	require.NotNil(t, op)
	nested := h.nestedRecord(t, op)
	require.Equal(t, sourceRootOperationID(nested.ID), op.ID, "the engine runs the recipe as the nested record's source root")
	require.Empty(t, op.ParentOperationID)
	require.Equal(t, h.f.component, op.Approval.AssignedComponent)
	require.Equal(t, h.record.ID, nested.Approval.ParentRecordID)
	require.Equal(t, controllerComponent, nested.Approval.Submitter)
	require.Equal(t, h.record.Approval.Provenance, nested.Approval.Provenance)
	require.False(t, nested.Approval.DeleteOnly)
	require.True(t, model.PolicyBound(nested.Approval))
	require.Equal(t, h.record.PolicyGeneration, nested.PolicyGeneration)
	require.Equal(t, model.ProviderRequestRecipe, nested.Approval.ProviderRequest.Kind)
	require.NotNil(t, nested.Approval.Recipe)

	// The engine runs the recipe's writes under the nested source root.
	h.f.denied = true
	h.f.bounds = approvedBounds(nested.Approval)
	recipeAnchor := claimAnchor(t, h.f, h.r, op, requireRoutedInput(t, h.recipePut(t, declaration())))
	*h.next = recordingTransport{}
	req := stamped(t, h.submitter, recipeAnchor, http.MethodPut, "http://applications-rp"+recipeResource+"?api-version="+testAPIVersion, `{"properties":{}}`)
	written, response := bindProxy(h.r, req)
	if response != nil {
		status, code := denialOf(t, h.submitter, response)
		t.Fatalf("%d %s", status, code)
	}
	require.Equal(t, nested.ID, routedOp(written).RecordID)
	// The controller cannot run it.
	requireDenied(t, h.r, stamped(t, controllerContext(t), recipeAnchor, http.MethodPut,
		"http://applications-rp"+recipeResource+"?api-version="+testAPIVersion, `{"properties":{}}`),
		http.StatusForbidden, v1.CodeAuthorizationFailed)
}

// requireRoutedInput returns the input UCP binds req's operation to.
func requireRoutedInput(t *testing.T, req *http.Request) model.Input {
	t.Helper()
	input, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	return input
}

// A provider holding an operation under a controller source may write its
// resource's managed secret; the secret's provider runs it under a nested
// record that keeps the source's provenance.
func TestProviderRequestManagedSecretUnderControllerSource(t *testing.T) {
	h, _ := sourceProviderHarness(t)
	h.r.options.ReleaseGate = fakeGate{}
	h.next.status = http.StatusOK
	body := `{"properties":{"environment":"` + providerEnvironment + `","data":{}}}`
	out, status, code := h.send(t, providerPut(t, h.rp, h.held, http.MethodPut, managedSecretPath(t), body, nil))
	require.NotNil(t, out, "%d %s", status, code)
	op := routedOp(out)
	require.Equal(t, secretComponent, op.Approval.AssignedComponent)
	require.NotEqual(t, sourceRootOperationID(op.RecordID), op.ID)
	nested := h.nestedRecord(t, op)
	require.Equal(t, model.ProviderRequestManagedSecret, nested.Approval.ProviderRequest.Kind)
	require.Equal(t, controllerComponent, nested.Approval.Submitter)
	require.Equal(t, h.record.Approval.Provenance, nested.Approval.Provenance)
	require.Equal(t, h.record.PolicyGeneration, nested.PolicyGeneration)
	require.Equal(t, model.RecordActive, nested.Status)
}

func TestProviderRequestUnderControllerSourceDenials(t *testing.T) {
	recipe := func(t *testing.T, h *providerHarness) *http.Request { return h.recipePut(t, declaration()) }
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *providerHarness, *stubVerifier)
		status int
		code   string
	}{
		{name: "source changed", status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive,
			change: func(t *testing.T, _ *providerHarness, v *stubVerifier) {
				err := error(model.ErrSourceChanged)
				v.err.Store(&err)
			}},
		{name: "stale generation", status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive,
			change: func(t *testing.T, h *providerHarness, _ *stubVerifier) {
				_, err := h.r.options.Store.AdvancePolicyGeneration(t.Context(), currentGeneration(t, h.r.options.Store)+1)
				require.NoError(t, err)
			}},
		{name: "mapping publication in flight", status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable,
			change: func(t *testing.T, h *providerHarness, _ *stubVerifier) { beginPublication(t, h.r.options.Store) }},
		// The source stops verifying after UCP checked the parent, so only
		// the nested record's own recheck stops it.
		{name: "source changes while the nested record is issued", status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive,
			change: func(t *testing.T, h *providerHarness, _ *stubVerifier) {
				var calls atomic.Int32
				h.r.options.Controller.Verifier = verifySourceErrFunc(func() error {
					if calls.Add(1) > 1 {
						return model.ErrSourceChanged
					}
					return nil
				})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, v := sourceProviderHarness(t)
			h.next.status = http.StatusCreated
			tc.change(t, h, v)
			out, status, code := h.send(t, recipe(t, h))
			require.Nil(t, out)
			require.Equal(t, tc.status, status, code)
			require.Equal(t, tc.code, code)
			require.Zero(t, h.next.calls)
			requireNoActiveChild(t, h.r.options.Store, h.record.ID)
		})
	}
}

// verifySourceErrFunc verifies a source with the error it returns.
type verifySourceErrFunc func() error

func (f verifySourceErrFunc) VerifySource(context.Context, model.Provenance) error { return f() }

func (f verifySourceErrFunc) VerifyCreationSource(context.Context, model.Provenance) error {
	return f()
}

// deleteOnlyHeld derives a delete-only record for a source that owns
// authorityTarget and binds that output's delete as UCP's output deleter
// does: a root operation of the record, claimed by applications-rp.
func deleteOnlyHeld(t *testing.T) (*authorityFixture, *Runtime, *model.Record, CallbackAnchor) {
	t.Helper()
	f, r, _ := sourceRuntime(t)
	r.options.Router.(*routerFake).owners["radius.security/secrets"] = secretComponent
	prov := sourceProvenance()
	recordOutput(t, f.store, subjectApproval(t, f, prov), ownedResource)
	a, err := r.authority()
	require.NoError(t, err)
	records, err := a.DeriveDeleteOnly(t.Context(), prov)
	require.NoError(t, err)
	require.Len(t, records, 1)
	record := records[0]
	f.bounds = deleteOnlyBounds(f)
	input := model.Input{Method: http.MethodDelete, Path: authorityTarget, APIVersion: testAPIVersion}
	work := model.RoutedWork{ResourceID: ownedResource, Action: ownedDelete, Input: input}
	binding, err := model.BindInput(work.ResourceID, work.Action, testOwner, input)
	require.NoError(t, err)
	op, _, err := f.store.CreateOperation(t.Context(), record.ID, etagOf(t, f.store, record.ID), binding)
	require.NoError(t, err)
	claimed, err := f.store.ClaimOperation(t.Context(), op.Envelope(), testOwner, work, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, claimed.Outcome)
	return f, r, record, CallbackAnchor{Envelope: op.Envelope(), Attempt: claimed.Attempt()}
}

// A provider deleting a source's output under its delete-only record may
// delete the output's managed secret and the outputs its recipe wrote. UCP
// issues each delete its own direct record, as under a user's direct delete.
func TestProviderRequestDeleteUnderDeleteOnlySource(t *testing.T) {
	for _, tc := range []struct {
		name, path, executor string
		setup                func(*testing.T, *Runtime)
	}{
		{name: "managed secret", path: managedSecretPath(t), executor: secretComponent},
		{name: "recipe output", path: recipeResource, executor: testOwner,
			setup: func(t *testing.T, r *Runtime) { recordRecipeWrite(t, r, recipeResource, authorityTarget) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r, parent, held := deleteOnlyHeld(t)
			if tc.setup != nil {
				tc.setup(t, r)
			}
			rp := componentContext(t.Context(), "applications-rp")
			out, response := bindProxy(r, providerPut(t, rp, held, http.MethodDelete, tc.path, "", nil))
			if response != nil {
				status, code := denialOf(t, rp, response)
				t.Fatalf("%d %s", status, code)
			}
			op := routedOp(out)
			require.NotNil(t, op)
			require.NotEqual(t, parent.ID, op.RecordID)
			require.Equal(t, tc.executor, op.Approval.AssignedComponent)
			require.True(t, model.IsDeleteAction(op.Approval.Action))
			record, _, err := f.store.GetRecord(t.Context(), op.RecordID)
			require.NoError(t, err)
			require.True(t, record.Approval.Direct)
			require.Nil(t, record.Approval.Provenance)
			require.Equal(t, parent.Approval.Subject, record.Approval.Subject)
			require.Equal(t, parent.ExpiresAt, record.ExpiresAt)
			bound := []model.ActionTarget{{Action: op.Approval.Action, Target: strings.ToLower(tc.path)}}
			require.Equal(t, bound, record.Approval.Bounds)
		})
	}
}

func TestProviderRequestDeleteUnderDeleteOnlySourceDenials(t *testing.T) {
	rp := func(t *testing.T) context.Context { return componentContext(t.Context(), "applications-rp") }
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *authorityFixture, *Runtime, CallbackAnchor) *http.Request
		status int
		code   string
	}{
		{name: "source changed", status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive,
			change: func(t *testing.T, _ *authorityFixture, r *Runtime, held CallbackAnchor) *http.Request {
				err := error(model.ErrSourceChanged)
				r.options.Controller.Verifier.(*stubVerifier).err.Store(&err)
				return providerPut(t, rp(t), held, http.MethodDelete, managedSecretPath(t), "", nil)
			}},
		{name: "another source owns the resource", status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded,
			change: func(t *testing.T, f *authorityFixture, _ *Runtime, held CallbackAnchor) *http.Request {
				recordOutput(t, f.store, sourceApproval(withSource(sourceProvenance(), "api", "77777777-7777-4777-8777-777777777777")), ownedResource)
				return providerPut(t, rp(t), held, http.MethodDelete, managedSecretPath(t), "", nil)
			}},
		{name: "another component", status: http.StatusForbidden,
			change: func(t *testing.T, _ *authorityFixture, _ *Runtime, held CallbackAnchor) *http.Request {
				return providerPut(t, componentContext(t.Context(), "dynamic-rp"), held, http.MethodDelete, managedSecretPath(t), "", nil)
			}},
		{name: "a write of the managed secret",
			change: func(t *testing.T, _ *authorityFixture, _ *Runtime, held CallbackAnchor) *http.Request {
				body := `{"properties":{"environment":"` + providerEnvironment + `","data":{}}}`
				return providerPut(t, rp(t), held, http.MethodPut, managedSecretPath(t), body, nil)
			}},
		{name: "a recipe", status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded,
			change: func(t *testing.T, _ *authorityFixture, r *Runtime, held CallbackAnchor) *http.Request {
				r.options.Environments = &fakeEnvironments{}
				return providerPut(t, rp(t), held, http.MethodPut, recipeDeploymentPath, recipeBody, new(declaration()))
			}},
		{name: "an unrecorded output", status: http.StatusNotFound, code: v1.CodeNotFound,
			change: func(t *testing.T, _ *authorityFixture, _ *Runtime, held CallbackAnchor) *http.Request {
				return providerPut(t, rp(t), held, http.MethodDelete, recipeResource, "", nil)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r, parent, held := deleteOnlyHeld(t)
			req := tc.change(t, f, r, held)
			out, response := bindProxy(r, req)
			require.Nil(t, out)
			require.NotNil(t, response)
			status, code := denialOf(t, rp(t), response)
			require.GreaterOrEqual(t, status, http.StatusBadRequest, code)
			if tc.status != 0 {
				require.Equal(t, tc.status, status, code)
			}
			if tc.code != "" {
				require.Equal(t, tc.code, code)
			}
			requireNoDirectRecord(t, f.store)
			require.Equal(t, model.RecordActive, recordStatus(t, f.store, parent.ID))
		})
	}
}

// requireNoDirectRecord fails if s holds an active direct record.
func requireNoDirectRecord(t *testing.T, s *Store) {
	t.Helper()
	require.NoError(t, s.each(t.Context(), model.RecordType, func(obj database.Object) error {
		var r model.Record
		require.NoError(t, obj.As(&r))
		require.False(t, r.Approval.Direct && r.Status == model.RecordActive, "a denied delete issues no direct record")
		return nil
	}))
}

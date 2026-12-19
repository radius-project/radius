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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
)

// sourceRuntime returns deploymentRuntime with controllerComponent configured
// as the controller and the verifier it uses.
func sourceRuntime(t *testing.T) (*authorityFixture, *Runtime, *stubVerifier) {
	t.Helper()
	f, r := deploymentRuntime(t)
	v := &stubVerifier{}
	r.options.Controller = &ControllerSources{Component: controllerComponent, ClusterID: sourceCluster, Verifier: v}
	return f, r, v
}

// publishedGeneration is currentGeneration with C3's mapping publication
// complete for it, as policy-bound source records require.
func publishedGeneration(t *testing.T, s *Store) uint64 {
	t.Helper()
	generation := currentGeneration(t, s)
	if _, _, err := s.ReadControllerMappingState(t.Context()); errors.Is(err, &database.ErrNotFound{}) {
		require.NoError(t, s.CompareAndSwapControllerMappingState(t.Context(), "", ControllerMappingState{
			ID: controllerMappingStateID, TargetGeneration: generation, Namespaces: map[string]PublishedNamespaceMapping{}}))
	}
	return generation
}

// beginPublication commits C3's next mapping state without B's generation
// advance, the interval in which source records must not act.
func beginPublication(t *testing.T, s *Store) {
	t.Helper()
	state, etag, err := s.ReadControllerMappingState(t.Context())
	require.NoError(t, err)
	state.TargetGeneration++
	require.NoError(t, s.CompareAndSwapControllerMappingState(t.Context(), etag, state))
}

// controllerContext is the controller's verified identity alone: a direct
// controller call carries no initiator.
func controllerContext(t *testing.T) context.Context {
	return componentContext(t.Context(), "radius-controller")
}

// issueDeploymentSource issues a controller source record for req the way
// Stack C's controller does before it sends the PUT.
func issueDeploymentSource(t *testing.T, r *Runtime, req *http.Request) *model.Record {
	t.Helper()
	a, err := r.authority()
	require.NoError(t, err)
	ctx := componentContext(requestHeaderContext(t, t.Context(), "alice"), "radius-controller")
	record, err := a.IssueSource(ctx, req.WithContext(ctx), sourceProvenance(), publishedGeneration(t, r.options.Store), admitAll)
	require.NoError(t, err)
	return record
}

func sourcePut(t *testing.T, recordID, body string) *http.Request {
	t.Helper()
	req := deploymentRequest(controllerContext(t), deploymentTarget, body)
	req.Header.Set(RecordHeader, recordID)
	return req
}

func requireDenied(t *testing.T, r *Runtime, req *http.Request, status int, code string) {
	t.Helper()
	out, response := bindProxy(r, req)
	require.Nil(t, out)
	requireHTTPCode(t, applyResponse(t, response), status, code)
}

func requireUnbound(t *testing.T, r *Runtime, id string) {
	t.Helper()
	_, err := r.options.Store.GetOperation(t.Context(), id, sourceRootOperationID(id))
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

// deploymentInput is the bound input of the controller's deployment PUT.
func deploymentInput(t *testing.T) model.Input {
	t.Helper()
	input, err := model.InputFromRequest(deploymentRequest(t.Context(), deploymentTarget, deploymentBody), "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	return input
}

// bindSourceRoot binds a controller source record whose deployment plans a
// nested deployment and claims its root for the engine, as on delivery.
func bindSourceRoot(t *testing.T) (*authorityFixture, *Runtime, *model.Record, *model.Operation, CallbackAnchor) {
	t.Helper()
	f, r, _ := sourceRuntime(t)
	f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: nestedDeploymentPath})
	f.plan.Bodies = []model.ApprovedBody{approvedBody(t, http.MethodPut, nestedDeploymentPath, nestedBody)}
	record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
	out, response := bindProxy(r, sourcePut(t, record.ID, deploymentBody))
	require.Nil(t, response)
	root := routedOp(out)
	return f, r, record, root, claimAnchor(t, f, r, root, deploymentInput(t))
}

func TestIssueSourcePinsDeploymentInput(t *testing.T) {
	_, r, _ := sourceRuntime(t)
	record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
	want, err := deploymentInput(t).Hash()
	require.NoError(t, err)
	require.Equal(t, want, record.Approval.RootInputHash)

	other := issueDeploymentSource(t, r, authorityRequest())
	require.Empty(t, other.Approval.RootInputHash, "only a deployment PUT pins its input")

	a, err := r.authority()
	require.NoError(t, err)
	ctx := componentContext(t.Context(), "radius-controller")
	oversized := deploymentRequest(ctx, deploymentTarget, strings.Repeat(" ", int(model.MaxRoutedBodyBytes)+1))
	_, err = a.IssueSource(ctx, oversized, sourceProvenance(), publishedGeneration(t, r.options.Store), admitAll)
	requireAuthorityCode(t, err, v1.CodeOperationInputMismatch)
}

// publishedAt is C3's mapping publication complete at one generation.
type publishedAt uint64

func (g publishedAt) ReadPublishedControllerMappings(context.Context) (ControllerMappingState, error) {
	return ControllerMappingState{TargetGeneration: uint64(g)}, nil
}

func TestCheckSourcePublicationMatchesRecordGeneration(t *testing.T) {
	record := &model.Record{Approval: model.Approval{Provenance: &model.Provenance{}}, PolicyGeneration: 2}
	require.NoError(t, checkSourcePublication(t.Context(), publishedAt(2), record))
	require.ErrorIs(t, checkSourcePublication(t.Context(), publishedAt(1), record), ErrMappingStateUnavailable)
	record.Approval.DeleteOnly = true
	require.NoError(t, checkSourcePublication(t.Context(), publishedAt(1), record), "delete-only records are not policy-bound")
}

func TestBindSourceRecord(t *testing.T) {
	f, r, _ := sourceRuntime(t)
	record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
	next, transport := deploymentTransport(t)

	out, response := bindProxy(r, sourcePut(t, record.ID, deploymentBody))
	require.Nil(t, response)
	require.Empty(t, out.Header.Values(RecordHeader))
	op := routedOp(out)
	require.NotNil(t, op)
	require.Equal(t, record.ID, op.RecordID)
	require.Equal(t, sourceRootOperationID(record.ID), op.ID)
	require.Empty(t, op.ParentOperationID)
	require.Equal(t, f.component, op.Approval.AssignedComponent, "the deployment engine runs the controller's deployment")
	require.Equal(t, record.Approval.RootInputHash, op.Approval.InputHash)
	require.Equal(t, "Microsoft.Resources/deployments/write", op.Approval.Action)

	_, err := transport.RoundTrip(out)
	require.NoError(t, err)
	var env model.Envelope
	require.NoError(t, json.Unmarshal(mustDecodeHeader(t, next.req.Header.Get(model.EnvelopeHeader)), &env))
	require.Equal(t, op.Envelope(), env)
	forwarded, err := io.ReadAll(next.req.Body)
	require.NoError(t, err)
	require.Equal(t, deploymentBody, string(forwarded))

	// The record binds once; a replay revokes it.
	requireDenied(t, r, sourcePut(t, record.ID, deploymentBody), http.StatusForbidden, v1.CodeExecutionRecordNotActive)
	require.Equal(t, model.RecordRevoked, recordStatus(t, r.options.Store, record.ID))
}

// verifySourceFunc runs during the live source read, then accepts it.
type verifySourceFunc func()

func (f verifySourceFunc) VerifySource(context.Context, model.Provenance) error {
	f()
	return nil
}

func (f verifySourceFunc) VerifyCreationSource(ctx context.Context, prov model.Provenance) error {
	return f.VerifySource(ctx, prov)
}

// Creation records admit work only while issuance would accept the source;
// delete-only work keeps the generic check, which accepts a terminating one.
func TestCheckSourceUsesCreationStateForCreationRecords(t *testing.T) {
	creation := sourceApproval(sourceProvenance())
	deleteOnly := creation
	deleteOnly.DeleteOnly = true
	for _, tc := range []struct {
		name     string
		approval model.Approval
		verifier model.SourceVerifier
		code     string
	}{
		{name: "creation record", approval: creation, code: v1.CodeExecutionRecordNotActive},
		{name: "delete-only record", approval: deleteOnly},
		{name: "verifier without a creation check", approval: creation, verifier: struct{ model.SourceVerifier }{&stubVerifier{}},
			code: v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &stubVerifier{}
			v.terminate()
			verifier := tc.verifier
			if verifier == nil {
				verifier = v
			}
			err := checkSource(t.Context(), &ControllerSources{Component: controllerComponent, ClusterID: sourceCluster, Verifier: verifier},
				tc.approval, http.MethodPut, ownedResource)
			if tc.code == "" {
				require.NoError(t, err)
				return
			}
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied)
			require.Equal(t, tc.code, denied.Code)
		})
	}
}

func TestBindSourceRecordRejectsAndRevokes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, r *Runtime, v *stubVerifier, req *http.Request)
		code   string
		// rooted is a failure after the root's write: it stays, never routed,
		// under the revoked record.
		rooted bool
	}{
		{"stale generation", func(t *testing.T, r *Runtime, _ *stubVerifier, _ *http.Request) {
			_, err := r.options.Store.AdvancePolicyGeneration(t.Context(), currentGeneration(t, r.options.Store)+1)
			require.NoError(t, err)
		}, v1.CodeExecutionRecordNotActive, false},
		{"mapping publication in flight", func(t *testing.T, r *Runtime, _ *stubVerifier, _ *http.Request) {
			beginPublication(t, r.options.Store)
		}, v1.CodeAuthorizationUnavailable, false},
		{"source changed", func(_ *testing.T, _ *Runtime, v *stubVerifier, _ *http.Request) {
			v.fail(model.ErrSourceChanged)
		}, v1.CodeExecutionRecordNotActive, false},
		{"source terminating after issuance", func(_ *testing.T, _ *Runtime, v *stubVerifier, _ *http.Request) {
			v.terminate()
		}, v1.CodeExecutionRecordNotActive, false},
		// Publication committed while the live source is read must still stop
		// the bind: the store's checks compare only B's unchanged generation.
		{"mapping publication begins during the source read", func(t *testing.T, r *Runtime, _ *stubVerifier, _ *http.Request) {
			r.options.Controller.Verifier = verifySourceFunc(func() { beginPublication(t, r.options.Store) })
		}, v1.CodeAuthorizationUnavailable, true},
		{"body", func(_ *testing.T, _ *Runtime, _ *stubVerifier, req *http.Request) {
			req.Body = io.NopCloser(strings.NewReader(`{"properties":{"mode":"Complete","template":{"resources":{}}}}`))
		}, v1.CodeOperationInputMismatch, false},
		{"query", func(_ *testing.T, _ *Runtime, _ *stubVerifier, req *http.Request) {
			req.URL.RawQuery = "api-version=2022-09-01"
		}, v1.CodeOperationInputMismatch, false},
		{"header", func(_ *testing.T, _ *Runtime, _ *stubVerifier, req *http.Request) {
			req.Header.Set("If-Match", `"etag"`)
		}, v1.CodeOperationInputMismatch, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r, v := sourceRuntime(t)
			record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
			req := sourcePut(t, record.ID, deploymentBody)
			tc.change(t, r, v, req)
			status := map[string]int{v1.CodeOperationInputMismatch: http.StatusConflict, v1.CodeAuthorizationUnavailable: http.StatusServiceUnavailable}[tc.code]
			if status == 0 {
				status = http.StatusForbidden
			}
			requireDenied(t, r, req, status, tc.code)
			if !tc.rooted {
				requireUnbound(t, r, record.ID)
			}
			require.Equal(t, model.RecordRevoked, recordStatus(t, r.options.Store, record.ID))
		})
	}

	t.Run("no root input", func(t *testing.T) {
		_, r, _ := sourceRuntime(t)
		record := issueDeploymentSource(t, r, authorityRequest())
		requireDenied(t, r, sourcePut(t, record.ID, deploymentBody), http.StatusForbidden, v1.CodeGrantScopeExceeded)
		requireUnbound(t, r, record.ID)
		require.Equal(t, model.RecordRevoked, recordStatus(t, r.options.Store, record.ID))
	})

	t.Run("delete-only", func(t *testing.T) {
		f, r, _ := sourceRuntime(t)
		approval := sourceApproval(sourceProvenance())
		approval.Actions, approval.Targets = []string{ownedDelete}, []string{ownedResource}
		approval.Bounds = []model.ActionTarget{{Action: ownedDelete, Target: ownedResource}}
		approval.Routes = approval.Bounds
		approval.DeleteOnly = true
		record := model.Record{ID: "00000000-0000-4000-8000-0000000000d1", Approval: approval, Status: model.RecordActive,
			CreatedAt: *f.now, ExpiresAt: f.now.Add(DefaultLifetime)}
		storeRecord(t, r.options.Store, record)
		requireDenied(t, r, sourcePut(t, record.ID, deploymentBody), http.StatusForbidden, v1.CodeExecutionRecordNotActive)
		requireUnbound(t, r, record.ID)
		require.Equal(t, model.RecordRevoked, recordStatus(t, r.options.Store, record.ID))
	})
}

func TestBindSourceRecordRequestShape(t *testing.T) {
	_, r, _ := sourceRuntime(t)
	record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
	for name, edit := range map[string]func(*http.Request) *http.Request{
		"attempt header":           func(r *http.Request) *http.Request { r.Header.Set(AttemptHeader, "1"); return r },
		"envelope header":          func(r *http.Request) *http.Request { r.Header.Set(model.EnvelopeHeader, "forged"); return r },
		"duplicate record headers": func(r *http.Request) *http.Request { r.Header.Add(RecordHeader, record.ID); return r },
		"non-PUT":                  func(r *http.Request) *http.Request { r.Method = http.MethodPost; return r },
		"non-deployment route": func(*http.Request) *http.Request {
			r := httptest.NewRequest(http.MethodPut, "http://applications-rp"+authorityTarget+"?api-version="+testAPIVersion,
				strings.NewReader(`{}`)).WithContext(controllerContext(t))
			r.Header.Set(RecordHeader, record.ID)
			return r
		},
	} {
		t.Run(name, func(t *testing.T) {
			requireDenied(t, r, edit(sourcePut(t, record.ID, deploymentBody)), http.StatusForbidden, v1.CodeAuthorizationFailed)
		})
	}
	// A malformed request never loads, so it cannot burn, the record.
	require.Equal(t, model.RecordActive, recordStatus(t, r.options.Store, record.ID))
	requireUnbound(t, r, record.ID)

	t.Run("record the controller did not submit", func(t *testing.T) {
		other := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
		requireDenied(t, r, sourcePut(t, other.ID, deploymentBody), http.StatusForbidden, v1.CodeAuthorizationFailed)
		require.Equal(t, model.RecordActive, recordStatus(t, r.options.Store, other.ID), "naming a record cannot revoke another submitter's work")
	})

	t.Run("unknown record", func(t *testing.T) {
		requireDenied(t, r, sourcePut(t, "00000000-0000-4000-8000-000000000001", deploymentBody), http.StatusForbidden, v1.CodeExecutionRecordNotActive)
	})

	for _, component := range []string{"dynamic-rp", "bicep-de"} {
		t.Run("record header from "+component, func(t *testing.T) {
			req := deploymentRequest(componentContext(t.Context(), component), deploymentTarget, deploymentBody)
			req.Header.Set(RecordHeader, record.ID)
			out, response := bindProxy(r, req)
			require.Nil(t, out)
			require.Equal(t, http.StatusForbidden, applyResponse(t, response).Code)
		})
	}
	require.Equal(t, model.RecordActive, recordStatus(t, r.options.Store, record.ID))
	requireUnbound(t, r, record.ID)

	t.Run("no controller configured", func(t *testing.T) {
		_, r, _ := sourceRuntime(t)
		record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
		r.options.Controller = nil
		out, response := bindProxy(r, sourcePut(t, record.ID, deploymentBody))
		require.Nil(t, out)
		require.Equal(t, http.StatusForbidden, applyResponse(t, response).Code)
		requireUnbound(t, r, record.ID)
	})
}

func TestBindSourceRecordModes(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		bind bool
	}{
		{"would bind", deploymentBody, true},
		{"would deny", `{"properties":{"mode":"Complete"}}`, false},
	} {
		for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
			t.Run(string(mode)+" "+tc.name, func(t *testing.T) {
				_, r, _ := sourceRuntime(t)
				record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
				r.options.ComponentMode = mode
				if mode == authz.ModeDryRun {
					preview := sourcePut(t, record.ID, tc.body)
					err := r.previewSourceRecord(preview, record.ID, preview.URL.EscapedPath())
					if tc.bind {
						require.NoError(t, err)
					} else {
						require.Equal(t, v1.CodeOperationInputMismatch, previewCode(err))
					}
				}
				req := sourcePut(t, record.ID, tc.body)
				out, response := bindProxy(r, req)
				require.Nil(t, response)
				require.Nil(t, routedOp(out))
				require.Empty(t, out.Header.Values(RecordHeader))
				forwarded, err := io.ReadAll(out.Body)
				require.NoError(t, err)
				require.Equal(t, tc.body, string(forwarded))
				requireUnbound(t, r, record.ID)
				require.Equal(t, model.RecordActive, recordStatus(t, r.options.Store, record.ID))
			})
		}
	}
}

// The deployment engine, not the controller that submitted the record,
// anchors callbacks on a source record's deployment.
func TestSourceRecordCallbacks(t *testing.T) {
	_, r, record, op, anchor := bindSourceRoot(t)
	engine := componentContext(t.Context(), "bicep-de")

	t.Run("another component posing as the engine", func(t *testing.T) {
		requireDenied(t, r, callbackRequest(t, componentContext(t.Context(), "dynamic-rp"), anchor, `{"properties":{}}`),
			http.StatusForbidden, v1.CodeAuthorizationFailed)
	})

	t.Run("controller with an attempt", func(t *testing.T) {
		requireDenied(t, r, callbackRequest(t, controllerContext(t), anchor, `{"properties":{}}`),
			http.StatusForbidden, v1.CodeAuthorizationFailed)
	})

	t.Run("write outside the approval", func(t *testing.T) {
		req := callbackRequest(t, engine, anchor, `{"properties":{}}`)
		req.URL.Path = authorityScope + "/providers/Applications.Core/containers/other"
		req.URL.RawPath = ""
		requireDenied(t, r, req, http.StatusForbidden, v1.CodeGrantScopeExceeded)
	})

	t.Run("engine within bounds", func(t *testing.T) {
		out, response := bindProxy(r, callbackRequest(t, engine, anchor, `{"properties":{}}`))
		require.Nil(t, response)
		child := routedOp(out)
		require.NotNil(t, child)
		require.Equal(t, record.ID, child.RecordID)
		require.Equal(t, op.ID, child.ParentOperationID)
		require.Equal(t, testOwner, child.Approval.AssignedComponent)
	})

	t.Run("engine under a record it submitted keeps today's rules", func(t *testing.T) {
		other := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
		out, response := bindProxy(r, callbackRequest(t, engine, rootAnchor(t, r.options.Store, other.ID), `{"properties":{}}`))
		require.Nil(t, response)
		require.NotNil(t, routedOp(out))
		requireDenied(t, r, callbackRequest(t, controllerContext(t), rootAnchor(t, r.options.Store, other.ID), `{"properties":{}}`),
			http.StatusForbidden, v1.CodeAuthorizationFailed)
	})

	t.Run("source terminating", func(t *testing.T) {
		v := r.options.Controller.Verifier.(*stubVerifier)
		v.terminate()
		t.Cleanup(func() { v.terminating.Store(nil) })
		requireDenied(t, r, callbackRequest(t, engine, anchor, `{"properties":{}}`), http.StatusForbidden, v1.CodeExecutionRecordNotActive)
	})

	t.Run("mapping publication in flight", func(t *testing.T) {
		beginPublication(t, r.options.Store)
		requireDenied(t, r, callbackRequest(t, engine, anchor, `{"properties":{}}`), http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	})
}

// Child work under a source record is the provider's, never the engine's:
// the engine holding the source root must use callbacks, while a provider
// holding a child under the record may create planned work.
func TestSourceRecordChildOperations(t *testing.T) {
	_, r, _, root, rootAnchor := bindSourceRoot(t)
	input := deploymentInput(t)
	out, response := bindProxy(r, callbackRequest(t, componentContext(t.Context(), "bicep-de"), rootAnchor, `{"properties":{}}`))
	require.Nil(t, response)
	child := routedOp(out)
	childInput := model.Input{Method: http.MethodPut, Path: authorityTarget, APIVersion: testAPIVersion, Body: []byte(`{"properties":{}}`)}
	c, err := r.options.Store.ClaimOperation(t.Context(), child.Envelope(), testOwner,
		model.RoutedWork{ResourceID: child.Approval.ResourceID, Action: child.Approval.Action, Input: childInput}, DefaultLeaseDuration)
	require.NoError(t, err)
	childAnchor := CallbackAnchor{Envelope: child.Envelope(), Attempt: c.Attempt()}

	request := func(op *model.Operation, anchor CallbackAnchor, in model.Input, path, body string) string {
		return childLeaseBody(t, op, anchor, in, path, body)
	}
	provider := componentContext(t.Context(), "applications-rp")

	requireHTTPCode(t, serve(t, r, componentContext(t.Context(), "bicep-de"), http.MethodPost, "/operations/children",
		request(root, rootAnchor, input, authorityTarget, `{"properties":{}}`)), http.StatusForbidden, v1.CodeAuthorizationFailed)
	// A nested deployment would be the engine's work; it must come through the engine's callback.
	requireHTTPCode(t, serve(t, r, provider, http.MethodPost, "/operations/children",
		request(child, childAnchor, childInput, nestedDeploymentPath, nestedBody)), http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	w := serve(t, r, provider, http.MethodPost, "/operations/children", request(child, childAnchor, childInput, authorityTarget, `{"properties":{}}`))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	beginPublication(t, r.options.Store)
	requireHTTPCode(t, serve(t, r, provider, http.MethodPost, "/operations/children",
		request(child, childAnchor, childInput, authorityTarget, `{"properties":{"step":2}}`)), http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
}

// childLeaseBody is a provider's /operations/children body for a PUT of body to
// path under op, which it holds as anchor with input in.
func childLeaseBody(t *testing.T, op *model.Operation, anchor CallbackAnchor, in model.Input, path, body string) string {
	t.Helper()
	return leaseBody(t, map[string]any{
		"parent": map[string]any{"envelope": anchor.Envelope, "attempt": anchor.Attempt,
			"work": map[string]any{"resourceId": op.Approval.ResourceID, "action": op.Approval.Action,
				"input": map[string]any{"method": in.Method, "path": in.Path, "apiVersion": in.APIVersion, "body": json.RawMessage(in.Body)}}},
		"input": map[string]any{"method": http.MethodPut, "path": path, "apiVersion": testAPIVersion, "body": json.RawMessage(body)},
	})
}

// A record the ControllerHost issues carries a namespace principal. With the
// user-policy overlay active, the engine's callback fails unless the runtime
// composes the controller resolver with the Kubernetes one; then the callback,
// the nested deployment and the provider's child all run.
func TestHostIssuedRecordThroughRuntime(t *testing.T) {
	kubernetes, err := NewKubernetesSubjectResolver(testIssuer)
	require.NoError(t, err)
	for _, mode := range []api.UserAuthorizationMode{api.UserAuthorizationModeDryRun, api.UserAuthorizationModeEnforce} {
		for name, subjects := range map[string]SubjectResolver{"kubernetes only": kubernetes, "composed": ControllerSubjects(kubernetes)} {
			t.Run(string(mode)+"/"+name, func(t *testing.T) {
				f, r, _ := sourceRuntime(t)
				f.mode = mode
				f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: nestedDeploymentPath})
				f.plan.Bodies = []model.ApprovedBody{approvedBody(t, http.MethodPut, nestedDeploymentPath, nestedBody)}
				h := newIssuingHost(t, f)
				record, err := h.issue(t)
				require.NoError(t, err)
				require.Contains(t, record.Approval.Subject, `"issuer":"radius-controller"`)
				r.options.Controller.Component = adapterControllerComponent
				r.options.Subjects = subjects

				put := deploymentRequest(controllerCtx(t.Context()), deploymentTarget, string(h.body))
				put.Header.Set(RecordHeader, record.ID)
				input, err := model.InputFromRequest(deploymentRequest(t.Context(), deploymentTarget, string(h.body)), "", model.MaxRoutedBodyBytes)
				require.NoError(t, err)
				out, response := bindProxy(r, put)
				require.Nil(t, response)
				anchor := claimAnchor(t, f, r, routedOp(out), input)
				engine := componentContext(t.Context(), "bicep-de")
				if name == "kubernetes only" {
					requireDenied(t, r, callbackRequest(t, engine, anchor, `{"properties":{}}`), http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
					return
				}

				out, response = bindProxy(r, callbackRequest(t, engine, anchor, `{"properties":{}}`))
				require.Nil(t, response)
				child := routedOp(out)
				require.Equal(t, record.ID, child.RecordID)
				childInput := model.Input{Method: http.MethodPut, Path: authorityTarget, APIVersion: testAPIVersion, Body: []byte(`{"properties":{}}`)}
				c, err := r.options.Store.ClaimOperation(t.Context(), child.Envelope(), testOwner,
					model.RoutedWork{ResourceID: child.Approval.ResourceID, Action: child.Approval.Action, Input: childInput}, DefaultLeaseDuration)
				require.NoError(t, err)
				w := serve(t, r, componentContext(t.Context(), "applications-rp"), http.MethodPost, "/operations/children",
					childLeaseBody(t, child, CallbackAnchor{Envelope: child.Envelope(), Attempt: c.Attempt()}, childInput, authorityTarget, `{"properties":{}}`))
				require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

				f.plan.Bounds.ExpansionDigest = "sha256:" + strings.Repeat("b", 64)
				f.plan.Bounds.TemplateDigest = "sha256:" + strings.Repeat("c", 64)
				f.plan.Requests = []Route{{Method: http.MethodPut, Path: nestedDeploymentPath}, {Method: http.MethodPut, Path: authorityTarget}}
				out, response = bindProxy(r, sourceNestedPut(t, engine, anchor, nestedDeploymentPath))
				require.Nil(t, response)
				nested := routedOp(out)
				require.NotEqual(t, record.ID, nested.RecordID)
				nestedRecord, _, err := r.options.Store.GetRecord(t.Context(), nested.RecordID)
				require.NoError(t, err)
				require.Equal(t, record.Approval.Subject, nestedRecord.Approval.Subject)
			})
		}
	}
}

// claimAnchor claims op for the deployment engine as it would on delivery.
func claimAnchor(t *testing.T, f *authorityFixture, r *Runtime, op *model.Operation, input model.Input) CallbackAnchor {
	t.Helper()
	c, err := r.options.Store.ClaimOperation(t.Context(), op.Envelope(), f.component,
		model.RoutedWork{ResourceID: op.Approval.ResourceID, Action: op.Approval.Action, Input: input}, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, c.Outcome)
	return CallbackAnchor{Envelope: op.Envelope(), Attempt: c.Attempt()}
}

// sourceNested binds a controller source record whose deployment plans a
// nested deployment, claims its root for the engine, and readies the fixture
// to preflight the nested deployment.
func sourceNested(t *testing.T) (*authorityFixture, *Runtime, *model.Record, CallbackAnchor) {
	t.Helper()
	f, r, record, _, anchor := bindSourceRoot(t)
	nested := f.plan
	nested.Bounds.ExpansionDigest = "sha256:" + strings.Repeat("b", 64)
	nested.Bounds.TemplateDigest = "sha256:" + strings.Repeat("c", 64)
	nested.Requests = []Route{{Method: http.MethodPut, Path: nestedDeploymentPath}, {Method: http.MethodPut, Path: authorityTarget}}
	f.plan = nested
	return f, r, record, anchor
}

func sourceNestedPut(t *testing.T, ctx context.Context, anchor CallbackAnchor, path string) *http.Request {
	t.Helper()
	return stamped(t, ctx, anchor, http.MethodPut, "http://bicep-de"+path+"?api-version=2020-10-01", nestedBody)
}

func TestSourceRecordNestedDeployment(t *testing.T) {
	f, r, record, anchor := sourceNested(t)
	engine := componentContext(t.Context(), "bicep-de")
	put := sourceNestedPut(t, engine, anchor, nestedDeploymentPath)
	input, err := model.InputFromRequest(sourceNestedPut(t, engine, anchor, nestedDeploymentPath), "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	out, response := bindProxy(r, put)
	require.Nil(t, response)
	op := routedOp(out)
	require.NotNil(t, op)
	require.NotEqual(t, record.ID, op.RecordID)
	require.Equal(t, sourceRootOperationID(op.RecordID), op.ID, "the nested record's root is a source root")
	require.Empty(t, op.ParentOperationID)
	require.Equal(t, f.component, op.Approval.AssignedComponent)

	nested, _, err := r.options.Store.GetRecord(t.Context(), op.RecordID)
	require.NoError(t, err)
	require.Equal(t, record.ID, nested.Approval.ParentRecordID)
	require.Equal(t, controllerComponent, nested.Approval.Submitter)
	require.Equal(t, record.Approval.Provenance, nested.Approval.Provenance)
	require.Equal(t, record.PolicyGeneration, nested.PolicyGeneration)
	require.Empty(t, nested.Approval.RootInputHash)

	// The engine runs the nested deployment under its own anchor; the
	// controller cannot.
	child := claimAnchor(t, f, r, op, input)
	// The nested work runs under the planned bounds, not the fixture's.
	f.bounds = f.plan.Bounds
	requireDenied(t, r, callbackRequest(t, controllerContext(t), child, `{"properties":{}}`),
		http.StatusForbidden, v1.CodeAuthorizationFailed)
	out, response = bindProxy(r, callbackRequest(t, engine, child, `{"properties":{}}`))
	require.Nil(t, response)
	require.Equal(t, nested.ID, routedOp(out).RecordID)

	// The nested source root binds once.
	_, err = r.options.Store.createSourceRoot(t.Context(), nested.ID, "", op.Approval, nil)
	require.ErrorIs(t, err, ErrNotActive)
}

func TestSourceRecordNestedDeploymentDenials(t *testing.T) {
	for _, tc := range []struct {
		name, component, path, code string
		change                      func(t *testing.T, r *Runtime)
	}{
		{name: "caller other than the engine", component: "dynamic-rp", path: nestedDeploymentPath, code: v1.CodeAuthorizationFailed},
		{name: "controller", component: "radius-controller", path: nestedDeploymentPath, code: v1.CodeAuthorizationFailed},
		{name: "outside the approval", component: "bicep-de", path: authorityScope + "/providers/Microsoft.Resources/deployments/unplanned", code: v1.CodeGrantScopeExceeded},
		{name: "stale generation", component: "bicep-de", path: nestedDeploymentPath, code: v1.CodeExecutionRecordNotActive,
			change: func(t *testing.T, r *Runtime) {
				_, err := r.options.Store.AdvancePolicyGeneration(t.Context(), currentGeneration(t, r.options.Store)+1)
				require.NoError(t, err)
			}},
		{name: "mapping publication in flight", component: "bicep-de", path: nestedDeploymentPath, code: v1.CodeAuthorizationUnavailable,
			change: func(t *testing.T, r *Runtime) { beginPublication(t, r.options.Store) }},
		// The next mapping commits before B's generation advances, so the
		// nested record's generation CAS still passes; only the final
		// publication check stops the child.
		{name: "mapping publication begins while the child is issued", component: "bicep-de", path: nestedDeploymentPath,
			code: v1.CodeAuthorizationUnavailable, change: func(t *testing.T, r *Runtime) {
				var once sync.Once
				r.options.Controller.Verifier = verifySourceFunc(func() { once.Do(func() { beginPublication(t, r.options.Store) }) })
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r, record, anchor := sourceNested(t)
			if tc.change != nil {
				tc.change(t, r)
			}
			status := http.StatusForbidden
			if tc.code == v1.CodeAuthorizationUnavailable {
				status = http.StatusServiceUnavailable
			}
			requireDenied(t, r, sourceNestedPut(t, componentContext(t.Context(), tc.component), anchor, tc.path), status, tc.code)
			requireNoActiveChild(t, r.options.Store, record.ID)
		})
	}

	// An operation the engine holds under a controller record, other than
	// the root bindSourceRecord created, makes the controller its executor.
	t.Run("root not bound by bindSourceRecord", func(t *testing.T) {
		f, r, _ := sourceRuntime(t)
		f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: nestedDeploymentPath})
		f.plan.Bodies = []model.ApprovedBody{approvedBody(t, http.MethodPut, nestedDeploymentPath, nestedBody)}
		record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
		input := deploymentInput(t)
		binding, err := model.BindInput(strings.ToLower(deploymentTarget), "Microsoft.Resources/deployments/write", f.component, input)
		require.NoError(t, err)
		_, etag, err := r.options.Store.GetRecord(t.Context(), record.ID)
		require.NoError(t, err)
		op, _, err := r.options.Store.CreateOperation(t.Context(), record.ID, etag, binding)
		require.NoError(t, err)
		anchor := claimAnchor(t, f, r, op, input)
		requireDenied(t, r, sourceNestedPut(t, componentContext(t.Context(), "bicep-de"), anchor, nestedDeploymentPath),
			http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
		requireNoActiveChild(t, r.options.Store, record.ID)
	})
}

// With a controller configured, a record the engine submits keeps today's
// nested deployment rules: its nested record's root is not a source root.
func TestNestedDeploymentWithControllerConfigured(t *testing.T) {
	h, record, anchor := nestedHarness(t)
	h.r.options.Controller = &ControllerSources{Component: controllerComponent, ClusterID: sourceCluster, Verifier: &stubVerifier{}}
	out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
	require.NotNil(t, out, "%d %s", status, code)
	op := routedOp(out)
	require.NotEqual(t, record.ID, op.RecordID)
	require.NotEqual(t, sourceRootOperationID(op.RecordID), op.ID)
	require.Equal(t, h.f.component, op.Approval.AssignedComponent)
}

// Every controller mutation needs a source record. Without one, UCP has no
// record of the source's namespace mapping, so it cannot forward the request.
func TestControllerMutationRequiresSourceRecord(t *testing.T) {
	requests := map[string]func(context.Context) *http.Request{
		"deployment put": func(ctx context.Context) *http.Request {
			return deploymentRequest(ctx, deploymentTarget, deploymentBody)
		},
		"resource put": func(ctx context.Context) *http.Request {
			return httptest.NewRequest(http.MethodPut, "http://applications-rp"+authorityTarget+"?api-version="+testAPIVersion,
				strings.NewReader(`{}`)).WithContext(ctx)
		},
		"resource delete": func(ctx context.Context) *http.Request {
			return httptest.NewRequest(http.MethodDelete, "http://applications-rp"+authorityTarget+"?api-version="+testAPIVersion, nil).
				WithContext(ctx)
		},
	}
	for name, build := range requests {
		t.Run("enforce "+name, func(t *testing.T) {
			_, r, _ := sourceRuntime(t)
			ctx, logs := observedContext(controllerContext(t))
			requireDenied(t, r, build(ctx), http.StatusForbidden, v1.CodeAuthorizationFailed)
			denials := logs.FilterMessage("Execution API denied request").All()
			require.Len(t, denials, 1)
			require.Equal(t, ReasonSourceRecordMissing, denials[0].ContextMap()[authz.LogFieldReason])
		})
		for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
			t.Run(string(mode)+" "+name, func(t *testing.T) {
				_, r, _ := sourceRuntime(t)
				r.options.ComponentMode = mode
				ctx, logs := observedContext(controllerContext(t))
				out, response := bindProxy(r, build(ctx))
				require.Nil(t, response)
				require.NotNil(t, out)
				require.Nil(t, routedOp(out))
				wouldDeny := false
				for _, entry := range logs.All() {
					fields := entry.ContextMap()
					if fields[authz.LogFieldWouldDeny] != true {
						continue
					}
					wouldDeny = true
					require.Equal(t, controllerComponent, fields[authz.LogFieldCaller])
					require.Equal(t, "controllerSourceRecord", fields[authz.LogFieldRule])
					require.Equal(t, ReasonSourceRecordMissing, fields[authz.LogFieldReason])
				}
				require.Equal(t, mode == authz.ModeDryRun, wouldDeny)
			})
		}
	}

	t.Run("controller reads stay unbound", func(t *testing.T) {
		_, r, _ := sourceRuntime(t)
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequest(method, "http://ucp"+deploymentTarget+"?api-version="+testAPIVersion, nil).
				WithContext(controllerContext(t))
			out, response := bindProxy(r, req)
			require.Nil(t, response)
			require.NotNil(t, out)
		}
	})
}

// etaglessReader returns records without their ETag.
type etaglessReader struct{ model.Reader }

func (r etaglessReader) GetRecord(ctx context.Context, id string) (*model.Record, string, error) {
	record, _, err := r.Reader.GetRecord(ctx, id)
	return record, "", err
}

// sourceFaultDB fails Get of keys containing get, and Save of keys containing
// save.
type sourceFaultDB struct {
	database.Client
	get, save string
	getErr    error
}

func (d *sourceFaultDB) Get(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
	obj, err := d.Client.Get(ctx, id, opts...)
	if d.get != "" && strings.Contains(id, d.get) {
		return nil, d.getErr
	}
	return obj, err
}

func (d *sourceFaultDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if d.save != "" && strings.Contains(obj.ID, d.save) {
		return errors.New("save failed")
	}
	return d.Client.Save(ctx, obj, opts...)
}

// Enforce fails closed, without binding, when a dependency of the bind fails.
// Failures after the record loads revoke it; earlier ones leave it untouched.
func TestBindSourceRecordFailures(t *testing.T) {
	unavailable := errors.New("unavailable")
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, r *Runtime, recordID string, req *http.Request)
		status int
		code   string
		after  model.RecordStatus
		rooted bool
	}{
		{"missing adapter", func(_ *testing.T, r *Runtime, _ string, _ *http.Request) { r.options.Work = nil },
			http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable, model.RecordActive, false},
		{"isolation unknown", func(_ *testing.T, r *Runtime, _ string, _ *http.Request) { r.options.IsolationReadiness = nil },
			http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable, model.RecordActive, false},
		{"isolation lost before activation", func(_ *testing.T, r *Runtime, _ string, _ *http.Request) {
			calls := 0
			r.options.IsolationReadiness = func(context.Context) error {
				if calls++; calls > 1 {
					return unavailable
				}
				return nil
			}
		}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable, model.RecordActive, false},
		{"oversized body", func(_ *testing.T, _ *Runtime, _ string, req *http.Request) {
			req.Body = io.NopCloser(strings.NewReader(strings.Repeat(" ", int(model.MaxRoutedBodyBytes)+1)))
		}, http.StatusConflict, v1.CodeOperationInputMismatch, model.RecordActive, false},
		{"record without ETag", func(_ *testing.T, r *Runtime, recordID string, _ *http.Request) {
			r.options.Store.Reader = etaglessReader{r.options.Store.Reader}
		}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable, model.RecordActive, false},
		{"bound by a racing PUT", func(t *testing.T, r *Runtime, recordID string, _ *http.Request) {
			_, response := bindProxy(r, sourcePut(t, recordID, deploymentBody))
			require.Nil(t, response)
			r.options.Store.Reader = model.NewReader(&sourceFaultDB{Client: r.options.Store.db, get: sourceRootOperationID(recordID), getErr: &database.ErrNotFound{}})
		}, http.StatusForbidden, v1.CodeExecutionRecordNotActive, model.RecordRevoked, true},
		{"bound root unreadable", func(_ *testing.T, r *Runtime, recordID string, _ *http.Request) {
			r.options.Store.Reader = model.NewReader(&sourceFaultDB{Client: r.options.Store.db, get: sourceRootOperationID(recordID), getErr: unavailable})
		}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable, model.RecordRevoked, false},
		{"root create unreadable and revoke fails", func(_ *testing.T, r *Runtime, recordID string, _ *http.Request) {
			r.options.Store.db = &sourceFaultDB{Client: r.options.Store.db, get: sourceRootOperationID(recordID), getErr: unavailable, save: recordID}
		}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable, model.RecordActive, false},
		{"root save fails", func(_ *testing.T, r *Runtime, recordID string, _ *http.Request) {
			r.options.Store.db = &sourceFaultDB{Client: r.options.Store.db, save: sourceRootOperationID(recordID)}
		}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable, model.RecordRevoked, false},
		{"approval claim unreadable", func(_ *testing.T, r *Runtime, _ string, _ *http.Request) {
			r.options.Store.db = &sourceFaultDB{Client: r.options.Store.db, get: deploymentApprovalType, getErr: unavailable}
		}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable, model.RecordRevoked, true},
		{"other deployment", func(_ *testing.T, _ *Runtime, _ string, req *http.Request) {
			req.URL.Path = strings.Replace(req.URL.Path, "/deployments/", "/deployments/other-", 1)
			req.URL.RawPath = ""
		}, http.StatusForbidden, v1.CodeGrantScopeExceeded, model.RecordRevoked, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r, _ := sourceRuntime(t)
			record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
			req := sourcePut(t, record.ID, deploymentBody)
			tc.change(t, r, record.ID, req)
			requireDenied(t, r, req, tc.status, tc.code)
			_, err := model.NewReader(r.options.Store.db).GetOperation(t.Context(), record.ID, sourceRootOperationID(record.ID))
			require.Equal(t, tc.rooted, err == nil, "only a failed claim leaves a root")
			got, _, err := model.NewReader(r.options.Store.db).GetRecord(t.Context(), record.ID)
			require.NoError(t, err)
			require.Equal(t, tc.after, got.Status)
		})
	}
}

// DryRun previews report why Enforce would refuse the PUT.
func TestPreviewSourceRecordFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(r *Runtime, req *http.Request) (recordID, escapedPath string)
		code   string
	}{
		{"missing adapter", func(r *Runtime, req *http.Request) (string, string) {
			r.options.Work = nil
			return req.Header.Get(RecordHeader), req.URL.EscapedPath()
		}, CodeExecutionAdapterUnavailable},
		{"oversized body", func(_ *Runtime, req *http.Request) (string, string) {
			req.Body = io.NopCloser(strings.NewReader(strings.Repeat(" ", int(model.MaxRoutedBodyBytes)+1)))
			return req.Header.Get(RecordHeader), req.URL.EscapedPath()
		}, v1.CodeOperationInputMismatch},
		{"noncanonical path", func(_ *Runtime, req *http.Request) (string, string) {
			return req.Header.Get(RecordHeader), req.URL.EscapedPath() + "%2F"
		}, v1.CodeOperationInputMismatch},
		{"unknown record", func(_ *Runtime, _ *http.Request) (string, string) {
			return uuid.NewString(), deploymentTarget
		}, v1.CodeExecutionRecordNotActive},
		{"malformed record", func(_ *Runtime, _ *http.Request) (string, string) {
			return "Not-A-UUID", deploymentTarget
		}, v1.CodeExecutionRecordNotActive},
		{"no controller", func(r *Runtime, req *http.Request) (string, string) {
			r.options.Controller = nil
			return req.Header.Get(RecordHeader), deploymentTarget
		}, v1.CodeAuthorizationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r, _ := sourceRuntime(t)
			record := issueDeploymentSource(t, r, deploymentRequest(t.Context(), deploymentTarget, deploymentBody))
			r.options.ComponentMode = authz.ModeDryRun
			req := sourcePut(t, record.ID, deploymentBody)
			recordID, escapedPath := tc.change(r, req)
			require.Equal(t, tc.code, previewCode(r.previewSourceRecord(req, recordID, escapedPath)))
		})
	}
}

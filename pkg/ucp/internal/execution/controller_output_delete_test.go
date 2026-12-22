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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
)

// outputDeleteProvider simulates UCP's proxy and the owning provider: it
// builds the forwarded DELETE, binds it, and, unless told otherwise, claims
// the bound operation as the provider and runs the data-access delete's
// prepare/finish protocol.
type outputDeleteProvider struct {
	t     *testing.T
	store *Store
	// path overrides the forwarded path, and binds sets how many times bind
	// is called.
	path  string
	binds int
	// refuse fails after binding, as a provider error response does; pending
	// accepts without finishing.
	refuse  error
	pending bool
	// failCodes fail the provider's deletes with each code in turn, as a
	// delete whose recipe cleanup fails does.
	failCodes []string
	calls     int
	ops       []*model.Operation
}

func (p *outputDeleteProvider) DispatchOutputDelete(ctx context.Context, id resources.ID, bind OutputDeleteBinder) error {
	t := p.t
	p.calls++
	query := "?api-version=2023-10-01-preview"
	path := id.String()
	if p.path != "" {
		path = p.path
	}
	var bound *http.Request
	for range max(p.binds, 1) {
		req := httptest.NewRequestWithContext(ctx, http.MethodDelete, path+query, nil)
		var err error
		if bound, err = bind(req, req.URL.EscapedPath()); err != nil {
			return err
		}
		routed, ok := bound.Context().Value(routedOperationKey{}).(routedOperation)
		require.True(t, ok, "the forwarded delete must be bound to an operation")
		p.ops = append(p.ops, routed.op)
	}
	op := p.ops[len(p.ops)-1]
	if p.refuse != nil {
		return p.refuse
	}
	if p.pending {
		return nil
	}
	input, err := model.InputFromRequest(bound, "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	claim, err := p.store.ClaimOperation(ctx, op.Envelope(), worker,
		model.RoutedWork{ResourceID: op.Approval.ResourceID, Action: op.Approval.Action, Input: input}, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, claim.Outcome)
	require.False(t, input.Force, "a source's output delete is never forced")
	if len(p.failCodes) > 0 {
		code := p.failCodes[0]
		p.failCodes = p.failCodes[1:]
		result, err := json.Marshal(map[string]any{"state": "Failed", "error": map[string]string{"code": code}})
		require.NoError(t, err)
		_, err = p.store.CompleteOperation(ctx, op.Envelope(), worker, claim.Attempt(), model.OperationFailed, result)
		require.NoError(t, err)
		return nil
	}
	token, err := p.store.PrepareDelete(ctx, op.Envelope(), worker, claim.Attempt(), op.Approval.ResourceID)
	require.NoError(t, err)
	return p.store.FinishDelete(ctx, op.Envelope(), worker, claim.Attempt(), op.Approval.ResourceID, token, nil)
}

type outputDeleteFixture struct {
	authority *ControllerAuthority
	source    *c4SourceFixture
	ctx       context.Context
	store     *Store
	router    *routerFake
	isolation error
	provider  *outputDeleteProvider
	output    *model.OwnedOutput
}

func newOutputDeleteFixture(t *testing.T) *outputDeleteFixture {
	t.Helper()
	f, a, source, ctx := c4Authority(t)
	x := &outputDeleteFixture{
		authority: a, source: source, ctx: ctx, store: f.store,
		router:   &routerFake{owners: map[string]string{"applications.core/containers": worker}},
		provider: &outputDeleteProvider{t: t, store: f.store},
		output:   c4Owned(t, f, source),
	}
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	runtime := NewRuntime(RuntimeOptions{
		ComponentMode: authz.ModeEnforce, Router: x.router, Submitter: f.component, Store: f.store, Catalog: catalog,
		IsolationReadiness: func(context.Context) error { return x.isolation },
	})
	a.deletions.outputs = &controllerOutputDeleter{
		authority: func() (*ControllerAuthority, error) { return a, nil },
		store:     f.store, runtime: runtime, dispatch: x.provider,
	}
	return x
}

func (x *outputDeleteFixture) reconcile() (bool, error) {
	return x.authority.ReconcileSourceDeletion(x.ctx, c4DeleteRequest(), x.source.prov.Source, x.authority.deletions)
}

// The production executor deletes a terminating source's owned output under
// its delete-only authority, assigned to the owning provider, and the
// provider's prepare/finish receipt lets the finalizer go.
func TestControllerOutputDeleteReleasesFinalizer(t *testing.T) {
	x := newOutputDeleteFixture(t)
	c8ReachCleanup(t, x.authority, x.source, x.ctx)

	released, err := x.reconcile()
	require.NoError(t, err)
	require.False(t, released)
	require.Len(t, x.provider.ops, 1)
	op := x.provider.ops[0]
	require.Equal(t, worker, op.Approval.AssignedComponent, "the delete is assigned to the owning provider")
	require.True(t, model.SameID(ownedResource, op.Approval.ResourceID))
	require.Equal(t, ownedDelete, op.Approval.Action)
	r, _, err := x.store.GetRecord(t.Context(), op.RecordID)
	require.NoError(t, err)
	require.True(t, r.Approval.DeleteOnly)
	require.Equal(t, x.source.prov.Ref(), r.Approval.Provenance.Ref())

	for range 4 {
		if released, err = x.reconcile(); err != nil || released {
			break
		}
	}
	require.NoError(t, err)
	require.True(t, released)
	require.Equal(t, 1, x.provider.calls, "a receipt ends the output's deletes")
}

// A delete the provider accepted but has not finished keeps the finalizer and
// is not sent again.
func TestControllerOutputDeleteWaitsForReceipt(t *testing.T) {
	x := newOutputDeleteFixture(t)
	x.provider.pending = true
	c8ReachCleanup(t, x.authority, x.source, x.ctx)
	for range 3 {
		released, err := x.reconcile()
		require.NoError(t, err)
		require.False(t, released)
	}
	require.Equal(t, 1, x.provider.calls)
}

// A provider that cannot recover a failed recipe deployment's inventory fails
// every delete without force, so after that failure the source's deletion
// stops with the error and the force-delete hint, as Off mode's does, and
// sends nothing more. Once the user deletes the output with force, the
// deletion resumes and releases. Any other failure, or one under another
// record, is retried.
func TestControllerOutputDeleteStopsOnUnrecoverableRecipeCleanup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codes []string
		// failedUnder moves the failed delete to a record with this approval,
		// derived from the source's delete-only approval.
		failedUnder func(model.Approval) model.Approval
		blocked     bool
	}{
		{name: "unrecoverable inventory", codes: []string{recipes.RecipeCleanupInventoryUnavailable}, blocked: true},
		{name: "other failure", codes: []string{v1.CodeInternal}},
		{name: "failed under another source", codes: []string{recipes.RecipeCleanupInventoryUnavailable},
			failedUnder: func(a model.Approval) model.Approval {
				other := withSource(*a.Provenance, "other", "77777777-7777-4777-8777-777777777777")
				a.Provenance = &other
				return a
			}},
		{name: "failed under a direct record", codes: []string{recipes.RecipeCleanupInventoryUnavailable},
			failedUnder: func(a model.Approval) model.Approval {
				a.DeleteOnly, a.Provenance = false, nil
				return a
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newOutputDeleteFixture(t)
			x.provider.failCodes = tc.codes
			c8ReachCleanup(t, x.authority, x.source, x.ctx)
			released, err := x.reconcile()
			require.NoError(t, err)
			require.False(t, released)
			if tc.failedUnder != nil {
				moveOperation(t, x.store, x.provider.ops[0], tc.failedUnder)
			}
			if tc.blocked {
				for range 2 {
					released, err = x.reconcile()
					blocked, ok := errors.AsType[*RecipeCleanupBlockedError](err)
					require.True(t, ok, "%v", err)
					require.Equal(t, x.output.ResourceID, blocked.ResourceID)
					require.False(t, released)
				}
				require.Equal(t, 1, x.provider.calls, "a delete that cannot succeed is not resent")
				recorder := httptest.NewRecorder()
				require.NoError(t, ErrorResponse(t.Context(), err, http.MethodDelete, "/source").Apply(t.Context(), recorder, httptest.NewRequest(http.MethodDelete, "/source", nil)))
				require.Equal(t, http.StatusConflict, recorder.Code)
				var body v1.ErrorResponse
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
				require.Equal(t, recipes.RecipeCleanupInventoryUnavailable, body.Error.Code)
				require.Contains(t, body.Error.Message, x.output.ResourceID)
				require.Contains(t, body.Error.Message, recipes.ForceDeleteHint)

				// The user's own forced delete removes the output.
				c8DirectDelete(t, x.store, x.output.ResourceID, false)
			}
			for range 6 {
				if released, err = x.reconcile(); err != nil || released {
					break
				}
			}
			require.NoError(t, err)
			require.True(t, released)
			want := 2
			if tc.blocked {
				want = 1
			}
			require.Equal(t, want, x.provider.calls)
		})
	}
}

// moveOperation reassigns op to a new record whose approval is approval
// applied to op's record's approval.
func moveOperation(t *testing.T, s *Store, op *model.Operation, approval func(model.Approval) model.Approval) {
	t.Helper()
	ctx := t.Context()
	parent, _, err := s.GetRecord(ctx, op.RecordID)
	require.NoError(t, err)
	moved := *parent
	moved.ID, moved.Approval = uuid.NewString(), approval(parent.Approval)
	key, err := model.RecordKey(moved.ID)
	require.NoError(t, err)
	_, err = s.save(ctx, key, &moved, database.WithCreateOnly())
	require.NoError(t, err)

	opKey, err := model.OperationKey(op.ID)
	require.NoError(t, err)
	obj, err := s.db.Get(ctx, opKey)
	require.NoError(t, err)
	stored, err := model.DecodeStoredOperation(obj.Data)
	require.NoError(t, err)
	require.Equal(t, model.OperationFailed, stored.Status)
	stored.RecordID = moved.ID
	_, err = s.save(ctx, opKey, &stored, database.WithETag(obj.ETag))
	require.NoError(t, err)
}

// Every failure to issue, bind or forward the delete keeps the finalizer and
// leaves no open operation that would block a retry.
func TestControllerOutputDeleteFailsClosed(t *testing.T) {
	refused := errors.New("provider returned 500")
	for _, tc := range []struct {
		name     string
		mutate   func(*outputDeleteFixture)
		code     string
		dispatch bool
	}{
		{name: "authority unavailable", code: v1.CodeAuthorizationUnavailable, mutate: func(x *outputDeleteFixture) {
			x.authority.deletions.outputs.(*controllerOutputDeleter).authority = func() (*ControllerAuthority, error) {
				return nil, deny(v1.CodeAuthorizationUnavailable, http.MethodDelete, ownedResource, ErrControllerAuthorityUnavailable)
			}
		}},
		{name: "unowned type", code: v1.CodeAuthorizationUnavailable, mutate: func(x *outputDeleteFixture) { x.router.owners = nil }},
		{name: "deployment engine owner", code: v1.CodeAuthorizationUnavailable, mutate: func(x *outputDeleteFixture) {
			x.router.owners["applications.core/containers"] = "bicep-de.radius-system.svc"
		}},
		{name: "noncanonical owner", code: v1.CodeAuthorizationUnavailable, mutate: func(x *outputDeleteFixture) {
			x.router.owners["applications.core/containers"] = "Dynamic-RP"
		}},
		{name: "router error", code: v1.CodeAuthorizationUnavailable, mutate: func(x *outputDeleteFixture) { x.router.err = errors.New("router down") }},
		{name: "isolation unavailable", code: v1.CodeAuthorizationUnavailable, mutate: func(x *outputDeleteFixture) { x.isolation = errors.New("provider can write") }},
		{name: "another path", code: v1.CodeOperationInputMismatch, dispatch: true, mutate: func(x *outputDeleteFixture) {
			x.provider.path = "/planes/radius/local/resourcegroups/dev/providers/applications.core/containers/other"
		}},
		{name: "double bind", code: v1.CodeOperationInputMismatch, dispatch: true, mutate: func(x *outputDeleteFixture) { x.provider.binds = 2 }},
		{name: "provider refused", code: v1.CodeAuthorizationUnavailable, dispatch: true, mutate: func(x *outputDeleteFixture) { x.provider.refuse = refused }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newOutputDeleteFixture(t)
			c8ReachCleanup(t, x.authority, x.source, x.ctx)
			tc.mutate(x)

			released, err := x.reconcile()
			require.False(t, released)
			requireAuthorityCode(t, err, tc.code)
			require.Equal(t, tc.dispatch, x.provider.calls == 1)
			for _, op := range x.provider.ops {
				read, err := x.store.GetOperation(t.Context(), op.RecordID, op.ID)
				require.NoError(t, err)
				require.Equal(t, model.OperationCancelled, read.Operation.Status, "an unaccepted delete must not stay open")
			}
			require.Equal(t, SourceDeletionCleanup, c8Load(t, x.authority.deletions, x.source.prov.Ref()).Phase)
		})
	}
}

// An output outside a radius plane has no routed delete path and stays.
func TestControllerOutputDeleteRefusesCloudOutputs(t *testing.T) {
	x := newOutputDeleteFixture(t)
	deleter := x.authority.deletions.outputs.(*controllerOutputDeleter)
	err := deleter.StartOutputDelete(x.ctx, x.source.prov.Ref(), model.OwnedOutput{
		ID: "aws", ResourceID: "/planes/aws/aws/accounts/000/regions/us-east-1/providers/AWS.S3/Bucket/b",
	})
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	require.ErrorIs(t, err, ErrAdapterUnavailable)
	require.Zero(t, x.provider.calls)
}

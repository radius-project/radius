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
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func templateApproval() model.Approval {
	a := approval()
	a.Recipe = nil
	return a
}

var pinnedRecipe = model.OperationOrigin{Kind: model.OriginRecipe,
	Recipe: &model.RecipeReference{Reference: "registry/recipe@sha256:pinned"}}

// overwriteOperation writes op around the store, as a backend compromise or a
// bug in another writer would.
func overwriteOperation(t *testing.T, s *Store, op *model.Operation) {
	t.Helper()
	key, err := model.OperationKey(op.ID)
	require.NoError(t, err)
	require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: op}))
}

func TestCreateOperationDerivesOrigin(t *testing.T) {
	for name, tc := range map[string]struct {
		approval model.Approval
		want     model.OperationOrigin
	}{
		"template": {templateApproval(), model.OperationOrigin{Kind: model.OriginTemplate}},
		"recipe":   {approval(), pinnedRecipe},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			r, etag, err := s.CreateRecord(t.Context(), tc.approval, time.Time{})
			require.NoError(t, err)
			op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
			require.NoError(t, err)
			require.Equal(t, tc.want, op.Origin)
			read, err := s.GetOperation(t.Context(), r.ID, op.ID)
			require.NoError(t, err)
			require.Equal(t, op, read.Operation, "the origin round-trips through the store")
			// Approval.Recipe is kept unchanged for existing consumers.
			require.Equal(t, tc.approval.Recipe, read.Record.Approval.Recipe)
		})
	}
}

// TestOperationOriginSurvivesLifecycle shows every UCP write keeps the origin
// set at creation.
func TestOperationOriginSurvivesLifecycle(t *testing.T) {
	s, _ := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	attempt := claim(t, s, env)
	_, err := s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
	require.NoError(t, err)
	op, err := s.CompleteOperation(t.Context(), env, worker, attempt, model.OperationSucceeded, nil)
	require.NoError(t, err)
	require.Equal(t, pinnedRecipe, op.Origin)
	require.Equal(t, pinnedRecipe, stored(t, s, env).Operation.Origin)

	env, _ = queuedOperation(t, s, templateApproval())
	read := stored(t, s, env)
	_, err = s.TransitionOperation(t.Context(), env.RecordID, env.OperationID, read.ETag, model.OperationCancelled, nil)
	require.NoError(t, err)
	require.Equal(t, model.OperationOrigin{Kind: model.OriginTemplate}, stored(t, s, env).Operation.Origin)
}

func TestSaveOperationRejectsOriginChange(t *testing.T) {
	for name, origin := range map[string]model.OperationOrigin{
		"recipe to template": {Kind: model.OriginTemplate},
		"other recipe": {Kind: model.OriginRecipe,
			Recipe: &model.RecipeReference{Reference: "registry/other@sha256:pinned"}},
		"cleared": {},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			env, _ := queuedOperation(t, s, approval())
			read := stored(t, s, env)
			read.Operation.Origin = origin
			_, err := s.saveOperation(t.Context(), read)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			after := stored(t, s, env)
			require.Equal(t, pinnedRecipe, after.Operation.Origin)
			require.Equal(t, read.ETag, after.ETag, "the rejected write stored nothing")
		})
	}
}

// TestStoredOriginMismatchFailsClosed shows an origin written around the store
// is never trusted: reads and every write path reject the operation.
func TestStoredOriginMismatchFailsClosed(t *testing.T) {
	s, _ := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	op := *stored(t, s, env).Operation
	op.Origin = model.OperationOrigin{Kind: model.OriginTemplate}
	overwriteOperation(t, s, &op)
	_, err := s.GetOperation(t.Context(), env.RecordID, env.OperationID)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	_, err = s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

func TestChildOperationInheritsOrigin(t *testing.T) {
	for name, a := range map[string]model.Approval{"template": templateApproval(), "recipe": approval()} {
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			r, etag, err := s.CreateRecord(t.Context(), a, time.Time{})
			require.NoError(t, err)
			parent, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
			require.NoError(t, err)
			child, err := s.createChildOperation(t.Context(), r.ID, etag, operation(), nil, parent.ID)
			require.NoError(t, err)
			require.Equal(t, parent.Origin, child.Origin)
			require.Equal(t, model.OriginFor(a), child.Origin)
			// The idempotent retry returns the same child with its origin.
			again, err := s.createChildOperation(t.Context(), r.ID, etag, operation(), nil, parent.ID)
			require.NoError(t, err)
			require.Equal(t, child, again)
		})
	}
}

func TestChildOperationRejectsOriginMismatch(t *testing.T) {
	t.Run("parent with a tampered origin", func(t *testing.T) {
		s, _ := fixture(t)
		r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
		require.NoError(t, err)
		parent, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
		require.NoError(t, err)
		parent.Origin = model.OperationOrigin{Kind: model.OriginTemplate}
		overwriteOperation(t, s, parent)
		_, err = s.createChildOperation(t.Context(), r.ID, etag, operation(), nil, parent.ID)
		require.ErrorIs(t, err, &database.ErrInvalid{})
		_, err = s.GetOperation(t.Context(), r.ID, childOperationID(parent.ID, operation().InputHash))
		require.ErrorIs(t, err, &database.ErrNotFound{}, "no child was stored")
	})

	t.Run("parent under another record", func(t *testing.T) {
		s, _ := fixture(t)
		template, templateETag, err := s.CreateRecord(t.Context(), templateApproval(), time.Time{})
		require.NoError(t, err)
		parent, _, err := s.CreateOperation(t.Context(), template.ID, templateETag, operation())
		require.NoError(t, err)
		recipe, recipeETag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
		require.NoError(t, err)
		_, err = s.createChildOperation(t.Context(), recipe.ID, recipeETag, operation(), nil, parent.ID)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	})

	t.Run("stored child with another origin", func(t *testing.T) {
		s, _ := fixture(t)
		r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
		require.NoError(t, err)
		parent, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
		require.NoError(t, err)
		child, err := s.createChildOperation(t.Context(), r.ID, etag, operation(), nil, parent.ID)
		require.NoError(t, err)
		child.Origin = model.OperationOrigin{Kind: model.OriginTemplate}
		overwriteOperation(t, s, child)
		_, err = s.createChildOperation(t.Context(), r.ID, etag, operation(), nil, parent.ID)
		require.ErrorIs(t, err, errChildConflict)
	})
}

// TestNestedRecordOperationKeepsRecipe shows operations under nested records
// carry the root's recipe, since nested records cannot change it.
func TestNestedRecordOperationKeepsRecipe(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	for _, r := range []*model.Record{c.root, c.child, c.grandchild} {
		env := queueOn(t, s, r.ID)
		require.Equal(t, pinnedRecipe, stored(t, s, env).Operation.Origin, r.ID)
	}
}

func TestProviderChildOperationKeepsRecipe(t *testing.T) {
	for name, fixture := range map[string]func(*testing.T) (*providerFixture, *ProviderAuthority){
		"root": newProviderFixture, "nested": newNestedProviderFixture,
	} {
		t.Run(name, func(t *testing.T) {
			p, a := fixture(t)
			parent, err := p.store.GetOperation(t.Context(), p.record.ID, p.parentID)
			require.NoError(t, err)
			require.Equal(t, model.OriginRecipe, parent.Operation.Origin.Kind)
			require.Equal(t, p.root.Approval.Recipe, parent.Operation.Origin.Recipe)
			// The routed child input carries no recipe, yet the child keeps
			// the recipe its record and parent run.
			child, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{}}`)))
			require.NoError(t, err)
			require.Equal(t, parent.Operation.Origin, child.Origin)
		})
	}
}

func TestChildRequestRejectsCallerOrigin(t *testing.T) {
	_, r := enforcedRuntime(t)
	body := `{"parent":{"envelope":{"recordId":"11111111-1111-4111-8111-111111111111","operationId":"22222222-2222-4222-8222-222222222222"},"attempt":{"attemptId":"33333333-3333-4333-8333-333333333333","generation":1,"proof":"` + strings.Repeat("A", 43) + `"},"work":{"resourceId":"/r","action":"a","input":{"method":"PUT","path":"/r","apiVersion":"v"}}},` +
		`"input":{"method":"PUT","path":"/r","apiVersion":"v"%s}%s}`
	// Without an origin the same body decodes and is refused later, by
	// authority, so a 400 below comes from the origin field.
	w := serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, "/operations/children",
		strings.ReplaceAll(body, "%s", ""))
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	for name, extra := range map[string][2]string{
		"top level": {"", `,"origin":{"kind":"template"}`},
		"in input":  {`,"origin":{"kind":"template"}`, ""},
	} {
		w := serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, "/operations/children",
			strings.Replace(strings.Replace(body, "%s", extra[0], 1), "%s", extra[1], 1))
		require.Equal(t, http.StatusBadRequest, w.Code, name)
		requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
	}
}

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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

// longAfter is beyond the lease, renewal and clock-skew window the earlier
// timeout-based fence allowed, yet within record and work lease lifetimes so
// only the latch can refuse. The model tests cover arbitrarily long service.
const longAfter = 3 * time.Minute

func isolationReady(context.Context) error { return nil }

func TestCallbackIsolationReadiness(t *testing.T) {
	_, r := enforcedRuntime(t)
	r.options.Store = NewStore(untouchedDB{t: t}, time.Now)
	anchor := CallbackAnchor{
		Envelope: model.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()},
		Attempt:  model.Attempt{ID: uuid.NewString(), Generation: 1, Proof: strings.Repeat("A", 43)},
	}
	for _, check := range []func(context.Context) error{nil, func(context.Context) error { return errors.New("isolation unavailable") }} {
		r.options.IsolationReadiness = check
		req := callbackRequest(t, componentContext(t.Context(), "bicep-de"), anchor, `{}`)
		out, response := bindProxy(r, req)
		require.Nil(t, out)
		require.NotNil(t, response)
		rec := httptest.NewRecorder()
		require.NoError(t, response.Apply(req.Context(), rec, req))
		requireHTTPCode(t, rec, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	}
}

func TestExecutionIsolationReadinessRecheckedBeforeActivation(t *testing.T) {
	db := inmemory.NewClient()
	calls := 0
	r := NewRuntime(RuntimeOptions{
		ComponentMode: authz.ModeEnforce, Store: NewStore(db, time.Now),
		IsolationReadiness: func(context.Context) error {
			calls++
			if calls > 1 {
				return &authz.DeniedError{Code: v1.CodeAuthorizationFailed}
			}
			return nil
		},
	})
	w := serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, "/leases/claim", validFenceRequest(t, "/leases/claim"))
	requireHTTPCode(t, w, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	require.Equal(t, 2, calls, "isolation lost during validation must prevent activation")
	_, err := db.Get(t.Context(), model.FenceKey())
	require.ErrorIs(t, err, &database.ErrNotFound{})

	r.options.IsolationReadiness = isolationReady
	w = serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, "/leases/claim", validFenceRequest(t, "/leases/claim"))
	requireHTTPCode(t, w, http.StatusForbidden, v1.CodeExecutionRecordNotActive)
	fence, etag, err := model.ReadModeFence(t.Context(), db)
	require.NoError(t, err)
	require.Equal(t, model.FenceEnforce, fence.Mode, "a ready and well-formed request can activate")
	r.options.IsolationReadiness = nil
	w = serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, "/leases/claim", validFenceRequest(t, "/leases/claim"))
	requireHTTPCode(t, w, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	after, afterETag, err := model.ReadModeFence(t.Context(), db)
	require.NoError(t, err)
	require.Equal(t, fence, after)
	require.Equal(t, etag, afterETag)
}

func TestExecutionIsolationReadiness(t *testing.T) {
	for _, existing := range []bool{false, true} {
		for _, ready := range []bool{false, true} {
			t.Run(fmt.Sprintf("existing=%v ready=%v", existing, ready), func(t *testing.T) {
				db := inmemory.NewClient()
				if existing {
					_, err := model.ActivateEnforce(t.Context(), db, "")
					require.NoError(t, err)
				}
				before, etag, err := model.ReadModeFence(t.Context(), db)
				if existing {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, &database.ErrNotFound{})
				}
				r := NewRuntime(RuntimeOptions{
					ComponentMode: authz.ModeEnforce, Store: NewStore(untouchedDB{t: t}, time.Now),
				})
				if ready {
					r.options.IsolationReadiness = func(context.Context) error { return errors.New("provider still has write access") }
				}
				env := model.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()}
				reqBody := claimBody(t, env, routedWork())
				w := serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, "/leases/claim", reqBody)
				requireHTTPCode(t, w, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
				after, afterETag, err := model.ReadModeFence(t.Context(), db)
				if existing {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, &database.ErrNotFound{})
				}
				require.Equal(t, before, after)
				require.Equal(t, etag, afterETag, "unavailable isolation must not write or reuse the fence")
			})
		}
	}
}

func TestMalformedExecutionRequestDoesNotActivate(t *testing.T) {
	for _, path := range []string{"/leases/claim", "/leases/extend", "/leases/release", "/leases/complete", "/operations/children",
		"/records/" + uuid.NewString() + "/nested"} {
		t.Run(path, func(t *testing.T) {
			_, r := enforcedRuntime(t)
			r.options.Store = NewStore(inmemory.NewClient(), time.Now)
			r.options.IsolationReadiness = isolationReady
			w := serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, path, "{}")
			requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
			fence, _, err := model.ReadModeFence(t.Context(), r.options.Store.db)
			require.ErrorIs(t, err, &database.ErrNotFound{})
			require.Nil(t, fence, "malformed request must not activate a new epoch")
		})
	}
}

func validFenceRequest(t *testing.T, path string) string {
	t.Helper()
	env := model.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()}
	attempt := model.Attempt{ID: uuid.NewString(), Generation: 1, Proof: strings.Repeat("A", 43)}
	work := routedWork()
	wire := routedWorkBody{ResourceID: work.ResourceID, Action: work.Action, Input: workRequest{
		Method: work.Input.Method, Path: work.Input.Path, APIVersion: work.Input.APIVersion, Body: work.Input.Body,
	}}
	switch path {
	case "/leases/claim":
		return claimBody(t, env, work)
	case "/leases/extend", "/leases/release":
		return leaseBody(t, leaseRequest{Envelope: env, Attempt: attempt})
	case "/leases/complete":
		return leaseBody(t, completeRequest{Envelope: env, Attempt: attempt, Status: model.OperationSucceeded})
	case "/operations/children":
		return leaseBody(t, map[string]any{
			"parent": map[string]any{"envelope": env, "attempt": attempt, "work": wire},
			"input":  wire.Input,
		})
	default:
		return leaseBody(t, issueRequest{Request: workRequest{
			Method: http.MethodPut, Path: authorityTarget, APIVersion: testAPIVersion,
		}})
	}
}

// serveNonEnforce latches non-enforce service, as an Off or DryRun UCP does
// before it serves, and returns the latch token.
func serveNonEnforce(t *testing.T, s *Store) string {
	t.Helper()
	fence, err := model.PublishNonEnforce(t.Context(), s.db)
	require.NoError(t, err)
	return fence.NonEnforceToken
}

// requireDeleteFenced checks every path that could authorize a delete of
// ownedResource from source A's inventory entry. pre is a delete-only claim
// made while the owner was still deletable, or nil.
func requireDeleteFenced(t *testing.T, s *Store, pre *sourceWrite, msg string) {
	t.Helper()
	require.False(t, deletable(t, s, sourceA), msg)
	_, _, err := s.GetOwnedOutput(t.Context(), ownedResource)
	require.ErrorIs(t, err, model.ErrInventoryFenced, msg)
	before := entryOf(t, s, ownedResource)
	r, etag, err := s.CreateSourceRecord(t.Context(), deleteOnlyApproval(sourceA), 0, time.Time{}, admitAll)
	require.NoError(t, err)
	binding, err := model.BindInput(ownedResource, ownedDelete, worker, writeInput(ownedResource))
	require.NoError(t, err)
	_, _, err = s.CreateOperation(t.Context(), r.ID, etag, binding)
	require.ErrorIs(t, err, model.ErrOutsideBounds, msg)
	if pre != nil {
		_, err = prepareInventoryDelete(t, s, pre)
		require.ErrorIs(t, err, model.ErrOutsideBounds, msg)
		require.ErrorIs(t, err, model.ErrInventoryFenced, msg)
	}
	require.Equal(t, before, entryOf(t, s, ownedResource), "a refused delete-only path leaves the entry")
}

// Off deletes go directly to the database, never through the inventory, so
// the owner from before Off survives. Enforce must not let it delete the
// resource Off recreated at the same ID.
func TestModeFenceEnforceOffEnforceRecreatedID(t *testing.T) {
	s, now := fixture(t)
	owner := ownedByA(t, s)
	pre := claimDelete(t, s, "delete-only", sourceA)

	// Off serves: it publishes, then deletes and recreates the ID directly.
	token := serveNonEnforce(t, s)
	require.NoError(t, s.db.Delete(t.Context(), ownedResource))
	require.NoError(t, saveResource(s, ownedResource))
	require.Equal(t, owner, entryOf(t, s, ownedResource).Owned, "the stale owner survives Off")
	requireDeleteFenced(t, s, pre, "no enforce epoch is active while Off serves")
	_, err := s.ListOwnedOutputs(t.Context(), sourceA.Ref())
	require.ErrorIs(t, err, model.ErrInventoryFenced)

	// Enforce cannot resume however long Off has served, until the operator
	// confirms that Off stopped.
	_, err = s.ActivateEnforce(t.Context())
	require.ErrorIs(t, err, model.ErrNonEnforceActive)
	*now = now.Add(longAfter)
	_, err = s.ActivateEnforce(t.Context())
	require.ErrorIs(t, err, model.ErrNonEnforceActive)

	_, err = s.WithNonEnforceConfirmation(token).ActivateEnforce(t.Context())
	require.NoError(t, err)
	requireDeleteFenced(t, s, pre, "the owner from before Off never regains cleanup authority")
	listed, err := s.ListOwnedOutputs(t.Context(), sourceA.Ref())
	require.NoError(t, err)
	require.Empty(t, listed, "a delete-only record is never derived for a fenced owner")
	_, err = s.db.Get(t.Context(), ownedResource)
	require.NoError(t, err, "the recreated resource is untouched")

	// The ID is usable again under the new epoch: an unrecorded delete
	// removes the recreated resource, and a new create is deletable.
	deleteToken, err := s.PrepareUnrecordedDelete(t.Context(), ownedResource)
	require.NoError(t, err)
	require.NoError(t, s.FinishUnrecordedDelete(t.Context(), ownedResource, deleteToken, s.db.Delete(t.Context(), ownedResource)))
	fresh := ownedByA(t, s)
	require.Greater(t, fresh.FenceEpoch, owner.FenceEpoch)
	listed, err = s.ListOwnedOutputs(t.Context(), sourceA.Ref())
	require.NoError(t, err)
	require.Equal(t, []model.OwnedOutput{*fresh}, listed)
}

// The epoch is read when the create is prepared, so a create prepared before
// non-enforce service and confirmed after Enforce resumes is still fenced.
func TestModeFenceCreateSpanningNonEnforce(t *testing.T) {
	for name, publishBefore := range map[string]bool{"prepared before Off": false, "prepared during Off": true} {
		t.Run(name, func(t *testing.T) {
			s, now := fixture(t)
			w := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
			var token string
			if publishBefore {
				token = serveNonEnforce(t, s)
			}
			w.prepare(t, s, ownedResource)
			if !publishBefore {
				token = serveNonEnforce(t, s)
			}
			// The outstanding create does not unblock enforce either.
			*now = now.Add(longAfter)
			_, err := s.ActivateEnforce(t.Context())
			require.ErrorIs(t, err, model.ErrNonEnforceActive)
			_, err = s.WithNonEnforceConfirmation(token).ActivateEnforce(t.Context())
			require.NoError(t, err)
			require.NoError(t, saveResource(s, ownedResource))
			out, err := w.confirm(s, ownedResource)
			require.NoError(t, err)
			require.Equal(t, entryOf(t, s, ownedResource).Owned, out)
			requireDeleteFenced(t, s, nil, "the create was prepared before the active epoch")
		})
	}
}

// A delete that FinishDelete restores keeps its old epoch, so a restore after
// a mode change does not revive cleanup authority.
func TestModeFenceRestoredOwnerStaysFenced(t *testing.T) {
	s, now := fixture(t)
	owner := ownedByA(t, s)
	d := claimDelete(t, s, "ordinary", sourceA)
	token, err := prepareInventoryDelete(t, s, d)
	require.NoError(t, err)
	latch := serveNonEnforce(t, s)
	*now = now.Add(longAfter)
	_, err = s.WithNonEnforceConfirmation(latch).ActivateEnforce(t.Context())
	require.NoError(t, err)
	require.NoError(t, finishInventoryDelete(t, s, d, token, &database.ErrConcurrency{}))
	require.Equal(t, owner, entryOf(t, s, ownedResource).Owned)
	requireDeleteFenced(t, s, nil, "a restored owner keeps its old epoch")
}

// Entries written before the fence existed carry epoch zero, and a store
// without a fence has no enforce epoch.
func TestModeFenceMissingFence(t *testing.T) {
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	s := NewStore(inmemory.NewClient(), func() time.Time { return now })
	legacy := model.OwnedOutput{
		ID: model.OwnedOutputID(ownedResource), ResourceID: ownedResource, Origin: sourceA.Ref(),
		Subject: "user", Application: "/app", Environment: "/env",
		Evidence: model.CreationEvidence{RecordID: "00000000-0000-4000-8000-000000000001", OperationID: "00000000-0000-4000-8000-000000000002",
			AttemptID: "00000000-0000-4000-8000-000000000003", Generation: 1, Component: worker,
			PreparationID: "00000000-0000-4000-8000-000000000004", CreatedAt: now},
	}
	key, err := model.OwnedOutputKey(ownedResource)
	require.NoError(t, err)
	require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key},
		Data: model.InventoryEntry{ID: legacy.ID, ResourceID: ownedResource, Owned: &legacy}}))
	requireDeleteFenced(t, s, nil, "no fence has been written")
	epoch, err := s.ActivateEnforce(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(1), epoch)
	requireDeleteFenced(t, s, nil, "an entry from before the fence is never deletable")
}

// fenceSaveFailDB fails every write of the mode fence, as an outage during
// a transition would. With commit set, the write commits before it fails, as
// a lost acknowledgement would.
type fenceSaveFailDB struct {
	database.Client
	commit bool
}

func (d fenceSaveFailDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if obj.ID == model.FenceKey() {
		if d.commit {
			if err := d.Client.Save(ctx, obj, opts...); err != nil {
				return err
			}
		}
		return errUnavailable
	}
	return d.Client.Save(ctx, obj, opts...)
}

// A transition that does not complete, or whose acknowledgement is lost,
// never opens enforce: the execution APIs fail closed until a retry reads
// the committed fence, and no owner from before the transition becomes
// deletable either way.
func TestModeFenceTransitionFailure(t *testing.T) {
	_, r := enforcedRuntime(t)
	s := r.options.Store
	owner := ownedByA(t, s)
	token := serveNonEnforce(t, s)
	s.WithNonEnforceConfirmation(token)

	healthy := s.db
	s.db = fenceSaveFailDB{Client: healthy}
	_, err := s.ActivateEnforce(t.Context())
	require.ErrorIs(t, err, errUnavailable)
	w := serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, "/leases/claim", validFenceRequest(t, "/leases/claim"))
	requireHTTPCode(t, w, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	fence, _, err := model.ReadModeFence(t.Context(), healthy)
	require.NoError(t, err)
	require.Equal(t, model.FenceNonEnforce, fence.Mode, "a failed activation leaves the latch")
	s.db = healthy
	requireDeleteFenced(t, s, nil, "a failed activation never resumes the old epoch")

	// A non-enforce UCP whose publication fails must not serve. Whether or
	// not the write committed, the confirmed token no longer opens enforce
	// unless the fence is unchanged.
	for _, commit := range []bool{false, true} {
		_, err = model.PublishNonEnforce(t.Context(), fenceSaveFailDB{Client: healthy, commit: commit})
		require.ErrorIs(t, err, errUnavailable)
		after, _, err := model.ReadModeFence(t.Context(), healthy)
		require.NoError(t, err)
		require.Equal(t, model.FenceNonEnforce, after.Mode)
		if !commit {
			require.Equal(t, fence, after, "a publication that did not commit leaves the fence")
			continue
		}
		require.NotEqual(t, token, after.NonEnforceToken, "a lost acknowledgement still latches")
		_, err = s.ActivateEnforce(t.Context())
		require.ErrorIs(t, err, model.ErrNonEnforceActive, "the earlier confirmation does not end the committed latch")
		token = after.NonEnforceToken
		s.WithNonEnforceConfirmation(token)
	}

	// An activation whose acknowledgement is lost committed the new epoch;
	// the next request reuses it.
	s.db = fenceSaveFailDB{Client: healthy, commit: true}
	_, err = s.ActivateEnforce(t.Context())
	require.ErrorIs(t, err, errUnavailable)
	s.db = healthy
	epoch, err := s.ActivateEnforce(t.Context())
	require.NoError(t, err)
	require.Greater(t, epoch, owner.FenceEpoch)
	committed, _, err := model.ReadModeFence(t.Context(), healthy)
	require.NoError(t, err)
	require.Equal(t, model.ModeFence{ID: committed.ID, Epoch: epoch, Mode: model.FenceEnforce}, *committed)
	requireDeleteFenced(t, s, nil, "the retried activation starts a new epoch")
	w = serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, "/leases/claim", "{}")
	// Malformed requests are rejected before the fence is consulted.
	requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
}

// Every execution API activates the enforce epoch before it touches records,
// and fails closed while an unconfirmed latch is set, however long passes.
func TestExecutionAPIsRequireEnforceEpoch(t *testing.T) {
	f, r := enforcedRuntime(t)
	record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, r.options.Store, record.ID)
	token := serveNonEnforce(t, r.options.Store)

	worker := componentContext(t.Context(), "dynamic-rp")
	submitter := componentContext(t.Context(), "bicep-de")
	for range 2 {
		for _, path := range []string{"/leases/claim", "/leases/extend", "/leases/release", "/leases/complete", "/operations/children",
			"/records/" + record.ID + "/nested"} {
			w := serve(t, r, worker, http.MethodPost, path, validFenceRequest(t, path))
			requireHTTPCode(t, w, http.StatusServiceUnavailable, CodeExecutionModeFenced)
			require.NotContains(t, w.Body.String(), token, "the latch token is logged, not returned to callers")
		}
		_, response := bindProxy(r, callbackRequest(t, submitter, anchor, `{"properties":{}}`))
		require.NotNil(t, response, "a callback is not forwarded while the latch is set")
		rec := httptest.NewRecorder()
		require.NoError(t, response.Apply(submitter, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
		requireHTTPCode(t, rec, http.StatusServiceUnavailable, CodeExecutionModeFenced)
		*f.now = f.now.Add(longAfter)
	}

	r.options.Store.WithNonEnforceConfirmation(token)
	confirmed := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
	out, response := bindProxy(r, callbackRequest(t, submitter, rootAnchor(t, r.options.Store, confirmed.ID), `{"properties":{}}`))
	require.Nil(t, response)
	require.NotNil(t, out)
	w := serve(t, r, worker, http.MethodPost, "/leases/claim", "{}")
	// Malformed requests are rejected before the fence is consulted.
	requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
	fence, _, err := model.ReadModeFence(t.Context(), r.options.Store.db)
	require.NoError(t, err)
	require.Equal(t, model.FenceEnforce, fence.Mode)
}

// Concurrent non-enforce publications, activations and delete-only checks
// never leave an owner from before a publication deletable, and only the
// latest token opens enforce.
func TestModeFenceConcurrentTransitions(t *testing.T) {
	s, _ := fixture(t)
	owner := ownedByA(t, s)
	first := serveNonEnforce(t, s)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := model.PublishNonEnforce(t.Context(), s.db)
			require.NoError(t, err)
		})
		wg.Go(func() {
			_, err := model.ActivateEnforce(t.Context(), s.db, first)
			if err != nil {
				require.ErrorIs(t, err, model.ErrNonEnforceActive)
			}
		})
		wg.Go(func() {
			_, _, err := s.GetOwnedOutput(t.Context(), ownedResource)
			if err != nil {
				require.ErrorIs(t, err, model.ErrInventoryFenced)
			}
		})
	}
	wg.Wait()
	latest, _, err := model.ReadModeFence(t.Context(), s.db)
	require.NoError(t, err)
	require.Equal(t, model.FenceNonEnforce, latest.Mode, "every publication lands after or ends any activation")
	_, err = s.WithNonEnforceConfirmation(first).ActivateEnforce(t.Context())
	require.ErrorIs(t, err, model.ErrNonEnforceActive)
	epoch, err := s.WithNonEnforceConfirmation(latest.NonEnforceToken).ActivateEnforce(t.Context())
	require.NoError(t, err)
	require.Greater(t, epoch, owner.FenceEpoch)
	requireDeleteFenced(t, s, nil, "the owner predates every publication")
}

func TestErrorResponseModeFenced(t *testing.T) {
	rec := httptest.NewRecorder()
	response := ErrorResponse(t.Context(), errors.Join(errors.New("activate"), model.ErrNonEnforceActive), http.MethodPost, "/leases/claim")
	require.NoError(t, response.Apply(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/", nil)))
	requireHTTPCode(t, rec, http.StatusServiceUnavailable, CodeExecutionModeFenced)
	var body v1.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, model.ErrNonEnforceActive.Error(), body.Error.Message)
}

// A fence that cannot be read is an unavailable check, not a scope denial,
// for every delete-only admission path.
func TestDeleteOnlyScopeFenceUnreadable(t *testing.T) {
	s, _ := fixture(t)
	ownedByA(t, s)
	require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: model.FenceKey()},
		Data: map[string]any{"id": "wrong"}}))

	err := model.CheckWorkScope(t.Context(), s.InventoryReader, deleteOnlyApproval(sourceA), ownedDelete, ownedResource)
	require.Error(t, err)
	require.NotErrorIs(t, err, model.ErrOutsideBounds)
	require.ErrorIs(t, err, model.ErrFenceUnavailable)
	_, _, err = s.GetOwnedOutput(t.Context(), ownedResource)
	require.ErrorIs(t, err, model.ErrFenceUnavailable)
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

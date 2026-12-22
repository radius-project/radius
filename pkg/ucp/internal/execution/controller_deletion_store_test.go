/*
Copyright 2023 The Radius Authors.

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
	"math"
	"net/http"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

// c8Executor drives B's canonical delete-only flow for one frozen output: it
// mints a delete-only record through the fenced store, claims the delete and
// prepares and finishes it in the inventory with outcome.
type c8Executor struct {
	t       *testing.T
	store   *Store
	prov    *model.Provenance // sourceA when nil
	outcome error
	err     error
	calls   int
	deletes []*sourceWrite
}

func (e *c8Executor) StartOutputDelete(ctx context.Context, ref model.SourceRef, output model.OwnedOutput) error {
	e.calls++
	if e.err != nil {
		return e.err
	}
	t := e.t
	p := sourceA
	if e.prov != nil {
		p = *e.prov
	}
	require.Equal(t, p.Ref(), ref)
	r, etag, err := fencedStore{Store: e.store, deletions: NewControllerSourceDeletions(e.store)}.
		CreateSourceRecord(ctx, deleteOnlyApproval(p), 0, time.Time{}, admitAll)
	if err != nil {
		return err
	}
	d := claimOn(t, e.store, r, etag, ownedDelete, output.ResourceID)
	e.deletes = append(e.deletes, &d)
	token, err := e.store.PrepareDelete(ctx, d.envelope, worker, d.attempt, output.ResourceID)
	require.NoError(t, err)
	return e.store.FinishDelete(ctx, d.envelope, worker, d.attempt, output.ResourceID, token, e.outcome)
}

// c8Owned inventories ownedResource under a and completes the write, as a
// finished worker does, so no revoked lease remains.
func c8Owned(t *testing.T, s *Store, a model.Approval) *model.OwnedOutput {
	t.Helper()
	w := claimWrite(t, s, a, ownedWrite, ownedResource)
	w.prepare(t, s, ownedResource)
	out, err := w.confirm(s, ownedResource)
	require.NoError(t, err)
	c8Complete(t, s, w)
	return out
}

// c8Complete completes w with a result, as a real deployment does: stored
// operations that carry one must stay readable to every inventory scan.
func c8Complete(t *testing.T, s *Store, w sourceWrite) {
	t.Helper()
	_, err := s.CompleteOperation(t.Context(), w.envelope, worker, w.attempt, model.OperationSucceeded, json.RawMessage(`{"outputs":{"n":1}}`))
	require.NoError(t, err)
}

func c8Deletions(t *testing.T) (*Store, *ControllerSourceDeletions, *time.Time) {
	t.Helper()
	s, now := fixture(t)
	return s, NewControllerSourceDeletions(s), now
}

func c8Fenced(s *Store, d *ControllerSourceDeletions) fencedStore {
	return fencedStore{Store: s, deletions: d}
}

// c8Step reloads the durable marker, as a restarted UCP would.
func c8Step(t *testing.T, d *ControllerSourceDeletions) SourceDeletionState {
	t.Helper()
	st, err := d.BeginSourceDeletion(t.Context(), sourceA)
	require.NoError(t, err)
	return st
}

// c8Cleanup begins ref's deletion and runs it to Cleanup.
func c8Cleanup(t *testing.T, d *ControllerSourceDeletions, ref model.SourceRef) SourceDeletionState {
	t.Helper()
	st, err := d.BeginSourceDeletion(t.Context(), refProvenance(ref))
	require.NoError(t, err)
	require.NoError(t, d.RevokeSourceWork(t.Context(), st))
	require.NoError(t, d.AdvanceSourceCleanup(t.Context(), st))
	st, err = d.BeginSourceDeletion(t.Context(), refProvenance(ref))
	require.NoError(t, err)
	require.Equal(t, SourceDeletionCleanup, st.Phase)
	return st
}

func requirePending(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, errSourceDeletionPending)
}

func TestC8SourceDeletionDeletesFrozenOutputThenReleases(t *testing.T) {
	s, d, now := c8Deletions(t)
	out := c8Owned(t, s, sourceApproval(sourceA))

	st := c8Step(t, d)
	require.Equal(t, SourceDeletionRevoking, st.Phase)
	require.Equal(t, st, c8Step(t, d), "begin is idempotent and does not reseal")

	// The fence rejects new work for the source, and even its delete-only
	// cleanup, until revocation has finished.
	for _, a := range []model.Approval{sourceApproval(sourceA), deleteOnlyApproval(sourceA)} {
		_, _, err := c8Fenced(s, d).CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), time.Time{}, admitAll)
		require.ErrorIs(t, err, ErrSourceDeleting)
	}

	require.NoError(t, d.RevokeSourceWork(t.Context(), st))
	require.Empty(t, activeRecords(t, s))
	require.NoError(t, d.AdvanceSourceCleanup(t.Context(), st))
	require.ErrorIs(t, d.AdvanceSourceCleanup(t.Context(), st), &database.ErrConcurrency{}, "stale revisions never advance")

	st = c8Step(t, d)
	require.Equal(t, SourceDeletionCleanup, st.Phase)
	require.Equal(t, SourceInventoryFrozen, st.Settlement)
	require.Len(t, st.Outputs, 1)
	require.True(t, sameOutput(*out, st.Outputs[0]))

	// New ordinary work stays fenced in cleanup.
	a := sourceApproval(sourceA)
	_, _, err := c8Fenced(s, d).CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), time.Time{}, admitAll)
	require.ErrorIs(t, err, ErrSourceDeleting)

	// No executor: unavailable, never success.
	require.ErrorIs(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false), ErrAdapterUnavailable)
	require.ErrorIs(t, d.CompleteSourceCleanup(t.Context(), st), errSourceDeletionPending)

	*now = now.Add(time.Minute)
	exec := &c8Executor{t: t, store: s}
	d.outputs = exec
	requirePending(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false))
	require.Equal(t, 1, exec.calls)
	require.Nil(t, entryOf(t, s, ownedResource))

	// A restart recovers the finished delete as a receipt without deleting again.
	st = c8Step(t, d)
	require.NoError(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false))
	require.Equal(t, 1, exec.calls)
	st = c8Step(t, d)
	require.Equal(t, []string{st.Outputs[0].ID}, st.Completed)
	require.NoError(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false), "a recorded receipt is idempotent")

	require.ErrorIs(t, d.ReleaseSourceFinalizer(t.Context(), st), &database.ErrConcurrency{}, "release requires FinalizerReady")
	// Retention may collect the receipt's operation and record; the stored
	// receipt still completes cleanup.
	dropStored(t, s, model.OperationType, model.RecordType)
	st = c8Step(t, d)
	require.NoError(t, d.CompleteSourceCleanup(t.Context(), st))
	st = c8Step(t, d)
	require.Equal(t, SourceDeletionFinalizerReady, st.Phase)
	require.NoError(t, d.ReleaseSourceFinalizer(t.Context(), st))
	require.NoError(t, d.ReleaseSourceFinalizer(t.Context(), st), "release is repeatable until the source is gone")
}

// The owner chain verified when deletion began is pinned: a retry that
// observes another chain neither rebinds it nor issues a fresh delete, yet
// still recovers a delete B already finished.
func TestC8SourceDeletionPinsOwners(t *testing.T) {
	s, d, now := c8Deletions(t)
	c8Owned(t, s, sourceApproval(sourceA))
	st := c8Step(t, d)
	require.Equal(t, sourceA.Owners, st.Owners)
	moved := sourceA
	moved.Owners = []model.ObjectKey{{Group: "kustomize.toolkit.fluxcd.io", Kind: "Kustomization", Namespace: "team-a", Name: "other", UID: "44444444-4444-4444-8444-444444444444"}}
	again, err := d.BeginSourceDeletion(t.Context(), moved)
	require.NoError(t, err)
	require.Equal(t, sourceA.Owners, again.Owners, "a retry never rebinds the pinned owners")
	require.NoError(t, d.RevokeSourceWork(t.Context(), st))
	require.NoError(t, d.AdvanceSourceCleanup(t.Context(), st))
	st = c8Step(t, d)
	require.Equal(t, sourceA.Owners, st.Owners)

	*now = now.Add(time.Minute)
	exec := &c8Executor{t: t, store: s}
	d.outputs = exec
	require.ErrorIs(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], true), model.ErrSourceChanged)
	require.Zero(t, exec.calls, "recovery-only never issues a fresh delete")

	// A delete B finished before its receipt was saved is still recovered.
	requirePending(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false))
	require.Equal(t, 1, exec.calls)
	st = c8Step(t, d)
	require.NoError(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], true))
	require.Equal(t, 1, exec.calls)
	st = c8Step(t, d)
	require.Equal(t, []string{st.Outputs[0].ID}, st.Completed)
	require.Equal(t, sourceA.Owners, st.Owners)
}

func TestC8SourceDeletionVerifiedEmpty(t *testing.T) {
	s, d, _ := c8Deletions(t)
	st := c8Cleanup(t, d, sourceA.Ref())
	require.Empty(t, st.Outputs)
	require.Equal(t, SourceInventoryVerifiedEmpty, st.Settlement)
	unsettled := st
	unsettled.Revision = c8EditMarker(t, s, sourceA.Ref(), func(m *sourceDeletionMarker) any { m.Settlement = "Unknown"; return m })
	require.ErrorContains(t, d.CompleteSourceCleanup(t.Context(), unsettled), "not settled")
	st.Revision = c8EditMarker(t, s, sourceA.Ref(), func(m *sourceDeletionMarker) any { m.Settlement = SourceInventoryVerifiedEmpty; return m })
	require.NoError(t, d.CompleteSourceCleanup(t.Context(), st))
	st = c8Step(t, d)
	require.NoError(t, d.ReleaseSourceFinalizer(t.Context(), st))
	require.Empty(t, activeRecords(t, s))
}

// A failed, ambiguous or unavailable delete, or one of an output outside the
// frozen set, is never a receipt, before or after a restart.
func TestC8SourceDeletionFailedDeleteDoesNotProveCleanup(t *testing.T) {
	boom := errors.New("ucp unavailable")
	for name, tc := range map[string]struct {
		exec  c8Executor
		forge bool
	}{
		"failed":                    {exec: c8Executor{outcome: errors.New("delete failed")}},
		"ambiguous":                 {exec: c8Executor{outcome: &database.ErrConcurrency{}}},
		"executor error":            {exec: c8Executor{err: boom}},
		"output outside frozen set": {forge: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, d, _ := c8Deletions(t)
			c8Owned(t, s, sourceApproval(sourceA))
			st := c8Cleanup(t, d, sourceA.Ref())
			exec := tc.exec
			exec.t, exec.store = t, s
			d.outputs = &exec
			output := st.Outputs[0]
			if tc.forge {
				output.Evidence.RecordID = "other"
			}
			err := d.DeleteSourceOutput(t.Context(), st, output, false)
			require.Error(t, err)
			if exec.err != nil {
				require.ErrorIs(t, err, exec.err)
			}
			if tc.forge {
				require.Zero(t, exec.calls, "an output outside the frozen set is never deleted")
			}
			require.NotNil(t, entryOf(t, s, ownedResource), "the output is still owned")

			st = c8Step(t, d)
			d.outputs = nil
			require.Error(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false))
			st = c8Step(t, d)
			require.Empty(t, st.Completed, "a failed or ambiguous delete is never a receipt")
			require.Error(t, d.CompleteSourceCleanup(t.Context(), st))
			require.Equal(t, SourceDeletionCleanup, c8Step(t, d).Phase)
		})
	}
}

// c8DirectDelete deletes resourceID under a direct record with no source, as
// a user's own `rad resource delete --force` does. prepared reports whether
// to stop after PrepareDelete, leaving the delete in progress.
func c8DirectDelete(t *testing.T, s *Store, resourceID string, prepared bool) {
	t.Helper()
	a := approval()
	a.Actions, a.Targets = []string{ownedDelete}, []string{resourceID}
	a.Bounds = []model.ActionTarget{{Action: ownedDelete, Target: resourceID}}
	a.Routes = a.Bounds
	r, etag, err := s.CreateRecord(t.Context(), a, time.Time{})
	require.NoError(t, err)
	d := claimOn(t, s, r, etag, ownedDelete, resourceID)
	token, err := s.PrepareDelete(t.Context(), d.envelope, worker, d.attempt, resourceID)
	require.NoError(t, err)
	if !prepared {
		require.NoError(t, s.FinishDelete(t.Context(), d.envelope, worker, d.attempt, resourceID, token, nil))
	}
}

// An output the user deleted directly, outside the source's cleanup, is no
// longer the source's to delete: cleanup records it as done without issuing
// another delete, and the finalizer is released. A direct delete still in
// progress keeps cleanup pending.
func TestC8SourceDeletionAcceptsOutputDeletedOutsideSource(t *testing.T) {
	s, d, _ := c8Deletions(t)
	c8Owned(t, s, sourceApproval(sourceA))
	st := c8Cleanup(t, d, sourceA.Ref())
	exec := &c8Executor{t: t, store: s, err: deny(v1.CodeGrantScopeExceeded, http.MethodDelete, ownedResource, errors.New("no inventory"))}
	d.outputs = exec

	c8DirectDelete(t, s, ownedResource, true)
	requirePending(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false))
	require.Zero(t, exec.calls, "a delete in progress is never raced")

	s2, d2, _ := c8Deletions(t)
	c8Owned(t, s2, sourceApproval(sourceA))
	st = c8Cleanup(t, d2, sourceA.Ref())
	exec = &c8Executor{t: t, store: s2, err: exec.err}
	d2.outputs = exec
	c8DirectDelete(t, s2, ownedResource, false)
	require.Nil(t, entryOf(t, s2, ownedResource))

	require.NoError(t, d2.DeleteSourceOutput(t.Context(), st, st.Outputs[0], true), "even recovery-only accepts a vanished output")
	require.Zero(t, exec.calls, "no delete is issued for an output that is gone")
	st = c8Step(t, d2)
	require.Equal(t, []string{st.Outputs[0].ID}, st.Completed)
	require.NoError(t, d2.CompleteSourceCleanup(t.Context(), st))
	st = c8Step(t, d2)
	require.Equal(t, SourceDeletionFinalizerReady, st.Phase)
	require.NoError(t, d2.ReleaseSourceFinalizer(t.Context(), st))
}

// A create still pending in the inventory is ambiguous: the resource may
// exist, so it never freezes the inventory, even after its revoked holder's
// lease has expired. A revoked holder without one blocks only until its lease
// and reclaim margin pass.
func TestC8SourceDeletionWaitsForRevokedWork(t *testing.T) {
	for name, prepared := range map[string]bool{"revoked lease": false, "pending create": true} {
		t.Run(name, func(t *testing.T) {
			s, d, now := c8Deletions(t)
			w := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
			if prepared {
				w.prepare(t, s, ownedResource)
			}
			st := c8Step(t, d)
			require.Equal(t, []string{w.record.ID}, activeRecords(t, s))
			require.NoError(t, d.RevokeSourceWork(t.Context(), st))
			op := c8Operation(t, s, w.envelope)
			require.Equal(t, model.OperationCancelled, op.Status)
			reclaim := op.Lease.ExpiresAt.Add(LeaseReclaimMargin)
			*now = reclaim.Add(-time.Nanosecond)
			requirePending(t, d.AdvanceSourceCleanup(t.Context(), st))
			*now = reclaim.Add(time.Hour)
			if !prepared {
				*now = reclaim
				require.NoError(t, d.AdvanceSourceCleanup(t.Context(), st))
				return
			}
			requirePending(t, d.AdvanceSourceCleanup(t.Context(), st))
			require.Equal(t, SourceDeletionRevoking, c8Step(t, d).Phase, "pending creates never freeze")
		})
	}
}

func TestC8SourceDeletionSealedRetryKeepsFreshDeleteOnlyRecords(t *testing.T) {
	s, d, _ := c8Deletions(t)
	c8Owned(t, s, sourceApproval(sourceA))
	// A descendant source owned by A has its own delete-only cleanup.
	child := sourceC
	child.Owners = append(child.Owners, sourceA.Source)
	st := c8Step(t, d)
	require.NoError(t, d.RevokeSourceWork(t.Context(), st))
	fresh, _, err := c8Fenced(s, d).CreateSourceRecord(t.Context(), deleteOnlyApproval(child), 0, time.Time{}, admitAll)
	require.NoError(t, err, "an owner's deletion does not fence a descendant's cleanup")

	// Retrying the sealed revocation never revokes fresh delete-only records.
	require.NoError(t, d.RevokeSourceWork(t.Context(), st))
	require.Equal(t, []string{fresh.ID}, activeRecords(t, s))

	// New ordinary descendant work is fenced by the owner's marker.
	a := sourceApproval(child)
	_, _, err = c8Fenced(s, d).CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), time.Time{}, admitAll)
	require.ErrorIs(t, err, ErrSourceDeleting)

	require.NoError(t, d.AdvanceSourceCleanup(t.Context(), st))
	st = c8Step(t, d)
	self, _, err := c8Fenced(s, d).CreateSourceRecord(t.Context(), deleteOnlyApproval(sourceA), 0, time.Time{}, admitAll)
	require.NoError(t, err)
	require.ErrorIs(t, d.RevokeSourceWork(t.Context(), st), &database.ErrConcurrency{},
		"revocation is only valid in the Revoking phase")
	require.ElementsMatch(t, []string{fresh.ID, self.ID}, activeRecords(t, s))
}

func TestC8SourceDeletionFenceBindsExactIncarnation(t *testing.T) {
	s, d, _ := c8Deletions(t)
	c8Step(t, d)
	recreated := withSource(sourceA, sourceA.Source.Name, "12121212-1212-4121-8121-121212121212")
	movedNamespace := sourceA
	movedNamespace.Namespace.UID = "34343434-3434-4343-8343-343434343434"
	for name, p := range map[string]model.Provenance{"recreated source": recreated, "recreated namespace": movedNamespace} {
		a := sourceApproval(p)
		_, _, err := c8Fenced(s, d).CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), time.Time{}, admitAll)
		require.NoError(t, err, name)
	}
	require.Empty(t, c8Load(t, d, recreated.Ref()).Phase, "a recreated source has no deletion checkpoint")
}

// A stale, foreign or malformed checkpoint changes nothing: a marker that
// cannot be trusted fails closed, closes creation and is never overwritten.
func TestC8SourceDeletionStaleAndForeignState(t *testing.T) {
	marker := func(edit func(*sourceDeletionMarker)) func(*sourceDeletionMarker) any {
		return func(m *sourceDeletionMarker) any { edit(m); return m }
	}
	for name, tc := range map[string]struct {
		state   func(*SourceDeletionState)
		marker  func(*sourceDeletionMarker) any
		noETag  bool
		want    error
		pending bool
	}{
		"stale revision": {state: func(st *SourceDeletionState) { st.Revision = "stale" }, want: &database.ErrConcurrency{}},
		"foreign source": {state: func(st *SourceDeletionState) { st.Source = sourceB.Ref() }, pending: true},
		"invalid source": {state: func(st *SourceDeletionState) { st.Source = model.SourceRef{} }},
		"undecodable":    {marker: func(*sourceDeletionMarker) any { return "marker" }},
		"no ETag":        {noETag: true, want: &database.ErrInvalid{}},
		"another key":    {marker: marker(func(m *sourceDeletionMarker) { m.ID = "other" }), want: &database.ErrInvalid{}},
		"unknown phase":  {marker: marker(func(m *sourceDeletionMarker) { m.Phase = "Paused" }), want: &database.ErrInvalid{}},
		"another source": {marker: marker(func(m *sourceDeletionMarker) { m.Source.Source.Name = "other" }), want: &database.ErrInvalid{}},
		"unsealed":       {marker: marker(func(m *sourceDeletionMarker) { m.Sealed = false }), pending: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, d, _, db := c8FaultFixture(t, c8FaultDB{})
			c8Owned(t, s, sourceApproval(sourceA))
			st := c8Step(t, d)
			if tc.marker != nil {
				st.Revision = c8EditMarker(t, s, sourceA.Ref(), tc.marker)
			}
			if tc.state != nil {
				tc.state(&st)
			}
			db.noETag = tc.noETag
			err := d.RevokeSourceWork(t.Context(), st)
			switch {
			case tc.want != nil:
				require.ErrorIs(t, err, tc.want)
			case tc.pending:
				requirePending(t, err)
			default:
				require.Error(t, err)
			}
			require.NotEmpty(t, activeRecords(t, s), "rejected states revoke nothing")
			require.Error(t, d.CheckSourceCreation(t.Context(), sourceApproval(sourceA)), "creation stays closed")
		})
	}

	s, d, _ := c8Deletions(t)
	_, err := d.BeginSourceDeletion(t.Context(), refProvenance(model.SourceRef{}))
	require.Error(t, err)
	require.NoError(t, d.CheckSourceCreation(t.Context(), model.Approval{}), "an unbound record names no source")
	_, _, err = c8Fenced(s, d).CreateSourceRecord(t.Context(), sourceApproval(sourceA), 0, time.Time{}, nil)
	require.ErrorIs(t, err, &database.ErrInvalid{}, "B still requires an admission check")
}

// c8EditMarker replaces ref's stored marker with edit's result and returns
// its new ETag.
func c8EditMarker(t *testing.T, s *Store, ref model.SourceRef, edit func(*sourceDeletionMarker) any) string {
	t.Helper()
	key := sourceDeletionKey(sourceDeletionID(ref.ClusterID, ref.Namespace, ref.Source.UID))
	obj, err := s.db.Get(t.Context(), key)
	require.NoError(t, err)
	var m sourceDeletionMarker
	require.NoError(t, obj.As(&m))
	require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: edit(&m)}))
	obj, err = s.db.Get(t.Context(), key)
	require.NoError(t, err)
	return obj.ETag
}

func TestC8SourceDeletionSealKeepsDescendantDeleteOnlyRecords(t *testing.T) {
	s, d, _ := c8Deletions(t)
	child := sourceC
	child.Owners = append(child.Owners, sourceA.Source)
	cleanup, _, err := s.CreateSourceRecord(t.Context(), deleteOnlyApproval(child), 0, time.Time{}, admitAll)
	require.NoError(t, err)
	work := sourceApproval(child)
	descendant, _, err := s.CreateSourceRecord(t.Context(), work, policyGeneration(t, s, work), time.Time{}, admitAll)
	require.NoError(t, err)

	st := c8Step(t, d)
	require.NoError(t, d.RevokeSourceWork(t.Context(), st))
	active := activeRecords(t, s)
	require.Contains(t, active, cleanup.ID, "a descendant's existing cleanup is never sealed into the owner's revocation")
	require.NotContains(t, active, descendant.ID, "the owner's revocation still ends ordinary descendant work")
}

func TestC8SourceDeletionReceiptRequiresPostFreezeDelete(t *testing.T) {
	s, d, now := c8Deletions(t)
	out := c8Owned(t, s, sourceApproval(sourceA))
	// A delete of the same output under A's own delete-only record finished
	// before the inventory was frozen.
	exec := &c8Executor{t: t, store: s}
	require.NoError(t, exec.StartOutputDelete(t.Context(), sourceA.Ref(), *out))
	require.Nil(t, entryOf(t, s, ownedResource))

	*now = now.Add(time.Minute)
	frozen := *now
	m := &sourceDeletionMarker{Source: sourceA.Ref(), Phase: SourceDeletionCleanup, Outputs: []model.OwnedOutput{*out}, FrozenAt: &frozen}
	// The output has left the inventory, so its receipt records only that;
	// the pre-freeze delete is never bound as the receipt's operation.
	unowned := &sourceDeletionReceipt{OutputID: out.ID}
	receipt, open, err := d.receipt(t.Context(), m, *out)
	require.NoError(t, err)
	require.Equal(t, unowned, receipt, "a delete that finished before the freeze never proves the frozen incarnation's cleanup")
	require.False(t, open)

	dropStored(t, s, model.RecordType)
	receipt, open, err = d.receipt(t.Context(), m, *out)
	require.NoError(t, err)
	require.Equal(t, unowned, receipt, "a delete whose record retention removed proves nothing")
	require.False(t, open)
}

// Work stored without the fence, as by a UCP that predates it, is revoked
// with the sealed set and holds cleanup until it has ended and owns nothing.
func TestC8SourceDeletionUnfencedWork(t *testing.T) {
	s, d, _ := c8Deletions(t)
	st := c8Step(t, d)
	r := createSource(t, s, sourceApproval(sourceA))
	require.NoError(t, d.RevokeSourceWork(t.Context(), st))
	require.Empty(t, activeRecords(t, s), "the unsealed record is revoked too")
	require.NoError(t, d.AdvanceSourceCleanup(t.Context(), st))
	st = c8Step(t, d)
	require.Empty(t, st.Outputs)

	c8Owned(t, s, sourceApproval(sourceA))
	requirePending(t, d.CompleteSourceCleanup(t.Context(), st))
	require.NotContains(t, activeRecords(t, s), r.ID)
	c8EndAll(t, s)
	err := d.CompleteSourceCleanup(t.Context(), st)
	requirePending(t, err)
	require.ErrorContains(t, err, "the source still owns outputs")
}

// B persists a finished delete on the operation before it drops the inventory
// entry. A crash between the two writes leaves the frozen owner held, which is
// never a receipt: the output may still exist.
func TestC8SourceDeletionHeldOutputIsNotAReceipt(t *testing.T) {
	s, d, now := c8Deletions(t)
	c8Owned(t, s, sourceApproval(sourceA))
	st := c8Cleanup(t, d, sourceA.Ref())
	*now = now.Add(time.Minute)

	r, etag, err := c8Fenced(s, d).CreateSourceRecord(t.Context(), deleteOnlyApproval(sourceA), 0, time.Time{}, admitAll)
	require.NoError(t, err)
	w := claimOn(t, s, r, etag, ownedDelete, ownedResource)
	_, err = s.PrepareDelete(t.Context(), w.envelope, worker, w.attempt, ownedResource)
	require.NoError(t, err)
	entry, _, err := s.readEntry(t.Context(), ownedResource)
	require.NoError(t, err)
	require.NoError(t, s.recordFinishedDelete(t.Context(), *entry.PendingDelete, w.attempt))
	require.NotNil(t, entryOf(t, s, ownedResource))

	requirePending(t, d.DeleteSourceOutput(t.Context(), st, st.Outputs[0], false))
	st = c8Step(t, d)
	require.Empty(t, st.Completed)
	requirePending(t, d.CompleteSourceCleanup(t.Context(), st))
}

// A reader ref whose namespace UID differs from issued provenance for the same
// source UID must not seal an empty set or settle while that work exists.
func TestC8DeletionStoreRejectsOtherNamespaceIncarnation(t *testing.T) {
	for _, owner := range []bool{false, true} {
		t.Run(map[bool]string{false: "source", true: "owner"}[owner], func(t *testing.T) {
			s, d, _ := c8Deletions(t)
			ref := sourceA.Ref()
			ref.Namespace.UID = "77777777-7777-4777-8777-777777777777"
			p := sourceA
			if owner {
				p = withSource(sourceA, "child", "99999999-9999-4999-8999-999999999999")
				p.Owners = []model.ObjectKey{sourceA.Source}
			}
			createSource(t, s, sourceApproval(p))

			_, err := d.BeginSourceDeletion(t.Context(), refProvenance(ref))
			require.ErrorIs(t, err, &database.ErrInvalid{})
			require.Equal(t, SourceDeletionRevoking, c8Load(t, d, ref).Phase)

			// Work issued under the other incarnation after sealing blocks settlement.
			s2, d2, _ := c8Deletions(t)
			st, err := d2.BeginSourceDeletion(t.Context(), refProvenance(ref))
			require.NoError(t, err)
			require.NoError(t, d2.RevokeSourceWork(t.Context(), st))
			createSource(t, s2, sourceApproval(p))
			require.ErrorIs(t, d2.AdvanceSourceCleanup(t.Context(), st), &database.ErrInvalid{})
		})
	}
}

// B records no source on an inventory holder, so a pending entry whose record
// retention removed cannot be attributed. It stays unresolved for every
// source rather than proving absence, whether retention ran before or after
// deletion began.
func TestC8SourceDeletionMissingHolderRecord(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unrelated", true: "sealed"}[sealed], func(t *testing.T) {
			s, d, now := c8Deletions(t)
			w := claimUnbound(t, s, ownedResource)
			if sealed {
				w = claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
			}
			w.prepare(t, s, ownedResource)
			st := c8Step(t, d)
			require.NoError(t, d.RevokeSourceWork(t.Context(), st))
			dropStored(t, s, model.OperationType, model.RecordType)
			*now = now.Add(DefaultLeaseDuration + LeaseReclaimMargin)
			requirePending(t, d.AdvanceSourceCleanup(t.Context(), st))
		})
	}

	// A create saved its resource and crashed before confirming ownership;
	// canonical retention then removed its record before deletion began.
	t.Run("retention before the marker", func(t *testing.T) {
		s, d, now := c8Deletions(t)
		w := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		require.NoError(t, saveResource(s, ownedResource))
		*now = now.Add(30 * 24 * time.Hour)
		require.NoError(t, s.Cleanup(t.Context()))
		require.Empty(t, storedObjects(t, s, model.RecordType), "retention removed the holder record")
		require.NotNil(t, entryOf(t, s, ownedResource).Pending)

		requirePending(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
		st := c8Step(t, d)
		require.NoError(t, d.RevokeSourceWork(t.Context(), st))
		requirePending(t, d.AdvanceSourceCleanup(t.Context(), st))
		require.Equal(t, SourceDeletionRevoking, c8Load(t, d, sourceA.Ref()).Phase, "never reaches VerifiedEmpty")
	})

	// An unrecorded delete replaces a pending create and its holder, so the
	// entry names no holder that could be attributed.
	t.Run("unrecorded delete over a pending create", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		w := claimUnbound(t, s, ownedResource)
		w.prepare(t, s, ownedResource)
		_, err := s.PrepareUnrecordedDelete(t.Context(), ownedResource)
		require.NoError(t, err)
		requirePending(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
	})
}

// B's record-end cascade skips a legacy operation without an origin, which B
// can neither claim nor cancel; it must not wedge settlement.
func TestC8SourceDeletionSettlesLegacyOperation(t *testing.T) {
	s, d, _ := c8Deletions(t)
	env := c8OperationOfRecord(t, s, false, true)
	baseFormatOperation(t, s, env.OperationID)
	c8Cleanup(t, d, sourceA.Ref())
}

// An open operation settles only once its record has ended and no holder can
// still act on it.
func TestC8SourceDeletionSettlesOpenOperation(t *testing.T) {
	for name, tc := range map[string]struct{ claim, end bool }{
		"queued": {false, true}, "running": {true, true}, "effective record": {true, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, d, now := c8Deletions(t)
			env := c8OperationOfRecord(t, s, tc.claim, tc.end)
			settle := func() error { return d.settleOperation(t.Context(), env.RecordID, env.OperationID) }
			if tc.claim {
				reclaim := c8Operation(t, s, env).Lease.ExpiresAt.Add(LeaseReclaimMargin)
				*now = reclaim.Add(-time.Nanosecond)
				requirePending(t, settle())
				require.Equal(t, model.OperationRunning, c8Operation(t, s, env).Status, "a holder that may be live keeps its operation")
				*now = reclaim.Add(time.Hour)
			}
			if !tc.end {
				requirePending(t, settle())
				require.Equal(t, model.OperationRunning, c8Operation(t, s, env).Status, "an effective record keeps its operation")
				return
			}
			require.NoError(t, settle())
			require.Equal(t, model.OperationCancelled, c8Operation(t, s, env).Status)
			require.NoError(t, settle(), "settling is idempotent")
		})
	}

	// B's record-end cascade can cancel a running operation between settled's
	// scan and this read; its retained lease is still honored.
	t.Run("cancelled after the scan", func(t *testing.T) {
		s, d, now := c8Deletions(t)
		env := c8OperationOfRecord(t, s, true, true)
		read, err := s.GetOperation(t.Context(), env.RecordID, env.OperationID)
		require.NoError(t, err)
		read.Operation.Status = model.OperationCancelled
		_, err = s.saveOperation(t.Context(), read)
		require.NoError(t, err)
		reclaim := read.Operation.Lease.ExpiresAt.Add(LeaseReclaimMargin)
		*now = reclaim.Add(-time.Nanosecond)
		requirePending(t, d.settleOperation(t.Context(), env.RecordID, env.OperationID))
		*now = reclaim
		require.NoError(t, d.settleOperation(t.Context(), env.RecordID, env.OperationID))
	})

	t.Run("running without a lease", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		env := c8OperationOfRecord(t, s, true, true)
		for _, obj := range storedObjects(t, s, model.OperationType) {
			var op model.StoredOperation
			require.NoError(t, obj.As(&op))
			op.Lease = nil
			require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: obj.ID}, Data: &op}))
		}
		require.ErrorIs(t, d.settleOperation(t.Context(), env.RecordID, env.OperationID), &database.ErrInvalid{})
	})
}

// c8OperationOfRecord creates an operation of a record bound to sourceA,
// optionally claims it, then optionally ends only the record, as if its
// cascade failed.
func c8OperationOfRecord(t *testing.T, s *Store, claim, end bool) model.Envelope {
	t.Helper()
	a := sourceApproval(sourceA)
	a.Actions, a.Targets = []string{ownedWrite}, []string{ownedResource}
	a.Bounds = []model.ActionTarget{{Action: ownedWrite, Target: ownedResource}}
	a.Routes = a.Bounds
	r, etag, err := s.CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), time.Time{}, admitAll)
	require.NoError(t, err)
	var env model.Envelope
	if claim {
		env = claimOn(t, s, r, etag, ownedWrite, ownedResource).envelope
	} else {
		binding, err := model.BindInput(ownedResource, ownedWrite, worker, writeInput(ownedResource))
		require.NoError(t, err)
		op, _, err := s.CreateOperation(t.Context(), r.ID, etag, binding)
		require.NoError(t, err)
		env = op.Envelope()
	}
	if end {
		_, etag, err = s.GetRecord(t.Context(), r.ID)
		require.NoError(t, err)
		_, err = s.endActive(t.Context(), r.ID, etag, model.RecordRevoked)
		require.NoError(t, err)
	}
	return env
}

// c8EndAll revokes every active record, as if its cascade failed.
func c8EndAll(t *testing.T, s *Store) {
	t.Helper()
	for _, id := range activeRecords(t, s) {
		_, etag, err := s.GetRecord(t.Context(), id)
		require.NoError(t, err)
		_, err = s.endActive(t.Context(), id, etag, model.RecordRevoked)
		require.NoError(t, err)
	}
}

func c8Operation(t *testing.T, s *Store, env model.Envelope) *model.Operation {
	t.Helper()
	read, err := s.GetOperation(t.Context(), env.RecordID, env.OperationID)
	require.NoError(t, err)
	return read.Operation
}

// An orphaned tracker's finalizer is released only when UCP's own state for
// its vanished source is settled. The check writes no marker and revokes
// nothing, since the reference may come from an editable owner reference.
func TestC8ConfirmVanishedSource(t *testing.T) {
	t.Run("nothing recorded", func(t *testing.T) {
		_, d, _ := c8Deletions(t)
		require.NoError(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
		require.Empty(t, c8Load(t, d, sourceA.Ref()).Phase, "confirmation never creates a marker")
	})

	t.Run("active record is neither settled nor revoked", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		r := createSource(t, s, sourceApproval(sourceA))
		requirePending(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
		require.Equal(t, []string{r.ID}, activeRecords(t, s))
		require.Empty(t, c8Load(t, d, sourceA.Ref()).Phase, "confirmation never creates a marker")
	})

	t.Run("recorded output of an ended record", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		c8Owned(t, s, sourceApproval(sourceA))
		c8EndAll(t, s)
		requirePending(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
		require.NotNil(t, entryOf(t, s, ownedResource))
	})

	t.Run("pending create of an ended record", func(t *testing.T) {
		s, d, now := c8Deletions(t)
		w := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		c8EndAll(t, s)
		*now = now.Add(DefaultLeaseDuration + LeaseReclaimMargin + time.Hour)
		requirePending(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
	})

	t.Run("legacy operation of an ended record settles", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		env := c8OperationOfRecord(t, s, false, true)
		baseFormatOperation(t, s, env.OperationID)
		require.NoError(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
	})

	t.Run("pending delete of a recorded output", func(t *testing.T) {
		s, d, _ := c8Deletions(t)
		out := c8Owned(t, s, sourceApproval(sourceA))
		c8EndAll(t, s)
		r, etag, err := c8Fenced(s, d).CreateSourceRecord(t.Context(), deleteOnlyApproval(sourceA), 0, time.Time{}, admitAll)
		require.NoError(t, err)
		w := claimOn(t, s, r, etag, ownedDelete, out.ResourceID)
		_, err = s.PrepareDelete(t.Context(), w.envelope, worker, w.attempt, out.ResourceID)
		require.NoError(t, err)
		requirePending(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
		require.NoError(t, d.ConfirmVanishedSource(t.Context(), sourceB.Ref()), "another source's pending delete is not this source's work")
	})

	t.Run("malformed stored state fails closed", func(t *testing.T) {
		for name, tc := range map[string]struct {
			kind string
			edit func(*database.Object) any
		}{
			"record":            {model.RecordType, c8Undecodable},
			"operation":         {model.OperationType, c8Undecodable},
			"inventory":         {model.InventoryType, c8Undecodable},
			"invalid entry":     {model.InventoryType, c8EditEntry(func(e *model.InventoryEntry) { e.ID = "other" })},
			"rebound owner UID": {model.InventoryType, c8EditEntry(func(e *model.InventoryEntry) { e.Owned.Origin.Source.Name = "other" })},
		} {
			t.Run(name, func(t *testing.T) {
				s, d, _ := c8Deletions(t)
				c8Owned(t, s, sourceApproval(sourceA))
				c8EndAll(t, s)
				for _, obj := range storedObjects(t, s, tc.kind) {
					require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: obj.ID}, Data: tc.edit(&obj)}))
				}
				err := d.ConfirmVanishedSource(t.Context(), sourceA.Ref())
				require.Error(t, err)
				require.NotErrorIs(t, err, errSourceDeletionPending)
			})
		}
	})

	t.Run("deletion in progress", func(t *testing.T) {
		_, d, _ := c8Deletions(t)
		st := c8Step(t, d)
		requirePending(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
		require.NoError(t, d.RevokeSourceWork(t.Context(), st))
		require.NoError(t, d.AdvanceSourceCleanup(t.Context(), st))
		requirePending(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
		require.NoError(t, d.CompleteSourceCleanup(t.Context(), c8Step(t, d)))
		require.NoError(t, d.ConfirmVanishedSource(t.Context(), sourceA.Ref()))
	})
}

func c8Undecodable(*database.Object) any { return "malformed" }

func c8EditEntry(edit func(*model.InventoryEntry)) func(*database.Object) any {
	return func(obj *database.Object) any {
		var e model.InventoryEntry
		if obj.As(&e) == nil {
			edit(&e)
		}
		return &e
	}
}

// The deletion fence runs before C6's group ensure in admission, so a
// deleting source cannot create its mapped resource group.
func TestC8FenceBlocksGroupEnsure(t *testing.T) {
	g := newGroupAuthority(t, authorityScope)
	deletions := NewControllerSourceDeletions(g.f.store)
	g.a.authority.options.Store = c8Fenced(g.f.store, deletions)
	g.a.deletions = deletions
	_, err := deletions.BeginSourceDeletion(t.Context(), sourceProvenance())
	require.NoError(t, err)

	record, err := g.issue(deploymentRequest(t.Context(), deploymentTarget, string(g.body)))
	require.Nil(t, record)
	requireAuthorityCode(t, err, v1.CodeSourceDeleting)
	require.Empty(t, g.groups.scopes, "a fenced source never ensures its group")
	_, err = g.f.store.db.Get(t.Context(), authorityScope)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

// c8FaultDB fails database calls numbered from..to, counting from one. With
// saves set it counts and fails only saves.
type c8FaultDB struct {
	database.Client
	from, to, calls int
	saves, noETag   bool
	err             error
}

func (d *c8FaultDB) fault(save bool) error {
	if d.saves && !save {
		return nil
	}
	if d.calls++; d.calls >= d.from && d.calls <= d.to {
		return d.err
	}
	return nil
}

func (d *c8FaultDB) Get(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
	if err := d.fault(false); err != nil {
		return nil, err
	}
	obj, err := d.Client.Get(ctx, id, opts...)
	if obj != nil && d.noETag {
		obj.ETag = ""
	}
	return obj, err
}

func (d *c8FaultDB) Query(ctx context.Context, q database.Query, opts ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	if err := d.fault(false); err != nil {
		return nil, err
	}
	return d.Client.Query(ctx, q, opts...)
}

func (d *c8FaultDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if err := d.fault(true); err != nil {
		return err
	}
	return d.Client.Save(ctx, obj, opts...)
}

func (d *c8FaultDB) Delete(ctx context.Context, id string, opts ...database.DeleteOptions) error {
	if err := d.fault(false); err != nil {
		return err
	}
	return d.Client.Delete(ctx, id, opts...)
}

// c8Drive runs ref's deletion from its durable checkpoint to a released
// finalizer, restarting from the stored marker after every step.
func c8Drive(ctx context.Context, d *ControllerSourceDeletions, ref model.SourceRef, now *time.Time) error {
	for range 8 {
		st, err := d.BeginSourceDeletion(ctx, refProvenance(ref))
		if err != nil {
			return err
		}
		switch st.Phase {
		case SourceDeletionRevoking:
			if err = d.RevokeSourceWork(ctx, st); err == nil {
				err = d.AdvanceSourceCleanup(ctx, st)
			}
		case SourceDeletionCleanup:
			*now = now.Add(time.Minute)
			remaining, _ := sourceDeletionRemaining(st)
			if len(remaining) > 0 {
				err = d.DeleteSourceOutput(ctx, st, remaining[0], false)
			} else {
				err = d.CompleteSourceCleanup(ctx, st)
			}
		default:
			if err = d.ReleaseSourceFinalizer(ctx, st); err == nil {
				return d.ConfirmVanishedSource(ctx, ref)
			}
		}
		if err != nil && !errors.Is(err, errSourceDeletionPending) {
			return err
		}
	}
	return errors.New("source deletion did not finish")
}

// c8FaultFixture is c8Deletions over a c8FaultDB that fails nothing yet.
func c8FaultFixture(t *testing.T, fault c8FaultDB) (*Store, *ControllerSourceDeletions, *time.Time, *c8FaultDB) {
	t.Helper()
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	db := &fault
	db.Client, db.from, db.to = inmemory.NewClient(), 0, -1
	_, err := model.ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	s := NewStore(db, func() time.Time { return now })
	return s, NewControllerSourceDeletions(s), &now, db
}

// fail fails only the k-th following call; zero fails none.
func (d *c8FaultDB) fail(k int) {
	d.calls, d.from, d.to = 0, k, k
}

// Every store failure during deletion or marker collection surfaces as an
// error and never releases the finalizer or removes the marker early; a
// restarted pass then finishes from the stored state. A save conflict is
// retried or surfaces, and never skips a step.
func TestC8SourceDeletionRecoversFromAnyStoreFault(t *testing.T) {
	tmpl := templateSource("web", sourceUID)
	scenarios := map[string]func(*testing.T, *Store, *ControllerSourceDeletions, *time.Time) (run func() error, check func()){
		"deletion": func(t *testing.T, s *Store, d *ControllerSourceDeletions, now *time.Time) (func() error, func()) {
			c8Owned(t, s, sourceApproval(sourceA))
			c8OperationOfRecord(t, s, false, true)
			d.outputs = &c8Executor{t: t, store: NewStore(s.db.(*c8FaultDB).Client, s.now)}
			return func() error { return c8Drive(t.Context(), d, sourceA.Ref(), now) },
				func() { require.Equal(t, SourceDeletionFinalizerReady, c8Load(t, d, sourceA.Ref()).Phase) }
		},
		"vanished source": func(t *testing.T, s *Store, d *ControllerSourceDeletions, now *time.Time) (func() error, func()) {
			env := c8OperationOfRecord(t, s, true, true)
			*now = now.Add(DefaultLeaseDuration + LeaseReclaimMargin)
			return func() error { return d.ConfirmVanishedSource(t.Context(), sourceA.Ref()) },
				func() { require.Equal(t, model.OperationCancelled, c8Operation(t, s, env).Status) }
		},
		// Unrelated stored state is scanned but never holds the marker.
		"collection": func(t *testing.T, s *Store, d *ControllerSourceDeletions, _ *time.Time) (func() error, func()) {
			c8Owned(t, s, sourceApproval(sourceB))
			c8Release(t, d, tmpl)
			return func() error {
					removed, err := d.CollectSourceDeletionMarkers(t.Context(), goneReader(tmpl), 10)
					if err != nil {
						require.Zero(t, removed, "a failed pass removes nothing")
					}
					return err
				},
				func() { require.False(t, hasMarker(t, d, tmpl)) }
		},
	}
	for name, fault := range map[string]c8FaultDB{
		"unavailable": {err: errUnavailable},
		"conflict":    {err: &database.ErrConcurrency{}, saves: true},
	} {
		for scenario, setup := range scenarios {
			t.Run(name+"/"+scenario, func(t *testing.T) {
				for k := 1; ; k++ {
					s, d, now, db := c8FaultFixture(t, fault)
					run, check := setup(t, s, d, now)
					db.fail(k)
					err := run()
					done := db.calls < k
					db.fail(0)
					if !done && !db.saves {
						require.Error(t, err, "fault %d", k)
					}
					require.NoError(t, run(), "fault %d", k)
					check()
					if done {
						return
					}
				}
			})
		}
	}

	t.Run("persistent conflicts are bounded", func(t *testing.T) {
		s, d, _, db := c8FaultFixture(t, c8FaultDB{saves: true, err: &database.ErrConcurrency{}})
		env := c8OperationOfRecord(t, s, false, true)
		db.from, db.to = 1, math.MaxInt
		_, err := d.BeginSourceDeletion(t.Context(), sourceA)
		require.ErrorIs(t, err, &database.ErrConcurrency{})
		require.ErrorContains(t, err, "begin source deletion")
		requirePending(t, d.settleOperation(t.Context(), env.RecordID, env.OperationID))
	})

	// A nested record's ancestor check reads its parent.
	t.Run("settling an effective record's operation", func(t *testing.T) {
		for k := 1; ; k++ {
			s, d, _, db := c8FaultFixture(t, c8FaultDB{err: errUnavailable})
			env := queueOn(t, s, createChain(t, s).child.ID)
			db.fail(k)
			err := d.settleOperation(t.Context(), env.RecordID, env.OperationID)
			if db.calls < k {
				requirePending(t, err)
				return
			}
			require.ErrorIs(t, err, errUnavailable, "fault %d", k)
		}
	})
}

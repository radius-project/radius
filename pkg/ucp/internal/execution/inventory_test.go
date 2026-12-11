// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

// sourceWrite is a claimed write operation under a source-bound record.
type sourceWrite struct {
	record        *model.Record
	envelope      model.Envelope
	attempt       model.Attempt
	preparationID string
}

func writeInput(resourceID string) model.Input {
	return model.Input{Method: http.MethodPut, Path: resourceID, APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{}}`)}
}

func writeWork(resourceID string) model.RoutedWork {
	return model.RoutedWork{ResourceID: resourceID, Action: ownedWrite, Input: writeInput(resourceID)}
}

// claimWrite creates a source-bound record from base approving action on
// resourceID, queues that write for worker and claims it.
func claimWrite(t *testing.T, s *Store, base model.Approval, action, resourceID string) sourceWrite {
	t.Helper()
	a := base
	a.Actions, a.Targets = []string{action}, []string{resourceID}
	a.Bounds = []model.ActionTarget{{Action: action, Target: resourceID}}
	a.Routes = a.Bounds
	r, etag, err := s.CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), time.Time{}, admitAll)
	require.NoError(t, err)
	return claimOn(t, s, r, etag, action, resourceID)
}

func claimOn(t *testing.T, s *Store, r *model.Record, etag, action, resourceID string) sourceWrite {
	t.Helper()
	input := writeInput(resourceID)
	binding, err := model.BindInput(resourceID, action, worker, input)
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, binding)
	require.NoError(t, err)
	c, err := s.ClaimOperation(t.Context(), op.Envelope(), worker,
		model.RoutedWork{ResourceID: resourceID, Action: action, Input: input}, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, c.Outcome)
	return sourceWrite{record: r, envelope: op.Envelope(), attempt: c.Attempt()}
}

// claimUnbound claims a write of resourceID under a plain record with no
// provenance, such as an ordinary deployment.
func claimUnbound(t *testing.T, s *Store, resourceID string) sourceWrite {
	t.Helper()
	a := approval()
	a.Actions, a.Targets = []string{ownedWrite}, []string{resourceID}
	a.Bounds = []model.ActionTarget{{Action: ownedWrite, Target: resourceID}}
	a.Routes = a.Bounds
	r, etag, err := s.CreateRecord(t.Context(), a, time.Time{})
	require.NoError(t, err)
	return claimOn(t, s, r, etag, ownedWrite, resourceID)
}

func (w *sourceWrite) prepare(t *testing.T, s *Store, resourceID string) {
	t.Helper()
	id, err := s.PrepareCreate(t.Context(), w.envelope, worker, w.attempt, resourceID)
	require.NoError(t, err)
	w.preparationID = id
}

func (w sourceWrite) confirm(s *Store, resourceID string) (*model.OwnedOutput, error) {
	return s.RecordOwnedOutput(context.Background(), w.envelope, worker, w.attempt, resourceID, w.preparationID, model.OutputScope{})
}

func (w sourceWrite) abort(s *Store, resourceID string, saveErr error) error {
	return s.AbortCreate(context.Background(), w.envelope, worker, w.attempt, resourceID, w.preparationID, saveErr)
}

// recordOutput inventories resourceID as created under base's source. It
// elides the create-only save between prepare and confirm.
func recordOutput(t *testing.T, s *Store, base model.Approval, resourceID string) *model.OwnedOutput {
	t.Helper()
	w := claimWrite(t, s, base, ownedWrite, resourceID)
	w.prepare(t, s, resourceID)
	out, err := w.confirm(s, resourceID)
	require.NoError(t, err)
	return out
}

// saveResource is D1's create-only save of the resource itself.
func saveResource(s *Store, resourceID string) error {
	return s.db.Save(context.Background(), &database.Object{Metadata: database.Metadata{ID: resourceID},
		Data: map[string]any{"properties": map[string]any{}}}, database.WithCreateOnly())
}

// entryOf returns resourceID's stored inventory entry, or nil.
func entryOf(t *testing.T, s *Store, resourceID string) *model.InventoryEntry {
	t.Helper()
	e, _, err := s.GetInventoryEntry(t.Context(), resourceID)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	}
	require.NoError(t, err)
	return e
}

// deletable reports whether p's delete-only record may delete ownedResource
// now, using the evaluator every holder check shares.
func deletable(t *testing.T, s *Store, p model.Provenance) bool {
	t.Helper()
	err := model.CheckWorkScope(t.Context(), s.InventoryReader, deleteOnlyApproval(p), ownedDelete, ownedResource)
	if errors.Is(err, model.ErrOutsideBounds) {
		return false
	}
	require.NoError(t, err)
	return true
}

var (
	sourceA = sourceProvenance()
	sourceB = withSource(sourceProvenance(), "api", "77777777-7777-4777-8777-777777777777")
	sourceC = withSource(sourceProvenance(), "worker", "99999999-9999-4999-8999-999999999999")
)

// ownedByA records ownedResource as created by source A, resource included.
func ownedByA(t *testing.T, s *Store) *model.OwnedOutput {
	t.Helper()
	w := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
	w.prepare(t, s, ownedResource)
	require.NoError(t, saveResource(s, ownedResource))
	out, err := w.confirm(s, ownedResource)
	require.NoError(t, err)
	require.True(t, deletable(t, s, sourceA))
	return out
}

func TestRecordOwnedOutput(t *testing.T) {
	s, now := fixture(t)
	p := sourceProvenance()
	w := claimWrite(t, s, sourceApproval(p), ownedWrite, ownedResource)
	w.prepare(t, s, ownedResource)
	pending := entryOf(t, s, ownedResource)
	require.Nil(t, pending.Owned)
	require.Equal(t, model.PendingCreate{ID: w.preparationID, InventoryHolder: model.InventoryHolder{
		RecordID: w.record.ID, OperationID: w.envelope.OperationID, AttemptID: w.attempt.ID,
		Generation: w.attempt.Generation, Component: worker}, PreparedAt: *now, FenceEpoch: 1}, *pending.Pending)
	require.NoError(t, saveResource(s, ownedResource))
	out, err := w.confirm(s, ownedResource)
	require.NoError(t, err)
	require.Equal(t, model.OwnedOutput{
		ID: model.OwnedOutputID(ownedResource), ResourceID: ownedResource, Origin: p.Ref(),
		Subject: "user", Application: "/app", Environment: "/env",
		Evidence: model.CreationEvidence{RecordID: w.record.ID, OperationID: w.envelope.OperationID,
			AttemptID: w.attempt.ID, Generation: w.attempt.Generation, Component: worker,
			PreparationID: w.preparationID, CreatedAt: *now},
		FenceEpoch: 1,
	}, *out)

	got, etag, err := s.GetOwnedOutput(t.Context(), ownedResource)
	require.NoError(t, err)
	require.Equal(t, out, got)
	listed, err := s.ListOwnedOutputs(t.Context(), p.Ref())
	require.NoError(t, err)
	require.Equal(t, []model.OwnedOutput{*out}, listed)

	// A repeated confirmation by the same attempt returns the stored entry.
	*now = now.Add(time.Minute)
	again, err := w.confirm(s, ownedResource)
	require.NoError(t, err)
	require.Equal(t, out, again)
	_, sameETag, err := s.GetOwnedOutput(t.Context(), ownedResource)
	require.NoError(t, err)
	require.Equal(t, etag, sameETag)
	wrong := w
	wrong.preparationID = uuid.NewString()
	_, err = wrong.confirm(s, ownedResource)
	require.ErrorIs(t, err, ErrNotPrepared, "idempotent confirmation must name the same preparation")
	wrong.preparationID = ""
	_, err = wrong.confirm(s, ownedResource)
	require.ErrorIs(t, err, ErrNotPrepared)
	got, sameETag, err = s.GetOwnedOutput(t.Context(), ownedResource)
	require.NoError(t, err)
	require.Equal(t, out, got)
	require.Equal(t, etag, sameETag)
	require.ErrorIs(t, w.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotPrepared, "a confirmed create cannot be aborted")
}

func TestRecordOwnedOutputRequiresPrepare(t *testing.T) {
	s, _ := fixture(t)
	w := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
	_, err := w.confirm(s, ownedResource)
	require.ErrorIs(t, err, ErrNotPrepared)
	require.ErrorIs(t, w.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotPrepared)
	require.Nil(t, entryOf(t, s, ownedResource))
}

func TestCreateProtocolRejections(t *testing.T) {
	p := sourceProvenance()
	resourceGroup := "/planes/radius/local/resourcegroups/dev"
	for name, tc := range map[string]struct {
		setup    func(*testing.T, *Store, *time.Time) (sourceWrite, string, string)
		expected error
	}{
		"other component": {func(t *testing.T, s *Store, _ *time.Time) (sourceWrite, string, string) {
			return claimWrite(t, s, sourceApproval(p), ownedWrite, ownedResource), other, ownedResource
		}, ErrNotAssigned},
		"stale attempt": {func(t *testing.T, s *Store, _ *time.Time) (sourceWrite, string, string) {
			w := claimWrite(t, s, sourceApproval(p), ownedWrite, ownedResource)
			w.attempt.Generation++
			return w, worker, ownedResource
		}, ErrNotLeaseHolder},
		"expired lease": {func(t *testing.T, s *Store, now *time.Time) (sourceWrite, string, string) {
			w := claimWrite(t, s, sourceApproval(p), ownedWrite, ownedResource)
			*now = now.Add(DefaultLeaseDuration)
			return w, worker, ownedResource
		}, ErrNotLeaseHolder},
		"revoked record": {func(t *testing.T, s *Store, _ *time.Time) (sourceWrite, string, string) {
			w := claimWrite(t, s, sourceApproval(p), ownedWrite, ownedResource)
			_, err := s.RevokeObject(t.Context(), sourceCluster, p.Namespace, sourceUID)
			require.NoError(t, err)
			return w, worker, ownedResource
		}, ErrNotActive},
		"another resource": {func(t *testing.T, s *Store, _ *time.Time) (sourceWrite, string, string) {
			return claimWrite(t, s, sourceApproval(p), ownedWrite, ownedResource), worker, ownedResource + "x"
		}, ErrInputMismatch},
		"case-folded resource": {func(t *testing.T, s *Store, _ *time.Time) (sourceWrite, string, string) {
			return claimWrite(t, s, sourceApproval(p), ownedWrite, ownedResource), worker, authorityTarget
		}, &database.ErrInvalid{}},
		"not a resource": {func(t *testing.T, s *Store, _ *time.Time) (sourceWrite, string, string) {
			return claimWrite(t, s, sourceApproval(p), "Microsoft.Resources/resourceGroups/write", resourceGroup), worker, resourceGroup
		}, &database.ErrInvalid{}},
		"delete operation": {func(t *testing.T, s *Store, _ *time.Time) (sourceWrite, string, string) {
			recordOutput(t, s, sourceApproval(p), ownedResource)
			r := createSource(t, s, deleteOnlyApproval(p))
			return claimOn(t, s, r, etagOf(t, s, r.ID), ownedDelete, ownedResource), worker, ownedResource
		}, &database.ErrInvalid{}},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := fixture(t)
			w, component, resourceID := tc.setup(t, s, now)
			before := entryOf(t, s, ownedResource)
			conflict := &database.ErrConcurrency{}
			_, err := s.PrepareCreate(t.Context(), w.envelope, component, w.attempt, resourceID)
			require.ErrorIs(t, err, tc.expected)
			_, err = s.RecordOwnedOutput(t.Context(), w.envelope, component, w.attempt, resourceID, w.preparationID, model.OutputScope{})
			require.ErrorIs(t, err, tc.expected)
			require.ErrorIs(t, s.AbortCreate(t.Context(), w.envelope, component, w.attempt, resourceID, w.preparationID, conflict), tc.expected)
			require.Equal(t, before, entryOf(t, s, ownedResource), "a rejected call changes no inventory")
		})
	}
}

func TestPrepareCreateCanonicalResourceID(t *testing.T) {
	s, _ := fixture(t)
	w := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, authorityTarget)
	_, err := s.PrepareCreate(t.Context(), w.envelope, worker, w.attempt, ownedResource)
	require.NoError(t, err)
}

// TestSaveSucceededThenRecordingFailed covers a create whose save committed
// but whose confirmation was refused: the prior owner's entry stays
// superseded, so its delete-only record cannot delete the new resource.
func TestSaveSucceededThenRecordingFailed(t *testing.T) {
	for name, fail := range map[string]func(*testing.T, *Store, *time.Time){
		"record revoked": func(t *testing.T, s *Store, _ *time.Time) {
			_, err := s.RevokeObject(t.Context(), sourceCluster, sourceB.Namespace, sourceB.Source.UID)
			require.NoError(t, err)
		},
		"lease expired": func(_ *testing.T, _ *Store, now *time.Time) { *now = now.Add(DefaultLeaseDuration) },
	} {
		t.Run(name, func(t *testing.T) {
			s, now := fixture(t)
			prior := ownedByA(t, s)
			// A's resource was deleted outside the inventory, then B creates.
			require.NoError(t, s.db.Delete(t.Context(), ownedResource))
			w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
			w.prepare(t, s, ownedResource)
			require.False(t, deletable(t, s, sourceA), "a prepared create supersedes the prior owner")
			require.NoError(t, saveResource(s, ownedResource))
			fail(t, s, now)

			_, err := w.confirm(s, ownedResource)
			require.Error(t, err)
			require.Error(t, w.abort(s, ownedResource, &database.ErrConcurrency{}))
			require.ErrorIs(t, w.abort(s, ownedResource, nil), ErrCreateOutcomeUnknown)

			entry := entryOf(t, s, ownedResource)
			require.NotNil(t, entry.Pending, "the entry stays superseded")
			require.Equal(t, prior, entry.Owned)
			require.False(t, deletable(t, s, sourceA))
			require.False(t, deletable(t, s, sourceB))
			listed, err := s.ListOwnedOutputs(t.Context(), sourceA.Ref())
			require.NoError(t, err)
			require.Empty(t, listed, "delete-only derivation never sees the stale owner")
		})
	}
}

func TestAbortCreate(t *testing.T) {
	t.Run("conflict restores an uncontested owner", func(t *testing.T) {
		s, _ := fixture(t)
		prior := ownedByA(t, s)
		w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		saveErr := saveResource(s, ownedResource)
		require.ErrorIs(t, saveErr, &database.ErrConcurrency{}, "A's resource still exists")
		require.NoError(t, w.abort(s, ownedResource, fmt.Errorf("save: %w", saveErr)))
		got, _, err := s.GetOwnedOutput(t.Context(), ownedResource)
		require.NoError(t, err)
		require.Equal(t, prior, got)
		require.True(t, deletable(t, s, sourceA))
		require.ErrorIs(t, w.abort(s, ownedResource, saveErr), ErrNotPrepared, "an abort is not repeated")
		_, err = w.confirm(s, ownedResource)
		require.ErrorIs(t, err, ErrNotPrepared, "an aborted create cannot be confirmed")
	})

	for name, saveErr := range map[string]error{
		"timeout":        context.DeadlineExceeded,
		"generic error":  errors.New("connection reset"),
		"no error":       nil,
		"wrapped cancel": fmt.Errorf("save: %w", context.Canceled),
	} {
		t.Run("ambiguous outcome: "+name, func(t *testing.T) {
			s, _ := fixture(t)
			ownedByA(t, s)
			w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
			w.prepare(t, s, ownedResource)
			require.ErrorIs(t, w.abort(s, ownedResource, saveErr), ErrCreateOutcomeUnknown)
			require.NotNil(t, entryOf(t, s, ownedResource).Pending, "an ambiguous save may have committed")
			require.False(t, deletable(t, s, sourceA))
		})
	}

	t.Run("contested prepare never restores", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		b := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		c := claimWrite(t, s, sourceApproval(sourceC), ownedWrite, ownedResource)
		b.prepare(t, s, ownedResource)
		c.prepare(t, s, ownedResource)
		require.Nil(t, entryOf(t, s, ownedResource).Owned, "C cannot prove which incarnation B's create left")
		saveErr := saveResource(s, ownedResource)
		require.ErrorIs(t, saveErr, &database.ErrConcurrency{})
		require.ErrorIs(t, b.abort(s, ownedResource, saveErr), ErrNotPrepared, "B's token is stale")
		require.NoError(t, c.abort(s, ownedResource, saveErr))
		require.Nil(t, entryOf(t, s, ownedResource))
		require.False(t, deletable(t, s, sourceA), "the conflict could be B's resource, so A stays non-deletable")
	})

	t.Run("repeated prepare forfeits the restore", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		firstID := w.preparationID
		require.NotNil(t, entryOf(t, s, ownedResource).Owned)
		// A second prepare means the attempt may have saved before.
		w.prepare(t, s, ownedResource)
		require.NotEqual(t, firstID, w.preparationID)
		require.Nil(t, entryOf(t, s, ownedResource).Owned)
		require.NoError(t, w.abort(s, ownedResource, &database.ErrConcurrency{}))
		require.False(t, deletable(t, s, sourceA))
	})
}

// TestCrashBetweenSteps leaves an attempt after each step and reclaims its
// operation. The dead attempt's token can neither confirm nor restore.
func TestCrashBetweenSteps(t *testing.T) {
	reclaim := func(t *testing.T, s *Store, now *time.Time, w sourceWrite) sourceWrite {
		t.Helper()
		*now = now.Add(DefaultLeaseDuration + LeaseReclaimMargin)
		c, err := s.ClaimOperation(t.Context(), w.envelope, worker, writeWork(ownedResource), DefaultLeaseDuration)
		require.NoError(t, err)
		require.Equal(t, ClaimAcquired, c.Outcome)
		return sourceWrite{record: w.record, envelope: w.envelope, attempt: c.Attempt()}
	}
	requireDead := func(t *testing.T, s *Store, w sourceWrite) {
		t.Helper()
		_, err := w.confirm(s, ownedResource)
		require.ErrorIs(t, err, ErrNotLeaseHolder)
		require.ErrorIs(t, w.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotLeaseHolder)
	}

	t.Run("after prepare", func(t *testing.T) {
		s, now := fixture(t)
		ownedByA(t, s)
		dead := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		dead.prepare(t, s, ownedResource)
		require.False(t, deletable(t, s, sourceA))
		*now = now.Add(30 * 24 * time.Hour)
		require.NoError(t, s.Cleanup(t.Context()))
		require.NotNil(t, entryOf(t, s, ownedResource).Pending, "nothing resolves a stuck pending entry")
		require.False(t, deletable(t, s, sourceA))
	})

	t.Run("after prepare, reclaimed", func(t *testing.T) {
		s, now := fixture(t)
		ownedByA(t, s)
		dead := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		dead.prepare(t, s, ownedResource)
		live := reclaim(t, s, now, dead)
		live.prepare(t, s, ownedResource)
		require.Nil(t, entryOf(t, s, ownedResource).Owned, "the reclaimed attempt cannot prove the dead one never saved")
		requireDead(t, s, dead)
		saveErr := saveResource(s, ownedResource)
		require.ErrorIs(t, saveErr, &database.ErrConcurrency{})
		require.NoError(t, live.abort(s, ownedResource, saveErr))
		require.False(t, deletable(t, s, sourceA))
	})

	t.Run("after save, reclaimed", func(t *testing.T) {
		s, now := fixture(t)
		ownedByA(t, s)
		require.NoError(t, s.db.Delete(t.Context(), ownedResource))
		dead := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		dead.prepare(t, s, ownedResource)
		require.NoError(t, saveResource(s, ownedResource))
		live := reclaim(t, s, now, dead)
		requireDead(t, s, dead)
		live.prepare(t, s, ownedResource)
		saveErr := saveResource(s, ownedResource)
		require.ErrorIs(t, saveErr, &database.ErrConcurrency{}, "the dead attempt's resource exists")
		require.NoError(t, live.abort(s, ownedResource, saveErr))
		require.Nil(t, entryOf(t, s, ownedResource))
		require.False(t, deletable(t, s, sourceA), "A never regains the resource B's dead attempt created")
		require.False(t, deletable(t, s, sourceB), "the unproven create stays out of the inventory")
	})

	t.Run("before save, reclaimed with no prior owner", func(t *testing.T) {
		s, now := fixture(t)
		dead := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		dead.prepare(t, s, ownedResource)
		live := reclaim(t, s, now, dead)
		live.prepare(t, s, ownedResource)
		require.NoError(t, saveResource(s, ownedResource))
		out, err := live.confirm(s, ownedResource)
		require.NoError(t, err)
		require.Equal(t, live.attempt.ID, out.Evidence.AttemptID)
		require.Equal(t, uint64(2), out.Evidence.Generation)
		requireDead(t, s, dead)
		require.True(t, deletable(t, s, sourceB))
	})
}

func TestStaleTokensAcrossOperations(t *testing.T) {
	t.Run("delete invalidates owner before superseded create succeeds", func(t *testing.T) {
		for _, mode := range []string{"delete-only", "ordinary", "unbound", "unrecorded"} {
			for _, outcome := range []string{"finished before create", "finished after create", "interrupted", "ambiguous"} {
				t.Run(mode+"/"+outcome, func(t *testing.T) {
					s, _ := fixture(t)
					first := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
					second := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
					first.prepare(t, s, ownedResource)
					second.prepare(t, s, ownedResource)
					require.NoError(t, saveResource(s, ownedResource))
					_, err := second.confirm(s, ownedResource)
					require.NoError(t, err)
					d := claimDelete(t, s, mode, sourceB)
					resource, err := s.db.Get(t.Context(), ownedResource)
					require.NoError(t, err)
					token, err := prepareInventoryDelete(t, s, d)
					require.NoError(t, err)
					require.False(t, deletable(t, s, sourceB), "prepare fences ownership before deleting")
					require.NoError(t, s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag)))
					switch outcome {
					case "finished before create":
						require.NoError(t, finishInventoryDelete(t, s, d, token, nil))
					case "ambiguous":
						require.ErrorIs(t, finishInventoryDelete(t, s, d, token, context.DeadlineExceeded), ErrDeleteOutcomeUnknown)
					}
					require.NoError(t, saveResource(s, ownedResource), "the superseded create now succeeds")
					_, err = first.confirm(s, ownedResource)
					require.ErrorIs(t, err, ErrNotPrepared)
					if outcome == "finished after create" {
						require.NoError(t, finishInventoryDelete(t, s, d, token, nil))
					}
					require.False(t, deletable(t, s, sourceA))
					require.False(t, deletable(t, s, sourceB), "B must not own A's new incarnation")
				})
			}
		}
	})

	t.Run("superseded create cannot confirm", func(t *testing.T) {
		s, _ := fixture(t)
		first := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
		second := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		first.prepare(t, s, ownedResource)
		second.prepare(t, s, ownedResource)
		require.NoError(t, saveResource(s, ownedResource), "the first save wins")
		_, err := first.confirm(s, ownedResource)
		require.ErrorIs(t, err, ErrNotPrepared)
		saveErr := saveResource(s, ownedResource)
		require.ErrorIs(t, saveErr, &database.ErrConcurrency{})
		require.NoError(t, second.abort(s, ownedResource, saveErr))
		require.ErrorIs(t, first.abort(s, ownedResource, saveErr), ErrNotPrepared)
		require.Nil(t, entryOf(t, s, ownedResource), "an unproven create is never inventoried")
		require.False(t, deletable(t, s, sourceA))
		require.False(t, deletable(t, s, sourceB))
	})

	t.Run("confirmed owner is unaffected by stale tokens", func(t *testing.T) {
		s, _ := fixture(t)
		first := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
		second := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		first.prepare(t, s, ownedResource)
		second.prepare(t, s, ownedResource)
		require.NoError(t, saveResource(s, ownedResource))
		out, err := second.confirm(s, ownedResource)
		require.NoError(t, err)
		_, err = first.confirm(s, ownedResource)
		require.ErrorIs(t, err, ErrNotPrepared)
		require.ErrorIs(t, first.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotPrepared)
		got, _, err := s.GetOwnedOutput(t.Context(), ownedResource)
		require.NoError(t, err)
		require.Equal(t, out, got)
	})

	t.Run("same operation, earlier attempt", func(t *testing.T) {
		s, now := fixture(t)
		ownedByA(t, s)
		w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		*now = now.Add(DefaultLeaseDuration + LeaseReclaimMargin)
		c, err := s.ClaimOperation(t.Context(), w.envelope, worker, writeWork(ownedResource), DefaultLeaseDuration)
		require.NoError(t, err)
		live := sourceWrite{record: w.record, envelope: w.envelope, attempt: c.Attempt()}
		live.prepare(t, s, ownedResource)
		// The earlier attempt lost its lease, so it can neither abort nor
		// restore the prior owner.
		require.ErrorIs(t, w.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotLeaseHolder)
		require.False(t, deletable(t, s, sourceA))
	})
}

func TestCreateCompletionBindsPreparation(t *testing.T) {
	t.Run("delayed success cannot claim a later incarnation", func(t *testing.T) {
		s, _ := fixture(t)
		a := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
		a.prepare(t, s, ownedResource)
		first := a
		require.NoError(t, saveResource(s, ownedResource))
		resource, err := s.db.Get(t.Context(), ownedResource)
		require.NoError(t, err)
		deletion, err := s.PrepareUnrecordedDelete(t.Context(), ownedResource)
		require.NoError(t, err)
		require.NoError(t, s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag)))
		require.NoError(t, s.FinishUnrecordedDelete(t.Context(), ownedResource, deletion, nil))

		b := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		b.prepare(t, s, ownedResource)
		require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: ownedResource},
			Data: map[string]any{"properties": map[string]any{"incarnation": "b"}}}, database.WithCreateOnly()))
		_, err = b.confirm(s, ownedResource)
		require.NoError(t, err)
		require.True(t, deletable(t, s, sourceB))

		a.prepare(t, s, ownedResource)
		conflict := saveResource(s, ownedResource)
		require.ErrorIs(t, conflict, &database.ErrConcurrency{})
		_, err = first.confirm(s, ownedResource)
		require.ErrorIs(t, err, ErrNotPrepared, "the old successful save is not evidence for the new preparation")
		require.NoError(t, a.abort(s, ownedResource, conflict))
		require.False(t, deletable(t, s, sourceA))
		require.True(t, deletable(t, s, sourceB), "only P2's conflict may restore B")
	})
	t.Run("delayed abort cannot clear a later preparation", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		first := w
		conflict := saveResource(s, ownedResource)
		require.ErrorIs(t, conflict, &database.ErrConcurrency{})
		w.prepare(t, s, ownedResource)
		before := entryOf(t, s, ownedResource)
		require.ErrorIs(t, first.abort(s, ownedResource, conflict), ErrNotPrepared)
		require.Equal(t, before, entryOf(t, s, ownedResource))
		require.NoError(t, w.abort(s, ownedResource, saveResource(s, ownedResource)))
		require.False(t, deletable(t, s, sourceA), "a repeated prepare forfeits the earlier owner")
	})
	t.Run("delayed abort cannot discard a successful later create", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		first := w
		conflict := saveResource(s, ownedResource)
		require.ErrorIs(t, conflict, &database.ErrConcurrency{})
		resource, err := s.db.Get(t.Context(), ownedResource)
		require.NoError(t, err)
		deletion, err := s.PrepareUnrecordedDelete(t.Context(), ownedResource)
		require.NoError(t, err)
		require.NoError(t, s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag)))
		require.NoError(t, s.FinishUnrecordedDelete(t.Context(), ownedResource, deletion, nil))
		w.prepare(t, s, ownedResource)
		require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: ownedResource},
			Data: map[string]any{"properties": map[string]any{"incarnation": "b"}}}, database.WithCreateOnly()))
		require.ErrorIs(t, first.abort(s, ownedResource, conflict), ErrNotPrepared)
		out, err := w.confirm(s, ownedResource)
		require.NoError(t, err)
		require.Equal(t, w.preparationID, out.Evidence.PreparationID)
		require.True(t, deletable(t, s, sourceB))
	})
	for _, completion := range []string{"confirm", "unbound confirm", "abort restore", "abort remove"} {
		t.Run("CAS retry cannot cross preparations/"+completion, func(t *testing.T) {
			s, _ := fixture(t)
			if completion == "abort restore" {
				ownedByA(t, s)
			}
			if completion == "abort remove" {
				require.NoError(t, s.SupersedeOwnedOutput(t.Context(), ownedResource))
				require.NoError(t, saveResource(s, ownedResource))
			}
			var first sourceWrite
			if completion == "unbound confirm" {
				first = claimUnbound(t, s, ownedResource)
			} else {
				first = claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
			}
			first.prepare(t, s, ownedResource)
			next := first
			switch completion {
			case "confirm":
				require.NoError(t, saveResource(s, ownedResource))
				s.db = &saveHookDB{Client: s.db, beforeSave: func(*database.Object) {
					next.prepare(t, s, ownedResource)
				}}
			case "unbound confirm":
				require.NoError(t, saveResource(s, ownedResource))
				s.db = &hookDB{Client: s.db, beforeDelete: func() {
					next.prepare(t, s, ownedResource)
				}}
			case "abort restore":
				require.ErrorIs(t, saveResource(s, ownedResource), &database.ErrConcurrency{})
				s.db = &saveHookDB{Client: s.db, beforeSave: func(*database.Object) {
					next.prepare(t, s, ownedResource)
				}}
			case "abort remove":
				require.ErrorIs(t, saveResource(s, ownedResource), &database.ErrConcurrency{})
				s.db = &hookDB{Client: s.db, beforeDelete: func() {
					next.prepare(t, s, ownedResource)
				}}
			}
			if completion == "confirm" || completion == "unbound confirm" {
				_, err := first.confirm(s, ownedResource)
				require.ErrorIs(t, err, ErrNotPrepared)
			} else {
				require.ErrorIs(t, first.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotPrepared)
			}
			pending := entryOf(t, s, ownedResource).Pending
			require.NotNil(t, pending, "the later handler's preparation survives")
			require.Equal(t, next.preparationID, pending.ID)
		})
	}
	t.Run("unbound completions also name the preparation", func(t *testing.T) {
		s, _ := fixture(t)
		w := claimUnbound(t, s, ownedResource)
		_, err := w.confirm(s, ownedResource)
		require.ErrorIs(t, err, ErrNotPrepared)
		require.ErrorIs(t, w.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotPrepared)
		w.prepare(t, s, ownedResource)
		first := w
		require.NoError(t, saveResource(s, ownedResource))
		w.prepare(t, s, ownedResource)
		pending := entryOf(t, s, ownedResource)
		_, err = first.confirm(s, ownedResource)
		require.ErrorIs(t, err, ErrNotPrepared)
		require.ErrorIs(t, first.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotPrepared)
		require.Equal(t, pending, entryOf(t, s, ownedResource))
		require.NoError(t, w.abort(s, ownedResource, saveResource(s, ownedResource)))
		require.Nil(t, entryOf(t, s, ownedResource))
	})
}

// A nil holder models trusted data access outside an execution record.
func claimDelete(t *testing.T, s *Store, mode string, source model.Provenance) *sourceWrite {
	t.Helper()
	var d sourceWrite
	switch mode {
	case "delete-only":
		r := createSource(t, s, deleteOnlyApproval(source))
		d = claimOn(t, s, r, etagOf(t, s, r.ID), ownedDelete, ownedResource)
	case "ordinary":
		d = claimWrite(t, s, sourceApproval(source), ownedDelete, ownedResource)
	case "unbound":
		a := approval()
		a.Actions, a.Targets = []string{ownedDelete}, []string{ownedResource}
		a.Bounds = []model.ActionTarget{{Action: ownedDelete, Target: ownedResource}}
		a.Routes = a.Bounds
		r, etag, err := s.CreateRecord(t.Context(), a, time.Time{})
		require.NoError(t, err)
		d = claimOn(t, s, r, etag, ownedDelete, ownedResource)
	case "unrecorded":
		return nil
	default:
		t.Fatalf("unknown delete mode %q", mode)
	}
	return &d
}

func prepareInventoryDelete(t *testing.T, s *Store, d *sourceWrite) (string, error) {
	t.Helper()
	if d == nil {
		return s.PrepareUnrecordedDelete(t.Context(), ownedResource)
	}
	return s.PrepareDelete(t.Context(), d.envelope, worker, d.attempt, ownedResource)
}

func finishInventoryDelete(t *testing.T, s *Store, d *sourceWrite, token string, outcome error) error {
	t.Helper()
	if d == nil {
		return s.FinishUnrecordedDelete(t.Context(), ownedResource, token, outcome)
	}
	return s.FinishDelete(t.Context(), d.envelope, worker, d.attempt, ownedResource, token, outcome)
}

func TestDeleteOnlyFollowsSameSourceReplacement(t *testing.T) {
	replacement := sourceApproval(sourceA)
	replacement.Subject = "replacement-user"
	replacement.Application = "/replacement-app"
	replacement.Environment = "/replacement-env"

	t.Run("before prepare", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		d := claimDelete(t, s, "delete-only", sourceA)

		replaced := recordOutput(t, s, replacement, ownedResource)
		token, err := prepareInventoryDelete(t, s, d)
		require.NoError(t, err)

		entry := entryOf(t, s, ownedResource)
		require.Equal(t, replaced, entry.Owned)
		require.Equal(t, token, entry.PendingDelete.ID)
	})

	t.Run("during conditional retry", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		d := claimDelete(t, s, "delete-only", sourceA)
		db := &saveHookDB{Client: s.db}
		s.db = db
		var replaced *model.OwnedOutput
		db.beforeSave = func(*database.Object) {
			replaced = recordOutput(t, s, replacement, ownedResource)
		}

		token, err := prepareInventoryDelete(t, s, d)
		require.NoError(t, err)

		entry := entryOf(t, s, ownedResource)
		require.Equal(t, replaced, entry.Owned)
		require.Equal(t, token, entry.PendingDelete.ID)
	})
}

func TestDeleteProtocolOutcomes(t *testing.T) {
	for _, mode := range []string{"delete-only", "ordinary", "unbound", "unrecorded"} {
		t.Run(mode, func(t *testing.T) {
			t.Run("definitive conflict restores owner", func(t *testing.T) {
				s, _ := fixture(t)
				prior := ownedByA(t, s)
				d := claimDelete(t, s, mode, sourceA)
				token, err := prepareInventoryDelete(t, s, d)
				require.NoError(t, err)
				deleteErr := s.db.Delete(t.Context(), ownedResource, database.WithETag("not-the-resource-etag"))
				require.ErrorIs(t, deleteErr, &database.ErrConcurrency{})
				require.NoError(t, finishInventoryDelete(t, s, d, token, fmt.Errorf("delete: %w", deleteErr)))
				require.Equal(t, prior, entryOf(t, s, ownedResource).Owned)
				require.True(t, deletable(t, s, sourceA))
				require.ErrorIs(t, finishInventoryDelete(t, s, d, token, deleteErr), ErrDeleteNotPrepared)
			})
			for name, outcome := range map[string]error{
				"timeout": context.DeadlineExceeded, "canceled": context.Canceled, "transport": errors.New("connection reset"),
			} {
				t.Run(name, func(t *testing.T) {
					s, _ := fixture(t)
					ownedByA(t, s)
					d := claimDelete(t, s, mode, sourceA)
					token, err := prepareInventoryDelete(t, s, d)
					require.NoError(t, err)
					before := entryOf(t, s, ownedResource)
					require.ErrorIs(t, finishInventoryDelete(t, s, d, token, outcome), ErrDeleteOutcomeUnknown)
					require.Equal(t, before, entryOf(t, s, ownedResource))
					require.False(t, deletable(t, s, sourceA))
					listed, err := s.ListOwnedOutputs(t.Context(), sourceA.Ref())
					require.NoError(t, err)
					require.Empty(t, listed)
				})
			}
			t.Run("already absent clears owner", func(t *testing.T) {
				s, _ := fixture(t)
				ownedByA(t, s)
				d := claimDelete(t, s, mode, sourceA)
				token, err := prepareInventoryDelete(t, s, d)
				require.NoError(t, err)
				require.NoError(t, finishInventoryDelete(t, s, d, token, &database.ErrNotFound{}))
				require.Nil(t, entryOf(t, s, ownedResource))
			})
		})
	}
}

func TestDeleteProtocolContested(t *testing.T) {
	for _, mode := range []string{"ordinary", "unrecorded"} {
		t.Run(mode, func(t *testing.T) {
			t.Run("repeated delete forfeits restore", func(t *testing.T) {
				s, _ := fixture(t)
				ownedByA(t, s)
				d := claimDelete(t, s, mode, sourceA)
				first, err := prepareInventoryDelete(t, s, d)
				require.NoError(t, err)
				second, err := prepareInventoryDelete(t, s, d)
				require.NoError(t, err)
				require.NotEqual(t, first, second, "even the same attempt gets a fresh delete token")
				require.Nil(t, entryOf(t, s, ownedResource).Owned)
				require.ErrorIs(t, finishInventoryDelete(t, s, d, first, nil), ErrDeleteNotPrepared)
				require.NoError(t, finishInventoryDelete(t, s, d, second, &database.ErrConcurrency{}))
				require.Nil(t, entryOf(t, s, ownedResource))
			})
			t.Run("delete supersedes pending create", func(t *testing.T) {
				s, _ := fixture(t)
				ownedByA(t, s)
				w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
				w.prepare(t, s, ownedResource)
				d := claimDelete(t, s, mode, sourceA)
				token, err := prepareInventoryDelete(t, s, d)
				require.NoError(t, err)
				require.Nil(t, entryOf(t, s, ownedResource).Owned)
				_, err = w.confirm(s, ownedResource)
				require.ErrorIs(t, err, ErrNotPrepared)
				require.ErrorIs(t, w.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotPrepared)
				require.NoError(t, finishInventoryDelete(t, s, d, token, &database.ErrConcurrency{}))
				require.False(t, deletable(t, s, sourceA))
			})
			t.Run("create supersedes pending delete", func(t *testing.T) {
				s, _ := fixture(t)
				ownedByA(t, s)
				d := claimDelete(t, s, mode, sourceA)
				token, err := prepareInventoryDelete(t, s, d)
				require.NoError(t, err)
				w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
				w.prepare(t, s, ownedResource)
				require.Nil(t, entryOf(t, s, ownedResource).Owned, "a create cannot restore across a possibly committed delete")
				before := entryOf(t, s, ownedResource)
				require.ErrorIs(t, finishInventoryDelete(t, s, d, token, nil), ErrDeleteNotPrepared)
				require.Equal(t, before, entryOf(t, s, ownedResource))
				require.NoError(t, w.abort(s, ownedResource, &database.ErrConcurrency{}))
				require.False(t, deletable(t, s, sourceA))
			})
			t.Run("no prior inventory still fences creates", func(t *testing.T) {
				s, _ := fixture(t)
				d := claimDelete(t, s, mode, sourceA)
				token, err := prepareInventoryDelete(t, s, d)
				require.NoError(t, err)
				require.NotNil(t, entryOf(t, s, ownedResource).PendingDelete)
				require.NoError(t, finishInventoryDelete(t, s, d, token, nil))
				require.Nil(t, entryOf(t, s, ownedResource))
			})
			for _, unbound := range []bool{false, true} {
				t.Run(fmt.Sprintf("new create confirms over pending delete/unbound=%t", unbound), func(t *testing.T) {
					s, _ := fixture(t)
					ownedByA(t, s)
					d := claimDelete(t, s, mode, sourceA)
					resource, err := s.db.Get(t.Context(), ownedResource)
					require.NoError(t, err)
					token, err := prepareInventoryDelete(t, s, d)
					require.NoError(t, err)
					require.NoError(t, s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag)))
					var w sourceWrite
					if unbound {
						w = claimUnbound(t, s, ownedResource)
					} else {
						w = claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
					}
					w.prepare(t, s, ownedResource)
					require.NoError(t, saveResource(s, ownedResource))
					_, err = w.confirm(s, ownedResource)
					require.NoError(t, err)
					before := entryOf(t, s, ownedResource)
					require.ErrorIs(t, finishInventoryDelete(t, s, d, token, nil), ErrDeleteNotPrepared)
					require.Equal(t, before, entryOf(t, s, ownedResource))
					require.Equal(t, !unbound, deletable(t, s, sourceB))
					require.False(t, deletable(t, s, sourceA))
				})
			}
		})
	}
}

func TestDeleteProtocolRejections(t *testing.T) {
	for name, mutate := range map[string]func(*testing.T, *Store, *time.Time, *sourceWrite){
		"invalid envelope": func(_ *testing.T, _ *Store, _ *time.Time, d *sourceWrite) {
			d.envelope.OperationID = ""
		},
		"stale attempt": func(_ *testing.T, _ *Store, _ *time.Time, d *sourceWrite) {
			d.attempt.Generation++
		},
		"proofless attempt": func(_ *testing.T, _ *Store, _ *time.Time, d *sourceWrite) {
			d.attempt.Proof = ""
		},
		"wrong proof": func(_ *testing.T, _ *Store, _ *time.Time, d *sourceWrite) {
			d.attempt.Proof = strings.Repeat("B", 42) + "A"
		},
		"expired lease": func(_ *testing.T, _ *Store, now *time.Time, _ *sourceWrite) {
			*now = now.Add(DefaultLeaseDuration)
		},
		"revoked record": func(t *testing.T, s *Store, _ *time.Time, _ *sourceWrite) {
			_, err := s.RevokeObject(t.Context(), sourceCluster, sourceA.Namespace, sourceA.Source.UID)
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := fixture(t)
			ownedByA(t, s)
			d := claimDelete(t, s, "delete-only", sourceA)
			resource, err := s.db.Get(t.Context(), ownedResource)
			require.NoError(t, err)
			token, err := prepareInventoryDelete(t, s, d)
			require.NoError(t, err)
			require.NoError(t, s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag)))
			before := entryOf(t, s, ownedResource)
			mutate(t, s, now, d)
			_, err = prepareInventoryDelete(t, s, d)
			require.Error(t, err)
			require.Error(t, finishInventoryDelete(t, s, d, token, nil))
			require.Equal(t, before, entryOf(t, s, ownedResource))
			require.False(t, deletable(t, s, sourceA))
		})
	}
	t.Run("write is not delete", func(t *testing.T) {
		s, _ := fixture(t)
		w := claimWrite(t, s, sourceApproval(sourceA), ownedWrite, ownedResource)
		_, err := prepareInventoryDelete(t, s, &w)
		require.ErrorIs(t, err, ErrInputMismatch)
		require.ErrorIs(t, finishInventoryDelete(t, s, &w, "", nil), ErrInputMismatch)
		require.Nil(t, entryOf(t, s, ownedResource))
	})
	t.Run("component and resource must match", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		d := claimDelete(t, s, "delete-only", sourceA)
		before := entryOf(t, s, ownedResource)
		_, err := s.PrepareDelete(t.Context(), d.envelope, other, d.attempt, ownedResource)
		require.ErrorIs(t, err, ErrNotAssigned)
		_, err = s.PrepareDelete(t.Context(), d.envelope, worker, d.attempt, ownedResource+"x")
		require.ErrorIs(t, err, ErrInputMismatch)
		_, err = s.PrepareUnrecordedDelete(t.Context(), authorityTarget)
		require.ErrorIs(t, err, &database.ErrInvalid{})
		require.Equal(t, before, entryOf(t, s, ownedResource))
	})
	t.Run("reclaimed attempt cannot finish", func(t *testing.T) {
		s, now := fixture(t)
		ownedByA(t, s)
		d := claimDelete(t, s, "ordinary", sourceA)
		token, err := prepareInventoryDelete(t, s, d)
		require.NoError(t, err)
		*now = now.Add(DefaultLeaseDuration + LeaseReclaimMargin)
		claimed, err := s.ClaimOperation(t.Context(), d.envelope, worker,
			model.RoutedWork{ResourceID: ownedResource, Action: ownedDelete, Input: writeInput(ownedResource)}, DefaultLeaseDuration)
		require.NoError(t, err)
		require.Equal(t, ClaimAcquired, claimed.Outcome)
		require.ErrorIs(t, finishInventoryDelete(t, s, d, token, nil), ErrNotLeaseHolder)
		d.attempt = claimed.Attempt()
		require.ErrorIs(t, finishInventoryDelete(t, s, d, token, nil), ErrDeleteNotPrepared)
		fresh, err := prepareInventoryDelete(t, s, d)
		require.NoError(t, err)
		require.Nil(t, entryOf(t, s, ownedResource).Owned)
		require.NoError(t, finishInventoryDelete(t, s, d, fresh, &database.ErrConcurrency{}))
		require.False(t, deletable(t, s, sourceA))
	})
	t.Run("tokens cannot cross holder and unrecorded paths", func(t *testing.T) {
		s, _ := fixture(t)
		w := ownedByA(t, s)
		d := claimDelete(t, s, "ordinary", sourceA)
		otherHolder := claimDelete(t, s, "ordinary", sourceB)
		token, err := prepareInventoryDelete(t, s, d)
		require.NoError(t, err)
		require.ErrorIs(t, finishInventoryDelete(t, s, nil, token, nil), ErrDeleteNotPrepared)
		require.ErrorIs(t, finishInventoryDelete(t, s, otherHolder, token, nil), ErrDeleteNotPrepared)
		require.ErrorIs(t, finishInventoryDelete(t, s, d, "wrong-token", nil), ErrDeleteNotPrepared)
		// The original successful creator's confirmation must not bypass a
		// delete. Evidence omits the lease proof, so it cannot act as a holder.
		_, err = s.RecordOwnedOutput(t.Context(), model.Envelope{RecordID: w.Evidence.RecordID, OperationID: w.Evidence.OperationID},
			worker, model.Attempt{ID: w.Evidence.AttemptID, Generation: w.Evidence.Generation}, ownedResource, w.Evidence.PreparationID, model.OutputScope{})
		require.ErrorIs(t, err, ErrNotLeaseHolder)
		token, err = prepareInventoryDelete(t, s, nil)
		require.NoError(t, err)
		require.ErrorIs(t, finishInventoryDelete(t, s, d, token, nil), ErrDeleteNotPrepared)
		require.NoError(t, finishInventoryDelete(t, s, nil, token, nil))
	})
	t.Run("delete-only cannot prepare twice or after create", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		d := claimDelete(t, s, "delete-only", sourceA)
		_, err := prepareInventoryDelete(t, s, d)
		require.NoError(t, err)
		_, err = prepareInventoryDelete(t, s, d)
		require.ErrorIs(t, err, model.ErrOutsideBounds)
		w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		w.prepare(t, s, ownedResource)
		_, err = prepareInventoryDelete(t, s, d)
		require.ErrorIs(t, err, model.ErrOutsideBounds)
		require.NotNil(t, entryOf(t, s, ownedResource).Pending)
	})
}

func TestDeleteProtocolResourceIncarnationFence(t *testing.T) {
	s, _ := fixture(t)
	ownedByA(t, s)
	d := claimDelete(t, s, "ordinary", sourceA)
	resource, err := s.db.Get(t.Context(), ownedResource)
	require.NoError(t, err)
	oldToken, err := prepareInventoryDelete(t, s, d)
	require.NoError(t, err)
	// A second deleter wins while the first resource delete is delayed.
	newToken, err := prepareInventoryDelete(t, s, nil)
	require.NoError(t, err)
	require.NoError(t, s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag)))
	require.NoError(t, finishInventoryDelete(t, s, nil, newToken, nil))
	w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
	w.prepare(t, s, ownedResource)
	// The in-memory adapter hashes content, so different bytes stand in for
	// the mandatory fresh incarnation marker at the future write boundary.
	require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: ownedResource},
		Data: map[string]any{"properties": map[string]any{"incarnation": "b"}}}, database.WithCreateOnly()))
	_, err = w.confirm(s, ownedResource)
	require.NoError(t, err)

	// The old token alone cannot fence the resource: the captured resource ETag
	// is essential to prevent the late delete from deleting B's incarnation.
	deleteErr := s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag))
	require.ErrorIs(t, deleteErr, &database.ErrConcurrency{})
	require.ErrorIs(t, finishInventoryDelete(t, s, d, oldToken, deleteErr), ErrDeleteNotPrepared)
	_, err = s.db.Get(t.Context(), ownedResource)
	require.NoError(t, err)
	require.True(t, deletable(t, s, sourceB))
	require.False(t, deletable(t, s, sourceA))
}

func TestDeleteProtocolInventoryRaces(t *testing.T) {
	for _, mode := range []string{"delete-only", "ordinary", "unrecorded"} {
		t.Run("prepare rechecks after CAS conflict/"+mode, func(t *testing.T) {
			s, _ := fixture(t)
			ownedByA(t, s)
			d := claimDelete(t, s, mode, sourceA)
			w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
			db := &saveHookDB{Client: s.db}
			s.db = db
			db.beforeSave = func(obj *database.Object) {
				require.Equal(t, mustKey(t, ownedResource), obj.ID)
				w.prepare(t, s, ownedResource)
			}
			token, err := prepareInventoryDelete(t, s, d)
			if mode == "delete-only" {
				require.ErrorIs(t, err, model.ErrOutsideBounds)
				require.Empty(t, token)
				require.NotNil(t, entryOf(t, s, ownedResource).Pending)
				return
			}
			require.NoError(t, err)
			require.Nil(t, entryOf(t, s, ownedResource).Owned, "retry cannot restore across the concurrent create")
			require.NoError(t, finishInventoryDelete(t, s, d, token, &database.ErrConcurrency{}))
			require.False(t, deletable(t, s, sourceA))
		})
	}
	for _, outcome := range []error{nil, &database.ErrConcurrency{}} {
		t.Run(fmt.Sprintf("finish cannot overwrite concurrent create/%v", outcome), func(t *testing.T) {
			s, _ := fixture(t)
			ownedByA(t, s)
			d := claimDelete(t, s, "delete-only", sourceA)
			w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
			token, err := prepareInventoryDelete(t, s, d)
			require.NoError(t, err)
			if outcome == nil {
				s.db = &hookDB{Client: s.db, beforeDelete: func() { w.prepare(t, s, ownedResource) }}
			} else {
				s.db = &saveHookDB{Client: s.db, beforeSave: func(*database.Object) { w.prepare(t, s, ownedResource) }}
			}
			require.ErrorIs(t, finishInventoryDelete(t, s, d, token, outcome), ErrDeleteNotPrepared)
			entry := entryOf(t, s, ownedResource)
			require.NotNil(t, entry.Pending)
			require.Nil(t, entry.Owned)
			require.False(t, deletable(t, s, sourceA))
		})
	}
	t.Run("prepare races a new deletable owner", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		d := claimDelete(t, s, "delete-only", sourceA)
		db := &saveHookDB{Client: s.db}
		s.db = db
		db.beforeSave = func(*database.Object) {
			recordOutput(t, s, sourceApproval(sourceB), ownedResource)
		}
		_, err := prepareInventoryDelete(t, s, d)
		require.ErrorIs(t, err, model.ErrOutsideBounds)
		require.True(t, deletable(t, s, sourceB))
	})
}

func TestDeleteProtocolStorageFailures(t *testing.T) {
	t.Run("prepare failure does not alter owner", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		before := entryOf(t, s, ownedResource)
		s.db = failingDB{Client: s.db, fail: "save"}
		token, err := prepareInventoryDelete(t, s, nil)
		require.ErrorIs(t, err, errUnavailable)
		require.Empty(t, token, "data access must not delete without a successful prepare")
		require.Equal(t, before, entryOf(t, s, ownedResource))
	})
	for _, outcome := range []error{nil, &database.ErrConcurrency{}} {
		t.Run(fmt.Sprintf("finish storage failure stays pending/%v", outcome), func(t *testing.T) {
			s, _ := fixture(t)
			ownedByA(t, s)
			token, err := prepareInventoryDelete(t, s, nil)
			require.NoError(t, err)
			if outcome == nil {
				s.db = &cleanupFailureDB{Client: s.db, deleteErr: errUnavailable}
			} else {
				s.db = failingDB{Client: s.db, fail: "save"}
			}
			require.ErrorIs(t, finishInventoryDelete(t, s, nil, token, outcome), errUnavailable)
			require.NotNil(t, entryOf(t, s, ownedResource).PendingDelete)
			require.False(t, deletable(t, s, sourceA))
		})
	}
}

func TestDeleteProtocolPendingSurvivesRetention(t *testing.T) {
	for _, step := range []string{"prepared", "resource deleted"} {
		t.Run(step, func(t *testing.T) {
			s, now := fixture(t)
			ownedByA(t, s)
			d := claimDelete(t, s, "delete-only", sourceA)
			resource, err := s.db.Get(t.Context(), ownedResource)
			require.NoError(t, err)
			_, err = prepareInventoryDelete(t, s, d)
			require.NoError(t, err)
			if step == "resource deleted" {
				require.NoError(t, s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag)))
			}
			*now = now.Add(30 * 24 * time.Hour)
			require.NoError(t, s.Cleanup(t.Context()))
			require.NotNil(t, entryOf(t, s, ownedResource).PendingDelete)
			require.False(t, deletable(t, s, sourceA), "expiry cannot guess a delete outcome")
		})
	}
}

func TestUnboundCreateSupersedesInventory(t *testing.T) {
	t.Run("save succeeds", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		require.NoError(t, s.db.Delete(t.Context(), ownedResource))
		w := claimUnbound(t, s, ownedResource)
		w.prepare(t, s, ownedResource)
		require.False(t, deletable(t, s, sourceA))
		require.NoError(t, saveResource(s, ownedResource))
		out, err := w.confirm(s, ownedResource)
		require.NoError(t, err)
		require.Nil(t, out, "a plain record's create is never inventoried")
		require.Nil(t, entryOf(t, s, ownedResource))
		require.False(t, deletable(t, s, sourceA))
	})
	t.Run("save conflicts", func(t *testing.T) {
		s, _ := fixture(t)
		prior := ownedByA(t, s)
		w := claimUnbound(t, s, ownedResource)
		w.prepare(t, s, ownedResource)
		saveErr := saveResource(s, ownedResource)
		require.ErrorIs(t, saveErr, &database.ErrConcurrency{})
		require.NoError(t, w.abort(s, ownedResource, saveErr))
		got, _, err := s.GetOwnedOutput(t.Context(), ownedResource)
		require.NoError(t, err)
		require.Equal(t, prior, got)
	})
	t.Run("save outcome unknown", func(t *testing.T) {
		s, _ := fixture(t)
		ownedByA(t, s)
		w := claimUnbound(t, s, ownedResource)
		w.prepare(t, s, ownedResource)
		require.ErrorIs(t, w.abort(s, ownedResource, context.DeadlineExceeded), ErrCreateOutcomeUnknown)
		require.False(t, deletable(t, s, sourceA))
	})
	t.Run("no entry", func(t *testing.T) {
		s, _ := fixture(t)
		w := claimUnbound(t, s, ownedResource)
		w.prepare(t, s, ownedResource)
		require.NotNil(t, entryOf(t, s, ownedResource).Pending, "even an unbound create needs a fresh completion identity")
		require.NoError(t, saveResource(s, ownedResource))
		out, err := w.confirm(s, ownedResource)
		require.NoError(t, err)
		require.Nil(t, out)
		require.ErrorIs(t, w.abort(s, ownedResource, &database.ErrConcurrency{}), ErrNotPrepared)
		require.Nil(t, entryOf(t, s, ownedResource))
	})
}

func TestSupersedeOwnedOutput(t *testing.T) {
	s, _ := fixture(t)
	require.NoError(t, s.SupersedeOwnedOutput(t.Context(), ownedResource), "nothing to supersede")
	ownedByA(t, s)
	require.NoError(t, s.SupersedeOwnedOutput(t.Context(), ownedResource))
	require.Nil(t, entryOf(t, s, ownedResource))
	require.False(t, deletable(t, s, sourceA))

	w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
	w.prepare(t, s, ownedResource)
	require.NoError(t, s.SupersedeOwnedOutput(t.Context(), ownedResource))
	_, err := w.confirm(s, ownedResource)
	require.ErrorIs(t, err, ErrNotPrepared, "a superseded prepare cannot confirm")
	require.ErrorIs(t, s.SupersedeOwnedOutput(t.Context(), authorityTarget), &database.ErrInvalid{})

	// A legacy create must also supersede an in-flight unrecorded delete.
	token, err := s.PrepareUnrecordedDelete(t.Context(), ownedResource)
	require.NoError(t, err)
	require.NoError(t, s.SupersedeOwnedOutput(t.Context(), ownedResource))
	require.ErrorIs(t, s.FinishUnrecordedDelete(t.Context(), ownedResource, token, nil), ErrDeleteNotPrepared)
}

// TestCreateProtocolRace runs competing creates at an inventoried ID, each
// following the D1 sequence. Whatever the interleaving, the prior owner is
// deletable at the end only if no save succeeded, and only a winning saver
// can own the entry.
func TestCreateProtocolRace(t *testing.T) {
	for _, priorExists := range []bool{true, false} {
		t.Run(fmt.Sprintf("prior resource exists=%t", priorExists), func(t *testing.T) {
			for range 20 {
				s, _ := fixture(t)
				ownedByA(t, s)
				if !priorExists {
					require.NoError(t, s.db.Delete(t.Context(), ownedResource))
				}
				var writers []sourceWrite
				for i := range 4 {
					p := withSource(sourceProvenance(), fmt.Sprintf("racer%d", i), fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012d", i))
					writers = append(writers, claimWrite(t, s, sourceApproval(p), ownedWrite, ownedResource))
				}
				writers = append(writers, claimUnbound(t, s, ownedResource))

				var (
					wg     sync.WaitGroup
					mu     sync.Mutex
					winner = -1
					owner  = -1
				)
				for i, w := range writers {
					wg.Go(func() {
						preparationID, err := s.PrepareCreate(t.Context(), w.envelope, worker, w.attempt, ownedResource)
						if err != nil {
							if !errors.Is(err, &database.ErrConcurrency{}) {
								t.Errorf("prepare: %v", err)
							}
							return
						}
						w.preparationID = preparationID
						saveErr := saveResource(s, ownedResource)
						if saveErr == nil {
							mu.Lock()
							winner = i
							mu.Unlock()
							out, err := w.confirm(s, ownedResource)
							if err == nil && out != nil {
								mu.Lock()
								owner = i
								mu.Unlock()
							} else if err != nil && !errors.Is(err, ErrNotPrepared) && !errors.Is(err, &database.ErrConcurrency{}) {
								t.Errorf("confirm: %v", err)
							}
							return
						}
						if err := w.abort(s, ownedResource, saveErr); err != nil &&
							!errors.Is(err, ErrNotPrepared) && !errors.Is(err, &database.ErrConcurrency{}) {
							t.Errorf("abort: %v", err)
						}
					})
				}
				wg.Wait()

				if priorExists {
					require.Equal(t, -1, winner)
				}
				if winner >= 0 {
					require.False(t, deletable(t, s, sourceA), "the prior owner never survives a successful create")
				}
				if owner >= 0 {
					require.Equal(t, winner, owner, "only the saver that created the resource owns it")
				}
				if entry := entryOf(t, s, ownedResource); entry != nil && entry.Deletable() {
					if entry.Owned.Origin == sourceA.Ref() {
						require.Equal(t, -1, winner)
					} else {
						require.Equal(t, writers[winner].record.Approval.Provenance.Ref(), entry.Owned.Origin)
					}
				}
			}
		})
	}
}

func TestInventoryReaderFailsClosed(t *testing.T) {
	p := sourceProvenance()
	for name, mutate := range map[string]func(*model.OwnedOutput){
		"wrong ID":         func(o *model.OwnedOutput) { o.ID = model.OwnedOutputID(o.ResourceID + "x") },
		"no evidence":      func(o *model.OwnedOutput) { o.Evidence.Generation = 0 },
		"bad origin":       func(o *model.OwnedOutput) { o.Origin.Namespace.UID = "x" },
		"no subject":       func(o *model.OwnedOutput) { o.Subject = "" },
		"source reference": func(o *model.OwnedOutput) { o.Origin.Source.Name = "renamed" },
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			out := recordOutput(t, s, sourceApproval(p), ownedResource)
			mutate(out)
			entry := model.InventoryEntry{ID: model.OwnedOutputID(ownedResource), ResourceID: ownedResource, Owned: out}
			require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: mustKey(t, ownedResource)}, Data: entry}))
			_, err := s.ListOwnedOutputs(t.Context(), p.Ref())
			require.ErrorIs(t, err, &database.ErrInvalid{})

			// A malformed entry blocks creates rather than being overwritten.
			if _, _, err := s.GetInventoryEntry(t.Context(), ownedResource); err != nil {
				w := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
				_, err := s.PrepareCreate(t.Context(), w.envelope, worker, w.attempt, ownedResource)
				require.ErrorIs(t, err, &database.ErrInvalid{})
			}
		})
	}
	s, _ := fixture(t)
	_, _, err := s.GetOwnedOutput(t.Context(), authorityTarget)
	require.ErrorIs(t, err, &database.ErrInvalid{}, "lookups are exact and lowercase")
	_, err = s.ListOwnedOutputs(t.Context(), model.SourceRef{})
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

func TestCleanupKeepsInventory(t *testing.T) {
	s, now := fixture(t)
	p := sourceProvenance()
	out := recordOutput(t, s, sourceApproval(p), ownedResource)
	*now = now.Add(30 * 24 * time.Hour)
	require.NoError(t, s.Cleanup(t.Context()))
	require.Empty(t, activeRecords(t, s))
	got, _, err := s.GetOwnedOutput(t.Context(), ownedResource)
	require.NoError(t, err)
	require.Equal(t, out, got, "retention cleanup never removes delete authority evidence")
}

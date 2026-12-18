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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

// boundedApproval approves writes to /resource and reads of /other.
func boundedApproval() model.Approval {
	a := approval()
	a.Actions = []string{"write", "read"}
	a.Targets = []string{"/resource", "/other"}
	a.Bounds = []model.ActionTarget{{Action: "write", Target: "/resource"}, {Action: "read", Target: "/other"}}
	return a
}

// childApproval narrows parent to writes of /resource.
func childApproval(parent *model.Record) model.Approval {
	a := parent.Approval
	a.ParentRecordID = parent.ID
	a.Actions = []string{"write"}
	a.Targets = []string{"/resource"}
	a.Bounds = []model.ActionTarget{{Action: "write", Target: "/resource"}}
	return a
}

type chain struct {
	root, child, grandchild *model.Record
}

func createChain(t *testing.T, s *Store) chain {
	t.Helper()
	root, rootETag, err := s.CreateRecord(t.Context(), boundedApproval(), time.Time{})
	require.NoError(t, err)
	child, childETag, err := s.CreateNestedRecord(t.Context(), root.ID, rootETag, childApproval(root), time.Time{})
	require.NoError(t, err)
	grandchild, _, err := s.CreateNestedRecord(t.Context(), child.ID, childETag, childApproval(child), time.Time{})
	require.NoError(t, err)
	return chain{root, child, grandchild}
}

func etagOf(t *testing.T, s *Store, id string) string {
	t.Helper()
	_, etag, err := s.GetRecord(t.Context(), id)
	require.NoError(t, err)
	return etag
}

func recordStatus(t *testing.T, s *Store, id string) model.RecordStatus {
	t.Helper()
	r, _, err := s.GetRecord(t.Context(), id)
	require.NoError(t, err)
	return r.Status
}

// queueOn creates a queued operation on an existing record.
func queueOn(t *testing.T, s *Store, recordID string) model.Envelope {
	t.Helper()
	op, _, err := s.CreateOperation(t.Context(), recordID, etagOf(t, s, recordID), operation())
	require.NoError(t, err)
	return op.Envelope()
}

// endDirectly writes a terminal record status without the cascade, as if UCP
// stopped after saving the record.
func endDirectly(t *testing.T, s *Store, id string, status model.RecordStatus) {
	t.Helper()
	r, etag, err := s.GetRecord(t.Context(), id)
	require.NoError(t, err)
	_, err = s.writeEnd(t.Context(), r, etag, status, s.now().UTC())
	require.NoError(t, err)
}

func TestCreateRecordRejectsParent(t *testing.T) {
	s, _ := fixture(t)
	root, _, err := s.CreateRecord(t.Context(), boundedApproval(), time.Time{})
	require.NoError(t, err)
	_, _, err = s.CreateRecord(t.Context(), childApproval(root), time.Time{})
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

func TestCreateNestedRecord(t *testing.T) {
	s, now := fixture(t)
	c := createChain(t, s)
	require.Equal(t, c.root.ID, c.child.Approval.ParentRecordID)
	require.Equal(t, c.child.ID, c.grandchild.Approval.ParentRecordID)
	require.Equal(t, c.root.ExpiresAt, c.child.ExpiresAt, "a zero expiry inherits the parent's")
	require.Equal(t, model.RecordActive, c.grandchild.Status)
	depth, err := model.CheckAncestors(t.Context(), s, c.grandchild, *now)
	require.NoError(t, err)
	require.Equal(t, 2, depth)

	shorter, _, err := s.CreateNestedRecord(t.Context(), c.root.ID, etagOf(t, s, c.root.ID), childApproval(c.root), now.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, now.Add(time.Hour), shorter.ExpiresAt)
}

func TestCreateNestedRecordRejections(t *testing.T) {
	for name, tc := range map[string]struct {
		setup  func(*testing.T, *Store, chain) (parentID, etag string, a model.Approval, expiry time.Time)
		target error
	}{
		"widened pair": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			a := childApproval(c.child)
			a.Bounds = append(a.Bounds, model.ActionTarget{Action: "read", Target: "/other"})
			a.Actions, a.Targets = []string{"write", "read"}, []string{"/resource", "/other"}
			return c.child.ID, etagOf(t, s, c.child.ID), a, time.Time{}
		}, &database.ErrInvalid{}},
		"different recipe": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			a := childApproval(c.root)
			a.Recipe = &model.RecipeReference{Reference: "registry/other@sha256:pinned"}
			return c.root.ID, etagOf(t, s, c.root.ID), a, time.Time{}
		}, &database.ErrInvalid{}},
		"different subject": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			a := childApproval(c.root)
			a.Subject = "other"
			return c.root.ID, etagOf(t, s, c.root.ID), a, time.Time{}
		}, &database.ErrInvalid{}},
		"outlives parent": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			return c.root.ID, etagOf(t, s, c.root.ID), childApproval(c.root), c.root.ExpiresAt.Add(time.Second)
		}, &database.ErrInvalid{}},
		"past expiry": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			return c.root.ID, etagOf(t, s, c.root.ID), childApproval(c.root), s.now().Add(-time.Second)
		}, &database.ErrInvalid{}},
		"parent ID mismatch": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			return c.root.ID, etagOf(t, s, c.root.ID), childApproval(c.child), time.Time{}
		}, &database.ErrInvalid{}},
		"no parent named": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			return c.root.ID, etagOf(t, s, c.root.ID), boundedApproval(), time.Time{}
		}, &database.ErrInvalid{}},
		"stale parent ETag": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			return c.root.ID, "stale", childApproval(c.root), time.Time{}
		}, &database.ErrConcurrency{}},
		"missing ETag": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			return c.root.ID, "", childApproval(c.root), time.Time{}
		}, &database.ErrInvalid{}},
		"missing parent": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			a := childApproval(c.root)
			a.ParentRecordID = uuid.NewString()
			return a.ParentRecordID, "etag", a, time.Time{}
		}, &database.ErrNotFound{}},
		"ended parent": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			endDirectly(t, s, c.child.ID, model.RecordClosed)
			return c.child.ID, etagOf(t, s, c.child.ID), childApproval(c.child), time.Time{}
		}, ErrNotActive},
		"revoked grandparent": {func(t *testing.T, s *Store, c chain) (string, string, model.Approval, time.Time) {
			endDirectly(t, s, c.root.ID, model.RecordRevoked)
			return c.child.ID, etagOf(t, s, c.child.ID), childApproval(c.child), time.Time{}
		}, ErrNotActive},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			c := createChain(t, s)
			parentID, etag, a, expiry := tc.setup(t, s, c)
			record, _, err := s.CreateNestedRecord(t.Context(), parentID, etag, a, expiry)
			require.Nil(t, record)
			require.ErrorIs(t, err, tc.target)
		})
	}
	t.Run("parent past expiry", func(t *testing.T) {
		s, now := fixture(t)
		c := createChain(t, s)
		*now = c.root.ExpiresAt
		_, _, err := s.CreateNestedRecord(t.Context(), c.child.ID, etagOf(t, s, c.child.ID), childApproval(c.child), time.Time{})
		require.ErrorIs(t, err, ErrNotActive)
	})
}

func TestCreateNestedRecordDepthBound(t *testing.T) {
	s, _ := fixture(t)
	parent, etag, err := s.CreateRecord(t.Context(), boundedApproval(), time.Time{})
	require.NoError(t, err)
	for range model.MaxNestingDepth {
		parent, etag, err = s.CreateNestedRecord(t.Context(), parent.ID, etag, childApproval(parent), time.Time{})
		require.NoError(t, err)
	}
	_, _, err = s.CreateNestedRecord(t.Context(), parent.ID, etag, childApproval(parent), time.Time{})
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

// TestCreateNestedRecordParentEndsDuringCreate ends the parent between the
// child's validation and its save. The creator must end the child it wrote.
func TestCreateNestedRecordParentEndsDuringCreate(t *testing.T) {
	s, _ := fixture(t)
	hook := &saveHookDB{Client: s.db}
	s.db = hook
	root, etag, err := s.CreateRecord(t.Context(), boundedApproval(), time.Time{})
	require.NoError(t, err)
	var childID string
	hook.beforeSave = func(obj *database.Object) {
		childID = obj.Data.(*model.Record).ID
		_, err := s.EndRecord(t.Context(), root.ID, etag, model.RecordRevoked)
		require.NoError(t, err)
	}
	record, _, err := s.CreateNestedRecord(t.Context(), root.ID, etag, childApproval(root), time.Time{})
	require.Nil(t, record)
	require.ErrorIs(t, err, ErrNotActive)
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, childID))
}

func TestEndRecordCascadesToDescendants(t *testing.T) {
	for _, status := range []model.RecordStatus{model.RecordClosed, model.RecordRevoked, model.RecordExpired} {
		t.Run(string(status), func(t *testing.T) {
			s, now := fixture(t)
			c := createChain(t, s)
			unrelated, _ := queuedOperation(t, s, boundedApproval())
			rootOp := queueOn(t, s, c.root.ID)
			childOp := queueOn(t, s, c.child.ID)
			running := queueOn(t, s, c.grandchild.ID)
			claim(t, s, running)
			done := queueOn(t, s, c.grandchild.ID)
			attempt := claim(t, s, done)
			_, err := s.CompleteOperation(t.Context(), done, worker, attempt, model.OperationSucceeded, nil)
			require.NoError(t, err)
			if status == model.RecordExpired {
				*now = c.root.ExpiresAt
			}

			_, err = s.EndRecord(t.Context(), c.root.ID, etagOf(t, s, c.root.ID), status)
			require.NoError(t, err)
			for _, id := range []string{c.root.ID, c.child.ID, c.grandchild.ID} {
				require.Equal(t, status, recordStatus(t, s, id))
			}
			for _, env := range []model.Envelope{rootOp, childOp, running} {
				require.Equal(t, model.OperationCancelled, stored(t, s, env).Operation.Status)
			}
			require.Equal(t, model.OperationSucceeded, stored(t, s, done).Operation.Status)
			require.Equal(t, model.OperationQueued, stored(t, s, unrelated).Operation.Status)
			require.Equal(t, model.RecordActive, recordStatus(t, s, unrelated.RecordID))
		})
	}
}

func TestCascadeCancelsTiedRecordAndOperationBoundaries(t *testing.T) {
	for _, recoverOnly := range []bool{false, true} {
		// 102 records and 101 operations each need two 100-row pages. Cleanup
		// also pages through both kinds, and one page each of deployment
		// approvals, callback status paths and read outputs, for retention
		// before recovery.
		name, cascadeQueries := "end record", 4
		if recoverOnly {
			name, cascadeQueries = "cleanup recovery", 11
		}
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			db := &timestampPageDB{Client: s.db, timestamps: map[string]int{}}
			s.db = db
			root, etag, err := s.CreateRecord(t.Context(), boundedApproval(), time.Time{})
			require.NoError(t, err)
			var children []string
			var operations []model.Envelope
			for range 101 {
				child, _, err := s.CreateNestedRecord(t.Context(), root.ID, etag, childApproval(root), time.Time{})
				require.NoError(t, err)
				children = append(children, child.ID)
				operations = append(operations, queueOn(t, s, child.ID))
			}
			// Every row ties on the real adapter's continuation key.
			for key := range db.timestamps {
				db.timestamps[key] = 1
			}
			db.fullInventories, db.queries = 0, 0
			if recoverOnly {
				endDirectly(t, s, root.ID, model.RecordRevoked)
				require.NoError(t, s.Cleanup(t.Context()))
			} else {
				_, err := s.EndRecord(t.Context(), root.ID, etag, model.RecordRevoked)
				require.NoError(t, err)
			}
			for i, id := range children {
				require.Equal(t, model.RecordRevoked, recordStatus(t, s, id))
				require.Equal(t, model.OperationCancelled, stored(t, s, operations[i]).Operation.Status)
			}
			require.Zero(t, db.fullInventories, "cascade scans must use bounded pages")
			require.Equal(t, cascadeQueries, db.queries, "one paged record scan and one paged operation scan, regardless of sibling count")
		})
	}
}

func TestEndNestedRecordLeavesParentAndSiblings(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	sibling, _, err := s.CreateNestedRecord(t.Context(), c.root.ID, etagOf(t, s, c.root.ID), childApproval(c.root), time.Time{})
	require.NoError(t, err)
	_, err = s.EndRecord(t.Context(), c.child.ID, etagOf(t, s, c.child.ID), model.RecordClosed)
	require.NoError(t, err)
	require.Equal(t, model.RecordClosed, recordStatus(t, s, c.grandchild.ID))
	require.Equal(t, model.RecordActive, recordStatus(t, s, c.root.ID))
	require.Equal(t, model.RecordActive, recordStatus(t, s, sibling.ID))
}

// TestCascadeDoesNotOverwriteEndedDescendant keeps a descendant's own earlier
// terminal status; an ended record is final.
func TestCascadeDoesNotOverwriteEndedDescendant(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	_, err := s.EndRecord(t.Context(), c.child.ID, etagOf(t, s, c.child.ID), model.RecordClosed)
	require.NoError(t, err)
	_, err = s.EndRecord(t.Context(), c.root.ID, etagOf(t, s, c.root.ID), model.RecordRevoked)
	require.NoError(t, err)
	require.Equal(t, model.RecordClosed, recordStatus(t, s, c.child.ID))
	require.Equal(t, model.RecordClosed, recordStatus(t, s, c.grandchild.ID))
}

func TestCascadeResumesWithNearestEndedAncestorStatus(t *testing.T) {
	for _, retry := range []bool{false, true} {
		name := "end root"
		if retry {
			name = "retry root cascade"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			c := createChain(t, s)
			sibling, _, err := s.CreateNestedRecord(t.Context(), c.root.ID, etagOf(t, s, c.root.ID), childApproval(c.root), time.Time{})
			require.NoError(t, err)
			op := queueOn(t, s, c.grandchild.ID)
			failing := &failRecordSaveDB{Client: s.db, fail: c.grandchild.ID}
			s.db = failing
			_, err = s.EndRecord(t.Context(), c.child.ID, etagOf(t, s, c.child.ID), model.RecordClosed)
			require.ErrorIs(t, err, errUnavailable)
			require.Equal(t, model.RecordActive, recordStatus(t, s, c.grandchild.ID))
			failing.fail = ""
			if retry {
				endDirectly(t, s, c.root.ID, model.RecordRevoked)
				require.NoError(t, s.CascadeEnd(t.Context(), c.root.ID))
			} else {
				_, err = s.EndRecord(t.Context(), c.root.ID, etagOf(t, s, c.root.ID), model.RecordRevoked)
				require.NoError(t, err)
			}
			require.Equal(t, model.RecordClosed, recordStatus(t, s, c.child.ID))
			require.Equal(t, model.RecordClosed, recordStatus(t, s, c.grandchild.ID))
			require.Equal(t, model.RecordRevoked, recordStatus(t, s, sibling.ID))
			require.Equal(t, model.OperationCancelled, stored(t, s, op).Operation.Status)
		})
	}
}

func TestCascadeDoesNotGuessStatusBelowFailedEnd(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	op := queueOn(t, s, c.grandchild.ID)
	failing := &failRecordSaveDB{Client: s.db, fail: c.child.ID}
	s.db = failing
	_, err := s.EndRecord(t.Context(), c.root.ID, etagOf(t, s, c.root.ID), model.RecordRevoked)
	require.ErrorIs(t, err, errUnavailable)
	require.Equal(t, model.RecordActive, recordStatus(t, s, c.grandchild.ID))
	require.Equal(t, model.OperationCancelled, stored(t, s, op).Operation.Status)
	failing.fail = ""
	require.NoError(t, s.CascadeEnd(t.Context(), c.root.ID))
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, c.grandchild.ID))
}

// failRecordSaveDB fails every save of one record.
type failRecordSaveDB struct {
	database.Client
	mu   sync.Mutex
	fail string
}

func (d *failRecordSaveDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	d.mu.Lock()
	fail := d.fail
	d.mu.Unlock()
	if r, ok := obj.Data.(*model.Record); ok && r.ID == fail {
		return errUnavailable
	}
	return d.Client.Save(ctx, obj, opts...)
}

func TestCascadeEndCompletesInterruptedCascade(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	op := queueOn(t, s, c.grandchild.ID)
	attempt := claim(t, s, op)
	failing := &failRecordSaveDB{Client: s.db, fail: c.child.ID}
	s.db = failing

	etag, err := s.EndRecord(t.Context(), c.root.ID, etagOf(t, s, c.root.ID), model.RecordRevoked)
	require.Error(t, err)
	require.NotEmpty(t, etag, "the record ends even when its cascade fails")
	require.Equal(t, model.RecordActive, recordStatus(t, s, c.child.ID))

	// Readers never depend on the cascade having finished.
	_, err = s.ExtendLease(t.Context(), op, worker, attempt, time.Minute)
	require.ErrorIs(t, err, ErrNotActive)
	requireCode(t, holderCheck(t, s, s.now, worker, op, attempt), v1.CodeExecutionRecordNotActive)

	failing.mu.Lock()
	failing.fail = ""
	failing.mu.Unlock()
	require.NoError(t, s.CascadeEnd(t.Context(), c.root.ID))
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, c.child.ID))
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, c.grandchild.ID))
	require.Equal(t, model.OperationCancelled, stored(t, s, op).Operation.Status)
	require.NoError(t, s.CascadeEnd(t.Context(), c.root.ID), "the cascade is idempotent")
	require.NoError(t, s.CascadeEnd(t.Context(), c.grandchild.ID))
}

func TestCascadeEndFromDescendant(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	endDirectly(t, s, c.root.ID, model.RecordClosed)
	// Starting at a still-active descendant ends it with the ancestor's status.
	require.NoError(t, s.CascadeEnd(t.Context(), c.child.ID))
	require.Equal(t, model.RecordClosed, recordStatus(t, s, c.child.ID))
	require.Equal(t, model.RecordClosed, recordStatus(t, s, c.grandchild.ID))

	s, now := fixture(t)
	c = createChain(t, s)
	require.ErrorIs(t, s.CascadeEnd(t.Context(), c.child.ID), &database.ErrInvalid{}, "an effectively active record is not ended")
	require.Equal(t, model.RecordActive, recordStatus(t, s, c.child.ID))
	*now = c.root.ExpiresAt
	require.NoError(t, s.CascadeEnd(t.Context(), c.root.ID), "an unmaterialized expiry cascades")
	require.Equal(t, model.RecordExpired, recordStatus(t, s, c.root.ID))
	require.Equal(t, model.RecordExpired, recordStatus(t, s, c.grandchild.ID))
}

func TestCascadeEndWithMissingParentRevokes(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	key, err := model.RecordKey(c.root.ID)
	require.NoError(t, err)
	require.NoError(t, s.db.Delete(t.Context(), key))
	require.NoError(t, s.CascadeEnd(t.Context(), c.child.ID))
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, c.child.ID))
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, c.grandchild.ID))
}

func TestCascadeStopsAtStatusOfExpiredDescendant(t *testing.T) {
	s, now := fixture(t)
	root, etag, err := s.CreateRecord(t.Context(), boundedApproval(), time.Time{})
	require.NoError(t, err)
	short, _, err := s.CreateNestedRecord(t.Context(), root.ID, etag, childApproval(root), now.Add(time.Minute))
	require.NoError(t, err)
	*now = now.Add(time.Hour)
	_, err = s.EndRecord(t.Context(), root.ID, etagOf(t, s, root.ID), model.RecordRevoked)
	require.NoError(t, err)
	r, _, err := s.GetRecord(t.Context(), short.ID)
	require.NoError(t, err)
	require.Equal(t, model.RecordExpired, r.Status, "a descendant past its expiry ends expired")
	require.Equal(t, short.ExpiresAt, *r.EndedAt)
}

func TestNestedRecordHolderWrites(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	op := queueOn(t, s, c.grandchild.ID)
	attempt := claim(t, s, op)
	require.NoError(t, holderCheck(t, s, s.now, worker, op, attempt))
	_, err := s.ExtendLease(t.Context(), op, worker, attempt, time.Minute)
	require.NoError(t, err)
	second := queueOn(t, s, c.grandchild.ID)
	secondAttempt := claim(t, s, second)
	queued := queueOn(t, s, c.grandchild.ID)
	transition := queueOn(t, s, c.child.ID)

	// End an ancestor without its cascade: every later step is still denied.
	endDirectly(t, s, c.root.ID, model.RecordRevoked)
	_, err = s.ClaimOperation(t.Context(), queued, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrNotActive)
	require.ErrorIs(t, err, model.ErrParentNotActive)
	_, err = s.ExtendLease(t.Context(), op, worker, attempt, time.Minute)
	require.ErrorIs(t, err, ErrNotActive)
	_, err = s.CompleteOperation(t.Context(), op, worker, attempt, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, ErrNotActive)
	requireCode(t, holderCheck(t, s, s.now, worker, op, attempt), v1.CodeExecutionRecordNotActive)
	_, _, err = s.CreateOperation(t.Context(), c.grandchild.ID, etagOf(t, s, c.grandchild.ID), operation())
	require.ErrorIs(t, err, ErrNotActive)
	read := stored(t, s, transition)
	_, err = s.TransitionOperation(t.Context(), transition.RecordID, transition.OperationID, read.ETag, model.OperationCancelled, nil)
	require.ErrorIs(t, err, ErrNotActive)
	require.NoError(t, s.ReleaseLease(t.Context(), second, worker, secondAttempt), "a holder can always give up")
	require.NoError(t, s.CancelOpenOperations(t.Context(), c.grandchild.ID), "an effectively ended record's operations are cancelled")
	require.Equal(t, model.OperationCancelled, stored(t, s, op).Operation.Status)
}

func TestCancelOpenOperationsRejectsEffectivelyActiveNestedRecord(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	queueOn(t, s, c.grandchild.ID)
	require.ErrorIs(t, s.CancelOpenOperations(t.Context(), c.grandchild.ID), &database.ErrInvalid{})
}

func TestCleanupRecoversInterruptedCascade(t *testing.T) {
	s, now := fixture(t)
	c := createChain(t, s)
	live := createChain(t, s)
	liveOp := queueOn(t, s, live.grandchild.ID)
	op := queueOn(t, s, c.grandchild.ID)
	claim(t, s, op)
	rootOp := queueOn(t, s, c.root.ID)
	endDirectly(t, s, c.root.ID, model.RecordClosed)

	require.NoError(t, s.Cleanup(t.Context()))
	require.Equal(t, model.RecordClosed, recordStatus(t, s, c.child.ID))
	require.Equal(t, model.RecordClosed, recordStatus(t, s, c.grandchild.ID))
	require.Equal(t, model.OperationCancelled, stored(t, s, op).Operation.Status)
	require.Equal(t, model.OperationCancelled, stored(t, s, rootOp).Operation.Status)
	require.Equal(t, model.RecordActive, recordStatus(t, s, live.grandchild.ID), "effectively active nested records are untouched")
	require.Equal(t, model.OperationQueued, stored(t, s, liveOp).Operation.Status)

	*now = now.Add(Retention)
	require.NoError(t, s.Cleanup(t.Context()))
	for _, id := range []string{c.root.ID, c.child.ID, c.grandchild.ID} {
		_, _, err := s.GetRecord(t.Context(), id)
		require.ErrorIs(t, err, &database.ErrNotFound{})
	}
	_, err := s.GetOperation(t.Context(), op.RecordID, op.OperationID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	require.Equal(t, model.RecordActive, recordStatus(t, s, live.grandchild.ID))
}

func TestCleanupPreservesNearestAndConcurrentTerminalStatus(t *testing.T) {
	for _, concurrentEnd := range []bool{false, true} {
		name := "nearest ended ancestor"
		if concurrentEnd {
			name = "concurrent terminal write"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := fixture(t)
			c := createChain(t, s)
			op := queueOn(t, s, c.grandchild.ID)
			endDirectly(t, s, c.child.ID, model.RecordClosed)
			endDirectly(t, s, c.root.ID, model.RecordRevoked)
			want := model.RecordClosed
			if concurrentEnd {
				want = model.RecordRevoked
				hook := &saveHookDB{Client: s.db}
				s.db = hook
				hook.beforeSave = func(obj *database.Object) {
					key, err := model.RecordKey(c.grandchild.ID)
					require.NoError(t, err)
					require.Equal(t, key, obj.ID)
					endDirectly(t, s, c.grandchild.ID, model.RecordRevoked)
				}
			}
			require.NoError(t, s.Cleanup(t.Context()))
			require.Equal(t, model.RecordClosed, recordStatus(t, s, c.child.ID))
			require.Equal(t, want, recordStatus(t, s, c.grandchild.ID))
			require.Equal(t, model.OperationCancelled, stored(t, s, op).Operation.Status)
		})
	}
}

// TestCleanupNestedRecordAfterParentDeleted covers a nested record whose
// parent was deleted first, for example by an operator or a cleanup that ran
// before the cascade finished. The nested record is denied while it remains
// and is revoked, then deleted after its own retention.
func TestCleanupNestedRecordAfterParentDeleted(t *testing.T) {
	s, now := fixture(t)
	c := createChain(t, s)
	op := queueOn(t, s, c.child.ID)
	key, err := model.RecordKey(c.root.ID)
	require.NoError(t, err)
	require.NoError(t, s.db.Delete(t.Context(), key))
	_, err = s.ClaimOperation(t.Context(), op, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrNotActive)

	require.NoError(t, s.Cleanup(t.Context()))
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, c.child.ID))
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, c.grandchild.ID))
	require.Equal(t, model.OperationCancelled, stored(t, s, op).Operation.Status)
	*now = now.Add(Retention - time.Second)
	require.NoError(t, s.Cleanup(t.Context()))
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, c.child.ID))
	*now = now.Add(time.Second)
	require.NoError(t, s.Cleanup(t.Context()))
	_, _, err = s.GetRecord(t.Context(), c.child.ID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

// TestCleanupDeletesNestedRecordsByOwnRetention deletes a nested record by its
// own end time, independent of its parent's.
func TestCleanupDeletesNestedRecordsByOwnRetention(t *testing.T) {
	s, now := fixture(t)
	c := createChain(t, s)
	_, err := s.EndRecord(t.Context(), c.grandchild.ID, etagOf(t, s, c.grandchild.ID), model.RecordClosed)
	require.NoError(t, err)
	*now = now.Add(Retention)
	require.NoError(t, s.Cleanup(t.Context()))
	_, _, err = s.GetRecord(t.Context(), c.grandchild.ID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	require.Equal(t, model.RecordActive, recordStatus(t, s, c.child.ID))
}

// TestCascadeRacesNestedCreate runs a parent revocation concurrently with
// nested record and operation creation. Whatever interleaving occurs, no
// descendant grants anything after the revocation, and after one cleanup pass
// every descendant is ended and every operation final.
func TestCascadeRacesNestedCreate(t *testing.T) {
	const creators = 8
	for range 20 {
		s, now := fixture(t)
		root, rootETag, err := s.CreateRecord(t.Context(), boundedApproval(), time.Time{})
		require.NoError(t, err)
		child, childETag, err := s.CreateNestedRecord(t.Context(), root.ID, rootETag, childApproval(root), time.Time{})
		require.NoError(t, err)

		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			// The cascade may race a creator's own abandonment; a retry
			// completes it, and readers deny regardless.
			if _, err := s.EndRecord(t.Context(), root.ID, rootETag, model.RecordRevoked); err != nil {
				require.ErrorIs(t, err, &database.ErrConcurrency{})
			}
		})
		for i := range creators {
			wg.Go(func() {
				<-start
				if i%2 == 0 {
					_, _, _ = s.CreateNestedRecord(t.Context(), root.ID, rootETag, childApproval(root), time.Time{})
					return
				}
				_, _, _ = s.CreateNestedRecord(t.Context(), child.ID, childETag, childApproval(child), time.Time{})
				_, _, _ = s.CreateOperation(t.Context(), child.ID, childETag, operation())
			})
		}
		close(start)
		wg.Wait()

		require.Equal(t, model.RecordRevoked, recordStatus(t, s, root.ID))
		var records []*model.Record
		require.NoError(t, s.each(t.Context(), model.RecordType, func(obj database.Object) error {
			var r model.Record
			require.NoError(t, obj.As(&r))
			records = append(records, &r)
			return nil
		}))
		for _, r := range records {
			if r.ID == root.ID || !r.Active(*now) {
				continue
			}
			_, err := model.CheckAncestors(t.Context(), s, r, *now)
			require.ErrorIs(t, err, model.ErrParentNotActive, "an active descendant must be denied")
		}

		require.NoError(t, s.Cleanup(t.Context()))
		require.NoError(t, s.each(t.Context(), model.RecordType, func(obj database.Object) error {
			var r model.Record
			require.NoError(t, obj.As(&r))
			require.NotEqual(t, model.RecordActive, r.Status, "record %s", r.ID)
			return nil
		}))
		require.NoError(t, s.each(t.Context(), model.OperationType, func(obj database.Object) error {
			var op model.Operation
			require.NoError(t, obj.As(&op))
			require.True(t, op.Final(), "operation %s is %s", op.ID, op.Status)
			return nil
		}))
	}
}

func TestCascadeFailsClosedOnUnavailableStore(t *testing.T) {
	s, _ := fixture(t)
	c := createChain(t, s)
	endDirectly(t, s, c.root.ID, model.RecordRevoked)
	s.db = &cleanupFailureDB{Client: s.db, queryErr: errUnavailable}
	require.ErrorIs(t, s.CascadeEnd(t.Context(), c.root.ID), errUnavailable)
	require.ErrorIs(t, s.Cleanup(t.Context()), errUnavailable)
}

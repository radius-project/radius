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
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

const (
	deleteAction     = "Applications.Core/containers/delete"
	ownedWriteAction = "Applications.Core/containers/write"
	deleteRecord     = "00000000-0000-0000-0000-00000000000c"
	boundedRecord    = "00000000-0000-0000-0000-00000000000d"
	deleteOperation  = "00000000-0000-0000-0000-0000000000c1"
	writeOperation   = "00000000-0000-0000-0000-0000000000c2"
	boundedOperation = "00000000-0000-0000-0000-0000000000d1"
)

// saveOutput stores o as a confirmed inventory entry and activates the first
// enforce epoch, so an owner from testOutput is deletable.
func saveOutput(t *testing.T, db database.Client, o OwnedOutput) {
	t.Helper()
	_, err := ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	saveEntry(t, db, InventoryEntry{ID: o.ID, ResourceID: o.ResourceID, Owned: &o})
}

func saveEntry(t *testing.T, db database.Client, e InventoryEntry) {
	t.Helper()
	key, err := OwnedOutputKey(e.ResourceID)
	require.NoError(t, err)
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: e}))
}

func testInventoryHolder() *InventoryHolder {
	return &InventoryHolder{RecordID: uuid.NewString(), OperationID: uuid.NewString(), AttemptID: uuid.NewString(),
		Generation: 1, Component: "applications-rp.radius-system.svc"}
}

func testPending() *PendingCreate {
	return &PendingCreate{ID: uuid.NewString(), InventoryHolder: *testInventoryHolder(), PreparedAt: time.Unix(2, 0).UTC()}
}

type failingInventory struct{}

func (failingInventory) GetOwnedOutput(context.Context, string) (*OwnedOutput, string, error) {
	return nil, "", errors.New("inventory unavailable")
}

func TestWithinBounds(t *testing.T) {
	t.Parallel()
	a := Approval{
		Actions: []string{"a/write", "a/delete"}, Targets: []string{"/x", "/y"},
		Bounds: []ActionTarget{{Action: "a/write", Target: "/x"}, {Action: "a/delete", Target: "/y"}},
	}
	require.True(t, WithinBounds(a, "a/write", "/x"))
	require.True(t, WithinBounds(a, "A/Write", "/X"), "resource IDs and permissions compare case-insensitively")
	require.True(t, WithinBounds(a, "a/delete", "/y"))
	require.False(t, WithinBounds(a, "a/write", "/y"), "never the Cartesian product of actions and targets")
	require.False(t, WithinBounds(a, "a/delete", "/x"))
	require.False(t, WithinBounds(a, "a/read", "/x"))
	require.False(t, WithinBounds(a, "a/write", "/x/child"), "no descendant access")
	require.False(t, WithinBounds(Approval{Actions: a.Actions, Targets: a.Targets}, "a/write", "/x"), "a record without pairs approves nothing")

	inconsistent := a
	inconsistent.Targets = []string{"/y"}
	require.False(t, WithinBounds(inconsistent, "a/write", "/x"), "a pair must also be in actions and targets")
}

func TestCheckWorkScope(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	inv := NewInventoryReader(db)
	approval := deleteOnly()

	require.ErrorIs(t, CheckWorkScope(t.Context(), inv, approval, deleteAction, testOwned), ErrOutsideBounds, "no inventory entry")

	saveOutput(t, db, testOutput())
	require.NoError(t, CheckWorkScope(t.Context(), inv, approval, deleteAction, testOwned))
	require.NoError(t, CheckWorkScope(t.Context(), inv, approval, strings.ToUpper(deleteAction), strings.ToUpper(testOwned)),
		"the inventory lookup uses the canonical lowercase ID")

	for name, tc := range map[string]struct{ action, target string }{
		"write on an owned output":  {ownedWriteAction, testOwned},
		"read on an owned output":   {"Applications.Core/containers/read", testOwned},
		"delete outside the bounds": {deleteAction, testOwned + "2"},
	} {
		require.ErrorIs(t, CheckWorkScope(t.Context(), inv, approval, tc.action, tc.target), ErrOutsideBounds, name)
	}

	// The bounds are not authority on their own: the entry must still name
	// this record's source.
	replaced := testOutput()
	replaced.Origin.Source.UID = uuid.NewString()
	saveOutput(t, db, replaced)
	require.ErrorIs(t, CheckWorkScope(t.Context(), inv, approval, deleteAction, testOwned), ErrOutsideBounds, "entry from another source")

	// A create in flight at the ID supersedes the entry, even while the prior
	// owner is kept for a possible restore.
	prior := testOutput()
	saveEntry(t, db, InventoryEntry{ID: prior.ID, ResourceID: testOwned, Owned: &prior, Pending: testPending()})
	require.ErrorIs(t, CheckWorkScope(t.Context(), inv, approval, deleteAction, testOwned), ErrOutsideBounds, "pending create")
	saveEntry(t, db, InventoryEntry{ID: prior.ID, ResourceID: testOwned, Pending: testPending()})
	require.ErrorIs(t, CheckWorkScope(t.Context(), inv, approval, deleteAction, testOwned), ErrOutsideBounds, "contested pending create")

	malformed := testOutput()
	malformed.Evidence.AttemptID = ""
	saveOutput(t, db, malformed)
	require.ErrorIs(t, CheckWorkScope(t.Context(), inv, approval, deleteAction, testOwned), ErrOutsideBounds, "malformed entry")

	err := CheckWorkScope(t.Context(), failingInventory{}, approval, deleteAction, testOwned)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrOutsideBounds, "a read failure is unavailability, not a scope decision")
	err = CheckWorkScope(t.Context(), nil, approval, deleteAction, testOwned)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrOutsideBounds)

	malformedRecord := approval
	malformedRecord.Provenance = nil
	require.ErrorIs(t, CheckWorkScope(t.Context(), inv, malformedRecord, deleteAction, testOwned), ErrOutsideBounds)

	bounded := Approval{Actions: []string{ownedWriteAction}, Targets: []string{testOwned},
		Bounds: []ActionTarget{{Action: ownedWriteAction, Target: testOwned}}}
	require.NoError(t, CheckWorkScope(t.Context(), nil, bounded, ownedWriteAction, testOwned), "records that are not delete-only need no inventory")
	require.ErrorIs(t, CheckWorkScope(t.Context(), nil, bounded, deleteAction, testOwned), ErrOutsideBounds)
	require.ErrorIs(t, CheckWorkScope(t.Context(), nil, Approval{}, ownedWriteAction, testOwned), ErrOutsideBounds,
		"stored records without pairs approve nothing")
	require.ErrorIs(t, CheckReplayScope(Approval{}, ownedWriteAction, testOwned), ErrOutsideBounds,
		"stored records without pairs replay nothing")
}

func TestWithinBoundsCanonicalID(t *testing.T) {
	t.Parallel()
	target := testOwned + "s"
	distinct := testOwned + "\u017f"
	action := ownedWriteAction + "s"
	distinctAction := ownedWriteAction + "\u017f"
	for name, tc := range map[string]struct {
		actionSummary string
		actionPair    string
		actionRequest string
		targetSummary string
		targetPair    string
		targetRequest string
		allowed       bool
	}{
		"ASCII case": {
			strings.ToUpper(action), strings.ToUpper(action), action,
			strings.ToUpper(target), strings.ToUpper(target), target, true,
		},
		"Kelvin canonical equivalent": {
			action + "\u212a", action + "\u212a", action + "k",
			target + "\u212a", target + "\u212a", target + "k", true,
		},
		"distinct action summary": {
			distinctAction, action, action, target, target, target, false,
		},
		"distinct action pair": {
			action, distinctAction, action, target, target, target, false,
		},
		"distinct target summary": {
			action, action, action, distinct, target, target, false,
		},
		"distinct target pair": {
			action, action, action, target, distinct, target, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			approval := Approval{Actions: []string{tc.actionSummary}, Targets: []string{tc.targetSummary},
				Bounds: []ActionTarget{{Action: tc.actionPair, Target: tc.targetPair}}}
			require.Equal(t, tc.allowed, WithinBounds(approval, tc.actionRequest, tc.targetRequest))
		})
	}
}

func TestCheckReplayScope(t *testing.T) {
	a := deleteOnly()
	require.NoError(t, CheckReplayScope(a, deleteAction, testOwned))
	for _, check := range []struct{ action, target string }{
		{ownedWriteAction, testOwned},
		{deleteAction, testOwned + "2"},
	} {
		require.ErrorIs(t, CheckReplayScope(a, check.action, check.target), ErrOutsideBounds)
	}
	a.Provenance = nil
	require.ErrorIs(t, CheckReplayScope(a, deleteAction, testOwned), ErrOutsideBounds)
}

// deleteOnlyFixture stores an active delete-only record with a running
// delete and a running write, both leased to rpComponent.
func deleteOnlyFixture(t *testing.T) *fixture {
	f := newFixture(t)
	f.saveRecord(t, Record{ID: deleteRecord, Status: RecordActive, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour), Approval: deleteOnly()})
	f.saveWork(t, deleteRecord, deleteOperation, deleteWork())
	f.saveWork(t, deleteRecord, writeOperation, ownedWrite())
	return f
}

func deleteWork() RoutedWork {
	return RoutedWork{ResourceID: testOwned, Action: deleteAction,
		Input: Input{Method: http.MethodDelete, Path: testOwned, APIVersion: "2023-10-01-preview"}}
}

func ownedWrite() RoutedWork {
	return RoutedWork{ResourceID: testOwned, Action: ownedWriteAction,
		Input: Input{Method: http.MethodPut, Path: testOwned, APIVersion: "2023-10-01-preview", Body: []byte(approvedBody)}}
}

func (f *fixture) saveWork(t *testing.T, recordID, id string, w RoutedWork) {
	t.Helper()
	approval, err := BindInput(w.ResourceID, w.Action, rpComponent, w.Input)
	require.NoError(t, err)
	f.save(t, Operation{ID: id, RecordID: recordID, AsyncOperationID: asyncID(id), Approval: approval, CreatedAt: f.now,
		Status: OperationRunning,
		Lease:  &Lease{Holder: rpComponent, AttemptID: holder.ID, Generation: holder.Generation, ExpiresAt: f.now.Add(10 * time.Minute), ProofDigest: holder.ProofDigest()}})
}

// readerOnly hides the inventory, as a host that wired only Reader would.
type readerOnly struct{ Reader }

func TestVerifyDeleteOnlyRecord(t *testing.T) {
	t.Parallel()
	deleteEnvelope := Envelope{RecordID: deleteRecord, OperationID: deleteOperation}
	writeEnvelope := Envelope{RecordID: deleteRecord, OperationID: writeOperation}

	t.Run("delete of a current owned output", func(t *testing.T) {
		f := deleteOnlyFixture(t)
		saveOutput(t, f.db, testOutput())
		for name, verify := range f.modes(t) {
			read, err := verify(t.Context(), deleteEnvelope, deleteWork())
			require.NoError(t, err, name)
			require.Equal(t, deleteOperation, read.Operation.ID, name)
		}
	})
	t.Run("stored write is never admitted", func(t *testing.T) {
		f := deleteOnlyFixture(t)
		saveOutput(t, f.db, testOutput())
		for name, verify := range f.modes(t) {
			_, err := verify(t.Context(), writeEnvelope, ownedWrite())
			requireDenied(t, err, v1.CodeGrantScopeExceeded)
			require.ErrorIs(t, err, ErrOutsideBounds, name)
		}
	})
	t.Run("delete without an inventory entry", func(t *testing.T) {
		f := deleteOnlyFixture(t)
		for _, verify := range f.modes(t) {
			_, err := verify(t.Context(), deleteEnvelope, deleteWork())
			requireDenied(t, err, v1.CodeGrantScopeExceeded)
		}
	})
	t.Run("delete after the entry moved to another source", func(t *testing.T) {
		f := deleteOnlyFixture(t)
		replaced := testOutput()
		replaced.Origin.Source.UID = uuid.NewString()
		saveOutput(t, f.db, replaced)
		for _, verify := range f.modes(t) {
			_, err := verify(t.Context(), deleteEnvelope, deleteWork())
			requireDenied(t, err, v1.CodeGrantScopeExceeded)
		}
	})
	t.Run("delete while a create is pending at the ID", func(t *testing.T) {
		f := deleteOnlyFixture(t)
		prior := testOutput()
		saveEntry(t, f.db, InventoryEntry{ID: prior.ID, ResourceID: testOwned, Owned: &prior, Pending: testPending()})
		for _, verify := range f.modes(t) {
			_, err := verify(t.Context(), deleteEnvelope, deleteWork())
			requireDenied(t, err, v1.CodeGrantScopeExceeded)
		}
	})
	t.Run("reader without an inventory fails closed", func(t *testing.T) {
		f := deleteOnlyFixture(t)
		saveOutput(t, f.db, testOutput())
		v, err := NewAssignedCallerVerifier(readerOnly{NewReader(f.db)}, identity{rpComponent, true}, f.clock)
		require.NoError(t, err)
		_, err = v.VerifyAssignedCaller(t.Context(), deleteEnvelope, holder, deleteWork())
		requireDenied(t, err, v1.CodeAuthorizationUnavailable)

		// Records that are not delete-only never need the inventory.
		_, err = v.VerifyAssignedCaller(t.Context(), Envelope{RecordID: recordA, OperationID: operation1}, holder, work(approvedBody))
		require.NoError(t, err)
	})
}

func TestVerifyRejectsOperationOutsideRecordBounds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		approved string
		target   string
		allowed  bool
	}{
		"different resource": {strings.Replace(testPath, "frontend", "backend", 1), testPath, false},
		"Unicode fold":       {testPath + "\u017f", testPath + "s", false},
		"ASCII case":         {strings.ToUpper(testPath), testPath, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.saveRecord(t, Record{ID: boundedRecord, Status: RecordActive, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour),
				Approval: Approval{Subject: "user", Submitter: ucpComponent, Application: "/app", Environment: "/env",
					TemplateDigest: "sha256:approved", Actions: []string{writeAction}, Targets: []string{tc.approved},
					Bounds: []ActionTarget{{Action: writeAction, Target: tc.approved}},
					Routes: []ActionTarget{{Action: writeAction, Target: tc.approved}}}})
			w := work(approvedBody)
			w.ResourceID, w.Input.Path = tc.target, tc.target
			f.saveWork(t, boundedRecord, boundedOperation, w)
			for mode, verify := range f.modes(t) {
				_, err := verify(t.Context(), Envelope{RecordID: boundedRecord, OperationID: boundedOperation}, w)
				if tc.allowed {
					require.NoError(t, err, mode)
				} else {
					requireDenied(t, err, v1.CodeGrantScopeExceeded)
					require.ErrorIs(t, err, ErrOutsideBounds, mode)
				}
			}
		})
	}
}

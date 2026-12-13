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
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

func TestReaderIdentifiers(t *testing.T) {
	db := inmemory.NewClient()
	r := NewReader(db)
	recordID := "00000000-0000-0000-0000-000000000001"
	otherID := "00000000-0000-0000-0000-000000000002"
	opID := "00000000-0000-0000-0000-000000000003"
	recordKey, err := RecordKey(recordID)
	require.NoError(t, err)
	opKey, err := OperationKey(opID)
	require.NoError(t, err)
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
		Data: Record{ID: recordID, Status: RecordActive, ExpiresAt: time.Now().Add(time.Hour)}}))
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey},
		Data: Operation{ID: opID, RecordID: recordID, AsyncOperationID: asyncID(opID), Origin: templateOrigin, Status: OperationQueued}}))
	_, err = r.GetOperation(t.Context(), recordID, opID)
	require.NoError(t, err)
	_, err = r.GetOperation(t.Context(), otherID, opID)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	_, _, err = r.GetRecord(t.Context(), otherID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	for _, id := range []string{"", "../escape", "/planes/radius/local", "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA"} {
		_, _, err := r.GetRecord(t.Context(), id)
		require.ErrorIs(t, err, &database.ErrInvalid{})
		_, err = r.GetOperation(t.Context(), recordID, id)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	}
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey},
		Data: Operation{ID: opID, RecordID: recordID, AsyncOperationID: asyncID(opID), Origin: templateOrigin, Status: "unknown"}}))
	_, err = r.GetOperation(t.Context(), recordID, opID)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	for _, status := range []RecordStatus{"unknown", RecordClosed, RecordRevoked, RecordExpired} {
		require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
			Data: Record{ID: recordID, Status: status, ExpiresAt: time.Now().Add(time.Hour)}}))
		_, _, err = r.GetRecord(t.Context(), recordID)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	}
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
		Data: Record{ID: recordID, Status: RecordActive, ExpiresAt: time.Now().Add(time.Hour), Approval: Approval{RootInputHash: "unbound"}}}))
	_, _, err = r.GetRecord(t.Context(), recordID)
	require.ErrorIs(t, err, &database.ErrInvalid{}, "only a policy-bound root record pins a root input")
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey}, Data: "malformed"}))
	_, _, err = r.GetRecord(t.Context(), recordID)
	require.Error(t, err)
	_, err = r.GetOperation(t.Context(), recordID, opID)
	require.Error(t, err)
}

type unavailableDB struct{ database.Client }

var errUnavailable = errors.New("backend unavailable")

func (unavailableDB) Get(context.Context, string, ...database.GetOptions) (*database.Object, error) {
	return nil, errUnavailable
}

func TestReaderDoesNotConvertUnavailableToMissing(t *testing.T) {
	r := NewReader(unavailableDB{})
	id := "00000000-0000-0000-0000-000000000001"
	_, _, err := r.GetRecord(t.Context(), id)
	require.ErrorIs(t, err, errUnavailable)
	require.NotErrorIs(t, err, &database.ErrNotFound{})
	_, err = r.GetOperation(t.Context(), id, id)
	require.ErrorIs(t, err, errUnavailable)
}

func TestReaderStoredResults(t *testing.T) {
	db := inmemory.NewClient()
	r := NewReader(db)
	recordID := "00000000-0000-0000-0000-000000000001"
	opID := "00000000-0000-0000-0000-000000000002"
	recordKey, err := RecordKey(recordID)
	require.NoError(t, err)
	opKey, err := OperationKey(opID)
	require.NoError(t, err)
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
		Data: Record{ID: recordID, Status: RecordActive, ExpiresAt: time.Now().Add(time.Hour)}}))
	for _, result := range []string{"", "null", `"text"`, "1700000000000000001", `{"broken":`} {
		t.Run(result, func(t *testing.T) {
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey},
				Data: StoredOperation{Operation: Operation{ID: opID, RecordID: recordID, AsyncOperationID: asyncID(opID), Origin: templateOrigin, Status: OperationSucceeded}, Result: result}}))
			read, err := r.GetOperation(t.Context(), recordID, opID)
			if result == `{"broken":` {
				require.ErrorIs(t, err, &database.ErrInvalid{})
				require.Nil(t, read)
				return
			}
			require.NoError(t, err)
			require.Equal(t, result, string(read.Operation.Result))
		})
	}
}

func TestReaderBindsFinishedDeleteToOperation(t *testing.T) {
	now := time.Now().UTC()
	for name, mutate := range map[string]func(*Operation){
		"valid":            func(*Operation) {},
		"another record":   func(o *Operation) { o.FinishedDelete.Holder.RecordID = recordB },
		"another op":       func(o *Operation) { o.FinishedDelete.Holder.OperationID = operation2 },
		"another attempt":  func(o *Operation) { o.FinishedDelete.Holder.AttemptID = operation2 },
		"stale generation": func(o *Operation) { o.FinishedDelete.Holder.Generation++ },
		"no holder":        func(o *Operation) { o.FinishedDelete.Holder = nil },
		"another holder":   func(o *Operation) { o.FinishedDelete.Holder.Component = otherComponent },
		"no token":         func(o *Operation) { o.FinishedDelete.ID = "" },
		"not a delete":     func(o *Operation) { o.Approval.Action = "Applications.Core/containers/write" },
	} {
		t.Run(name, func(t *testing.T) {
			op := Operation{ID: operation1, RecordID: recordA, AsyncOperationID: asyncID(operation1), Origin: templateOrigin, Status: OperationRunning,
				Approval: OperationApproval{AssignedComponent: rpComponent, Action: "Applications.Core/containers/delete"},
				Lease:    &Lease{Holder: rpComponent, AttemptID: attempt1, Generation: 1, ExpiresAt: now.Add(time.Minute), ProofDigest: holder.ProofDigest()},
				FinishedDelete: &PendingDelete{ID: operation2, PreparedAt: now,
					Holder: &InventoryHolder{RecordID: recordA, OperationID: operation1, Component: rpComponent, AttemptID: attempt1, Generation: 1}}}
			mutate(&op)
			db := inmemory.NewClient()
			recordKey, err := RecordKey(recordA)
			require.NoError(t, err)
			opKey, err := OperationKey(operation1)
			require.NoError(t, err)
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
				Data: Record{ID: recordA, Status: RecordActive, ExpiresAt: now.Add(time.Hour)}}))
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey}, Data: op}))
			_, err = NewReader(db).GetOperation(t.Context(), recordA, operation1)
			if name == "valid" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, &database.ErrInvalid{})
			}
		})
	}
}

func TestReaderValidatesStoredLeaseAndAsyncOperationID(t *testing.T) {
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	valid := func() *Lease {
		return &Lease{Holder: rpComponent, AttemptID: attempt1, Generation: 1, ExpiresAt: now.Add(time.Minute), ProofDigest: holder.ProofDigest()}
	}
	base := func(status OperationStatus, lease *Lease) Operation {
		return Operation{ID: operation1, RecordID: recordA, AsyncOperationID: asyncID(operation1), Origin: templateOrigin,
			Approval: OperationApproval{AssignedComponent: rpComponent}, CreatedAt: now, Status: status, Lease: lease}
	}
	with := func(mutate func(*Lease)) *Lease {
		l := valid()
		mutate(l)
		return l
	}
	cases := map[string]struct {
		op Operation
		ok bool
	}{
		"queued without lease":            {base(OperationQueued, nil), true},
		"running with lease":              {base(OperationRunning, valid()), true},
		"expired lease is still readable": {base(OperationRunning, with(func(l *Lease) { l.ExpiresAt = now.Add(-time.Hour) })), true},
		"succeeded with lease":            {base(OperationSucceeded, valid()), true},
		"cancelled without lease":         {base(OperationCancelled, nil), true},
		"missing async operation ID": {func() Operation {
			op := base(OperationQueued, nil)
			op.AsyncOperationID = ""
			return op
		}(), false},
		"noncanonical async operation ID": {func() Operation {
			op := base(OperationQueued, nil)
			op.AsyncOperationID = "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA"
			return op
		}(), false},
		"queued with released lease": {base(OperationQueued, with(func(l *Lease) { l.ExpiresAt = now })), true},
		"queued with invalid lease":  {base(OperationQueued, with(func(l *Lease) { l.Generation = 0 })), false},
		"running without lease":      {base(OperationRunning, nil), false},
		"holder is not assigned":     {base(OperationRunning, with(func(l *Lease) { l.Holder = otherComponent })), false},
		"noncanonical holder":        {base(OperationRunning, with(func(l *Lease) { l.Holder = "Applications-RP" })), false},
		"zero generation":            {base(OperationRunning, with(func(l *Lease) { l.Generation = 0 })), false},
		"missing proof digest":       {base(OperationRunning, with(func(l *Lease) { l.ProofDigest = "" })), false},
		"invalid proof digest":       {base(OperationRunning, with(func(l *Lease) { l.ProofDigest = "malformed" })), false},
		"missing attempt ID":         {base(OperationRunning, with(func(l *Lease) { l.AttemptID = "" })), false},
		"noncanonical attempt ID":    {base(OperationRunning, with(func(l *Lease) { l.AttemptID = "attempt-1" })), false},
		"zero lease expiry":          {base(OperationRunning, with(func(l *Lease) { l.ExpiresAt = time.Time{} })), false},
		"final with invalid lease":   {base(OperationFailed, with(func(l *Lease) { l.Generation = 0 })), false},
		"child of another operation": {func() Operation {
			op := base(OperationQueued, nil)
			op.ParentOperationID = operation2
			return op
		}(), true},
		"child of itself": {func() Operation {
			op := base(OperationQueued, nil)
			op.ParentOperationID = operation1
			return op
		}(), false},
		"noncanonical parent operation ID": {func() Operation {
			op := base(OperationQueued, nil)
			op.ParentOperationID = "AAAAAAAA-AAAA-AAAA-AAAA-AAAAAAAAAAAA"
			return op
		}(), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			db := inmemory.NewClient()
			recordKey, err := RecordKey(recordA)
			require.NoError(t, err)
			opKey, err := OperationKey(operation1)
			require.NoError(t, err)
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
				Data: Record{ID: recordA, Status: RecordActive, ExpiresAt: now.Add(time.Hour)}}))
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey}, Data: tc.op}))
			_, err = NewReader(db).GetOperation(t.Context(), recordA, operation1)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, &database.ErrInvalid{})
		})
	}
}

var templateOrigin = OperationOrigin{Kind: OriginTemplate}

// TestReaderBindsOperationOriginToRecord shows a stored origin must be complete
// and equal the origin UCP derives from the owning record's approval, so a
// tampered, legacy or cross-record origin is never returned.
func TestReaderBindsOperationOriginToRecord(t *testing.T) {
	pinned := &RecipeReference{Reference: "registry/recipe@sha256:pinned"}
	recipe := OperationOrigin{Kind: OriginRecipe, Recipe: &RecipeReference{Reference: pinned.Reference}}
	cases := map[string]struct {
		record *RecipeReference
		origin OperationOrigin
		ok     bool
	}{
		"template record and origin":          {nil, templateOrigin, true},
		"recipe record and origin":            {pinned, recipe, true},
		"missing origin":                      {nil, OperationOrigin{}, false},
		"unknown kind":                        {nil, OperationOrigin{Kind: "script"}, false},
		"template origin with recipe":         {nil, OperationOrigin{Kind: OriginTemplate, Recipe: pinned}, false},
		"recipe origin without recipe":        {pinned, OperationOrigin{Kind: OriginRecipe}, false},
		"recipe origin with empty reference":  {pinned, OperationOrigin{Kind: OriginRecipe, Recipe: &RecipeReference{}}, false},
		"template origin under recipe record": {pinned, templateOrigin, false},
		"recipe origin under template record": {nil, recipe, false},
		"other recipe": {pinned, OperationOrigin{Kind: OriginRecipe,
			Recipe: &RecipeReference{Reference: pinned.Reference, Version: "2"}}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			db := inmemory.NewClient()
			recordKey, err := RecordKey(recordA)
			require.NoError(t, err)
			opKey, err := OperationKey(operation1)
			require.NoError(t, err)
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: recordKey},
				Data: Record{ID: recordA, Status: RecordActive, ExpiresAt: time.Now().Add(time.Hour), Approval: Approval{Recipe: tc.record}}}))
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey},
				Data: Operation{ID: operation1, RecordID: recordA, AsyncOperationID: asyncID(operation1), Origin: tc.origin, Status: OperationQueued}}))
			read, err := NewReader(db).GetOperation(t.Context(), recordA, operation1)
			if !tc.ok {
				require.ErrorIs(t, err, &database.ErrInvalid{})
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.origin, read.Operation.Origin)
		})
	}
}

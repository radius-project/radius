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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

func TestInventoryEntryValidate(t *testing.T) {
	t.Parallel()
	owned := testOutput()
	valid := map[string]InventoryEntry{
		"owned":              {ID: owned.ID, ResourceID: testOwned, Owned: &owned},
		"pending":            {ID: owned.ID, ResourceID: testOwned, Pending: testPending()},
		"pending restorable": {ID: owned.ID, ResourceID: testOwned, Owned: &owned, Pending: testPending()},
		"delete pending": {ID: owned.ID, ResourceID: testOwned,
			PendingDelete: &PendingDelete{ID: uuid.NewString(), PreparedAt: time.Now()}},
		"delete restorable": {ID: owned.ID, ResourceID: testOwned, Owned: &owned,
			PendingDelete: &PendingDelete{ID: uuid.NewString(), PreparedAt: time.Now(), Holder: testInventoryHolder()}},
	}
	for name, e := range valid {
		require.NoError(t, e.Validate(), name)
	}
	require.True(t, valid["owned"].Deletable())
	require.False(t, valid["pending"].Deletable())
	require.False(t, valid["pending restorable"].Deletable(), "a superseded owner is never deletable")
	require.False(t, valid["delete restorable"].Deletable())

	elsewhere := testOutput()
	elsewhere.ResourceID = testOwned + "2"
	elsewhere.ID = OwnedOutputID(elsewhere.ResourceID)
	badOwned := testOutput()
	badOwned.Subject = ""
	for name, change := range map[string]func(*InventoryEntry){
		"empty":                  func(e *InventoryEntry) { e.Owned, e.Pending = nil, nil },
		"mismatched ID":          func(e *InventoryEntry) { e.ID = uuid.NewString() },
		"uppercase resource":     func(e *InventoryEntry) { e.ResourceID = "/Planes" },
		"owner of another ID":    func(e *InventoryEntry) { e.Owned = &elsewhere },
		"malformed owner":        func(e *InventoryEntry) { e.Owned = &badOwned },
		"pending without record": func(e *InventoryEntry) { e.Pending.RecordID = "" },
		"pending without attempt": func(e *InventoryEntry) {
			e.Pending.AttemptID = "not-a-uuid"
		},
		"pending generation zero":    func(e *InventoryEntry) { e.Pending.Generation = 0 },
		"pending noncanonical actor": func(e *InventoryEntry) { e.Pending.Component = "Writer" },
		"pending without time":       func(e *InventoryEntry) { e.Pending.PreparedAt = time.Time{} },
		"pending without preparation ID": func(e *InventoryEntry) {
			e.Pending.ID = ""
		},
		"pending invalid preparation ID": func(e *InventoryEntry) {
			e.Pending.ID = "not-a-uuid"
		},
		"two pending mutations": func(e *InventoryEntry) {
			e.PendingDelete = &PendingDelete{ID: uuid.NewString(), PreparedAt: time.Now()}
		},
		"delete without token": func(e *InventoryEntry) {
			e.Pending = nil
			e.PendingDelete = &PendingDelete{PreparedAt: time.Now()}
		},
		"delete without time": func(e *InventoryEntry) {
			e.Pending = nil
			e.PendingDelete = &PendingDelete{ID: uuid.NewString()}
		},
		"delete invalid holder": func(e *InventoryEntry) {
			e.Pending = nil
			e.PendingDelete = &PendingDelete{ID: uuid.NewString(), PreparedAt: time.Now(), Holder: &InventoryHolder{}}
		},
	} {
		o := testOutput()
		e := InventoryEntry{ID: o.ID, ResourceID: testOwned, Owned: &o, Pending: testPending()}
		change(&e)
		require.ErrorIs(t, e.Validate(), &database.ErrInvalid{}, name)
	}
}

func TestInventoryReaderPendingEntries(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	reader := NewInventoryReader(db)
	_, err := ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	prior := testOutput()
	saveEntry(t, db, InventoryEntry{ID: prior.ID, ResourceID: testOwned, Owned: &prior, Pending: testPending()})

	_, _, err = reader.GetOwnedOutput(t.Context(), testOwned)
	require.ErrorIs(t, err, ErrOutputPending, "a superseded owner is not returned as owned")
	listed, err := reader.ListOwnedOutputs(t.Context(), prior.Origin)
	require.NoError(t, err)
	require.Empty(t, listed, "pending entries are never listed for delete-only derivation")

	entry, etag, err := reader.GetInventoryEntry(t.Context(), testOwned)
	require.NoError(t, err)
	require.NotEmpty(t, etag)
	require.Equal(t, prior, *entry.Owned)
	require.NotNil(t, entry.Pending)

	// A superseded entry that binds the source UID to another reference still
	// fails listing closed.
	renamed := testOutput()
	renamed.ResourceID = testOwned + "3"
	renamed.ID = OwnedOutputID(renamed.ResourceID)
	renamed.Origin.Source.Name = "renamed"
	saveEntry(t, db, InventoryEntry{ID: renamed.ID, ResourceID: renamed.ResourceID, Owned: &renamed, Pending: testPending()})
	_, err = reader.ListOwnedOutputs(t.Context(), prior.Origin)
	require.ErrorIs(t, err, &database.ErrInvalid{})

	// An entry in the earlier single-output shape decodes as empty and fails
	// closed.
	legacy := testOutput()
	legacy.ResourceID = testOwned + "4"
	legacy.ID = OwnedOutputID(legacy.ResourceID)
	key, err := OwnedOutputKey(legacy.ResourceID)
	require.NoError(t, err)
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: legacy}))
	_, _, err = reader.GetOwnedOutput(t.Context(), legacy.ResourceID)
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

func TestReaderExposesOwnedOutputs(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	saveOutput(t, db, testOutput())
	getter, ok := NewReader(db).(OwnedOutputGetter)
	require.True(t, ok, "verifiers built from NewReader can check delete-only records")
	got, _, err := getter.GetOwnedOutput(t.Context(), testOwned)
	require.NoError(t, err)
	require.Equal(t, testOutput().Origin, got.Origin)
}

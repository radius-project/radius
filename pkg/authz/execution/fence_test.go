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

	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

func requireFence(t *testing.T, db database.Client, epoch uint64, mode FenceMode) *ModeFence {
	t.Helper()
	fence, etag, err := ReadModeFence(t.Context(), db)
	require.NoError(t, err)
	require.NotEmpty(t, etag)
	require.Equal(t, epoch, fence.Epoch)
	require.Equal(t, mode, fence.Mode)
	return fence
}

// publish latches non-enforce service and returns the latch token.
func publish(t *testing.T, db database.Client) string {
	t.Helper()
	fence, err := PublishNonEnforce(t.Context(), db)
	require.NoError(t, err)
	require.Equal(t, fence, requireFence(t, db, fence.Epoch, FenceNonEnforce))
	return fence.NonEnforceToken
}

func requireLatched(t *testing.T, db database.Client, confirmation string, msg string) {
	t.Helper()
	before, etag, err := ReadModeFence(t.Context(), db)
	require.NoError(t, err)
	_, err = ActivateEnforce(t.Context(), db, confirmation)
	require.ErrorIs(t, err, ErrNonEnforceActive, msg)
	var latched *NonEnforceActiveError
	require.ErrorAs(t, err, &latched)
	require.Equal(t, NonEnforceActiveError{Epoch: before.Epoch, Token: before.NonEnforceToken}, *latched, "the error names the latch to confirm")
	after, etagAfter, err := ReadModeFence(t.Context(), db)
	require.NoError(t, err)
	require.Equal(t, before, after, msg)
	require.Equal(t, etag, etagAfter, "a refused activation does not write")
}

func TestModeFenceTransitions(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()

	epoch, enforcing, err := FenceEpoch(t.Context(), db)
	require.NoError(t, err)
	require.Zero(t, epoch)
	require.False(t, enforcing, "no fence means no enforce epoch is active")

	epoch, err = ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	require.Equal(t, uint64(1), epoch)
	requireFence(t, db, 1, FenceEnforce)
	_, before, err := ReadModeFence(t.Context(), db)
	require.NoError(t, err)
	epoch, err = ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	require.Equal(t, uint64(1), epoch, "an active enforce epoch is reused")
	_, after, err := ReadModeFence(t.Context(), db)
	require.NoError(t, err)
	require.Equal(t, before, after, "reusing an epoch does not write")

	// A non-enforce process latches before serving. Only its token ends the
	// latch.
	token := publish(t, db)
	epoch, enforcing, err = FenceEpoch(t.Context(), db)
	require.NoError(t, err)
	require.Equal(t, uint64(2), epoch)
	require.False(t, enforcing)
	requireLatched(t, db, "", "no confirmation")
	requireLatched(t, db, "11111111-1111-4111-8111-111111111111", "a wrong token")

	// Every publication replaces the token, so a token confirmed for an
	// earlier publication never ends a later one.
	stale := token
	token = publish(t, db)
	require.NotEqual(t, stale, token)
	requireFence(t, db, 3, FenceNonEnforce)
	requireLatched(t, db, stale, "a stale token")

	epoch, err = ActivateEnforce(t.Context(), db, token)
	require.NoError(t, err)
	require.Equal(t, uint64(4), epoch, "a confirmed latch starts a new epoch")
	requireFence(t, db, 4, FenceEnforce)
	epoch, err = ActivateEnforce(t.Context(), db, token)
	require.NoError(t, err)
	require.Equal(t, uint64(4), epoch, "the confirmation left in configuration only reuses the epoch")

	// A non-enforce publication always ends an enforce epoch, and the old
	// confirmation does not end the new latch.
	next := publish(t, db)
	requireFence(t, db, 5, FenceNonEnforce)
	requireLatched(t, db, token, "the confirmation of an earlier latch")
	epoch, err = ActivateEnforce(t.Context(), db, next)
	require.NoError(t, err)
	require.Equal(t, uint64(6), epoch)
}

func TestPublishNonEnforceCreatesFence(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	publish(t, db)
	requireFence(t, db, 1, FenceNonEnforce)
	requireLatched(t, db, "", "a fresh latch")
}

func TestModeFenceFailsClosedOnMalformedFence(t *testing.T) {
	t.Parallel()
	const token = "22222222-2222-4222-8222-222222222222"
	for name, data := range map[string]any{
		"zero epoch":         ModeFence{ID: fenceID, Mode: FenceEnforce},
		"unknown mode":       ModeFence{ID: fenceID, Epoch: 3, Mode: "audit"},
		"another ID":         ModeFence{ID: "11111111-1111-4111-8111-111111111111", Epoch: 3, Mode: FenceEnforce},
		"token missing":      ModeFence{ID: fenceID, Epoch: 3, Mode: FenceNonEnforce},
		"token noncanonical": ModeFence{ID: fenceID, Epoch: 3, Mode: FenceNonEnforce, NonEnforceToken: "22222222-2222-4222-8222-22222222222A"},
		"enforce with token": ModeFence{ID: fenceID, Epoch: 3, Mode: FenceEnforce, NonEnforceToken: token},
		"not an object":      "enforce",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := inmemory.NewClient()
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: FenceKey()}, Data: data}))
			_, _, err := FenceEpoch(t.Context(), db)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			_, err = ActivateEnforce(t.Context(), db, token)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			_, err = PublishNonEnforce(t.Context(), db)
			require.ErrorIs(t, err, &database.ErrInvalid{})
		})
	}
}

// noETagDB returns stored objects without their ETag and records saves.
type noETagDB struct {
	database.Client
	saves int
}

func (d *noETagDB) Get(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
	obj, err := d.Client.Get(ctx, id, opts...)
	if obj != nil {
		obj.ETag = ""
	}
	return obj, err
}

func (d *noETagDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	d.saves++
	return d.Client.Save(ctx, obj, opts...)
}

// A valid fence without an ETag would make every transition an
// unconditional write, so it fails closed without a save.
func TestModeFenceFailsClosedWithoutETag(t *testing.T) {
	t.Parallel()
	for name, mode := range map[string]FenceMode{"enforce": FenceEnforce, "non-enforce": FenceNonEnforce} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			inner := inmemory.NewClient()
			var token string
			if mode == FenceEnforce {
				_, err := ActivateEnforce(t.Context(), inner, "")
				require.NoError(t, err)
			} else {
				token = publish(t, inner)
			}
			db := &noETagDB{Client: inner}
			_, _, err := ReadModeFence(t.Context(), db)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			_, _, err = FenceEpoch(t.Context(), db)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			_, err = PublishNonEnforce(t.Context(), db)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			_, err = ActivateEnforce(t.Context(), db, token)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			require.Zero(t, db.saves, "no transition writes without a precondition")
			requireFence(t, inner, 1, mode)
		})
	}
}

// Every concurrent publication and activation advances the epoch exactly
// once, so a racing activation cannot resurrect an epoch a publisher ended.
func TestModeFenceConcurrentTransitions(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	const publishers = 16
	var wg sync.WaitGroup
	for range publishers {
		wg.Go(func() {
			_, err := PublishNonEnforce(t.Context(), db)
			require.NoError(t, err)
		})
	}
	wg.Wait()
	latch := requireFence(t, db, publishers, FenceNonEnforce)

	epochs := make(chan uint64, publishers)
	for range publishers {
		wg.Go(func() {
			epoch, err := ActivateEnforce(t.Context(), db, latch.NonEnforceToken)
			require.NoError(t, err)
			epochs <- epoch
		})
	}
	wg.Wait()
	close(epochs)
	for epoch := range epochs {
		require.Equal(t, uint64(publishers+1), epoch, "concurrent activations share one new epoch")
	}
}

// A publication that races a confirmed activation either lands first, so
// the confirmation no longer matches, or ends the new epoch. Enforce is
// never active after a publication it did not confirm.
func TestModeFencePublicationRacesConfirmedActivation(t *testing.T) {
	t.Parallel()
	for range 50 {
		db := inmemory.NewClient()
		confirmed := publish(t, db)
		var wg sync.WaitGroup
		var latest *ModeFence
		wg.Go(func() {
			fence, err := PublishNonEnforce(t.Context(), db)
			require.NoError(t, err)
			latest = fence
		})
		wg.Go(func() {
			if _, err := ActivateEnforce(t.Context(), db, confirmed); err != nil {
				require.ErrorIs(t, err, ErrNonEnforceActive)
			}
		})
		wg.Wait()
		fence, _, err := ReadModeFence(t.Context(), db)
		require.NoError(t, err)
		require.Equal(t, FenceNonEnforce, fence.Mode, "the racing publication always wins")
		require.Equal(t, latest.NonEnforceToken, fence.NonEnforceToken)
		requireLatched(t, db, confirmed, "the earlier confirmation")
	}
}

// An owner is deletable only in the active enforce epoch its create was
// prepared in: Enforce -> non-enforce -> Enforce fences it permanently.
func TestInventoryReaderHonorsModeFence(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	reader := NewInventoryReader(db)
	getter := NewReader(db).(OwnedOutputGetter)
	approval := deleteOnly()
	requireFenced := func(msg string) {
		t.Helper()
		for _, g := range []OwnedOutputGetter{reader, getter} {
			_, _, err := g.GetOwnedOutput(t.Context(), testOwned)
			require.ErrorIs(t, err, ErrInventoryFenced, msg)
		}
		err := CheckWorkScope(t.Context(), reader, approval, deleteAction, testOwned)
		require.ErrorIs(t, err, ErrOutsideBounds, msg)
		require.ErrorIs(t, err, ErrInventoryFenced, msg)
	}

	out := testOutput()
	saveEntry(t, db, InventoryEntry{ID: out.ID, ResourceID: testOwned, Owned: &out})
	requireFenced("no enforce epoch is active")
	_, err := reader.ListOwnedOutputs(t.Context(), out.Origin)
	require.ErrorIs(t, err, ErrInventoryFenced, "cleanup cannot be derived without an enforce epoch")

	legacy := testOutput()
	legacy.FenceEpoch = 0
	saveEntry(t, db, InventoryEntry{ID: legacy.ID, ResourceID: testOwned, Owned: &legacy})
	epoch, err := ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	require.Equal(t, out.FenceEpoch, epoch)
	requireFenced("an entry written before the fence existed has epoch zero")

	saveEntry(t, db, InventoryEntry{ID: out.ID, ResourceID: testOwned, Owned: &out})
	for _, g := range []OwnedOutputGetter{reader, getter} {
		got, _, err := g.GetOwnedOutput(t.Context(), testOwned)
		require.NoError(t, err)
		require.Equal(t, out, *got)
	}
	require.NoError(t, CheckWorkScope(t.Context(), reader, approval, deleteAction, testOwned))
	listed, err := reader.ListOwnedOutputs(t.Context(), out.Origin)
	require.NoError(t, err)
	require.Equal(t, []OwnedOutput{out}, listed)

	// Off serves, deletes and possibly recreates the ID; Enforce then resumes.
	token := publish(t, db)
	requireFenced("a non-enforce epoch is active")
	_, err = reader.ListOwnedOutputs(t.Context(), out.Origin)
	require.ErrorIs(t, err, ErrInventoryFenced)
	epoch, err = ActivateEnforce(t.Context(), db, token)
	require.NoError(t, err)
	require.Greater(t, epoch, out.FenceEpoch)
	requireFenced("an owner from before non-enforce service is never deletable again")
	listed, err = reader.ListOwnedOutputs(t.Context(), out.Origin)
	require.NoError(t, err)
	require.Empty(t, listed, "a fenced owner is never listed for cleanup")

	fresh := testOutput()
	fresh.FenceEpoch = epoch
	saveEntry(t, db, InventoryEntry{ID: fresh.ID, ResourceID: testOwned, Owned: &fresh})
	require.NoError(t, CheckWorkScope(t.Context(), reader, approval, deleteAction, testOwned), "an owner of the new epoch is deletable")
}

func TestInventoryReaderFenceReadFailure(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	saveOutput(t, db, testOutput())
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: FenceKey()}, Data: "corrupt"}))
	_, _, err := NewInventoryReader(db).GetOwnedOutput(t.Context(), testOwned)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	require.NotErrorIs(t, err, ErrInventoryFenced)
	_, err = NewInventoryReader(db).ListOwnedOutputs(t.Context(), testOutput().Origin)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	require.ErrorIs(t, err, ErrFenceUnavailable, "a list read classifies the fence fault as a single-owner read does")
}

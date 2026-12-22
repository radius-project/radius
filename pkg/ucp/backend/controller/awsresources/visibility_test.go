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

package awsresources

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// lateShown is a handler whose AWS shows a create only after hidden reads of its Progress.
type lateShown struct {
	*nativefake.Handler
	mu     sync.Mutex
	hidden int
	reads  int

	// firstRead, when set, runs during the first read, as a read that takes a while.
	firstRead func()
}

func (h *lateShown) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	h.mu.Lock()
	h.reads++
	hide := op == native.OperationCreate && h.reads <= h.hidden
	first := h.reads == 1
	h.mu.Unlock()
	if first && h.firstRead != nil {
		h.firstRead()
	}
	if hide {
		return native.Progress{}, native.ErrNotFound
	}
	return h.Handler.Progress(ctx, scope, identifier, op)
}

// fakeClock makes records.Sleep move records.Now ahead instead of waiting, until the test ends. It returns how far
// records.Sleep moved it, and advance, which moves records.Now ahead by d.
func fakeClock(t *testing.T) (func() time.Duration, func(d time.Duration)) {
	var mu sync.Mutex
	var slept, moved time.Duration
	now, sleep := records.Now, records.Sleep
	t.Cleanup(func() { records.Now, records.Sleep = now, sleep })
	start := time.Now()
	records.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return start.Add(slept + moved)
	}
	records.Sleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		slept += d
		return ctx.Err()
	}
	elapsed := func() time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return slept
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		moved += d
	}
	return elapsed, advance
}

// Test_Run_CreateShownLate checks that the worker reads a create AWS doesn't show yet again until it does, while the
// handler's CreateVisibility since UCP sent the create lasts, and fails it once the window passes, or at once for a
// record with no send time, as an older UCP saved.
func Test_Run_CreateShownLate(t *testing.T) {
	for _, tt := range []struct {
		name    string
		sent    bool
		age     time.Duration
		hidden  int
		failure string
	}{
		{name: "AWS shows it within the window", sent: true, hidden: 3},
		{name: "AWS never shows it", sent: true, hidden: 1000, failure: `AWS no longer has the AWS resource "app-native". Deploy again to create it.`},
		{name: "a record an older UCP saved moments ago", hidden: 3},
		{name: "a record an older UCP saved before the window", age: time.Hour, hidden: 1, failure: `AWS no longer has the AWS resource "app-native". Deploy again to create it.`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			slept, advance := fakeClock(t)
			f := newStartFixture(t, records.OperationCreate)
			f.fake.Opts.CreateVisibility = 30 * time.Second
			late := &lateShown{Handler: f.fake, hidden: tt.hidden}
			f.handler = late
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			records.ClearStart(rec)
			if tt.sent {
				records.MarkCreateSent(rec)
			}
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
			advance(tt.age)
			_, err = f.fake.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope("us-west-2"), Properties: map[string]any{"Name": "app-native", "Size": 1}, ClientToken: "token"})
			require.NoError(t, err)

			result := f.run(v1.OperationPut, f.db)
			if tt.failure == "" {
				require.Nil(t, result.Error)
				require.Equal(t, v1.ProvisioningStateSucceeded, f.record().ProvisioningState())
				require.Greater(t, late.reads, tt.hidden)
				require.GreaterOrEqual(t, slept(), time.Duration(tt.hidden)*unseenPoll, "the worker waits at least unseenPoll between reads")
				return
			}
			require.Equal(t, tt.failure, result.Error.Message)
			if tt.sent {
				require.LessOrEqual(t, slept(), 30*time.Second+records.ClockSkew, "the worker waits no longer than the window")
			} else {
				require.Equal(t, 1, late.reads, "a record saved before the window is past it")
			}
		})
	}
}

// Test_SendStart_MarksCreateSent checks that the worker saves when it sends a waiting create, so a lookup right after
// doesn't take a create AWS doesn't show yet as one it never got.
func Test_SendStart_MarksCreateSent(t *testing.T) {
	f := newStartFixture(t, records.OperationCreate)
	require.Nil(t, f.record().Properties.CreateSentAt)
	rec, _, err := f.send(t.Context(), f.db, records.OperationCreate)
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.NotNil(t, f.record().Properties.CreateSentAt)
}

// Test_Run_CreateMissStraddlesWindow checks that a read that began inside the window, and missed the create only after
// the window passed, isn't final: the worker reads again, and that read finds it.
func Test_Run_CreateMissStraddlesWindow(t *testing.T) {
	_, advance := fakeClock(t)
	f := newStartFixture(t, records.OperationCreate)
	f.fake.Opts.CreateVisibility = 30 * time.Second
	late := &lateShown{Handler: f.fake, hidden: 1, firstRead: func() { advance(time.Minute) }}
	f.handler = late
	rec, etag, err := f.store.Get(t.Context(), f.id)
	require.NoError(t, err)
	records.ClearStart(rec)
	records.MarkCreateSent(rec)
	_, err = f.store.Save(t.Context(), rec, etag)
	require.NoError(t, err)
	_, err = f.fake.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope("us-west-2"), Properties: map[string]any{"Name": "app-native", "Size": 1}, ClientToken: "token"})
	require.NoError(t, err)

	result := f.run(v1.OperationPut, f.db)
	require.Nil(t, result.Error)
	require.Equal(t, 2, late.reads)
}

// Test_Run_SavesLegacySendTime checks that the worker saves the send time it gives a record an older UCP saved before it
// writes anything else, and requeues, changing nothing, when that save fails.
func Test_Run_SavesLegacySendTime(t *testing.T) {
	legacy := func(t *testing.T) (*startFixture, time.Time) {
		f := newStartFixture(t, records.OperationCreate)
		f.fake.Opts.CreateVisibility = 30 * time.Second
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		records.ClearStart(rec)
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)
		_, err = f.fake.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope("us-west-2"), Properties: map[string]any{"Name": "app-native", "Size": 1}, ClientToken: "token"})
		require.NoError(t, err)
		return f, records.LastModified(f.record()).UTC()
	}

	t.Run("saved before the create finishes", func(t *testing.T) {
		f, saved := legacy(t)
		result := f.run(v1.OperationPut, f.db)
		require.Nil(t, result.Error)
		rec := f.record()
		require.Equal(t, v1.ProvisioningStateSucceeded, rec.ProvisioningState())
		require.Empty(t, rec.Properties.ClientToken)
		require.NotNil(t, rec.Properties.CreateSentAt)
		require.True(t, saved.Equal(*rec.Properties.CreateSentAt))
	})

	t.Run("the save fails", func(t *testing.T) {
		f, _ := legacy(t)
		f.fake.Calls()
		before := f.record()
		result := f.run(v1.OperationPut, newSaveFails(f.db, 1))
		require.True(t, result.Requeue)
		require.Equal(t, before.Properties, f.record().Properties, "nothing else is written")
		require.Empty(t, f.fake.Calls(), "the worker calls nothing in AWS")
	})
}

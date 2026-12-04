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
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
)

type cleanupTestClock struct {
	*clocktesting.FakeClock
	stopped bool
}

func (c *cleanupTestClock) NewTicker(d time.Duration) clock.Ticker {
	return &cleanupTestTicker{Ticker: c.FakeClock.NewTicker(d), owner: c}
}

type cleanupTestTicker struct {
	clock.Ticker
	owner *cleanupTestClock
}

func (t *cleanupTestTicker) Stop() {
	t.Ticker.Stop()
	// FakeClock's ticker Stop is a no-op, so track the lifecycle call directly.
	t.owner.stopped = true
}

func TestCleanupServiceRetention(t *testing.T) {
	for _, status := range []model.RecordStatus{model.RecordClosed, model.RecordRevoked, model.RecordExpired} {
		t.Run(string(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clock := &cleanupTestClock{FakeClock: clocktesting.NewFakeClock(time.Now())}
				db := inmemory.NewClient()
				store := NewStore(db, clock.Now)
				record, etag, err := store.CreateRecord(t.Context(), approval(), time.Time{})
				require.NoError(t, err)
				op, _, err := store.CreateOperation(t.Context(), record.ID, etag, operation())
				require.NoError(t, err)
				if status == model.RecordExpired {
					clock.Step(DefaultLifetime) // No persisted expiry transition.
				} else {
					_, err = store.EndRecord(t.Context(), record.ID, etag, status)
					require.NoError(t, err)
				}
				clock.Step(7*24*time.Hour - time.Nanosecond)
				service := NewCleanupService(databaseprovider.FromClient(db))
				service.clock = clock
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- service.Run(ctx) }()
				synctest.Wait()
				_, err = store.GetOperation(ctx, record.ID, op.ID)
				require.NoError(t, err, "startup pass must preserve the full seven days")
				clock.Step(time.Hour)
				synctest.Wait()
				_, _, err = store.GetRecord(ctx, record.ID)
				require.ErrorIs(t, err, &database.ErrNotFound{})
				opKey, err := model.OperationKey(op.ID)
				require.NoError(t, err)
				_, err = db.Get(ctx, opKey)
				require.ErrorIs(t, err, &database.ErrNotFound{}, "operation must also be physically deleted")
				cancel()
				require.NoError(t, <-done)
				require.True(t, clock.stopped, "shutdown must stop the ticker")
			})
		})
	}
}

func TestCleanupServiceStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &cleanupTestClock{FakeClock: clocktesting.NewFakeClock(time.Now())}
		db := inmemory.NewClient()
		store := NewStore(db, clock.Now)
		due, _, err := store.CreateRecord(t.Context(), approval(), time.Time{})
		require.NoError(t, err)
		orphan, etag, err := store.CreateRecord(t.Context(), approval(), time.Time{})
		require.NoError(t, err)
		op, _, err := store.CreateOperation(t.Context(), orphan.ID, etag, operation())
		require.NoError(t, err)
		orphanKey, err := model.RecordKey(orphan.ID)
		require.NoError(t, err)
		require.NoError(t, db.Delete(t.Context(), orphanKey, database.WithETag(etag)))
		clock.Step(DefaultLifetime + 7*24*time.Hour)
		live, _, err := store.CreateRecord(t.Context(), approval(), time.Time{})
		require.NoError(t, err)
		service := NewCleanupService(databaseprovider.FromClient(db))
		service.clock = clock
		require.Equal(t, "ucp execution cleanup", service.Name())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- service.Run(ctx) }()
		synctest.Wait()
		_, _, err = store.GetRecord(ctx, due.ID)
		require.ErrorIs(t, err, &database.ErrNotFound{}, "startup must not wait for the first tick")
		opKey, err := model.OperationKey(op.ID)
		require.NoError(t, err)
		_, err = db.Get(ctx, opKey)
		require.ErrorIs(t, err, &database.ErrNotFound{})
		_, _, err = store.GetRecord(ctx, live.ID)
		require.NoError(t, err)
		cancel()
		require.NoError(t, <-done)
	})
}

type cleanupFailureDB struct {
	database.Client
	queryErr  error
	deleteErr error
}

func (db *cleanupFailureDB) Query(ctx context.Context, query database.Query, opts ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	if db.queryErr != nil {
		return nil, db.queryErr
	}
	return db.Client.Query(ctx, query, opts...)
}

func (db *cleanupFailureDB) Delete(ctx context.Context, id string, opts ...database.DeleteOptions) error {
	if db.deleteErr != nil {
		return db.deleteErr
	}
	return db.Client.Delete(ctx, id, opts...)
}

func TestCleanupServiceLogsAndRetries(t *testing.T) {
	for _, failure := range []string{"query", "delete conflict"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clock := clocktesting.NewFakeClock(time.Now())
				db := &cleanupFailureDB{Client: inmemory.NewClient()}
				store := NewStore(db, clock.Now)
				record, _, err := store.CreateRecord(t.Context(), approval(), time.Time{})
				require.NoError(t, err)
				clock.Step(DefaultLifetime + 7*24*time.Hour)
				message := "storage unavailable"
				if failure == "query" {
					db.queryErr = errors.New(message)
				} else {
					db.deleteErr = &database.ErrConcurrency{}
					message = db.deleteErr.Error()
				}
				var logs []string
				logger := funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{})
				ctx, cancel := context.WithCancel(logr.NewContext(t.Context(), logger))
				defer cancel()
				service := NewCleanupService(databaseprovider.FromClient(db))
				service.clock = clock
				done := make(chan error, 1)
				go func() { done <- service.Run(ctx) }()
				synctest.Wait()
				require.Contains(t, strings.Join(logs, "\n"), message)
				require.Contains(t, strings.Join(logs, "\n"), "retry")
				_, _, err = store.GetRecord(ctx, record.ID)
				require.NoError(t, err)
				db.queryErr, db.deleteErr = nil, nil
				clock.Step(time.Hour)
				synctest.Wait()
				_, _, err = store.GetRecord(ctx, record.ID)
				require.ErrorIs(t, err, &database.ErrNotFound{})
				cancel()
				require.NoError(t, <-done)
			})
		})
	}
}

func TestCleanupServiceProviderError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := clocktesting.NewFakeClock(time.Now())
		service := NewCleanupService(databaseprovider.FromOptions(databaseprovider.Options{Provider: "unsupported"}))
		service.clock = clock
		var logs []string
		logger := funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{})
		ctx, cancel := context.WithCancel(logr.NewContext(t.Context(), logger))
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- service.Run(ctx) }()
		synctest.Wait()
		require.Len(t, logs, 1)
		require.Contains(t, logs[0], "unsupported database provider")
		clock.Step(time.Hour)
		synctest.Wait()
		require.Len(t, logs, 2, "cached provider errors must remain visible on retry")
		cancel()
		require.NoError(t, <-done)
	})
}

type cleanupBlockingDB struct {
	database.Client
	queries int
}

func (db *cleanupBlockingDB) Query(ctx context.Context, _ database.Query, _ ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	db.queries++
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestCleanupServiceCancellation(t *testing.T) {
	for _, beforeStart := range []bool{false, true} {
		t.Run(map[bool]string{false: "during pass", true: "before startup"}[beforeStart], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := &cleanupBlockingDB{Client: inmemory.NewClient()}
				service := NewCleanupService(databaseprovider.FromClient(db))
				clock := &cleanupTestClock{FakeClock: clocktesting.NewFakeClock(time.Now())}
				service.clock = clock
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if beforeStart {
					cancel()
				}
				done := make(chan error, 1)
				go func() { done <- service.Run(ctx) }()
				synctest.Wait()
				cancel()
				require.NoError(t, <-done)
				if beforeStart {
					require.Zero(t, db.queries)
				} else {
					require.Equal(t, 1, db.queries)
				}
				require.True(t, clock.stopped)
			})
		})
	}
}

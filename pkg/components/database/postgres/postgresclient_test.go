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

package postgres

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/sanity-io/litter"
	"github.com/stretchr/testify/require"

	shared "github.com/radius-project/radius/test/ucp/storetest"
)

func TestQueryContinuation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rows      int
		limit     int
		wantToken bool
	}{
		{name: "unlimited", rows: 1},
		{name: "unlimited empty"},
		{name: "short page", rows: 1, limit: 2},
		{name: "full page", rows: 2, limit: 2, wantToken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &queryAPI{rows: tc.rows}
			opts := []database.QueryOptions{}
			if tc.limit > 0 {
				opts = append(opts, database.WithMaxQueryItemCount(tc.limit))
			}
			result, err := NewPostgresClient(api).Query(t.Context(), database.Query{
				RootScope: "/planes/radius/local", ResourceType: "Applications.Test/tests",
			}, opts...)
			require.NoError(t, err)
			require.Len(t, result.Items, tc.rows)
			if tc.limit == 0 {
				require.Nil(t, api.limit, "unlimited query binds LIMIT NULL")
			} else {
				require.Equal(t, tc.limit, *api.limit)
			}
			require.Equal(t, tc.wantToken, result.PaginationToken != "")
			if tc.wantToken {
				api.rows++
				next, err := NewPostgresClient(api).Query(t.Context(), database.Query{
					RootScope: "/planes/radius/local", ResourceType: "Applications.Test/tests",
				}, database.WithPaginationToken(result.PaginationToken), database.WithMaxQueryItemCount(tc.limit))
				require.NoError(t, err, "the full-page continuation must be consumable")
				require.Len(t, next.Items, 1)
				require.Equal(t, "/planes/radius/local/providers/Applications.Test/tests/3", next.Items[0].ID)
				require.Empty(t, next.PaginationToken)
				require.NotNil(t, api.cursorID)
				require.Equal(t, "/planes/radius/local/providers/applications.test/tests/2", *api.cursorID)
				require.NotNil(t, api.cursorTime)
				require.Equal(t, time.Date(2026, 11, 29, 0, 0, 0, 2, time.UTC).Format(time.RFC3339Nano), *api.cursorTime)
			}
		})
	}
}

type queryAPI struct {
	PostgresAPI
	rows                 int
	limit                *int
	cursorID, cursorTime *string
}

func (a *queryAPI) Query(_ context.Context, _ string, args ...any) (pgx.Rows, error) {
	a.limit = args[5].(*int)
	a.cursorTime, a.cursorID = args[4].(*string), args[6].(*string)
	start := 0
	if a.cursorID != nil {
		var err error
		start, err = strconv.Atoi(strings.TrimPrefix(*a.cursorID, "/planes/radius/local/providers/applications.test/tests/"))
		if err != nil {
			return nil, err
		}
	}
	end := a.rows
	if a.limit != nil {
		end = min(end, start+*a.limit)
	}
	return &queryRows{count: end, index: start}, nil
}

type queryRows struct {
	pgx.Rows
	count, index int
}

func (r *queryRows) Next() bool { r.index++; return r.index <= r.count }
func (r *queryRows) Err() error { return nil }
func (r *queryRows) Close()     {}
func (r *queryRows) Scan(dest ...any) error {
	*dest[0].(*string) = fmt.Sprintf("/planes/radius/local/providers/Applications.Test/tests/%d", r.index)
	*dest[1].(*string) = "etag"
	*dest[2].(*any) = map[string]any{}
	timestamp := time.Date(2026, 11, 29, 0, 0, 0, r.index, time.UTC)
	*dest[3].(**time.Time) = &timestamp
	*dest[4].(*string) = fmt.Sprintf("/planes/radius/local/providers/applications.test/tests/%d", r.index)
	return nil
}

func Test_PostgresClient(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	// You can get the right value for this by running the command: make db-init
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL is not set.")
		return
	}

	pool, err := pgxpool.New(ctx, url)
	require.NoError(t, err)

	logger := postgresLogger{t: t, pool: pool}
	client := NewPostgresClient(&logger)

	clear := func(t *testing.T) {
		tag, err := pool.Exec(ctx, "DELETE FROM resources")
		require.NoError(t, err)
		t.Logf("Database reset ... %d rows deleted", tag.RowsAffected())
	}

	// The actual test logic lives in a shared package, we're just doing the setup here.
	shared.RunTest(t, client, clear)
}

var _ PostgresAPI = (*postgresLogger)(nil)

type postgresLogger struct {
	t    *testing.T
	pool *pgxpool.Pool
}

// Exec implements PostgresAPI.
func (l *postgresLogger) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	l.t.Logf("Executing: %s", sql)
	l.t.Logf("Args:\n%s", litter.Sdump(args...))
	return l.pool.Exec(ctx, sql, args...)
}

// Query implements PostgresAPI.
func (l *postgresLogger) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	l.t.Logf("Executing: %s", sql)
	l.t.Logf("Args:\n%s", litter.Sdump(args...))
	return l.pool.Query(ctx, sql, args...)
}

// QueryRow implements PostgresAPI.
func (l *postgresLogger) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	l.t.Logf("Executing: %s", sql)
	l.t.Logf("Args:\n%s", litter.Sdump(args...))
	return l.pool.QueryRow(ctx, sql, args...)
}

func TestPostgresQueryTiedTimestamps(t *testing.T) {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}

	conn, err := pgx.Connect(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) })
	_, err = conn.Exec(t.Context(), `CREATE TEMP TABLE resources (
		id TEXT PRIMARY KEY, original_id TEXT, etag TEXT, resource_data JSONB,
		root_scope TEXT, resource_type TEXT, routing_scope TEXT, created_at TIMESTAMPTZ
	)`)
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), `SET TIME ZONE 'UTC'`)
	require.NoError(t, err)
	when := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"a", "b", "c"} {
		_, err = conn.Exec(t.Context(), `INSERT INTO resources VALUES ($1,$1,'etag','{}','/planes/radius/local/','/ucp.internal/executionoperations/','',$2)`, id, when)
		require.NoError(t, err)
	}
	client := NewPostgresClient(conn)
	query := database.Query{RootScope: "/planes/radius/local", ResourceType: "UCP.Internal/executionOperations"}
	first, err := client.Query(t.Context(), query, database.WithMaxQueryItemCount(2))
	require.NoError(t, err)
	require.Len(t, first.Items, 2)
	require.Equal(t, "a", first.Items[0].ID)
	require.Equal(t, "b", first.Items[1].ID)
	require.NotEmpty(t, first.PaginationToken)
	second, err := client.Query(t.Context(), query, database.WithMaxQueryItemCount(2), database.WithPaginationToken(first.PaginationToken))
	require.NoError(t, err)
	require.Len(t, second.Items, 1, "a timestamp tie across the page boundary must not be skipped")
	require.Equal(t, "c", second.Items[0].ID)
	require.Empty(t, second.PaginationToken)
}

func TestPostgresEnumerateWhileDeleting(t *testing.T) {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close(context.WithoutCancel(ctx))) })
	_, err = conn.Exec(ctx, `CREATE TEMP TABLE resources AS SELECT i::text AS id, i::text AS original_id,
		'etag'::text AS etag, '{}'::jsonb AS resource_data FROM generate_series(1, 201) i`)
	require.NoError(t, err)
	count := 0
	err = NewPostgresClient(conn).Enumerate(ctx, func(obj *database.Object) error {
		result, err := conn.Exec(ctx, "DELETE FROM resources WHERE id = $1", obj.ID)
		require.NoError(t, err)
		require.EqualValues(t, 1, result.RowsAffected())
		count++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 201, count)
}

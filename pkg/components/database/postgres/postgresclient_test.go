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
	"os"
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

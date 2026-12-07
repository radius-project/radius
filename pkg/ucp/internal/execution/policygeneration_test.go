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
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/apiserverstore"
	ucpv1alpha1 "github.com/radius-project/radius/pkg/components/database/apiserverstore/api/ucp.dev/v1alpha1"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/database/postgres"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// policyGenerationBackends returns every database the store runs on. Each
// factory returns n clients that share one database, so concurrent tests can
// give each publisher its own connection. The PostgreSQL backend needs
// TEST_POSTGRES_URL and uses a schema of its own, dropped after the test.
func policyGenerationBackends() map[string]func(t *testing.T, n int) []database.Client {
	shared := func(c database.Client, n int) []database.Client {
		clients := make([]database.Client, n)
		for i := range clients {
			clients[i] = c
		}
		return clients
	}
	return map[string]func(*testing.T, int) []database.Client{
		"inmemory": func(_ *testing.T, n int) []database.Client { return shared(inmemory.NewClient(), n) },
		"apiserver": func(t *testing.T, n int) []database.Client {
			scheme := runtime.NewScheme()
			require.NoError(t, ucpv1alpha1.AddToScheme(scheme))
			return shared(apiserverstore.NewAPIServerClient(fake.NewClientBuilder().WithScheme(scheme).Build(), "radius-system"), n)
		},
		"postgres": postgresClients,
	}
}

func postgresClients(t *testing.T, n int) []database.Client {
	url := os.Getenv("TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("TEST_POSTGRES_URL is not set")
	}
	schema := pgx.Identifier{"policygeneration_" + strings.ReplaceAll(uuid.NewString(), "-", "")}.Sanitize()
	clients := make([]database.Client, n)
	for i := range clients {
		conn, err := pgx.Connect(t.Context(), url)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.Close(context.WithoutCancel(t.Context()))) })
		if i == 0 {
			_, err = conn.Exec(t.Context(), "CREATE SCHEMA "+schema)
			require.NoError(t, err)
			_, err = conn.Exec(t.Context(), `CREATE TABLE `+schema+`.resources (
				id TEXT PRIMARY KEY, original_id TEXT NOT NULL, resource_type TEXT NOT NULL,
				root_scope TEXT NOT NULL, routing_scope TEXT NOT NULL, etag TEXT NOT NULL,
				created_at TIMESTAMP(6) WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP, resource_data JSONB NOT NULL
			)`)
			require.NoError(t, err)
			t.Cleanup(func() {
				_, err := conn.Exec(context.WithoutCancel(t.Context()), "DROP SCHEMA "+schema+" CASCADE")
				require.NoError(t, err)
			})
		}
		_, err = conn.Exec(t.Context(), "SET search_path TO "+schema)
		require.NoError(t, err)
		clients[i] = postgres.NewPostgresClient(conn)
	}
	return clients
}

func TestAdvancePolicyGenerationFrom(t *testing.T) {
	for backend, newClient := range policyGenerationBackends() {
		t.Run(backend, func(t *testing.T) {
			s := NewStore(newClient(t, 1)[0], time.Now)
			requireGeneration := func(want uint64) {
				t.Helper()
				current, err := s.PolicyGeneration(t.Context())
				require.NoError(t, err)
				require.Equal(t, want, current)
			}

			for _, tc := range []struct{ expected, next uint64 }{
				{0, 0}, {2, 1}, {0, model.MaxPolicyGeneration + 1},
			} {
				_, err := s.AdvancePolicyGenerationFrom(t.Context(), tc.expected, tc.next)
				require.ErrorIs(t, err, &database.ErrInvalid{}, "next %d from %d is out of range or not an increase", tc.next, tc.expected)
				require.NotErrorIs(t, err, ErrStalePolicyGeneration)
			}
			requireGeneration(0)

			current, err := s.AdvancePolicyGenerationFrom(t.Context(), 1, 2)
			require.ErrorIs(t, err, ErrStalePolicyGeneration, "a store that was never advanced is at 0")
			require.Zero(t, current)
			current, err = s.AdvancePolicyGenerationFrom(t.Context(), 0, 3)
			require.NoError(t, err)
			require.Equal(t, uint64(3), current)

			current, err = s.AdvancePolicyGenerationFrom(t.Context(), 0, 3)
			require.ErrorIs(t, err, ErrStalePolicyGeneration, "a same-value retry is not a no-op success")
			require.Equal(t, uint64(3), current)
			current, err = s.AdvancePolicyGenerationFrom(t.Context(), 2, 5)
			require.ErrorIs(t, err, ErrStalePolicyGeneration, "expected 2 is not current")
			require.Equal(t, uint64(3), current, "a rejected advance reports the current generation")
			requireGeneration(3)

			current, err = s.AdvancePolicyGenerationFrom(t.Context(), 3, model.MaxPolicyGeneration)
			require.NoError(t, err)
			require.Equal(t, model.MaxPolicyGeneration, current)
			requireGeneration(model.MaxPolicyGeneration)
		})
	}
}

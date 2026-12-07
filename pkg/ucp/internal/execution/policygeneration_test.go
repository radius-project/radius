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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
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

func TestAdvancePolicyGeneration(t *testing.T) {
	for backend, newClient := range policyGenerationBackends() {
		t.Run(backend, func(t *testing.T) {
			s := NewStore(newClient(t, 1)[0], time.Now)
			current, err := s.PolicyGeneration(t.Context())
			require.NoError(t, err)
			require.Zero(t, current, "a store that was never advanced has no generation")

			for _, invalidGeneration := range []uint64{0, model.MaxPolicyGeneration + 1} {
				_, err = s.AdvancePolicyGeneration(t.Context(), invalidGeneration)
				require.ErrorIs(t, err, &database.ErrInvalid{})
			}

			current, err = s.AdvancePolicyGeneration(t.Context(), 2)
			require.NoError(t, err)
			require.Equal(t, uint64(2), current)
			current, err = s.AdvancePolicyGeneration(t.Context(), 2)
			require.NoError(t, err, "advancing to the current generation is a no-op")
			require.Equal(t, uint64(2), current)
			current, err = s.AdvancePolicyGeneration(t.Context(), 1)
			require.ErrorIs(t, err, ErrStalePolicyGeneration)
			require.Equal(t, uint64(2), current, "a stale advance reports the current generation")
			current, err = s.AdvancePolicyGeneration(t.Context(), model.MaxPolicyGeneration)
			require.NoError(t, err)
			require.Equal(t, model.MaxPolicyGeneration, current)
			current, err = s.PolicyGeneration(t.Context())
			require.NoError(t, err)
			require.Equal(t, model.MaxPolicyGeneration, current)
		})
	}
}

func TestAdvancePolicyGenerationConcurrent(t *testing.T) {
	for backend, newClient := range policyGenerationBackends() {
		t.Run(backend, func(t *testing.T) {
			const writers = 16
			clients := newClient(t, writers)
			var wg sync.WaitGroup
			errs := make([]error, writers)
			for i := range writers {
				wg.Go(func() {
					generation := uint64(i + 1)
					current, err := NewStore(clients[i], time.Now).AdvancePolicyGeneration(t.Context(), generation)
					if err == nil && current != generation {
						err = errors.New("a successful advance must report the requested generation")
					}
					if errors.Is(err, ErrStalePolicyGeneration) && current > generation {
						err = nil
					}
					errs[i] = err
				})
			}
			wg.Wait()
			require.NoError(t, errors.Join(errs...))
			current, err := NewStore(clients[0], time.Now).PolicyGeneration(t.Context())
			require.NoError(t, err)
			require.Equal(t, uint64(writers), current, "the generation never moves backward")
		})
	}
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

func TestAdvancePolicyGenerationFromConcurrent(t *testing.T) {
	for backend, newClient := range policyGenerationBackends() {
		for _, expected := range []uint64{0, 4} {
			t.Run(fmt.Sprintf("%s/from %d", backend, expected), func(t *testing.T) {
				const publishers = 16
				clients := newClient(t, publishers)
				if expected != 0 {
					_, err := NewStore(clients[0], time.Now).AdvancePolicyGenerationFrom(t.Context(), 0, expected)
					require.NoError(t, err)
				}
				var wg sync.WaitGroup
				var won atomic.Int32
				errs := make([]error, publishers)
				start := make(chan struct{})
				for i := range publishers {
					wg.Go(func() {
						<-start
						current, err := NewStore(clients[i], time.Now).AdvancePolicyGenerationFrom(t.Context(), expected, expected+1)
						switch {
						case err == nil && current == expected+1:
							won.Add(1)
						case errors.Is(err, ErrStalePolicyGeneration) && current == expected+1:
						default:
							errs[i] = fmt.Errorf("publisher %d: current %d: %w", i, current, err)
						}
					})
				}
				close(start)
				wg.Wait()
				require.NoError(t, errors.Join(errs...))
				require.Equal(t, int32(1), won.Load(), "exactly one publisher from the same expected generation wins")
				current, err := NewStore(clients[0], time.Now).PolicyGeneration(t.Context())
				require.NoError(t, err)
				require.Equal(t, expected+1, current)
			})
		}
	}
}

func TestPolicyGenerationRejectsMalformedObject(t *testing.T) {
	for name, data := range map[string]any{
		"zero":     model.NewPolicyGeneration(0),
		"wrong id": model.StoredPolicyGeneration{ID: "other", Generation: 1},
		"not JSON": "garbage",
	} {
		t.Run(name, func(t *testing.T) {
			db := inmemory.NewClient()
			require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: model.PolicyGenerationKey()}, Data: data}))
			s := NewStore(db, time.Now)
			_, err := s.PolicyGeneration(t.Context())
			require.ErrorIs(t, err, &database.ErrInvalid{})
			_, err = s.AdvancePolicyGeneration(t.Context(), 5)
			require.ErrorIs(t, err, &database.ErrInvalid{}, "a malformed generation is never overwritten")
		})
	}
}

func TestCreateSourceRecordRequiresCurrentGeneration(t *testing.T) {
	p := sourceProvenance()
	t.Run("not current", func(t *testing.T) {
		s, _ := fixture(t)
		_, _, err := s.CreateSourceRecord(t.Context(), sourceApproval(p), 1, time.Time{}, admitAll)
		require.ErrorIs(t, err, ErrStalePolicyGeneration, "a store that was never advanced is at 0")
		_, err = s.AdvancePolicyGeneration(t.Context(), 3)
		require.NoError(t, err)
		for _, generation := range []uint64{0, 2, 4} {
			_, _, err := s.CreateSourceRecord(t.Context(), sourceApproval(p), generation, time.Time{}, admitAll)
			require.ErrorIs(t, err, ErrStalePolicyGeneration)
		}
		require.Empty(t, activeRecords(t, s))
		r, _, err := s.CreateSourceRecord(t.Context(), sourceApproval(p), 3, time.Time{}, admitAll)
		require.NoError(t, err)
		require.Equal(t, uint64(3), r.PolicyGeneration)
	})
	t.Run("advanced during publication", func(t *testing.T) {
		s, _ := fixture(t)
		generation := currentGeneration(t, s)
		calls := 0
		_, _, err := s.CreateSourceRecord(t.Context(), sourceApproval(p), generation, time.Time{}, func(context.Context, model.Approval) error {
			calls++
			if calls == 2 {
				_, err := s.AdvancePolicyGeneration(t.Context(), generation+1)
				require.NoError(t, err)
			}
			return nil
		})
		require.ErrorIs(t, err, ErrStalePolicyGeneration)
		require.Empty(t, activeRecords(t, s), "the written record is revoked")
	})
	t.Run("delete-only records carry no generation", func(t *testing.T) {
		s, _ := fixture(t)
		_, _, err := s.CreateSourceRecord(t.Context(), deleteOnlyApproval(p), 1, time.Time{}, admitAll)
		require.ErrorIs(t, err, &database.ErrInvalid{})
		r, etag, err := s.CreateSourceRecord(t.Context(), deleteOnlyApproval(p), 0, time.Time{}, admitAll)
		require.NoError(t, err, "delete-only issuance needs no generation")
		require.Zero(t, r.PolicyGeneration)
		_, err = s.AdvancePolicyGeneration(t.Context(), 7)
		require.NoError(t, err)
		_, err = s.checkRecord(t.Context(), r.ID, etag)
		require.NoError(t, err, "advancing the generation leaves delete-only records active")
	})
}

func TestStaleRecordDeniesOperations(t *testing.T) {
	p := sourceProvenance()
	t.Run("before write", func(t *testing.T) {
		s, _ := fixture(t)
		r := createSource(t, s, sourceApproval(p))
		_, err := s.AdvancePolicyGeneration(t.Context(), r.PolicyGeneration+1)
		require.NoError(t, err)
		_, _, err = s.CreateOperation(t.Context(), r.ID, etagOf(t, s, r.ID), bind(t, ownedResource, ownedWrite))
		require.ErrorIs(t, err, ErrNotActive)
		require.ErrorIs(t, err, ErrStalePolicyGeneration)
		_, _, err = s.FindActiveRecord(t.Context(), sourceApproval(p))
		require.ErrorIs(t, err, &database.ErrNotFound{}, "a stale record is not reused")
	})
	t.Run("after write", func(t *testing.T) {
		db := &hookDB{Client: inmemory.NewClient()}
		now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
		s := NewStore(db, func() time.Time { return now })
		r := createSource(t, s, sourceApproval(p))
		db.afterSave = func() {
			_, err := s.AdvancePolicyGeneration(t.Context(), r.PolicyGeneration+1)
			require.NoError(t, err)
		}
		op, _, err := s.CreateOperation(t.Context(), r.ID, etagOf(t, s, r.ID), bind(t, ownedResource, ownedWrite))
		require.Nil(t, op)
		require.ErrorIs(t, err, ErrStalePolicyGeneration)
		var committed *OperationCommittedError
		require.ErrorAs(t, err, &committed)
		read, err := s.GetOperation(t.Context(), r.ID, committed.OperationID)
		require.NoError(t, err)
		require.Equal(t, model.OperationCancelled, read.Operation.Status, "the committed operation is canceled")
	})
	t.Run("generation unreadable", func(t *testing.T) {
		db := inmemory.NewClient()
		s := NewStore(db, time.Now)
		r := createSource(t, s, sourceApproval(p))
		require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: model.PolicyGenerationKey()}, Data: "garbage"}))
		_, _, err := s.CreateOperation(t.Context(), r.ID, etagOf(t, s, r.ID), bind(t, ownedResource, ownedWrite))
		require.ErrorIs(t, err, &database.ErrInvalid{})
		require.NotErrorIs(t, err, ErrNotActive, "an unreadable generation is unavailable, not a revocation")
	})
	t.Run("nested", func(t *testing.T) {
		s, _ := fixture(t)
		root := createSource(t, s, sourceApproval(p))
		childOf := root.Approval
		childOf.ParentRecordID = root.ID
		child, childETag, err := s.CreateNestedRecord(t.Context(), root.ID, etagOf(t, s, root.ID), childOf, time.Time{})
		require.NoError(t, err)
		require.Equal(t, root.PolicyGeneration, child.PolicyGeneration, "a child inherits its parent's generation")
		_, err = s.AdvancePolicyGeneration(t.Context(), root.PolicyGeneration+1)
		require.NoError(t, err)
		_, _, err = s.CreateNestedRecord(t.Context(), root.ID, etagOf(t, s, root.ID), childOf, time.Time{})
		require.ErrorIs(t, err, ErrStalePolicyGeneration)
		_, _, err = s.CreateOperation(t.Context(), child.ID, childETag, bind(t, ownedResource, ownedWrite))
		require.ErrorIs(t, err, ErrStalePolicyGeneration)
	})
}

// TestLegacyRecordWithoutGenerationFailsClosed covers source records written
// before policy generations existed: they stay readable, so revocation and
// cleanup still find them, but they authorize nothing.
func TestLegacyRecordWithoutGenerationFailsClosed(t *testing.T) {
	f, a, _ := newControllerFixture(t)
	sourceGeneration(t, a)
	now := *f.now
	legacy := model.Record{ID: "12121212-1212-4212-8212-121212121212", Approval: subjectApproval(t, f, sourceProvenance()),
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), Status: model.RecordActive}
	storeRecord(t, f.store, legacy)
	read, etag, err := f.store.GetRecord(t.Context(), legacy.ID)
	require.NoError(t, err)
	require.Zero(t, read.PolicyGeneration)
	_, _, err = f.store.CreateOperation(t.Context(), legacy.ID, etag, bind(t, ownedResource, ownedWrite))
	require.ErrorIs(t, err, ErrStalePolicyGeneration)
	_, _, err = f.store.FindActiveRecord(t.Context(), legacy.Approval)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	ended, err := f.store.RevokeObject(t.Context(), sourceCluster, sourceProvenance().Namespace, sourceUID)
	require.NoError(t, err)
	require.Equal(t, []string{legacy.ID}, ended, "revocation still ends a legacy record")
}

func TestGetRecordRejectsInvalidGeneration(t *testing.T) {
	for name, tc := range map[string]struct {
		approval   model.Approval
		generation uint64
	}{
		"unbound record": {approval(), 1},
		"out of range":   {sourceApproval(sourceProvenance()), model.MaxPolicyGeneration + 2},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := fixture(t)
			storeRecord(t, s, model.Record{ID: "13131313-1313-4313-8313-131313131313", Approval: tc.approval, CreatedAt: *now,
				ExpiresAt: now.Add(time.Hour), Status: model.RecordActive, PolicyGeneration: tc.generation})
			_, _, err := s.GetRecord(t.Context(), "13131313-1313-4313-8313-131313131313")
			require.ErrorIs(t, err, &database.ErrInvalid{})
		})
	}
}

// generationReadFailure fails every policy generation read.
type generationReadFailure struct {
	recordStore
	err error
}

func (s generationReadFailure) PolicyGeneration(context.Context) (uint64, error) { return 0, s.err }

func TestAuthorityPolicyGeneration(t *testing.T) {
	t.Run("stale poll", func(t *testing.T) {
		f, a, _ := newControllerFixture(t)
		record := issueSource(t, a)
		anchor := anchorFor(t, a, record.ID)
		op := &model.Operation{RecordID: record.ID, ParentOperationID: anchor.Envelope.OperationID}
		req := httptest.NewRequest(http.MethodGet, authorityTarget, nil)
		require.NoError(t, a.checkPoll(t.Context(), anchor, req, op))
		_, err := f.store.AdvancePolicyGeneration(t.Context(), record.PolicyGeneration+1)
		require.NoError(t, err)
		err = a.checkPoll(t.Context(), anchor, req, op)
		requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
		require.ErrorIs(t, err, ErrStalePolicyGeneration)
	})
	t.Run("generation read fails", func(t *testing.T) {
		_, a, _ := newControllerFixture(t)
		record := issueSource(t, a)
		anchor := anchorFor(t, a, record.ID)
		a.options.Store = generationReadFailure{recordStore: a.options.Store, err: errors.New("database unavailable")}
		requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), v1.CodeAuthorizationUnavailable)
	})
}

// TestStaleReplicaCannotIssueAfterNarrowing reproduces two controller
// replicas sharing one store. Replica A narrows a namespace mapping: it
// advances the generation, publishes, and revokes. Replica B still holds the
// old policy and its old generation; it can neither issue a record nor use
// one it issued earlier.
func TestStaleReplicaCannotIssueAfterNarrowing(t *testing.T) {
	f, replicaA, v := newControllerFixture(t)
	replicaB := controllerAuthority(t, f, v, f)
	oldGeneration := sourceGeneration(t, replicaB)
	earlier, err := replicaB.IssueSource(t.Context(), authorityRequest(), sourceProvenance(), oldGeneration, admitAll)
	require.NoError(t, err)
	earlierAnchor := anchorFor(t, replicaB, earlier.ID)
	require.NoError(t, replicaB.CheckCallback(t.Context(), earlierAnchor, authorityRequest()))

	// Replica A narrows the mapping so the namespace is still admitted for a
	// different reason; RevokeNamespace keeps records the new policy allows.
	newGeneration, err := f.store.AdvancePolicyGeneration(t.Context(), oldGeneration+1)
	require.NoError(t, err)
	ended, err := f.store.RevokeNamespace(t.Context(), sourceCluster, sourceProvenance().Namespace, func(model.Approval) bool { return true })
	require.NoError(t, err)
	require.Empty(t, ended, "the new policy still allows the earlier record")

	// Replica B's admission still reflects the old mapping and admits.
	_, err = replicaB.IssueSource(t.Context(), authorityRequest(), sourceProvenance(), oldGeneration, admitAll)
	requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
	require.ErrorIs(t, err, ErrStalePolicyGeneration)
	requireAuthorityCode(t, replicaB.CheckCallback(t.Context(), earlierAnchor, authorityRequest()), v1.CodeExecutionRecordNotActive)
	_, _, err = f.store.CreateOperation(t.Context(), earlier.ID, etagOf(t, f.store, earlier.ID), bind(t, ownedResource, ownedWrite))
	require.ErrorIs(t, err, ErrStalePolicyGeneration)

	// Replica B cannot move the generation back to its own.
	current, err := f.store.AdvancePolicyGeneration(t.Context(), oldGeneration)
	require.ErrorIs(t, err, ErrStalePolicyGeneration)
	require.Equal(t, newGeneration, current)

	// Once reloaded, either replica issues under the new generation.
	record, err := replicaA.IssueSource(t.Context(), authorityRequest(), sourceProvenance(), current, admitAll)
	require.NoError(t, err)
	require.Equal(t, newGeneration, record.PolicyGeneration)
	require.NoError(t, replicaB.CheckCallback(t.Context(), anchorFor(t, replicaB, record.ID), authorityRequest()))
}

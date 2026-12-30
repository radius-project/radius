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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/database/postgres"
	"github.com/stretchr/testify/require"
)

const (
	worker = "dynamic-rp.radius-system.svc"
	other  = "applications-rp.radius-system.svc"
)

func TestDuplicateDeliveryReplaysThroughReceiverChecks(t *testing.T) {
	for _, status := range []model.OperationStatus{model.OperationSucceeded, model.OperationFailed} {
		t.Run(string(status), func(t *testing.T) {
			s, now := fixture(t)
			clock := func() time.Time { return *now }
			env, _ := queuedOperation(t, s, approval())
			const ucp = "ucp.radius-system.svc"
			ucpVerifier, err := model.NewUCPRequestVerifier(s.Reader, callerIdentity{ucp, true}, clock, ucp, worker)
			require.NoError(t, err)
			queueVerifier, err := model.NewQueuedWorkVerifier(s.Reader, clock, worker)
			require.NoError(t, err)
			attempt := claim(t, s, env)
			result := json.RawMessage(`{"n":18446744073709551615,"d":0.1000000000000000055511151231257827}`)
			_, err = s.CompleteOperation(t.Context(), env, worker, attempt, status, result)
			require.NoError(t, err)
			before := stored(t, s, env).ETag
			for name, verify := range map[string]func(context.Context, model.Envelope, model.RoutedWork) (*model.OperationRead, error){
				"from UCP": ucpVerifier.VerifyFromUCP,
				"queued":   queueVerifier.VerifyQueued,
			} {
				t.Run(name, func(t *testing.T) {
					_, err := verify(t.Context(), env, routedWork())
					require.NoError(t, err)
					c, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
					require.NoError(t, err)
					require.Equal(t, ClaimCompleted, c.Outcome)
					require.Equal(t, string(result), string(c.Operation.Result))
					require.Equal(t, before, c.ETag)
					altered := routedWork()
					altered.Input.Body = []byte(`{"properties":{"evil":true}}`)
					_, err = verify(t.Context(), env, altered)
					requireCode(t, err, v1.CodeOperationInputMismatch)
				})
			}
			require.Equal(t, before, stored(t, s, env).ETag)
			requireCode(t, holderCheck(t, s, clock, worker, env, attempt), v1.CodeOperationNotAssigned)
		})
	}
}

func routedWork() model.RoutedWork {
	input := model.Input{Method: "PUT", Path: "/resource", APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{}}`)}
	return model.RoutedWork{ResourceID: "/resource", Action: "write", Input: input}
}

// queuedOperation creates an active record and one queued operation.
func queuedOperation(t *testing.T, s *Store, a model.Approval) (model.Envelope, string) {
	t.Helper()
	r, etag, err := s.CreateRecord(t.Context(), a, time.Time{})
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.NoError(t, err)
	return op.Envelope(), etag
}

func claim(t *testing.T, s *Store, env model.Envelope) model.Attempt {
	t.Helper()
	c, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, c.Outcome)
	return c.Attempt()
}

func stored(t *testing.T, s *Store, env model.Envelope) *model.OperationRead {
	t.Helper()
	read, err := s.GetOperation(t.Context(), env.RecordID, env.OperationID)
	require.NoError(t, err)
	return read
}

type callerIdentity struct {
	name     string
	verified bool
}

func (c callerIdentity) VerifiedComponent(context.Context) (string, bool) { return c.name, c.verified }

// holderCheck runs the later-hop check a credential broker or data-access
// service performs, against the same store the claim wrote.
func holderCheck(t *testing.T, s *Store, now func() time.Time, caller string, env model.Envelope, attempt model.Attempt) error {
	t.Helper()
	v, err := model.NewAssignedCallerVerifier(s.Reader, callerIdentity{caller, true}, now)
	require.NoError(t, err)
	_, err = v.VerifyAssignedCaller(t.Context(), env, attempt, routedWork())
	return err
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	denied, ok := errors.AsType[*authz.DeniedError](err)
	require.True(t, ok, "expected denial, got %v", err)
	require.Equal(t, code, denied.Code)
}

func TestCreateOperationAssignsAsyncOperationID(t *testing.T) {
	s, _ := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	read := stored(t, s, env)
	async := read.Operation.AsyncOperationID
	parsed, err := uuid.Parse(async)
	require.NoError(t, err)
	require.Equal(t, parsed.String(), async)
	require.NotEqual(t, read.Operation.ID, async)
	require.Nil(t, read.Operation.Lease)

	attempt := claim(t, s, env)
	_, err = s.CompleteOperation(t.Context(), env, worker, attempt, model.OperationSucceeded, nil)
	require.NoError(t, err)
	require.Equal(t, async, stored(t, s, env).Operation.AsyncOperationID, "the async operation ID is immutable")
}

func TestClaimQueuedOperation(t *testing.T) {
	s, now := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	c, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, c.Outcome)
	require.Equal(t, model.OperationRunning, c.Operation.Status)
	require.NotEmpty(t, c.ETag)
	lease := c.Operation.Lease
	require.NotNil(t, lease)
	require.Equal(t, worker, lease.Holder)
	require.Equal(t, uint64(1), lease.Generation)
	require.Equal(t, now.Add(DefaultLeaseDuration), lease.ExpiresAt)
	_, err = uuid.Parse(lease.AttemptID)
	require.NoError(t, err)
	require.True(t, lease.Matches(worker, c.Attempt()))
	require.Equal(t, uint64(1), c.Attempt().Generation)
	require.Equal(t, *lease, *stored(t, s, env).Operation.Lease)

	// A second delivery while the lease is held stops without running.
	_, err = s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrLeaseHeld)
	require.Equal(t, *lease, *stored(t, s, env).Operation.Lease)
}

func TestClaimRejectsExpiryDuringSave(t *testing.T) {
	db := &saveHookDB{Client: inmemory.NewClient()}
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	s := NewStore(db, func() time.Time { return now })
	env, _ := queuedOperation(t, s, approval())
	db.beforeSave = func(*database.Object) { now = now.Add(DefaultLeaseDuration) }
	c, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrLeaseExpired)
	require.Nil(t, c, "a committed expired attempt must not authorize work")
	require.Equal(t, model.OperationRunning, stored(t, s, env).Operation.Status)
	now = now.Add(LeaseReclaimMargin)
	c, err = s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, uint64(2), c.Attempt().Generation)
}

func TestClaimRequiresRecordPair(t *testing.T) {
	for _, status := range []model.OperationStatus{model.OperationQueued, model.OperationSucceeded} {
		for _, pairs := range [][]model.ActionTarget{
			nil,
			{{Action: "write", Target: "/other"}, {Action: "delete", Target: "/resource"}},
		} {
			for _, field := range []string{"bounds", "routes"} {
				t.Run(string(status)+field+fmt.Sprint(pairs), func(t *testing.T) {
					s, _ := fixture(t)
					env, _ := queuedOperation(t, s, approval())
					read := stored(t, s, env)
					read.Operation.Status = status
					_, err := s.saveOperation(t.Context(), read)
					require.NoError(t, err)
					if field == "bounds" {
						read.Record.Approval.Bounds = pairs
					} else {
						read.Record.Approval.Routes = pairs
					}
					key, err := model.RecordKey(env.RecordID)
					require.NoError(t, err)
					require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: read.Record}))
					before := stored(t, s, env).ETag
					c, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
					require.ErrorIs(t, err, ErrInputMismatch)
					require.Nil(t, c)
					require.Equal(t, before, stored(t, s, env).ETag)
				})
			}
		}
	}
}

func TestOperationReadCannotImpersonateClaimWinner(t *testing.T) {
	s, now := fixture(t)
	replica := NewStore(s.db, func() time.Time { return *now })
	env, _ := queuedOperation(t, s, approval())
	winner := claim(t, s, env)
	read := stored(t, replica, env)
	loser := model.Attempt{ID: read.Operation.Lease.AttemptID, Generation: read.Operation.Lease.Generation}
	raw, err := json.Marshal(read.Operation)
	require.NoError(t, err)
	require.NotEmpty(t, winner.Proof)
	require.NotContains(t, string(raw), winner.Proof, "ordinary reads must expose only the digest")
	_, err = replica.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrLeaseHeld)
	_, err = replica.ExtendLease(t.Context(), env, worker, loser, DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrNotLeaseHolder)
	require.ErrorIs(t, replica.ReleaseLease(t.Context(), env, worker, loser), ErrNotLeaseHolder)
	_, err = replica.CompleteOperation(t.Context(), env, worker, loser, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, ErrNotLeaseHolder)
	requireCode(t, holderCheck(t, replica, func() time.Time { return *now }, worker, env, loser), v1.CodeOperationNotAssigned)
	for _, proof := range []string{read.Operation.Lease.ProofDigest, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", winner.Proof + "="} {
		forged := loser
		forged.Proof = proof
		_, err = replica.ExtendLease(t.Context(), env, worker, forged, DefaultLeaseDuration)
		require.ErrorIs(t, err, ErrNotLeaseHolder)
		require.ErrorIs(t, replica.ReleaseLease(t.Context(), env, worker, forged), ErrNotLeaseHolder)
		_, err = replica.CompleteOperation(t.Context(), env, worker, forged, model.OperationSucceeded, nil)
		require.ErrorIs(t, err, ErrNotLeaseHolder)
		requireCode(t, holderCheck(t, replica, func() time.Time { return *now }, worker, env, forged), v1.CodeOperationNotAssigned)
	}
	require.Equal(t, read.ETag, stored(t, s, env).ETag)
	_, err = s.ExtendLease(t.Context(), env, worker, winner, DefaultLeaseDuration)
	require.NoError(t, err)
	require.NoError(t, s.ReleaseLease(t.Context(), env, worker, winner))
	released := stored(t, s, env)
	require.ErrorIs(t, replica.ReleaseLease(t.Context(), env, worker, loser), ErrNotLeaseHolder)
	require.NoError(t, s.ReleaseLease(t.Context(), env, worker, winner))
	require.Equal(t, released.ETag, stored(t, s, env).ETag, "winning repeat release is a no-op")
	next := claim(t, s, env)
	require.NotEqual(t, winner.Proof, next.Proof)
	stolen := next
	stolen.Proof = winner.Proof
	_, err = s.ExtendLease(t.Context(), env, worker, stolen, DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrNotLeaseHolder)
	_, err = s.CompleteOperation(t.Context(), env, worker, next, model.OperationSucceeded, nil)
	require.NoError(t, err)
	c, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.NoError(t, err)
	require.Empty(t, c.Attempt(), "completed replay must not disclose a proof")
}

func TestClaimRejectsInvalidRequests(t *testing.T) {
	s, _ := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	cases := map[string]struct {
		component string
		mutate    func(*model.RoutedWork)
		lease     time.Duration
		want      error
	}{
		"another component":      {other, nil, DefaultLeaseDuration, ErrNotAssigned},
		"noncanonical component": {"dynamic-rp", nil, DefaultLeaseDuration, &database.ErrInvalid{}},
		"zero lease":             {worker, nil, 0, &database.ErrInvalid{}},
		"lease above maximum":    {worker, nil, MaxLeaseDuration + time.Nanosecond, &database.ErrInvalid{}},
		"altered body": {worker, func(w *model.RoutedWork) {
			w.Input.Body = []byte(`{"properties":{"evil":true}}`)
		}, DefaultLeaseDuration, ErrInputMismatch},
		"malformed body": {worker, func(w *model.RoutedWork) {
			w.Input.Body = []byte(`{`)
		}, DefaultLeaseDuration, ErrInputMismatch},
		"different resource": {worker, func(w *model.RoutedWork) { w.ResourceID = "/other" }, DefaultLeaseDuration, ErrInputMismatch},
		"different action":   {worker, func(w *model.RoutedWork) { w.Action = "delete" }, DefaultLeaseDuration, ErrInputMismatch},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := routedWork()
			if tc.mutate != nil {
				tc.mutate(&w)
			}
			_, err := s.ClaimOperation(t.Context(), env, tc.component, w, tc.lease)
			require.ErrorIs(t, err, tc.want)
			read := stored(t, s, env)
			require.Equal(t, model.OperationQueued, read.Operation.Status)
			require.Nil(t, read.Operation.Lease)
		})
	}
	t.Run("unknown operation", func(t *testing.T) {
		_, err := s.ClaimOperation(t.Context(), model.Envelope{RecordID: env.RecordID, OperationID: uuid.NewString()}, worker, routedWork(), DefaultLeaseDuration)
		require.ErrorIs(t, err, &database.ErrNotFound{})
	})
	t.Run("operation under another record", func(t *testing.T) {
		otherEnv, _ := queuedOperation(t, s, approval())
		_, err := s.ClaimOperation(t.Context(), model.Envelope{RecordID: otherEnv.RecordID, OperationID: env.OperationID}, worker, routedWork(), DefaultLeaseDuration)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	})
	t.Run("nested record under an ended parent", func(t *testing.T) {
		c := createChain(t, s)
		nested := queueOn(t, s, c.child.ID)
		endDirectly(t, s, c.root.ID, model.RecordRevoked)
		_, err := s.ClaimOperation(t.Context(), nested, worker, routedWork(), DefaultLeaseDuration)
		require.ErrorIs(t, err, ErrNotActive)
		require.ErrorIs(t, err, model.ErrParentNotActive)
	})
}

func TestClaimMatchesCanonicalIdentifiers(t *testing.T) {
	for _, tc := range []struct {
		name             string
		bound, presented string
		wantMismatch     bool
	}{
		{"long s presented", "list", "li\u017ft", true},
		{"ASCII case", "LIST", "list", false},
		{"Kelvin presented", "key", "\u212aey", false},
	} {
		for _, field := range []string{"resource", "action"} {
			t.Run(tc.name+"/"+field, func(t *testing.T) {
				s, _ := fixture(t)
				work := routedWork()
				resource, action := work.ResourceID, work.Action
				if field == "resource" {
					resource, work.ResourceID = "/"+tc.bound, "/"+tc.presented
				} else {
					action, work.Action = tc.bound, tc.presented
				}
				recordApproval := approval()
				recordApproval.Actions, recordApproval.Targets = []string{action}, []string{resource}
				recordApproval.Bounds = []model.ActionTarget{{Action: action, Target: resource}}
				recordApproval.Routes = recordApproval.Bounds
				r, etag, err := s.CreateRecord(t.Context(), recordApproval, time.Time{})
				require.NoError(t, err)
				bound, err := model.BindInput(resource, action, worker, work.Input)
				require.NoError(t, err)
				op, before, err := s.CreateOperation(t.Context(), r.ID, etag, bound)
				require.NoError(t, err)
				c, err := s.ClaimOperation(t.Context(), op.Envelope(), worker, work, DefaultLeaseDuration)
				if tc.wantMismatch {
					require.ErrorIs(t, err, ErrInputMismatch)
					require.Nil(t, c)
					read := stored(t, s, op.Envelope())
					require.Equal(t, before, read.ETag)
					require.Equal(t, model.OperationQueued, read.Operation.Status)
					require.Nil(t, read.Operation.Lease)
				} else {
					require.NoError(t, err)
					require.Equal(t, ClaimAcquired, c.Outcome)
				}
			})
		}
	}
}

func TestClaimRaceExactlyOneWins(t *testing.T) {
	for name, setup := range map[string]func(*testing.T, *Store, *time.Time, model.Envelope){
		"queued":        func(*testing.T, *Store, *time.Time, model.Envelope) {},
		"expired lease": expireLease,
	} {
		t.Run(name, func(t *testing.T) {
			db := inmemory.NewClient()
			now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
			var mu sync.Mutex
			clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
			s := NewStore(db, clock)
			env, _ := queuedOperation(t, s, approval())
			// Setup runs before the contenders start, so it needs no lock.
			setup(t, s, &now, env)
			before := stored(t, s, env).Operation.Lease

			const contenders = 16
			var wg sync.WaitGroup
			start := make(chan struct{})
			results := make(chan error, contenders)
			claims := make(chan *Claim, contenders)
			for range contenders {
				wg.Go(func() {
					<-start
					c, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
					results <- err
					if err == nil {
						claims <- c
					} else if c != nil {
						t.Error("losing claim disclosed a claim response")
					}
				})
			}
			close(start)
			wg.Wait()
			close(results)
			close(claims)
			won := 0
			for err := range results {
				switch {
				case err == nil:
					won++
				case errors.Is(err, &database.ErrConcurrency{}), errors.Is(err, ErrLeaseHeld):
				default:
					t.Fatalf("unexpected claim error: %v", err)
				}
			}
			require.Equal(t, 1, won)
			winner := <-claims
			lease := stored(t, s, env).Operation.Lease
			require.True(t, lease.Matches(worker, winner.Attempt()))
			want := uint64(1)
			if before != nil {
				want = before.Generation + 1
				require.NotEqual(t, before.ProofDigest, lease.ProofDigest)
			}
			require.Equal(t, want, lease.Generation)
		})
	}
}

// expireLease claims the operation and advances the clock past its lease and
// reclaim margin, as if the first worker crashed.
func expireLease(t *testing.T, s *Store, now *time.Time, env model.Envelope) {
	claim(t, s, env)
	*now = stored(t, s, env).Operation.Lease.ExpiresAt.Add(LeaseReclaimMargin)
}

func TestReclaimExpiredLeaseFencesStaleHolder(t *testing.T) {
	s, now := fixture(t)
	clock := func() time.Time { return *now }
	env, _ := queuedOperation(t, s, approval())
	first := claim(t, s, env)
	require.NoError(t, holderCheck(t, s, clock, worker, env, first))
	expires := stored(t, s, env).Operation.Lease.ExpiresAt

	// The old holder loses the lease at expiresAt, but nobody may reclaim it
	// until the clock-skew margin has also passed.
	*now = expires
	requireCode(t, holderCheck(t, s, clock, worker, env, first), v1.CodeOperationNotAssigned)
	*now = expires.Add(LeaseReclaimMargin - time.Nanosecond)
	_, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrLeaseHeld)

	*now = expires.Add(LeaseReclaimMargin)
	second := claim(t, s, env)
	require.Equal(t, first.Generation+1, second.Generation)
	require.NotEqual(t, first.ID, second.ID)
	require.NoError(t, holderCheck(t, s, clock, worker, env, second))

	// Every path the stale attempt could use is now fenced by the generation.
	requireCode(t, holderCheck(t, s, clock, worker, env, first), v1.CodeOperationNotAssigned)
	_, err = s.ExtendLease(t.Context(), env, worker, first, DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrNotLeaseHolder)
	require.ErrorIs(t, s.ReleaseLease(t.Context(), env, worker, first), ErrNotLeaseHolder)
	_, err = s.CompleteOperation(t.Context(), env, worker, first, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, ErrNotLeaseHolder)
	// The same attempt ID with an old generation, or a forged newer one, is stale too.
	for _, forged := range []model.Attempt{{ID: second.ID, Generation: first.Generation}, {ID: second.ID, Generation: second.Generation + 1}, {}} {
		requireCode(t, holderCheck(t, s, clock, worker, env, forged), v1.CodeOperationNotAssigned)
		_, err = s.CompleteOperation(t.Context(), env, worker, forged, model.OperationSucceeded, nil)
		require.ErrorIs(t, err, ErrNotLeaseHolder)
	}
	require.Equal(t, model.OperationRunning, stored(t, s, env).Operation.Status)
}

func TestExtendLease(t *testing.T) {
	s, now := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	attempt := claim(t, s, env)
	record := stored(t, s, env).Record

	*now = now.Add(time.Minute)
	lease, err := s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, now.Add(DefaultLeaseDuration), lease.ExpiresAt)
	require.True(t, lease.Matches(worker, attempt), "extension keeps the attempt, generation and proof")
	read := stored(t, s, env)
	require.Equal(t, *lease, *read.Operation.Lease)
	require.Equal(t, record.ExpiresAt, read.Record.ExpiresAt, "a lease never extends the approval")

	for name, tc := range map[string]struct {
		component string
		attempt   model.Attempt
		lease     time.Duration
		want      error
	}{
		"another component":   {other, attempt, DefaultLeaseDuration, ErrNotAssigned},
		"wrong attempt":       {worker, model.Attempt{ID: uuid.NewString(), Generation: attempt.Generation}, DefaultLeaseDuration, ErrNotLeaseHolder},
		"wrong generation":    {worker, model.Attempt{ID: attempt.ID, Generation: attempt.Generation + 1}, DefaultLeaseDuration, ErrNotLeaseHolder},
		"zero lease":          {worker, attempt, 0, &database.ErrInvalid{}},
		"lease above maximum": {worker, attempt, MaxLeaseDuration + time.Nanosecond, &database.ErrInvalid{}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.ExtendLease(t.Context(), env, tc.component, tc.attempt, tc.lease)
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, *lease, *stored(t, s, env).Operation.Lease)
		})
	}

	t.Run("expired lease is not revived", func(t *testing.T) {
		s, now := fixture(t)
		env, _ := queuedOperation(t, s, approval())
		attempt := claim(t, s, env)
		*now = stored(t, s, env).Operation.Lease.ExpiresAt
		_, err := s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
		require.ErrorIs(t, err, ErrLeaseExpired)
	})
	t.Run("extension admitted before expiry may commit after expiry", func(t *testing.T) {
		now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
		clock := func() time.Time { return now }
		db := &saveHookDB{Client: inmemory.NewClient()}
		s := NewStore(db, clock)
		env, _ := queuedOperation(t, s, approval())
		attempt := claim(t, s, env)
		expiry := stored(t, s, env).Operation.Lease.ExpiresAt
		now = expiry.Add(-time.Millisecond)
		db.beforeSave = func(*database.Object) {
			now = expiry.Add(time.Millisecond)
			requireCode(t, holderCheck(t, s, clock, worker, env, attempt), v1.CodeOperationNotAssigned)
		}
		lease, err := s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
		require.NoError(t, err)
		require.Nil(t, db.beforeSave, "the save crossed the prior expiry")
		require.True(t, lease.Matches(worker, attempt))
		require.NoError(t, holderCheck(t, s, clock, worker, env, attempt))
		_, err = s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
		require.ErrorIs(t, err, ErrLeaseHeld)
	})
	t.Run("final operation is not revived", func(t *testing.T) {
		s, _ := fixture(t)
		env, _ := queuedOperation(t, s, approval())
		attempt := claim(t, s, env)
		_, err := s.CompleteOperation(t.Context(), env, worker, attempt, model.OperationFailed, nil)
		require.NoError(t, err)
		_, err = s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
		require.ErrorIs(t, err, ErrOperationFinal)
		require.Equal(t, model.OperationFailed, stored(t, s, env).Operation.Status)
	})
}

func TestLeaseNeverOutlivesRecord(t *testing.T) {
	s, now := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), now.Add(time.Minute))
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.NoError(t, err)
	env := op.Envelope()
	attempt := claim(t, s, env)
	require.Equal(t, r.ExpiresAt, stored(t, s, env).Operation.Lease.ExpiresAt)
	*now = now.Add(30 * time.Second)
	lease, err := s.ExtendLease(t.Context(), env, worker, attempt, MaxLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, r.ExpiresAt, lease.ExpiresAt)
	got, _, err := s.GetRecord(t.Context(), r.ID)
	require.NoError(t, err)
	require.Equal(t, r.ExpiresAt, got.ExpiresAt)

	*now = r.ExpiresAt
	_, err = s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrNotActive)
	_, err = s.CompleteOperation(t.Context(), env, worker, attempt, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, ErrNotActive)
}

func TestReleaseLease(t *testing.T) {
	s, now := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	attempt := claim(t, s, env)
	require.ErrorIs(t, s.ReleaseLease(t.Context(), env, other, attempt), ErrNotAssigned)
	require.ErrorIs(t, s.ReleaseLease(t.Context(), env, worker, model.Attempt{ID: uuid.NewString(), Generation: 1}), ErrNotLeaseHolder)

	// Release hands the operation back to the queue. The released lease stays
	// as history so the next claim's generation keeps increasing.
	require.NoError(t, s.ReleaseLease(t.Context(), env, worker, attempt))
	read := stored(t, s, env)
	require.Equal(t, model.OperationQueued, read.Operation.Status)
	require.True(t, read.Operation.Lease.Matches(worker, attempt))
	require.Equal(t, *now, read.Operation.Lease.ExpiresAt)
	require.NoError(t, s.ReleaseLease(t.Context(), env, worker, attempt), "a repeated release is a no-op")
	require.Equal(t, read.ETag, stored(t, s, env).ETag)

	// The released attempt is denied at once, without waiting for a clock.
	requireCode(t, holderCheck(t, s, func() time.Time { return *now }, worker, env, attempt), v1.CodeOperationNotAssigned)
	_, err := s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrNotLeaseHolder)
	_, err = s.CompleteOperation(t.Context(), env, worker, attempt, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, ErrNotLeaseHolder)

	// The worker claims immediately with the next generation; the frontend's
	// attempt stays stale.
	next := claim(t, s, env)
	require.Equal(t, attempt.Generation+1, next.Generation)
	require.NotEqual(t, attempt.ID, next.ID)
	require.ErrorIs(t, s.ReleaseLease(t.Context(), env, worker, attempt), ErrNotLeaseHolder)
	requireCode(t, holderCheck(t, s, func() time.Time { return *now }, worker, env, attempt), v1.CodeOperationNotAssigned)
	require.NoError(t, holderCheck(t, s, func() time.Time { return *now }, worker, env, next))
}

func TestReleaseExpiredLeaseIsNoOp(t *testing.T) {
	s, now := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	attempt := claim(t, s, env)
	*now = stored(t, s, env).Operation.Lease.ExpiresAt
	before := stored(t, s, env)
	require.NoError(t, s.ReleaseLease(t.Context(), env, worker, attempt))
	after := stored(t, s, env)
	require.Equal(t, model.OperationRunning, after.Operation.Status, "an expired lease is reclaimed, not handed off")
	require.Equal(t, before.ETag, after.ETag)
	_, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrLeaseHeld, "reclaim still waits out the margin")
}

// TestFrontendHandOff is the synchronous and pre-claim path: the frontend
// claims, writes as holder, releases, and the worker claims.
func TestFrontendHandOff(t *testing.T) {
	limit := 10 * time.Minute
	a := approval()
	a.QueueWaitLimit = &limit
	s, now := fixture(t)
	env, _ := queuedOperation(t, s, a)
	created := stored(t, s, env).Operation.CreatedAt

	frontend := claim(t, s, env)
	require.NoError(t, holderCheck(t, s, func() time.Time { return *now }, worker, env, frontend))
	require.NoError(t, s.ReleaseLease(t.Context(), env, worker, frontend))

	// The queue-wait limit runs from creation and does not reset at hand-off.
	*now = created.Add(limit)
	_, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrQueueWaitExceeded)
	require.Equal(t, model.OperationQueued, stored(t, s, env).Operation.Status)

	*now = created.Add(limit - time.Nanosecond)
	workerAttempt := claim(t, s, env)
	require.Equal(t, frontend.Generation+1, workerAttempt.Generation)
}

func TestCompleteOperation(t *testing.T) {
	for _, status := range []model.OperationStatus{model.OperationSucceeded, model.OperationFailed, model.OperationCancelled} {
		t.Run(string(status), func(t *testing.T) {
			s, _ := fixture(t)
			env, _ := queuedOperation(t, s, approval())
			attempt := claim(t, s, env)
			result := json.RawMessage(`{"done":true}`)

			_, err := s.CompleteOperation(t.Context(), env, other, attempt, status, result)
			require.ErrorIs(t, err, ErrNotAssigned)
			_, err = s.CompleteOperation(t.Context(), env, worker, model.Attempt{ID: uuid.NewString(), Generation: 1}, status, result)
			require.ErrorIs(t, err, ErrNotLeaseHolder)
			for _, bad := range []model.OperationStatus{model.OperationRunning, model.OperationQueued, "unknown"} {
				_, err = s.CompleteOperation(t.Context(), env, worker, attempt, bad, nil)
				require.ErrorIs(t, err, &database.ErrInvalid{})
			}
			_, err = s.CompleteOperation(t.Context(), env, worker, attempt, status, json.RawMessage(`{`))
			require.ErrorIs(t, err, &database.ErrInvalid{})
			require.Equal(t, model.OperationRunning, stored(t, s, env).Operation.Status)

			op, err := s.CompleteOperation(t.Context(), env, worker, attempt, status, result)
			require.NoError(t, err)
			require.Equal(t, status, op.Status)
			read := stored(t, s, env)
			require.Equal(t, status, read.Operation.Status)
			require.JSONEq(t, string(result), string(read.Operation.Result))

			// Final states are irreversible for the holder and for UCP.
			for _, next := range []model.OperationStatus{model.OperationSucceeded, model.OperationFailed, model.OperationCancelled} {
				_, err = s.CompleteOperation(t.Context(), env, worker, attempt, next, nil)
				require.ErrorIs(t, err, ErrOperationFinal)
				_, err = s.TransitionOperation(t.Context(), env.RecordID, env.OperationID, read.ETag, next, nil)
				require.ErrorIs(t, err, &database.ErrInvalid{})
			}
			_, err = s.TransitionOperation(t.Context(), env.RecordID, env.OperationID, read.ETag, model.OperationRunning, nil)
			require.ErrorIs(t, err, &database.ErrInvalid{})
			require.Equal(t, read.ETag, stored(t, s, env).ETag)
		})
	}
}

func TestDuplicateDeliveryAfterTerminalState(t *testing.T) {
	for _, status := range []model.OperationStatus{model.OperationSucceeded, model.OperationFailed} {
		t.Run(string(status), func(t *testing.T) {
			s, now := fixture(t)
			env, _ := queuedOperation(t, s, approval())
			attempt := claim(t, s, env)
			_, err := s.CompleteOperation(t.Context(), env, worker, attempt, status, json.RawMessage(`{"result":"stored"}`))
			require.NoError(t, err)
			before := stored(t, s, env)

			*now = now.Add(time.Hour) // Long after the lease; the record is still active.
			c, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
			require.NoError(t, err)
			require.Equal(t, ClaimCompleted, c.Outcome)
			require.Equal(t, status, c.Operation.Status)
			require.JSONEq(t, `{"result":"stored"}`, string(c.Operation.Result))
			after := stored(t, s, env)
			require.Equal(t, before.ETag, after.ETag, "a duplicate never reruns or rewrites the operation")
			require.Equal(t, *before.Operation.Lease, *after.Operation.Lease)

			// An altered or misdirected redelivery is rejected, not answered.
			altered := routedWork()
			altered.Input.Body = []byte(`{"properties":{"evil":true}}`)
			_, err = s.ClaimOperation(t.Context(), env, worker, altered, DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrInputMismatch)
			_, err = s.ClaimOperation(t.Context(), env, other, routedWork(), DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrNotAssigned)
		})
	}
	t.Run("cancelled is rejected", func(t *testing.T) {
		s, _ := fixture(t)
		env, _ := queuedOperation(t, s, approval())
		_, err := s.TransitionOperation(t.Context(), env.RecordID, env.OperationID, stored(t, s, env).ETag, model.OperationCancelled, nil)
		require.NoError(t, err)
		_, err = s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
		require.ErrorIs(t, err, ErrOperationCancelled)
	})
}

func TestQueueWaitLimit(t *testing.T) {
	limit := 10 * time.Minute
	a := approval()
	a.QueueWaitLimit = &limit

	s, now := fixture(t)
	env, _ := queuedOperation(t, s, a)
	created := stored(t, s, env).Operation.CreatedAt
	*now = created.Add(limit)
	_, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrQueueWaitExceeded)
	require.Equal(t, model.OperationQueued, stored(t, s, env).Operation.Status)

	s, now = fixture(t)
	env, _ = queuedOperation(t, s, a)
	*now = now.Add(limit - time.Nanosecond)
	claim(t, s, env)
	// The limit bounds time spent queued. A crashed attempt's reclaim is bounded
	// by the record's expiry instead.
	*now = stored(t, s, env).Operation.Lease.ExpiresAt.Add(LeaseReclaimMargin)
	claim(t, s, env)
}

func TestEndRecordCancelsOpenOperations(t *testing.T) {
	for _, status := range []model.RecordStatus{model.RecordClosed, model.RecordRevoked, model.RecordExpired} {
		t.Run(string(status), func(t *testing.T) {
			s, now := fixture(t)
			clock := func() time.Time { return *now }
			r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
			require.NoError(t, err)
			envs := make([]model.Envelope, 3)
			for i := range envs {
				op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
				require.NoError(t, err)
				envs[i] = op.Envelope()
			}
			running, queued, done := envs[0], envs[1], envs[2]
			attempt := claim(t, s, running)
			doneAttempt := claim(t, s, done)
			_, err = s.CompleteOperation(t.Context(), done, worker, doneAttempt, model.OperationSucceeded, json.RawMessage(`{"kept":true}`))
			require.NoError(t, err)
			unrelated, _ := queuedOperation(t, s, approval())

			if status == model.RecordExpired {
				*now = r.ExpiresAt
			}
			_, err = s.EndRecord(t.Context(), r.ID, etag, status)
			require.NoError(t, err)

			require.Equal(t, model.OperationCancelled, stored(t, s, running).Operation.Status)
			require.Equal(t, model.OperationCancelled, stored(t, s, queued).Operation.Status)
			require.Equal(t, model.OperationSucceeded, stored(t, s, done).Operation.Status)
			require.JSONEq(t, `{"kept":true}`, string(stored(t, s, done).Operation.Result))
			require.Equal(t, model.OperationQueued, stored(t, s, unrelated).Operation.Status)

			// The holder's next step sees the end; nothing runs again.
			requireCode(t, holderCheck(t, s, clock, worker, running, attempt), v1.CodeExecutionRecordNotActive)
			_, err = s.ExtendLease(t.Context(), running, worker, attempt, DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrNotActive)
			_, err = s.CompleteOperation(t.Context(), running, worker, attempt, model.OperationSucceeded, nil)
			require.ErrorIs(t, err, ErrNotActive)
			_, err = s.ClaimOperation(t.Context(), queued, worker, routedWork(), DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrNotActive)
			_, err = s.ClaimOperation(t.Context(), done, worker, routedWork(), DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrNotActive)
		})
	}
}

func TestRefusedCompletionEndsHeldLease(t *testing.T) {
	s, now := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.NoError(t, err)
	env := op.Envelope()
	attempt := claim(t, s, env)
	*now = now.Add(time.Minute)
	_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordRevoked)
	require.NoError(t, err)
	held := *stored(t, s, env).Operation.Lease
	require.True(t, now.Before(held.ExpiresAt))

	// Neither another component nor a forged attempt can end the lease.
	_, err = s.CompleteOperation(t.Context(), env, other, attempt, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, ErrNotActive)
	forged := model.Attempt{ID: attempt.ID, Generation: attempt.Generation, Proof: "forged"}
	_, err = s.CompleteOperation(t.Context(), env, worker, forged, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, ErrNotActive)
	require.Equal(t, held, *stored(t, s, env).Operation.Lease)

	// The holder's refused completion ends its lease without changing the status.
	_, err = s.CompleteOperation(t.Context(), env, worker, attempt, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, ErrNotActive)
	read := stored(t, s, env)
	require.Equal(t, model.OperationCancelled, read.Operation.Status)
	require.Equal(t, *now, read.Operation.Lease.ExpiresAt)
	_, err = s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
	require.Error(t, err)
}

// saveHookDB runs a hook before the first conditional operation save, so a
// holder's write can interleave with UCP's cascade.
type saveHookDB struct {
	database.Client
	beforeSave func(*database.Object)
}

func (d *saveHookDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if hook := d.beforeSave; hook != nil {
		d.beforeSave = nil
		hook(obj)
	}
	return d.Client.Save(ctx, obj, opts...)
}

func TestCancelOpenOperationsRetriesConcurrentHolderWrite(t *testing.T) {
	db := &saveHookDB{Client: inmemory.NewClient()}
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	s := NewStore(db, func() time.Time { return now })
	env, recordETag := queuedOperation(t, s, approval())
	attempt := claim(t, s, env)
	recordKey, err := model.RecordKey(env.RecordID)
	require.NoError(t, err)
	opKey, err := model.OperationKey(env.OperationID)
	require.NoError(t, err)

	// A holder write admitted before the revocation lands between the
	// cascade's read and its conditional save.
	db.beforeSave = func(obj *database.Object) {
		require.Equal(t, recordKey, obj.ID)
		db.beforeSave = func(obj *database.Object) {
			require.Equal(t, opKey, obj.ID)
			read := stored(t, s, env)
			lease := *read.Operation.Lease
			lease.ExpiresAt = lease.ExpiresAt.Add(time.Second)
			read.Operation.Lease = &lease
			require.NoError(t, db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: opKey}, Data: read.Operation}, database.WithETag(read.ETag)))
		}
	}
	_, err = s.EndRecord(t.Context(), env.RecordID, recordETag, model.RecordRevoked)
	require.NoError(t, err)
	require.Nil(t, db.beforeSave, "the interleaved write ran")
	read := stored(t, s, env)
	require.Equal(t, model.OperationCancelled, read.Operation.Status)
	require.True(t, read.Operation.Lease.Matches(worker, attempt))
}

// TestHolderWritesRetryUCPOperationWrites checks that a holder's write that
// loses its conditional save to UCP's own write of the operation, such as
// pinning the output evidence of the provider's response, is retried from a
// fresh read and keeps both writes, while a retry after the record ends still
// fails as a first read of that state would.
func TestHolderWritesRetryUCPOperationWrites(t *testing.T) {
	evidence := []model.OutputDigest{{Output: "/properties/fromNumber", Digest: "digest"}}
	writes := map[string]func(s *Store, env model.Envelope, attempt model.Attempt) error{
		"complete": func(s *Store, env model.Envelope, attempt model.Attempt) error {
			_, err := s.CompleteOperation(t.Context(), env, worker, attempt, model.OperationSucceeded, nil)
			return err
		},
		"extend": func(s *Store, env model.Envelope, attempt model.Attempt) error {
			_, err := s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
			return err
		},
		"release": func(s *Store, env model.Envelope, attempt model.Attempt) error {
			return s.ReleaseLease(t.Context(), env, worker, attempt)
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			db := &saveHookDB{Client: inmemory.NewClient()}
			now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
			s := NewStore(db, func() time.Time { return now })
			env, _ := queuedOperation(t, s, approval())
			attempt := claim(t, s, env)
			db.beforeSave = func(*database.Object) {
				require.NoError(t, s.recordCallbackOutputs(t.Context(), env.RecordID, env.OperationID, false, evidence))
			}
			require.NoError(t, write(s, env, attempt))
			require.Nil(t, db.beforeSave, "the interleaved write ran")
			require.Equal(t, evidence, stored(t, s, env).Operation.Outputs)
		})
	}

	t.Run("complete after the record ends", func(t *testing.T) {
		db := &saveHookDB{Client: inmemory.NewClient()}
		now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
		s := NewStore(db, func() time.Time { return now })
		env, recordETag := queuedOperation(t, s, approval())
		attempt := claim(t, s, env)
		db.beforeSave = func(*database.Object) {
			_, err := s.EndRecord(t.Context(), env.RecordID, recordETag, model.RecordRevoked)
			require.NoError(t, err)
		}
		_, err := s.CompleteOperation(t.Context(), env, worker, attempt, model.OperationSucceeded, nil)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrOperationChanged)
		require.Equal(t, model.OperationCancelled, stored(t, s, env).Operation.Status)
	})
}

func TestCancelOpenOperationsFailureIsRetryable(t *testing.T) {
	db := inmemory.NewClient()
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	s := NewStore(db, func() time.Time { return now })
	env, recordETag := queuedOperation(t, s, approval())
	attempt := claim(t, s, env)

	err := s.CancelOpenOperations(t.Context(), env.RecordID)
	require.ErrorIs(t, err, &database.ErrInvalid{}, "an active record's operations are not cancelled")
	require.Equal(t, model.OperationRunning, stored(t, s, env).Operation.Status)

	// The record is ended, but saving the cancellation fails.
	broken := NewStore(&failOperationSaveDB{Client: db}, func() time.Time { return now })
	newETag, err := broken.EndRecord(t.Context(), env.RecordID, recordETag, model.RecordRevoked)
	require.ErrorIs(t, err, errUnavailable)
	require.NotEmpty(t, newETag, "the record end is reported even when the cascade is incomplete")
	r, _, err := s.GetRecord(t.Context(), env.RecordID)
	require.NoError(t, err)
	require.Equal(t, model.RecordRevoked, r.Status)

	// The uncancelled operation is still not runnable: every step reads the record.
	require.Equal(t, model.OperationRunning, stored(t, s, env).Operation.Status)
	requireCode(t, holderCheck(t, s, func() time.Time { return now }, worker, env, attempt), v1.CodeExecutionRecordNotActive)
	_, err = s.ExtendLease(t.Context(), env, worker, attempt, DefaultLeaseDuration)
	require.ErrorIs(t, err, ErrNotActive)

	require.NoError(t, s.CancelOpenOperations(t.Context(), env.RecordID))
	require.Equal(t, model.OperationCancelled, stored(t, s, env).Operation.Status)
	require.NoError(t, s.CancelOpenOperations(t.Context(), env.RecordID), "the cascade is idempotent")
}

func TestEndRecordCancelsTiedPageBoundary(t *testing.T) {
	db := &timestampPageDB{Client: inmemory.NewClient(), timestamps: map[string]int{}}
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	s := NewStore(db, func() time.Time { return now })
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	var operations []model.Envelope
	for range 101 {
		op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
		require.NoError(t, err)
		operations = append(operations, op.Envelope())
	}
	otherRecord, otherETag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	for range 150 {
		_, _, err := s.CreateOperation(t.Context(), otherRecord.ID, otherETag, operation())
		require.NoError(t, err)
	}
	lastKey, err := model.OperationKey(operations[100].OperationID)
	require.NoError(t, err)
	priorKey, err := model.OperationKey(operations[99].OperationID)
	require.NoError(t, err)
	db.timestamps[lastKey] = db.timestamps[priorKey]

	_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordRevoked)
	require.NoError(t, err)
	for _, env := range operations {
		require.Equal(t, model.OperationCancelled, stored(t, s, env).Operation.Status)
	}
	require.Equal(t, 4, db.queries, "one record page and three bounded operation pages, including unrelated rows")
	require.Zero(t, db.fullInventories)
	require.NoError(t, s.CancelOpenOperations(t.Context(), r.ID))
}

// timestampPageDB models the stable timestamp/ID order of PostgreSQL pages.
type timestampPageDB struct {
	database.Client
	timestamps      map[string]int
	queries         int
	fullInventories int
}

func (d *timestampPageDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if _, exists := d.timestamps[obj.ID]; !exists {
		d.timestamps[obj.ID] = len(d.timestamps)
	}
	return d.Client.Save(ctx, obj, opts...)
}

func (d *timestampPageDB) Query(ctx context.Context, q database.Query, opts ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	d.queries++
	all, err := d.Client.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	cfg := database.NewQueryConfig(opts...)
	if cfg.MaxQueryItemCount == 0 {
		d.fullInventories++
	}
	sort.Slice(all.Items, func(i, j int) bool {
		a, b := d.timestamps[all.Items[i].ID], d.timestamps[all.Items[j].ID]
		if a == b {
			return all.Items[i].ID < all.Items[j].ID
		}
		return a < b
	})
	after := 0
	if cfg.PaginationToken != "" {
		after, err = strconv.Atoi(cfg.PaginationToken)
		if err != nil {
			return nil, err
		}
	}
	out := &database.ObjectQueryResult{}
	out.Items = all.Items[after:]
	if cfg.MaxQueryItemCount > 0 && len(out.Items) >= cfg.MaxQueryItemCount {
		out.Items = out.Items[:cfg.MaxQueryItemCount]
		out.PaginationToken = strconv.Itoa(after + len(out.Items))
	}
	return out, nil
}

func TestEndRecordCancelsThroughPostgresQuery(t *testing.T) {
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	db := &postgresQueryDB{Client: inmemory.NewClient(), t: t}
	s := NewStore(db, func() time.Time { return now })
	env, etag := queuedOperation(t, s, approval())
	_, err := s.EndRecord(t.Context(), env.RecordID, etag, model.RecordRevoked)
	require.NoError(t, err)
	require.Equal(t, model.OperationCancelled, stored(t, s, env).Operation.Status)
	require.NoError(t, s.CancelOpenOperations(t.Context(), env.RecordID))
	require.Equal(t, 3, db.queries, "record cascade, operation cancellation and retry used the real adapter")
}

// postgresQueryDB uses the real PostgreSQL query adapter, with in-memory rows
// standing in for SQL results. All writes and point reads remain in memory.
type postgresQueryDB struct {
	database.Client
	t       *testing.T
	queries int
}

func (d *postgresQueryDB) Query(ctx context.Context, q database.Query, opts ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	d.queries++
	return postgres.NewPostgresClient(&operationQueryAPI{db: d, query: q}).Query(ctx, q, opts...)
}

type operationQueryAPI struct {
	postgres.PostgresAPI
	db    *postgresQueryDB
	query database.Query
}

func (a *operationQueryAPI) Query(ctx context.Context, _ string, args ...any) (pgx.Rows, error) {
	require.Nil(a.db.t, args[4].(*string), "cancellation must not use a timestamp cursor")
	require.NotNil(a.db.t, args[5].(*int), "cancellation must request a bounded page")
	require.Equal(a.db.t, 100, *args[5].(*int))
	all, err := a.db.Client.Query(ctx, a.query)
	if err != nil {
		return nil, err
	}
	return &operationQueryRows{items: all.Items}, nil
}

type operationQueryRows struct {
	pgx.Rows
	items []database.Object
	index int
}

func (r *operationQueryRows) Next() bool { r.index++; return r.index <= len(r.items) }
func (r *operationQueryRows) Err() error { return nil }
func (r *operationQueryRows) Close()     {}
func (r *operationQueryRows) Scan(dest ...any) error {
	obj := r.items[r.index-1]
	*dest[0].(*string) = obj.ID
	*dest[1].(*string) = obj.ETag
	*dest[2].(*any) = obj.Data
	timestamp := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	*dest[3].(**time.Time) = &timestamp
	*dest[4].(*string) = obj.ID
	return nil
}

type malformedCancellationDB struct{ database.Client }

func (d *malformedCancellationDB) Query(ctx context.Context, q database.Query, opts ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	page, err := d.Client.Query(ctx, q, opts...)
	if err == nil {
		page.Items = append([]database.Object{{Metadata: database.Metadata{ID: "broken-row"}, Data: "not-an-operation"}}, page.Items...)
	}
	return page, err
}

func TestCancelOpenOperationsContinuesAfterMalformedRow(t *testing.T) {
	s, now := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	*now = stored(t, s, env).Record.ExpiresAt
	s.db = &malformedCancellationDB{Client: s.db}
	err := s.CancelOpenOperations(t.Context(), env.RecordID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "broken-row")
	require.Equal(t, model.OperationCancelled, stored(t, s, env).Operation.Status)
}

func TestEndRecordCascadeContinuesAfterMalformedRows(t *testing.T) {
	s, _ := fixture(t)
	root, etag, err := s.CreateRecord(t.Context(), boundedApproval(), time.Time{})
	require.NoError(t, err)
	child, _, err := s.CreateNestedRecord(t.Context(), root.ID, etag, childApproval(root), time.Time{})
	require.NoError(t, err)
	rootOp := queueOn(t, s, root.ID)
	childOp := queueOn(t, s, child.ID)
	_, etag, err = s.GetRecord(t.Context(), root.ID)
	require.NoError(t, err)
	s.db = &malformedCancellationDB{Client: s.db}
	_, err = s.EndRecord(t.Context(), root.ID, etag, model.RecordRevoked)
	require.Error(t, err)
	require.Contains(t, err.Error(), "broken-row")
	require.Equal(t, model.RecordRevoked, recordStatus(t, s, child.ID))
	require.Equal(t, model.OperationCancelled, stored(t, s, rootOp).Operation.Status)
	require.Equal(t, model.OperationCancelled, stored(t, s, childOp).Operation.Status)
}

func TestCancelOpenOperationsForUnmaterializedExpiry(t *testing.T) {
	s, now := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	*now = stored(t, s, env).Record.ExpiresAt
	require.NoError(t, s.CancelOpenOperations(t.Context(), env.RecordID))
	require.Equal(t, model.OperationCancelled, stored(t, s, env).Operation.Status)
}

type failOperationSaveDB struct{ database.Client }

func (d *failOperationSaveDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if _, ok := obj.Data.(*model.StoredOperation); ok {
		return errUnavailable
	}
	return d.Client.Save(ctx, obj, opts...)
}

func TestLeaseOperationsFailClosedWhenStoreUnavailable(t *testing.T) {
	for _, failure := range []string{"get", "save"} {
		t.Run(failure, func(t *testing.T) {
			db := inmemory.NewClient()
			now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
			s := NewStore(db, func() time.Time { return now })
			env, _ := queuedOperation(t, s, approval())
			running, _ := queuedOperation(t, s, approval())
			attempt := claim(t, s, running)

			broken := NewStore(failingDB{Client: db, fail: failure}, func() time.Time { return now })
			_, err := broken.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
			require.ErrorIs(t, err, errUnavailable)
			_, err = broken.ExtendLease(t.Context(), running, worker, attempt, DefaultLeaseDuration)
			require.ErrorIs(t, err, errUnavailable)
			require.ErrorIs(t, broken.ReleaseLease(t.Context(), running, worker, attempt), errUnavailable)
			_, err = broken.CompleteOperation(t.Context(), running, worker, attempt, model.OperationSucceeded, nil)
			require.ErrorIs(t, err, errUnavailable)
			v, err := model.NewAssignedCallerVerifier(broken.Reader, callerIdentity{worker, true}, func() time.Time { return now })
			require.NoError(t, err)
			_, err = v.VerifyAssignedCaller(t.Context(), running, attempt, routedWork())
			if failure == "get" {
				requireCode(t, err, v1.CodeAuthorizationUnavailable)
			} else {
				require.NoError(t, err, "the holder check never writes")
			}

			require.Equal(t, model.OperationQueued, stored(t, s, env).Operation.Status)
			read := stored(t, s, running)
			require.Equal(t, model.OperationRunning, read.Operation.Status)
			require.True(t, read.Operation.Lease.Matches(worker, attempt))
		})
	}
}

func TestTransitionOperationDoesNotClaim(t *testing.T) {
	s, _ := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	_, err := s.TransitionOperation(t.Context(), env.RecordID, env.OperationID, stored(t, s, env).ETag, model.OperationRunning, nil)
	require.ErrorIs(t, err, &database.ErrInvalid{}, "running requires a claim with a lease")
	require.Equal(t, model.OperationQueued, stored(t, s, env).Operation.Status)

	// UCP may still end running work it owns, without the holder's attempt.
	claim(t, s, env)
	_, err = s.TransitionOperation(t.Context(), env.RecordID, env.OperationID, stored(t, s, env).ETag, model.OperationFailed, json.RawMessage(`{"reason":"ucp"}`))
	require.NoError(t, err)
	require.Equal(t, model.OperationFailed, stored(t, s, env).Operation.Status)
}

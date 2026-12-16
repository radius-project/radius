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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
)

// approvalHookDB runs onSave before each Save, which may fail it or run other work
// first, as a concurrent request would.
type approvalHookDB struct {
	database.Client
	onSave func(ctx context.Context, obj *database.Object) error
}

func (d *approvalHookDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if d.onSave != nil {
		if err := d.onSave(ctx, obj); err != nil {
			return err
		}
	}
	return d.Client.Save(ctx, obj, opts...)
}

func isKind(key, kind string) bool { return strings.Contains(key, "/providers/"+kind+"/") }

// activeRoots returns the active records of subject.
func activeRoots(t *testing.T, s *Store, subject string) []string {
	t.Helper()
	var active []string
	for id, record := range storedRecords(t, s) {
		if record.Status == model.RecordActive && record.Approval.Subject == subject {
			active = append(active, id)
		}
	}
	return active
}

// A PUT that runs entirely inside another PUT of the same deployment, after
// the outer one issued its record and before it bound its operation, still
// leaves one active approval.
func TestDeploymentApprovalSupersedesInterleavedIssuers(t *testing.T) {
	f, r := deploymentRuntime(t)
	db := &approvalHookDB{Client: inmemory.NewClient()}
	r.options.Store = NewStore(db, func() time.Time { return *f.now })
	alice := requestHeaderContext(t, t.Context(), "alice")
	var inner *model.Record
	fired := false
	db.onSave = func(_ context.Context, obj *database.Object) error {
		if fired || !isKind(obj.ID, model.OperationType) {
			return nil
		}
		fired = true
		*f.now = f.now.Add(time.Second)
		inner, _ = bindDeployment(t, r, alice, deploymentTarget)
		return nil
	}
	outer, _ := bindDeployment(t, r, alice, deploymentTarget)
	require.NotNil(t, inner)
	require.Len(t, activeRoots(t, r.options.Store, outer.Approval.Subject), 1)
}

// Supersession follows request order, not record timestamps: requests that
// share a timestamp or run on a replica whose clock is behind still leave
// only the latest approval active.
func TestDeploymentApprovalSupersedesWithoutClockOrder(t *testing.T) {
	for name, step := range map[string]time.Duration{"same instant": 0, "clock behind": -time.Second} {
		t.Run(name, func(t *testing.T) {
			f, r := deploymentRuntime(t)
			alice := requestHeaderContext(t, t.Context(), "alice")
			var last *model.Record
			for range 5 {
				*f.now = f.now.Add(step)
				last, _ = bindDeployment(t, r, alice, deploymentTarget)
			}
			require.Equal(t, []string{last.ID}, activeRoots(t, r.options.Store, last.Approval.Subject))
		})
	}
}

// PostgreSQL continues a query after the last row's created_at, so rows that
// tie it at a page boundary are skipped. Supersession must still find the
// earlier approval.
func TestDeploymentApprovalSupersedesTiedPageBoundary(t *testing.T) {
	f, r := deploymentRuntime(t)
	db := &timestampPageDB{Client: inmemory.NewClient(), timestamps: map[string]int{}}
	r.options.Store = NewStore(db, func() time.Time { return *f.now })
	alice := requestHeaderContext(t, t.Context(), "alice")
	first, firstOp := bindDeployment(t, r, alice, deploymentTarget)
	firstKey, err := model.OperationKey(firstOp.ID)
	require.NoError(t, err)
	for i := range 100 {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		key, err := model.OperationKey(id)
		require.NoError(t, err)
		require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key},
			Data: map[string]any{"operationId": id, "recordId": "00000000-0000-0000-0000-000000000000"}}))
		db.timestamps[key] = db.timestamps[firstKey]
	}
	*f.now = f.now.Add(time.Second)
	second, _ := bindDeployment(t, r, alice, deploymentTarget)
	require.Equal(t, []string{second.ID}, activeRoots(t, r.options.Store, first.Approval.Subject))
}

// A supersede whose revocation ended the old record but failed to cancel its
// operation is completed by the next successful PUT, including on a new store
// as after a restart.
func TestDeploymentApprovalSupersedeResumesCascade(t *testing.T) {
	f, r := deploymentRuntime(t)
	db := &approvalHookDB{Client: inmemory.NewClient()}
	r.options.Store = NewStore(db, func() time.Time { return *f.now })
	alice := requestHeaderContext(t, t.Context(), "alice")
	first, firstOp := bindDeployment(t, r, alice, deploymentTarget)
	firstKey, err := model.OperationKey(firstOp.ID)
	require.NoError(t, err)

	db.onSave = func(_ context.Context, obj *database.Object) error {
		if obj.ID == firstKey {
			return errors.New("cancel failed")
		}
		return nil
	}
	*f.now = f.now.Add(time.Second)
	_, response := bindProxy(r, deploymentRequest(alice, deploymentTarget, deploymentBody))
	requireHTTPCode(t, applyResponse(t, response), http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	records := storedRecords(t, r.options.Store)
	require.Equal(t, model.RecordRevoked, records[first.ID].Status)
	require.False(t, stored(t, r.options.Store, firstOp.Envelope()).Operation.Final(), "the cascade failed")
	require.Empty(t, activeRoots(t, r.options.Store, first.Approval.Subject), "the failed request's record is revoked")

	db.onSave = nil
	r.options.Store = NewStore(db, func() time.Time { return *f.now })
	*f.now = f.now.Add(time.Second)
	third, _ := bindDeployment(t, r, alice, deploymentTarget)
	require.Equal(t, model.OperationCancelled, stored(t, r.options.Store, firstOp.Envelope()).Operation.Status)
	require.Equal(t, []string{third.ID}, activeRoots(t, r.options.Store, first.Approval.Subject))
}

// The best-effort revocation of an unbound approval runs detached from the
// request's cancellation but has its own deadline, and the request still
// returns the original failure.
func TestDeploymentApprovalCompensationIsBounded(t *testing.T) {
	f, r := deploymentRuntime(t)
	db := &approvalHookDB{Client: inmemory.NewClient()}
	r.options.Store = NewStore(db, func() time.Time { return *f.now })
	var compensated, bounded bool
	db.onSave = func(ctx context.Context, obj *database.Object) error {
		switch {
		case isKind(obj.ID, model.OperationType):
			return errors.New("operation write failed")
		case isKind(obj.ID, model.RecordType) && compensatingSave(obj):
			compensated = true
			_, bounded = ctx.Deadline()
		}
		return nil
	}
	ctx, cancel := context.WithCancel(requestHeaderContext(t, t.Context(), "alice"))
	defer cancel()
	_, response := bindProxy(r, deploymentRequest(ctx, deploymentTarget, deploymentBody))
	requireHTTPCode(t, applyResponse(t, response), http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	require.True(t, compensated)
	require.True(t, bounded, "compensation has a deadline")
}

func compensatingSave(obj *database.Object) bool {
	var r model.Record
	return obj.As(&r) == nil && r.Status == model.RecordRevoked
}

// Cleanup removes a deployment approval with its record, and keeps it while
// the record is retained.
func TestCleanupRemovesDeploymentApprovals(t *testing.T) {
	f, r := deploymentRuntime(t)
	alice := requestHeaderContext(t, t.Context(), "alice")
	record, op := bindDeployment(t, r, alice, deploymentTarget)
	key, err := deploymentApproval{Subject: record.Approval.Subject, Submitter: record.Approval.Submitter,
		ResourceID: op.Approval.ResourceID, Action: op.Approval.Action}.key()
	require.NoError(t, err)

	require.NoError(t, f.store.Cleanup(t.Context()))
	_, err = f.store.db.Get(t.Context(), key)
	require.NoError(t, err)

	*f.now = record.ExpiresAt.Add(Retention)
	require.NoError(t, f.store.Cleanup(t.Context()))
	_, err = f.store.db.Get(t.Context(), key)
	require.ErrorIs(t, err, &database.ErrNotFound{})
	_, _, err = f.store.GetRecord(t.Context(), record.ID)
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

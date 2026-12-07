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
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func bind(t *testing.T, resourceID, action string) model.OperationApproval {
	t.Helper()
	b, err := model.BindInput(resourceID, action, worker, writeInput(resourceID))
	require.NoError(t, err)
	return b
}

func TestCreateOperationEnforcesBounds(t *testing.T) {
	other := ownedResource + "2"
	a := approval()
	a.Actions, a.Targets = []string{ownedWrite, ownedDelete}, []string{ownedResource, other}
	a.Bounds = []model.ActionTarget{{Action: ownedWrite, Target: ownedResource}, {Action: ownedDelete, Target: other}}
	a.Routes = a.Bounds

	s, _ := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), a, time.Time{})
	require.NoError(t, err)
	_, _, err = s.CreateOperation(t.Context(), r.ID, etag, bind(t, ownedResource, ownedWrite))
	require.NoError(t, err)
	_, _, err = s.CreateOperation(t.Context(), r.ID, etag, bind(t, other, ownedDelete))
	require.NoError(t, err)
	for name, op := range map[string]model.OperationApproval{
		"write on the delete target": bind(t, other, ownedWrite),
		"delete on the write target": bind(t, ownedResource, ownedDelete),
		"unapproved action":          bind(t, ownedResource, "Applications.Core/containers/read"),
		"descendant":                 bind(t, ownedResource+"/child", ownedWrite),
	} {
		_, _, err := s.CreateOperation(t.Context(), r.ID, etag, op)
		require.ErrorIs(t, err, model.ErrOutsideBounds, name)
	}

	unbounded := approval()
	unbounded.Bounds, unbounded.Routes = nil, nil
	r, etag, err = s.CreateRecord(t.Context(), unbounded, time.Time{})
	require.NoError(t, err)
	_, _, err = s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.ErrorIs(t, err, model.ErrOutsideBounds, "a record without pairs approves no new work")
}

// TestDeleteOnlyOperations checks that operations under a delete-only record
// are admitted only for deletes of current owned outputs, at creation and at
// every claim.
func TestDeleteOnlyOperations(t *testing.T) {
	p := sourceProvenance()
	deleteWork := model.RoutedWork{ResourceID: ownedResource, Action: ownedDelete, Input: writeInput(ownedResource)}

	t.Run("create", func(t *testing.T) {
		s, _ := fixture(t)
		r := createSource(t, s, deleteOnlyApproval(p))
		_, _, err := s.CreateOperation(t.Context(), r.ID, etagOf(t, s, r.ID), bind(t, ownedResource, ownedDelete))
		require.ErrorIs(t, err, model.ErrOutsideBounds, "no inventory entry")

		recordOutput(t, s, sourceApproval(p), ownedResource)
		_, _, err = s.CreateOperation(t.Context(), r.ID, etagOf(t, s, r.ID), bind(t, ownedResource, ownedDelete))
		require.NoError(t, err)
		_, _, err = s.CreateOperation(t.Context(), r.ID, etagOf(t, s, r.ID), bind(t, ownedResource, ownedWrite))
		require.ErrorIs(t, err, model.ErrOutsideBounds, "a delete-only record never creates writes")

		b := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		b.prepare(t, s, ownedResource)
		_, _, err = s.CreateOperation(t.Context(), r.ID, etagOf(t, s, r.ID), bind(t, ownedResource, ownedDelete))
		require.ErrorIs(t, err, model.ErrOutsideBounds, "a pending create supersedes the entry")
	})

	t.Run("claim", func(t *testing.T) {
		s, _ := fixture(t)
		recordOutput(t, s, sourceApproval(p), ownedResource)
		r := createSource(t, s, deleteOnlyApproval(p))
		op, _, err := s.CreateOperation(t.Context(), r.ID, etagOf(t, s, r.ID), bind(t, ownedResource, ownedDelete))
		require.NoError(t, err)

		b := claimWrite(t, s, sourceApproval(sourceB), ownedWrite, ownedResource)
		b.prepare(t, s, ownedResource)
		_, err = s.ClaimOperation(t.Context(), op.Envelope(), worker, deleteWork, DefaultLeaseDuration)
		require.ErrorIs(t, err, model.ErrOutsideBounds, "the inventory is re-read at every claim")

		require.NoError(t, b.abort(s, ownedResource, &database.ErrConcurrency{}))
		c, err := s.ClaimOperation(t.Context(), op.Envelope(), worker, deleteWork, DefaultLeaseDuration)
		require.NoError(t, err)
		require.Equal(t, ClaimAcquired, c.Outcome)
	})

	t.Run("stored write is never claimed", func(t *testing.T) {
		s, now := fixture(t)
		recordOutput(t, s, sourceApproval(p), ownedResource)
		r := createSource(t, s, deleteOnlyApproval(p))
		// An operation outside the bounds can only exist if storage was
		// written around CreateOperation.
		op := &model.Operation{ID: uuid.NewString(), RecordID: r.ID, AsyncOperationID: uuid.NewString(),
			Approval: bind(t, ownedResource, ownedWrite), Origin: model.OriginFor(r.Approval), CreatedAt: *now, Status: model.OperationQueued}
		key, err := model.OperationKey(op.ID)
		require.NoError(t, err)
		_, err = s.save(t.Context(), key, op, database.WithCreateOnly())
		require.NoError(t, err)
		// The claim's stored-pair check rejects it before the scope check.
		_, err = s.ClaimOperation(t.Context(), op.Envelope(), worker, writeWork(ownedResource), DefaultLeaseDuration)
		require.ErrorIs(t, err, ErrInputMismatch)
	})

	t.Run("stored operation outside a plain record's bounds", func(t *testing.T) {
		s, now := fixture(t)
		r, _, err := s.CreateRecord(t.Context(), approval(), time.Time{})
		require.NoError(t, err)
		op := &model.Operation{ID: uuid.NewString(), RecordID: r.ID, AsyncOperationID: uuid.NewString(),
			Approval: bind(t, ownedResource, ownedWrite), Origin: model.OriginFor(r.Approval), CreatedAt: *now, Status: model.OperationQueued}
		key, err := model.OperationKey(op.ID)
		require.NoError(t, err)
		_, err = s.save(t.Context(), key, op, database.WithCreateOnly())
		require.NoError(t, err)
		// The claim's stored-pair check rejects it before the scope check.
		_, err = s.ClaimOperation(t.Context(), op.Envelope(), worker, writeWork(ownedResource), DefaultLeaseDuration)
		require.ErrorIs(t, err, ErrInputMismatch)
	})
}

func TestDeleteOnlyCompletedReplay(t *testing.T) {
	for _, status := range []model.OperationStatus{model.OperationSucceeded, model.OperationFailed} {
		t.Run(string(status), func(t *testing.T) {
			f, a, _ := newControllerFixture(t)
			s := f.store
			source := issueSource(t, a)
			writer := claimOn(t, s, source, etagOf(t, s, source.ID), ownedWrite, ownedResource)
			writer.prepare(t, s, ownedResource)
			require.NoError(t, saveResource(s, ownedResource))
			_, err := writer.confirm(s, ownedResource)
			require.NoError(t, err)
			records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
			require.NoError(t, err)
			require.Len(t, records, 1)
			record := records[0]
			input := model.Input{Method: http.MethodDelete, Path: ownedResource, APIVersion: "2023-10-01-preview"}
			work := model.RoutedWork{ResourceID: ownedResource, Action: ownedDelete, Input: input}
			binding, err := model.BindInput(work.ResourceID, work.Action, worker, input)
			require.NoError(t, err)
			op, _, err := s.CreateOperation(t.Context(), record.ID, etagOf(t, s, record.ID), binding)
			require.NoError(t, err)
			queued, _, err := s.CreateOperation(t.Context(), record.ID, etagOf(t, s, record.ID), binding)
			require.NoError(t, err)
			env := op.Envelope()
			clock := func() time.Time { return *f.now }
			const ucp = "ucp.radius-system.svc"
			fromUCP, err := model.NewUCPRequestVerifier(s.Reader, callerIdentity{ucp, true}, clock, ucp, worker)
			require.NoError(t, err)
			queue, err := model.NewQueuedWorkVerifier(s.Reader, clock, worker)
			require.NoError(t, err)
			assigned, err := model.NewAssignedCallerVerifier(s.Reader, callerIdentity{worker, true}, clock)
			require.NoError(t, err)
			claim, err := s.ClaimOperation(t.Context(), env, worker, work, DefaultLeaseDuration)
			require.NoError(t, err)
			resource, err := s.db.Get(t.Context(), ownedResource)
			require.NoError(t, err)
			token, err := s.PrepareDelete(t.Context(), env, worker, claim.Attempt(), ownedResource)
			require.NoError(t, err)
			if status == model.OperationSucceeded {
				require.NoError(t, s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag)))
				require.NoError(t, s.FinishDelete(t.Context(), env, worker, claim.Attempt(), ownedResource, token, nil))
			} else {
				err := s.FinishDelete(t.Context(), env, worker, claim.Attempt(), ownedResource, token, errors.New("delete response lost"))
				require.ErrorIs(t, err, ErrDeleteOutcomeUnknown)
			}
			result := json.RawMessage(`{"n":18446744073709551615,"d":0.1000000000000000055511151231257827}`)
			_, err = s.CompleteOperation(t.Context(), env, worker, claim.Attempt(), status, result)
			require.NoError(t, err)
			before := stored(t, s, env)
			for name, verify := range map[string]func(context.Context, model.Envelope, model.RoutedWork) (*model.OperationRead, error){
				"from UCP": fromUCP.VerifyFromUCP,
				"queued":   queue.VerifyQueued,
			} {
				t.Run(name, func(t *testing.T) {
					_, err := verify(t.Context(), env, work)
					require.NoError(t, err)
					replayed, err := s.ClaimOperation(t.Context(), env, worker, work, DefaultLeaseDuration)
					require.NoError(t, err)
					require.Equal(t, ClaimCompleted, replayed.Outcome)
					require.Empty(t, replayed.Attempt())
					require.Equal(t, result, replayed.Operation.Result)
					require.Equal(t, before.ETag, replayed.ETag)
					altered := work
					altered.Input.Body = []byte(`{"changed":true}`)
					_, err = verify(t.Context(), env, altered)
					requireCode(t, err, v1.CodeOperationInputMismatch)
					_, err = s.ClaimOperation(t.Context(), env, worker, altered, DefaultLeaseDuration)
					require.ErrorIs(t, err, ErrInputMismatch)
				})
			}
			after := stored(t, s, env)
			require.Equal(t, before.ETag, after.ETag)
			require.Equal(t, before.Operation, after.Operation)
			if status == model.OperationSucceeded {
				require.Nil(t, entryOf(t, s, ownedResource))
			} else {
				require.NotNil(t, entryOf(t, s, ownedResource).PendingDelete)
			}
			_, err = assigned.VerifyAssignedCaller(t.Context(), env, claim.Attempt(), work)
			require.Error(t, err, "replay never authorizes a holder call")
			_, err = s.ClaimOperation(t.Context(), queued.Envelope(), worker, work, DefaultLeaseDuration)
			require.ErrorIs(t, err, model.ErrOutsideBounds, "queued work still requires live inventory")
			_, _, err = s.CreateOperation(t.Context(), record.ID, etagOf(t, s, record.ID), binding)
			require.ErrorIs(t, err, model.ErrOutsideBounds, "replay cannot create new work")
			_, err = s.EndRecord(t.Context(), record.ID, etagOf(t, s, record.ID), model.RecordRevoked)
			require.NoError(t, err)
			_, err = fromUCP.VerifyFromUCP(t.Context(), env, work)
			requireCode(t, err, v1.CodeExecutionRecordNotActive)
			_, err = queue.VerifyQueued(t.Context(), env, work)
			requireCode(t, err, v1.CodeExecutionRecordNotActive)
			_, err = s.ClaimOperation(t.Context(), env, worker, work, DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrNotActive)
		})
	}
}

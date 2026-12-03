// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"errors"
	"net/http"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

func TestFinishedDeleteRecovery(t *testing.T) {
	for _, path := range []string{"direct", "from UCP", "queued", "released", "replacement", "replacement race", "inventory removal interrupted", "revoked"} {
		t.Run(path, func(t *testing.T) {
			s, now := fixture(t)
			ownedByA(t, s)
			approval := deleteOnlyApproval(sourceA)
			if path == "released" {
				limit := time.Minute
				approval.QueueWaitLimit = &limit
			}
			record := createSource(t, s, approval)
			work := model.RoutedWork{ResourceID: ownedResource, Action: ownedDelete,
				Input: model.Input{Method: http.MethodDelete, Path: ownedResource, APIVersion: "2023-10-01-preview"}}
			binding, err := model.BindInput(work.ResourceID, work.Action, worker, work.Input)
			require.NoError(t, err)
			op, _, err := s.CreateOperation(t.Context(), record.ID, etagOf(t, s, record.ID), binding)
			require.NoError(t, err)
			other, _, err := s.CreateOperation(t.Context(), record.ID, etagOf(t, s, record.ID), binding)
			require.NoError(t, err)
			claim, err := s.ClaimOperation(t.Context(), op.Envelope(), worker, work, DefaultLeaseDuration)
			require.NoError(t, err)
			resource, err := s.db.Get(t.Context(), ownedResource)
			require.NoError(t, err)
			token, err := s.PrepareDelete(t.Context(), op.Envelope(), worker, claim.Attempt(), ownedResource)
			require.NoError(t, err)
			require.NoError(t, s.db.Delete(t.Context(), ownedResource, database.WithETag(resource.ETag)))
			db := s.db
			if path == "inventory removal interrupted" {
				s.db = failingDB{Client: db, fail: "delete"}
			} else if path == "replacement race" {
				s.db = &hookDB{Client: db, beforeDelete: func() { ownedByA(t, s) }}
			}
			err = s.FinishDelete(t.Context(), op.Envelope(), worker, claim.Attempt(), ownedResource, token, nil)
			s.db = db
			if path == "inventory removal interrupted" {
				require.Error(t, err)
			} else if path == "replacement race" {
				require.ErrorIs(t, err, ErrDeleteNotPrepared)
			} else {
				require.NoError(t, err)
			}
			if path == "replacement" {
				ownedByA(t, s) // Even a new incarnation with the same owner must not be deleted.
			}
			beforeEntry := entryOf(t, s, ownedResource)
			clock := func() time.Time { return *now }
			const ucp = "ucp.radius-system.svc"
			fromUCP, err := model.NewUCPRequestVerifier(s.Reader, callerIdentity{ucp, true}, clock, ucp, worker)
			require.NoError(t, err)
			queue, err := model.NewQueuedWorkVerifier(s.Reader, clock, worker)
			require.NoError(t, err)
			assigned, err := model.NewAssignedCallerVerifier(s.Reader, callerIdentity{worker, true}, clock)
			require.NoError(t, err)
			_, err = assigned.VerifyAssignedCaller(t.Context(), op.Envelope(), claim.Attempt(), work)
			require.Error(t, err, "known success never authorizes another executable hop")
			_, err = s.PrepareDelete(t.Context(), op.Envelope(), worker, claim.Attempt(), ownedResource)
			require.Error(t, err, "known success never grants a second delete, even with replacement inventory")
			_, err = s.ClaimOperation(t.Context(), op.Envelope(), worker, work, DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrLeaseHeld, "the current holder may still publish its custom completion result")
			if path == "released" {
				require.NoError(t, s.ReleaseLease(t.Context(), op.Envelope(), worker, claim.Attempt()))
			}
			*now = now.Add(DefaultLeaseDuration + LeaseReclaimMargin)
			if path == "revoked" {
				_, err = s.EndRecord(t.Context(), record.ID, etagOf(t, s, record.ID), model.RecordRevoked)
				require.NoError(t, err)
				_, err = fromUCP.VerifyFromUCP(t.Context(), op.Envelope(), work)
				requireCode(t, err, v1.CodeExecutionRecordNotActive)
				_, err = queue.VerifyQueued(t.Context(), op.Envelope(), work)
				requireCode(t, err, v1.CodeExecutionRecordNotActive)
				_, err = s.ClaimOperation(t.Context(), op.Envelope(), worker, work, DefaultLeaseDuration)
				require.ErrorIs(t, err, ErrNotActive)
				return
			}
			switch path {
			case "from UCP":
				_, err = fromUCP.VerifyFromUCP(t.Context(), op.Envelope(), work)
				require.NoError(t, err)
			case "queued":
				_, err = queue.VerifyQueued(t.Context(), op.Envelope(), work)
				require.NoError(t, err)
			}
			altered := work
			altered.Input.Body = []byte(`{"changed":true}`)
			_, err = s.ClaimOperation(t.Context(), op.Envelope(), worker, altered, DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrInputMismatch)
			_, err = queue.VerifyQueued(t.Context(), op.Envelope(), altered)
			requireCode(t, err, v1.CodeOperationInputMismatch)
			_, err = fromUCP.VerifyFromUCP(t.Context(), op.Envelope(), altered)
			requireCode(t, err, v1.CodeOperationInputMismatch)
			_, err = s.ClaimOperation(t.Context(), op.Envelope(), "other.radius-system.svc", work, DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrNotAssigned)
			s.db = &failOperationSaveDB{Client: db}
			_, err = s.ClaimOperation(t.Context(), op.Envelope(), worker, work, DefaultLeaseDuration)
			require.ErrorIs(t, err, errUnavailable, "a failed completion CAS grants no executable attempt")
			s.db = db
			replay, err := s.ClaimOperation(t.Context(), op.Envelope(), worker, work, DefaultLeaseDuration)
			require.NoError(t, err, "a known successful delete survives loss of its holder")
			require.Equal(t, ClaimCompleted, replay.Outcome)
			require.Equal(t, model.OperationSucceeded, replay.Operation.Status)
			require.Empty(t, replay.Attempt(), "recovery must not grant an executable lease")
			require.Equal(t, beforeEntry, entryOf(t, s, ownedResource), "recovery must not mutate replacement inventory")
			if path != "replacement" && path != "replacement race" {
				outputs, err := s.ListOwnedOutputs(t.Context(), sourceA.Ref())
				require.NoError(t, err)
				require.Empty(t, outputs)
				_, err = s.ClaimOperation(t.Context(), other.Envelope(), worker, work, DefaultLeaseDuration)
				require.ErrorIs(t, err, model.ErrOutsideBounds, "the evidence belongs only to the finished operation")
				_, err = queue.VerifyQueued(t.Context(), other.Envelope(), work)
				requireCode(t, err, v1.CodeGrantScopeExceeded)
			} else {
				_, err = s.db.Get(t.Context(), ownedResource)
				require.NoError(t, err, "replacement resource is untouched")
			}
			_, err = s.EndRecord(t.Context(), record.ID, etagOf(t, s, record.ID), model.RecordRevoked)
			require.NoError(t, err)
			_, err = fromUCP.VerifyFromUCP(t.Context(), op.Envelope(), work)
			requireCode(t, err, v1.CodeExecutionRecordNotActive)
			_, err = s.ClaimOperation(t.Context(), op.Envelope(), worker, work, DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrNotActive)
		})
	}
}

func TestUnfinishedDeleteCannotRecoverSuccess(t *testing.T) {
	for _, path := range []string{"unknown outcome", "evidence write failed"} {
		t.Run(path, func(t *testing.T) {
			s, now := fixture(t)
			ownedByA(t, s)
			record := createSource(t, s, deleteOnlyApproval(sourceA))
			w := claimOn(t, s, record, etagOf(t, s, record.ID), ownedDelete, ownedResource)
			token, err := s.PrepareDelete(t.Context(), w.envelope, worker, w.attempt, ownedResource)
			require.NoError(t, err)
			db := s.db
			deleteErr := errors.New("delete response lost")
			if path == "evidence write failed" {
				require.NoError(t, s.db.Delete(t.Context(), ownedResource))
				s.db = &failOperationSaveDB{Client: db}
				deleteErr = nil
			}
			err = s.FinishDelete(t.Context(), w.envelope, worker, w.attempt, ownedResource, token, deleteErr)
			s.db = db
			require.Error(t, err)
			require.NotNil(t, entryOf(t, s, ownedResource).PendingDelete)
			*now = now.Add(DefaultLeaseDuration + LeaseReclaimMargin)
			work := model.RoutedWork{ResourceID: ownedResource, Action: ownedDelete, Input: writeInput(ownedResource)}
			_, err = s.ClaimOperation(t.Context(), w.envelope, worker, work, DefaultLeaseDuration)
			require.ErrorIs(t, err, model.ErrOutsideBounds)
			queue, err := model.NewQueuedWorkVerifier(s.Reader, func() time.Time { return *now }, worker)
			require.NoError(t, err)
			_, err = queue.VerifyQueued(t.Context(), w.envelope, work)
			requireCode(t, err, v1.CodeGrantScopeExceeded)
		})
	}
}

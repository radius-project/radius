// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/queue"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
)

type recordingQueue struct {
	queue.Client
	message *queue.Message
	calls   int
	err     error
}

func (q *recordingQueue) Enqueue(_ context.Context, m *queue.Message, _ ...queue.EnqueueOptions) error {
	q.calls++
	q.message = m
	return q.err
}

func attachQueue(t *testing.T, f *serviceFixture, q queue.Client) {
	t.Helper()
	f.options.Queues = map[string]queue.Client{holder: q}
	var err error
	f.service, err = NewService(f.options)
	require.NoError(t, err)
}

func TestHolderQueueAuthorityDerivesMessageAndFencesHandoff(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	q := &recordingQueue{}
	attachQueue(t, f, q)
	require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
	request := wire.Enqueue{Operation: wire.Operation{Envelope: f.env, Attempt: f.attempt, Work: f.work}, Timeout: time.Minute}
	require.NoError(t, f.service.Enqueue(f.ctx, request))
	require.Equal(t, 1, q.calls)
	var msg ctrl.Request
	require.NoError(t, json.Unmarshal(q.message.Data, &msg))
	read, err := f.store.GetOperation(t.Context(), f.env.RecordID, f.env.OperationID)
	require.NoError(t, err)
	require.Equal(t, read.Operation.AsyncOperationID, msg.OperationID.String())
	// The approval is lowercased; providers receive the routed ID's casing.
	require.NotEqual(t, read.Operation.Approval.ResourceID, msg.ResourceID)
	require.Equal(t, f.work.ResourceID, msg.ResourceID)
	require.NotNil(t, msg.Execution)
	require.Equal(t, f.env, msg.Execution.Envelope)
	require.NoError(t, f.store.ReleaseLease(t.Context(), f.env, holder, f.attempt))
	denialCode(t, f.service.Enqueue(f.ctx, request), v1.CodeOperationNotAssigned)
	require.Equal(t, 1, q.calls)
}

// A PATCH is queued as the provider's PATCH operation, with its original input.
func TestHolderQueueAuthorityKeepsPatchMethod(t *testing.T) {
	f := newServiceFixture(t, "PATCH")
	q := &recordingQueue{}
	attachQueue(t, f, q)
	require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
	require.NoError(t, f.service.Enqueue(f.ctx, wire.Enqueue{Operation: wire.Operation{Envelope: f.env, Attempt: f.attempt, Work: f.work}, Timeout: time.Minute}))
	var msg ctrl.Request
	require.NoError(t, json.Unmarshal(q.message.Data, &msg))
	require.Equal(t, v1.OperationType{Type: "Contoso.Test/widgets", Method: v1.OperationPatch}.String(), msg.OperationType)
	require.Equal(t, "PATCH", msg.Execution.Work.Input.Method)
}

// A forced DELETE reaches the worker as Request.Force only because UCP bound
// force into the work's input hash; work that differs from the binding in
// force, in either direction, is never published.
func TestHolderQueueAuthorityCarriesBoundForce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound bool
	}{
		{name: "forced", bound: true},
		{name: "unforced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServiceFixtureWithInput(t, "DELETE", func(in *model.Input) { in.Body, in.Force = nil, tc.bound })
			q := &recordingQueue{}
			attachQueue(t, f, q)
			require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))

			flipped := f.work
			flipped.Input.Force = !tc.bound
			err := f.service.Enqueue(f.ctx, wire.Enqueue{Operation: wire.Operation{Envelope: f.env, Attempt: f.attempt, Work: flipped}, Timeout: time.Minute})
			denialCode(t, err, v1.CodeOperationInputMismatch)
			require.Zero(t, q.calls)

			require.NoError(t, f.service.Enqueue(f.ctx, wire.Enqueue{Operation: wire.Operation{Envelope: f.env, Attempt: f.attempt, Work: f.work}, Timeout: time.Minute}))
			var msg ctrl.Request
			require.NoError(t, json.Unmarshal(q.message.Data, &msg))
			require.Equal(t, tc.bound, msg.Force)
			require.Equal(t, tc.bound, msg.Execution.Work.Input.Force)
		})
	}
}

func TestHolderQueueAuthorityFailsClosedAndPreservesErrors(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	request := wire.Enqueue{Operation: wire.Operation{Envelope: f.env, Attempt: f.attempt, Work: f.work}, Timeout: time.Minute}
	require.Error(t, f.service.Enqueue(f.ctx, request))
	q := &recordingQueue{err: errors.New("enqueue may have committed")}
	attachQueue(t, f, q)
	require.Error(t, f.service.Enqueue(f.ctx, request)) // status must exist first
	require.Zero(t, q.calls)
	require.NoError(t, f.service.CreateStatus(f.ctx, f.env, f.attempt, f.work))
	require.ErrorIs(t, f.service.Enqueue(f.ctx, request), q.err)
	require.Equal(t, 1, q.calls)
	_, err := f.db.Get(t.Context(), f.statusID(t))
	require.NoError(t, err)
}

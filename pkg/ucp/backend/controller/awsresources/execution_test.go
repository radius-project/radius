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

package awsresources

import (
	"context"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/worker"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

const testRecordID = "0b5e6f1c-7f63-4c0e-9a0e-2f4a5d6b7c8d"

type fakeBinder struct {
	calls []execution.AWSPlaneWork
	err   error
}

func (b *fakeBinder) BindAWSPlaneWork(ctx context.Context, work execution.AWSPlaneWork) (context.Context, error) {
	b.calls = append(b.calls, work)
	if b.err != nil {
		return nil, b.err
	}
	return context.WithValue(ctx, boundKey{}, work), nil
}

type boundKey struct{}

type boundStartHandler struct {
	native.Handler
	work  []any
	after func()
}

func (h *boundStartHandler) capture(ctx context.Context) {
	work := ctx.Value(boundKey{})
	if actual, ok := execution.BoundAWSPlaneWork(ctx); ok {
		work = actual
	}
	h.work = append(h.work, work)
	if h.after != nil {
		h.after()
	}
}

func (h *boundStartHandler) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	h.capture(ctx)
	return h.Handler.Create(ctx, request)
}

func (h *boundStartHandler) Update(ctx context.Context, request native.UpdateRequest) error {
	h.capture(ctx)
	return h.Handler.Update(ctx, request)
}

func (h *boundStartHandler) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	h.capture(ctx)
	return h.Handler.Delete(ctx, scope, identifier)
}

// startBound saves the execution work of a deferred native op on a new start fixture and returns a controller that
// binds with binder and the handler that records the work each first send is bound to.
func startBound(t *testing.T, op string, binder ExecutionBinder) (*startFixture, *boundStartHandler, *AwaitController, string) {
	t.Helper()
	f := newStartFixture(t, op)
	action := "aws.test/native/write"
	if op == records.OperationDelete {
		action = "aws.test/native/delete"
	}
	f.saveWith(func(rec *datamodel.AWSResource) {
		rec.Properties.PendingLastApplied = map[string]any{"Name": "app-native", "Size": 2}
		rec.Properties.Execution = &datamodel.AWSExecution{RecordID: testRecordID, Action: action, RequestToken: f.op.String()}
	})
	h := &boundStartHandler{Handler: f.fake}
	f.handler = h
	c, err := NewBoundAwaitController(ctrl.Options{DatabaseClient: f.db}, f.clients(), binder, v1.OperationPut)
	require.NoError(t, err)
	return f, h, c.(*AwaitController), action
}

func (f *startFixture) saveWith(change func(rec *datamodel.AWSResource)) {
	f.t.Helper()
	rec, etag, err := f.store.Get(f.t.Context(), f.id)
	require.NoError(f.t, err)
	change(rec)
	_, err = f.store.Save(f.t.Context(), rec, etag)
	require.NoError(f.t, err)
}

func (f *startFixture) sendStart(c *AwaitController, op string, operationID uuid.UUID) (*datamodel.AWSResource, ctrl.Result) {
	f.t.Helper()
	got, result, err := c.sendStart(f.t.Context(), f.store, f.id, &ctrl.Request{ResourceID: startID, OperationID: operationID}, op)
	require.NoError(f.t, err)
	return got, result
}

func Test_SendStart_Execution(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   string
	}{
		{"active create", records.OperationCreate},
		{"active update", records.OperationUpdate},
		{"active delete", records.OperationDelete},
		{"revoked on redelivery", records.OperationUpdate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binder := &fakeBinder{}
			f, h, c, action := startBound(t, tc.op, binder)
			if tc.name == "revoked on redelivery" {
				binder.err = &authz.DeniedError{Code: v1.CodeExecutionRecordNotActive, Action: action, Target: startID}
			}
			got, result := f.sendStart(c, tc.op, f.op)
			wantCalls := 1
			if binder.err == nil {
				require.NotNil(t, got)
			} else {
				wantCalls = 0
				require.Nil(t, got)
				require.NotNil(t, result.Error)
				require.Empty(t, f.record().Properties.StartState)
				require.Equal(t, f.op.String(), f.record().Properties.LastRequestToken)
			}
			requireBoundStartWork(t, h, action, wantCalls)
		})
	}
}

func requireBoundStartWork(t *testing.T, h *boundStartHandler, action string, wantCalls int) {
	t.Helper()
	require.Len(t, h.work, wantCalls, "no new first send after denial or an unavailable check")
	for _, work := range h.work {
		require.Equal(t, execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(startID), Action: action}, work,
			"the actual first-send handler must receive the current binding")
	}
}

func Test_SendStart_OffAfterEnforce(t *testing.T) {
	f, h, c, _ := startBound(t, records.OperationDelete, execution.NewRuntime(execution.RuntimeOptions{ComponentMode: authz.ModeOff}))
	got, result := f.sendStart(c, records.OperationDelete, f.op)
	require.NotNil(t, got)
	require.False(t, result.Requeue)
	require.Nil(t, result.Error)
	require.Equal(t, []any{nil}, h.work, "previously bound deferred work continues unbound in Off")
}

func Test_Register_Binder(t *testing.T) {
	registry := worker.NewControllerRegistry()
	binder := &fakeBinder{}
	require.NoError(t, Register(registry, ucp_aws.Clients{CloudControl: awsfake.NewCloudControl()}, binder, ctrl.Options{DatabaseClient: inmemory.NewClient()}))
	c, err := registry.Get(v1.OperationType{Type: records.OperationType, Method: v1.OperationPut})
	require.NoError(t, err)
	require.Same(t, binder, c.(*AwaitController).binder)
}

// isolationReady is a test-only readiness check; production supplies none yet.
func isolationReady(context.Context) error { return nil }

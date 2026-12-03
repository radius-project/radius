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
	"errors"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/worker"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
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

func (h *boundStartHandler) Delete(ctx context.Context, region, identifier string) error {
	h.capture(ctx)
	return h.Handler.Delete(ctx, region, identifier)
}

func Test_SendStart_Execution(t *testing.T) {
	for _, op := range []string{records.OperationCreate, records.OperationUpdate, records.OperationDelete} {
		for _, scenario := range []string{"active", "revoked while busy", "revoked on redelivery", "outage while busy", "wrong token", "wrong action", "wrong operation", "missing binder"} {
			t.Run(op+"/"+scenario, func(t *testing.T) {
				f := newStartFixture(t, op)
				action := "aws.test/native/write"
				if op == records.OperationDelete {
					action = "aws.test/native/delete"
				}
				rec, etag, err := f.store.Get(t.Context(), f.id)
				require.NoError(t, err)
				rec.Properties.PendingLastApplied = map[string]any{"Name": "app-native", "Size": 2}
				rec.Properties.Execution = &datamodel.AWSExecution{RecordID: testRecordID, Action: action, RequestToken: f.op.String()}
				switch scenario {
				case "wrong token":
					rec.Properties.Execution.RequestToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
				case "wrong action":
					rec.Properties.Execution.Action = "aws.test/native/read"
				}
				_, err = f.store.Save(t.Context(), rec, etag)
				require.NoError(t, err)
				denied := &authz.DeniedError{Code: v1.CodeExecutionRecordNotActive, Action: action, Target: startID}
				binder := &fakeBinder{}
				h := &boundStartHandler{Handler: f.fake}
				f.handler = h
				switch scenario {
				case "revoked while busy", "outage while busy":
					f.fake.SetBusy(1)
					h.after = func() {
						binder.err = denied
						if scenario == "outage while busy" {
							binder.err = errors.New("execution store unavailable")
						}
					}
				case "revoked on redelivery":
					binder.err = denied
				}
				var adapter ExecutionBinder = binder
				if scenario == "missing binder" {
					adapter = nil
				}
				c, err := NewBoundAwaitController(ctrl.Options{DatabaseClient: f.db}, f.clients(), adapter, v1.OperationPut)
				require.NoError(t, err)
				sendOp := op
				if scenario == "wrong operation" {
					sendOp = records.OperationCreate
					if op == records.OperationCreate {
						sendOp = records.OperationDelete
					}
				}
				got, result, err := c.(*AwaitController).sendStart(t.Context(), f.store, f.id, &ctrl.Request{ResourceID: startID, OperationID: f.op}, sendOp)
				require.NoError(t, err)
				wantWork := execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(startID), Action: action}
				for _, work := range h.work {
					require.Equal(t, wantWork, work, "the actual first-send handler must receive the current binding")
				}
				switch scenario {
				case "active":
					require.NotNil(t, got)
					require.Len(t, h.work, 1)
				case "outage while busy", "missing binder":
					require.Nil(t, got)
					require.True(t, result.Requeue)
					require.Equal(t, records.StartWaiting, f.record().Properties.StartState)
					require.NotNil(t, f.record().Properties.Execution)
					if scenario == "outage while busy" {
						binder.err, h.after = nil, nil
						got, result, err = c.(*AwaitController).sendStart(t.Context(), f.store, f.id, &ctrl.Request{ResourceID: startID, OperationID: f.op}, op)
						require.NoError(t, err)
						require.Nil(t, result.Error)
						require.NotNil(t, got, "redelivery retries the same bound operation after the store recovers")
						require.Len(t, h.work, 2)
						require.Equal(t, wantWork, h.work[1])
					}
				default:
					require.Nil(t, got)
					require.NotNil(t, result.Error)
					require.Empty(t, f.record().Properties.StartState)
					require.Equal(t, f.op.String(), f.record().Properties.LastRequestToken)
				}
				if scenario != "active" && scenario != "outage while busy" {
					wantCalls := 0
					if strings.HasSuffix(scenario, "while busy") {
						wantCalls = 1
					}
					require.Len(t, h.work, wantCalls, "no new first send after denial or an unavailable check")
				}
			})
		}
	}
}

func Test_SendStart_OffAfterEnforce(t *testing.T) {
	for _, op := range []string{records.OperationCreate, records.OperationUpdate, records.OperationDelete} {
		t.Run(op, func(t *testing.T) {
			f := newStartFixture(t, op)
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			rec.Properties.PendingLastApplied = map[string]any{"Name": "app-native", "Size": 2}
			action := "aws.test/native/write"
			if op == records.OperationDelete {
				action = "aws.test/native/delete"
			}
			rec.Properties.Execution = &datamodel.AWSExecution{RecordID: testRecordID, Action: action, RequestToken: f.op.String()}
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
			h := &boundStartHandler{Handler: f.fake}
			f.handler = h
			c, err := NewBoundAwaitController(ctrl.Options{DatabaseClient: f.db}, f.clients(), execution.NewRuntime(execution.RuntimeOptions{ComponentMode: authz.ModeOff}), v1.OperationPut)
			require.NoError(t, err)
			got, result, err := c.(*AwaitController).sendStart(t.Context(), f.store, f.id, &ctrl.Request{ResourceID: startID, OperationID: f.op}, op)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.False(t, result.Requeue)
			require.Nil(t, result.Error)
			require.Equal(t, []any{nil}, h.work, "previously bound deferred work continues unbound in Off")
		})
	}
}

func Test_SendStart_ReplacementBinding(t *testing.T) {
	for _, replacementWins := range []bool{false, true} {
		t.Run(map[bool]string{false: "sender wins", true: "replacement wins"}[replacementWins], func(t *testing.T) {
			f := newStartFixture(t, records.OperationUpdate)
			old := execution.AWSPlaneWork{RecordID: "0b5e6f1c-7f63-4c0e-9a0e-2f4a5d6b7c8d", ResourceID: strings.ToLower(startID), Action: "aws.test/native/write"}
			next := old
			next.RecordID = "2b5e6f1c-7f63-4c0e-9a0e-2f4a5d6b7c8d"
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			rec.Properties.PendingLastApplied = map[string]any{"Name": "app-native", "Size": 2}
			rec.Properties.Execution = &datamodel.AWSExecution{RecordID: old.RecordID, Action: old.Action, RequestToken: f.op.String()}
			etag, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
			nextToken := uuid.New()
			rec.Properties.RequestToken = nextToken.String()
			rec.Properties.Execution = &datamodel.AWSExecution{RecordID: next.RecordID, Action: next.Action, RequestToken: nextToken.String()}
			replace := func() error {
				_, err := f.store.Save(t.Context(), rec, etag)
				return err
			}
			h := &boundStartHandler{Handler: f.fake}
			f.handler = h
			if replacementWins {
				require.NoError(t, replace())
			} else {
				h.after = func() { require.ErrorIs(t, replace(), &database.ErrConcurrency{}) }
			}
			c, err := NewBoundAwaitController(ctrl.Options{DatabaseClient: f.db}, f.clients(), &fakeBinder{}, v1.OperationPut)
			require.NoError(t, err)
			got, result, err := c.(*AwaitController).sendStart(t.Context(), f.store, f.id, &ctrl.Request{ResourceID: startID, OperationID: f.op}, records.OperationUpdate)
			require.NoError(t, err)
			if replacementWins {
				require.Nil(t, got)
				require.Equal(t, v1.CodeOperationCanceled, result.Error.Code)
				require.Empty(t, h.work, "a superseded delivery must not send")
				require.Equal(t, next.RecordID, f.record().Properties.Execution.RecordID)
				_, result, err = c.(*AwaitController).sendStart(t.Context(), f.store, f.id, &ctrl.Request{ResourceID: startID, OperationID: nextToken}, records.OperationUpdate)
				require.NoError(t, err)
				require.Nil(t, result.Error)
				require.Equal(t, []any{next}, h.work)
			} else {
				require.NotNil(t, got)
				require.Nil(t, result.Error)
				require.Equal(t, []any{old}, h.work)
				require.Equal(t, old.RecordID, f.record().Properties.Execution.RecordID)
			}
		})
	}
}

type unavailableInventory struct{ database.Client }

func (d unavailableInventory) Query(context.Context, database.Query, ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	return nil, errors.New("inventory unavailable")
}

func Test_Await_ExecutionEndsWhileWaiting(t *testing.T) {
	for _, status := range []string{"expired", "revoked", "ancestor revoked"} {
		for _, redelivered := range []bool{false, true} {
			t.Run(status+map[bool]string{true: "/redelivered", false: "/busy"}[redelivered], func(t *testing.T) {
				f := newStartFixture(t, records.OperationCreate)
				now := time.Now().UTC()
				clock := func() time.Time { return now }
				store := execution.NewStore(f.db, clock)
				catalog, err := authorization.NewCatalog(nil)
				require.NoError(t, err)
				pair := model.ActionTarget{Action: "aws.test/native/write", Target: strings.ToLower(startID)}
				approval := model.Approval{
					Subject: "user", Submitter: "bicep-de.radius-system.svc", Application: "/app", Environment: "/env",
					TemplateDigest: "sha256:approved", Actions: []string{pair.Action}, Targets: []string{pair.Target},
					Bounds: []model.ActionTarget{pair}, Routes: []model.ActionTarget{pair},
				}
				parent, parentETag, err := store.CreateRecord(t.Context(), approval, now.Add(time.Hour))
				require.NoError(t, err)
				record := parent
				if status == "ancestor revoked" {
					approval.ParentRecordID = parent.ID
					record, _, err = store.CreateNestedRecord(t.Context(), parent.ID, parentETag, approval, parent.ExpiresAt)
					require.NoError(t, err)
				}
				rec, etag, err := f.store.Get(t.Context(), f.id)
				require.NoError(t, err)
				rec.Properties.PendingLastApplied = map[string]any{"Name": "app-native"}
				rec.Properties.Execution = &datamodel.AWSExecution{RecordID: record.ID, Action: pair.Action, RequestToken: f.op.String()}
				_, err = f.store.Save(t.Context(), rec, etag)
				require.NoError(t, err)
				end := func() {
					switch status {
					case "expired":
						now = parent.ExpiresAt
					case "revoked":
						_, err := store.EndRecord(t.Context(), parent.ID, parentETag, model.RecordRevoked)
						require.NoError(t, err)
					case "ancestor revoked":
						failing := execution.NewStore(unavailableInventory{f.db}, clock)
						_, err := failing.EndRecord(t.Context(), parent.ID, parentETag, model.RecordRevoked)
						require.Error(t, err, "simulate a crash/outage after ending the parent but before descendant cascade")
						child, _, err := store.GetRecord(t.Context(), record.ID)
						require.NoError(t, err)
						require.Equal(t, model.RecordActive, child.Status)
					}
				}
				h := &boundStartHandler{Handler: f.fake}
				f.handler = h
				if redelivered {
					end()
				} else {
					f.fake.SetBusy(1)
					h.after = end
				}
				runtime := execution.NewRuntime(execution.RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: store, Catalog: catalog, Now: clock, IsolationReadiness: isolationReady})
				c, err := NewBoundAwaitController(ctrl.Options{DatabaseClient: f.db}, f.clients(), runtime, v1.OperationPut)
				require.NoError(t, err)
				result, err := c.Run(t.Context(), &ctrl.Request{ResourceID: startID, OperationID: f.op})
				require.NoError(t, err)
				require.NotNil(t, result.Error)
				require.Equal(t, v1.CodeExecutionRecordNotActive, result.Error.Code)
				wantCalls := 1
				if redelivered {
					wantCalls = 0
				}
				require.Len(t, h.work, wantCalls)
				if !redelivered {
					require.Equal(t, execution.AWSPlaneWork{RecordID: record.ID, ResourceID: pair.Target, Action: pair.Action}, h.work[0])
				}
				require.Nil(t, f.cc.Resource(startType, "app-native"))
				require.Empty(t, f.record().Properties.StartState)
				require.Equal(t, f.op.String(), f.record().Properties.LastRequestToken)
			})
		}
	}
}

// boundClient records the work bound to each Cloud Control status poll.
type boundClient struct {
	ucp_aws.AWSCloudControlClient
	polls []any
}

func (c *boundClient) GetResourceRequestStatus(ctx context.Context, params *cloudcontrol.GetResourceRequestStatusInput, optFns ...func(*cloudcontrol.Options)) (*cloudcontrol.GetResourceRequestStatusOutput, error) {
	c.polls = append(c.polls, ctx.Value(boundKey{}))
	return c.AWSCloudControlClient.GetResourceRequestStatus(ctx, params, optFns...)
}

func (f *fixture) runBound(binder ExecutionBinder, client *boundClient) ctrl.Result {
	f.t.Helper()
	c, err := NewBoundAwaitController(ctrl.Options{DatabaseClient: f.db}, ucp_aws.Clients{CloudControl: client}, binder, v1.OperationPut)
	require.NoError(f.t, err)
	result, _ := c.Run(f.t.Context(), &ctrl.Request{ResourceID: vpcID, OperationID: f.op})
	return result
}

func (f *fixture) setExecution(change func(*datamodel.AWSResource)) {
	f.t.Helper()
	rec := f.record()
	change(rec)
	_, err := f.store.Save(f.t.Context(), rec, f.etag())
	require.NoError(f.t, err)
}

func Test_Await_BindsExecution(t *testing.T) {
	f := newFixture(t)
	f.accept(records.OperationCreate)
	f.setExecution(func(rec *datamodel.AWSResource) {
		rec.Properties.Execution = &datamodel.AWSExecution{RecordID: testRecordID, Action: "aws.ec2/vpc/write", RequestToken: rec.Properties.RequestToken}
	})
	binder := &fakeBinder{}
	client := &boundClient{AWSCloudControlClient: f.cc}

	result := f.runBound(binder, client)
	require.Nil(t, result.Error)
	work := execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(vpcID), Action: "aws.ec2/vpc/write"}
	require.Equal(t, []execution.AWSPlaneWork{work}, binder.calls)
	require.NotEmpty(t, client.polls)
	for _, bound := range client.polls {
		require.Equal(t, work, bound, "every AWS call runs bound to the operation's record")
	}
	require.Equal(t, v1.ProvisioningStateSucceeded, f.record().ProvisioningState())
}

func Test_Await_UnboundExecution(t *testing.T) {
	for name, change := range map[string]func(*datamodel.AWSResource){
		"none": func(*datamodel.AWSResource) {},
		"other operation": func(rec *datamodel.AWSResource) {
			rec.Properties.Execution = &datamodel.AWSExecution{RecordID: testRecordID, Action: "aws.ec2/vpc/write", RequestToken: "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.accept(records.OperationCreate)
			f.setExecution(change)
			binder := &fakeBinder{}
			client := &boundClient{AWSCloudControlClient: f.cc}
			result := f.runBound(binder, client)
			require.Nil(t, result.Error)
			require.Empty(t, binder.calls, "only the request that queued the operation binds it")
			for _, bound := range client.polls {
				require.Nil(t, bound)
			}
		})
	}
}

func Test_Await_ExecutionDenied(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		requeue bool
		code    string
	}{
		{name: "denied", err: &authz.DeniedError{Code: v1.CodeExecutionRecordNotActive, Action: "aws.ec2/vpc/write", Target: vpcID}, code: v1.CodeExecutionRecordNotActive},
		{name: "outside the record", err: &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: "aws.ec2/vpc/write", Target: vpcID}, code: v1.CodeGrantScopeExceeded},
		{name: "unavailable", err: errors.New("database down"), requeue: true},
		{name: "adapters missing", err: execution.ErrAdapterUnavailable, requeue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.accept(records.OperationCreate)
			f.setExecution(func(rec *datamodel.AWSResource) {
				rec.Properties.Execution = &datamodel.AWSExecution{RecordID: testRecordID, Action: "aws.ec2/vpc/write", RequestToken: rec.Properties.RequestToken}
			})
			token := f.record().Properties.RequestToken
			client := &boundClient{AWSCloudControlClient: f.cc}
			result := f.runBound(&fakeBinder{err: tc.err}, client)
			require.Empty(t, client.polls, "AWS is not called for an operation its record does not approve")
			require.Equal(t, tc.requeue, result.Requeue)
			if tc.requeue {
				require.Nil(t, result.Error)
			} else {
				require.NotNil(t, result.Error)
				require.Equal(t, tc.code, result.Error.Code)
			}
			require.Equal(t, token, f.record().Properties.RequestToken, "the record keeps the AWS request, so a later request continues it")
		})
	}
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

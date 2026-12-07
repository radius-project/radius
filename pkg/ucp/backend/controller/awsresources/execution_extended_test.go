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
	"cmp"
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
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

func Test_SendStart_ExecutionExtended(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sendOp     string
		change     func(*datamodel.AWSResource)
		revokeBusy bool
		wantCalls  int
	}{
		{name: "revoked while busy", sendOp: records.OperationUpdate, revokeBusy: true, wantCalls: 1},
		{name: "wrong token", sendOp: records.OperationUpdate, change: func(rec *datamodel.AWSResource) {
			rec.Properties.Execution.RequestToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
		}},
		{name: "wrong action", sendOp: records.OperationUpdate, change: func(rec *datamodel.AWSResource) {
			rec.Properties.Execution.Action = "aws.test/native/read"
		}},
		{name: "wrong operation", sendOp: records.OperationCreate},
	} {
		t.Run(records.OperationUpdate+"/"+tc.name, func(t *testing.T) {
			binder := &fakeBinder{}
			f, h, c, action := startBound(t, records.OperationUpdate, binder)
			if tc.change != nil {
				f.saveWith(tc.change)
			}
			if tc.revokeBusy {
				f.fake.SetBusy(1)
				h.after = func() {
					binder.err = &authz.DeniedError{Code: v1.CodeExecutionRecordNotActive, Action: action, Target: startID}
				}
			}
			got, result := f.sendStart(c, tc.sendOp, f.op)
			require.Nil(t, got)
			require.NotNil(t, result.Error)
			rec := f.record()
			require.Empty(t, rec.Properties.StartState)
			require.Equal(t, f.op.String(), rec.Properties.LastRequestToken)
			requireBoundStartWork(t, h, action, tc.wantCalls)
		})
	}

	requireWaiting := func(t *testing.T, f *startFixture, c *AwaitController) {
		t.Helper()
		got, result := f.sendStart(c, records.OperationUpdate, f.op)
		require.Nil(t, got)
		require.True(t, result.Requeue)
		rec := f.record()
		require.Equal(t, records.StartWaiting, rec.Properties.StartState)
		require.NotNil(t, rec.Properties.Execution)
	}
	t.Run(records.OperationUpdate+"/missing binder", func(t *testing.T) {
		f, h, c, action := startBound(t, records.OperationUpdate, nil)
		requireWaiting(t, f, c)
		requireBoundStartWork(t, h, action, 0)
	})
	t.Run(records.OperationUpdate+"/outage while busy", func(t *testing.T) {
		binder := &fakeBinder{}
		f, h, c, action := startBound(t, records.OperationUpdate, binder)
		f.fake.SetBusy(1)
		h.after = func() { binder.err = errors.New("execution store unavailable") }
		requireWaiting(t, f, c)
		binder.err, h.after = nil, nil
		got, result := f.sendStart(c, records.OperationUpdate, f.op)
		require.Nil(t, result.Error)
		require.NotNil(t, got, "redelivery retries the same bound operation after the store recovers")
		requireBoundStartWork(t, h, action, 2)
	})
}

func Test_SendStart_ReplacementBinding(t *testing.T) {
	for _, replacementWins := range []bool{false, true} {
		t.Run(map[bool]string{false: "sender wins", true: "replacement wins"}[replacementWins], func(t *testing.T) {
			f, h, c, _ := startBound(t, records.OperationUpdate, &fakeBinder{})
			old := execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(startID), Action: "aws.test/native/write"}
			next := old
			next.RecordID = "2b5e6f1c-7f63-4c0e-9a0e-2f4a5d6b7c8d"
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			nextToken := uuid.New()
			rec.Properties.RequestToken = nextToken.String()
			rec.Properties.Execution = &datamodel.AWSExecution{RecordID: next.RecordID, Action: next.Action, RequestToken: nextToken.String()}
			replace := func() error {
				_, err := f.store.Save(t.Context(), rec, etag)
				return err
			}
			if replacementWins {
				require.NoError(t, replace())
			} else {
				h.after = func() { require.ErrorIs(t, replace(), &database.ErrConcurrency{}) }
			}
			got, result := f.sendStart(c, records.OperationUpdate, f.op)
			if replacementWins {
				require.Nil(t, got)
				require.Equal(t, v1.CodeOperationCanceled, result.Error.Code)
				require.Empty(t, h.work, "a superseded delivery must not send")
				require.Equal(t, next.RecordID, f.record().Properties.Execution.RecordID)
				_, result = f.sendStart(c, records.OperationUpdate, nextToken)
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

// Test_Await_ExecutionEndsWhileWaiting ends the record before the first send (redelivered) or while AWS is busy.
func Test_Await_ExecutionEndsWhileWaiting(t *testing.T) {
	for _, tc := range []struct {
		status      string
		redelivered bool
	}{{"expired", false}, {"revoked", true}, {"ancestor revoked", false}} {
		t.Run(tc.status, func(t *testing.T) {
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
			if tc.status == "ancestor revoked" {
				approval.ParentRecordID = parent.ID
				record, _, err = store.CreateNestedRecord(t.Context(), parent.ID, parentETag, approval, parent.ExpiresAt)
				require.NoError(t, err)
			}
			f.saveWith(func(rec *datamodel.AWSResource) {
				rec.Properties.PendingLastApplied = map[string]any{"Name": "app-native"}
				rec.Properties.Execution = &datamodel.AWSExecution{RecordID: record.ID, Action: pair.Action, RequestToken: f.op.String()}
			})
			end := func() {
				switch tc.status {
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
			var want []any
			if tc.redelivered {
				end()
			} else {
				f.fake.SetBusy(1)
				h.after = end
				want = []any{execution.AWSPlaneWork{RecordID: record.ID, ResourceID: pair.Target, Action: pair.Action}}
			}
			runtime := execution.NewRuntime(execution.RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: store, Catalog: catalog, Now: clock, IsolationReadiness: isolationReady})
			c, err := NewBoundAwaitController(ctrl.Options{DatabaseClient: f.db}, f.clients(), runtime, v1.OperationPut)
			require.NoError(t, err)
			result, err := c.Run(t.Context(), &ctrl.Request{ResourceID: startID, OperationID: f.op})
			require.NoError(t, err)
			require.Equal(t, v1.CodeExecutionRecordNotActive, result.Error.Code)
			require.Equal(t, want, h.work)
			require.Nil(t, f.cc.Resource(startType, "app-native"))
			require.Empty(t, f.record().Properties.StartState)
			require.Equal(t, f.op.String(), f.record().Properties.LastRequestToken)
		})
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

func Test_Await_Execution(t *testing.T) {
	work := execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(vpcID), Action: "aws.ec2/vpc/write"}
	for _, tc := range []struct {
		name    string
		save    bool
		token   string // the saved request token, when not the record's
		err     error
		requeue bool
	}{
		{name: "bound", save: true},
		{name: "none"},
		{name: "other operation", save: true, token: "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"},
		{name: "denied", save: true, err: &authz.DeniedError{Code: v1.CodeExecutionRecordNotActive, Action: work.Action, Target: vpcID}},
		{name: "unavailable", save: true, err: errors.New("database down"), requeue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.accept(records.OperationCreate)
			token := f.record().Properties.RequestToken
			if tc.save {
				f.saveWith(func(rec *datamodel.AWSResource) {
					rec.Properties.Execution = &datamodel.AWSExecution{RecordID: testRecordID, Action: work.Action, RequestToken: cmp.Or(tc.token, token)}
				})
			}
			binder := &fakeBinder{err: tc.err}
			client := &boundClient{AWSCloudControlClient: f.cc}
			result := f.runBound(binder, client)
			if tc.save && tc.token == "" {
				require.Equal(t, []execution.AWSPlaneWork{work}, binder.calls)
			} else {
				require.Empty(t, binder.calls, "only the request that queued the operation binds it")
			}
			switch {
			case tc.err == nil:
				require.Nil(t, result.Error)
				require.Equal(t, v1.ProvisioningStateSucceeded, f.record().ProvisioningState())
				require.NotEmpty(t, client.polls)
				for _, bound := range client.polls {
					if len(binder.calls) == 0 {
						require.Nil(t, bound)
					} else {
						require.Equal(t, work, bound, "every AWS call runs bound to the operation's record")
					}
				}
			case tc.requeue:
				require.True(t, result.Requeue)
				require.Nil(t, result.Error)
			default:
				require.Equal(t, v1.CodeExecutionRecordNotActive, result.Error.Code)
			}
			if tc.err != nil {
				require.Empty(t, client.polls, "AWS is not called for an operation its record does not approve")
				require.Equal(t, token, f.record().Properties.RequestToken, "the record keeps the AWS request, so a later request continues it")
			}
		})
	}
}

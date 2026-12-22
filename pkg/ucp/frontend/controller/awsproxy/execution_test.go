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

package awsproxy

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/backend/controller/awsresources"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

const testRecordID = "0b5e6f1c-7f63-4c0e-9a0e-2f4a5d6b7c8d"

// bindWork makes every request bound to work for the rest of the test.
func bindWork(t *testing.T, work *execution.AWSPlaneWork) {
	t.Helper()
	previous := boundAWSPlaneWork
	t.Cleanup(func() { boundAWSPlaneWork = previous })
	boundAWSPlaneWork = func(context.Context) (execution.AWSPlaneWork, bool) {
		if work == nil {
			return execution.AWSPlaneWork{}, false
		}
		return *work, true
	}
}

func Test_TrackExecution(t *testing.T) {
	for _, tc := range []struct {
		name      string
		work      *execution.AWSPlaneWork
		wantBound bool
	}{
		{name: "unbound"},
		{
			name:      "bound",
			work:      &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(vpcPath), Action: "aws.ec2/vpc/write"},
			wantBound: true,
		},
		{
			// Bound work names resources by lowercase identity; any other spelling is not this resource's work.
			name: "not lowercase",
			work: &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: vpcPath, Action: "aws.ec2/vpc/write"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bindWork(t, tc.work)
			h := newHarness(t)
			require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
			rec := h.record(vpcPath)
			require.NotEmpty(t, rec.Properties.RequestToken)
			var want *datamodel.AWSExecution
			if tc.wantBound {
				want = &datamodel.AWSExecution{RecordID: tc.work.RecordID, Action: tc.work.Action, RequestToken: rec.Properties.RequestToken}
			}
			require.Equal(t, want, rec.Properties.Execution)
		})
	}
}

func Test_TrackExecutionReplacedByLaterRequest(t *testing.T) {
	bindWork(t, &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(vpcPath), Action: "aws.ec2/vpc/write"})
	h := newHarness(t)
	require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	require.NotNil(t, h.record(vpcPath).Properties.Execution)
	h.finish()

	bindWork(t, nil)
	require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
	require.Nil(t, h.record(vpcPath).Properties.Execution, "an unbound request does not continue an earlier request's record")
}

type cleanupRevoker struct {
	*stateful
	after func()
}

func (h *cleanupRevoker) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	progress, err := h.Handler.Progress(ctx, scope, identifier, op)
	h.after()
	return progress, err
}

func Test_AcceptedCreateRetryCleanupAuthority(t *testing.T) {
	testAcceptedCreateRetryCleanupAuthority(t, []string{"active", "revoked", "unavailable", "off"})
}

func testAcceptedCreateRetryCleanupAuthority(t *testing.T, scenarios []string) {
	t.Helper()
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			h := newNativeHarness(t)
			s := h.withStateful()
			now := time.Now().UTC()
			store := execution.NewStore(h.db, func() time.Time { return now })
			catalog, err := authorization.NewCatalog(nil)
			require.NoError(t, err)
			pair := model.ActionTarget{Action: "aws.test/native/write", Target: strings.ToLower(nativePath)}
			record, etag, err := store.CreateRecord(t.Context(), model.Approval{
				Subject: "user", Submitter: "bicep-de.radius-system.svc", Application: "/app", Environment: "/env",
				TemplateDigest: "sha256:approved", Actions: []string{pair.Action}, Targets: []string{pair.Target},
				Bounds: []model.ActionTarget{pair}, Routes: []model.ActionTarget{pair},
			}, now.Add(time.Hour))
			require.NoError(t, err)
			if scenario == "revoked while polling" {
				h.native, err = native.NewRegistry(schemas.Catalog{Native: map[string]string{nativeType: nativeSchemas[nativeType]}}, &cleanupRevoker{stateful: s, after: func() {
					_, err := store.EndRecord(t.Context(), record.ID, etag, model.RecordRevoked)
					require.NoError(t, err)
				}})
				require.NoError(t, err)
			}
			bindWork(t, &execution.AWSPlaneWork{RecordID: record.ID, ResourceID: pair.Target, Action: pair.Action})
			require.Equal(t, http.StatusCreated, h.put(nativePath, nativeProperties(1)).status)
			before := *h.record(nativePath).Properties.Execution
			require.Empty(t, *s.cleanups)
			h.saveRecord(nativePath, func(rec *datamodel.AWSResource) {
				rec.SetProvisioningState(v1.ProvisioningStateAccepted)
				switch scenario {
				case "legacy", "off":
					rec.Properties.Execution = nil
				case "stale binding":
					rec.Properties.Execution.RequestToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
				case "delete binding":
					rec.Properties.Execution.Action = "aws.test/native/delete"
				}
			})
			saved := h.record(nativePath).Properties.Execution
			bindWork(t, &execution.AWSPlaneWork{RecordID: record.ID, ResourceID: pair.Target, Action: "aws.test/native/delete"})
			require.Equal(t, http.StatusConflict, h.delete(nativePath, testOwner).status)
			require.Equal(t, saved, h.record(nativePath).Properties.Execution, "the opposite-action retry must preserve authority for the same accepted token")

			mode := authz.ModeEnforce
			if scenario == "off" {
				mode = authz.ModeOff
			}
			runtime := execution.NewRuntime(execution.RuntimeOptions{ComponentMode: mode, Store: store, Catalog: catalog, Now: func() time.Time { return now }, IsolationReadiness: isolationReady})
			var binder awsresources.ExecutionBinder = runtime
			switch scenario {
			case "revoked":
				_, err = store.EndRecord(t.Context(), record.ID, etag, model.RecordRevoked)
				require.NoError(t, err)
			case "unavailable":
				binder = execution.NewRuntime(execution.RuntimeOptions{ComponentMode: authz.ModeEnforce})
			case "missing binder":
				binder = nil
			}
			req := h.dequeueRequest()
			require.Equal(t, before.RequestToken, req.OperationID.String())
			controller, err := awsresources.NewBoundAwaitController(ctrl.Options{DatabaseClient: h.db}, h.clients(), binder, v1.OperationPut)
			require.NoError(t, err)
			result, err := controller.Run(t.Context(), req)
			require.NoError(t, err)
			switch scenario {
			case "active", "off":
				require.Nil(t, result.Error)
				require.False(t, result.Requeue)
				require.Len(t, *s.cleanups, 1)
			case "revoked":
				require.NotNil(t, result.Error)
				require.Equal(t, v1.CodeExecutionRecordNotActive, result.Error.Code)
				require.Empty(t, *s.cleanups)
			case "unavailable":
				require.True(t, result.Requeue)
				require.Empty(t, *s.cleanups)
			default:
				require.Empty(t, *s.cleanups, "unbound, stale, wrong-action or missing authority cannot authorize mutating cleanup")
			}
		})
	}
}

func (h *harness) dequeueRequest() *ctrl.Request {
	h.t.Helper()
	msg, err := h.queue.Dequeue(h.t.Context(), queue.QueueClientConfig{})
	require.NoError(h.t, err)
	req := &ctrl.Request{}
	require.NoError(h.t, json.Unmarshal(msg.Data, req))
	return req
}

// isolationReady is a test-only readiness check; production supplies none yet.
func isolationReady(context.Context) error { return nil }

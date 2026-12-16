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
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	kmsnative "github.com/radius-project/radius/pkg/ucp/aws/native/handlers/kms"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

// staleRecords makes every record look abandoned for the rest of the test.
func staleRecords(t *testing.T) {
	t.Helper()
	records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
	t.Cleanup(func() { records.Now = time.Now })
}

func Test_AcceptedCreateRetryCleanupAuthorityExtended(t *testing.T) {
	testAcceptedCreateRetryCleanupAuthority(t, []string{"revoked while polling", "legacy", "stale binding", "delete binding", "missing binder"})
}

func Test_WaitingExecutionReplacement(t *testing.T) {
	for _, tc := range []struct{ op, replacement string }{
		{records.OperationUpdate, "another record"},
		{records.OperationDelete, "unbound no-op"},
	} {
		t.Run(tc.op+"/"+tc.replacement, func(t *testing.T) {
			h := newWaitHarness(t)
			h.deploy(nativePath, nativeProperties(1))
			action, method := "aws.test/native/write", v1.OperationPut
			if tc.op == records.OperationDelete {
				action, method = "aws.test/native/delete", v1.OperationDelete
			}
			bindWork(t, &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(nativePath), Action: action})
			h.fake.SetBusy(1)
			if tc.op == records.OperationDelete {
				require.Equal(t, http.StatusAccepted, h.delete(nativePath, testOwner).status)
			} else {
				require.Equal(t, http.StatusCreated, h.put(nativePath, nativeProperties(2)).status)
			}
			before := h.requireWaiting(nativePath, records.StateOf(tc.op))
			require.Equal(t, &datamodel.AWSExecution{RecordID: testRecordID, Action: action, RequestToken: before.Properties.RequestToken}, before.Properties.Execution)
			req := h.dequeueRequest()
			if tc.replacement == "another record" {
				next := &execution.AWSPlaneWork{RecordID: "2b5e6f1c-7f63-4c0e-9a0e-2f4a5d6b7c8d", ResourceID: strings.ToLower(nativePath), Action: "aws.test/native/write"}
				bindWork(t, next)
				h.fake.SetBusy(1)
				require.Equal(t, http.StatusCreated, h.put(nativePath, nativeProperties(3)).status)
				after := h.requireWaiting(nativePath, v1.ProvisioningStateUpdating)
				require.NotEqual(t, req.OperationID.String(), after.Properties.RequestToken)
				require.Equal(t, &datamodel.AWSExecution{RecordID: next.RecordID, Action: next.Action, RequestToken: after.Properties.RequestToken}, after.Properties.Execution)
			} else {
				bindWork(t, nil)
				require.Equal(t, http.StatusOK, h.put(nativePath, nativeProperties(1)).status)
				require.Empty(t, h.record(nativePath).Properties.RequestToken)
				require.Nil(t, h.record(nativePath).Properties.Execution, "replacing unsent work must discard its binding")
			}
			after := h.record(nativePath)
			h.fake.Calls()
			result := h.rerun(req, method)
			require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
			require.Empty(t, writes(h.fake.Calls()))
			require.Equal(t, after, h.record(nativePath), "the old delivery cannot overwrite the replacement")
		})
	}
}

func Test_SendingExecutionIsNotAcceptedRecovery(t *testing.T) {
	for _, bound := range []bool{false, true} {
		t.Run(map[bool]string{false: "unbound retry", true: "different record"}[bound], func(t *testing.T) {
			h := newWaitHarness(t)
			work := &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(nativePath), Action: "aws.test/native/write"}
			bindWork(t, work)
			h.fake.SetBusy(1)
			require.Equal(t, http.StatusCreated, h.put(nativePath, map[string]any{"Name": "app-native", "Size": 1}).status)
			h.saveRecord(nativePath, func(rec *datamodel.AWSResource) {
				rec.Properties.StartState = records.StartSending
				rec.Properties.StartHolder = "sender"
			})
			before := h.record(nativePath).Properties.Execution
			staleRecords(t)
			bindWork(t, nil)
			if bound {
				bindWork(t, &execution.AWSPlaneWork{RecordID: "2b5e6f1c-7f63-4c0e-9a0e-2f4a5d6b7c8d", ResourceID: work.ResourceID, Action: "aws.test/native/delete"})
			}
			h.fake.Calls()
			resp := h.delete(nativePath, testOwner)
			require.Equal(t, http.StatusConflict, resp.status, resp.raw)
			require.Equal(t, before, h.record(nativePath).Properties.Execution, "an uncertain first send must retain its original authority")
			require.Empty(t, writes(h.fake.Calls()))
		})
	}
}

func Test_BoundKMSGrantRecovery(t *testing.T) {
	const path = providers + "AWS.KMS/Grant/app-grant"
	properties := map[string]any{
		"KeyId":            "arn:aws:kms:us-west-2:123456789012:key/1234abcd-12ab-34cd-56ef-1234567890ab",
		"GranteePrincipal": "arn:aws:iam::123456789012:role/app",
		"Operations":       []any{"Decrypt"},
	}
	for _, tc := range []struct {
		name    string
		pending string
		action  string
	}{
		{"delete cannot create a grant", records.OperationCreate, "aws.kms/grant/delete"},
		{"write recovers a create a stopped delete was finding", records.OperationDelete, "aws.kms/grant/write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			api := &recoveryGrantAPI{t: t}
			handler := kmsnative.NewGrant(api)
			catalog, err := schemas.Load()
			require.NoError(t, err)
			h.native, err = native.NewRegistry(catalog, handler)
			require.NoError(t, err)
			h.saveRecord(path, func(rec *datamodel.AWSResource) {
				rec.Properties.Handler = records.HandlerNative
				rec.Properties.ClientToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
				rec.Properties.PendingLastApplied = properties
				rec.Properties.PendingOperation = tc.pending
				rec.SetProvisioningState(records.StateOf(tc.pending))
			})
			staleRecords(t)
			before := h.record(path)
			bindWork(t, &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(path), Action: tc.action})

			if tc.action == "aws.kms/grant/delete" {
				resp := h.delete(path, testOwner)
				require.Zero(t, api.creates, "a delete approval must not send CreateGrant through Find")
				require.Equal(t, http.StatusConflict, resp.status, resp.raw)
				require.Contains(t, resp.message(), "interrupted create")
				// The record, which an older UCP could have saved, keeps when it was last saved as its send time.
				saved := records.LastModified(before).UTC()
				before.Properties.CreateSentAt = &saved
				require.Equal(t, before.Properties, h.record(path).Properties)
				return
			}
			resp := h.put(path, properties)
			require.Contains(t, []int{http.StatusOK, http.StatusCreated}, resp.status, resp.raw)
			require.Equal(t, 1, api.creates)
			rec := h.record(path)
			require.NotEmpty(t, rec.Properties.AWSIdentifier)
			if rec.Properties.RequestToken != "" {
				require.Equal(t, tc.action, rec.Properties.Execution.Action)
			}
		})
	}
}

type recoveryGrantAPI struct {
	t       *testing.T
	creates int
	grant   *kmstypes.GrantListEntry
}

func (a *recoveryGrantAPI) CreateGrant(_ context.Context, in *kms.CreateGrantInput, _ ...func(*kms.Options)) (*kms.CreateGrantOutput, error) {
	a.creates++
	a.grant = &kmstypes.GrantListEntry{
		KeyId: in.KeyId, GrantId: aws.String(strings.Repeat("a", 64)), Name: in.Name,
		GranteePrincipal: in.GranteePrincipal, Operations: in.Operations,
	}
	return &kms.CreateGrantOutput{GrantId: a.grant.GrantId}, nil
}

func (a *recoveryGrantAPI) ListGrants(_ context.Context, _ *kms.ListGrantsInput, _ ...func(*kms.Options)) (*kms.ListGrantsOutput, error) {
	out := &kms.ListGrantsOutput{}
	if a.grant != nil {
		out.Grants = []kmstypes.GrantListEntry{*a.grant}
	}
	return out, nil
}

func (a *recoveryGrantAPI) RetireGrant(_ context.Context, _ *kms.RetireGrantInput, _ ...func(*kms.Options)) (*kms.RetireGrantOutput, error) {
	return nil, errors.New("retirement interrupted")
}

func (a *recoveryGrantAPI) DescribeKey(_ context.Context, _ *kms.DescribeKeyInput, _ ...func(*kms.Options)) (*kms.DescribeKeyOutput, error) {
	a.t.Fatal("the stored key ARN does not need resolution")
	return nil, nil
}

// A bound request carries out only the action its record approves. Recovering an interrupted operation of another
// action is left to a request bound to that action, so a bound PUT never sends a delete and a bound DELETE never sends
// a create. An operation AWS already accepted is still resumed with its original authority, never the retry's.
func Test_BoundRecovery(t *testing.T) {
	vpcID := strings.ToLower(vpcPath)
	write := &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: vpcID, Action: "aws.ec2/vpc/write"}
	del := &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: vpcID, Action: "aws.ec2/vpc/delete"}

	t.Run("a bound PUT does not send an interrupted delete", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Put(vpcType, "vpc-1", map[string]any{"VpcId": "vpc-1"})
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
			rec.Properties.AWSIdentifier = "vpc-1"
			rec.Properties.PendingOperation = records.OperationDelete
			rec.SetProvisioningState(v1.ProvisioningStateDeleting)
		})
		staleRecords(t)
		before := h.record(vpcPath)
		h.cc.Calls()

		bindWork(t, write)
		resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "interrupted delete")
		require.Empty(t, h.cc.Calls())
		require.Equal(t, before, h.record(vpcPath))

		bindWork(t, del)
		require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
		require.Equal(t, []string{"DeleteResource"}, operations(h.cc.Calls()))
	})

	t.Run("a bound DELETE does not send an interrupted create again", func(t *testing.T) {
		h := newHarness(t)
		h.cc.Errors["CreateResource"] = errors.New("connection reset")
		require.Equal(t, http.StatusInternalServerError, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		delete(h.cc.Errors, "CreateResource")
		staleRecords(t)
		before := h.record(vpcPath)
		h.cc.Calls()

		bindWork(t, del)
		resp := h.delete(vpcPath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "interrupted create")
		require.Empty(t, h.cc.Calls())
		require.Equal(t, before, h.record(vpcPath))

		bindWork(t, write)
		resp = h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()))
	})

	t.Run("a bound DELETE may find a create with a read-only search", func(t *testing.T) {
		h := newNativeHarness(t)
		h.assigned.Opts.Recovery = native.RecoverBySearch
		h.saveRecord(assignedPath, func(rec *datamodel.AWSResource) {
			rec.Properties.Handler = records.HandlerNative
			rec.Properties.ClientToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
			rec.Properties.PendingLastApplied = map[string]any{"Size": 1}
			rec.Properties.PendingOperation = records.OperationCreate
			rec.SetProvisioningState(v1.ProvisioningStateProvisioning)
		})
		staleRecords(t)
		bindWork(t, &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(assignedPath), Action: "aws.test/assigned/delete"})
		resp := h.delete(assignedPath, testOwner)
		require.Equal(t, http.StatusNoContent, resp.status, resp.raw)
		require.Equal(t, []string{"Find"}, methods(h.assigned.Calls()))
		require.Nil(t, h.record(assignedPath))
	})

	// A DELETE that reserved the delete of an uncertain create, then stopped before finding the create, leaves a
	// delete that never reached AWS: there was no identifier to delete. A bound PUT sends the create again.
	t.Run("a bound PUT resumes a create a stopped DELETE was recovering", func(t *testing.T) {
		h := newHarness(t)
		h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
			rec.Properties.ClientToken = "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111"
			rec.Properties.PendingLastApplied = map[string]any{"CidrBlock": "10.0.0.0/16"}
			rec.Properties.PendingOperation = records.OperationDelete
			rec.SetProvisioningState(v1.ProvisioningStateDeleting)
		})
		staleRecords(t)
		h.cc.Calls()

		bindWork(t, write)
		resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		calls := h.cc.Calls()
		require.Equal(t, []string{"CreateResource"}, operations(calls))
		require.Equal(t, "6f1d1b8b-6a29-4d47-8f0b-5ad7c1d3e111", calls[0].ClientToken)
		records.Now = time.Now
		h.finish()
		require.Equal(t, 1, h.cc.Count(vpcType))
	})

	t.Run("an accepted legacy operation never borrows the retry's authority", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			work *execution.AWSPlaneWork
		}{
			{name: "mismatch", work: write},
			{name: "match", work: del},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t)
				h.saveRecord(vpcPath, func(rec *datamodel.AWSResource) {
					rec.Properties.AWSIdentifier = "vpc-1"
					rec.Properties.PendingOperation = records.OperationDelete
					rec.Properties.RequestToken = "5d0c7a5e-1b2c-4d3e-8f40-0a1b2c3d4e5f"
					rec.SetProvisioningState(v1.ProvisioningStateDeleting)
				})
				staleRecords(t)
				bindWork(t, tc.work)
				if tc.work == write {
					require.Equal(t, http.StatusConflict, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
				} else {
					require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
				}
				rec := h.record(vpcPath)
				require.Equal(t, "5d0c7a5e-1b2c-4d3e-8f40-0a1b2c3d4e5f", rec.Properties.RequestToken)
				require.Nil(t, rec.Properties.Execution)
			})
		}
	})
}

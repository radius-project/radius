/*
Copyright 2023 The Radius Authors.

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
	"net/http"
	"slices"
	"testing"

	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
)

// failEvery makes every call of operation fail with code when Cloud Control reads its status, as when AWS keeps
// having the same temporary problem.
func failEvery(h *harness, operation string, code cctypes.HandlerErrorCode) {
	var hook func()
	hook = func() {
		h.cc.FailNext = code
		h.cc.Before[operation] = hook
	}
	h.cc.Before[operation] = hook
}

// ccCallsOf returns the Cloud Control calls of operation.
func ccCallsOf(calls []awsfake.Call, operation string) []awsfake.Call {
	return slices.DeleteFunc(slices.Clone(calls), func(c awsfake.Call) bool { return c.Operation != operation })
}

// Test_Resend_TemporaryFailure checks that the worker sends a Cloud Control call again when AWS fails it for a
// temporary reason, for a create, an update, and a delete, each with a new client token, and the operation succeeds.
func Test_Resend_TemporaryFailure(t *testing.T) {
	for _, code := range []cctypes.HandlerErrorCode{
		cctypes.HandlerErrorCodeNetworkFailure, cctypes.HandlerErrorCodeServiceInternalError,
		cctypes.HandlerErrorCodeThrottling, cctypes.HandlerErrorCodeGeneralServiceException,
		cctypes.HandlerErrorCodeInternalFailure,
	} {
		t.Run(string(code), func(t *testing.T) {
			h := newHarness(t)
			h.cc.FailNext = code
			resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)
			requireSucceeded(t, h.finish())
			rec := h.record(vpcPath)
			require.NotEmpty(t, rec.Properties.AWSIdentifier)
			require.Empty(t, rec.Properties.ClientToken, "the create finished")
			require.Nil(t, rec.Properties.Resend)
			creates := ccCallsOf(h.cc.Calls(), "CreateResource")
			require.Len(t, creates, 2)
			require.JSONEq(t, creates[0].Document, creates[1].Document)
			require.NotEqual(t, creates[0].ClientToken, creates[1].ClientToken)
			require.Len(t, h.cc.List(vpcType), 1, "one VPC")

			h.cc.FailNext = code
			resp = h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16", "EnableDnsSupport": true})
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)
			requireSucceeded(t, h.finish())
			updates := ccCallsOf(h.cc.Calls(), "UpdateResource")
			require.Len(t, updates, 2)
			require.JSONEq(t, updates[0].Document, updates[1].Document)
			require.Equal(t, true, h.record(vpcPath).Properties.LastApplied["EnableDnsSupport"])
			props, _ := h.cc.Read(vpcType, rec.Properties.AWSIdentifier)
			require.Equal(t, true, props["EnableDnsSupport"])

			h.cc.FailNext = code
			resp = h.delete(vpcPath, testOwner)
			require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
			requireSucceeded(t, h.finish())
			require.Len(t, ccCallsOf(h.cc.Calls(), "DeleteResource"), 2)
			require.Nil(t, h.record(vpcPath))
			require.Empty(t, h.cc.List(vpcType))
		})
	}
}

// Test_Resend_NotSent checks the failures the worker doesn't send again: a code that isn't temporary, a create or an
// update that carries a write-only value, which UCP never stores, and a call AWS keeps failing.
func Test_Resend_NotSent(t *testing.T) {
	t.Run("a failure that isn't temporary", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeInvalidRequest
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		require.Equal(t, v1.CodeInvalid, h.finish()[0].Error.Code)
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 1)
		require.Nil(t, h.record(vpcPath), "a failed create that made nothing removes the record")
	})

	t.Run("a create with a write-only value", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(clusterPath, map[string]any{"Name": "c1", "MasterUserPassword": password}).status)
		require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 1)
		require.Nil(t, h.record(clusterPath))
	})

	t.Run("an update with a write-only value", func(t *testing.T) {
		h := deployed(t, clusterPath, map[string]any{"Name": "c1", "MasterUserPassword": password})
		h.cc.Calls()
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(clusterPath, map[string]any{"Name": "c1", "MasterUserPassword": newPassword}).status)
		require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
		require.Len(t, ccCallsOf(h.cc.Calls(), "UpdateResource"), 1)
	})

	t.Run("AWS keeps failing the call", func(t *testing.T) {
		h := newHarness(t)
		failEvery(h, "CreateResource", cctypes.HandlerErrorCodeThrottling)
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		result := h.finish()[0]
		require.Equal(t, v1.CodeThrottled, result.Error.Code, "AWS's last error")
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 5, "the first call and 4 more")
		require.Nil(t, h.record(vpcPath))
	})

	t.Run("AWS keeps failing an update and a delete", func(t *testing.T) {
		h := deployed(t, vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
		h.cc.Calls()
		failEvery(h, "UpdateResource", cctypes.HandlerErrorCodeNetworkFailure)
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16", "EnableDnsSupport": true}).status)
		require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
		require.Len(t, ccCallsOf(h.cc.Calls(), "UpdateResource"), 5)
		delete(h.cc.Before, "UpdateResource")

		failEvery(h, "DeleteResource", cctypes.HandlerErrorCodeServiceInternalError)
		require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
		require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
		require.Len(t, ccCallsOf(h.cc.Calls(), "DeleteResource"), 5)
		require.NotNil(t, h.record(vpcPath), "AWS still has the VPC")
	})

	t.Run("AWS rejects the call sent again", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		h.cc.Errors["CreateResource"] = &smithy.GenericAPIError{Code: "ValidationException", Message: "invalid", Fault: smithy.FaultClient}
		result := h.finish()[0]
		require.Contains(t, result.Error.Message, "NetworkFailure", "the earlier request's error")
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 2)
		require.Nil(t, h.record(vpcPath))
	})

	t.Run("AWS throttles the call sent again", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		// The first call sent again is throttled, and the second goes through.
		h.cc.Errors["CreateResource"] = &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
		h.cc.Before["CreateResource"] = func() {
			h.cc.Before["CreateResource"] = func() { delete(h.cc.Errors, "CreateResource") }
		}
		requireSucceeded(t, h.finish())
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 3, "the throttled call counts as an attempt, and the next one goes through")
		require.NotNil(t, h.record(vpcPath))
	})
}

// Test_Resend_NamedCreate checks a create whose properties give the identifier. Cloud Control reports that identifier
// on a failed create even when it made nothing, so the worker still sends it again. When the first call made the
// resource, the call sent again finds the name taken, so AWS makes no second resource.
func Test_Resend_NamedCreate(t *testing.T) {
	t.Run("the first call made nothing", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "app-bucket"}).status)
		requireSucceeded(t, h.finish())
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 2)
		require.Equal(t, "app-bucket", h.record(bktPath).Properties.AWSIdentifier)
		require.Len(t, h.cc.List(bucketType), 1)
	})

	t.Run("the first call made the resource", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext, h.cc.FailNextMade = cctypes.HandlerErrorCodeNetworkFailure, true
		require.Equal(t, http.StatusCreated, h.put(bktPath, map[string]any{"BucketName": "app-bucket"}).status)
		results := h.finish()
		require.NotNil(t, results[0].Error)
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 2)
		require.Len(t, h.cc.List(bucketType), 1)
	})
}

// Test_Resend_DeleteGone checks a delete AWS failed for a temporary reason after it deleted the resource: the call
// sent again finds nothing, so the delete succeeds.
func Test_Resend_DeleteGone(t *testing.T) {
	h := newHarness(t)
	require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	requireSucceeded(t, h.finish())
	identifier := h.record(vpcPath).Properties.AWSIdentifier

	h.cc.FailNext = cctypes.HandlerErrorCodeInternalFailure
	require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
	h.cc.Remove(vpcType, identifier)
	requireSucceeded(t, h.finish())
	require.Len(t, ccCallsOf(h.cc.Calls(), "DeleteResource"), 2)
	require.Nil(t, h.record(vpcPath))
}

// Test_Resend_FailedCreateMadeTheResource checks a create AWS failed after it reported the identifier AWS assigned,
// which may have made the resource: it isn't sent again, the record keeps the identifier, and the next deploy updates
// the resource rather than creating a second one.
func Test_Resend_FailedCreateMadeTheResource(t *testing.T) {
	h := newHarness(t)
	h.cc.FailNext, h.cc.FailNextMade = cctypes.HandlerErrorCodeNetworkFailure, true
	require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
	require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 1)
	rec := h.record(vpcPath)
	require.NotEmpty(t, rec.Properties.AWSIdentifier)
	require.Empty(t, rec.Properties.ClientToken)
	require.Equal(t, v1.ProvisioningStateFailed, rec.ProvisioningState())

	resp := h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, resp.status, resp.raw)
	h.finish()
	require.Empty(t, ccCallsOf(h.cc.Calls(), "CreateResource"))
	require.Len(t, h.cc.List(vpcType), 1)
}

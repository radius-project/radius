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
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	cctypes "github.com/aws/aws-sdk-go-v2/service/cloudcontrol/types"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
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

// bucket returns a bucket template with a tag for each key, so an update can add an item to a list or remove one.
func bucket(keys ...string) map[string]any {
	tags := []any{}
	for _, k := range keys {
		tags = append(tags, map[string]any{"Key": k, "Value": "v"})
	}
	return map[string]any{"BucketName": "app-bucket", "Tags": tags}
}

// awsTags returns the keys of the tags AWS has on the bucket.
func awsTags(t *testing.T, h *harness) []string {
	t.Helper()
	props, ok := h.cc.Read(bucketType, "app-bucket")
	require.True(t, ok, "AWS has the bucket")
	keys := []string{}
	b, err := json.Marshal(props["Tags"])
	require.NoError(t, err)
	tags := []map[string]any{}
	require.NoError(t, json.Unmarshal(b, &tags))
	for _, tag := range tags {
		keys = append(keys, tag["Key"].(string))
	}
	return keys
}

var throttling = &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}

// Test_Resend_TemporaryFailure checks that the worker sends a Cloud Control call again when AWS fails it for a
// temporary reason, for a create whose template names the resource, an update, and a delete, each with a new client
// token, and the operation succeeds with what the template asks for in AWS.
func Test_Resend_TemporaryFailure(t *testing.T) {
	for _, code := range []cctypes.HandlerErrorCode{
		cctypes.HandlerErrorCodeNetworkFailure, cctypes.HandlerErrorCodeServiceInternalError,
		cctypes.HandlerErrorCodeThrottling, cctypes.HandlerErrorCodeGeneralServiceException,
		cctypes.HandlerErrorCodeInternalFailure,
	} {
		t.Run(string(code), func(t *testing.T) {
			h := newHarness(t)
			h.cc.FailNext = code
			resp := h.put(bktPath, bucket("a"))
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)
			requireSucceeded(t, h.finish())
			rec := h.record(bktPath)
			require.Equal(t, "app-bucket", rec.Properties.AWSIdentifier)
			require.Empty(t, rec.Properties.ClientToken, "the create finished")
			require.Nil(t, rec.Properties.Resend)
			creates := ccCallsOf(h.cc.Calls(), "CreateResource")
			require.Len(t, creates, 2)
			require.JSONEq(t, creates[0].Document, creates[1].Document)
			require.NotEqual(t, creates[0].ClientToken, creates[1].ClientToken)
			require.Len(t, h.cc.List(bucketType), 1, "one bucket")
			require.Equal(t, []string{"a"}, awsTags(t, h))

			h.cc.FailNext = code
			resp = h.put(bktPath, bucket("a", "b"))
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)
			requireSucceeded(t, h.finish())
			updates := ccCallsOf(h.cc.Calls(), "UpdateResource")
			require.Len(t, updates, 2)
			require.JSONEq(t, updates[0].Document, updates[1].Document, "AWS applied nothing, so the patch is the same")
			require.Equal(t, []string{"a", "b"}, awsTags(t, h))
			require.Len(t, h.record(bktPath).Properties.LastApplied["Tags"], 2)

			h.cc.FailNext = code
			resp = h.delete(bktPath, testOwner)
			require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
			requireSucceeded(t, h.finish())
			require.Len(t, ccCallsOf(h.cc.Calls(), "DeleteResource"), 2)
			require.Nil(t, h.record(bktPath))
			require.Empty(t, h.cc.List(bucketType))
		})
	}
}

// Test_Resend_NotSent checks the failures the worker doesn't send again: a code that isn't temporary, a create whose
// identifier AWS assigns, a create or an update that carries a write-only value, which UCP never stores, and a call AWS
// keeps failing or rejects.
func Test_Resend_NotSent(t *testing.T) {
	t.Run("a failure that isn't temporary", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeInvalidRequest
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
		require.Equal(t, v1.CodeInvalid, h.finish()[0].Error.Code)
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 1)
		require.Nil(t, h.record(bktPath), "a failed create that made nothing removes the record")
		require.Empty(t, h.cc.List(bucketType))
	})

	t.Run("a create whose identifier AWS assigns", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
		require.Nil(t, h.record(vpcPath).Properties.Resend)
		require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 1)
		require.NotNil(t, h.record(vpcPath).Properties.UnconfirmedCreate)
		require.Empty(t, h.cc.List(vpcType))
	})

	t.Run("a create with a write-only value", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(clusterPath, map[string]any{"Name": "c1", "MasterUserPassword": password}).status)
		require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 1)
		require.Nil(t, h.record(clusterPath))
		require.Empty(t, h.cc.List(clusterType))
	})

	t.Run("an update with a write-only value", func(t *testing.T) {
		h := deployed(t, clusterPath, map[string]any{"Name": "c1", "MasterUserPassword": password})
		h.cc.Calls()
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(clusterPath, map[string]any{"Name": "c1", "MasterUserPassword": newPassword}).status)
		require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
		require.Len(t, ccCallsOf(h.cc.Calls(), "UpdateResource"), 1)
	})

	t.Run("AWS keeps failing a create", func(t *testing.T) {
		h := newHarness(t)
		failEvery(h, "CreateResource", cctypes.HandlerErrorCodeThrottling)
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
		result := h.finish()[0]
		require.Equal(t, v1.CodeThrottled, result.Error.Code, "AWS's last error")
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 5, "the first call and 4 more")
		require.Empty(t, h.cc.List(bucketType))
		// A call sent again may have made the bucket, so the record keeps its identifier, and the next deploy reads it.
		require.Equal(t, "app-bucket", h.record(bktPath).Properties.AWSIdentifier)

		delete(h.cc.Before, "CreateResource")
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
		requireSucceeded(t, h.finish())
		require.Len(t, h.cc.List(bucketType), 1)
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
		require.Len(t, h.cc.List(vpcType), 1)
	})

	t.Run("AWS rejects the call sent again", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
		h.cc.Errors["CreateResource"] = &smithy.GenericAPIError{Code: "ValidationException", Message: "invalid", Fault: smithy.FaultClient}
		result := h.finish()[0]
		require.Contains(t, result.Error.Message, "NetworkFailure", "the earlier request's error")
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 2)
		require.Empty(t, h.cc.List(bucketType))
	})

	t.Run("AWS throttles the call sent again", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
		// The first call sent again is throttled, and the second goes through.
		h.cc.Errors["CreateResource"] = throttling
		h.cc.Before["CreateResource"] = func() {
			h.cc.Before["CreateResource"] = func() { delete(h.cc.Errors, "CreateResource") }
		}
		requireSucceeded(t, h.finish())
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 3, "the throttled call counts as an attempt, and the next one goes through")
		require.Len(t, h.cc.List(bucketType), 1)
	})
}

// Test_Resend_NamedCreate checks a create whose template gives the identifier. When an earlier call made the bucket,
// the call sent again finds its name taken, and the worker updates that bucket to the template's values instead, so
// AWS has one bucket.
func Test_Resend_NamedCreate(t *testing.T) {
	t.Run("the first call made nothing", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
		requireSucceeded(t, h.finish())
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 2)
		require.Equal(t, "app-bucket", h.record(bktPath).Properties.AWSIdentifier)
		require.Len(t, h.cc.List(bucketType), 1)
	})

	t.Run("the first call made the bucket", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext, h.cc.FailNextMade = cctypes.HandlerErrorCodeNetworkFailure, true
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
		requireSucceeded(t, h.finish())
		calls := h.cc.Calls()
		require.Len(t, ccCallsOf(calls, "CreateResource"), 2)
		require.Empty(t, ccCallsOf(calls, "UpdateResource"), "AWS has the template's values")
		require.Len(t, h.cc.List(bucketType), 1, "one bucket")
		require.Equal(t, []string{"a"}, awsTags(t, h))
		rec := h.record(bktPath)
		require.Equal(t, "app-bucket", rec.Properties.AWSIdentifier)
		require.Equal(t, v1.ProvisioningStateSucceeded, rec.ProvisioningState())
	})

	t.Run("the first call made the bucket without all its values", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext, h.cc.FailNextMade = cctypes.HandlerErrorCodeNetworkFailure, true
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a", "b")).status)
		// The handler failed before it tagged the bucket.
		h.cc.Put(bucketType, "app-bucket", map[string]any{"BucketName": "app-bucket"})
		requireSucceeded(t, h.finish())
		updates := ccCallsOf(h.cc.Calls(), "UpdateResource")
		require.Len(t, updates, 1)
		require.Equal(t, []string{"add /Tags"}, patchOps(t, updates[0].Document))
		require.Len(t, h.cc.List(bucketType), 1)
		require.Equal(t, []string{"a", "b"}, awsTags(t, h))
	})

	// The call sent again makes the bucket, but its answer is lost, and the next run's call with the same token is
	// throttled. The worker sends the next attempt with a new token, which finds the bucket.
	t.Run("a lost answer, then a throttle", func(t *testing.T) {
		h := newHarness(t)
		h.redeliveries = 1
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
		h.cc.LostResponses = map[string]error{"CreateResource": errors.New("connection reset by peer")}
		h.cc.Before["CreateResource"] = func() {
			h.cc.Before["CreateResource"] = func() {
				h.cc.Errors["CreateResource"] = throttling
				h.cc.Before["CreateResource"] = func() { delete(h.cc.Errors, "CreateResource") }
			}
		}
		results := h.finish()
		require.True(t, results[0].Requeue)
		requireSucceeded(t, results[1:])
		creates := ccCallsOf(h.cc.Calls(), "CreateResource")
		require.Len(t, creates, 4)
		require.Equal(t, creates[1].ClientToken, creates[2].ClientToken, "the same attempt while its outcome is unknown")
		require.NotEqual(t, creates[2].ClientToken, creates[3].ClientToken)
		require.Len(t, h.cc.List(bucketType), 1, "one bucket")
		require.Equal(t, []string{"a"}, awsTags(t, h))
		require.Equal(t, v1.ProvisioningStateSucceeded, h.record(bktPath).ProvisioningState())
	})

	// The call sent again makes the bucket, but its answer is lost, and AWS rejects the next run's call. The record
	// keeps the bucket's identifier, so a delete removes it.
	t.Run("a lost answer, then a rejection", func(t *testing.T) {
		h := newHarness(t)
		h.redeliveries = 1
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
		h.cc.LostResponses = map[string]error{"CreateResource": errors.New("connection reset by peer")}
		h.cc.Before["CreateResource"] = func() {
			h.cc.Before["CreateResource"] = func() {
				h.cc.Errors["CreateResource"] = &smithy.GenericAPIError{Code: "ValidationException", Message: "invalid", Fault: smithy.FaultClient}
			}
		}
		results := h.finish()
		require.Contains(t, results[len(results)-1].Error.Message, "NetworkFailure")
		require.Len(t, h.cc.List(bucketType), 1)
		require.Equal(t, "app-bucket", h.record(bktPath).Properties.AWSIdentifier)

		delete(h.cc.Errors, "CreateResource")
		require.Equal(t, http.StatusAccepted, h.delete(bktPath, testOwner).status)
		requireSucceeded(t, h.finish())
		require.Empty(t, h.cc.List(bucketType))
	})
}

// Test_Resend_PartialUpdate checks an update AWS applied, wholly or partly, before it failed for a temporary reason. The
// worker computes the patch again from what AWS has, so it sends only what's left, and no list item twice.
func Test_Resend_PartialUpdate(t *testing.T) {
	for _, tt := range []struct {
		name string
		from []string
		to   []string
	}{
		{"an added tag", []string{"a"}, []string{"a", "b"}},
		{"a removed tag", []string{"a", "b"}, []string{"b"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := deployed(t, bktPath, bucket(tt.from...))
			h.cc.Calls()
			h.cc.FailNext, h.cc.FailNextMade = cctypes.HandlerErrorCodeNetworkFailure, true
			resp := h.put(bktPath, bucket(tt.to...))
			require.Equal(t, http.StatusCreated, resp.status, resp.raw)
			requireSucceeded(t, h.finish())
			require.Len(t, ccCallsOf(h.cc.Calls(), "UpdateResource"), 1, "AWS has the template's values")
			require.Equal(t, tt.to, awsTags(t, h))
			require.Len(t, h.record(bktPath).Properties.LastApplied["Tags"], len(tt.to))
		})
	}

	t.Run("part of the update", func(t *testing.T) {
		h := deployed(t, bktPath, bucket("a"))
		h.cc.Calls()
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		desired := bucket("a", "b")
		desired["VersioningConfiguration"] = map[string]any{"Status": "Enabled"}
		require.Equal(t, http.StatusCreated, h.put(bktPath, desired).status)
		// AWS added the tag, but not the versioning, before it failed.
		h.cc.Put(bucketType, "app-bucket", bucket("a", "b"))
		requireSucceeded(t, h.finish())
		updates := ccCallsOf(h.cc.Calls(), "UpdateResource")
		require.Len(t, updates, 2)
		require.Equal(t, []string{"add /VersioningConfiguration"}, patchOps(t, updates[1].Document))
		require.Equal(t, []string{"a", "b"}, awsTags(t, h))
		props, _ := h.cc.Read(bucketType, "app-bucket")
		require.Equal(t, map[string]any{"Status": "Enabled"}, props["VersioningConfiguration"])
	})

	t.Run("the resource is gone", func(t *testing.T) {
		h := deployed(t, bktPath, bucket("a"))
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a", "b")).status)
		h.cc.Remove(bucketType, "app-bucket")
		h.cc.Calls()
		result := h.finish()[0]
		require.Contains(t, result.Error.Message, "NetworkFailure", "the earlier request's error")
		require.Empty(t, ccCallsOf(h.cc.Calls(), "UpdateResource"))
	})
}

// Test_Resend_AWSAssignedCreate checks a create whose identifier AWS assigns, which AWS fails for a temporary reason
// after it made the VPC, without reporting its identifier: the worker doesn't send it again, so AWS has one VPC.
func Test_Resend_AWSAssignedCreate(t *testing.T) {
	h := newHarness(t)
	h.cc.FailNext, h.cc.FailNextMade, h.cc.FailNextHidesIdentifier = cctypes.HandlerErrorCodeNetworkFailure, true, true
	require.Equal(t, http.StatusCreated, h.put(vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"}).status)
	require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
	require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 1)
	require.Len(t, h.cc.List(vpcType), 1, "one VPC")
}

// Test_Resend_DeleteGone checks a delete AWS failed for a temporary reason after it deleted the resource: the call
// sent again finds nothing, so the delete succeeds.
func Test_Resend_DeleteGone(t *testing.T) {
	h := deployed(t, vpcPath, map[string]any{"CidrBlock": "10.0.0.0/16"})
	h.cc.FailNext, h.cc.FailNextMade = cctypes.HandlerErrorCodeInternalFailure, true
	require.Equal(t, http.StatusAccepted, h.delete(vpcPath, testOwner).status)
	requireSucceeded(t, h.finish())
	require.Len(t, ccCallsOf(h.cc.Calls(), "DeleteResource"), 2)
	require.Nil(t, h.record(vpcPath))
	require.Empty(t, h.cc.List(vpcType))
}

// Test_Resend_OlderWorker checks what a deploy sees after an older UCP's worker, which doesn't read the record's
// resend, takes an operation a newer worker sent again: it polls the first request, which failed, and removes the
// record of the create. AWS has the bucket the call sent again made, and the next deploy takes it over by its name.
func Test_Resend_OlderWorker(t *testing.T) {
	h := newHarness(t)
	h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
	require.Equal(t, http.StatusCreated, h.put(bktPath, bucket("a")).status)
	op := h.record(bktPath).Properties.RequestToken
	// A newer worker sent the create again, and it made the bucket.
	_, err := h.cc.CreateResource(t.Context(), &cloudcontrol.CreateResourceInput{
		TypeName: aws.String(bucketType), DesiredState: aws.String(`{"BucketName":"app-bucket","Tags":[{"Key":"a","Value":"v"}]}`), ClientToken: aws.String(op + "-resend-1"),
	})
	require.NoError(t, err)
	// The older worker removed the record.
	id, err := resources.ParseResource(bktPath)
	require.NoError(t, err)
	require.NoError(t, h.db.Delete(t.Context(), id.String()))
	require.NotNil(t, h.finish()[0].Error, "the older worker's operation failed")

	h.cc.Calls()
	resp := h.put(bktPath, bucket("a"))
	require.Equal(t, http.StatusOK, resp.status, "AWS has the template's values, so the take-over changes nothing: %s", resp.raw)
	require.Empty(t, ccCallsOf(h.cc.Calls(), "CreateResource"))
	require.Len(t, h.cc.List(bucketType), 1, "one bucket")
	rec := h.record(bktPath)
	require.Equal(t, "app-bucket", rec.Properties.AWSIdentifier)
	require.Equal(t, v1.ProvisioningStateSucceeded, rec.ProvisioningState())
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

// Test_Resend_NativeTypeOnCloudControl checks a type with a native handler that Cloud Control serves. A deploy computes
// its patch with the handler's schema and rules, which the worker doesn't have, so the worker sends only a delete again.
func Test_Resend_NativeTypeOnCloudControl(t *testing.T) {
	h := newNativeHarness(t)
	h.provisioningTypes[nativeType] = cftypes.ProvisioningTypeFullyMutable

	h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
	require.Equal(t, http.StatusCreated, h.put(nativePath, nativeProperties(1)).status)
	require.Nil(t, h.record(nativePath).Properties.Resend)
	require.NotNil(t, h.finish()[0].Error)
	require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 1)

	h.deploy(nativePath, nativeProperties(1))
	h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
	require.Equal(t, http.StatusCreated, h.put(nativePath, nativeProperties(2)).status)
	require.Nil(t, h.record(nativePath).Properties.Resend)
	require.NotNil(t, h.finish()[0].Error)
	require.Len(t, ccCallsOf(h.cc.Calls(), "UpdateResource"), 1)

	h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
	require.Equal(t, http.StatusAccepted, h.delete(nativePath, testOwner).status)
	requireSucceeded(t, h.finish())
	require.Len(t, ccCallsOf(h.cc.Calls(), "DeleteResource"), 2)
	require.Empty(t, h.cc.List(nativeType))
}

// Test_UnconfirmedCreate checks a first create of a VPC, whose identifier AWS assigns, that AWS failed without
// reporting an identifier. A rejection made nothing, so the next deploy creates the VPC. A failure on AWS's side may have
// made a VPC UCP can't find, so the next deploy fails with 409 and calls nothing in AWS, and a delete of the alias clears
// the record without calling AWS, after which a deploy creates the VPC.
func Test_UnconfirmedCreate(t *testing.T) {
	vpc := map[string]any{"CidrBlock": "10.0.0.0/16"}

	t.Run("AWS rejected the create", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeInvalidRequest
		require.Equal(t, http.StatusCreated, h.put(vpcPath, vpc).status)
		require.Equal(t, v1.CodeInvalid, h.finish()[0].Error.Code)
		require.Nil(t, h.record(vpcPath))

		require.Equal(t, http.StatusCreated, h.put(vpcPath, vpc).status)
		requireSucceeded(t, h.finish())
		require.Len(t, ccCallsOf(h.cc.Calls(), "CreateResource"), 2)
		require.Len(t, h.cc.List(vpcType), 1, "one VPC")
		require.Equal(t, h.cc.List(vpcType)[0], h.record(vpcPath).Properties.AWSIdentifier)
	})

	for name, made := range map[string]bool{"AWS made nothing": false, "AWS made the VPC": true} {
		t.Run("a failure on AWS's side, and "+name, func(t *testing.T) {
			h := newHarness(t)
			h.cc.FailNext, h.cc.FailNextMade, h.cc.FailNextHidesIdentifier = cctypes.HandlerErrorCodeInternalFailure, made, made
			require.Equal(t, http.StatusCreated, h.put(vpcPath, vpc).status)
			request := h.record(vpcPath).Properties.RequestToken
			require.Equal(t, v1.CodeInternal, h.finish()[0].Error.Code)
			rec := h.record(vpcPath)
			require.Equal(t, &datamodel.AWSUnconfirmedCreate{RequestToken: request, Code: "InternalFailure"}, rec.Properties.UnconfirmedCreate)
			wantVPCs := 0
			if made {
				wantVPCs = 1
			}
			require.Len(t, h.cc.List(vpcType), wantVPCs)
			h.cc.Calls()

			// The next deploy fails, and calls nothing in AWS, however often it runs.
			for range 2 {
				resp := h.put(vpcPath, vpc)
				require.Equal(t, http.StatusConflict, resp.status, resp.raw)
				require.Equal(t, `AWS may have made the AWS resource "app-vpc" of type AWS::EC2::VPC: the AWS Cloud Control request `+request+` that created it failed with InternalFailure, and AWS assigns its identifier, so UCP can't find it. UCP won't create it again, which could make a second resource. Check AWS for the resource. To create it again, delete "app-vpc" (with rad resource delete, or by removing it from the template), which clears UCP's record without changing AWS, and deploy again. To use a resource AWS made, reference it with existing instead.`, resp.message())
			}
			require.Empty(t, h.cc.Calls())
			require.Len(t, h.cc.List(vpcType), wantVPCs)
			require.NotNil(t, h.record(vpcPath).Properties.UnconfirmedCreate)

			// A delete clears the record without calling AWS, which keeps any VPC it made.
			resp := h.delete(vpcPath, testOwner)
			require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, resp.status, resp.raw)
			require.Empty(t, h.cc.Calls())
			require.Nil(t, h.record(vpcPath))
			require.Len(t, h.cc.List(vpcType), wantVPCs)

			// Then a deploy creates the VPC.
			require.Equal(t, http.StatusCreated, h.put(vpcPath, vpc).status)
			requireSucceeded(t, h.finish())
			require.Len(t, h.cc.List(vpcType), wantVPCs+1)
			require.NotEmpty(t, h.record(vpcPath).Properties.AWSIdentifier)
			require.Nil(t, h.record(vpcPath).Properties.UnconfirmedCreate)
		})
	}

	t.Run("another owner can't clear it", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(vpcPath, vpc).status)
		h.finish()
		resp := h.delete(vpcPath, "someone-else")
		require.NotEqual(t, http.StatusNoContent, resp.status, resp.raw)
		require.NotNil(t, h.record(vpcPath).Properties.UnconfirmedCreate)
	})

	// An older UCP's worker removes the record of any failed create without an identifier, as before, so the next
	// deploy creates the VPC.
	t.Run("an older worker removed the record", func(t *testing.T) {
		h := newHarness(t)
		h.cc.FailNext = cctypes.HandlerErrorCodeNetworkFailure
		require.Equal(t, http.StatusCreated, h.put(vpcPath, vpc).status)
		h.finish()
		id, err := resources.ParseResource(vpcPath)
		require.NoError(t, err)
		require.NoError(t, h.db.Delete(t.Context(), id.String()))

		require.Equal(t, http.StatusCreated, h.put(vpcPath, vpc).status)
		requireSucceeded(t, h.finish())
		require.Len(t, h.cc.List(vpcType), 1)
	})
}

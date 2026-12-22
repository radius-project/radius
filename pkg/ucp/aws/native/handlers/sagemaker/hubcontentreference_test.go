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

package sagemaker

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sagemaker"
	"github.com/aws/aws-sdk-go-v2/service/sagemaker/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// handwrittenSchema returns the hand-written schema or metadata file.
func handwrittenSchema(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

const hubTestID = hubTestName + "|" + publicTestModel

// reference is a template of a reference to publicTestModel in hubTestName, which leaves the reference's name to the
// public model's.
var reference = map[string]any{
	"HubName":                      hubTestName,
	"SageMakerPublicHubContentArn": publicTestArn(publicTestModel),
	"MinVersion":                   "2.0.0",
	"Tags":                         tags("team", "ml"),
}

func newHubTestAPI() *hubFake {
	store := awsfake.NewCloudControl()
	addHubs(store)
	return newHubFake(store)
}

func Test_Suite_HubContentReference(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    hubReferenceType,
		Schema:      handwrittenSchema(t, "aws-sagemaker-hubcontentreference.json"),
		Metadata:    handwrittenSchema(t, "aws-sagemaker-hubcontentreference.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addHubs(store)
			return NewHubContentReference(newHubFake(store))
		},
		Properties:       reference,
		Identifier:       hubTestID,
		Changed:          with(reference, map[string]any{"MinVersion": "1.0.0", "Tags": tags("env", "dev", "team", "data")}),
		Removable:        "Tags",
		CreateOnlyChange: with(reference, map[string]any{"HubContentName": "falcon"}),
		IdentifierProperties: func(identifier string) map[string]any {
			hub, name, _ := strings.Cut(identifier, "|")
			return map[string]any{"HubName": hub, "HubContentName": name}
		},
		Invalid: []map[string]any{
			with(reference, map[string]any{"HubName": hubTestArnPrefix + "hub/" + hubTestName}),
			with(reference, map[string]any{"HubName": "bad_hub"}),
			with(reference, map[string]any{"SageMakerPublicHubContentArn": hubTestArnPrefix + "hub-content/" + hubTestName + "/Model/" + publicTestModel}),
			with(reference, map[string]any{"HubContentName": "bad_name"}),
			with(reference, map[string]any{"MinVersion": "2.0"}),
			with(reference, map[string]any{"MinVersion": 2}),
			with(reference, map[string]any{"SageMakerPublicHubContentArn": publicTestArn(strings.Repeat("a", 64))}),
		},
		InvalidUpdate: []map[string]any{with(reference, map[string]any{"MinVersion": nil})},
		EmptyRejected: []string{"HubName", "SageMakerPublicHubContentArn", "HubContentName", "MinVersion"},
		API:           hubReferenceAPI,
	})
}

func Test_HubContentReference_Identifier(t *testing.T) {
	h := NewHubContentReference(newHubTestAPI())
	id, err := h.Identifier(reference)
	require.NoError(t, err)
	require.Equal(t, hubTestID, id, "the reference is named after the public model when the template leaves the name out")

	id, err = h.Identifier(with(reference, map[string]any{"HubContentName": "falcon"}))
	require.NoError(t, err)
	require.Equal(t, hubTestName+"|falcon", id)

	id, err = h.Identifier(with(reference, map[string]any{"HubName": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without the hub doesn't give the identifier")

	_, err = h.Identifier(with(reference, map[string]any{"SageMakerPublicHubContentArn": publicTestArn(strings.Repeat("a", 64))}))
	requireHubFailure(t, err, native.OutcomeRejected, "HubContentName of an AWS::SageMaker::HubContentReference must be set")
	id, err = h.Identifier(with(reference, map[string]any{"SageMakerPublicHubContentArn": publicTestArn(strings.Repeat("a", 64)), "HubContentName": "long"}))
	require.NoError(t, err)
	require.Equal(t, hubTestName+"|long", id, "a name in the template fits a public model with a longer name")

	for _, bad := range []string{"", hubTestName, hubTestName + "|", "|" + publicTestModel, hubTestID + "|x", "bad_hub|x"} {
		_, err := h.Read(t.Context(), native.RegionScope(region), bad)
		requireHubFailure(t, err, native.OutcomeRejected, "must be HubName|HubContentName")
		requireHubFailure(t, h.Delete(t.Context(), native.RegionScope(region), bad), native.OutcomeRejected, "must be HubName|HubContentName")
		_, err = h.Progress(t.Context(), native.RegionScope(region), bad, native.OperationCreate)
		requireHubFailure(t, err, native.OutcomeRejected, "must be HubName|HubContentName")
		requireHubFailure(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: bad, Desired: reference}), native.OutcomeRejected, "must be HubName|HubContentName")
	}
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(reference, map[string]any{"HubName": nil})})
	requireHubFailure(t, err, native.OutcomeRejected, "must be set")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "can't be listed")
}

// requireHubFailure requires err to be a client failure with the outcome, whose message contains message.
func requireHubFailure(t *testing.T, err error, outcome native.Outcome, message string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, outcome, failure.Outcome)
	require.Contains(t, failure.Message, message)
}

func Test_HubContentReference_Create(t *testing.T) {
	api := newHubTestAPI()
	h := NewHubContentReference(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: reference})
	require.NoError(t, err)
	require.Equal(t, hubTestID, id)
	for range hubShowsAfter {
		progress, err := h.Progress(t.Context(), native.RegionScope(region), id, native.OperationCreate)
		require.NoError(t, err)
		require.False(t, progress.Done)
		require.Equal(t, "Available", progress.Waiting)
	}
	progress, err := h.Progress(t.Context(), native.RegionScope(region), id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	properties, err := h.Read(t.Context(), native.RegionScope(region), id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"HubName":                      hubTestName,
		"HubContentName":               publicTestModel,
		"SageMakerPublicHubContentArn": publicTestArn(publicTestModel),
		"MinVersion":                   "2.0.0",
		"HubArn":                       hubTestArnPrefix + "hub/" + hubTestName,
		"HubContentArn":                referenceArn,
		"HubContentStatus":             "Available",
		"HubContentVersion":            "2.3.1",
		"Tags":                         tags("team", "ml"),
	}, properties)

	// A reference with the name exists, such as one an earlier attempt of this create made.
	id, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: reference})
	require.Equal(t, hubTestID, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.Contains(t, failure.Message, "Deploy again to manage it")
}

// Test_HubContentReference_CreateAnswers checks what a create returns for each answer of AWS's.
func Test_HubContentReference_CreateAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		wantID bool
		check  func(t *testing.T, err error)
	}{
		"missing hub": {
			err: fault(hubNotFound),
			check: func(t *testing.T, err error) {
				require.ErrorContains(t, err, hubNotFound, "AWS rejected the create, so it made nothing")
			},
		},
		"throttled": {
			err: &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient},
			check: func(t *testing.T, err error) {
				var failure *native.Failure
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.Throttled)
				require.False(t, failure.ClientError)
				require.Equal(t, native.OutcomeRejected, failure.Outcome)
			},
		},
		"server error": {
			err:    errors.New("connection reset"),
			wantID: true,
			check: func(t *testing.T, err error) {
				require.False(t, errors.As(err, new(*native.Failure)), "AWS may have made the reference")
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newHubTestAPI()
			api.errs["CreateHubContentReference"] = tc.err
			id, err := NewHubContentReference(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: reference})
			if tc.wantID {
				require.Equal(t, hubTestID, id)
			} else {
				require.Empty(t, id)
			}
			tc.check(t, err)
		})
	}
}

func Test_HubContentReference_Update(t *testing.T) {
	api := newHubTestAPI()
	h := NewHubContentReference(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: reference})
	require.NoError(t, err)
	current, err := h.Read(t.Context(), native.RegionScope(region), id)
	require.NoError(t, err)

	update := func(desired map[string]any) error {
		patch, err := jsondiff.Compare(current, desired)
		require.NoError(t, err)
		return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: id, Current: current, Desired: desired, Patch: patch})
	}

	requireHubFailure(t, update(with(reference, map[string]any{"MinVersion": nil})), native.OutcomeRejected, "AWS has no call that removes it")
	require.Zero(t, api.calls["UpdateHubContentReference"], "nothing is sent for a template AWS can't apply")

	require.NoError(t, update(with(reference, map[string]any{"Tags": nil})))
	require.Equal(t, 1, api.calls["DeleteTags"])
	require.Zero(t, api.calls["UpdateHubContentReference"], "only the tags changed")

	current, err = h.Read(t.Context(), native.RegionScope(region), id)
	require.NoError(t, err)
	api.errs["AddTags"] = fault("ValidationError")
	err = update(with(reference, map[string]any{"MinVersion": "1.0.0", "Tags": tags("a", "b")}))
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomePartial, failure.Outcome, "MinVersion changed before the tags failed")

	delete(api.errs, "AddTags")
	api.errs["UpdateHubContentReference"] = errors.New("connection reset")
	err = update(with(reference, map[string]any{"MinVersion": "1.1.0"}))
	require.ErrorContains(t, err, "connection reset")
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have applied the update")
}

func Test_HubContentReference_Progress(t *testing.T) {
	api := newHubTestAPI()
	h := NewHubContentReference(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: reference})
	require.NoError(t, err)

	setStatus := func(status types.HubContentStatus, reason string) {
		stored := api.store.Resource(hubReferenceType, id)
		stored["HubContentStatus"] = string(status)
		api.store.Put(hubReferenceType, id, stored)
		api.reads[id] = -100
		api.failure = reason
	}
	setStatus(types.HubContentStatusImportFailed, "the public model is retired")
	progress, err := h.Progress(t.Context(), native.RegionScope(region), id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.NotNil(t, progress.Failure)
	require.Equal(t, native.OutcomeUnknown, progress.Failure.Outcome, "the failed reference stays, so a delete can remove it")
	require.Contains(t, progress.Failure.Message, "the public model is retired")

	setStatus(types.HubContentStatusDeleteFailed, "AWS couldn't remove it")
	progress, err = h.Progress(t.Context(), native.RegionScope(region), id, native.OperationDelete)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Contains(t, progress.Failure.Message, "AWS couldn't remove it")

	setStatus(types.HubContentStatusAvailable, "")
	require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), id))
	progress, err = h.Progress(t.Context(), native.RegionScope(region), id, native.OperationDelete)
	require.NoError(t, err)
	require.False(t, progress.Done)
	require.Equal(t, "deleted", progress.Waiting)
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(region), id), native.ErrNotFound, "a reference AWS is deleting reads as gone to a second delete")

	_, err = h.Progress(t.Context(), native.RegionScope(region), hubTestName+"|missing", native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound)
}

// Test_HubContentReference_ThrottledPoll checks that a throttled poll is an error the worker polls again after, not a
// native.Failure, which would fail an operation AWS may have applied.
func Test_HubContentReference_ThrottledPoll(t *testing.T) {
	for _, op := range []native.Operation{native.OperationCreate, native.OperationUpdate, native.OperationDelete} {
		t.Run(string(op), func(t *testing.T) {
			api := newHubTestAPI()
			h := NewHubContentReference(api)
			id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: reference})
			require.NoError(t, err)
			if op == native.OperationDelete {
				require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), id))
			}

			api.errs["DescribeHubContent"] = &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
			_, err = h.Progress(t.Context(), native.RegionScope(region), id, op)
			var failure *native.Failure
			require.Error(t, err)
			require.False(t, errors.As(err, &failure), "the worker fails an operation on a native.Failure, so a throttled poll must not be one")
			require.True(t, ucp_aws.IsThrottled(err))

			delete(api.errs, "DescribeHubContent")
			for range hubShowsAfter + 1 {
				progress, err := h.Progress(t.Context(), native.RegionScope(region), id, op)
				if op == native.OperationDelete && errors.Is(err, native.ErrNotFound) {
					return
				}
				require.NoError(t, err)
				if progress.Done {
					require.Nil(t, progress.Failure)
					return
				}
			}
			require.Fail(t, "the polls after the throttle never saw the operation done")
		})
	}
}

func Test_HubContentReference_ReadErrors(t *testing.T) {
	api := newHubTestAPI()
	h := NewHubContentReference(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: reference})
	require.NoError(t, err)

	api.errs["ListTags"] = &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
	_, err = h.Read(t.Context(), native.RegionScope(region), id)
	var failure *native.Failure
	require.False(t, errors.As(err, &failure), "a read returns a throttle as the SDK did, which UCP answers with 429")
	require.True(t, ucp_aws.IsThrottled(err))

	api.errs["DescribeHubContent"] = errors.New("connection reset")
	_, err = h.Read(t.Context(), native.RegionScope(region), id)
	require.ErrorContains(t, err, "connection reset")
	require.False(t, errors.Is(err, native.ErrNotFound))
}

func Test_HubContentReference_Validate(t *testing.T) {
	h := NewHubContentReference(newHubTestAPI())
	require.NoError(t, h.Validate(reference))
	require.NoError(t, h.Validate(with(reference, map[string]any{"HubContentName": "falcon", "MinVersion": nil})))
	err := h.Validate(with(reference, map[string]any{"HubName": "secret_value"}))
	requireHubFailure(t, err, native.OutcomeRejected, "HubName")
	require.NotContains(t, err.Error(), "secret_value", "the message names the property, never its value")
	requireHubFailure(t, h.Validate(with(reference, map[string]any{"MinVersion": ""})), native.OutcomeRejected, "MinVersion can't be empty")
	requireHubFailure(t, h.Validate(with(reference, map[string]any{"HubName": aws.Int32(5)})), native.OutcomeRejected, "HubName")
}

// Test_HubContentReference_InUseAfterRetry checks, through the real SDK client, a create the SDK sent again after a 5xx
// and AWS answered with ResourceInUse. The first attempt may have made the reference, so the outcome is unknown and
// the create keeps the identifier.
func Test_HubContentReference_InUseAfterRetry(t *testing.T) {
	var creates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		if creates.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"__type": "InternalFailure", "message": "internal error"}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"__type": "ResourceInUse", "Message": "the hub already has the content"}`))
	}))
	t.Cleanup(server.Close)
	client := sagemaker.NewFromConfig(aws.Config{
		Region:       region,
		Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		BaseEndpoint: aws.String(server.URL),
		APIOptions:   []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
				o.RateLimiter = ratelimit.None
			})
		},
	})
	id, err := NewHubContentReference(client).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: reference})
	require.Equal(t, hubTestID, id, "the first attempt may have made the reference")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.Equal(t, int32(2), creates.Load())
}

// Test_HubContentReference_ChecksBeforeCalls checks that each start call rejects a value AWS wouldn't take before it
// calls AWS, as Validate does at the request, and that a lost create's saved values are sent as they were.
func Test_HubContentReference_ChecksBeforeCalls(t *testing.T) {
	api := newHubTestAPI()
	h := NewHubContentReference(api)
	_, err := h.Identifier(with(reference, map[string]any{"HubName": "bad_hub"}))
	requireHubFailure(t, err, native.OutcomeRejected, "HubName")
	id, err := h.Identifier(with(reference, map[string]any{"MinVersion": ""}))
	require.NoError(t, err, "an `existing` lookup takes \"\" as a value left out")
	require.Equal(t, hubTestID, id)

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(reference, map[string]any{"MinVersion": ""})})
	requireHubFailure(t, err, native.OutcomeRejected, "MinVersion can't be empty")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(reference, map[string]any{"SageMakerPublicHubContentArn": publicTestArn(strings.Repeat("a", 64))})})
	requireHubFailure(t, err, native.OutcomeRejected, "HubContentName")
	requireHubFailure(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: hubTestID, Desired: with(reference, map[string]any{"MinVersion": "2"})}), native.OutcomeRejected, "MinVersion")
	require.Zero(t, api.calls["CreateHubContentReference"]+api.calls["UpdateHubContentReference"])

	id, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(reference, map[string]any{"MinVersion": ""}), FromRecord: true})
	require.NoError(t, err, "a lost create is sent again with its saved values")
	require.Equal(t, hubTestID, id)
	require.NotContains(t, api.store.Resource(hubReferenceType, id), "MinVersion")
}

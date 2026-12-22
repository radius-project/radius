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

package amplify

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/amplify"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
)

func readFile(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

// staging returns a template for the environment staging of the Gen 1 app, with changes.
func staging(changes map[string]any) map[string]any {
	out := map[string]any{"AppId": gen1App, "EnvironmentName": "staging", "StackName": "amplify-app-staging"}
	maps.Copy(out, changes)
	return out
}

func Test_Suite_BackendEnvironment(t *testing.T) {
	nativetest.Run(t, backendSuite(t, func(store *awsfake.CloudControl) native.Handler {
		return NewBackendEnvironment(newFakeAPI(store))
	}))
}

// backendSuite returns the shared suite's settings for the handler newHandler returns.
func backendSuite(t *testing.T, newHandler func(store *awsfake.CloudControl) native.Handler) nativetest.Suite {
	properties := staging(nil)
	return nativetest.Suite{
		TypeName:    backendEnvironmentType,
		Schema:      readFile(t, "aws-amplify-backendenvironment.json"),
		Metadata:    readFile(t, "aws-amplify-backendenvironment.metadata.json"),
		HandWritten: true,
		NewHandler:  newHandler,
		Properties:  properties,
		Identifier:  gen1App + "|staging",
		// Every property is create-only, so a deploy of the same template is the only update.
		Changed:          properties,
		CreateOnlyChange: staging(map[string]any{"StackName": "amplify-app-other"}),
		Invalid: []map[string]any{
			staging(map[string]any{"EnvironmentName": "staging|blue"}),
			staging(map[string]any{"StackName": 5}),
			staging(map[string]any{"AppId": []any{gen1App}}),
			staging(map[string]any{"StackName": ""}),
			staging(map[string]any{"DeploymentArtifacts": ""}),
		},
		IdentifierProperties: func(identifier string) map[string]any {
			e, err := parseID(identifier)
			require.NoError(t, err)
			return map[string]any{"AppId": e.app, "EnvironmentName": e.name}
		},
		API: backendEnvironmentAPI,
	}
}

func Test_InRegion(t *testing.T) {
	opts := amplify.Options{}
	inRegion("eu-west-2")(&opts)
	require.Equal(t, "eu-west-2", opts.Region)
}

func Test_Identifier(t *testing.T) {
	h := NewBackendEnvironment(newFakeAPI(awsfake.NewCloudControl()))
	id, err := h.Identifier(staging(nil))
	require.NoError(t, err)
	require.Equal(t, gen1App+"|staging", id)

	id, err = h.Identifier(map[string]any{"AppId": gen1App})
	require.NoError(t, err)
	require.Empty(t, id, "an environment without a name has no identifier")

	for name, properties := range map[string]map[string]any{
		"an app ID with |":                      staging(map[string]any{"AppId": "d1|d2"}),
		"a name with |":                         staging(map[string]any{"EnvironmentName": "a|b"}),
		"an app ID that isn't a string":         staging(map[string]any{"AppId": 7}),
		"a name that isn't a string":            staging(map[string]any{"EnvironmentName": true}),
		"a stack name that isn't a string":      staging(map[string]any{"StackName": map[string]any{}}),
		"deployment artifacts that aren't text": staging(map[string]any{"DeploymentArtifacts": 1.5}),
	} {
		t.Run(name, func(t *testing.T) {
			var failure *native.Failure
			_, err := h.Identifier(properties)
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.ClientError)
			_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
			require.ErrorAs(t, err, &failure, "Create rejects it too")
		})
	}
}

func Test_CreateNeedsNames(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewBackendEnvironment(api)
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{"AppId": gen1App}})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Zero(t, api.store.Count(backendEnvironmentType))
}

func Test_CreateOptional(t *testing.T) {
	h := NewBackendEnvironment(newFakeAPI(awsfake.NewCloudControl()))
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{"AppId": gen1App, "EnvironmentName": "dev", "StackName": nil}})
	require.NoError(t, err)
	properties, err := h.Read(t.Context(), native.RegionScope(region), id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"AppId":                 gen1App,
		"EnvironmentName":       "dev",
		"BackendEnvironmentArn": "arn:aws:amplify:us-west-2:123456789012:apps/" + gen1App + "/backendenvironments/dev",
	}, properties, "properties the template leaves out aren't sent or read")

	id, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: staging(map[string]any{"DeploymentArtifacts": "amplify-app-deployment"})})
	require.NoError(t, err)
	properties, err = h.Read(t.Context(), native.RegionScope(region), id)
	require.NoError(t, err)
	require.Equal(t, "amplify-app-staging", properties["StackName"])
	require.Equal(t, "amplify-app-deployment", properties["DeploymentArtifacts"])
}

func Test_CreateRejected(t *testing.T) {
	h := NewBackendEnvironment(newFakeAPI(awsfake.NewCloudControl()))
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: staging(map[string]any{"AppId": gen2App})})
	require.ErrorContains(t, err, badRequestCode, "AWS's error is returned")
	var failure *native.Failure
	require.NotErrorAs(t, err, &failure, "AWS has no environment, so the create is rejected")
}

// rejectedCreate returns the error the SDK returns for a create Amplify answered with 400 BadRequestException.
func rejectedCreate() error {
	return &smithy.OperationError{ServiceID: "Amplify", OperationName: "CreateBackendEnvironment", Err: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
		Err:      fault(badRequestCode),
	}}
}

// retried returns err, an SDK operation error, as the SDK returns it after it sent the call again, such as after a lost
// response, and used up its attempts.
func retried(err error) error {
	op := err.(*smithy.OperationError)
	return &smithy.OperationError{ServiceID: op.ServiceID, OperationName: op.OperationName, Err: &retry.MaxAttemptsError{Attempt: 3, Err: op.Err}}
}

// Test_CreateAlreadyExists covers a create AWS rejects while it has an environment of the same name. After an SDK retry,
// such as of a create whose response was lost, the environment may be the first attempt's, so the outcome is unknown.
// A create the SDK sent once made nothing, so the environment is another's, and the create is rejected without a read.
func Test_CreateAlreadyExists(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewBackendEnvironment(api)
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: staging(nil)})
	require.NoError(t, err)

	api.errs["CreateBackendEnvironment"] = retried(rejectedCreate())
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: staging(nil)})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome, "an earlier attempt may have made the environment, so UCP keeps the record")
	require.Contains(t, failure.Message, badRequestCode)

	api.errs["CreateBackendEnvironment"] = rejectedCreate()
	api.errs["GetBackendEnvironment"] = errors.New("the handler must not read after a create the SDK sent once")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: staging(nil)})
	require.ErrorContains(t, err, badRequestCode)
	require.Equal(t, native.OutcomeRejected, records.OutcomeOf(err), "the environment is another's")
}

// Test_CreateRejectedReadFails covers a create AWS rejected after an SDK retry, whose check for an environment an
// earlier attempt made fails with a server error, a modeled throttle, or one the SDK doesn't model, so UCP can't tell
// whether AWS has one and keeps the record. A throttle answers 429.
func Test_CreateRejectedReadFails(t *testing.T) {
	for name, tc := range map[string]struct {
		readErr   error
		throttled bool
	}{
		"server error":       {&smithy.GenericAPIError{Code: "InternalFailureException", Fault: smithy.FaultServer}, false},
		"modeled throttle":   {fault("ThrottlingException"), true},
		"unmodeled throttle": {&smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusTooManyRequests}}, Err: &smithy.GenericAPIError{Code: limitExceeded}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(awsfake.NewCloudControl())
			h := NewBackendEnvironment(api)
			api.errs["CreateBackendEnvironment"] = retried(rejectedCreate())
			api.errs["GetBackendEnvironment"] = tc.readErr
			_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: staging(nil)})
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, native.OutcomeUnknown, failure.Outcome, "an earlier attempt may have made the environment")
			require.Equal(t, tc.throttled, failure.Throttled)
			require.False(t, failure.ClientError)
		})
	}
}

// Test_Deploy_RejectedCreate checks, through UCP's controllers, that a first create AWS rejects keeps a record only
// when an earlier attempt of it may have made the environment. Someone else made the environment after UCP's read
// before the create, and the read after the rejection is throttled. When the SDK sent the create once, UCP keeps no
// record, so a later delete can't remove the other environment. After an SDK retry, UCP keeps the record, and answers
// 429.
func Test_Deploy_RejectedCreate(t *testing.T) {
	for name, tc := range map[string]struct {
		createErr error
		status    int
		kept      bool
	}{
		"sent once":     {rejectedCreate(), http.StatusBadRequest, false},
		"after a retry": {retried(rejectedCreate()), http.StatusTooManyRequests, true},
	} {
		t.Run(name, func(t *testing.T) {
			var api *raced
			d := nativetest.NewDeployment(t, backendSuite(t, func(store *awsfake.CloudControl) native.Handler {
				api = &raced{fakeAPI: newFakeAPI(store), createErr: tc.createErr}
				return NewBackendEnvironment(api)
			}))
			status, identifier := d.Put(staging(nil))
			require.Equal(t, tc.status, status)
			require.Equal(t, tc.kept, identifier != "", "UCP keeps the record only when the create may have made the environment")
		})
	}
}

// raced is a fake whose create AWS rejects with createErr after someone else made the environment, and whose reads are
// throttled from then on.
type raced struct {
	*fakeAPI
	createErr error
}

func (r *raced) CreateBackendEnvironment(ctx context.Context, in *amplify.CreateBackendEnvironmentInput, opts ...func(*amplify.Options)) (*amplify.CreateBackendEnvironmentOutput, error) {
	if _, err := r.fakeAPI.CreateBackendEnvironment(ctx, in, opts...); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs["GetBackendEnvironment"] = fault("ThrottlingException")
	return nil, r.createErr
}

// Test_CreateLimitExceeded covers a create Amplify answers with 429 LimitExceededException, which is a throttle, and
// can also be a quota the user must free or raise.
func Test_CreateLimitExceeded(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewBackendEnvironment(api)
	api.errs["CreateBackendEnvironment"] = &smithy.OperationError{ServiceID: "Amplify", OperationName: "CreateBackendEnvironment", Err: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusTooManyRequests}},
		Err:      &smithy.GenericAPIError{Code: limitExceeded, Message: "Rate exceeded", Fault: smithy.FaultClient},
	}}
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: staging(nil)})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "AWS limited the rate of calls")
	require.Contains(t, failure.Message, "free capacity")
	require.Contains(t, failure.Message, "higher quota")
}

func Test_CreateServerError(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewBackendEnvironment(api)
	api.errs["CreateBackendEnvironment"] = &smithy.GenericAPIError{Code: "InternalFailureException", Fault: smithy.FaultServer}
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: staging(nil)})
	require.ErrorContains(t, err, "InternalFailureException")
	var failure *native.Failure
	require.NotErrorAs(t, err, &failure, "UCP treats a server error as unknown on its own")
}

func Test_BadIdentifier(t *testing.T) {
	h := NewBackendEnvironment(newFakeAPI(awsfake.NewCloudControl()))
	for _, identifier := range []string{"staging", "|staging", gen1App + "|", gen1App + "|a|b"} {
		var failure *native.Failure
		_, err := h.Read(t.Context(), native.RegionScope(region), identifier)
		require.ErrorAs(t, err, &failure, identifier)
		require.True(t, failure.ClientError)
		require.ErrorAs(t, h.Delete(t.Context(), native.RegionScope(region), identifier), &failure)
		_, err = h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationCreate)
		require.ErrorAs(t, err, &failure)
	}
}

func Test_DeleteAndProgress(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewBackendEnvironment(api)
	identifier := gen1App + "|staging"
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(region), identifier), native.ErrNotFound)
	_, err := h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound)

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: staging(nil)})
	require.NoError(t, err)
	progress, err := h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true}, progress)
	progress, err = h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Waiting: "deleted"}, progress, "a delete waits while AWS still has the environment")

	require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), identifier))
	_, err = h.Progress(t.Context(), native.RegionScope(region), identifier, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
}

func Test_Update(t *testing.T) {
	h := NewBackendEnvironment(newFakeAPI(awsfake.NewCloudControl()))
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region)}))
	progress, err := h.Progress(t.Context(), native.RegionScope(region), "anything", native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)
}

func Test_ReadFails(t *testing.T) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewBackendEnvironment(api)
	api.errs["GetBackendEnvironment"] = fault("UnauthorizedException")
	_, err := h.Read(t.Context(), native.RegionScope(region), gen1App+"|staging")
	require.ErrorContains(t, err, "UnauthorizedException")
	require.NotErrorIs(t, err, native.ErrNotFound)

	api.errs = map[string]error{}
	_, err = h.Read(t.Context(), native.RegionScope(region), "d0000000000000|staging")
	require.ErrorIs(t, err, native.ErrNotFound, "an app that doesn't exist has no environment")
}

func Test_List(t *testing.T) {
	h := NewBackendEnvironment(newFakeAPI(awsfake.NewCloudControl()))
	resources, err := h.List(t.Context(), native.RegionScope(region))
	require.NoError(t, err)
	require.Empty(t, resources)
}

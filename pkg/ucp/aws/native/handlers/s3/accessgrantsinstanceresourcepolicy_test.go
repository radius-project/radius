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

package s3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

func grantsProps(accountID string, policy string) map[string]any {
	return map[string]any{"AccountId": accountID, "Policy": policy}
}

// newGrantsHandler returns a handler that doesn't wait between reads, and its fake.
func newGrantsHandler(store *awsfake.CloudControl) (*AccessGrantsInstanceResourcePolicy, *grantsPolicyFake) {
	api := newGrantsPolicyFake(store)
	h := NewAccessGrantsInstanceResourcePolicy(api)
	h.wait = func(context.Context, time.Duration) {}
	return h, api
}

func Test_Suite_AccessGrantsInstanceResourcePolicy(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    grantsPolicyType,
		Schema:      readFile(t, "aws-s3-accessgrantsinstanceresourcepolicy.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h, _ := newGrantsHandler(store)
			return h
		},
		IdentifierProperty: "AccountId",
		Properties:         grantsProps(account, grantsPolicy),
		Identifier:         account,
		Changed:            grantsProps(account, grantsSharingPolicy("s3:GetDataAccess")),
		CreateOnlyChange:   grantsProps(grantsShared, grantsPolicy),
		// The policy as a template may write it: with whitespace, the account ID for its root ARN, a list of one
		// statement as the statement, the actions in another order, and keys in another order.
		OtherForm: map[string]any{"Policy": `{
  "Version": "2012-10-17",
  "Statement": {"Resource": "` + grantsARN + `", "Principal": {"AWS": ["` + grantsShared + `"]}, "Effect": "Allow",
    "Action": ["s3:GetAccessGrantsInstanceForPrefix", "s3:ListCallerAccessGrants", "s3:ListAccessGrantsLocations", "s3:ListAccessGrants", "s3:GetDataAccess"]}
}`},
		Invalid: []map[string]any{
			grantsProps("12345678901", grantsPolicy),
			grantsProps("arn:aws:iam::"+account+":root", grantsPolicy),
		},
		EmptyRejected: []string{"AccountId", "Policy"},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			api := handler.(*AccessGrantsInstanceResourcePolicy).api.(*grantsPolicyFake)
			api.SetBusy(true)
			return func() { api.SetBusy(false) }
		},
		BusyOperations: []native.Operation{native.OperationCreate, native.OperationUpdate},
		API:            grantsPolicyAPI,
	})
}

func Test_AccessGrantsInstanceResourcePolicy_Equivalent(t *testing.T) {
	equivalent := NewAccessGrantsInstanceResourcePolicy(nil).Options().Equivalent
	template := `{"Statement":{"Effect":"Allow","Principal":{"AWS":["` + grantsShared + `"]},"Action":["s3:GetDataAccess"],"Resource":"` + grantsARN + `"}}`
	stored := `{"Version":"2008-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + grantsShared + `:root"},"Action":"s3:GetDataAccess","Resource":"` + grantsARN + `"}]}`
	require.True(t, equivalent("Policy", template, stored), "S3's form, with its default Version")
	require.False(t, equivalent("Policy", grantsSharingPolicy("s3:ListAccessGrants"), stored))
	require.False(t, equivalent("AccountId", stored, stored))
}

// Test_AccessGrantsInstanceResourcePolicy_NoInstance checks how the handler reports an account with no S3 Access
// Grants instance in the Region: a read and a delete find nothing, and a create is a request AWS rejected.
func Test_AccessGrantsInstanceResourcePolicy_NoInstance(t *testing.T) {
	h, _ := newGrantsHandler(awsfake.NewCloudControl())
	_, err := h.Read(t.Context(), "us-east-1", account)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), "us-east-1", account), native.ErrNotFound)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: "us-east-1", Properties: grantsProps(account, grantsPolicy)})
	require.Equal(t, account, id)
	requireRejected(t, err, noGrantsInstanceCode)
}

// Test_AccessGrantsInstanceResourcePolicy_OtherAccount checks that S3's AccessDenied for another account's instance,
// which the SDK gives no fault, is a client failure on a read, a create, and a delete.
func Test_AccessGrantsInstanceResourcePolicy_OtherAccount(t *testing.T) {
	h, _ := newGrantsHandler(awsfake.NewCloudControl())
	_, err := h.Read(t.Context(), region, grantsShared)
	requireRejected(t, err, accessDeniedCode)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: grantsProps(grantsShared, grantsPolicy)})
	requireRejected(t, err, accessDeniedCode)
	requireRejected(t, h.Delete(t.Context(), region, grantsShared), accessDeniedCode)
}

// Test_AccessGrantsInstanceResourcePolicy_DeleteWithoutPolicy checks that a delete of an instance with no policy finds
// nothing.
func Test_AccessGrantsInstanceResourcePolicy_DeleteWithoutPolicy(t *testing.T) {
	h, _ := newGrantsHandler(awsfake.NewCloudControl())
	require.ErrorIs(t, h.Delete(t.Context(), region, account), native.ErrNotFound)
	_, err := h.Progress(t.Context(), region, account, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
}

// Test_AccessGrantsInstanceResourcePolicy_ReadsUntilShown checks that a change reads until a read shows it, so the
// next deploy never reads the earlier policy, and that a change no read shows fails with an unknown outcome.
func Test_AccessGrantsInstanceResourcePolicy_ReadsUntilShown(t *testing.T) {
	h, api := newGrantsHandler(awsfake.NewCloudControl())
	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: grantsProps(account, grantsPolicy)})
	require.NoError(t, err)
	require.Equal(t, []string{"PutAccessGrantsInstanceResourcePolicy", "GetAccessGrantsInstanceResourcePolicy", "GetAccessGrantsInstanceResourcePolicy", "GetAccessGrantsInstanceResourcePolicy"}, api.calls, "two stale reads, then the policy")

	h.api = &alwaysStaleGrants{grantsPolicyFake: api}
	err = h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: account, Desired: grantsProps(account, grantsSharingPolicy("s3:GetDataAccess"))})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.Contains(t, failure.Message, "no read showed it")
}

// alwaysStaleGrants reads the policy S3 had before the fake's last change.
type alwaysStaleGrants struct {
	*grantsPolicyFake
}

func (a *alwaysStaleGrants) GetAccessGrantsInstanceResourcePolicy(ctx context.Context, in *s3control.GetAccessGrantsInstanceResourcePolicyInput, opts ...func(*s3control.Options)) (*s3control.GetAccessGrantsInstanceResourcePolicyOutput, error) {
	a.mu.Lock()
	if a.stale != nil {
		a.stale.reads = grantsStaleReads
	}
	a.mu.Unlock()
	return a.grantsPolicyFake.GetAccessGrantsInstanceResourcePolicy(ctx, in, opts...)
}

// Test_AccessGrantsInstanceResourcePolicy_PutKeepsIdentifier checks that a put whose answer UCP didn't get keeps the
// identifier, because S3 may have set the policy.
func Test_AccessGrantsInstanceResourcePolicy_PutKeepsIdentifier(t *testing.T) {
	h, api := newGrantsHandler(awsfake.NewCloudControl())
	api.errs["PutAccessGrantsInstanceResourcePolicy"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: grantsProps(account, grantsPolicy)})
	require.Equal(t, account, id)
	require.Error(t, err)
	require.False(t, errors.As(err, new(*native.Failure)), "the outcome is unknown: %v", err)

	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: map[string]any{"Policy": grantsPolicy}})
	requireRejected(t, err, "AccountId of an AWS::S3::AccessGrantsInstanceResourcePolicy must be")
	_, err = h.Identifier(map[string]any{"AccountId": "1234"})
	requireRejected(t, err, `AccountId "1234" of an AWS::S3::AccessGrantsInstanceResourcePolicy must be a 12-digit account ID`)
}

// Test_AccessGrantsInstanceResourcePolicy_InvalidPolicy checks that a policy S3 rejects is a client failure that
// gives S3's ValidationFailure, which says why.
func Test_AccessGrantsInstanceResourcePolicy_InvalidPolicy(t *testing.T) {
	h, api := newGrantsHandler(awsfake.NewCloudControl())
	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: grantsProps(account, grantsSharingPolicy("s3:GetObject"))})
	requireRejected(t, err, "InvalidResourcePolicy: The specified Resource Policy is invalid: InvalidPolicy: Input policy containing action that is not allowed")
	require.Equal(t, []string{"PutAccessGrantsInstanceResourcePolicy"}, api.calls)
}

// Test_AccessGrantsInstanceResourcePolicy_Inflight checks that a put S3 rejects because another change to the policy
// is in flight waits for it, and that the same answer to a retry, whose earlier attempt may be the change in flight,
// has an unknown outcome.
func Test_AccessGrantsInstanceResourcePolicy_Inflight(t *testing.T) {
	h, api := newGrantsHandler(awsfake.NewCloudControl())
	api.SetBusy(true)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: grantsProps(account, grantsPolicy)})
	require.Equal(t, account, id)
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, "another change to the policy")

	inflight := invalidGrantsPolicy("InflightPolicy: There is an existing policy inflight for resource: " + grantsARN)
	api.errs["PutAccessGrantsInstanceResourcePolicy"] = &retry.MaxAttemptsError{Attempt: 3, Err: inflight}
	err = h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: account, Desired: grantsProps(account, grantsPolicy)})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeUnknown, failure.Outcome)
	require.Contains(t, failure.Message, "InflightPolicy")
}

// grantsErrorXML returns an S3 Control error body with code and validationFailure, and padding before the code.
func grantsErrorXML(code string, validationFailure string, padding int) string {
	return `<ErrorResponse><Error><Padding>` + strings.Repeat("x", padding) + `</Padding><Code>` + code + `</Code>` +
		`<Message>The specified Resource Policy is invalid</Message><ValidationFailure>` + validationFailure +
		`</ValidationFailure></Error><RequestId>R</RequestId><HostId>H</HostId></ErrorResponse>`
}

// inflightFailure is the ValidationFailure S3 gives a put while another change to the policy is in flight.
var inflightFailure = "InflightPolicy: There is an existing policy inflight for resource: " + grantsARN

// Test_AccessGrantsInstanceResourcePolicy_ErrorBody checks, with the real S3 Control client, that the handler reads
// the ValidationFailure S3 puts in the body of an HTTP 400 error, which the SDK's error leaves out, and waits only for
// an InvalidResourcePolicy whose whole body parsed with a ValidationFailure that starts with "InflightPolicy:". A
// throttle, a 5xx, another code, a body longer than the handler keeps, and a body that fails to read keep their
// usual classification, and the SDK still reads the whole body and its read error.
func Test_AccessGrantsInstanceResourcePolicy_ErrorBody(t *testing.T) {
	create := func(t *testing.T, transport roundTripFunc) error {
		client := s3control.New(s3control.Options{
			Region:      region,
			Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
			HTTPClient:  &http.Client{Transport: transport},
			Retryer:     aws.NopRetryer{},
		})
		h := NewAccessGrantsInstanceResourcePolicy(client)
		_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: grantsProps(account, grantsPolicy)})
		return err
	}
	answer := func(status int, body io.Reader) roundTripFunc {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body)}, nil
		}
	}
	notReady := func(err error) bool { return errors.As(err, new(*native.NotReady)) }

	err := create(t, answer(http.StatusBadRequest, strings.NewReader(grantsErrorXML(invalidGrantsPolicyCode, inflightFailure, 0))))
	require.True(t, notReady(err), "%v", err)
	err = create(t, answer(http.StatusBadRequest, strings.NewReader(grantsErrorXML(invalidGrantsPolicyCode, "InvalidPolicy: Invalid principal", 0))))
	requireRejected(t, err, "The specified Resource Policy is invalid: InvalidPolicy: Invalid principal")

	for _, c := range []struct {
		name      string
		status    int
		code      string
		failure   string
		throttled bool
	}{
		{name: "a throttle code", status: http.StatusBadRequest, code: "Throttling", failure: inflightFailure, throttled: true},
		{name: "a throttle status", status: http.StatusTooManyRequests, code: invalidGrantsPolicyCode, failure: inflightFailure, throttled: true},
		{name: "a server error", status: http.StatusServiceUnavailable, code: invalidGrantsPolicyCode, failure: inflightFailure},
		{name: "another code", status: http.StatusBadRequest, code: invalidRequestCode, failure: inflightFailure},
		{name: "no colon", status: http.StatusBadRequest, code: invalidGrantsPolicyCode, failure: "InflightPolicyCheck failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := create(t, answer(c.status, strings.NewReader(grantsErrorXML(c.code, c.failure, 0))))
			require.False(t, notReady(err), "%v", err)
			var failure *native.Failure
			if c.throttled {
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.Throttled)
			}
			if c.status >= http.StatusInternalServerError {
				require.False(t, errors.As(err, &failure), "a server error leaves the outcome unknown: %v", err)
			}
		})
	}

	t.Run("a body longer than the handler keeps", func(t *testing.T) {
		// The code comes after the bytes the handler keeps, so only the whole body gives it.
		err := create(t, answer(http.StatusBadRequest, strings.NewReader(grantsErrorXML(invalidGrantsPolicyCode, inflightFailure, maxErrorCapture))))
		require.False(t, notReady(err), "%v", err)
		requireRejected(t, err, invalidGrantsPolicyCode)
	})

	t.Run("a body with malformed XML after the error", func(t *testing.T) {
		// The SDK stops at the end of the first element, so it still reads S3's code.
		err := create(t, answer(http.StatusBadRequest, strings.NewReader(grantsErrorXML(invalidGrantsPolicyCode, inflightFailure, 0)+"<<not xml")))
		require.False(t, notReady(err), "%v", err)
		requireRejected(t, err, invalidGrantsPolicyCode)
	})

	t.Run("a body that fails to read", func(t *testing.T) {
		body := io.MultiReader(strings.NewReader(grantsErrorXML(invalidGrantsPolicyCode, inflightFailure, 0)[:40]), failedReader{err: errors.New("body reset")})
		err := create(t, answer(http.StatusBadRequest, body))
		require.False(t, notReady(err), "%v", err)
		require.ErrorContains(t, err, "body reset")
	})

	err = create(t, func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") })
	require.Error(t, err)
	require.False(t, errors.As(err, new(*native.Failure)), "AWS never answered, so the outcome is unknown: %v", err)
}

// Test_AccessGrantsInstanceResourcePolicy_Inflight_Capture checks that an InvalidResourcePolicy whose kept body is
// truncated, doesn't parse, has anything but whitespace after its ErrorResponse root, or has another root, isn't a
// change in flight, even when its text has "InflightPolicy:".
func Test_AccessGrantsInstanceResourcePolicy_Inflight_Capture(t *testing.T) {
	withBody := func(body *errorBody) error {
		return &smithy.OperationError{
			ServiceID:     "S3 Control",
			OperationName: "PutAccessGrantsInstanceResourcePolicy",
			Err: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest, Body: body}},
				Err:      &smithy.GenericAPIError{Code: invalidGrantsPolicyCode, Message: "The specified Resource Policy is invalid"},
			},
		}
	}
	whole := []byte(grantsErrorXML(invalidGrantsPolicyCode, inflightFailure, 0))
	require.True(t, inflight(withBody(&errorBody{captured: whole, complete: true})))
	require.True(t, inflight(withBody(&errorBody{captured: append(slices.Clone(whole), "\n"...), complete: true})), "whitespace after the root")

	unparsable := []byte(`<ErrorResponse><Error><Code>InvalidResourcePolicy</Code><ValidationFailure>` + inflightFailure + `</Error></ErrorResponse>`)
	for name, body := range map[string]*errorBody{
		"truncated":        {captured: whole, complete: false},
		"unparsable":       {captured: unparsable, complete: true},
		"trailing garbage": {captured: append(slices.Clone(whole), "<<not xml"...), complete: true},
		"trailing text":    {captured: append(slices.Clone(whole), "x"...), complete: true},
		"a second root":    {captured: append(slices.Clone(whole), "<ErrorResponse/>"...), complete: true},
		"another root":     {captured: []byte(`<Error><ValidationFailure>` + inflightFailure + `</ValidationFailure></Error>`), complete: true},
	} {
		err := putFailed(account, region, withBody(body))
		require.False(t, errors.As(err, new(*native.NotReady)), "%s: %v", name, err)
		requireRejected(t, err, invalidGrantsPolicyCode)
	}
}

// roundTripFunc is an http.RoundTripper that answers every request with a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func Test_AccessGrantsInstanceResourcePolicy_CantList(t *testing.T) {
	h := NewAccessGrantsInstanceResourcePolicy(nil)
	require.Equal(t, native.ListNone, h.Options().List)
	_, err := h.List(t.Context(), region)
	require.ErrorContains(t, err, grantsPolicyType)
}

// Test_AccessGrantsInstanceResourcePolicy_UnquotedCondition checks a policy whose Condition has an unquoted boolean
// and number, which S3 stores as strings: the put's read shows it, so the create succeeds, and the stored form is
// unchanged.
func Test_AccessGrantsInstanceResourcePolicy_UnquotedCondition(t *testing.T) {
	h, _ := newGrantsHandler(awsfake.NewCloudControl())
	policy := nativetest.WithUnquotedCondition(grantsSharingPolicy("s3:GetDataAccess"))
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: grantsProps(account, policy)})
	require.NoError(t, err)
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Contains(t, got["Policy"], `"aws:SecureTransport":"true"`)
	require.True(t, h.Options().Equivalent("Policy", policy, got["Policy"]))
}

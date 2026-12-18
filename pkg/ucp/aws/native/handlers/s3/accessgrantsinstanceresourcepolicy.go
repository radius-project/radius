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
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	grantsPolicyType = "AWS::S3::AccessGrantsInstanceResourcePolicy"

	// grantsPolicyVersion is the Version S3 gives a policy that has none.
	grantsPolicyVersion = "2008-10-17"

	// noGrantsInstanceCode is the error S3 Control returns for an account with no S3 Access Grants instance in the
	// Region, and noGrantsPolicyCode the error it returns for an instance with no policy.
	noGrantsInstanceCode = "AccessGrantsInstanceNotExistsError"
	noGrantsPolicyCode   = "AccessGrantsInstanceResourcePolicyNotExists"

	// invalidGrantsPolicyCode is the error S3 Control returns for a policy it doesn't take, and also for a put while
	// another change to the policy is still in flight. Only the ValidationFailure of the error's body, which starts
	// with inflightPolicy for the second, tells them apart.
	invalidGrantsPolicyCode = "InvalidResourcePolicy"
	inflightPolicy          = "InflightPolicy:"

	// maxErrorCapture is the most bytes of an error body keepErrorBody keeps. S3's error bodies are a few hundred
	// bytes, so a longer one isn't S3's error, and is never read as one.
	maxErrorCapture = 64 * 1024

	// grantsPolicyConfirmReads is how many times a change reads before it stops waiting for a read to show it, and
	// grantsPolicyConfirmPause how long it waits between reads.
	grantsPolicyConfirmReads = 20
	grantsPolicyConfirmPause = time.Second

	// grantsPolicyTimeout is how long UCP waits for any operation. Each takes effect at once.
	grantsPolicyTimeout = 5 * time.Minute

	// grantsPolicyReadyTimeout is how long UCP waits for a change to the policy still in flight to finish. Live calls
	// saw one finish within a second, and once within 30 seconds after a burst of changes.
	grantsPolicyReadyTimeout = 5 * time.Minute

	// grantsPolicyCreateVisibility is how long after a create a read may still miss the policy
	// (native.Options.CreateVisibility). AWS doesn't document it, and every recorded read showed a change at once, so
	// this is margin; not verified against AWS.
	grantsPolicyCreateVisibility = 15 * time.Second
)

// accountIDFormat is the form of AccountId.
var accountIDFormat = regexp.MustCompile(`^[0-9]{12}$`)

// GrantsPolicyAPI is the part of the S3 Control client the AccessGrantsInstanceResourcePolicy handler uses.
type GrantsPolicyAPI interface {
	PutAccessGrantsInstanceResourcePolicy(ctx context.Context, params *s3control.PutAccessGrantsInstanceResourcePolicyInput, optFns ...func(*s3control.Options)) (*s3control.PutAccessGrantsInstanceResourcePolicyOutput, error)
	GetAccessGrantsInstanceResourcePolicy(ctx context.Context, params *s3control.GetAccessGrantsInstanceResourcePolicyInput, optFns ...func(*s3control.Options)) (*s3control.GetAccessGrantsInstanceResourcePolicyOutput, error)
	DeleteAccessGrantsInstanceResourcePolicy(ctx context.Context, params *s3control.DeleteAccessGrantsInstanceResourcePolicyInput, optFns ...func(*s3control.Options)) (*s3control.DeleteAccessGrantsInstanceResourcePolicyOutput, error)
}

var (
	_ native.Handler           = (*AccessGrantsInstanceResourcePolicy)(nil)
	_ native.IdentifierEncoder = (*AccessGrantsInstanceResourcePolicy)(nil)
)

var controlInRegion = awsapi.InRegion[s3control.Options]

// AccessGrantsInstanceResourcePolicy serves AWS::S3::AccessGrantsInstanceResourcePolicy, the resource policy of the S3
// Access Grants instance of an account in a Region. Each account has at most one instance in a Region, so the
// identifier is the account's ID, AccountId. A create and an update put the policy, and a delete deletes it.
//
// The instance is busy while another change to its policy is in flight: S3 then rejects a put, with the error it
// gives an invalid policy, and a ValidationFailure that says so. The handler returns native.NotReady for it, so UCP
// sends the put again once the change finishes. A delete is never rejected for it.
//
// The type leaves out the put's Organization: it had no effect live calls could see, S3 never returns it, and nothing
// shows that a put without it clears it, so a template could never remove it.
type AccessGrantsInstanceResourcePolicy struct {
	api  GrantsPolicyAPI
	wait awsapi.Pause
}

// NewAccessGrantsInstanceResourcePolicy returns the handler for the resource policies of S3 Access Grants instances.
func NewAccessGrantsInstanceResourcePolicy(api GrantsPolicyAPI) *AccessGrantsInstanceResourcePolicy {
	return &AccessGrantsInstanceResourcePolicy{api: api, wait: awsapi.Sleep}
}

// TypeName returns AWS::S3::AccessGrantsInstanceResourcePolicy.
func (h *AccessGrantsInstanceResourcePolicy) TypeName() string {
	return grantsPolicyType
}

// Options returns how UCP uses the handler. The policy can't be listed: an account has one instance in a Region, which
// UCP reaches by its identifier. S3 stores a policy in its own form, so a policy in another form that means the same
// counts as unchanged.
func (h *AccessGrantsInstanceResourcePolicy) Options() native.Options {
	return native.Options{
		List:             native.ListNone,
		Recovery:         native.RecoverByIdentifier,
		CreateTimeout:    grantsPolicyTimeout,
		UpdateTimeout:    grantsPolicyTimeout,
		DeleteTimeout:    grantsPolicyTimeout,
		ReadyTimeout:     grantsPolicyReadyTimeout,
		CreateVisibility: grantsPolicyCreateVisibility,
		Equivalent:       awsapi.PolicyEquivalent("Policy", grantsPolicyVersion),
	}
}

// Identifier returns AccountId. A template that sets it to "", or to anything but an account ID, is rejected before
// any call.
func (h *AccessGrantsInstanceResourcePolicy) Identifier(properties map[string]any) (string, error) {
	if awsapi.SetsEmpty(properties, "AccountId") {
		return "", awsapi.Empty("AccountId", "set the ID of the account of the deployment")
	}
	identifier := awsapi.String(properties, "AccountId")
	if identifier == "" {
		return "", nil
	}
	if !accountIDFormat.MatchString(identifier) {
		return "", rejected("AccountId %q of an %s must be a 12-digit account ID", identifier, grantsPolicyType)
	}
	return identifier, nil
}

// errorBody is the body of an HTTP 400 S3 Control error response, as keepErrorBody leaves it on the response of the
// call's error (smithyhttp.ResponseError). It reads as the original body, and keeps captured, the first bytes of it.
// complete is true when captured is the whole body, read without an error.
type errorBody struct {
	io.Reader
	closer   io.Closer
	captured []byte
	complete bool
}

// Close closes the original body.
func (b *errorBody) Close() error {
	return b.closer.Close()
}

// failedReader returns err from every read.
type failedReader struct {
	err error
}

func (r failedReader) Read([]byte) (int, error) {
	return 0, r.err
}

// keepErrorBody is an S3 Control API option that keeps the first maxErrorCapture bytes of the body of an HTTP 400
// response, for validationFailure, because the SDK's error leaves out S3's ValidationFailure. The SDK still reads the
// whole body, and a read error, from the body it leaves.
func keepErrorBody(stack *middleware.Stack) error {
	return stack.Deserialize.Add(middleware.DeserializeMiddlewareFunc("KeepErrorBody", func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
		out, metadata, err := next.HandleDeserialize(ctx, in)
		response, ok := out.RawResponse.(*smithyhttp.Response)
		if err != nil || !ok || response.StatusCode != http.StatusBadRequest || response.Body == nil {
			return out, metadata, err
		}
		captured, readErr := io.ReadAll(io.LimitReader(response.Body, maxErrorCapture+1))
		rest := io.Reader(response.Body)
		if readErr != nil {
			rest = failedReader{err: readErr}
		}
		response.Body = &errorBody{
			Reader:   io.MultiReader(bytes.NewReader(captured), rest),
			closer:   response.Body,
			captured: captured,
			complete: readErr == nil && len(captured) <= maxErrorCapture,
		}
		return out, metadata, nil
	}), middleware.After)
}

// withErrorBody is the per-call option that adds keepErrorBody.
func withErrorBody(o *s3control.Options) {
	o.APIOptions = append(o.APIOptions, keepErrorBody)
}

// validationFailure returns the ValidationFailure of the HTTP 400 error err holds, such as "InvalidPolicy: Invalid
// principal", and whether keepErrorBody captured the whole body and it parsed as S3's error.
func validationFailure(err error) (string, bool) {
	var response *smithyhttp.ResponseError
	if !errors.As(err, &response) || response.Response == nil || response.HTTPStatusCode() != http.StatusBadRequest {
		return "", false
	}
	body, ok := response.Response.Body.(*errorBody)
	if !ok || !body.complete {
		return "", false
	}
	failure, ok := parseErrorResponse(body.captured)
	return strings.TrimSpace(failure), ok
}

// parseErrorResponse returns the ValidationFailure of data, and whether data is one S3 ErrorResponse document: an
// ErrorResponse root, followed only by whitespace up to the end. A decoder stops at the end of the root, so it reads
// on to the end to reject anything after it, such as malformed XML.
func parseErrorResponse(data []byte) (string, bool) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var parsed struct {
		XMLName xml.Name `xml:"ErrorResponse"`
		Failure string   `xml:"Error>ValidationFailure"`
	}
	if decoder.Decode(&parsed) != nil {
		return "", false
	}
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return parsed.Failure, true
		}
		if text, ok := token.(xml.CharData); err != nil || !ok || len(bytes.TrimSpace(text)) > 0 {
			return "", false
		}
	}
}

// inflight reports whether S3 rejected a put because another change to the policy is in flight: an HTTP 400
// InvalidResourcePolicy whose whole body parsed, with a ValidationFailure that starts with "InflightPolicy:".
func inflight(err error) bool {
	failure, ok := validationFailure(err)
	return ok && awsapi.HasCode(err, invalidGrantsPolicyCode) && strings.HasPrefix(failure, inflightPolicy)
}

// get returns the policy, or ErrNotFound when the instance has no policy or the account has no instance.
func (h *AccessGrantsInstanceResourcePolicy) get(ctx context.Context, region string, identifier string) (map[string]any, error) {
	out, err := h.api.GetAccessGrantsInstanceResourcePolicy(ctx, &s3control.GetAccessGrantsInstanceResourcePolicyInput{AccountId: aws.String(identifier)}, controlInRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, noGrantsInstanceCode, noGrantsPolicyCode)
	}
	return map[string]any{"AccountId": identifier, "Policy": aws.ToString(out.Policy)}, nil
}

// Read returns the policy, or ErrNotFound when the instance has no policy or the account has no instance. S3 Control
// answers a read of another account's instance with AccessDenied, which the SDK leaves without a fault, so it is
// sorted by status.
func (h *AccessGrantsInstanceResourcePolicy) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	properties, err := h.get(ctx, region, identifier)
	return properties, awsapi.RejectedRead(err)
}

// put puts the template's policy and waits until a read shows it.
func (h *AccessGrantsInstanceResourcePolicy) put(ctx context.Context, region string, identifier string, properties map[string]any) error {
	if awsapi.SetsEmpty(properties, "Policy") {
		return awsapi.Empty("Policy", "set the policy as JSON")
	}
	policy := awsapi.String(properties, "Policy")
	if policy == "" {
		return rejected("set Policy of an %s", grantsPolicyType)
	}
	input := &s3control.PutAccessGrantsInstanceResourcePolicyInput{AccountId: aws.String(identifier), Policy: aws.String(policy)}
	if _, err := h.api.PutAccessGrantsInstanceResourcePolicy(ctx, input, controlInRegion(region), withErrorBody); err != nil {
		return putFailed(identifier, region, err)
	}
	// Progress only checks that S3 has a policy, so the change checks that a read shows its value. Without that, a
	// deploy right after could read the earlier policy and send the same one again.
	return awsapi.Confirm(ctx, h.wait, grantsPolicyConfirmReads, grantsPolicyConfirmPause, fmt.Sprintf("the policy of the S3 Access Grants instance of %q", identifier),
		func(ctx context.Context) (map[string]any, error) { return h.get(ctx, region, identifier) },
		func(got map[string]any) bool {
			return awsapi.SamePolicy(policy, awsapi.String(got, "Policy"), grantsPolicyVersion)
		})
}

// putFailed returns the error of a put as UCP reports it. A put S3 rejected because another change to the policy is
// still in flight changed nothing, so it waits for that change (native.NotReady), unless the SDK sent it more than
// once: an earlier attempt whose answer was lost may be the change in flight, so awsapi.Rejected makes its outcome
// unknown. A put S3 rejected for another reason gets S3's ValidationFailure in its message, because S3's error says
// only that the policy is invalid.
func putFailed(identifier string, region string, err error) error {
	if inflight(err) && !awsapi.Retried(err) {
		return &native.NotReady{Reason: fmt.Sprintf("another change to the policy of the S3 Access Grants instance of %q in %s is in flight", identifier, region)}
	}
	failure, _ := validationFailure(err)
	err = awsapi.Rejected(err)
	var rejection *native.Failure
	if failure != "" && errors.As(err, &rejection) {
		rejection.Message = fmt.Sprintf("%s: %s", rejection.Message, failure)
	}
	return err
}

// Create puts the policy, waits until a read shows it, and returns AccountId. The identifier is known before the call,
// and a put whose answer UCP didn't get may have set the policy, so it is returned with every error but a rejection.
func (h *AccessGrantsInstanceResourcePolicy) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier := awsapi.String(request.Properties, "AccountId")
	if identifier == "" {
		return "", rejected("set AccountId of an %s", grantsPolicyType)
	}
	return identifier, h.put(ctx, request.Region, identifier, request.Properties)
}

// Update puts the template's policy, which replaces the one S3 has, and waits until a read shows it.
func (h *AccessGrantsInstanceResourcePolicy) Update(ctx context.Context, request native.UpdateRequest) error {
	return h.put(ctx, request.Region, request.Identifier, request.Desired)
}

// Delete deletes the policy. It returns ErrNotFound when the instance has no policy or the account has no instance.
func (h *AccessGrantsInstanceResourcePolicy) Delete(ctx context.Context, region string, identifier string) error {
	_, err := h.api.DeleteAccessGrantsInstanceResourcePolicy(ctx, &s3control.DeleteAccessGrantsInstanceResourcePolicyInput{AccountId: aws.String(identifier)}, controlInRegion(region))
	return awsapi.Rejected(awsapi.NotFound(err, noGrantsInstanceCode, noGrantsPolicyCode))
}

// List fails, because the policies of S3 Access Grants instances can't be listed.
func (h *AccessGrantsInstanceResourcePolicy) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", grantsPolicyType)
}

// Progress reports a create as done once a read finds the policy, reading once, so UCP reads again while S3 may not
// show a new one yet (native.Options.CreateVisibility). An update is done, because it waited until a read showed it,
// and a delete is done, with ErrNotFound, once a read no longer finds the policy.
func (h *AccessGrantsInstanceResourcePolicy) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	switch op {
	case native.OperationCreate:
		if _, err := h.get(ctx, region, identifier); err != nil {
			return native.Progress{}, err
		}
		return native.Progress{Done: true}, nil
	case native.OperationDelete:
		if _, err := h.get(ctx, region, identifier); err != nil {
			return native.Progress{}, err
		}
		return native.Progress{State: "present", Waiting: "absent"}, nil
	}
	return native.Progress{Done: true}, nil
}

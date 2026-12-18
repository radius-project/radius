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

// Package acmpca has the native handlers for AWS Private CA types.
package acmpca

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/acmpca"
	"github.com/aws/aws-sdk-go-v2/service/acmpca/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	policyType = "AWS::ACMPCA::Policy"

	// defaultPolicyVersion is the Version AWS Private CA gives a policy that has none.
	defaultPolicyVersion = "2008-10-17"

	// notFound is the error code AWS Private CA returns for a CA it doesn't have, and for a CA with no policy.
	notFound = "ResourceNotFoundException"

	// invalidState is the error code AWS Private CA returns for a call the CA's status doesn't allow, and
	// concurrentModification the one for a call while another change to the CA is still going on.
	invalidState           = "InvalidStateException"
	concurrentModification = "ConcurrentModificationException"

	// invalidPolicy is the error code AWS Private CA returns for a policy it doesn't take, and for a put while another
	// change of the CA's policy is still in flight, whose message starts with inflightPolicy.
	invalidPolicy  = "InvalidPolicyException"
	inflightPolicy = "InflightPolicy:"

	// policyConfirmReads is how many times a change reads before it stops waiting for a read to show it, and
	// policyConfirmPause how long it waits between reads.
	policyConfirmReads = 20
	policyConfirmPause = time.Second

	// policyTimeout is how long UCP waits for any operation. Each takes effect at once.
	policyTimeout = 5 * time.Minute

	// policyReadyTimeout is how long UCP waits for a CA that AWS is still creating, or that another change keeps busy,
	// before it sends the policy's change. AWS creates a CA within seconds.
	policyReadyTimeout = 10 * time.Minute

	// policyCreateVisibility is how long after a create a read may still miss the policy
	// (native.Options.CreateVisibility). AWS doesn't document it, and every recorded read showed a change at once, so
	// this is margin; not verified against AWS.
	policyCreateVisibility = 15 * time.Second
)

// caResource matches the resource of a CA's ARN: certificate-authority/ and the CA's ID, a UUID.
var caResource = regexp.MustCompile(`^certificate-authority/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var inRegion = awsapi.InRegion[acmpca.Options]

// PolicyAPI is the part of the AWS Private CA client the Policy handler uses.
type PolicyAPI interface {
	PutPolicy(ctx context.Context, params *acmpca.PutPolicyInput, optFns ...func(*acmpca.Options)) (*acmpca.PutPolicyOutput, error)
	GetPolicy(ctx context.Context, params *acmpca.GetPolicyInput, optFns ...func(*acmpca.Options)) (*acmpca.GetPolicyOutput, error)
	DeletePolicy(ctx context.Context, params *acmpca.DeletePolicyInput, optFns ...func(*acmpca.Options)) (*acmpca.DeletePolicyOutput, error)
	DescribeCertificateAuthority(ctx context.Context, params *acmpca.DescribeCertificateAuthorityInput, optFns ...func(*acmpca.Options)) (*acmpca.DescribeCertificateAuthorityOutput, error)
}

var (
	_ native.Handler           = (*Policy)(nil)
	_ native.IdentifierEncoder = (*Policy)(nil)
)

// Policy serves AWS::ACMPCA::Policy, the resource-based policy of an AWS Private CA certificate authority. Its
// identifier is the CA's ARN. A create and an update put the policy, and a delete deletes it.
//
// The CA is busy while another change of its policy is in flight, such as a put from someone else or from AWS
// Resource Access Manager. AWS then rejects a put with InvalidPolicyException, whose message starts with
// "InflightPolicy:", and changes nothing. It documents ConcurrentModificationException for a change while another
// change to the CA is going on, and may answer InvalidStateException while it is still creating the CA. For each of
// these, the handler returns native.NotReady, and UCP sends the call again once the CA is free
// (Options.ReadyTimeout). AWS may also answer InvalidStateException for a CA in a status the call never passes, such
// as FAILED, so the handler reads the CA's status to tell them apart, and fails the call with AWS's answer then. A CA
// in PENDING_CERTIFICATE, ACTIVE, DISABLED, or DELETED (which AWS can still restore) takes every call.
type Policy struct {
	api  PolicyAPI
	wait awsapi.Pause
}

// NewPolicy returns the handler for the resource-based policies of AWS Private CA certificate authorities.
func NewPolicy(api PolicyAPI) *Policy {
	return &Policy{api: api, wait: awsapi.Sleep}
}

// TypeName returns AWS::ACMPCA::Policy.
func (h *Policy) TypeName() string {
	return policyType
}

// Options returns how UCP uses the handler. Policies can't be listed without reading every CA. AWS Private CA stores
// a policy in its own form, so a policy in another form that means the same counts as unchanged.
func (h *Policy) Options() native.Options {
	return native.Options{
		List:             native.ListNone,
		Recovery:         native.RecoverByIdentifier,
		CreateTimeout:    policyTimeout,
		UpdateTimeout:    policyTimeout,
		DeleteTimeout:    policyTimeout,
		ReadyTimeout:     policyReadyTimeout,
		CreateVisibility: policyCreateVisibility,
		Equivalent:       awsapi.PolicyEquivalent("Policy", defaultPolicyVersion),
	}
}

// policyRejected returns a client failure AWS applied none of, with message.
func policyRejected(format string, args ...any) error {
	return &native.Failure{Message: fmt.Sprintf(format, args...), ClientError: true, Outcome: native.OutcomeRejected}
}

// Identifier returns ResourceArn. A template that sets it to "", or to anything but the ARN of a CA, is rejected
// before any call.
func (h *Policy) Identifier(properties map[string]any) (string, error) {
	if awsapi.SetsEmpty(properties, "ResourceArn") {
		return "", awsapi.Empty("ResourceArn", "set the ARN of an AWS Private CA certificate authority")
	}
	identifier := awsapi.String(properties, "ResourceArn")
	if identifier == "" {
		return "", nil
	}
	parsed, err := arn.Parse(identifier)
	if err != nil || parsed.Service != "acm-pca" || !caResource.MatchString(parsed.Resource) {
		return "", policyRejected("ResourceArn %q of an %s must be the ARN of an AWS Private CA certificate authority", identifier, policyType)
	}
	return identifier, nil
}

// resourceIn returns a client failure unless identifier is the ARN of a CA in region. AWS Private CA answers a call in
// one region about a CA in another as if it had no such CA.
func resourceIn(identifier string, region string) error {
	parsed, err := arn.Parse(identifier)
	if err != nil {
		return policyRejected("ResourceArn %q of an %s is not an ARN", identifier, policyType)
	}
	if parsed.Region != region {
		return policyRejected("ResourceArn %q of an %s names a CA in %s, but the deployment is in %s", identifier, policyType, parsed.Region, region)
	}
	return nil
}

// Read returns the policy, or ErrNotFound when the CA has no policy, or AWS has no such CA. AWS answers both with
// ResourceNotFoundException.
func (h *Policy) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	if err := resourceIn(identifier, region); err != nil {
		return nil, err
	}
	out, err := h.api.GetPolicy(ctx, &acmpca.GetPolicyInput{ResourceArn: aws.String(identifier)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFound)
	}
	return map[string]any{"ResourceArn": identifier, "Policy": aws.ToString(out.Policy)}, nil
}

// busy returns NotReady when err is AWS rejecting a change because the CA is busy: another change of its policy is in
// flight, another change to it is still going on, or AWS is still creating it. A busy answer to a retry isn't, because an earlier attempt whose answer was lost
// may have made the change. Otherwise it returns err as awsapi.Rejected sorts it, with a CA AWS doesn't have as
// ErrNotFound when notFoundIsGone is set.
func (h *Policy) busy(ctx context.Context, region string, identifier string, err error, notFoundIsGone bool) error {
	if !awsapi.Retried(err) {
		var apiErr smithy.APIError
		switch {
		case errors.As(err, &apiErr) && apiErr.ErrorCode() == invalidPolicy && strings.HasPrefix(apiErr.ErrorMessage(), inflightPolicy):
			return &native.NotReady{Reason: fmt.Sprintf("another change of the policy of the AWS Private CA %q is in flight", identifier)}
		case awsapi.HasCode(err, concurrentModification):
			return &native.NotReady{Reason: fmt.Sprintf("another change to the AWS Private CA %q is still going on", identifier)}
		case awsapi.HasCode(err, invalidState):
			out, readErr := h.api.DescribeCertificateAuthority(ctx, &acmpca.DescribeCertificateAuthorityInput{CertificateAuthorityArn: aws.String(identifier)}, inRegion(region))
			if awsapi.Throttled(readErr) {
				// AWS limited the read that would tell a CA it is still creating from one that never takes the
				// change, so the change isn't AWS's final answer yet.
				return awsapi.RejectedRead(readErr)
			}
			if readErr == nil && out.CertificateAuthority != nil && out.CertificateAuthority.Status == types.CertificateAuthorityStatusCreating {
				return &native.NotReady{Reason: fmt.Sprintf("the AWS Private CA %q is %s", identifier, types.CertificateAuthorityStatusCreating)}
			}
		}
	}
	if notFoundIsGone {
		err = awsapi.NotFound(err, notFound)
	}
	return awsapi.Rejected(err)
}

// put puts the template's policy and waits until a read shows it.
func (h *Policy) put(ctx context.Context, region string, identifier string, properties map[string]any) error {
	if err := resourceIn(identifier, region); err != nil {
		return err
	}
	if awsapi.SetsEmpty(properties, "Policy") {
		return awsapi.Empty("Policy", "set the policy as JSON")
	}
	policy := awsapi.String(properties, "Policy")
	if policy == "" {
		return policyRejected("set Policy of an %s", policyType)
	}
	_, err := h.api.PutPolicy(ctx, &acmpca.PutPolicyInput{ResourceArn: aws.String(identifier), Policy: aws.String(policy)}, inRegion(region))
	if err != nil {
		return h.busy(ctx, region, identifier, err, false)
	}
	// Progress only checks that AWS has a policy, so the change checks that a read shows its value. Without that, a
	// deploy right after could read the earlier policy and send the same one again.
	return awsapi.Confirm(ctx, h.wait, policyConfirmReads, policyConfirmPause, fmt.Sprintf("the policy of %q", identifier),
		func(ctx context.Context) (map[string]any, error) { return h.Read(ctx, region, identifier) },
		func(got map[string]any) bool {
			return awsapi.SamePolicy(policy, awsapi.String(got, "Policy"), defaultPolicyVersion)
		})
}

// Create puts the policy, waits until a read shows it, and returns ResourceArn. The identifier is known before the
// call, and a put whose answer UCP didn't get may have set the policy, so it is returned with every error but a
// rejection.
func (h *Policy) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier := awsapi.String(request.Properties, "ResourceArn")
	if identifier == "" {
		return "", policyRejected("set ResourceArn of an %s", policyType)
	}
	return identifier, h.put(ctx, request.Region, identifier, request.Properties)
}

// Update puts the template's policy, which replaces the one AWS has, and waits until a read shows it.
func (h *Policy) Update(ctx context.Context, request native.UpdateRequest) error {
	return h.put(ctx, request.Region, request.Identifier, request.Desired)
}

// Delete deletes the policy. AWS answers a delete of a CA with no policy with success, so Progress decides when the
// policy is gone. It returns ErrNotFound when AWS has no such CA.
func (h *Policy) Delete(ctx context.Context, region string, identifier string) error {
	if err := resourceIn(identifier, region); err != nil {
		return err
	}
	_, err := h.api.DeletePolicy(ctx, &acmpca.DeletePolicyInput{ResourceArn: aws.String(identifier)}, inRegion(region))
	if err != nil {
		return h.busy(ctx, region, identifier, err, true)
	}
	return nil
}

// List fails, because policies can't be listed without reading every CA.
func (h *Policy) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", policyType)
}

// Progress reports a create as done once a read finds the policy, reading once, so UCP reads again while AWS may not
// show a new one yet (native.Options.CreateVisibility). An update is done, because it waited until a read showed it,
// and a delete is done, with ErrNotFound, once a read no longer finds the policy.
func (h *Policy) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	switch op {
	case native.OperationCreate:
		if _, err := h.Read(ctx, region, identifier); err != nil {
			return native.Progress{}, err
		}
		return native.Progress{Done: true}, nil
	case native.OperationDelete:
		if _, err := h.Read(ctx, region, identifier); err != nil {
			return native.Progress{}, err
		}
		return native.Progress{State: "present", Waiting: "absent"}, nil
	}
	return native.Progress{Done: true}, nil
}

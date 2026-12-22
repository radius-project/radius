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

package ses

import (
	"context"
	"fmt"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const (
	identityPolicyType = "AWS::SES::EmailIdentityPolicy"

	// alreadyExistsCode is the error SES returns for a create of a policy the identity already has.
	alreadyExistsCode = "AlreadyExistsException"

	// defaultPolicyVersion is the Version SES gives a policy that has none.
	defaultPolicyVersion = "2008-10-17"
)

// policyName matches a name SES takes for a policy.
var policyName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

var (
	_ native.Handler           = (*EmailIdentityPolicy)(nil)
	_ native.IdentifierEncoder = (*EmailIdentityPolicy)(nil)
)

// EmailIdentityPolicy serves AWS::SES::EmailIdentityPolicy, a sending authorization policy of an SES email identity.
// Its identifier is the identity and the policy's name, joined with "|". A delete deletes the policy.
type EmailIdentityPolicy struct {
	api  V2API
	wait awsapi.Pause
}

// NewEmailIdentityPolicy returns the handler for an email identity's sending authorization policies.
func NewEmailIdentityPolicy(api V2API) *EmailIdentityPolicy {
	return &EmailIdentityPolicy{api: api, wait: awsapi.Sleep}
}

// TypeName returns AWS::SES::EmailIdentityPolicy.
func (h *EmailIdentityPolicy) TypeName() string {
	return identityPolicyType
}

// Options returns how UCP uses the handler. SES stores a policy in its own form, so a policy in another form that
// means the same counts as unchanged.
func (h *EmailIdentityPolicy) Options() native.Options {
	o := options()
	o.CreateVisibility = createVisibility
	o.Equivalent = awsapi.PolicyEquivalent("Policy", defaultPolicyVersion)
	return o
}

// Identifier returns EmailIdentity and PolicyName, joined with "|". An identity's ARN, or a name SES doesn't take, is
// rejected before any call.
func (h *EmailIdentityPolicy) Identifier(properties map[string]any) (string, error) {
	if _, err := identityOf(properties, "EmailIdentity"); err != nil {
		return "", err
	}
	if name := awsapi.String(properties, "PolicyName"); name != "" && !policyName.MatchString(name) {
		return "", rejected("PolicyName must have 1 to 64 letters, digits, dashes, and underscores")
	}
	return joined(properties, "EmailIdentity", "PolicyName"), nil
}

// Read returns the policy, or ErrNotFound when the identity has no policy with the name or SES has no such identity.
func (h *EmailIdentityPolicy) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	region := native.Region(scope)
	identity, name, err := pair(identifier)
	if err != nil {
		return nil, err
	}
	out, err := h.api.GetEmailIdentityPolicies(ctx, &sesv2.GetEmailIdentityPoliciesInput{EmailIdentity: aws.String(identity)}, inRegionV2(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFoundCode)
	}
	policy, ok := out.Policies[name]
	if !ok {
		return nil, native.ErrNotFound
	}
	return map[string]any{"EmailIdentity": identity, "PolicyName": name, "Policy": policy}, nil
}

// shows returns whether a read shows policy, in any form that means the same.
func shows(policy string) func(map[string]any) bool {
	return func(got map[string]any) bool {
		return awsapi.SamePolicy(policy, awsapi.String(got, "Policy"), defaultPolicyVersion)
	}
}

// policyOf returns the Policy properties set, or a client failure when they set none.
func policyOf(properties map[string]any) (string, error) {
	policy := awsapi.String(properties, "Policy")
	if policy == "" {
		return "", rejected("set Policy")
	}
	return policy, nil
}

// Create creates the policy, waits until a read shows it with the template's value, and returns its identifier. A
// create SES answers with AlreadyExistsException, or that no read shows, fails with an unknown outcome and keeps the
// identifier.
func (h *EmailIdentityPolicy) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier, _ := h.Identifier(request.Properties)
	identity, name, err := pair(identifier)
	if err != nil {
		return "", rejected("set EmailIdentity and PolicyName")
	}
	policy, err := policyOf(request.Properties)
	if err != nil {
		return "", err
	}
	_, err = h.api.CreateEmailIdentityPolicy(ctx, &sesv2.CreateEmailIdentityPolicyInput{
		EmailIdentity: aws.String(identity),
		PolicyName:    aws.String(name),
		Policy:        aws.String(policy),
	}, inRegionV2(request.Region()))
	if awsapi.HasCode(err, alreadyExistsCode) {
		// UCP creates a policy only after a read found none, so SES has it because this create, or an SDK retry of
		// it whose first response was lost, made it. Report the outcome as unknown, which keeps the identifier, so
		// the next deploy reads the policy and updates it.
		return identifier, &native.Failure{Message: fmt.Sprintf("SES already has the policy %q. Deploy again.", identifier), Outcome: native.OutcomeUnknown}
	}
	if err != nil {
		// The identifier is known, and a create whose answer UCP didn't get, such as a timeout, may have made the
		// policy, so it is kept with every error that isn't a rejection.
		return identifier, awsapi.Rejected(err)
	}
	// Progress only checks that SES has a policy with the name, so the create checks that a read shows its value.
	if err := confirm(ctx, h.wait, h.Read, request.Region(), identifier, "the policy", shows(policy)); err != nil {
		return identifier, err
	}
	return identifier, nil
}

// Update replaces the policy with the template's, and waits until a read shows it.
func (h *EmailIdentityPolicy) Update(ctx context.Context, request native.UpdateRequest) error {
	identity, name, err := pair(request.Identifier)
	if err != nil {
		return err
	}
	policy, err := policyOf(request.Desired)
	if err != nil {
		return err
	}
	_, err = h.api.UpdateEmailIdentityPolicy(ctx, &sesv2.UpdateEmailIdentityPolicyInput{
		EmailIdentity: aws.String(identity),
		PolicyName:    aws.String(name),
		Policy:        aws.String(policy),
	}, inRegionV2(request.Region()))
	if err != nil {
		return awsapi.Rejected(err)
	}
	return confirm(ctx, h.wait, h.Read, request.Region(), request.Identifier, "the policy", shows(policy))
}

// Delete deletes the policy. It returns ErrNotFound when SES has no such policy or identity.
func (h *EmailIdentityPolicy) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	region := native.Region(scope)
	identity, name, err := pair(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.DeleteEmailIdentityPolicy(ctx, &sesv2.DeleteEmailIdentityPolicyInput{EmailIdentity: aws.String(identity), PolicyName: aws.String(name)}, inRegionV2(region))
	return awsapi.Rejected(awsapi.NotFound(err, notFoundCode))
}

// List fails, because the policies can't be listed without reading every identity.
func (h *EmailIdentityPolicy) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	return nil, cantList(identityPolicyType)
}

// Progress reports a create as done once a read finds the policy, an update as done, because the update waited until
// a read showed it, and a delete as done, with ErrNotFound, once a read no longer finds the policy.
func (h *EmailIdentityPolicy) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	region := native.Region(scope)
	switch op {
	case native.OperationCreate:
		return createProgress(ctx, h.Read, region, identifier)
	case native.OperationDelete:
		return deleteProgress(ctx, h.Read, region, identifier)
	}
	return native.Progress{Done: true}, nil
}

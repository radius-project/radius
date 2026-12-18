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

package codebuild

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	resourcePolicyType = "AWS::CodeBuild::ResourcePolicy"

	// defaultPolicyVersion is the Version CodeBuild gives a policy that has none.
	defaultPolicyVersion = "2008-10-17"

	// policyConfirmReads is how many times a change reads before it stops waiting for a read to show it, and
	// policyConfirmPause how long it waits between reads.
	policyConfirmReads = 20
	policyConfirmPause = time.Second

	// policyTimeout is how long UCP waits for any operation. Each takes effect at once.
	policyTimeout = 5 * time.Minute

	// policyCreateVisibility is how long after a create a read may still miss the policy
	// (native.Options.CreateVisibility). AWS doesn't document it, and every recorded read showed a change at once, so
	// this is margin; not verified against AWS.
	policyCreateVisibility = 15 * time.Second
)

// PolicyAPI is the part of the CodeBuild client the ResourcePolicy handler uses.
type PolicyAPI interface {
	PutResourcePolicy(ctx context.Context, params *codebuild.PutResourcePolicyInput, optFns ...func(*codebuild.Options)) (*codebuild.PutResourcePolicyOutput, error)
	GetResourcePolicy(ctx context.Context, params *codebuild.GetResourcePolicyInput, optFns ...func(*codebuild.Options)) (*codebuild.GetResourcePolicyOutput, error)
	DeleteResourcePolicy(ctx context.Context, params *codebuild.DeleteResourcePolicyInput, optFns ...func(*codebuild.Options)) (*codebuild.DeleteResourcePolicyOutput, error)
}

var (
	_ native.Handler           = (*ResourcePolicy)(nil)
	_ native.IdentifierEncoder = (*ResourcePolicy)(nil)
)

// ResourcePolicy serves AWS::CodeBuild::ResourcePolicy, the resource policy of a CodeBuild project or report group.
// Its identifier is the project's or report group's ARN. A create and an update put the policy, and a delete deletes
// it. CodeBuild has no busy state for a project or report group, so no call waits for one.
type ResourcePolicy struct {
	api  PolicyAPI
	wait awsapi.Pause
}

// NewResourcePolicy returns the handler for the resource policies of CodeBuild projects and report groups.
func NewResourcePolicy(api PolicyAPI) *ResourcePolicy {
	return &ResourcePolicy{api: api, wait: awsapi.Sleep}
}

// TypeName returns AWS::CodeBuild::ResourcePolicy.
func (h *ResourcePolicy) TypeName() string {
	return resourcePolicyType
}

// Options returns how UCP uses the handler. Policies can't be listed without reading every project and report group.
// CodeBuild stores a policy in its own form, so a policy in another form that means the same counts as unchanged.
func (h *ResourcePolicy) Options() native.Options {
	return native.Options{
		List:             native.ListNone,
		Recovery:         native.RecoverByIdentifier,
		CreateTimeout:    policyTimeout,
		UpdateTimeout:    policyTimeout,
		DeleteTimeout:    policyTimeout,
		CreateVisibility: policyCreateVisibility,
		Equivalent:       awsapi.PolicyEquivalent("Policy", defaultPolicyVersion),
	}
}

// policyRejected returns a client failure AWS applied none of, with message.
func policyRejected(format string, args ...any) error {
	return &native.Failure{Message: fmt.Sprintf(format, args...), ClientError: true, Outcome: native.OutcomeRejected}
}

// Identifier returns ResourceArn. A template that sets it to "", or to anything but the ARN of a project or report
// group, is rejected before any call.
func (h *ResourcePolicy) Identifier(properties map[string]any) (string, error) {
	if awsapi.SetsEmpty(properties, "ResourceArn") {
		return "", awsapi.Empty("ResourceArn", "set the ARN of a CodeBuild project or report group")
	}
	identifier := awsapi.String(properties, "ResourceArn")
	if identifier == "" {
		return "", nil
	}
	parsed, err := arn.Parse(identifier)
	kind, name, _ := strings.Cut(parsed.Resource, "/")
	if err != nil || parsed.Service != "codebuild" || (kind != "project" && kind != "report-group") || name == "" || strings.ContainsAny(name, "/|") {
		return "", policyRejected("ResourceArn %q of an %s must be the ARN of a CodeBuild project or report group", identifier, resourcePolicyType)
	}
	return identifier, nil
}

// resourceIn returns a client failure unless identifier is the ARN of a resource in region. CodeBuild answers a call
// in one region about a resource in another only with "Resource ARN is invalid".
func resourceIn(identifier string, region string) error {
	parsed, err := arn.Parse(identifier)
	if err != nil {
		return policyRejected("ResourceArn %q of an %s is not an ARN", identifier, resourcePolicyType)
	}
	if parsed.Region != region {
		return policyRejected("ResourceArn %q of an %s names a resource in %s, but the deployment is in %s", identifier, resourcePolicyType, parsed.Region, region)
	}
	return nil
}

// Read returns the policy, or ErrNotFound when the project or report group has no policy, or CodeBuild has no such
// project or report group. CodeBuild answers both with ResourceNotFoundException.
func (h *ResourcePolicy) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	if err := resourceIn(identifier, region); err != nil {
		return nil, err
	}
	out, err := h.api.GetResourcePolicy(ctx, &codebuild.GetResourcePolicyInput{ResourceArn: aws.String(identifier)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFound)
	}
	if aws.ToString(out.Policy) == "" {
		return nil, native.ErrNotFound
	}
	return map[string]any{"ResourceArn": identifier, "Policy": aws.ToString(out.Policy)}, nil
}

// put puts the template's policy and waits until a read shows it.
func (h *ResourcePolicy) put(ctx context.Context, region string, identifier string, properties map[string]any) error {
	if err := resourceIn(identifier, region); err != nil {
		return err
	}
	if awsapi.SetsEmpty(properties, "Policy") {
		return awsapi.Empty("Policy", "set the policy as JSON")
	}
	policy := awsapi.String(properties, "Policy")
	if policy == "" {
		return policyRejected("set Policy of an %s", resourcePolicyType)
	}
	_, err := h.api.PutResourcePolicy(ctx, &codebuild.PutResourcePolicyInput{ResourceArn: aws.String(identifier), Policy: aws.String(policy)}, inRegion(region))
	if err != nil {
		return awsapi.Rejected(err)
	}
	// Progress only checks that CodeBuild has a policy, so the change checks that a read shows its value. Without
	// that, a deploy right after could read the earlier policy and send the same one again.
	return awsapi.Confirm(ctx, h.wait, policyConfirmReads, policyConfirmPause, fmt.Sprintf("the policy of %q", identifier),
		func(ctx context.Context) (map[string]any, error) { return h.Read(ctx, region, identifier) },
		func(got map[string]any) bool {
			return awsapi.SamePolicy(policy, awsapi.String(got, "Policy"), defaultPolicyVersion)
		})
}

// Create puts the policy, waits until a read shows it, and returns ResourceArn. The identifier is known before the
// call, and a put whose answer UCP didn't get may have set the policy, so it is returned with every error but a
// rejection.
func (h *ResourcePolicy) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier := awsapi.String(request.Properties, "ResourceArn")
	if identifier == "" {
		return "", policyRejected("set ResourceArn of an %s", resourcePolicyType)
	}
	return identifier, h.put(ctx, request.Region, identifier, request.Properties)
}

// Update puts the template's policy, which replaces the one CodeBuild has, and waits until a read shows it.
func (h *ResourcePolicy) Update(ctx context.Context, request native.UpdateRequest) error {
	return h.put(ctx, request.Region, request.Identifier, request.Desired)
}

// Delete deletes the policy. CodeBuild answers a delete of a project or report group with no policy with success, so
// Progress decides when the policy is gone. It returns ErrNotFound when CodeBuild has no such project or report group.
func (h *ResourcePolicy) Delete(ctx context.Context, region string, identifier string) error {
	if err := resourceIn(identifier, region); err != nil {
		return err
	}
	_, err := h.api.DeleteResourcePolicy(ctx, &codebuild.DeleteResourcePolicyInput{ResourceArn: aws.String(identifier)}, inRegion(region))
	return awsapi.Rejected(awsapi.NotFound(err, notFound))
}

// List fails, because policies can't be listed without reading every project and report group.
func (h *ResourcePolicy) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", resourcePolicyType)
}

// Progress reports a create as done once a read finds the policy, reading once, so UCP reads again while CodeBuild may
// not show a new one yet (native.Options.CreateVisibility). An update is done, because it waited until a read showed
// it, and a delete is done, with ErrNotFound, once a read no longer finds the policy.
func (h *ResourcePolicy) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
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

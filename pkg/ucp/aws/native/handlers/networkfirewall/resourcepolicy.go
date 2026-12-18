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

// Package networkfirewall has the native handlers for AWS Network Firewall types.
package networkfirewall

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/networkfirewall"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	resourcePolicyType = "AWS::NetworkFirewall::ResourcePolicy"

	// notFound is Network Firewall's code for a resource it doesn't have, and for a resource with no policy.
	notFound = "ResourceNotFoundException"

	// defaultPolicyVersion is the Version Network Firewall gives a policy that has none.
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

// sharedKinds are the resource types, as their ARNs name them, whose policy Network Firewall shares through AWS RAM.
var sharedKinds = []string{
	"stateless-rulegroup", "stateful-rulegroup", "firewall-rulegroup", "ips-rulegroup",
	"firewall-policy", "firewall-policy-v2", "firewall", "container-association",
}

// resourceName matches the name of a rule group, firewall policy, firewall, or container association.
var resourceName = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)

// PolicyAPI is the part of the Network Firewall client the ResourcePolicy handler uses.
type PolicyAPI interface {
	PutResourcePolicy(ctx context.Context, params *networkfirewall.PutResourcePolicyInput, optFns ...func(*networkfirewall.Options)) (*networkfirewall.PutResourcePolicyOutput, error)
	DescribeResourcePolicy(ctx context.Context, params *networkfirewall.DescribeResourcePolicyInput, optFns ...func(*networkfirewall.Options)) (*networkfirewall.DescribeResourcePolicyOutput, error)
	DeleteResourcePolicy(ctx context.Context, params *networkfirewall.DeleteResourcePolicyInput, optFns ...func(*networkfirewall.Options)) (*networkfirewall.DeleteResourcePolicyOutput, error)
}

var (
	_ native.Handler           = (*ResourcePolicy)(nil)
	_ native.IdentifierEncoder = (*ResourcePolicy)(nil)
	_ native.Validator         = (*ResourcePolicy)(nil)
)

// ResourcePolicy serves AWS::NetworkFirewall::ResourcePolicy, the resource policy of a Network Firewall rule group,
// firewall policy, firewall, or container association. Its identifier is the resource's ARN. A create and an update
// put the policy, and a delete deletes it.
//
// No call waits for a busy parent, because a policy has none: a rule group or firewall policy is ACTIVE as soon as
// its create or update returns, and live puts right after either, and on a rule group being deleted, succeeded. The
// one conflict is a put while a change to the same policy from outside Radius is in flight. AWS answers it with
// InvalidResourcePolicyException and the same message as a policy that doesn't match AWS RAM's managed permissions, so
// the handler can't tell the two apart and reports a rejected request (400). Deploying again works.
type ResourcePolicy struct {
	api  PolicyAPI
	wait awsapi.Pause
}

// NewResourcePolicy returns the handler for the resource policies of Network Firewall resources.
func NewResourcePolicy(api PolicyAPI) *ResourcePolicy {
	return &ResourcePolicy{api: api, wait: awsapi.Sleep}
}

// TypeName returns AWS::NetworkFirewall::ResourcePolicy.
func (h *ResourcePolicy) TypeName() string {
	return resourcePolicyType
}

// Options returns how UCP uses the handler. Policies can't be listed without reading every resource that can have
// one. Network Firewall stores a policy in its own form, so a policy in another form that means the same counts as
// unchanged.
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

// inRegion returns the option that sends a call to region.
func inRegion(region string) func(*networkfirewall.Options) {
	return awsapi.InRegion[networkfirewall.Options](region)
}

// Identifier returns ResourceArn. A template that sets it to "", or to anything but the ARN of a resource whose
// policy Network Firewall shares, is rejected before any call.
func (h *ResourcePolicy) Identifier(properties map[string]any) (string, error) {
	if awsapi.SetsEmpty(properties, "ResourceArn") {
		return "", awsapi.Empty("ResourceArn", "set the ARN of a Network Firewall rule group, firewall policy, firewall, or container association")
	}
	identifier := awsapi.String(properties, "ResourceArn")
	if identifier == "" {
		return "", nil
	}
	parsed, err := arn.Parse(identifier)
	kind, name, _ := strings.Cut(parsed.Resource, "/")
	if err != nil || parsed.Service != "network-firewall" || !slices.Contains(sharedKinds, kind) || !resourceName.MatchString(name) {
		return "", policyRejected("ResourceArn %q of an %s must be the ARN of a Network Firewall rule group, firewall policy, firewall, or container association", identifier, resourcePolicyType)
	}
	return identifier, nil
}

// resourceIn returns a client failure unless identifier is the ARN of a resource in region. Network Firewall answers a
// put in one region about a resource in another with InternalServerError, which would look like a call AWS may have
// applied.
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

// Validate checks ResourceArn, and rejects a policy with a principal that isn't AWS, before UCP saves anything for
// the template.
func (h *ResourcePolicy) Validate(properties map[string]any) error {
	if _, err := h.Identifier(properties); err != nil {
		return err
	}
	if kind := otherPrincipal(awsapi.String(properties, "Policy")); kind != "" {
		return policyRejected("Policy of an %s has a %s principal, but Network Firewall shares only with AWS accounts", resourcePolicyType, kind)
	}
	return nil
}

// otherPrincipal returns the first kind of principal in policy that isn't AWS, such as Service, or "" when there is
// none or policy isn't a JSON object. Network Firewall shares only with AWS accounts, and answers a Service principal
// with InternalServerError, so Validate rejects any other kind.
func otherPrincipal(policy string) string {
	var doc map[string]any
	if json.Unmarshal([]byte(policy), &doc) != nil {
		return ""
	}
	statements, _ := doc["Statement"].([]any)
	if statement, ok := doc["Statement"].(map[string]any); ok {
		statements = []any{statement}
	}
	for _, s := range statements {
		statement, _ := s.(map[string]any)
		principal, _ := statement["Principal"].(map[string]any)
		for _, kind := range slices.Sorted(maps.Keys(principal)) {
			if kind != "AWS" {
				return kind
			}
		}
	}
	return ""
}

// compact returns policy without the whitespace between JSON tokens, or policy itself when it isn't JSON. Network
// Firewall rejects a policy with a line break, so a policy a template writes over several lines is sent on one.
func compact(policy string) string {
	var b bytes.Buffer
	if json.Compact(&b, []byte(policy)) != nil {
		return policy
	}
	return b.String()
}

// Read returns the policy, or ErrNotFound when the resource has no policy, or Network Firewall has no such resource.
// Network Firewall answers both with ResourceNotFoundException, and never returns an empty policy.
func (h *ResourcePolicy) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	if err := resourceIn(identifier, region); err != nil {
		return nil, err
	}
	out, err := h.api.DescribeResourcePolicy(ctx, &networkfirewall.DescribeResourcePolicyInput{ResourceArn: aws.String(identifier)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFound)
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
	_, err := h.api.PutResourcePolicy(ctx, &networkfirewall.PutResourcePolicyInput{ResourceArn: aws.String(identifier), Policy: aws.String(compact(policy))}, inRegion(region))
	if err != nil {
		return awsapi.Rejected(err)
	}
	// Progress only checks that Network Firewall has a policy, so the change checks that a read shows its value.
	// Without that, a deploy right after could read the earlier policy and send the same one again.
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
	return identifier, h.put(ctx, request.Region, identifier, request.Properties)
}

// Update puts the template's policy, which replaces the one Network Firewall has, and waits until a read shows it.
func (h *ResourcePolicy) Update(ctx context.Context, request native.UpdateRequest) error {
	return h.put(ctx, request.Region, request.Identifier, request.Desired)
}

// Delete deletes the policy. It returns ErrNotFound when the resource has no policy, or Network Firewall has no such
// resource, which it answers alike.
func (h *ResourcePolicy) Delete(ctx context.Context, region string, identifier string) error {
	if err := resourceIn(identifier, region); err != nil {
		return err
	}
	_, err := h.api.DeleteResourcePolicy(ctx, &networkfirewall.DeleteResourcePolicyInput{ResourceArn: aws.String(identifier)}, inRegion(region))
	return awsapi.Rejected(awsapi.NotFound(err, notFound))
}

// List fails, because policies can't be listed without reading every resource that can have one.
func (h *ResourcePolicy) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", resourcePolicyType)
}

// Progress reports a create as done once a read finds the policy, reading once, so UCP reads again while Network
// Firewall may not show a new one yet (native.Options.CreateVisibility). An update is done, because it waited until a
// read showed it, and a delete is done, with ErrNotFound, once a read no longer finds the policy.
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

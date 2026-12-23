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

package networkfirewall

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/networkfirewall"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// region and policyAccount are the fake's region and account, missingPrefix starts the name of a resource Network
	// Firewall doesn't have, and noAccount is an account AWS doesn't have, which live calls rejected as a principal.
	region        = "us-west-2"
	policyAccount = "123456789012"
	missingPrefix = "missing"
	noAccount     = "111122223333"

	// policyStaleReads is how many reads after a change still return the earlier policy.
	policyStaleReads = 2

	// maxPolicyLength is the longest policy Network Firewall takes, which a live call confirmed.
	maxPolicyLength = 395000

	invalidRequest = "InvalidRequestException"
	invalidPolicy  = "InvalidResourcePolicyException"
	validation     = "ValidationException"

	// maxResourceArn is the longest ResourceArn the API reference allows.
	maxResourceArn = 256
	accessDenied   = "AccessDeniedException"
	internalError  = "InternalServerError"

	// ramMismatch is Network Firewall's message for a policy that doesn't match a RAM managed permission, and for a
	// put while another change to the policy is in flight.
	ramMismatch = "The supplied policy does not match RAM managed permissions."
)

// sharedActions are the actions a policy can share, by resource type, as live calls took them: the actions of the
// type's default AWS RAM managed permission. Any other action, a wildcard, or one listed twice gets
// InvalidResourcePolicyException. Network Firewall compares them without case.
var sharedActions = map[string][]string{
	"stateless-rulegroup":   {"network-firewall:CreateFirewallPolicy", "network-firewall:UpdateFirewallPolicy", "network-firewall:ListRuleGroups"},
	"stateful-rulegroup":    {"network-firewall:CreateFirewallPolicy", "network-firewall:UpdateFirewallPolicy", "network-firewall:ListRuleGroups", "network-firewall:DescribeRuleGroupMetadata"},
	"firewall-rulegroup":    {"network-firewall:CreateFirewallPolicyV2", "network-firewall:UpdateFirewallPolicyV2", "network-firewall:ListRuleGroups", "network-firewall:DescribeRuleGroupMetadata"},
	"ips-rulegroup":         {"network-firewall:CreateFirewallPolicyV2", "network-firewall:UpdateFirewallPolicyV2", "network-firewall:ListRuleGroups", "network-firewall:DescribeRuleGroupMetadata"},
	"firewall-policy":       {"network-firewall:AssociateFirewallPolicy", "network-firewall:ListFirewallPolicies"},
	"firewall-policy-v2":    {"network-firewall:AssociateFirewallPolicy", "network-firewall:ListFirewallPoliciesV2"},
	"firewall":              {"network-firewall:CreateVpcEndpointAssociation", "network-firewall:DescribeFirewallMetadata", "network-firewall:ListFirewalls"},
	"container-association": {"network-firewall:DescribeContainerAssociation", "network-firewall:ListContainerAssociations"},
}

// otherKinds are resource types whose ARNs Network Firewall takes, but whose policy it doesn't share. The fake has
// none of them.
var otherKinds = []string{"tls-configuration", "vpc-endpoint-association", "proxy", "proxy-configuration", "proxy-rule-group"}

// accountPrincipal matches an AWS principal Network Firewall takes: an account ID or the account's root ARN.
var accountPrincipal = regexp.MustCompile(`^([0-9]{12}|arn:aws[a-z-]*:iam::[0-9]{12}:root)$`)

// policyFake is an in-memory Network Firewall API for resource policies. It keeps each policy in an awsfake store, in
// the type's property format, so the suite's Cloud Control sees the same resources. Every resource of a shared kind in
// the fake's account and region exists, except those whose name starts with missingPrefix. It follows the rules
// resourcePolicyAPI records, and, as Network Firewall may, returns the earlier policy for policyStaleReads reads after
// a change.
type policyFake struct {
	store  *awsfake.CloudControl
	failer nativetest.Failer

	mu    sync.Mutex
	calls []string
	stale map[string]*staleRead

	// changing maps a resource's ARN to the policy, as stored, that a change outside Radius is still putting.
	changing map[string]string

	// errs maps a method name to an error the call returns instead of acting.
	errs map[string]error
}

// staleRead is what reads of a policy return for a while after a change: before, or "" for none, for reads more
// reads, while AWS has after.
type staleRead struct {
	before string
	after  string
	reads  int
}

var _ PolicyAPI = (*policyFake)(nil)

func newPolicyFake(store *awsfake.CloudControl) *policyFake {
	return &policyFake{store: store, stale: map[string]*staleRead{}, changing: map[string]string{}, errs: map[string]error{}}
}

// apiError returns Network Firewall's error with code and status.
func apiError(code string, message string, status int, fault smithy.ErrorFault) error {
	return &smithy.OperationError{
		ServiceID:     "Network Firewall",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: fault},
		},
	}
}

// policyError returns Network Firewall's client error with code, which it answers with HTTP status 400.
func policyError(code string, message string) error {
	return apiError(code, message, http.StatusBadRequest, smithy.FaultClient)
}

// begin records the call, and fails it when the handler didn't set the region.
func (f *policyFake) begin(name string, opts []func(*networkfirewall.Options)) error {
	f.calls = append(f.calls, name)
	o := networkfirewall.Options{}
	for _, opt := range opts {
		opt(&o)
	}
	if o.Region == "" {
		return errors.New(name + " was called without a region")
	}
	return f.errs[name]
}

// parent returns the resource type of the ARN, such as stateless-rulegroup, and an error when Network Firewall
// doesn't take it or has no such resource. put is true for PutResourcePolicy, which Network Firewall answers with
// InternalServerError for a resource in another region, while it answers a read or delete with
// ResourceNotFoundException.
func parent(resourceArn string, put bool) (string, error) {
	if len(resourceArn) > maxResourceArn {
		return "", policyError(validation, "1 validation error detected: Value at 'resourceArn' failed to satisfy constraint: Member must have length less than or equal to 256")
	}
	parsed, err := arn.Parse(resourceArn)
	kind, name, _ := strings.Cut(parsed.Resource, "/")
	_, shared := sharedActions[kind]
	if err != nil || parsed.Service != "network-firewall" || !shared && !slices.Contains(otherKinds, kind) || name == "" || strings.Contains(name, "/") {
		return "", policyError(invalidRequest, "Resource ARN has an invalid format.")
	}
	switch {
	case parsed.AccountID != policyAccount:
		return "", policyError(accessDenied, "User is not authorized to perform this action on resource "+resourceArn+" because no resource-based policy allows it")
	case parsed.Region != region && put:
		return "", apiError(internalError, "Internal failure", http.StatusInternalServerError, smithy.FaultServer)
	case parsed.Region != region || !shared || strings.HasPrefix(name, missingPrefix):
		return "", policyError(notFound, "No object with the provided name or resource identifier was found")
	}
	return kind, nil
}

// read returns the policy of the resource as a read sees it, or "" when it has none.
func (f *policyFake) read(resourceArn string) string {
	current, _ := f.store.Read(resourcePolicyType, resourceArn)
	policy, _ := current["Policy"].(string)
	if s := f.stale[resourceArn]; s != nil {
		if s.reads > 0 && policy == s.after {
			s.reads--
			return s.before
		}
		delete(f.stale, resourceArn)
	}
	return policy
}

// write sets the policy of the resource, or removes it when policy is "". Reads return the earlier policy for
// policyStaleReads reads.
func (f *policyFake) write(resourceArn string, policy string) {
	before, _ := f.store.Read(resourcePolicyType, resourceArn)
	if policy == "" {
		f.store.Remove(resourcePolicyType, resourceArn)
	} else {
		f.store.Put(resourcePolicyType, resourceArn, map[string]any{"ResourceArn": resourceArn, "Policy": policy})
	}
	earlier, _ := before["Policy"].(string)
	f.stale[resourceArn] = &staleRead{before: earlier, after: policy, reads: policyStaleReads}
}

func (f *policyFake) PutResourcePolicy(ctx context.Context, in *networkfirewall.PutResourcePolicyInput, opts ...func(*networkfirewall.Options)) (*networkfirewall.PutResourcePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("PutResourcePolicy", opts); err != nil {
		return nil, err
	}
	resourceArn, policy := aws.ToString(in.ResourceArn), aws.ToString(in.Policy)
	// Network Firewall's pattern for a policy is .*\S.*, which no line break matches.
	if len(policy) > maxPolicyLength || strings.TrimSpace(policy) == "" || strings.ContainsAny(policy, "\r\n") {
		return nil, policyError(validation, "1 validation error detected: Value at 'policy' failed to satisfy constraint")
	}
	kind, err := parent(resourceArn, true)
	if err != nil {
		return nil, err
	}
	stored, err := storedResourcePolicy(resourceArn, kind, policy)
	if err != nil {
		return nil, err
	}
	// A put of another policy than the one a change still in flight puts gets the same error as a policy that
	// doesn't match RAM's managed permissions.
	if other, ok := f.changing[resourceArn]; ok && other != stored {
		return nil, policyError(invalidPolicy, ramMismatch)
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	f.write(resourceArn, stored)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &networkfirewall.PutResourcePolicyOutput{}, nil
}

func (f *policyFake) DescribeResourcePolicy(ctx context.Context, in *networkfirewall.DescribeResourcePolicyInput, opts ...func(*networkfirewall.Options)) (*networkfirewall.DescribeResourcePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeResourcePolicy", opts); err != nil {
		return nil, err
	}
	resourceArn := aws.ToString(in.ResourceArn)
	if _, err := parent(resourceArn, false); err != nil {
		return nil, err
	}
	policy := f.read(resourceArn)
	if policy == "" {
		return nil, policyError(notFound, "No object with the provided name or resource identifier was found")
	}
	return &networkfirewall.DescribeResourcePolicyOutput{Policy: aws.String(policy)}, nil
}

func (f *policyFake) DeleteResourcePolicy(ctx context.Context, in *networkfirewall.DeleteResourcePolicyInput, opts ...func(*networkfirewall.Options)) (*networkfirewall.DeleteResourcePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteResourcePolicy", opts); err != nil {
		return nil, err
	}
	resourceArn := aws.ToString(in.ResourceArn)
	if _, err := parent(resourceArn, false); err != nil {
		return nil, err
	}
	if _, ok := f.store.Read(resourcePolicyType, resourceArn); !ok {
		return nil, policyError(notFound, "No object with the provided name or resource identifier was found")
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	f.write(resourceArn, "")
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &networkfirewall.DeleteResourcePolicyOutput{}, nil
}

// storedResourcePolicy returns policy as Network Firewall stores it for the resource of kind, or Network Firewall's
// error for a policy it doesn't take. A policy that isn't a JSON object with at least one statement, or has a Version
// other than 2008-10-17 or 2012-10-17, is an invalid document. A principal that isn't an existing account, or is a
// canonical user, is invalid, and a Service principal gets InternalServerError. A statement that doesn't allow, uses
// NotAction, whose resource isn't the resource, whose principal is "*" (with or without a condition), or whose
// actions aren't distinct actions kind shares, doesn't match RAM's managed permissions. Network Firewall stores an
// account ID in a principal as the account's root ARN, a list of one value as the value, a statement object as a list of
// it, without whitespace, and with Version 2008-10-17 when the policy has none. It kept the order of two principals in a live read, but docs
// don't say it does, so the fake reverses them.
func storedResourcePolicy(resourceArn string, kind string, policy string) (string, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(policy), &doc); err != nil || doc == nil {
		return "", policyError(invalidRequest, "Invalid policy document.")
	}
	statements, _ := doc["Statement"].([]any)
	if s, ok := doc["Statement"].(map[string]any); ok {
		statements = []any{s}
	}
	if len(statements) == 0 {
		return "", policyError(invalidRequest, "Invalid policy document.")
	}
	doc["Statement"] = statements
	switch doc["Version"] {
	case nil:
		doc["Version"] = defaultPolicyVersion
	case "2008-10-17", "2012-10-17":
	default:
		return "", policyError(invalidRequest, "Invalid policy document.")
	}
	for _, s := range statements {
		statement, _ := s.(map[string]any)
		if statement == nil {
			return "", policyError(invalidRequest, "Invalid policy document.")
		}
		principal, _ := statement["Principal"].(map[string]any)
		for key := range principal {
			switch key {
			case "AWS":
			case "Service":
				return "", apiError(internalError, "Internal failure", http.StatusInternalServerError, smithy.FaultServer)
			case "CanonicalUser":
				return "", policyError(invalidRequest, "Invalid principal.")
			default:
				return "", policyError(invalidPolicy, ramMismatch)
			}
		}
		ids := values(principal["AWS"])
		if principal == nil || len(ids) == 0 || slices.Contains(ids, "*") || statement["Effect"] != "Allow" || statement["NotAction"] != nil {
			return "", policyError(invalidPolicy, ramMismatch)
		}
		for _, id := range ids {
			if !accountPrincipal.MatchString(id) || strings.Contains(id, noAccount) {
				return "", policyError(invalidRequest, "Invalid principal.")
			}
		}
		resources := values(statement["Resource"])
		if len(resources) == 0 || slices.ContainsFunc(resources, func(r string) bool { return r != resourceArn }) {
			return "", policyError(invalidPolicy, ramMismatch)
		}
		actions := values(statement["Action"])
		seen := map[string]bool{}
		for _, action := range actions {
			lower := strings.ToLower(action)
			if seen[lower] || !slices.ContainsFunc(sharedActions[kind], func(a string) bool { return strings.EqualFold(a, action) }) {
				return "", policyError(invalidPolicy, ramMismatch)
			}
			seen[lower] = true
		}
		if len(actions) == 0 {
			return "", policyError(invalidPolicy, ramMismatch)
		}
		arns := []any{}
		for _, id := range slices.Backward(ids) {
			if len(id) == 12 {
				id = "arn:aws:iam::" + id + ":root"
			}
			arns = append(arns, id)
		}
		principal["AWS"] = single(arns)
		for _, key := range []string{"Action", "Resource"} {
			statement[key] = single(statement[key])
		}
	}
	// AWS stores a boolean or number, such as true in a Condition, as a string.
	b, _ := json.Marshal(nativetest.QuotedScalars(doc))
	return string(b), nil
}

// values returns v, a string or a list of strings, as a list.
func values(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		out := []string{}
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// single returns a list of one value as the value, and v otherwise.
func single(v any) any {
	if list, ok := v.([]any); ok && len(list) == 1 {
		return list[0]
	}
	return v
}

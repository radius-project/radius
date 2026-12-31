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
	"errors"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/networkfirewall"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

func policyProps(resourceArn string, policy string) map[string]any {
	return map[string]any{"ResourceArn": resourceArn, "Policy": policy}
}

// newPolicyHandler returns a handler that doesn't wait between reads, and its fake.
func newPolicyHandler(store *awsfake.CloudControl) (*ResourcePolicy, *policyFake) {
	api := newPolicyFake(store)
	h := NewResourcePolicy(api)
	h.wait = func(context.Context, time.Duration) {}
	return h, api
}

// requirePolicyFailure requires err to be a native.Failure with outcome and clientError, and returns its message.
func requirePolicyFailure(t *testing.T, err error, outcome native.Outcome, clientError bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, clientError, failure.ClientError, failure.Message)
	return failure.Message
}

func Test_Suite_ResourcePolicy(t *testing.T) {
	schema, err := os.ReadFile("../../../../../aws/schemas/handwritten/aws-networkfirewall-resourcepolicy.json")
	require.NoError(t, err)
	otherRuleGroup := "arn:aws:network-firewall:" + region + ":" + policyAccount + ":stateful-rulegroup/other"
	nativetest.Run(t, nativetest.Suite{
		TypeName:    resourcePolicyType,
		Schema:      string(schema),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			h, _ := newPolicyHandler(store)
			return h
		},
		IdentifierProperty: "ResourceArn",
		Properties:         policyProps(testRuleGroup, ruleGroupPolicy),
		Identifier:         testRuleGroup,
		Changed:            policyProps(testRuleGroup, sharingPolicy(testRuleGroup, "network-firewall:ListRuleGroups")),
		CreateOnlyChange:   policyProps(otherRuleGroup, sharingPolicy(otherRuleGroup, "network-firewall:DescribeRuleGroupMetadata")),
		// The policy as a template may write it: with whitespace, the account ID for its root ARN, the actions in
		// another order, keys in another order, and the statement as an object.
		OtherForm: map[string]any{"Policy": `{
  "Version": "2012-10-17",
  "Statement": {"Resource": "` + testRuleGroup + `", "Principal": {"AWS": ["` + sharedAccount + `"]}, "Effect": "Allow",
    "Action": ["network-firewall:ListRuleGroups", "network-firewall:UpdateFirewallPolicy", "network-firewall:CreateFirewallPolicy"]}
}`},
		Invalid: []map[string]any{
			policyProps("arn:aws:network-firewall:"+region+":"+policyAccount+":tls-configuration/app", ruleGroupPolicy),
			policyProps("arn:aws:network-firewall:"+region+":"+policyAccount+":stateless-rulegroup/app_1", ruleGroupPolicy),
			policyProps("app", ruleGroupPolicy),
			policyProps(testRuleGroup, `{"Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"network-firewall:ListRuleGroups","Resource":"`+testRuleGroup+`"}]}`),
		},
		EmptyRejected: []string{"ResourceArn", "Policy"},
		API:           resourcePolicyAPI,
	})
}

func Test_ResourcePolicy_Equivalent(t *testing.T) {
	equivalent := NewResourcePolicy(nil).Options().Equivalent
	template := `{"Statement":[{"Effect":"Allow","Principal":{"AWS":["` + sharedAccount + `","210987654321"]},"Action":["network-firewall:ListRuleGroups"],"Resource":"` + testRuleGroup + `"}]}`
	stored := `{"Version":"2008-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["arn:aws:iam::210987654321:root","arn:aws:iam::` + sharedAccount + `:root"]},"Action":"network-firewall:ListRuleGroups","Resource":"` + testRuleGroup + `"}]}`
	require.True(t, equivalent("Policy", template, stored), "Network Firewall's form, with its default Version and the principals in another order")
	require.False(t, equivalent("Policy", sharingPolicy(testRuleGroup, "network-firewall:CreateFirewallPolicy"), stored))
	require.False(t, equivalent("ResourceArn", stored, stored))
}

// Test_ResourcePolicy_OtherRegion checks that an ARN of another region is rejected before any call, because Network
// Firewall answers a put of it with InternalServerError.
func Test_ResourcePolicy_OtherRegion(t *testing.T) {
	h, api := newPolicyHandler(awsfake.NewCloudControl())
	other := "arn:aws:network-firewall:us-east-1:" + policyAccount + ":stateless-rulegroup/app"
	_, err := h.Read(t.Context(), region, other)
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "names a resource in us-east-1, but the deployment is in "+region)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(other, sharingPolicy(other, "network-firewall:ListRuleGroups"))})
	_ = requirePolicyFailure(t, err, native.OutcomeRejected, true)
	_ = requirePolicyFailure(t, h.Delete(t.Context(), region, other), native.OutcomeRejected, true)
	_, err = h.Read(t.Context(), region, "app")
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), `ResourceArn "app" of an AWS::NetworkFirewall::ResourcePolicy must be an ARN`)
	_, err = h.Identifier(map[string]any{"ResourceArn": "arn:aws:s3:::app"})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), `ResourceArn "arn:aws:s3:::app" of an AWS::NetworkFirewall::ResourcePolicy must be the ARN`)
	require.Empty(t, api.calls)
}

// Test_ResourcePolicy_OnlyAccounts checks that Validate rejects a policy with a principal that isn't AWS, because
// Network Firewall answers a Service principal with InternalServerError, and leaves a policy that isn't JSON for AWS
// to reject.
func Test_ResourcePolicy_OnlyAccounts(t *testing.T) {
	h := NewResourcePolicy(nil)
	service := `{"Statement":{"Effect":"Allow","Principal":{"AWS":"` + sharedAccount + `","Service":"ec2.amazonaws.com"},"Action":"network-firewall:ListRuleGroups","Resource":"` + testRuleGroup + `"}}`
	require.Contains(t, requirePolicyFailure(t, h.Validate(policyProps(testRuleGroup, service)), native.OutcomeRejected, true), "has a Service principal")
	require.NoError(t, h.Validate(policyProps(testRuleGroup, "not json")))
	require.NoError(t, h.Validate(policyProps(testRuleGroup, ruleGroupPolicy)))
	_ = requirePolicyFailure(t, h.Validate(policyProps("app", ruleGroupPolicy)), native.OutcomeRejected, true)
}

// Test_ResourcePolicy_LineBreaks checks that a policy a template writes over several lines is sent on one line,
// because Network Firewall rejects a policy with a line break.
func Test_ResourcePolicy_LineBreaks(t *testing.T) {
	store := awsfake.NewCloudControl()
	h, _ := newPolicyHandler(store)
	template := "{\r\n  \"Statement\": [{\"Effect\": \"Allow\", \"Principal\": {\"AWS\": \"" + sharedAccount + "\"},\n" +
		"    \"Action\": \"network-firewall:ListRuleGroups\", \"Resource\": \"" + testRuleGroup + "\"}]\n}\n"
	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testRuleGroup, template)})
	require.NoError(t, err)
	stored, _ := store.Read(resourcePolicyType, testRuleGroup)
	require.True(t, h.Options().Equivalent("Policy", template, stored["Policy"]))
}

// Test_ResourcePolicy_Missing checks how the handler reports a rule group Network Firewall doesn't have, or one with no
// policy: a read and a delete find nothing, and a create is a request AWS rejected.
func Test_ResourcePolicy_Missing(t *testing.T) {
	h, _ := newPolicyHandler(awsfake.NewCloudControl())
	for _, resourceArn := range []string{missingRuleGroup, testRuleGroup} {
		_, err := h.Read(t.Context(), region, resourceArn)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.ErrorIs(t, h.Delete(t.Context(), region, resourceArn), native.ErrNotFound)
	}
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(missingRuleGroup, sharingPolicy(missingRuleGroup, "network-firewall:ListRuleGroups"))})
	require.Equal(t, missingRuleGroup, id)
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), notFound)
}

// Test_ResourcePolicy_ChangeInFlight checks that a put while a change to the policy from outside Radius is in flight,
// which Network Firewall answers as a policy that doesn't match RAM's managed permissions, is a request AWS rejected,
// and that the policy is unchanged.
func Test_ResourcePolicy_ChangeInFlight(t *testing.T) {
	store := awsfake.NewCloudControl()
	h, api := newPolicyHandler(store)
	stored, err := storedResourcePolicy(testRuleGroup, "stateless-rulegroup", ruleGroupPolicy)
	require.NoError(t, err)
	api.changing[testRuleGroup] = stored
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testRuleGroup, sharingPolicy(testRuleGroup, "network-firewall:ListRuleGroups"))})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), ramMismatch)
	_, ok := store.Read(resourcePolicyType, testRuleGroup)
	require.False(t, ok)
}

// Test_ResourcePolicy_ReadsUntilShown checks that a change reads until a read shows it, so the next deploy never
// reads the earlier policy, and that a change no read shows fails with an unknown outcome.
func Test_ResourcePolicy_ReadsUntilShown(t *testing.T) {
	store := awsfake.NewCloudControl()
	h, api := newPolicyHandler(store)
	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testRuleGroup, ruleGroupPolicy)})
	require.NoError(t, err)
	require.Equal(t, []string{"PutResourcePolicy", "DescribeResourcePolicy", "DescribeResourcePolicy", "DescribeResourcePolicy"}, api.calls, "two stale reads, then the policy")

	changed := sharingPolicy(testRuleGroup, "network-firewall:CreateFirewallPolicy")
	api.stale = map[string]*staleRead{}
	h.api = &alwaysStale{policyFake: api}
	err = h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: testRuleGroup, Desired: policyProps(testRuleGroup, changed)})
	require.Contains(t, requirePolicyFailure(t, err, native.OutcomeUnknown, false), "no read showed it")
}

// alwaysStale reads the policy Network Firewall had before the fake's last change.
type alwaysStale struct {
	*policyFake
}

func (a *alwaysStale) DescribeResourcePolicy(ctx context.Context, in *networkfirewall.DescribeResourcePolicyInput, opts ...func(*networkfirewall.Options)) (*networkfirewall.DescribeResourcePolicyOutput, error) {
	a.policyFake.mu.Lock()
	for _, s := range a.stale {
		s.reads = policyStaleReads
	}
	a.policyFake.mu.Unlock()
	return a.policyFake.DescribeResourcePolicy(ctx, in, opts...)
}

// Test_ResourcePolicy_PutKeepsIdentifier checks that a put whose answer UCP didn't get keeps the identifier, because
// Network Firewall may have set the policy, and that a throttled put applied nothing.
func Test_ResourcePolicy_PutKeepsIdentifier(t *testing.T) {
	h, api := newPolicyHandler(awsfake.NewCloudControl())
	api.errs["PutResourcePolicy"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testRuleGroup, ruleGroupPolicy)})
	require.Equal(t, testRuleGroup, id)
	require.False(t, errors.As(err, new(*native.Failure)), "the outcome is unknown: %v", err)

	api.errs["PutResourcePolicy"] = &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
	err = h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: testRuleGroup, Desired: policyProps(testRuleGroup, ruleGroupPolicy)})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

func Test_ResourcePolicy_CantList(t *testing.T) {
	h := NewResourcePolicy(nil)
	require.Equal(t, native.ListNone, h.Options().List)
	_, err := h.List(t.Context(), region)
	require.ErrorContains(t, err, resourcePolicyType)
}

// Test_ResourcePolicy_UnquotedCondition checks a policy whose Condition has an unquoted boolean and number, which
// Network Firewall stores as strings: the put's read shows it, so the create succeeds, and the stored form is
// unchanged.
func Test_ResourcePolicy_UnquotedCondition(t *testing.T) {
	h, _ := newPolicyHandler(awsfake.NewCloudControl())
	policy := nativetest.WithUnquotedCondition(sharingPolicy(testRuleGroup, "network-firewall:ListRuleGroups"))
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: policyProps(testRuleGroup, policy)})
	require.NoError(t, err)
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Contains(t, got["Policy"], `"aws:SecureTransport":"true"`)
	require.True(t, h.Options().Equivalent("Policy", policy, got["Policy"]))
}

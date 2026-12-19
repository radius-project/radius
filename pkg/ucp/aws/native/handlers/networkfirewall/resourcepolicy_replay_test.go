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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/networkfirewall"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// policyRuleGroupInput names a stateless rule group with no policy, policyFirewallPolicyInput a firewall policy
	// with no policy, and otherAccountInput the account the policies share them with.
	policyRuleGroupInput      = "RADIUS_REC_NFW_RULE_GROUP"
	policyFirewallPolicyInput = "RADIUS_REC_NFW_FIREWALL_POLICY"
	otherAccountInput         = "RADIUS_REC_OTHER_ACCOUNT"
)

// replayPolicy returns the session for the cassette file, a handler that uses its AWS config, and the ID of the
// account the policies share with, which the cassette holds as awsreplay.OtherAccount.
func replayPolicy(t *testing.T, file string) (*awsreplay.Session, *ResourcePolicy, string) {
	s := awsreplay.New(t, file)
	other := s.Input(otherAccountInput)
	s.ScrubAccount(other)
	h := NewResourcePolicy(networkfirewall.NewFromConfig(s.Config(t.Context())))
	h.wait = func(_ context.Context, d time.Duration) { s.Wait(d) }
	return s, h, other
}

// Test_Replay_ResourcePolicy shares a stateless rule group with another account, written as a template would write
// it, changes the actions it shares, and deletes the policy, against AWS's responses. Network Firewall returns the
// policy in its own form, which the handler counts as the template's.
func Test_Replay_ResourcePolicy(t *testing.T) {
	s, h, other := replayPolicy(t, "testdata/resourcepolicy.json")
	ruleGroup := s.Input(policyRuleGroupInput)
	template := `{
  "Statement": {"Effect": "Allow", "Principal": {"AWS": ["` + other + `"]}, "Action": ["network-firewall:ListRuleGroups", "network-firewall:CreateFirewallPolicy"], "Resource": "` + ruleGroup + `"}
}`
	stored := `{"Version":"2008-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + other + `:root"},` +
		`"Action":["network-firewall:ListRuleGroups","network-firewall:CreateFirewallPolicy"],"Resource":"` + ruleGroup + `"}]}`
	updated := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + other + `:root"},` +
		`"Action":["network-firewall:ListRuleGroups","network-firewall:CreateFirewallPolicy","network-firewall:UpdateFirewallPolicy"],"Resource":"` + ruleGroup + `"}]}`
	nativetest.Lifecycle{
		Handler:    h,
		Session:    s,
		Properties: policyProps(ruleGroup, template),
		Want:       policyProps(ruleGroup, stored),
		Update:     policyProps(ruleGroup, updated),
		Poll:       time.Second,
	}.Run(t)
	require.True(t, h.Options().Equivalent("Policy", template, stored), "Network Firewall's form of the policy is the template's")
}

// Test_Replay_ResourcePolicyErrors checks how the handler reports Network Firewall's answers, recorded from real
// calls: a read and a delete of a firewall policy with no policy, a rule group Network Firewall doesn't have, a policy
// it can't parse, an action a firewall policy can't share, and an account AWS doesn't have. Each change is a request
// AWS rejected and applied none of, and a read or delete of something Network Firewall doesn't have means AWS has no
// such policy.
func Test_Replay_ResourcePolicyErrors(t *testing.T) {
	s, h, other := replayPolicy(t, "testdata/resourcepolicyerrors.json")
	firewallPolicy, ruleGroup := s.Input(policyFirewallPolicyInput), s.Input(policyRuleGroupInput)
	missing := ruleGroup + "-missing"
	ctx := t.Context()
	region := awsreplay.Region
	share := func(resourceArn string, principal string, action string) map[string]any {
		return policyProps(resourceArn, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"`+principal+`"},"Action":"`+action+`","Resource":"`+resourceArn+`"}]}`)
	}

	// in runs call with only the permissions the schema lists for op, when recording.
	in := func(op string, call func()) {
		defer s.Scope(resourcePolicyType, op)()
		call()
	}

	in("read", func() {
		_, err := h.Read(ctx, region, firewallPolicy)
		require.ErrorIs(t, err, native.ErrNotFound, "a firewall policy with no policy")
		_, err = h.Read(ctx, region, missing)
		require.ErrorIs(t, err, native.ErrNotFound, "a rule group Network Firewall doesn't have")
	})
	in("delete", func() {
		require.ErrorIs(t, h.Delete(ctx, region, firewallPolicy), native.ErrNotFound, "a firewall policy with no policy")
		require.ErrorIs(t, h.Delete(ctx, region, missing), native.ErrNotFound)
	})
	in("create", func() {
		_, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: share(missing, other, "network-firewall:ListRuleGroups")})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), notFound)
		_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: policyProps(firewallPolicy, "not json")})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "Invalid policy document")
		_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: share(firewallPolicy, other, "network-firewall:ListRuleGroups")})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), ramMismatch)
		_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: share(firewallPolicy, noAccount, "network-firewall:ListFirewallPolicies")})
		require.Contains(t, requirePolicyFailure(t, err, native.OutcomeRejected, true), "Invalid principal")
	})
}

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
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/networkfirewall"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	networkFirewallReference = "https://docs.aws.amazon.com/network-firewall/latest/APIReference/API_"

	// sharingGuide is the guide's page on sharing Network Firewall resources, and ramPermissions the RAM guide's page
	// on managed permissions, which list the actions a policy can share.
	sharingGuide   = "https://docs.aws.amazon.com/network-firewall/latest/developerguide/sharing.html"
	ramPermissions = "https://docs.aws.amazon.com/ram/latest/userguide/security-ram-permissions.html"

	// sharedAccount is the account the test policies share with.
	sharedAccount = "444455556666"

	// testRuleGroup and testFirewallPolicy are resources the fake has, and missingRuleGroup one it doesn't.
	testRuleGroup      = "arn:aws:network-firewall:" + region + ":" + policyAccount + ":stateless-rulegroup/app"
	testFirewallPolicy = "arn:aws:network-firewall:" + region + ":" + policyAccount + ":firewall-policy/app"
	missingRuleGroup   = "arn:aws:network-firewall:" + region + ":" + policyAccount + ":stateless-rulegroup/" + missingPrefix + "-app"

	// policyLiveNote is what the record of each call says about what the API reference leaves out.
	policyLiveNote = "Live calls got ResourceNotFoundException for a resource Network Firewall doesn't have, for an ARN " +
		"of a kind it knows but doesn't share, such as tls-configuration, and for a resource of another region on a read " +
		"or delete; InvalidRequestException (\"Resource ARN has an invalid format.\") for an ARN of another service or an " +
		"unknown kind; and AccessDeniedException for an ARN of another account. testdata/resourcepolicyerrors.json has " +
		"AWS's recorded answers. The page doesn't say when a change shows in a read; live reads showed it at once, but " +
		"the fake returns the earlier policy for two reads after a change, and the handler reads until a read shows it. "
)

// sharingPolicy returns a policy that shares resourceArn with sharedAccount, with actions, in the form Network
// Firewall stores it.
func sharingPolicy(resourceArn string, actions ...string) string {
	var action any = actions
	if len(actions) == 1 {
		action = actions[0]
	}
	b, _ := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect":    "Allow",
			"Principal": map[string]any{"AWS": "arn:aws:iam::" + sharedAccount + ":root"},
			"Action":    action,
			"Resource":  resourceArn,
		}},
	})
	return string(b)
}

// ruleGroupPolicy is a policy that shares testRuleGroup with every action a stateless rule group shares.
var ruleGroupPolicy = sharingPolicy(testRuleGroup, sharedActions["stateless-rulegroup"]...)

func putPolicy(ctx context.Context, store *awsfake.CloudControl, resourceArn string, policy string) error {
	_, err := newPolicyFake(store).PutResourcePolicy(ctx, &networkfirewall.PutResourcePolicyInput{ResourceArn: aws.String(resourceArn), Policy: aws.String(policy)}, inRegion(region))
	return err
}

func getPolicy(ctx context.Context, store *awsfake.CloudControl, resourceArn string) (string, error) {
	out, err := newPolicyFake(store).DescribeResourcePolicy(ctx, &networkfirewall.DescribeResourcePolicyInput{ResourceArn: aws.String(resourceArn)}, inRegion(region))
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Policy), nil
}

func deletePolicy(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
	_, err := newPolicyFake(store).DeleteResourcePolicy(ctx, &networkfirewall.DeleteResourcePolicyInput{ResourceArn: aws.String(resourceArn)}, inRegion(region))
	return err
}

// editPolicy returns ruleGroupPolicy with its statement edited.
func editPolicy(edit func(statement map[string]any)) string {
	var doc map[string]any
	_ = json.Unmarshal([]byte(ruleGroupPolicy), &doc)
	edit(doc["Statement"].([]any)[0].(map[string]any))
	b, _ := json.Marshal(doc)
	return string(b)
}

// breakEach returns a Break that puts each policy on testRuleGroup, requiring all but the last to fail with code, and
// returns the last one's error.
func breakEach(code string, policies ...string) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		for _, policy := range policies[:len(policies)-1] {
			if err := putPolicy(ctx, store, testRuleGroup, policy); err == nil || !strings.Contains(err.Error(), code) {
				return fmt.Errorf("the fake took %s: %v", policy, err)
			}
		}
		return putPolicy(ctx, store, testRuleGroup, policies[len(policies)-1])
	}
}

// resourceRule is the rule every call shares: Network Firewall takes only an ARN of one of its resource types. call
// makes the call for an ARN.
func resourceRule(call func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error) nativetest.Rule {
	return nativetest.Rule{
		Rule: "resourceArn is the ARN of a Network Firewall resource",
		Break: func(ctx context.Context, store *awsfake.CloudControl) error {
			for _, resourceArn := range []string{"arn:aws:codebuild:" + region + ":" + policyAccount + ":project/app", "arn:aws:network-firewall:" + region + ":" + policyAccount + ":rulegroup/app"} {
				if err := call(ctx, store, resourceArn); err == nil || !strings.Contains(err.Error(), invalidRequest) {
					return fmt.Errorf("the fake took %s: %v", resourceArn, err)
				}
			}
			return call(ctx, store, "app")
		},
		Code: invalidRequest,
	}
}

// arnLengthRule is the rule every call shares: resourceArn has at most 256 characters. call makes the call for an
// ARN.
func arnLengthRule(call func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error) nativetest.Rule {
	return nativetest.Rule{
		Rule: "resourceArn has at most 256 characters",
		Break: func(ctx context.Context, store *awsfake.CloudControl) error {
			prefix := "arn:aws:network-firewall:" + region + ":" + policyAccount + ":stateless-rulegroup/"
			return call(ctx, store, prefix+strings.Repeat("a", maxResourceArn-len(prefix)+1))
		},
		Code: validation,
	}
}

// missingRule is the rule every call shares: the resource exists and is one whose policy Network Firewall shares.
func missingRule(call func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error) nativetest.Rule {
	return nativetest.Rule{
		Rule: "the resource exists, in the caller's region, and is a rule group, firewall policy, firewall, or container association",
		Break: func(ctx context.Context, store *awsfake.CloudControl) error {
			if err := call(ctx, store, "arn:aws:network-firewall:"+region+":"+policyAccount+":tls-configuration/app"); err == nil || !strings.Contains(err.Error(), notFound) {
				return fmt.Errorf("the fake took a TLS inspection configuration: %v", err)
			}
			return call(ctx, store, missingRuleGroup)
		},
		Code: notFound,
	}
}

// accountRule is the rule every call shares: the resource is in the caller's account.
func accountRule(call func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error) nativetest.Rule {
	return nativetest.Rule{
		Rule: "the resource is in the caller's account",
		Break: func(ctx context.Context, store *awsfake.CloudControl) error {
			return call(ctx, store, strings.Replace(testRuleGroup, policyAccount, sharedAccount, 1))
		},
		Code: accessDenied,
	}
}

// resourcePolicyAPI records the Network Firewall calls ResourcePolicy makes.
var resourcePolicyAPI = map[string]nativetest.Call{
	"PutResourcePolicy": {
		Doc: networkFirewallReference + "PutResourcePolicy.html",
		Rules: []nativetest.Rule{
			resourceRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return putPolicy(ctx, store, resourceArn, sharingPolicy(resourceArn, "network-firewall:ListRuleGroups"))
			}),
			arnLengthRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return putPolicy(ctx, store, resourceArn, sharingPolicy(resourceArn, "network-firewall:ListRuleGroups"))
			}),
			missingRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return putPolicy(ctx, store, resourceArn, sharingPolicy(resourceArn, "network-firewall:ListRuleGroups"))
			}),
			accountRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return putPolicy(ctx, store, resourceArn, sharingPolicy(resourceArn, "network-firewall:ListRuleGroups"))
			}),
			{
				Rule: "policy has 1 to 395000 characters, one that isn't whitespace, and no line break",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					longest := ruleGroupPolicy + strings.Repeat(" ", maxPolicyLength-len(ruleGroupPolicy))
					if err := putPolicy(ctx, store, testRuleGroup, longest); err != nil {
						return err
					}
					if err := putPolicy(ctx, store, testRuleGroup, longest+" "); err == nil {
						return errors.New("the fake took a policy longer than 395000 characters")
					}
					if err := putPolicy(ctx, store, testRuleGroup, "  "); err == nil {
						return errors.New("the fake took a policy of only whitespace")
					}
					return putPolicy(ctx, store, testRuleGroup, strings.Replace(ruleGroupPolicy, ",", ",\n", 1))
				},
				Code: validation,
			},
			{
				Rule: "policy is a JSON policy with at least one statement, and Version 2008-10-17 or 2012-10-17 when it has one",
				Break: breakEach(invalidRequest, "not json", "{}", `{"Version":"2012-10-17","Statement":[]}`,
					strings.Replace(ruleGroupPolicy, "2012-10-17", "2020-01-01", 1)),
				Code: invalidRequest,
			},
			{
				Rule: "every statement has the Allow effect and an Action, not a NotAction",
				Doc:  sharingGuide,
				Break: breakEach(invalidPolicy,
					editPolicy(func(statement map[string]any) { statement["NotAction"], statement["Action"] = statement["Action"], nil }),
					editPolicy(func(statement map[string]any) { statement["Effect"] = "Deny" })),
				Code: invalidPolicy,
			},
			{
				Rule: "every statement's resource is resourceArn",
				Break: breakEach(invalidPolicy,
					editPolicy(func(statement map[string]any) { statement["Resource"] = "*" }),
					editPolicy(func(statement map[string]any) { statement["Resource"] = testFirewallPolicy })),
				Code: invalidPolicy,
			},
			{
				Rule: "a policy shares only distinct actions of the resource type's default AWS RAM managed permission, such as network-firewall:CreateFirewallPolicy, network-firewall:UpdateFirewallPolicy, and network-firewall:ListRuleGroups for a stateless rule group, with no wildcards",
				Doc:  ramPermissions,
				Break: breakEach(invalidPolicy,
					sharingPolicy(testRuleGroup, "network-firewall:*"),
					sharingPolicy(testRuleGroup, "network-firewall:List*"),
					sharingPolicy(testRuleGroup, "network-firewall:DescribeRuleGroup"),
					sharingPolicy(testRuleGroup, "network-firewall:ListRuleGroups", "network-firewall:ListRuleGroups"),
					sharingPolicy(testRuleGroup, "network-firewall:ListFirewallPolicies")),
				Code: invalidPolicy,
			},
			{
				Rule: "a policy shares a firewall policy only with network-firewall:AssociateFirewallPolicy and network-firewall:ListFirewallPolicies",
				Doc:  ramPermissions,
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					if err := putPolicy(ctx, store, testFirewallPolicy, sharingPolicy(testFirewallPolicy, sharedActions["firewall-policy"]...)); err != nil {
						return err
					}
					return putPolicy(ctx, store, testFirewallPolicy, sharingPolicy(testFirewallPolicy, "network-firewall:ListRuleGroups"))
				},
				Code: invalidPolicy,
			},
			{
				Rule: "a statement's principal isn't \"*\", even with a condition",
				Break: breakEach(invalidPolicy,
					editPolicy(func(statement map[string]any) {
						statement["Principal"] = "*"
						statement["Condition"] = map[string]any{"StringEquals": map[string]any{"aws:PrincipalOrgID": "o-a1b2c3d4e5"}}
					}),
					editPolicy(func(statement map[string]any) { statement["Principal"] = map[string]any{"AWS": "*"} }),
					editPolicy(func(statement map[string]any) { statement["Principal"] = "*" })),
				Code: invalidPolicy,
			},
			{
				Rule: "every AWS principal is an existing account, as its ID or root ARN",
				Break: breakEach(invalidRequest,
					editPolicy(func(statement map[string]any) {
						statement["Principal"] = map[string]any{"AWS": "arn:aws:iam::" + sharedAccount + ":role/app"}
					}),
					editPolicy(func(statement map[string]any) { statement["Principal"] = map[string]any{"AWS": "12345"} }),
					editPolicy(func(statement map[string]any) {
						statement["Principal"] = map[string]any{"AWS": []any{sharedAccount, noAccount}}
					})),
				Code: invalidRequest,
			},
			{
				Rule: "a Service principal gets InternalServerError, which the handler never sends",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					err := putPolicy(ctx, store, testRuleGroup, editPolicy(func(statement map[string]any) {
						statement["Principal"] = map[string]any{"Service": "ec2.amazonaws.com"}
					}))
					var apiErr smithy.APIError
					if !errors.As(err, &apiErr) || apiErr.ErrorCode() != internalError || apiErr.ErrorFault() != smithy.FaultServer {
						return fmt.Errorf("got %v", err)
					}
					if kind := otherPrincipal(editPolicy(func(statement map[string]any) { statement["Principal"] = map[string]any{"Service": "x"} })); kind != "Service" {
						return fmt.Errorf("the handler would send a Service principal: %q", kind)
					}
					return nil
				},
			},
			{
				Rule: "a put of another policy while a change to the same policy is in flight gets the error of a policy that doesn't match RAM's managed permissions",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					f := newPolicyFake(store)
					stored, err := storedResourcePolicy(testRuleGroup, "stateless-rulegroup", ruleGroupPolicy)
					if err != nil {
						return err
					}
					f.changing[testRuleGroup] = stored
					put := func(policy string) error {
						_, err := f.PutResourcePolicy(ctx, &networkfirewall.PutResourcePolicyInput{ResourceArn: aws.String(testRuleGroup), Policy: aws.String(policy)}, inRegion(region))
						return err
					}
					if err := put(ruleGroupPolicy); err != nil {
						return fmt.Errorf("the fake rejected the policy the change in flight puts: %w", err)
					}
					return put(sharingPolicy(testRuleGroup, "network-firewall:ListRuleGroups"))
				},
				Code: invalidPolicy,
			},
			{
				Rule: "the call replaces the resource's policy, which a read then returns in Network Firewall's form",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					if err := putPolicy(ctx, store, testRuleGroup, ruleGroupPolicy); err != nil {
						return err
					}
					template := `{"Statement":{"Sid":"share","Effect":"Allow","Principal":{"AWS":["` + sharedAccount + `"]},"Action":["network-firewall:listrulegroups"],"Resource":["` + testRuleGroup + `"]}}`
					if err := putPolicy(ctx, store, testRuleGroup, template); err != nil {
						return err
					}
					stored, _ := store.Read(resourcePolicyType, testRuleGroup)
					want := `{"Statement":[{"Action":"network-firewall:listrulegroups","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + sharedAccount + `:root"},` +
						`"Resource":"` + testRuleGroup + `","Sid":"share"}],"Version":"2008-10-17"}`
					if stored["Policy"] != want {
						return fmt.Errorf("got %v", stored["Policy"])
					}
					return nil
				},
			},
		},
		Unclear: policyLiveNote + "The page lists the actions for a rule group, firewall policy, and firewall, but live calls " +
			"took exactly the distinct actions of the resource type's default AWS RAM managed permission (ram " +
			"get-permission), in any case and any subset, and rejected the actions of a non-default permission, such as " +
			"network-firewall:DescribeRuleGroup. It answers a wrong action, effect, resource, or \"*\" principal with " +
			"InvalidResourcePolicyException, but a malformed document or principal, or an account AWS doesn't have, with " +
			"InvalidRequestException, and a Service principal, or an ARN of another region, with InternalServerError. A put " +
			"of another policy while a change to the same policy was in flight got InvalidResourcePolicyException with the " +
			"same message as a policy that doesn't match, so the fake does the same for a change outside Radius. " +
			"The page gives the policy's pattern as .*\\S.*, which matches no line break, so a live put of a policy on " +
			"several lines got ValidationException; the handler sends a policy without the whitespace between its JSON " +
			"tokens. Network Firewall stores a policy in its own form, which the page doesn't describe: in live calls it " +
			"removed whitespace, wrote a statement object as a list of it, a list of one value as the value, and an account " +
			"ID in a principal as the account's root ARN, kept Sid, Condition, Id, and the case of actions, and added " +
			"Version 2008-10-17 to a policy without one. Puts on a " +
			"firewall and a container association weren't tried live, because a firewall costs money and a container " +
			"association needs a cluster; their actions come from their RAM managed permissions.",
	},
	"DescribeResourcePolicy": {
		Doc: networkFirewallReference + "DescribeResourcePolicy.html",
		Rules: []nativetest.Rule{
			resourceRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				_, err := getPolicy(ctx, store, resourceArn)
				return err
			}),
			arnLengthRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				_, err := getPolicy(ctx, store, resourceArn)
				return err
			}),
			missingRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				_, err := getPolicy(ctx, store, resourceArn)
				return err
			}),
			accountRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				_, err := getPolicy(ctx, store, resourceArn)
				return err
			}),
			{
				Rule: "a resource with no policy gets ResourceNotFoundException",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					_, err := getPolicy(ctx, store, testRuleGroup)
					return err
				},
				Code: notFound,
			},
		},
		Unclear: policyLiveNote + "The page doesn't say what the call returns for a resource with no policy; live calls " +
			"got ResourceNotFoundException with the same message as for a resource Network Firewall doesn't have, so the " +
			"handler takes both as no policy.",
	},
	"DeleteResourcePolicy": {
		Doc: networkFirewallReference + "DeleteResourcePolicy.html",
		Rules: []nativetest.Rule{
			resourceRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return deletePolicy(ctx, store, resourceArn)
			}),
			arnLengthRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return deletePolicy(ctx, store, resourceArn)
			}),
			missingRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return deletePolicy(ctx, store, resourceArn)
			}),
			accountRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return deletePolicy(ctx, store, resourceArn)
			}),
			{
				Rule: "a resource with no policy gets ResourceNotFoundException",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					return deletePolicy(ctx, store, testRuleGroup)
				},
				Code: notFound,
			},
			{
				Rule: "the call deletes the policy",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					if err := putPolicy(ctx, store, testRuleGroup, ruleGroupPolicy); err != nil {
						return err
					}
					if err := deletePolicy(ctx, store, testRuleGroup); err != nil {
						return err
					}
					if _, ok := store.Read(resourcePolicyType, testRuleGroup); ok {
						return errors.New("the policy is still there")
					}
					return nil
				},
			},
		},
		Unclear: policyLiveNote + "The page doesn't say what the call does for a resource with no policy; live calls got " +
			"ResourceNotFoundException, the code for a resource Network Firewall doesn't have, so the handler takes both " +
			"as a policy that is already gone.",
	},
}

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
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3control"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// grantsCrossAccount is the guide's page that gives the policy that shares an S3 Access Grants instance.
	grantsCrossAccount = "https://docs.aws.amazon.com/AmazonS3/latest/userguide/access-grants-cross-accounts.html"

	// grantsShared is the account the test policies share the instance with.
	grantsShared = "111122223333"

	// testOrganization is an organization ID the test policies name in a condition.
	testOrganization = "o-a1b2c3d4e5"

	// grantsLiveNote is what the record of each call says about what the API reference leaves out.
	grantsLiveNote = "The page names no errors. Live calls got AccessGrantsInstanceNotExistsError (404) for an account " +
		"with no instance in the Region, AccessGrantsInstanceResourcePolicyNotExists (404) for an instance with no policy, " +
		"and AccessDenied (403) for an AccountId of another account, or one that isn't 12 digits; " +
		"testdata/accessgrantsinstanceresourcepolicyerrors.json and accessgrantsinstanceresourcepolicynoinstance.json have " +
		"AWS's recorded answers. The SDK gives these errors no fault, so the handler sorts them by status. The page doesn't " +
		"say when a change shows in a read; live reads showed it at once, but the fake returns the earlier policy for two " +
		"reads after a change, and the handler reads until a read shows it. "
)

// grantsARN is the ARN of the fake's instance.
var grantsARN = grantsInstanceARN(region, account)

// grantsSharingPolicy returns a policy that shares the fake's instance with grantsShared, with actions, in the form S3
// stores it.
func grantsSharingPolicy(actions ...string) string {
	var action any = actions
	if len(actions) == 1 {
		action = actions[0]
	}
	b, _ := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect":    "Allow",
			"Principal": map[string]any{"AWS": "arn:aws:iam::" + grantsShared + ":root"},
			"Action":    action,
			"Resource":  grantsARN,
		}},
	})
	return string(b)
}

// grantsPolicy is a policy that shares the fake's instance with every action S3 lets it share.
var grantsPolicy = grantsSharingPolicy(grantsActions...)

// putGrants puts policy on the instance of accountID in callRegion, in a fake backed by store.
func putGrants(ctx context.Context, store *awsfake.CloudControl, callRegion string, accountID string, policy string) error {
	_, err := newGrantsPolicyFake(store).PutAccessGrantsInstanceResourcePolicy(ctx, &s3control.PutAccessGrantsInstanceResourcePolicyInput{
		AccountId: aws.String(accountID), Policy: aws.String(policy),
	}, controlInRegion(callRegion))
	return err
}

// putPolicy puts policy on the fake's instance.
func putPolicy(ctx context.Context, store *awsfake.CloudControl, policy string) error {
	return putGrants(ctx, store, region, account, policy)
}

// editedGrantsPolicy returns a Break that puts grantsPolicy, edited.
func editedGrantsPolicy(edit func(statement map[string]any)) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		var doc map[string]any
		_ = json.Unmarshal([]byte(grantsPolicy), &doc)
		edit(doc["Statement"].([]any)[0].(map[string]any))
		b, _ := json.Marshal(doc)
		return putPolicy(ctx, store, string(b))
	}
}

// breakEach returns a Break that puts each policy, requires each but the last to fail with code, and returns the
// last one's error.
func breakEach(code string, policies ...string) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		for _, policy := range policies[:len(policies)-1] {
			if err := putPolicy(ctx, store, policy); err == nil || !strings.Contains(err.Error(), code) {
				return fmt.Errorf("the fake took %s: %v", policy, err)
			}
		}
		return putPolicy(ctx, store, policies[len(policies)-1])
	}
}

// grantsInstanceRules are the rules every call shares: AccountId is the caller's account, which has an S3 Access
// Grants instance in the Region. call makes the call in a Region for an account.
func grantsInstanceRules(call func(ctx context.Context, store *awsfake.CloudControl, callRegion string, accountID string) error) []nativetest.Rule {
	return []nativetest.Rule{
		{
			Rule: "AccountId is the caller's account; any other value, such as another account or one that isn't 12 digits, is denied",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				if err := call(ctx, store, region, "12345678901"); err == nil || !strings.Contains(err.Error(), accessDeniedCode) {
					return fmt.Errorf("the fake took an AccountId of 11 digits: %v", err)
				}
				return call(ctx, store, region, grantsShared)
			},
			Code: accessDeniedCode,
		},
		{
			Rule: "the account has an S3 Access Grants instance in the Region",
			Doc:  grantsCrossAccount,
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				return call(ctx, store, "us-east-1", account)
			},
			Code: noGrantsInstanceCode,
		},
	}
}

func getGrants(ctx context.Context, store *awsfake.CloudControl, callRegion string, accountID string) (*s3control.GetAccessGrantsInstanceResourcePolicyOutput, error) {
	return newGrantsPolicyFake(store).GetAccessGrantsInstanceResourcePolicy(ctx, &s3control.GetAccessGrantsInstanceResourcePolicyInput{AccountId: aws.String(accountID)}, controlInRegion(callRegion))
}

func deleteGrants(ctx context.Context, store *awsfake.CloudControl, callRegion string, accountID string) error {
	_, err := newGrantsPolicyFake(store).DeleteAccessGrantsInstanceResourcePolicy(ctx, &s3control.DeleteAccessGrantsInstanceResourcePolicyInput{AccountId: aws.String(accountID)}, controlInRegion(callRegion))
	return err
}

// grantsPolicyAPI records the S3 Control calls AccessGrantsInstanceResourcePolicy makes.
var grantsPolicyAPI = map[string]nativetest.Call{
	"PutAccessGrantsInstanceResourcePolicy": {
		Doc: apiReference + "API_control_PutAccessGrantsInstanceResourcePolicy.html",
		Rules: append(grantsInstanceRules(func(ctx context.Context, store *awsfake.CloudControl, callRegion string, accountID string) error {
			return putGrants(ctx, store, callRegion, accountID, grantsPolicy)
		}),
			nativetest.Rule{
				Rule:  "Policy has 1 to 350,000 characters",
				Break: breakEach(invalidRequestCode, "", strings.Repeat(" ", maxGrantsPolicyLength)+grantsPolicy),
				Code:  invalidRequestCode,
			},
			nativetest.Rule{
				Rule: "Policy is a JSON policy with at least one statement, whose Version, if any, is 2008-10-17 or 2012-10-17, and each statement has a principal and an action",
				Break: breakEach(invalidGrantsPolicyCode, "not json", "{}", `{"Version":"2012-10-17","Statement":[]}`,
					strings.Replace(grantsPolicy, "2012-10-17", "2020-01-01", 1),
					`{"Statement":[{"Effect":"Allow","Action":"s3:GetDataAccess","Resource":"`+grantsARN+`"}]}`,
					`{"Statement":[{"Effect":"Allow","Principal":{"AWS":"`+grantsShared+`"},"Resource":"`+grantsARN+`"}]}`),
				Code: invalidGrantsPolicyCode,
			},
			nativetest.Rule{
				Rule: "Effect is a string; Action and Resource are a string or a list of strings; Action isn't an empty list; an empty Resource list counts as none",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					if err := editedGrantsPolicy(func(statement map[string]any) { statement["Resource"] = []any{} })(ctx, store); err != nil {
						return fmt.Errorf("the fake rejected an empty Resource list: %w", err)
					}
					for _, edit := range []func(statement map[string]any){
						func(statement map[string]any) { statement["Effect"] = true },
						func(statement map[string]any) { statement["Action"] = true },
						func(statement map[string]any) { statement["Action"] = []any{} },
						func(statement map[string]any) { statement["Resource"] = true },
						func(statement map[string]any) { statement["Resource"] = []any{grantsARN, 1} },
					} {
						if err := editedGrantsPolicy(edit)(ctx, store); err == nil || !strings.Contains(err.Error(), invalidGrantsPolicyCode) {
							return fmt.Errorf("the fake took a malformed statement: %v", err)
						}
					}
					return editedGrantsPolicy(func(statement map[string]any) { statement["Action"] = []any{"s3:ListAccessGrants", 1} })(ctx, store)
				},
				Code: invalidGrantsPolicyCode,
			},
			nativetest.Rule{
				Rule:  "every statement has the Allow effect",
				Doc:   grantsCrossAccount,
				Break: editedGrantsPolicy(func(statement map[string]any) { statement["Effect"] = "Deny" }),
				Code:  invalidGrantsPolicyCode,
			},
			nativetest.Rule{
				Rule: "a statement's resource, when it has one, is the instance's ARN",
				Doc:  grantsCrossAccount,
				Break: breakEach(invalidGrantsPolicyCode,
					strings.ReplaceAll(grantsPolicy, grantsARN, grantsInstanceARN("us-east-1", account)),
					strings.ReplaceAll(grantsPolicy, grantsARN, grantsARN+"/*"),
					strings.ReplaceAll(grantsPolicy, `"`+grantsARN+`"`, `"*"`)),
				Code: invalidGrantsPolicyCode,
			},
			nativetest.Rule{
				Rule: "a policy gives only s3:GetDataAccess, s3:ListAccessGrants, s3:ListAccessGrantsLocations, s3:ListCallerAccessGrants, and s3:GetAccessGrantsInstanceForPrefix, with no wildcards",
				Doc:  grantsCrossAccount,
				Break: breakEach(invalidGrantsPolicyCode,
					grantsSharingPolicy("s3:*"), grantsSharingPolicy("s3:List*"), grantsSharingPolicy("s3:ListAccessLocations"),
					grantsSharingPolicy("s3:GetAccessGrantsInstanceResourcePolicy"), grantsSharingPolicy("s3:GetObject")),
				Code: invalidGrantsPolicyCode,
			},
			nativetest.Rule{
				Rule: "every principal is an account AWS has, as an ID or the account's root ARN, in a string or a nonempty list of strings, or \"*\" with conditions on aws:PrincipalOrgID and aws:PrincipalAccount",
				Doc:  grantsCrossAccount,
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					conditioned := editedGrantsPolicy(func(statement map[string]any) {
						statement["Principal"] = "*"
						statement["Condition"] = map[string]any{
							"StringEquals":    map[string]any{"aws:PrincipalOrgID": testOrganization},
							"StringNotEquals": map[string]any{"aws:PrincipalAccount": account},
						}
					})
					if err := conditioned(ctx, store); err != nil {
						return err
					}
					for _, principal := range []any{
						"*",
						map[string]any{"AWS": noSuchAccount},
						map[string]any{"AWS": "arn:aws:iam::" + account + ":role/app"},
						map[string]any{"Service": "s3.amazonaws.com"},
						map[string]any{"AWS": true},
						map[string]any{"AWS": []any{}},
						map[string]any{"AWS": []any{grantsShared, 1}},
					} {
						if err := editedGrantsPolicy(func(statement map[string]any) { statement["Principal"] = principal })(ctx, store); err == nil {
							return fmt.Errorf("the fake took the principal %v", principal)
						}
					}
					return editedGrantsPolicy(func(statement map[string]any) {
						statement["Principal"] = "*"
						statement["Condition"] = map[string]any{"StringEquals": map[string]any{"aws:PrincipalOrgID": testOrganization}}
					})(ctx, store)
				},
				Code: invalidGrantsPolicyCode,
			},
			nativetest.Rule{
				Rule: "a put while another change to the policy is in flight is rejected, with InflightPolicy in the error's ValidationFailure",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					fake := newGrantsPolicyFake(store)
					fake.SetBusy(true)
					_, err := fake.PutAccessGrantsInstanceResourcePolicy(ctx, &s3control.PutAccessGrantsInstanceResourcePolicyInput{
						AccountId: aws.String(account), Policy: aws.String(grantsPolicy),
					}, controlInRegion(region))
					if !inflight(err) {
						return fmt.Errorf("the fake's error has no InflightPolicy: %v", err)
					}
					return err
				},
				Code: invalidGrantsPolicyCode,
			},
			nativetest.Rule{
				Rule: "the call replaces the policy, which a read then returns in S3's form",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					if err := putPolicy(ctx, store, grantsPolicy); err != nil {
						return err
					}
					template := `{"Statement":{"Effect":"Allow","Principal":{"AWS":["` + grantsShared + `"]},"Action":["s3:GetDataAccess"]}}`
					if err := putPolicy(ctx, store, template); err != nil {
						return err
					}
					want := `{"Statement":[{"Action":"s3:GetDataAccess","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::` + grantsShared + `:root"}}],"Version":"2008-10-17"}`
					if stored, _ := store.Read(grantsPolicyType, account); stored["Policy"] != want {
						return fmt.Errorf("got %v", stored["Policy"])
					}
					return nil
				},
			},
		),
		Unclear: grantsLiveNote + "The page doesn't say which policies S3 takes. The guide gives the actions, and live calls " +
			"showed the rest: S3 answers every policy it doesn't take with InvalidResourcePolicy, and says why only in the " +
			"ValidationFailure of the error's body, which the SDK leaves out, so the handler keeps the body. A statement may " +
			"leave out Resource, or give it as an empty list. An Effect, Action, Resource, or AWS principal that isn't a " +
			"string or a list of strings got \"Parse Exception\", and an empty Action or AWS principal list was rejected. S3 stores a policy in its own form: it removed whitespace, wrote a list of one action, " +
			"resource, or principal as the value, an account ID in a principal as the account's root ARN, a statement as a list " +
			"of one, and added Version 2008-10-17 to a policy without one. The handler counts a policy in either form as the " +
			"same. Live puts sent while another put or delete of the policy was in flight got InvalidResourcePolicy with the " +
			"ValidationFailure \"InflightPolicy: There is an existing policy inflight for resource\", for up to about 30 seconds " +
			"after a burst of changes; the handler waits for them (native.NotReady). The page doesn't say what Organization does: " +
			"live puts took any ID of the right form, including one of an organization the account isn't in, and neither the " +
			"put nor a read ever returned it, so nothing shows whether a put without it clears it. The handler never sends it, " +
			"so a template can't set a value it could never remove. A policy of 180,000 characters was taken, and one of " +
			"540,000 got InvalidRequest.",
	},
	"GetAccessGrantsInstanceResourcePolicy": {
		Doc: apiReference + "API_control_GetAccessGrantsInstanceResourcePolicy.html",
		Rules: append(grantsInstanceRules(func(ctx context.Context, store *awsfake.CloudControl, callRegion string, accountID string) error {
			_, err := getGrants(ctx, store, callRegion, accountID)
			return err
		}),
			nativetest.Rule{
				Rule: "an instance with no policy gets AccessGrantsInstanceResourcePolicyNotExists",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					_, err := getGrants(ctx, store, region, account)
					return err
				},
				Code: noGrantsPolicyCode,
			},
		),
		Unclear: grantsLiveNote + "The page lists Organization in the response, but live reads never returned it, even after " +
			"a put that set it. The handler never sends it.",
	},
	"DeleteAccessGrantsInstanceResourcePolicy": {
		Doc: apiReference + "API_control_DeleteAccessGrantsInstanceResourcePolicy.html",
		Rules: append(grantsInstanceRules(func(ctx context.Context, store *awsfake.CloudControl, callRegion string, accountID string) error {
			return deleteGrants(ctx, store, callRegion, accountID)
		}),
			nativetest.Rule{
				Rule: "an instance with no policy gets AccessGrantsInstanceResourcePolicyNotExists",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					return deleteGrants(ctx, store, region, account)
				},
				Code: noGrantsPolicyCode,
			},
			nativetest.Rule{
				Rule: "the call deletes the policy",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					if err := putPolicy(ctx, store, grantsPolicy); err != nil {
						return err
					}
					if err := deleteGrants(ctx, store, region, account); err != nil {
						return err
					}
					if _, ok := store.Read(grantsPolicyType, account); ok {
						return fmt.Errorf("the policy is still there")
					}
					return nil
				},
			},
		),
		Unclear: grantsLiveNote + "Live deletes sent together with puts and other deletes were never rejected as in flight: " +
			"one deleted the policy, and the others got AccessGrantsInstanceResourcePolicyNotExists.",
	},
}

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

package acmpca

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acmpca"
	"github.com/aws/aws-sdk-go-v2/service/acmpca/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	pcaReference = "https://docs.aws.amazon.com/privateca/latest/APIReference/API_"

	// pcaPolicies is the guide's page on a CA's resource-based policy.
	pcaPolicies = "https://docs.aws.amazon.com/privateca/latest/userguide/pca-rbp.html"

	// testCA is a CA the fake has, and missingCA one it doesn't.
	testCA    = "arn:aws:acm-pca:" + region + ":" + policyAccount + ":certificate-authority/11111111-2222-3333-4444-555555555555"
	missingCA = "arn:aws:acm-pca:" + region + ":" + policyAccount + ":certificate-authority/" + missingPrefix + "2222-3333-4444-555555555555"

	// policyLiveNote is what the record of each call says about what the API reference leaves out.
	policyLiveNote = "Live calls got ResourceNotFoundException (\"Could not find specified CA\") for a CA AWS doesn't " +
		"have, for an ARN whose ID isn't a CA's, and for a CA of another region; AccessDeniedException for a CA of " +
		"another account; InvalidArnException for an ARN of another acm-pca resource, such as a template; and " +
		"ValidationException for a value that doesn't match the pattern. testdata/policyerrors.json has AWS's " +
		"recorded answers. Every call worked on a CA in PENDING_CERTIFICATE, ACTIVE, DISABLED, and DELETED (which AWS " +
		"can still restore), and a read of a DELETED CA returned its policy. The page doesn't " +
		"say when a change shows in a read; live reads showed it at once, but the fake returns the earlier policy for " +
		"two reads after a change, and the handler reads until a read shows it. "
)

// sharingPolicy returns a policy that shares testCA with the account 111122223333, with actions, in the form AWS
// stores it.
func sharingPolicy(resourceArn string, actions ...string) string {
	var action any = actions
	if len(actions) == 1 {
		action = actions[0]
	}
	b, _ := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect":    "Allow",
			"Principal": map[string]any{"AWS": "arn:aws:iam::111122223333:root"},
			"Action":    action,
			"Resource":  resourceArn,
		}},
	})
	return string(b)
}

// caPolicy is a policy that shares testCA with every action a CA can share.
var caPolicy = sharingPolicy(testCA, sharedActions...)

func putPolicy(ctx context.Context, store *awsfake.CloudControl, resourceArn string, policy string) error {
	_, err := newPolicyFake(store).PutPolicy(ctx, &acmpca.PutPolicyInput{ResourceArn: aws.String(resourceArn), Policy: aws.String(policy)}, inRegion(region))
	return err
}

func getPolicy(ctx context.Context, store *awsfake.CloudControl, resourceArn string) (string, error) {
	out, err := newPolicyFake(store).GetPolicy(ctx, &acmpca.GetPolicyInput{ResourceArn: aws.String(resourceArn)}, inRegion(region))
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Policy), nil
}

func deletePolicy(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
	_, err := newPolicyFake(store).DeletePolicy(ctx, &acmpca.DeletePolicyInput{ResourceArn: aws.String(resourceArn)}, inRegion(region))
	return err
}

// breakPolicy returns a Break that puts caPolicy, edited, on testCA.
func breakPolicy(edit func(statement map[string]any)) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		var doc map[string]any
		_ = json.Unmarshal([]byte(caPolicy), &doc)
		edit(doc["Statement"].([]any)[0].(map[string]any))
		b, _ := json.Marshal(doc)
		return putPolicy(ctx, store, testCA, string(b))
	}
}

// arnRules are the rules every call shares about the CA's ARN. call makes the call for an ARN.
func arnRules(call func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error) []nativetest.Rule {
	return []nativetest.Rule{
		{
			Rule:  "resourceArn matches the pattern arn:[\\w+=/,.@-]+:acm-pca:[\\w+=/,.@-]*:[0-9]*:[\\w+=,.@-]+(/[\\w+=,.@-]+)*",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error { return call(ctx, store, "app") },
			Code:  validation,
		},
		{
			Rule: "resourceArn is the ARN of a CA",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				return call(ctx, store, "arn:aws:acm-pca:::template/EndEntityCertificate/V1")
			},
			Code: invalidArn,
		},
		{
			Rule: "the CA is in the caller's account",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				return call(ctx, store, strings.Replace(testCA, policyAccount, "111122223333", 1))
			},
			Code: accessDenied,
		},
		{
			Rule: "the CA exists in the caller's region",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				for _, resourceArn := range []string{strings.Replace(testCA, region, "us-east-1", 1), testCA[:len(testCA)-36] + "abc"} {
					if err := call(ctx, store, resourceArn); err == nil || !strings.Contains(err.Error(), notFound) {
						return fmt.Errorf("the fake took %s: %v", resourceArn, err)
					}
				}
				return call(ctx, store, missingCA)
			},
			Code: notFound,
		},
	}
}

// stateRule is the rule a change shares: the CA's status lets its policy change. call makes the call.
func stateRule(call func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error) nativetest.Rule {
	return nativetest.Rule{
		Rule: "the CA's status allows the change: AWS has created it",
		Break: func(ctx context.Context, store *awsfake.CloudControl) error {
			f := newPolicyFake(store)
			for _, status := range []types.CertificateAuthorityStatus{types.CertificateAuthorityStatusPendingCertificate, types.CertificateAuthorityStatusDisabled, types.CertificateAuthorityStatusDeleted} {
				f.status[testCA] = status
				if _, err := f.PutPolicy(ctx, &acmpca.PutPolicyInput{ResourceArn: aws.String(testCA), Policy: aws.String(caPolicy)}, inRegion(region)); err != nil {
					return fmt.Errorf("the fake rejected a change of a CA in %s: %w", status, err)
				}
			}
			return call(ctx, store, testCA)
		},
		Code: invalidState,
	}
}

// policyAPI records the AWS Private CA calls Policy makes.
var policyAPI = map[string]nativetest.Call{
	"PutPolicy": {
		Doc: pcaReference + "PutPolicy.html",
		Rules: append(arnRules(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
			return putPolicy(ctx, store, resourceArn, sharingPolicy(resourceArn, "acm-pca:GetCertificate"))
		}), stateRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
			f := newPolicyFake(store)
			f.status[resourceArn] = types.CertificateAuthorityStatusCreating
			_, err := f.PutPolicy(ctx, &acmpca.PutPolicyInput{ResourceArn: aws.String(resourceArn), Policy: aws.String(caPolicy)}, inRegion(region))
			return err
		}), nativetest.Rule{
			Rule: "policy has at most 81920 characters, each a tab, a line break, or in the range U+0020 to U+00FF",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				if err := putPolicy(ctx, store, testCA, strings.Replace(caPolicy, "Allow", "Allow\u20ac", 1)); err == nil || !strings.Contains(err.Error(), validation) {
					return fmt.Errorf("the fake took a character out of range: %v", err)
				}
				padded := caPolicy[:len(caPolicy)-1] + strings.Repeat(" ", maxPolicyLength-len(caPolicy)) + "}"
				if err := putPolicy(ctx, store, testCA, padded); err != nil {
					return err
				}
				return putPolicy(ctx, store, testCA, padded+" ")
			},
			Code: validation,
		}, nativetest.Rule{
			Rule: "no other change of the CA's policy is in flight",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				f := newPolicyFake(store)
				f.hold(testCA)
				_, err := f.PutPolicy(ctx, &acmpca.PutPolicyInput{ResourceArn: aws.String(testCA), Policy: aws.String(caPolicy)}, inRegion(region))
				return err
			},
			Code: invalidPolicy,
		}, nativetest.Rule{
			Rule: "policy is a JSON policy with Version 2012-10-17 or 2008-10-17, if any, and at least one statement, each with a principal",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				for _, policy := range []string{"not json", "{}", `{"Version":"2012-10-17","Statement":[]}`, strings.Replace(caPolicy, "2012-10-17", "2020-01-01", 1)} {
					if err := putPolicy(ctx, store, testCA, policy); err == nil || !strings.Contains(err.Error(), invalidPolicy) {
						return fmt.Errorf("the fake took %s: %v", policy, err)
					}
				}
				return breakPolicy(func(statement map[string]any) { delete(statement, "Principal") })(ctx, store)
			},
			Code: invalidPolicy,
		}, nativetest.Rule{
			Rule:  "every statement has the Allow effect",
			Doc:   pcaPolicies,
			Break: breakPolicy(func(statement map[string]any) { statement["Effect"] = "Deny" }),
			Code:  invalidPolicy,
		}, nativetest.Rule{
			Rule: "no statement uses NotAction",
			Break: breakPolicy(func(statement map[string]any) {
				statement["NotAction"] = statement["Action"]
				delete(statement, "Action")
			}),
			Code: invalidPolicy,
		}, nativetest.Rule{
			Rule: "every statement's resource, if any, is resourceArn",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				if err := breakPolicy(func(statement map[string]any) { delete(statement, "Resource") })(ctx, store); err != nil {
					return err
				}
				if err := breakPolicy(func(statement map[string]any) { statement["Resource"] = "*" })(ctx, store); err == nil {
					return fmt.Errorf("the fake took the resource *")
				}
				return breakPolicy(func(statement map[string]any) { statement["Resource"] = missingCA })(ctx, store)
			},
			Code: invalidPolicy,
		}, nativetest.Rule{
			Rule: "a policy shares a CA only with acm-pca:DescribeCertificateAuthority, acm-pca:GetCertificate, acm-pca:GetCertificateAuthorityCertificate, acm-pca:ListPermissions, acm-pca:ListTags, acm-pca:IssueCertificate, and acm-pca:RevokeCertificate, in any case, with no wildcards, and at least one",
			Doc:  pcaPolicies,
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				if err := putPolicy(ctx, store, testCA, sharingPolicy(testCA, "acm-pca:getcertificate")); err != nil {
					return err
				}
				for _, action := range []string{"acm-pca:*", "acm-pca:Get*"} {
					if err := putPolicy(ctx, store, testCA, sharingPolicy(testCA, action)); err == nil {
						return fmt.Errorf("the fake took %s", action)
					}
				}
				for _, edit := range []func(map[string]any){
					func(statement map[string]any) { delete(statement, "Action") },
					func(statement map[string]any) { statement["Action"] = []any{} },
					func(statement map[string]any) { statement["Action"] = []any{"acm-pca:GetCertificate", 1} },
				} {
					if err := breakPolicy(edit)(ctx, store); err == nil {
						return fmt.Errorf("the fake took a statement without an action")
					}
				}
				return putPolicy(ctx, store, testCA, sharingPolicy(testCA, "acm-pca:DeleteCertificateAuthority"))
			},
			Code: invalidPolicy,
		}, nativetest.Rule{
			Rule: "an AWS principal is an account, as its ID or its root ARN in the aws partition, or an IAM role or user AWS has; a service principal isn't taken",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				for _, principal := range []any{map[string]any{"Service": "acm.amazonaws.com"}, map[string]any{"AWS": "12345"}, map[string]any{"AWS": "arn:aws-cn:iam::111122223333:root"}} {
					if err := breakPolicy(func(statement map[string]any) { statement["Principal"] = principal })(ctx, store); err == nil {
						return fmt.Errorf("the fake took the principal %v", principal)
					}
				}
				return breakPolicy(func(statement map[string]any) {
					statement["Principal"] = map[string]any{"AWS": "arn:aws:iam::111122223333:role/missing"}
				})(ctx, store)
			},
			Code: invalidPolicy,
		}, nativetest.Rule{
			Rule: "a statement whose principal is \"*\" has a condition on the principal's organization, and one that leaves out every account but the CA's own",
			Doc:  pcaPolicies,
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				shared := breakPolicy(func(statement map[string]any) {
					statement["Principal"] = "*"
					statement["Condition"] = map[string]any{
						"StringEquals":    map[string]any{"aws:PrincipalOrgID": "o-a1b2c3d4e5"},
						"StringNotEquals": map[string]any{"aws:PrincipalAccount": policyAccount},
					}
				})
				if err := shared(ctx, store); err != nil {
					return err
				}
				for _, condition := range []any{nil, map[string]any{"StringEquals": map[string]any{"aws:PrincipalOrgID": "o-a1b2c3d4e5"}}} {
					if err := breakPolicy(func(statement map[string]any) {
						statement["Principal"] = "*"
						statement["Condition"] = condition
					})(ctx, store); err == nil {
						return fmt.Errorf("the fake took the condition %v", condition)
					}
				}
				return breakPolicy(func(statement map[string]any) {
					statement["Principal"] = "*"
					statement["Condition"] = map[string]any{"StringEquals": map[string]any{"aws:PrincipalAccount": "111122223333"}}
				})(ctx, store)
			},
			Code: invalidPolicy,
		}, nativetest.Rule{
			Rule: "the call replaces the CA's policy, which a read then returns in AWS's form",
			Check: func(ctx context.Context, store *awsfake.CloudControl) error {
				if err := putPolicy(ctx, store, testCA, caPolicy); err != nil {
					return err
				}
				template := `{"Statement":{"Effect":"Allow","Principal":{"AWS":["111122223333"]},"Action":["acm-pca:GetCertificate"],"Resource":["` + testCA + `"]}}`
				if err := putPolicy(ctx, store, testCA, template); err != nil {
					return err
				}
				stored, _ := store.Read(policyType, testCA)
				want := `{"Statement":[{"Action":"acm-pca:GetCertificate","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:root"},` +
					`"Resource":"` + testCA + `"}],"Version":"2008-10-17"}`
				if stored["Policy"] != want {
					return fmt.Errorf("got %v", stored["Policy"])
				}
				return nil
			},
		}),
		Unclear: policyLiveNote + "The page names InvalidStateException, but not the statuses that get it, and no live " +
			"call got it. The fake answers it while AWS is still creating the CA, and for a CA AWS failed to create; " +
			"live calls couldn't catch a CA in CREATING, which lasted under a second, and the handler waits then. " +
			"The page names ConcurrentModificationException for a change while another one is going on, but six " +
			"live puts at once got InvalidPolicyException (\"InflightPolicy: There is an existing policy inflight " +
			"for resource\") for all but one; the fake answers that, and the handler waits for either. The page " +
			"gives a limit of 81920 characters, and a live call took a policy of that size. A live call once " +
			"rejected a policy of 22 KB as \"longer than the maximum allowed size (20480)\", and later calls took " +
			"the same policy, so the fake doesn't enforce that limit. The page names LockoutPreventedException, but " +
			"no live call got it, even with the CA's own account as the principal. AWS stores a policy in its own " +
			"form, which the page doesn't describe: in live calls it removed whitespace, wrote a statement object or " +
			"a list of one value as the value, wrote an account ID in a principal as the account's root ARN, and " +
			"added Version 2008-10-17 to a policy without one. The fake stores the same form, reversing the " +
			"principals, and the handler counts a policy in either form as the same.",
	},
	"GetPolicy": {
		Doc: pcaReference + "GetPolicy.html",
		Rules: append(arnRules(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
			_, err := getPolicy(ctx, store, resourceArn)
			return err
		}), nativetest.Rule{
			Rule: "a CA with no policy gets ResourceNotFoundException",
			Break: func(ctx context.Context, store *awsfake.CloudControl) error {
				_, err := getPolicy(ctx, store, testCA)
				return err
			},
			Code: notFound,
		}),
		Unclear: policyLiveNote + "The page says the call returns ResourceNotFoundException for a CA AWS doesn't " +
			"have and for one with no policy, so the handler takes both as no policy.",
	},
	"DeletePolicy": {
		Doc: pcaReference + "DeletePolicy.html",
		Rules: append(arnRules(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
			return deletePolicy(ctx, store, resourceArn)
		}), stateRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
			f := newPolicyFake(store)
			f.status[resourceArn] = types.CertificateAuthorityStatusCreating
			_, err := f.DeletePolicy(ctx, &acmpca.DeletePolicyInput{ResourceArn: aws.String(resourceArn)}, inRegion(region))
			return err
		}), nativetest.Rule{
			Rule: "the call deletes the policy, and succeeds for a CA with no policy",
			Check: func(ctx context.Context, store *awsfake.CloudControl) error {
				if err := deletePolicy(ctx, store, testCA); err != nil {
					return err
				}
				if err := putPolicy(ctx, store, testCA, caPolicy); err != nil {
					return err
				}
				if err := deletePolicy(ctx, store, testCA); err != nil {
					return err
				}
				if _, ok := store.Read(policyType, testCA); ok {
					return fmt.Errorf("the policy is still there")
				}
				return nil
			},
		}),
		Unclear: policyLiveNote + "Six live deletes at once all succeeded, and a delete during a put didn't get " +
			"InflightPolicy, so the fake doesn't reject a delete while a put is in flight.",
	},
	"DescribeCertificateAuthority": {
		Doc: pcaReference + "DescribeCertificateAuthority.html",
		Rules: append(arnRules(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
			_, err := newPolicyFake(store).DescribeCertificateAuthority(ctx, &acmpca.DescribeCertificateAuthorityInput{CertificateAuthorityArn: aws.String(resourceArn)}, inRegion(region))
			return err
		}), nativetest.Rule{
			Rule: "the call returns the CA's status",
			Check: func(ctx context.Context, store *awsfake.CloudControl) error {
				f := newPolicyFake(store)
				f.status[testCA] = types.CertificateAuthorityStatusCreating
				out, err := f.DescribeCertificateAuthority(ctx, &acmpca.DescribeCertificateAuthorityInput{CertificateAuthorityArn: aws.String(testCA)}, inRegion(region))
				if err != nil {
					return err
				}
				if out.CertificateAuthority.Status != types.CertificateAuthorityStatusCreating {
					return fmt.Errorf("got %s", out.CertificateAuthority.Status)
				}
				return nil
			},
		}),
		Unclear: "The handler reads the CA only after AWS rejects a change with InvalidStateException, to tell a CA " +
			"AWS is still creating from one in a status the change never passes. The page lists the statuses, but " +
			"not which ones a policy change passes. " + policyLiveNote,
	},
}

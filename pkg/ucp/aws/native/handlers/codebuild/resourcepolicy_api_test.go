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
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	codebuildReference = "https://docs.aws.amazon.com/codebuild/latest/APIReference/API_"
	codebuildGuide     = "https://docs.aws.amazon.com/codebuild/latest/userguide/"

	// projectSharing and reportGroupSharing are the guide's pages that give the policy that shares a project or a
	// report group.
	projectSharing     = codebuildGuide + "project-sharing.html"
	reportGroupSharing = codebuildGuide + "report-groups-sharing.html"

	// testProject and testReportGroup are a project and a report group the fake has, and missingProject one it
	// doesn't.
	testProject     = "arn:aws:codebuild:" + region + ":" + policyAccount + ":project/app"
	testReportGroup = "arn:aws:codebuild:" + region + ":" + policyAccount + ":report-group/tests"
	missingProject  = "arn:aws:codebuild:" + region + ":" + policyAccount + ":project/" + missingPrefix + "-app"

	// policyLiveNote is what the record of each call says about what the API reference leaves out.
	policyLiveNote = "The page names only InvalidInputException and ResourceNotFoundException. Live calls got " +
		"ResourceNotFoundException for a project or report group CodeBuild doesn't have, and InvalidInputException " +
		"(\"Resource ARN is invalid\") for an ARN of another region, another account, or another kind of resource; " +
		"testdata/resourcepolicyerrors.json has AWS's recorded answers. The page doesn't say when a change shows in a " +
		"read; live reads showed it at once, but the fake returns the earlier policy for two reads after a change, " +
		"and the handler reads until a read shows it. "
)

// sharingPolicy returns a policy that shares resourceArn with the account 111122223333, with actions, in the form
// CodeBuild stores it.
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

// projectPolicy is a policy that shares testProject with every action CodeBuild lets a project share.
var projectPolicy = sharingPolicy(testProject, sharedActions["project"]...)

// putPolicy puts policy on resourceArn in a fake backed by store.
func putPolicy(ctx context.Context, store *awsfake.CloudControl, resourceArn string, policy string) error {
	_, err := newPolicyFake(store).PutResourcePolicy(ctx, &codebuild.PutResourcePolicyInput{ResourceArn: aws.String(resourceArn), Policy: aws.String(policy)}, inRegion(region))
	return err
}

// breakPolicy returns a Break that puts projectPolicy, edited, on testProject.
func breakPolicy(edit func(statement map[string]any)) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		var doc map[string]any
		_ = json.Unmarshal([]byte(projectPolicy), &doc)
		edit(doc["Statement"].([]any)[0].(map[string]any))
		b, _ := json.Marshal(doc)
		return putPolicy(ctx, store, testProject, string(b))
	}
}

// resourceRule is the rule every call shares: CodeBuild takes the ARN of a project or report group in the caller's
// account and region. call makes the call for an ARN.
func resourceRule(call func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error) nativetest.Rule {
	return nativetest.Rule{
		Rule: "resourceArn is the ARN of a project or report group in the caller's account and region",
		Break: func(ctx context.Context, store *awsfake.CloudControl) error {
			for _, resourceArn := range []string{
				"arn:aws:codebuild:us-east-1:" + policyAccount + ":project/app",
				"arn:aws:codebuild:" + region + ":111122223333:project/app",
				"arn:aws:codebuild:" + region + ":" + policyAccount + ":build/app:1",
			} {
				if err := call(ctx, store, resourceArn); err == nil || !strings.Contains(err.Error(), invalidInput) {
					return fmt.Errorf("the fake took %s: %v", resourceArn, err)
				}
			}
			return call(ctx, store, "app")
		},
		Code: invalidInput,
	}
}

// missingRule is the rule every call shares: the project or report group exists.
func missingRule(call func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error) nativetest.Rule {
	return nativetest.Rule{
		Rule:  "the project or report group exists",
		Break: func(ctx context.Context, store *awsfake.CloudControl) error { return call(ctx, store, missingProject) },
		Code:  notFound,
	}
}

func getPolicy(ctx context.Context, store *awsfake.CloudControl, resourceArn string) (string, error) {
	out, err := newPolicyFake(store).GetResourcePolicy(ctx, &codebuild.GetResourcePolicyInput{ResourceArn: aws.String(resourceArn)}, inRegion(region))
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Policy), nil
}

func deletePolicy(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
	_, err := newPolicyFake(store).DeleteResourcePolicy(ctx, &codebuild.DeleteResourcePolicyInput{ResourceArn: aws.String(resourceArn)}, inRegion(region))
	return err
}

// resourcePolicyAPI records the CodeBuild calls ResourcePolicy makes.
var resourcePolicyAPI = map[string]nativetest.Call{
	"PutResourcePolicy": {
		Doc: codebuildReference + "PutResourcePolicy.html",
		Rules: []nativetest.Rule{
			resourceRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return putPolicy(ctx, store, resourceArn, sharingPolicy(resourceArn, "codebuild:BatchGetProjects"))
			}),
			missingRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return putPolicy(ctx, store, resourceArn, sharingPolicy(resourceArn, "codebuild:BatchGetProjects"))
			}),
			{
				Rule: "policy is a JSON policy with at least one statement, each with an action and a resource that are a string or a list of strings",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					for _, policy := range []string{"not json", "{}", `{"Version":"2012-10-17","Statement":[]}`} {
						if err := putPolicy(ctx, store, testProject, policy); err == nil || !strings.Contains(err.Error(), "Problem parsing") {
							return fmt.Errorf("the fake took %s: %v", policy, err)
						}
					}
					for _, field := range []string{"Action", "Resource"} {
						for _, value := range []any{true, []any{}, []any{testProject, 1}} {
							edited := breakPolicy(func(statement map[string]any) { statement[field] = value })
							if err := edited(ctx, store); err == nil || !strings.Contains(err.Error(), "Problem parsing") {
								return fmt.Errorf("the fake took the %s %v: %v", field, value, err)
							}
						}
					}
					return putPolicy(ctx, store, testProject, `{"Statement":[{}]}`)
				},
				Code: invalidInput,
			},
			{
				Rule:  "every statement has the Allow effect",
				Doc:   projectSharing,
				Break: breakPolicy(func(statement map[string]any) { statement["Effect"] = "Deny" }),
				Code:  invalidInput,
			},
			{
				Rule:  "every statement's resource is resourceArn",
				Doc:   projectSharing,
				Break: breakPolicy(func(statement map[string]any) { statement["Resource"] = testReportGroup }),
				Code:  invalidInput,
			},
			{
				Rule: "a policy shares a project only with codebuild:BatchGetProjects, codebuild:BatchGetBuilds, and codebuild:ListBuildsForProject, with no wildcards",
				Doc:  projectSharing,
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					for _, action := range []string{"codebuild:StartBuild", "codebuild:*", "codebuild:BatchGet*"} {
						if err := putPolicy(ctx, store, testProject, sharingPolicy(testProject, action)); err == nil {
							return fmt.Errorf("the fake took %s", action)
						}
					}
					return putPolicy(ctx, store, testProject, sharingPolicy(testProject, "codebuild:BatchGetReportGroups"))
				},
				Code: invalidInput,
			},
			{
				Rule: "a policy shares a report group only with codebuild:BatchGetReportGroups, codebuild:BatchGetReports, codebuild:ListReportsForReportGroup, and codebuild:DescribeTestCases",
				Doc:  reportGroupSharing,
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					if err := putPolicy(ctx, store, testReportGroup, sharingPolicy(testReportGroup, sharedActions["report-group"]...)); err != nil {
						return err
					}
					return putPolicy(ctx, store, testReportGroup, sharingPolicy(testReportGroup, "codebuild:DescribeCodeCoverages"))
				},
				Code: invalidInput,
			},
			{
				Rule: "a statement whose principal is \"*\" has a condition",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					conditioned := breakPolicy(func(statement map[string]any) {
						statement["Principal"] = "*"
						statement["Condition"] = map[string]any{"StringEquals": map[string]any{"aws:PrincipalOrgID": "o-a1b2c3d4e5"}}
					})
					if err := conditioned(ctx, store); err != nil {
						return err
					}
					return breakPolicy(func(statement map[string]any) { statement["Principal"] = "*" })(ctx, store)
				},
				Code: invalidInput,
			},
			{
				Rule: "the call replaces the resource's policy, which a read then returns in CodeBuild's form",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					if err := putPolicy(ctx, store, testProject, projectPolicy); err != nil {
						return err
					}
					template := `{"Statement":[{"Effect":"Allow","Principal":{"AWS":["111122223333"]},"Action":["codebuild:BatchGetBuilds"],"Resource":"` + testProject + `"}]}`
					if err := putPolicy(ctx, store, testProject, template); err != nil {
						return err
					}
					stored, _ := store.Read(resourcePolicyType, testProject)
					want := `{"Statement":[{"Action":"codebuild:BatchGetBuilds","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:root"},` +
						`"Resource":"` + testProject + `"}],"Version":"2008-10-17"}`
					if stored["Policy"] != want {
						return fmt.Errorf("got %v", stored["Policy"])
					}
					return nil
				},
			},
		},
		Unclear: policyLiveNote + "The page gives no limit on the policy's size; a live call took a policy of 30 KB. " +
			"CodeBuild stores a policy in its own form, which the page doesn't describe: in live calls it removed " +
			"whitespace, wrote a list of one value as the value, wrote an account ID in a principal as the account's root " +
			"ARN, and added Version 2008-10-17 to a policy without one. It returned two principals in a different order in " +
			"two reads. The fake stores the same form, reversing the principals, and the handler counts a policy in either " +
			"form as the same. The guide says a project in a resource share can't be deleted while it has builds; that is " +
			"the project's delete, which the policy's calls don't make.",
	},
	"GetResourcePolicy": {
		Doc: codebuildReference + "GetResourcePolicy.html",
		Rules: []nativetest.Rule{
			resourceRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				_, err := getPolicy(ctx, store, resourceArn)
				return err
			}),
			missingRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				_, err := getPolicy(ctx, store, resourceArn)
				return err
			}),
			{
				Rule: "a resource with no policy gets ResourceNotFoundException",
				Break: func(ctx context.Context, store *awsfake.CloudControl) error {
					_, err := getPolicy(ctx, store, testProject)
					return err
				},
				Code: notFound,
			},
		},
		Unclear: policyLiveNote + "The page doesn't say what the call returns for a resource with no policy; live calls " +
			"got ResourceNotFoundException, the code for a resource CodeBuild doesn't have, so the handler takes both as " +
			"no policy.",
	},
	"DeleteResourcePolicy": {
		Doc: codebuildReference + "DeleteResourcePolicy.html",
		Rules: []nativetest.Rule{
			resourceRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return deletePolicy(ctx, store, resourceArn)
			}),
			missingRule(func(ctx context.Context, store *awsfake.CloudControl, resourceArn string) error {
				return deletePolicy(ctx, store, resourceArn)
			}),
			{
				Rule: "the call deletes the policy, and succeeds for a resource with no policy",
				Check: func(ctx context.Context, store *awsfake.CloudControl) error {
					if err := deletePolicy(ctx, store, testProject); err != nil {
						return err
					}
					if err := putPolicy(ctx, store, testProject, projectPolicy); err != nil {
						return err
					}
					if err := deletePolicy(ctx, store, testProject); err != nil {
						return err
					}
					if _, ok := store.Read(resourcePolicyType, testProject); ok {
						return fmt.Errorf("the policy is still there")
					}
					return nil
				},
			},
		},
		Unclear: policyLiveNote + "The page doesn't say what the call does for a resource with no policy; live calls " +
			"succeeded, so the handler's delete can't tell that the policy was already gone, and Progress reads to decide.",
	},
}

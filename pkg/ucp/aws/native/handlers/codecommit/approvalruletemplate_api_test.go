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

package codecommit

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codecommit"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	reference = "https://docs.aws.amazon.com/codecommit/latest/APIReference/"

	// quotas is the page of CodeCommit's quotas, which gives the form of template names and how many templates AWS
	// keeps.
	quotas = "https://docs.aws.amazon.com/codecommit/latest/userguide/limits.html"

	// testContent is content AWS takes, and testName the name of a template the calls set up.
	testContent = `{"Version": "2018-11-08", "Statements": [{"Type": "Approvers", "NumberOfApprovalsNeeded": 1}]}`
	testName    = "two-approvers"

	// contentUnclear is what the pages of the calls that take content leave unclear.
	contentUnclear = "The page doesn't give the rules of the content; AWS rejected content that isn't JSON, has no " +
		"Version, has an empty Statements, or has a field it doesn't know with InvalidApprovalRuleTemplateContentException " +
		"in runs against real AWS, and so does the fake. The page gives a maximum of 3000 characters, but AWS counted the " +
		"content without whitespace, in UTF-16 code units, and took 20000 characters of which most were spaces, and so " +
		"does the fake. The page doesn't say AWS keeps the content without whitespace, with escapes such as \\u002F " +
		"decoded and the keys in the same order, which AWS did in those runs, and so does the fake."
)

// call is a call against the fake CodeCommit API, after any calls it needs to set up.
type call func(ctx context.Context, f *fake) error

// against returns calls as a rule's Break or Check, made in order against one fake backed by store, which has the
// fake's repositories. It stops at the first call that fails, and returns its error.
func against(calls ...call) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addRepositories(store)
		f := newFake(store)
		for _, c := range calls {
			if err := c(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func create(name *string, content *string, description *string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.CreateApprovalRuleTemplate(ctx, &codecommit.CreateApprovalRuleTemplateInput{
			ApprovalRuleTemplateName:        name,
			ApprovalRuleTemplateContent:     content,
			ApprovalRuleTemplateDescription: description,
		})
		return err
	}
}

// created creates testName with testContent.
func created() call {
	return create(aws.String(testName), aws.String(testContent), nil)
}

func updateContent(name string, content *string, sha *string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.UpdateApprovalRuleTemplateContent(ctx, &codecommit.UpdateApprovalRuleTemplateContentInput{
			ApprovalRuleTemplateName: aws.String(name), NewRuleContent: content, ExistingRuleContentSha256: sha,
		})
		return err
	}
}

func updateDescription(name string, description string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.UpdateApprovalRuleTemplateDescription(ctx, &codecommit.UpdateApprovalRuleTemplateDescriptionInput{
			ApprovalRuleTemplateName: aws.String(name), ApprovalRuleTemplateDescription: aws.String(description),
		})
		return err
	}
}

func deleteTemplate(name string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.DeleteApprovalRuleTemplate(ctx, &codecommit.DeleteApprovalRuleTemplateInput{ApprovalRuleTemplateName: aws.String(name)})
		return err
	}
}

// get returns a call that reads the template, and fails unless check passes for it.
func get(name string, check func(content string, description *string, sha string) error) call {
	return func(ctx context.Context, f *fake) error {
		out, err := f.GetApprovalRuleTemplate(ctx, &codecommit.GetApprovalRuleTemplateInput{ApprovalRuleTemplateName: aws.String(name)})
		if err != nil {
			return err
		}
		t := out.ApprovalRuleTemplate
		return check(aws.ToString(t.ApprovalRuleTemplateContent), t.ApprovalRuleTemplateDescription, aws.ToString(t.RuleContentSha256))
	}
}

// templates creates n templates, named t0 and on.
func templates(n int) call {
	return func(ctx context.Context, f *fake) error {
		for i := range n {
			if err := create(aws.String(fmt.Sprintf("t%d", i)), aws.String(testContent), nil)(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// listTemplates is the record of ListApprovalRuleTemplates, which both types call.
var listTemplates = nativetest.Call{
	Doc: reference + "API_ListApprovalRuleTemplates.html",
	Rules: []nativetest.Rule{
		{
			Rule: "maxResults is a non-zero, non-negative integer",
			Break: against(func(ctx context.Context, f *fake) error {
				_, err := f.ListApprovalRuleTemplates(ctx, &codecommit.ListApprovalRuleTemplatesInput{MaxResults: aws.Int32(0)})
				return err
			}),
			Code: invalidMaxResults,
		},
		{
			Rule: "nextToken is one AWS returned",
			Break: against(func(ctx context.Context, f *fake) error {
				_, err := f.ListApprovalRuleTemplates(ctx, &codecommit.ListApprovalRuleTemplatesInput{NextToken: aws.String("abc")})
				return err
			}),
			Code: invalidToken,
		},
		{
			Rule: "a call with nextToken lists the next page",
			Check: against(templates(3), func(ctx context.Context, f *fake) error {
				first, err := f.ListApprovalRuleTemplates(ctx, &codecommit.ListApprovalRuleTemplatesInput{MaxResults: aws.Int32(2)})
				if err != nil {
					return err
				}
				next, err := f.ListApprovalRuleTemplates(ctx, &codecommit.ListApprovalRuleTemplatesInput{MaxResults: aws.Int32(2), NextToken: first.NextToken})
				if err != nil {
					return err
				}
				if got := append(first.ApprovalRuleTemplateNames, next.ApprovalRuleTemplateNames...); len(got) != 3 || next.NextToken != nil {
					return fmt.Errorf("AWS lists %v across the pages", got)
				}
				return nil
			}),
		},
	},
	Unclear: "The page doesn't give the largest maxResults; AWS answered 0 with \"A valid limit is between 1 and 1000\" " +
		"in a run against real AWS, and so does the fake.",
}

// templateAPI records the CodeCommit calls ApprovalRuleTemplate makes.
var templateAPI = map[string]nativetest.Call{
	"CreateApprovalRuleTemplate": {
		Doc: reference + "API_CreateApprovalRuleTemplate.html",
		Rules: []nativetest.Rule{
			{Rule: "the name is required", Break: against(create(nil, aws.String(testContent), nil)), Code: nameRequired},
			{Rule: "the name is at most 100 characters", Break: against(create(aws.String(strings.Repeat("a", 101)), aws.String(testContent), nil)), Code: invalidName},
			{
				Rule:  "the name has only letters, digits, periods, spaces, underscores, and hyphens",
				Doc:   quotas,
				Break: against(create(aws.String("a/b"), aws.String(testContent), nil)),
				Code:  invalidName,
			},
			{Rule: "the content is required", Break: against(create(aws.String(testName), nil, nil)), Code: contentRequired},
			{Rule: "the content is valid", Break: against(create(aws.String(testName), aws.String("not json"), nil)), Code: invalidContent},
			{
				Rule:  "the content is at most 3000 characters",
				Break: against(create(aws.String(testName), aws.String(`{"Version":"2018-11-08","DestinationReferences":["`+strings.Repeat("a", 3000)+`"],"Statements":[{"Type":"Approvers"}]}`), nil)),
				Code:  invalidContent,
			},
			{
				Rule: "the content names at most 100 destination references",
				Doc:  quotas,
				Break: against(create(aws.String(testName), aws.String(`{"Version":"2018-11-08","DestinationReferences":["refs/heads/b`+
					strings.Repeat(`","refs/heads/b`, maxDestinationReferences)+`"],"Statements":[{"Type":"Approvers"}]}`), nil)),
				Code: invalidContent,
			},
			{
				Rule: "content with 100 destination references is valid",
				Doc:  quotas,
				Check: against(create(aws.String(testName), aws.String(`{"Version":"2018-11-08","DestinationReferences":["refs/heads/b`+
					strings.Repeat(`","refs/heads/b`, maxDestinationReferences-1)+`"],"Statements":[{"Type":"Approvers"}]}`), nil)),
			},
			{
				Rule:  "the description is at most 1000 characters",
				Break: against(create(aws.String(testName), aws.String(testContent), aws.String(strings.Repeat("d", 1001)))),
				Code:  invalidDescription,
			},
			{Rule: "a name another template has is an error", Break: against(created(), created()), Code: templateExists},
			{Rule: "a region has at most 1000 templates", Doc: quotas, Break: against(templates(templateQuota + 1)), Code: templateQuotaCode},
		},
		Unclear: contentUnclear + " The quotas page doesn't give the error code of more than 100 destination " +
			"references; AWS answered 101 with InvalidApprovalRuleTemplateContentException and took 100 in a run against " +
			"real AWS, and so does the fake. The page doesn't say how AWS counts the description; AWS took 1000 characters of " +
			"\u00e9 and rejected 600 emoji, so it counts UTF-16 code units, and so does the fake. The quotas page doesn't say " +
			"what AWS does with spaces at either end of a name; AWS took such a name and kept it without them in runs " +
			"against real AWS, and so does the fake. The quotas page says a name can't end in .git, but AWS took one in " +
			"those runs, and so do the fake and the handler. The handler rejects such a name, because AWS " +
			"would keep the template under another name. AWS took the names . and .., and so does the fake.",
	},
	"GetApprovalRuleTemplate": {
		Doc: reference + "API_GetApprovalRuleTemplate.html",
		Rules: []nativetest.Rule{
			{Rule: "the name is required", Break: against(get("", nil)), Code: nameRequired},
			{Rule: "the template exists", Break: against(get(testName, nil)), Code: templateNotFound},
			{
				Rule: "AWS returns the content, and the SHA-256 hash of the content",
				Check: against(created(), get(testName, func(content string, description *string, sha string) error {
					if !templateEquivalent("ApprovalRuleTemplateContent", testContent, content) || len(sha) != 64 || description != nil {
						return fmt.Errorf("AWS returns %q, %v, and %q", content, description, sha)
					}
					return nil
				})),
			},
		},
		Unclear: "The page doesn't say the hash is of the content without whitespace; it was in a run against real AWS, " +
			"and so is the fake's. The page doesn't say AWS returns no description for a template without one, which AWS " +
			"did in that run, and so does the fake. Names are case sensitive.",
	},
	"UpdateApprovalRuleTemplateContent": {
		Doc: reference + "API_UpdateApprovalRuleTemplateContent.html",
		Rules: []nativetest.Rule{
			{Rule: "the template exists", Break: against(updateContent(testName, aws.String(testContent), nil)), Code: templateNotFound},
			{Rule: "the content is required", Break: against(created(), updateContent(testName, nil, nil)), Code: contentRequired},
			{Rule: "the content is valid", Break: against(created(), updateContent(testName, aws.String(`{}`), nil)), Code: invalidContent},
			{
				Rule:  "existingRuleContentSha256, when set, is the hash of the current content",
				Break: against(created(), updateContent(testName, aws.String(testContent), aws.String("abc"))),
				Code:  invalidSha,
			},
			{
				Rule: "the new content replaces the whole content",
				Check: against(created(), updateContent(testName, aws.String(`{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":2}]}`), nil),
					get(testName, func(content string, _ *string, _ string) error {
						if content != `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":2}]}` {
							return fmt.Errorf("AWS has %q", content)
						}
						return nil
					})),
			},
		},
		Unclear: contentUnclear + " AWS took an update without existingRuleContentSha256 in a run against real AWS, as " +
			"the page says, and so does the fake.",
	},
	"UpdateApprovalRuleTemplateDescription": {
		Doc: reference + "API_UpdateApprovalRuleTemplateDescription.html",
		Rules: []nativetest.Rule{
			{Rule: "the template exists", Break: against(updateDescription(testName, "d")), Code: templateNotFound},
			{
				Rule:  "the description is at most 1000 characters",
				Break: against(created(), updateDescription(testName, strings.Repeat("d", 1001))),
				Code:  invalidDescription,
			},
			{
				Rule: "the description can be empty",
				Check: against(create(aws.String(testName), aws.String(testContent), aws.String("d")), updateDescription(testName, ""),
					get(testName, func(_ string, description *string, _ string) error {
						if description != nil {
							return fmt.Errorf("AWS has the description %q", *description)
						}
						return nil
					})),
			},
		},
		Unclear: "The page doesn't say what an empty description does; AWS then returned no description in a run " +
			"against real AWS, and so does the fake. AWS kept spaces at either end of a description in that run.",
	},
	"DeleteApprovalRuleTemplate": {
		Doc: reference + "API_DeleteApprovalRuleTemplate.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "a template associated with a repository can't be deleted",
				Break: against(created(), associate(testName, aws.String(testRepository)), deleteTemplate(testName)),
				Code:  templateInUse,
			},
			{
				Rule: "a template AWS doesn't have gets 200 OK and no ID",
				Check: against(func(ctx context.Context, f *fake) error {
					out, err := f.DeleteApprovalRuleTemplate(ctx, &codecommit.DeleteApprovalRuleTemplateInput{ApprovalRuleTemplateName: aws.String(testName)})
					if err != nil || out.ApprovalRuleTemplateId != nil {
						return fmt.Errorf("AWS answers %v, %v", out, err)
					}
					return nil
				}),
			},
			{
				Rule: "a deleted template is gone",
				Check: against(created(), deleteTemplate(testName), func(ctx context.Context, f *fake) error {
					return expectCode(get(testName, nil)(ctx, f), templateNotFound)
				}),
			},
		},
	},
	"ListApprovalRuleTemplates": listTemplates,
}

// expectCode returns nil when err is an AWS error with the code, and an error otherwise.
func expectCode(err error, code string) error {
	if err == nil || !strings.Contains(err.Error(), code) {
		return fmt.Errorf("AWS answers %v, not %s", err, code)
	}
	return nil
}

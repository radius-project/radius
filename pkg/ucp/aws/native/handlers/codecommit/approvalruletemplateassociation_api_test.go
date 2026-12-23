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
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codecommit"

	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

func associate(template string, repository *string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.AssociateApprovalRuleTemplateWithRepository(ctx, &codecommit.AssociateApprovalRuleTemplateWithRepositoryInput{
			ApprovalRuleTemplateName: aws.String(template), RepositoryName: repository,
		})
		return err
	}
}

func disassociate(template string, repository string) call {
	return func(ctx context.Context, f *fake) error {
		_, err := f.DisassociateApprovalRuleTemplateFromRepository(ctx, &codecommit.DisassociateApprovalRuleTemplateFromRepositoryInput{
			ApprovalRuleTemplateName: aws.String(template), RepositoryName: aws.String(repository),
		})
		return err
	}
}

// associated returns a call that fails unless AWS lists exactly templates for the repository.
func associated(repository string, templates ...string) call {
	return func(ctx context.Context, f *fake) error {
		out, err := f.ListAssociatedApprovalRuleTemplatesForRepository(ctx, &codecommit.ListAssociatedApprovalRuleTemplatesForRepositoryInput{RepositoryName: aws.String(repository)})
		if err != nil {
			return err
		}
		if !slices.Equal(out.ApprovalRuleTemplateNames, templates) {
			return fmt.Errorf("AWS lists %v for %s, not %v", out.ApprovalRuleTemplateNames, repository, templates)
		}
		return nil
	}
}

// associationAPI records the CodeCommit calls ApprovalRuleTemplateAssociation makes.
var associationAPI = map[string]nativetest.Call{
	"AssociateApprovalRuleTemplateWithRepository": {
		Doc: reference + "API_AssociateApprovalRuleTemplateWithRepository.html",
		Rules: []nativetest.Rule{
			{Rule: "the template exists", Break: against(associate(testName, aws.String(testRepository))), Code: templateNotFound},
			{Rule: "the repository name is required", Break: against(created(), associate(testName, nil)), Code: repositoryRequired},
			{Rule: "the repository name is valid", Break: against(created(), associate(testName, aws.String("a/b"))), Code: invalidRepositoryName},
			{
				Rule:  "a repository name doesn't end in .git",
				Doc:   quotas,
				Break: against(created(), associate(testName, aws.String("payments.git"))),
				Code:  invalidRepositoryName,
			},
			{Rule: "the repository exists", Break: against(created(), associate(testName, aws.String("missing"))), Code: repositoryNotFound},
			{
				Rule: "a repository has at most 25 templates",
				Break: against(templates(repositoryTemplateQuota+1), func(ctx context.Context, f *fake) error {
					for i := range repositoryTemplateQuota + 1 {
						if err := associate(fmt.Sprintf("t%d", i), aws.String(testRepository))(ctx, f); err != nil {
							return err
						}
					}
					return nil
				}),
				Code: repositoryQuotaCode,
			},
			{
				Rule:  "AWS lists the template for the repository",
				Check: against(created(), associate(testName, aws.String(testRepository)), associated(testRepository, testName), associated(testOtherRepository)),
			},
		},
		Unclear: "The page doesn't say what AWS answers for a template the repository is already associated with; AWS " +
			"answered 200 OK in a run against real AWS, and so does the fake. It names the Encryption errors without " +
			"saying when a repository's KMS key causes them, so the fake never returns them.",
	},
	"DisassociateApprovalRuleTemplateFromRepository": {
		Doc: reference + "API_DisassociateApprovalRuleTemplateFromRepository.html",
		Rules: []nativetest.Rule{
			{Rule: "the template exists", Break: against(disassociate(testName, testRepository)), Code: templateNotFound},
			{Rule: "the repository exists", Break: against(created(), disassociate(testName, "missing")), Code: repositoryNotFound},
			{
				Rule: "AWS no longer lists the template for the repository",
				Check: against(created(), associate(testName, aws.String(testRepository)), associate(testName, aws.String(testOtherRepository)),
					disassociate(testName, testRepository), associated(testRepository), associated(testOtherRepository, testName)),
			},
		},
		Unclear: "The page doesn't say what AWS answers for a template the repository isn't associated with; AWS answered " +
			"200 OK in a run against real AWS, and so does the fake.",
	},
	"ListAssociatedApprovalRuleTemplatesForRepository": {
		Doc: reference + "API_ListAssociatedApprovalRuleTemplatesForRepository.html",
		Rules: []nativetest.Rule{
			{Rule: "the repository exists", Break: against(associated("missing")), Code: repositoryNotFound},
			{
				Rule: "maxResults is a non-zero, non-negative integer",
				Break: against(func(ctx context.Context, f *fake) error {
					_, err := f.ListAssociatedApprovalRuleTemplatesForRepository(ctx, &codecommit.ListAssociatedApprovalRuleTemplatesForRepositoryInput{RepositoryName: aws.String(testRepository), MaxResults: aws.Int32(0)})
					return err
				}),
				Code: invalidMaxResults,
			},
		},
		Unclear: "The page doesn't give the largest maxResults; AWS rejected 26 with \"A valid limit is between 1 and 25\" " +
			"in a run against real AWS, and so does the fake. Repository names are case sensitive.",
	},
	"ListRepositoriesForApprovalRuleTemplate": {
		Doc: reference + "API_ListRepositoriesForApprovalRuleTemplate.html",
		Rules: []nativetest.Rule{
			{
				Rule: "the template exists",
				Break: against(func(ctx context.Context, f *fake) error {
					_, err := f.ListRepositoriesForApprovalRuleTemplate(ctx, &codecommit.ListRepositoriesForApprovalRuleTemplateInput{ApprovalRuleTemplateName: aws.String(testName)})
					return err
				}),
				Code: templateNotFound,
			},
			{
				Rule: "maxResults is a non-zero, non-negative integer",
				Break: against(created(), func(ctx context.Context, f *fake) error {
					_, err := f.ListRepositoriesForApprovalRuleTemplate(ctx, &codecommit.ListRepositoriesForApprovalRuleTemplateInput{ApprovalRuleTemplateName: aws.String(testName), MaxResults: aws.Int32(0)})
					return err
				}),
				Code: invalidMaxResults,
			},
		},
		Unclear: "The page doesn't give the largest maxResults; AWS rejected 101 with \"A valid limit is between 1 and " +
			"100\" in a run against real AWS, and so does the fake.",
	},
	"ListApprovalRuleTemplates": listTemplates,
}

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
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codecommit"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	associationType = "AWS::CodeCommit::ApprovalRuleTemplateAssociation"

	// repositoryNotFound is the code of a repository AWS doesn't have.
	repositoryNotFound = "RepositoryDoesNotExistException"

	// associationCreateVisibility is how long after an association ListAssociatedApprovalRuleTemplatesForRepository
	// may still not list it (native.Options.CreateVisibility). AWS doesn't document how soon CodeCommit lists it. It
	// listed every one at once in runs against real AWS, so this is a margin.
	associationCreateVisibility = 10 * time.Second
)

// AssociationAPI is the part of the CodeCommit client ApprovalRuleTemplateAssociation uses.
type AssociationAPI interface {
	AssociateApprovalRuleTemplateWithRepository(ctx context.Context, params *codecommit.AssociateApprovalRuleTemplateWithRepositoryInput, optFns ...func(*codecommit.Options)) (*codecommit.AssociateApprovalRuleTemplateWithRepositoryOutput, error)
	DisassociateApprovalRuleTemplateFromRepository(ctx context.Context, params *codecommit.DisassociateApprovalRuleTemplateFromRepositoryInput, optFns ...func(*codecommit.Options)) (*codecommit.DisassociateApprovalRuleTemplateFromRepositoryOutput, error)
	ListAssociatedApprovalRuleTemplatesForRepository(ctx context.Context, params *codecommit.ListAssociatedApprovalRuleTemplatesForRepositoryInput, optFns ...func(*codecommit.Options)) (*codecommit.ListAssociatedApprovalRuleTemplatesForRepositoryOutput, error)
	ListRepositoriesForApprovalRuleTemplate(ctx context.Context, params *codecommit.ListRepositoriesForApprovalRuleTemplateInput, optFns ...func(*codecommit.Options)) (*codecommit.ListRepositoriesForApprovalRuleTemplateOutput, error)
	ListApprovalRuleTemplates(ctx context.Context, params *codecommit.ListApprovalRuleTemplatesInput, optFns ...func(*codecommit.Options)) (*codecommit.ListApprovalRuleTemplatesOutput, error)
}

var (
	_ native.Handler           = (*ApprovalRuleTemplateAssociation)(nil)
	_ native.IdentifierEncoder = (*ApprovalRuleTemplateAssociation)(nil)

	// repositoryName is the form of a repository name, from the AWS API reference. AWS also rejects a name that ends
	// in .git, in lowercase. Names are case sensitive.
	repositoryName = regexp.MustCompile(`^[\w.-]{1,100}$`)
)

// ApprovalRuleTemplateAssociation serves AWS::CodeCommit::ApprovalRuleTemplateAssociation: an approval rule template
// associated with a repository, made with AssociateApprovalRuleTemplateWithRepository. Its identifier is
// ApprovalRuleTemplateName and RepositoryName joined with "|", which the template gives. AWS has no call that changes
// an association, so every property is create-only. AWS keeps the association with the template itself, so after a
// rename of the template outside Radius it lists the new name, and the handler reads the association by the old name
// as deleted.
type ApprovalRuleTemplateAssociation struct {
	api AssociationAPI
}

// NewApprovalRuleTemplateAssociation returns the handler for CodeCommit approval rule template associations.
func NewApprovalRuleTemplateAssociation(api AssociationAPI) *ApprovalRuleTemplateAssociation {
	return &ApprovalRuleTemplateAssociation{api: api}
}

// TypeName returns AWS::CodeCommit::ApprovalRuleTemplateAssociation.
func (h *ApprovalRuleTemplateAssociation) TypeName() string {
	return associationType
}

// Options returns how UCP uses the handler.
func (h *ApprovalRuleTemplateAssociation) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: associationCreateVisibility,
	}
}

// Identifier checks the template's values, so UCP rejects one AWS wouldn't take before any AWS call, and returns
// ApprovalRuleTemplateName and RepositoryName joined with "|", or "" when the template leaves either out.
func (h *ApprovalRuleTemplateAssociation) Identifier(properties map[string]any) (string, error) {
	if value, ok := properties["ApprovalRuleTemplateName"]; ok && value != nil {
		if _, err := checkTemplateName(associationType, value); err != nil {
			return "", err
		}
	}
	if value, ok := properties["RepositoryName"]; ok && value != nil {
		const want = "1 to 100 letters, digits, periods, underscores, and hyphens, not ending in .git"
		s, ok := value.(string)
		switch {
		case ok && s == "":
			return "", awsapi.Empty("RepositoryName", want)
		case !ok || !repositoryName.MatchString(s) || strings.HasSuffix(s, ".git"):
			return "", invalid(associationType, "RepositoryName", want)
		}
	}
	template, repository := awsapi.String(properties, "ApprovalRuleTemplateName"), awsapi.String(properties, "RepositoryName")
	if template == "" || repository == "" {
		return "", nil
	}
	return template + "|" + repository, nil
}

// split returns the template and the repository of an identifier.
func (h *ApprovalRuleTemplateAssociation) split(identifier string) (string, string, error) {
	template, repository, _ := strings.Cut(identifier, "|")
	if checked, err := h.Identifier(map[string]any{"ApprovalRuleTemplateName": template, "RepositoryName": repository}); err != nil || checked != identifier {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be ApprovalRuleTemplateName|RepositoryName", identifier, associationType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return template, repository, nil
}

// Read returns the association's properties, or ErrNotFound when AWS doesn't list the template for the repository.
func (h *ApprovalRuleTemplateAssociation) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	template, repository, err := h.split(identifier)
	if err != nil {
		return nil, err
	}
	pages := codecommit.NewListAssociatedApprovalRuleTemplatesForRepositoryPaginator(h.api, &codecommit.ListAssociatedApprovalRuleTemplatesForRepositoryInput{RepositoryName: aws.String(repository)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, awsapi.NotFound(err, repositoryNotFound)
		}
		if slices.Contains(page.ApprovalRuleTemplateNames, template) {
			return map[string]any{"ApprovalRuleTemplateName": template, "RepositoryName": repository}, nil
		}
	}
	return nil, native.ErrNotFound
}

// Create associates the template with the repository. AWS answers an association it already has as one it made, so
// the SDK's retries are safe.
func (h *ApprovalRuleTemplateAssociation) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier, err := h.Identifier(request.Properties)
	if err != nil {
		return "", err
	}
	if identifier == "" {
		return "", invalid(associationType, "ApprovalRuleTemplateName and RepositoryName", "set")
	}
	template, repository, _ := strings.Cut(identifier, "|")
	_, err = h.api.AssociateApprovalRuleTemplateWithRepository(ctx, &codecommit.AssociateApprovalRuleTemplateWithRepositoryInput{
		ApprovalRuleTemplateName: aws.String(template),
		RepositoryName:           aws.String(repository),
	}, inRegion(request.Region))
	if err == nil {
		return identifier, nil
	}
	err = awsapi.Rejected(err)
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	// AWS may have made the association when it didn't reject the call, such as when the response was lost.
	return identifier, err
}

// Update changes nothing: every property identifies the association, so UCP rejects a change to any of them before
// it calls the handler.
func (h *ApprovalRuleTemplateAssociation) Update(ctx context.Context, request native.UpdateRequest) error {
	_, err := h.Identifier(request.Desired)
	return err
}

// Delete disassociates the template from the repository. AWS answers a disassociation of a template the repository
// isn't associated with as one it made, and UCP reads the association before it deletes it.
func (h *ApprovalRuleTemplateAssociation) Delete(ctx context.Context, region string, identifier string) error {
	template, repository, err := h.split(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.DisassociateApprovalRuleTemplateFromRepository(ctx, &codecommit.DisassociateApprovalRuleTemplateFromRepositoryInput{
		ApprovalRuleTemplateName: aws.String(template),
		RepositoryName:           aws.String(repository),
	}, inRegion(region))
	return awsapi.Rejected(awsapi.NotFound(err, templateNotFound, repositoryNotFound))
}

// List returns the associations of every template in the region.
func (h *ApprovalRuleTemplateAssociation) List(ctx context.Context, region string) ([]native.Resource, error) {
	templates, err := templateNames(ctx, h.api, region)
	if err != nil {
		return nil, err
	}
	out := []native.Resource{}
	for _, template := range templates {
		repositories, err := h.repositories(ctx, region, template)
		switch {
		case errors.Is(err, native.ErrNotFound):
			// Deleted since AWS listed it.
			continue
		case err != nil:
			return nil, err
		}
		for _, repository := range repositories {
			out = append(out, native.Resource{
				Identifier: template + "|" + repository,
				Properties: map[string]any{"ApprovalRuleTemplateName": template, "RepositoryName": repository},
			})
		}
	}
	return out, nil
}

// repositories returns the repositories the template is associated with, or ErrNotFound when AWS doesn't have it.
func (h *ApprovalRuleTemplateAssociation) repositories(ctx context.Context, region string, template string) ([]string, error) {
	out := []string{}
	pages := codecommit.NewListRepositoriesForApprovalRuleTemplatePaginator(h.api, &codecommit.ListRepositoriesForApprovalRuleTemplateInput{ApprovalRuleTemplateName: aws.String(template)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, awsapi.NotFound(err, templateNotFound)
		}
		out = append(out, page.RepositoryNames...)
	}
	return out, nil
}

// Progress reads the association. A create is done once AWS lists it, and a delete once it no longer does.
func (h *ApprovalRuleTemplateAssociation) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	if _, err := h.Read(ctx, region, identifier); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: "associated", Waiting: "disassociated"}, nil
	}
	return native.Progress{Done: true, State: "associated"}, nil
}

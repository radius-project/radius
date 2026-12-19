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
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/codecommit"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
)

// addRepositories adds the fake's repositories to store.
func addRepositories(store *awsfake.CloudControl) {
	for _, name := range []string{testRepository, testOtherRepository} {
		store.Put(repositoryType, name, map[string]any{"RepositoryName": name})
	}
}

// templateMeta is what AWS keeps of a template that its properties don't hold.
// templatesOf returns the templates the repository is associated with, sorted.
func (f *fake) templatesOf(repository string) []string {
	out := []string{}
	for _, id := range f.store.List(associationType) {
		if template, r, _ := strings.Cut(id, "|"); r == repository {
			out = append(out, template)
		}
	}
	slices.Sort(out)
	return out
}

// checkRepository checks a repository name a call sends, and that AWS has the repository.
func (f *fake) checkRepository(name *string) error {
	switch {
	case name == nil || *name == "":
		return apiFault(repositoryRequired, "A repository name is required, but was not specified.")
	case !repositoryName.MatchString(*name) || strings.HasSuffix(*name, ".git"):
		return apiFault(invalidRepositoryName, "A specified repository name is not valid.")
	case f.store.Resource(repositoryType, *name) == nil:
		return apiFault(repositoryNotFound, *name+" for "+testAccount)
	}
	return nil
}

// target checks the template and the repository of an association or a disassociation.
func (f *fake) target(template *string, repository *string) error {
	if err := checkName(template); err != nil {
		return err
	}
	if f.store.Resource(templateType, *template) == nil {
		return f.notFound(*template)
	}
	return f.checkRepository(repository)
}

func (f *fake) AssociateApprovalRuleTemplateWithRepository(ctx context.Context, in *codecommit.AssociateApprovalRuleTemplateWithRepositoryInput, _ ...func(*codecommit.Options)) (*codecommit.AssociateApprovalRuleTemplateWithRepositoryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AssociateApprovalRuleTemplateWithRepository"); err != nil {
		return nil, err
	}
	if err := f.target(in.ApprovalRuleTemplateName, in.RepositoryName); err != nil {
		return nil, err
	}
	id := *in.ApprovalRuleTemplateName + "|" + *in.RepositoryName
	if f.store.Resource(associationType, id) != nil {
		return &codecommit.AssociateApprovalRuleTemplateWithRepositoryOutput{}, nil
	}
	if len(f.templatesOf(*in.RepositoryName)) >= repositoryTemplateQuota {
		return nil, apiFault(repositoryQuotaCode, "You cannot associate more than 25 approval rule templates with a repository.")
	}
	if err := f.change(func() {
		f.store.Put(associationType, id, map[string]any{"ApprovalRuleTemplateName": *in.ApprovalRuleTemplateName, "RepositoryName": *in.RepositoryName})
	}); err != nil {
		return nil, err
	}
	return &codecommit.AssociateApprovalRuleTemplateWithRepositoryOutput{}, nil
}

func (f *fake) DisassociateApprovalRuleTemplateFromRepository(ctx context.Context, in *codecommit.DisassociateApprovalRuleTemplateFromRepositoryInput, _ ...func(*codecommit.Options)) (*codecommit.DisassociateApprovalRuleTemplateFromRepositoryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DisassociateApprovalRuleTemplateFromRepository"); err != nil {
		return nil, err
	}
	if err := f.target(in.ApprovalRuleTemplateName, in.RepositoryName); err != nil {
		return nil, err
	}
	id := *in.ApprovalRuleTemplateName + "|" + *in.RepositoryName
	if f.store.Resource(associationType, id) == nil {
		return &codecommit.DisassociateApprovalRuleTemplateFromRepositoryOutput{}, nil
	}
	if err := f.change(func() { f.store.Remove(associationType, id) }); err != nil {
		return nil, err
	}
	return &codecommit.DisassociateApprovalRuleTemplateFromRepositoryOutput{}, nil
}

func (f *fake) ListAssociatedApprovalRuleTemplatesForRepository(ctx context.Context, in *codecommit.ListAssociatedApprovalRuleTemplatesForRepositoryInput, _ ...func(*codecommit.Options)) (*codecommit.ListAssociatedApprovalRuleTemplatesForRepositoryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListAssociatedApprovalRuleTemplatesForRepository"); err != nil {
		return nil, err
	}
	if err := f.checkRepository(in.RepositoryName); err != nil {
		return nil, err
	}
	listed, next, err := page(f.templatesOf(*in.RepositoryName), in.NextToken, in.MaxResults, repositoryTemplateQuota)
	if err != nil {
		return nil, err
	}
	return &codecommit.ListAssociatedApprovalRuleTemplatesForRepositoryOutput{ApprovalRuleTemplateNames: listed, NextToken: next}, nil
}

func (f *fake) ListRepositoriesForApprovalRuleTemplate(ctx context.Context, in *codecommit.ListRepositoriesForApprovalRuleTemplateInput, _ ...func(*codecommit.Options)) (*codecommit.ListRepositoriesForApprovalRuleTemplateOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListRepositoriesForApprovalRuleTemplate"); err != nil {
		return nil, err
	}
	if err := checkName(in.ApprovalRuleTemplateName); err != nil {
		return nil, err
	}
	if f.store.Resource(templateType, *in.ApprovalRuleTemplateName) == nil {
		return nil, f.notFound(*in.ApprovalRuleTemplateName)
	}
	listed, next, err := page(f.repositoriesOf(*in.ApprovalRuleTemplateName), in.NextToken, in.MaxResults, 100)
	if err != nil {
		return nil, err
	}
	return &codecommit.ListRepositoriesForApprovalRuleTemplateOutput{RepositoryNames: listed, NextToken: next}, nil
}

// rename renames the template outside Radius. AWS keeps the template's associations, under the new name.
func (f *fake) rename(old string, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	stored := f.store.Resource(templateType, old)
	stored["ApprovalRuleTemplateName"] = name
	f.store.Remove(templateType, old)
	f.store.Put(templateType, name, stored)
	f.meta[name] = f.metaOf(old)
	delete(f.meta, old)
	for _, repository := range f.repositoriesOf(old) {
		f.store.Remove(associationType, old+"|"+repository)
		f.store.Put(associationType, name+"|"+repository, map[string]any{"ApprovalRuleTemplateName": name, "RepositoryName": repository})
	}
}

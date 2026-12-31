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

package datazone

import (
	"context"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/aws-sdk-go-v2/service/datazone/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
)

// glossaryOf returns the glossary with the ID in the domain, or nil.
func (f *fakeAPI) glossaryOf(domain string, id string) map[string]any {
	return f.store.Resource(glossaryType, domain+"|"+id)
}

// glossaryNamed returns the ID of the glossary of the domain with the name, other than except, or "". AWS keeps
// glossary names unique in a domain, and case sensitive.
func (f *fakeAPI) glossaryNamed(domain string, name string, except string) string {
	for _, identifier := range f.store.List(glossaryType) {
		g := f.store.Resource(glossaryType, identifier)
		if g["DomainIdentifier"] == domain && g["Name"] == name && g["Id"] != except {
			return awsapi.String(g, "Id")
		}
	}
	return ""
}

// hasTerms reports whether the glossary has terms.
func (f *fakeAPI) hasTerms(domain string, id string) bool {
	return slices.ContainsFunc(f.store.List(termType), func(identifier string) bool {
		t := f.store.Resource(termType, identifier)
		return t["DomainIdentifier"] == domain && t["GlossaryIdentifier"] == id
	})
}

// checkGlossaryValues checks the values a create or an update of a glossary sends.
func checkGlossaryValues(name *string, description *string, status types.GlossaryStatus) error {
	if err := checkLength("name", name, 1, 256); err != nil {
		return err
	}
	// The model allows an empty description, but AWS rejects one, as a run against real AWS showed.
	if err := checkLength("description", description, 1, 4096); err != nil {
		return err
	}
	if status != "" && !slices.Contains(types.GlossaryStatus("").Values(), status) {
		return fault(validationCode, "status must be ENABLED or DISABLED")
	}
	return nil
}

func (f *fakeAPI) CreateGlossary(ctx context.Context, in *datazone.CreateGlossaryInput, _ ...func(*datazone.Options)) (*datazone.CreateGlossaryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateGlossary"); err != nil {
		return nil, err
	}
	if err := project(in.DomainIdentifier, in.OwningProjectIdentifier); err != nil {
		return nil, err
	}
	domain := *in.DomainIdentifier
	if in.OwningProjectIdentifier == nil || in.Name == nil {
		return nil, fault(validationCode, "owningProjectIdentifier and name are required")
	}
	if err := checkGlossaryValues(in.Name, in.Description, in.Status); err != nil {
		return nil, err
	}
	if len(in.UsageRestrictions) > 0 {
		if len(in.UsageRestrictions) != 1 || in.UsageRestrictions[0] != types.GlossaryUsageRestrictionAssetGovernedTerms {
			return nil, fault(validationCode, "usageRestrictions must be [ASSET_GOVERNED_TERMS]")
		}
		if !fakeDomains[domain] {
			return nil, fault(validationCode, "Glossary UsageRestriction is only available for V2 domains")
		}
	}
	request := *in
	request.ClientToken = nil
	id, err := f.token(domain, in.ClientToken, "CreateGlossary", request)
	if err != nil {
		return nil, err
	}
	if id == "" {
		if other := f.glossaryNamed(domain, *in.Name, ""); other != "" {
			return nil, fault(conflictCode, "Conflict with businessGlossary %s", other)
		}
		id = f.newID("g")
		status := in.Status
		if status == "" {
			status = types.GlossaryStatusEnabled
		}
		f.madeAt[domain+"|"+id] = records.Now()
		f.store.Put(glossaryType, domain+"|"+id, glossaryProperties(&datazone.GetGlossaryOutput{
			DomainId:          in.DomainIdentifier,
			Id:                aws.String(id),
			OwningProjectId:   in.OwningProjectIdentifier,
			Name:              in.Name,
			Description:       in.Description,
			Status:            status,
			UsageRestrictions: in.UsageRestrictions,
		}))
		f.keepToken(domain, in.ClientToken, "CreateGlossary", request, id)
	}
	// AWS answers a token sent again with the first create's ID, even once that glossary is gone.
	return &datazone.CreateGlossaryOutput{DomainId: in.DomainIdentifier, Id: aws.String(id), Name: in.Name, OwningProjectId: in.OwningProjectIdentifier}, nil
}

// readGlossary returns the glossary a call names, or AWS's error.
func (f *fakeAPI) readGlossary(domain *string, id *string) (map[string]any, error) {
	if err := project(domain, nil); err != nil {
		return nil, err
	}
	if id == nil || !resourceID.MatchString(*id) {
		return nil, fault(validationCode, "identifier must match [a-zA-Z0-9_-]{1,36}")
	}
	g := f.glossaryOf(*domain, *id)
	if g == nil {
		return nil, fault(notFoundCode, "The given Glossary doesn't exist.")
	}
	return g, nil
}

func (f *fakeAPI) GetGlossary(ctx context.Context, in *datazone.GetGlossaryInput, _ ...func(*datazone.Options)) (*datazone.GetGlossaryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetGlossary"); err != nil {
		return nil, err
	}
	g, err := f.readGlossary(in.DomainIdentifier, in.Identifier)
	if err != nil {
		return nil, err
	}
	out := &datazone.GetGlossaryOutput{
		DomainId:        in.DomainIdentifier,
		Id:              in.Identifier,
		OwningProjectId: aws.String(awsapi.String(g, "OwningProjectIdentifier")),
		Name:            aws.String(awsapi.String(g, "Name")),
		Status:          types.GlossaryStatus(awsapi.String(g, "Status")),
	}
	if d, ok := g["Description"].(string); ok {
		out.Description = aws.String(d)
	}
	for _, r := range awsapi.Strings(g, "UsageRestrictions") {
		out.UsageRestrictions = append(out.UsageRestrictions, types.GlossaryUsageRestriction(r))
	}
	return out, nil
}

func (f *fakeAPI) UpdateGlossary(ctx context.Context, in *datazone.UpdateGlossaryInput, _ ...func(*datazone.Options)) (*datazone.UpdateGlossaryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateGlossary"); err != nil {
		return nil, err
	}
	g, err := f.readGlossary(in.DomainIdentifier, in.Identifier)
	if err != nil {
		return nil, err
	}
	if err := checkGlossaryValues(in.Name, in.Description, in.Status); err != nil {
		return nil, err
	}
	if in.Name != nil {
		if other := f.glossaryNamed(*in.DomainIdentifier, *in.Name, *in.Identifier); other != "" {
			return nil, fault(conflictCode, "Conflict with businessGlossary %s", other)
		}
		g["Name"] = *in.Name
	}
	if in.Description != nil {
		g["Description"] = *in.Description
	}
	if in.Status != "" {
		g["Status"] = string(in.Status)
	}
	f.store.Put(glossaryType, *in.DomainIdentifier+"|"+*in.Identifier, g)
	return &datazone.UpdateGlossaryOutput{DomainId: in.DomainIdentifier, Id: in.Identifier, Name: aws.String(awsapi.String(g, "Name"))}, nil
}

func (f *fakeAPI) DeleteGlossary(ctx context.Context, in *datazone.DeleteGlossaryInput, _ ...func(*datazone.Options)) (*datazone.DeleteGlossaryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteGlossary"); err != nil {
		return nil, err
	}
	g, err := f.readGlossary(in.DomainIdentifier, in.Identifier)
	if awsapi.HasCode(err, notFoundCode) {
		return nil, fault(notFoundCode, "Requested businessGlossary cannot be found in domain")
	} else if err != nil {
		return nil, err
	}
	if g["Status"] != statusDisabled {
		return nil, fault(validationCode, "Glossary must be DISABLED for deletion")
	}
	if f.hasTerms(*in.DomainIdentifier, *in.Identifier) {
		return nil, fault(conflictCode, "Glossary can't be deleted while having glossary terms attached")
	}
	f.remove(glossaryType, *in.DomainIdentifier+"|"+*in.Identifier)
	return &datazone.DeleteGlossaryOutput{}, nil
}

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
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/aws-sdk-go-v2/service/datazone/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
)

// termOf returns the term with the ID in the domain, or nil.
func (f *fakeAPI) termOf(domain string, id string) map[string]any {
	return f.store.Resource(termType, domain+"|"+id)
}

// relatable reports whether a term can relate to the term with the ID in the domain: one of the store or a kind.
func (f *fakeAPI) relatable(domain string, id string) bool {
	return f.kinds[domain+"|"+id] || f.termOf(domain, id) != nil
}

// termNamed returns the ID of the term of the glossary with the name, other than except, or "". AWS keeps term names
// unique in a glossary, and lets terms of other glossaries have the same name.
func (f *fakeAPI) termNamed(domain string, glossary string, name string, except string) string {
	for _, identifier := range f.store.List(termType) {
		t := f.store.Resource(termType, identifier)
		if t["DomainIdentifier"] == domain && t["GlossaryIdentifier"] == glossary && t["Name"] == name && t["Id"] != except {
			return awsapi.String(t, "Id")
		}
	}
	return ""
}

// relatedBy returns the terms of the domain whose relations name the term, which AWS deletes no term while there are.
func (f *fakeAPI) relatedBy(domain string, id string) []string {
	out := []string{}
	for _, identifier := range f.store.List(termType) {
		t := f.store.Resource(termType, identifier)
		relations, _ := t["TermRelations"].(map[string]any)
		if t["DomainIdentifier"] == domain && (slices.Contains(awsapi.Strings(relations, "IsA"), id) || slices.Contains(awsapi.Strings(relations, "Classifies"), id)) {
			out = append(out, awsapi.String(t, "Id"))
		}
	}
	slices.Sort(out)
	return out
}

// checkTermValues checks the values a create or an update of a term sends. self is the term an update changes, or "".
func (f *fakeAPI) checkTermValues(domain string, self string, name *string, short *string, long *string, status types.GlossaryTermStatus, relations *types.TermRelations) error {
	if err := checkLength("name", name, 1, 256); err != nil {
		return err
	}
	// The model allows empty descriptions, but AWS rejects them, as a run against real AWS showed.
	if err := checkLength("shortDescription", short, 1, 1024); err != nil {
		return err
	}
	if err := checkLength("longDescription", long, 1, 4096); err != nil {
		return err
	}
	if status != "" && !slices.Contains(types.GlossaryTermStatus("").Values(), status) {
		return fault(validationCode, "status must be ENABLED or DISABLED")
	}
	if relations == nil {
		return nil
	}
	for _, ids := range [][]string{relations.IsA, relations.Classifies} {
		if ids != nil && (len(ids) < 1 || len(ids) > maxRelations) {
			return fault(validationCode, "each list of termRelations must have 1 to 10 terms")
		}
		for i, id := range ids {
			if slices.Contains(ids[:i], id) {
				return fault(validationCode, "glossaryTerm with duplicate value is not allowed")
			}
			// AWS's docs don't say whether a term can relate to itself, so the fake rejects it.
			if id == self {
				return fault(validationCode, "a glossary term can't relate to itself")
			}
			if !resourceID.MatchString(id) || !f.relatable(domain, id) {
				return fault(notFoundCode, "glossaryTerm %s not found", id)
			}
		}
	}
	return nil
}

// relationsOf returns relations in the term's property format, or nil when they name no term.
func relationsOf(relations *types.TermRelations) map[string]any {
	if relations == nil {
		return nil
	}
	out := map[string]any{}
	for name, ids := range map[string][]string{"IsA": relations.IsA, "Classifies": relations.Classifies} {
		if len(ids) > 0 {
			list := []any{}
			for _, id := range ids {
				list = append(list, id)
			}
			out[name] = list
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (f *fakeAPI) CreateGlossaryTerm(ctx context.Context, in *datazone.CreateGlossaryTermInput, _ ...func(*datazone.Options)) (*datazone.CreateGlossaryTermOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateGlossaryTerm"); err != nil {
		return nil, err
	}
	if err := project(in.DomainIdentifier, nil); err != nil {
		return nil, err
	}
	domain := *in.DomainIdentifier
	if in.GlossaryIdentifier == nil || in.Name == nil {
		return nil, fault(validationCode, "glossaryIdentifier and name are required")
	}
	if !resourceID.MatchString(*in.GlossaryIdentifier) {
		return nil, fault(validationCode, "glossaryIdentifier must match [a-zA-Z0-9_-]{1,36}")
	}
	if err := f.checkTermValues(domain, "", in.Name, in.ShortDescription, in.LongDescription, in.Status, in.TermRelations); err != nil {
		return nil, err
	}
	request := *in
	request.ClientToken = nil
	id, err := f.token(domain, in.ClientToken, "CreateGlossaryTerm", request)
	if err != nil {
		return nil, err
	}
	if id == "" {
		if f.glossaryOf(domain, *in.GlossaryIdentifier) == nil {
			return nil, fault(notFoundCode, "The given Glossary doesn't exist.")
		}
		if other := f.termNamed(domain, *in.GlossaryIdentifier, *in.Name, ""); other != "" {
			return nil, fault(conflictCode, "Conflict with glossaryTerm %s", other)
		}
		id = f.newID("t")
		status := in.Status
		if status == "" {
			status = types.GlossaryTermStatusEnabled
		}
		t := termProperties(&datazone.GetGlossaryTermOutput{
			DomainId:         in.DomainIdentifier,
			Id:               aws.String(id),
			GlossaryId:       in.GlossaryIdentifier,
			Name:             in.Name,
			ShortDescription: in.ShortDescription,
			LongDescription:  in.LongDescription,
			Status:           status,
		})
		if relations := relationsOf(in.TermRelations); relations != nil {
			t["TermRelations"] = relations
		}
		f.madeAt[domain+"|"+id] = records.Now()
		f.store.Put(termType, domain+"|"+id, t)
		f.keepToken(domain, in.ClientToken, "CreateGlossaryTerm", request, id)
	}
	// AWS answers a token sent again with the first create's ID, even once that term is gone.
	return &datazone.CreateGlossaryTermOutput{DomainId: in.DomainIdentifier, GlossaryId: in.GlossaryIdentifier, Id: aws.String(id), Name: in.Name}, nil
}

// readTerm returns the term a call names, or AWS's error.
func (f *fakeAPI) readTerm(domain *string, id *string) (map[string]any, error) {
	if err := project(domain, nil); err != nil {
		return nil, err
	}
	if id == nil || !resourceID.MatchString(*id) {
		return nil, fault(validationCode, "identifier must match [a-zA-Z0-9_-]{1,36}")
	}
	t := f.termOf(*domain, *id)
	if t == nil {
		return nil, fault(notFoundCode, "The given GlossaryTerm doesn't exist.")
	}
	return t, nil
}

func (f *fakeAPI) GetGlossaryTerm(ctx context.Context, in *datazone.GetGlossaryTermInput, _ ...func(*datazone.Options)) (*datazone.GetGlossaryTermOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetGlossaryTerm"); err != nil {
		return nil, err
	}
	t, err := f.readTerm(in.DomainIdentifier, in.Identifier)
	if err != nil {
		return nil, err
	}
	out := &datazone.GetGlossaryTermOutput{
		DomainId:   in.DomainIdentifier,
		Id:         in.Identifier,
		GlossaryId: aws.String(awsapi.String(t, "GlossaryIdentifier")),
		Name:       aws.String(awsapi.String(t, "Name")),
		Status:     types.GlossaryTermStatus(awsapi.String(t, "Status")),
		// AWS returns {} for a term without relations.
		TermRelations: &types.TermRelations{},
	}
	if s, ok := t["ShortDescription"].(string); ok {
		out.ShortDescription = aws.String(s)
	}
	if s, ok := t["LongDescription"].(string); ok {
		out.LongDescription = aws.String(s)
	}
	relations, _ := t["TermRelations"].(map[string]any)
	out.TermRelations.IsA = nilIfEmpty(awsapi.Strings(relations, "IsA"))
	out.TermRelations.Classifies = nilIfEmpty(awsapi.Strings(relations, "Classifies"))
	return out, nil
}

// nilIfEmpty returns nil for an empty list, as AWS leaves out a list that names no term.
func nilIfEmpty(list []string) []string {
	if len(list) == 0 {
		return nil
	}
	return list
}

func (f *fakeAPI) UpdateGlossaryTerm(ctx context.Context, in *datazone.UpdateGlossaryTermInput, _ ...func(*datazone.Options)) (*datazone.UpdateGlossaryTermOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateGlossaryTerm"); err != nil {
		return nil, err
	}
	t, err := f.readTerm(in.DomainIdentifier, in.Identifier)
	if err != nil {
		return nil, err
	}
	domain := *in.DomainIdentifier
	if err := f.checkTermValues(domain, *in.Identifier, in.Name, in.ShortDescription, in.LongDescription, in.Status, in.TermRelations); err != nil {
		return nil, err
	}
	glossary := awsapi.String(t, "GlossaryIdentifier")
	if in.GlossaryIdentifier != nil {
		if !resourceID.MatchString(*in.GlossaryIdentifier) || f.glossaryOf(domain, *in.GlossaryIdentifier) == nil {
			return nil, fault(notFoundCode, "The given Glossary doesn't exist.")
		}
		glossary = *in.GlossaryIdentifier
	}
	name := awsapi.String(t, "Name")
	if in.Name != nil {
		name = *in.Name
	}
	if other := f.termNamed(domain, glossary, name, *in.Identifier); other != "" {
		return nil, fault(conflictCode, "Conflict with glossaryTerm %s", other)
	}
	t["GlossaryIdentifier"], t["Name"] = glossary, name
	for key, value := range map[string]*string{"ShortDescription": in.ShortDescription, "LongDescription": in.LongDescription} {
		if value != nil {
			t[key] = *value
		}
	}
	if in.Status != "" {
		t["Status"] = string(in.Status)
	}
	// AWS replaces the relations as a whole, so {} removes them all.
	if in.TermRelations != nil {
		delete(t, "TermRelations")
		if relations := relationsOf(in.TermRelations); relations != nil {
			t["TermRelations"] = relations
		}
	}
	f.store.Put(termType, domain+"|"+*in.Identifier, t)
	return &datazone.UpdateGlossaryTermOutput{DomainId: in.DomainIdentifier, Id: in.Identifier, GlossaryId: aws.String(glossary), Name: aws.String(name)}, nil
}

func (f *fakeAPI) DeleteGlossaryTerm(ctx context.Context, in *datazone.DeleteGlossaryTermInput, _ ...func(*datazone.Options)) (*datazone.DeleteGlossaryTermOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteGlossaryTerm"); err != nil {
		return nil, err
	}
	t, err := f.readTerm(in.DomainIdentifier, in.Identifier)
	if awsapi.HasCode(err, notFoundCode) {
		return nil, fault(notFoundCode, "Requested glossaryTerm cannot be found in domain")
	} else if err != nil {
		return nil, err
	}
	if t["Status"] != statusDisabled {
		return nil, fault(validationCode, "Can't delete an Enabled glossary term")
	}
	if related := f.relatedBy(*in.DomainIdentifier, *in.Identifier); len(related) > 0 {
		return nil, fault(validationCode, "Glossary term '%s' is referenced by these glossary terms: %s. Please remove all references before deleting.", *in.Identifier, strings.Join(related, ", "))
	}
	f.remove(termType, *in.DomainIdentifier+"|"+*in.Identifier)
	return &datazone.DeleteGlossaryTermOutput{}, nil
}

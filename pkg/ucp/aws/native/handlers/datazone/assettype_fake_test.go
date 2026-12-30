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
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/aws-sdk-go-v2/service/datazone/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// testFormType is a metadata form type AWS manages in every domain, with its revisions, and commonFormType the
	// form type of commonForm.
	testFormType   = "amazon.datazone.SuggestionFormType"
	commonFormType = "amazon.datazone.AssetCommonDetailsFormType"
)

// fakeFormTypes are the metadata form types of the fake's domains, with their revisions.
var fakeFormTypes = map[string][]string{testFormType: {"3", "4"}, "amazon.datazone.GlueTableFormType": {"13"}}

// checkForms checks the forms of an asset type a create sends.
func checkForms(forms map[string]types.FormEntryInput) error {
	if forms == nil {
		return fault(validationCode, "formsInput is required")
	}
	if len(forms) > maxForms {
		return fault(validationCode, "Value at 'formsInput' failed to satisfy constraint: Member must have length less than or equal to 10")
	}
	for name, form := range forms {
		// The model allows a name of 1 to 128 characters, but AWS took only names of 2 or more, without a dot or a
		// hyphen, in a run against real AWS.
		if !lengthBetween(2, 128)(name) || !typeName.MatchString(name) {
			return fault(validationCode, "Form key does not match required pattern ^([a-zA-Z_][a-zA-Z0-9_]+|\\$literal)$")
		}
		if name == commonForm {
			return fault(validationCode, "The use of form name: AssetCommonDetailsForm is prohibited. Please use a different form name.")
		}
		if form.TypeIdentifier == nil || form.TypeRevision == nil {
			return fault(validationCode, "typeIdentifier and typeRevision are required")
		}
		if err := checkLength("typeIdentifier", form.TypeIdentifier, 1, 385); err != nil {
			return err
		}
		if err := checkLength("typeRevision", form.TypeRevision, 1, 64); err != nil {
			return err
		}
		revisions, ok := fakeFormTypes[*form.TypeIdentifier]
		if !ok || !slices.Contains(revisions, *form.TypeRevision) {
			return fault(validationCode, `{"message":"Object type Form#%s with version %s not found"}`, *form.TypeIdentifier, *form.TypeRevision)
		}
	}
	return nil
}

func (f *fakeAPI) CreateAssetType(ctx context.Context, in *datazone.CreateAssetTypeInput, _ ...func(*datazone.Options)) (*datazone.CreateAssetTypeOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateAssetType"); err != nil {
		return nil, err
	}
	if err := project(in.DomainIdentifier, in.OwningProjectIdentifier); err != nil {
		return nil, err
	}
	if in.Name == nil || in.OwningProjectIdentifier == nil {
		return nil, fault(validationCode, "name and owningProjectIdentifier are required")
	}
	if err := checkLength("name", in.Name, 1, 256); err != nil {
		return nil, err
	}
	// The model allows any name of 1 to 256 characters, but AWS took only names of 2 to 231 letters, digits, and
	// underscores in a run against real AWS.
	if !lengthBetween(2, 231)(*in.Name) || !typeName.MatchString(*in.Name) {
		return nil, fault(validationCode, "Validation error while getting ENTITY_TYPE in domain")
	}
	if err := checkLength("description", in.Description, 0, 2048); err != nil {
		return nil, err
	}
	if err := checkForms(in.FormsInput); err != nil {
		return nil, err
	}
	identifier := *in.DomainIdentifier + "|" + *in.Name
	f.revision[identifier]++
	revision := strconv.Itoa(f.revision[identifier])
	out := &datazone.GetAssetTypeOutput{
		DomainId:        in.DomainIdentifier,
		Name:            in.Name,
		OwningProjectId: in.OwningProjectIdentifier,
		Description:     in.Description,
		Revision:        aws.String(revision),
		FormsOutput:     map[string]types.FormEntryOutput{commonForm: {TypeName: aws.String(commonFormType), TypeRevision: aws.String("8"), Required: aws.Bool(false)}},
	}
	for name, form := range in.FormsInput {
		out.FormsOutput[name] = types.FormEntryOutput{TypeName: form.TypeIdentifier, TypeRevision: form.TypeRevision, Required: aws.Bool(aws.ToBool(form.Required))}
	}
	properties := assetTypeProperties(out)
	f.revisions[identifier] = append(f.revisions[identifier], properties)
	f.store.Put(assetTypeType, identifier, properties)
	return &datazone.CreateAssetTypeOutput{DomainId: in.DomainIdentifier, Name: in.Name, Revision: aws.String(revision), FormsOutput: out.FormsOutput}, nil
}

func (f *fakeAPI) GetAssetType(ctx context.Context, in *datazone.GetAssetTypeInput, _ ...func(*datazone.Options)) (*datazone.GetAssetTypeOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetAssetType"); err != nil {
		return nil, err
	}
	if err := project(in.DomainIdentifier, nil); err != nil {
		return nil, err
	}
	if in.Identifier == nil || !lengthBetween(1, 513)(*in.Identifier) {
		return nil, fault(validationCode, "identifier must have 1 to 513 characters")
	}
	identifier := *in.DomainIdentifier + "|" + *in.Identifier
	a := f.store.Resource(assetTypeType, identifier)
	if a == nil {
		return nil, fault(notFoundCode, "The given AssetType doesn't exist.")
	}
	if in.Revision != nil {
		a = nil
		for _, revision := range f.revisions[identifier] {
			if revision["Revision"] == *in.Revision {
				a = revision
			}
		}
		if a == nil {
			return nil, fault(notFoundCode, "The given AssetType doesn't exist.")
		}
	}
	out := &datazone.GetAssetTypeOutput{
		DomainId:        in.DomainIdentifier,
		Name:            in.Identifier,
		OwningProjectId: aws.String(awsapi.String(a, "OwningProjectIdentifier")),
		Revision:        aws.String(awsapi.String(a, "Revision")),
		FormsOutput:     map[string]types.FormEntryOutput{commonForm: {TypeName: aws.String(commonFormType), TypeRevision: aws.String("8"), Required: aws.Bool(false)}},
	}
	if d, ok := a["Description"].(string); ok {
		out.Description = aws.String(d)
	}
	forms, _ := a["FormsInput"].(map[string]any)
	for name, value := range forms {
		form, _ := value.(map[string]any)
		required, _ := form["Required"].(bool)
		out.FormsOutput[name] = types.FormEntryOutput{
			TypeName:     aws.String(awsapi.String(form, "TypeIdentifier")),
			TypeRevision: aws.String(awsapi.String(form, "TypeRevision")),
			Required:     aws.Bool(required),
		}
	}
	return out, nil
}

func (f *fakeAPI) DeleteAssetType(ctx context.Context, in *datazone.DeleteAssetTypeInput, _ ...func(*datazone.Options)) (*datazone.DeleteAssetTypeOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteAssetType"); err != nil {
		return nil, err
	}
	if err := project(in.DomainIdentifier, nil); err != nil {
		return nil, err
	}
	if in.Identifier == nil {
		return nil, fault(validationCode, "identifier is required")
	}
	identifier := *in.DomainIdentifier + "|" + *in.Identifier
	if f.store.Resource(assetTypeType, identifier) == nil {
		return nil, fault(notFoundCode, "Requested AssetType cannot be found in domain")
	}
	if f.assets[identifier] > 0 {
		return nil, fault(conflictCode, "AssetType can't be deleted while having Assets attached")
	}
	f.store.Remove(assetTypeType, identifier)
	delete(f.revisions, identifier)
	// AWS numbers the revisions of a later create with the same name on from the deleted ones, skipping one.
	f.revision[identifier]++
	return &datazone.DeleteAssetTypeOutput{}, nil
}

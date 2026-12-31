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
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/aws-sdk-go-v2/service/datazone/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	assetTypeType = "AWS::DataZone::AssetType"

	// commonForm is the form AWS adds to every asset type, under a name a template can't use.
	commonForm = "AssetCommonDetailsForm"

	// maxForms is how many forms an asset type can have, not counting commonForm.
	maxForms = 10
)

// AssetTypeAPI is the part of the DataZone client AssetType uses.
type AssetTypeAPI interface {
	CreateAssetType(ctx context.Context, params *datazone.CreateAssetTypeInput, optFns ...func(*datazone.Options)) (*datazone.CreateAssetTypeOutput, error)
	GetAssetType(ctx context.Context, params *datazone.GetAssetTypeInput, optFns ...func(*datazone.Options)) (*datazone.GetAssetTypeOutput, error)
	DeleteAssetType(ctx context.Context, params *datazone.DeleteAssetTypeInput, optFns ...func(*datazone.Options)) (*datazone.DeleteAssetTypeOutput, error)
}

var (
	_ native.Handler       = (*AssetType)(nil)
	_ native.Validator     = (*AssetType)(nil)
	_ native.CreateChecker = (*AssetType)(nil)

	// typeName is the form of an asset type's name and of a form's name: letters, digits, and underscores, starting
	// with a letter, or with underscores and then a letter or digit. AWS took no other names in a run against real
	// AWS, such as names with a dot, a hyphen, or only underscores, though the API reference allows more.
	typeName = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9_]*|_+[a-zA-Z0-9][a-zA-Z0-9_]*)$`)

	// formTypeName is the form of a metadata form type's name, from the AWS API reference.
	formTypeName = regexp.MustCompile(`^[a-zA-Z0-9_]([a-zA-Z0-9_.]*[a-zA-Z0-9_])?$`)

	// assetTypeRules are the rules of an asset type's string properties. AWS took names of 2 to 231 characters in a
	// run against real AWS, though the API reference allows 1 to 256.
	assetTypeRules = []awsapi.StringRule{
		{Name: "DomainIdentifier", Want: "the ID of a DataZone domain, such as dzd-1a2b3c4d5e6f7g", Valid: domainID.MatchString},
		{Name: "Name", Want: "2 to 231 letters, digits, and underscores, starting with a letter, or with underscores and a letter or digit", Valid: func(s string) bool {
			return lengthBetween(2, 231)(s) && typeName.MatchString(s)
		}},
		{Name: "OwningProjectIdentifier", Want: "the ID of a DataZone project", Valid: resourceID.MatchString},
	}
)

// AssetType serves AWS::DataZone::AssetType: a custom asset type in a DataZone domain. Its identifier is
// DomainIdentifier and Name joined with "|", which the template gives. AWS keeps revisions of an asset type and has no
// call that changes one: CreateAssetType with the name of an asset type the domain has makes a new revision with the
// values it sends, so an update makes a new revision with the update applied. A delete deletes every revision. A lost
// create counts as the asset type's only when nothing shows another writer made or changed it (see MadeByCreate).
type AssetType struct {
	api AssetTypeAPI
}

// NewAssetType returns the handler for DataZone asset types.
func NewAssetType(api AssetTypeAPI) *AssetType {
	return &AssetType{api: api}
}

// TypeName returns AWS::DataZone::AssetType.
func (h *AssetType) TypeName() string {
	return assetTypeType
}

// Options returns how UCP uses the handler.
func (h *AssetType) Options() native.Options {
	return native.Options{
		List:             native.ListNone,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: getVisibility,
	}
}

// Validate checks the template's values, so UCP rejects one AWS wouldn't take before it saves anything.
func (h *AssetType) Validate(properties map[string]any) error {
	if err := awsapi.CheckStrings(assetTypeType, properties, assetTypeRules...); err != nil {
		return err
	}
	if value, ok := properties["Description"]; ok && value != nil {
		if s, ok := value.(string); !ok || !lengthBetween(0, 2048)(s) {
			return awsapi.Invalid(assetTypeType, "Description", "at most 2048 characters")
		}
	}
	_, err := formsInput(properties)
	return err
}

// formsInput returns the template's FormsInput, which is empty when the template leaves it out.
func formsInput(properties map[string]any) (map[string]types.FormEntryInput, error) {
	out := map[string]types.FormEntryInput{}
	value, ok := properties["FormsInput"]
	if !ok || value == nil {
		return out, nil
	}
	forms, ok := value.(map[string]any)
	if !ok || len(forms) > maxForms {
		return nil, awsapi.Invalid(assetTypeType, "FormsInput", "an object of up to 10 forms by name")
	}
	for name, value := range forms {
		if !lengthBetween(2, 128)(name) || !typeName.MatchString(name) || name == commonForm {
			return nil, awsapi.Invalid(assetTypeType, "FormsInput", "an object whose form names have 2 to 128 letters, digits, and underscores, "+
				"start with a letter, or with underscores and a letter or digit, and aren't "+commonForm)
		}
		entry, ok := value.(map[string]any)
		path := "FormsInput/" + name
		if !ok {
			return nil, awsapi.Invalid(assetTypeType, path, "an object with TypeIdentifier, TypeRevision, and Required")
		}
		for key := range entry {
			if !slices.Contains([]string{"TypeIdentifier", "TypeRevision", "Required"}, key) {
				return nil, awsapi.Invalid(assetTypeType, path, "an object with TypeIdentifier, TypeRevision, and Required")
			}
		}
		identifier, revision := stringOf(entry, "TypeIdentifier"), stringOf(entry, "TypeRevision")
		switch {
		case identifier == nil || !lengthBetween(1, 385)(*identifier) || !formTypeName.MatchString(*identifier):
			return nil, awsapi.Invalid(assetTypeType, path+"/TypeIdentifier", "the name of a metadata form type, such as amazon.datazone.SuggestionFormType")
		case revision == nil || !lengthBetween(1, 64)(*revision):
			return nil, awsapi.Invalid(assetTypeType, path+"/TypeRevision", "a revision of 1 to 64 characters")
		}
		form := types.FormEntryInput{TypeIdentifier: identifier, TypeRevision: revision}
		if required, ok := entry["Required"]; ok && required != nil {
			b, ok := required.(bool)
			if !ok {
				return nil, awsapi.Invalid(assetTypeType, path+"/Required", "true or false")
			}
			form.Required = aws.Bool(b)
		}
		out[name] = form
	}
	return out, nil
}

// splitAssetTypeID returns the domain and the name of an identifier.
func splitAssetTypeID(identifier string) (string, string, error) {
	return splitID(assetTypeType, identifier, "Name", func(name string) bool {
		return lengthBetween(2, 231)(name) && typeName.MatchString(name)
	})
}

// get returns the latest revision of the asset type, or ErrNotFound.
func (h *AssetType) get(ctx context.Context, region string, identifier string) (*datazone.GetAssetTypeOutput, error) {
	domain, name, err := splitAssetTypeID(identifier)
	if err != nil {
		return nil, err
	}
	out, err := h.api.GetAssetType(ctx, &datazone.GetAssetTypeInput{DomainIdentifier: aws.String(domain), Identifier: aws.String(name)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFoundCode)
	}
	return out, nil
}

// assetTypeProperties returns the properties of an asset type as AWS returns it, without the form AWS adds to every
// asset type. FormsInput is always there, and every form has Required, which AWS returns as false for a form the
// template didn't make required.
func assetTypeProperties(a *datazone.GetAssetTypeOutput) map[string]any {
	forms := map[string]any{}
	for name, form := range a.FormsOutput {
		if name == commonForm {
			continue
		}
		forms[name] = map[string]any{
			"TypeIdentifier": aws.ToString(form.TypeName),
			"TypeRevision":   aws.ToString(form.TypeRevision),
			"Required":       aws.ToBool(form.Required),
		}
	}
	properties := map[string]any{
		"DomainIdentifier":        aws.ToString(a.DomainId),
		"Name":                    aws.ToString(a.Name),
		"OwningProjectIdentifier": aws.ToString(a.OwningProjectId),
		"Revision":                aws.ToString(a.Revision),
		"FormsInput":              forms,
	}
	if d := aws.ToString(a.Description); d != "" {
		properties["Description"] = d
	}
	return properties
}

// Read returns the properties of the asset type's latest revision.
func (h *AssetType) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	a, err := h.get(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return assetTypeProperties(a), nil
}

// createInput returns the CreateAssetType input for the template, which AWS takes as the whole revision.
func createInput(properties map[string]any) (*datazone.CreateAssetTypeInput, error) {
	domain, name, project := stringOf(properties, "DomainIdentifier"), stringOf(properties, "Name"), stringOf(properties, "OwningProjectIdentifier")
	if domain == nil || name == nil || project == nil {
		return nil, awsapi.Invalid(assetTypeType, "DomainIdentifier, Name, and OwningProjectIdentifier", "set")
	}
	forms, err := formsInput(properties)
	if err != nil {
		return nil, err
	}
	return &datazone.CreateAssetTypeInput{
		DomainIdentifier:        domain,
		Name:                    name,
		OwningProjectIdentifier: project,
		Description:             stringOf(properties, "Description"),
		FormsInput:              forms,
	}, nil
}

// sendOnce makes the SDK send CreateAssetType once. The call takes no idempotency token, so a retry after a response
// that was lost would make another revision. UCP saves the identifier before the create, and reads AWS by it instead.
func sendOnce(o *datazone.Options) {
	o.RetryMaxAttempts = 1
}

// Create creates the asset type, sending CreateAssetType once (see sendOnce).
func (h *AssetType) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if !request.FromRecord {
		if err := h.Validate(request.Properties); err != nil {
			return "", err
		}
	}
	input, err := createInput(request.Properties)
	if err != nil {
		return "", err
	}
	identifier := *input.DomainIdentifier + "|" + *input.Name
	if _, err := h.api.CreateAssetType(ctx, input, inRegion(request.Region), sendOnce); err != nil {
		return "", awsapi.Rejected(err)
	}
	return identifier, nil
}

// sameRevision reports whether the latest revision has the values input sends, so an update sent again, such as
// after its response was lost, makes no second revision.
func sameRevision(a *datazone.GetAssetTypeOutput, input *datazone.CreateAssetTypeInput) bool {
	if aws.ToString(a.OwningProjectId) != aws.ToString(input.OwningProjectIdentifier) || aws.ToString(a.Description) != aws.ToString(input.Description) {
		return false
	}
	forms := maps.Clone(a.FormsOutput)
	delete(forms, commonForm)
	if len(forms) != len(input.FormsInput) {
		return false
	}
	for name, want := range input.FormsInput {
		got, ok := forms[name]
		if !ok || aws.ToString(got.TypeName) != aws.ToString(want.TypeIdentifier) || aws.ToString(got.TypeRevision) != aws.ToString(want.TypeRevision) ||
			aws.ToBool(got.Required) != aws.ToBool(want.Required) {
			return false
		}
	}
	return true
}

// MadeByCreate reports whether the asset type is what a create of properties made: its latest revision has the
// values the create sends, and it is the asset type's first revision AWS has. A create with the name of an asset type
// the domain has makes a new revision of it, rather than failing, so a lost create that reached AWS after another
// writer made the asset type added a revision to that writer's asset type, and an earlier revision shows it. AWS
// numbers revisions on from those of a deleted asset type with the same name, so the revision before the latest
// one, which AWS doesn't have then, tells. A revision another writer made since, even with the same values, also
// keeps the asset type from counting as the create's.
func (h *AssetType) MadeByCreate(ctx context.Context, region string, identifier string, properties map[string]any) (bool, error) {
	input, err := createInput(properties)
	if err != nil {
		return false, err
	}
	latest, err := h.get(ctx, region, identifier)
	if err != nil {
		return false, err
	}
	revision, err := strconv.Atoi(aws.ToString(latest.Revision))
	if err != nil || revision < 1 || !sameRevision(latest, input) {
		return false, nil
	}
	if revision == 1 {
		return true, nil
	}
	domain, name, _ := splitAssetTypeID(identifier)
	_, err = h.api.GetAssetType(ctx, &datazone.GetAssetTypeInput{
		DomainIdentifier: aws.String(domain),
		Identifier:       aws.String(name),
		Revision:         aws.String(strconv.Itoa(revision - 1)),
	}, inRegion(region))
	if err = awsapi.NotFound(err, notFoundCode); errors.Is(err, native.ErrNotFound) {
		return true, nil
	}
	return false, err
}

// withoutRemovedForms returns properties without the forms the update's patch removed. UCP's patch removes the values
// the template set, so a form the template no longer lists keeps only Required, which AWS fills in, and no type.
func withoutRemovedForms(properties map[string]any) map[string]any {
	forms, ok := properties["FormsInput"].(map[string]any)
	if !ok {
		return properties
	}
	for name, form := range forms {
		if entry, ok := form.(map[string]any); ok && entry["TypeIdentifier"] == nil {
			delete(forms, name)
		}
	}
	return properties
}

// Update makes a new revision of the asset type, because AWS has no call that changes a revision. CreateAssetType
// takes the whole revision, so the handler sends the asset type AWS has with the update's patch applied: a form or
// description the template never set stays, and one the template no longer sets is left out of the new revision. An
// update whose revision AWS already has, such as one sent again after its response was lost, sends nothing.
func (h *AssetType) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := h.Validate(request.Desired); err != nil {
		return err
	}
	patched, err := awsapi.Patched(request, "the asset type")
	if err != nil {
		return err
	}
	input, err := createInput(withoutRemovedForms(patched))
	if err != nil {
		return err
	}
	latest, err := h.get(ctx, request.Region, request.Identifier)
	if err != nil {
		return awsapi.RejectedRead(err)
	}
	if sameRevision(latest, input) {
		return nil
	}
	_, err = h.api.CreateAssetType(ctx, input, inRegion(request.Region), sendOnce)
	return awsapi.Rejected(err)
}

// Delete deletes every revision of the asset type. AWS keeps an asset type that assets use, and the handler then
// returns a conflict, so the caller deletes those assets first.
func (h *AssetType) Delete(ctx context.Context, region string, identifier string) error {
	domain, name, err := splitAssetTypeID(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.DeleteAssetType(ctx, &datazone.DeleteAssetTypeInput{DomainIdentifier: aws.String(domain), Identifier: aws.String(name)}, inRegion(region))
	return deleteError(err, "assets")
}

// List is not supported: AWS finds asset types only by searching one domain.
func (h *AssetType) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", assetTypeType)
}

// Progress reads the asset type once. AWS makes a revision in the call, so a create or update is done once AWS shows
// the asset type, and a delete waits until AWS no longer does.
func (h *AssetType) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	a, err := h.get(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	state := "revision " + aws.ToString(a.Revision)
	if op == native.OperationDelete {
		return native.Progress{State: state, Waiting: "deleted"}, nil
	}
	return native.Progress{Done: true, State: state}, nil
}

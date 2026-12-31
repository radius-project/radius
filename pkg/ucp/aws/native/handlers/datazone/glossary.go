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
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/aws-sdk-go-v2/service/datazone/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const glossaryType = "AWS::DataZone::Glossary"

// GlossaryAPI is the part of the DataZone client Glossary uses.
type GlossaryAPI interface {
	CreateGlossary(ctx context.Context, params *datazone.CreateGlossaryInput, optFns ...func(*datazone.Options)) (*datazone.CreateGlossaryOutput, error)
	GetGlossary(ctx context.Context, params *datazone.GetGlossaryInput, optFns ...func(*datazone.Options)) (*datazone.GetGlossaryOutput, error)
	UpdateGlossary(ctx context.Context, params *datazone.UpdateGlossaryInput, optFns ...func(*datazone.Options)) (*datazone.UpdateGlossaryOutput, error)
	DeleteGlossary(ctx context.Context, params *datazone.DeleteGlossaryInput, optFns ...func(*datazone.Options)) (*datazone.DeleteGlossaryOutput, error)
	Search(ctx context.Context, params *datazone.SearchInput, optFns ...func(*datazone.Options)) (*datazone.SearchOutput, error)
}

var (
	_ native.Handler        = (*Glossary)(nil)
	_ native.Validator      = (*Glossary)(nil)
	_ native.Finder         = (*Glossary)(nil)
	_ native.DeletePreparer = (*Glossary)(nil)

	// glossaryRules are the rules of a glossary's string properties, from the AWS API reference. AWS takes no empty
	// description, as a run against real AWS showed.
	glossaryRules = []awsapi.StringRule{
		{Name: "DomainIdentifier", Want: "the ID of a DataZone domain, such as dzd-1a2b3c4d5e6f7g", Valid: domainID.MatchString},
		{Name: "OwningProjectIdentifier", Want: "the ID of a DataZone project", Valid: resourceID.MatchString},
		{Name: "Name", Want: "1 to 256 characters", Valid: lengthBetween(1, 256)},
		{Name: "Description", Want: "1 to 4096 characters", Valid: lengthBetween(1, 4096)},
		{Name: "Status", Want: "ENABLED or DISABLED", Valid: oneOf(statusEnabled, statusDisabled)},
	}
)

// Glossary serves AWS::DataZone::Glossary: a business glossary in a DataZone domain. Its identifier is
// DomainIdentifier and the Id AWS gives it, joined with "|". AWS keeps glossary names unique in a domain, so UCP finds
// a lost create by the domain, project, and name it sent (RecoverBySearch), which keeps a template changed since,
// such as one for another domain, from making a second glossary. CreateGlossary also takes the record's client
// token, so a create sent again with the same values returns the first glossary, and Find sends it again to learn
// whether the glossary it found is the lost create's. AWS deletes only a disabled glossary without terms, so a delete
// disables it first.
type Glossary struct {
	api GlossaryAPI
}

// NewGlossary returns the handler for DataZone glossaries.
func NewGlossary(api GlossaryAPI) *Glossary {
	return &Glossary{api: api}
}

// TypeName returns AWS::DataZone::Glossary.
func (h *Glossary) TypeName() string {
	return glossaryType
}

// Options returns how UCP uses the handler.
func (h *Glossary) Options() native.Options {
	return native.Options{
		List:             native.ListNone,
		Recovery:         native.RecoverBySearch,
		FindMayCreate:    true,
		CreateVisibility: searchVisibility,
	}
}

// Validate checks the template's values, so UCP rejects one AWS wouldn't take before it saves anything.
func (h *Glossary) Validate(properties map[string]any) error {
	if err := awsapi.CheckStrings(glossaryType, properties, glossaryRules...); err != nil {
		return err
	}
	_, err := usageRestrictions(properties)
	return err
}

// usageRestrictions returns the template's UsageRestrictions, or nil when it sets none. AWS takes one restriction,
// ASSET_GOVERNED_TERMS, and an empty list restricts nothing, as leaving it out does.
func usageRestrictions(properties map[string]any) ([]types.GlossaryUsageRestriction, error) {
	value, ok := properties["UsageRestrictions"]
	if !ok || value == nil {
		return nil, nil
	}
	list, ok := value.([]any)
	if ok && len(list) == 0 {
		return nil, nil
	}
	if !ok || len(list) != 1 || list[0] != string(types.GlossaryUsageRestrictionAssetGovernedTerms) {
		return nil, awsapi.Invalid(glossaryType, "UsageRestrictions", `["ASSET_GOVERNED_TERMS"]`)
	}
	return []types.GlossaryUsageRestriction{types.GlossaryUsageRestrictionAssetGovernedTerms}, nil
}

// splitGlossaryID returns the domain and the glossary ID of an identifier.
func splitGlossaryID(identifier string) (string, string, error) {
	return splitID(glossaryType, identifier, "Id", resourceID.MatchString)
}

// get returns the glossary, or ErrNotFound.
func (h *Glossary) get(ctx context.Context, region string, identifier string) (*datazone.GetGlossaryOutput, error) {
	domain, id, err := splitGlossaryID(identifier)
	if err != nil {
		return nil, err
	}
	out, err := h.api.GetGlossary(ctx, &datazone.GetGlossaryInput{DomainIdentifier: aws.String(domain), Identifier: aws.String(id)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFoundCode)
	}
	return out, nil
}

// glossaryProperties returns the properties of a glossary as AWS returns it.
func glossaryProperties(g *datazone.GetGlossaryOutput) map[string]any {
	properties := map[string]any{
		"DomainIdentifier":        aws.ToString(g.DomainId),
		"Id":                      aws.ToString(g.Id),
		"OwningProjectIdentifier": aws.ToString(g.OwningProjectId),
		"Name":                    aws.ToString(g.Name),
		"Status":                  string(g.Status),
	}
	if d := aws.ToString(g.Description); d != "" {
		properties["Description"] = d
	}
	if len(g.UsageRestrictions) > 0 {
		restrictions := []any{}
		for _, r := range g.UsageRestrictions {
			restrictions = append(restrictions, string(r))
		}
		properties["UsageRestrictions"] = restrictions
	}
	return properties
}

// Read returns the glossary's properties.
func (h *Glossary) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	g, err := h.get(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return glossaryProperties(g), nil
}

// Create creates the glossary, sending the record's client token, so a create sent again returns the first glossary.
// AWS answers a create sent again with other values with ConflictException, and makes nothing.
func (h *Glossary) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if !request.FromRecord {
		if err := h.Validate(request.Properties); err != nil {
			return "", err
		}
	}
	identifier, err := h.send(ctx, request)
	var failure *native.Failure
	if err != nil && !errors.As(err, &failure) {
		return "", createError("glossary", err)
	}
	return identifier, err
}

// send sends CreateGlossary with the create's values and client token, and returns the glossary's identifier, or
// AWS's error as it is.
func (h *Glossary) send(ctx context.Context, request native.CreateRequest) (string, error) {
	properties := request.Properties
	domain, project, name := stringOf(properties, "DomainIdentifier"), stringOf(properties, "OwningProjectIdentifier"), stringOf(properties, "Name")
	if domain == nil || project == nil || name == nil {
		return "", awsapi.Invalid(glossaryType, "DomainIdentifier, OwningProjectIdentifier, and Name", "set")
	}
	restrictions, err := usageRestrictions(properties)
	if err != nil {
		return "", err
	}
	out, err := h.api.CreateGlossary(ctx, &datazone.CreateGlossaryInput{
		DomainIdentifier:        domain,
		OwningProjectIdentifier: project,
		Name:                    name,
		Description:             stringOf(properties, "Description"),
		Status:                  types.GlossaryStatus(awsapi.String(properties, "Status")),
		UsageRestrictions:       restrictions,
		ClientToken:             aws.String(request.ClientToken),
	}, inRegion(request.Region))
	if err != nil {
		return "", err
	}
	return *domain + "|" + aws.ToString(out.Id), nil
}

// Update sets the name, description, and status the template changed. AWS has no call that removes a description,
// so a template that removes the one it set is rejected before any call, and one AWS has that no template set stays. A template that removes Status enables the glossary,
// as AWS does for a create without it. Each value is sent as a whole, so an update sent again sets the same values.
// The handler leaves the update's token out of UpdateGlossary: AWS answers a token sent again with other values with
// ConflictException, and an update sent again after a read that shows part of it applied sends fewer values.
func (h *Glossary) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := h.Validate(request.Desired); err != nil {
		return err
	}
	if removes(request, "Description") {
		return cantRemove(glossaryType, "Description")
	}
	domain, id, err := splitGlossaryID(request.Identifier)
	if err != nil {
		return err
	}
	input := &datazone.UpdateGlossaryInput{DomainIdentifier: aws.String(domain), Identifier: aws.String(id)}
	changed := awsapi.Changed(request)
	if slices.Contains(changed, "Name") {
		input.Name = stringOf(request.Desired, "Name")
	}
	if slices.Contains(changed, "Description") {
		input.Description = stringOf(request.Desired, "Description")
	}
	if slices.Contains(changed, "Status") {
		input.Status = types.GlossaryStatus(statusOr(request.Desired))
	}
	if input.Name == nil && input.Description == nil && input.Status == "" {
		return nil
	}
	_, err = h.api.UpdateGlossary(ctx, input, inRegion(request.Region))
	return awsapi.Rejected(awsapi.NotFound(err, notFoundCode))
}

// Find returns the identifier of the glossary a lost create made, or "" when AWS has none. It searches the domain and
// project for a glossary with the name the create sent, which AWS keeps unique in a domain, and reads each match
// again, because Search may show a glossary late, and a deleted one for a while. A glossary another alias holds isn't
// the lost create's, because AWS would have rejected that create's name, so UCP sends the create again, which AWS
// rejects. When AWS has a match, Find sends the create again with the lost create's values and client token, so AWS
// shows whether that create made it, and a glossary made outside Radius gets a conflict (see claim).
func (h *Glossary) Find(ctx context.Context, request native.CreateRequest) (string, error) {
	domain, project, name := awsapi.String(request.Properties, "DomainIdentifier"), awsapi.String(request.Properties, "OwningProjectIdentifier"), awsapi.String(request.Properties, "Name")
	if domain == "" || project == "" || name == "" {
		return "", awsapi.Invalid(glossaryType, "DomainIdentifier, OwningProjectIdentifier, and Name", "set")
	}
	if _, err := usageRestrictions(request.Properties); err != nil {
		return "", err
	}
	input := &datazone.SearchInput{
		DomainIdentifier:        aws.String(domain),
		OwningProjectIdentifier: aws.String(project),
		SearchScope:             types.InventorySearchScopeGlossary,
		Filters:                 &types.FilterClauseMemberFilter{Value: types.Filter{Attribute: aws.String("name"), Value: aws.String(name)}},
		MaxResults:              aws.Int32(maxSearchResults),
	}
	matches := []string{}
	for {
		out, err := h.api.Search(ctx, input, inRegion(request.Region))
		if err != nil {
			return "", err
		}
		for _, item := range out.Items {
			g, ok := item.(*types.SearchInventoryResultItemMemberGlossaryItem)
			if !ok || aws.ToString(g.Value.Name) != name {
				continue
			}
			identifier := domain + "|" + aws.ToString(g.Value.Id)
			if slices.Contains(matches, identifier) {
				continue
			}
			isHeld, err := held(ctx, request, identifier)
			if err != nil {
				return "", err
			}
			if isHeld {
				continue
			}
			current, err := h.get(ctx, request.Region, identifier)
			switch {
			case errors.Is(err, native.ErrNotFound):
				continue
			case err != nil:
				return "", err
			case aws.ToString(current.Name) == name && aws.ToString(current.OwningProjectId) == project:
				matches = append(matches, identifier)
			}
		}
		if input.NextToken = out.NextToken; aws.ToString(input.NextToken) == "" {
			break
		}
	}
	return claim(ctx, "glossary", name, matches, func(ctx context.Context) (string, error) {
		return h.send(ctx, request)
	}, func(ctx context.Context, identifier string) error {
		_, err := h.get(ctx, request.Region, identifier)
		return err
	})
}

// deleter returns the delete of the glossary with the identifier.
func (h *Glossary) deleter(region string, identifier string) (statusDelete, error) {
	domain, id, err := splitGlossaryID(identifier)
	if err != nil {
		return statusDelete{}, err
	}
	return statusDelete{
		read: func(ctx context.Context) (string, error) {
			g, err := h.get(ctx, region, identifier)
			if err != nil {
				return "", err
			}
			return string(g.Status), nil
		},
		setStatus: func(ctx context.Context, status string) error {
			_, err := h.api.UpdateGlossary(ctx, &datazone.UpdateGlossaryInput{
				DomainIdentifier: aws.String(domain),
				Identifier:       aws.String(id),
				Status:           types.GlossaryStatus(status),
			}, inRegion(region))
			return err
		},
		deleteCall: func(ctx context.Context) error {
			_, err := h.api.DeleteGlossary(ctx, &datazone.DeleteGlossaryInput{DomainIdentifier: aws.String(domain), Identifier: aws.String(id)}, inRegion(region))
			return deleteError(err, "terms")
		},
	}, nil
}

// DeleteToken returns the glossary's status before the delete's first call, which UCP passes to every attempt of the
// delete, or "" when AWS has no such glossary.
func (h *Glossary) DeleteToken(ctx context.Context, region string, identifier string) (string, error) {
	d, err := h.deleter(region, identifier)
	if err != nil {
		return "", err
	}
	return d.token(ctx)
}

// Delete deletes the glossary, as DeleteWithToken does for a delete without a token.
func (h *Glossary) Delete(ctx context.Context, region string, identifier string) error {
	return h.DeleteWithToken(ctx, region, identifier, "")
}

// DeleteWithToken disables the glossary, when it is enabled, and deletes it. AWS keeps a glossary that has terms, and
// the handler then enables the glossary again when token says it was enabled before the delete, and returns a
// conflict, so the caller deletes the terms first.
func (h *Glossary) DeleteWithToken(ctx context.Context, region string, identifier string, token string) error {
	d, err := h.deleter(region, identifier)
	if err != nil {
		return err
	}
	return d.run(ctx, token)
}

// List is not supported: AWS finds glossaries only by searching one domain.
func (h *Glossary) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", glossaryType)
}

// Progress reads the glossary once. AWS makes and changes a glossary in the call, so a create or update is done once
// AWS shows it, and a delete waits until AWS no longer does.
func (h *Glossary) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	g, err := h.get(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	state := string(g.Status)
	if op == native.OperationDelete {
		return native.Progress{State: state, Waiting: "deleted"}, nil
	}
	return native.Progress{Done: true, State: state}, nil
}

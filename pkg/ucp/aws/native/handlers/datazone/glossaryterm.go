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

const (
	termType = "AWS::DataZone::GlossaryTerm"

	// maxRelations is how many terms each list of TermRelations can name.
	maxRelations = 10
)

// TermAPI is the part of the DataZone client GlossaryTerm uses.
type TermAPI interface {
	CreateGlossaryTerm(ctx context.Context, params *datazone.CreateGlossaryTermInput, optFns ...func(*datazone.Options)) (*datazone.CreateGlossaryTermOutput, error)
	GetGlossaryTerm(ctx context.Context, params *datazone.GetGlossaryTermInput, optFns ...func(*datazone.Options)) (*datazone.GetGlossaryTermOutput, error)
	UpdateGlossaryTerm(ctx context.Context, params *datazone.UpdateGlossaryTermInput, optFns ...func(*datazone.Options)) (*datazone.UpdateGlossaryTermOutput, error)
	DeleteGlossaryTerm(ctx context.Context, params *datazone.DeleteGlossaryTermInput, optFns ...func(*datazone.Options)) (*datazone.DeleteGlossaryTermOutput, error)
	Search(ctx context.Context, params *datazone.SearchInput, optFns ...func(*datazone.Options)) (*datazone.SearchOutput, error)
}

var (
	_ native.Handler        = (*GlossaryTerm)(nil)
	_ native.Validator      = (*GlossaryTerm)(nil)
	_ native.Finder         = (*GlossaryTerm)(nil)
	_ native.DeletePreparer = (*GlossaryTerm)(nil)

	// termRules are the rules of a term's string properties, from the AWS API reference. AWS takes no empty
	// description, as a run against real AWS showed.
	termRules = []awsapi.StringRule{
		{Name: "DomainIdentifier", Want: "the ID of a DataZone domain, such as dzd-1a2b3c4d5e6f7g", Valid: domainID.MatchString},
		{Name: "GlossaryIdentifier", Want: "the ID of a DataZone glossary", Valid: resourceID.MatchString},
		{Name: "Name", Want: "1 to 256 characters", Valid: lengthBetween(1, 256)},
		{Name: "ShortDescription", Want: "1 to 1024 characters", Valid: lengthBetween(1, 1024)},
		{Name: "LongDescription", Want: "1 to 4096 characters", Valid: lengthBetween(1, 4096)},
		{Name: "Status", Want: "ENABLED or DISABLED", Valid: oneOf(statusEnabled, statusDisabled)},
	}

	// termDescriptions are the properties AWS has no call to remove.
	termDescriptions = []string{"ShortDescription", "LongDescription"}
)

// GlossaryTerm serves AWS::DataZone::GlossaryTerm: a term of a business glossary in a DataZone domain. Its identifier
// is DomainIdentifier and the Id AWS gives it, joined with "|". AWS keeps term names unique in a glossary, so UCP finds
// a lost create by the glossary and name it sent (RecoverBySearch), which keeps a template changed since, such as one
// for another domain, from making a second term. CreateGlossaryTerm also takes the record's client token, so a create
// sent again with the same values returns the first term. A deploy that changes GlossaryIdentifier moves the term to
// that glossary. AWS deletes only a disabled term that no other term relates to, so a delete disables it first.
type GlossaryTerm struct {
	api TermAPI
}

// NewGlossaryTerm returns the handler for DataZone glossary terms.
func NewGlossaryTerm(api TermAPI) *GlossaryTerm {
	return &GlossaryTerm{api: api}
}

// TypeName returns AWS::DataZone::GlossaryTerm.
func (h *GlossaryTerm) TypeName() string {
	return termType
}

// Options returns how UCP uses the handler.
func (h *GlossaryTerm) Options() native.Options {
	return native.Options{
		List:             native.ListNone,
		Recovery:         native.RecoverBySearch,
		CreateVisibility: searchVisibility,
	}
}

// Validate checks the template's values, so UCP rejects one AWS wouldn't take before it saves anything.
func (h *GlossaryTerm) Validate(properties map[string]any) error {
	if err := awsapi.CheckStrings(termType, properties, termRules...); err != nil {
		return err
	}
	_, err := termRelations(properties)
	return err
}

// termRelations returns the template's TermRelations, or nil when it leaves them out. An empty list names no terms,
// so it is left out of what the handler sends: AWS takes a list only with a term in it.
func termRelations(properties map[string]any) (*types.TermRelations, error) {
	value, ok := properties["TermRelations"]
	if !ok || value == nil {
		return nil, nil
	}
	const want = "an object with IsA and Classifies, each a list of up to 10 different term IDs"
	object, ok := value.(map[string]any)
	if !ok {
		return nil, awsapi.Invalid(termType, "TermRelations", want)
	}
	relations := &types.TermRelations{}
	for name, value := range object {
		var list *[]string
		switch name {
		case "IsA":
			list = &relations.IsA
		case "Classifies":
			list = &relations.Classifies
		default:
			return nil, awsapi.Invalid(termType, "TermRelations", want)
		}
		items, ok := value.([]any)
		if value != nil && !ok || len(items) > maxRelations {
			return nil, awsapi.Invalid(termType, "TermRelations/"+name, want)
		}
		for _, item := range items {
			id, ok := item.(string)
			if !ok || !resourceID.MatchString(id) || slices.Contains(*list, id) {
				return nil, awsapi.Invalid(termType, "TermRelations/"+name, want)
			}
			*list = append(*list, id)
		}
	}
	return relations, nil
}

// splitTermID returns the domain and the term ID of an identifier.
func splitTermID(identifier string) (string, string, error) {
	return splitID(termType, identifier, "Id", resourceID.MatchString)
}

// get returns the term, or ErrNotFound.
func (h *GlossaryTerm) get(ctx context.Context, region string, identifier string) (*datazone.GetGlossaryTermOutput, error) {
	domain, id, err := splitTermID(identifier)
	if err != nil {
		return nil, err
	}
	out, err := h.api.GetGlossaryTerm(ctx, &datazone.GetGlossaryTermInput{DomainIdentifier: aws.String(domain), Identifier: aws.String(id)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFoundCode)
	}
	return out, nil
}

// termProperties returns the properties of a term as AWS returns it. AWS returns TermRelations as {} once a term
// relates to none, which reads as no relations.
func termProperties(t *datazone.GetGlossaryTermOutput) map[string]any {
	properties := map[string]any{
		"DomainIdentifier":   aws.ToString(t.DomainId),
		"Id":                 aws.ToString(t.Id),
		"GlossaryIdentifier": aws.ToString(t.GlossaryId),
		"Name":               aws.ToString(t.Name),
		"Status":             string(t.Status),
	}
	for name, value := range map[string]*string{"ShortDescription": t.ShortDescription, "LongDescription": t.LongDescription} {
		if s := aws.ToString(value); s != "" {
			properties[name] = s
		}
	}
	if r := t.TermRelations; r != nil {
		relations := map[string]any{}
		for name, ids := range map[string][]string{"IsA": r.IsA, "Classifies": r.Classifies} {
			if len(ids) > 0 {
				list := []any{}
				for _, id := range ids {
					list = append(list, id)
				}
				relations[name] = list
			}
		}
		if len(relations) > 0 {
			properties["TermRelations"] = relations
		}
	}
	return properties
}

// Read returns the term's properties.
func (h *GlossaryTerm) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	t, err := h.get(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return termProperties(t), nil
}

// Create creates the term, sending the record's client token, so a create sent again returns the first term. AWS
// answers a create sent again with other values with ConflictException, and makes nothing.
func (h *GlossaryTerm) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	properties := request.Properties
	if !request.FromRecord {
		if err := h.Validate(properties); err != nil {
			return "", err
		}
	}
	domain, glossary, name := stringOf(properties, "DomainIdentifier"), stringOf(properties, "GlossaryIdentifier"), stringOf(properties, "Name")
	if domain == nil || glossary == nil || name == nil {
		return "", awsapi.Invalid(termType, "DomainIdentifier, GlossaryIdentifier, and Name", "set")
	}
	relations, err := termRelations(properties)
	if err != nil {
		return "", err
	}
	if relations != nil && len(relations.IsA) == 0 && len(relations.Classifies) == 0 {
		relations = nil
	}
	out, err := h.api.CreateGlossaryTerm(ctx, &datazone.CreateGlossaryTermInput{
		DomainIdentifier:   domain,
		GlossaryIdentifier: glossary,
		Name:               name,
		ShortDescription:   stringOf(properties, "ShortDescription"),
		LongDescription:    stringOf(properties, "LongDescription"),
		Status:             types.GlossaryTermStatus(awsapi.String(properties, "Status")),
		TermRelations:      relations,
		ClientToken:        aws.String(request.ClientToken),
	}, inRegion(request.Region))
	if err != nil {
		return "", createError("glossary term", err)
	}
	return *domain + "|" + aws.ToString(out.Id), nil
}

// Update sets the values the template changed. AWS replaces a term's relations as a whole, so a template that
// changes them sends the relations AWS has with the update's patch applied, which keeps a relation the template never
// set, and removes one the template no longer sets. AWS has no call that removes a description, so a template that
// removes the one it set is rejected before any call. A template that removes Status enables the term, as AWS does for
// a create without it.
func (h *GlossaryTerm) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := h.Validate(request.Desired); err != nil {
		return err
	}
	for _, name := range termDescriptions {
		if removes(request, name) {
			return cantRemove(termType, name)
		}
	}
	domain, id, err := splitTermID(request.Identifier)
	if err != nil {
		return err
	}
	input := &datazone.UpdateGlossaryTermInput{DomainIdentifier: aws.String(domain), Identifier: aws.String(id)}
	changed := awsapi.Changed(request)
	send := false
	for name, field := range map[string]**string{
		"GlossaryIdentifier": &input.GlossaryIdentifier,
		"Name":               &input.Name,
		"ShortDescription":   &input.ShortDescription,
		"LongDescription":    &input.LongDescription,
	} {
		if slices.Contains(changed, name) {
			*field, send = stringOf(request.Desired, name), true
		}
	}
	if slices.Contains(changed, "Status") {
		input.Status, send = types.GlossaryTermStatus(statusOr(request.Desired)), true
	}
	if slices.Contains(changed, "TermRelations") {
		patched, err := awsapi.Patched(request, "the glossary term")
		if err != nil {
			return err
		}
		relations, err := termRelations(patched)
		if err != nil {
			return err
		}
		if relations == nil {
			relations = &types.TermRelations{}
		}
		input.TermRelations, send = relations, true
	}
	if !send {
		return nil
	}
	_, err = h.api.UpdateGlossaryTerm(ctx, input, inRegion(request.Region))
	return awsapi.Rejected(awsapi.NotFound(err, notFoundCode))
}

// Find returns the identifier of the term a lost create made: the one of the glossary with the name the create sent,
// which AWS keeps unique in a glossary, and every other value it sent, or "" when AWS has none. A term with the name
// and other values gets a conflict (see pick). AWS's search filters terms by glossary but not by name, so Find reads
// every term of the glossary, and reads each match again, because Search may show a term late, and a deleted one for a
// while. A term another alias holds isn't the lost create's, because AWS would have rejected that create's name, so UCP
// sends the create again, which AWS rejects. Find only reads.
func (h *GlossaryTerm) Find(ctx context.Context, request native.CreateRequest) (string, error) {
	domain, glossary, name := awsapi.String(request.Properties, "DomainIdentifier"), awsapi.String(request.Properties, "GlossaryIdentifier"), awsapi.String(request.Properties, "Name")
	if domain == "" || glossary == "" || name == "" {
		return "", awsapi.Invalid(termType, "DomainIdentifier, GlossaryIdentifier, and Name", "set")
	}
	input := &datazone.SearchInput{
		DomainIdentifier: aws.String(domain),
		SearchScope:      types.InventorySearchScopeGlossaryTerm,
		Filters:          &types.FilterClauseMemberFilter{Value: types.Filter{Attribute: aws.String("glossaryId"), Value: aws.String(glossary)}},
		MaxResults:       aws.Int32(maxSearchResults),
	}
	found, differ := []string{}, []string{}
	for {
		out, err := h.api.Search(ctx, input, inRegion(request.Region))
		if err != nil {
			return "", err
		}
		for _, item := range out.Items {
			t, ok := item.(*types.SearchInventoryResultItemMemberGlossaryTermItem)
			if !ok || aws.ToString(t.Value.Name) != name {
				continue
			}
			identifier := domain + "|" + aws.ToString(t.Value.Id)
			if slices.Contains(found, identifier) || slices.Contains(differ, identifier) {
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
			case aws.ToString(current.Name) != name || aws.ToString(current.GlossaryId) != glossary:
				continue
			case sentTerm(request.Properties, current):
				found = append(found, identifier)
			default:
				differ = append(differ, identifier)
			}
		}
		if input.NextToken = out.NextToken; aws.ToString(input.NextToken) == "" {
			break
		}
	}
	return pick("glossary term", name, found, differ)
}

// sentTerm reports whether the term has every value a create sent with properties, with AWS's defaults for the
// values it left out: no descriptions, ENABLED, and no relations.
func sentTerm(properties map[string]any, t *datazone.GetGlossaryTermOutput) bool {
	relations, err := termRelations(properties)
	if err != nil {
		return false
	}
	if relations == nil {
		relations = &types.TermRelations{}
	}
	got := t.TermRelations
	if got == nil {
		got = &types.TermRelations{}
	}
	return sameSet(relations.IsA, got.IsA) && sameSet(relations.Classifies, got.Classifies) &&
		aws.ToString(t.ShortDescription) == awsapi.String(properties, "ShortDescription") &&
		aws.ToString(t.LongDescription) == awsapi.String(properties, "LongDescription") &&
		string(t.Status) == statusOr(properties)
}

// deleter returns the delete of the term with the identifier.
func (h *GlossaryTerm) deleter(region string, identifier string) (statusDelete, error) {
	domain, id, err := splitTermID(identifier)
	if err != nil {
		return statusDelete{}, err
	}
	return statusDelete{
		read: func(ctx context.Context) (string, error) {
			t, err := h.get(ctx, region, identifier)
			if err != nil {
				return "", err
			}
			return string(t.Status), nil
		},
		setStatus: func(ctx context.Context, status string) error {
			_, err := h.api.UpdateGlossaryTerm(ctx, &datazone.UpdateGlossaryTermInput{
				DomainIdentifier: aws.String(domain),
				Identifier:       aws.String(id),
				Status:           types.GlossaryTermStatus(status),
			}, inRegion(region))
			return err
		},
		deleteCall: func(ctx context.Context) error {
			_, err := h.api.DeleteGlossaryTerm(ctx, &datazone.DeleteGlossaryTermInput{DomainIdentifier: aws.String(domain), Identifier: aws.String(id)}, inRegion(region))
			return deleteError(err, "terms that relate to it")
		},
	}, nil
}

// DeleteToken returns the term's status before the delete's first call, which UCP passes to every attempt of the
// delete, or "" when AWS has no such term.
func (h *GlossaryTerm) DeleteToken(ctx context.Context, region string, identifier string) (string, error) {
	d, err := h.deleter(region, identifier)
	if err != nil {
		return "", err
	}
	return d.token(ctx)
}

// Delete deletes the term, as DeleteWithToken does for a delete without a token.
func (h *GlossaryTerm) Delete(ctx context.Context, region string, identifier string) error {
	return h.DeleteWithToken(ctx, region, identifier, "")
}

// DeleteWithToken disables the term, when it is enabled, and deletes it. AWS keeps a term another term relates to, and
// the handler then enables the term again when token says it was enabled before the delete, and returns AWS's error.
func (h *GlossaryTerm) DeleteWithToken(ctx context.Context, region string, identifier string, token string) error {
	d, err := h.deleter(region, identifier)
	if err != nil {
		return err
	}
	return d.run(ctx, token)
}

// List is not supported: AWS finds terms only by searching one domain.
func (h *GlossaryTerm) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", termType)
}

// Progress reads the term once. AWS makes and changes a term in the call, so a create or update is done once AWS shows
// it, and a delete waits until AWS no longer does.
func (h *GlossaryTerm) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	t, err := h.get(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	state := string(t.Status)
	if op == native.OperationDelete {
		return native.Progress{State: state, Waiting: "deleted"}, nil
	}
	return native.Progress{Done: true, State: state}, nil
}

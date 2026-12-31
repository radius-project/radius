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
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/aws-sdk-go-v2/service/datazone/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// reference is the prefix of the pages of DataZone's API reference.
const reference = "https://docs.aws.amazon.com/datazone/latest/APIReference/"

// fakeCall is a call against a fake DataZone API, after any calls it needs to set up.
type fakeCall func(ctx context.Context, f *fakeAPI) error

// against returns calls as a rule's Break or Check, made in order against one fake backed by store. It stops at the
// first call that fails, and returns its error.
func against(calls ...fakeCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		f := newFakeAPI(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// long returns a string of n characters.
func long(n int) string {
	return strings.Repeat("a", n)
}

// glossaryInput returns the input of a create of the glossary with the name in testDomain, with the token, with
// changes made by change.
func glossaryInput(name string, token string, change func(*datazone.CreateGlossaryInput)) *datazone.CreateGlossaryInput {
	in := &datazone.CreateGlossaryInput{
		DomainIdentifier:        aws.String(testDomain),
		OwningProjectIdentifier: aws.String(testProject),
		Name:                    aws.String(name),
		ClientToken:             aws.String(token),
	}
	if change != nil {
		change(in)
	}
	return in
}

// createGlossary returns a call that creates a glossary, and saves its ID in id when id isn't nil.
func createGlossary(in *datazone.CreateGlossaryInput, id *string) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		out, err := f.CreateGlossary(ctx, in)
		if err == nil && id != nil {
			*id = aws.ToString(out.Id)
		}
		return err
	}
}

// setGlossaryStatus returns a call that sets the status of the glossary *id.
func setGlossaryStatus(id *string, status types.GlossaryStatus) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		_, err := f.UpdateGlossary(ctx, &datazone.UpdateGlossaryInput{DomainIdentifier: aws.String(testDomain), Identifier: id, Status: status})
		return err
	}
}

// termInput returns the input of a create of the term with the name in the glossary *glossary, with the token, with
// changes made by change. The glossary is read when the call is made.
func termInput(glossary *string, name string, token string, change func(*datazone.CreateGlossaryTermInput)) func() *datazone.CreateGlossaryTermInput {
	return func() *datazone.CreateGlossaryTermInput {
		in := &datazone.CreateGlossaryTermInput{
			DomainIdentifier:   aws.String(testDomain),
			GlossaryIdentifier: aws.String(*glossary),
			Name:               aws.String(name),
			ClientToken:        aws.String(token),
		}
		if change != nil {
			change(in)
		}
		return in
	}
}

// createTerm returns a call that creates a term, and saves its ID in id when id isn't nil.
func createTerm(in func() *datazone.CreateGlossaryTermInput, id *string) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		out, err := f.CreateGlossaryTerm(ctx, in())
		if err == nil && id != nil {
			*id = aws.ToString(out.Id)
		}
		return err
	}
}

// updateTerm returns a call that updates the term *id, with the values change sets.
func updateTerm(id *string, change func(*datazone.UpdateGlossaryTermInput)) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		in := &datazone.UpdateGlossaryTermInput{DomainIdentifier: aws.String(testDomain), Identifier: aws.String(*id)}
		change(in)
		_, err := f.UpdateGlossaryTerm(ctx, in)
		return err
	}
}

// readTermRelations returns a call that fails unless the term *id relates to want, as termProperties reads them.
func readTermRelations(id *string, want string) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		out, err := f.GetGlossaryTerm(ctx, &datazone.GetGlossaryTermInput{DomainIdentifier: aws.String(testDomain), Identifier: aws.String(*id)})
		if err != nil {
			return err
		}
		if got := fmt.Sprint(termProperties(out)["TermRelations"]); got != want {
			return fmt.Errorf("the term relates to %s, not %s", got, want)
		}
		return nil
	}
}

// assetTypeInput returns the input of a create of the asset type with the name in testDomain, with one form, with
// changes made by change.
func assetTypeInput(name string, change func(*datazone.CreateAssetTypeInput)) *datazone.CreateAssetTypeInput {
	in := &datazone.CreateAssetTypeInput{
		DomainIdentifier:        aws.String(testDomain),
		OwningProjectIdentifier: aws.String(testProject),
		Name:                    aws.String(name),
		FormsInput:              map[string]types.FormEntryInput{"Suggestions": {TypeIdentifier: aws.String(testFormType), TypeRevision: aws.String("4")}},
	}
	if change != nil {
		change(in)
	}
	return in
}

// createAssetType returns a call that creates an asset type, or a revision of one.
func createAssetType(in *datazone.CreateAssetTypeInput) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		_, err := f.CreateAssetType(ctx, in)
		return err
	}
}

// getAssetType returns a call that reads the asset type with the name, at revision when it isn't "", and fails
// unless AWS returns the revision want with the description.
func getAssetType(name string, revision string, want string, description string) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		in := &datazone.GetAssetTypeInput{DomainIdentifier: aws.String(testDomain), Identifier: aws.String(name)}
		if revision != "" {
			in.Revision = aws.String(revision)
		}
		out, err := f.GetAssetType(ctx, in)
		if err != nil {
			return err
		}
		if aws.ToString(out.Revision) != want || aws.ToString(out.Description) != description {
			return fmt.Errorf("AWS returns revision %s with %q, not revision %s with %q", aws.ToString(out.Revision), aws.ToString(out.Description), want, description)
		}
		return nil
	}
}

// search returns a call that searches testDomain in the scope with the filter, and fails unless AWS returns the
// resources with the names, in any order, across every page of pageSize results.
func search(scope types.InventorySearchScope, project *string, filter *types.Filter, pageSize int32, names ...string) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		in := &datazone.SearchInput{DomainIdentifier: aws.String(testDomain), SearchScope: scope, OwningProjectIdentifier: project, MaxResults: aws.Int32(pageSize)}
		if filter != nil {
			in.Filters = &types.FilterClauseMemberFilter{Value: *filter}
		}
		got := []string{}
		for {
			out, err := f.Search(ctx, in)
			if err != nil {
				return err
			}
			for _, item := range out.Items {
				switch v := item.(type) {
				case *types.SearchInventoryResultItemMemberGlossaryItem:
					got = append(got, aws.ToString(v.Value.Name))
				case *types.SearchInventoryResultItemMemberGlossaryTermItem:
					got = append(got, aws.ToString(v.Value.Name))
				}
			}
			if in.NextToken = out.NextToken; in.NextToken == nil {
				break
			}
		}
		slices.Sort(got)
		slices.Sort(names)
		if !slices.Equal(got, names) {
			return fmt.Errorf("AWS returns %v, not %v", got, names)
		}
		return nil
	}
}

// nameFilter returns a filter on the attribute.
func nameFilter(attribute string, value string) *types.Filter {
	return &types.Filter{Attribute: aws.String(attribute), Value: aws.String(value)}
}

// searchAPI records the Search call Glossary's and GlossaryTerm's Find make.
var searchAPI = func() nativetest.Call {
	var glossary string
	return nativetest.Call{
		Doc: reference + "API_Search.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "MaxResults is from 1 to 50",
				Break: against(search(types.InventorySearchScopeGlossary, nil, nil, 51)),
				Code:  validationCode,
			},
			{
				Rule: "the domain exists and the caller can use it",
				Break: against(func(ctx context.Context, f *fakeAPI) error {
					_, err := f.Search(ctx, &datazone.SearchInput{DomainIdentifier: aws.String("dzd-nosuchdomain"), SearchScope: types.InventorySearchScopeGlossary})
					return err
				}),
				Code: deniedCode,
			},
			{
				Rule:  "a filter can't name the owning project, which OwningProjectIdentifier sets",
				Break: against(search(types.InventorySearchScopeGlossary, nil, nameFilter("owningProjectId", testProject), 50)),
				Code:  validationCode,
			},
			{
				Rule: "a filter on a glossary's name matches that name only, case sensitive, and OwningProjectIdentifier limits the glossaries to the project's",
				Check: against(createGlossary(glossaryInput("sales", "g1", nil), nil), createGlossary(glossaryInput("sales-2026", "g2", nil), nil),
					createGlossary(glossaryInput("Sales", "g3", nil), nil),
					createGlossary(glossaryInput("finance", "g4", func(in *datazone.CreateGlossaryInput) { in.OwningProjectIdentifier = aws.String(otherProject) }), nil),
					search(types.InventorySearchScopeGlossary, nil, nameFilter("name", "sales"), 50, "sales"),
					search(types.InventorySearchScopeGlossary, aws.String(otherProject), nil, 50, "finance")),
			},
			{
				Rule: "a filter on a term's glossary lists every term of the glossary, across pages",
				Check: against(createGlossary(glossaryInput("sales", "g1", nil), &glossary), func(ctx context.Context, f *fakeAPI) error {
					names := []string{}
					for i := range 3 {
						name := fmt.Sprint("t", i)
						if err := createTerm(termInput(&glossary, name, name, nil), nil)(ctx, f); err != nil {
							return err
						}
						names = append(names, name)
					}
					return search(types.InventorySearchScopeGlossaryTerm, nil, nameFilter("glossaryId", glossary), 2, names...)(ctx, f)
				}),
			},
		},
		Unclear: "The page doesn't name the attributes a filter takes, or how it matches them. In runs against real AWS, a " +
			"filter on name matched a glossary's whole name, case sensitive, including spaces and other characters, and no " +
			"term, and a filter on glossaryId matched a term's glossary; the fake does the same, and the handlers search " +
			"glossaries by name and terms by glossary. The page doesn't say how soon Search shows a new resource; it showed a " +
			"new glossary after 2 to 8 seconds in those runs, which the handlers' CreateVisibility covers. It doesn't say how " +
			"soon Search drops a deleted resource, so the fake keeps returning one, and Find reads each match again.",
	}
}()

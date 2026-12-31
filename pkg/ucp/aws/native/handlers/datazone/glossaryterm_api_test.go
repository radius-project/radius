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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/aws-sdk-go-v2/service/datazone/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// termAPI records the DataZone calls GlossaryTerm makes.
var termAPI = func() map[string]nativetest.Call {
	var glossary, other, id, kind, again string
	missing := "tmissing"
	withGlossary := createGlossary(glossaryInput("sales", "g1", nil), &glossary)
	withKind := createTerm(termInput(&glossary, "metric", "k1", nil), &kind)
	relatesTo := func(ids ...string) func(*datazone.CreateGlossaryTermInput) {
		return func(in *datazone.CreateGlossaryTermInput) {
			in.TermRelations = &types.TermRelations{IsA: append([]string{}, ids...)}
		}
	}
	deleteTerm := func(id *string) fakeCall {
		return func(ctx context.Context, f *fakeAPI) error {
			_, err := f.DeleteGlossaryTerm(ctx, &datazone.DeleteGlossaryTermInput{DomainIdentifier: aws.String(testDomain), Identifier: id})
			return err
		}
	}
	disable := updateTerm(&id, func(in *datazone.UpdateGlossaryTermInput) { in.Status = types.GlossaryTermStatusDisabled })
	return map[string]nativetest.Call{
		"Search": searchAPI,
		"CreateGlossaryTerm": {
			Doc: reference + "API_CreateGlossaryTerm.html",
			Rules: []nativetest.Rule{
				{
					Rule:  "the glossary exists",
					Break: against(createTerm(termInput(&missing, "revenue", "t1", nil), nil)),
					Code:  notFoundCode,
				},
				{
					Rule:  "the term name is unique in the glossary",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", nil), nil), createTerm(termInput(&glossary, "revenue", "t2", nil), nil)),
					Code:  conflictCode,
				},
				{
					Rule: "terms of other glossaries can have the same name",
					Check: against(withGlossary, createGlossary(glossaryInput("finance", "g2", nil), &other),
						createTerm(termInput(&glossary, "revenue", "t1", nil), nil), createTerm(termInput(&other, "revenue", "t2", nil), nil)),
				},
				{
					Rule:  "Name has 1 to 256 characters",
					Break: against(withGlossary, createTerm(termInput(&glossary, long(257), "t1", nil), nil)),
					Code:  validationCode,
				},
				{
					Rule: "ShortDescription has at most 1024 characters",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", func(in *datazone.CreateGlossaryTermInput) {
						in.ShortDescription = aws.String(long(1025))
					}), nil)),
					Code: validationCode,
				},
				{
					Rule: "LongDescription has at most 4096 characters",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", func(in *datazone.CreateGlossaryTermInput) {
						in.LongDescription = aws.String(long(4097))
					}), nil)),
					Code: validationCode,
				},
				{
					Rule: "Status is ENABLED or DISABLED",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", func(in *datazone.CreateGlossaryTermInput) {
						in.Status = "ARCHIVED"
					}), nil)),
					Code: validationCode,
				},
				{
					Rule:  "each list of TermRelations names 1 to 10 terms",
					Break: against(withGlossary, withKind, createTerm(termInput(&glossary, "revenue", "t1", relatesTo()), nil)),
					Code:  validationCode,
					Doc:   reference + "API_TermRelations.html",
				},
				{
					Rule: "each list of TermRelations names at most 10 terms",
					Break: against(withGlossary, func(ctx context.Context, f *fakeAPI) error {
						ids := []string{}
						for i := range maxRelations + 1 {
							var term string
							if err := createTerm(termInput(&glossary, fmt.Sprint("t", i), fmt.Sprint("k", i), nil), &term)(ctx, f); err != nil {
								return err
							}
							ids = append(ids, term)
						}
						return createTerm(termInput(&glossary, "revenue", "t1", relatesTo(ids...)), nil)(ctx, f)
					}),
					Code: validationCode,
					Doc:  reference + "API_TermRelations.html",
				},
				{
					Rule: "a list of TermRelations names each term once",
					Break: against(withGlossary, withKind, func(ctx context.Context, f *fakeAPI) error {
						return createTerm(termInput(&glossary, "revenue", "t1", relatesTo(kind, kind)), nil)(ctx, f)
					}),
					Code: validationCode,
				},
				{
					Rule:  "the terms TermRelations names exist",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", relatesTo("tnosuchterm")), nil)),
					Code:  notFoundCode,
				},
				{
					Rule:  "a client token sent again with other values is a conflict",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", nil), nil), createTerm(termInput(&glossary, "cost", "t1", nil), nil)),
					Code:  conflictCode,
				},
				{
					Rule:  "a client token another create of the domain sent is a conflict",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "g1", nil), nil)),
					Code:  conflictCode,
				},
				{
					Rule: "a client token sent again with the same values returns the first term, and a term made without Status is ENABLED",
					Check: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", nil), &id), createTerm(termInput(&glossary, "revenue", "t1", nil), &again),
						sameID(&id, &again), func(ctx context.Context, f *fakeAPI) error {
							out, err := f.GetGlossaryTerm(ctx, &datazone.GetGlossaryTermInput{DomainIdentifier: aws.String(testDomain), Identifier: &id})
							if err == nil && out.Status != types.GlossaryTermStatusEnabled {
								err = fmt.Errorf("the term is %s", out.Status)
							}
							return err
						}),
				},
			},
			Unclear: "The page doesn't say how long AWS keeps a client token, or what a token sent again with other values " +
				"does. In runs against real AWS, a token sent again with other values, and one CreateGlossary sent in the same " +
				"domain, got ConflictException, and a token sent again after the term was deleted returned the deleted term's " +
				"ID; the fake does the same. The page allows descriptions of 0 characters, but AWS rejected \"\" with " +
				"ValidationException in a run against real AWS, and so does the fake. AWS took a short description of 2048 " +
				"characters in that run, more than the page's 1024, and the fake and the schema keep to the page. The page " +
				"doesn't say whether AWS keeps the order of TermRelations, so the schema compares them as sets; AWS kept it " +
				"in that run. It doesn't say what AWS answers for a duplicate or a missing term; AWS answered " +
				"ValidationException and ResourceNotFoundException in that run, and so does the fake. It doesn't say whether " +
				"a term can relate to itself, and the fake rejects it. A disabled glossary took new terms in that run, so the " +
				"fake doesn't check the glossary's status.",
		},
		"GetGlossaryTerm": {
			Doc: reference + "API_GetGlossaryTerm.html",
			Rules: []nativetest.Rule{
				{
					Rule:  "the term exists",
					Break: against(readTermRelations(&missing, "")),
					Code:  notFoundCode,
				},
				{
					Rule: "the domain exists and the caller can use it",
					Break: against(func(ctx context.Context, f *fakeAPI) error {
						_, err := f.GetGlossaryTerm(ctx, &datazone.GetGlossaryTermInput{DomainIdentifier: aws.String("dzd-nosuchdomain"), Identifier: aws.String("t1")})
						return err
					}),
					Code: deniedCode,
				},
			},
			Unclear: "The page doesn't say what AWS answers for a domain that doesn't exist. AWS answered AccessDeniedException " +
				"in a run against real AWS, and so does the fake. It doesn't say what AWS returns for a term without relations; " +
				"AWS returned {} in that run, and so does the fake.",
		},
		"UpdateGlossaryTerm": {
			Doc: reference + "API_UpdateGlossaryTerm.html",
			Rules: []nativetest.Rule{
				{
					Rule:  "the term exists",
					Break: against(updateTerm(&missing, func(in *datazone.UpdateGlossaryTermInput) { in.Name = aws.String("cost") })),
					Code:  notFoundCode,
				},
				{
					Rule: "the new name is unique in the glossary",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", nil), nil), createTerm(termInput(&glossary, "cost", "t2", nil), &id),
						updateTerm(&id, func(in *datazone.UpdateGlossaryTermInput) { in.Name = aws.String("revenue") })),
					Code: conflictCode,
				},
				{
					Rule: "the glossary a term moves to exists",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", nil), &id),
						updateTerm(&id, func(in *datazone.UpdateGlossaryTermInput) { in.GlossaryIdentifier = aws.String("gmissing") })),
					Code: notFoundCode,
				},
				{
					Rule: "ShortDescription has 1 to 1024 characters",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", nil), &id),
						updateTerm(&id, func(in *datazone.UpdateGlossaryTermInput) { in.ShortDescription = aws.String("") })),
					Code: validationCode,
				},
				{
					Rule: "TermRelations replace the term's relations as a whole, and {} removes them",
					Check: against(withGlossary, withKind, createTerm(termInput(&glossary, "revenue", "t1", func(in *datazone.CreateGlossaryTermInput) {
						in.TermRelations = &types.TermRelations{IsA: []string{kind}, Classifies: []string{kind}}
					}), &id),
						updateTerm(&id, func(in *datazone.UpdateGlossaryTermInput) {
							in.TermRelations = &types.TermRelations{IsA: []string{kind}}
						}),
						func(ctx context.Context, f *fakeAPI) error {
							return readTermRelations(&id, fmt.Sprintf("map[IsA:[%s]]", kind))(ctx, f)
						},
						updateTerm(&id, func(in *datazone.UpdateGlossaryTermInput) { in.TermRelations = &types.TermRelations{} }),
						readTermRelations(&id, "<nil>")),
				},
			},
			Unclear: "The page doesn't say how to remove a description. AWS rejected \"\" with ValidationException in a run " +
				"against real AWS, and kept the descriptions when the call sent null, so the handler rejects a template that " +
				"removes one. It doesn't say whether TermRelations replace the term's relations or add to them; AWS replaced " +
				"them in that run, and {} removed them all, and so does the fake. The call takes no client token.",
		},
		"DeleteGlossaryTerm": {
			Doc: reference + "API_DeleteGlossaryTerm.html",
			Rules: []nativetest.Rule{
				{
					Rule:  "the term is DISABLED",
					Break: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", nil), &id), deleteTerm(&id)),
					Code:  validationCode,
				},
				{
					Rule: "no other term relates to the term",
					Break: against(withGlossary, withKind, createTerm(termInput(&glossary, "revenue", "t1", relatesTo(kind)), nil),
						updateTerm(&kind, func(in *datazone.UpdateGlossaryTermInput) { in.Status = types.GlossaryTermStatusDisabled }), deleteTerm(&kind)),
					Code: validationCode,
				},
				{
					Rule:  "the term exists",
					Break: against(deleteTerm(&missing)),
					Code:  notFoundCode,
				},
				{
					Rule: "a deleted term is gone",
					Check: against(withGlossary, createTerm(termInput(&glossary, "revenue", "t1", nil), &id), disable, deleteTerm(&id),
						func(ctx context.Context, f *fakeAPI) error {
							if err := readTermRelations(&id, "<nil>")(ctx, f); err == nil {
								return fmt.Errorf("AWS still has the term")
							}
							return nil
						}),
				},
			},
			Unclear: "The page says the term must be active, but AWS answered a delete of an enabled term with " +
				"ValidationException in a run against real AWS, and deleted it once it was disabled, so the fake takes only a " +
				"disabled term. The page doesn't give the error code of a term another term relates to; AWS answered " +
				"ValidationException in that run, and so does the fake. It says a term linked to assets can't be deleted; the " +
				"fake has no assets.",
		},
	}
}()

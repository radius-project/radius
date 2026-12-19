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

// readGlossary returns a call that fails unless the glossary *id has the status and description.
func readGlossary(id *string, status string, description string) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		out, err := f.GetGlossary(ctx, &datazone.GetGlossaryInput{DomainIdentifier: aws.String(testDomain), Identifier: id})
		if err != nil {
			return err
		}
		if string(out.Status) != status || aws.ToString(out.Description) != description {
			return fmt.Errorf("the glossary is %s with %q, not %s with %q", out.Status, aws.ToString(out.Description), status, description)
		}
		return nil
	}
}

// sameID returns a call that fails unless *a and *b are the same ID.
func sameID(a *string, b *string) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		if *a != *b {
			return fmt.Errorf("AWS returned %s, not %s", *b, *a)
		}
		return nil
	}
}

// deleteGlossary returns a call that deletes the glossary *id.
func deleteGlossary(id *string) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		_, err := f.DeleteGlossary(ctx, &datazone.DeleteGlossaryInput{DomainIdentifier: aws.String(testDomain), Identifier: id})
		return err
	}
}

// glossaryAPI records the DataZone calls Glossary makes.
var glossaryAPI = func() map[string]nativetest.Call {
	var id, again string
	missing := "gmissing"
	return map[string]nativetest.Call{
		"Search": searchAPI,
		"CreateGlossary": {
			Doc: reference + "API_CreateGlossary.html",
			Rules: []nativetest.Rule{
				{
					Rule:  "the owning project exists and the caller can use it",
					Break: against(createGlossary(glossaryInput("sales", "t1", func(in *datazone.CreateGlossaryInput) { in.OwningProjectIdentifier = aws.String("nosuchproject") }), nil)),
					Code:  deniedCode,
				},
				{
					Rule:  "the glossary name is unique in the domain",
					Break: against(createGlossary(glossaryInput("sales", "t1", nil), nil), createGlossary(glossaryInput("sales", "t2", nil), nil)),
					Code:  conflictCode,
				},
				{
					Rule:  "Name has 1 to 256 characters",
					Break: against(createGlossary(glossaryInput(long(257), "t1", nil), nil)),
					Code:  validationCode,
				},
				{
					Rule:  "Description has at most 4096 characters",
					Break: against(createGlossary(glossaryInput("sales", "t1", func(in *datazone.CreateGlossaryInput) { in.Description = aws.String(long(4097)) }), nil)),
					Code:  validationCode,
				},
				{
					Rule:  "Status is ENABLED or DISABLED",
					Break: against(createGlossary(glossaryInput("sales", "t1", func(in *datazone.CreateGlossaryInput) { in.Status = "ARCHIVED" }), nil)),
					Code:  validationCode,
				},
				{
					Rule: "UsageRestrictions has one item, ASSET_GOVERNED_TERMS",
					Break: against(createGlossary(glossaryInput("sales", "t1", func(in *datazone.CreateGlossaryInput) {
						in.DomainIdentifier = aws.String(testDomainV2)
						in.UsageRestrictions = []types.GlossaryUsageRestriction{"ASSET_GOVERNED_TERMS", "ASSET_GOVERNED_TERMS"}
					}), nil)),
					Code: validationCode,
				},
				{
					Rule: "a glossary made without Status is ENABLED",
					Check: against(createGlossary(glossaryInput("sales", "t1", func(in *datazone.CreateGlossaryInput) { in.Description = aws.String("terms") }), &id),
						readGlossary(&id, statusEnabled, "terms")),
				},
				{
					Rule: "a client token sent again with the same values returns the first glossary, even once it is deleted",
					Check: against(createGlossary(glossaryInput("sales", "t1", nil), &id), setGlossaryStatus(&id, types.GlossaryStatusDisabled), deleteGlossary(&id),
						createGlossary(glossaryInput("sales", "t1", nil), &again), sameID(&id, &again)),
				},
				{
					Rule:  "a client token sent again with other values is a conflict",
					Break: against(createGlossary(glossaryInput("sales", "t1", nil), nil), createGlossary(glossaryInput("sales", "t1", func(in *datazone.CreateGlossaryInput) { in.Description = aws.String("terms") }), nil)),
					Code:  conflictCode,
				},
			},
			Unclear: "The page doesn't say how long AWS keeps a client token, what a token sent again with other values does, " +
				"or whether a token is kept per call. In runs against real AWS, a token sent again with other values, or by " +
				"another caller, got ConflictException, as did a token CreateGlossaryTerm sent in the same domain, and a token " +
				"sent again after the glossary was deleted returned the deleted glossary's ID. The fake does the same, and keeps " +
				"tokens for good. The page allows a description of 0 characters, but AWS rejected \"\" with ValidationException " +
				"in a run against real AWS, and so does the fake. It doesn't say that a restricted glossary needs a V2 domain; " +
				"AWS answered UsageRestrictions in a V1 domain with ValidationException in a run against real AWS, and so does " +
				"the fake. AWS answered an owning project that doesn't exist with AccessDeniedException in that run, and so " +
				"does the fake.",
		},
		"GetGlossary": {
			Doc: reference + "API_GetGlossary.html",
			Rules: []nativetest.Rule{
				{
					Rule:  "the glossary exists",
					Break: against(readGlossary(&missing, statusEnabled, "")),
					Code:  notFoundCode,
				},
				{
					Rule: "the domain exists and the caller can use it",
					Break: against(func(ctx context.Context, f *fakeAPI) error {
						_, err := f.GetGlossary(ctx, &datazone.GetGlossaryInput{DomainIdentifier: aws.String("dzd-nosuchdomain"), Identifier: aws.String("g1")})
						return err
					}),
					Code: deniedCode,
				},
				{
					Rule: "the identifier matches [a-zA-Z0-9_-]{1,36}",
					Break: against(func(ctx context.Context, f *fakeAPI) error {
						_, err := f.GetGlossary(ctx, &datazone.GetGlossaryInput{DomainIdentifier: aws.String(testDomain), Identifier: aws.String("g.1")})
						return err
					}),
					Code: validationCode,
				},
			},
			Unclear: "The page doesn't say what AWS answers for a domain that doesn't exist. AWS answered AccessDeniedException " +
				"in a run against real AWS, and so does the fake. The handler doesn't take it as not found, because it can't " +
				"tell it from a caller without access.",
		},
		"UpdateGlossary": {
			Doc: reference + "API_UpdateGlossary.html",
			Rules: []nativetest.Rule{
				{
					Rule: "the glossary exists",
					Break: against(func(ctx context.Context, f *fakeAPI) error {
						return setGlossaryStatus(&missing, types.GlossaryStatusDisabled)(ctx, f)
					}),
					Code: notFoundCode,
				},
				{
					Rule: "the new name is unique in the domain",
					Break: against(createGlossary(glossaryInput("sales", "t1", nil), nil), createGlossary(glossaryInput("finance", "t2", nil), &id),
						func(ctx context.Context, f *fakeAPI) error {
							_, err := f.UpdateGlossary(ctx, &datazone.UpdateGlossaryInput{DomainIdentifier: aws.String(testDomain), Identifier: &id, Name: aws.String("sales")})
							return err
						}),
					Code: conflictCode,
				},
				{
					Rule: "Description has 1 to 4096 characters",
					Break: against(createGlossary(glossaryInput("sales", "t1", nil), &id), func(ctx context.Context, f *fakeAPI) error {
						_, err := f.UpdateGlossary(ctx, &datazone.UpdateGlossaryInput{DomainIdentifier: aws.String(testDomain), Identifier: &id, Description: aws.String("")})
						return err
					}),
					Code: validationCode,
				},
				{
					Rule: "a value the call leaves out stays as it is",
					Check: against(createGlossary(glossaryInput("sales", "t1", func(in *datazone.CreateGlossaryInput) { in.Description = aws.String("terms") }), &id),
						setGlossaryStatus(&id, types.GlossaryStatusDisabled), readGlossary(&id, statusDisabled, "terms")),
				},
			},
			Unclear: "The page doesn't say how to remove a description. AWS rejected \"\" with ValidationException in a run " +
				"against real AWS, and kept the description when the call sent null, so the handler rejects a template that " +
				"removes it. The page doesn't say what a client token sent again with other values does, as for " +
				"CreateGlossary, so the handler sends none: each value is sent as a whole, so an update sent again sets the " +
				"same values.",
		},
		"DeleteGlossary": {
			Doc: reference + "API_DeleteGlossary.html",
			Rules: []nativetest.Rule{
				{
					Rule:  "the glossary is DISABLED",
					Break: against(createGlossary(glossaryInput("sales", "t1", nil), &id), deleteGlossary(&id)),
					Code:  validationCode,
				},
				{
					Rule: "the glossary has no terms",
					Break: against(createGlossary(glossaryInput("sales", "t1", nil), &id), createTerm(termInput(&id, "revenue", "t2", nil), nil),
						setGlossaryStatus(&id, types.GlossaryStatusDisabled), deleteGlossary(&id)),
					Code: conflictCode,
				},
				{
					Rule:  "the glossary exists",
					Break: against(deleteGlossary(&missing)),
					Code:  notFoundCode,
				},
				{
					Rule: "a deleted glossary is gone",
					Check: against(createGlossary(glossaryInput("sales", "t1", nil), &id), setGlossaryStatus(&id, types.GlossaryStatusDisabled), deleteGlossary(&id),
						func(ctx context.Context, f *fakeAPI) error {
							if err := readGlossary(&id, statusDisabled, "")(ctx, f); err == nil {
								return fmt.Errorf("AWS still has the glossary")
							}
							return nil
						}),
				},
			},
			Unclear: "The page says a glossary linked to an active metadata form can't be deleted, without the error code; " +
				"the fake has no metadata forms. It doesn't give the error codes of a glossary that isn't disabled or has terms. " +
				"AWS answered ValidationException and ConflictException in a run against real AWS, and so does the fake.",
		},
	}
}()

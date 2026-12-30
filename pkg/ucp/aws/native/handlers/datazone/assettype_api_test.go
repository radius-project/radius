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

// deleteAssetType returns a call that deletes the asset type with the name.
func deleteAssetType(name string) fakeCall {
	return func(ctx context.Context, f *fakeAPI) error {
		_, err := f.DeleteAssetType(ctx, &datazone.DeleteAssetTypeInput{DomainIdentifier: aws.String(testDomain), Identifier: aws.String(name)})
		return err
	}
}

// withForms returns a change that sets the forms of an asset type.
func withForms(forms map[string]types.FormEntryInput) func(*datazone.CreateAssetTypeInput) {
	return func(in *datazone.CreateAssetTypeInput) { in.FormsInput = forms }
}

// form returns a form of testFormType at the revision.
func form(revision string) types.FormEntryInput {
	return types.FormEntryInput{TypeIdentifier: aws.String(testFormType), TypeRevision: aws.String(revision)}
}

// assetTypeAPI records the DataZone calls AssetType makes.
var assetTypeAPI = map[string]nativetest.Call{
	"CreateAssetType": {
		Doc: reference + "API_CreateAssetType.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the owning project exists and the caller can use it",
				Break: against(createAssetType(assetTypeInput("Report", func(in *datazone.CreateAssetTypeInput) { in.OwningProjectIdentifier = aws.String("nosuchproject") }))),
				Code:  deniedCode,
			},
			{
				Rule:  "FormsInput is required, and can be empty",
				Break: against(createAssetType(assetTypeInput("Report", withForms(nil)))),
				Code:  validationCode,
			},
			{
				Rule: "FormsInput has at most 10 forms",
				Break: against(createAssetType(assetTypeInput("Report", func(in *datazone.CreateAssetTypeInput) {
					in.FormsInput = map[string]types.FormEntryInput{}
					for i := range maxForms + 1 {
						in.FormsInput[fmt.Sprint("Form", i)] = form("4")
					}
				}))),
				Code: validationCode,
			},
			{
				Rule:  "a form's type exists at the revision",
				Break: against(createAssetType(assetTypeInput("Report", withForms(map[string]types.FormEntryInput{"Suggestions": form("999")})))),
				Code:  validationCode,
			},
			{
				Rule:  "a form's name matches its pattern",
				Break: against(createAssetType(assetTypeInput("Report", withForms(map[string]types.FormEntryInput{"1Suggestions": form("4")})))),
				Code:  validationCode,
			},
			{
				Rule:  "no form is named AssetCommonDetailsForm",
				Break: against(createAssetType(assetTypeInput("Report", withForms(map[string]types.FormEntryInput{commonForm: form("4")})))),
				Code:  validationCode,
			},
			{
				Rule:  "Description has at most 2048 characters",
				Break: against(createAssetType(assetTypeInput("Report", func(in *datazone.CreateAssetTypeInput) { in.Description = aws.String(long(2049)) }))),
				Code:  validationCode,
			},
			{
				Rule:  "Name has 1 to 256 characters",
				Break: against(createAssetType(assetTypeInput(long(257), nil))),
				Code:  validationCode,
			},
			{
				Rule:  "Name has letters, digits, and underscores",
				Break: against(createAssetType(assetTypeInput("Sales.Report", nil))),
				Code:  validationCode,
			},
			{
				Rule: "a create with the name of an asset type the domain has makes a new revision with the values it sends",
				Check: against(createAssetType(assetTypeInput("Report", nil)), createAssetType(assetTypeInput("Report", func(in *datazone.CreateAssetTypeInput) {
					in.Description = aws.String("reports")
				})), getAssetType("Report", "", "2", "reports"), getAssetType("Report", "1", "1", "")),
			},
			{
				Rule: "AWS adds the form AssetCommonDetailsForm to every asset type",
				Check: against(createAssetType(assetTypeInput("Report", withForms(map[string]types.FormEntryInput{}))), func(ctx context.Context, f *fakeAPI) error {
					out, err := f.GetAssetType(ctx, &datazone.GetAssetTypeInput{DomainIdentifier: aws.String(testDomain), Identifier: aws.String("Report")})
					if err == nil && len(out.FormsOutput) != 1 {
						err = fmt.Errorf("AWS returns %d forms", len(out.FormsOutput))
					}
					return err
				}),
			},
		},
		Unclear: "The page says the name must be unique in the domain and a duplicate fails, but in runs against real AWS a " +
			"create with the name of an asset type the domain had made a new revision with the values it sent, including " +
			"another owning project, so the fake does the same, and the handler makes a revision for an update. The call takes " +
			"no client token, so a create sent again makes another revision. The page allows names of 1 to 256 characters and " +
			"any form name its pattern takes, but AWS took only names of 2 to 231 letters, digits, and underscores, starting " +
			"with a letter, or with underscores and a letter or digit, and form names of the same form up to 128 characters, " +
			"and rejected the form name AssetCommonDetailsForm, all with ValidationException, in those runs; the fake and the " +
			"schema keep to them. It doesn't say what AWS answers for a form type or revision that doesn't exist, or for an " +
			"owning project that doesn't exist; AWS answered ValidationException and AccessDeniedException in those runs, " +
			"and so does the fake.",
	},
	"GetAssetType": {
		Doc: reference + "API_GetAssetType.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the asset type exists",
				Break: against(getAssetType("Report", "", "1", "")),
				Code:  notFoundCode,
			},
			{
				Rule: "the domain exists and the caller can use it",
				Break: against(func(ctx context.Context, f *fakeAPI) error {
					_, err := f.GetAssetType(ctx, &datazone.GetAssetTypeInput{DomainIdentifier: aws.String("dzd-nosuchdomain"), Identifier: aws.String("Report")})
					return err
				}),
				Code: deniedCode,
			},
			{
				Rule:  "a call without Revision reads the latest revision",
				Check: against(createAssetType(assetTypeInput("Report", nil)), createAssetType(assetTypeInput("Report", nil)), getAssetType("Report", "", "2", "")),
			},
		},
		Unclear: "The page doesn't say what AWS answers for a domain that doesn't exist. AWS answered AccessDeniedException " +
			"in a run against real AWS, and so does the fake. Names are case sensitive: AWS answered a read of an asset type " +
			"by its name in lowercase with ResourceNotFoundException in that run.",
	},
	"DeleteAssetType": {
		Doc: reference + "API_DeleteAssetType.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the asset type exists",
				Break: against(deleteAssetType("Report")),
				Code:  notFoundCode,
			},
			{
				Rule: "no asset uses the asset type",
				Break: against(createAssetType(assetTypeInput("Report", nil)), func(ctx context.Context, f *fakeAPI) error {
					f.assets[testDomain+"|Report"]++
					return nil
				}, deleteAssetType("Report")),
				Code: conflictCode,
			},
			{
				Rule: "a delete deletes every revision",
				Check: against(createAssetType(assetTypeInput("Report", nil)), createAssetType(assetTypeInput("Report", nil)), deleteAssetType("Report"),
					func(ctx context.Context, f *fakeAPI) error {
						if err := getAssetType("Report", "1", "1", "")(ctx, f); err == nil {
							return fmt.Errorf("AWS still has the first revision")
						}
						return nil
					}),
			},
		},
		Unclear: "The page doesn't give the error code of an asset type assets use; AWS answered ConflictException in a run " +
			"against real AWS, and so does the fake. A create with the name of a deleted asset type numbered its revisions on " +
			"from the deleted ones, skipping one, in runs against real AWS, and AWS had none of the deleted revisions; the " +
			"fake does the same. For a few seconds after the delete, a read still showed the deleted revisions in those runs.",
	},
}

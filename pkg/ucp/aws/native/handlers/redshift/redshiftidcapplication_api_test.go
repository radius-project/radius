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

package redshift

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/aws-sdk-go-v2/service/redshift/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	idcReference = "https://docs.aws.amazon.com/redshift/latest/APIReference/"

	// idcTagging is Redshift's guide to tags, which gives the limits of tags on a resource.
	idcTagging = "https://docs.aws.amazon.com/redshift/latest/mgmt/amazon-redshift-tagging.html"

	// idcUnclear is what the pages of the application calls leave unclear.
	idcUnclear = "The page gives each value's length and pattern without the error code of a value outside them; the fake " +
		"answers InvalidParameterValue. It doesn't say which IAM Identity Center calls Redshift makes as the caller, " +
		"so the schema lists CloudFormation's permissions. It names DependentServiceAccessDenied, " +
		"DependentServiceUnavailableFault, and UnsupportedOperation without saying when AWS returns them, so the fake " +
		"never does. No run against real AWS was possible, because the recording account is an organization's " +
		"management account, which can't have an account instance of IAM Identity Center."
)

// idcCall is a call against a fake Redshift API for IAM Identity Center applications, after any calls it needs to set
// up.
type idcCall func(ctx context.Context, f *idcFake) error

// idcAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store. It stops at the
// first call that fails, and returns its error.
func idcAgainst(calls ...idcCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		f := newIdcFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// createIdc returns a call that creates the application analytics, with the changes edits make.
func createIdc(edits ...func(*redshift.CreateRedshiftIdcApplicationInput)) idcCall {
	return func(ctx context.Context, f *idcFake) error {
		in := &redshift.CreateRedshiftIdcApplicationInput{
			IdcInstanceArn:             aws.String(idcTestInstance),
			RedshiftIdcApplicationName: aws.String("analytics"),
			IdcDisplayName:             aws.String("Analytics"),
			IamRoleArn:                 aws.String(idcTestRole),
		}
		for _, edit := range edits {
			edit(in)
		}
		_, err := f.CreateRedshiftIdcApplication(ctx, in)
		return err
	}
}

// firstIdc returns the ARN of the fake's first application.
func firstIdc(f *idcFake) *string {
	arns := f.store.List(idcType)
	if len(arns) == 0 {
		return aws.String(idcArnPrefix + "missing")
	}
	return aws.String(arns[0])
}

// modifyIdc returns a call that modifies the first application with the changes edit makes.
func modifyIdc(edit func(*redshift.ModifyRedshiftIdcApplicationInput)) idcCall {
	return func(ctx context.Context, f *idcFake) error {
		in := &redshift.ModifyRedshiftIdcApplicationInput{RedshiftIdcApplicationArn: firstIdc(f)}
		edit(in)
		_, err := f.ModifyRedshiftIdcApplication(ctx, in)
		return err
	}
}

// describeIdc returns a call that reads the first application, and fails unless check accepts it.
func describeIdc(check func(types.RedshiftIdcApplication) error) idcCall {
	return func(ctx context.Context, f *idcFake) error {
		out, err := f.DescribeRedshiftIdcApplications(ctx, &redshift.DescribeRedshiftIdcApplicationsInput{RedshiftIdcApplicationArn: firstIdc(f)})
		if err != nil {
			return err
		}
		return check(out.RedshiftIdcApplications[0])
	}
}

// tagIdc returns a call that sets n tags on the first application.
func tagIdc(n int, key string) idcCall {
	return func(ctx context.Context, f *idcFake) error {
		tags := []types.Tag{}
		for i := range n {
			tags = append(tags, types.Tag{Key: aws.String(fmt.Sprintf("%s%d", key, i)), Value: aws.String("v")})
		}
		if n == 1 {
			tags[0].Key = aws.String(key)
		}
		_, err := f.CreateTags(ctx, &redshift.CreateTagsInput{ResourceName: firstIdc(f), Tags: tags})
		return err
	}
}

// idcValueRules are the rules of the values a create or a modify sets.
func idcValueRules(set func(edit func(display **string, namespace **string, issuers *[]types.AuthorizedTokenIssuer)) idcCall, setup ...idcCall) []nativetest.Rule {
	then := func(c idcCall) func(ctx context.Context, store *awsfake.CloudControl) error {
		return idcAgainst(append(append([]idcCall{}, setup...), c)...)
	}
	return []nativetest.Rule{
		{
			Rule: "the display name is 1 to 127 letters, digits, and _+=,.@-",
			Break: then(set(func(display **string, _ **string, _ *[]types.AuthorizedTokenIssuer) {
				*display = aws.String("Analytics team")
			})),
			Code: idcValidation,
		},
		{
			Rule: "the identity namespace is 1 to 127 letters, digits, and _+.#@$-",
			Break: then(set(func(_ **string, namespace **string, _ *[]types.AuthorizedTokenIssuer) {
				*namespace = aws.String(strings.Repeat("n", 128))
			})),
			Code: idcValidation,
		},
		{
			Rule: "a trusted token issuer is an ARN",
			Break: then(set(func(_ **string, _ **string, issuers *[]types.AuthorizedTokenIssuer) {
				*issuers = []types.AuthorizedTokenIssuer{{TrustedTokenIssuerArn: aws.String("issuer")}}
			})),
			Code: idcValidation,
			Doc:  idcReference + "API_AuthorizedTokenIssuer.html",
		},
	}
}

// idcAPI records the Redshift calls RedshiftIdcApplication makes.
var idcAPI = map[string]nativetest.Call{
	"CreateRedshiftIdcApplication": {
		Doc: idcReference + "API_CreateRedshiftIdcApplication.html",
		Rules: append(idcValueRules(func(edit func(**string, **string, *[]types.AuthorizedTokenIssuer)) idcCall {
			return createIdc(func(in *redshift.CreateRedshiftIdcApplicationInput) {
				edit(&in.IdcDisplayName, &in.IdentityNamespace, &in.AuthorizedTokenIssuerList)
			})
		}), []nativetest.Rule{
			{
				Rule: "the name is 1 to 63 lowercase letters and digits, in words joined by hyphens",
				Break: idcAgainst(createIdc(func(in *redshift.CreateRedshiftIdcApplicationInput) {
					in.RedshiftIdcApplicationName = aws.String("Analytics")
				})),
				Code: idcValidation,
			},
			{
				Rule:  "the IAM Identity Center instance, name, display name, and role are required",
				Break: idcAgainst(createIdc(func(in *redshift.CreateRedshiftIdcApplicationInput) { in.IamRoleArn = nil })),
				Code:  idcValidation,
			},
			{
				Rule:  "the application type is None or Lakehouse",
				Break: idcAgainst(createIdc(func(in *redshift.CreateRedshiftIdcApplicationInput) { in.ApplicationType = "Warehouse" })),
				Code:  idcValidation,
			},
			{
				Rule:  "an application with the name already exists",
				Break: idcAgainst(createIdc(), createIdc(func(in *redshift.CreateRedshiftIdcApplicationInput) { in.IdcDisplayName = aws.String("Other") })),
				Code:  "RedshiftIdcApplicationAlreadyExists",
			},
			{
				Rule: "a resource has at most 50 tags",
				Break: idcAgainst(createIdc(func(in *redshift.CreateRedshiftIdcApplicationInput) {
					for i := range 51 {
						in.Tags = append(in.Tags, types.Tag{Key: aws.String(fmt.Sprint(i)), Value: aws.String("v")})
					}
				})),
				Code: "TagLimitExceededFault",
				Doc:  idcTagging,
			},
		}...),
		Unclear: idcUnclear + " The page doesn't say what ApplicationType defaults to, or whether AWS returns SsoTagKeys; " +
			"the fake returns None and no SsoTagKeys. It doesn't say whether names are unique within an IAM Identity " +
			"Center instance or the account; the fake keeps them unique in the account, and the handler's Find matches " +
			"both. It doesn't say how many applications an account can have, so the fake has no quota.",
	},
	"ModifyRedshiftIdcApplication": {
		Doc: idcReference + "API_ModifyRedshiftIdcApplication.html",
		Rules: append(idcValueRules(func(edit func(**string, **string, *[]types.AuthorizedTokenIssuer)) idcCall {
			return modifyIdc(func(in *redshift.ModifyRedshiftIdcApplicationInput) {
				edit(&in.IdcDisplayName, &in.IdentityNamespace, &in.AuthorizedTokenIssuerList)
			})
		}, createIdc()), []nativetest.Rule{
			{
				Rule:  "the application exists",
				Break: idcAgainst(modifyIdc(func(in *redshift.ModifyRedshiftIdcApplicationInput) { in.IdcDisplayName = aws.String("Other") })),
				Code:  idcNotFound,
			},
			{
				Rule: "a value left out stays as it is",
				Check: idcAgainst(createIdc(func(in *redshift.CreateRedshiftIdcApplicationInput) { in.IdentityNamespace = aws.String("awsidc") }),
					modifyIdc(func(in *redshift.ModifyRedshiftIdcApplicationInput) { in.IdcDisplayName = aws.String("Other") }),
					describeIdc(func(a types.RedshiftIdcApplication) error {
						if aws.ToString(a.IdentityNamespace) != "awsidc" || aws.ToString(a.IdcDisplayName) != "Other" {
							return fmt.Errorf("the application has the namespace %q and the display name %q", aws.ToString(a.IdentityNamespace), aws.ToString(a.IdcDisplayName))
						}
						return nil
					})),
			},
		}...),
		Unclear: idcUnclear + " The page doesn't say whether an empty AuthorizedTokenIssuerList or ServiceIntegrations " +
			"removes them; the fake removes them. It has no parameter that removes IdentityNamespace, so the handler " +
			"rejects a template that removes it.",
	},
	"DeleteRedshiftIdcApplication": {
		Doc: idcReference + "API_DeleteRedshiftIdcApplication.html",
		Rules: []nativetest.Rule{
			{
				Rule: "the application exists",
				Break: idcAgainst(func(ctx context.Context, f *idcFake) error {
					_, err := f.DeleteRedshiftIdcApplication(ctx, &redshift.DeleteRedshiftIdcApplicationInput{RedshiftIdcApplicationArn: firstIdc(f)})
					return err
				}),
				Code: idcNotFound,
			},
		},
		Unclear: idcUnclear + " The page doesn't say how soon a deleted application is gone; the fake still lists it for " +
			"one read.",
	},
	"DescribeRedshiftIdcApplications": {
		Doc: idcReference + "API_DescribeRedshiftIdcApplications.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "an application named by its ARN exists",
				Break: idcAgainst(describeIdc(func(types.RedshiftIdcApplication) error { return nil })),
				Code:  idcNotFound,
			},
			{
				Rule: "MaxRecords is from 20 to 100",
				Break: idcAgainst(func(ctx context.Context, f *idcFake) error {
					_, err := f.DescribeRedshiftIdcApplications(ctx, &redshift.DescribeRedshiftIdcApplicationsInput{MaxRecords: aws.Int32(5)})
					return err
				}),
				Code: idcValidation,
			},
		},
		Unclear: idcUnclear + " The page doesn't give the limits of MaxRecords; the fake takes those of Redshift's other " +
			"Describe calls, 20 to 100. It doesn't say how soon a new application is listed; the suite makes it late.",
	},
	"CreateTags": {
		Doc: idcReference + "API_CreateTags.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the resource exists",
				Break: idcAgainst(tagIdc(1, "team")),
				Code:  "ResourceNotFoundFault",
			},
			{
				Rule:  "a resource has at most 50 tags",
				Break: idcAgainst(createIdc(), tagIdc(51, "k")),
				Code:  "TagLimitExceededFault",
				Doc:   idcTagging,
			},
			{
				Rule:  "a tag's key isn't empty",
				Break: idcAgainst(createIdc(), tagIdc(1, "")),
				Code:  "InvalidTagFault",
				Doc:   idcTagging,
			},
		},
		Unclear: "The page doesn't say whether a tag that exists keeps its value; the fake replaces it.",
	},
	"DeleteTags": {
		Doc: idcReference + "API_DeleteTags.html",
		Rules: []nativetest.Rule{
			{
				Rule: "the resource exists",
				Break: idcAgainst(func(ctx context.Context, f *idcFake) error {
					_, err := f.DeleteTags(ctx, &redshift.DeleteTagsInput{ResourceName: firstIdc(f), TagKeys: []string{"team"}})
					return err
				}),
				Code: "ResourceNotFoundFault",
			},
		},
		Unclear: "The page doesn't say what AWS does with a key the resource doesn't have; the fake ignores it.",
	},
}

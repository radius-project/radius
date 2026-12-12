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

package sagemaker

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sagemaker"
	"github.com/aws/aws-sdk-go-v2/service/sagemaker/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	hubReference = "https://docs.aws.amazon.com/sagemaker/latest/APIReference/"

	// hubValidationUnclear is what every page of a hub content call leaves unclear about invalid values.
	hubValidationUnclear = "The page gives the pattern and length of each value but not the error code of one AWS " +
		"doesn't take. AWS answered ValidationException in a run against real AWS, and so does the fake. The handler " +
		"rejects such values before any call, and sorts AWS's answer by its 4xx status, not its code."
)

// hubCall is a call against a fake SageMaker API for hub content references, after any calls it needs to set up.
type hubCall func(ctx context.Context, f *hubFake) error

// hubAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has the
// fake's hubs. It stops at the first call that fails, and returns its error.
func hubAgainst(calls ...hubCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addHubs(store)
		f := newHubFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func createReference(hub string, model string, edit func(in *sagemaker.CreateHubContentReferenceInput)) hubCall {
	return func(ctx context.Context, f *hubFake) error {
		in := &sagemaker.CreateHubContentReferenceInput{HubName: aws.String(hub), SageMakerPublicHubContentArn: aws.String(publicTestArn(model))}
		if edit != nil {
			edit(in)
		}
		_, err := f.CreateHubContentReference(ctx, in)
		return err
	}
}

func describeReference(hub string, name string, want types.HubContentStatus) hubCall {
	return func(ctx context.Context, f *hubFake) error {
		out, err := f.DescribeHubContent(ctx, &sagemaker.DescribeHubContentInput{HubName: aws.String(hub), HubContentName: aws.String(name), HubContentType: types.HubContentTypeModelReference})
		if err != nil {
			return err
		}
		if want != "" && out.HubContentStatus != want {
			return fmt.Errorf("the reference is %s, not %s", out.HubContentStatus, want)
		}
		return nil
	}
}

func updateReference(hub string, name string, minVersion string, contentType types.HubContentType) hubCall {
	return func(ctx context.Context, f *hubFake) error {
		_, err := f.UpdateHubContentReference(ctx, &sagemaker.UpdateHubContentReferenceInput{HubName: aws.String(hub), HubContentName: aws.String(name), HubContentType: contentType, MinVersion: aws.String(minVersion)})
		return err
	}
}

func deleteReference(hub string, name string) hubCall {
	return func(ctx context.Context, f *hubFake) error {
		_, err := f.DeleteHubContentReference(ctx, &sagemaker.DeleteHubContentReferenceInput{HubName: aws.String(hub), HubContentName: aws.String(name), HubContentType: types.HubContentTypeModelReference})
		return err
	}
}

// referenceArn is the ARN of the fake's reference to publicTestModel in hubTestName.
var referenceArn = hubTestArnPrefix + "hub-content/" + hubTestName + "/ModelReference/" + publicTestModel

// expectErr returns a call that runs call and fails unless AWS answers it with code.
func expectErr(call hubCall, code string) hubCall {
	return func(ctx context.Context, f *hubFake) error {
		if err := call(ctx, f); !awsapi.HasCode(err, code) {
			return fmt.Errorf("the call returned %v, not %s", err, code)
		}
		return nil
	}
}

// hubReferenceAPI records the SageMaker calls HubContentReference makes.
var hubReferenceAPI = map[string]nativetest.Call{
	"CreateHubContentReference": {
		Doc: hubReference + "API_CreateHubContentReference.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the hub exists",
				Break: hubAgainst(createReference("missing-hub", publicTestModel, nil)),
				Code:  hubNotFound,
			},
			{
				Rule:  "the public model exists",
				Break: hubAgainst(createReference(hubTestName, "missing-model", nil)),
				Code:  hubNotFound,
			},
			{
				Rule:  "a hub has one content with a name",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, nil), createReference(hubTestName, publicTestModel, nil)),
				Code:  hubInUse,
			},
			{
				Rule: "HubContentName is 1 to 63 letters, digits, and hyphens",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, func(in *sagemaker.CreateHubContentReferenceInput) {
					in.HubContentName = aws.String("bad_name")
				})),
				Code: "ValidationException",
			},
			{
				Rule: "MinVersion is a version such as 1.0.0",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, func(in *sagemaker.CreateHubContentReferenceInput) {
					in.MinVersion = aws.String("1.0")
				})),
				Code: "ValidationException",
			},
			{
				Rule: "the public model's ARN has no version at its end",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, func(in *sagemaker.CreateHubContentReferenceInput) {
					in.SageMakerPublicHubContentArn = aws.String(publicTestArn(publicTestModel) + "/2.3.1")
				})),
				Code: "ValidationException",
			},
			{
				Rule: "MinVersion is no later than the model's latest version",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, func(in *sagemaker.CreateHubContentReferenceInput) {
					in.MinVersion = aws.String("9.0.0")
				})),
				Code: "ValidationException",
			},
			{
				Rule: "a reference has at most 50 tags",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, func(in *sagemaker.CreateHubContentReferenceInput) {
					in.Tags = many(51)
				})),
				Code: "ValidationException",
			},
			{
				Rule: "two hubs can each reference a model by the same name",
				Check: hubAgainst(createReference(hubTestName, publicTestModel, nil), createReference(hubTestOther, publicTestModel, nil),
					describeReference(hubTestOther, publicTestModel, "")),
			},
		},
		Unclear: hubValidationUnclear + " The page doesn't say what name AWS gives a reference when HubContentName is left " +
			"out; AWS used the public model's name in a run against real AWS, and the handler always sends that name " +
			"anyway. It doesn't name the error of a name the hub already has; AWS answered ResourceInUse in that run. It " +
			"doesn't say that AWS checks MinVersion against the model's latest version on create, as the update page " +
			"does; AWS did in that run. AWS showed the new reference Available at once; the fake shows it pending for " +
			"two reads, and the handler declares a 30-second CreateVisibility as a margin.",
	},
	"DescribeHubContent": {
		Doc: hubReference + "API_DescribeHubContent.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the hub content exists",
				Break: hubAgainst(describeReference(hubTestName, publicTestModel, "")),
				Code:  hubNotFound,
			},
			{
				Rule: "AWS reports the ARNs with the public model's version at their end",
				Check: hubAgainst(createReference(hubTestName, publicTestModel, nil), func(ctx context.Context, f *hubFake) error {
					out, err := f.DescribeHubContent(ctx, &sagemaker.DescribeHubContentInput{HubName: aws.String(hubTestName), HubContentName: aws.String(publicTestModel), HubContentType: types.HubContentTypeModelReference})
					if err != nil {
						return err
					}
					if aws.ToString(out.HubContentArn) != referenceArn+"/2.3.1" || aws.ToString(out.SageMakerPublicHubContentArn) != publicTestArn(publicTestModel)+"/2.3.1" {
						return fmt.Errorf("AWS reports %s and %s", aws.ToString(out.HubContentArn), aws.ToString(out.SageMakerPublicHubContentArn))
					}
					return nil
				}),
			},
			{
				Rule:  "a new reference becomes available",
				Check: hubAgainst(createReference(hubTestName, publicTestModel, nil), describeReference(hubTestName, publicTestModel, ""), describeReference(hubTestName, publicTestModel, ""), describeReference(hubTestName, publicTestModel, types.HubContentStatusAvailable)),
			},
		},
		Unclear: "The page lists no errors. AWS answered a reference it doesn't have with ResourceNotFound in a run against " +
			"real AWS, and so does the fake. The page doesn't say that HubContentArn and SageMakerPublicHubContentArn " +
			"end with the public model's version, as AWS returned them in that run.",
	},
	"UpdateHubContentReference": {
		Doc: hubReference + "API_UpdateHubContentReference.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the reference exists",
				Break: hubAgainst(updateReference(hubTestName, publicTestModel, "1.0.0", types.HubContentTypeModelReference)),
				Code:  hubNotFound,
			},
			{
				Rule:  "HubContentType is ModelReference",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, nil), updateReference(hubTestName, publicTestModel, "1.0.0", types.HubContentTypeModel)),
				Code:  "ValidationException",
			},
			{
				Rule:  "MinVersion is no later than the model's latest version",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, nil), updateReference(hubTestName, publicTestModel, "9.0.0", types.HubContentTypeModelReference)),
				Code:  "ValidationException",
			},
			{
				Rule: "MinVersion is required",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, nil), func(ctx context.Context, f *hubFake) error {
					_, err := f.UpdateHubContentReference(ctx, &sagemaker.UpdateHubContentReferenceInput{HubName: aws.String(hubTestName), HubContentName: aws.String(publicTestModel), HubContentType: types.HubContentTypeModelReference})
					return err
				}),
				Code: "ValidationException",
			},
			{
				Rule:  "1.0.0 allows every version",
				Check: hubAgainst(createReference(hubTestName, publicTestModel, nil), updateReference(hubTestName, publicTestModel, "1.0.0", types.HubContentTypeModelReference)),
			},
		},
		Unclear: hubValidationUnclear + " The page says the minimum version must be older than the latest available one, " +
			"without the error code; the fake answers ValidationError for a later one and takes the latest itself. It " +
			"has no way to remove MinVersion, so the handler rejects a template that drops it.",
	},
	"DeleteHubContentReference": {
		Doc: hubReference + "API_DeleteHubContentReference.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the reference exists",
				Break: hubAgainst(deleteReference(hubTestName, publicTestModel)),
				Code:  hubNotFound,
			},
			{
				Rule: "a deleted reference is gone",
				Check: hubAgainst(createReference(hubTestName, publicTestModel, nil), deleteReference(hubTestName, publicTestModel),
					describeReference(hubTestName, publicTestModel, ""), describeReference(hubTestName, publicTestModel, ""),
					expectErr(describeReference(hubTestName, publicTestModel, ""), hubNotFound)),
			},
		},
		Unclear: "The page doesn't say whether AWS removes the reference at once. AWS did in a run against real AWS; the " +
			"fake still shows it Deleting for two reads, so the handler waits for it to be gone.",
	},
	"AddTags": {
		Doc: hubReference + "API_AddTags.html",
		Rules: []nativetest.Rule{
			{
				Rule: "a resource has at most 50 tags",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, nil), func(ctx context.Context, f *hubFake) error {
					_, err := f.AddTags(ctx, &sagemaker.AddTagsInput{ResourceArn: aws.String(referenceArn), Tags: many(51)})
					return err
				}),
				Code: "ValidationException",
			},
		},
		Unclear: "The page doesn't list hub content among the resources it tags. In a run against real AWS, the tag " +
			"calls took a reference's ARN without its version and answered it with its version with ValidationException, " +
			"and so does the fake. The page doesn't name the error of a resource AWS doesn't have; the fake answers " +
			"ResourceNotFound.",
	},
	"DeleteTags": {
		Doc: hubReference + "API_DeleteTags.html",
		Rules: []nativetest.Rule{
			{
				Rule: "TagKeys has 1 to 50 keys",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, nil), func(ctx context.Context, f *hubFake) error {
					_, err := f.DeleteTags(ctx, &sagemaker.DeleteTagsInput{ResourceArn: aws.String(referenceArn)})
					return err
				}),
				Code: "ValidationException",
			},
		},
	},
	"ListTags": {
		Doc: hubReference + "API_ListTags.html",
		Rules: []nativetest.Rule{
			{
				Rule: "a reference's ARN is taken without its version",
				Break: hubAgainst(createReference(hubTestName, publicTestModel, nil), func(ctx context.Context, f *hubFake) error {
					_, err := f.ListTags(ctx, &sagemaker.ListTagsInput{ResourceArn: aws.String(referenceArn + "/2.3.1")})
					return err
				}),
				Code: "ValidationException",
			},
			{
				Rule: "a call with NextToken lists the next page",
				Check: hubAgainst(createReference(hubTestName, publicTestModel, func(in *sagemaker.CreateHubContentReferenceInput) {
					in.Tags = many(3)
				}), func(ctx context.Context, f *hubFake) error {
					got := 0
					var token *string
					for {
						out, err := f.ListTags(ctx, &sagemaker.ListTagsInput{ResourceArn: aws.String(referenceArn), NextToken: token})
						if err != nil {
							return err
						}
						got += len(out.Tags)
						if token = out.NextToken; token == nil {
							break
						}
					}
					if got != 3 {
						return fmt.Errorf("AWS lists %d tags across the pages, not 3", got)
					}
					return nil
				}),
			},
		},
	},
}

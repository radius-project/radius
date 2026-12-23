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

package licensemanager

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslicensemanager "github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const grantReference = "https://docs.aws.amazon.com/license-manager/latest/APIReference/"

// grantCall is a call against a fake License Manager API.
type grantCall func(ctx context.Context, f *grantFake) error

// grantAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has the
// fake's grants. It stops at the first call that fails, and returns its error.
func grantAgainst(calls ...grantCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addGrants(store)
		f := newGrantFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func acceptGrant(arn string) grantCall {
	return func(ctx context.Context, f *grantFake) error {
		_, err := f.AcceptGrant(ctx, &awslicensemanager.AcceptGrantInput{GrantArn: aws.String(arn)})
		return err
	}
}

func grantVersion(in *awslicensemanager.CreateGrantVersionInput) grantCall {
	return func(ctx context.Context, f *grantFake) error {
		_, err := f.CreateGrantVersion(ctx, in)
		return err
	}
}

// statusVersion returns the version of the grant with the ARN that sets status, with the client token.
func statusVersion(arn string, status types.GrantStatus, token string) grantCall {
	return grantVersion(&awslicensemanager.CreateGrantVersionInput{GrantArn: aws.String(arn), Status: status, ClientToken: aws.String(token)})
}

func rejectGrant(arn string) grantCall {
	return func(ctx context.Context, f *grantFake) error {
		_, err := f.RejectGrant(ctx, &awslicensemanager.RejectGrantInput{GrantArn: aws.String(arn)})
		return err
	}
}

func getGrant(arn string) grantCall {
	return func(ctx context.Context, f *grantFake) error {
		_, err := f.GetGrant(ctx, &awslicensemanager.GetGrantInput{GrantArn: aws.String(arn)})
		return err
	}
}

// grantIs returns a call that fails unless AWS reports the grant with the ARN in status, at version when it isn't "".
func grantIs(arn string, status types.GrantStatus, version string) grantCall {
	return func(ctx context.Context, f *grantFake) error {
		out, err := f.GetGrant(ctx, &awslicensemanager.GetGrantInput{GrantArn: aws.String(arn)})
		if err != nil {
			return err
		}
		if out.Grant.GrantStatus != status || version != "" && aws.ToString(out.Grant.Version) != version {
			return fmt.Errorf("the grant is %s at version %s, not %s at version %s", out.Grant.GrantStatus, aws.ToString(out.Grant.Version), status, version)
		}
		return nil
	}
}

// acceptedGrantAPI records the License Manager and STS calls AcceptedGrant makes.
var acceptedGrantAPI = map[string]nativetest.Call{
	"AcceptGrant": {
		Doc: grantReference + "API_AcceptGrant.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the grant ARN has the form of a grant's ARN",
				Break: grantAgainst(acceptGrant("arn:aws:license-manager::210987654321:grant:g-0123456789ABCDEF0123456789ABCDE0")),
				Code:  grantInvalidParameter,
			},
			{
				Rule:  "the grant exists in the call's Region",
				Break: grantAgainst(acceptGrant(grantTestMissing)),
				Code:  grantInvalid,
			},
			{
				Rule:  "the grant's home is the call's Region",
				Break: grantAgainst(acceptGrant(grantTestElsewhere)),
				Code:  grantInvalid,
			},
			{
				Rule:  "only the grantee accepts a grant",
				Break: grantAgainst(acceptGrant(grantTestOutbound)),
				Code:  grantDenied,
			},
			{
				Rule:  "only a grant pending acceptance can be accepted",
				Break: grantAgainst(acceptGrant(grantTestARN), acceptGrant(grantTestARN)),
				Code:  grantInvalid,
			},
			{
				Rule:  "a rejected grant can't be accepted",
				Break: grantAgainst(acceptGrant(grantTestRejected)),
				Code:  grantInvalid,
			},
			{
				Rule:  "an accepted grant is DISABLED, at a new version",
				Doc:   "https://docs.aws.amazon.com/license-manager/latest/userguide/granted-licenses.html",
				Check: grantAgainst(grantIs(grantTestARN, types.GrantStatusPendingAccept, "1"), acceptGrant(grantTestARN), grantIs(grantTestARN, types.GrantStatusDisabled, "2")),
			},
		},
		Unclear: "The page doesn't say which status an accepted grant has; it was DISABLED in runs against real AWS, and the " +
			"grantee activates it with CreateGrantVersion, and so does the fake. It doesn't name the codes: AWS answered a grant " +
			"it doesn't have, a grant whose home is another Region, and a grant that isn't pending acceptance with " +
			"ValidationException, and an ARN with uppercase letters, a Region, or another resource type with " +
			"InvalidParameterValueException, and so does the fake. It doesn't say what AWS answers a caller that isn't the " +
			"grantee; the fake answers AccessDeniedException.",
	},
	"CreateGrantVersion": {
		Doc: grantReference + "API_CreateGrantVersion.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "ClientToken is required",
				Break: grantAgainst(acceptGrant(grantTestARN), grantVersion(&awslicensemanager.CreateGrantVersionInput{GrantArn: aws.String(grantTestARN), Status: types.GrantStatusActive})),
				Code:  grantInvalid,
			},
			{
				Rule:  "the grant exists in the call's Region",
				Break: grantAgainst(statusVersion(grantTestMissing, types.GrantStatusActive, "t")),
				Code:  grantInvalid,
			},
			{
				Rule:  "the grantee sets Status to ACTIVE or DISABLED",
				Break: grantAgainst(acceptGrant(grantTestARN), statusVersion(grantTestARN, types.GrantStatusRejected, "t")),
				Code:  grantInvalid,
			},
			{
				Rule:  "the grant is accepted",
				Break: grantAgainst(statusVersion(grantTestARN, types.GrantStatusActive, "t")),
				Code:  grantInvalid,
			},
			{
				Rule: "SourceVersion, when given, is the grant's latest version",
				Break: grantAgainst(acceptGrant(grantTestARN), grantVersion(&awslicensemanager.CreateGrantVersionInput{
					GrantArn: aws.String(grantTestARN), Status: types.GrantStatusActive, ClientToken: aws.String("t"), SourceVersion: aws.String("1"),
				})),
				Code: grantInvalid,
			},
			{
				Rule:  "a version changes something",
				Break: grantAgainst(acceptGrant(grantTestARN), statusVersion(grantTestARN, types.GrantStatusDisabled, "t")),
				Code:  grantInvalid,
			},
			{
				Rule:  "a client token sent again with the same parameters returns the first version",
				Check: grantAgainst(acceptGrant(grantTestARN), statusVersion(grantTestARN, types.GrantStatusActive, "t"), statusVersion(grantTestARN, types.GrantStatusActive, "t"), grantIs(grantTestARN, types.GrantStatusActive, "3")),
			},
			{
				Rule:  "a client token sent again with other parameters fails",
				Break: grantAgainst(acceptGrant(grantTestARN), statusVersion(grantTestARN, types.GrantStatusActive, "t"), statusVersion(grantTestARN, types.GrantStatusDisabled, "t")),
				Code:  grantInvalid,
			},
			{
				Rule:  "the version's status is the grant's",
				Check: grantAgainst(acceptGrant(grantTestARN), statusVersion(grantTestARN, types.GrantStatusActive, "a"), grantIs(grantTestARN, types.GrantStatusActive, "3"), statusVersion(grantTestARN, types.GrantStatusDisabled, "b"), grantIs(grantTestARN, types.GrantStatusDisabled, "4")),
			},
		},
		Unclear: "The page states none of these rules. In runs against real AWS it answered each break with " +
			"ValidationException: a version of a grant pending acceptance or rejected, a status other than ACTIVE or " +
			"DISABLED, a SourceVersion older or newer than the latest, a version that changes nothing, and a client token " +
			"sent again with another status. It took a version without SourceVersion and applied it to the latest version, " +
			"and it returned the first version for a client token sent again with the same parameters. The fake does the " +
			"same, and keeps every token; the page doesn't say for how long AWS keeps one. It doesn't say what AWS answers " +
			"a caller that isn't the grantee; the fake answers AccessDeniedException.",
	},
	"GetGrant": {
		Doc: grantReference + "API_GetGrant.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the grant ARN has the form of a grant's ARN",
				Break: grantAgainst(getGrant("arn:aws:license-manager:us-west-2:210987654321:grant:g-0123456789abcdef0123456789abcde0")),
				Code:  grantInvalidParameter,
			},
			{
				Rule:  "the grant exists in the call's Region",
				Break: grantAgainst(getGrant(grantTestMissing)),
				Code:  grantInvalid,
			},
			{
				Rule:  "the grant's home is the call's Region",
				Break: grantAgainst(getGrant(grantTestElsewhere)),
				Code:  grantInvalid,
			},
			{
				Rule:  "AWS reports the grant's status",
				Check: grantAgainst(grantIs(grantTestARN, types.GrantStatusPendingAccept, "1"), grantIs(grantTestRejected, types.GrantStatusRejected, "1")),
			},
		},
		Unclear: "The page doesn't name the code of a grant AWS doesn't have; a run against real AWS answered " +
			"ValidationException, for a grant whose home is another Region too, and so does the fake.",
	},
	"RejectGrant": {
		Doc: grantReference + "API_RejectGrant.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the grant exists in the call's Region",
				Break: grantAgainst(rejectGrant(grantTestMissing)),
				Code:  grantInvalid,
			},
			{
				Rule:  "only the grantee rejects a grant",
				Break: grantAgainst(rejectGrant(grantTestOutbound)),
				Code:  grantDenied,
			},
			{
				Rule:  "a rejected grant can't be rejected again",
				Break: grantAgainst(rejectGrant(grantTestRejected)),
				Code:  grantInvalid,
			},
			{
				Rule:  "a grant the grantee accepted, ACTIVE or DISABLED, can be rejected, and is REJECTED",
				Check: grantAgainst(acceptGrant(grantTestARN), statusVersion(grantTestARN, types.GrantStatusActive, "t"), rejectGrant(grantTestARN), grantIs(grantTestARN, types.GrantStatusRejected, "4")),
			},
		},
		Unclear: "The page states no rule. A run against real AWS rejected an ACTIVE and a DISABLED grant, and answered a " +
			"rejected one with ValidationException, saying only PENDING_ACCEPT and DISABLED grants can be rejected, and so " +
			"does the fake. It doesn't say what AWS answers a caller that isn't the grantee; the fake answers " +
			"AccessDeniedException.",
	},
	"ListReceivedGrants": {
		Doc: grantReference + "API_ListReceivedGrants.html",
		Rules: []nativetest.Rule{
			{
				Rule: "MaxResults is from 1 to 100",
				Break: grantAgainst(func(ctx context.Context, f *grantFake) error {
					_, err := f.ListReceivedGrants(ctx, &awslicensemanager.ListReceivedGrantsInput{MaxResults: aws.Int32(101)})
					return err
				}),
				Code: grantInvalidParameter,
			},
			{
				Rule: "only the filters the page lists are supported",
				Break: grantAgainst(func(ctx context.Context, f *grantFake) error {
					_, err := f.ListReceivedGrants(ctx, &awslicensemanager.ListReceivedGrantsInput{Filters: []types.Filter{{Name: aws.String("Bogus"), Values: []string{"x"}}}})
					return err
				}),
				Code: grantInvalid,
			},
			{
				Rule: "AWS lists the grants the account received, across pages",
				Check: grantAgainst(func(ctx context.Context, f *grantFake) error {
					input := &awslicensemanager.ListReceivedGrantsInput{MaxResults: aws.Int32(1), Filters: []types.Filter{{Name: aws.String("GrantStatus"), Values: []string{"PENDING_ACCEPT"}}}}
					count := 0
					for {
						page, err := f.ListReceivedGrants(ctx, input)
						if err != nil {
							return err
						}
						count += len(page.Grants)
						if page.NextToken == nil {
							break
						}
						input.NextToken = page.NextToken
					}
					if count != 3 {
						return fmt.Errorf("AWS lists %d grants pending acceptance by the account, not 3", count)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say that AWS lists grants whose home is another Region; a run against real AWS in " +
			"us-west-2 listed grants whose home is us-east-1, and so does the fake. It answered a MaxResults of 101 with " +
			"InvalidParameterValueException and an unknown filter with ValidationException, and so does the fake.",
	},
	"GetCallerIdentity": {
		Doc: "https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html",
		Rules: []nativetest.Rule{{
			Rule: "STS returns the account of the caller, and no permission is needed",
			Check: grantAgainst(func(ctx context.Context, f *grantFake) error {
				out, err := f.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
				if err != nil || aws.ToString(out.Account) != grantTestAccount {
					return fmt.Errorf("STS returned %v, %v", out, err)
				}
				return nil
			}),
		}},
	},
}

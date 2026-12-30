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

package ram

import (
	"context"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsram "github.com/aws/aws-sdk-go-v2/service/ram"
	"github.com/aws/aws-sdk-go-v2/service/ram/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const shareReference = "https://docs.aws.amazon.com/ram/latest/APIReference/"

// shareCall is a call against a fake RAM API.
type shareCall func(ctx context.Context, f *shareFake) error

// shareAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has the
// fake's shares. It stops at the first call that fails, and returns its error.
func shareAgainst(calls ...shareCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addShares(store)
		f := newShareFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// invitationOf returns the ARN of the latest invitation of the share for the account.
func invitationOf(f *shareFake, share string) string {
	latest := ""
	for _, arn := range f.store.List(invitationType) {
		if i := f.store.Resource(invitationType, arn); i["ResourceShareArn"] == share {
			latest = arn
		}
	}
	return latest
}

func acceptShare(share string, token *string) shareCall {
	return func(ctx context.Context, f *shareFake) error {
		return acceptInvitation(invitationOf(f, share), token)(ctx, f)
	}
}

func acceptInvitation(arn string, token *string) shareCall {
	return func(ctx context.Context, f *shareFake) error {
		_, err := f.AcceptResourceShareInvitation(ctx, &awsram.AcceptResourceShareInvitationInput{ResourceShareInvitationArn: aws.String(arn), ClientToken: token})
		return err
	}
}

func leaveShare(share string, principal string) shareCall {
	return func(ctx context.Context, f *shareFake) error {
		_, err := f.DisassociateResourceShare(ctx, &awsram.DisassociateResourceShareInput{ResourceShareArn: aws.String(share), Principals: []string{principal}})
		return err
	}
}

func readShares(in *awsram.GetResourceSharesInput) shareCall {
	return func(ctx context.Context, f *shareFake) error {
		_, err := f.GetResourceShares(ctx, in)
		return err
	}
}

func readInvitations(in *awsram.GetResourceShareInvitationsInput) shareCall {
	return func(ctx context.Context, f *shareFake) error {
		_, err := f.GetResourceShareInvitations(ctx, in)
		return err
	}
}

// memberOf returns a call that fails unless AWS lists the share for the account exactly when member is true, and lists
// an invitation of the share exactly when invited is true.
func memberOf(share string, member bool, invited bool) shareCall {
	return func(ctx context.Context, f *shareFake) error {
		_, err := f.GetResourceShares(ctx, &awsram.GetResourceSharesInput{ResourceOwner: types.ResourceOwnerOtherAccounts, ResourceShareArns: []string{share}})
		if listed := err == nil; listed != member {
			return fmt.Errorf("AWS lists the share for the account: %t, not %t (%v)", listed, member, err)
		}
		count := 0
		pages := awsram.NewGetResourceShareInvitationsPaginator(f, &awsram.GetResourceShareInvitationsInput{ResourceShareArns: []string{share}})
		for pages.HasMorePages() {
			out, err := pages.NextPage(ctx)
			if err != nil {
				return err
			}
			count += len(out.ResourceShareInvitations)
		}
		if listed := count > 0; listed != invited {
			return fmt.Errorf("AWS lists an invitation of the share: %t, not %t", listed, invited)
		}
		return nil
	}
}

// acceptedShareAPI records the RAM and STS calls AcceptedResourceShare makes.
var acceptedShareAPI = map[string]nativetest.Call{
	"GetResourceShareInvitations": {
		Doc: shareReference + "API_GetResourceShareInvitations.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "share ARNs and invitation ARNs can't be combined",
				Break: shareAgainst(readInvitations(&awsram.GetResourceShareInvitationsInput{ResourceShareArns: []string{shareTestARN}, ResourceShareInvitationArns: []string{"arn:aws:ram:us-west-2:210987654321:resource-share-invitation/fedcba98-7654-3210-fedc-ba9876543200"}})),
				Code:  shareInvalidParameter,
			},
			{
				Rule:  "a share ARN is an ARN of the call's Region",
				Break: shareAgainst(readInvitations(&awsram.GetResourceShareInvitationsInput{ResourceShareArns: []string{"arn:aws:ram:us-east-1:210987654321:resource-share/01234567-89ab-cdef-0123-456789abcde0"}})),
				Code:  shareMalformed,
			},
			{
				Rule:  "MaxResults is from 1 to 500",
				Break: shareAgainst(readInvitations(&awsram.GetResourceShareInvitationsInput{MaxResults: aws.Int32(0)})),
				Code:  shareInvalidMax,
			},
			{
				Rule: "the invitations of the shares named are listed, across pages",
				Check: shareAgainst(func(ctx context.Context, f *shareFake) error {
					for range 3 {
						addInvitation(f.store, shareTestOther, shareTestAccount, types.ResourceShareInvitationStatusRejected)
					}
					count := 0
					pages := awsram.NewGetResourceShareInvitationsPaginator(f, &awsram.GetResourceShareInvitationsInput{ResourceShareArns: []string{shareTestOther}, MaxResults: aws.Int32(1)})
					for pages.HasMorePages() {
						page, err := pages.NextPage(ctx)
						if err != nil {
							return err
						}
						for _, i := range page.ResourceShareInvitations {
							if aws.ToString(i.ResourceShareArn) != shareTestOther {
								return fmt.Errorf("AWS lists an invitation of %s", aws.ToString(i.ResourceShareArn))
							}
							count++
						}
					}
					if count != 4 {
						return fmt.Errorf("AWS lists %d invitations of the share, not 4", count)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say what AWS answers for a share it doesn't have. In runs against real AWS it listed no " +
			"invitations for a share ID in the form AWS assigns, or in uppercase, and answered UnknownResourceException for " +
			"another ID, and so does the fake. It listed no invitation of a share the account left, and so does the fake. It " +
			"took a MaxResults of 501; the fake follows the page.",
	},
	"AcceptResourceShareInvitation": {
		Doc: shareReference + "API_AcceptResourceShareInvitation.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the invitation exists",
				Break: shareAgainst(acceptInvitation("arn:aws:ram:us-west-2:210987654321:resource-share-invitation/fedcba98-7654-3210-fedc-ba9876543299", nil)),
				Code:  invitationNotFound,
			},
			{
				Rule:  "the invitation ARN is an ARN",
				Break: shareAgainst(acceptInvitation("bad", nil)),
				Code:  shareMalformed,
			},
			{
				Rule:  "an accepted invitation can't be accepted again",
				Break: shareAgainst(acceptShare(shareTestARN, nil), acceptShare(shareTestARN, nil)),
				Code:  invitationAccepted,
			},
			{
				Rule:  "a rejected invitation can't be accepted",
				Break: shareAgainst(acceptShare(shareTestRejected, nil)),
				Code:  invitationRejected,
			},
			{
				Rule:  "an expired invitation can't be accepted",
				Break: shareAgainst(acceptShare(shareTestExpired, nil)),
				Code:  invitationExpired,
			},
			{
				Rule:  "a client token sent again with the same parameters returns the first result",
				Check: shareAgainst(acceptShare(shareTestARN, aws.String("token")), acceptShare(shareTestARN, aws.String("token")), memberOf(shareTestARN, true, true)),
			},
			{
				Rule:  "a client token sent again with other parameters fails",
				Break: shareAgainst(acceptShare(shareTestARN, aws.String("token")), acceptShare(shareTestOther, aws.String("token"))),
				Code:  shareTokenMismatch,
			},
			{
				Rule:  "the account that accepts is a member of the share",
				Doc:   "https://docs.aws.amazon.com/ram/latest/userguide/working-with-shared-invitations.html",
				Check: shareAgainst(memberOf(shareTestARN, false, true), acceptShare(shareTestARN, nil), memberOf(shareTestARN, true, true)),
			},
		},
		Unclear: "The page doesn't say what AWS answers for another account's invitation; the fake answers " +
			"ResourceShareInvitationArnNotFoundException, and the handler only accepts invitations AWS listed for the " +
			"account. AWS answered a value that isn't an ARN with UnauthorizedException in a run against real AWS; the " +
			"fake answers MalformedArnException, as the page says, and the handler only sends ARNs AWS returned. It " +
			"doesn't say how soon AWS lists the share for the account; it was at once in a run against real AWS, and the " +
			"handler declares a margin (CreateVisibility).",
	},
	"GetResourceShares": {
		Doc: shareReference + "API_GetResourceShares.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "ResourceOwner is SELF or OTHER-ACCOUNTS",
				Break: shareAgainst(readShares(&awsram.GetResourceSharesInput{})),
				Code:  shareInvalidParameter,
			},
			{
				Rule:  "share ARNs and a share status can't be combined",
				Break: shareAgainst(readShares(&awsram.GetResourceSharesInput{ResourceOwner: types.ResourceOwnerOtherAccounts, ResourceShareArns: []string{shareTestARN}, ResourceShareStatus: types.ResourceShareStatusActive})),
				Code:  shareInvalidParameter,
			},
			{
				Rule:  "a share ARN is an ARN of the call's Region",
				Break: shareAgainst(readShares(&awsram.GetResourceSharesInput{ResourceOwner: types.ResourceOwnerOtherAccounts, ResourceShareArns: []string{"arn:aws:ram:us-east-1:210987654321:resource-share/01234567-89ab-cdef-0123-456789abcde0"}})),
				Code:  shareMalformed,
			},
			{
				Rule:  "a share named by ARN is one the account is a member of",
				Break: shareAgainst(readShares(&awsram.GetResourceSharesInput{ResourceOwner: types.ResourceOwnerOtherAccounts, ResourceShareArns: []string{shareTestARN}})),
				Code:  shareNotFound,
			},
			{
				Rule: "OTHER-ACCOUNTS lists the shares the account is a member of, across pages",
				Check: shareAgainst(acceptShare(shareTestARN, nil), acceptShare(shareTestOther, nil), acceptShare(shareTestFixed, nil), func(ctx context.Context, f *shareFake) error {
					arns := []string{}
					pages := awsram.NewGetResourceSharesPaginator(f, &awsram.GetResourceSharesInput{ResourceOwner: types.ResourceOwnerOtherAccounts, MaxResults: aws.Int32(2)})
					for pages.HasMorePages() {
						page, err := pages.NextPage(ctx)
						if err != nil {
							return err
						}
						for _, s := range page.ResourceShares {
							arns = append(arns, aws.ToString(s.ResourceShareArn))
						}
					}
					slices.Sort(arns)
					if want := []string{shareTestARN, shareTestOther, shareTestFixed}; !slices.Equal(arns, want) {
						return fmt.Errorf("AWS lists %v, not %v", arns, want)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say what AWS answers for a share the account isn't a member of. In runs against real " +
			"AWS it answered UnknownResourceException for a share pending acceptance, a share the account left, and one " +
			"AWS doesn't have, and it answered combining share ARNs with a status with InvalidParameterException, and so " +
			"does the fake.",
	},
	"DisassociateResourceShare": {
		Doc: shareReference + "API_DisassociateResourceShare.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the account is a member of the share",
				Break: shareAgainst(leaveShare(shareTestARN, shareTestAccount)),
				Code:  shareNotFound,
			},
			{
				Rule:  "an account that doesn't own the share removes only itself",
				Doc:   "https://docs.aws.amazon.com/ram/latest/userguide/working-with-shared-leave.html",
				Break: shareAgainst(acceptShare(shareTestARN, nil), leaveShare(shareTestARN, shareTestOwner)),
				Code:  shareInvalidParameter,
			},
			{
				Rule:  "an account leaves only a share whose resource types support leaving",
				Doc:   "https://docs.aws.amazon.com/ram/latest/userguide/working-with-shared-leave.html",
				Break: shareAgainst(acceptShare(shareTestFixed, nil), leaveShare(shareTestFixed, shareTestAccount)),
				Code:  shareNotPermitted,
			},
			{
				Rule: "a share that isn't active can't be left",
				Break: shareAgainst(acceptShare(shareTestARN, nil), func(ctx context.Context, f *shareFake) error {
					s := f.store.Resource(shareRequestType, shareTestARN)
					s["Status"] = string(types.ResourceShareStatusDeleting)
					f.store.Put(shareRequestType, shareTestARN, s)
					return leaveShare(shareTestARN, shareTestAccount)(ctx, f)
				}),
				Code: shareState,
			},
			{
				Rule:  "an account that left a share is no longer a member, and has no invitation of it",
				Doc:   "https://docs.aws.amazon.com/ram/latest/userguide/working-with-shared-leave.html",
				Check: shareAgainst(acceptShare(shareTestARN, nil), leaveShare(shareTestARN, shareTestAccount), memberOf(shareTestARN, false, false)),
			},
		},
		Unclear: "The page doesn't name the code of a leave AWS refuses; a run against real AWS answered a share of a " +
			"placement group with OperationNotPermittedException, and a principal that isn't the caller's account with " +
			"InvalidParameterException, and a share the account already left with UnknownResourceException, and so does " +
			"the fake. It doesn't say which states InvalidStateTransitionException is for; the fake answers it for a share " +
			"that isn't active, such as one being deleted. The leave took effect at once in a run against real AWS.",
	},
	"GetCallerIdentity": {
		Doc: "https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html",
		Rules: []nativetest.Rule{{
			Rule: "STS returns the account of the caller, and no permission is needed",
			Check: shareAgainst(func(ctx context.Context, f *shareFake) error {
				out, err := f.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
				if err != nil || aws.ToString(out.Account) != shareTestAccount {
					return fmt.Errorf("STS returned %v, %v", out, err)
				}
				return nil
			}),
		}},
	},
}

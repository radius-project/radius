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

package networkfirewall

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	networkfirewallsdk "github.com/aws/aws-sdk-go-v2/service/networkfirewall"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const attachmentReference = "https://docs.aws.amazon.com/network-firewall/latest/APIReference/"

// attachmentCall is a call against a fake API for the transit gateway attachments of firewalls.
type attachmentCall func(ctx context.Context, f *attachmentFake) error

// attachmentAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which
// has the fake's attachments. It stops at the first call that fails, and returns its error.
func attachmentAgainst(calls ...attachmentCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addAttachmentRequests(store)
		f := newAttachmentFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func acceptAttachment(id string) attachmentCall {
	return func(ctx context.Context, f *attachmentFake) error {
		_, err := f.AcceptNetworkFirewallTransitGatewayAttachment(ctx, &networkfirewallsdk.AcceptNetworkFirewallTransitGatewayAttachmentInput{TransitGatewayAttachmentId: aws.String(id)})
		return err
	}
}

func deleteAttachment(id string) attachmentCall {
	return func(ctx context.Context, f *attachmentFake) error {
		_, err := f.DeleteNetworkFirewallTransitGatewayAttachment(ctx, &networkfirewallsdk.DeleteNetworkFirewallTransitGatewayAttachmentInput{TransitGatewayAttachmentId: aws.String(id)})
		return err
	}
}

// describeAttachment returns a call that fails unless EC2 describes the attachment with the ID in one of states.
func describeAttachment(id string, states ...ec2types.TransitGatewayAttachmentState) attachmentCall {
	return func(ctx context.Context, f *attachmentFake) error {
		out := &ec2.DescribeTransitGatewayAttachmentsOutput{}
		pages := ec2.NewDescribeTransitGatewayAttachmentsPaginator(f, &ec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{id}})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return err
			}
			out.TransitGatewayAttachments = append(out.TransitGatewayAttachments, page.TransitGatewayAttachments...)
		}
		if len(out.TransitGatewayAttachments) != 1 {
			return fmt.Errorf("EC2 describes %d attachments, not 1", len(out.TransitGatewayAttachments))
		}
		state := out.TransitGatewayAttachments[0].State
		for _, s := range states {
			if s == state {
				return nil
			}
		}
		return fmt.Errorf("the attachment is %s, not one of %v", state, states)
	}
}

// readAttachment describes the attachment with the ID n times.
func readAttachment(id string, n int) attachmentCall {
	return func(ctx context.Context, f *attachmentFake) error {
		for range n {
			pages := ec2.NewDescribeTransitGatewayAttachmentsPaginator(f, &ec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{id}})
			for pages.HasMorePages() {
				if _, err := pages.NextPage(ctx); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

// acceptedAttachmentAPI records the Network Firewall, EC2, and STS calls AcceptedTransitGatewayAttachment makes.
var acceptedAttachmentAPI = map[string]nativetest.Call{
	"AcceptNetworkFirewallTransitGatewayAttachment": {
		Doc: attachmentReference + "API_AcceptNetworkFirewallTransitGatewayAttachment.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the attachment ID matches ^tgw-attach-[0-9a-z]+$",
				Break: attachmentAgainst(acceptAttachment("vpc-0123456789abcdef0")),
				Code:  firewallInvalid,
			},
			{
				Rule:  "the attachment exists",
				Break: attachmentAgainst(acceptAttachment(attachmentTestMissing)),
				Code:  firewallDenied,
			},
			{
				Rule:  "the transit gateway owner accepts",
				Doc:   "https://docs.aws.amazon.com/network-firewall/latest/developerguide/tgw-firewall.html",
				Break: attachmentAgainst(acceptAttachment(attachmentTestOutbound)),
				Code:  firewallDenied,
			},
			{
				Rule:  "the attachment is pending acceptance",
				Break: attachmentAgainst(acceptAttachment(attachmentTestRejected)),
				Code:  firewallInvalid,
			},
			{
				Rule: "an accepted attachment is pending, then available",
				Check: attachmentAgainst(acceptAttachment(attachmentTestID), describeAttachment(attachmentTestID, ec2types.TransitGatewayAttachmentStatePending),
					readAttachment(attachmentTestID, attachmentPendingReads), describeAttachment(attachmentTestID, ec2types.TransitGatewayAttachmentStateAvailable)),
			},
			{
				Rule:  "a deleted attachment can't be accepted again",
				Break: attachmentAgainst(acceptAttachment(attachmentTestID), deleteAttachment(attachmentTestID), acceptAttachment(attachmentTestID)),
				Code:  firewallInvalid,
			},
		},
		Unclear: "The page doesn't say what AWS answers for an attachment it doesn't have, or that isn't pending " +
			"acceptance. In runs against real AWS, it answered an attachment it doesn't have with AccessDeniedException, " +
			"and a deleted one with InvalidRequestException (\"associated with a firewall in an incorrect state\"), and so " +
			"does the fake, which answers the same for any attachment that isn't pending acceptance. AWS took the accept " +
			"while the firewall was PROVISIONING, and EC2 described the attachment as pending for about 9 minutes, then " +
			"available.",
	},
	"DeleteNetworkFirewallTransitGatewayAttachment": {
		Doc: attachmentReference + "API_DeleteNetworkFirewallTransitGatewayAttachment.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the attachment exists",
				Break: attachmentAgainst(deleteAttachment(attachmentTestMissing)),
				Code:  firewallDenied,
			},
			{
				Rule: "the firewall owner or the transit gateway owner deletes the attachment, which is deleting, then deleted",
				Check: attachmentAgainst(acceptAttachment(attachmentTestID), deleteAttachment(attachmentTestID), describeAttachment(attachmentTestID, ec2types.TransitGatewayAttachmentStateDeleting),
					readAttachment(attachmentTestID, attachmentDeletingReads), describeAttachment(attachmentTestID, ec2types.TransitGatewayAttachmentStateDeleted)),
			},
			{
				Rule: "deleting a deleted attachment changes nothing",
				Check: attachmentAgainst(acceptAttachment(attachmentTestID), deleteAttachment(attachmentTestID), readAttachment(attachmentTestID, attachmentDeletingReads+1),
					deleteAttachment(attachmentTestID), describeAttachment(attachmentTestID, ec2types.TransitGatewayAttachmentStateDeleted)),
			},
			{
				Rule:  "a rejected attachment can't be deleted",
				Break: attachmentAgainst(deleteAttachment(attachmentTestRejected)),
				Code:  firewallInvalid,
			},
			{
				Rule:  "the transit gateway owner can't delete the attachment of a firewall of its own account",
				Break: attachmentAgainst(deleteAttachment(attachmentTestOwn)),
				Code:  firewallDenied,
			},
		},
		Unclear: "The page doesn't say what AWS answers for the attachment of a firewall of the transit gateway's own " +
			"account, which AWS attaches without a request; a reviewer's run against real AWS answered a delete by the " +
			"transit gateway owner with AccessDeniedException, and so does the fake. It doesn't say whether AWS deletes an " +
			"attachment that is rollingBack; the fake answers InvalidRequestException, and the handler keeps the record. " +
			"The page doesn't say what AWS answers for an attachment that is deleted, pending acceptance, or rejected. " +
			"A delete of a deleted attachment returned DELETING and changed nothing in a run against real AWS, and so does " +
			"the fake. For the others, the fake answers InvalidRequestException, and the handler reads the attachment " +
			"first, and again when it gets it. Once the transit gateway owner deleted the attachment, the firewall reported " +
			"that it must be deleted and created again.",
	},
	"DescribeTransitGatewayAttachments": {
		Doc: "https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeTransitGatewayAttachments.html",
		Rules: []nativetest.Rule{
			{
				Rule: "an attachment named by ID exists",
				Break: attachmentAgainst(func(ctx context.Context, f *attachmentFake) error {
					_, err := f.DescribeTransitGatewayAttachments(ctx, &ec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{attachmentTestMissing}})
					return err
				}),
				Code: attachmentNotFound,
			},
			{
				Rule: "an attachment ID is of the form EC2 assigns",
				Break: attachmentAgainst(func(ctx context.Context, f *attachmentFake) error {
					_, err := f.DescribeTransitGatewayAttachments(ctx, &ec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{"tgw-attach-0123456789ABCDEF0"}})
					return err
				}),
				Code: attachmentMalformed,
			},
			{
				Rule: "MaxResults is from 5 to 1000",
				Break: attachmentAgainst(func(ctx context.Context, f *attachmentFake) error {
					_, err := f.DescribeTransitGatewayAttachments(ctx, &ec2.DescribeTransitGatewayAttachmentsInput{MaxResults: aws.Int32(4)})
					return err
				}),
				Code: ec2InvalidParameter,
			},
			{
				Rule: "filters list only the attachments that match, across pages",
				Check: attachmentAgainst(func(ctx context.Context, f *attachmentFake) error {
					for i := range 7 {
						addAttachmentRequest(f.store, fmt.Sprintf("tgw-attach-0aaaaaaaaaaaaaa%02d", i), attachmentTestGateway, attachmentTestAccount, attachmentTestRequester, string(ec2types.TransitGatewayAttachmentStatePendingAcceptance))
					}
					count := 0
					pages := ec2.NewDescribeTransitGatewayAttachmentsPaginator(f, &ec2.DescribeTransitGatewayAttachmentsInput{MaxResults: aws.Int32(5), Filters: []ec2types.Filter{
						{Name: aws.String("transit-gateway-owner-id"), Values: []string{attachmentTestAccount}},
						{Name: aws.String("state"), Values: []string{string(ec2types.TransitGatewayAttachmentStatePendingAcceptance)}},
					}})
					for pages.HasMorePages() {
						page, err := pages.NextPage(ctx)
						if err != nil {
							return err
						}
						count += len(page.TransitGatewayAttachments)
					}
					if count != 9 {
						return fmt.Errorf("EC2 lists %d attachments to the account's transit gateways pending acceptance, not 9", count)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say how long EC2 describes an attachment that was deleted or rejected; the fake keeps " +
			"every one. It doesn't say how soon an accepted attachment is described as pending; the handler declares a " +
			"margin (CreateVisibility).",
	},
	"GetCallerIdentity": {
		Doc: "https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html",
		Rules: []nativetest.Rule{{
			Rule: "STS returns the account of the caller, and no permission is needed",
			Check: attachmentAgainst(func(ctx context.Context, f *attachmentFake) error {
				out, err := f.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
				if err != nil || aws.ToString(out.Account) != attachmentTestAccount {
					return fmt.Errorf("STS returned %v, %v", out, err)
				}
				return nil
			}),
		}},
	},
}

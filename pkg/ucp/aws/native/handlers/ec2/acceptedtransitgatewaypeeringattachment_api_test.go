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

package ec2

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// tgwGuide is AWS's guide to transit gateway attachments, which states their lifecycle.
const tgwGuide = "https://docs.aws.amazon.com/vpc/latest/tgw/"

// tgwCall is a call against a fake EC2 API for transit gateway attachments.
type tgwCall func(ctx context.Context, f *tgwFake) error

// tgwAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has the
// fake's peerings and VPC attachments. It stops at the first call that fails, and returns its error.
func tgwAgainst(calls ...tgwCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addTgwPeerings(store)
		addTgwVpcAttachments(store)
		f := newTgwFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func acceptTgwPeering(id string) tgwCall {
	return func(ctx context.Context, f *tgwFake) error {
		_, err := f.AcceptTransitGatewayPeeringAttachment(ctx, &awsec2.AcceptTransitGatewayPeeringAttachmentInput{TransitGatewayAttachmentId: aws.String(id)})
		return err
	}
}

func deleteTgwPeering(id string) tgwCall {
	return func(ctx context.Context, f *tgwFake) error {
		_, err := f.DeleteTransitGatewayPeeringAttachment(ctx, &awsec2.DeleteTransitGatewayPeeringAttachmentInput{TransitGatewayAttachmentId: aws.String(id)})
		return err
	}
}

// describeTgwAttachment returns a call that fails unless AWS's list of attachments describes the attachment with the
// ID in one of states.
func describeTgwAttachment(id string, states ...types.TransitGatewayAttachmentState) tgwCall {
	return func(ctx context.Context, f *tgwFake) error {
		out := &awsec2.DescribeTransitGatewayAttachmentsOutput{}
		pages := awsec2.NewDescribeTransitGatewayAttachmentsPaginator(f, &awsec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{id}})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return err
			}
			out.TransitGatewayAttachments = append(out.TransitGatewayAttachments, page.TransitGatewayAttachments...)
		}
		if len(out.TransitGatewayAttachments) != 1 {
			return fmt.Errorf("AWS describes %d attachments, not 1", len(out.TransitGatewayAttachments))
		}
		if state := out.TransitGatewayAttachments[0].State; !slices.Contains(states, state) {
			return fmt.Errorf("the attachment is %s, not one of %v", state, states)
		}
		return nil
	}
}

// readTgwAttachment reads the attachment with the ID n times.
func readTgwAttachment(id string, n int) tgwCall {
	return func(ctx context.Context, f *tgwFake) error {
		for range n {
			pages := awsec2.NewDescribeTransitGatewayAttachmentsPaginator(f, &awsec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{id}})
			for pages.HasMorePages() {
				if _, err := pages.NextPage(ctx); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

var (
	tgwPending   = types.TransitGatewayAttachmentStatePending
	tgwAvailable = types.TransitGatewayAttachmentStateAvailable
	tgwDeleting  = types.TransitGatewayAttachmentStateDeleting
	tgwDeleted   = types.TransitGatewayAttachmentStateDeleted
)

// tgwAttachmentsAPI records DescribeTransitGatewayAttachments and GetCallerIdentity, which both transit gateway
// attachment handlers call.
var tgwAttachmentsAPI = map[string]nativetest.Call{
	"DescribeTransitGatewayAttachments": {
		Doc: peeringReference + "API_DescribeTransitGatewayAttachments.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "an attachment named by ID exists",
				Break: tgwAgainst(readTgwAttachment(tgwTestMissing, 1)),
				Code:  tgwAttachmentNotFound,
			},
			{
				Rule:  "an attachment ID is tgw-attach- and 17 lowercase hex digits",
				Break: tgwAgainst(readTgwAttachment("tgw-attach-0123456789ABCDEF0", 1)),
				Code:  tgwMalformed,
			},
			{
				Rule: "MaxResults is from 5 to 1000",
				Break: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
					_, err := f.DescribeTransitGatewayAttachments(ctx, &awsec2.DescribeTransitGatewayAttachmentsInput{MaxResults: aws.Int32(1001)})
					return err
				}),
				Code: tgwInvalidParameter,
			},
			{
				Rule: "a filter AWS doesn't have is invalid",
				Break: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
					_, err := f.DescribeTransitGatewayAttachments(ctx, &awsec2.DescribeTransitGatewayAttachmentsInput{Filters: []types.Filter{filter("owner", tgwTestAccount)}})
					return err
				}),
				Code: tgwInvalidParameter,
			},
			{
				Rule: "filters list only the attachments that match, across pages, and name the owners of both ends",
				Check: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
					for i := range 5 {
						addTgwVpcAttachment(f.store, fmt.Sprintf("tgw-attach-0aaaaaaaaaaaaaa%02d", i), tgwTestTgw, tgwTestAccount, tgwTestOther, string(types.TransitGatewayAttachmentStatePendingAcceptance))
					}
					count := 0
					pages := awsec2.NewDescribeTransitGatewayAttachmentsPaginator(f, &awsec2.DescribeTransitGatewayAttachmentsInput{MaxResults: aws.Int32(5), Filters: []types.Filter{
						filter("resource-type", "vpc"),
						filter("transit-gateway-owner-id", tgwTestAccount),
						filter("state", string(types.TransitGatewayAttachmentStatePendingAcceptance)),
					}})
					for pages.HasMorePages() {
						page, err := pages.NextPage(ctx)
						if err != nil {
							return err
						}
						for _, a := range page.TransitGatewayAttachments {
							if aws.ToString(a.ResourceOwnerId) != tgwTestOther {
								return fmt.Errorf("the VPC of %s is %s's", aws.ToString(a.TransitGatewayAttachmentId), aws.ToString(a.ResourceOwnerId))
							}
						}
						count += len(page.TransitGatewayAttachments)
					}
					if count != 7 {
						return fmt.Errorf("AWS lists %d VPC attachments pending acceptance to the account's transit gateways, not 7", count)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say how long AWS describes an attachment that was deleted or rejected; runs against real " +
			"AWS still described them after an hour, and the fake keeps every one. It doesn't say which attachments an " +
			"account sees; the fake shows those of the account's transit gateways, VPCs, and peers.",
	},
	"GetCallerIdentity": {
		Doc: "https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html",
		Rules: []nativetest.Rule{{
			Rule: "STS returns the account of the caller, and no permission is needed",
			Check: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
				out, err := f.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
				if err != nil || aws.ToString(out.Account) != tgwTestAccount {
					return fmt.Errorf("STS returned %v, %v", out, err)
				}
				return nil
			}),
		}},
	},
}

// acceptedTgwPeeringAPI records the EC2 and STS calls AcceptedTransitGatewayPeeringAttachment makes.
var acceptedTgwPeeringAPI = func() map[string]nativetest.Call {
	out := maps.Clone(tgwAttachmentsAPI)
	maps.Copy(out, tgwPeeringCalls)
	return out
}()

// tgwPeeringCalls records the calls only AcceptedTransitGatewayPeeringAttachment makes.
var tgwPeeringCalls = map[string]nativetest.Call{
	"AcceptTransitGatewayPeeringAttachment": {
		Doc: peeringReference + "API_AcceptTransitGatewayPeeringAttachment.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the attachment exists",
				Break: tgwAgainst(acceptTgwPeering(tgwTestMissing)),
				Code:  tgwAttachmentNotFound,
			},
			{
				Rule:  "the attachment ID is tgw-attach- and 17 lowercase hex digits",
				Break: tgwAgainst(acceptTgwPeering("tgw-attach-01234567")),
				Code:  tgwMalformed,
			},
			{
				Rule:  "the attachment is pending acceptance",
				Doc:   tgwGuide + "tgw-peering.html",
				Break: tgwAgainst(acceptTgwPeering(tgwPeeringTestRejected)),
				Code:  tgwAttachmentState,
			},
			{
				Rule:  "the accepter accepts its own side of the peering",
				Break: tgwAgainst(acceptTgwPeering(tgwPeeringTestSource)),
				Code:  tgwPeeringSource,
			},
			{
				Rule:  "an accepted attachment is pending, then available",
				Doc:   tgwGuide + "how-transit-gateways-work.html",
				Check: tgwAgainst(acceptTgwPeering(tgwPeeringTestID), describeTgwAttachment(tgwPeeringTestID, tgwPending), readTgwAttachment(tgwPeeringTestID, tgwPendingReads), describeTgwAttachment(tgwPeeringTestID, tgwAvailable)),
			},
			{
				Rule:  "an accepted attachment can't be accepted again",
				Break: tgwAgainst(acceptTgwPeering(tgwPeeringTestID), acceptTgwPeering(tgwPeeringTestID)),
				Code:  tgwAttachmentState,
			},
			{
				Rule:  "a deleted attachment can't be accepted again",
				Break: tgwAgainst(acceptTgwPeering(tgwPeeringTestID), deleteTgwPeering(tgwPeeringTestID), acceptTgwPeering(tgwPeeringTestID)),
				Code:  tgwAttachmentState,
			},
		},
		Unclear: "The page names no error. Runs against real AWS answered an unknown ID with " + tgwAttachmentNotFound + ", one " +
			"not in AWS's form, including uppercase, with " + tgwMalformed + ", an attachment pending or available, rejected, " +
			"or deleted with IncorrectState, and the requester's side of an intra-Region peering with InvalidParameterValue, " +
			"and so does the fake. An accepted peering was pending for about 2 minutes.",
	},
	"DeleteTransitGatewayPeeringAttachment": {
		Doc: peeringReference + "API_DeleteTransitGatewayPeeringAttachment.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the attachment exists",
				Break: tgwAgainst(deleteTgwPeering(tgwTestMissing)),
				Code:  tgwAttachmentNotFound,
			},
			{
				Rule:  "a rejected attachment can't be deleted",
				Break: tgwAgainst(deleteTgwPeering(tgwPeeringTestRejected)),
				Code:  tgwAttachmentState,
			},
			{
				Rule: "either side deletes an accepted peering, which is deleting, then deleted, for both sides",
				Doc:  tgwGuide + "tgw-peering.html",
				Check: tgwAgainst(acceptTgwPeering(tgwPeeringTestPair), deleteTgwPeering(tgwPeeringTestSource), describeTgwAttachment(tgwPeeringTestPair, tgwDeleting),
					readTgwAttachment(tgwPeeringTestPair, tgwDeletingReads), describeTgwAttachment(tgwPeeringTestPair, tgwDeleted), describeTgwAttachment(tgwPeeringTestSource, tgwDeleted)),
			},
			{
				Rule:  "deleting a deleted attachment changes nothing",
				Check: tgwAgainst(acceptTgwPeering(tgwPeeringTestID), deleteTgwPeering(tgwPeeringTestID), deleteTgwPeering(tgwPeeringTestID), describeTgwAttachment(tgwPeeringTestID, tgwDeleting)),
			},
		},
		Unclear: "The page doesn't say what AWS answers for an attachment it already deleted; it returned it as deleting or " +
			"deleted in runs against real AWS, and so does the fake. It answered a rejected one with IncorrectState, and so " +
			"does the fake. A delete took about 3 minutes. It doesn't say whether AWS deletes an attachment that is " +
			"rollingBack; the fake answers IncorrectState, and the handler keeps the record.",
	},
	"DescribeTransitGatewayPeeringAttachments": {
		Doc: peeringReference + "API_DescribeTransitGatewayPeeringAttachments.html",
		Rules: []nativetest.Rule{
			{
				Rule: "a peering attachment named by ID exists",
				Break: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
					_, err := f.DescribeTransitGatewayPeeringAttachments(ctx, &awsec2.DescribeTransitGatewayPeeringAttachmentsInput{TransitGatewayAttachmentIds: []string{tgwVpcTestID}})
					return err
				}),
				Code: tgwAttachmentNotFound,
			},
			{
				Rule: "MaxResults is from 5 to 1000",
				Break: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
					_, err := f.DescribeTransitGatewayPeeringAttachments(ctx, &awsec2.DescribeTransitGatewayPeeringAttachmentsInput{MaxResults: aws.Int32(4)})
					return err
				}),
				Code: tgwInvalidParameter,
			},
			{
				Rule: "both sides of an intra-Region peering describe the same transit gateways",
				Check: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
					out := &awsec2.DescribeTransitGatewayPeeringAttachmentsOutput{}
					pages := awsec2.NewDescribeTransitGatewayPeeringAttachmentsPaginator(f, &awsec2.DescribeTransitGatewayPeeringAttachmentsInput{TransitGatewayAttachmentIds: []string{tgwPeeringTestPair, tgwPeeringTestSource}})
					for pages.HasMorePages() {
						page, err := pages.NextPage(ctx)
						if err != nil {
							return err
						}
						out.TransitGatewayPeeringAttachments = append(out.TransitGatewayPeeringAttachments, page.TransitGatewayPeeringAttachments...)
					}
					if len(out.TransitGatewayPeeringAttachments) != 2 || aws.ToString(out.TransitGatewayPeeringAttachments[0].AccepterTgwInfo.TransitGatewayId) != aws.ToString(out.TransitGatewayPeeringAttachments[1].AccepterTgwInfo.TransitGatewayId) {
						return fmt.Errorf("AWS describes %v", out.TransitGatewayPeeringAttachments)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say that an intra-Region peering has an attachment ID on each side; a run against real AWS " +
			"showed it, with the same requester and accepter for both, and only DescribeTransitGatewayAttachments says which " +
			"transit gateway owns each. The fake does the same.",
	},
}

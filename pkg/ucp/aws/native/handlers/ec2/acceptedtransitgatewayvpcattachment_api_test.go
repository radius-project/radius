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

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"

	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

func acceptTgwVpc(id string) tgwCall {
	return func(ctx context.Context, f *tgwFake) error {
		_, err := f.AcceptTransitGatewayVpcAttachment(ctx, &awsec2.AcceptTransitGatewayVpcAttachmentInput{TransitGatewayAttachmentId: aws.String(id)})
		return err
	}
}

func deleteTgwVpc(id string) tgwCall {
	return func(ctx context.Context, f *tgwFake) error {
		_, err := f.DeleteTransitGatewayVpcAttachment(ctx, &awsec2.DeleteTransitGatewayVpcAttachmentInput{TransitGatewayAttachmentId: aws.String(id)})
		return err
	}
}

// acceptedTgwVpcAPI records the EC2 and STS calls AcceptedTransitGatewayVpcAttachment makes.
var acceptedTgwVpcAPI = func() map[string]nativetest.Call {
	out := maps.Clone(tgwAttachmentsAPI)
	maps.Copy(out, map[string]nativetest.Call{
		"AcceptTransitGatewayVpcAttachment": {
			Doc: peeringReference + "API_AcceptTransitGatewayVpcAttachment.html",
			Rules: []nativetest.Rule{
				{
					Rule:  "the attachment exists",
					Break: tgwAgainst(acceptTgwVpc(tgwTestMissing)),
					Code:  tgwAttachmentNotFound,
				},
				{
					Rule:  "the owner of the transit gateway accepts",
					Break: tgwAgainst(acceptTgwVpc(tgwVpcTestOutbound)),
					Code:  tgwAttachmentNotFound,
				},
				{
					Rule:  "the attachment is pending acceptance",
					Doc:   tgwGuide + "tgw-vpc-attachments.html",
					Break: tgwAgainst(acceptTgwVpc(tgwVpcTestRejected)),
					Code:  tgwAttachmentState,
				},
				{
					Rule:  "an attachment of the account's own VPC needs no accept",
					Break: tgwAgainst(acceptTgwVpc(tgwVpcTestOwn)),
					Code:  tgwAttachmentState,
				},
				{
					Rule:  "an accepted attachment is pending, then available",
					Doc:   tgwGuide + "how-transit-gateways-work.html",
					Check: tgwAgainst(acceptTgwVpc(tgwVpcTestID), describeTgwAttachment(tgwVpcTestID, tgwPending), readTgwAttachment(tgwVpcTestID, tgwPendingReads), describeTgwAttachment(tgwVpcTestID, tgwAvailable)),
				},
				{
					Rule:  "a deleted attachment can't be accepted again",
					Break: tgwAgainst(acceptTgwVpc(tgwVpcTestID), deleteTgwVpc(tgwVpcTestID), acceptTgwVpc(tgwVpcTestID)),
					Code:  tgwAttachmentState,
				},
			},
			Unclear: "The page names no error. Runs against real AWS answered an unknown ID, and an accept by the owner of the " +
				"VPC, with " + tgwAttachmentNotFound + ", and an attachment pending, available, rejected, or deleted with " +
				"IncorrectState, and so does the fake. The fake answers an attachment of the account's own VPC, which AWS " +
				"makes available at once, with IncorrectState too. An accepted attachment was pending for about 90 seconds.",
		},
		"DeleteTransitGatewayVpcAttachment": {
			Doc: peeringReference + "API_DeleteTransitGatewayVpcAttachment.html",
			Rules: []nativetest.Rule{
				{
					Rule:  "the attachment exists",
					Break: tgwAgainst(deleteTgwVpc(tgwTestMissing)),
					Code:  tgwAttachmentNotFound,
				},
				{
					Rule:  "a rejected attachment can't be deleted",
					Break: tgwAgainst(deleteTgwVpc(tgwVpcTestRejected)),
					Code:  tgwAttachmentState,
				},
				{
					Rule:  "the owner of the transit gateway deletes an accepted attachment, which is deleting, then deleted",
					Doc:   tgwGuide + "tgw-vpc-attachments.html",
					Check: tgwAgainst(acceptTgwVpc(tgwVpcTestID), deleteTgwVpc(tgwVpcTestID), describeTgwAttachment(tgwVpcTestID, tgwDeleting), readTgwAttachment(tgwVpcTestID, tgwDeletingReads), describeTgwAttachment(tgwVpcTestID, tgwDeleted)),
				},
				{
					Rule:  "deleting a deleted attachment changes nothing",
					Check: tgwAgainst(acceptTgwVpc(tgwVpcTestID), deleteTgwVpc(tgwVpcTestID), deleteTgwVpc(tgwVpcTestID), describeTgwAttachment(tgwVpcTestID, tgwDeleting)),
				},
			},
			Unclear: "The guide says the owner of the transit gateway and the owner of the attachment can delete it. The page " +
				"doesn't say what AWS answers for an attachment it already deleted; it returned it as deleting or deleted in " +
				"runs against real AWS, and so does the fake. It answered a rejected one with IncorrectState, and so does the " +
				"fake. A delete took about a minute. It doesn't say whether AWS deletes an attachment that is rollingBack; " +
				"the fake answers IncorrectState, and the handler keeps the record.",
		},
		"DescribeTransitGatewayVpcAttachments": {
			Doc: peeringReference + "API_DescribeTransitGatewayVpcAttachments.html",
			Rules: []nativetest.Rule{
				{
					Rule: "a VPC attachment named by ID exists",
					Break: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
						_, err := f.DescribeTransitGatewayVpcAttachments(ctx, &awsec2.DescribeTransitGatewayVpcAttachmentsInput{TransitGatewayAttachmentIds: []string{tgwPeeringTestID}})
						return err
					}),
					Code: tgwAttachmentNotFound,
				},
				{
					Rule: "MaxResults is from 5 to 1000",
					Break: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
						_, err := f.DescribeTransitGatewayVpcAttachments(ctx, &awsec2.DescribeTransitGatewayVpcAttachmentsInput{MaxResults: aws.Int32(1001)})
						return err
					}),
					Code: tgwInvalidParameter,
				},
				{
					Rule: "AWS describes the VPC's owner and subnets",
					Check: tgwAgainst(func(ctx context.Context, f *tgwFake) error {
						out := &awsec2.DescribeTransitGatewayVpcAttachmentsOutput{}
						pages := awsec2.NewDescribeTransitGatewayVpcAttachmentsPaginator(f, &awsec2.DescribeTransitGatewayVpcAttachmentsInput{TransitGatewayAttachmentIds: []string{tgwVpcTestID}})
						for pages.HasMorePages() {
							page, err := pages.NextPage(ctx)
							if err != nil {
								return err
							}
							out.TransitGatewayVpcAttachments = append(out.TransitGatewayVpcAttachments, page.TransitGatewayVpcAttachments...)
						}
						if len(out.TransitGatewayVpcAttachments) != 1 || aws.ToString(out.TransitGatewayVpcAttachments[0].VpcOwnerId) != tgwTestOther || len(out.TransitGatewayVpcAttachments[0].SubnetIds) != 2 {
							return fmt.Errorf("AWS describes %v", out.TransitGatewayVpcAttachments)
						}
						return nil
					}),
				},
			},
			Unclear: "The page doesn't say that AWS describes no owner of the transit gateway; only " +
				"DescribeTransitGatewayAttachments does, so the handler reads it there.",
		},
	})
	return out
}()

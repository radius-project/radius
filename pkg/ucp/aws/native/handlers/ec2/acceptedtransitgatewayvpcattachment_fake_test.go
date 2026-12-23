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

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

// The VPC attachment calls of tgwFake, which keeps VPC attachments with peering attachments.

func (f *tgwFake) AcceptTransitGatewayVpcAttachment(ctx context.Context, in *awsec2.AcceptTransitGatewayVpcAttachmentInput, _ ...func(*awsec2.Options)) (*awsec2.AcceptTransitGatewayVpcAttachmentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AcceptTransitGatewayVpcAttachment"); err != nil {
		return nil, err
	}
	request, err := f.request(in.TransitGatewayAttachmentId, "vpc")
	if err != nil {
		return nil, err
	}
	id := *in.TransitGatewayAttachmentId
	if request["TgwOwner"] != tgwTestAccount {
		// AWS answers the owner of the VPC as if it didn't have the attachment.
		return nil, tgwMissing(id)
	}
	if err := f.accept(id, request); err != nil {
		return nil, err
	}
	a := f.vpcAttachment(id, false)
	return &awsec2.AcceptTransitGatewayVpcAttachmentOutput{TransitGatewayVpcAttachment: &a}, nil
}

func (f *tgwFake) DeleteTransitGatewayVpcAttachment(ctx context.Context, in *awsec2.DeleteTransitGatewayVpcAttachmentInput, _ ...func(*awsec2.Options)) (*awsec2.DeleteTransitGatewayVpcAttachmentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteTransitGatewayVpcAttachment"); err != nil {
		return nil, err
	}
	if _, err := f.request(in.TransitGatewayAttachmentId, "vpc"); err != nil {
		return nil, err
	}
	id := *in.TransitGatewayAttachmentId
	if err := f.remove(id); err != nil {
		return nil, err
	}
	a := f.vpcAttachment(id, false)
	return &awsec2.DeleteTransitGatewayVpcAttachmentOutput{TransitGatewayVpcAttachment: &a}, nil
}

// vpcAttachment returns the VPC attachment with the ID as DescribeTransitGatewayVpcAttachments does, moving its state
// on by one read when read is true.
func (f *tgwFake) vpcAttachment(id string, read bool) types.TransitGatewayVpcAttachment {
	request := f.store.Resource(tgwRequestType, id)
	return types.TransitGatewayVpcAttachment{
		TransitGatewayAttachmentId: aws.String(id),
		TransitGatewayId:           aws.String(awsapi.String(request, "Tgw")),
		VpcId:                      aws.String(awsapi.String(request, "Vpc")),
		VpcOwnerId:                 aws.String(awsapi.String(request, "VpcOwner")),
		SubnetIds:                  awsapi.Strings(request, "SubnetIds"),
		State:                      f.state(id, read),
	}
}

// tgwVpcFilters are the filters of DescribeTransitGatewayVpcAttachments the fake supports.
var tgwVpcFilters = map[string]func(types.TransitGatewayVpcAttachment) string{
	"state":              func(a types.TransitGatewayVpcAttachment) string { return string(a.State) },
	"transit-gateway-id": func(a types.TransitGatewayVpcAttachment) string { return aws.ToString(a.TransitGatewayId) },
	"vpc-owner-id":       func(a types.TransitGatewayVpcAttachment) string { return aws.ToString(a.VpcOwnerId) },
}

func (f *tgwFake) DescribeTransitGatewayVpcAttachments(ctx context.Context, in *awsec2.DescribeTransitGatewayVpcAttachmentsInput, _ ...func(*awsec2.Options)) (*awsec2.DescribeTransitGatewayVpcAttachmentsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeTransitGatewayVpcAttachments"); err != nil {
		return nil, err
	}
	ids, err := f.ids("vpc", in.TransitGatewayAttachmentIds)
	if err != nil {
		return nil, err
	}
	// AWS can answer a describe with an empty page and a NextToken, as its pagination guide warns, so the fake answers
	// the first call that way whenever it has something to list, before it reads anything.
	if in.NextToken == nil && len(ids) > 0 {
		if _, _, err := tgwPage([]types.TransitGatewayVpcAttachment{}, in.MaxResults, nil); err != nil {
			return nil, err
		}
		if err := tgwCheckFilters(in.Filters, tgwVpcFilters); err != nil {
			return nil, err
		}
		return &awsec2.DescribeTransitGatewayVpcAttachmentsOutput{NextToken: aws.String("0")}, nil
	}
	matched := []types.TransitGatewayVpcAttachment{}
	for _, id := range ids {
		a := f.vpcAttachment(id, true)
		ok, err := tgwMatch(a, in.Filters, tgwVpcFilters)
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, a)
		}
	}
	page, next, err := tgwPage(matched, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	return &awsec2.DescribeTransitGatewayVpcAttachmentsOutput{TransitGatewayVpcAttachments: page, NextToken: next}, nil
}

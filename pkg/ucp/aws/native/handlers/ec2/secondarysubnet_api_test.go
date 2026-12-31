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

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// subnetCall is a call against a fake EC2 API for secondary subnets, after any calls it needs to set up.
type subnetCall func(ctx context.Context, f *subnetFake) error

// subnetAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has
// the fake's secondary networks. It stops at the first call that fails, and returns its error.
func subnetAgainst(calls ...subnetCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addNetworks(store)
		f := newSubnetFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// subnetInput returns the create of a subnet of subnetTestNetwork with the CIDR block in us-west-2a, with changes.
func subnetInput(cidr string, change func(in *awsec2.CreateSecondarySubnetInput)) *awsec2.CreateSecondarySubnetInput {
	in := &awsec2.CreateSecondarySubnetInput{SecondaryNetworkId: aws.String(subnetTestNetwork), Ipv4CidrBlock: aws.String(cidr), AvailabilityZone: aws.String("us-west-2a")}
	if change != nil {
		change(in)
	}
	return in
}

func createSubnet(in *awsec2.CreateSecondarySubnetInput) subnetCall {
	return func(ctx context.Context, f *subnetFake) error {
		_, err := f.CreateSecondarySubnet(ctx, in, inRegion(testRegion))
		return err
	}
}

// firstSubnet is the ID of the first subnet a fake creates.
const firstSubnet = "ss-00000000000000001"

func deleteSubnet(id string) subnetCall {
	return func(ctx context.Context, f *subnetFake) error {
		_, err := f.DeleteSecondarySubnet(ctx, &awsec2.DeleteSecondarySubnetInput{SecondarySubnetId: aws.String(id)}, inRegion(testRegion))
		return err
	}
}

// describeSubnet returns a call that reads the subnet reads times, and fails unless the last read shows want, its
// state, or AWS doesn't have it when want is "".
func describeSubnet(id string, reads int, want string) subnetCall {
	return func(ctx context.Context, f *subnetFake) error {
		var got string
		for range reads {
			out, err := f.DescribeSecondarySubnets(ctx, &awsec2.DescribeSecondarySubnetsInput{SecondarySubnetIds: []string{id}}, inRegion(testRegion))
			if err != nil {
				if want == "" && awsapi.HasCode(err, secondarySubnetNotFound) {
					return nil
				}
				return err
			}
			got = ""
			if len(out.SecondarySubnets) > 0 {
				got = string(out.SecondarySubnets[0].State)
			}
		}
		if got != want {
			return fmt.Errorf("AWS shows the subnet %s, not %s", got, want)
		}
		return nil
	}
}

// secondarySubnetAPI records the EC2 calls SecondarySubnet makes.
var secondarySubnetAPI = map[string]nativetest.Call{
	"CreateSecondarySubnet": {
		Doc: ec2Reference + "API_CreateSecondarySubnet.html",
		Rules: []nativetest.Rule{
			{
				Rule: "the secondary network exists",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", func(in *awsec2.CreateSecondarySubnetInput) {
					in.SecondaryNetworkId = aws.String("sn-00000000000000009")
				}))),
				Code: "InvalidSecondaryNetworkId.NotFound",
			},
			{
				Rule:  "AvailabilityZone and AvailabilityZoneId can't both be set",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", func(in *awsec2.CreateSecondarySubnetInput) { in.AvailabilityZoneId = aws.String("usw2-az2") }))),
				Code:  "InvalidParameterCombination",
			},
			{
				Rule:  "one of AvailabilityZone and AvailabilityZoneId is set",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", func(in *awsec2.CreateSecondarySubnetInput) { in.AvailabilityZone = nil }))),
				Code:  "MissingParameter",
			},
			{
				Rule:  "the Availability Zone is one where AWS has secondary subnets",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", func(in *awsec2.CreateSecondarySubnetInput) { in.AvailabilityZone = aws.String("us-west-2z") }))),
				Code:  "InvalidAvailabilityZone",
			},
			{
				Rule:  "the CIDR block is from /12 to /28",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.0/29", nil))),
				Code:  "InvalidSecondarySubnet.Range",
			},
			{
				Rule:  "the CIDR block is inside a CIDR block of the secondary network",
				Break: subnetAgainst(createSubnet(subnetInput("10.0.0.0/24", nil))),
				Code:  "InvalidSecondarySubnet.Range",
			},
			{
				Rule:  "the CIDR block doesn't overlap another subnet of the secondary network",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", nil)), createSubnet(subnetInput("172.31.1.0/25", nil))),
				Code:  "InvalidSecondarySubnet.Conflict",
			},
			{
				Rule:  "the CIDR block has no bits set after the prefix",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.1/24", nil))),
				Code:  "InvalidCidrBlock.Malformed",
			},
			{
				Rule: "a secondary network has at most 200 subnets",
				Break: subnetAgainst(func(ctx context.Context, f *subnetFake) error {
					for i := range subnetQuota + 1 {
						if err := createSubnet(subnetInput(fmt.Sprintf("172.31.%d.%d/28", i/16, i%16*16), nil))(ctx, f); err != nil {
							return err
						}
					}
					return nil
				}),
				Code: "SecondarySubnetLimitExceeded",
				Doc:  "https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/secondary-networks.html",
			},
			{
				Rule: "TagSpecifications name the secondary-subnet resource type, with at most 50 tags",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", func(in *awsec2.CreateSecondarySubnetInput) {
					in.TagSpecifications = []types.TagSpecification{{ResourceType: types.ResourceTypeSubnet, Tags: []types.Tag{{Key: aws.String("a"), Value: aws.String("b")}}}}
				}))),
				Code: "InvalidParameter",
			},
			{
				Rule: "a create sent again with the same client token and values returns the first subnet",
				Check: subnetAgainst(func(ctx context.Context, f *subnetFake) error {
					in := subnetInput("172.31.1.0/24", func(in *awsec2.CreateSecondarySubnetInput) { in.ClientToken = aws.String("token") })
					first, err := f.CreateSecondarySubnet(ctx, in, inRegion(testRegion))
					if err != nil {
						return err
					}
					again, err := f.CreateSecondarySubnet(ctx, in, inRegion(testRegion))
					if err != nil {
						return err
					}
					if aws.ToString(first.SecondarySubnet.SecondarySubnetId) != aws.ToString(again.SecondarySubnet.SecondarySubnetId) {
						return fmt.Errorf("AWS made a second subnet")
					}
					return nil
				}),
				Doc: "https://docs.aws.amazon.com/ec2/latest/devguide/ec2-api-idempotency.html",
			},
			{
				Rule: "a create sent again with the same client token and other values, including other tags, is rejected",
				Break: subnetAgainst(
					createSubnet(subnetInput("172.31.1.0/24", func(in *awsec2.CreateSecondarySubnetInput) { in.ClientToken = aws.String("token") })),
					createSubnet(subnetInput("172.31.1.0/24", func(in *awsec2.CreateSecondarySubnetInput) {
						in.ClientToken = aws.String("token")
						in.TagSpecifications = []types.TagSpecification{{ResourceType: types.ResourceTypeSecondarySubnet, Tags: []types.Tag{{Key: aws.String("a"), Value: aws.String("b")}}}}
					}))),
				Code: secondarySubnetMismatch,
				Doc:  "https://docs.aws.amazon.com/ec2/latest/devguide/ec2-api-idempotency.html",
			},
			{
				Rule:  "a new subnet is create-in-progress, then create-complete",
				Check: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", nil)), describeSubnet(firstSubnet, subnetStateReads, "create-in-progress"), describeSubnet(firstSubnet, 1, "create-complete")),
			},
		},
		Unclear: "The page names no error codes. AWS answered each case the fake rejects with the code the fake uses, in a run " +
			"against real AWS, except the quota of 200 subnets, whose code the fake guesses. The API reference also documents " +
			"Ipv6CidrBlock and virtual-edge networks, which the pinned AWS SDK doesn't have, so the type leaves them out. The " +
			"idempotency page says a token is unique in a Region, and AWS answered a token sent again with other tags with " +
			"IdempotentParameterMismatch. It doesn't say how long AWS keeps a token. AWS accepted a subnet in a secondary network " +
			"right after it created the network, and answered one in a network it was deleting as if the network didn't exist, so " +
			"the type has no busy parent. A create took about a second to complete.",
	},
	"DescribeSecondarySubnets": {
		Doc: ec2Reference + "API_DescribeSecondarySubnets.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "a subnet named by ID exists",
				Break: subnetAgainst(describeSubnet("ss-0123456789abcdef0", 1, "create-complete")),
				Code:  secondarySubnetNotFound,
			},
			{
				Rule:  "a subnet ID is of the form ss-<hex>",
				Break: subnetAgainst(describeSubnet("subnet-0123", 1, "create-complete")),
				Code:  "InvalidSecondarySubnetId.Malformed",
			},
			{
				Rule: "MaxResults is from 5 to 1000",
				Break: subnetAgainst(func(ctx context.Context, f *subnetFake) error {
					_, err := f.DescribeSecondarySubnets(ctx, &awsec2.DescribeSecondarySubnetsInput{MaxResults: aws.Int32(1001)}, inRegion(testRegion))
					return err
				}),
				Code: "InvalidParameterValue",
			},
			{
				Rule: "a call with NextToken lists the next page",
				Check: subnetAgainst(func(ctx context.Context, f *subnetFake) error {
					for i := range 7 {
						if err := createSubnet(subnetInput(fmt.Sprintf("172.31.%d.0/24", i), nil))(ctx, f); err != nil {
							return err
						}
					}
					first, err := f.DescribeSecondarySubnets(ctx, &awsec2.DescribeSecondarySubnetsInput{MaxResults: aws.Int32(5)}, inRegion(testRegion))
					if err != nil {
						return err
					}
					next, err := f.DescribeSecondarySubnets(ctx, &awsec2.DescribeSecondarySubnetsInput{MaxResults: aws.Int32(5), NextToken: first.NextToken}, inRegion(testRegion))
					if err != nil {
						return err
					}
					if len(first.SecondarySubnets)+len(next.SecondarySubnets) != 7 || next.NextToken != nil {
						return fmt.Errorf("AWS lists %d subnets across the pages, not 7", len(first.SecondarySubnets)+len(next.SecondarySubnets))
					}
					return nil
				}),
			},
		},
		Unclear: "The page names no error codes; AWS answered an ID it doesn't have with InvalidSecondarySubnetId.NotFound and a " +
			"malformed one with InvalidSecondarySubnetId.Malformed in a run against real AWS, and so does the fake. AWS listed a " +
			"deleted subnet as delete-complete for some time after the delete, which the page doesn't say; the fake does too, and " +
			"the handler reads such a subnet as gone.",
	},
	"DeleteSecondarySubnet": {
		Doc: ec2Reference + "API_DeleteSecondarySubnet.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the subnet exists",
				Break: subnetAgainst(deleteSubnet("ss-0123456789abcdef0")),
				Code:  secondarySubnetNotFound,
			},
			{
				Rule:  "a subnet that is being deleted, or is deleted, can't be deleted again",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", nil)), describeSubnet(firstSubnet, subnetStateReads+1, "create-complete"), deleteSubnet(firstSubnet), deleteSubnet(firstSubnet)),
				Code:  secondarySubnetBusy,
			},
			{
				Rule: "a deleted subnet is delete-in-progress, then delete-complete, then gone",
				Check: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", nil)), describeSubnet(firstSubnet, subnetStateReads+1, "create-complete"), deleteSubnet(firstSubnet),
					describeSubnet(firstSubnet, subnetStateReads, "delete-in-progress"), describeSubnet(firstSubnet, subnetStateReads, "delete-complete"), describeSubnet(firstSubnet, 1, "")),
			},
		},
		Unclear: "The page names no error codes. AWS answered a subnet that was being deleted, or was deleted, with InvalidState in a " +
			"run against real AWS. It doesn't say whether AWS deletes a subnet it is still creating; creates finished too fast to " +
			"try, so the fake rejects it with InvalidState, and the handler answers 409 without calling AWS.",
	},
	"CreateTags": {
		Doc: ec2Reference + "API_CreateTags.html",
		Rules: []nativetest.Rule{
			{
				Rule: "the resource exists",
				Break: subnetAgainst(func(ctx context.Context, f *subnetFake) error {
					_, err := f.CreateTags(ctx, subnetTags("ss-0123456789abcdef0"), inRegion(testRegion))
					return err
				}),
				Code: secondarySubnetNotFound,
			},
			{
				Rule: "a resource has at most 50 tags",
				Break: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", nil)), func(ctx context.Context, f *subnetFake) error {
					for i := range 51 {
						in := subnetTags(firstSubnet)
						in.Tags[0].Key = aws.String(fmt.Sprintf("k%d", i))
						if _, err := f.CreateTags(ctx, in, inRegion(testRegion)); err != nil {
							return err
						}
					}
					return nil
				}),
				Code: "TagLimitExceeded",
			},
		},
		Unclear: "The page names no error codes. AWS answered a secondary subnet it doesn't have with InvalidSecondarySubnetId.NotFound, " +
			"and tagged a deleted one without an error, in a run against real AWS.",
	},
	"DeleteTags": {
		Doc: ec2Reference + "API_DeleteTags.html",
		Rules: []nativetest.Rule{
			{
				Rule: "a tag key without a value deletes the tag whatever its value",
				Check: subnetAgainst(createSubnet(subnetInput("172.31.1.0/24", nil)), func(ctx context.Context, f *subnetFake) error {
					if _, err := f.CreateTags(ctx, subnetTags(firstSubnet), inRegion(testRegion)); err != nil {
						return err
					}
					if _, err := f.DeleteTags(ctx, &awsec2.DeleteTagsInput{Resources: []string{firstSubnet}, Tags: []types.Tag{{Key: aws.String("team")}}}, inRegion(testRegion)); err != nil {
						return err
					}
					if tags := f.tagsOfSubnet(firstSubnet); len(tags) != 0 {
						return fmt.Errorf("the subnet still has the tags %v", tags)
					}
					return nil
				}),
			},
		},
		Unclear: "The page names no error codes, and doesn't say how soon DescribeSecondarySubnets stops showing a deleted tag.",
	},
}

// subnetTags returns a CreateTags call that sets the tag team=a on the subnet.
func subnetTags(id string) *awsec2.CreateTagsInput {
	return &awsec2.CreateTagsInput{Resources: []string{id}, Tags: []types.Tag{{Key: aws.String("team"), Value: aws.String("a")}}}
}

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
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	ec2Reference = "https://docs.aws.amazon.com/AWSEC2/latest/APIReference/"

	// mainOtherVpcCode is the code AWS answers a route table of another VPC with.
	mainOtherVpcCode = "InvalidParameterValue"
)

// mainCall is a call against a fake EC2 API for main route tables, after any calls it needs to set up.
type mainCall func(ctx context.Context, f *mainFake) error

// mainAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has the
// fake's VPCs. It stops at the first call that fails, and returns its error.
func mainAgainst(calls ...mainCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addVpcs(store)
		f := newMainFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func replaceMain(association string, table string) mainCall {
	return func(ctx context.Context, f *mainFake) error {
		_, err := f.ReplaceRouteTableAssociation(ctx, &awsec2.ReplaceRouteTableAssociationInput{AssociationId: aws.String(association), RouteTableId: aws.String(table)}, inRegion(testRegion))
		return err
	}
}

func tagTable(table string, key string, value string) mainCall {
	return func(ctx context.Context, f *mainFake) error {
		_, err := f.CreateTags(ctx, &awsec2.CreateTagsInput{Resources: []string{table}, Tags: []types.Tag{{Key: aws.String(key), Value: aws.String(value)}}}, inRegion(testRegion))
		return err
	}
}

func untagTable(table string, tags ...types.Tag) mainCall {
	return func(ctx context.Context, f *mainFake) error {
		_, err := f.DeleteTags(ctx, &awsec2.DeleteTagsInput{Resources: []string{table}, Tags: tags}, inRegion(testRegion))
		return err
	}
}

// describeMain returns a call that reads the route tables with the filter, and fails unless the reads show want,
// the route table IDs, each followed by "*" when it is main and the tags it has as key=value, after skip reads.
func describeMain(skip int, filter types.Filter, want ...string) mainCall {
	return func(ctx context.Context, f *mainFake) error {
		var got []string
		for range skip + 1 {
			out, err := f.DescribeRouteTables(ctx, &awsec2.DescribeRouteTablesInput{Filters: []types.Filter{filter}}, inRegion(testRegion))
			if err != nil {
				return err
			}
			got = []string{}
			for _, t := range out.RouteTables {
				s := aws.ToString(t.RouteTableId)
				if len(t.Associations) > 0 && aws.ToBool(t.Associations[0].Main) {
					s += "*"
				}
				for _, tag := range t.Tags {
					s += " " + aws.ToString(tag.Key) + "=" + aws.ToString(tag.Value)
				}
				got = append(got, s)
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			return fmt.Errorf("AWS shows %v, not %v", got, want)
		}
		return nil
	}
}

// mainRouteTableAPI records the EC2 calls MainRouteTableAssociation makes.
var mainRouteTableAPI = map[string]nativetest.Call{
	"ReplaceRouteTableAssociation": {
		Doc: ec2Reference + "API_ReplaceRouteTableAssociation.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the association exists",
				Break: mainAgainst(replaceMain("rtbassoc-0123456789abcdef0", mainTestTable)),
				Code:  "InvalidAssociationID.NotFound",
			},
			{
				Rule:  "the route table exists",
				Break: mainAgainst(replaceMain("rtbassoc-00000000000000001", "rtb-0123456789abcdef0")),
				Code:  "InvalidRouteTableID.NotFound",
				Doc:   ec2Reference + "errors-overview.html",
			},
			{
				Rule:  "the route table is in the association's VPC",
				Break: mainAgainst(replaceMain("rtbassoc-00000000000000001", mainTestForeign)),
				Code:  mainOtherVpcCode,
			},
			{
				Rule:  "replacing the main association with the route table that is already main keeps its association",
				Check: mainAgainst(replaceMain("rtbassoc-00000000000000001", mainTestOriginal), replaceMain("rtbassoc-00000000000000001", mainTestTable)),
			},
			{
				Rule: "replacing the main association makes the route table main, with a new association ID, so the old ID no longer exists",
				Check: mainAgainst(replaceMain("rtbassoc-00000000000000001", mainTestTable),
					describeMain(mainLagReads, filter("vpc-id", mainTestVpc), mainTestOriginal, mainTestTable+"*", mainTestChanged),
					func(ctx context.Context, f *mainFake) error {
						if err := replaceMain("rtbassoc-00000000000000001", mainTestChanged)(ctx, f); err == nil {
							return fmt.Errorf("AWS takes the old association ID")
						}
						return nil
					}),
			},
		},
		Unclear: "The page names no error codes. AWS answered an association it had replaced with InvalidAssociationID.NotFound, " +
			"a route table it doesn't have with InvalidRouteTableID.NotFound, and a route table of another VPC with " +
			"InvalidParameterValue in a run against real AWS, and so does the fake. AWS answered IDs it never issued with " +
			"InvalidRouteTableAssociationId.Malformed and InvalidRouteTableId.Malformed, which the fake doesn't check. The page " +
			"doesn't say how soon DescribeRouteTables shows the new main route table; AWS showed it at the next read, the fake " +
			"shows the old one for one more read, and the handler reads until it shows the change.",
	},
	"CreateTags": {
		Doc: ec2Reference + "API_CreateTags.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the resource exists",
				Break: mainAgainst(tagTable("rtb-0123456789abcdef0", "a", "b")),
				Code:  "InvalidRouteTableID.NotFound",
			},
			{
				Rule: "a resource has at most 50 tags",
				Break: mainAgainst(func(ctx context.Context, f *mainFake) error {
					for i := range 51 {
						if err := tagTable(mainTestTable, fmt.Sprintf("k%d", i), "v")(ctx, f); err != nil {
							return err
						}
					}
					return nil
				}),
				Code: "TagLimitExceeded",
			},
			{
				Rule:  "keys that start with aws: are reserved for AWS",
				Break: mainAgainst(tagTable(mainTestTable, "aws:team", "a")),
				Code:  "InvalidParameterValue",
				Doc:   ec2Reference + "API_Tag.html",
			},
			{
				Rule:  "a key has at most 128 characters",
				Break: mainAgainst(tagTable(mainTestTable, fmt.Sprintf("%0129d", 0), "a")),
				Code:  "InvalidParameterValue",
				Doc:   ec2Reference + "API_Tag.html",
			},
			{
				Rule:  "an existing key's value is overwritten",
				Check: mainAgainst(tagTable(mainTestTable, "a", "1"), tagTable(mainTestTable, "a", "2"), describeMain(tagLagReads, filter("route-table-id", mainTestTable), mainTestTable+" a=2")),
			},
		},
		Unclear: "The page names no error codes. AWS answered a route table it doesn't have with InvalidRouteTableID.NotFound in a " +
			"run against real AWS, and so does the fake. The fake answers a key or value AWS doesn't take with " +
			"InvalidParameterValue. The page doesn't say how soon DescribeRouteTables shows a tag; the fake shows it after two " +
			"more reads, independently of the main association.",
	},
	"DeleteTags": {
		Doc: ec2Reference + "API_DeleteTags.html",
		Rules: []nativetest.Rule{
			{
				Rule: "a tag with a value is deleted only when its value matches",
				Check: mainAgainst(tagTable(mainTestTable, "a", "1"), untagTable(mainTestTable, types.Tag{Key: aws.String("a"), Value: aws.String("2")}),
					describeMain(tagLagReads, filter("route-table-id", mainTestTable), mainTestTable+" a=1"),
					untagTable(mainTestTable, types.Tag{Key: aws.String("a"), Value: aws.String("1")}),
					describeMain(tagLagReads, filter("route-table-id", mainTestTable), mainTestTable)),
			},
		},
		Unclear: "The page names no error codes, and doesn't say how soon DescribeRouteTables stops showing a deleted tag; the " +
			"fake shows it for two more reads. AWS deleted the tags of a route table and a secondary subnet it doesn't have " +
			"without an error in a run against real AWS, and so does the fake.",
	},
	"DescribeRouteTables": {
		Doc: ec2Reference + "API_DescribeRouteTables.html",
		Rules: []nativetest.Rule{
			{
				Rule: "MaxResults is from 5 to 100",
				Break: mainAgainst(func(ctx context.Context, f *mainFake) error {
					_, err := f.DescribeRouteTables(ctx, &awsec2.DescribeRouteTablesInput{MaxResults: aws.Int32(4)}, inRegion(testRegion))
					return err
				}),
				Code: "InvalidParameterValue",
			},
			{
				Rule: "a route table named by ID exists",
				Break: mainAgainst(func(ctx context.Context, f *mainFake) error {
					_, err := f.DescribeRouteTables(ctx, &awsec2.DescribeRouteTablesInput{RouteTableIds: []string{"rtb-0123456789abcdef0"}}, inRegion(testRegion))
					return err
				}),
				Code: "InvalidRouteTableID.NotFound",
			},
			{
				Rule:  "association.main lists each VPC's main route table, and leaves out route tables without an association",
				Check: mainAgainst(describeMain(0, filter("association.main", "true"), mainTestOriginal+"*", mainTestForeign+"*")),
			},
			{
				Rule:  "a filter on a VPC that doesn't exist matches nothing",
				Check: mainAgainst(describeMain(0, filter("vpc-id", "vpc-0123456789abcdef0"))),
			},
			{
				Rule: "a call with NextToken lists the next page",
				Check: mainAgainst(func(ctx context.Context, f *mainFake) error {
					for _, id := range []string{"rtb-0000000000000000e", "rtb-0000000000000000f"} {
						f.store.Put(routeTableStoreType, id, map[string]any{"RouteTableId": id, "VpcId": mainTestVpc})
					}
					first, err := f.DescribeRouteTables(ctx, &awsec2.DescribeRouteTablesInput{MaxResults: aws.Int32(5)}, inRegion(testRegion))
					if err != nil {
						return err
					}
					if len(first.RouteTables) != 5 || first.NextToken == nil {
						return fmt.Errorf("the first page has %d route tables", len(first.RouteTables))
					}
					next, err := f.DescribeRouteTables(ctx, &awsec2.DescribeRouteTablesInput{MaxResults: aws.Int32(5), NextToken: first.NextToken}, inRegion(testRegion))
					if err != nil {
						return err
					}
					if len(next.RouteTables) != 1 || next.NextToken != nil {
						return fmt.Errorf("the second page has %d route tables", len(next.RouteTables))
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't name the code of an invalid MaxResults or filter; the fake answers InvalidParameterValue.",
	},
}

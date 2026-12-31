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

// referenceCall is a call against a fake EC2 API for prefix list references, after any calls it needs to set up.
type referenceCall func(ctx context.Context, f *referenceFake) error

// referenceAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which
// has the fake's route tables, prefix lists, and attachments. It stops at the first call that fails, and returns its
// error.
func referenceAgainst(calls ...referenceCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addGateways(store)
		f := newReferenceFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// createReference returns the create of a reference to list in table, to the attachment, or a blackhole when
// attachment is "" and blackhole is true.
func createReference(table string, list string, attachment string, blackhole *bool) referenceCall {
	return func(ctx context.Context, f *referenceFake) error {
		in := &awsec2.CreateTransitGatewayPrefixListReferenceInput{TransitGatewayRouteTableId: aws.String(table), PrefixListId: aws.String(list), Blackhole: blackhole}
		if attachment != "" {
			in.TransitGatewayAttachmentId = aws.String(attachment)
		}
		_, err := f.CreateTransitGatewayPrefixListReference(ctx, in, inRegion(testRegion))
		return err
	}
}

// modifyReference is createReference for a modify.
func modifyReference(table string, list string, attachment string, blackhole *bool) referenceCall {
	return func(ctx context.Context, f *referenceFake) error {
		in := &awsec2.ModifyTransitGatewayPrefixListReferenceInput{TransitGatewayRouteTableId: aws.String(table), PrefixListId: aws.String(list), Blackhole: blackhole}
		if attachment != "" {
			in.TransitGatewayAttachmentId = aws.String(attachment)
		}
		_, err := f.ModifyTransitGatewayPrefixListReference(ctx, in, inRegion(testRegion))
		return err
	}
}

func deleteReference(table string, list string) referenceCall {
	return func(ctx context.Context, f *referenceFake) error {
		_, err := f.DeleteTransitGatewayPrefixListReference(ctx, &awsec2.DeleteTransitGatewayPrefixListReferenceInput{TransitGatewayRouteTableId: aws.String(table), PrefixListId: aws.String(list)}, inRegion(testRegion))
		return err
	}
}

// holdReferenceTable makes the route table pending.
func holdReferenceTable(table string) referenceCall {
	return func(ctx context.Context, f *referenceFake) error {
		f.holdTable(table)
		return nil
	}
}

// getReference returns a call that reads the references of referenceTestTable to list reads times, and fails unless
// the last read shows want: the state and target, such as "available tgw-attach-..." or "pending blackhole", or ""
// when there is none.
func getReference(list string, reads int, want string) referenceCall {
	return func(ctx context.Context, f *referenceFake) error {
		got := ""
		for range reads {
			out, err := f.GetTransitGatewayPrefixListReferences(ctx, &awsec2.GetTransitGatewayPrefixListReferencesInput{
				TransitGatewayRouteTableId: aws.String(referenceTestTable),
				Filters:                    []types.Filter{filter("prefix-list-id", list)},
			}, inRegion(testRegion))
			if err != nil {
				return err
			}
			got = ""
			for _, r := range out.TransitGatewayPrefixListReferences {
				target := "blackhole"
				if r.TransitGatewayAttachment != nil {
					target = aws.ToString(r.TransitGatewayAttachment.TransitGatewayAttachmentId)
				}
				got = string(r.State) + " " + target
			}
		}
		if got != want {
			return fmt.Errorf("AWS shows %q, not %q", got, want)
		}
		return nil
	}
}

// prefixListReferenceAPI records the EC2 calls TransitGatewayPrefixListReference makes.
var prefixListReferenceAPI = map[string]nativetest.Call{
	"CreateTransitGatewayPrefixListReference": {
		Doc: ec2Reference + "API_CreateTransitGatewayPrefixListReference.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the request sets exactly one of TransitGatewayAttachmentId and Blackhole, not neither",
				Break: referenceAgainst(createReference(referenceTestTable, referenceTestList, "", aws.Bool(false))),
				Code:  "MissingParameter",
			},
			{
				Rule:  "the request sets exactly one of TransitGatewayAttachmentId and Blackhole, not both",
				Break: referenceAgainst(createReference(referenceTestTable, referenceTestList, referenceTestAttachment, aws.Bool(true))),
				Code:  "InvalidParameterCombination",
			},
			{
				Rule:  "the route table exists",
				Break: referenceAgainst(createReference("tgw-rtb-00000000000000009", referenceTestList, "", aws.Bool(true))),
				Code:  referenceRouteTableNotFound,
			},
			{
				Rule:  "the route table is available",
				Break: referenceAgainst(holdReferenceTable(referenceTestTable), createReference(referenceTestTable, referenceTestList, "", aws.Bool(true))),
				Code:  referenceBusy,
			},
			{
				Rule:  "the prefix list exists",
				Break: referenceAgainst(createReference(referenceTestTable, "pl-00000000000000009", "", aws.Bool(true))),
				Code:  referencePrefixListNotFound,
			},
			{
				Rule:  "the attachment exists",
				Break: referenceAgainst(createReference(referenceTestTable, referenceTestList, "tgw-attach-00000000000000009", nil)),
				Code:  "InvalidTransitGatewayAttachmentID.NotFound",
			},
			{
				Rule:  "the attachment is of the route table's transit gateway",
				Break: referenceAgainst(createReference(referenceTestTable, referenceTestList, referenceTestForeignAttachment, nil)),
				Code:  referenceOtherGatewayCode,
			},
			{
				Rule:  "a route table has at most one reference to a prefix list",
				Break: referenceAgainst(createReference(referenceTestTable, referenceTestList, "", aws.Bool(true)), createReference(referenceTestTable, referenceTestList, referenceTestAttachment, nil)),
				Code:  referenceExists,
			},
			{
				Rule:  "a new reference is pending, then available",
				Check: referenceAgainst(createReference(referenceTestTable, referenceTestList, referenceTestAttachment, nil), getReference(referenceTestList, referenceStateReads, "pending "+referenceTestAttachment), getReference(referenceTestList, 1, "available "+referenceTestAttachment)),
			},
		},
		Unclear: "The page names no error codes, and doesn't say that exactly one of TransitGatewayAttachmentId and Blackhole set " +
			"to true is required. AWS answered each case the fake rejects with the code the fake uses in a run against real AWS, " +
			"except an attachment of another transit gateway, whose code the fake guesses. AWS answered a create in a route table " +
			"that was still pending with IncorrectState. It took a create while the transit gateway was modifying and while the " +
			"prefix list was being created, so neither is a busy parent the fake enforces. The call takes no idempotency token, " +
			"and a second create of the same reference gets AssociationAlreadyExists.",
	},
	"ModifyTransitGatewayPrefixListReference": {
		Doc: ec2Reference + "API_ModifyTransitGatewayPrefixListReference.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the request sets exactly one of TransitGatewayAttachmentId and Blackhole",
				Break: referenceAgainst(createReference(referenceTestTable, referenceTestList, "", aws.Bool(true)), modifyReference(referenceTestTable, referenceTestList, "", nil)),
				Code:  "MissingParameter",
			},
			{
				Rule:  "the reference exists",
				Break: referenceAgainst(modifyReference(referenceTestTable, referenceTestList, "", aws.Bool(true))),
				Code:  referencePrefixListNotFound,
			},
			{
				Rule: "a modify replaces the target, so setting Blackhole removes the attachment",
				Check: referenceAgainst(createReference(referenceTestTable, referenceTestList, referenceTestAttachment, nil), getReference(referenceTestList, referenceStateReads+1, "available "+referenceTestAttachment),
					modifyReference(referenceTestTable, referenceTestList, "", aws.Bool(true)), getReference(referenceTestList, referenceStateReads, "modifying blackhole"), getReference(referenceTestList, 1, "available blackhole")),
			},
		},
		Unclear: "The page names no error codes. AWS answered a reference the route table doesn't have with " +
			"InvalidPrefixListID.NotFound in a run against real AWS, and so does the fake. AWS took a modify while the reference " +
			"was pending and while it was modifying, so the fake does too.",
	},
	"DeleteTransitGatewayPrefixListReference": {
		Doc: ec2Reference + "API_DeleteTransitGatewayPrefixListReference.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the reference exists",
				Break: referenceAgainst(deleteReference(referenceTestTable, referenceTestList)),
				Code:  referencePrefixListNotFound,
			},
			{
				Rule:  "the route table exists",
				Break: referenceAgainst(deleteReference("tgw-rtb-00000000000000009", referenceTestList)),
				Code:  referenceRouteTableNotFound,
			},
			{
				Rule: "a deleted reference is deleting, then gone, and can't be deleted again",
				Check: referenceAgainst(createReference(referenceTestTable, referenceTestList, "", aws.Bool(true)), deleteReference(referenceTestTable, referenceTestList),
					getReference(referenceTestList, referenceStateReads, "deleting blackhole"), getReference(referenceTestList, 1, ""),
					func(ctx context.Context, f *referenceFake) error {
						if err := deleteReference(referenceTestTable, referenceTestList)(ctx, f); err == nil {
							return fmt.Errorf("AWS deleted the reference again")
						}
						return nil
					}),
			},
		},
		Unclear: "The page names no error codes. AWS answered a reference the route table doesn't have, including one it had just " +
			"deleted, with InvalidPrefixListID.NotFound in a run against real AWS. It took a delete while the reference was " +
			"pending. AWS no longer listed a deleted reference at the next read; the fake lists it as deleting for one more read.",
	},
	"GetTransitGatewayPrefixListReferences": {
		Doc: ec2Reference + "API_GetTransitGatewayPrefixListReferences.html",
		Rules: []nativetest.Rule{
			{
				Rule: "the route table exists",
				Break: referenceAgainst(func(ctx context.Context, f *referenceFake) error {
					_, err := f.GetTransitGatewayPrefixListReferences(ctx, &awsec2.GetTransitGatewayPrefixListReferencesInput{TransitGatewayRouteTableId: aws.String("tgw-rtb-00000000000000009")}, inRegion(testRegion))
					return err
				}),
				Code: referenceRouteTableNotFound,
			},
			{
				Rule: "MaxResults is from 5 to 1000",
				Break: referenceAgainst(func(ctx context.Context, f *referenceFake) error {
					_, err := f.GetTransitGatewayPrefixListReferences(ctx, &awsec2.GetTransitGatewayPrefixListReferencesInput{TransitGatewayRouteTableId: aws.String(referenceTestTable), MaxResults: aws.Int32(1001)}, inRegion(testRegion))
					return err
				}),
				Code: "InvalidParameterValue",
			},
			{
				Rule: "a filter is one the page lists",
				Break: referenceAgainst(func(ctx context.Context, f *referenceFake) error {
					_, err := f.GetTransitGatewayPrefixListReferences(ctx, &awsec2.GetTransitGatewayPrefixListReferencesInput{TransitGatewayRouteTableId: aws.String(referenceTestTable), Filters: []types.Filter{filter("bogus", "x")}}, inRegion(testRegion))
					return err
				}),
				Code: "InvalidParameterValue",
			},
			{
				Rule:  "prefix-list-id lists only the references to that prefix list",
				Check: referenceAgainst(createReference(referenceTestTable, referenceTestOtherList, "", aws.Bool(true)), getReference(referenceTestList, 1, "")),
			},
		},
		Unclear: "The page names no error codes. AWS answered a route table it doesn't have with InvalidRouteTableID.NotFound, and " +
			"a filter it doesn't take with InvalidParameterValue, in a run against real AWS, and so does the fake.",
	},
}

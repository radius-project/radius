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
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const peeringReference = "https://docs.aws.amazon.com/AWSEC2/latest/APIReference/"

// peeringCall is a call against a fake EC2 API for VPC peering connections.
type peeringCall func(ctx context.Context, f *peeringFake) error

// peeringAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has
// the fake's connection requests. It stops at the first call that fails, and returns its error.
func peeringAgainst(calls ...peeringCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addPeeringRequests(store)
		f := newPeeringFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func acceptPeering(id string) peeringCall {
	return func(ctx context.Context, f *peeringFake) error {
		_, err := f.AcceptVpcPeeringConnection(ctx, &awsec2.AcceptVpcPeeringConnectionInput{VpcPeeringConnectionId: aws.String(id)})
		return err
	}
}

func deletePeering(id string) peeringCall {
	return func(ctx context.Context, f *peeringFake) error {
		_, err := f.DeleteVpcPeeringConnection(ctx, &awsec2.DeleteVpcPeeringConnectionInput{VpcPeeringConnectionId: aws.String(id)})
		return err
	}
}

func peeringDNS(id string, dns bool) peeringCall {
	return func(ctx context.Context, f *peeringFake) error {
		_, err := f.ModifyVpcPeeringConnectionOptions(ctx, &awsec2.ModifyVpcPeeringConnectionOptionsInput{
			VpcPeeringConnectionId:           aws.String(id),
			AccepterPeeringConnectionOptions: &types.PeeringConnectionOptionsRequest{AllowDnsResolutionFromRemoteVpc: aws.Bool(dns)},
		})
		return err
	}
}

// describePeering returns a call that fails unless AWS describes the connection with the ID in one of statuses, with
// the accepter's DNS option dns when dns isn't nil.
func describePeering(id string, dns *bool, statuses ...types.VpcPeeringConnectionStateReasonCode) peeringCall {
	return func(ctx context.Context, f *peeringFake) error {
		out := &awsec2.DescribeVpcPeeringConnectionsOutput{}
		pages := awsec2.NewDescribeVpcPeeringConnectionsPaginator(f, &awsec2.DescribeVpcPeeringConnectionsInput{VpcPeeringConnectionIds: []string{id}})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return err
			}
			out.VpcPeeringConnections = append(out.VpcPeeringConnections, page.VpcPeeringConnections...)
		}
		if len(out.VpcPeeringConnections) != 1 {
			return fmt.Errorf("AWS describes %d connections, not 1", len(out.VpcPeeringConnections))
		}
		c := out.VpcPeeringConnections[0]
		status := c.Status.Code
		found := false
		for _, s := range statuses {
			found = found || s == status
		}
		if !found {
			return fmt.Errorf("the connection is %s, not one of %v", status, statuses)
		}
		if dns != nil {
			if c.AccepterVpcInfo.PeeringOptions == nil || aws.ToBool(c.AccepterVpcInfo.PeeringOptions.AllowDnsResolutionFromRemoteVpc) != *dns {
				return fmt.Errorf("the accepter's DNS option isn't %t", *dns)
			}
		}
		return nil
	}
}

// readPeering reads the connection with the ID n times.
func readPeering(id string, n int) peeringCall {
	return func(ctx context.Context, f *peeringFake) error {
		for range n {
			pages := awsec2.NewDescribeVpcPeeringConnectionsPaginator(f, &awsec2.DescribeVpcPeeringConnectionsInput{VpcPeeringConnectionIds: []string{id}})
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
	peeringActive       = types.VpcPeeringConnectionStateReasonCodeActive
	peeringProvisioning = types.VpcPeeringConnectionStateReasonCodeProvisioning
)

// acceptedPeeringAPI records the EC2 and STS calls AcceptedVPCPeeringConnection makes.
var acceptedPeeringAPI = map[string]nativetest.Call{
	"AcceptVpcPeeringConnection": {
		Doc: peeringReference + "API_AcceptVpcPeeringConnection.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the connection exists",
				Break: peeringAgainst(acceptPeering(peeringTestMissing)),
				Code:  peeringNotFound,
			},
			{
				Rule:  "the connection is in the pending-acceptance state",
				Break: peeringAgainst(acceptPeering(peeringTestRejected)),
				Code:  peeringState,
			},
			{
				Rule:  "the request comes from the owner of the accepter VPC",
				Break: peeringAgainst(acceptPeering(peeringTestOutbound)),
				Code:  peeringNotPermitted,
			},
			{
				Rule:  "an accepted connection is provisioning, then active",
				Doc:   "https://docs.aws.amazon.com/vpc/latest/peering/vpc-peering-basics.html#vpc-peering-lifecycle",
				Check: peeringAgainst(acceptPeering(peeringTestID), describePeering(peeringTestID, nil, peeringProvisioning), readPeering(peeringTestID, peeringProvisioningReads), describePeering(peeringTestID, nil, peeringActive)),
			},
			{
				Rule:  "a deleted connection can't be accepted again",
				Doc:   "https://docs.aws.amazon.com/vpc/latest/peering/vpc-peering-basics.html#vpc-peering-lifecycle",
				Break: peeringAgainst(acceptPeering(peeringTestID), deletePeering(peeringTestID), acceptPeering(peeringTestID)),
				Code:  peeringState,
			},
		},
		Unclear: "The page doesn't say what AWS answers for a connection it already accepted; it returned the connection " +
			"and changed nothing in a run against real AWS, and so does the fake. It doesn't name the code of a call by an " +
			"account that isn't the accepter; the fake answers OperationNotPermitted.",
	},
	"ModifyVpcPeeringConnectionOptions": {
		Doc: peeringReference + "API_ModifyVpcPeeringConnectionOptions.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the connection exists",
				Break: peeringAgainst(peeringDNS(peeringTestMissing, true)),
				Code:  peeringNotFound,
			},
			{
				Rule:  "options are set only on an active connection, not one pending acceptance",
				Doc:   "https://docs.aws.amazon.com/vpc/latest/peering/vpc-peering-dns.html",
				Break: peeringAgainst(peeringDNS(peeringTestID, true)),
				Code:  peeringNotPermitted,
			},
			{
				Rule:  "options are set only on an active connection, not one provisioning after the accept",
				Doc:   "https://docs.aws.amazon.com/vpc/latest/peering/vpc-peering-dns.html",
				Break: peeringAgainst(acceptPeering(peeringTestID), peeringDNS(peeringTestID, true)),
				Code:  peeringNotPermitted,
			},
			{
				Rule: "the accepter's options are set by the owner of the accepter VPC",
				Break: peeringAgainst(func(ctx context.Context, f *peeringFake) error {
					addPeeringRequest(f.store, peeringTestOutbound, peeringTestAccount, peeringTestRequester, "accepted")
					f.store.Put(acceptedPeeringType, peeringTestOutbound, map[string]any{"VpcPeeringConnectionId": peeringTestOutbound})
					if err := readPeering(peeringTestOutbound, peeringProvisioningReads)(ctx, f); err != nil {
						return err
					}
					return peeringDNS(peeringTestOutbound, true)(ctx, f)
				}),
				Code: peeringNotPermitted,
			},
			{
				Rule: "the request sets the accepter's or the requester's options",
				Break: peeringAgainst(acceptPeering(peeringTestID), func(ctx context.Context, f *peeringFake) error {
					_, err := f.ModifyVpcPeeringConnectionOptions(ctx, &awsec2.ModifyVpcPeeringConnectionOptionsInput{VpcPeeringConnectionId: aws.String(peeringTestID)})
					return err
				}),
				Code: "MissingParameter",
			},
			{
				Rule:  "AWS reports the options it set",
				Check: peeringAgainst(acceptPeering(peeringTestID), readPeering(peeringTestID, peeringProvisioningReads), peeringDNS(peeringTestID, true), describePeering(peeringTestID, aws.Bool(true), peeringActive)),
			},
		},
		Unclear: "The DNS guide says options are set on an active connection. In runs against real AWS, AWS took them " +
			"while a connection within one Region was provisioning, but refused them with OperationNotPermitted while a " +
			"connection between Regions was provisioning, for up to 11.5 seconds after the accept. The fake refuses them " +
			"until the connection is active, and answers a connection pending acceptance with OperationNotPermitted, as " +
			"AWS did. The page doesn't name the code of a change to the other account's options; the fake answers " +
			"OperationNotPermitted.",
	},
	"DeleteVpcPeeringConnection": {
		Doc: peeringReference + "API_DeleteVpcPeeringConnection.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the connection exists",
				Break: peeringAgainst(deletePeering(peeringTestMissing)),
				Code:  peeringNotFound,
			},
			{
				Rule:  "a rejected connection can't be deleted",
				Break: peeringAgainst(deletePeering(peeringTestRejected)),
				Code:  peeringState,
			},
			{
				Rule:  "the owner of either VPC deletes an active connection, which is deleting, then deleted",
				Check: peeringAgainst(acceptPeering(peeringTestID), deletePeering(peeringTestID), describePeering(peeringTestID, nil, types.VpcPeeringConnectionStateReasonCodeDeleting), readPeering(peeringTestID, peeringDeletingReads), describePeering(peeringTestID, nil, types.VpcPeeringConnectionStateReasonCodeDeleted)),
			},
		},
		Unclear: "The page doesn't say what AWS answers for a connection it already deleted; it returned true in a run " +
			"against real AWS, and so does the fake. It answered a rejected connection with InvalidStateTransition, and so " +
			"does the fake. It doesn't say whether the accepter can delete a connection pending acceptance; the fake " +
			"answers InvalidStateTransition, and the handler never asks.",
	},
	"DescribeVpcPeeringConnections": {
		Doc: peeringReference + "API_DescribeVpcPeeringConnections.html",
		Rules: []nativetest.Rule{
			{
				Rule: "a connection named by ID exists",
				Break: peeringAgainst(func(ctx context.Context, f *peeringFake) error {
					_, err := f.DescribeVpcPeeringConnections(ctx, &awsec2.DescribeVpcPeeringConnectionsInput{VpcPeeringConnectionIds: []string{peeringTestMissing}})
					return err
				}),
				Code: peeringNotFound,
			},
			{
				Rule: "MaxResults is from 5 to 1000",
				Break: peeringAgainst(func(ctx context.Context, f *peeringFake) error {
					_, err := f.DescribeVpcPeeringConnections(ctx, &awsec2.DescribeVpcPeeringConnectionsInput{MaxResults: aws.Int32(4)})
					return err
				}),
				Code: peeringInvalidParameter,
			},
			{
				Rule: "MaxResults can't be combined with connection IDs",
				Break: peeringAgainst(func(ctx context.Context, f *peeringFake) error {
					_, err := f.DescribeVpcPeeringConnections(ctx, &awsec2.DescribeVpcPeeringConnectionsInput{MaxResults: aws.Int32(5), VpcPeeringConnectionIds: []string{peeringTestID}})
					return err
				}),
				Code: peeringInvalidCombination,
			},
			{
				Rule: "filters list only the connections that match, across pages",
				Check: peeringAgainst(func(ctx context.Context, f *peeringFake) error {
					for i := range 7 {
						addPeeringRequest(f.store, fmt.Sprintf("pcx-0aaaaaaaaaaaaaa%02d", i), peeringTestRequester, peeringTestAccount, string(types.VpcPeeringConnectionStateReasonCodePendingAcceptance))
					}
					count := 0
					pages := awsec2.NewDescribeVpcPeeringConnectionsPaginator(f, &awsec2.DescribeVpcPeeringConnectionsInput{MaxResults: aws.Int32(5), Filters: []types.Filter{
						filter("accepter-vpc-info.owner-id", peeringTestAccount),
						filter("status-code", string(types.VpcPeeringConnectionStateReasonCodePendingAcceptance)),
					}})
					for pages.HasMorePages() {
						page, err := pages.NextPage(ctx)
						if err != nil {
							return err
						}
						count += len(page.VpcPeeringConnections)
					}
					if count != 9 {
						return fmt.Errorf("AWS lists %d connections pending acceptance by the account, not 9", count)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say how long AWS describes a connection that was deleted, rejected, or expired; the " +
			"VPC peering guide says it keeps a deleted or rejected one for 2 hours and an expired one for 2 days, and the " +
			"fake keeps every one. It doesn't say how soon an accepted connection is described as provisioning; it was at " +
			"once in a run against real AWS, and the handler declares a margin (CreateVisibility).",
	},
	"GetCallerIdentity": {
		Doc: "https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html",
		Rules: []nativetest.Rule{{
			Rule: "STS returns the account of the caller, and no permission is needed",
			Check: peeringAgainst(func(ctx context.Context, f *peeringFake) error {
				out, err := f.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
				if err != nil || aws.ToString(out.Account) != peeringTestAccount {
					return fmt.Errorf("STS returned %v, %v", out, err)
				}
				return nil
			}),
		}},
	},
}

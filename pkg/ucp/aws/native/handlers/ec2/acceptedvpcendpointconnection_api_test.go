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

// endpointGuide is AWS's guide to endpoint services, which states how the service owner accepts and rejects
// connections.
const endpointGuide = "https://docs.aws.amazon.com/vpc/latest/privatelink/configure-endpoint-service.html"

// endpointCall is a call against a fake EC2 API for VPC endpoint connections.
type endpointCall func(ctx context.Context, f *endpointFake) error

// endpointAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has
// the fake's connections. It stops at the first call that fails, and returns its error.
func endpointAgainst(calls ...endpointCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addEndpointConnections(store)
		f := newEndpointFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// acceptEndpoint accepts the connection of endpoint to service, and returns AWS's error for it, whether AWS fails the
// call or reports an error for the endpoint.
func acceptEndpointConn(service string, endpoint string) endpointCall {
	return func(ctx context.Context, f *endpointFake) error {
		out, err := f.AcceptVpcEndpointConnections(ctx, &awsec2.AcceptVpcEndpointConnectionsInput{ServiceId: aws.String(service), VpcEndpointIds: []string{endpoint}})
		if err != nil {
			return err
		}
		return endpointUnsuccessful(out.Unsuccessful)
	}
}

// rejectEndpoint rejects the connection of endpoint to service, and returns AWS's error for it.
func rejectEndpointConn(service string, endpoint string) endpointCall {
	return func(ctx context.Context, f *endpointFake) error {
		out, err := f.RejectVpcEndpointConnections(ctx, &awsec2.RejectVpcEndpointConnectionsInput{ServiceId: aws.String(service), VpcEndpointIds: []string{endpoint}})
		if err != nil {
			return err
		}
		return endpointUnsuccessful(out.Unsuccessful)
	}
}

// describeEndpoint returns a call that fails unless AWS describes the connection of endpoint to endpointTestService
// in state.
func describeEndpointConn(endpoint string, state string) endpointCall {
	return func(ctx context.Context, f *endpointFake) error {
		out := &awsec2.DescribeVpcEndpointConnectionsOutput{}
		pages := awsec2.NewDescribeVpcEndpointConnectionsPaginator(f, &awsec2.DescribeVpcEndpointConnectionsInput{Filters: []types.Filter{
			filter("service-id", endpointTestService),
			filter("vpc-endpoint-id", endpoint),
		}})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return err
			}
			out.VpcEndpointConnections = append(out.VpcEndpointConnections, page.VpcEndpointConnections...)
		}
		if len(out.VpcEndpointConnections) != 1 {
			return fmt.Errorf("AWS describes %d connections, not 1", len(out.VpcEndpointConnections))
		}
		if got := string(out.VpcEndpointConnections[0].VpcEndpointState); got != state {
			return fmt.Errorf("the connection is %s, not %s", got, state)
		}
		return nil
	}
}

// readEndpoint reads the connection of endpoint n times.
func readEndpointConn(endpoint string, n int) endpointCall {
	return func(ctx context.Context, f *endpointFake) error {
		for range n {
			pages := awsec2.NewDescribeVpcEndpointConnectionsPaginator(f, &awsec2.DescribeVpcEndpointConnectionsInput{Filters: []types.Filter{filter("vpc-endpoint-id", endpoint)}})
			for pages.HasMorePages() {
				if _, err := pages.NextPage(ctx); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

// acceptedEndpointConnAPI records the EC2 calls AcceptedVPCEndpointConnection makes.
var acceptedEndpointConnAPI = map[string]nativetest.Call{
	"AcceptVpcEndpointConnections": {
		Doc: peeringReference + "API_AcceptVpcEndpointConnections.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the service exists and is the account's",
				Break: endpointAgainst(acceptEndpointConn(endpointTestMissingService, endpointTestID)),
				Code:  endpointServiceNotFound,
			},
			{
				Rule:  "a service ID is vpce-svc- and lowercase letters and digits",
				Break: endpointAgainst(acceptEndpointConn("vpce-svc-0123456789ABCDEF0", endpointTestID)),
				Code:  endpointMalformedService,
			},
			{
				Rule:  "an endpoint ID is vpce- and lowercase letters and digits",
				Break: endpointAgainst(acceptEndpointConn(endpointTestService, "VPCE-0123456789abcdef0")),
				Code:  endpointMalformed,
			},
			{
				Rule:  "the endpoint exists, which AWS reports for the endpoint",
				Break: endpointAgainst(acceptEndpointConn(endpointTestService, endpointTestDeleted)),
				Code:  endpointNotFound,
			},
			{
				Rule:  "an accepted connection is pending, then available",
				Doc:   endpointGuide,
				Check: endpointAgainst(acceptEndpointConn(endpointTestService, endpointTestID), describeEndpointConn(endpointTestID, "pending"), readEndpointConn(endpointTestID, endpointPendingReads), describeEndpointConn(endpointTestID, "available")),
			},
			{
				Rule:  "accepting an accepted connection changes nothing",
				Check: endpointAgainst(acceptEndpointConn(endpointTestService, endpointTestID), acceptEndpointConn(endpointTestService, endpointTestID), describeEndpointConn(endpointTestID, "pending")),
			},
			{
				Rule:  "a connection rejected a while ago is accepted again",
				Check: endpointAgainst(acceptEndpointConn(endpointTestService, endpointTestRejected), describeEndpointConn(endpointTestRejected, "pending")),
			},
			{
				Rule:  "an endpoint is busy right after a reject",
				Break: endpointAgainst(acceptEndpointConn(endpointTestService, endpointTestID), rejectEndpointConn(endpointTestService, endpointTestID), acceptEndpointConn(endpointTestService, endpointTestID)),
				Code:  endpointBusy,
			},
			{
				Rule:  "accepting a connection the requester is deleting changes nothing",
				Check: endpointAgainst(acceptEndpointConn(endpointTestService, endpointTestDeleting), describeEndpointConn(endpointTestDeleting, "deleting")),
			},
		},
		Unclear: "The page names no error, and doesn't say whether a rejected connection can be accepted again. Runs against " +
			"real AWS answered an unknown or another account's service with " + endpointServiceNotFound + " for the call, an " +
			"ID with an uppercase letter or the wrong prefix with " + endpointMalformedService + " or " + endpointMalformed +
			", and an endpoint it doesn't have, including a deleted one, with " + endpointNotFound + " for the endpoint, in a " +
			"200 response. They accepted an accepted connection, and one the requester was deleting, with no error and no " +
			"change, and a rejected one again, but only about 85 seconds after the reject: before that, AWS reported " +
			"InvalidParameter \"Cannot modify VPC Endpoint ... at this time because there is an idempotent operation going " +
			"on\" for the endpoint. The fake does the same, and answers the next accept after its reject as busy. It answers " +
			"a failed connection with InvalidParameter too, which no run showed.",
	},
	"RejectVpcEndpointConnections": {
		Doc: peeringReference + "API_RejectVpcEndpointConnections.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the service exists and is the account's",
				Break: endpointAgainst(rejectEndpointConn(endpointTestMissingService, endpointTestID)),
				Code:  endpointServiceNotFound,
			},
			{
				Rule:  "the endpoint exists, which AWS reports for the endpoint",
				Break: endpointAgainst(rejectEndpointConn(endpointTestService, endpointTestDeleted)),
				Code:  endpointNotFound,
			},
			{
				Rule:  "the service owner rejects an accepted connection, which is rejected at once",
				Doc:   endpointGuide,
				Check: endpointAgainst(acceptEndpointConn(endpointTestService, endpointTestID), rejectEndpointConn(endpointTestService, endpointTestID), describeEndpointConn(endpointTestID, "rejected")),
			},
			{
				Rule:  "rejecting a rejected connection changes nothing",
				Check: endpointAgainst(rejectEndpointConn(endpointTestService, endpointTestRejected), describeEndpointConn(endpointTestRejected, "rejected")),
			},
		},
		Unclear: "The page doesn't say whether the service owner can reject a connection it accepted; runs against real AWS " +
			"rejected pending and available ones at once, and a rejected one, or one the requester was deleting, with no " +
			"error and no change, and so does the fake.",
	},
	"DescribeVpcEndpointConnections": {
		Doc: peeringReference + "API_DescribeVpcEndpointConnections.html",
		Rules: []nativetest.Rule{
			{
				Rule: "a filter AWS doesn't have is invalid",
				Break: endpointAgainst(func(ctx context.Context, f *endpointFake) error {
					_, err := f.DescribeVpcEndpointConnections(ctx, &awsec2.DescribeVpcEndpointConnectionsInput{Filters: []types.Filter{filter("state", "available")}})
					return err
				}),
				Code: endpointInvalidFilter,
			},
			{
				Rule: "filters list only the connections that match, across pages",
				Check: endpointAgainst(func(ctx context.Context, f *endpointFake) error {
					for i := range 4 {
						addEndpointConnection(f.store, fmt.Sprintf("vpce-0aaaaaaaaaaaaaa%02d", i), endpointPendingAccept)
					}
					count := 0
					pages := awsec2.NewDescribeVpcEndpointConnectionsPaginator(f, &awsec2.DescribeVpcEndpointConnectionsInput{MaxResults: aws.Int32(5), Filters: []types.Filter{
						filter("vpc-endpoint-state", endpointPendingAccept),
					}})
					for pages.HasMorePages() {
						page, err := pages.NextPage(ctx)
						if err != nil {
							return err
						}
						count += len(page.VpcEndpointConnections)
					}
					if count != 6 {
						return fmt.Errorf("AWS lists %d connections pending acceptance, not 6", count)
					}
					return nil
				}),
			},
			{
				Rule: "a service or endpoint AWS doesn't have matches no connection",
				Check: endpointAgainst(func(ctx context.Context, f *endpointFake) error {
					pages := awsec2.NewDescribeVpcEndpointConnectionsPaginator(f, &awsec2.DescribeVpcEndpointConnectionsInput{Filters: []types.Filter{filter("service-id", endpointTestMissingService)}})
					for pages.HasMorePages() {
						out, err := pages.NextPage(ctx)
						if err != nil || len(out.VpcEndpointConnections) != 0 {
							return fmt.Errorf("AWS described %v, %v", out, err)
						}
					}
					return nil
				}),
			},
		},
		Unclear: "The page says it describes the connections to the account's endpoint services. It doesn't say how long AWS " +
			"describes a rejected connection, or which states the vpc-endpoint-state filter takes; runs against real AWS " +
			"took the camel-case names it describes, such as pendingAcceptance, and no longer described a connection once " +
			"the requester deleted its endpoint. They took MaxResults of 4 and 1001 too, so the fake checks no range.",
	},
}

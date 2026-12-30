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

package opensearch

import (
	"context"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// inboundCall is a call against a fake OpenSearch Service API for inbound connections.
type inboundCall func(ctx context.Context, f *inboundFake) error

// inboundAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has
// the fake's connection requests. It stops at the first call that fails, and returns its error.
func inboundAgainst(calls ...inboundCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addInboundRequests(store)
		f := newInboundFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func acceptInbound(id string) inboundCall {
	return func(ctx context.Context, f *inboundFake) error {
		_, err := f.AcceptInboundConnection(ctx, &opensearch.AcceptInboundConnectionInput{ConnectionId: aws.String(id)})
		return err
	}
}

func deleteInbound(id string) inboundCall {
	return func(ctx context.Context, f *inboundFake) error {
		_, err := f.DeleteInboundConnection(ctx, &opensearch.DeleteInboundConnectionInput{ConnectionId: aws.String(id)})
		return err
	}
}

// describeInbound returns the connection with the ID, as DescribeInboundConnections filtered by its ID lists it.
func describeInbound(ctx context.Context, f *inboundFake, id string) (*types.InboundConnection, error) {
	out, err := f.DescribeInboundConnections(ctx, &opensearch.DescribeInboundConnectionsInput{Filters: []types.Filter{{Name: aws.String(inboundIDFilter), Values: []string{id}}}})
	if err != nil {
		return nil, err
	}
	if len(out.Connections) != 1 {
		return nil, fmt.Errorf("AWS lists %d connections with the ID, not 1", len(out.Connections))
	}
	return &out.Connections[0], nil
}

// inboundStatuses reads the connection until it reaches the last status of path, and fails when the statuses it reads
// aren't path in order.
func inboundStatuses(id string, path ...types.InboundConnectionStatusCode) inboundCall {
	return func(ctx context.Context, f *inboundFake) error {
		seen := []types.InboundConnectionStatusCode{}
		for range 20 {
			c, err := describeInbound(ctx, f, id)
			if err != nil {
				return err
			}
			if status := inboundStatus(c); len(seen) == 0 || seen[len(seen)-1] != status {
				seen = append(seen, status)
			}
			if seen[len(seen)-1] == path[len(path)-1] {
				break
			}
		}
		if !slices.Equal(seen, path) {
			return fmt.Errorf("the connection went through %v, not %v", seen, path)
		}
		return nil
	}
}

var (
	inboundApproved     = types.InboundConnectionStatusCodeApproved
	inboundProvisioning = types.InboundConnectionStatusCodeProvisioning
	inboundActive       = types.InboundConnectionStatusCodeActive
)

// acceptedInboundAPI records the OpenSearch Service and STS calls AcceptedInboundConnection makes.
var acceptedInboundAPI = map[string]nativetest.Call{
	"AcceptInboundConnection": {
		Doc: connAPIReference + "API_AcceptInboundConnection.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "ConnectionId is 10 to 256 characters matching [a-z][a-z0-9\\-]+",
				Break: inboundAgainst(acceptInbound("CC-11111111-1111-4111-8111-111111111111")),
				Code:  inboundInvalid,
			},
			{
				Rule:  "the connection exists",
				Break: inboundAgainst(acceptInbound(inboundTestMissing)),
				Code:  inboundNotFound,
			},
			{
				Rule:  "the destination domain's owner accepts the connection",
				Break: inboundAgainst(acceptInbound(inboundTestOutbound)),
				Code:  inboundNotFound,
			},
			{
				Rule:  "only a connection pending acceptance can be accepted",
				Doc:   connGuide,
				Break: inboundAgainst(acceptInbound(inboundTestRejected)),
				Code:  inboundRefused,
			},
			{
				Rule:  "an accepted connection is approved, provisioning, then active",
				Doc:   connAPIReference + "API_InboundConnectionStatus.html",
				Check: inboundAgainst(acceptInbound(inboundTestID), inboundStatuses(inboundTestID, inboundApproved, inboundProvisioning, inboundActive)),
			},
			{
				Rule:  "a deleted connection can't be accepted again",
				Doc:   connGuide,
				Break: inboundAgainst(acceptInbound(inboundTestID), inboundStatuses(inboundTestID, inboundApproved, inboundProvisioning, inboundActive), deleteInbound(inboundTestID), acceptInbound(inboundTestID)),
				Code:  inboundRefused,
			},
			{
				Rule:  "AWS doesn't accept a connection it is still provisioning, as a live run showed",
				Break: inboundAgainst(acceptInbound(inboundTestID), acceptInbound(inboundTestID)),
				Code:  inboundRefused,
			},
			{
				Rule:  "accepting an active connection changes nothing, as a live run showed",
				Check: inboundAgainst(acceptInbound(inboundTestID), inboundStatuses(inboundTestID, inboundApproved, inboundProvisioning, inboundActive), acceptInbound(inboundTestID), inboundStatuses(inboundTestID, inboundActive)),
			},
		},
		Unclear: "The page names no error for a call by an account that doesn't own the destination domain, or for a " +
			"connection that isn't pending acceptance. Live runs answered a connection AWS doesn't have with " +
			"ResourceNotFoundException, one that is provisioning or deleted with ValidationException naming its status, " +
			"and one that is active with the connection, unchanged, and so does the fake, which answers a rejected one " +
			"with ValidationException too. The fake answers a connection whose destination domain is another account's " +
			"with ResourceNotFoundException. Live runs accepted while the destination domain was processing a change, " +
			"both a dynamic one and a blue/green deployment, so the fake never refuses for it.",
	},
	"DeleteInboundConnection": {
		Doc: connAPIReference + "API_DeleteInboundConnection.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "ConnectionId is 10 to 256 characters matching [a-z][a-z0-9\\-]+",
				Break: inboundAgainst(deleteInbound("cc-1")),
				Code:  inboundInvalid,
			},
			{
				Rule:  "the connection exists",
				Break: inboundAgainst(deleteInbound(inboundTestMissing)),
				Code:  inboundNotFound,
			},
			{
				Rule:  "AWS doesn't delete a connection it is still provisioning",
				Break: inboundAgainst(acceptInbound(inboundTestID), deleteInbound(inboundTestID)),
				Code:  inboundRefused,
			},
			{
				Rule: "deleting a deleted connection changes nothing, as a live run showed",
				Check: inboundAgainst(acceptInbound(inboundTestID), inboundStatuses(inboundTestID, inboundApproved, inboundProvisioning, inboundActive), deleteInbound(inboundTestID),
					inboundStatuses(inboundTestID, types.InboundConnectionStatusCodeDeleting, types.InboundConnectionStatusCodeDeleted), deleteInbound(inboundTestID),
					inboundStatuses(inboundTestID, types.InboundConnectionStatusCodeDeleted)),
			},
			{
				Rule: "the destination domain's owner deletes an active connection, which is deleting, then deleted",
				Doc:  connGuide,
				Check: inboundAgainst(acceptInbound(inboundTestID), inboundStatuses(inboundTestID, inboundApproved, inboundProvisioning, inboundActive), deleteInbound(inboundTestID),
					inboundStatuses(inboundTestID, types.InboundConnectionStatusCodeDeleting, types.InboundConnectionStatusCodeDeleted)),
			},
		},
		Unclear: "The page doesn't say in which statuses AWS deletes a connection. Live runs answered a delete of a " +
			"provisioning one with ValidationException naming its status, and deleted an active one, and a deleted one " +
			"without a change. The fake answers ValidationException for any other status, such as PENDING_ACCEPTANCE, " +
			"which the handler never deletes. Live runs deleted while the destination domain was processing a change, " +
			"so the fake never refuses for it.",
	},
	"DescribeInboundConnections": {
		Doc: connAPIReference + "API_DescribeInboundConnections.html",
		Rules: []nativetest.Rule{
			{
				Rule: "MaxResults is at most 100",
				Break: inboundAgainst(func(ctx context.Context, f *inboundFake) error {
					_, err := f.DescribeInboundConnections(ctx, &opensearch.DescribeInboundConnectionsInput{MaxResults: 101})
					return err
				}),
				Code: inboundInvalid,
			},
			{
				Rule: "AWS rejects a filter it doesn't know, as a live run showed",
				Break: inboundAgainst(func(ctx context.Context, f *inboundFake) error {
					_, err := f.DescribeInboundConnections(ctx, &opensearch.DescribeInboundConnectionsInput{Filters: []types.Filter{{Name: aws.String("bogus"), Values: []string{"x"}}}})
					return err
				}),
				Code: inboundInvalid,
			},
			{
				Rule: "a NextToken is one AWS returned",
				Break: inboundAgainst(func(ctx context.Context, f *inboundFake) error {
					_, err := f.DescribeInboundConnections(ctx, &opensearch.DescribeInboundConnectionsInput{NextToken: aws.String("x")})
					return err
				}),
				Code: "InvalidPaginationTokenException",
			},
			{
				Rule: "AWS lists every connection across pages, and only the one a connection-id filter names",
				Check: inboundAgainst(func(ctx context.Context, f *inboundFake) error {
					count := 0
					in := &opensearch.DescribeInboundConnectionsInput{}
					for {
						page, err := f.DescribeInboundConnections(ctx, in)
						if err != nil {
							return err
						}
						count += len(page.Connections)
						if in.NextToken = page.NextToken; in.NextToken == nil {
							break
						}
					}
					if count != 4 {
						return fmt.Errorf("AWS lists %d connections, not 4", count)
					}
					c, err := describeInbound(ctx, f, inboundTestOther)
					if err != nil || aws.ToString(c.ConnectionId) != inboundTestOther {
						return fmt.Errorf("the filter listed %v, %v", c, err)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't name the filters. A live run listed only the connection a connection-id filter " +
			"names, and none for an ID AWS doesn't have, and rejected an unknown filter with ValidationException; the " +
			"fake models only that filter. It doesn't say whether AWS lists connections the account " +
			"requested, which the fake lists, nor how long it lists a deleted or rejected connection. The cross-cluster " +
			"search guide says a deleted one is listed for 15 days, but live runs found deleted ones no longer listed " +
			"minutes later, once another connection between the same domains was made. The fake lists every one.",
	},
	"GetCallerIdentity": {
		Doc: "https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html",
		Rules: []nativetest.Rule{{
			Rule: "STS returns the account of the caller, and no permission is needed",
			Check: inboundAgainst(func(ctx context.Context, f *inboundFake) error {
				out, err := f.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
				if err != nil || aws.ToString(out.Account) != connAccount {
					return fmt.Errorf("STS returned %v, %v", out, err)
				}
				return nil
			}),
		}},
	},
}

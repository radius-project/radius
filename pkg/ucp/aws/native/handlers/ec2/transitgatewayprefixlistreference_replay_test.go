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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a transit gateway, RADIUS_REC_TGW, an available route table of it, RADIUS_REC_TGW_ROUTE_TABLE,
// a VPC attachment of it, RADIUS_REC_TGW_ATTACHMENT, and a customer managed prefix list, RADIUS_REC_PREFIX_LIST.

// Test_Replay_TransitGatewayPrefixListReference routes a prefix list to an attachment, changes the route to drop the
// traffic, which removes the attachment, and deletes it, against AWS's responses.
func Test_Replay_TransitGatewayPrefixListReference(t *testing.T) {
	s := awsreplay.New(t, "testdata/transitgatewayprefixlistreference.json")
	table, list := s.Input("RADIUS_REC_TGW_ROUTE_TABLE"), s.Input("RADIUS_REC_PREFIX_LIST")
	properties := map[string]any{"TransitGatewayRouteTableId": table, "PrefixListId": list, "TransitGatewayAttachmentId": s.Input("RADIUS_REC_TGW_ATTACHMENT")}
	updated := map[string]any{"TransitGatewayRouteTableId": table, "PrefixListId": list, "Blackhole": true}
	nativetest.Lifecycle{
		Handler:     NewTransitGatewayPrefixListReference(awsec2.NewFromConfig(s.Config(t.Context()))),
		Session:     s,
		Properties:  properties,
		Want:        with(properties, map[string]any{"Blackhole": false}),
		Update:      updated,
		WantUpdated: updated,
		Poll:        5 * time.Second,
	}.Run(t)
}

// Test_Replay_TransitGatewayPrefixListReferenceRejected references a prefix list AWS doesn't have, references a prefix
// list in a route table AWS is still creating, and deletes a reference AWS doesn't have. AWS answers the first create
// with InvalidPrefixListID.NotFound, so UCP answers 400, the second with IncorrectState, so UCP waits for the route
// table, and the delete with InvalidPrefixListID.NotFound, which is not found, so a delete removes only the record.
// The route table is made and deleted with the recording identity's own permissions.
func Test_Replay_TransitGatewayPrefixListReferenceRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/transitgatewayprefixlistreferencerejected.json")
	ctx := t.Context()
	client := awsec2.NewFromConfig(s.Config(ctx))
	h := NewTransitGatewayPrefixListReference(client)
	table, list := s.Input("RADIUS_REC_TGW_ROUTE_TABLE"), s.Input("RADIUS_REC_PREFIX_LIST")
	missing := s.Input("RADIUS_REC_PREFIX_LIST_MISSING")

	end := s.Scope(prefixListReferenceType, "create")
	id, err := h.Create(ctx, native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"TransitGatewayRouteTableId": table, "PrefixListId": missing, "Blackhole": true}})
	end()
	require.Empty(t, id, "AWS created nothing")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, referencePrefixListNotFound)

	created, err := client.CreateTransitGatewayRouteTable(ctx, &awsec2.CreateTransitGatewayRouteTableInput{
		TransitGatewayId: aws.String(s.Input("RADIUS_REC_TGW")),
		TagSpecifications: []types.TagSpecification{{ResourceType: types.ResourceTypeTransitGatewayRouteTable, Tags: []types.Tag{
			{Key: aws.String("radius-rec"), Value: aws.String("13670c")},
			{Key: aws.String("radius-rec-type"), Value: aws.String("TransitGatewayPrefixListReference")},
		}}},
	})
	require.NoError(t, err)
	pending := aws.ToString(created.TransitGatewayRouteTable.TransitGatewayRouteTableId)
	t.Cleanup(func() {
		// The test's context ends before its cleanup.
		ctx := context.WithoutCancel(ctx)
		for range 60 {
			out, err := client.DescribeTransitGatewayRouteTables(ctx, &awsec2.DescribeTransitGatewayRouteTablesInput{TransitGatewayRouteTableIds: []string{pending}})
			require.NoError(t, err)
			if out.TransitGatewayRouteTables[0].State == types.TransitGatewayRouteTableStateAvailable {
				break
			}
			s.Wait(5 * time.Second)
		}
		_, err := client.DeleteTransitGatewayRouteTable(ctx, &awsec2.DeleteTransitGatewayRouteTableInput{TransitGatewayRouteTableId: aws.String(pending)})
		require.NoError(t, err)
	})
	end = s.Scope(prefixListReferenceType, "create")
	id, err = h.Create(ctx, native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"TransitGatewayRouteTableId": pending, "PrefixListId": list, "Blackhole": true}})
	end()
	require.Empty(t, id)
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, referenceBusy)

	end = s.Scope(prefixListReferenceType, "delete")
	require.ErrorIs(t, h.Delete(ctx, awsreplay.Region, table+"|"+list), native.ErrNotFound)
	end()
}

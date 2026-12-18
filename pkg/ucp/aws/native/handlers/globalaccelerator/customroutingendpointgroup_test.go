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

package globalaccelerator

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// endpoints returns the subnets as an EndpointConfigurations property.
func endpoints(subnets ...string) []any {
	out := []any{}
	for _, s := range subnets {
		out = append(out, map[string]any{"EndpointId": s})
	}
	return out
}

// destinations returns a DestinationConfigurations property of one range of ports for the protocols.
func destinations(from int, to int, protocols ...any) []any {
	return []any{map[string]any{"FromPort": from, "ToPort": to, "Protocols": protocols}}
}

// groupProps returns a template for an endpoint group of the seed's listener in us-west-2, with changes, where a nil
// value removes the property.
func groupProps(changes map[string]any) map[string]any {
	return with(map[string]any{
		"ListenerArn":               testListenerArn,
		"EndpointGroupRegion":       "us-west-2",
		"DestinationConfigurations": destinations(80, 81, "TCP", "UDP"),
		"EndpointConfigurations":    endpoints(testSubnet),
	}, changes)
}

func Test_Suite_CustomRoutingEndpointGroup(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    endpointGroupType,
		Schema:      readSchema(t, "aws-globalaccelerator-customroutingendpointgroup.json"),
		Metadata:    readSchema(t, "aws-globalaccelerator-customroutingendpointgroup.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			seed(store)
			return NewCustomRoutingEndpointGroup(newFake(store))
		},
		IdentifierProperty: "EndpointGroupArn",
		Properties:         groupProps(nil),
		Changed:            groupProps(map[string]any{"EndpointConfigurations": endpoints(testSubnet, testOtherSubnet)}),
		Removable:          "EndpointConfigurations",
		CreateOnlyChange:   groupProps(map[string]any{"EndpointGroupRegion": "us-east-1"}),
		MultiCall:          groupProps(map[string]any{"EndpointConfigurations": endpoints(testOtherSubnet)}),
		Calls:              2,
		LastCallSentOnce:   true,
		FailCall: nativetest.FailCall(2, func(h native.Handler) *nativetest.Failer {
			return &h.(*CustomRoutingEndpointGroup).api.(*fake).failer
		}),
		Invalid: []map[string]any{
			groupProps(map[string]any{"ListenerArn": testAcceleratorArn}),
			groupProps(map[string]any{"ListenerArn": nil}),
			groupProps(map[string]any{"EndpointGroupRegion": "west"}),
			groupProps(map[string]any{"DestinationConfigurations": []any{}}),
			groupProps(map[string]any{"DestinationConfigurations": destinations(0, 81, "TCP")}),
			groupProps(map[string]any{"DestinationConfigurations": destinations(82, 81, "TCP")}),
			groupProps(map[string]any{"DestinationConfigurations": destinations(80, 81)}),
			groupProps(map[string]any{"DestinationConfigurations": destinations(80, 81, "ICMP")}),
			groupProps(map[string]any{"DestinationConfigurations": destinations(80, 81, "TCP", "TCP")}),
			groupProps(map[string]any{"DestinationConfigurations": append(destinations(80, 90, "TCP"), destinations(85, 95, "UDP")...)}),
			groupProps(map[string]any{"EndpointConfigurations": endpoints("vpc-0123")}),
			groupProps(map[string]any{"EndpointConfigurations": endpoints(testSubnet, testSubnet)}),
			groupProps(map[string]any{"EndpointConfigurations": []any{"subnet-0123"}}),
			groupProps(map[string]any{"EndpointConfigurations": "subnet-0123"}),
		},
		EmptyRejected: []string{"ListenerArn", "EndpointGroupRegion", "EndpointConfigurations/*/EndpointId", "DestinationConfigurations/*/Protocols/*"},
		API:           endpointGroupAPI,
	})
}

func Test_CustomRoutingEndpointGroup_BadIdentifier(t *testing.T) {
	h := NewCustomRoutingEndpointGroup(newSeeded())
	for _, bad := range []string{"", testListenerArn, testListenerArn + "/endpoint-group/xyz"} {
		_, err := h.Read(t.Context(), testRegion, bad)
		requireFailure(t, err, native.OutcomeRejected, true)
		requireFailure(t, h.Delete(t.Context(), testRegion, bad), native.OutcomeRejected, true)
		requireFailure(t, h.Update(t.Context(), native.UpdateRequest{Identifier: bad, Desired: groupProps(nil)}), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), testRegion, bad, native.OperationCreate)
		requireFailure(t, err, native.OutcomeRejected, true)
	}
	_, err := h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "can't be listed")
}

func Test_CustomRoutingEndpointGroup_Create(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingEndpointGroup(api)
	props := groupProps(map[string]any{"EndpointConfigurations": endpoints(testSubnet, testNoGatewaySubnet)})
	arn, err := h.Create(t.Context(), native.CreateRequest{Properties: props, ClientToken: "t"})
	require.NotEmpty(t, arn, "AWS made the group")
	require.Contains(t, requireFailure(t, err, native.OutcomePartial, true), "internet gateway")

	api.store.Put(endpointGroupType, arn, with(api.store.Resource(endpointGroupType, arn), map[string]any{"EndpointConfigurations": endpoints(testSubnet)}))
	again, err := h.Create(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointConfigurations": endpoints(testSubnet, testOtherSubnet)}), ClientToken: "t"})
	require.NoError(t, err)
	require.Equal(t, arn, again, "a create sent again with the same values gets the first group")
	got, err := h.Read(t.Context(), testRegion, arn)
	require.NoError(t, err)
	require.Equal(t, endpoints(testSubnet, testOtherSubnet), got["EndpointConfigurations"], "it adds only the endpoints the group doesn't have")

	_, err = h.Create(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointGroupRegion": "us-east-1"}), ClientToken: "u", Region: testRegion})
	require.NoError(t, err, "a listener has one group in each Region")
	_, err = h.Create(t.Context(), native.CreateRequest{Properties: groupProps(nil), ClientToken: "v"})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), codeGroupExists)
	_, err = NewCustomRoutingEndpointGroup(&noGroupARN{fake: api}).Create(t.Context(), native.CreateRequest{Properties: groupProps(nil), ClientToken: "w"})
	require.ErrorContains(t, err, "returned no ARN")
}

// noGroupARN answers a create without the group's ARN.
type noGroupARN struct {
	*fake
}

func (n *noGroupARN) CreateCustomRoutingEndpointGroup(ctx context.Context, in *globalaccelerator.CreateCustomRoutingEndpointGroupInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.CreateCustomRoutingEndpointGroupOutput, error) {
	return &globalaccelerator.CreateCustomRoutingEndpointGroupOutput{EndpointGroup: &types.CustomRoutingEndpointGroup{}}, nil
}

func Test_CustomRoutingEndpointGroup_Update(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingEndpointGroup(api)
	arn, err := h.Create(t.Context(), native.CreateRequest{Properties: groupProps(nil), ClientToken: "t"})
	require.NoError(t, err)
	update := func(desired map[string]any) error {
		return h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: arn, Desired: desired})
	}
	require.NoError(t, update(groupProps(nil)))
	require.Zero(t, api.calls["RemoveCustomRoutingEndpoints"]+api.calls["AddCustomRoutingEndpoints"]-1, "only the create added endpoints")
	require.NoError(t, update(groupProps(map[string]any{"EndpointConfigurations": nil})))
	got, err := h.Read(t.Context(), testRegion, arn)
	require.NoError(t, err)
	require.NotContains(t, got, "EndpointConfigurations", "a template without endpoints removes them all")

	api.errs["DescribeCustomRoutingEndpointGroup"] = throttle
	requireFailure(t, update(groupProps(nil)), native.OutcomeRejected, false)
	delete(api.errs, "DescribeCustomRoutingEndpointGroup")
	requireFailure(t, update(groupProps(map[string]any{"EndpointConfigurations": endpoints("bad")})), native.OutcomeRejected, true)

	many := []string{}
	for i := range 2*endpointBatch + 1 {
		many = append(many, fmt.Sprintf("subnet-%017x", i))
	}
	require.Len(t, h.endpointCalls(t.Context(), arn, many, nil), 3, "endpoints are removed in batches of 20")
	require.Len(t, h.endpointCalls(t.Context(), arn, nil, many), 3, "endpoints are added in batches of 20")

	require.NoError(t, h.Delete(t.Context(), testRegion, arn))
	require.ErrorIs(t, update(groupProps(nil)), native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, arn), native.ErrNotFound)
}

func Test_CustomRoutingEndpointGroup_FindProgress(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingEndpointGroup(api)
	arn, err := h.Create(t.Context(), native.CreateRequest{Properties: groupProps(nil), ClientToken: "t"})
	require.NoError(t, err)
	_, err = h.Create(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointGroupRegion": "us-east-1", "EndpointConfigurations": nil}), ClientToken: "u"})
	require.NoError(t, err)

	found, err := h.Find(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointConfigurations": endpoints(testSubnet, "")}), FromRecord: true})
	require.NoError(t, err)
	require.Equal(t, arn, found, "Find reads the create's values leniently")
	found, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointConfigurations": endpoints(testSubnet, testOtherSubnet)})})
	require.NoError(t, err)
	require.Equal(t, arn, found, "a lost create may have added only some of its endpoints")

	found, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"DestinationConfigurations": destinations(80, 81, "TCP")})})
	require.NoError(t, err)
	require.Empty(t, found, "a group with other destinations was never the create's: AWS can't change them")
	found, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"DestinationConfigurations": destinations(80, 82, "UDP", "TCP")})})
	require.NoError(t, err)
	require.Empty(t, found)
	found, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"DestinationConfigurations": append(destinations(80, 81, "UDP", "TCP"), destinations(90, 91, "TCP")...)})})
	require.NoError(t, err)
	require.Empty(t, found)
	found, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointConfigurations": endpoints(testOtherSubnet)})})
	require.Empty(t, found, "a group with an endpoint the create doesn't list is never adopted")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict, "it may be the create's, with an endpoint added outside Radius, so it is a conflict: %v", err)
	require.Contains(t, failure.Message, testSubnet)
	found, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointGroupRegion": "eu-west-1"})})
	require.NoError(t, err)
	require.Empty(t, found)
	found, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"ListenerArn": missingListener})})
	require.NoError(t, err)
	require.Empty(t, found)
	found, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"ListenerArn": ""}), FromRecord: true})
	require.NoError(t, err)
	require.Empty(t, found, "AWS took no create without a listener")
	api.store.Put(endpointGroupType, arn+"0", with(api.store.Resource(endpointGroupType, arn), map[string]any{"EndpointGroupArn": arn + "0"}))
	_, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(nil)})
	require.ErrorContains(t, err, "can't tell which one")
	api.errs["ListCustomRoutingEndpointGroups"] = throttle
	_, err = h.Find(t.Context(), native.CreateRequest{Properties: groupProps(nil)})
	require.ErrorContains(t, err, "ThrottlingException")

	progress, err := h.Progress(t.Context(), testRegion, arn, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "IN_PROGRESS", Waiting: statusDeployed}, progress)
	progress, err = h.Progress(t.Context(), testRegion, arn, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, "deleted", progress.Waiting)
	api.errs["DescribeCustomRoutingEndpointGroup"] = throttle
	_, err = h.Progress(t.Context(), testRegion, arn, native.OperationCreate)
	require.ErrorContains(t, err, "ThrottlingException")
	_, err = h.Read(t.Context(), testRegion, arn)
	require.ErrorContains(t, err, "ThrottlingException")
}

func Test_EndpointGroupProperties(t *testing.T) {
	got := endpointGroupProperties(&types.CustomRoutingEndpointGroup{
		EndpointGroupArn: aws.String(testListenerArn + "/endpoint-group/0a"), EndpointGroupRegion: aws.String("us-west-2"),
		DestinationDescriptions: []types.CustomRoutingDestinationDescription{{FromPort: aws.Int32(80), ToPort: aws.Int32(81), Protocols: []types.Protocol{types.ProtocolUdp}}},
	}, testListenerArn)
	require.Equal(t, map[string]any{
		"EndpointGroupArn": testListenerArn + "/endpoint-group/0a", "ListenerArn": testListenerArn, "EndpointGroupRegion": "us-west-2",
		"DestinationConfigurations": []any{map[string]any{"FromPort": float64(80), "ToPort": float64(81), "Protocols": []any{"UDP"}}},
	}, got)
	from, ok := portOf(80)
	require.True(t, ok)
	require.Equal(t, int32(80), from)
	_, ok = portOf("80")
	require.False(t, ok)
	require.Equal(t, []portRange{{1, 2}, {1, 3}, {2, 2}}, sortRanges([]portRange{{2, 2}, {1, 3}, {1, 2}}))
}

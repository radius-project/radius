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
	"errors"
	"fmt"
	"slices"
	"strings"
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

	require.NoError(t, h.Delete(t.Context(), testRegion, arn))
	require.ErrorIs(t, update(groupProps(nil)), native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, arn), native.ErrNotFound)
}

func Test_CustomRoutingEndpointGroup_FindProgress(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingEndpointGroup(api)
	find := func(h *CustomRoutingEndpointGroup, properties map[string]any, token string) (string, error) {
		return h.Find(t.Context(), native.CreateRequest{Properties: properties, ClientToken: token, FromRecord: true})
	}
	arn, err := h.Create(t.Context(), native.CreateRequest{Properties: groupProps(nil), ClientToken: "t"})
	require.NoError(t, err)
	_, err = h.Create(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointGroupRegion": "us-east-1", "EndpointConfigurations": nil}), ClientToken: "u"})
	require.NoError(t, err)

	found, err := find(h, groupProps(nil), "t")
	require.NoError(t, err)
	require.Equal(t, arn, found, "AWS returns the create's group for its token")
	found, err = find(h, groupProps(map[string]any{"EndpointConfigurations": endpoints(testSubnet, "")}), "t")
	require.NoError(t, err)
	require.Equal(t, arn, found, "Find reads the create's values leniently")
	found, err = find(h, groupProps(map[string]any{"DestinationConfigurations": destinations(80, 81, "TCP", "", "UDP")}), "t")
	require.NoError(t, err)
	require.Equal(t, arn, found, "the create left out empty protocols, so the create sent again does too")
	found, err = find(h, groupProps(map[string]any{"DestinationConfigurations": destinations(80, 81, "", "")}), "t")
	require.NoError(t, err)
	require.Equal(t, arn, found, "a destination saved without protocols gets the group's, and the token shows the group is the create's")
	_, err = find(h, groupProps(map[string]any{"DestinationConfigurations": destinations(80, 81, "", "")}), "other")
	require.ErrorContains(t, err, codeGroupExists, "with another token, AWS refuses the create sent again")
	found, err = find(h, groupProps(map[string]any{"EndpointConfigurations": endpoints(testSubnet, testOtherSubnet)}), "t")
	require.NoError(t, err)
	require.Equal(t, arn, found, "a lost create may have added only some of its endpoints")

	creates := api.calls["CreateCustomRoutingEndpointGroup"]
	found, err = find(h, groupProps(nil), "other")
	require.Empty(t, found, "a group with the create's values that another writer made is never adopted")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict, "AWS refused the create sent again, so it is a conflict: %v", err)
	require.Contains(t, failure.Message, arn)
	require.Contains(t, failure.Message, codeGroupExists)
	require.True(t, failure.NotMadeByCreate, "AWS showed the create didn't make it, so a DELETE removes only the record")
	require.Equal(t, creates+1, api.calls["CreateCustomRoutingEndpointGroup"], "Find sent the create again")
	require.Len(t, api.store.List(endpointGroupType), 2, "AWS has no new group")

	found, err = find(h, groupProps(map[string]any{"DestinationConfigurations": destinations(80, 81, "TCP")}), "t")
	require.NoError(t, err)
	require.Empty(t, found, "a group with other destinations was never the create's: AWS can't change them")
	found, err = find(h, groupProps(map[string]any{"DestinationConfigurations": destinations(80, 82, "UDP", "TCP")}), "t")
	require.NoError(t, err)
	require.Empty(t, found)
	found, err = find(h, groupProps(map[string]any{"DestinationConfigurations": append(destinations(80, 81, "UDP", "TCP"), destinations(90, 91, "TCP")...)}), "t")
	require.NoError(t, err)
	require.Empty(t, found)
	found, err = find(h, groupProps(map[string]any{"EndpointConfigurations": endpoints(testOtherSubnet)}), "t")
	require.Empty(t, found, "a group with an endpoint the create doesn't list is never adopted")
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict, "it may be the create's, with an endpoint added outside Radius, so it is a conflict: %v", err)
	require.Contains(t, failure.Message, testSubnet)
	require.False(t, failure.NotMadeByCreate, "it may be the create's, so a DELETE keeps the record")
	require.Equal(t, creates+1, api.calls["CreateCustomRoutingEndpointGroup"], "only a group with the create's values gets the create sent again")
	found, err = find(h, groupProps(map[string]any{"EndpointGroupRegion": "eu-west-1"}), "t")
	require.NoError(t, err)
	require.Empty(t, found)
	found, err = find(h, groupProps(map[string]any{"ListenerArn": missingListener}), "t")
	require.NoError(t, err)
	require.Empty(t, found)
	found, err = find(h, groupProps(map[string]any{"ListenerArn": ""}), "t")
	require.NoError(t, err)
	require.Empty(t, found, "AWS took no create without a listener")

	api.errs["CreateCustomRoutingEndpointGroup"] = throttle
	_, err = find(h, groupProps(nil), "t")
	require.ErrorContains(t, err, "ThrottlingException", "a create sent again that fails otherwise leaves the outcome unknown")
	delete(api.errs, "CreateCustomRoutingEndpointGroup")

	other, err := h.Create(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointGroupRegion": "eu-west-1", "EndpointConfigurations": nil}), ClientToken: "v"})
	require.NoError(t, err)
	found, err = find(NewCustomRoutingEndpointGroup(&deletedAfterSearch{fake: api, typeName: endpointGroupType, arn: other}), groupProps(map[string]any{"EndpointGroupRegion": "eu-west-1", "EndpointConfigurations": nil}), "t")
	require.NoError(t, err)
	require.NotEqual(t, other, found, "AWS deleted the group Find found, so the create sent again made one")
	require.NotNil(t, api.store.Resource(endpointGroupType, found), "the create's group, which UCP manages under the record")
	found, err = find(NewCustomRoutingEndpointGroup(&deletedAfterSearch{fake: api, typeName: listenerType, arn: testListenerArn}), groupProps(nil), "t")
	require.NoError(t, err)
	require.Empty(t, found, "a deleted listener took its groups with it")
	seed(api.store)

	api.store.Put(endpointGroupType, arn+"0", with(api.store.Resource(endpointGroupType, arn), map[string]any{"EndpointGroupArn": arn + "0"}))
	_, err = find(h, groupProps(nil), "t")
	require.ErrorContains(t, err, "can't tell which one")
	api.errs["ListCustomRoutingEndpointGroups"] = throttle
	_, err = find(h, groupProps(nil), "t")
	require.ErrorContains(t, err, "ThrottlingException")
	delete(api.errs, "ListCustomRoutingEndpointGroups")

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

// errSkip makes endpointAnswers answer an add with success without sending it to the fake, errApplyLost makes it apply
// the call and lose AWS's answer, and errLost loses the call before it reaches the fake.
var (
	errSkip      = errors.New("skip")
	errApplyLost = errors.New("connection reset after AWS applied the call")
	errLost      = errors.New("connection reset before AWS got the call")
)

// endpointAnswers answers each add or remove of endpoints with the next of adds or removes: nil sends it to the fake,
// errSkip answers success without sending it, errApplyLost sends it and loses the answer, and any other error answers
// with that error. Once an answer is lost, reads of the group fail with readErr when it is set. It records the size of
// each batch.
type endpointAnswers struct {
	*fake
	adds, removes []error
	readErr       error
	lost          bool
	added         []int
	removed       []int
}

// answer removes the next answer from list and returns it, or nil when there is none.
func answer(list *[]error) error {
	if len(*list) == 0 {
		return nil
	}
	next := (*list)[0]
	*list = (*list)[1:]
	return next
}

func (e *endpointAnswers) AddCustomRoutingEndpoints(ctx context.Context, in *globalaccelerator.AddCustomRoutingEndpointsInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.AddCustomRoutingEndpointsOutput, error) {
	e.added = append(e.added, len(in.EndpointConfigurations))
	next := answer(&e.adds)
	switch next {
	case nil:
		return e.fake.AddCustomRoutingEndpoints(ctx, in, opts...)
	case errSkip:
		return &globalaccelerator.AddCustomRoutingEndpointsOutput{}, nil
	case errApplyLost:
		if _, err := e.fake.AddCustomRoutingEndpoints(ctx, in, opts...); err != nil {
			return nil, err
		}
	}
	e.lost = next == errApplyLost || next == errLost
	return nil, next
}

func (e *endpointAnswers) RemoveCustomRoutingEndpoints(ctx context.Context, in *globalaccelerator.RemoveCustomRoutingEndpointsInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.RemoveCustomRoutingEndpointsOutput, error) {
	e.removed = append(e.removed, len(in.EndpointIds))
	next := answer(&e.removes)
	switch next {
	case nil:
		return e.fake.RemoveCustomRoutingEndpoints(ctx, in, opts...)
	case errApplyLost:
		if _, err := e.fake.RemoveCustomRoutingEndpoints(ctx, in, opts...); err != nil {
			return nil, err
		}
	}
	return nil, next
}

func (e *endpointAnswers) DescribeCustomRoutingEndpointGroup(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingEndpointGroupInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingEndpointGroupOutput, error) {
	if e.lost && e.readErr != nil {
		return nil, e.readErr
	}
	return e.fake.DescribeCustomRoutingEndpointGroup(ctx, in, opts...)
}

// subnetIDs returns n subnet IDs in the form AWS assigns.
func subnetIDs(n int) []string {
	out := []string{}
	for i := range n {
		out = append(out, fmt.Sprintf("subnet-%017x", i+1))
	}
	return out
}

// storedEndpoints returns the subnets the fake's group has.
func storedEndpoints(api *fake, arn string) []string {
	return storedIDs(api.store.Resource(endpointGroupType, arn))
}

// Test_CustomRoutingEndpointGroup_AddsBeforeRemoves checks that an update that replaces an endpoint adds the new one
// first, so a subnet AWS refuses, or an add AWS throttles, leaves the old one in place.
func Test_CustomRoutingEndpointGroup_AddsBeforeRemoves(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingEndpointGroup(api)
	arn, err := h.Create(t.Context(), native.CreateRequest{Properties: groupProps(nil), ClientToken: "t"})
	require.NoError(t, err)
	update := func(subnets ...string) error {
		return h.Update(t.Context(), native.UpdateRequest{Identifier: arn, Desired: groupProps(map[string]any{"EndpointConfigurations": endpoints(subnets...)})})
	}

	require.Contains(t, requireFailure(t, update(testNoGatewaySubnet), native.OutcomeRejected, true), "internet gateway")
	require.Equal(t, []string{testSubnet}, storedEndpoints(api, arn), "AWS refused the new subnet, so the old one stays")
	require.Zero(t, api.calls["RemoveCustomRoutingEndpoints"])

	api.errs["AddCustomRoutingEndpoints"] = throttle
	var failure *native.Failure
	require.ErrorAs(t, update(testOtherSubnet), &failure)
	require.Equal(t, native.OutcomeRejected, failure.Outcome, failure.Message)
	require.True(t, failure.Throttled, "UCP answers 429")
	require.Equal(t, []string{testSubnet}, storedEndpoints(api, arn), "AWS throttled the add, so the old subnet stays")
	delete(api.errs, "AddCustomRoutingEndpoints")

	require.NoError(t, update(testOtherSubnet))
	require.Equal(t, []string{testOtherSubnet}, storedEndpoints(api, arn))

	api.errs["RemoveCustomRoutingEndpoints"] = apiFault(codeInvalid, "no")
	requireFailure(t, update(), native.OutcomeRejected, true)
	require.Equal(t, []string{testOtherSubnet}, storedEndpoints(api, arn), "a removal AWS refuses changes nothing")
}

// Test_CustomRoutingEndpointGroup_Batches checks that endpoints are added and removed in batches of 20, and that a
// batch that fails after another applied is partly applied, naming the subnets removed so far.
func Test_CustomRoutingEndpointGroup_Batches(t *testing.T) {
	api := newSeeded()
	arn, err := NewCustomRoutingEndpointGroup(api).Create(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointConfigurations": nil}), ClientToken: "t"})
	require.NoError(t, err)
	many := subnetIDs(endpointBatch + 1)

	answers := &endpointAnswers{fake: api, adds: []error{errSkip, apiFault(codeInvalid, "no")}}
	err = NewCustomRoutingEndpointGroup(answers).changeEndpoints(t.Context(), arn, nil, many, nil)
	requireFailure(t, err, native.OutcomePartial, true)
	require.Equal(t, []int{endpointBatch, 1}, answers.added)

	answers = &endpointAnswers{fake: api, removes: []error{nil, apiFault(codeInvalid, "no")}}
	api.store.Put(endpointGroupType, arn, with(api.store.Resource(endpointGroupType, arn), map[string]any{"EndpointConfigurations": endpoints(many...)}))
	message := requireFailure(t, NewCustomRoutingEndpointGroup(answers).changeEndpoints(t.Context(), arn, many, nil, many), native.OutcomePartial, true)
	require.Equal(t, []int{endpointBatch, 1}, answers.removed)
	require.Contains(t, message, "no longer has these subnets it had before the update: "+strings.Join(many[:endpointBatch], ", "))
}

// Test_CustomRoutingEndpointGroup_RemovesFirst checks an update that replaces an endpoint when the listener has too
// few free ports for the old and the new one at once: AWS answers the add with LimitExceededException, so the update
// removes the old one first, and adds it back when AWS doesn't add the new one.
func Test_CustomRoutingEndpointGroup_RemovesFirst(t *testing.T) {
	// Each subnet needs 16 addresses times 32 destination ports, 512 of the listener's 1000 ports, so the listener
	// has room for one at a time.
	props := groupProps(map[string]any{"DestinationConfigurations": destinations(80, 111, "TCP")})
	refuse := apiFault(codeInvalid, "The subnet does not exist")
	for name, tc := range map[string]struct {
		adds, removes []error
		readErr       error
		outcome       native.Outcome
		client        bool
		throttled     bool
		message       string
		want          []string
	}{
		"AWS adds the new subnet": {want: []string{testOtherSubnet}},
		"AWS refuses the new subnet": {
			adds: []error{nil, refuse}, outcome: native.OutcomePartial, client: true,
			message: "added back the subnets the endpoint group had before the update: " + testSubnet, want: []string{testSubnet},
		},
		"AWS throttles the new subnet": {
			adds: []error{nil, throttle}, outcome: native.OutcomePartial, throttled: true, message: "added back", want: []string{testSubnet},
		},
		"the answer is lost, and AWS added the new subnet": {adds: []error{nil, errApplyLost}, want: []string{testOtherSubnet}},
		"the answer is lost, and AWS didn't add the new subnet": {
			adds: []error{nil, errLost}, outcome: native.OutcomePartial, message: "added back", want: []string{testSubnet},
		},
		"the answer is lost, and reading the group fails": {
			adds: []error{nil, errLost}, readErr: throttle, outcome: native.OutcomePartial, throttled: true,
			message: "may no longer have these subnets it had before the update: " + testSubnet, want: []string{},
		},
		"AWS refuses the new subnet, and adding back the old one fails": {
			adds: []error{nil, refuse, throttle}, outcome: native.OutcomePartial, throttled: true,
			message: "no longer has " + testSubnet, want: []string{},
		},
		"AWS refuses removing the old subnet": {
			removes: []error{refuse}, outcome: native.OutcomeRejected, client: true,
			message: "so Radius removed the subnets the template drops first", want: []string{testSubnet},
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newSeeded()
			arn, err := NewCustomRoutingEndpointGroup(api).Create(t.Context(), native.CreateRequest{Properties: props, ClientToken: "t"})
			require.NoError(t, err)
			answers := &endpointAnswers{fake: api, adds: tc.adds, removes: tc.removes, readErr: tc.readErr}
			err = NewCustomRoutingEndpointGroup(answers).Update(t.Context(), native.UpdateRequest{Identifier: arn, Desired: with(props, map[string]any{"EndpointConfigurations": endpoints(testOtherSubnet)})})
			if tc.outcome == native.OutcomeUnknown {
				require.NoError(t, err)
			} else {
				var failure *native.Failure
				require.ErrorAs(t, err, &failure)
				require.Equal(t, tc.outcome, failure.Outcome, failure.Message)
				require.Equal(t, tc.client, failure.ClientError, failure.Message)
				require.Equal(t, tc.throttled, failure.Throttled, failure.Message)
				require.Contains(t, failure.Message, tc.message)
			}
			require.Equal(t, tc.want, storedEndpoints(api, arn))
		})
	}

	// A listener with no room for the template's endpoints and nothing to remove refuses them.
	api := newSeeded()
	h := NewCustomRoutingEndpointGroup(api)
	_, err := h.Create(t.Context(), native.CreateRequest{Properties: with(props, map[string]any{"EndpointConfigurations": endpoints(testSubnet, testOtherSubnet)}), ClientToken: "t"})
	require.Contains(t, requireFailure(t, err, native.OutcomePartial, true), codeLimitExceeded)

	// A removal AWS refuses after another removed subnets can't make room for the new one, so the update adds back
	// the removed ones.
	many := subnetIDs(endpointBatch + 1)
	arn, err := h.Create(t.Context(), native.CreateRequest{Properties: with(props, map[string]any{"EndpointGroupRegion": "us-east-1", "EndpointConfigurations": nil}), ClientToken: "u"})
	require.NoError(t, err)
	api.store.Put(endpointGroupType, arn, with(api.store.Resource(endpointGroupType, arn), map[string]any{"EndpointConfigurations": endpoints(many...)}))
	answers := &endpointAnswers{fake: api, adds: []error{nil, errSkip}, removes: []error{nil, refuse}}
	message := requireFailure(t, NewCustomRoutingEndpointGroup(answers).changeEndpoints(t.Context(), arn, many, []string{testSubnet}, many), native.OutcomePartial, true)
	require.Contains(t, message, "added back the subnets the endpoint group had before the update: "+strings.Join(many[:endpointBatch], ", "))
	require.True(t, slices.Equal([]int{1, endpointBatch}, answers.added), "the add AWS answered with LimitExceededException comes first, then the add back")
}

// Test_CustomRoutingEndpointGroup_ResumedSwap checks an update that replaces an endpoint when the listener has room
// for one at a time, so it removes the old one first, and whose first attempt stops after a call: the next attempt
// gets the state UpdateState saved before the first, so when AWS refuses the new subnet it adds back the old one, which
// the first attempt removed. An update an older UCP started has no state, and adds back nothing.
func Test_CustomRoutingEndpointGroup_ResumedSwap(t *testing.T) {
	props := groupProps(map[string]any{"DestinationConfigurations": destinations(80, 111, "TCP")})
	desired := with(props, map[string]any{"EndpointConfigurations": endpoints(testOtherSubnet)})
	refuse := apiFault(codeInvalid, "The subnet does not exist")
	// stopped is a first attempt that UCP stopped after it removed the old subnet, before it added the new one.
	stopped := func(t *testing.T, api *fake, arn string) {
		_, err := api.RemoveCustomRoutingEndpoints(t.Context(), &globalaccelerator.RemoveCustomRoutingEndpointsInput{EndpointGroupArn: aws.String(arn), EndpointIds: []string{testSubnet}})
		require.NoError(t, err)
	}
	// attempt is a first attempt whose calls get the answers.
	attempt := func(answers endpointAnswers) func(t *testing.T, api *fake, arn string) {
		return func(t *testing.T, api *fake, arn string) {
			answers.fake = api
			require.Error(t, NewCustomRoutingEndpointGroup(&answers).Update(t.Context(), native.UpdateRequest{Identifier: arn, Desired: desired}))
		}
	}
	for name, tc := range map[string]struct {
		first   func(t *testing.T, api *fake, arn string)
		noState bool
		adds    []error
		outcome native.Outcome
		client  bool
		want    []string
	}{
		"UCP stopped after the removal, and AWS refuses the new subnet": {
			first: stopped, adds: []error{refuse}, outcome: native.OutcomePartial, client: true, want: []string{testSubnet},
		},
		"UCP stopped after the removal, and AWS adds the new subnet": {
			first: stopped, want: []string{testOtherSubnet},
		},
		"an older UCP stopped after the removal, and AWS refuses the new subnet": {
			first: stopped, noState: true, adds: []error{refuse}, outcome: native.OutcomeRejected, client: true, want: []string{},
		},
		"the removal's answer was lost, and AWS refuses the new subnet": {
			first: attempt(endpointAnswers{removes: []error{errApplyLost}}), adds: []error{refuse}, outcome: native.OutcomePartial, client: true, want: []string{testSubnet},
		},
		"the add's answer was lost, and AWS had added the new subnet": {
			first: attempt(endpointAnswers{adds: []error{nil, errApplyLost}, readErr: throttle}), want: []string{testOtherSubnet},
		},
		"the add's answer was lost, AWS hadn't added the new subnet, and refuses it": {
			first: attempt(endpointAnswers{adds: []error{nil, errLost}, readErr: throttle}), adds: []error{refuse}, outcome: native.OutcomePartial, client: true, want: []string{testSubnet},
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newSeeded()
			h := NewCustomRoutingEndpointGroup(api)
			arn, err := h.Create(t.Context(), native.CreateRequest{Properties: props, ClientToken: "t"})
			require.NoError(t, err)
			state, err := h.UpdateState(t.Context(), testRegion, arn, desired)
			require.NoError(t, err)
			require.JSONEq(t, `{"EndpointIds":["`+testSubnet+`"]}`, state)
			if tc.noState {
				state = ""
			}
			tc.first(t, api, arn)
			require.NotContains(t, storedEndpoints(api, arn), testSubnet, "the first attempt removed the old subnet")

			answers := &endpointAnswers{fake: api, adds: tc.adds}
			err = NewCustomRoutingEndpointGroup(answers).Update(t.Context(), native.UpdateRequest{Identifier: arn, Desired: desired, State: state})
			if tc.outcome == native.OutcomeUnknown {
				require.NoError(t, err)
			} else {
				message := requireFailure(t, err, tc.outcome, tc.client)
				if tc.outcome == native.OutcomePartial {
					require.Contains(t, message, "added back the subnets the endpoint group had before the update: "+testSubnet)
				}
			}
			require.Equal(t, tc.want, storedEndpoints(api, arn))
		})
	}
}

func Test_CustomRoutingEndpointGroup_UpdateState(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingEndpointGroup(api)
	arn, err := h.Create(t.Context(), native.CreateRequest{Properties: groupProps(map[string]any{"EndpointConfigurations": nil}), ClientToken: "t"})
	require.NoError(t, err)
	state, err := h.UpdateState(t.Context(), testRegion, arn, nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"EndpointIds":[]}`, state, "a group without endpoints still has state, so it isn't taken for an older UCP's update")
	prior, ok := priorEndpoints(state)
	require.True(t, ok)
	require.Empty(t, prior)
	for _, bad := range []string{"", "{", "{}"} {
		_, ok := priorEndpoints(bad)
		require.False(t, ok, bad)
	}

	_, err = h.UpdateState(t.Context(), testRegion, "bad", nil)
	requireFailure(t, err, native.OutcomeRejected, true)
	api.errs["DescribeCustomRoutingEndpointGroup"] = throttle
	_, err = h.UpdateState(t.Context(), testRegion, arn, nil)
	requireFailure(t, err, native.OutcomeRejected, false)
	delete(api.errs, "DescribeCustomRoutingEndpointGroup")

	progress, err := h.UpdateProgress(t.Context(), testRegion, arn, state)
	require.NoError(t, err)
	require.Equal(t, statusDeployed, progress.Waiting)
}

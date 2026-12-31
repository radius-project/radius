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
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// portRanges returns ports, in pairs, as a PortRanges property.
func portRanges(ports ...int) []any {
	out := []any{}
	for i := 0; i+1 < len(ports); i += 2 {
		out = append(out, map[string]any{"FromPort": ports[i], "ToPort": ports[i+1]})
	}
	return out
}

// listenerProps returns a template for a listener of the seed's accelerator, with changes, where a nil value removes
// the property.
func listenerProps(changes map[string]any) map[string]any {
	return with(map[string]any{"AcceleratorArn": testAcceleratorArn, "PortRanges": portRanges(7000, 7099)}, changes)
}

func Test_Suite_CustomRoutingListener(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    listenerType,
		Schema:      readSchema(t, "aws-globalaccelerator-customroutinglistener.json"),
		Metadata:    readSchema(t, "aws-globalaccelerator-customroutinglistener.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			seedAccelerator(store)
			return NewCustomRoutingListener(newFake(store))
		},
		IdentifierProperty: "ListenerArn",
		Properties:         listenerProps(nil),
		Changed:            listenerProps(map[string]any{"PortRanges": portRanges(7000, 7099, 7200, 7299)}),
		CreateOnlyChange:   listenerProps(map[string]any{"AcceleratorArn": missingAccelerator}),
		InvalidUpdate:      []map[string]any{listenerProps(map[string]any{"PortRanges": portRanges(7000, 7050)})},
		Invalid: []map[string]any{
			listenerProps(map[string]any{"PortRanges": []any{}}),
			listenerProps(map[string]any{"PortRanges": nil}),
			listenerProps(map[string]any{"PortRanges": portRanges(1, 1, 3, 3, 5, 5, 7, 7, 9, 9, 11, 11, 13, 13, 15, 15, 17, 17, 19, 19, 21, 21)}),
			listenerProps(map[string]any{"PortRanges": portRanges(0, 10)}),
			listenerProps(map[string]any{"PortRanges": portRanges(65000, 65536)}),
			listenerProps(map[string]any{"PortRanges": portRanges(7001, 7000)}),
			listenerProps(map[string]any{"PortRanges": []any{map[string]any{"FromPort": 7000.5, "ToPort": 7001}}}),
			listenerProps(map[string]any{"PortRanges": []any{"7000-7001"}}),
			listenerProps(map[string]any{"AcceleratorArn": "accelerator"}),
			listenerProps(map[string]any{"AcceleratorArn": nil}),
		},
		EmptyRejected:  []string{"AcceleratorArn"},
		BusyOperations: []native.Operation{native.OperationDelete},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			group := store.List(listenerType)[0] + "/endpoint-group/0000000000aa"
			store.Put(endpointGroupType, group, map[string]any{"EndpointGroupArn": group})
			return func() { store.Remove(endpointGroupType, group) }
		},
		API: listenerAPI,
	})
}

func Test_CustomRoutingListener_BadIdentifier(t *testing.T) {
	h := NewCustomRoutingListener(newSeeded())
	for _, bad := range []string{"", testAcceleratorArn, testListenerArn + "/endpoint-group/0000"} {
		_, err := h.Read(t.Context(), testRegion, bad)
		requireFailure(t, err, native.OutcomeRejected, true)
		requireFailure(t, h.Delete(t.Context(), testRegion, bad), native.OutcomeRejected, true)
		requireFailure(t, h.Update(t.Context(), native.UpdateRequest{Identifier: bad, Desired: listenerProps(nil)}), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), testRegion, bad, native.OperationCreate)
		requireFailure(t, err, native.OutcomeRejected, true)
	}
	_, err := h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "can't be listed")
}

func Test_CustomRoutingListener_CreateUpdate(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingListener(api)
	_, err := h.Create(t.Context(), native.CreateRequest{Properties: listenerProps(map[string]any{"PortRanges": portRanges(5500, 6500)}), ClientToken: "t"})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), codeInvalidPortRange, "AWS rejects ranges that overlap another listener")
	_, err = NewCustomRoutingListener(&noListenerARN{fake: api}).Create(t.Context(), native.CreateRequest{Properties: listenerProps(nil), ClientToken: "t"})
	require.ErrorContains(t, err, "returned no ARN")

	update := func(ports ...int) error {
		return h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testListenerArn, Desired: listenerProps(map[string]any{"PortRanges": portRanges(ports...)})})
	}
	require.NoError(t, update(5000, 5999))
	require.Zero(t, api.calls["UpdateCustomRoutingListener"], "ranges AWS has are sent again by no call")
	require.Contains(t, requireFailure(t, update(5000, 5998), native.OutcomeRejected, true), "every port the listener has: 5000-5999.", "only widens")
	require.Zero(t, api.calls["UpdateCustomRoutingListener"], "a narrowing is never sent")
	require.NoError(t, update(5000, 5499, 5500, 6100))
	got, err := h.Read(t.Context(), testRegion, testListenerArn)
	require.NoError(t, err)
	require.Equal(t, rangeList([]portRange{{5000, 5499}, {5500, 6100}}), got["PortRanges"])

	api.errs["DescribeCustomRoutingListener"] = throttle
	requireFailure(t, update(5000, 7000), native.OutcomeRejected, false)
	delete(api.errs, "DescribeCustomRoutingListener")
	api.store.Remove(listenerType, testListenerArn)
	require.ErrorIs(t, update(5000, 7000), native.ErrNotFound)
	requireFailure(t, update(), native.OutcomeRejected, true)
}

// noListenerARN answers a create without the listener's ARN.
type noListenerARN struct {
	*fake
}

func (n *noListenerARN) CreateCustomRoutingListener(ctx context.Context, in *globalaccelerator.CreateCustomRoutingListenerInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.CreateCustomRoutingListenerOutput, error) {
	return &globalaccelerator.CreateCustomRoutingListenerOutput{Listener: &types.CustomRoutingListener{}}, nil
}

func Test_Covers(t *testing.T) {
	for _, tc := range []struct {
		want, have []portRange
		covers     bool
	}{
		{[]portRange{{1, 10}}, []portRange{{1, 10}}, true},
		{[]portRange{{1, 5}, {6, 10}}, []portRange{{1, 10}}, true},
		{[]portRange{{1, 5}, {7, 10}}, []portRange{{1, 10}}, false},
		{[]portRange{{1, 9}}, []portRange{{1, 10}}, false},
		{[]portRange{{2, 10}}, []portRange{{1, 10}}, false},
		{[]portRange{{1, 20}}, []portRange{{1, 5}, {10, 15}}, true},
	} {
		require.Equal(t, tc.covers, covers(tc.want, tc.have), "%v covers %v", tc.want, tc.have)
	}
}

func Test_CustomRoutingListener_Delete(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingListener(api)
	group := testListenerArn + "/endpoint-group/0000000000aa"
	api.store.Put(endpointGroupType, group, map[string]any{"EndpointGroupArn": group})
	require.Contains(t, requireNotReady(t, h.Delete(t.Context(), testRegion, testListenerArn)), "has endpoint groups")
	racing := &groupAfterList{fake: api, group: group}
	api.store.Remove(endpointGroupType, group)
	require.Contains(t, requireNotReady(t, NewCustomRoutingListener(racing).Delete(t.Context(), testRegion, testListenerArn)), codeEndpointGroupFound)
	api.store.Remove(endpointGroupType, group)

	api.errs["ListCustomRoutingEndpointGroups"] = throttle
	requireFailure(t, h.Delete(t.Context(), testRegion, testListenerArn), native.OutcomeRejected, false)
	delete(api.errs, "ListCustomRoutingEndpointGroups")
	progress, err := h.Progress(t.Context(), testRegion, testListenerArn, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, "deleted", progress.Waiting)
	require.NoError(t, h.Delete(t.Context(), testRegion, testListenerArn))
	_, err = h.Progress(t.Context(), testRegion, testListenerArn, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, testListenerArn), native.ErrNotFound)
}

// deletedAfterSearch removes the resource arn of typeName once a list returns, as when it is deleted between Find's search
// and the create it sends again.
type deletedAfterSearch struct {
	*fake
	typeName string
	arn      string
}

func (g *deletedAfterSearch) ListCustomRoutingListeners(ctx context.Context, in *globalaccelerator.ListCustomRoutingListenersInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingListenersOutput, error) {
	out, err := g.fake.ListCustomRoutingListeners(ctx, in, opts...)
	g.store.Remove(g.typeName, g.arn)
	return out, err
}

func (g *deletedAfterSearch) ListCustomRoutingEndpointGroups(ctx context.Context, in *globalaccelerator.ListCustomRoutingEndpointGroupsInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingEndpointGroupsOutput, error) {
	out, err := g.fake.ListCustomRoutingEndpointGroups(ctx, in, opts...)
	g.store.Remove(g.typeName, g.arn)
	return out, err
}

// groupAfterList adds an endpoint group to the listener once the list before the delete shows none.
type groupAfterList struct {
	*fake
	group string
}

func (g *groupAfterList) ListCustomRoutingEndpointGroups(ctx context.Context, in *globalaccelerator.ListCustomRoutingEndpointGroupsInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingEndpointGroupsOutput, error) {
	out, err := g.fake.ListCustomRoutingEndpointGroups(ctx, in, opts...)
	g.store.Put(endpointGroupType, g.group, map[string]any{"EndpointGroupArn": g.group})
	return out, err
}

func Test_CustomRoutingListener_FindProgress(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingListener(api)
	find := func(h *CustomRoutingListener, properties map[string]any, token string) (string, error) {
		return h.Find(t.Context(), native.CreateRequest{Properties: properties, ClientToken: token, FromRecord: true})
	}
	arn, err := h.Create(t.Context(), native.CreateRequest{Properties: listenerProps(nil), ClientToken: "t"})
	require.NoError(t, err)
	found, err := find(h, listenerProps(nil), "t")
	require.NoError(t, err)
	require.Equal(t, arn, found, "AWS returns the create's listener for its token")

	creates := api.calls["CreateCustomRoutingListener"]
	found, err = find(h, listenerProps(map[string]any{"PortRanges": portRanges(5000, 5999)}), "t")
	require.Empty(t, found, "a listener with the create's values that another writer made is never adopted")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict, "AWS refused the create sent again, so it is a conflict: %v", err)
	require.Contains(t, failure.Message, testListenerArn)
	require.Contains(t, failure.Message, codeInvalidPortRange)
	require.True(t, failure.NotMadeByCreate, "AWS showed the create didn't make it, so a DELETE removes only the record")
	require.Equal(t, creates+1, api.calls["CreateCustomRoutingListener"], "Find sent the create again")
	require.Len(t, api.store.List(listenerType), 2, "AWS has no new listener")

	found, err = find(h, listenerProps(map[string]any{"PortRanges": portRanges(7200, 7210)}), "t")
	require.NoError(t, err)
	require.Empty(t, found, "a listener whose ranges don't include the create's isn't the create's")
	found, err = find(h, listenerProps(map[string]any{"PortRanges": portRanges(5000, 5498, 5500, 5998)}), "t")
	require.Empty(t, found, "a listener whose ranges include the create's but aren't the same is never adopted")
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict, "it may be the create's, widened outside Radius, so it is a conflict: %v", err)
	require.Contains(t, failure.Message, testListenerArn)
	require.Contains(t, failure.Message, "port ranges 5000-5999 include the create's 5000-5498, 5500-5998 but")
	require.False(t, failure.NotMadeByCreate, "it may be the create's, so a DELETE keeps the record")
	require.Equal(t, creates+1, api.calls["CreateCustomRoutingListener"], "only a listener with the create's ranges gets the create sent again")
	found, err = find(h, listenerProps(map[string]any{"AcceleratorArn": missingAccelerator}), "t")
	require.NoError(t, err)
	require.Empty(t, found)
	found, err = find(h, listenerProps(map[string]any{"AcceleratorArn": ""}), "t")
	require.NoError(t, err)
	require.Empty(t, found, "AWS took no create without an accelerator")

	api.errs["CreateCustomRoutingListener"] = throttle
	_, err = find(h, listenerProps(nil), "t")
	require.ErrorContains(t, err, "ThrottlingException", "a create sent again that fails otherwise leaves the outcome unknown")
	delete(api.errs, "CreateCustomRoutingListener")

	found, err = find(NewCustomRoutingListener(&deletedAfterSearch{fake: api, typeName: listenerType, arn: testListenerArn}), listenerProps(map[string]any{"PortRanges": portRanges(5000, 5999)}), "t")
	require.NoError(t, err)
	require.NotEqual(t, testListenerArn, found, "AWS deleted the listener Find found, so the create sent again made one")
	require.NotNil(t, api.store.Resource(listenerType, found), "the create's listener, which UCP manages under the record")

	api.store.Put(listenerType, arn+"x", api.store.Resource(listenerType, arn))
	_, err = find(h, listenerProps(nil), "t")
	require.ErrorContains(t, err, "can't tell which one")
	api.store.Remove(listenerType, arn+"x")
	found, err = find(NewCustomRoutingListener(&deletedAfterSearch{fake: api, typeName: acceleratorType, arn: testAcceleratorArn}), listenerProps(nil), "t")
	require.NoError(t, err)
	require.Empty(t, found, "a deleted accelerator took its listeners with it")
	seedAccelerator(api.store)
	api.errs["ListCustomRoutingListeners"] = throttle
	_, err = find(h, listenerProps(nil), "t")
	require.ErrorContains(t, err, "ThrottlingException")

	api.changed(testAcceleratorArn)
	progress, err := h.Progress(t.Context(), testRegion, arn, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "IN_PROGRESS", Waiting: statusDeployed}, progress, "a change is done once the accelerator is deployed")
	api.store.Remove(acceleratorType, testAcceleratorArn)
	_, err = h.Progress(t.Context(), testRegion, arn, native.OperationUpdate)
	require.ErrorIs(t, err, native.ErrNotFound)
}

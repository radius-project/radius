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
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// subnetProps returns the template of a /24 subnet of subnetTestNetwork in us-west-2a, with changes, where a nil
// value removes the property.
func subnetProps(changes map[string]any) map[string]any {
	return with(map[string]any{
		"SecondaryNetworkId": subnetTestNetwork,
		"Ipv4CidrBlock":      "172.31.1.0/24",
		"AvailabilityZone":   "us-west-2a",
		"Tags":               tags("team", "a"),
	}, changes)
}

// newSubnetHandler returns a handler with a fake API that has the fake's secondary networks.
func newSubnetHandler() (*SecondarySubnet, *subnetFake) {
	store := awsfake.NewCloudControl()
	addNetworks(store)
	api := newSubnetFake(store)
	return NewSecondarySubnet(api), api
}

func Test_Suite_SecondarySubnet(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    secondarySubnetType,
		Schema:      handWrittenSchema(t, "aws-ec2-secondarysubnet.json"),
		Metadata:    handWrittenSchema(t, "aws-ec2-secondarysubnet.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addNetworks(store)
			return NewSecondarySubnet(newSubnetFake(store))
		},
		IdentifierProperty: "SecondarySubnetId",
		Properties:         subnetProps(nil),
		Changed:            subnetProps(map[string]any{"Tags": tags("team", "b")}),
		Removable:          "Tags",
		CreateOnlyChange:   subnetProps(map[string]any{"Ipv4CidrBlock": "172.31.2.0/24"}),
		MultiCall:          subnetProps(map[string]any{"Tags": tags("owner", "b")}),
		Calls:              2,
		FailCall: nativetest.FailCall(2, func(h native.Handler) *nativetest.Failer {
			return &h.(*SecondarySubnet).api.(*subnetFake).failer
		}),
		Invalid: []map[string]any{
			subnetProps(map[string]any{"Ipv4CidrBlock": "172.31.1.0/29"}),
			subnetProps(map[string]any{"Ipv4CidrBlock": "172.0.0.0/11"}),
			subnetProps(map[string]any{"Ipv4CidrBlock": "172.31.1.1/24"}),
			subnetProps(map[string]any{"Ipv4CidrBlock": "2001:db8::/64"}),
			subnetProps(map[string]any{"Ipv4CidrBlock": nil}),
			subnetProps(map[string]any{"AvailabilityZoneId": "usw2-az2"}),
			subnetProps(map[string]any{"AvailabilityZone": nil}),
			subnetProps(map[string]any{"SecondaryNetworkId": "vpc-0123456789abcdef0"}),
			subnetProps(map[string]any{"SecondaryNetworkId": nil}),
		},
		EmptyRejected: []string{"SecondaryNetworkId", "Ipv4CidrBlock", "AvailabilityZone"},
		API:           secondarySubnetAPI,
	})
}

// Test_SecondarySubnet_Create checks that a create sent again with the same client token returns the first subnet, and
// that AWS's answer to one with other values is a 400 that says what to do.
func Test_SecondarySubnet_Create(t *testing.T) {
	h, api := newSubnetHandler()
	ctx := t.Context()
	id, err := h.Create(ctx, createRequest(subnetProps(nil)))
	require.NoError(t, err)
	again, err := h.Create(ctx, createRequest(subnetProps(nil)))
	require.NoError(t, err)
	require.Equal(t, id, again)
	require.Equal(t, 1, api.store.Count(secondarySubnetType))

	_, err = h.Create(ctx, createRequest(subnetProps(map[string]any{"Tags": tags("team", "b")})))
	require.Contains(t, requireMainFailure(t, err, native.OutcomeRejected, true), "Deploy the template the earlier create had")

	// A DELETE sends the lost create again with the values UCP saved, which it doesn't check again.
	request := createRequest(map[string]any{"SecondaryNetworkId": subnetTestNetwork, "Ipv4CidrBlock": "172.31.1.0/24", "AvailabilityZone": "us-west-2a", "Tags": tags("team", "a")})
	request.FromRecord = true
	again, err = h.Create(ctx, request)
	require.NoError(t, err)
	require.Equal(t, id, again)

	request = createRequest(subnetProps(map[string]any{"AvailabilityZone": nil, "AvailabilityZoneId": "usw2-az1", "Ipv4CidrBlock": "172.31.2.0/24"}))
	request.ClientToken = "22222222-2222-3333-4444-555555555555"
	_, err = h.Create(ctx, request)
	require.NoError(t, err, "a template can name the Availability Zone by its ID")

	api.errs["CreateSecondarySubnet"] = fault("InvalidSecondaryNetworkId.NotFound")
	_, err = h.Create(ctx, createRequest(subnetProps(map[string]any{"Ipv4CidrBlock": "172.31.3.0/24"})))
	require.ErrorContains(t, err, "InvalidSecondaryNetworkId.NotFound")
	delete(api.errs, "CreateSecondarySubnet")

	_, err = NewSecondarySubnet(&noSubnet{api}).Create(ctx, createRequest(subnetProps(map[string]any{"Ipv4CidrBlock": "172.31.4.0/24"})))
	require.ErrorContains(t, err, "returned no secondary subnet ID")
}

// noSubnet answers a create without the subnet.
type noSubnet struct {
	*subnetFake
}

func (n *noSubnet) CreateSecondarySubnet(ctx context.Context, in *awsec2.CreateSecondarySubnetInput, opts ...func(*awsec2.Options)) (*awsec2.CreateSecondarySubnetOutput, error) {
	return &awsec2.CreateSecondarySubnetOutput{}, nil
}

// Test_SecondarySubnet_Lifecycle checks the progress and reads of a subnet through its create, a change of tags, and
// its delete, including AWS's states between.
func Test_SecondarySubnet_Lifecycle(t *testing.T) {
	h, api := newSubnetHandler()
	ctx := t.Context()
	id, err := h.Create(ctx, createRequest(subnetProps(nil)))
	require.NoError(t, err)
	require.Equal(t, secondarySubnetCreating(id), h.Delete(ctx, testRegion, id), "AWS is still creating it")
	progress, err := h.Progress(ctx, testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	properties, err := h.Read(ctx, testRegion, id)
	require.NoError(t, err)
	require.Equal(t, with(subnetProps(nil), map[string]any{
		"SecondarySubnetId": id, "SecondarySubnetArn": "arn:aws:ec2:us-west-2:123456789012:secondary-subnet/" + id,
		"SecondaryNetworkType": "rdma", "OwnerId": "123456789012", "AvailabilityZoneId": "usw2-az2",
	}), properties)

	require.NoError(t, h.Update(ctx, updateRequest(t, id, properties, subnetProps(map[string]any{"Tags": nil}))))
	progress, err = h.Progress(ctx, testRegion, id, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	properties, err = h.Read(ctx, testRegion, id)
	require.NoError(t, err)
	require.NotContains(t, properties, "Tags")
	require.NoError(t, h.Update(ctx, updateRequest(t, id, properties, properties)), "no change makes no call")
	require.Equal(t, 1, api.calls["DeleteTags"])
	require.Zero(t, api.calls["CreateTags"])

	require.NoError(t, h.Delete(ctx, testRegion, id))
	require.NoError(t, h.Delete(ctx, testRegion, id), "AWS is already deleting it")
	require.Equal(t, 1, api.calls["DeleteSecondarySubnet"])
	_, err = h.Read(ctx, testRegion, id)
	require.ErrorIs(t, err, native.ErrNotFound, "a delete-complete subnet is gone")
	resources, err := h.List(ctx, testRegion)
	require.NoError(t, err)
	require.Empty(t, resources)
	require.ErrorIs(t, h.Delete(ctx, testRegion, id), native.ErrNotFound)
	_, err = h.Progress(ctx, testRegion, id, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
}

// Test_SecondarySubnet_States checks what the progress of each operation is for AWS's states.
func Test_SecondarySubnet_States(t *testing.T) {
	h, api := newSubnetHandler()
	ctx := t.Context()
	id, err := h.Create(ctx, createRequest(subnetProps(nil)))
	require.NoError(t, err)
	for state, want := range map[types.SecondarySubnetState]struct {
		op      native.Operation
		failure string
	}{
		types.SecondarySubnetStateCreateFailed:     {native.OperationCreate, `AWS reports the resource as "create-failed": no capacity`},
		types.SecondarySubnetStateDeleteInProgress: {native.OperationCreate, `AWS reports the resource as "delete-in-progress": no capacity`},
		types.SecondarySubnetStateDeleteFailed:     {native.OperationDelete, "AWS failed to delete the secondary subnet: no capacity"},
		types.SecondarySubnetStateCreateComplete:   {native.OperationDelete, ""},
	} {
		s, _ := api.stored(id)
		s["State"], s["reads"] = string(state), 0
		api.store.Put(secondarySubnetType, id, s)
		api.store.Put(secondarySubnetType, id, with(s, map[string]any{"StateReason": "no capacity"}))
		progress, err := (&withReason{api}).progress(ctx, h, id, want.op)
		require.NoError(t, err)
		if want.failure == "" {
			require.Equal(t, native.Progress{State: string(state), Waiting: "delete-complete"}, progress)
			continue
		}
		require.True(t, progress.Done)
		require.Equal(t, want.failure, progress.Failure.Message)
	}
}

// withReason reports the subnet's StateReason from the store, which the fake leaves out.
type withReason struct {
	*subnetFake
}

func (w *withReason) DescribeSecondarySubnets(ctx context.Context, in *awsec2.DescribeSecondarySubnetsInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeSecondarySubnetsOutput, error) {
	out, err := w.subnetFake.DescribeSecondarySubnets(ctx, in, opts...)
	for i := range out.SecondarySubnets {
		s, _ := w.stored(aws.ToString(out.SecondarySubnets[i].SecondarySubnetId))
		out.SecondarySubnets[i].StateReason = aws.String(awsapi.String(s, "StateReason"))
	}
	return out, err
}

func (w *withReason) progress(ctx context.Context, h *SecondarySubnet, id string, op native.Operation) (native.Progress, error) {
	return NewSecondarySubnet(w).Progress(ctx, testRegion, id, op)
}

// Test_SecondarySubnet_DeleteRace checks a delete whose subnet changed state between the read and the call.
func Test_SecondarySubnet_DeleteRace(t *testing.T) {
	ctx := t.Context()
	for name, tc := range map[string]struct {
		after func(api *subnetFake, id string)
		check func(t *testing.T, err error)
	}{
		"deleted outside Radius meanwhile": {
			after: func(api *subnetFake, id string) {
				s, _ := api.stored(id)
				s["State"], s["reads"] = string(types.SecondarySubnetStateDeleteInProgress), 0
				api.store.Put(secondarySubnetType, id, s)
			},
			check: func(t *testing.T, err error) { require.NoError(t, err) },
		},
		"gone meanwhile": {
			after: func(api *subnetFake, id string) { api.store.Remove(secondarySubnetType, id) },
			check: func(t *testing.T, err error) { require.ErrorIs(t, err, native.ErrNotFound) },
		},
		"still busy": {
			after: func(api *subnetFake, id string) {},
			check: func(t *testing.T, err error) { require.ErrorContains(t, err, secondarySubnetBusy) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, api := newSubnetHandler()
			id, err := h.Create(ctx, createRequest(subnetProps(nil)))
			require.NoError(t, err)
			_, err = h.Read(ctx, testRegion, id)
			require.NoError(t, err)
			_, err = h.Read(ctx, testRegion, id)
			require.NoError(t, err)
			api.errs["DeleteSecondarySubnet"] = fault(secondarySubnetBusy)
			h.api = &afterDelete{subnetFake: api, after: func() { tc.after(api, id) }}
			tc.check(t, h.Delete(ctx, testRegion, id))
		})
	}

	h, api := newSubnetHandler()
	api.errs["DescribeSecondarySubnets"] = fault("RequestLimitExceeded")
	require.Equal(t, native.OutcomeRejected, requireMainFailureOutcome(t, h.Delete(ctx, testRegion, "ss-0123456789abcdef0")))
	_, err := h.List(ctx, testRegion)
	require.ErrorContains(t, err, "RequestLimitExceeded")
}

// afterDelete runs after when the delete call returns.
type afterDelete struct {
	*subnetFake
	after func()
}

func (a *afterDelete) DeleteSecondarySubnet(ctx context.Context, in *awsec2.DeleteSecondarySubnetInput, opts ...func(*awsec2.Options)) (*awsec2.DeleteSecondarySubnetOutput, error) {
	out, err := a.subnetFake.DeleteSecondarySubnet(ctx, in, opts...)
	a.after()
	return out, err
}

// Test_SecondarySubnet_Checks checks values the handler rejects before any AWS call, and a read of a subnet AWS
// reports without some fields.
func Test_SecondarySubnet_Checks(t *testing.T) {
	h, api := newSubnetHandler()
	ctx := t.Context()
	_, err := h.Create(ctx, createRequest(subnetProps(map[string]any{"Ipv4CidrBlock": "172.31.1.0/30"})))
	require.Contains(t, requireMainFailure(t, err, native.OutcomeRejected, true), "from /12 to /28")
	many := []any{}
	for i := range secondarySubnetTagLimit + 1 {
		many = append(many, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
	}
	err = h.Update(ctx, updateRequest(t, "ss-0123456789abcdef0", subnetProps(nil), subnetProps(map[string]any{"Tags": many})))
	require.Contains(t, requireMainFailure(t, err, native.OutcomeRejected, true), "Tags can have at most 50")
	require.Zero(t, api.calls["CreateSecondarySubnet"]+api.calls["CreateTags"])

	api.store.Put(secondarySubnetType, "ss-0123456789abcdef0", map[string]any{"SecondaryNetworkId": subnetTestNetwork, "Ipv4CidrBlock": "172.31.9.0/24"})
	properties, err := h.Read(ctx, testRegion, "ss-0123456789abcdef0")
	require.NoError(t, err)
	require.Equal(t, map[string]any{"SecondarySubnetId": "ss-0123456789abcdef0", "SecondaryNetworkId": subnetTestNetwork, "Ipv4CidrBlock": "172.31.9.0/24"}, properties)
}

// Test_SecondarySubnet_ReservedTagKey checks that an update that replaces a tag with one AWS won't take is rejected
// before any AWS call, so the tag it replaces stays.
func Test_SecondarySubnet_ReservedTagKey(t *testing.T) {
	h, api := newSubnetHandler()
	ctx := t.Context()
	id, err := h.Create(ctx, createRequest(subnetProps(nil)))
	require.NoError(t, err)
	properties, err := h.Read(ctx, testRegion, id)
	require.NoError(t, err)
	for _, tags := range [][]any{
		tags("aws:team", "a"),
		tags("AWS:team", "a"),
		tags("", "a"),
		tags(strings.Repeat("k", 129), "a"),
		tags("team", strings.Repeat("v", 257)),
		{map[string]any{"Key": "team"}},
	} {
		err := h.Update(ctx, updateRequest(t, id, properties, subnetProps(map[string]any{"Tags": tags})))
		_ = requireMainFailure(t, err, native.OutcomeRejected, true)
		_, err = h.Create(ctx, createRequest(subnetProps(map[string]any{"Tags": tags})))
		_ = requireMainFailure(t, err, native.OutcomeRejected, true)
	}
	require.Zero(t, api.calls["DeleteTags"]+api.calls["CreateTags"])
	require.Equal(t, 1, api.calls["CreateSecondarySubnet"])
	require.Equal(t, map[string]string{"team": "a"}, api.tagsOfSubnet(id), "the subnet keeps its tag")
	require.NoError(t, h.Update(ctx, updateRequest(t, id, properties, subnetProps(map[string]any{"Tags": tags(strings.Repeat("k", 128), strings.Repeat("v", 256))}))))
}

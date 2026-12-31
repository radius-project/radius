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
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The endpoint group recordings need a listener of a custom routing accelerator with no endpoint group in us-west-2,
// RADIUS_REC_LISTENER_ARN, with 32 to 63 ports, and two subnets of 16 addresses in us-west-2 whose VPC has an
// internet gateway, RADIUS_REC_SUBNET and RADIUS_REC_SUBNET2. With two destination ports, each subnet needs 32
// listener ports, so the listener has room for one subnet at a time.

// Test_Replay_CustomRoutingEndpointGroup creates an endpoint group with one subnet, finds it by its listener and
// Region, replaces the subnet with the other one, and deletes the group, against AWS's responses. The listener has no
// room for both subnets, so AWS answers the add of the new subnet with LimitExceededException, and the update removes
// the old one first, then adds the new one. Find sends the create again with the create's client token, which AWS
// answers with the group. With another token, as for a group another writer made with the same values, AWS refuses
// the create with EndpointGroupAlreadyExistsException, so Find returns a conflict. That Find runs with the delete
// permissions, as for a DELETE of a lost create.
func Test_Replay_CustomRoutingEndpointGroup(t *testing.T) {
	s := awsreplay.New(t, "testdata/customroutingendpointgroup.json")
	h := NewCustomRoutingEndpointGroup(globalaccelerator.NewFromConfig(s.Config(t.Context())))
	properties := map[string]any{
		"ListenerArn":               s.Input("RADIUS_REC_LISTENER_ARN"),
		"EndpointGroupRegion":       apiRegion,
		"DestinationConfigurations": destinations(80, 81, "TCP", "UDP"),
		"EndpointConfigurations":    endpoints(s.Input("RADIUS_REC_SUBNET")),
	}
	update := map[string]any{
		"ListenerArn":               properties["ListenerArn"],
		"EndpointGroupRegion":       apiRegion,
		"DestinationConfigurations": properties["DestinationConfigurations"],
		"EndpointConfigurations":    endpoints(s.Input("RADIUS_REC_SUBNET2")),
	}
	recording{
		handler:    h,
		session:    s,
		properties: properties,
		update:     update,
		afterCreate: func(t *testing.T, identifier string, token string) {
			end := s.Scope(endpointGroupType, "create")
			found, err := h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: token, FromRecord: true})
			end()
			require.NoError(t, err)
			require.Equal(t, identifier, found, "Find finds the group by its listener and Region, and AWS returns it for the create's token")

			end = s.Scope(endpointGroupType, "delete")
			found, err = h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: uuid.NewString(), FromRecord: true})
			end()
			require.Empty(t, found, "a group another writer made is never adopted")
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.Conflict, "AWS refused the create sent again: %v", err)
			require.Contains(t, failure.Message, codeGroupExists)
		},
		created: func(t *testing.T, got map[string]any) { nativetest.RequireSubset(t, properties, got) },
		updated: func(t *testing.T, got map[string]any) {
			nativetest.RequireSubset(t, update, got)
			require.Equal(t, update["EndpointConfigurations"], got["EndpointConfigurations"], "the update replaced the subnet")
		},
	}.run(t)
}

// Test_Replay_CustomRoutingEndpointGroupRejected creates an endpoint group in a Region AWS doesn't have, which AWS
// rejects, so UCP answers 400 and drops the record, and deletes an endpoint group AWS doesn't have, which is not found.
func Test_Replay_CustomRoutingEndpointGroupRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/customroutingendpointgrouprejected.json")
	h := NewCustomRoutingEndpointGroup(globalaccelerator.NewFromConfig(s.Config(t.Context())))
	listener := s.Input("RADIUS_REC_LISTENER_ARN")
	end := s.Scope(endpointGroupType, "create")
	arn, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: uuid.NewString(), Properties: map[string]any{
		"ListenerArn":               listener,
		"EndpointGroupRegion":       "us-nowhere-1",
		"DestinationConfigurations": destinations(80, 81, "TCP"),
	}})
	end()
	require.Empty(t, arn, "AWS made nothing")
	requireRejected(t, err, codeInvalid)

	end = s.Scope(endpointGroupType, "delete")
	// AWS answers InvalidArgumentException for an ID it can't parse, such as 000000000000, and not found for this one.
	err = h.Delete(t.Context(), testRegion, listener+"/endpoint-group/000000000005")
	end()
	require.ErrorIs(t, err, native.ErrNotFound)
}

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

package networkmanager

import (
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a global network, RADIUS_REC_GLOBAL_NETWORK_ID, with a device, RADIUS_REC_DEVICE_ID. The
// lifecycle also needs a link associated with the device, RADIUS_REC_LINK_ID, and an available Connect peer,
// RADIUS_REC_CONNECT_PEER_ARN, whose transit gateway is registered with the global network. The rejected recording
// needs an available Connect peer, RADIUS_REC_UNREGISTERED_PEER_ARN, whose transit gateway isn't registered with it.

// Test_Replay_TransitGatewayConnectPeerAssociation associates a Connect peer with a device and a link, and
// disassociates it, against AWS's responses. AWS has no call that changes an association, and the handler rejects a
// removal of LinkId before any AWS call, so the update deploys the same template and only reads AWS.
func Test_Replay_TransitGatewayConnectPeerAssociation(t *testing.T) {
	s := awsreplay.New(t, "testdata/transitgatewayconnectpeerassociation.json")
	cfg := s.Config(t.Context())
	properties := map[string]any{
		"GlobalNetworkId":              s.Input("RADIUS_REC_GLOBAL_NETWORK_ID"),
		"TransitGatewayConnectPeerArn": s.Input("RADIUS_REC_CONNECT_PEER_ARN"),
		"DeviceId":                     s.Input("RADIUS_REC_DEVICE_ID"),
		"LinkId":                       s.Input("RADIUS_REC_LINK_ID"),
	}
	nativetest.Lifecycle{
		Handler:    NewTransitGatewayConnectPeerAssociation(networkmanager.NewFromConfig(cfg), ec2.NewFromConfig(cfg)),
		Session:    s,
		Properties: properties,
		Update:     properties,
		Poll:       5 * time.Second,
	}.Run(t)
}

// Test_Replay_TransitGatewayConnectPeerAssociationRejected sends creates Network Manager answers with
// ResourceNotFoundException, from a request in another Region than Network Manager's, then reads an association of a
// global network AWS doesn't have, and disassociates a Connect peer without an association. For a Connect peer EC2
// doesn't have either, AWS's answer stands. For an available Connect peer whose transit gateway has no registration
// with the global network, UCP answers 400 saying to register it. The read and the disassociation are not found.
func Test_Replay_TransitGatewayConnectPeerAssociationRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/transitgatewayconnectpeerassociationrejected.json")
	cfg := s.Config(t.Context())
	h := NewTransitGatewayConnectPeerAssociation(networkmanager.NewFromConfig(cfg), ec2.NewFromConfig(cfg))
	network, device, peer := s.Input("RADIUS_REC_GLOBAL_NETWORK_ID"), s.Input("RADIUS_REC_DEVICE_ID"), s.Input("RADIUS_REC_UNREGISTERED_PEER_ARN")
	missing := peer[:len(peer)-17] + "00000000000000000"
	create := func(arn string) (string, error) {
		end := s.Scope(peerAssocType, "create")
		defer end()
		return h.Create(t.Context(), native.CreateRequest{Region: "eu-west-1", Properties: map[string]any{
			"GlobalNetworkId":              network,
			"TransitGatewayConnectPeerArn": arn,
			"DeviceId":                     device,
		}})
	}

	id, err := create(missing)
	require.Empty(t, id, "AWS associated nothing")
	require.ErrorContains(t, err, notFoundCode)
	require.False(t, errors.As(err, new(*native.NotReady)), "EC2 doesn't have the Connect peer, so UCP doesn't wait for it")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.NotContains(t, failure.Message, "Register the transit gateway", "AWS's answer stands")

	id, err = create(peer)
	require.Empty(t, id, "AWS associated nothing")
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "has no registration with the global network")
	require.Contains(t, failure.Message, "Register the transit gateway with the global network")

	end := s.Scope(peerAssocType, "read")
	_, err = h.Read(t.Context(), awsreplay.Region, "global-network-00000000000000000|"+peer)
	end()
	require.ErrorIs(t, err, native.ErrNotFound)

	end = s.Scope(peerAssocType, "delete")
	err = h.Delete(t.Context(), awsreplay.Region, network+"|"+missing)
	end()
	require.ErrorIs(t, err, native.ErrNotFound)
}

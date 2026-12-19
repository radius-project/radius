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
	"testing"
	"time"

	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need an rdma secondary network with the CIDR block 172.31.0.0/16, RADIUS_REC_SECONDARY_NETWORK.

// Test_Replay_SecondarySubnet creates a tagged secondary subnet, removes its tags, and deletes it, against AWS's
// responses.
func Test_Replay_SecondarySubnet(t *testing.T) {
	s := awsreplay.New(t, "testdata/secondarysubnet.json")
	network := s.Input("RADIUS_REC_SECONDARY_NETWORK")
	properties := map[string]any{
		"SecondaryNetworkId": network,
		"Ipv4CidrBlock":      "172.31.10.0/24",
		"AvailabilityZoneId": "usw2-az1",
		"Tags":               tags("radius-rec", "13670c", "radius-rec-type", "SecondarySubnet"),
	}
	updated := with(properties, map[string]any{"Tags": nil})
	nativetest.Lifecycle{
		Handler:    NewSecondarySubnet(awsec2.NewFromConfig(s.Config(t.Context()))),
		Session:    s,
		Properties: properties,
		// AWS fills in the Availability Zone's name.
		Want:        with(properties, map[string]any{"AvailabilityZone": "us-west-2b"}),
		Update:      updated,
		WantUpdated: updated,
		Poll:        2 * time.Second,
	}.Run(t)
}

// Test_Replay_SecondarySubnetRejected creates a subnet whose CIDR block is outside the secondary network, and deletes
// a subnet AWS doesn't have. AWS answers the create with InvalidSecondarySubnet.Range, so UCP answers 400 and drops
// the record, and the read before the delete with InvalidSecondarySubnetId.NotFound, which is not found, so a delete
// removes only the record.
func Test_Replay_SecondarySubnetRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/secondarysubnetrejected.json")
	h := NewSecondarySubnet(awsec2.NewFromConfig(s.Config(t.Context())))
	end := s.Scope(secondarySubnetType, "create")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, ClientToken: uuid.NewString(), Properties: map[string]any{
		"SecondaryNetworkId": s.Input("RADIUS_REC_SECONDARY_NETWORK"),
		"Ipv4CidrBlock":      "10.0.0.0/24",
		"AvailabilityZone":   "us-west-2a",
	}})
	end()
	require.Empty(t, id, "AWS created nothing")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "InvalidSecondarySubnet.Range")

	end = s.Scope(secondarySubnetType, "delete")
	require.ErrorIs(t, h.Delete(t.Context(), awsreplay.Region, "ss-0123456789abcdef0"), native.ErrNotFound)
	end()
}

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

	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a VPC of the recording account in us-west-2 and one in another Region, both with DNS hostnames
// and DNS resolution on, a VPC peering connection from the other Region's VPC pending acceptance,
// RADIUS_REC_PEERING_ID, and one the accepter rejected, RADIUS_REC_REJECTED_PEERING_ID. A connection between Regions
// stays provisioning for seconds after the accept, which the create waits for before it sets the accepter's options.

func newPeeringReplay(t *testing.T, s *awsreplay.Session) *AcceptedVPCPeeringConnection {
	cfg := s.Config(t.Context())
	h := NewAcceptedVPCPeeringConnection(awsec2.NewFromConfig(cfg), sts.NewFromConfig(cfg))
	h.pause = func(_ context.Context, d time.Duration) { s.Wait(d) }
	return h
}

// Test_Replay_AcceptedVPCPeeringConnection accepts a connection with the accepter's DNS option on, removes the option,
// and deletes the connection, against AWS's responses.
func Test_Replay_AcceptedVPCPeeringConnection(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedvpcpeeringconnection.json")
	id := s.Input("RADIUS_REC_PEERING_ID")
	nativetest.Lifecycle{
		Handler: newPeeringReplay(t, s),
		Session: s,
		Properties: map[string]any{
			"VpcPeeringConnectionId":           id,
			"AccepterPeeringConnectionOptions": map[string]any{"AllowDnsResolutionFromRemoteVpc": true},
		},
		Update:      map[string]any{"VpcPeeringConnectionId": id},
		WantUpdated: map[string]any{"VpcPeeringConnectionId": id, "AccepterPeeringConnectionOptions": map[string]any{"AllowDnsResolutionFromRemoteVpc": false}},
		Poll:        3 * time.Second,
	}.Run(t)
}

// Test_Replay_AcceptedVPCPeeringConnectionRejected accepts a connection the accepter rejected and one AWS doesn't
// have. AWS answers both, so the deploy fails with AWS's error and UCP keeps nothing, and reads neither as accepted.
func Test_Replay_AcceptedVPCPeeringConnectionRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedvpcpeeringconnectionrejected.json")
	h := newPeeringReplay(t, s)
	// A slice, not a map, so the calls run in the order the cassette recorded them.
	for _, tc := range []struct{ id, code string }{
		{s.Input("RADIUS_REC_REJECTED_PEERING_ID"), peeringState},
		{"pcx-0fedcba9876543210", peeringNotFound},
	} {
		id, code := tc.id, tc.code
		end := s.Scope(acceptedPeeringType, "create")
		created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"VpcPeeringConnectionId": id}})
		end()
		require.Empty(t, created, "AWS accepted nothing")
		require.ErrorContains(t, err, code)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)

		end = s.Scope(acceptedPeeringType, "read")
		_, err = h.Read(t.Context(), awsreplay.Region, id)
		end()
		require.ErrorIs(t, err, native.ErrNotFound)
	}
}

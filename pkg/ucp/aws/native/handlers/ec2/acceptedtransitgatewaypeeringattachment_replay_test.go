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
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need two transit gateways of the recording account in its Region with a peering between them pending
// acceptance, RADIUS_REC_TGW_PEERING_ID the ID of the accepter's side and RADIUS_REC_TGW_PEERING_REQUESTER_ID the ID of
// the requester's side, and the accepter's side of a peering the accepter rejected, RADIUS_REC_REJECTED_TGW_PEERING_ID.
// Record the rejected cassette first, while the peering is still pending acceptance.

func newTgwPeeringReplay(t *testing.T, s *awsreplay.Session) *AcceptedTransitGatewayPeeringAttachment {
	cfg := s.Config(t.Context())
	return NewAcceptedTransitGatewayPeeringAttachment(awsec2.NewFromConfig(cfg), sts.NewFromConfig(cfg))
}

// Test_Replay_AcceptedTransitGatewayPeeringAttachment accepts a peering and deletes it, against AWS's responses.
func Test_Replay_AcceptedTransitGatewayPeeringAttachment(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedtransitgatewaypeeringattachment.json")
	id := s.Input("RADIUS_REC_TGW_PEERING_ID")
	nativetest.Lifecycle{
		Handler:    newTgwPeeringReplay(t, s),
		Session:    s,
		Properties: map[string]any{"TransitGatewayAttachmentId": id},
		Poll:       15 * time.Second,
	}.Run(t)
}

// Test_Replay_AcceptedTransitGatewayPeeringAttachmentRejected accepts a peering the accepter rejected, the requester's
// side of a peering, and one AWS doesn't have. AWS answers each, so the deploy fails with AWS's error and UCP keeps
// nothing, and reads none as accepted.
func Test_Replay_AcceptedTransitGatewayPeeringAttachmentRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedtransitgatewaypeeringattachmentrejected.json")
	h := newTgwPeeringReplay(t, s)
	// A slice, not a map, so the calls run in the order the cassette recorded them.
	for _, tc := range []struct{ id, code string }{
		{s.Input("RADIUS_REC_REJECTED_TGW_PEERING_ID"), tgwAttachmentState},
		{s.Input("RADIUS_REC_TGW_PEERING_REQUESTER_ID"), tgwPeeringSource},
		{"tgw-attach-0fedcba9876543210", tgwAttachmentNotFound},
	} {
		id, code := tc.id, tc.code
		end := s.Scope(acceptedTgwPeeringType, "create")
		created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"TransitGatewayAttachmentId": id}})
		end()
		require.Empty(t, created, "AWS accepted nothing")
		require.ErrorContains(t, err, code)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)

		end = s.Scope(acceptedTgwPeeringType, "read")
		_, err = h.Read(t.Context(), awsreplay.Region, id)
		end()
		require.ErrorIs(t, err, native.ErrNotFound)
	}
}

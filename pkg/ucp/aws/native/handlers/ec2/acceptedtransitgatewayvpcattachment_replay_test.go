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

// The recordings need a transit gateway of the recording account that doesn't accept shared attachments itself,
// shared through RAM with a second account, RADIUS_REC_OTHER_ACCOUNT, and attachments of a VPC of that account to
// it: one pending acceptance, RADIUS_REC_TGW_VPC_ATTACHMENT_ID, and one the recording account rejected,
// RADIUS_REC_REJECTED_TGW_VPC_ATTACHMENT_ID.

func newTgwVpcReplay(t *testing.T, s *awsreplay.Session) *AcceptedTransitGatewayVpcAttachment {
	cfg := s.Config(t.Context())
	return NewAcceptedTransitGatewayVpcAttachment(awsec2.NewFromConfig(cfg), sts.NewFromConfig(cfg))
}

// Test_Replay_AcceptedTransitGatewayVpcAttachment accepts an attachment of another account's VPC and deletes it,
// against AWS's responses.
func Test_Replay_AcceptedTransitGatewayVpcAttachment(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedtransitgatewayvpcattachment.json")
	other := s.Input("RADIUS_REC_OTHER_ACCOUNT")
	s.ScrubAccount(other)
	id := s.Input("RADIUS_REC_TGW_VPC_ATTACHMENT_ID")
	nativetest.Lifecycle{
		Handler:    newTgwVpcReplay(t, s),
		Session:    s,
		Properties: map[string]any{"TransitGatewayAttachmentId": id},
		Want:       map[string]any{"TransitGatewayAttachmentId": id, "VpcOwnerId": other},
		Poll:       15 * time.Second,
	}.Run(t)
}

// Test_Replay_AcceptedTransitGatewayVpcAttachmentRejected accepts an attachment the account rejected and one AWS
// doesn't have. AWS answers both, so the deploy fails with AWS's error and UCP keeps nothing, and reads neither as
// accepted.
func Test_Replay_AcceptedTransitGatewayVpcAttachmentRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedtransitgatewayvpcattachmentrejected.json")
	s.ScrubAccount(s.Input("RADIUS_REC_OTHER_ACCOUNT"))
	h := newTgwVpcReplay(t, s)
	// A slice, not a map, so the calls run in the order the cassette recorded them.
	for _, tc := range []struct{ id, code string }{
		{s.Input("RADIUS_REC_REJECTED_TGW_VPC_ATTACHMENT_ID"), tgwAttachmentState},
		{"tgw-attach-0fedcba9876543210", tgwAttachmentNotFound},
	} {
		id, code := tc.id, tc.code
		end := s.Scope(acceptedTgwVpcType, "create")
		created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"TransitGatewayAttachmentId": id}})
		end()
		require.Empty(t, created, "AWS accepted nothing")
		require.ErrorContains(t, err, code)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)

		end = s.Scope(acceptedTgwVpcType, "read")
		_, err = h.Read(t.Context(), awsreplay.Region, id)
		end()
		require.ErrorIs(t, err, native.ErrNotFound)
	}
}

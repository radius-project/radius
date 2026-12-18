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
	"testing"
	"time"

	networkmanagersdk "github.com/aws/aws-sdk-go-v2/service/networkmanager"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a Cloud WAN core network of the recording account whose policy requires attachments to be
// accepted, a VPC attachment to it pending acceptance, RADIUS_REC_ATTACHMENT_ID, and one the core network owner
// rejected, RADIUS_REC_REJECTED_ATTACHMENT_ID.

func newAttachmentReplay(t *testing.T, s *awsreplay.Session) *AcceptedAttachment {
	cfg := s.Config(t.Context())
	return NewAcceptedAttachment(networkmanagersdk.NewFromConfig(cfg), sts.NewFromConfig(cfg))
}

// Test_Replay_AcceptedAttachment accepts an attachment, lists it, and deletes it, against AWS's responses. Nothing
// can change after the accept, so there is no update.
func Test_Replay_AcceptedAttachment(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedattachment.json")
	id := s.Input("RADIUS_REC_ATTACHMENT_ID")
	h := newAttachmentReplay(t, s)
	nativetest.Lifecycle{
		Handler:    h,
		Session:    s,
		Properties: map[string]any{"AttachmentId": id},
		Want:       map[string]any{"AttachmentId": id, "AttachmentType": "VPC", "EdgeLocation": awsreplay.Region},
		Between: func() {
			end := s.Scope(acceptedAttachmentType, "list")
			resources, err := h.List(t.Context(), awsreplay.Region)
			end()
			require.NoError(t, err)
			ids := []string{}
			for _, r := range resources {
				ids = append(ids, r.Identifier)
			}
			require.Contains(t, ids, id)
		},
		Poll: 20 * time.Second,
	}.Run(t)
}

// Test_Replay_AcceptedAttachmentRejected accepts an attachment the core network owner rejected and one AWS doesn't
// have. AWS answers both, so the deploy fails with AWS's error and UCP keeps nothing, and reads neither as accepted.
func Test_Replay_AcceptedAttachmentRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedattachmentrejected.json")
	h := newAttachmentReplay(t, s)
	// A slice, not a map, so the calls run in the order the cassette recorded them.
	for _, tc := range []struct{ id, code string }{
		{s.Input("RADIUS_REC_REJECTED_ATTACHMENT_ID"), attachmentInvalid},
		{"attachment-0fedcba9876543210", attachmentNotFound},
	} {
		id, code := tc.id, tc.code
		end := s.Scope(acceptedAttachmentType, "create")
		created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"AttachmentId": id}})
		end()
		require.Empty(t, created, "AWS accepted nothing")
		require.ErrorContains(t, err, code)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)

		end = s.Scope(acceptedAttachmentType, "read")
		_, err = h.Read(t.Context(), awsreplay.Region, id)
		end()
		require.ErrorIs(t, err, native.ErrNotFound)
	}
}

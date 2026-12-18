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

package networkfirewall

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	networkfirewallsdk "github.com/aws/aws-sdk-go-v2/service/networkfirewall"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a transit gateway of the recording account that doesn't accept shared attachments on its own,
// shared through RAM with a second account, RADIUS_REC_OTHER_ACCOUNT, and a firewall of that account attached to it,
// whose attachment is pending acceptance, RADIUS_REC_ATTACHMENT_ID. The rejected recording needs that attachment
// deleted, as the lifecycle recording leaves it.

func newAttachmentReplay(t *testing.T, s *awsreplay.Session) *AcceptedTransitGatewayAttachment {
	cfg := s.Config(t.Context())
	return NewAcceptedTransitGatewayAttachment(networkfirewallsdk.NewFromConfig(cfg), ec2.NewFromConfig(cfg), sts.NewFromConfig(cfg))
}

// lagging reads a create's progress again while EC2 may still describe the attachment as pending acceptance, as UCP
// does within the handler's CreateVisibility. EC2 described an attachment as pending acceptance for seconds after
// the accept in a run against real AWS, and nativetest.Lifecycle reads the progress once at once.
type lagging struct {
	*AcceptedTransitGatewayAttachment
	s *awsreplay.Session
}

func (l lagging) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	const every = 5 * time.Second
	for waited := time.Duration(0); ; waited += every {
		progress, err := l.AcceptedTransitGatewayAttachment.Progress(ctx, region, identifier, op)
		if op != native.OperationCreate || !errors.Is(err, native.ErrNotFound) || waited >= attachmentVisibility {
			return progress, err
		}
		l.s.Wait(every)
	}
}

// Test_Replay_AcceptedTransitGatewayAttachment accepts the attachment of a firewall in another account, lists it, and
// deletes it, against AWS's responses. Nothing can change after the accept, so there is no update.
func Test_Replay_AcceptedTransitGatewayAttachment(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedtransitgatewayattachment.json")
	other := s.Input("RADIUS_REC_OTHER_ACCOUNT")
	s.ScrubAccount(other)
	id := s.Input("RADIUS_REC_ATTACHMENT_ID")
	h := newAttachmentReplay(t, s)
	nativetest.Lifecycle{
		Handler:    lagging{AcceptedTransitGatewayAttachment: h, s: s},
		Session:    s,
		Properties: map[string]any{"TransitGatewayAttachmentId": id},
		Want:       map[string]any{"TransitGatewayAttachmentId": id, "ResourceOwnerId": other},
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

// Test_Replay_AcceptedTransitGatewayAttachmentRejected accepts an attachment that was deleted and one AWS doesn't
// have. AWS answers both, so the deploy fails with AWS's error and UCP keeps nothing, and reads neither as accepted.
func Test_Replay_AcceptedTransitGatewayAttachmentRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedtransitgatewayattachmentrejected.json")
	s.ScrubAccount(s.Input("RADIUS_REC_OTHER_ACCOUNT"))
	h := newAttachmentReplay(t, s)
	// A slice, not a map, so the calls run in the order the cassette recorded them. Network Firewall answers an
	// attachment it doesn't have with AccessDeniedException, which a recording's scope takes as a permission the schema
	// misses, so that accept runs with the recording identity's permissions. The accept of the deleted attachment
	// shows the schema's create permissions are enough.
	for _, tc := range []struct {
		id, code string
		scoped   bool
	}{
		{s.Input("RADIUS_REC_ATTACHMENT_ID"), firewallInvalid, true},
		{"tgw-attach-0fedcba9876543210", firewallDenied, false},
	} {
		id, code := tc.id, tc.code
		end := func() {}
		if tc.scoped {
			end = s.Scope(acceptedAttachmentType, "create")
		}
		created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"TransitGatewayAttachmentId": id}})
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

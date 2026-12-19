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

package ram

import (
	"errors"
	"testing"
	"time"

	awsram "github.com/aws/aws-sdk-go-v2/service/ram"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a second account, RADIUS_REC_OTHER_ACCOUNT, that shares resource shares with the recording
// account outside an organization: a share of a prefix list with a pending invitation, RADIUS_REC_SHARE_ARN, a share
// whose invitation the recording account rejected, RADIUS_REC_REJECTED_SHARE_ARN, and a share of a placement group,
// which an account can't leave, with a pending invitation, RADIUS_REC_FIXED_SHARE_ARN.

func newShareReplay(t *testing.T, s *awsreplay.Session) *AcceptedResourceShare {
	cfg := s.Config(t.Context())
	return NewAcceptedResourceShare(awsram.NewFromConfig(cfg), sts.NewFromConfig(cfg))
}

// Test_Replay_AcceptedResourceShare accepts a share, lists it, and leaves it, against AWS's responses.
func Test_Replay_AcceptedResourceShare(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedresourceshare.json")
	s.ScrubAccount(s.Input("RADIUS_REC_OTHER_ACCOUNT"))
	arn := s.Input("RADIUS_REC_SHARE_ARN")
	h := newShareReplay(t, s)
	nativetest.Lifecycle{
		Handler:    h,
		Session:    s,
		Properties: map[string]any{"ResourceShareArn": arn},
		Between: func() {
			end := s.Scope(acceptedShareType, "list")
			resources, err := h.List(t.Context(), awsreplay.Region)
			end()
			require.NoError(t, err)
			found := false
			for _, r := range resources {
				found = found || r.Identifier == arn
			}
			require.True(t, found, "AWS lists the share the account accepted")
		},
		Poll: 3 * time.Second,
	}.Run(t)
}

// Test_Replay_AcceptedResourceShareRejected accepts a share whose invitation the account rejected and one AWS doesn't
// have. AWS has no pending invitation for either, so the deploy fails, nothing is sent, and UCP keeps nothing, and AWS
// reads neither as accepted.
func Test_Replay_AcceptedResourceShareRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedresourcesharerejected.json")
	other := s.Input("RADIUS_REC_OTHER_ACCOUNT")
	s.ScrubAccount(other)
	h := newShareReplay(t, s)
	// A slice, not a map, so the calls run in the order the cassette recorded them.
	for _, tc := range []struct{ arn, want string }{
		{s.Input("RADIUS_REC_REJECTED_SHARE_ARN"), "latest invitation for this account is REJECTED"},
		{"arn:aws:ram:us-west-2:" + other + ":resource-share/01234567-89ab-cdef-0123-456789abcdef", "AWS has no invitation of the share"},
	} {
		end := s.Scope(acceptedShareType, "create")
		created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"ResourceShareArn": tc.arn}, ClientToken: "11111111-2222-3333-4444-555555555555"})
		end()
		require.Empty(t, created, "AWS accepted nothing")
		require.ErrorContains(t, err, tc.want)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)

		end = s.Scope(acceptedShareType, "read")
		_, err = h.Read(t.Context(), awsreplay.Region, tc.arn)
		end()
		require.ErrorIs(t, err, native.ErrNotFound)
	}
}

// Test_Replay_AcceptedResourceShareLeaveRefused accepts a share of a placement group, which AWS doesn't let an account
// leave, and deletes it. AWS refuses, so the delete fails with a client error that asks the share's owner to remove the
// account, and the account stays a member. The recording's owner removes the account afterwards.
func Test_Replay_AcceptedResourceShareLeaveRefused(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedresourceshareleaverefused.json")
	s.ScrubAccount(s.Input("RADIUS_REC_OTHER_ACCOUNT"))
	arn := s.Input("RADIUS_REC_FIXED_SHARE_ARN")
	h := newShareReplay(t, s)

	end := s.Scope(acceptedShareType, "create")
	created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"ResourceShareArn": arn}, ClientToken: uuid.NewString()})
	end()
	require.NoError(t, err)
	require.Equal(t, arn, created)
	// AWS lists the share for the account about a second after the accept (native.Options.CreateVisibility).
	done := false
	for range 15 {
		end = s.Scope(acceptedShareType, "create")
		progress, err := h.Progress(t.Context(), awsreplay.Region, arn, native.OperationCreate)
		end()
		if errors.Is(err, native.ErrNotFound) {
			s.Wait(2 * time.Second)
			continue
		}
		require.NoError(t, err)
		done = progress.Done
		break
	}
	require.True(t, done, "AWS lists the share the account accepted")

	end = s.Scope(acceptedShareType, "delete")
	err = h.Delete(t.Context(), awsreplay.Region, arn)
	end()
	require.ErrorContains(t, err, "owner must remove this account")
	require.ErrorContains(t, err, shareNotPermitted)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)

	end = s.Scope(acceptedShareType, "read")
	_, err = h.Read(t.Context(), awsreplay.Region, arn)
	end()
	require.NoError(t, err, "the account is still a member")
}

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

package licensemanager

import (
	"errors"
	"testing"
	"time"

	awslicensemanager "github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a second account, RADIUS_REC_OTHER_ACCOUNT, with a license whose home is us-west-2, and a grant
// of it to the recording account pending acceptance, RADIUS_REC_GRANT_ARN, and one the recording account rejected,
// RADIUS_REC_REJECTED_GRANT_ARN. Both accounts need License Manager's service-linked role.

func newGrantReplay(t *testing.T, s *awsreplay.Session) *AcceptedGrant {
	cfg := s.Config(t.Context())
	return NewAcceptedGrant(awslicensemanager.NewFromConfig(cfg), sts.NewFromConfig(cfg))
}

// Test_Replay_AcceptedGrant accepts and activates a grant, disables it, removes Status, which activates it again, and
// rejects it, against AWS's responses.
func Test_Replay_AcceptedGrant(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedgrant.json")
	s.ScrubAccount(s.Input("RADIUS_REC_OTHER_ACCOUNT"))
	arn := s.Input("RADIUS_REC_GRANT_ARN")
	h := newGrantReplay(t, s)
	// SkipDelete turns off Lifecycle's cleanup, so a recording that fails after the accept rejects the grant here.
	rejected := false
	if s.Recording() {
		t.Cleanup(func() {
			if rejected {
				return
			}
			ctx, cancel := awsreplay.CleanupContext(t)
			defer cancel()
			if err := h.Delete(ctx, awsreplay.Region, arn); err != nil && !errors.Is(err, native.ErrNotFound) {
				t.Errorf("failed to reject %s after the recording failed, so reject it in AWS: %v", arn, err)
			}
		})
	}
	nativetest.Lifecycle{
		Handler:     h,
		Session:     s,
		Properties:  map[string]any{"GrantArn": arn},
		Want:        map[string]any{"GrantArn": arn, "Status": "ACTIVE"},
		Update:      map[string]any{"GrantArn": arn, "Status": "DISABLED"},
		WantUpdated: map[string]any{"GrantArn": arn, "Status": "DISABLED"},
		// The test deletes the grant after a second update.
		SkipDelete: true,
		Poll:       3 * time.Second,
	}.Run(t)

	end := s.Scope(acceptedGrantType, "read")
	current, err := h.Read(t.Context(), awsreplay.Region, arn)
	end()
	require.NoError(t, err)
	desired := map[string]any{"GrantArn": arn}
	patch, err := jsondiff.Compare(current, desired)
	require.NoError(t, err)
	end = s.Scope(acceptedGrantType, "update")
	err = h.Update(t.Context(), native.UpdateRequest{Region: awsreplay.Region, Identifier: arn, Current: current, Desired: desired, Patch: patch})
	end()
	require.NoError(t, err)
	end = s.Scope(acceptedGrantType, "update")
	progress, err := h.Progress(t.Context(), awsreplay.Region, arn, native.OperationUpdate)
	end()
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Equal(t, "ACTIVE", progress.State, "removing Status activates the grant")

	end = s.Scope(acceptedGrantType, "delete")
	err = h.Delete(t.Context(), awsreplay.Region, arn)
	end()
	require.NoError(t, err)
	end = s.Scope(acceptedGrantType, "delete")
	_, err = h.Progress(t.Context(), awsreplay.Region, arn, native.OperationDelete)
	end()
	require.ErrorIs(t, err, native.ErrNotFound, "AWS rejected the grant")
	rejected = true
}

// Test_Replay_AcceptedGrantRejected accepts a grant the account rejected and one AWS doesn't have. AWS answers both,
// so the deploy fails with AWS's error and UCP keeps nothing, and reads neither as accepted.
func Test_Replay_AcceptedGrantRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedgrantrejected.json")
	other := s.Input("RADIUS_REC_OTHER_ACCOUNT")
	s.ScrubAccount(other)
	h := newGrantReplay(t, s)
	// A slice, not a map, so the calls run in the order the cassette recorded them.
	for _, arn := range []string{
		s.Input("RADIUS_REC_REJECTED_GRANT_ARN"),
		"arn:aws:license-manager::" + other + ":grant:g-0123456789abcdef0123456789abcdef",
	} {
		end := s.Scope(acceptedGrantType, "create")
		created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"GrantArn": arn}, ClientToken: "11111111-2222-3333-4444-555555555555"})
		end()
		require.Empty(t, created, "AWS accepted nothing")
		require.ErrorContains(t, err, grantInvalid)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)

		end = s.Scope(acceptedGrantType, "read")
		_, err = h.Read(t.Context(), awsreplay.Region, arn)
		end()
		require.ErrorIs(t, err, native.ErrNotFound)
	}
}

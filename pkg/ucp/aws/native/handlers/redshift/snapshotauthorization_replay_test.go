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

package redshift

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a manual snapshot of a provisioned cluster, RADIUS_REC_SNAPSHOT_ARN, and another account to
// authorize, RADIUS_REC_CONSUMER.

// Test_Replay_SnapshotAuthorization authorizes an account to restore a snapshot and revokes it, against AWS's
// responses.
func Test_Replay_SnapshotAuthorization(t *testing.T) {
	s := awsreplay.New(t, "testdata/snapshotauthorization.json")
	api := redshift.NewFromConfig(s.Config(t.Context()))
	nativetest.Lifecycle{
		Handler: NewSnapshotAuthorization(api),
		Session: s,
		Properties: map[string]any{
			"SnapshotArn":              s.Input("RADIUS_REC_SNAPSHOT_ARN"),
			"AccountWithRestoreAccess": s.Input("RADIUS_REC_CONSUMER"),
		},
		Poll: 5 * time.Second,
	}.Run(t)
}

// Test_Replay_SnapshotAuthorizationRejected authorizes an account for a snapshot AWS doesn't have, and revokes an
// account the snapshot isn't authorized for. AWS answers the first read with ClusterSnapshotNotFound, so UCP answers
// 400 and drops the record, and the revoke with AccessToSnapshotDenied, which is not found, so a delete removes only
// the record.
func Test_Replay_SnapshotAuthorizationRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/snapshotauthorizationrejected.json")
	api := redshift.NewFromConfig(s.Config(t.Context()))
	h := NewSnapshotAuthorization(api)
	snapshot, consumer := s.Input("RADIUS_REC_SNAPSHOT_ARN"), s.Input("RADIUS_REC_CONSUMER")
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: map[string]any{
		"SnapshotArn":              snapshot + "-missing",
		"AccountWithRestoreAccess": consumer,
	}})
	require.Empty(t, id, "AWS authorized nothing")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "a snapshot AWS has")

	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(awsreplay.Region), snapshot+"|"+consumer), native.ErrNotFound)
}

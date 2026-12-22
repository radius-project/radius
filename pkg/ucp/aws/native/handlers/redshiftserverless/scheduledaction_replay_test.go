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

package redshiftserverless

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/redshiftserverless"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The scheduled action recordings need a Redshift Serverless namespace, RADIUS_REC_NAMESPACE, and a role the
// Redshift scheduler can assume, RADIUS_REC_SCHEDULER_ROLE. The cassettes are written from the API reference until a
// recording replaces them.

// scheduleRecording is a nightly snapshot of the recording's namespace.
func scheduleRecording(s *awsreplay.Session, namespace string) map[string]any {
	return map[string]any{
		"ScheduledActionName": "radius-rec-nightly",
		"NamespaceName":       namespace,
		"RoleArn":             s.Input("RADIUS_REC_SCHEDULER_ROLE"),
		"Schedule":            map[string]any{"Cron": "0 2 * * ? *"},
		"TargetAction": map[string]any{"CreateSnapshot": map[string]any{
			"NamespaceName":      namespace,
			"SnapshotNamePrefix": "radius-rec",
			"RetentionPeriod":    float64(1),
		}},
		"StartTime":                  "2030-01-01T00:00:00Z",
		"ScheduledActionDescription": "Radius recording",
	}
}

// Test_Replay_ScheduledAction creates a scheduled snapshot of a namespace, which AWS makes disabled because the
// template leaves Enabled out, then enables it and changes its schedule and snapshot, and deletes it, against AWS's
// responses. AWS returns the cron expression without its parentheses and no snapshot name prefix. The last read of the
// deleted action gets ResourceNotFoundException, which the handler takes as not found.
func Test_Replay_ScheduledAction(t *testing.T) {
	s := awsreplay.New(t, "testdata/scheduledaction.json")
	api := redshiftserverless.NewFromConfig(s.Config(t.Context()))
	properties := scheduleRecording(s, s.Input("RADIUS_REC_NAMESPACE"))
	update := with(properties, map[string]any{
		"Enabled":  true,
		"Schedule": map[string]any{"Cron": "(0 3 * * ? *)"},
		"TargetAction": map[string]any{"CreateSnapshot": map[string]any{
			"NamespaceName":      properties["NamespaceName"],
			"SnapshotNamePrefix": "radius-rec-weekly",
			"RetentionPeriod":    float64(2),
		}},
	})
	nativetest.Lifecycle{
		Handler:     NewScheduledAction(api),
		Session:     s,
		Properties:  properties,
		Want:        with(withoutPrefix(properties), map[string]any{"Enabled": false}),
		Update:      update,
		WantUpdated: with(withoutPrefix(update), map[string]any{"Schedule": map[string]any{"Cron": "0 3 * * ? *"}}),
		Poll:        5 * time.Second,
	}.Run(t)
}

// Test_Replay_ScheduledActionRejected creates a scheduled action of a namespace AWS doesn't have. AWS answers 400 with
// ResourceNotFoundException, so UCP answers 400 and drops the record.
func Test_Replay_ScheduledActionRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/scheduledactionrejected.json")
	api := redshiftserverless.NewFromConfig(s.Config(t.Context()))
	id, err := NewScheduledAction(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: scheduleRecording(s, "radius-rec-missing")})
	require.Empty(t, id, "AWS made nothing")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, notFound)
}

// withoutPrefix returns properties without the snapshot name prefix, which AWS doesn't return.
func withoutPrefix(properties map[string]any) map[string]any {
	snapshot := with(properties["TargetAction"].(map[string]any)["CreateSnapshot"].(map[string]any), map[string]any{"SnapshotNamePrefix": nil})
	return with(properties, map[string]any{"TargetAction": map[string]any{"CreateSnapshot": snapshot}})
}

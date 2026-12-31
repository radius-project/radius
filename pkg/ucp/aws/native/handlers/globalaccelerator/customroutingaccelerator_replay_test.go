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

package globalaccelerator

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The accelerator recordings need an S3 bucket in the account for flow logs, RADIUS_REC_FLOWLOGS_BUCKET, the
// account's ID, RADIUS_REC_ACCOUNT, and a new UUID for the create's client token, RADIUS_REC_TOKEN.

// Test_Replay_CustomRoutingAccelerator creates an accelerator with flow logs and tags, finds it by its operation tag,
// removes that tag, moves its flow logs to a bucket AWS doesn't have, which leaves them where they were, then updates
// it to a template that leaves out every optional property, and deletes it, against AWS's responses. The delete marks
// and disables the accelerator, waits while AWS deploys that, and then deletes it.
func Test_Replay_CustomRoutingAccelerator(t *testing.T) {
	s := awsreplay.New(t, "testdata/customroutingaccelerator.json")
	h := NewCustomRoutingAccelerator(globalaccelerator.NewFromConfig(s.Config(t.Context())))
	bucket := s.Input("RADIUS_REC_FLOWLOGS_BUCKET")
	properties := map[string]any{
		"Name":             "radius-rec-13670c-acc",
		"IpAddressType":    ipv4,
		"Enabled":          true,
		"FlowLogsEnabled":  true,
		"FlowLogsS3Bucket": bucket,
		"FlowLogsS3Prefix": "radius",
		"Tags": []any{
			map[string]any{"Key": "radius-rec", "Value": "13670c"},
			map[string]any{"Key": "radius-rec-type", "Value": "CustomRoutingAccelerator"},
		},
	}
	update := map[string]any{"Name": "radius-rec-13670c-acc2"}
	recording{
		handler:    h,
		session:    s,
		properties: properties,
		update:     update,
		token:      s.Input("RADIUS_REC_TOKEN"),
		afterCreate: func(t *testing.T, identifier string, token string) {
			end := s.Scope(acceleratorType, "create")
			found, err := h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: token, FromRecord: true})
			end()
			require.NoError(t, err)
			require.Equal(t, identifier, found, "Find finds the accelerator by its operation tag")
			end = s.Scope(acceleratorType, "update")
			require.NoError(t, h.Cleanup(t.Context(), testRegion, identifier, token))
			end()

			// AWS refuses flow logs to a bucket it doesn't have, after the update turned off the ones that were on, so
			// the update turns them on again where they were.
			moved := with(properties, map[string]any{"FlowLogsS3Bucket": bucket + "-missing"})
			state := recording{handler: h, session: s}.updateState(t, identifier, moved)
			require.Contains(t, state, bucket, "UCP saves where flow logs are before the update")
			end = s.Scope(acceleratorType, "update")
			err = h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: identifier, Desired: moved, Patch: patchOf(t, properties, moved), State: state})
			end()
			require.Contains(t, requireFailure(t, err, native.OutcomePartial, true), "turned them on again")
			got := recording{handler: h, session: s}.read(t, identifier)
			nativetest.RequireSubset(t, map[string]any{"FlowLogsEnabled": true, "FlowLogsS3Bucket": bucket, "FlowLogsS3Prefix": "radius"}, got)
		},
		waiting: func(t *testing.T, identifier string) {
			// The delete disabled the accelerator and marked it, so a deploy that replaced the delete now would
			// update it, and enable it again.
			end := s.Scope(acceleratorType, "read")
			got, unknown, err := h.ReadRecorded(t.Context(), testRegion, identifier, nil)
			end()
			require.NoError(t, err)
			require.Equal(t, []string{"Name"}, unknown)
			require.Equal(t, false, got["Enabled"])
		},
		created: func(t *testing.T, got map[string]any) {
			nativetest.RequireSubset(t, properties, got)
			require.Len(t, got["Ipv4Addresses"], 2)
			require.NotEmpty(t, got["DnsName"])
			require.Len(t, awsapi.Tags(got), 2, "Cleanup removed the operation tag")
		},
		updated: func(t *testing.T, got map[string]any) {
			nativetest.RequireSubset(t, map[string]any{"Name": "radius-rec-13670c-acc2", "Enabled": true, "FlowLogsEnabled": false}, got)
			for _, gone := range []string{"Tags", "FlowLogsS3Bucket", "FlowLogsS3Prefix"} {
				require.NotContains(t, got, gone)
			}
		},
	}.run(t)
}

// Test_Replay_CustomRoutingAcceleratorRejected creates an accelerator with an address the account didn't bring to
// AWS, which AWS rejects, so UCP answers 400 and drops the record, and reads and deletes an accelerator AWS doesn't
// have, which are not found.
func Test_Replay_CustomRoutingAcceleratorRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/customroutingacceleratorrejected.json")
	h := NewCustomRoutingAccelerator(globalaccelerator.NewFromConfig(s.Config(t.Context())))
	end := s.Scope(acceleratorType, "create")
	arn, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: uuid.NewString(), Properties: map[string]any{
		"Name":        "radius-rec-13670c-rejected",
		"IpAddresses": []any{"203.0.113.10"},
	}})
	end()
	require.Empty(t, arn, "AWS made nothing")
	requireRejected(t, err, codeInvalid)

	missing := "arn:aws:globalaccelerator::" + s.Input("RADIUS_REC_ACCOUNT") + ":accelerator/00000000-0000-4000-8000-000000000000"
	end = s.Scope(acceleratorType, "read")
	_, err = h.Read(t.Context(), testRegion, missing)
	end()
	require.ErrorIs(t, err, native.ErrNotFound)
	end = s.Scope(acceleratorType, "delete")
	err = h.Delete(t.Context(), testRegion, missing)
	end()
	require.ErrorIs(t, err, native.ErrNotFound)
}

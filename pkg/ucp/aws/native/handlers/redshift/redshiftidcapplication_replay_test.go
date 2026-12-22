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

// The recordings need an account instance of IAM Identity Center, RADIUS_REC_IDC_INSTANCE, and a role Redshift can
// assume to call IAM Identity Center, RADIUS_REC_IDC_ROLE. The cassettes are written from the API reference, because
// the recording account is an organization's management account, which can't have an account instance.

// idcRecording is the application the recordings create.
func idcRecording(s *awsreplay.Session) map[string]any {
	return map[string]any{
		"IdcInstanceArn":             s.Input("RADIUS_REC_IDC_INSTANCE"),
		"RedshiftIdcApplicationName": "radius-rec-idc",
		"IdcDisplayName":             "Radius-recording",
		"IamRoleArn":                 s.Input("RADIUS_REC_IDC_ROLE"),
		"IdentityNamespace":          "awsidc",
		"Tags":                       []any{map[string]any{"Key": "team", "Value": "data"}},
	}
}

// Test_Replay_RedshiftIdcApplication creates an application, changes its display name and a tag, and deletes it,
// against AWS's responses. The last read of the deleted application gets RedshiftIdcApplicationNotExists, which the
// handler takes as not found.
func Test_Replay_RedshiftIdcApplication(t *testing.T) {
	s := awsreplay.New(t, "testdata/redshiftidcapplication.json")
	api := redshift.NewFromConfig(s.Config(t.Context()))
	properties := idcRecording(s)
	update := idcRecording(s)
	update["IdcDisplayName"] = "Radius-recording-2"
	update["Tags"] = []any{map[string]any{"Key": "team", "Value": "sales"}}
	nativetest.Lifecycle{
		Handler:    NewRedshiftIdcApplication(api),
		Session:    s,
		Properties: properties,
		Update:     update,
		Poll:       15 * time.Second,
	}.Run(t)
}

// Test_Replay_RedshiftIdcApplicationRejected creates an application with a name another application has. AWS answers
// 400 with RedshiftIdcApplicationAlreadyExists, so UCP answers 400 and drops the record.
func Test_Replay_RedshiftIdcApplicationRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/redshiftidcapplicationrejected.json")
	api := redshift.NewFromConfig(s.Config(t.Context()))
	id, err := NewRedshiftIdcApplication(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: idcRecording(s)})
	require.Empty(t, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "RedshiftIdcApplicationAlreadyExists")
}

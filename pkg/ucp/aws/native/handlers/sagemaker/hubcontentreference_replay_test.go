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

package sagemaker

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sagemaker"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need a private hub, RADIUS_REC_HUB, such as one made with `aws sagemaker create-hub`, and the ARN of
// a model in SageMaker's public hub, RADIUS_REC_PUBLIC_MODEL_ARN. Neither costs anything.

// Test_Replay_HubContentReference adds a reference to a public model to a hub, raises its minimum version, adds a
// tag, and removes it, against AWS's responses.
func Test_Replay_HubContentReference(t *testing.T) {
	s := awsreplay.New(t, "testdata/hubcontentreference.json")
	api := sagemaker.NewFromConfig(s.Config(t.Context()))
	properties := map[string]any{
		"HubName":                      s.Input("RADIUS_REC_HUB"),
		"SageMakerPublicHubContentArn": s.Input("RADIUS_REC_PUBLIC_MODEL_ARN"),
		"MinVersion":                   "1.0.0",
		"Tags":                         tags("radius-recording", "hub"),
	}
	nativetest.Lifecycle{
		Handler:    NewHubContentReference(api),
		Session:    s,
		Properties: properties,
		Update:     with(properties, map[string]any{"MinVersion": "1.2.0", "Tags": tags("radius-recording", "hub", "step", "update")}),
		Poll:       5 * time.Second,
	}.Run(t)
}

// Test_Replay_HubContentReferenceRejected adds a reference to a hub AWS doesn't have, and removes a reference the hub
// doesn't have. AWS answers both with ResourceNotFound: the create is a rejected client failure, and the delete is
// not found, so UCP removes only the record.
func Test_Replay_HubContentReferenceRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/hubcontentreferencerejected.json")
	h := NewHubContentReference(sagemaker.NewFromConfig(s.Config(t.Context())))
	hub, model := s.Input("RADIUS_REC_HUB"), s.Input("RADIUS_REC_PUBLIC_MODEL_ARN")
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(awsreplay.Region), Properties: map[string]any{
		"HubName":                      hub + "-missing",
		"SageMakerPublicHubContentArn": model,
	}})
	require.Empty(t, id, "AWS made nothing")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, "ResourceNotFound")

	id, err = h.Identifier(map[string]any{"HubName": hub, "SageMakerPublicHubContentArn": model})
	require.NoError(t, err)
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(awsreplay.Region), id), native.ErrNotFound)
}

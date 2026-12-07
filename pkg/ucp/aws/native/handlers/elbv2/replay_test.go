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

package elbv2

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// Test_Replay_ListenerCertificate adds a certificate to an HTTPS listener, replaces it with another, and removes it,
// against AWS's recorded responses. The listener's default certificate stays.
func Test_Replay_ListenerCertificate(t *testing.T) {
	s := awsreplay.New(t, "testdata/listener-certificate.json")
	api := elasticloadbalancingv2.NewFromConfig(s.Config(t.Context()))
	listenerArn := s.Input("RADIUS_REC_HTTPS_LISTENER_ARN")
	first := s.Input("RADIUS_REC_CERTIFICATE_ARN")
	second := s.Input("RADIUS_REC_CERTIFICATE_ARN_2")

	nativetest.Lifecycle{
		Handler:    NewListenerCertificate(api),
		Session:    s,
		Properties: properties(listenerArn, first),
		Update:     properties(listenerArn, second),
	}.Run(t)
}

// Test_Replay_ListenerCertificate_LostAdd replays the same calls, but the update's add of the second certificate
// reaches AWS and loses its response, and Elastic Load Balancing denies the SDK's retry. It may have added the
// certificate, so the alias owns it, and the first, whose removal it confirmed, is no longer the alias's.
func Test_Replay_ListenerCertificate_LostAdd(t *testing.T) {
	s := awsreplay.New(t, "testdata/listener-certificate.json")
	api := elasticloadbalancingv2.NewFromConfig(s.Config(t.Context()))
	listenerArn := s.Input("RADIUS_REC_HTTPS_LISTENER_ARN")
	first := s.Input("RADIUS_REC_CERTIFICATE_ARN")
	second := s.Input("RADIUS_REC_CERTIFICATE_ARN_2")

	nativetest.Lifecycle{
		Handler:    NewListenerCertificate(api),
		Session:    s,
		Properties: properties(listenerArn, first),
		Update:     properties(listenerArn, second),
		LoseUpdate: "AddListenerCertificates",
		UpdateFailed: func(t testing.TB, err error) {
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, native.OutcomePartial, failure.Outcome)
			require.False(t, failure.ClientError, "AWS denied only a retry of a call that may have applied: %v", err)
			require.Contains(t, failure.Message, "an earlier attempt may have reached AWS", "the SDK retried the call after its response was lost")
			owned := []string{}
			for _, set := range failure.Owned {
				owned = append(owned, certificateArns(set)...)
			}
			require.Equal(t, []string{second}, owned)
		},
	}.Run(t)
}

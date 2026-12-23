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

package ec2

import (
	"errors"
	"strings"
	"testing"
	"time"

	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need an endpoint service of the recording account that requires acceptance,
// RADIUS_REC_ENDPOINT_SERVICE_ID, with interface endpoints of the same account: one pending acceptance,
// RADIUS_REC_VPC_ENDPOINT_ID, one the service owner rejected over two minutes before, RADIUS_REC_REJECTED_VPC_ENDPOINT_ID,
// one deleted, RADIUS_REC_DELETED_VPC_ENDPOINT_ID, and one pending acceptance whose deletion started right before the
// recording, RADIUS_REC_DELETING_VPC_ENDPOINT_ID.

func newEndpointConnReplay(t *testing.T, s *awsreplay.Session) *AcceptedVPCEndpointConnection {
	return NewAcceptedVPCEndpointConnection(awsec2.NewFromConfig(s.Config(t.Context())))
}

// endpointConnTemplate returns the template of the connection of the endpoint to the service.
func endpointConnTemplate(service string, endpoint string) map[string]any {
	return map[string]any{"ServiceId": service, "VpcEndpointId": endpoint}
}

// Test_Replay_AcceptedVPCEndpointConnection accepts a connection and rejects it, against AWS's responses.
func Test_Replay_AcceptedVPCEndpointConnection(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedvpcendpointconnection.json")
	nativetest.Lifecycle{
		Handler:    newEndpointConnReplay(t, s),
		Session:    s,
		Properties: endpointConnTemplate(s.Input("RADIUS_REC_ENDPOINT_SERVICE_ID"), s.Input("RADIUS_REC_VPC_ENDPOINT_ID")),
		Poll:       5 * time.Second,
	}.Run(t)
}

// Test_Replay_AcceptedVPCEndpointConnectionAgain accepts a rejected connection, which AWS accepts again, rejects it,
// and accepts it again at once. AWS keeps the endpoint busy for a while after the reject, so Create reports that it
// isn't ready until AWS takes the accept.
func Test_Replay_AcceptedVPCEndpointConnectionAgain(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedvpcendpointconnectionagain.json")
	h := newEndpointConnReplay(t, s)
	template := endpointConnTemplate(s.Input("RADIUS_REC_ENDPOINT_SERVICE_ID"), s.Input("RADIUS_REC_REJECTED_VPC_ENDPOINT_ID"))
	identifier, err := h.Identifier(template)
	require.NoError(t, err)
	wait := func(op native.Operation) {
		t.Helper()
		end := s.Scope(acceptedEndpointConnType, strings.ToLower(string(op)))
		defer end()
		for {
			progress, err := h.Progress(t.Context(), awsreplay.Region, identifier, op)
			if op == native.OperationDelete && errors.Is(err, native.ErrNotFound) {
				return
			}
			require.NoError(t, err)
			if progress.Done {
				require.Nil(t, progress.Failure)
				return
			}
			s.Wait(5 * time.Second)
		}
	}
	remove := func() {
		t.Helper()
		end := s.Scope(acceptedEndpointConnType, "delete")
		require.NoError(t, h.Delete(t.Context(), awsreplay.Region, identifier))
		end()
		wait(native.OperationDelete)
	}

	end := s.Scope(acceptedEndpointConnType, "create")
	created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: template})
	end()
	require.NoError(t, err, "AWS accepts a connection it rejected minutes before")
	require.Equal(t, identifier, created)
	wait(native.OperationCreate)
	remove()

	busy := 0
	for {
		end := s.Scope(acceptedEndpointConnType, "create")
		created, err = h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: template})
		end()
		var notReady *native.NotReady
		if !errors.As(err, &notReady) {
			break
		}
		busy++
		s.Wait(15 * time.Second)
	}
	require.NoError(t, err)
	require.Equal(t, identifier, created)
	require.Positive(t, busy, "AWS keeps the endpoint busy right after the reject")
	wait(native.OperationCreate)
	remove()
}

// Test_Replay_AcceptedVPCEndpointConnectionRejected accepts a connection of an endpoint the requester is deleting, of a
// service AWS doesn't have, and of an endpoint the requester deleted. The read before the accept finds the first, and
// AWS answers the others, so each deploy fails and UCP keeps nothing, and reads none as accepted.
func Test_Replay_AcceptedVPCEndpointConnectionRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedvpcendpointconnectionrejected.json")
	h := newEndpointConnReplay(t, s)
	service := s.Input("RADIUS_REC_ENDPOINT_SERVICE_ID")
	endpoint := s.Input("RADIUS_REC_DELETED_VPC_ENDPOINT_ID")
	// A slice, not a map, so the calls run in the order the cassette recorded them.
	for _, tc := range []struct {
		template map[string]any
		code     string
	}{
		{endpointConnTemplate(service, s.Input("RADIUS_REC_DELETING_VPC_ENDPOINT_ID")), "is deleting the VPC endpoint"},
		{endpointConnTemplate("vpce-svc-0fedcba9876543210", endpoint), endpointServiceNotFound},
		{endpointConnTemplate(service, endpoint), endpointNotFound},
	} {
		end := s.Scope(acceptedEndpointConnType, "create")
		created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: tc.template})
		end()
		require.Empty(t, created, "AWS accepted nothing")
		require.ErrorContains(t, err, tc.code)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)

		identifier, err := h.Identifier(tc.template)
		require.NoError(t, err)
		end = s.Scope(acceptedEndpointConnType, "read")
		_, err = h.Read(t.Context(), awsreplay.Region, identifier)
		end()
		require.ErrorIs(t, err, native.ErrNotFound)
	}
}

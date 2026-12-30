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

package opensearch

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need two domains of the recording account that meet cross-cluster search's requirements,
// RADIUS_REC_OPENSEARCH_DOMAIN and RADIUS_REC_OPENSEARCH_REMOTE_DOMAIN, a connection from the first to the second
// pending acceptance, RADIUS_REC_INBOUND_CONNECTION_ID, the recording account's ID, RADIUS_REC_OPENSEARCH_REMOTE_OWNER,
// and connections that were rejected, RADIUS_REC_REJECTED_CONNECTION_ID, and deleted, RADIUS_REC_DELETED_CONNECTION_ID.
// AWS keeps a connection between two domains of one account pending acceptance, as for two accounts.

func newInboundReplay(t *testing.T, s *awsreplay.Session) *AcceptedInboundConnection {
	cfg := s.Config(t.Context())
	return NewAcceptedInboundConnection(opensearch.NewFromConfig(cfg), sts.NewFromConfig(cfg))
}

// Test_Replay_AcceptedInboundConnection accepts a connection, waits until it is active, deploys the same template
// again, which sends nothing, and deletes the connection, against AWS's responses.
func Test_Replay_AcceptedInboundConnection(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedinboundconnection.json")
	id := s.Input("RADIUS_REC_INBOUND_CONNECTION_ID")
	properties := inboundProps(id)
	account := s.Input("RADIUS_REC_OPENSEARCH_REMOTE_OWNER")
	want := map[string]any{
		"ConnectionId":     id,
		"ConnectionMode":   "DIRECT",
		"LocalDomainInfo":  connDomainProperty(s.Input("RADIUS_REC_OPENSEARCH_DOMAIN"), account, awsreplay.Region),
		"RemoteDomainInfo": connDomainProperty(s.Input("RADIUS_REC_OPENSEARCH_REMOTE_DOMAIN"), account, awsreplay.Region),
	}
	nativetest.Lifecycle{
		Handler:     newInboundReplay(t, s),
		Session:     s,
		Properties:  properties,
		Want:        want,
		Update:      properties,
		WantUpdated: want,
		Poll:        connReplayPoll,
	}.Run(t)
}

// Test_Replay_AcceptedInboundConnectionRejected accepts a connection that was rejected, one that was deleted, and one
// AWS doesn't have. AWS answers each, so the deploy fails with AWS's error and UCP keeps nothing, and reads neither as accepted.
func Test_Replay_AcceptedInboundConnectionRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/acceptedinboundconnectionrejected.json")
	h := newInboundReplay(t, s)
	// A slice, not a map, so the calls run in the order the cassette recorded them. AWS answered an accept of a
	// connection deleted seconds before with ValidationException, and, minutes later, once another connection between
	// the same domains was made, no longer listed it and answered ResourceNotFoundException, as here.
	for _, tc := range []struct{ id, code string }{
		{s.Input("RADIUS_REC_REJECTED_CONNECTION_ID"), inboundRefused},
		{s.Input("RADIUS_REC_DELETED_CONNECTION_ID"), inboundNotFound},
		{"cc-00000000-0000-0000-0000-000000000000", inboundNotFound},
	} {
		id, code := tc.id, tc.code
		end := s.Scope(acceptedInboundType, "create")
		created, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: inboundProps(id)})
		end()
		require.Empty(t, created, "AWS accepted nothing")
		require.ErrorContains(t, err, code)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)

		end = s.Scope(acceptedInboundType, "read")
		_, err = h.Read(t.Context(), awsreplay.Region, id)
		end()
		require.ErrorIs(t, err, native.ErrNotFound)
	}
}

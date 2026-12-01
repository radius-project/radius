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
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// connReplayPoll is how long a recording waits between reads of a connection AWS is still changing.
const connReplayPoll = 3 * time.Second

// connReplayTemplate returns a template for a connection named archive between the session's domains, which are in
// the same account.
func connReplayTemplate(s *awsreplay.Session) map[string]any {
	return map[string]any{
		"ConnectionAlias":      "archive",
		"LocalDomainInfo":      connDomainProperty(s.Input("RADIUS_REC_OPENSEARCH_DOMAIN"), "", ""),
		"RemoteDomainInfo":     connDomainProperty(s.Input("RADIUS_REC_OPENSEARCH_REMOTE_DOMAIN"), s.Input("RADIUS_REC_OPENSEARCH_REMOTE_OWNER"), ""),
		"ConnectionMode":       "DIRECT",
		"ConnectionProperties": map[string]any{"CrossClusterSearch": map[string]any{"SkipUnavailable": "ENABLED"}},
	}
}

// connReplayAPI returns the session's OpenSearch Service client.
func connReplayAPI(t *testing.T, s *awsreplay.Session) ConnectionAPI {
	return opensearch.NewFromConfig(s.Config(t.Context()))
}

// newConnReplayHandler returns the handler with api and the session's STS, whose Find waits between reads only when
// recording.
func newConnReplayHandler(t *testing.T, s *awsreplay.Session, api ConnectionAPI) *OutboundConnection {
	h := NewOutboundConnection(api, sts.NewFromConfig(s.Config(t.Context())))
	h.pause = func(ctx context.Context, d time.Duration) error {
		s.Wait(d)
		return ctx.Err()
	}
	return h
}

// connReplayCleanup deletes, when recording, every connection from the session's source domain that AWS hasn't
// deleted, so a recording that fails leaves nothing in AWS. Its calls aren't recorded.
func connReplayCleanup(t *testing.T, s *awsreplay.Session) {
	if !s.Recording() {
		return
	}
	domain := s.Input("RADIUS_REC_OPENSEARCH_DOMAIN")
	cfg, err := config.LoadDefaultConfig(t.Context(), config.WithRegion(awsreplay.Region))
	require.NoError(t, err)
	api := opensearch.NewFromConfig(cfg)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		out, err := api.DescribeOutboundConnections(ctx, &opensearch.DescribeOutboundConnectionsInput{})
		if err != nil {
			t.Errorf("failed to list the connections to clean up: %v", err)
			return
		}
		for _, c := range out.Connections {
			status := connectionStatusOf(&c)
			if c.LocalDomainInfo == nil || c.LocalDomainInfo.AWSDomainInformation == nil || aws.ToString(c.LocalDomainInfo.AWSDomainInformation.DomainName) != domain ||
				status == types.OutboundConnectionStatusCodeDeleted || status == types.OutboundConnectionStatusCodeDeleting {
				continue
			}
			if _, err := api.DeleteOutboundConnection(ctx, &opensearch.DeleteOutboundConnectionInput{ConnectionId: c.ConnectionId}); err != nil {
				t.Errorf("failed to delete %s, so delete it in AWS: %v", aws.ToString(c.ConnectionId), err)
			}
		}
	})
}

// connReplayWait reads the connection's progress until op is done, and returns the error that ended it.
func connReplayWait(t *testing.T, s *awsreplay.Session, h *OutboundConnection, id string, op native.Operation) error {
	t.Helper()
	for range 60 {
		p, err := h.Progress(t.Context(), awsreplay.Region, id, op)
		if err != nil || p.Done {
			if err == nil && p.Failure != nil {
				return p.Failure
			}
			return err
		}
		s.Wait(connReplayPoll)
	}
	t.Fatalf("%s of %s never finished", op, id)
	return nil
}

// Test_Replay_OutboundConnection creates a connection between two domains of the account, waits until AWS validated
// it, deploys the same template again, which sends nothing, and deletes it, against AWS's responses. It was recorded
// with credentials that had only the schema's permissions.
func Test_Replay_OutboundConnection(t *testing.T) {
	s := awsreplay.New(t, "testdata/outboundconnection.json")
	properties := connReplayTemplate(s)
	want := maps.Clone(properties)
	want["ConnectionStatus"] = map[string]any{"StatusCode": "PENDING_ACCEPTANCE"}
	nativetest.Lifecycle{
		Handler:     newConnReplayHandler(t, s, connReplayAPI(t, s)),
		Session:     s,
		Properties:  properties,
		Want:        want,
		Update:      properties,
		WantUpdated: want,
		Poll:        connReplayPoll,
	}.Run(t)
}

// Test_Replay_OutboundConnectionHeld checks, against AWS's responses, that Create sends nothing while AWS lists a
// connection between the same domains with the same mode, whatever its alias; what AWS answers a create it gets
// anyway; and that a delete after a lost create finds the connection without sending a create, then removes it.
func Test_Replay_OutboundConnectionHeld(t *testing.T) {
	s := awsreplay.New(t, "testdata/outboundconnectionheld.json")
	api := connReplayAPI(t, s)
	connReplayCleanup(t, s)
	h := newConnReplayHandler(t, s, api)
	request := native.CreateRequest{Region: awsreplay.Region, Properties: connReplayTemplate(s)}
	other := native.CreateRequest{Region: awsreplay.Region, Properties: maps.Clone(request.Properties)}
	other.Properties["ConnectionAlias"] = "archive2"

	id, err := h.Create(t.Context(), request)
	require.NoError(t, err)
	require.NoError(t, connReplayWait(t, s, h, id, native.OperationCreate))

	for _, r := range []native.CreateRequest{request, other} {
		_, err = h.Create(t.Context(), r)
		requireConnConflict(t, err, id)
	}

	// Creates sent while the list doesn't show the connection: AWS rejects one with another alias, and answered this
	// same create with the connection it has. In other live runs it made a second connection for the same create,
	// even 10 seconds after the first, so Create never sends one while AWS lists a connection between the domains,
	// and a lost create is found by Find, which sends nothing.
	again, err := newConnReplayHandler(t, s, &connHiddenList{ConnectionAPI: api, hide: 1}).Create(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, id, again)
	_, err = newConnReplayHandler(t, s, &connHiddenList{ConnectionAPI: api, hide: 1}).Create(t.Context(), other)
	requireConnConflict(t, err, id)
	require.ErrorContains(t, err, "ResourceAlreadyExistsException")

	// A delete of a record whose create's response was lost finds the connection, then deletes it.
	found, err := h.Find(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, id, found)
	require.NoError(t, h.Delete(t.Context(), awsreplay.Region, found))
	require.ErrorIs(t, connReplayWait(t, s, h, found, native.OperationDelete), native.ErrNotFound)

	// AWS lists the deleted connection as DELETED, which holds nothing: Find reports none, and Create sends.
	found, err = h.Find(t.Context(), request)
	require.NoError(t, err)
	require.Empty(t, found)
}

// Test_Replay_OutboundConnectionErrors runs AWS's errors through the SDK. A create to a domain in a Region AWS
// doesn't connect to is a ValidationException, rejected, so UCP answers 400. A create to a domain that doesn't exist
// is accepted, and fails at VALIDATION_FAILED with AWS's message. A delete AWS refuses because the connection is
// VALIDATING, which a read from before showed in another status, is a conflict, so UCP answers 409. A delete AWS
// answers with ResourceNotFoundException, because the connection went between the read and the delete, is not found.
func Test_Replay_OutboundConnectionErrors(t *testing.T) {
	s := awsreplay.New(t, "testdata/outboundconnectionerrors.json")
	connReplayCleanup(t, s)
	api := connReplayAPI(t, s)
	h := newConnReplayHandler(t, s, api)
	owner := s.Input("RADIUS_REC_OPENSEARCH_REMOTE_OWNER")
	request := native.CreateRequest{Region: awsreplay.Region, Properties: connReplayTemplate(s)}
	request.Properties["RemoteDomainInfo"] = connDomainProperty(s.Input("RADIUS_REC_OPENSEARCH_REMOTE_DOMAIN"), owner, "us-wst-2")
	_, err := h.Create(t.Context(), request)
	requireConnRejected(t, err, "ValidationException")

	request.Properties["RemoteDomainInfo"] = connDomainProperty("radius-probe-missing", owner, "")
	id, err := h.Create(t.Context(), request)
	require.NoError(t, err)

	stale := &connStaleList{ConnectionAPI: api, id: id, status: types.OutboundConnectionStatusCodePendingAcceptance}
	requireConnConflict(t, newConnReplayHandler(t, s, stale).Delete(t.Context(), awsreplay.Region, id), "VALIDATING")

	err = connReplayWait(t, s, h, id, native.OperationCreate)
	require.ErrorContains(t, err, "VALIDATION_FAILED")
	require.ErrorContains(t, err, "Remote domain information is incorrect")
	require.NoError(t, h.Delete(t.Context(), awsreplay.Region, id))
	require.ErrorIs(t, connReplayWait(t, s, h, id, native.OperationDelete), native.ErrNotFound)

	gone := "cc-00000000-0000-0000-0000-000000000000"
	listed := &connStaleList{ConnectionAPI: api, extra: connListed(func(c *types.OutboundConnection) { c.ConnectionId = aws.String(gone) })}
	err = newConnReplayHandler(t, s, listed).Delete(t.Context(), awsreplay.Region, gone)
	require.ErrorIs(t, err, native.ErrNotFound)
	var failure *native.Failure
	require.False(t, errors.As(err, &failure))
}

// connHiddenList lists no connections for its first hide reads, as AWS may right after another create.
type connHiddenList struct {
	ConnectionAPI
	hide int
}

func (c *connHiddenList) DescribeOutboundConnections(ctx context.Context, in *opensearch.DescribeOutboundConnectionsInput, optFns ...func(*opensearch.Options)) (*opensearch.DescribeOutboundConnectionsOutput, error) {
	out, err := c.ConnectionAPI.DescribeOutboundConnections(ctx, in, optFns...)
	if err == nil && c.hide > 0 {
		c.hide--
		out.Connections = nil
	}
	return out, err
}

// connStaleList lists the connections as a read from before AWS changed them would: the connection id in status,
// and extra, when set, as well.
type connStaleList struct {
	ConnectionAPI
	id     string
	status types.OutboundConnectionStatusCode
	extra  types.OutboundConnection
}

func (c *connStaleList) DescribeOutboundConnections(ctx context.Context, in *opensearch.DescribeOutboundConnectionsInput, optFns ...func(*opensearch.Options)) (*opensearch.DescribeOutboundConnectionsOutput, error) {
	out, err := c.ConnectionAPI.DescribeOutboundConnections(ctx, in, optFns...)
	if err != nil {
		return out, err
	}
	for i := range out.Connections {
		if aws.ToString(out.Connections[i].ConnectionId) == c.id {
			out.Connections[i].ConnectionStatus = &types.OutboundConnectionStatus{StatusCode: c.status}
		}
	}
	if c.extra.ConnectionId != nil {
		out.Connections = append(out.Connections, c.extra)
	}
	return out, nil
}

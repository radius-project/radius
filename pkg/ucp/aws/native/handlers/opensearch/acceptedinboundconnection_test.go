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
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// inboundProps returns the template that accepts the connection with the ID.
func inboundProps(id string) map[string]any {
	return map[string]any{"ConnectionId": id}
}

func newInboundHandler() (*AcceptedInboundConnection, *inboundFake) {
	store := awsfake.NewCloudControl()
	addInboundRequests(store)
	f := newInboundFake(store)
	return NewAcceptedInboundConnection(f, f), f
}

func Test_Suite_AcceptedInboundConnection(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    acceptedInboundType,
		Schema:      connSchemaFile(t, "aws-opensearchservice-acceptedinboundconnection.json"),
		Metadata:    connSchemaFile(t, "aws-opensearchservice-acceptedinboundconnection.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addInboundRequests(store)
			f := newInboundFake(store)
			return NewAcceptedInboundConnection(f, f)
		},
		IdentifierProperty: "ConnectionId",
		Properties:         inboundProps(inboundTestID),
		// Every property but the create-only ConnectionId is what AWS reports, so a deploy of the same template is the
		// only update.
		Changed:          inboundProps(inboundTestID),
		CreateOnlyChange: inboundProps(inboundTestOther),
		// A connection deleted outside Radius can't be accepted again.
		CreateFails: true,
		Invalid: []map[string]any{
			inboundProps("CC-11111111-1111-4111-8111-111111111111"),
			inboundProps("cc-1"),
			inboundProps("1c-11111111-1111-4111-8111-111111111111"),
			inboundProps("cc_11111111"),
			{"ConnectionId": 7},
		},
		EmptyRejected: []string{"ConnectionId"},
		API:           acceptedInboundAPI,
	})
}

// requireInboundOutcome checks that err is a failure with outcome, and whether it is a client error.
func requireInboundOutcome(t *testing.T, err error, outcome native.Outcome, client bool) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, client, failure.ClientError, failure.Message)
}

// waitInbound reads the operation's progress until it is done, and returns it.
func waitInbound(t *testing.T, h *AcceptedInboundConnection, id string, op native.Operation) native.Progress {
	t.Helper()
	for range 10 {
		p, err := h.Progress(t.Context(), connRegion, id, op)
		require.NoError(t, err)
		if p.Done {
			return p
		}
	}
	t.Fatalf("the %s never finished", op)
	return native.Progress{}
}

func Test_AcceptedInboundConnection_Create(t *testing.T) {
	h, f := newInboundHandler()
	id, err := h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.NoError(t, err)
	require.Equal(t, inboundTestID, id)
	progress, err := h.Progress(t.Context(), connRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "APPROVED", Waiting: "ACTIVE"}, progress)

	// AWS refuses to accept a connection that is approved or provisioning, which an earlier attempt accepted.
	calls := f.calls["DescribeInboundConnections"]
	id, err = h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.NoError(t, err, "a connection accepted moments ago, such as by an earlier attempt, is the acceptance")
	require.Equal(t, inboundTestID, id)
	require.Equal(t, calls+1, f.calls["DescribeInboundConnections"], "AWS's refusal is checked with one read")
	require.Nil(t, waitInbound(t, h, id, native.OperationCreate).Failure)

	properties, err := h.Read(t.Context(), connRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"ConnectionId":     inboundTestID,
		"ConnectionMode":   "DIRECT",
		"LocalDomainInfo":  connDomainProperty("shared", connOtherAccount, connRegion),
		"RemoteDomainInfo": connDomainProperty("archive", connAccount, connRegion),
	}, properties)

	calls = f.calls["DescribeInboundConnections"]
	id, err = h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.NoError(t, err, "accepting an active connection changes nothing")
	require.Equal(t, inboundTestID, id)
	require.Equal(t, calls, f.calls["DescribeInboundConnections"])

	for name, tc := range map[string]struct {
		id   string
		code string
	}{
		"missing":            {inboundTestMissing, inboundNotFound},
		"rejected":           {inboundTestRejected, inboundRefused},
		"another's domain":   {inboundTestOutbound, inboundNotFound},
		"deleted after this": {inboundTestOther, inboundRefused},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := newInboundHandler()
			if tc.id == inboundTestOther {
				_, err := h.Create(t.Context(), connRequest(inboundProps(tc.id)))
				require.NoError(t, err)
				waitInbound(t, h, tc.id, native.OperationCreate)
				require.NoError(t, h.Delete(t.Context(), connRegion, tc.id))
				f.calls["AcceptInboundConnection"] = 0
			}
			id, err := h.Create(t.Context(), connRequest(inboundProps(tc.id)))
			require.Empty(t, id, "AWS accepted nothing")
			require.ErrorContains(t, err, tc.code)
			requireInboundOutcome(t, err, native.OutcomeRejected, true)
			require.Equal(t, 1, f.calls["AcceptInboundConnection"], "the accept is sent once")
		})
	}

	_, err = h.Create(t.Context(), connRequest(map[string]any{}))
	requireInboundOutcome(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), connRequest(inboundProps("CC-1111111111")))
	requireInboundOutcome(t, err, native.OutcomeRejected, true)
}

// Test_AcceptedInboundConnection_CreateFails checks what a create returns when the accept's outcome is unknown, AWS
// throttles it, or the read after AWS's refusal fails.
func Test_AcceptedInboundConnection_CreateFails(t *testing.T) {
	h, f := newInboundHandler()
	f.errs["AcceptInboundConnection"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.Equal(t, inboundTestID, id, "AWS may have accepted the connection")
	require.False(t, errors.As(err, new(*native.Failure)))

	f.errs["AcceptInboundConnection"] = inboundFault("ThrottlingException", "Rate exceeded")
	id, err = h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.Empty(t, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)

	// A refusal whose read fails returns AWS's refusal.
	f.errs["AcceptInboundConnection"] = nil
	f.errs["DescribeInboundConnections"] = inboundFault("ThrottlingException", "Rate exceeded")
	id, err = h.Create(t.Context(), connRequest(inboundProps(inboundTestRejected)))
	require.Empty(t, id)
	require.ErrorContains(t, err, inboundRefused)
}

func Test_AcceptedInboundConnection_Read(t *testing.T) {
	h, f := newInboundHandler()
	for _, id := range []string{inboundTestID, inboundTestRejected, inboundTestMissing, inboundTestOutbound} {
		_, err := h.Read(t.Context(), connRegion, id)
		require.ErrorIs(t, err, native.ErrNotFound, "%s isn't accepted by the account", id)
	}
	_, err := h.Read(t.Context(), connRegion, "cc-ABC")
	requireInboundOutcome(t, err, native.OutcomeRejected, true)

	// AWS lists a connection the account requested, in the account's name, which another account accepted.
	request := f.store.Resource(inboundRequestType, inboundTestOutbound)
	request["Status"] = string(types.InboundConnectionStatusCodeActive)
	f.store.Put(inboundRequestType, inboundTestOutbound, request)
	f.store.Put(acceptedInboundType, inboundTestOutbound, map[string]any{"ConnectionId": inboundTestOutbound})
	_, err = h.Read(t.Context(), connRegion, inboundTestOutbound)
	require.ErrorIs(t, err, native.ErrNotFound, "another account accepted the connection this account requested")

	_, err = h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.NoError(t, err)
	f.errs["GetCallerIdentity"] = errors.New("sts down")
	_, err = h.Read(t.Context(), connRegion, inboundTestID)
	require.ErrorContains(t, err, "sts down")
	_, err = h.List(t.Context(), connRegion)
	require.ErrorContains(t, err, "sts down")
	f.errs["GetCallerIdentity"] = nil
	f.errs["DescribeInboundConnections"] = inboundFault("ThrottlingException", "Rate exceeded")
	_, err = h.List(t.Context(), connRegion)
	require.ErrorContains(t, err, "ThrottlingException")
	_, err = h.Read(t.Context(), connRegion, inboundTestID)
	require.ErrorContains(t, err, "ThrottlingException")
}

func Test_AcceptedInboundConnection_List(t *testing.T) {
	h, f := newInboundHandler()
	for _, id := range []string{inboundTestID, inboundTestOther} {
		_, err := h.Create(t.Context(), connRequest(inboundProps(id)))
		require.NoError(t, err)
	}
	// AWS lists a connection the account requested, in the account's name, which another account accepted.
	request := f.store.Resource(inboundRequestType, inboundTestOutbound)
	request["Status"] = string(types.InboundConnectionStatusCodeActive)
	f.store.Put(inboundRequestType, inboundTestOutbound, request)
	f.store.Put(acceptedInboundType, inboundTestOutbound, map[string]any{"ConnectionId": inboundTestOutbound})

	resources, err := h.List(t.Context(), connRegion)
	require.NoError(t, err)
	ids := []string{}
	for _, r := range resources {
		ids = append(ids, r.Identifier)
	}
	require.ElementsMatch(t, []string{inboundTestID, inboundTestOther}, ids, "the list spans pages and has only the account's accepted connections")
}

func Test_AcceptedInboundConnection_Update(t *testing.T) {
	h, f := newInboundHandler()
	_, err := h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.NoError(t, err)
	current, err := h.Read(t.Context(), connRegion, inboundTestID)
	require.NoError(t, err)
	calls := f.calls
	f.calls = map[string]int{}
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: connRegion, Identifier: inboundTestID, Current: current, Desired: inboundProps(inboundTestID)}))
	require.Empty(t, f.calls, "an update makes no call")
	f.calls = calls
	progress, err := h.Progress(t.Context(), connRegion, inboundTestID, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	err = h.Update(t.Context(), native.UpdateRequest{Region: connRegion, Identifier: inboundTestID, Current: current, Desired: inboundProps("")})
	requireInboundOutcome(t, err, native.OutcomeRejected, true)

	f.store.Remove(acceptedInboundType, inboundTestID)
	_, err = h.Progress(t.Context(), connRegion, inboundTestID, native.OperationUpdate)
	require.ErrorIs(t, err, native.ErrNotFound, "a connection deleted outside Radius is gone")
}

func Test_AcceptedInboundConnection_Delete(t *testing.T) {
	h, f := newInboundHandler()
	require.ErrorIs(t, h.Delete(t.Context(), connRegion, inboundTestID), native.ErrNotFound, "a connection pending acceptance has no acceptance to delete")
	require.ErrorIs(t, h.Delete(t.Context(), connRegion, inboundTestMissing), native.ErrNotFound)
	require.Zero(t, f.calls["DeleteInboundConnection"])

	_, err := h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.NoError(t, err)
	var notReady *native.NotReady
	require.ErrorAs(t, h.Delete(t.Context(), connRegion, inboundTestID), &notReady, "AWS deletes a connection only once it is active")
	require.Contains(t, notReady.Reason, "APPROVED")
	require.Zero(t, f.calls["DeleteInboundConnection"])
	waitInbound(t, h, inboundTestID, native.OperationCreate)

	require.NoError(t, h.Delete(t.Context(), connRegion, inboundTestID))
	progress, err := h.Progress(t.Context(), connRegion, inboundTestID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "DELETING", Waiting: "DELETED"}, progress)
	for range inboundSettleReads {
		_, _ = h.Progress(t.Context(), connRegion, inboundTestID, native.OperationDelete)
	}
	_, err = h.Progress(t.Context(), connRegion, inboundTestID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Progress(t.Context(), connRegion, inboundTestMissing, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	h2, f2 := newInboundHandler()
	_, err = h2.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.NoError(t, err)
	waitInbound(t, h2, inboundTestID, native.OperationCreate)
	f2.errs["DeleteInboundConnection"] = inboundFault("AccessDeniedException", "no")
	err = h2.Delete(t.Context(), connRegion, inboundTestID)
	require.ErrorContains(t, err, "AccessDeniedException")
	requireInboundOutcome(t, err, native.OutcomeRejected, true)
	f2.errs["DeleteInboundConnection"] = inboundFault(inboundNotFound, "Connection ID %s does not exist", inboundTestID)
	require.ErrorIs(t, h2.Delete(t.Context(), connRegion, inboundTestID), native.ErrNotFound)
}

// Test_AcceptedInboundConnection_DeleteRace checks a delete AWS refuses because the connection changed since the read.
func Test_AcceptedInboundConnection_DeleteRace(t *testing.T) {
	for name, tc := range map[string]struct {
		status types.InboundConnectionStatusCode
		check  func(t *testing.T, err error)
	}{
		"deleted by the source's owner": {types.InboundConnectionStatusCodeDeleting, func(t *testing.T, err error) {
			require.ErrorIs(t, err, native.ErrNotFound)
		}},
		"provisioning again": {types.InboundConnectionStatusCodeProvisioning, func(t *testing.T, err error) {
			var notReady *native.NotReady
			require.ErrorAs(t, err, &notReady)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := newInboundHandler()
			_, err := h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
			require.NoError(t, err)
			waitInbound(t, h, inboundTestID, native.OperationCreate)
			racing := NewAcceptedInboundConnection(&inboundChangedOnDelete{inboundFake: f, to: tc.status}, f)
			tc.check(t, racing.Delete(t.Context(), connRegion, inboundTestID))
		})
	}

	h, f := newInboundHandler()
	_, err := h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.NoError(t, err)
	waitInbound(t, h, inboundTestID, native.OperationCreate)
	racing := NewAcceptedInboundConnection(&inboundChangedOnDelete{inboundFake: f, to: types.InboundConnectionStatusCodeProvisioning, readErr: true}, f)
	err = racing.Delete(t.Context(), connRegion, inboundTestID)
	require.ErrorContains(t, err, inboundRefused, "a refusal whose read fails returns AWS's refusal")
}

// inboundChangedOnDelete answers a delete as if the connection moved to another status just before it.
type inboundChangedOnDelete struct {
	*inboundFake
	to      types.InboundConnectionStatusCode
	readErr bool
}

func (d *inboundChangedOnDelete) DeleteInboundConnection(ctx context.Context, in *opensearch.DeleteInboundConnectionInput, opts ...func(*opensearch.Options)) (*opensearch.DeleteInboundConnectionOutput, error) {
	id := aws.ToString(in.ConnectionId)
	request := d.store.Resource(inboundRequestType, id)
	request["Status"], request["Reads"] = string(d.to), 0
	d.store.Put(inboundRequestType, id, request)
	if d.readErr {
		d.errs["DescribeInboundConnections"] = inboundFault("ThrottlingException", "Rate exceeded")
	}
	return nil, inboundStateFault(id, string(d.to))
}

// Test_AcceptedInboundConnection_Edges checks answers AWS gives in rare cases: a connection rejected or deleted while a
// create waits, a connection without a status or a destination domain, STS without an account, and a read that
// fails.
func Test_AcceptedInboundConnection_Edges(t *testing.T) {
	h, f := newInboundHandler()
	_, err := h.Create(t.Context(), connRequest(inboundProps(inboundTestID)))
	require.NoError(t, err)
	odd := &oddInbound{inboundFake: f}
	h = NewAcceptedInboundConnection(odd, odd)

	odd.status = types.InboundConnectionStatusCodeRejected
	progress, err := h.Progress(t.Context(), connRegion, inboundTestID, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Contains(t, progress.Failure.Message, "REJECTED: the owner rejected it")
	require.Equal(t, native.OutcomeApplied, progress.Failure.Outcome)

	odd.status = types.InboundConnectionStatusCodeDeleted
	_, err = h.Progress(t.Context(), connRegion, inboundTestID, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a connection deleted while the create waits is gone")

	odd.status, odd.noStatus = "", true
	_, err = h.Read(t.Context(), connRegion, inboundTestID)
	require.ErrorIs(t, err, native.ErrNotFound, "a connection without a status isn't accepted")
	resources, err := h.List(t.Context(), connRegion)
	require.NoError(t, err)
	require.Empty(t, resources, "a listed connection AWS doesn't show as accepted is left out")
	odd.noStatus = false

	odd.noAccount = true
	_, err = h.Read(t.Context(), connRegion, inboundTestID)
	require.ErrorContains(t, err, "no account")
	odd.noAccount = false

	odd.noDestination = true
	_, err = h.Read(t.Context(), connRegion, inboundTestID)
	require.ErrorIs(t, err, native.ErrNotFound, "a connection without its destination domain isn't known to be the account's")
	odd.noDestination = false

	f.errs["DescribeInboundConnections"] = inboundFault("ThrottlingException", "Rate exceeded")
	_, err = h.Progress(t.Context(), connRegion, inboundTestID, native.OperationUpdate)
	require.ErrorContains(t, err, "ThrottlingException")
	err = h.Delete(t.Context(), connRegion, inboundTestID)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure, "a read before the delete that fails applied nothing")
	require.True(t, failure.Throttled)
}

// oddInbound answers with what AWS rarely returns.
type oddInbound struct {
	*inboundFake
	status                             types.InboundConnectionStatusCode
	noStatus, noAccount, noDestination bool
}

func (o *oddInbound) DescribeInboundConnections(ctx context.Context, in *opensearch.DescribeInboundConnectionsInput, opts ...func(*opensearch.Options)) (*opensearch.DescribeInboundConnectionsOutput, error) {
	out, err := o.inboundFake.DescribeInboundConnections(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	for i := range out.Connections {
		switch {
		case o.status != "":
			out.Connections[i].ConnectionStatus = &types.InboundConnectionStatus{StatusCode: o.status, Message: aws.String("the owner rejected it")}
		case o.noStatus:
			out.Connections[i].ConnectionStatus = nil
		case o.noDestination:
			out.Connections[i].RemoteDomainInfo = nil
		}
	}
	return out, nil
}

func (o *oddInbound) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, opts ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	if o.noAccount {
		return &sts.GetCallerIdentityOutput{}, nil
	}
	return o.inboundFake.GetCallerIdentity(ctx, in, opts...)
}

// Test_AcceptedInboundConnection_RetriedAccept checks that a create reads the connection after AWS answers a retried
// accept with an error, and finishes when an earlier attempt, whose response was lost, accepted it.
func Test_AcceptedInboundConnection_RetriedAccept(t *testing.T) {
	_, api := newInboundHandler()
	h := NewAcceptedInboundConnection(&lostInboundAccept{inboundFake: api}, api)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: "us-west-2", Properties: inboundProps(inboundTestID)})
	require.NoError(t, err)
	require.Equal(t, inboundTestID, id)
}

// lostInboundAccept applies an accept, then answers as AWS answers the SDK's retry of an accept whose response was
// lost.
type lostInboundAccept struct {
	*inboundFake
}

func (l *lostInboundAccept) AcceptInboundConnection(ctx context.Context, in *opensearch.AcceptInboundConnectionInput, opts ...func(*opensearch.Options)) (*opensearch.AcceptInboundConnectionOutput, error) {
	if _, err := l.inboundFake.AcceptInboundConnection(ctx, in, opts...); err != nil {
		return nil, err
	}
	return nil, &retry.MaxAttemptsError{Attempt: 2, Err: inboundStateFault(aws.ToString(in.ConnectionId), "APPROVED")}
}

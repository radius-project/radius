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
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// endpointTestIdentifier is the identifier of the connection of endpointTestID to endpointTestService.
const endpointTestIdentifier = endpointTestService + "|" + endpointTestID

// endpointConnProps returns the template that accepts the connection of endpointTestID to endpointTestService, with
// changes, where a nil value removes the property.
func endpointConnProps(changes map[string]any) map[string]any {
	return with(endpointConnTemplate(endpointTestService, endpointTestID), changes)
}

func newEndpointConnHandler() (*AcceptedVPCEndpointConnection, *endpointFake) {
	store := awsfake.NewCloudControl()
	addEndpointConnections(store)
	f := newEndpointFake(store)
	return NewAcceptedVPCEndpointConnection(f), f
}

func Test_Suite_AcceptedVPCEndpointConnection(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    acceptedEndpointConnType,
		Schema:      handWritten(t, "aws-ec2-acceptedvpcendpointconnection.json"),
		Metadata:    handWritten(t, "aws-ec2-acceptedvpcendpointconnection.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addEndpointConnections(store)
			return NewAcceptedVPCEndpointConnection(newEndpointFake(store))
		},
		Properties:       endpointConnProps(nil),
		Identifier:       endpointTestIdentifier,
		Changed:          endpointConnProps(nil),
		CreateOnlyChange: endpointConnProps(map[string]any{"VpcEndpointId": endpointTestOther}),
		IdentifierProperties: func(identifier string) map[string]any {
			service, endpoint, _ := strings.Cut(identifier, "|")
			return endpointConnTemplate(service, endpoint)
		},
		Invalid: []map[string]any{
			endpointConnProps(map[string]any{"ServiceId": "vpce-svc-0123456789ABCDEF0"}),
			endpointConnProps(map[string]any{"ServiceId": "VPCE-SVC-0123456789abcdef0"}),
			endpointConnProps(map[string]any{"ServiceId": "vpce-svc-0123456789abcdef01"}),
			endpointConnProps(map[string]any{"ServiceId": "vpce-0123456789abcdef0"}),
			endpointConnProps(map[string]any{"ServiceId": "com.amazonaws.vpce.us-west-2.vpce-svc-0123456789abcdef0"}),
			endpointConnProps(map[string]any{"VpcEndpointId": "vpce-0123456789ABCDEF0"}),
			endpointConnProps(map[string]any{"VpcEndpointId": "vpce-svc-0123456789abcdef0"}),
			endpointConnProps(map[string]any{"VpcEndpointId": "vpce-0123"}),
			endpointConnProps(map[string]any{"VpcEndpointId": 7}),
		},
		EmptyRejected:  []string{"ServiceId", "VpcEndpointId"},
		BusyOperations: []native.Operation{native.OperationCreate},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			identifier, _ := handler.(*AcceptedVPCEndpointConnection).Identifier(properties)
			return handler.(*AcceptedVPCEndpointConnection).api.(*endpointFake).hold(identifier)
		},
		API: acceptedEndpointConnAPI,
	})
}

func Test_AcceptedVPCEndpointConnection_Identifier(t *testing.T) {
	h, _ := newEndpointConnHandler()
	id, err := h.Identifier(endpointConnProps(nil))
	require.NoError(t, err)
	require.Equal(t, endpointTestIdentifier, id)
	for _, name := range []string{"ServiceId", "VpcEndpointId"} {
		id, err = h.Identifier(endpointConnProps(map[string]any{name: nil}))
		require.NoError(t, err)
		require.Empty(t, id, "a template without %s gives no identifier", name)
	}
	for _, identifier := range []string{endpointTestService, endpointTestService + "|", "|" + endpointTestID, endpointTestIdentifier + "|x", "VPCE-SVC-0123456789abcdef0|" + endpointTestID} {
		_, err = h.Read(t.Context(), testRegion, identifier)
		requireOutcome(t, err, native.OutcomeRejected, true)
	}
}

func Test_AcceptedVPCEndpointConnection_Create(t *testing.T) {
	h, api := newEndpointConnHandler()
	id, err := h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.NoError(t, err)
	require.Equal(t, endpointTestIdentifier, id)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "pending", Waiting: "available"}, progress)

	id, err = h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.NoError(t, err, "accepting an accepted connection changes nothing")
	require.Equal(t, endpointTestIdentifier, id)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"ServiceId":               endpointTestService,
		"VpcEndpointId":           endpointTestID,
		"VpcEndpointOwner":        endpointTestOwner,
		"VpcEndpointConnectionId": "vpce-con-0123456789abcdef0",
	}, properties)
	for range endpointPendingReads {
		_, _ = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	}
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Nil(t, progress.Failure)
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true, State: "available"}, progress)

	id, err = h.Create(t.Context(), createRequest(endpointConnProps(map[string]any{"VpcEndpointId": endpointTestRejected})))
	require.NoError(t, err, "AWS accepts a connection rejected a while ago again")
	require.Equal(t, endpointTestService+"|"+endpointTestRejected, id)

	for name, tc := range map[string]struct {
		properties map[string]any
		code       string
	}{
		"missing service":  {endpointConnProps(map[string]any{"ServiceId": endpointTestMissingService}), endpointServiceNotFound},
		"deleted endpoint": {endpointConnProps(map[string]any{"VpcEndpointId": endpointTestDeleted}), endpointNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			id, err := h.Create(t.Context(), createRequest(tc.properties))
			require.Empty(t, id, "AWS accepted nothing")
			require.ErrorContains(t, err, tc.code)
			requireOutcome(t, err, native.OutcomeRejected, true)
		})
	}

	_, err = h.Create(t.Context(), createRequest(map[string]any{"ServiceId": endpointTestService}))
	requireOutcome(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), createRequest(endpointConnProps(map[string]any{"ServiceId": "x"})))
	requireOutcome(t, err, native.OutcomeRejected, true)

	// AWS answers an accept of an endpoint the requester is deleting with success, so the read before it fails the
	// deploy, and the accept is never sent.
	accepts := api.calls["AcceptVpcEndpointConnections"]
	id, err = h.Create(t.Context(), createRequest(endpointConnProps(map[string]any{"VpcEndpointId": endpointTestDeleting})))
	require.Empty(t, id)
	require.ErrorContains(t, err, "is deleting the VPC endpoint")
	requireOutcome(t, err, native.OutcomeRejected, true)
	require.Equal(t, accepts, api.calls["AcceptVpcEndpointConnections"])

	// A read that fails sends nothing either.
	for _, tc := range []struct {
		name   string
		err    error
		client bool
	}{
		{"access denied", tgwFault("UnauthorizedOperation", "You are not authorized to perform this operation."), true},
		{"server error", errors.New("connection reset"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api.errs["DescribeVpcEndpointConnections"] = tc.err
			id, err := h.Create(t.Context(), createRequest(endpointConnProps(map[string]any{"VpcEndpointId": endpointTestOther})))
			require.Empty(t, id, "UCP keeps nothing")
			require.ErrorContains(t, err, tc.err.Error())
			require.Equal(t, tc.client, errors.As(err, new(*native.Failure)), "an AWS 4xx is the request's fault")
			require.Equal(t, accepts, api.calls["AcceptVpcEndpointConnections"])
		})
	}
	api.errs["DescribeVpcEndpointConnections"] = nil

	// A connection AWS failed takes no accept.
	addEndpointConnection(api.store, endpointTestOther, endpointFailedState)
	id, err = h.Create(t.Context(), createRequest(endpointConnProps(map[string]any{"VpcEndpointId": endpointTestOther})))
	require.Empty(t, id)
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// Test_AcceptedVPCEndpointConnection_Busy checks that an accept of an endpoint AWS keeps busy after a reject is not
// ready, and takes once AWS frees it.
func Test_AcceptedVPCEndpointConnection_Busy(t *testing.T) {
	h, _ := newEndpointConnHandler()
	_, err := h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), testRegion, endpointTestIdentifier))
	id, err := h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.Empty(t, id)
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, endpointTestID)
	id, err = h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.NoError(t, err)
	require.Equal(t, endpointTestIdentifier, id)
}

func Test_AcceptedVPCEndpointConnection_CreateFails(t *testing.T) {
	h, api := newEndpointConnHandler()
	api.errs["AcceptVpcEndpointConnections"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.Equal(t, endpointTestIdentifier, id, "AWS may have accepted the connection")
	require.False(t, errors.As(err, new(*native.Failure)))

	api.errs["AcceptVpcEndpointConnections"] = tgwFault("RequestLimitExceeded", "Request limit exceeded.")
	id, err = h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.Empty(t, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

func Test_AcceptedVPCEndpointConnection_Read(t *testing.T) {
	h, api := newEndpointConnHandler()
	for _, endpoint := range []string{endpointTestID, endpointTestRejected, endpointTestDeleting, endpointTestDeleted} {
		_, err := h.Read(t.Context(), testRegion, endpointTestService+"|"+endpoint)
		require.ErrorIs(t, err, native.ErrNotFound, "the connection of %s isn't accepted", endpoint)
	}
	_, err := h.Read(t.Context(), testRegion, endpointTestMissingService+"|"+endpointTestID)
	require.ErrorIs(t, err, native.ErrNotFound)

	_, err = h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.NoError(t, err)
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	require.Equal(t, endpointTestIdentifier, resources[0].Identifier)
	require.Equal(t, endpointTestOwner, resources[0].Properties["VpcEndpointOwner"])

	api.errs["DescribeVpcEndpointConnections"] = tgwFault("RequestLimitExceeded", "Request limit exceeded.")
	_, err = h.Read(t.Context(), testRegion, endpointTestIdentifier)
	require.ErrorContains(t, err, "RequestLimitExceeded")
	_, err = h.Progress(t.Context(), testRegion, endpointTestIdentifier, native.OperationCreate)
	require.ErrorContains(t, err, "RequestLimitExceeded")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "RequestLimitExceeded")
}

func Test_AcceptedVPCEndpointConnection_Update(t *testing.T) {
	h, api := newEndpointConnHandler()
	_, err := h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.NoError(t, err)
	current, err := h.Read(t.Context(), testRegion, endpointTestIdentifier)
	require.NoError(t, err)
	calls := len(api.calls)
	require.NoError(t, h.Update(t.Context(), updateRequest(t, endpointTestIdentifier, current, endpointConnProps(nil))))
	require.Len(t, api.calls, calls, "an update makes no call")
}

func Test_AcceptedVPCEndpointConnection_Delete(t *testing.T) {
	h, api := newEndpointConnHandler()
	for _, endpoint := range []string{endpointTestID, endpointTestRejected, endpointTestDeleted} {
		require.ErrorIs(t, h.Delete(t.Context(), testRegion, endpointTestService+"|"+endpoint), native.ErrNotFound, "the connection of %s has no acceptance to delete", endpoint)
	}
	require.Zero(t, api.calls["RejectVpcEndpointConnections"])

	_, err := h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.NoError(t, err)
	progress, err := h.Progress(t.Context(), testRegion, endpointTestIdentifier, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "pending", Waiting: "rejected"}, progress)
	require.NoError(t, h.Delete(t.Context(), testRegion, endpointTestIdentifier))
	_, err = h.Progress(t.Context(), testRegion, endpointTestIdentifier, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Progress(t.Context(), testRegion, endpointTestIdentifier, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a rejected connection reads as gone")

	for name, tc := range map[string]struct {
		items []types.UnsuccessfulItem
		err   error
		check func(t *testing.T, err error)
	}{
		"endpoint deleted since the read": {items: []types.UnsuccessfulItem{endpointMissing(endpointTestID)}, check: func(t *testing.T, err error) {
			require.ErrorIs(t, err, native.ErrNotFound)
		}},
		"another error for the endpoint": {items: []types.UnsuccessfulItem{endpointItem(endpointTestID, "InvalidParameter", "no")}, check: func(t *testing.T, err error) {
			requireOutcome(t, err, native.OutcomeRejected, true)
		}},
		"the call fails": {err: tgwFault("UnauthorizedOperation", "no"), check: func(t *testing.T, err error) {
			require.ErrorContains(t, err, "UnauthorizedOperation")
			requireOutcome(t, err, native.OutcomeRejected, true)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h, api := newEndpointConnHandler()
			_, err := h.Create(t.Context(), createRequest(endpointConnProps(nil)))
			require.NoError(t, err)
			racing := &AcceptedVPCEndpointConnection{api: &endpointRejectAnswer{endpointFake: api, items: tc.items, err: tc.err}}
			tc.check(t, racing.Delete(t.Context(), testRegion, endpointTestIdentifier))
		})
	}

	h, api = newEndpointConnHandler()
	_, err = h.Create(t.Context(), createRequest(endpointConnProps(nil)))
	require.NoError(t, err)
	addEndpointConnection(api.store, endpointTestID, endpointFailedState)
	progress, err = h.Progress(t.Context(), testRegion, endpointTestIdentifier, native.OperationCreate)
	require.NoError(t, err)
	require.NotNil(t, progress.Failure)
	require.Equal(t, native.OutcomeApplied, progress.Failure.Outcome)
}

// endpointRejectAnswer answers a reject with items, or err, instead of rejecting.
type endpointRejectAnswer struct {
	*endpointFake
	items []types.UnsuccessfulItem
	err   error
}

func (r *endpointRejectAnswer) RejectVpcEndpointConnections(ctx context.Context, in *awsec2.RejectVpcEndpointConnectionsInput, opts ...func(*awsec2.Options)) (*awsec2.RejectVpcEndpointConnectionsOutput, error) {
	if r.err != nil {
		return nil, r.err
	}
	r.store.Remove(acceptedEndpointConnType, aws.ToString(in.ServiceId)+"|"+in.VpcEndpointIds[0])
	return &awsec2.RejectVpcEndpointConnectionsOutput{Unsuccessful: r.items}, nil
}

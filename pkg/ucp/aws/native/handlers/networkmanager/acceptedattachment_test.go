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

package networkmanager

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	networkmanagersdk "github.com/aws/aws-sdk-go-v2/service/networkmanager"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// handWritten returns the hand-written schema or metadata file.
func handWritten(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

// attachmentProps returns the template that accepts attachmentTestID, with changes, where a nil value removes the
// property.
func attachmentProps(changes map[string]any) map[string]any {
	out := map[string]any{"AttachmentId": attachmentTestID}
	maps.Copy(out, changes)
	return out
}

func createRequest(properties map[string]any) native.CreateRequest {
	return native.CreateRequest{Region: attachmentTestRegion, Properties: properties, ClientToken: "11111111-2222-3333-4444-555555555555"}
}

func newAttachmentHandler() (*AcceptedAttachment, *attachmentFake) {
	store := awsfake.NewCloudControl()
	addAttachmentRequests(store)
	f := newAttachmentFake(store)
	return NewAcceptedAttachment(f, f), f
}

func Test_Suite_AcceptedAttachment(t *testing.T) {
	nativetest.Run(t, attachmentSuite(t))
}

// attachmentSuite returns the shared suite's description of the type.
func attachmentSuite(t *testing.T) nativetest.Suite {
	return nativetest.Suite{
		TypeName:    acceptedAttachmentType,
		Schema:      handWritten(t, "aws-networkmanager-acceptedattachment.json"),
		Metadata:    handWritten(t, "aws-networkmanager-acceptedattachment.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addAttachmentRequests(store)
			f := newAttachmentFake(store)
			return NewAcceptedAttachment(f, f)
		},
		IdentifierProperty: "AttachmentId",
		Properties:         attachmentProps(nil),
		Identifier:         attachmentTestID,
		// Nothing can change after the accept.
		Changed:          attachmentProps(nil),
		CreateOnlyChange: attachmentProps(map[string]any{"AttachmentId": attachmentTestOther}),
		// An attachment deleted outside Radius can't be accepted again.
		CreateFails: true,
		Invalid: []map[string]any{
			attachmentProps(map[string]any{"AttachmentId": "attachment-0123456789ABCDEF0"}),
			attachmentProps(map[string]any{"AttachmentId": "attachment-0123456"}),
			attachmentProps(map[string]any{"AttachmentId": "attachment-0123456789abcdef01"}),
			attachmentProps(map[string]any{"AttachmentId": "attachment-ghijklmn"}),
			attachmentProps(map[string]any{"AttachmentId": "vpc-0123456789abcdef0"}),
			attachmentProps(map[string]any{"AttachmentId": 7}),
		},
		EmptyRejected: []string{"AttachmentId"},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			return handler.(*AcceptedAttachment).api.(*attachmentFake).hold(attachmentTestCoreNetwork)
		},
		// Only an accept waits for the core network: the update changes nothing, and AWS takes a delete while the core
		// network is busy.
		BusyOperations: []native.Operation{native.OperationCreate},
		API:            acceptedAttachmentAPI,
	}
}

// Test_AcceptedAttachment_PendingTagAcceptance checks that a deploy of an accepted attachment whose move to another
// segment waits for the core network owner never approves the move, and shows it.
func Test_AcceptedAttachment_PendingTagAcceptance(t *testing.T) {
	var api *attachmentFake
	s := attachmentSuite(t)
	s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		addAttachmentRequests(store)
		api = newAttachmentFake(store)
		return NewAcceptedAttachment(api, api)
	}
	h := func() *AcceptedAttachment { return NewAcceptedAttachment(api, api) }
	pending := func(t *testing.T) {
		t.Helper()
		properties, err := h().Read(t.Context(), attachmentTestRegion, attachmentTestID)
		require.NoError(t, err)
		require.Equal(t, "PENDING_TAG_ACCEPTANCE", properties["State"])
		require.Equal(t, "shared", properties["SegmentName"])
		require.Equal(t, map[string]any{"SegmentName": "production", "AttachmentPolicyRuleNumber": 200}, properties["ProposedSegmentChange"])
		progress, err := h().Progress(t.Context(), attachmentTestRegion, attachmentTestID, native.OperationCreate)
		require.NoError(t, err)
		require.True(t, progress.Done, "a create doesn't wait for the core network owner's decision")
		require.Nil(t, progress.Failure)
	}

	t.Run("redeploy", func(t *testing.T) {
		d := nativetest.NewDeployment(t, s)
		d.Deploy(attachmentProps(nil))
		properties, err := h().Read(t.Context(), attachmentTestRegion, attachmentTestID)
		require.NoError(t, err)
		require.Equal(t, "AVAILABLE", properties["State"])
		require.NotContains(t, properties, "ProposedSegmentChange")
		api.proposeSegment(attachmentTestID, "production")
		accepts := api.calls["AcceptAttachment"]
		d.Deploy(attachmentProps(nil))
		require.Equal(t, accepts, api.calls["AcceptAttachment"], "a deploy doesn't approve the move")
		pending(t)
	})

	t.Run("take-over", func(t *testing.T) {
		d := nativetest.NewDeployment(t, s)
		require.NoError(t, acceptAttachment(attachmentTestID)(t.Context(), api))
		require.NoError(t, readAttachments(2*attachmentCreatingReads)(t.Context(), api))
		api.proposeSegment(attachmentTestID, "production")
		accepts := api.calls["AcceptAttachment"]
		d.Deploy(attachmentProps(nil))
		require.Equal(t, accepts, api.calls["AcceptAttachment"], "a deploy doesn't approve the move")
		pending(t)
	})

	t.Run("approved outside Radius", func(t *testing.T) {
		d := nativetest.NewDeployment(t, s)
		d.Deploy(attachmentProps(nil))
		api.proposeSegment(attachmentTestID, "production")
		require.NoError(t, acceptAttachment(attachmentTestID)(t.Context(), api), "AWS approves the move with AcceptAttachment")
		properties, err := h().Read(t.Context(), attachmentTestRegion, attachmentTestID)
		require.NoError(t, err)
		require.Equal(t, "production", properties["SegmentName"])
		require.NotContains(t, properties, "ProposedSegmentChange")
	})
}

func Test_AcceptedAttachment_Create(t *testing.T) {
	h, api := newAttachmentHandler()
	id, err := h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	require.Equal(t, attachmentTestID, id)
	progress, err := h.Progress(t.Context(), attachmentTestRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "CREATING", Waiting: "AVAILABLE"}, progress)

	calls := api.calls["ListAttachments"]
	id, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err, "an accept of an attachment AWS already accepted reads it and succeeds")
	require.Equal(t, attachmentTestID, id)
	require.Greater(t, api.calls["ListAttachments"], calls)
	properties, err := h.Read(t.Context(), attachmentTestRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"AttachmentId":   attachmentTestID,
		"AttachmentType": "VPC",
		"CoreNetworkId":  attachmentTestCoreNetwork,
		"CoreNetworkArn": "arn:aws:networkmanager::" + attachmentTestAccount + ":core-network/" + attachmentTestCoreNetwork,
		"OwnerAccountId": attachmentTestRequester,
		"ResourceArn":    "arn:aws:ec2:" + attachmentTestRegion + ":" + attachmentTestRequester + ":vpc/vpc-0aaaaaaaaaaaaaaa1",
		"EdgeLocation":   attachmentTestRegion,
		"SegmentName":    "shared",
		"State":          "PENDING_NETWORK_UPDATE",
	}, properties)
	for range 2 * attachmentCreatingReads {
		_, _ = h.Progress(t.Context(), attachmentTestRegion, id, native.OperationCreate)
	}
	progress, err = h.Progress(t.Context(), attachmentTestRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Nil(t, progress.Failure)

	// A slice, not a map, so a failure names the case.
	for _, tc := range []struct{ name, id, code string }{
		{"missing", attachmentTestMissing, acceptedAttachmentNotFound},
		{"rejected", attachmentTestRejected, attachmentInvalid},
		{"another account's core network", attachmentTestOutbound, attachmentAccessDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := h.Create(t.Context(), createRequest(attachmentProps(map[string]any{"AttachmentId": tc.id})))
			require.Empty(t, id, "AWS accepted nothing")
			require.ErrorContains(t, err, tc.code)
			requireOutcome(t, err, native.OutcomeRejected, true)
		})
	}

	_, err = h.Create(t.Context(), createRequest(map[string]any{}))
	requireOutcome(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), createRequest(attachmentProps(map[string]any{"AttachmentId": "attachment-ABC"})))
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// requireOutcome checks that err is a failure with outcome, and whether it is a client error.
func requireOutcome(t *testing.T, err error, outcome native.Outcome, client bool) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, client, failure.ClientError, failure.Message)
}

// Test_AcceptedAttachment_Busy checks that an accept while the core network is busy waits for it, and a delete
// doesn't.
func Test_AcceptedAttachment_Busy(t *testing.T) {
	h, api := newAttachmentHandler()
	free := api.hold(attachmentTestCoreNetwork)
	id, err := h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.Empty(t, id)
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	require.Contains(t, notReady.Reason, attachmentTestCoreNetwork)
	free()

	// AWS rejects the accept for the busy core network, but the read of the core network fails, such as for a role
	// without networkmanager:GetCoreNetwork, or a throttle. The failure names both errors, and the accept applied
	// nothing.
	free = api.hold(attachmentTestCoreNetwork)
	for _, tc := range []struct {
		name      string
		readErr   error
		client    bool
		throttled bool
	}{
		{"access denied", attachmentFault(http.StatusForbidden, attachmentAccessDenied, "not authorized to perform: networkmanager:GetCoreNetwork"), true, false},
		{"throttled", attachmentFault(http.StatusTooManyRequests, "ThrottlingException", "Rate exceeded"), false, true},
		{"a 4xx the model doesn't list", &smithy.OperationError{ServiceID: "NetworkManager", OperationName: "GetCoreNetwork", Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: "UnrecognizedClientException", Message: "not recognized"},
		}}, true, false},
		{"server error", attachmentFault(http.StatusInternalServerError, "InternalServerException", "failed"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api.errs["GetCoreNetwork"] = tc.readErr
			id, err := h.Create(t.Context(), createRequest(attachmentProps(nil)))
			require.Empty(t, id)
			require.False(t, errors.As(err, new(*native.NotReady)))
			require.ErrorContains(t, err, "Core network state is invalid")
			require.ErrorContains(t, err, tc.readErr.Error())
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, native.OutcomeRejected, failure.Outcome)
			require.Equal(t, tc.client, failure.ClientError)
			require.Equal(t, tc.throttled, failure.Throttled)
		})
	}
	api.errs["GetCoreNetwork"] = nil
	free()

	// A run against real AWS rejected an accept for the core network's state once GetCoreNetwork already read it as
	// AVAILABLE, at the end of a change. AWS's message names the core network's state, so the create still waits.
	api.errs["AcceptAttachment"] = attachmentFault(http.StatusBadRequest, attachmentInvalid, "Core network state is invalid. core network id: "+attachmentTestCoreNetwork)
	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	var finishing *native.NotReady
	require.ErrorAs(t, err, &finishing)
	require.Contains(t, finishing.Reason, "was finishing a change")

	// Another ValidationException for an attachment still pending acceptance, with the core network AVAILABLE, stands.
	api.errs["AcceptAttachment"] = attachmentFault(http.StatusBadRequest, attachmentInvalid, "Segment is not valid")
	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.ErrorContains(t, err, "Segment is not valid")
	requireOutcome(t, err, native.OutcomeRejected, true)
	api.errs["AcceptAttachment"] = nil

	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	free = api.hold(attachmentTestCoreNetwork)
	require.NoError(t, h.Delete(t.Context(), attachmentTestRegion, attachmentTestID))
	free()
}

// Test_AcceptedAttachment_CreateFails checks what a create returns when the accept's outcome is unknown, or AWS
// throttles it.
func Test_AcceptedAttachment_CreateFails(t *testing.T) {
	h, api := newAttachmentHandler()
	api.errs["AcceptAttachment"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.Equal(t, attachmentTestID, id, "AWS may have accepted the attachment")
	require.False(t, errors.As(err, new(*native.Failure)))

	api.errs["AcceptAttachment"] = attachmentFault(http.StatusTooManyRequests, "ThrottlingException", "Rate exceeded")
	id, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.Empty(t, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

func Test_AcceptedAttachment_Read(t *testing.T) {
	h, api := newAttachmentHandler()
	for _, id := range []string{attachmentTestID, attachmentTestRejected, attachmentTestMissing} {
		_, err := h.Read(t.Context(), attachmentTestRegion, id)
		require.ErrorIs(t, err, native.ErrNotFound, "%s isn't accepted", id)
	}
	addAttachmentRequest(api.store, attachmentTestOutbound, attachmentTestOtherCoreNetwork, attachmentTestRequester, attachmentTestAccount, attachmentAcceptedState)
	api.store.Put(acceptedAttachmentType, attachmentTestOutbound, map[string]any{"AttachmentId": attachmentTestOutbound})
	_, err := h.Read(t.Context(), attachmentTestRegion, attachmentTestOutbound)
	require.ErrorIs(t, err, native.ErrNotFound, "the account made the attachment to another account's core network")

	_, err = h.Read(t.Context(), attachmentTestRegion, "attachment-ABC")
	requireOutcome(t, err, native.OutcomeRejected, true)

	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	api.errs["GetCallerIdentity"] = errors.New("sts down")
	_, err = h.Read(t.Context(), attachmentTestRegion, attachmentTestID)
	require.ErrorContains(t, err, "sts down")
	_, err = h.List(t.Context(), attachmentTestRegion)
	require.ErrorContains(t, err, "sts down")
	_, err = h.Progress(t.Context(), attachmentTestRegion, attachmentTestID, native.OperationCreate)
	require.ErrorContains(t, err, "sts down")
	api.errs["GetCallerIdentity"] = nil
	api.errs["ListAttachments"] = attachmentFault(http.StatusTooManyRequests, "ThrottlingException", "Rate exceeded")
	_, err = h.List(t.Context(), attachmentTestRegion)
	require.ErrorContains(t, err, "ThrottlingException")
	_, err = h.Read(t.Context(), attachmentTestRegion, attachmentTestID)
	require.ErrorContains(t, err, "ThrottlingException")
	api.errs["ListAttachments"] = nil

	resources, err := h.List(t.Context(), attachmentTestRegion)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	require.Equal(t, attachmentTestID, resources[0].Identifier)

	gateway := api.store.Resource(attachmentRequestType, attachmentTestOther)
	gateway["EdgeLocations"] = []any{"us-west-2", "us-east-1"}
	api.store.Put(attachmentRequestType, attachmentTestOther, gateway)
	_, err = h.Create(t.Context(), createRequest(attachmentProps(map[string]any{"AttachmentId": attachmentTestOther})))
	require.NoError(t, err)
	properties, err := h.Read(t.Context(), attachmentTestRegion, attachmentTestOther)
	require.NoError(t, err)
	require.Equal(t, "DIRECT_CONNECT_GATEWAY", properties["AttachmentType"])
	require.Equal(t, []any{"us-west-2", "us-east-1"}, properties["EdgeLocations"])
	require.NotContains(t, properties, "EdgeLocation")
}

// Test_AcceptedAttachment_Progress checks the progress of an attachment AWS failed or rejected, and of an update.
func Test_AcceptedAttachment_Progress(t *testing.T) {
	h, api := newAttachmentHandler()
	progress, err := h.Progress(t.Context(), attachmentTestRegion, attachmentTestRejected, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.NotNil(t, progress.Failure)
	require.Contains(t, progress.Failure.Message, "REJECTED")

	_, err = h.Progress(t.Context(), attachmentTestRegion, attachmentTestID, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "an attachment pending acceptance isn't accepted")
	_, err = h.Progress(t.Context(), attachmentTestRegion, attachmentTestRejected, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound, "a rejected attachment has no acceptance to delete")

	failed := api.store.Resource(attachmentRequestType, attachmentTestOther)
	failed["State"] = string(types.AttachmentStateFailed)
	failed["Error"] = "The subnet doesn't exist."
	api.store.Put(attachmentRequestType, attachmentTestOther, failed)
	progress, err = h.Progress(t.Context(), attachmentTestRegion, attachmentTestOther, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Contains(t, progress.Failure.Message, "SUBNET_NOT_FOUND: The subnet doesn't exist.")

	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	progress, err = h.Progress(t.Context(), attachmentTestRegion, attachmentTestID, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: attachmentTestRegion, Identifier: attachmentTestID, Desired: attachmentProps(nil)}))
	require.Error(t, h.Update(t.Context(), native.UpdateRequest{Region: attachmentTestRegion, Identifier: attachmentTestID, Desired: attachmentProps(map[string]any{"AttachmentId": 1})}))
	require.Zero(t, api.calls["DeleteAttachment"])
}

func Test_AcceptedAttachment_Delete(t *testing.T) {
	h, api := newAttachmentHandler()
	require.ErrorIs(t, h.Delete(t.Context(), attachmentTestRegion, attachmentTestID), native.ErrNotFound, "an attachment pending acceptance has no acceptance to delete")
	require.ErrorIs(t, h.Delete(t.Context(), attachmentTestRegion, attachmentTestMissing), native.ErrNotFound)
	require.Zero(t, api.calls["DeleteAttachment"])

	_, err := h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), attachmentTestRegion, attachmentTestID))
	progress, err := h.Progress(t.Context(), attachmentTestRegion, attachmentTestID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "DELETING", Waiting: "deleted"}, progress)
	for range attachmentDeletingReads {
		_, _ = h.Progress(t.Context(), attachmentTestRegion, attachmentTestID, native.OperationDelete)
	}
	_, err = h.Progress(t.Context(), attachmentTestRegion, attachmentTestID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Progress(t.Context(), attachmentTestRegion, attachmentTestMissing, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	// The attachment owner deletes the attachment between the read and the delete call.
	h, api = newAttachmentHandler()
	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	racing := &AcceptedAttachment{api: &deletedOnDelete{attachmentFake: api}, accounts: api}
	require.ErrorIs(t, racing.Delete(t.Context(), attachmentTestRegion, attachmentTestID), native.ErrNotFound)

	h, api = newAttachmentHandler()
	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	api.errs["DeleteAttachment"] = attachmentFault(http.StatusForbidden, attachmentAccessDenied, "no")
	err = h.Delete(t.Context(), attachmentTestRegion, attachmentTestID)
	require.ErrorContains(t, err, attachmentAccessDenied)
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// deletedOnDelete answers a delete as if the attachment owner deleted the attachment just before it.
type deletedOnDelete struct {
	*attachmentFake
}

func (d *deletedOnDelete) DeleteAttachment(ctx context.Context, in *networkmanagersdk.DeleteAttachmentInput, opts ...func(*networkmanagersdk.Options)) (*networkmanagersdk.DeleteAttachmentOutput, error) {
	d.store.Remove(acceptedAttachmentType, aws.ToString(in.AttachmentId))
	return nil, attachmentStateInvalid()
}

// Test_AcceptedAttachment_Endpoint checks that the SDK sends a call in any Region of the aws partition to Network
// Manager's endpoint in us-west-2, so the handler reaches the global service whatever the request's Region.
func Test_AcceptedAttachment_Endpoint(t *testing.T) {
	for _, region := range []string{"us-west-2", "us-east-1", "eu-west-1", "ap-southeast-2"} {
		endpoint, err := networkmanagersdk.NewDefaultEndpointResolverV2().ResolveEndpoint(t.Context(), networkmanagersdk.EndpointParameters{Region: aws.String(region)})
		require.NoError(t, err)
		require.Equal(t, url.URL{Scheme: "https", Host: "networkmanager.us-west-2.amazonaws.com"}, endpoint.URI, region)
	}
}

// Test_DeleteReadRejected checks that a delete whose read before the call fails with a 4xx AWS's model doesn't list,
// whose fault the SDK leaves unknown, is a client failure that applied nothing, so UCP answers 400 rather than 500.
func Test_DeleteReadRejected(t *testing.T) {
	h, api := newAttachmentHandler()
	api.errs["ListAttachments"] = &smithy.OperationError{
		ServiceID:     "NetworkManager",
		OperationName: "ListAttachments",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"},
		},
	}
	err := h.Delete(t.Context(), attachmentTestRegion, attachmentTestID)
	require.ErrorContains(t, err, "AccessDeniedException")
	requireOutcome(t, err, native.OutcomeRejected, true)
}

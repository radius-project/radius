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
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// tgwPeeringProps returns the template that accepts tgwPeeringTestID, with changes, where a nil value removes the
// property.
func tgwPeeringProps(changes map[string]any) map[string]any {
	return with(map[string]any{"TransitGatewayAttachmentId": tgwPeeringTestID}, changes)
}

func newTgwPeeringHandler() (*AcceptedTransitGatewayPeeringAttachment, *tgwFake) {
	store := awsfake.NewCloudControl()
	addTgwPeerings(store)
	f := newTgwFake(store)
	return NewAcceptedTransitGatewayPeeringAttachment(f, f), f
}

func Test_Suite_AcceptedTransitGatewayPeeringAttachment(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    acceptedTgwPeeringType,
		Schema:      handWritten(t, "aws-ec2-acceptedtransitgatewaypeeringattachment.json"),
		Metadata:    handWritten(t, "aws-ec2-acceptedtransitgatewaypeeringattachment.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addTgwPeerings(store)
			f := newTgwFake(store)
			return NewAcceptedTransitGatewayPeeringAttachment(f, f)
		},
		IdentifierProperty: "TransitGatewayAttachmentId",
		Properties:         tgwPeeringProps(nil),
		Identifier:         tgwPeeringTestID,
		Changed:            tgwPeeringProps(nil),
		CreateOnlyChange:   tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": tgwPeeringTestOther}),
		// A peering deleted outside Radius can't be accepted again.
		CreateFails: true,
		Invalid: []map[string]any{
			tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-0123456789ABCDEF0"}),
			tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": "TGW-ATTACH-0123456789abcdef0"}),
			tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-01234567"}),
			tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-0123456789abcdef01"}),
			tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": "tgw-0123456789abcdef0"}),
			tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": 7}),
		},
		EmptyRejected: []string{"TransitGatewayAttachmentId"},
		API:           acceptedTgwPeeringAPI,
	})
}

func Test_AcceptedTransitGatewayPeeringAttachment_Create(t *testing.T) {
	h, api := newTgwPeeringHandler()
	id, err := h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.NoError(t, err)
	require.Equal(t, tgwPeeringTestID, id)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "pending", Waiting: "available"}, progress)

	accepts := api.calls["AcceptTransitGatewayPeeringAttachment"]
	id, err = h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.NoError(t, err, "AWS answers the accept of an accepted attachment with IncorrectState, which the read shows was an earlier accept")
	require.Equal(t, tgwPeeringTestID, id)
	require.Equal(t, accepts+1, api.calls["AcceptTransitGatewayPeeringAttachment"])
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"TransitGatewayAttachmentId": tgwPeeringTestID,
		"AccepterTgwInfo":            map[string]any{"TransitGatewayId": tgwTestTgw, "OwnerId": tgwTestAccount, "Region": testRegion},
		"RequesterTgwInfo":           map[string]any{"TransitGatewayId": tgwTestOtherTgw, "OwnerId": tgwTestOther, "Region": testRegion},
	}, properties)
	for range tgwPendingReads {
		_, _ = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	}
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Nil(t, progress.Failure)
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true, State: "available"}, progress)

	// A slice, not a map: the deleted case deletes tgwPeeringTestID.
	for _, tc := range []struct {
		name, id, code string
	}{
		{"missing", tgwTestMissing, tgwAttachmentNotFound},
		{"rejected", tgwPeeringTestRejected, tgwAttachmentState},
		{"requester's side", tgwPeeringTestSource, tgwPeeringSource},
		{"another accepter", tgwPeeringTestOutbound, tgwPeeringSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := h.Create(t.Context(), createRequest(tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": tc.id})))
			require.Empty(t, id, "AWS accepted nothing")
			require.ErrorContains(t, err, tc.code)
			requireOutcome(t, err, native.OutcomeRejected, true)
		})
	}

	require.NoError(t, h.Delete(t.Context(), testRegion, tgwPeeringTestID))
	id, err = h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.Empty(t, id, "a deleted peering can't be accepted again")
	require.ErrorContains(t, err, tgwAttachmentState)

	_, err = h.Create(t.Context(), createRequest(map[string]any{}))
	requireOutcome(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), createRequest(tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-1"})))
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// Test_AcceptedTransitGatewayPeeringAttachment_CreateFails checks what a create returns when the accept's outcome is
// unknown, or AWS throttles it.
func Test_AcceptedTransitGatewayPeeringAttachment_CreateFails(t *testing.T) {
	h, api := newTgwPeeringHandler()
	api.errs["AcceptTransitGatewayPeeringAttachment"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.Equal(t, tgwPeeringTestID, id, "AWS may have accepted the attachment")
	require.False(t, errors.As(err, new(*native.Failure)))

	api.errs["AcceptTransitGatewayPeeringAttachment"] = tgwFault("RequestLimitExceeded", "Request limit exceeded.")
	id, err = h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.Empty(t, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)

	// The read after IncorrectState fails, so AWS's answer stands.
	api.errs["AcceptTransitGatewayPeeringAttachment"] = nil
	api.errs["DescribeTransitGatewayPeeringAttachments"] = tgwFault("RequestLimitExceeded", "Request limit exceeded.")
	id, err = h.Create(t.Context(), createRequest(tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": tgwPeeringTestRejected})))
	require.Empty(t, id)
	require.ErrorContains(t, err, tgwAttachmentState)
}

func Test_AcceptedTransitGatewayPeeringAttachment_Read(t *testing.T) {
	h, api := newTgwPeeringHandler()
	for _, id := range []string{tgwPeeringTestID, tgwPeeringTestRejected, tgwPeeringTestOutbound, tgwTestMissing} {
		_, err := h.Read(t.Context(), testRegion, id)
		require.ErrorIs(t, err, native.ErrNotFound, "%s isn't accepted by the account", id)
	}
	_, err := h.Read(t.Context(), testRegion, "tgw-attach-ABC")
	requireOutcome(t, err, native.OutcomeRejected, true)

	// Both sides of an intra-Region peering name the account as the accepter, but only the accepter's side is the
	// acceptance.
	_, err = h.Create(t.Context(), createRequest(tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": tgwPeeringTestPair})))
	require.NoError(t, err)
	_, err = h.Read(t.Context(), testRegion, tgwPeeringTestPair)
	require.NoError(t, err)
	_, err = h.Read(t.Context(), testRegion, tgwPeeringTestSource)
	require.ErrorIs(t, err, native.ErrNotFound)
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	require.Equal(t, tgwPeeringTestPair, resources[0].Identifier)
	require.Equal(t, tgwTestAccount, resources[0].Properties["RequesterTgwInfo"].(map[string]any)["OwnerId"])

	_, err = h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.NoError(t, err)
	resources, err = h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 2)

	_, err = h.Read(t.Context(), "us-east-1", tgwPeeringTestID)
	require.ErrorIs(t, err, native.ErrNotFound, "the accepter's transit gateway is in another Region")

	for _, method := range []string{"GetCallerIdentity", "DescribeTransitGatewayAttachments", "DescribeTransitGatewayPeeringAttachments"} {
		api.errs[method] = errors.New(method + " down")
		_, err = h.Read(t.Context(), testRegion, tgwPeeringTestID)
		require.ErrorContains(t, err, method+" down")
		_, err = h.List(t.Context(), testRegion)
		require.ErrorContains(t, err, method+" down")
		api.errs[method] = nil
	}
}

func Test_AcceptedTransitGatewayPeeringAttachment_Update(t *testing.T) {
	h, api := newTgwPeeringHandler()
	_, err := h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.NoError(t, err)
	current, err := h.Read(t.Context(), testRegion, tgwPeeringTestID)
	require.NoError(t, err)
	calls := len(api.calls)
	require.NoError(t, h.Update(t.Context(), updateRequest(t, tgwPeeringTestID, current, tgwPeeringProps(nil))))
	require.Len(t, api.calls, calls, "an update makes no call")
	err = h.Update(t.Context(), updateRequest(t, tgwPeeringTestID, current, tgwPeeringProps(map[string]any{"TransitGatewayAttachmentId": ""})))
	requireOutcome(t, err, native.OutcomeRejected, true)
}

func Test_AcceptedTransitGatewayPeeringAttachment_Delete(t *testing.T) {
	h, api := newTgwPeeringHandler()
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, tgwPeeringTestID), native.ErrNotFound, "an attachment pending acceptance has no acceptance to delete")
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, tgwTestMissing), native.ErrNotFound)
	require.Zero(t, api.calls["DeleteTransitGatewayPeeringAttachment"])

	_, err := h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), testRegion, tgwPeeringTestID))
	progress, err := h.Progress(t.Context(), testRegion, tgwPeeringTestID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "deleting", Waiting: "deleted"}, progress)
	for range tgwDeletingReads {
		_, _ = h.Progress(t.Context(), testRegion, tgwPeeringTestID, native.OperationDelete)
	}
	_, err = h.Progress(t.Context(), testRegion, tgwPeeringTestID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Progress(t.Context(), testRegion, tgwPeeringTestID, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a deleted attachment reads as gone")
	_, err = h.Progress(t.Context(), testRegion, tgwTestMissing, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	// The requester deletes the peering between the read and the delete call.
	h, api = newTgwPeeringHandler()
	_, err = h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.NoError(t, err)
	racing := &AcceptedTransitGatewayPeeringAttachment{api: &tgwRejectedOnDelete{tgwFake: api}, accounts: api}
	require.ErrorIs(t, racing.Delete(t.Context(), testRegion, tgwPeeringTestID), native.ErrNotFound)

	h, api = newTgwPeeringHandler()
	_, err = h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.NoError(t, err)
	api.errs["DeleteTransitGatewayPeeringAttachment"] = tgwFault("UnauthorizedOperation", "no")
	err = h.Delete(t.Context(), testRegion, tgwPeeringTestID)
	require.ErrorContains(t, err, "UnauthorizedOperation")
	requireOutcome(t, err, native.OutcomeRejected, true)
}

func Test_AcceptedTransitGatewayPeeringAttachment_Failed(t *testing.T) {
	h, api := newTgwPeeringHandler()
	_, err := h.Create(t.Context(), createRequest(tgwPeeringProps(nil)))
	require.NoError(t, err)
	api.setStatus(tgwPeeringTestID, "failed")
	progress, err := h.Progress(t.Context(), testRegion, tgwPeeringTestID, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.NotNil(t, progress.Failure)
	require.Contains(t, progress.Failure.Message, "failed")
	require.Equal(t, native.OutcomeApplied, progress.Failure.Outcome)
}

// tgwRejectedOnDelete answers a delete as if the requester deleted the peering just before it.
type tgwRejectedOnDelete struct {
	*tgwFake
}

func (d *tgwRejectedOnDelete) DeleteTransitGatewayPeeringAttachment(ctx context.Context, in *awsec2.DeleteTransitGatewayPeeringAttachmentInput, opts ...func(*awsec2.Options)) (*awsec2.DeleteTransitGatewayPeeringAttachmentOutput, error) {
	id := aws.ToString(in.TransitGatewayAttachmentId)
	d.store.Remove(acceptedTgwPeeringType, id)
	return nil, tgwInvalidState(id)
}

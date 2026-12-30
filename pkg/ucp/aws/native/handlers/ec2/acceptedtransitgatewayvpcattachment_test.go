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

// tgwVpcProps returns the template that accepts tgwVpcTestID, with changes, where a nil value removes the property.
func tgwVpcProps(changes map[string]any) map[string]any {
	return with(map[string]any{"TransitGatewayAttachmentId": tgwVpcTestID}, changes)
}

func newTgwVpcHandler() (*AcceptedTransitGatewayVpcAttachment, *tgwFake) {
	store := awsfake.NewCloudControl()
	addTgwVpcAttachments(store)
	f := newTgwFake(store)
	return NewAcceptedTransitGatewayVpcAttachment(f, f), f
}

func Test_Suite_AcceptedTransitGatewayVpcAttachment(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    acceptedTgwVpcType,
		Schema:      handWritten(t, "aws-ec2-acceptedtransitgatewayvpcattachment.json"),
		Metadata:    handWritten(t, "aws-ec2-acceptedtransitgatewayvpcattachment.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addTgwVpcAttachments(store)
			f := newTgwFake(store)
			return NewAcceptedTransitGatewayVpcAttachment(f, f)
		},
		IdentifierProperty: "TransitGatewayAttachmentId",
		Properties:         tgwVpcProps(nil),
		Identifier:         tgwVpcTestID,
		Changed:            tgwVpcProps(nil),
		CreateOnlyChange:   tgwVpcProps(map[string]any{"TransitGatewayAttachmentId": tgwVpcTestOther}),
		// An attachment deleted outside Radius can't be accepted again.
		CreateFails: true,
		Invalid: []map[string]any{
			tgwVpcProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-0123456789ABCDEF6"}),
			tgwVpcProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-01234567"}),
			tgwVpcProps(map[string]any{"TransitGatewayAttachmentId": "vpc-0123456789abcdef6"}),
			tgwVpcProps(map[string]any{"TransitGatewayAttachmentId": true}),
		},
		EmptyRejected: []string{"TransitGatewayAttachmentId"},
		API:           acceptedTgwVpcAPI,
	})
}

func Test_AcceptedTransitGatewayVpcAttachment_Create(t *testing.T) {
	h, api := newTgwVpcHandler()
	id, err := h.Create(t.Context(), createRequest(tgwVpcProps(nil)))
	require.NoError(t, err)
	require.Equal(t, tgwVpcTestID, id)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "pending", Waiting: "available"}, progress)

	id, err = h.Create(t.Context(), createRequest(tgwVpcProps(nil)))
	require.NoError(t, err, "AWS answers the accept of an accepted attachment with IncorrectState, which the read shows was an earlier accept")
	require.Equal(t, tgwVpcTestID, id)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"TransitGatewayAttachmentId": tgwVpcTestID,
		"TransitGatewayId":           tgwTestTgw,
		"VpcId":                      "vpc-0ccccccccccccccc1",
		"VpcOwnerId":                 tgwTestOther,
		"SubnetIds":                  []any{"subnet-0ccccccccccccccc1", "subnet-0ccccccccccccccc2"},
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

	for _, tc := range []struct {
		name, id, code string
	}{
		{"missing", tgwTestMissing, tgwAttachmentNotFound},
		{"rejected", tgwVpcTestRejected, tgwAttachmentState},
		{"the account's own VPC", tgwVpcTestOwn, tgwAttachmentState},
		{"another account's transit gateway", tgwVpcTestOutbound, tgwAttachmentNotFound},
		{"a peering", tgwPeeringTestID, tgwAttachmentNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.id == tgwPeeringTestID {
				addTgwPeerings(api.store)
			}
			id, err := h.Create(t.Context(), createRequest(tgwVpcProps(map[string]any{"TransitGatewayAttachmentId": tc.id})))
			require.Empty(t, id, "AWS accepted nothing")
			require.ErrorContains(t, err, tc.code)
			requireOutcome(t, err, native.OutcomeRejected, true)
		})
	}

	_, err = h.Create(t.Context(), createRequest(map[string]any{}))
	requireOutcome(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), createRequest(tgwVpcProps(map[string]any{"TransitGatewayAttachmentId": "x"})))
	requireOutcome(t, err, native.OutcomeRejected, true)

	api.errs["AcceptTransitGatewayVpcAttachment"] = errors.New("connection reset")
	id, err = h.Create(t.Context(), createRequest(tgwVpcProps(map[string]any{"TransitGatewayAttachmentId": tgwVpcTestOther})))
	require.Equal(t, tgwVpcTestOther, id, "AWS may have accepted the attachment")
	require.False(t, errors.As(err, new(*native.Failure)))
}

func Test_AcceptedTransitGatewayVpcAttachment_Read(t *testing.T) {
	h, api := newTgwVpcHandler()
	for _, id := range []string{tgwVpcTestID, tgwVpcTestRejected, tgwVpcTestOwn, tgwVpcTestOutbound, tgwTestMissing} {
		_, err := h.Read(t.Context(), testRegion, id)
		require.ErrorIs(t, err, native.ErrNotFound, "%s isn't accepted by the account", id)
	}
	_, err := h.Read(t.Context(), testRegion, "tgw-attach-ABC")
	requireOutcome(t, err, native.OutcomeRejected, true)
	addTgwPeerings(api.store)
	_, err = h.Read(t.Context(), testRegion, tgwPeeringTestID)
	require.ErrorIs(t, err, native.ErrNotFound, "a peering attachment isn't a VPC attachment")
	_, err = h.Progress(t.Context(), testRegion, tgwTestMissing, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound)
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Empty(t, resources, "the account accepted no attachment yet")

	_, err = h.Create(t.Context(), createRequest(tgwVpcProps(nil)))
	require.NoError(t, err)
	resources, err = h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 1, "the account's own VPC's attachment was never a request to accept")
	require.Equal(t, tgwVpcTestID, resources[0].Identifier)
	require.Equal(t, tgwTestOther, resources[0].Properties["VpcOwnerId"])

	// AWS lists the attachment as accepted, but has it no longer when the handler reads its subnets.
	_, err = h.Read(t.Context(), testRegion, tgwVpcTestID)
	require.NoError(t, err)
	racing := &AcceptedTransitGatewayVpcAttachment{api: &tgwDeletedOnVpcRead{tgwFake: api}, accounts: api}
	_, err = racing.Read(t.Context(), testRegion, tgwVpcTestID)
	require.ErrorIs(t, err, native.ErrNotFound)

	for _, method := range []string{"GetCallerIdentity", "DescribeTransitGatewayAttachments", "DescribeTransitGatewayVpcAttachments"} {
		h, api := newTgwVpcHandler()
		_, err = h.Create(t.Context(), createRequest(tgwVpcProps(nil)))
		require.NoError(t, err)
		api.errs[method] = errors.New(method + " down")
		_, err = h.Read(t.Context(), testRegion, tgwVpcTestID)
		require.ErrorContains(t, err, method+" down")
		_, err = h.List(t.Context(), testRegion)
		require.ErrorContains(t, err, method+" down")
	}
}

func Test_AcceptedTransitGatewayVpcAttachment_Update(t *testing.T) {
	h, api := newTgwVpcHandler()
	_, err := h.Create(t.Context(), createRequest(tgwVpcProps(nil)))
	require.NoError(t, err)
	current, err := h.Read(t.Context(), testRegion, tgwVpcTestID)
	require.NoError(t, err)
	calls := len(api.calls)
	require.NoError(t, h.Update(t.Context(), updateRequest(t, tgwVpcTestID, current, tgwVpcProps(nil))))
	require.Len(t, api.calls, calls, "an update makes no call")
}

func Test_AcceptedTransitGatewayVpcAttachment_Delete(t *testing.T) {
	h, api := newTgwVpcHandler()
	for _, id := range []string{tgwVpcTestID, tgwVpcTestOwn, tgwTestMissing} {
		require.ErrorIs(t, h.Delete(t.Context(), testRegion, id), native.ErrNotFound, "%s has no acceptance to delete", id)
	}
	require.Zero(t, api.calls["DeleteTransitGatewayVpcAttachment"])

	_, err := h.Create(t.Context(), createRequest(tgwVpcProps(nil)))
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), testRegion, tgwVpcTestID))
	progress, err := h.Progress(t.Context(), testRegion, tgwVpcTestID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "deleting", Waiting: "deleted"}, progress)
	for range tgwDeletingReads {
		_, _ = h.Progress(t.Context(), testRegion, tgwVpcTestID, native.OperationDelete)
	}
	_, err = h.Progress(t.Context(), testRegion, tgwVpcTestID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Progress(t.Context(), testRegion, tgwVpcTestID, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a deleted attachment reads as gone")

	// The requester deletes the attachment between the read and the delete call.
	h, api = newTgwVpcHandler()
	_, err = h.Create(t.Context(), createRequest(tgwVpcProps(nil)))
	require.NoError(t, err)
	racing := &AcceptedTransitGatewayVpcAttachment{api: &tgwDeletedOnVpcDelete{tgwFake: api}, accounts: api}
	require.ErrorIs(t, racing.Delete(t.Context(), testRegion, tgwVpcTestID), native.ErrNotFound)

	h, api = newTgwVpcHandler()
	_, err = h.Create(t.Context(), createRequest(tgwVpcProps(nil)))
	require.NoError(t, err)
	api.setStatus(tgwVpcTestID, "failed")
	progress, err = h.Progress(t.Context(), testRegion, tgwVpcTestID, native.OperationCreate)
	require.NoError(t, err)
	require.NotNil(t, progress.Failure)
	require.Equal(t, native.OutcomeApplied, progress.Failure.Outcome)
}

// tgwDeletedOnVpcDelete answers a delete as if the requester deleted the attachment just before it.
type tgwDeletedOnVpcDelete struct {
	*tgwFake
}

func (d *tgwDeletedOnVpcDelete) DeleteTransitGatewayVpcAttachment(ctx context.Context, in *awsec2.DeleteTransitGatewayVpcAttachmentInput, opts ...func(*awsec2.Options)) (*awsec2.DeleteTransitGatewayVpcAttachmentOutput, error) {
	id := aws.ToString(in.TransitGatewayAttachmentId)
	d.store.Remove(acceptedTgwVpcType, id)
	return nil, tgwInvalidState(id)
}

// tgwDeletedOnVpcRead answers a read of the VPC attachment as if it was deleted just before it.
type tgwDeletedOnVpcRead struct {
	*tgwFake
}

func (d *tgwDeletedOnVpcRead) DescribeTransitGatewayVpcAttachments(ctx context.Context, in *awsec2.DescribeTransitGatewayVpcAttachmentsInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeTransitGatewayVpcAttachmentsOutput, error) {
	for _, id := range in.TransitGatewayAttachmentIds {
		d.store.Remove(acceptedTgwVpcType, id)
	}
	return d.tgwFake.DescribeTransitGatewayVpcAttachments(ctx, in, opts...)
}

// Test_AcceptedTransitGateway_RollingBack checks that an attachment AWS is rolling back, which it accepted before,
// reads as accepted, so a delete calls AWS instead of removing only the record and leaving the attachment there.
func Test_AcceptedTransitGateway_RollingBack(t *testing.T) {
	for name, tc := range map[string]struct {
		handler func() (native.Handler, *tgwFake)
		id      string
		call    string
	}{
		"VPC attachment":     {func() (native.Handler, *tgwFake) { return newTgwVpcHandler() }, tgwVpcTestID, "DeleteTransitGatewayVpcAttachment"},
		"peering attachment": {func() (native.Handler, *tgwFake) { return newTgwPeeringHandler() }, tgwPeeringTestID, "DeleteTransitGatewayPeeringAttachment"},
	} {
		t.Run(name, func(t *testing.T) {
			h, api := tc.handler()
			_, err := h.Create(t.Context(), createRequest(map[string]any{"TransitGatewayAttachmentId": tc.id}))
			require.NoError(t, err)
			api.setStatus(tc.id, "rollingBack")

			_, err = h.Read(t.Context(), testRegion, tc.id)
			require.NoError(t, err)
			err = h.Delete(t.Context(), testRegion, tc.id)
			require.Equal(t, 1, api.calls[tc.call], "the delete reached AWS")
			requireOutcome(t, err, native.OutcomeRejected, true)
		})
	}
}

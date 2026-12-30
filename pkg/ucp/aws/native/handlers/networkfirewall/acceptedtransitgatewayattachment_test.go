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

package networkfirewall

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	networkfirewallsdk "github.com/aws/aws-sdk-go-v2/service/networkfirewall"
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

// attachmentProps returns the template that accepts attachmentTestID, with changes.
func attachmentProps(changes map[string]any) map[string]any {
	out := map[string]any{"TransitGatewayAttachmentId": attachmentTestID}
	maps.Copy(out, changes)
	return out
}

func createRequest(properties map[string]any) native.CreateRequest {
	return native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: "11111111-2222-3333-4444-555555555555"}
}

func newAttachmentHandler() (*AcceptedTransitGatewayAttachment, *attachmentFake) {
	store := awsfake.NewCloudControl()
	addAttachmentRequests(store)
	f := newAttachmentFake(store)
	return NewAcceptedTransitGatewayAttachment(f, f, f), f
}

func Test_Suite_AcceptedTransitGatewayAttachment(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    acceptedAttachmentType,
		Schema:      handWritten(t, "aws-networkfirewall-acceptedtransitgatewayattachment.json"),
		Metadata:    handWritten(t, "aws-networkfirewall-acceptedtransitgatewayattachment.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addAttachmentRequests(store)
			f := newAttachmentFake(store)
			return NewAcceptedTransitGatewayAttachment(f, f, f)
		},
		IdentifierProperty: "TransitGatewayAttachmentId",
		Properties:         attachmentProps(nil),
		Identifier:         attachmentTestID,
		// Nothing can change after the accept.
		Changed:          attachmentProps(nil),
		CreateOnlyChange: attachmentProps(map[string]any{"TransitGatewayAttachmentId": attachmentTestOther}),
		// An attachment deleted outside Radius can't be accepted again.
		CreateFails: true,
		Invalid: []map[string]any{
			attachmentProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-0123456789ABCDEF0"}),
			attachmentProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-01234567"}),
			attachmentProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-0123456789abcdef"}),
			attachmentProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-0123456789abcdef01"}),
			attachmentProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-0123456789abcdeg0"}),
			attachmentProps(map[string]any{"TransitGatewayAttachmentId": "vpc-0123456789abcdef0"}),
			attachmentProps(map[string]any{"TransitGatewayAttachmentId": 7}),
		},
		EmptyRejected: []string{"TransitGatewayAttachmentId"},
		API:           acceptedAttachmentAPI,
	})
}

func Test_AcceptedTransitGatewayAttachment_Create(t *testing.T) {
	h, api := newAttachmentHandler()
	id, err := h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	require.Equal(t, attachmentTestID, id)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "pending", Waiting: "available"}, progress)

	calls := api.calls["DescribeTransitGatewayAttachments"]
	id, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err, "an accept of an attachment AWS already accepted reads it and succeeds")
	require.Equal(t, attachmentTestID, id)
	require.Greater(t, api.calls["DescribeTransitGatewayAttachments"], calls)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"TransitGatewayAttachmentId": attachmentTestID,
		"TransitGatewayId":           attachmentTestGateway,
		"ResourceId":                 "vpce-svc-0aaaaaaaaaaaaaaa1",
		"ResourceOwnerId":            attachmentTestRequester,
	}, properties)
	for range attachmentPendingReads {
		_, _ = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	}
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Nil(t, progress.Failure)

	// A slice, not a map, so a failure names the case.
	for _, tc := range []struct{ name, id, code string }{
		{"missing", attachmentTestMissing, firewallDenied},
		{"rejected", attachmentTestRejected, firewallInvalid},
		{"another account's transit gateway", attachmentTestOutbound, firewallDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := h.Create(t.Context(), createRequest(attachmentProps(map[string]any{"TransitGatewayAttachmentId": tc.id})))
			require.Empty(t, id, "AWS accepted nothing")
			require.ErrorContains(t, err, tc.code)
			requireOutcome(t, err, native.OutcomeRejected, true)
		})
	}

	_, err = h.Create(t.Context(), createRequest(map[string]any{}))
	requireOutcome(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), createRequest(attachmentProps(map[string]any{"TransitGatewayAttachmentId": "tgw-attach-ABC"})))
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

// Test_AcceptedTransitGatewayAttachment_CreateFails checks what a create returns when the accept's outcome is unknown,
// or AWS throttles it.
func Test_AcceptedTransitGatewayAttachment_CreateFails(t *testing.T) {
	h, api := newAttachmentHandler()
	api.errs["AcceptNetworkFirewallTransitGatewayAttachment"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.Equal(t, attachmentTestID, id, "AWS may have accepted the attachment")
	require.False(t, errors.As(err, new(*native.Failure)))

	api.errs["AcceptNetworkFirewallTransitGatewayAttachment"] = firewallFault("ThrottlingException", "Rate exceeded")
	id, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.Empty(t, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

func Test_AcceptedTransitGatewayAttachment_Read(t *testing.T) {
	h, api := newAttachmentHandler()
	for _, id := range []string{attachmentTestID, attachmentTestRejected, attachmentTestMissing} {
		_, err := h.Read(t.Context(), testRegion, id)
		require.ErrorIs(t, err, native.ErrNotFound, "%s isn't accepted", id)
	}
	addAttachmentRequest(api.store, attachmentTestOutbound, attachmentTestOtherGateway, attachmentTestRequester, attachmentTestAccount, attachmentAcceptedState)
	api.store.Put(acceptedAttachmentType, attachmentTestOutbound, map[string]any{"TransitGatewayAttachmentId": attachmentTestOutbound})
	_, err := h.Read(t.Context(), testRegion, attachmentTestOutbound)
	require.ErrorIs(t, err, native.ErrNotFound, "the account's firewall is attached to another account's transit gateway")

	// EC2 describes attachments of other types too, such as a VPC attachment.
	addAttachmentRequest(api.store, attachmentTestOther, attachmentTestGateway, attachmentTestAccount, attachmentTestRequester, attachmentAcceptedState)
	api.store.Put(acceptedAttachmentType, attachmentTestOther, map[string]any{"TransitGatewayAttachmentId": attachmentTestOther})
	vpc := &vpcAttachment{attachmentFake: api}
	_, err = NewAcceptedTransitGatewayAttachment(api, vpc, api).Read(t.Context(), testRegion, attachmentTestOther)
	require.ErrorIs(t, err, native.ErrNotFound, "a VPC attachment isn't a firewall's")

	_, err = h.Read(t.Context(), testRegion, "tgw-attach-ABC")
	requireOutcome(t, err, native.OutcomeRejected, true)

	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	api.errs["GetCallerIdentity"] = errors.New("sts down")
	_, err = h.Read(t.Context(), testRegion, attachmentTestID)
	require.ErrorContains(t, err, "sts down")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "sts down")
	api.errs["GetCallerIdentity"] = nil
	api.errs["DescribeTransitGatewayAttachments"] = attachmentFault("EC2", "RequestLimitExceeded", "Request limit exceeded.")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "RequestLimitExceeded")
	api.errs["DescribeTransitGatewayAttachments"] = nil

	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	ids := []string{}
	for _, r := range resources {
		ids = append(ids, r.Identifier)
	}
	require.Equal(t, []string{attachmentTestID, attachmentTestOther}, ids)
	resources, err = NewAcceptedTransitGatewayAttachment(api, vpc, api).List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Empty(t, resources, "the list keeps only firewall attachments")
}

// vpcAttachment describes every attachment as a VPC attachment.
type vpcAttachment struct {
	*attachmentFake
}

func (v *vpcAttachment) DescribeTransitGatewayAttachments(ctx context.Context, in *ec2.DescribeTransitGatewayAttachmentsInput, opts ...func(*ec2.Options)) (*ec2.DescribeTransitGatewayAttachmentsOutput, error) {
	out, err := v.attachmentFake.DescribeTransitGatewayAttachments(ctx, &ec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: in.TransitGatewayAttachmentIds, NextToken: in.NextToken}, opts...)
	if err != nil {
		return nil, err
	}
	for i := range out.TransitGatewayAttachments {
		out.TransitGatewayAttachments[i].ResourceType = ec2types.TransitGatewayAttachmentResourceTypeVpc
	}
	return out, nil
}

// Test_AcceptedTransitGatewayAttachment_Progress checks the progress of an attachment AWS rejected, and of an update.
func Test_AcceptedTransitGatewayAttachment_Progress(t *testing.T) {
	h, api := newAttachmentHandler()
	progress, err := h.Progress(t.Context(), testRegion, attachmentTestRejected, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.NotNil(t, progress.Failure)
	require.Contains(t, progress.Failure.Message, "rejected")

	_, err = h.Progress(t.Context(), testRegion, attachmentTestID, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "an attachment pending acceptance isn't accepted")

	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	progress, err = h.Progress(t.Context(), testRegion, attachmentTestID, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: attachmentTestID, Desired: attachmentProps(nil)}))
	require.Error(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: attachmentTestID, Desired: attachmentProps(map[string]any{"TransitGatewayAttachmentId": 1})}))
	require.Zero(t, api.calls["DeleteNetworkFirewallTransitGatewayAttachment"])
}

func Test_AcceptedTransitGatewayAttachment_Delete(t *testing.T) {
	h, api := newAttachmentHandler()
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, attachmentTestID), native.ErrNotFound, "an attachment pending acceptance has no acceptance to delete")
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, attachmentTestMissing), native.ErrNotFound)
	require.Zero(t, api.calls["DeleteNetworkFirewallTransitGatewayAttachment"])

	_, err := h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), testRegion, attachmentTestID))
	progress, err := h.Progress(t.Context(), testRegion, attachmentTestID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "deleting", Waiting: "deleted"}, progress)
	for range attachmentDeletingReads {
		_, _ = h.Progress(t.Context(), testRegion, attachmentTestID, native.OperationDelete)
	}
	_, err = h.Progress(t.Context(), testRegion, attachmentTestID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Progress(t.Context(), testRegion, attachmentTestMissing, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	// The firewall owner deletes the attachment between the read and the delete call.
	h, api = newAttachmentHandler()
	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	racing := &AcceptedTransitGatewayAttachment{api: &deletedOnDelete{attachmentFake: api}, ec2: api, accounts: api}
	require.ErrorIs(t, racing.Delete(t.Context(), testRegion, attachmentTestID), native.ErrNotFound)

	h, api = newAttachmentHandler()
	_, err = h.Create(t.Context(), createRequest(attachmentProps(nil)))
	require.NoError(t, err)
	api.errs["DeleteNetworkFirewallTransitGatewayAttachment"] = firewallFault(firewallDenied, "no")
	err = h.Delete(t.Context(), testRegion, attachmentTestID)
	require.ErrorContains(t, err, firewallDenied)
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// deletedOnDelete answers a delete as if the firewall owner deleted the attachment just before it.
type deletedOnDelete struct {
	*attachmentFake
}

func (d *deletedOnDelete) DeleteNetworkFirewallTransitGatewayAttachment(ctx context.Context, in *networkfirewallsdk.DeleteNetworkFirewallTransitGatewayAttachmentInput, opts ...func(*networkfirewallsdk.Options)) (*networkfirewallsdk.DeleteNetworkFirewallTransitGatewayAttachmentOutput, error) {
	d.store.Remove(acceptedAttachmentType, aws.ToString(in.TransitGatewayAttachmentId))
	return nil, firewallFault(firewallInvalid, "Transit gateway attachment is not in a state that can be deleted.")
}

// Test_DeleteReadRejected checks that a delete whose read before the call fails with a 4xx AWS's model doesn't list,
// whose fault the SDK leaves unknown, is a client failure that applied nothing, so UCP answers 400 rather than 500.
func Test_DeleteReadRejected(t *testing.T) {
	h, api := newAttachmentHandler()
	api.errs["DescribeTransitGatewayAttachments"] = &smithy.OperationError{
		ServiceID:     "EC2",
		OperationName: "DescribeTransitGatewayAttachments",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "not authorized"},
		},
	}
	err := h.Delete(t.Context(), testRegion, attachmentTestID)
	require.ErrorContains(t, err, "UnauthorizedOperation")
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// Test_AcceptedTransitGatewayAttachment_OwnFirewall checks that the attachment of a firewall of the account's own,
// which AWS attaches without a request and the transit gateway owner can't delete, is never the alias's: it reads as
// absent, List leaves it out, a deploy gets AWS's error and keeps nothing, and a delete calls nothing.
func Test_AcceptedTransitGatewayAttachment_OwnFirewall(t *testing.T) {
	h, api := newAttachmentHandler()
	_, err := h.Read(t.Context(), testRegion, attachmentTestOwn)
	require.ErrorIs(t, err, native.ErrNotFound)
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	for _, r := range resources {
		require.NotEqual(t, attachmentTestOwn, r.Identifier)
	}
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: map[string]any{"TransitGatewayAttachmentId": attachmentTestOwn}})
	require.Empty(t, id, "UCP keeps nothing")
	requireOutcome(t, err, native.OutcomeRejected, true)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, attachmentTestOwn), native.ErrNotFound)
	require.Zero(t, api.calls["DeleteNetworkFirewallTransitGatewayAttachment"])
}

// Test_AcceptedTransitGatewayAttachment_RollingBack checks that an attachment AWS is rolling back, which it accepted
// before, reads as accepted, so a delete calls AWS instead of removing only the record and leaving it there.
func Test_AcceptedTransitGatewayAttachment_RollingBack(t *testing.T) {
	h, api := newAttachmentHandler()
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: map[string]any{"TransitGatewayAttachmentId": attachmentTestID}})
	require.NoError(t, err)
	request := api.store.Resource(attachmentRequestType, attachmentTestID)
	request["State"] = string(ec2types.TransitGatewayAttachmentStateRollingBack)
	api.store.Put(attachmentRequestType, attachmentTestID, request)

	_, err = h.Read(t.Context(), testRegion, attachmentTestID)
	require.NoError(t, err)
	err = h.Delete(t.Context(), testRegion, attachmentTestID)
	require.Equal(t, 1, api.calls["DeleteNetworkFirewallTransitGatewayAttachment"], "the delete reached AWS")
	requireOutcome(t, err, native.OutcomeRejected, true)
}

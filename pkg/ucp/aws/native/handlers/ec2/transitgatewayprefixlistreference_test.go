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

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const referenceTestID = referenceTestTable + "|" + referenceTestList

// referenceProps returns the template of a reference to referenceTestList in referenceTestTable that sends traffic to
// referenceTestAttachment, with changes, where a nil value removes the property.
func referenceProps(changes map[string]any) map[string]any {
	return with(map[string]any{
		"TransitGatewayRouteTableId": referenceTestTable,
		"PrefixListId":               referenceTestList,
		"TransitGatewayAttachmentId": referenceTestAttachment,
	}, changes)
}

// newReferenceHandler returns a handler with a fake API that has the fake's route tables, prefix lists, and
// attachments.
func newReferenceHandler() (*TransitGatewayPrefixListReference, *referenceFake) {
	store := awsfake.NewCloudControl()
	addGateways(store)
	api := newReferenceFake(store)
	return NewTransitGatewayPrefixListReference(api), api
}

func Test_Suite_TransitGatewayPrefixListReference(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    prefixListReferenceType,
		Schema:      handWrittenSchema(t, "aws-ec2-transitgatewayprefixlistreference.json"),
		Metadata:    handWrittenSchema(t, "aws-ec2-transitgatewayprefixlistreference.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addGateways(store)
			return NewTransitGatewayPrefixListReference(newReferenceFake(store))
		},
		Properties:       referenceProps(nil),
		Identifier:       referenceTestID,
		Changed:          referenceProps(map[string]any{"TransitGatewayAttachmentId": nil, "Blackhole": true}),
		CreateOnlyChange: referenceProps(map[string]any{"PrefixListId": referenceTestOtherList}),
		IdentifierProperties: func(identifier string) map[string]any {
			table, list, _ := strings.Cut(identifier, "|")
			return map[string]any{"TransitGatewayRouteTableId": table, "PrefixListId": list}
		},
		Invalid: []map[string]any{
			referenceProps(map[string]any{"Blackhole": true}),
			referenceProps(map[string]any{"TransitGatewayAttachmentId": nil}),
			referenceProps(map[string]any{"TransitGatewayAttachmentId": nil, "Blackhole": false}),
			referenceProps(map[string]any{"Blackhole": "true"}),
			referenceProps(map[string]any{"TransitGatewayAttachmentId": "vpc-0123456789abcdef0"}),
			referenceProps(map[string]any{"PrefixListId": "pl-123"}),
			referenceProps(map[string]any{"TransitGatewayRouteTableId": "rtb-0123456789abcdef0"}),
		},
		EmptyRejected: []string{"TransitGatewayRouteTableId", "PrefixListId", "TransitGatewayAttachmentId"},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			return handler.(*TransitGatewayPrefixListReference).api.(*referenceFake).holdTable(properties["TransitGatewayRouteTableId"].(string))
		},
		API: prefixListReferenceAPI,
	})
}

// Test_TransitGatewayPrefixListReference_Lifecycle creates a blackhole reference, sends its traffic to an attachment,
// and deletes it.
func Test_TransitGatewayPrefixListReference_Lifecycle(t *testing.T) {
	h, api := newReferenceHandler()
	ctx := t.Context()
	blackhole := referenceProps(map[string]any{"TransitGatewayAttachmentId": nil, "Blackhole": true})
	id, err := h.Create(ctx, createRequest(blackhole))
	require.NoError(t, err)
	require.Equal(t, referenceTestID, id)
	progress, err := h.Progress(ctx, testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "pending", Waiting: "available"}, progress)
	properties, err := h.Read(ctx, testRegion, id)
	require.NoError(t, err)
	require.Equal(t, with(blackhole, map[string]any{"PrefixListOwnerId": "123456789012"}), properties)

	require.NoError(t, h.Update(ctx, updateRequest(t, id, properties, referenceProps(map[string]any{"TransitGatewayAttachmentId": referenceTestOtherAttachment}))))
	progress, err = h.Progress(ctx, testRegion, id, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, "modifying", progress.State)
	properties, err = h.Read(ctx, testRegion, id)
	require.NoError(t, err)
	require.Equal(t, referenceProps(map[string]any{"TransitGatewayAttachmentId": referenceTestOtherAttachment, "Blackhole": false, "PrefixListOwnerId": "123456789012"}), properties)

	require.NoError(t, h.Delete(ctx, testRegion, id))
	progress, err = h.Progress(ctx, testRegion, id, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "deleting", Waiting: "deleted"}, progress)
	_, err = h.Progress(ctx, testRegion, id, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(ctx, testRegion, id), native.ErrNotFound)
	require.ErrorIs(t, h.Update(ctx, updateRequest(t, id, properties, referenceProps(nil))), native.ErrNotFound)
	require.Equal(t, 1, api.calls["CreateTransitGatewayPrefixListReference"])

	_, err = h.Read(ctx, testRegion, "tgw-rtb-00000000000000009|"+referenceTestList)
	require.ErrorIs(t, err, native.ErrNotFound, "a route table AWS doesn't have has no references")
	_, err = h.List(ctx, testRegion)
	require.ErrorContains(t, err, "can't be listed")
}

// Test_TransitGatewayPrefixListReference_Create checks what a create returns for each answer of AWS's.
func Test_TransitGatewayPrefixListReference_Create(t *testing.T) {
	ctx := t.Context()
	for name, tc := range map[string]struct {
		err   error
		check func(t *testing.T, id string, err error)
	}{
		"already referenced": {
			err: fault(referenceExists),
			check: func(t *testing.T, id string, err error) {
				require.Equal(t, referenceTestID, id)
				require.Contains(t, requireMainFailure(t, err, native.OutcomeUnknown, true), "Deploy again to manage it")
			},
		},
		"route table busy": {
			err: fault(referenceBusy),
			check: func(t *testing.T, id string, err error) {
				require.Empty(t, id)
				var notReady *native.NotReady
				require.ErrorAs(t, err, &notReady)
			},
		},
		"rejected": {
			err: &native.Failure{Message: "no", ClientError: true, Outcome: native.OutcomeRejected},
			check: func(t *testing.T, id string, err error) {
				require.Empty(t, id)
				require.Error(t, err)
			},
		},
		"server error": {
			err: errors.New("connection reset"),
			check: func(t *testing.T, id string, err error) {
				require.Equal(t, referenceTestID, id, "AWS may have made the reference")
				require.False(t, errors.As(err, new(*native.Failure)))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, api := newReferenceHandler()
			api.errs["CreateTransitGatewayPrefixListReference"] = tc.err
			id, err := h.Create(ctx, createRequest(referenceProps(nil)))
			tc.check(t, id, err)
		})
	}

	h, api := newReferenceHandler()
	_, err := h.Create(ctx, createRequest(referenceProps(map[string]any{"Blackhole": true})))
	_ = requireMainFailure(t, err, native.OutcomeRejected, true)
	require.ErrorContains(t, h.Update(ctx, updateRequest(t, referenceTestID, referenceProps(nil), referenceProps(map[string]any{"TransitGatewayAttachmentId": nil}))), "not both")
	require.Zero(t, api.calls["CreateTransitGatewayPrefixListReference"]+api.calls["ModifyTransitGatewayPrefixListReference"])

	api.errs["DeleteTransitGatewayPrefixListReference"] = fault(referenceBusy)
	var notReady *native.NotReady
	require.ErrorAs(t, h.Delete(ctx, testRegion, referenceTestID), &notReady)
}

// Test_TransitGatewayPrefixListReference_Identifier checks identifiers the handler can't use, which it rejects
// before any AWS call.
func Test_TransitGatewayPrefixListReference_Identifier(t *testing.T) {
	h, api := newReferenceHandler()
	ctx := t.Context()
	id, err := h.Identifier(referenceProps(map[string]any{"PrefixListId": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without the prefix list doesn't give the identifier")
	_, err = h.Identifier(referenceProps(map[string]any{"PrefixListId": "x"}))
	_ = requireMainFailure(t, err, native.OutcomeRejected, true)

	for _, bad := range []string{"", referenceTestTable, referenceTestID + "|x", "|" + referenceTestList, "rtb-0123456789abcdef0|" + referenceTestList} {
		_, err := h.Read(ctx, testRegion, bad)
		_ = requireMainFailure(t, err, native.OutcomeRejected, true)
		_ = requireMainFailure(t, h.Delete(ctx, testRegion, bad), native.OutcomeRejected, true)
		_ = requireMainFailure(t, h.Update(ctx, updateRequest(t, bad, referenceProps(nil), referenceProps(nil))), native.OutcomeRejected, true)
	}
	require.Empty(t, api.calls)
}

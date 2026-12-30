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
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	testRegion = "us-west-2"
	testID     = testNetwork + "|" + testPeerArn
)

// readSchema returns the hand-written schema file name.
func readSchema(t *testing.T, name string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + name)
	require.NoError(t, err)
	return string(b)
}

// assocProps returns the properties of the association of testPeerArn with testDevice and testLink in testNetwork,
// with changes, where a nil value removes the property.
func assocProps(changes map[string]any) map[string]any {
	properties := map[string]any{
		"GlobalNetworkId":              testNetwork,
		"TransitGatewayConnectPeerArn": testPeerArn,
		"DeviceId":                     testDevice,
		"LinkId":                       testLink,
	}
	for k, v := range changes {
		if v == nil {
			delete(properties, k)
		} else {
			properties[k] = v
		}
	}
	return properties
}

func newTestHandler() (*TransitGatewayConnectPeerAssociation, *peerAssocFake) {
	store := awsfake.NewCloudControl()
	addNetworks(store)
	f := newPeerAssocFake(store)
	return NewTransitGatewayConnectPeerAssociation(f, f), f
}

// requireFailure checks that err is a failure with the outcome, and whether it is a client error, and returns its
// message.
func requireFailure(t *testing.T, err error, outcome native.Outcome, clientError bool) *native.Failure {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, clientError, failure.ClientError, failure.Message)
	return failure
}

// requireNotReady checks that err is native.NotReady, and returns its reason.
func requireNotReady(t *testing.T, err error) string {
	t.Helper()
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	return notReady.Reason
}

func Test_Suite_TransitGatewayConnectPeerAssociation(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    peerAssocType,
		Schema:      readSchema(t, "aws-networkmanager-transitgatewayconnectpeerassociation.json"),
		Metadata:    readSchema(t, "aws-networkmanager-transitgatewayconnectpeerassociation.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addNetworks(store)
			f := newPeerAssocFake(store)
			return NewTransitGatewayConnectPeerAssociation(f, f)
		},
		Properties:       assocProps(nil),
		Identifier:       testID,
		Changed:          assocProps(nil),
		CreateOnlyChange: assocProps(map[string]any{"DeviceId": testOtherDevice, "LinkId": nil}),
		IdentifierProperties: func(identifier string) map[string]any {
			network, arn, _ := strings.Cut(identifier, "|")
			return map[string]any{"GlobalNetworkId": network, "TransitGatewayConnectPeerArn": arn}
		},
		Invalid: []map[string]any{
			assocProps(map[string]any{"GlobalNetworkId": "global-network-0123"}),
			assocProps(map[string]any{"TransitGatewayConnectPeerArn": strings.ToUpper(testPeerArn)}),
			assocProps(map[string]any{"TransitGatewayConnectPeerArn": "tgw-connect-peer-01231231231231231"}),
			assocProps(map[string]any{"TransitGatewayConnectPeerArn": "arn:aws:ec2:us-west-2:123456789012:transit-gateway/tgw-01231231231231231"}),
			assocProps(map[string]any{"DeviceId": "device-0123"}),
			assocProps(map[string]any{"LinkId": "link-0123"}),
			assocProps(map[string]any{"DeviceId": 1}),
		},
		EmptyRejected:  []string{"GlobalNetworkId", "TransitGatewayConnectPeerArn", "DeviceId", "LinkId"},
		BusyOperations: []native.Operation{native.OperationCreate},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			return handler.(*TransitGatewayConnectPeerAssociation).api.(*peerAssocFake).hold(properties["TransitGatewayConnectPeerArn"].(string))
		},
		// Another writer removes the association and makes it again with another device and no link.
		Replace: func(store *awsfake.CloudControl, identifier string) {
			store.Put(peerAssocType, identifier, assocProps(map[string]any{"DeviceId": testOtherDevice, "LinkId": nil}))
		},
		API: peerAssocAPI,
	})
}

// Test_TransitGatewayConnectPeerAssociation_MadeByCreate checks that a lost create's association is the create's only
// with the create's device and link.
func Test_TransitGatewayConnectPeerAssociation_MadeByCreate(t *testing.T) {
	h, _ := newTestHandler()
	_, err := h.MadeByCreate(t.Context(), testRegion, testID, assocProps(nil))
	require.ErrorIs(t, err, native.ErrNotFound)

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		properties map[string]any
		made       bool
	}{
		"the create's device and link": {properties: assocProps(nil), made: true},
		"another device":               {properties: assocProps(map[string]any{"DeviceId": testOtherDevice})},
		"no link":                      {properties: assocProps(map[string]any{"LinkId": nil})},
	} {
		t.Run(name, func(t *testing.T) {
			made, err := h.MadeByCreate(t.Context(), testRegion, testID, tc.properties)
			require.NoError(t, err)
			require.Equal(t, tc.made, made)
		})
	}
}

func Test_TransitGatewayConnectPeerAssociation_Identifier(t *testing.T) {
	h, _ := newTestHandler()
	id, err := h.Identifier(assocProps(nil))
	require.NoError(t, err)
	require.Equal(t, testID, id)
	id, err = h.Identifier(assocProps(map[string]any{"TransitGatewayConnectPeerArn": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without the Connect peer doesn't give the identifier")

	for _, bad := range []string{"", testNetwork, testNetwork + "|", "|" + testPeerArn, testID + "|x", testPeerArn + "|" + testNetwork} {
		_, err := h.Read(t.Context(), testRegion, bad)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
		_ = requireFailure(t, h.Delete(t.Context(), testRegion, bad), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), testRegion, bad, native.OperationCreate)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
	}
	for _, missing := range []string{"GlobalNetworkId", "DeviceId"} {
		_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(map[string]any{missing: nil})})
		require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true).Message, "must be set")
	}
}

func Test_TransitGatewayConnectPeerAssociation_Create(t *testing.T) {
	h, api := newTestHandler()
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.NoError(t, err)
	require.Equal(t, testID, id)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "PENDING", Waiting: "AVAILABLE"}, progress)
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, assocProps(nil), properties)

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.NoError(t, err, "AWS answers the same association with the association, so a create sent again finds it")
	require.Equal(t, testID, id)

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(map[string]any{"DeviceId": testOtherDevice, "LinkId": nil})})
	require.Empty(t, id)
	require.ErrorContains(t, err, "has already been associated", "AWS's answer stands for an association with another device")

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(map[string]any{"TransitGatewayConnectPeerArn": testOtherPeerArn, "LinkId": nil})})
	require.NoError(t, err)
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, assocProps(map[string]any{"TransitGatewayConnectPeerArn": testOtherPeerArn, "LinkId": nil}), properties, "a read leaves out a link the association doesn't have")
	require.Zero(t, api.calls["DescribeTransitGatewayConnectPeers"], "EC2 is asked only about a Connect peer Network Manager doesn't show")
}

// Test_TransitGatewayConnectPeerAssociation_BusyPeer checks what a create returns when Network Manager doesn't show
// the Connect peer, by what EC2 reports for the Connect peer, and Network Manager for its transit gateway's
// registration with the global network.
func Test_TransitGatewayConnectPeerAssociation_BusyPeer(t *testing.T) {
	missing := "arn:aws:ec2:us-west-2:123456789012:transit-gateway-connect-peer/tgw-connect-peer-00000000000000000"
	requireAWSAnswer := func(t *testing.T, err error) {
		t.Helper()
		require.ErrorContains(t, err, notFoundCode)
		require.False(t, errors.As(err, new(*native.NotReady)))
		require.False(t, errors.As(err, new(*native.Failure)), "AWS's answer stands as it is")
	}
	requireUnregistered := func(registration string) func(t *testing.T, err error) {
		return func(t *testing.T, err error) {
			t.Helper()
			message := requireFailure(t, err, native.OutcomeRejected, true).Message
			require.Contains(t, message, notFoundCode, "the failure keeps AWS's answer")
			require.Contains(t, message, `The transit gateway "`+testUnregisteredGatewayArn+`" of the Connect peer `+registration+` with the global network "`+testNetwork+`"`)
			require.Contains(t, message, "Register the transit gateway with the global network")
		}
	}
	for name, tc := range map[string]struct {
		arn   string
		setup func(f *peerAssocFake)
		api   func(f *peerAssocFake) (API, PeerAPI)
		check func(t *testing.T, err error)
		// reads are the calls of DescribeTransitGatewayAttachments and GetTransitGatewayRegistrations the create makes.
		reads int
	}{
		"Connect peer pending": {
			arn:   testPeerArn,
			setup: func(f *peerAssocFake) { f.hold(testPeerArn) },
			check: func(t *testing.T, err error) {
				require.Equal(t, `the transit gateway Connect peer "`+testPeerArn+`" is pending`, requireNotReady(t, err))
			},
		},
		"registration pending": {
			arn:   testUnregisteredArn,
			setup: func(f *peerAssocFake) { register(f.store, testNetwork, testUnregisteredGatewayArn, "PENDING") },
			check: func(t *testing.T, err error) {
				require.Equal(t, `the transit gateway "`+testUnregisteredGatewayArn+`" of the Connect peer "`+testUnregisteredArn+`" is registering with the global network "`+testNetwork+`"`, requireNotReady(t, err))
			},
			reads: 2,
		},
		"registration available, Connect peer not shown yet": {
			arn: testPeerArn,
			api: func(f *peerAssocFake) (API, PeerAPI) { return &peerUnshown{f}, f },
			check: func(t *testing.T, err error) {
				require.Contains(t, requireNotReady(t, err), "doesn't show the transit gateway Connect peer")
			},
			reads: 2,
		},
		"no registration": {arn: testUnregisteredArn, check: requireUnregistered("has no registration"), reads: 2},
		"registered with another global network": {
			arn:   testUnregisteredArn,
			setup: func(f *peerAssocFake) { register(f.store, testOtherNetwork, testUnregisteredGatewayArn, "AVAILABLE") },
			check: requireUnregistered("has no registration"),
			reads: 2,
		},
		"registration failed": {
			arn:   testUnregisteredArn,
			setup: func(f *peerAssocFake) { register(f.store, testNetwork, testUnregisteredGatewayArn, "FAILED") },
			check: requireUnregistered("has a registration that is FAILED"),
			reads: 2,
		},
		"registration deleting": {
			arn:   testUnregisteredArn,
			setup: func(f *peerAssocFake) { register(f.store, testNetwork, testUnregisteredGatewayArn, "DELETING") },
			check: requireUnregistered("has a registration that is DELETING"),
			reads: 2,
		},
		"attachment owner not reported": {
			arn: testUnregisteredArn,
			setup: func(f *peerAssocFake) {
				register(f.store, testNetwork, testUnregisteredGatewayArn, "PENDING")
				attachment := f.store.Resource(attachStoreType, testUnregisteredAttachment)
				attachment["Owner"] = ""
				f.store.Put(attachStoreType, testUnregisteredAttachment, attachment)
			},
			check: func(t *testing.T, err error) {
				require.Contains(t, requireNotReady(t, err), "is registering", "the transit gateway is in the Connect peer's account")
			},
			reads: 2,
		},
		"Connect peer deleting": {
			arn:   testPeerArn,
			setup: func(f *peerAssocFake) { f.setPeer(testPeerArn, "deleting") },
			check: requireAWSAnswer,
		},
		"Connect peer missing": {arn: missing, check: requireAWSAnswer},
		"EC2 lists no such Connect peer": {
			arn:   testUnregisteredArn,
			api:   func(f *peerAssocFake) (API, PeerAPI) { return f, &noPeers{f} },
			check: requireAWSAnswer,
		},
		"attachment missing": {
			arn:   testUnregisteredArn,
			setup: func(f *peerAssocFake) { f.store.Remove(attachStoreType, testUnregisteredAttachment) },
			check: requireAWSAnswer,
			reads: 1,
		},
		"EC2 lists no such attachment": {
			arn:   testUnregisteredArn,
			api:   func(f *peerAssocFake) (API, PeerAPI) { return f, &noAttachments{f} },
			check: requireAWSAnswer,
			reads: 1,
		},
		"EC2 throttles the Connect peer read": {
			arn:   testPeerArn,
			setup: func(f *peerAssocFake) { f.hold(testPeerArn); f.errs["DescribeTransitGatewayConnectPeers"] = throttle() },
			check: requireThrottled,
		},
		"EC2 throttles the attachment read": {
			arn:   testUnregisteredArn,
			setup: func(f *peerAssocFake) { f.errs["DescribeTransitGatewayAttachments"] = throttle() },
			check: requireThrottled,
			reads: 1,
		},
		"Network Manager throttles the registration read": {
			arn:   testUnregisteredArn,
			setup: func(f *peerAssocFake) { f.errs["GetTransitGatewayRegistrations"] = throttle() },
			check: requireThrottled,
			reads: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, f := newTestHandler()
			if tc.setup != nil {
				tc.setup(f)
			}
			var api API = f
			var peers PeerAPI = f
			if tc.api != nil {
				api, peers = tc.api(f)
			}
			id, err := NewTransitGatewayConnectPeerAssociation(api, peers).Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(map[string]any{"TransitGatewayConnectPeerArn": tc.arn, "LinkId": nil})})
			require.Empty(t, id, "AWS made nothing")
			tc.check(t, err)
			require.Equal(t, 1, f.calls["DescribeTransitGatewayConnectPeers"])
			require.Equal(t, tc.reads, f.calls["DescribeTransitGatewayAttachments"]+f.calls["GetTransitGatewayRegistrations"])
		})
	}
}

// requireThrottled checks that err is a throttled failure that applied nothing.
func requireThrottled(t *testing.T, err error) {
	t.Helper()
	require.True(t, requireFailure(t, err, native.OutcomeRejected, false).Throttled)
}

// noPeers lists no Connect peers.
type noPeers struct {
	*peerAssocFake
}

func (n *noPeers) DescribeTransitGatewayConnectPeers(ctx context.Context, in *ec2.DescribeTransitGatewayConnectPeersInput, opts ...func(*ec2.Options)) (*ec2.DescribeTransitGatewayConnectPeersOutput, error) {
	n.calls["DescribeTransitGatewayConnectPeers"]++
	return &ec2.DescribeTransitGatewayConnectPeersOutput{}, nil
}

// noAttachments lists no transit gateway attachments.
type noAttachments struct {
	*peerAssocFake
}

func (n *noAttachments) DescribeTransitGatewayAttachments(ctx context.Context, in *ec2.DescribeTransitGatewayAttachmentsInput, opts ...func(*ec2.Options)) (*ec2.DescribeTransitGatewayAttachmentsOutput, error) {
	n.calls["DescribeTransitGatewayAttachments"]++
	return &ec2.DescribeTransitGatewayAttachmentsOutput{}, nil
}

// peerUnshown answers every association as Network Manager does for a Connect peer it doesn't show.
type peerUnshown struct {
	*peerAssocFake
}

func (p *peerUnshown) AssociateTransitGatewayConnectPeer(ctx context.Context, in *networkmanager.AssociateTransitGatewayConnectPeerInput, opts ...func(*networkmanager.Options)) (*networkmanager.AssociateTransitGatewayConnectPeerOutput, error) {
	return nil, notFoundError(peerResourceType, aws.ToString(in.TransitGatewayConnectPeerArn))
}

func throttle() error {
	return &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded", Fault: smithy.FaultClient}
}

// Test_TransitGatewayConnectPeerAssociation_CreateAnswers checks what a create returns for answers of AWS's the fake
// doesn't give.
func Test_TransitGatewayConnectPeerAssociation_CreateAnswers(t *testing.T) {
	h, api := newTestHandler()
	api.errs["AssociateTransitGatewayConnectPeer"] = &smithy.GenericAPIError{Code: conflictCode, Message: "conflict", Fault: smithy.FaultClient}
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.Empty(t, id)
	require.True(t, requireFailure(t, err, native.OutcomeRejected, true).Conflict)

	api.errs["AssociateTransitGatewayConnectPeer"] = errors.New("connection reset")
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.Equal(t, testID, id, "AWS may have made the association")
	require.False(t, errors.As(err, new(*native.Failure)))
}

func Test_TransitGatewayConnectPeerAssociation_Update(t *testing.T) {
	h, api := newTestHandler()
	current := assocProps(nil)
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testID, Current: current, Desired: assocProps(nil)}))
	for name, desired := range map[string]map[string]any{
		"LinkId":   assocProps(map[string]any{"LinkId": nil}),
		"DeviceId": assocProps(map[string]any{"DeviceId": testOtherDevice}),
	} {
		err := h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testID, Current: current, Desired: desired})
		require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true).Message, name+" of an "+peerAssocType, "AWS can't change or remove %s", name)
	}
	err := h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testID, Current: current, Desired: assocProps(map[string]any{"DeviceId": "device-0123"})})
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	current = assocProps(map[string]any{"LinkId": nil})
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testID, Current: current, Desired: assocProps(map[string]any{"LinkId": ""})}), "AWS reports no link as absent")
	require.Empty(t, api.calls, "an update calls nothing in AWS")
}

func Test_TransitGatewayConnectPeerAssociation_Delete(t *testing.T) {
	h, api := newTestHandler()
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, testID), native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, "global-network-07897897897897897|"+testPeerArn), native.ErrNotFound, "a global network AWS doesn't have")

	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), testRegion, testID))
	progress, err := h.Progress(t.Context(), testRegion, testID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "DELETING", Waiting: "DELETED"}, progress)
	_, err = h.Read(t.Context(), testRegion, testID)
	require.ErrorIs(t, err, native.ErrNotFound, "AWS lists the association as DELETED now")
	_, err = h.Progress(t.Context(), testRegion, testID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.NoError(t, err, "the Connect peer can be associated again")
	properties, err := h.Read(t.Context(), testRegion, testID)
	require.NoError(t, err, "a new association counts, next to the removed one AWS lists")
	require.Equal(t, assocProps(nil), properties)
	progress, err = h.Progress(t.Context(), testRegion, testID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "AVAILABLE", Waiting: "DELETED"}, progress, "a delete waits while AWS still shows the association")

	api.errs["DisassociateTransitGatewayConnectPeer"] = &smithy.GenericAPIError{Code: conflictCode, Message: "conflict", Fault: smithy.FaultClient}
	require.True(t, requireFailure(t, h.Delete(t.Context(), testRegion, testID), native.OutcomeRejected, true).Conflict)
	api.errs["DisassociateTransitGatewayConnectPeer"] = errors.New("connection reset")
	err = h.Delete(t.Context(), testRegion, testID)
	require.ErrorContains(t, err, "connection reset")
	require.False(t, errors.As(err, new(*native.Failure)))
}

func Test_TransitGatewayConnectPeerAssociation_Read(t *testing.T) {
	h, api := newTestHandler()
	_, err := h.Read(t.Context(), testRegion, "global-network-07897897897897897|"+testPeerArn)
	require.ErrorIs(t, err, native.ErrNotFound, "a global network AWS doesn't have")

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), testRegion, testID))
	_, err = h.Read(t.Context(), testRegion, testID)
	require.ErrorIs(t, err, native.ErrNotFound, "AWS is removing the association")
	_, err = h.Progress(t.Context(), testRegion, testOtherNetwork+"|"+testPeerArn, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound)

	api.errs["GetTransitGatewayConnectPeerAssociations"] = throttle()
	_, err = h.Read(t.Context(), testRegion, testID)
	require.ErrorContains(t, err, "ThrottlingException")
	_, err = h.Progress(t.Context(), testRegion, testID, native.OperationCreate)
	require.ErrorContains(t, err, "ThrottlingException")
	require.False(t, errors.As(err, new(*native.Failure)), "a throttled read leaves the operation waiting")
}

func Test_TransitGatewayConnectPeerAssociation_Progress(t *testing.T) {
	h, api := newTestHandler()
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.NoError(t, err)
	progress, err := h.Progress(t.Context(), testRegion, testID, native.OperationUpdate)
	require.NoError(t, err)
	require.False(t, progress.Done, "AWS still shows the association PENDING")
	progress, err = h.Progress(t.Context(), testRegion, testID, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	_, err = api.DisassociateTransitGatewayConnectPeer(t.Context(), &networkmanager.DisassociateTransitGatewayConnectPeerInput{GlobalNetworkId: aws.String(testNetwork), TransitGatewayConnectPeerArn: aws.String(testPeerArn)})
	require.NoError(t, err)
	_, err = h.Progress(t.Context(), testRegion, testID, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a create whose association AWS is removing, after a delete outside Radius, is gone")
}

func Test_TransitGatewayConnectPeerAssociation_List(t *testing.T) {
	h, api := newTestHandler()
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Empty(t, resources)

	for _, properties := range []map[string]any{
		assocProps(nil),
		assocProps(map[string]any{"TransitGatewayConnectPeerArn": testOtherPeerArn, "DeviceId": testOtherDevice, "LinkId": nil}),
	} {
		_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties})
		require.NoError(t, err)
	}
	third := "arn:aws:ec2:us-west-2:123456789012:transit-gateway-connect-peer/tgw-connect-peer-0abcabcabcabcabca"
	addPeer(api.store, third, testAttachment)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(map[string]any{"TransitGatewayConnectPeerArn": third})})
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), testRegion, testNetwork+"|"+third))
	api.store.Put(networkStoreType, "global-network-07897897897897897", map[string]any{})

	resources, err = h.List(t.Context(), "eu-central-1")
	require.NoError(t, err)
	require.ElementsMatch(t, []native.Resource{
		{Identifier: testID, Properties: assocProps(nil)},
		{Identifier: testNetwork + "|" + testOtherPeerArn, Properties: assocProps(map[string]any{"TransitGatewayConnectPeerArn": testOtherPeerArn, "DeviceId": testOtherDevice, "LinkId": nil})},
	}, resources, "the associations of every global network, across pages, without one AWS is removing")

	gone := &goneNetwork{peerAssocFake: api, network: "global-network-07897897897897897"}
	resources, err = NewTransitGatewayConnectPeerAssociation(gone, api).List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 2, "a global network deleted after AWS listed it is skipped")

	api.errs["GetTransitGatewayConnectPeerAssociations"] = throttle()
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "ThrottlingException")
	api.errs["DescribeGlobalNetworks"] = throttle()
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "ThrottlingException")
}

// goneNetwork answers reads of the associations of network as AWS does for a global network it doesn't have.
type goneNetwork struct {
	*peerAssocFake
	network string
}

func (g *goneNetwork) GetTransitGatewayConnectPeerAssociations(ctx context.Context, in *networkmanager.GetTransitGatewayConnectPeerAssociationsInput, opts ...func(*networkmanager.Options)) (*networkmanager.GetTransitGatewayConnectPeerAssociationsOutput, error) {
	if aws.ToString(in.GlobalNetworkId) == g.network {
		return nil, validation("Global network not found.", "FieldValidationFailed", globalNetworkField)
	}
	return g.peerAssocFake.GetTransitGatewayConnectPeerAssociations(ctx, in, opts...)
}

type roundTripper func(*http.Request) (*http.Response, error)

func (r roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return r(req) }

// transport answers each call by the host it goes to and how many calls went to that host before, and records the
// hosts.
func transport(answer func(host string, n int) (int, http.Header, string)) (aws.Config, *[]string) {
	hosts := []string{}
	calls := map[string]int{}
	rt := roundTripper(func(req *http.Request) (*http.Response, error) {
		hosts = append(hosts, req.URL.Host)
		status, header, body := answer(req.URL.Host, calls[req.URL.Host])
		calls[req.URL.Host]++
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return aws.Config{
		Region:      "eu-central-1",
		Credentials: credentials.NewStaticCredentialsProvider("AKIATEST", "test", ""),
		HTTPClient:  &http.Client{Transport: rt},
		APIOptions:  []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: func() aws.Retryer {
			return awsretry.NewStandard(func(o *awsretry.StandardOptions) {
				o.Backoff = awsretry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			})
		},
	}, &hosts
}

func jsonError(code string, body string) (int, http.Header, string) {
	status := http.StatusBadRequest
	if code == notFoundCode {
		status = http.StatusNotFound
	}
	return status, http.Header{"Content-Type": {"application/json"}, "X-Amzn-Errortype": {code}}, body
}

// Test_TransitGatewayConnectPeerAssociation_Endpoints checks that Network Manager calls go to its one endpoint, in
// us-west-2, whatever the request's Region, and that the read of a Connect peer goes to EC2 in the Connect peer's
// Region.
func Test_TransitGatewayConnectPeerAssociation_Endpoints(t *testing.T) {
	cfg, hosts := transport(func(host string, n int) (int, http.Header, string) {
		if strings.HasPrefix(host, "networkmanager.") {
			return jsonError(notFoundCode, `{"Message":"Resource not found.","ResourceType":"transit-gateway-connect-peer"}`)
		}
		return http.StatusOK, http.Header{"Content-Type": {"text/xml"}}, `<DescribeTransitGatewayConnectPeersResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>1</requestId>` +
			`<transitGatewayConnectPeerSet><item><transitGatewayConnectPeerId>tgw-connect-peer-07897897897897897</transitGatewayConnectPeerId><state>pending</state></item></transitGatewayConnectPeerSet>` +
			`</DescribeTransitGatewayConnectPeersResponse>`
	})
	h := NewTransitGatewayConnectPeerAssociation(networkmanager.NewFromConfig(cfg), ec2.NewFromConfig(cfg))
	_, err := h.Create(t.Context(), native.CreateRequest{Region: "ap-southeast-2", Properties: assocProps(map[string]any{"TransitGatewayConnectPeerArn": testUnregisteredArn})})
	require.Contains(t, requireNotReady(t, err), "is pending")
	require.Equal(t, []string{"networkmanager.us-west-2.amazonaws.com", "ec2.eu-west-1.amazonaws.com"}, *hosts)
}

// Test_TransitGatewayConnectPeerAssociation_Retried checks that AWS's error on a retry of an association whose first
// attempt may have reached AWS leaves the outcome unknown, so UCP keeps the record with the identifier.
func Test_TransitGatewayConnectPeerAssociation_Retried(t *testing.T) {
	cfg, _ := transport(func(host string, n int) (int, http.Header, string) {
		if n == 0 {
			return http.StatusInternalServerError, http.Header{"Content-Type": {"application/json"}, "X-Amzn-Errortype": {"InternalServerException"}}, `{"Message":"internal"}`
		}
		return jsonError(notFoundCode, `{"Message":"Resource not found.","ResourceType":"transit-gateway-connect-peer"}`)
	})
	h := NewTransitGatewayConnectPeerAssociation(networkmanager.NewFromConfig(cfg), nil)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assocProps(nil)})
	require.Equal(t, testID, id)
	_ = requireFailure(t, err, native.OutcomeUnknown, false)
}

// Test_TransitGatewayConnectPeerAssociation_OddAnswers checks that a read uses only the association it asked for, and
// a list leaves out an association whose identifier the handler can't take, such as one of a Connect peer with a short
// ID.
func Test_TransitGatewayConnectPeerAssociation_OddAnswers(t *testing.T) {
	_, api := newTestHandler()
	h := NewTransitGatewayConnectPeerAssociation(&oddAssociations{api}, api)
	_, err := h.Read(t.Context(), testRegion, testID)
	require.ErrorIs(t, err, native.ErrNotFound, "AWS lists only an association of another global network")
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Empty(t, resources)
}

// oddAssociations adds to every read an association of another global network, and one of a Connect peer with a
// short ID.
type oddAssociations struct {
	*peerAssocFake
}

func (o *oddAssociations) GetTransitGatewayConnectPeerAssociations(ctx context.Context, in *networkmanager.GetTransitGatewayConnectPeerAssociationsInput, opts ...func(*networkmanager.Options)) (*networkmanager.GetTransitGatewayConnectPeerAssociationsOutput, error) {
	out, err := o.peerAssocFake.GetTransitGatewayConnectPeerAssociations(ctx, in, opts...)
	if err == nil {
		out.TransitGatewayConnectPeerAssociations = append(out.TransitGatewayConnectPeerAssociations,
			associationOf(assocProps(map[string]any{"GlobalNetworkId": "global-network-07897897897897897"}), "AVAILABLE"),
			associationOf(assocProps(map[string]any{"GlobalNetworkId": aws.ToString(in.GlobalNetworkId), "TransitGatewayConnectPeerArn": "arn:aws:ec2:us-west-2:123456789012:transit-gateway-connect-peer/tgw-connect-peer-0123abcd"}), "AVAILABLE"))
	}
	return out, err
}

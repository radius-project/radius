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
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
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

// peeringProps returns the template that accepts peeringTestID with the accepter's DNS option on, with changes, where
// a nil value removes the property.
func peeringProps(changes map[string]any) map[string]any {
	return with(map[string]any{
		"VpcPeeringConnectionId":           peeringTestID,
		"AccepterPeeringConnectionOptions": map[string]any{"AllowDnsResolutionFromRemoteVpc": true},
	}, changes)
}

// newPeering returns the handler with api and accounts, which reads again at once, without waiting, while a
// connection isn't active yet.
func newPeering(api PeeringAPI, accounts AccountAPI) *AcceptedVPCPeeringConnection {
	h := NewAcceptedVPCPeeringConnection(api, accounts)
	h.pause = func(context.Context, time.Duration) {}
	return h
}

func newPeeringHandler() (*AcceptedVPCPeeringConnection, *peeringFake) {
	store := awsfake.NewCloudControl()
	addPeeringRequests(store)
	f := newPeeringFake(store)
	return newPeering(f, f), f
}

func Test_Suite_AcceptedVPCPeeringConnection(t *testing.T) {
	nativetest.Run(t, peeringSuite(t))
}

// peeringSuite returns the shared suite's configuration for AcceptedVPCPeeringConnection.
func peeringSuite(t *testing.T) nativetest.Suite {
	return nativetest.Suite{
		TypeName:    acceptedPeeringType,
		Schema:      handWritten(t, "aws-ec2-acceptedvpcpeeringconnection.json"),
		Metadata:    handWritten(t, "aws-ec2-acceptedvpcpeeringconnection.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addPeeringRequests(store)
			f := newPeeringFake(store)
			return newPeering(f, f)
		},
		IdentifierProperty: "VpcPeeringConnectionId",
		Properties:         peeringProps(nil),
		Identifier:         peeringTestID,
		Changed:            peeringProps(map[string]any{"AccepterPeeringConnectionOptions": map[string]any{"AllowDnsResolutionFromRemoteVpc": false}}),
		// AWS reports the accepter's options of every accepted connection, so a template that removes them sets AWS's
		// defaults (Test_AcceptedVPCPeeringConnection_Update), and the property is never absent.
		CreateOnlyChange: peeringProps(map[string]any{"VpcPeeringConnectionId": peeringTestOther}),
		// A connection deleted outside Radius can't be accepted again.
		CreateFails: true,
		Invalid: []map[string]any{
			peeringProps(map[string]any{"VpcPeeringConnectionId": "pcx-0123456789ABCDEF0"}),
			peeringProps(map[string]any{"VpcPeeringConnectionId": "pcx-abc"}),
			peeringProps(map[string]any{"VpcPeeringConnectionId": "pcx-0123456789abcdef01"}),
			peeringProps(map[string]any{"VpcPeeringConnectionId": "vpc-0123456789abcdef0"}),
			peeringProps(map[string]any{"VpcPeeringConnectionId": 7}),
			peeringProps(map[string]any{"AccepterPeeringConnectionOptions": "on"}),
			peeringProps(map[string]any{"AccepterPeeringConnectionOptions": map[string]any{"AllowDnsResolutionFromRemoteVpc": "true"}}),
			peeringProps(map[string]any{"AccepterPeeringConnectionOptions": map[string]any{"AllowEgressFromLocalVpcToRemoteClassicLink": true}}),
		},
		EmptyRejected: []string{"VpcPeeringConnectionId"},
		API:           acceptedPeeringAPI,
	}
}

func Test_AcceptedVPCPeeringConnection_Create(t *testing.T) {
	h, api := newPeeringHandler()
	id, err := h.Create(t.Context(), createRequest(peeringProps(map[string]any{"AccepterPeeringConnectionOptions": nil})))
	require.NoError(t, err)
	require.Equal(t, peeringTestID, id)
	require.Zero(t, api.calls["ModifyVpcPeeringConnectionOptions"], "a template without options sets none")
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "provisioning", Waiting: "active"}, progress)

	id, err = h.Create(t.Context(), createRequest(peeringProps(nil)))
	require.NoError(t, err, "accepting a connection AWS already accepted changes nothing")
	require.Equal(t, peeringTestID, id)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"VpcPeeringConnectionId":           peeringTestID,
		"AccepterPeeringConnectionOptions": map[string]any{"AllowDnsResolutionFromRemoteVpc": true},
		"AccepterVpcInfo":                  map[string]any{"OwnerId": peeringTestAccount, "VpcId": "vpc-0bbbbbbbbbbbbbbb2", "Region": testRegion, "CidrBlock": "10.71.0.0/16"},
		"RequesterVpcInfo":                 map[string]any{"OwnerId": peeringTestRequester, "VpcId": "vpc-0aaaaaaaaaaaaaaa1", "Region": testRegion, "CidrBlock": "10.70.0.0/16"},
	}, properties)
	for range peeringProvisioningReads {
		_, _ = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	}
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Nil(t, progress.Failure)

	for name, tc := range map[string]struct {
		id   string
		code string
	}{
		"missing":          {peeringTestMissing, peeringNotFound},
		"rejected":         {peeringTestRejected, peeringState},
		"another accepter": {peeringTestOutbound, peeringNotPermitted},
	} {
		t.Run(name, func(t *testing.T) {
			id, err := h.Create(t.Context(), createRequest(peeringProps(map[string]any{"VpcPeeringConnectionId": tc.id})))
			require.Empty(t, id, "AWS accepted nothing")
			require.ErrorContains(t, err, tc.code)
		})
	}

	_, err = h.Create(t.Context(), createRequest(map[string]any{}))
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

// Test_AcceptedVPCPeeringConnection_CreateFails checks what a create returns when a call after the accept fails, or
// the accept's outcome is unknown.
func Test_AcceptedVPCPeeringConnection_CreateFails(t *testing.T) {
	h, api := newPeeringHandler()
	api.errs["ModifyVpcPeeringConnectionOptions"] = peeringFault("RequestLimitExceeded", "Request limit exceeded.")
	id, err := h.Create(t.Context(), createRequest(peeringProps(nil)))
	require.Equal(t, peeringTestID, id, "AWS accepted the connection")
	requireOutcome(t, err, native.OutcomePartial, false)
	require.ErrorContains(t, err, "Deploy again")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)

	h, api = newPeeringHandler()
	api.errs["AcceptVpcPeeringConnection"] = errors.New("connection reset")
	id, err = h.Create(t.Context(), createRequest(peeringProps(nil)))
	require.Equal(t, peeringTestID, id, "AWS may have accepted the connection")
	require.False(t, errors.As(err, new(*native.Failure)))

	api.errs["AcceptVpcPeeringConnection"] = peeringFault("RequestLimitExceeded", "Request limit exceeded.")
	id, err = h.Create(t.Context(), createRequest(peeringProps(nil)))
	require.Empty(t, id)
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
}

func Test_AcceptedVPCPeeringConnection_Read(t *testing.T) {
	h, api := newPeeringHandler()
	for _, id := range []string{peeringTestID, peeringTestRejected, peeringTestMissing} {
		_, err := h.Read(t.Context(), testRegion, id)
		require.ErrorIs(t, err, native.ErrNotFound, "%s isn't accepted", id)
	}
	addPeeringRequest(api.store, peeringTestOutbound, peeringTestAccount, peeringTestRequester, "accepted")
	api.store.Put(acceptedPeeringType, peeringTestOutbound, map[string]any{"VpcPeeringConnectionId": peeringTestOutbound})
	_, err := h.Read(t.Context(), testRegion, peeringTestOutbound)
	require.ErrorIs(t, err, native.ErrNotFound, "another account accepted the connection this account requested")

	_, err = h.Read(t.Context(), testRegion, "pcx-ABC")
	requireOutcome(t, err, native.OutcomeRejected, true)

	_, err = h.Create(t.Context(), createRequest(peeringProps(nil)))
	require.NoError(t, err)
	_, err = h.Read(t.Context(), "us-east-1", peeringTestID)
	require.ErrorIs(t, err, native.ErrNotFound, "AWS describes a connection between Regions in the requester's Region too")
	resources, err := h.List(t.Context(), "us-east-1")
	require.NoError(t, err)
	require.Empty(t, resources, "the requester's Region lists no acceptance")
	api.errs["GetCallerIdentity"] = errors.New("sts down")
	_, err = h.Read(t.Context(), testRegion, peeringTestID)
	require.ErrorContains(t, err, "sts down")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "sts down")
	api.errs["GetCallerIdentity"] = nil
	api.errs["DescribeVpcPeeringConnections"] = peeringFault("RequestLimitExceeded", "Request limit exceeded.")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "RequestLimitExceeded")
}

func Test_AcceptedVPCPeeringConnection_Update(t *testing.T) {
	h, api := newPeeringHandler()
	_, err := h.Create(t.Context(), createRequest(peeringProps(nil)))
	require.NoError(t, err)
	current, err := h.Read(t.Context(), testRegion, peeringTestID)
	require.NoError(t, err)

	require.NoError(t, h.Update(t.Context(), updateRequest(t, peeringTestID, current, peeringProps(map[string]any{"AccepterPeeringConnectionOptions": nil}))))
	properties, err := h.Read(t.Context(), testRegion, peeringTestID)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"AllowDnsResolutionFromRemoteVpc": false}, properties["AccepterPeeringConnectionOptions"], "removing the options sets AWS's default")
	progress, err := h.Progress(t.Context(), testRegion, peeringTestID, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	calls := api.calls["ModifyVpcPeeringConnectionOptions"]
	require.NoError(t, h.Update(t.Context(), updateRequest(t, peeringTestID, properties, peeringProps(map[string]any{"AccepterPeeringConnectionOptions": map[string]any{"AllowDnsResolutionFromRemoteVpc": false}}))))
	require.Equal(t, calls, api.calls["ModifyVpcPeeringConnectionOptions"], "an update that changes nothing makes no call")

	api.store.Remove(acceptedPeeringType, peeringTestID)
	modifies := api.calls["ModifyVpcPeeringConnectionOptions"]
	err = h.Update(t.Context(), updateRequest(t, peeringTestID, properties, peeringProps(nil)))
	require.ErrorIs(t, err, native.ErrNotFound, "a connection deleted outside Radius takes no options")
	require.Equal(t, modifies, api.calls["ModifyVpcPeeringConnectionOptions"])

	err = h.Update(t.Context(), updateRequest(t, peeringTestID, properties, peeringProps(map[string]any{"AccepterPeeringConnectionOptions": 1})))
	requireOutcome(t, err, native.OutcomeRejected, true)
}

func Test_AcceptedVPCPeeringConnection_Delete(t *testing.T) {
	h, api := newPeeringHandler()
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, peeringTestID), native.ErrNotFound, "a connection pending acceptance has no acceptance to delete")
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, peeringTestMissing), native.ErrNotFound)
	require.Zero(t, api.calls["DeleteVpcPeeringConnection"])

	_, err := h.Create(t.Context(), createRequest(peeringProps(nil)))
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), testRegion, peeringTestID))
	progress, err := h.Progress(t.Context(), testRegion, peeringTestID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "deleting", Waiting: "deleted"}, progress)
	for range peeringDeletingReads {
		_, _ = h.Progress(t.Context(), testRegion, peeringTestID, native.OperationDelete)
	}
	_, err = h.Progress(t.Context(), testRegion, peeringTestID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Progress(t.Context(), testRegion, peeringTestMissing, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	// The requester deletes the connection between the read and the delete call.
	h, api = newPeeringHandler()
	_, err = h.Create(t.Context(), createRequest(peeringProps(nil)))
	require.NoError(t, err)
	racing := &AcceptedVPCPeeringConnection{api: &deletedOnDelete{peeringFake: api}, accounts: api}
	require.ErrorIs(t, racing.Delete(t.Context(), testRegion, peeringTestID), native.ErrNotFound)

	h2, api2 := newPeeringHandler()
	_, err = h2.Create(t.Context(), createRequest(peeringProps(nil)))
	require.NoError(t, err)
	api2.errs["DeleteVpcPeeringConnection"] = peeringFault("UnauthorizedOperation", "no")
	err = h2.Delete(t.Context(), testRegion, peeringTestID)
	require.ErrorContains(t, err, "UnauthorizedOperation")
}

// deletedOnDelete answers a delete as if the requester deleted the connection just before it.
type deletedOnDelete struct {
	*peeringFake
}

func (d *deletedOnDelete) DeleteVpcPeeringConnection(ctx context.Context, in *awsec2.DeleteVpcPeeringConnectionInput, opts ...func(*awsec2.Options)) (*awsec2.DeleteVpcPeeringConnectionOutput, error) {
	d.store.Remove(acceptedPeeringType, aws.ToString(in.VpcPeeringConnectionId))
	return nil, peeringFault(peeringState, "Invalid state transition for "+aws.ToString(in.VpcPeeringConnectionId)+", attempted to transition from deleted to deleting")
}

// Test_AcceptedVPCPeeringConnection_Edges checks answers AWS gives in rare cases: a failed connection, a connection
// without a status, a describe that leaves out the connection, STS without an account, and a list whose filter AWS
// didn't apply.
func Test_AcceptedVPCPeeringConnection_Edges(t *testing.T) {
	h, api := newPeeringHandler()
	_, err := h.Create(t.Context(), createRequest(peeringProps(map[string]any{"AccepterPeeringConnectionOptions": map[string]any{"AllowDnsResolutionFromRemoteVpc": nil}})))
	require.NoError(t, err, "a DNS option set to null is left out")
	require.Zero(t, api.calls["ModifyVpcPeeringConnectionOptions"])
	_, err = h.Create(t.Context(), createRequest(peeringProps(map[string]any{"VpcPeeringConnectionId": "pcx-ABC"})))
	requireOutcome(t, err, native.OutcomeRejected, true)
	require.Equal(t, 1, api.calls["AcceptVpcPeeringConnection"], "an ID AWS would read as another is never sent")

	odd := &oddPeering{peeringFake: api}
	h = newPeering(odd, odd)
	odd.failed = true
	progress, err := h.Progress(t.Context(), testRegion, peeringTestID, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Contains(t, progress.Failure.Message, "Peering failed")
	require.Equal(t, native.OutcomeApplied, progress.Failure.Outcome)
	odd.failed = false

	odd.noStatus = true
	_, err = h.Read(t.Context(), testRegion, peeringTestID)
	require.ErrorIs(t, err, native.ErrNotFound, "a connection without a status isn't accepted")
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Empty(t, resources, "a listed connection AWS doesn't show as accepted is left out")
	odd.noStatus = false

	odd.empty = true
	_, err = h.Read(t.Context(), testRegion, peeringTestID)
	require.ErrorIs(t, err, native.ErrNotFound)
	odd.empty = false

	odd.noAccount = true
	_, err = h.Read(t.Context(), testRegion, peeringTestID)
	require.ErrorContains(t, err, "no account")
	odd.noAccount = false

	api.errs["DescribeVpcPeeringConnections"] = peeringFault("RequestLimitExceeded", "Request limit exceeded.")
	_, err = h.Progress(t.Context(), testRegion, peeringTestID, native.OperationUpdate)
	require.ErrorContains(t, err, "RequestLimitExceeded")
}

// oddPeering answers with what AWS rarely returns.
type oddPeering struct {
	*peeringFake
	failed, noStatus, empty, noAccount, provisioning, deleted bool
}

func (o *oddPeering) DescribeVpcPeeringConnections(ctx context.Context, in *awsec2.DescribeVpcPeeringConnectionsInput, opts ...func(*awsec2.Options)) (*awsec2.DescribeVpcPeeringConnectionsOutput, error) {
	out, err := o.peeringFake.DescribeVpcPeeringConnections(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	if o.empty {
		return &awsec2.DescribeVpcPeeringConnectionsOutput{}, nil
	}
	for i := range out.VpcPeeringConnections {
		switch {
		case o.failed:
			out.VpcPeeringConnections[i].Status = &types.VpcPeeringConnectionStateReason{Code: types.VpcPeeringConnectionStateReasonCodeFailed, Message: aws.String("Peering failed")}
		case o.noStatus:
			out.VpcPeeringConnections[i].Status = nil
		case o.provisioning:
			out.VpcPeeringConnections[i].Status = &types.VpcPeeringConnectionStateReason{Code: types.VpcPeeringConnectionStateReasonCodeProvisioning}
		case o.deleted:
			out.VpcPeeringConnections[i].Status = &types.VpcPeeringConnectionStateReason{Code: types.VpcPeeringConnectionStateReasonCodeDeleted}
		}
	}
	return out, nil
}

func (o *oddPeering) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, opts ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	if o.noAccount {
		return &sts.GetCallerIdentityOutput{}, nil
	}
	return o.peeringFake.GetCallerIdentity(ctx, in, opts...)
}

// unmodeledClientError returns an AWS 4xx as the SDK returns one whose code the service's model doesn't list, such as
// EC2's UnauthorizedOperation: its fault is unknown, so only the HTTP status shows it is the request's fault.
func unmodeledClientError(code string) error {
	return &smithy.OperationError{
		ServiceID:     "EC2",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: code, Message: "You are not authorized to perform this operation."},
		},
	}
}

// Test_Accepted_DeleteReadRejected checks that a delete whose read before the call fails with a 4xx AWS's model doesn't
// list is a client failure that applied nothing, so UCP answers 400 rather than 500.
func Test_Accepted_DeleteReadRejected(t *testing.T) {
	denied := unmodeledClientError("UnauthorizedOperation")
	for name, tc := range map[string]func() (native.Handler, string){
		"VPC peering connection": func() (native.Handler, string) {
			h, api := newPeeringHandler()
			api.errs["DescribeVpcPeeringConnections"] = denied
			return h, peeringTestID
		},
		"transit gateway peering attachment": func() (native.Handler, string) {
			h, api := newTgwPeeringHandler()
			api.errs["DescribeTransitGatewayPeeringAttachments"] = denied
			return h, tgwPeeringTestID
		},
		"transit gateway VPC attachment": func() (native.Handler, string) {
			h, api := newTgwVpcHandler()
			api.errs["DescribeTransitGatewayAttachments"] = denied
			return h, tgwVpcTestID
		},
		"VPC endpoint connection": func() (native.Handler, string) {
			h, api := newEndpointConnHandler()
			api.errs["DescribeVpcEndpointConnections"] = denied
			return h, endpointTestIdentifier
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, id := tc()
			err := h.Delete(t.Context(), testRegion, id)
			require.ErrorContains(t, err, "UnauthorizedOperation")
			requireOutcome(t, err, native.OutcomeRejected, true)
		})
	}
}

// Test_AcceptedVPCPeeringConnection_WaitsForActive checks that a create and an update set the accepter's options only
// once AWS shows the connection active, because AWS refuses them while a connection between Regions is provisioning.
func Test_AcceptedVPCPeeringConnection_WaitsForActive(t *testing.T) {
	h, api := newPeeringHandler()
	paused := 0
	h.pause = func(context.Context, time.Duration) { paused++ }
	id, err := h.Create(t.Context(), createRequest(peeringProps(nil)))
	require.NoError(t, err, "the fake refuses options until the connection is active")
	require.Equal(t, peeringTestID, id)
	require.Equal(t, peeringProvisioningReads, paused, "the create waited while the connection was provisioning")
	require.Equal(t, map[string]any{"AllowDnsResolutionFromRemoteVpc": true}, api.store.Resource(acceptedPeeringType, peeringTestID)["AccepterPeeringConnectionOptions"])

	for name, tc := range map[string]struct {
		set     func(o *oddPeering)
		message string
	}{
		"still provisioning": {func(o *oddPeering) { o.provisioning = true }, "wasn't active within 20s"},
		"ended":              {func(o *oddPeering) { o.deleted = true }, "no longer shows it accepted"},
		"read fails": {func(o *oddPeering) {
			o.errs["DescribeVpcPeeringConnections"] = peeringFault("RequestLimitExceeded", "Request limit exceeded.")
		}, "RequestLimitExceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			_, api := newPeeringHandler()
			odd := &oddPeering{peeringFake: api}
			h := newPeering(odd, odd)
			paused := 0
			h.pause = func(context.Context, time.Duration) { paused++ }
			_, err := api.AcceptVpcPeeringConnection(t.Context(), &awsec2.AcceptVpcPeeringConnectionInput{VpcPeeringConnectionId: aws.String(peeringTestID)})
			require.NoError(t, err)
			tc.set(odd)
			id, err := h.Create(t.Context(), createRequest(peeringProps(nil)))
			require.Equal(t, peeringTestID, id, "AWS accepted the connection")
			requireOutcome(t, err, native.OutcomePartial, false)
			require.ErrorContains(t, err, tc.message)
			require.ErrorContains(t, err, "Deploy again")
			require.Zero(t, api.calls["ModifyVpcPeeringConnectionOptions"])
			if tc.message == "RequestLimitExceeded" {
				var failure *native.Failure
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.Throttled)
			}
			if name == "still provisioning" {
				require.Equal(t, int(peeringActiveWait/peeringActivePoll), paused, "the create waited for at most peeringActiveWait")
			}

			current := map[string]any{"VpcPeeringConnectionId": peeringTestID, "AccepterPeeringConnectionOptions": map[string]any{"AllowDnsResolutionFromRemoteVpc": false}}
			err = h.Update(t.Context(), updateRequest(t, peeringTestID, current, peeringProps(nil)))
			switch name {
			case "still provisioning":
				var notReady *native.NotReady
				require.ErrorAs(t, err, &notReady, "AWS changed nothing, so the update can wait")
			case "ended":
				require.ErrorIs(t, err, native.ErrNotFound)
			default:
				require.ErrorContains(t, err, "RequestLimitExceeded")
			}
			require.Zero(t, api.calls["ModifyVpcPeeringConnectionOptions"])
		})
	}
}

// Test_AcceptedVPCPeeringConnection_OmittedOption checks, through UCP, that a take-over by a template that leaves the
// accepter's DNS option out keeps the value AWS has, and that a template that leaves out an option an earlier deploy set
// sets it back to false.
func Test_AcceptedVPCPeeringConnection_OmittedOption(t *testing.T) {
	var api *peeringFake
	s := peeringSuite(t)
	s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		addPeeringRequests(store)
		api = newPeeringFake(store)
		return newPeering(api, api)
	}
	d := nativetest.NewDeployment(t, s)
	options := func() any {
		return api.store.Resource(acceptedPeeringType, peeringTestID)["AccepterPeeringConnectionOptions"]
	}
	require.NoError(t, acceptPeering(peeringTestID)(t.Context(), api))
	require.NoError(t, readPeering(peeringTestID, peeringProvisioningReads)(t.Context(), api))
	require.NoError(t, peeringDNS(peeringTestID, true)(t.Context(), api), "the option is set outside Radius")
	modifies := api.calls["ModifyVpcPeeringConnectionOptions"]

	d.Deploy(peeringProps(map[string]any{"AccepterPeeringConnectionOptions": nil}))
	require.Equal(t, map[string]any{"AllowDnsResolutionFromRemoteVpc": true}, options(), "the take-over keeps the value AWS has")
	require.Equal(t, modifies, api.calls["ModifyVpcPeeringConnectionOptions"])

	d.Deploy(peeringProps(nil))
	d.Deploy(peeringProps(map[string]any{"AccepterPeeringConnectionOptions": nil}))
	require.Equal(t, map[string]any{"AllowDnsResolutionFromRemoteVpc": false}, options(), "a template that no longer sets the option sets it back to false")
}

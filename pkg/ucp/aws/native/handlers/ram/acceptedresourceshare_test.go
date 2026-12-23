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

package ram

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsram "github.com/aws/aws-sdk-go-v2/service/ram"
	"github.com/aws/aws-sdk-go-v2/service/ram/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const testRegion = "us-west-2"

// handWritten returns the hand-written schema or metadata file.
func handWritten(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

// createRequest returns the create of properties, with a client token of its own for each share, as UCP gives each
// create.
func createRequest(properties map[string]any) native.CreateRequest {
	arn, _ := properties["ResourceShareArn"].(string)
	return native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: "token-" + arn}
}

// updateRequest returns the update from current to desired, with the patch UCP would compute.
func updateRequest(t *testing.T, identifier string, current map[string]any, desired map[string]any) native.UpdateRequest {
	patch, err := jsondiff.Compare(current, desired)
	require.NoError(t, err)
	return native.UpdateRequest{Region: testRegion, Identifier: identifier, Current: current, Desired: desired, Patch: patch}
}

// shareProps returns the template that accepts shareTestARN, with changes, where a nil value removes the property.
func shareProps(changes map[string]any) map[string]any {
	out := map[string]any{"ResourceShareArn": shareTestARN}
	maps.Copy(out, changes)
	for k, v := range out {
		if v == nil {
			delete(out, k)
		}
	}
	return out
}

func newShareHandler() (*AcceptedResourceShare, *shareFake) {
	store := awsfake.NewCloudControl()
	addShares(store)
	f := newShareFake(store)
	return NewAcceptedResourceShare(f, f), f
}

// requireOutcome checks that err is a failure with outcome, and whether it is a client error.
func requireOutcome(t *testing.T, err error, outcome native.Outcome, client bool) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, client, failure.ClientError, failure.Message)
}

func Test_Suite_AcceptedResourceShare(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    acceptedShareType,
		Schema:      handWritten(t, "aws-ram-acceptedresourceshare.json"),
		Metadata:    handWritten(t, "aws-ram-acceptedresourceshare.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addShares(store)
			f := newShareFake(store)
			return NewAcceptedResourceShare(f, f)
		},
		IdentifierProperty: "ResourceShareArn",
		Properties:         shareProps(nil),
		Identifier:         shareTestARN,
		// The share's ARN is the only property a template sets, and it is create-only.
		Changed:          shareProps(nil),
		CreateOnlyChange: shareProps(map[string]any{"ResourceShareArn": shareTestOther}),
		// The account can't accept a share again once it left it, without a new invitation.
		CreateFails: true,
		Invalid: []map[string]any{
			shareProps(map[string]any{"ResourceShareArn": "arn:aws:ram:us-west-2:210987654321:resource-share/01234567-89AB-CDEF-0123-456789ABCDE0"}),
			shareProps(map[string]any{"ResourceShareArn": "arn:aws:ram:us-west-2:210987654321:resource-share/abc"}),
			shareProps(map[string]any{"ResourceShareArn": "arn:aws:ram:us-west-2:210987654321:resource-share-invitation/01234567-89ab-cdef-0123-456789abcde0"}),
			shareProps(map[string]any{"ResourceShareArn": "arn:aws:ram:us-west-2:21098765432:resource-share/01234567-89ab-cdef-0123-456789abcde0"}),
			shareProps(map[string]any{"ResourceShareArn": "01234567-89ab-cdef-0123-456789abcde0"}),
			shareProps(map[string]any{"ResourceShareArn": 7}),
		},
		EmptyRejected: []string{"ResourceShareArn"},
		API:           acceptedShareAPI,
	})
}

func Test_AcceptedResourceShare_Create(t *testing.T) {
	h, api := newShareHandler()
	id, err := h.Create(t.Context(), createRequest(shareProps(nil)))
	require.NoError(t, err)
	require.Equal(t, shareTestARN, id)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true, State: "ACTIVE"}, progress)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"ResourceShareArn": shareTestARN, "Name": "share-e0", "OwningAccountId": shareTestOwner}, properties)

	calls := api.calls["AcceptResourceShareInvitation"]
	id, err = h.Create(t.Context(), createRequest(shareProps(nil)))
	require.NoError(t, err, "a share the account is a member of already needs no accept")
	require.Equal(t, shareTestARN, id)
	require.Equal(t, calls, api.calls["AcceptResourceShareInvitation"])

	for name, tc := range map[string]struct {
		arn  string
		want string
	}{
		"missing":  {shareTestMissing, "AWS has no invitation of the share for this account"},
		"rejected": {shareTestRejected, "latest invitation for this account is REJECTED"},
		"expired":  {shareTestExpired, "latest invitation for this account is EXPIRED"},
	} {
		t.Run(name, func(t *testing.T) {
			id, err := h.Create(t.Context(), createRequest(shareProps(map[string]any{"ResourceShareArn": tc.arn})))
			require.Empty(t, id, "AWS accepted nothing")
			requireOutcome(t, err, native.OutcomeRejected, true)
			require.ErrorContains(t, err, "no pending invitation")
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, calls, api.calls["AcceptResourceShareInvitation"], "the handler sends no accept")
		})
	}

	_, err = h.Create(t.Context(), createRequest(map[string]any{}))
	requireOutcome(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), createRequest(shareProps(map[string]any{"ResourceShareArn": "arn:aws:ram:us-west-2:210987654321:resource-share/abc"})))
	requireOutcome(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: "us-east-1", Properties: shareProps(nil)})
	requireOutcome(t, err, native.OutcomeRejected, true)
	require.ErrorContains(t, err, "us-east-1")
}

// Test_AcceptedResourceShare_CreateFails checks what a create returns when a call fails, or the accept's outcome is
// unknown.
func Test_AcceptedResourceShare_CreateFails(t *testing.T) {
	h, api := newShareHandler()
	api.errs["AcceptResourceShareInvitation"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), createRequest(shareProps(nil)))
	require.Equal(t, shareTestARN, id, "AWS may have accepted the invitation")
	require.False(t, errors.As(err, new(*native.Failure)))

	api.errs["AcceptResourceShareInvitation"] = shareFault("ThrottlingException", "Rate exceeded")
	id, err = h.Create(t.Context(), createRequest(shareProps(nil)))
	require.Empty(t, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)

	api.errs["AcceptResourceShareInvitation"] = nil
	api.errs["GetResourceShareInvitations"] = shareFault("ThrottlingException", "Rate exceeded")
	calls := api.calls["AcceptResourceShareInvitation"]
	id, err = h.Create(t.Context(), createRequest(shareProps(nil)))
	require.Empty(t, id)
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.Equal(t, calls, api.calls["AcceptResourceShareInvitation"])

	api.errs["GetResourceShareInvitations"] = nil
	api.errs["GetResourceShares"] = errors.New("connection reset")
	id, err = h.Create(t.Context(), createRequest(shareProps(map[string]any{"ResourceShareArn": shareTestMissing})))
	require.Empty(t, id)
	require.ErrorContains(t, err, "connection reset")
}

// acceptedOnAccept answers an accept as if another attempt accepted the invitation just before it, or as if the owner
// rejected it when rejected is true.
type acceptedOnAccept struct {
	*shareFake
	rejected bool
}

func (a *acceptedOnAccept) AcceptResourceShareInvitation(ctx context.Context, in *awsram.AcceptResourceShareInvitationInput, opts ...func(*awsram.Options)) (*awsram.AcceptResourceShareInvitationOutput, error) {
	if a.rejected {
		return nil, shareFault(invitationRejected, "You previously rejected resource share invitation "+aws.ToString(in.ResourceShareInvitationArn)+".")
	}
	if _, err := a.shareFake.AcceptResourceShareInvitation(ctx, in, opts...); err != nil {
		return nil, err
	}
	return nil, shareFault(invitationAccepted, "You have already accepted resource share invitation "+aws.ToString(in.ResourceShareInvitationArn)+".")
}

func Test_AcceptedResourceShare_CreateRace(t *testing.T) {
	_, api := newShareHandler()
	h := NewAcceptedResourceShare(&acceptedOnAccept{shareFake: api}, api)
	id, err := h.Create(t.Context(), createRequest(shareProps(nil)))
	require.NoError(t, err, "the account is a member of the share")
	require.Equal(t, shareTestARN, id)

	h = NewAcceptedResourceShare(&acceptedOnAccept{shareFake: api, rejected: true}, api)
	id, err = h.Create(t.Context(), createRequest(shareProps(map[string]any{"ResourceShareArn": shareTestOther})))
	require.Empty(t, id)
	requireOutcome(t, err, native.OutcomeRejected, true)
	require.ErrorContains(t, err, invitationRejected)
}

func Test_AcceptedResourceShare_Read(t *testing.T) {
	h, api := newShareHandler()
	for _, arn := range []string{shareTestARN, shareTestRejected, shareTestMissing} {
		_, err := h.Read(t.Context(), testRegion, arn)
		require.ErrorIs(t, err, native.ErrNotFound, "%s isn't accepted", arn)
	}
	_, err := h.Read(t.Context(), testRegion, "arn:aws:ram:us-west-2:210987654321:resource-share/ABC")
	requireOutcome(t, err, native.OutcomeRejected, true)

	_, err = h.Create(t.Context(), createRequest(shareProps(nil)))
	require.NoError(t, err)
	s := api.store.Resource(shareRequestType, shareTestARN)
	s["Status"] = string(types.ResourceShareStatusDeleting)
	api.store.Put(shareRequestType, shareTestARN, s)
	_, err = h.Read(t.Context(), testRegion, shareTestARN)
	require.ErrorIs(t, err, native.ErrNotFound, "a share being deleted is ending")
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Empty(t, resources)

	s["Status"] = string(types.ResourceShareStatusActive)
	api.store.Put(shareRequestType, shareTestARN, s)
	resources, err = h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Equal(t, []native.Resource{{Identifier: shareTestARN, Properties: map[string]any{"ResourceShareArn": shareTestARN, "Name": "share-e0", "OwningAccountId": shareTestOwner}}}, resources)

	api.errs["GetResourceShares"] = shareFault("ThrottlingException", "Rate exceeded")
	_, err = h.Read(t.Context(), testRegion, shareTestARN)
	require.ErrorContains(t, err, "ThrottlingException")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "ThrottlingException")
}

func Test_AcceptedResourceShare_Update(t *testing.T) {
	h, api := newShareHandler()
	_, err := h.Create(t.Context(), createRequest(shareProps(nil)))
	require.NoError(t, err)
	current, err := h.Read(t.Context(), testRegion, shareTestARN)
	require.NoError(t, err)
	calls := maps.Clone(api.calls)
	require.NoError(t, h.Update(t.Context(), updateRequest(t, shareTestARN, current, shareProps(nil))))
	require.Equal(t, calls, api.calls, "an update makes no call")
	progress, err := h.Progress(t.Context(), testRegion, shareTestARN, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	err = h.Update(t.Context(), updateRequest(t, shareTestARN, current, shareProps(map[string]any{"ResourceShareArn": 1})))
	requireOutcome(t, err, native.OutcomeRejected, true)
}

func Test_AcceptedResourceShare_Delete(t *testing.T) {
	h, api := newShareHandler()
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, shareTestARN), native.ErrNotFound, "a share pending acceptance has no acceptance to delete")
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, shareTestMissing), native.ErrNotFound)
	require.Zero(t, api.calls["DisassociateResourceShare"])

	_, err := h.Create(t.Context(), createRequest(shareProps(nil)))
	require.NoError(t, err)
	progress, err := h.Progress(t.Context(), testRegion, shareTestARN, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "ACTIVE", Waiting: "left"}, progress, "the account is still a member")
	require.NoError(t, h.Delete(t.Context(), testRegion, shareTestARN))
	_, err = h.Progress(t.Context(), testRegion, shareTestARN, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	// AWS doesn't let the account leave a share of a placement group, so the owner removes it.
	_, err = h.Create(t.Context(), createRequest(shareProps(map[string]any{"ResourceShareArn": shareTestFixed})))
	require.NoError(t, err)
	err = h.Delete(t.Context(), testRegion, shareTestFixed)
	requireOutcome(t, err, native.OutcomeRejected, true)
	require.ErrorContains(t, err, "owner must remove this account")
	require.ErrorContains(t, err, shareNotPermitted)
	api.store.Remove(acceptedShareType, shareTestFixed)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, shareTestFixed), native.ErrNotFound, "a delete then removes only the record")

	_, err = h.Create(t.Context(), createRequest(shareProps(map[string]any{"ResourceShareArn": shareTestOther})))
	require.NoError(t, err)
	api.errs["GetCallerIdentity"] = errors.New("sts down")
	require.ErrorContains(t, h.Delete(t.Context(), testRegion, shareTestOther), "sts down")
	api.errs["GetCallerIdentity"] = nil

	// The owner deletes the share between the read and the leave, and AWS ends it.
	racing := NewAcceptedResourceShare(&endedOnLeave{shareFake: api, gone: true}, api)
	require.ErrorIs(t, racing.Delete(t.Context(), testRegion, shareTestOther), native.ErrNotFound)

	// The owner shares the share the account left with it again.
	addInvitation(api.store, shareTestARN, shareTestAccount, types.ResourceShareInvitationStatusPending)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: shareProps(nil), ClientToken: "another"})
	require.NoError(t, err)
	racing = NewAcceptedResourceShare(&endedOnLeave{shareFake: api}, api)
	err = racing.Delete(t.Context(), testRegion, shareTestARN)
	requireOutcome(t, err, native.OutcomeRejected, true)
	require.ErrorContains(t, err, shareState, "a share AWS still lists can't be left in its state")
}

// endedOnLeave answers a leave as if the owner were deleting the share. When gone is true, AWS no longer lists the
// share for the account.
type endedOnLeave struct {
	*shareFake
	gone bool
}

func (e *endedOnLeave) DisassociateResourceShare(ctx context.Context, in *awsram.DisassociateResourceShareInput, opts ...func(*awsram.Options)) (*awsram.DisassociateResourceShareOutput, error) {
	if e.gone {
		e.store.Remove(acceptedShareType, aws.ToString(in.ResourceShareArn))
	}
	return nil, shareFault(shareState, "The requested operation isn't valid for the resource share in its current state.")
}

// Test_DeleteReadRejected checks that a delete whose read before the call fails with a 4xx AWS's model doesn't list,
// whose fault the SDK leaves unknown, is a client failure that applied nothing, so UCP answers 400 rather than 500.
func Test_DeleteReadRejected(t *testing.T) {
	h, api := newShareHandler()
	api.errs["GetResourceShares"] = &smithy.OperationError{
		ServiceID:     "RAM",
		OperationName: "GetResourceShares",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"},
		},
	}
	err := h.Delete(t.Context(), testRegion, shareTestARN)
	require.ErrorContains(t, err, "AccessDeniedException")
	requireOutcome(t, err, native.OutcomeRejected, true)
}

// Test_AcceptedResourceShare_RetriedAccept checks that a create reads the share after AWS answers a retried accept
// with an error, and finishes when an earlier attempt, whose response was lost, accepted it.
func Test_AcceptedResourceShare_RetriedAccept(t *testing.T) {
	_, api := newShareHandler()
	h := NewAcceptedResourceShare(&lostAccept{shareFake: api}, api)
	id, err := h.Create(t.Context(), createRequest(shareProps(nil)))
	require.NoError(t, err)
	require.Equal(t, shareTestARN, id)
}

// lostAccept applies an accept, then answers as AWS answers the SDK's retry of an accept whose response was lost.
type lostAccept struct {
	*shareFake
}

func (l *lostAccept) AcceptResourceShareInvitation(ctx context.Context, in *awsram.AcceptResourceShareInvitationInput, opts ...func(*awsram.Options)) (*awsram.AcceptResourceShareInvitationOutput, error) {
	if _, err := l.shareFake.AcceptResourceShareInvitation(ctx, in, opts...); err != nil {
		return nil, err
	}
	return nil, &retry.MaxAttemptsError{Attempt: 2, Err: shareFault(invitationAccepted, "The invitation was already accepted.")}
}

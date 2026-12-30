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
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsram "github.com/aws/aws-sdk-go-v2/service/ram"
	"github.com/aws/aws-sdk-go-v2/service/ram/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// shareTestAccount is the account that accepts, and shareTestOwner the account that owns the shares.
	shareTestAccount = "123456789012"
	shareTestOwner   = "210987654321"

	// shareTestARN and shareTestOther are shares with a pending invitation for shareTestAccount, shareTestFixed one of
	// a resource type an account can't leave, shareTestRejected one whose invitation the account rejected,
	// shareTestExpired one whose invitation expired, and shareTestMissing one AWS doesn't have.
	shareTestARN      = "arn:aws:ram:us-west-2:210987654321:resource-share/01234567-89ab-cdef-0123-456789abcde0"
	shareTestOther    = "arn:aws:ram:us-west-2:210987654321:resource-share/01234567-89ab-cdef-0123-456789abcde1"
	shareTestFixed    = "arn:aws:ram:us-west-2:210987654321:resource-share/01234567-89ab-cdef-0123-456789abcde2"
	shareTestRejected = "arn:aws:ram:us-west-2:210987654321:resource-share/01234567-89ab-cdef-0123-456789abcde3"
	shareTestExpired  = "arn:aws:ram:us-west-2:210987654321:resource-share/01234567-89ab-cdef-0123-456789abcde4"
	shareTestMissing  = "arn:aws:ram:us-west-2:210987654321:resource-share/01234567-89ab-cdef-0123-456789abcdef"

	// shareRequestType keeps the fake's shares in the store, and invitationType their invitations, apart from the
	// acceptances the handler serves.
	shareRequestType = "AWS::RAM::ResourceShare"
	invitationType   = "AWS::RAM::ResourceShareInvitation"

	// Codes of values AWS doesn't take.
	shareMalformed        = "MalformedArnException"
	shareInvalidParameter = "InvalidParameterException"
	shareInvalidMax       = "InvalidMaxResultsException"
	shareTokenMismatch    = "IdempotentParameterMismatchException"
)

// shareFault returns the client fault AWS returns with the code, with HTTP status 400, as the SDK returns it.
func shareFault(code string, message string) error {
	return &smithy.OperationError{
		ServiceID:     "RAM",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient},
		},
	}
}

// addShares adds the fake's shares and their invitations to store.
func addShares(store *awsfake.CloudControl) {
	for _, arn := range []string{shareTestARN, shareTestOther, shareTestRejected, shareTestExpired} {
		addShare(store, arn, true)
	}
	addShare(store, shareTestFixed, false)
	for arn, status := range map[string]types.ResourceShareInvitationStatus{
		shareTestARN:      types.ResourceShareInvitationStatusPending,
		shareTestOther:    types.ResourceShareInvitationStatusPending,
		shareTestFixed:    types.ResourceShareInvitationStatusPending,
		shareTestRejected: types.ResourceShareInvitationStatusRejected,
		shareTestExpired:  types.ResourceShareInvitationStatusExpired,
	} {
		addInvitation(store, arn, shareTestAccount, status)
	}
}

// addShare adds an active share of shareTestOwner to store. leavable is whether its resource types let an account
// leave it.
func addShare(store *awsfake.CloudControl, arn string, leavable bool) {
	store.Put(shareRequestType, arn, map[string]any{
		"Name":            "share-" + arn[len(arn)-2:],
		"OwningAccountId": shareTestOwner,
		"Status":          string(types.ResourceShareStatusActive),
		"Leavable":        leavable,
	})
}

// addInvitation adds an invitation of the share for receiver to store, in status, after every invitation the store
// has, and returns its ARN.
func addInvitation(store *awsfake.CloudControl, share string, receiver string, status types.ResourceShareInvitationStatus) string {
	n := len(store.List(invitationType))
	arn := fmt.Sprintf("arn:aws:ram:us-west-2:%s:resource-share-invitation/fedcba98-7654-3210-fedc-ba98765432%02d", shareTestOwner, n)
	store.Put(invitationType, arn, map[string]any{"ResourceShareArn": share, "Receiver": receiver, "Status": string(status), "Seq": n})
	return arn
}

// shareFake is an in-memory RAM and STS API for resource shares another account shares with shareTestAccount, which
// calls AWS as shareTestAccount. It keeps the acceptances in an awsfake store, in the type's property format, so the
// suite's Cloud Control sees the same resources, and the shares and invitations under shareRequestType and
// invitationType. The account is a member of a share exactly when the store has its acceptance: an accepted invitation
// whose acceptance the store no longer has is one the account left outside Radius, and AWS no longer returns it, as a
// run against real AWS showed. It follows the rules in acceptedShareAPI, and where AWS's docs are silent it takes the
// side that is harder for the handler.
type shareFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, calls counts the calls of each, and
	// tokens maps a client token to the call and parameters it was first sent with.
	errs   map[string]error
	calls  map[string]int
	tokens map[string]string
}

var (
	_ ShareAPI   = (*shareFake)(nil)
	_ AccountAPI = (*shareFake)(nil)
)

func newShareFake(store *awsfake.CloudControl) *shareFake {
	return &shareFake{store: store, errs: map[string]error{}, calls: map[string]int{}, tokens: map[string]string{}}
}

func (f *shareFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

var (
	// fakeShareARN and fakeInvitationARN are the forms of ARNs AWS takes in the fake's Region. AWS answers any other
	// ARN with MalformedArnException.
	fakeShareARN      = regexp.MustCompile(`^arn:aws:ram:us-west-2:[0-9]{12}:resource-share/(.+)$`)
	fakeInvitationARN = regexp.MustCompile(`^arn:aws:ram:us-west-2:[0-9]{12}:resource-share-invitation/.+$`)
	fakeUUID          = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func malformed() error {
	return shareFault(shareMalformed, "The specified resource share ARN is not valid. Verify the ARN and try again.")
}

func unknownShare(arn string) error {
	return shareFault(shareNotFound, "ResourceShare "+arn+" could not be found.")
}

// token checks a client token of a call, and reports whether AWS already answered it.
func (f *shareFake) token(token *string, call string) (bool, error) {
	if token == nil {
		return false, nil
	}
	first, ok := f.tokens[*token]
	switch {
	case !ok:
		f.tokens[*token] = call
		return false, nil
	case first != call:
		return false, shareFault(shareTokenMismatch, "The client token input parameter matched one that was used with a previous call, but at least one of the other input parameters is different.")
	}
	return true, nil
}

// member reports whether the account is a member of the share with the ARN.
func (f *shareFake) member(arn string) bool {
	return f.store.Resource(acceptedShareType, arn) != nil
}

// invitations returns the ARNs of the invitations the account received, in the order AWS made them, without those of
// a share the account accepted and then left.
func (f *shareFake) invitations() []string {
	out := []string{}
	for _, arn := range f.store.List(invitationType) {
		i := f.store.Resource(invitationType, arn)
		if i["Receiver"] != shareTestAccount {
			continue
		}
		if i["Status"] == string(types.ResourceShareInvitationStatusAccepted) && !f.member(awsapi.String(i, "ResourceShareArn")) {
			continue
		}
		out = append(out, arn)
	}
	slices.SortFunc(out, func(a, b string) int {
		sa, _ := f.store.Resource(invitationType, a)["Seq"].(float64)
		sb, _ := f.store.Resource(invitationType, b)["Seq"].(float64)
		return int(sa - sb)
	})
	return out
}

func (f *shareFake) invitation(arn string) types.ResourceShareInvitation {
	i := f.store.Resource(invitationType, arn)
	share := awsapi.String(i, "ResourceShareArn")
	seq, _ := i["Seq"].(float64)
	out := types.ResourceShareInvitation{
		ResourceShareInvitationArn: aws.String(arn),
		ResourceShareArn:           aws.String(share),
		ReceiverAccountId:          aws.String(awsapi.String(i, "Receiver")),
		SenderAccountId:            aws.String(shareTestOwner),
		Status:                     types.ResourceShareInvitationStatus(awsapi.String(i, "Status")),
		InvitationTimestamp:        aws.Time(time.Unix(1700000000+int64(seq), 0)),
	}
	if s := f.store.Resource(shareRequestType, share); s != nil {
		out.ResourceShareName = aws.String(awsapi.String(s, "Name"))
	}
	return out
}

// page returns the items from the page NextToken names, at most maxResults of them, and the token of the next page.
func page[T any](items []T, maxResults *int32, nextToken *string) ([]T, *string, error) {
	if maxResults != nil && (*maxResults < 1 || *maxResults > 500) {
		return nil, nil, shareFault(shareInvalidMax, "The specified value for MaxResults is not valid.")
	}
	// AWS's pages can be empty while NextToken says there are more, as the API reference warns, so the fake answers
	// the first call with an empty page whenever there is anything to list.
	if nextToken == nil && len(items) > 0 {
		return nil, aws.String("0"), nil
	}
	start := 0
	if nextToken != nil {
		var err error
		if start, err = strconv.Atoi(*nextToken); err != nil || start > len(items) {
			return nil, nil, shareFault("InvalidNextTokenException", "The specified value for NextToken is not valid.")
		}
	}
	limit := len(items)
	if maxResults != nil {
		limit = int(*maxResults)
	}
	end := min(start+limit, len(items))
	var next *string
	if end < len(items) {
		next = aws.String(strconv.Itoa(end))
	}
	return items[start:end], next, nil
}

func (f *shareFake) GetResourceShareInvitations(ctx context.Context, in *awsram.GetResourceShareInvitationsInput, _ ...func(*awsram.Options)) (*awsram.GetResourceShareInvitationsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetResourceShareInvitations"); err != nil {
		return nil, err
	}
	if len(in.ResourceShareArns) > 0 && len(in.ResourceShareInvitationArns) > 0 {
		return nil, shareFault(shareInvalidParameter, "You cannot use ResourceShareArns and ResourceShareInvitationArns in one request. Specify one parameter and try again.")
	}
	for _, arn := range in.ResourceShareArns {
		match := fakeShareARN.FindStringSubmatch(arn)
		switch {
		case match == nil:
			return nil, malformed()
		case !fakeUUID.MatchString(match[1]):
			return nil, unknownShare(arn)
		}
	}
	matched := []types.ResourceShareInvitation{}
	for _, arn := range f.invitations() {
		i := f.invitation(arn)
		if len(in.ResourceShareArns) > 0 && !slices.Contains(in.ResourceShareArns, aws.ToString(i.ResourceShareArn)) ||
			len(in.ResourceShareInvitationArns) > 0 && !slices.Contains(in.ResourceShareInvitationArns, arn) {
			continue
		}
		matched = append(matched, i)
	}
	items, next, err := page(matched, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	return &awsram.GetResourceShareInvitationsOutput{ResourceShareInvitations: items, NextToken: next}, nil
}

func (f *shareFake) AcceptResourceShareInvitation(ctx context.Context, in *awsram.AcceptResourceShareInvitationInput, _ ...func(*awsram.Options)) (*awsram.AcceptResourceShareInvitationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AcceptResourceShareInvitation"); err != nil {
		return nil, err
	}
	arn := aws.ToString(in.ResourceShareInvitationArn)
	if !fakeInvitationARN.MatchString(arn) {
		return nil, shareFault(shareMalformed, "The specified invitation ARN is not valid.")
	}
	answered, err := f.token(in.ClientToken, "AcceptResourceShareInvitation "+arn)
	if err != nil {
		return nil, err
	}
	i := f.store.Resource(invitationType, arn)
	if i == nil || i["Receiver"] != shareTestAccount {
		return nil, shareFault(invitationNotFound, arn)
	}
	status := types.ResourceShareInvitationStatus(awsapi.String(i, "Status"))
	switch {
	case answered:
		// A call with the client token of an accept AWS made returns its result again.
	case status == types.ResourceShareInvitationStatusAccepted:
		return nil, shareFault(invitationAccepted, "You have already accepted resource share invitation "+arn+".")
	case status == types.ResourceShareInvitationStatusRejected:
		return nil, shareFault(invitationRejected, "You previously rejected resource share invitation "+arn+".")
	case status == types.ResourceShareInvitationStatusExpired:
		return nil, shareFault(invitationExpired, "The resource share invitation "+arn+" has expired.")
	default:
		i["Status"] = string(types.ResourceShareInvitationStatusAccepted)
		f.store.Put(invitationType, arn, i)
		share := awsapi.String(i, "ResourceShareArn")
		f.store.Put(acceptedShareType, share, map[string]any{"ResourceShareArn": share})
	}
	invitation := f.invitation(arn)
	return &awsram.AcceptResourceShareInvitationOutput{ResourceShareInvitation: &invitation, ClientToken: in.ClientToken}, nil
}

// share returns the share with the ARN as GetResourceShares does.
func (f *shareFake) share(arn string) types.ResourceShare {
	s := f.store.Resource(shareRequestType, arn)
	return types.ResourceShare{
		ResourceShareArn:        aws.String(arn),
		Name:                    aws.String(awsapi.String(s, "Name")),
		OwningAccountId:         aws.String(awsapi.String(s, "OwningAccountId")),
		Status:                  types.ResourceShareStatus(awsapi.String(s, "Status")),
		AllowExternalPrincipals: aws.Bool(true),
		FeatureSet:              types.ResourceShareFeatureSetStandard,
	}
}

func (f *shareFake) GetResourceShares(ctx context.Context, in *awsram.GetResourceSharesInput, _ ...func(*awsram.Options)) (*awsram.GetResourceSharesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetResourceShares"); err != nil {
		return nil, err
	}
	switch {
	case in.ResourceOwner != types.ResourceOwnerSelf && in.ResourceOwner != types.ResourceOwnerOtherAccounts:
		return nil, shareFault(shareInvalidParameter, "The resourceOwner parameter must be SELF or OTHER-ACCOUNTS.")
	case len(in.ResourceShareArns) > 0 && in.ResourceShareStatus != "":
		return nil, shareFault(shareInvalidParameter, "You cannot use ResourceShareArns and ResourceShareStatus in one request. Specify one parameter and try again.")
	}
	// The fake's account owns no shares.
	members := []string{}
	if in.ResourceOwner == types.ResourceOwnerOtherAccounts {
		members = f.store.List(acceptedShareType)
	}
	for _, arn := range in.ResourceShareArns {
		match := fakeShareARN.FindStringSubmatch(arn)
		switch {
		case match == nil:
			return nil, malformed()
		case !slices.Contains(members, arn):
			return nil, unknownShare(arn)
		}
	}
	matched := []types.ResourceShare{}
	for _, arn := range members {
		s := f.share(arn)
		if len(in.ResourceShareArns) > 0 && !slices.Contains(in.ResourceShareArns, arn) || in.ResourceShareStatus != "" && s.Status != in.ResourceShareStatus {
			continue
		}
		matched = append(matched, s)
	}
	items, next, err := page(matched, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	return &awsram.GetResourceSharesOutput{ResourceShares: items, NextToken: next}, nil
}

func (f *shareFake) DisassociateResourceShare(ctx context.Context, in *awsram.DisassociateResourceShareInput, _ ...func(*awsram.Options)) (*awsram.DisassociateResourceShareOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DisassociateResourceShare"); err != nil {
		return nil, err
	}
	arn := aws.ToString(in.ResourceShareArn)
	if !fakeShareARN.MatchString(arn) {
		return nil, malformed()
	}
	answered, err := f.token(in.ClientToken, fmt.Sprintf("DisassociateResourceShare %s %v %v %v", arn, in.Principals, in.ResourceArns, in.Sources))
	if err != nil {
		return nil, err
	}
	out := &awsram.DisassociateResourceShareOutput{ClientToken: in.ClientToken, ResourceShareAssociations: []types.ResourceShareAssociation{{
		ResourceShareArn: aws.String(arn),
		AssociatedEntity: aws.String(shareTestAccount),
		AssociationType:  types.ResourceShareAssociationTypePrincipal,
		Status:           types.ResourceShareAssociationStatusDisassociating,
	}}}
	if answered {
		return out, nil
	}
	if !f.member(arn) {
		return nil, unknownShare(arn)
	}
	// An account that doesn't own the share can only remove itself.
	if len(in.ResourceArns) > 0 || len(in.Sources) > 0 || len(in.Principals) != 1 || in.Principals[0] != shareTestAccount {
		return nil, shareFault(shareInvalidParameter, "You must provide your account ID or user/role arn to leave a resource share.")
	}
	s := f.store.Resource(shareRequestType, arn)
	switch {
	case s["Status"] != string(types.ResourceShareStatusActive):
		return nil, shareFault(shareState, "The requested operation isn't valid for the resource share in its current state.")
	case s["Leavable"] != true:
		return nil, shareFault(shareNotPermitted, "You cannot leave resource share "+arn+". The share contains resources of the following resource types, which don't support this action: [ec2:PlacementGroup]. Contact the resource share owner to be removed from the share.")
	}
	f.store.Remove(acceptedShareType, arn)
	return out, nil
}

// GetCallerIdentity returns shareTestAccount, as STS does for the caller.
func (f *shareFake) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCallerIdentity"); err != nil {
		return nil, err
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String(shareTestAccount)}, nil
}

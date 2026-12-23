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
	"net/http"
	"slices"
	"strconv"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	networkmanagersdk "github.com/aws/aws-sdk-go-v2/service/networkmanager"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	attachmentTestRegion = "us-west-2"

	// attachmentTestAccount is the account that owns the core network and accepts, and attachmentTestRequester the
	// account that makes the attachments.
	attachmentTestAccount   = "123456789012"
	attachmentTestRequester = "210987654321"

	// attachmentTestCoreNetwork is a core network of attachmentTestAccount, and attachmentTestOtherCoreNetwork one of
	// attachmentTestRequester.
	attachmentTestCoreNetwork      = "core-network-0123456789abcdef0"
	attachmentTestOtherCoreNetwork = "core-network-0fedcba9876543210"

	// attachmentTestID and attachmentTestOther are attachments to attachmentTestCoreNetwork pending acceptance,
	// attachmentTestOutbound one attachmentTestAccount made to attachmentTestOtherCoreNetwork, pending acceptance by its
	// owner, attachmentTestRejected one attachmentTestAccount rejected, and attachmentTestMissing one AWS doesn't have.
	attachmentTestID       = "attachment-0123456789abcdef0"
	attachmentTestOther    = "attachment-0123456789abcdef1"
	attachmentTestOutbound = "attachment-0123456789abcdef2"
	attachmentTestRejected = "attachment-0123456789abcdef3"
	attachmentTestMissing  = "attachment-0fedcba9876543210"

	// attachmentRequestType keeps the fake's attachments in the store, apart from the acceptances the handler serves.
	attachmentRequestType = "AWS::NetworkManager::VpcAttachment"

	// attachmentCreatingReads is how many lists an attachment the fake accepted stays creating for, then pending a
	// network update for, as AWS listed it in a run against real AWS, and attachmentDeletingReads how many one it
	// deletes stays deleting for, so the handler waits for each.
	attachmentCreatingReads = 2
	attachmentDeletingReads = 2

	// attachmentAcceptedState is the fake's state of an attachment it accepted, which it lists as CREATING, then
	// AVAILABLE, and attachmentGone that of one it deleted, which it no longer lists.
	attachmentAcceptedState = "accepted"
	attachmentGone          = "gone"

	// attachmentAccessDenied is the code of a call by an account that may not make it.
	attachmentAccessDenied = "AccessDeniedException"
)

// attachmentFault returns the client fault AWS returns with the code and HTTP status, as the SDK returns it.
func attachmentFault(status int, code string, message string) error {
	return &smithy.OperationError{
		ServiceID:     "NetworkManager",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient},
		},
	}
}

// addAttachmentRequests adds the fake's attachments to store.
func addAttachmentRequests(store *awsfake.CloudControl) {
	pending := string(types.AttachmentStatePendingAttachmentAcceptance)
	addAttachmentRequest(store, attachmentTestID, attachmentTestCoreNetwork, attachmentTestAccount, attachmentTestRequester, pending)
	addAttachmentRequest(store, attachmentTestOther, attachmentTestCoreNetwork, attachmentTestAccount, attachmentTestRequester, pending)
	addAttachmentRequest(store, attachmentTestOutbound, attachmentTestOtherCoreNetwork, attachmentTestRequester, attachmentTestAccount, pending)
	addAttachmentRequest(store, attachmentTestRejected, attachmentTestCoreNetwork, attachmentTestAccount, attachmentTestRequester, string(types.AttachmentStateRejected))
}

// addAttachmentRequest adds an attachment to the core network that owner owns, which requester made, to store, in
// state.
func addAttachmentRequest(store *awsfake.CloudControl, id string, coreNetwork string, owner string, requester string, state string) {
	store.Put(attachmentRequestType, id, map[string]any{
		"State":            state,
		"CoreNetworkId":    coreNetwork,
		"CoreNetworkOwner": owner,
		"Requester":        requester,
		"Vpc":              "vpc-0aaaaaaaaaaaaaaa1",
	})
}

// attachmentFake is an in-memory Network Manager and STS API for Cloud WAN attachments, which calls AWS as
// attachmentTestAccount. It keeps the acceptances in an awsfake store, in the type's property format, so the suite's
// Cloud Control sees the same resources, and the attachments under attachmentRequestType. An attachment accepted whose
// acceptance the store no longer has was deleted outside Radius, and AWS no longer lists it. It follows the rules in
// acceptedAttachmentAPI, and where AWS's docs are silent it takes the side that is harder for the handler: an
// attachment it accepts stays creating, and one it deletes stays deleting, for a few reads.
type attachmentFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int

	// busy are the core networks that are UPDATING, such as while a change to their policy runs.
	busy map[string]bool
}

var (
	_ AttachmentAPI = (*attachmentFake)(nil)
	_ AccountAPI    = (*attachmentFake)(nil)
)

func newAttachmentFake(store *awsfake.CloudControl) *attachmentFake {
	return &attachmentFake{store: store, errs: map[string]error{}, calls: map[string]int{}, busy: map[string]bool{}}
}

func (f *attachmentFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// hold makes the core network busy, and returns a function that frees it.
func (f *attachmentFake) hold(coreNetwork string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.busy[coreNetwork] = true
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.busy, coreNetwork)
	}
}

// state returns the state AWS lists the attachment with the ID in, moving a creating or deleting attachment on by
// one read when read is true, or attachmentGone when AWS doesn't list it.
func (f *attachmentFake) state(id string, read bool) string {
	request := f.store.Resource(attachmentRequestType, id)
	if request == nil {
		return attachmentGone
	}
	state := awsapi.String(request, "State")
	// The store keeps resources as JSON, so the count comes back as a float64.
	read64, _ := request["Reads"].(float64)
	reads := int(read64)
	switch state {
	case attachmentGone:
		return attachmentGone
	case attachmentAcceptedState:
		if f.store.Resource(acceptedAttachmentType, id) == nil {
			return attachmentGone
		}
		switch {
		case reads >= 2*attachmentCreatingReads:
			return string(types.AttachmentStateAvailable)
		case reads >= attachmentCreatingReads:
			state = string(types.AttachmentStatePendingNetworkUpdate)
		default:
			state = string(types.AttachmentStateCreating)
		}
	case string(types.AttachmentStateDeleting):
		if reads >= attachmentDeletingReads {
			request["State"] = attachmentGone
			f.store.Put(attachmentRequestType, id, request)
			return attachmentGone
		}
	}
	if read {
		request["Reads"] = reads + 1
		f.store.Put(attachmentRequestType, id, request)
	}
	return state
}

// attachment returns the attachment with the ID as ListAttachments does, moving its state on by one read when read
// is true.
func (f *attachmentFake) attachment(id string, read bool) types.Attachment {
	request := f.store.Resource(attachmentRequestType, id)
	coreNetwork := awsapi.String(request, "CoreNetworkId")
	requester := awsapi.String(request, "Requester")
	a := types.Attachment{
		AttachmentId:   aws.String(id),
		AttachmentType: types.AttachmentTypeVpc,
		CoreNetworkId:  aws.String(coreNetwork),
		CoreNetworkArn: aws.String("arn:aws:networkmanager::" + awsapi.String(request, "CoreNetworkOwner") + ":core-network/" + coreNetwork),
		OwnerAccountId: aws.String(requester),
		ResourceArn:    aws.String("arn:aws:ec2:" + attachmentTestRegion + ":" + requester + ":vpc/" + awsapi.String(request, "Vpc")),
		EdgeLocation:   aws.String(attachmentTestRegion),
		SegmentName:    aws.String(segment(request)),
		State:          types.AttachmentState(f.state(id, read)),
	}
	if proposed := awsapi.String(request, "ProposedSegment"); proposed != "" {
		a.ProposedSegmentChange = &types.ProposedSegmentChange{SegmentName: aws.String(proposed), AttachmentPolicyRuleNumber: aws.Int32(200)}
	}
	// A Direct Connect gateway attachment connects to several edges, and an attachment AWS failed has the errors of
	// its last change.
	if locations := awsapi.Strings(request, "EdgeLocations"); len(locations) > 0 {
		a.AttachmentType = types.AttachmentTypeDirectConnectGateway
		a.EdgeLocation = nil
		a.EdgeLocations = locations
	}
	if message := awsapi.String(request, "Error"); message != "" {
		a.LastModificationErrors = []types.AttachmentError{{Code: types.AttachmentErrorCodeSubnetNotFound, Message: aws.String(message)}}
	}
	return a
}

// segment returns the segment of the attachment request is, shared unless it moved.
func segment(request map[string]any) string {
	if s := awsapi.String(request, "Segment"); s != "" {
		return s
	}
	return "shared"
}

// proposeSegment makes the accepted attachment with the ID wait for the core network owner to approve its move to
// segment, as AWS does after a tag change that the core network policy maps to another segment.
func (f *attachmentFake) proposeSegment(id string, segment string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	request := f.store.Resource(attachmentRequestType, id)
	request["State"] = string(types.AttachmentStatePendingTagAcceptance)
	request["ProposedSegment"] = segment
	f.store.Put(attachmentRequestType, id, request)
}

// visible reports whether the caller sees the attachment: it owns the core network or made the attachment.
func visible(request map[string]any) bool {
	return request["CoreNetworkOwner"] == attachmentTestAccount || request["Requester"] == attachmentTestAccount
}

// request checks the ID of a call that names one attachment, and returns the attachment.
func (f *attachmentFake) request(id *string) (map[string]any, error) {
	if id == nil || !attachmentID.MatchString(*id) {
		return nil, attachmentFault(http.StatusBadRequest, attachmentInvalid, "1 validation error detected: Value at 'attachmentId' failed to satisfy constraint: Member must satisfy regular expression pattern: ^attachment-([0-9a-f]{8,17})$")
	}
	request := f.store.Resource(attachmentRequestType, *id)
	if request == nil || !visible(request) || f.state(*id, false) == attachmentGone {
		return nil, attachmentFault(http.StatusNotFound, acceptedAttachmentNotFound, "Resource not found.")
	}
	return request, nil
}

// owned checks that the caller owns the core network of the attachment.
func owned(request map[string]any, call string) error {
	if request["CoreNetworkOwner"] != attachmentTestAccount {
		return attachmentFault(http.StatusForbidden, attachmentAccessDenied, "User "+attachmentTestAccount+" is not authorized to perform: networkmanager:"+call)
	}
	return nil
}

// attachmentStateInvalid is AWS's answer to an accept of an attachment that isn't pending acceptance.
func attachmentStateInvalid() error {
	return attachmentFault(http.StatusBadRequest, attachmentInvalid, "Attachment state is invalid")
}

func (f *attachmentFake) AcceptAttachment(ctx context.Context, in *networkmanagersdk.AcceptAttachmentInput, _ ...func(*networkmanagersdk.Options)) (*networkmanagersdk.AcceptAttachmentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AcceptAttachment"); err != nil {
		return nil, err
	}
	request, err := f.request(in.AttachmentId)
	if err != nil {
		return nil, err
	}
	if err := owned(request, "AcceptAttachment"); err != nil {
		return nil, err
	}
	id := *in.AttachmentId
	state := f.state(id, false)
	if state != string(types.AttachmentStatePendingAttachmentAcceptance) && state != string(types.AttachmentStatePendingTagAcceptance) {
		return nil, attachmentStateInvalid()
	}
	if coreNetwork := awsapi.String(request, "CoreNetworkId"); f.busy[coreNetwork] {
		return nil, attachmentFault(http.StatusBadRequest, attachmentInvalid, "Core network state is invalid. core network id: "+coreNetwork)
	}
	request["State"] = attachmentAcceptedState
	request["Reads"] = 0
	if state == string(types.AttachmentStatePendingTagAcceptance) {
		// The accept approves the move: the attachment moves to the proposed segment, and its network updates.
		request["Segment"] = request["ProposedSegment"]
		delete(request, "ProposedSegment")
		request["Reads"] = attachmentCreatingReads
	}
	f.store.Put(attachmentRequestType, id, request)
	f.store.Put(acceptedAttachmentType, id, map[string]any{"AttachmentId": id})
	a := f.attachment(id, false)
	return &networkmanagersdk.AcceptAttachmentOutput{Attachment: &a}, nil
}

func (f *attachmentFake) DeleteAttachment(ctx context.Context, in *networkmanagersdk.DeleteAttachmentInput, _ ...func(*networkmanagersdk.Options)) (*networkmanagersdk.DeleteAttachmentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteAttachment"); err != nil {
		return nil, err
	}
	request, err := f.request(in.AttachmentId)
	if err != nil {
		return nil, err
	}
	if err := owned(request, "DeleteAttachment"); err != nil {
		return nil, err
	}
	id := *in.AttachmentId
	if f.state(id, false) == string(types.AttachmentStateDeleting) {
		return nil, attachmentStateInvalid()
	}
	request["State"] = string(types.AttachmentStateDeleting)
	request["Reads"] = 0
	f.store.Put(attachmentRequestType, id, request)
	f.store.Remove(acceptedAttachmentType, id)
	a := f.attachment(id, false)
	return &networkmanagersdk.DeleteAttachmentOutput{Attachment: &a}, nil
}

func (f *attachmentFake) ListAttachments(ctx context.Context, in *networkmanagersdk.ListAttachmentsInput, _ ...func(*networkmanagersdk.Options)) (*networkmanagersdk.ListAttachmentsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListAttachments"); err != nil {
		return nil, err
	}
	if in.MaxResults != nil && (*in.MaxResults < 1 || *in.MaxResults > 500) {
		return nil, attachmentFault(http.StatusBadRequest, attachmentInvalid, "1 validation error detected: Value at 'maxResults' failed to satisfy constraint: Member must have value between 1 and 500")
	}
	ids := f.store.List(attachmentRequestType)
	slices.Sort(ids)
	matched := []types.Attachment{}
	for _, id := range ids {
		if !visible(f.store.Resource(attachmentRequestType, id)) || f.state(id, false) == attachmentGone {
			continue
		}
		a := f.attachment(id, true)
		if a.State == attachmentGone ||
			in.CoreNetworkId != nil && aws.ToString(a.CoreNetworkId) != *in.CoreNetworkId ||
			in.State != "" && a.State != in.State ||
			in.AttachmentType != "" && a.AttachmentType != in.AttachmentType ||
			in.EdgeLocation != nil && aws.ToString(a.EdgeLocation) != *in.EdgeLocation {
			continue
		}
		matched = append(matched, a)
	}
	limit := len(matched)
	if in.MaxResults != nil {
		limit = int(*in.MaxResults)
	}
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(*in.NextToken); err != nil {
			return nil, attachmentFault(http.StatusBadRequest, attachmentInvalid, "invalid NextToken")
		}
	}
	out := &networkmanagersdk.ListAttachmentsOutput{}
	for i := start; i < len(matched) && i < start+limit; i++ {
		out.Attachments = append(out.Attachments, matched[i])
	}
	if start+limit < len(matched) {
		out.NextToken = aws.String(strconv.Itoa(start + limit))
	}
	return out, nil
}

// GetCoreNetwork returns the core network with the ID, which is UPDATING while it is busy.
func (f *attachmentFake) GetCoreNetwork(ctx context.Context, in *networkmanagersdk.GetCoreNetworkInput, _ ...func(*networkmanagersdk.Options)) (*networkmanagersdk.GetCoreNetworkOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCoreNetwork"); err != nil {
		return nil, err
	}
	id := aws.ToString(in.CoreNetworkId)
	if id != attachmentTestCoreNetwork {
		return nil, attachmentFault(http.StatusNotFound, acceptedAttachmentNotFound, "Resource not found.")
	}
	state := types.CoreNetworkStateAvailable
	if f.busy[id] {
		state = types.CoreNetworkStateUpdating
	}
	return &networkmanagersdk.GetCoreNetworkOutput{CoreNetwork: &types.CoreNetwork{CoreNetworkId: aws.String(id), State: state}}, nil
}

// GetCallerIdentity returns attachmentTestAccount, as STS does for the caller.
func (f *attachmentFake) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCallerIdentity"); err != nil {
		return nil, err
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String(attachmentTestAccount)}, nil
}

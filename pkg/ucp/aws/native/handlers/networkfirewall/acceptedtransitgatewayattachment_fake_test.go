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
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	networkfirewallsdk "github.com/aws/aws-sdk-go-v2/service/networkfirewall"
	"github.com/aws/aws-sdk-go-v2/service/networkfirewall/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	testRegion = "us-west-2"

	// attachmentTestAccount is the account that owns the transit gateway and accepts, and attachmentTestRequester the
	// account that owns the firewalls.
	attachmentTestAccount   = "123456789012"
	attachmentTestRequester = "210987654321"

	// attachmentTestGateway is a transit gateway of attachmentTestAccount, and attachmentTestOtherGateway one of
	// attachmentTestRequester.
	attachmentTestGateway      = "tgw-0123456789abcdef0"
	attachmentTestOtherGateway = "tgw-0fedcba9876543210"

	// attachmentTestID and attachmentTestOther are firewall attachments to attachmentTestGateway pending acceptance,
	// attachmentTestOutbound one to attachmentTestOtherGateway, pending acceptance by its owner, attachmentTestRejected
	// one attachmentTestAccount rejected, and attachmentTestMissing one AWS doesn't have.
	attachmentTestID       = "tgw-attach-0123456789abcdef0"
	attachmentTestOther    = "tgw-attach-0123456789abcdef1"
	attachmentTestOutbound = "tgw-attach-0123456789abcdef2"
	attachmentTestRejected = "tgw-attach-0123456789abcdef3"
	attachmentTestMissing  = "tgw-attach-0fedcba9876543210"

	// attachmentTestOwn is the attachment of a firewall of attachmentTestAccount to its own transit gateway, which AWS
	// makes available without a request.
	attachmentTestOwn = "tgw-attach-0123456789abcdef4"

	// attachmentRequestType keeps the fake's attachments in the store, apart from the acceptances the handler serves.
	attachmentRequestType = "AWS::NetworkFirewall::Firewall"

	// attachmentPendingReads is how many describes an attachment the fake accepted stays pending for, and
	// attachmentDeletingReads how many one it deletes stays deleting for, so the handler waits for both.
	attachmentPendingReads  = 2
	attachmentDeletingReads = 2

	// attachmentAcceptedState is the fake's state of an attachment it accepted, which it describes as pending, then
	// available.
	attachmentAcceptedState = "accepted"

	// attachmentMalformed is EC2's code of an attachment ID that isn't of the form it assigns.
	attachmentMalformed = "InvalidTransitGatewayAttachmentID.Malformed"
	ec2InvalidParameter = "InvalidParameterValue"
)

// firewallIDPattern is the pattern of a transit gateway attachment ID in Network Firewall's API reference.
var firewallIDPattern = regexp.MustCompile(`^tgw-attach-[0-9a-z]+$`)

// attachmentFault returns the client fault AWS returns with the code, with HTTP status 400, as the SDK returns it.
func attachmentFault(service string, code string, message string) error {
	return &smithy.OperationError{
		ServiceID:     service,
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient},
		},
	}
}

// firewallFault returns Network Firewall's client fault with the code.
func firewallFault(code string, message string) error {
	return attachmentFault("Network Firewall", code, message)
}

// addAttachmentRequests adds the fake's firewall attachments to store.
func addAttachmentRequests(store *awsfake.CloudControl) {
	pending := string(ec2types.TransitGatewayAttachmentStatePendingAcceptance)
	addAttachmentRequest(store, attachmentTestID, attachmentTestGateway, attachmentTestAccount, attachmentTestRequester, pending)
	addAttachmentRequest(store, attachmentTestOther, attachmentTestGateway, attachmentTestAccount, attachmentTestRequester, pending)
	addAttachmentRequest(store, attachmentTestOutbound, attachmentTestOtherGateway, attachmentTestRequester, attachmentTestAccount, pending)
	addAttachmentRequest(store, attachmentTestRejected, attachmentTestGateway, attachmentTestAccount, attachmentTestRequester, string(ec2types.TransitGatewayAttachmentStateRejected))
	addAttachmentRequest(store, attachmentTestOwn, attachmentTestGateway, attachmentTestAccount, attachmentTestAccount, string(ec2types.TransitGatewayAttachmentStateAvailable))
}

// addAttachmentRequest adds the attachment of a firewall that firewallOwner owns to the transit gateway that owner
// owns, to store, in state.
func addAttachmentRequest(store *awsfake.CloudControl, id string, gateway string, owner string, firewallOwner string, state string) {
	store.Put(attachmentRequestType, id, map[string]any{
		"State":          state,
		"TransitGateway": gateway,
		"GatewayOwner":   owner,
		"FirewallOwner":  firewallOwner,
		"Resource":       "vpce-svc-0aaaaaaaaaaaaaaa1",
	})
}

// attachmentFake is an in-memory Network Firewall, EC2, and STS API for the transit gateway attachments of firewalls,
// which calls AWS as attachmentTestAccount. It keeps the acceptances in an awsfake store, in the type's property
// format, so the suite's Cloud Control sees the same resources, and the attachments under attachmentRequestType. An
// attachment accepted whose acceptance the store no longer has was deleted outside Radius, and EC2 describes it as
// deleted. It follows the rules in acceptedAttachmentAPI, and where AWS's docs are silent it takes the side that is
// harder for the handler: an attachment it accepts stays pending, and one it deletes stays deleting, for a few reads.
type attachmentFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var (
	_ AttachmentAPI     = (*attachmentFake)(nil)
	_ TransitGatewayAPI = (*attachmentFake)(nil)
	_ AccountAPI        = (*attachmentFake)(nil)
)

func newAttachmentFake(store *awsfake.CloudControl) *attachmentFake {
	return &attachmentFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *attachmentFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// state returns the state EC2 describes the attachment with the ID in, moving a pending or deleting attachment on by
// one read when read is true, or "" when AWS doesn't have it.
func (f *attachmentFake) state(id string, read bool) string {
	request := f.store.Resource(attachmentRequestType, id)
	if request == nil {
		return ""
	}
	state := awsapi.String(request, "State")
	// The store keeps resources as JSON, so the count comes back as a float64.
	read64, _ := request["Reads"].(float64)
	reads := int(read64)
	switch state {
	case attachmentAcceptedState:
		if f.store.Resource(acceptedAttachmentType, id) == nil {
			return string(ec2types.TransitGatewayAttachmentStateDeleted)
		}
		if reads >= attachmentPendingReads {
			return string(ec2types.TransitGatewayAttachmentStateAvailable)
		}
		state = string(ec2types.TransitGatewayAttachmentStatePending)
	case string(ec2types.TransitGatewayAttachmentStateDeleting):
		if reads >= attachmentDeletingReads {
			request["State"] = string(ec2types.TransitGatewayAttachmentStateDeleted)
			f.store.Put(attachmentRequestType, id, request)
			return string(ec2types.TransitGatewayAttachmentStateDeleted)
		}
	}
	if read {
		request["Reads"] = reads + 1
		f.store.Put(attachmentRequestType, id, request)
	}
	return state
}

// live reports whether state is one of an attachment the transit gateway owner accepted.
func live(state string) bool {
	return slices.Contains(attachmentAccepted, ec2types.TransitGatewayAttachmentState(state))
}

// deletable reports whether AWS deletes an attachment in state. AWS's docs don't say whether it deletes one that is
// rollingBack, so the fake refuses it, as AWS refuses other states.
func deletable(state string) bool {
	return live(state) && state != string(ec2types.TransitGatewayAttachmentStateRollingBack)
}

// attachment returns the attachment with the ID as DescribeTransitGatewayAttachments does, moving its state on by one
// read when read is true.
func (f *attachmentFake) attachment(id string, read bool) ec2types.TransitGatewayAttachment {
	request := f.store.Resource(attachmentRequestType, id)
	return ec2types.TransitGatewayAttachment{
		TransitGatewayAttachmentId: aws.String(id),
		TransitGatewayId:           aws.String(awsapi.String(request, "TransitGateway")),
		TransitGatewayOwnerId:      aws.String(awsapi.String(request, "GatewayOwner")),
		ResourceId:                 aws.String(awsapi.String(request, "Resource")),
		ResourceOwnerId:            aws.String(awsapi.String(request, "FirewallOwner")),
		ResourceType:               ec2types.TransitGatewayAttachmentResourceTypeNetworkFunction,
		State:                      ec2types.TransitGatewayAttachmentState(f.state(id, read)),
	}
}

// firewallRequest checks the ID of a Network Firewall call, and returns the attachment. Network Firewall answers an
// attachment it doesn't have, or that the caller may not change, with access denied.
func (f *attachmentFake) firewallRequest(id *string) (map[string]any, error) {
	if id == nil || !firewallIDPattern.MatchString(*id) {
		return nil, firewallFault(firewallInvalid, "Transit gateway attachment ID has an invalid format.")
	}
	request := f.store.Resource(attachmentRequestType, *id)
	if request == nil || request["GatewayOwner"] != attachmentTestAccount && request["FirewallOwner"] != attachmentTestAccount {
		return nil, firewallFault(firewallDenied, "Access denied: You are not authorized to perform this operation on the specified Transit Gateway Attachment.")
	}
	return request, nil
}

func (f *attachmentFake) AcceptNetworkFirewallTransitGatewayAttachment(ctx context.Context, in *networkfirewallsdk.AcceptNetworkFirewallTransitGatewayAttachmentInput, _ ...func(*networkfirewallsdk.Options)) (*networkfirewallsdk.AcceptNetworkFirewallTransitGatewayAttachmentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AcceptNetworkFirewallTransitGatewayAttachment"); err != nil {
		return nil, err
	}
	request, err := f.firewallRequest(in.TransitGatewayAttachmentId)
	if err != nil {
		return nil, err
	}
	id := *in.TransitGatewayAttachmentId
	if request["GatewayOwner"] != attachmentTestAccount {
		return nil, firewallFault(firewallDenied, "Access denied: You are not authorized to perform this operation on the specified Transit Gateway Attachment.")
	}
	if f.state(id, false) != string(ec2types.TransitGatewayAttachmentStatePendingAcceptance) {
		return nil, firewallFault(firewallInvalid, "Transit Gateway Attachment ID is associated with a firewall in an incorrect state, parameter: ["+id+"]")
	}
	request["State"] = attachmentAcceptedState
	request["Reads"] = 0
	f.store.Put(attachmentRequestType, id, request)
	f.store.Put(acceptedAttachmentType, id, map[string]any{"TransitGatewayAttachmentId": id})
	return &networkfirewallsdk.AcceptNetworkFirewallTransitGatewayAttachmentOutput{
		TransitGatewayAttachmentId:     aws.String(id),
		TransitGatewayAttachmentStatus: types.TransitGatewayAttachmentStatusCreating,
	}, nil
}

func (f *attachmentFake) DeleteNetworkFirewallTransitGatewayAttachment(ctx context.Context, in *networkfirewallsdk.DeleteNetworkFirewallTransitGatewayAttachmentInput, _ ...func(*networkfirewallsdk.Options)) (*networkfirewallsdk.DeleteNetworkFirewallTransitGatewayAttachmentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteNetworkFirewallTransitGatewayAttachment"); err != nil {
		return nil, err
	}
	request, err := f.firewallRequest(in.TransitGatewayAttachmentId)
	if err != nil {
		return nil, err
	}
	id := *in.TransitGatewayAttachmentId
	switch state := f.state(id, false); {
	case state == string(ec2types.TransitGatewayAttachmentStateDeleting) || state == string(ec2types.TransitGatewayAttachmentStateDeleted):
		// Deleting a deleted attachment changes nothing.
	case request["FirewallOwner"] == attachmentTestAccount:
		// AWS attaches a firewall of the transit gateway's own account without a request, and denies its delete by
		// the transit gateway owner, as a run against real AWS showed.
		return nil, firewallFault(firewallDenied, "Access denied: You are not authorized to perform this operation on the specified Transit Gateway Attachment.")
	case deletable(state):
		request["State"] = string(ec2types.TransitGatewayAttachmentStateDeleting)
		request["Reads"] = 0
		f.store.Put(attachmentRequestType, id, request)
		f.store.Remove(acceptedAttachmentType, id)
	default:
		return nil, firewallFault(firewallInvalid, "Transit Gateway Attachment ID is associated with a firewall in an incorrect state, parameter: ["+id+"]")
	}
	return &networkfirewallsdk.DeleteNetworkFirewallTransitGatewayAttachmentOutput{
		TransitGatewayAttachmentId:     aws.String(id),
		TransitGatewayAttachmentStatus: types.TransitGatewayAttachmentStatusDeleting,
	}, nil
}

// attachmentFilters are the filters of DescribeTransitGatewayAttachments the fake supports, by name, each giving the
// value of an attachment it matches.
var attachmentFilters = map[string]func(a ec2types.TransitGatewayAttachment) string{
	"state":                    func(a ec2types.TransitGatewayAttachment) string { return string(a.State) },
	"resource-type":            func(a ec2types.TransitGatewayAttachment) string { return string(a.ResourceType) },
	"transit-gateway-owner-id": func(a ec2types.TransitGatewayAttachment) string { return aws.ToString(a.TransitGatewayOwnerId) },
	"resource-owner-id":        func(a ec2types.TransitGatewayAttachment) string { return aws.ToString(a.ResourceOwnerId) },
}

// visible reports whether EC2 describes the attachment to the caller: it owns the transit gateway or the firewall.
func visible(request map[string]any) bool {
	return request["GatewayOwner"] == attachmentTestAccount || request["FirewallOwner"] == attachmentTestAccount
}

func (f *attachmentFake) DescribeTransitGatewayAttachments(ctx context.Context, in *ec2.DescribeTransitGatewayAttachmentsInput, _ ...func(*ec2.Options)) (*ec2.DescribeTransitGatewayAttachmentsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeTransitGatewayAttachments"); err != nil {
		return nil, err
	}
	if in.MaxResults != nil && (*in.MaxResults < 5 || *in.MaxResults > 1000) {
		return nil, attachmentFault("EC2", ec2InvalidParameter, "Value for parameter maxResults is invalid. Expecting a value between 5 and 1000.")
	}
	ids := f.store.List(attachmentRequestType)
	slices.Sort(ids)
	if len(in.TransitGatewayAttachmentIds) > 0 {
		for _, id := range in.TransitGatewayAttachmentIds {
			if !attachmentID.MatchString(id) {
				return nil, attachmentFault("EC2", attachmentMalformed, "Invalid Transit Gateway Attachment id.")
			}
			if request := f.store.Resource(attachmentRequestType, id); request == nil || !visible(request) {
				return nil, attachmentFault("EC2", attachmentNotFound, "Transit Gateway Attachment "+id+" was deleted or does not exist.")
			}
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(in.TransitGatewayAttachmentIds, id) })
	}
	// AWS can answer a describe with an empty page and a NextToken, as its pagination guide warns, so the fake answers
	// the first call that way whenever it has something to list, before it reads anything.
	if in.NextToken == nil && len(ids) > 0 {
		return &ec2.DescribeTransitGatewayAttachmentsOutput{NextToken: aws.String("0")}, nil
	}
	matched := []ec2types.TransitGatewayAttachment{}
	for _, id := range ids {
		if !visible(f.store.Resource(attachmentRequestType, id)) {
			continue
		}
		a := f.attachment(id, true)
		matches := true
		for _, filter := range in.Filters {
			value, ok := attachmentFilters[aws.ToString(filter.Name)]
			if !ok {
				return nil, attachmentFault("EC2", ec2InvalidParameter, "The filter '"+aws.ToString(filter.Name)+"' is invalid")
			}
			matches = matches && slices.Contains(filter.Values, value(a))
		}
		if matches {
			matched = append(matched, a)
		}
	}
	limit := len(matched)
	if in.MaxResults != nil {
		limit = int(*in.MaxResults)
	}
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(*in.NextToken); err != nil {
			return nil, attachmentFault("EC2", ec2InvalidParameter, "invalid NextToken")
		}
	}
	out := &ec2.DescribeTransitGatewayAttachmentsOutput{}
	for i := start; i < len(matched) && i < start+limit; i++ {
		out.TransitGatewayAttachments = append(out.TransitGatewayAttachments, matched[i])
	}
	if start+limit < len(matched) {
		out.NextToken = aws.String(strconv.Itoa(start + limit))
	}
	return out, nil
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

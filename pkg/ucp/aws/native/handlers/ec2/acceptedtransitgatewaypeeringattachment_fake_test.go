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
	"fmt"
	"slices"
	"strconv"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// tgwTestAccount is the account the fake calls AWS as, and tgwTestOther another account.
	tgwTestAccount = peeringTestAccount
	tgwTestOther   = peeringTestRequester

	// tgwTestTgw is a transit gateway of tgwTestAccount, tgwTestOwnTgw another of it, and tgwTestOtherTgw one of
	// tgwTestOther.
	tgwTestTgw      = "tgw-0aaaaaaaaaaaaaaa1"
	tgwTestOwnTgw   = "tgw-0aaaaaaaaaaaaaaa2"
	tgwTestOtherTgw = "tgw-0bbbbbbbbbbbbbbb1"

	// tgwPeeringTestID and tgwPeeringTestOther are the accepter's sides of peerings tgwTestOther requested with
	// tgwTestTgw, pending acceptance. tgwPeeringTestPair is the accepter's side of an intra-Region peering within
	// tgwTestAccount, pending acceptance, whose requester's side is tgwPeeringTestSource. tgwPeeringTestOutbound is the
	// requester's side of a peering tgwTestAccount requested with tgwTestOther, tgwPeeringTestRejected the accepter's
	// side of one the accepter rejected, and tgwTestMissing an attachment AWS doesn't have.
	tgwPeeringTestID       = "tgw-attach-0123456789abcdef0"
	tgwPeeringTestOther    = "tgw-attach-0123456789abcdef1"
	tgwPeeringTestPair     = "tgw-attach-0123456789abcdef2"
	tgwPeeringTestSource   = "tgw-attach-0123456789abcdef3"
	tgwPeeringTestOutbound = "tgw-attach-0123456789abcdef4"
	tgwPeeringTestRejected = "tgw-attach-0123456789abcdef5"
	tgwTestMissing         = "tgw-attach-0fedcba9876543210"

	// tgwVpcTestID and tgwVpcTestOther are attachments of VPCs of tgwTestOther to tgwTestTgw, pending acceptance,
	// tgwVpcTestRejected one tgwTestAccount rejected, tgwVpcTestOwn an attachment of a VPC of tgwTestAccount to
	// tgwTestTgw, which needed no accept, and tgwVpcTestOutbound one of a VPC of tgwTestAccount to tgwTestOtherTgw,
	// pending acceptance by tgwTestOther.
	tgwVpcTestID       = "tgw-attach-0123456789abcdef6"
	tgwVpcTestOther    = "tgw-attach-0123456789abcdef7"
	tgwVpcTestRejected = "tgw-attach-0123456789abcdef8"
	tgwVpcTestOwn      = "tgw-attach-0123456789abcdef9"
	tgwVpcTestOutbound = "tgw-attach-0123456789abcdefa"

	// tgwRequestType keeps the fake's attachments in the store, apart from the acceptances the handlers serve.
	tgwRequestType = "AWS::EC2::TransitGatewayAttachment"

	// tgwPendingReads is how many describes an attachment the fake accepted stays pending for, and tgwDeletingReads how
	// many one it deletes stays deleting for, so the handler waits for both.
	tgwPendingReads  = 2
	tgwDeletingReads = 2

	// tgwInvalidParameter is the code of a value AWS doesn't take, and tgwMalformed of an attachment ID that isn't in
	// AWS's form.
	tgwInvalidParameter = "InvalidParameterValue"
	tgwMalformed        = "InvalidTransitGatewayAttachmentID.Malformed"

	// tgwAccepted is the state the fake keeps for an attachment it accepted, which it describes as pending, then
	// available.
	tgwAcceptedState = "accepted"
)

// tgwPeering is a peering of the fake: the transit gateway that requested it and the one that accepts it, and the
// ID of each side. A peering across accounts has one ID the fake knows, the accepter's side, or the requester's side
// for one tgwTestAccount requested.
type tgwPeering struct {
	requester, requesterOwner string
	accepter, accepterOwner   string
	accepterSide, sourceSide  string
	status                    string
}

// addTgwPeerings adds the fake's peerings to store.
func addTgwPeerings(store *awsfake.CloudControl) {
	pending := string(types.TransitGatewayAttachmentStatePendingAcceptance)
	for _, p := range []tgwPeering{
		{requester: tgwTestOtherTgw, requesterOwner: tgwTestOther, accepter: tgwTestTgw, accepterOwner: tgwTestAccount, accepterSide: tgwPeeringTestID, status: pending},
		{requester: tgwTestOtherTgw, requesterOwner: tgwTestOther, accepter: tgwTestTgw, accepterOwner: tgwTestAccount, accepterSide: tgwPeeringTestOther, status: pending},
		{requester: tgwTestOwnTgw, requesterOwner: tgwTestAccount, accepter: tgwTestTgw, accepterOwner: tgwTestAccount, accepterSide: tgwPeeringTestPair, sourceSide: tgwPeeringTestSource, status: pending},
		{requester: tgwTestTgw, requesterOwner: tgwTestAccount, accepter: tgwTestOtherTgw, accepterOwner: tgwTestOther, sourceSide: tgwPeeringTestOutbound, status: pending},
		{requester: tgwTestOtherTgw, requesterOwner: tgwTestOther, accepter: tgwTestTgw, accepterOwner: tgwTestAccount, accepterSide: tgwPeeringTestRejected, status: string(types.TransitGatewayAttachmentStateRejected)},
	} {
		addTgwPeering(store, p)
	}
}

// addTgwPeering adds both sides of p that the fake knows to store.
func addTgwPeering(store *awsfake.CloudControl, p tgwPeering) {
	for _, side := range []struct{ id, pair, own, owner, kind string }{
		{p.accepterSide, p.sourceSide, p.accepter, p.accepterOwner, "accepter"},
		{p.sourceSide, p.accepterSide, p.requester, p.requesterOwner, "requester"},
	} {
		if side.id == "" {
			continue
		}
		store.Put(tgwRequestType, side.id, map[string]any{
			"Kind":           "peering",
			"Side":           side.kind,
			"Pair":           side.pair,
			"Status":         p.status,
			"Tgw":            side.own,
			"TgwOwner":       side.owner,
			"Requester":      p.requester,
			"RequesterOwner": p.requesterOwner,
			"Accepter":       p.accepter,
			"AccepterOwner":  p.accepterOwner,
			"Peer":           map[bool]string{true: p.requester, false: p.accepter}[side.kind == "accepter"],
			"PeerOwner":      map[bool]string{true: p.requesterOwner, false: p.accepterOwner}[side.kind == "accepter"],
		})
	}
}

// addTgwVpcAttachments adds the fake's VPC attachments to store.
func addTgwVpcAttachments(store *awsfake.CloudControl) {
	pending := string(types.TransitGatewayAttachmentStatePendingAcceptance)
	for _, a := range []struct{ id, tgw, tgwOwner, vpcOwner, status string }{
		{tgwVpcTestID, tgwTestTgw, tgwTestAccount, tgwTestOther, pending},
		{tgwVpcTestOther, tgwTestTgw, tgwTestAccount, tgwTestOther, pending},
		{tgwVpcTestRejected, tgwTestTgw, tgwTestAccount, tgwTestOther, string(types.TransitGatewayAttachmentStateRejected)},
		{tgwVpcTestOwn, tgwTestTgw, tgwTestAccount, tgwTestAccount, string(types.TransitGatewayAttachmentStateAvailable)},
		{tgwVpcTestOutbound, tgwTestOtherTgw, tgwTestOther, tgwTestAccount, pending},
	} {
		addTgwVpcAttachment(store, a.id, a.tgw, a.tgwOwner, a.vpcOwner, a.status)
	}
}

// addTgwVpcAttachment adds an attachment of a VPC of vpcOwner to tgw, of tgwOwner, to store, in status.
func addTgwVpcAttachment(store *awsfake.CloudControl, id string, tgw string, tgwOwner string, vpcOwner string, status string) {
	store.Put(tgwRequestType, id, map[string]any{
		"Kind":      "vpc",
		"Status":    status,
		"Tgw":       tgw,
		"TgwOwner":  tgwOwner,
		"Vpc":       "vpc-0ccccccccccccccc1",
		"VpcOwner":  vpcOwner,
		"SubnetIds": []any{"subnet-0ccccccccccccccc1", "subnet-0ccccccccccccccc2"},
	})
}

// tgwFake is an in-memory EC2 and STS API for transit gateway peering and VPC attachments, which calls AWS as
// tgwTestAccount. It keeps the acceptances in an awsfake store, in the types' property format, so the suite's Cloud
// Control sees the same resources, and the attachments under tgwRequestType. An attachment accepted whose acceptance
// the store no longer has was deleted outside Radius, and AWS describes it as deleted. Both sides of a peering share
// its state. It follows the rules in tgwPeeringAPI and tgwVpcAPI, and where AWS's docs are silent it takes the side
// that is harder for the handler: an attachment it accepts stays pending, and one it deletes stays deleting, for a few
// reads.
type tgwFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var (
	_ TgwPeeringAPI       = (*tgwFake)(nil)
	_ TgwVpcAttachmentAPI = (*tgwFake)(nil)
	_ AccountAPI          = (*tgwFake)(nil)
)

func newTgwFake(store *awsfake.CloudControl) *tgwFake {
	return &tgwFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *tgwFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// tgwAcceptanceType returns the type whose acceptances keep the attachment of kind.
func tgwAcceptanceType(kind string) string {
	if kind == "peering" {
		return acceptedTgwPeeringType
	}
	return acceptedTgwVpcType
}

// main returns the ID of the side of the attachment with the ID that keeps its state: the accepter's side of a
// peering whose accepter's side the fake knows, and the attachment itself otherwise.
func (f *tgwFake) main(id string) string {
	request := f.store.Resource(tgwRequestType, id)
	if request["Side"] == "requester" && awsapi.String(request, "Pair") != "" {
		return awsapi.String(request, "Pair")
	}
	return id
}

// setStatus sets the status of the attachment with the ID, and of the other side of a peering, with no reads.
func (f *tgwFake) setStatus(id string, status string) {
	for _, side := range []string{id, awsapi.String(f.store.Resource(tgwRequestType, id), "Pair")} {
		if request := f.store.Resource(tgwRequestType, side); request != nil {
			request["Status"] = status
			request["Reads"] = 0
			f.store.Put(tgwRequestType, side, request)
		}
	}
}

// state returns the state AWS describes the attachment with the ID in, moving a pending or deleting attachment on by
// one read when read is true, or "" when AWS doesn't have it. A VPC attachment of an account's own VPC is available
// at once.
func (f *tgwFake) state(id string, read bool) types.TransitGatewayAttachmentState {
	id = f.main(id)
	request := f.store.Resource(tgwRequestType, id)
	if request == nil {
		return ""
	}
	status := awsapi.String(request, "Status")
	// The store keeps resources as JSON, so the count comes back as a float64.
	read64, _ := request["Reads"].(float64)
	reads := int(read64)
	switch status {
	case tgwAcceptedState:
		if f.store.Resource(tgwAcceptanceType(awsapi.String(request, "Kind")), id) == nil {
			return types.TransitGatewayAttachmentStateDeleted
		}
		if reads >= tgwPendingReads {
			return types.TransitGatewayAttachmentStateAvailable
		}
		status = string(types.TransitGatewayAttachmentStatePending)
	case string(types.TransitGatewayAttachmentStateDeleting):
		if reads >= tgwDeletingReads {
			f.setStatus(id, string(types.TransitGatewayAttachmentStateDeleted))
			return types.TransitGatewayAttachmentStateDeleted
		}
	}
	if read {
		request["Reads"] = reads + 1
		f.store.Put(tgwRequestType, id, request)
	}
	return types.TransitGatewayAttachmentState(status)
}

// tgwFault returns the client fault AWS returns with the code, with HTTP status 400, as the SDK returns it.
func tgwFault(code string, message string) error {
	return peeringFault(code, message)
}

// tgwMissing is AWS's answer to a call that names an attachment it doesn't have.
func tgwMissing(id string) error {
	return tgwFault(tgwAttachmentNotFound, fmt.Sprintf("Transit Gateway Attachment %s was deleted or does not exist.", id))
}

// tgwInvalidState is AWS's answer to a call it can't make in the attachment's state.
func tgwInvalidState(id string) error {
	return tgwFault(tgwAttachmentState, id+" is in invalid state")
}

// tgwVisible reports whether tgwTestAccount sees the attachment: it owns the transit gateway of the attachment, the VPC
// of a VPC attachment, or the peer of a peering attachment.
func tgwVisible(request map[string]any) bool {
	return request["TgwOwner"] == tgwTestAccount || request["VpcOwner"] == tgwTestAccount || request["PeerOwner"] == tgwTestAccount
}

// request checks the ID of a call that names one attachment of kind, and returns the attachment.
func (f *tgwFake) request(id *string, kind string) (map[string]any, error) {
	if id == nil || !tgwAttachmentID.MatchString(*id) {
		return nil, tgwFault(tgwMalformed, "Invalid Transit Gateway Attachment id.")
	}
	request := f.store.Resource(tgwRequestType, *id)
	if request == nil || kind != "" && request["Kind"] != kind || !tgwVisible(request) {
		return nil, tgwMissing(*id)
	}
	return request, nil
}

// accept accepts the attachment with the ID of kind, which request is, as tgwTestAccount.
func (f *tgwFake) accept(id string, request map[string]any) error {
	if f.state(id, false) != types.TransitGatewayAttachmentStatePendingAcceptance {
		return tgwInvalidState(id)
	}
	f.setStatus(id, tgwAcceptedState)
	kind := awsapi.String(request, "Kind")
	f.store.Put(tgwAcceptanceType(kind), id, map[string]any{"TransitGatewayAttachmentId": id})
	return nil
}

// remove deletes the attachment with the ID.
func (f *tgwFake) remove(id string) error {
	id = f.main(id)
	switch state := f.state(id, false); state {
	case types.TransitGatewayAttachmentStateDeleting, types.TransitGatewayAttachmentStateDeleted:
		// Deleting a deleted attachment changes nothing.
	case types.TransitGatewayAttachmentStatePending, types.TransitGatewayAttachmentStateAvailable, types.TransitGatewayAttachmentStateModifying:
		f.setStatus(id, string(types.TransitGatewayAttachmentStateDeleting))
		f.store.Remove(tgwAcceptanceType(awsapi.String(f.store.Resource(tgwRequestType, id), "Kind")), id)
	default:
		return tgwInvalidState(id)
	}
	return nil
}

func (f *tgwFake) AcceptTransitGatewayPeeringAttachment(ctx context.Context, in *awsec2.AcceptTransitGatewayPeeringAttachmentInput, _ ...func(*awsec2.Options)) (*awsec2.AcceptTransitGatewayPeeringAttachmentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AcceptTransitGatewayPeeringAttachment"); err != nil {
		return nil, err
	}
	request, err := f.request(in.TransitGatewayAttachmentId, "peering")
	if err != nil {
		return nil, err
	}
	id := *in.TransitGatewayAttachmentId
	if request["Side"] != "accepter" {
		return nil, tgwFault(tgwPeeringSource, fmt.Sprintf("Cannot accept %s as the source of the peering request.", id))
	}
	if err := f.accept(id, request); err != nil {
		return nil, err
	}
	a := f.peering(id, false)
	return &awsec2.AcceptTransitGatewayPeeringAttachmentOutput{TransitGatewayPeeringAttachment: &a}, nil
}

func (f *tgwFake) DeleteTransitGatewayPeeringAttachment(ctx context.Context, in *awsec2.DeleteTransitGatewayPeeringAttachmentInput, _ ...func(*awsec2.Options)) (*awsec2.DeleteTransitGatewayPeeringAttachmentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteTransitGatewayPeeringAttachment"); err != nil {
		return nil, err
	}
	if _, err := f.request(in.TransitGatewayAttachmentId, "peering"); err != nil {
		return nil, err
	}
	id := *in.TransitGatewayAttachmentId
	if err := f.remove(id); err != nil {
		return nil, err
	}
	a := f.peering(id, false)
	return &awsec2.DeleteTransitGatewayPeeringAttachmentOutput{TransitGatewayPeeringAttachment: &a}, nil
}

// peering returns the peering attachment with the ID as DescribeTransitGatewayPeeringAttachments does, moving its
// state on by one read when read is true.
func (f *tgwFake) peering(id string, read bool) types.TransitGatewayPeeringAttachment {
	request := f.store.Resource(tgwRequestType, id)
	state := f.state(id, read)
	return types.TransitGatewayPeeringAttachment{
		TransitGatewayAttachmentId: aws.String(id),
		State:                      state,
		Status:                     &types.PeeringAttachmentStatus{Code: aws.String(string(state)), Message: aws.String(string(state))},
		RequesterTgwInfo: &types.PeeringTgwInfo{
			TransitGatewayId: aws.String(awsapi.String(request, "Requester")),
			OwnerId:          aws.String(awsapi.String(request, "RequesterOwner")),
			Region:           aws.String(testRegion),
		},
		AccepterTgwInfo: &types.PeeringTgwInfo{
			TransitGatewayId: aws.String(awsapi.String(request, "Accepter")),
			OwnerId:          aws.String(awsapi.String(request, "AccepterOwner")),
			Region:           aws.String(testRegion),
		},
	}
}

// tgwPage returns the page of matched that starts at token, of at most max items, and the token of the next page.
// AWS takes from 5 to 1000 items a page.
func tgwPage[T any](matched []T, max *int32, token *string) ([]T, *string, error) {
	if max != nil && (*max < 5 || *max > 1000) {
		return nil, nil, tgwFault(tgwInvalidParameter, fmt.Sprintf("Value (%d) for parameter MaxResults is invalid.", *max))
	}
	limit := len(matched)
	if max != nil {
		limit = int(*max)
	}
	start := 0
	if token != nil {
		var err error
		if start, err = strconv.Atoi(*token); err != nil {
			return nil, nil, tgwFault(tgwInvalidParameter, "invalid NextToken")
		}
	}
	end := min(start+limit, len(matched))
	var next *string
	if end < len(matched) {
		next = aws.String(strconv.Itoa(end))
	}
	return matched[start:end], next, nil
}

// tgwCheckFilters returns the error AWS gives for a filter it doesn't have, of filters, which maps the name of each
// filter the fake supports to the value of an item it matches.
func tgwCheckFilters[T any](in []types.Filter, filters map[string]func(T) string) error {
	for _, filter := range in {
		if _, ok := filters[aws.ToString(filter.Name)]; !ok {
			return tgwFault(tgwInvalidParameter, fmt.Sprintf("Value (%s) for parameter Filter is invalid.", aws.ToString(filter.Name)))
		}
	}
	return nil
}

// tgwMatch reports whether value(item) is one of the values of each filter, or an error for a filter AWS doesn't
// have. filters maps the name of each filter the fake supports to the value of an item it matches.
func tgwMatch[T any](item T, in []types.Filter, filters map[string]func(T) string) (bool, error) {
	for _, filter := range in {
		value, ok := filters[aws.ToString(filter.Name)]
		if !ok {
			return false, tgwFault(tgwInvalidParameter, fmt.Sprintf("Value (%s) for parameter Filter is invalid.", aws.ToString(filter.Name)))
		}
		if !slices.Contains(filter.Values, value(item)) {
			return false, nil
		}
	}
	return true, nil
}

// ids returns the IDs of the visible attachments of kind, or of every kind for "", in order, or only those named in
// named, each of which must be one, or an error.
func (f *tgwFake) ids(kind string, named []string) ([]string, error) {
	for _, id := range named {
		if _, err := f.request(aws.String(id), kind); err != nil {
			return nil, err
		}
	}
	ids := f.store.List(tgwRequestType)
	slices.Sort(ids)
	return slices.DeleteFunc(ids, func(id string) bool {
		request := f.store.Resource(tgwRequestType, id)
		return kind != "" && request["Kind"] != kind || !tgwVisible(request) || len(named) > 0 && !slices.Contains(named, id)
	}), nil
}

// tgwPeeringFilters are the filters of DescribeTransitGatewayPeeringAttachments the fake supports.
var tgwPeeringFilters = map[string]func(types.TransitGatewayPeeringAttachment) string{
	"state": func(a types.TransitGatewayPeeringAttachment) string { return string(a.State) },
}

func (f *tgwFake) DescribeTransitGatewayPeeringAttachments(ctx context.Context, in *awsec2.DescribeTransitGatewayPeeringAttachmentsInput, _ ...func(*awsec2.Options)) (*awsec2.DescribeTransitGatewayPeeringAttachmentsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeTransitGatewayPeeringAttachments"); err != nil {
		return nil, err
	}
	ids, err := f.ids("peering", in.TransitGatewayAttachmentIds)
	if err != nil {
		return nil, err
	}
	// AWS can answer a describe with an empty page and a NextToken, as its pagination guide warns, so the fake answers
	// the first call that way whenever it has something to list, before it reads anything.
	if in.NextToken == nil && len(ids) > 0 {
		if _, _, err := tgwPage([]types.TransitGatewayPeeringAttachment{}, in.MaxResults, nil); err != nil {
			return nil, err
		}
		if err := tgwCheckFilters(in.Filters, tgwPeeringFilters); err != nil {
			return nil, err
		}
		return &awsec2.DescribeTransitGatewayPeeringAttachmentsOutput{NextToken: aws.String("0")}, nil
	}
	matched := []types.TransitGatewayPeeringAttachment{}
	for _, id := range ids {
		a := f.peering(id, true)
		ok, err := tgwMatch(a, in.Filters, tgwPeeringFilters)
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, a)
		}
	}
	page, next, err := tgwPage(matched, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	return &awsec2.DescribeTransitGatewayPeeringAttachmentsOutput{TransitGatewayPeeringAttachments: page, NextToken: next}, nil
}

// attachment returns the attachment with the ID as DescribeTransitGatewayAttachments does, moving its state on by one
// read when read is true.
func (f *tgwFake) attachment(id string, read bool) types.TransitGatewayAttachment {
	request := f.store.Resource(tgwRequestType, id)
	a := types.TransitGatewayAttachment{
		TransitGatewayAttachmentId: aws.String(id),
		TransitGatewayId:           aws.String(awsapi.String(request, "Tgw")),
		TransitGatewayOwnerId:      aws.String(awsapi.String(request, "TgwOwner")),
		State:                      f.state(id, read),
	}
	if request["Kind"] == "peering" {
		a.ResourceType = types.TransitGatewayAttachmentResourceTypePeering
		a.ResourceId = aws.String(awsapi.String(request, "Peer"))
		a.ResourceOwnerId = aws.String(awsapi.String(request, "PeerOwner"))
	} else {
		a.ResourceType = types.TransitGatewayAttachmentResourceTypeVpc
		a.ResourceId = aws.String(awsapi.String(request, "Vpc"))
		a.ResourceOwnerId = aws.String(awsapi.String(request, "VpcOwner"))
	}
	return a
}

// tgwAttachmentFilters are the filters of DescribeTransitGatewayAttachments the fake supports.
var tgwAttachmentFilters = map[string]func(types.TransitGatewayAttachment) string{
	"state":                    func(a types.TransitGatewayAttachment) string { return string(a.State) },
	"resource-type":            func(a types.TransitGatewayAttachment) string { return string(a.ResourceType) },
	"transit-gateway-owner-id": func(a types.TransitGatewayAttachment) string { return aws.ToString(a.TransitGatewayOwnerId) },
	"transit-gateway-id":       func(a types.TransitGatewayAttachment) string { return aws.ToString(a.TransitGatewayId) },
}

func (f *tgwFake) DescribeTransitGatewayAttachments(ctx context.Context, in *awsec2.DescribeTransitGatewayAttachmentsInput, _ ...func(*awsec2.Options)) (*awsec2.DescribeTransitGatewayAttachmentsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeTransitGatewayAttachments"); err != nil {
		return nil, err
	}
	ids, err := f.ids("", in.TransitGatewayAttachmentIds)
	if err != nil {
		return nil, err
	}
	// AWS can answer a describe with an empty page and a NextToken, as its pagination guide warns, so the fake answers
	// the first call that way whenever it has something to list, before it reads anything.
	if in.NextToken == nil && len(ids) > 0 {
		if _, _, err := tgwPage([]types.TransitGatewayAttachment{}, in.MaxResults, nil); err != nil {
			return nil, err
		}
		if err := tgwCheckFilters(in.Filters, tgwAttachmentFilters); err != nil {
			return nil, err
		}
		return &awsec2.DescribeTransitGatewayAttachmentsOutput{NextToken: aws.String("0")}, nil
	}
	matched := []types.TransitGatewayAttachment{}
	for _, id := range ids {
		a := f.attachment(id, true)
		ok, err := tgwMatch(a, in.Filters, tgwAttachmentFilters)
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, a)
		}
	}
	page, next, err := tgwPage(matched, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	return &awsec2.DescribeTransitGatewayAttachmentsOutput{TransitGatewayAttachments: page, NextToken: next}, nil
}

// GetCallerIdentity returns tgwTestAccount, as STS does for the caller.
func (f *tgwFake) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCallerIdentity"); err != nil {
		return nil, err
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String(tgwTestAccount)}, nil
}

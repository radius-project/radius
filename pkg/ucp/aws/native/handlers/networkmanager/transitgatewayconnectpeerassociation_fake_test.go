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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// testNetwork and testOtherNetwork are the fake's global networks. testDevice has the link testLink, and
	// testOtherDevice has none. Both are in testNetwork.
	testNetwork      = "global-network-01231231231231231"
	testOtherNetwork = "global-network-04564564564564564"
	testDevice       = "device-01231231231231231"
	testOtherDevice  = "device-04564564564564564"
	testLink         = "link-01231231231231231"

	// testPeerArn and testOtherPeerArn are available Connect peers of the attachment testAttachment of the transit
	// gateway testGatewayArn, which is registered with testNetwork. testUnregisteredArn is available, on
	// testUnregisteredAttachment of testUnregisteredGatewayArn, which isn't registered with a global network.
	testPeerArn                = "arn:aws:ec2:us-west-2:123456789012:transit-gateway-connect-peer/tgw-connect-peer-01231231231231231"
	testOtherPeerArn           = "arn:aws:ec2:us-west-2:123456789012:transit-gateway-connect-peer/tgw-connect-peer-04564564564564564"
	testUnregisteredArn        = "arn:aws:ec2:eu-west-1:123456789012:transit-gateway-connect-peer/tgw-connect-peer-07897897897897897"
	testAttachment             = "tgw-attach-01231231231231231"
	testUnregisteredAttachment = "tgw-attach-07897897897897897"
	testGatewayArn             = "arn:aws:ec2:us-west-2:123456789012:transit-gateway/tgw-01231231231231231"
	testUnregisteredGatewayArn = "arn:aws:ec2:eu-west-1:123456789012:transit-gateway/tgw-07897897897897897"

	// The store types of the fake's global networks, devices, and Connect peers, and of the state of its
	// associations, which it keeps apart from the associations the handler serves.
	networkStoreType = "AWS::NetworkManager::GlobalNetwork"
	deviceStoreType  = "AWS::NetworkManager::Device"
	peerStoreType    = "AWS::EC2::TransitGatewayConnectPeer"
	attachStoreType  = "AWS::EC2::TransitGatewayAttachment"
	regStoreType     = "AWS::NetworkManager::TransitGatewayRegistration"
	stateStoreType   = "Fake::NetworkManager::TransitGatewayConnectPeerAssociationState"
	removedStoreType = "Fake::NetworkManager::RemovedTransitGatewayConnectPeerAssociation"

	// fakePageSize is how many items a read returns when the call doesn't set MaxResults. AWS's docs don't say, so the
	// fake returns few, so handlers follow NextToken.
	fakePageSize = 2

	// fakeReads is how many reads show an association AWS is still making or removing in that state.
	fakeReads = 1

	// maxIDLength is the longest global network, device, or link ID AWS takes.
	maxIDLength = 50
)

// fakeArn is the form of a Connect peer ARN Network Manager takes. AWS answered an ARN in uppercase, and a Connect
// peer ID, with ValidationException in a run against real AWS.
var fakeArn = regexp.MustCompile(`^arn:aws[a-z-]*:ec2:[a-z0-9-]+:[0-9]{12}:transit-gateway-connect-peer/(tgw-connect-peer-[0-9a-f]+)$`)

// fakeGatewayArn is the form of a transit gateway ARN Network Manager takes. AWS answered "tgw-123" with
// ValidationException in a run against real AWS.
var fakeGatewayArn = regexp.MustCompile(`^arn:aws[a-z-]*:ec2:[a-z0-9-]+:[0-9]{12}:transit-gateway/tgw-[0-9a-f]+$`)

// addNetworks adds the fake's global networks, devices, transit gateway attachments, Connect peers, and the
// registration of testGatewayArn with testNetwork to store.
func addNetworks(store *awsfake.CloudControl) {
	store.Put(networkStoreType, testNetwork, map[string]any{})
	store.Put(networkStoreType, testOtherNetwork, map[string]any{})
	store.Put(deviceStoreType, testDevice, map[string]any{"GlobalNetworkId": testNetwork, "Links": []any{testLink}})
	store.Put(deviceStoreType, testOtherDevice, map[string]any{"GlobalNetworkId": testNetwork})
	addAttachment(store, testAttachment, testGatewayArn)
	addAttachment(store, testUnregisteredAttachment, testUnregisteredGatewayArn)
	addPeer(store, testPeerArn, testAttachment)
	addPeer(store, testOtherPeerArn, testAttachment)
	addPeer(store, testUnregisteredArn, testUnregisteredAttachment)
	register(store, testNetwork, testGatewayArn, types.TransitGatewayRegistrationStateAvailable)
}

// addAttachment adds a Connect attachment of the transit gateway with the ARN to store.
func addAttachment(store *awsfake.CloudControl, id string, gateway string) {
	parts := strings.Split(gateway, ":")
	store.Put(attachStoreType, id, map[string]any{"TransitGatewayId": strings.TrimPrefix(parts[5], "transit-gateway/"), "Owner": parts[4]})
}

// addPeer adds an available Connect peer of the attachment to store.
func addPeer(store *awsfake.CloudControl, arn string, attachment string) {
	store.Put(peerStoreType, arn, map[string]any{"State": "available", "Attachment": attachment})
}

// register sets the state of the registration of the transit gateway with the global network in store.
func register(store *awsfake.CloudControl, network string, gateway string, state types.TransitGatewayRegistrationState) {
	store.Put(regStoreType, network+"|"+gateway, map[string]any{"State": string(state)})
}

// gatewayOf returns the ARN of the transit gateway of the Connect peer's attachment, in the Connect peer's Region, or
// "".
func gatewayOf(store *awsfake.CloudControl, peer map[string]any, arn string) string {
	attachment := store.Resource(attachStoreType, awsapi.String(peer, "Attachment"))
	if attachment == nil {
		return ""
	}
	parts := strings.Split(arn, ":")
	return strings.Join([]string{"arn", parts[1], "ec2", parts[3], awsapi.String(attachment, "Owner"), "transit-gateway/" + awsapi.String(attachment, "TransitGatewayId")}, ":")
}

func validation(message string, reason types.ValidationExceptionReason, field string) error {
	err := &types.ValidationException{Message: aws.String(message), Reason: reason}
	if field != "" {
		err.Fields = []types.ValidationExceptionField{{Name: aws.String(field), Message: aws.String(message)}}
	}
	return err
}

func notFoundError(resourceType string, id string) error {
	return &types.ResourceNotFoundException{Message: aws.String("Resource not found."), ResourceId: aws.String(id), ResourceType: aws.String(resourceType)}
}

// peerAssocFake is an in-memory Network Manager API, and the EC2 reads of Connect peers and attachments, for transit gateway Connect
// peer associations. It keeps the associations in an awsfake store, in the type's property format, so the suite's
// Cloud Control sees the same resources. It follows the rules in peerAssocAPI, and where AWS's docs are silent it
// takes the side that is harder for the handler: an association stays PENDING, and then DELETING, for a read after
// each change, a removed association stays listed as DELETED, also next to a new one of the same Connect peer, and a
// read returns few items per page.
type peerAssocFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var (
	_ API     = (*peerAssocFake)(nil)
	_ PeerAPI = (*peerAssocFake)(nil)
)

func newPeerAssocFake(store *awsfake.CloudControl) *peerAssocFake {
	return &peerAssocFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *peerAssocFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// hold keeps the Connect peer pending until the returned function makes it available.
func (f *peerAssocFake) hold(arn string) func() {
	f.setPeer(arn, "pending")
	return func() { f.setPeer(arn, "available") }
}

func (f *peerAssocFake) setPeer(arn string, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	peer := f.store.Resource(peerStoreType, arn)
	peer["State"] = state
	f.store.Put(peerStoreType, arn, peer)
}

// checkID checks a global network, device, or link ID AWS takes as a string of at most maxIDLength characters.
func checkID(value *string, field string, required bool) error {
	switch {
	case value == nil && required:
		return validation(field+" is required.", types.ValidationExceptionReasonFieldValidationFailed, field)
	case value != nil && len(*value) > maxIDLength:
		return validation("Member must have length less than or equal to 50", types.ValidationExceptionReasonFieldValidationFailed, field)
	}
	return nil
}

// network checks that AWS has the global network.
func (f *peerAssocFake) network(id *string) error {
	if err := checkID(id, globalNetworkField, true); err != nil {
		return err
	}
	if f.store.Resource(networkStoreType, *id) == nil {
		return validation("Global network not found.", types.ValidationExceptionReasonFieldValidationFailed, globalNetworkField)
	}
	return nil
}

// state returns the live association with the identifier as AWS lists it, and whether AWS lists one: PENDING or
// DELETING for fakeReads reads after a change, and AVAILABLE then. An association the store has without a state, such
// as one put there outside Radius, is AVAILABLE.
func (f *peerAssocFake) state(id string) (map[string]any, types.TransitGatewayConnectPeerAssociationState, bool) {
	properties := f.store.Resource(peerAssocType, id)
	if properties == nil {
		return nil, "", false
	}
	switch current := types.TransitGatewayConnectPeerAssociationState(awsapi.String(f.store.Resource(stateStoreType, id), "State")); current {
	case types.TransitGatewayConnectPeerAssociationStatePending, types.TransitGatewayConnectPeerAssociationStateDeleting:
		return properties, current, true
	}
	return properties, types.TransitGatewayConnectPeerAssociationStateAvailable, true
}

// advance counts a read of the association, and finishes a change once fakeReads reads have shown it. A removed
// association moves to removedStoreType, which AWS lists as DELETED.
func (f *peerAssocFake) advance(id string) {
	state := f.store.Resource(stateStoreType, id)
	properties := f.store.Resource(peerAssocType, id)
	if state == nil || properties == nil {
		return
	}
	// The store keeps numbers as JSON does.
	if reads, _ := state["Reads"].(float64); reads > 1 {
		state["Reads"] = reads - 1
		f.store.Put(stateStoreType, id, state)
		return
	}
	f.store.Remove(stateStoreType, id)
	if awsapi.String(state, "State") == string(types.TransitGatewayConnectPeerAssociationStateDeleting) {
		f.store.Remove(peerAssocType, id)
		f.store.Put(removedStoreType, id, properties)
	}
}

func associationOf(properties map[string]any, state types.TransitGatewayConnectPeerAssociationState) types.TransitGatewayConnectPeerAssociation {
	a := types.TransitGatewayConnectPeerAssociation{
		GlobalNetworkId:              aws.String(awsapi.String(properties, "GlobalNetworkId")),
		TransitGatewayConnectPeerArn: aws.String(awsapi.String(properties, "TransitGatewayConnectPeerArn")),
		DeviceId:                     aws.String(awsapi.String(properties, "DeviceId")),
		State:                        state,
	}
	if link := awsapi.String(properties, "LinkId"); link != "" {
		a.LinkId = aws.String(link)
	}
	return a
}

func (f *peerAssocFake) AssociateTransitGatewayConnectPeer(ctx context.Context, in *networkmanager.AssociateTransitGatewayConnectPeerInput, _ ...func(*networkmanager.Options)) (*networkmanager.AssociateTransitGatewayConnectPeerOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AssociateTransitGatewayConnectPeer"); err != nil {
		return nil, err
	}
	for _, id := range []struct {
		value    *string
		field    string
		required bool
	}{{in.GlobalNetworkId, globalNetworkField, true}, {in.DeviceId, "deviceId", true}, {in.LinkId, "linkId", false}} {
		if err := checkID(id.value, id.field, id.required); err != nil {
			return nil, err
		}
	}
	if in.TransitGatewayConnectPeerArn == nil || len(*in.TransitGatewayConnectPeerArn) > maxConnectPeerArn {
		return nil, validation("Invalid TransitGatewayConnectPeerArn.", types.ValidationExceptionReasonFieldValidationFailed, "transitGatewayConnectPeerArn")
	}
	// AWS checks the device in the global network first: it answered an association in a global network it doesn't
	// have with "Device not found" in a run against real AWS.
	device := f.store.Resource(deviceStoreType, *in.DeviceId)
	if device == nil || device["GlobalNetworkId"] != *in.GlobalNetworkId {
		return nil, validation("Device not found.", types.ValidationExceptionReasonFieldValidationFailed, "deviceId")
	}
	arn := *in.TransitGatewayConnectPeerArn
	// Network Manager shows a Connect peer only once EC2 has made it available and its transit gateway's registration
	// with the global network is AVAILABLE, as a run against real AWS showed.
	peer := f.store.Resource(peerStoreType, arn)
	if peer == nil || peer["State"] != "available" ||
		awsapi.String(f.store.Resource(regStoreType, *in.GlobalNetworkId+"|"+gatewayOf(f.store, peer, arn)), "State") != string(types.TransitGatewayRegistrationStateAvailable) {
		return nil, notFoundError(peerResourceType, arn)
	}
	if in.LinkId != nil && !slices.Contains(awsapi.Strings(device, "Links"), *in.LinkId) {
		return nil, validation("Incorrect input. Link is not associated with the device.", types.ValidationExceptionReasonFieldValidationFailed, "linkId")
	}
	id := *in.GlobalNetworkId + "|" + arn
	if current, state, ok := f.state(id); ok && state != types.TransitGatewayConnectPeerAssociationStateDeleting {
		// AWS answers an association with the same device and link with the association, and any other with an error.
		if current["DeviceId"] != *in.DeviceId || awsapi.String(current, "LinkId") != aws.ToString(in.LinkId) {
			return nil, validation("Connect peer "+arn+" has already been associated.", types.ValidationExceptionReasonOther, "")
		}
		return &networkmanager.AssociateTransitGatewayConnectPeerOutput{TransitGatewayConnectPeerAssociation: ptr(associationOf(current, state))}, nil
	}
	properties := map[string]any{"GlobalNetworkId": *in.GlobalNetworkId, "TransitGatewayConnectPeerArn": arn, "DeviceId": *in.DeviceId}
	if in.LinkId != nil {
		properties["LinkId"] = *in.LinkId
	}
	f.store.Put(peerAssocType, id, properties)
	f.store.Put(stateStoreType, id, map[string]any{"State": string(types.TransitGatewayConnectPeerAssociationStatePending), "Reads": float64(fakeReads)})
	return &networkmanager.AssociateTransitGatewayConnectPeerOutput{
		TransitGatewayConnectPeerAssociation: ptr(associationOf(properties, types.TransitGatewayConnectPeerAssociationStatePending)),
	}, nil
}

func (f *peerAssocFake) DisassociateTransitGatewayConnectPeer(ctx context.Context, in *networkmanager.DisassociateTransitGatewayConnectPeerInput, _ ...func(*networkmanager.Options)) (*networkmanager.DisassociateTransitGatewayConnectPeerOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DisassociateTransitGatewayConnectPeer"); err != nil {
		return nil, err
	}
	if err := f.network(in.GlobalNetworkId); err != nil {
		return nil, err
	}
	arn := aws.ToString(in.TransitGatewayConnectPeerArn)
	id := *in.GlobalNetworkId + "|" + arn
	// AWS answered a disassociation of an association it was removing with ResourceNotFoundException in a run against
	// real AWS.
	properties, state, ok := f.state(id)
	if !ok || state == types.TransitGatewayConnectPeerAssociationStateDeleting {
		return nil, notFoundError("transit-gateway-connect-peer-association", arn)
	}
	f.store.Put(stateStoreType, id, map[string]any{"State": string(types.TransitGatewayConnectPeerAssociationStateDeleting), "Reads": float64(fakeReads)})
	return &networkmanager.DisassociateTransitGatewayConnectPeerOutput{
		TransitGatewayConnectPeerAssociation: ptr(associationOf(properties, types.TransitGatewayConnectPeerAssociationStateDeleting)),
	}, nil
}

// page returns the items of a list from the call's NextToken, at most MaxResults of them, and the next token.
func page[T any](items []T, maxResults *int32, nextToken *string) ([]T, *string, error) {
	limit := fakePageSize
	if maxResults != nil {
		if *maxResults < 1 || *maxResults > 500 {
			return nil, nil, validation("1 validation error detected: Value at 'maxResults' failed to satisfy constraint", types.ValidationExceptionReasonFieldValidationFailed, "maxResults")
		}
		limit = int(*maxResults)
	}
	start := 0
	if nextToken != nil {
		var err error
		if start, err = strconv.Atoi(*nextToken); err != nil || start > len(items) {
			return nil, nil, validation("Invalid nextToken.", types.ValidationExceptionReasonFieldValidationFailed, "nextToken")
		}
	}
	end := min(start+limit, len(items))
	var next *string
	if end < len(items) {
		next = aws.String(strconv.Itoa(end))
	}
	return items[start:end], next, nil
}

func (f *peerAssocFake) GetTransitGatewayConnectPeerAssociations(ctx context.Context, in *networkmanager.GetTransitGatewayConnectPeerAssociationsInput, _ ...func(*networkmanager.Options)) (*networkmanager.GetTransitGatewayConnectPeerAssociationsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetTransitGatewayConnectPeerAssociations"); err != nil {
		return nil, err
	}
	for _, arn := range in.TransitGatewayConnectPeerArns {
		if !fakeArn.MatchString(arn) || len(arn) > maxConnectPeerArn {
			return nil, validation("ARN is invalid.", types.ValidationExceptionReasonFieldValidationFailed, "connectPeerArns")
		}
	}
	if err := f.network(in.GlobalNetworkId); err != nil {
		return nil, err
	}
	ids := append(f.store.List(peerAssocType), f.store.List(removedStoreType)...)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	listed := []types.TransitGatewayConnectPeerAssociation{}
	for _, id := range ids {
		network, arn, _ := strings.Cut(id, "|")
		if network != *in.GlobalNetworkId || len(in.TransitGatewayConnectPeerArns) > 0 && !slices.Contains(in.TransitGatewayConnectPeerArns, arn) {
			continue
		}
		// A removed association stays listed, also next to a new one of the same Connect peer.
		if removed := f.store.Resource(removedStoreType, id); removed != nil {
			listed = append(listed, associationOf(removed, types.TransitGatewayConnectPeerAssociationStateDeleted))
		}
		if properties, state, ok := f.state(id); ok {
			listed = append(listed, associationOf(properties, state))
			f.advance(id)
		}
	}
	items, next, err := page(listed, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	return &networkmanager.GetTransitGatewayConnectPeerAssociationsOutput{TransitGatewayConnectPeerAssociations: items, NextToken: next}, nil
}

func (f *peerAssocFake) DescribeGlobalNetworks(ctx context.Context, in *networkmanager.DescribeGlobalNetworksInput, _ ...func(*networkmanager.Options)) (*networkmanager.DescribeGlobalNetworksOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeGlobalNetworks"); err != nil {
		return nil, err
	}
	ids := f.store.List(networkStoreType)
	slices.Sort(ids)
	if len(in.GlobalNetworkIds) > 0 {
		ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(in.GlobalNetworkIds, id) })
	}
	networks := []types.GlobalNetwork{}
	for _, id := range ids {
		networks = append(networks, types.GlobalNetwork{GlobalNetworkId: aws.String(id), State: types.GlobalNetworkStateAvailable})
	}
	items, next, err := page(networks, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	return &networkmanager.DescribeGlobalNetworksOutput{GlobalNetworks: items, NextToken: next}, nil
}

func (f *peerAssocFake) DescribeTransitGatewayConnectPeers(ctx context.Context, in *ec2.DescribeTransitGatewayConnectPeersInput, _ ...func(*ec2.Options)) (*ec2.DescribeTransitGatewayConnectPeersOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeTransitGatewayConnectPeers"); err != nil {
		return nil, err
	}
	byID := map[string]map[string]any{}
	for _, arn := range f.store.List(peerStoreType) {
		byID[fakeArn.FindStringSubmatch(arn)[1]] = f.store.Resource(peerStoreType, arn)
	}
	out := &ec2.DescribeTransitGatewayConnectPeersOutput{}
	for _, id := range in.TransitGatewayConnectPeerIds {
		peer, ok := byID[id]
		if !ok {
			return nil, &smithy.GenericAPIError{Code: peerNotFound, Message: "Transit Gateway Connect Peer " + id + " was not found.", Fault: smithy.FaultClient}
		}
		out.TransitGatewayConnectPeers = append(out.TransitGatewayConnectPeers, ec2types.TransitGatewayConnectPeer{
			TransitGatewayConnectPeerId: aws.String(id),
			TransitGatewayAttachmentId:  aws.String(awsapi.String(peer, "Attachment")),
			State:                       ec2types.TransitGatewayConnectPeerState(awsapi.String(peer, "State")),
		})
	}
	return out, nil
}

func (f *peerAssocFake) DescribeTransitGatewayAttachments(ctx context.Context, in *ec2.DescribeTransitGatewayAttachmentsInput, _ ...func(*ec2.Options)) (*ec2.DescribeTransitGatewayAttachmentsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeTransitGatewayAttachments"); err != nil {
		return nil, err
	}
	out := &ec2.DescribeTransitGatewayAttachmentsOutput{}
	for _, id := range in.TransitGatewayAttachmentIds {
		attachment := f.store.Resource(attachStoreType, id)
		if attachment == nil {
			return nil, &smithy.GenericAPIError{Code: attachmentNotFound, Message: "Transit Gateway Attachment " + id + " was deleted or does not exist.", Fault: smithy.FaultClient}
		}
		out.TransitGatewayAttachments = append(out.TransitGatewayAttachments, ec2types.TransitGatewayAttachment{
			TransitGatewayAttachmentId: aws.String(id),
			TransitGatewayId:           aws.String(awsapi.String(attachment, "TransitGatewayId")),
			TransitGatewayOwnerId:      aws.String(awsapi.String(attachment, "Owner")),
			ResourceType:               ec2types.TransitGatewayAttachmentResourceTypeConnect,
			State:                      ec2types.TransitGatewayAttachmentStateAvailable,
		})
	}
	return out, nil
}

func (f *peerAssocFake) GetTransitGatewayRegistrations(ctx context.Context, in *networkmanager.GetTransitGatewayRegistrationsInput, _ ...func(*networkmanager.Options)) (*networkmanager.GetTransitGatewayRegistrationsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetTransitGatewayRegistrations"); err != nil {
		return nil, err
	}
	if len(in.TransitGatewayArns) > 10 {
		return nil, validation("At most 10 transit gateway ARNs.", types.ValidationExceptionReasonFieldValidationFailed, "transitGatewayArns")
	}
	for _, arn := range in.TransitGatewayArns {
		if !fakeGatewayArn.MatchString(arn) || len(arn) > maxConnectPeerArn {
			return nil, validation("ARN is invalid.", types.ValidationExceptionReasonFieldValidationFailed, "transitGatewayArns")
		}
	}
	if err := f.network(in.GlobalNetworkId); err != nil {
		return nil, err
	}
	ids := f.store.List(regStoreType)
	slices.Sort(ids)
	registrations := []types.TransitGatewayRegistration{}
	for _, id := range ids {
		network, gateway, _ := strings.Cut(id, "|")
		if network != *in.GlobalNetworkId || len(in.TransitGatewayArns) > 0 && !slices.Contains(in.TransitGatewayArns, gateway) {
			continue
		}
		registrations = append(registrations, types.TransitGatewayRegistration{
			GlobalNetworkId:   aws.String(network),
			TransitGatewayArn: aws.String(gateway),
			State:             &types.TransitGatewayRegistrationStateReason{Code: types.TransitGatewayRegistrationState(awsapi.String(f.store.Resource(regStoreType, id), "State"))},
		})
	}
	items, next, err := page(registrations, in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	return &networkmanager.GetTransitGatewayRegistrationsOutput{TransitGatewayRegistrations: items, NextToken: next}, nil
}

func ptr[T any](v T) *T {
	return &v
}

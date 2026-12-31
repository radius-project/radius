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
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager/types"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const peerAssocType = "AWS::NetworkManager::TransitGatewayConnectPeerAssociation"

// API is the part of the Network Manager client the handlers use.
type API interface {
	AssociateTransitGatewayConnectPeer(ctx context.Context, params *networkmanager.AssociateTransitGatewayConnectPeerInput, optFns ...func(*networkmanager.Options)) (*networkmanager.AssociateTransitGatewayConnectPeerOutput, error)
	DisassociateTransitGatewayConnectPeer(ctx context.Context, params *networkmanager.DisassociateTransitGatewayConnectPeerInput, optFns ...func(*networkmanager.Options)) (*networkmanager.DisassociateTransitGatewayConnectPeerOutput, error)
	GetTransitGatewayConnectPeerAssociations(ctx context.Context, params *networkmanager.GetTransitGatewayConnectPeerAssociationsInput, optFns ...func(*networkmanager.Options)) (*networkmanager.GetTransitGatewayConnectPeerAssociationsOutput, error)
	DescribeGlobalNetworks(ctx context.Context, params *networkmanager.DescribeGlobalNetworksInput, optFns ...func(*networkmanager.Options)) (*networkmanager.DescribeGlobalNetworksOutput, error)
	GetTransitGatewayRegistrations(ctx context.Context, params *networkmanager.GetTransitGatewayRegistrationsInput, optFns ...func(*networkmanager.Options)) (*networkmanager.GetTransitGatewayRegistrationsOutput, error)
}

// PeerAPI is the part of the EC2 client TransitGatewayConnectPeerAssociation uses, to tell a Connect peer that is
// still pending, or whose transit gateway is still registering, from one Network Manager won't show.
type PeerAPI interface {
	DescribeTransitGatewayConnectPeers(ctx context.Context, params *ec2.DescribeTransitGatewayConnectPeersInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTransitGatewayConnectPeersOutput, error)
	DescribeTransitGatewayAttachments(ctx context.Context, params *ec2.DescribeTransitGatewayAttachmentsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTransitGatewayAttachmentsOutput, error)
}

var (
	_ native.Handler           = (*TransitGatewayConnectPeerAssociation)(nil)
	_ native.IdentifierEncoder = (*TransitGatewayConnectPeerAssociation)(nil)
	_ native.Validator         = (*TransitGatewayConnectPeerAssociation)(nil)
	_ native.CreateChecker     = (*TransitGatewayConnectPeerAssociation)(nil)

	// managerRegion sets the Region of a Network Manager call. Network Manager is a global service: the SDK's endpoint
	// rules send a call in any Region of a partition to the partition's home Region, us-west-2 for the aws partition,
	// so the request's Region only picks the partition.
	managerRegion = awsapi.InRegion[networkmanager.Options]
	peerRegion    = awsapi.InRegion[ec2.Options]

	globalNetworkID = regexp.MustCompile(`^global-network-[0-9a-f]{17}$`)
	deviceID        = regexp.MustCompile(`^device-[0-9a-f]{17}$`)
	linkID          = regexp.MustCompile(`^link-[0-9a-f]{17}$`)

	// connectPeerArn is the form of the ARN of a transit gateway Connect peer, which AWS takes only in lowercase. Its
	// groups are the Region, the Connect peer's ID, the partition, and the account.
	connectPeerArn = regexp.MustCompile(`^arn:(aws[a-z-]*):ec2:([a-z0-9-]+):([0-9]{12}):transit-gateway-connect-peer/(tgw-connect-peer-[0-9a-f]{17})$`)
)

const (
	// maxConnectPeerArn is the longest Connect peer ARN AWS takes.
	maxConnectPeerArn = 500

	// notFoundCode is the code of a resource Network Manager doesn't have, validationCode of a value it doesn't take,
	// such as a global network it doesn't have, and conflictCode of a change it can't make now.
	notFoundCode   = "ResourceNotFoundException"
	validationCode = "ValidationException"
	conflictCode   = "ConflictException"

	// peerResourceType is the ResourceType of AWS's ResourceNotFoundException for a Connect peer Network Manager
	// doesn't show, and globalNetworkField the field AWS's ValidationException names for a global network it doesn't
	// have.
	peerResourceType   = "transit-gateway-connect-peer"
	globalNetworkField = "globalNetworkId"

	// peerNotFound is EC2's code for a Connect peer it doesn't have, and attachmentNotFound for a transit gateway
	// attachment it doesn't have.
	peerNotFound       = "InvalidTransitGatewayConnectPeerID.NotFound"
	attachmentNotFound = "InvalidTransitGatewayAttachmentID.NotFound"

	// peerReadyTimeout is how long UCP waits for a Connect peer that is still pending, or whose transit gateway is
	// still registering with the global network. EC2 took about 4 minutes to make a Connect peer available in a run
	// against real AWS.
	peerReadyTimeout = 15 * time.Minute
)

// TransitGatewayConnectPeerAssociation serves AWS::NetworkManager::TransitGatewayConnectPeerAssociation: a transit
// gateway Connect peer associated with a device, and optionally a link of the device, in a global network. Its
// identifier is GlobalNetworkId and TransitGatewayConnectPeerArn joined with "|", which the template gives. AWS has no
// call that changes an association, so every property is create-only.
//
// A global network belongs to the account, so the type's metadata sets identityScope to account, and the handler
// sends every call to Network Manager's one endpoint, whatever the request's Region (see managerRegion).
//
// Network Manager answers an association of a Connect peer it doesn't show with ResourceNotFoundException. It doesn't
// show one that EC2 is still creating, or whose transit gateway isn't registered with the global network yet. The
// handler then asks EC2 about the Connect peer and its transit gateway, and Network Manager about the transit
// gateway's registration, and returns native.NotReady while either is pending, so UCP waits for it.
type TransitGatewayConnectPeerAssociation struct {
	api   API
	peers PeerAPI
}

// NewTransitGatewayConnectPeerAssociation returns the handler for transit gateway Connect peer associations.
func NewTransitGatewayConnectPeerAssociation(api API, peers PeerAPI) *TransitGatewayConnectPeerAssociation {
	return &TransitGatewayConnectPeerAssociation{api: api, peers: peers}
}

// TypeName returns AWS::NetworkManager::TransitGatewayConnectPeerAssociation.
func (h *TransitGatewayConnectPeerAssociation) TypeName() string {
	return peerAssocType
}

// Options returns how UCP uses the handler. Network Manager shows an association as soon as it accepts it, as runs
// against real AWS showed, so there is no CreateVisibility.
func (h *TransitGatewayConnectPeerAssociation) Options() native.Options {
	return native.Options{
		List:         native.ListRegion,
		Recovery:     native.RecoverByIdentifier,
		ReadyTimeout: peerReadyTimeout,
	}
}

// peerAssocRules are the rules of the template's values, so UCP rejects one AWS wouldn't take, such as "", before any
// AWS call. The first two are the values that identify an association.
var peerAssocRules = []awsapi.StringRule{
	{Name: "GlobalNetworkId", Want: "the ID of a global network, such as global-network-01231231231231231", Valid: globalNetworkID.MatchString},
	{Name: "TransitGatewayConnectPeerArn", Want: "the ARN of a transit gateway Connect peer, in lowercase", Valid: func(s string) bool {
		return len(s) <= maxConnectPeerArn && connectPeerArn.MatchString(s)
	}},
	{Name: "DeviceId", Want: "the ID of a device, such as device-01231231231231231", Valid: deviceID.MatchString},
	{Name: "LinkId", Want: "the ID of a link, such as link-01231231231231231", Valid: linkID.MatchString},
}

// Identifier checks the values that identify the association, so UCP rejects one AWS wouldn't take before any AWS
// call, and returns GlobalNetworkId and TransitGatewayConnectPeerArn joined with "|", or "" when the template leaves
// either out. Validate and Create check the other values.
func (h *TransitGatewayConnectPeerAssociation) Identifier(properties map[string]any) (string, error) {
	if err := awsapi.CheckStrings(peerAssocType, properties, peerAssocRules[:2]...); err != nil {
		return "", err
	}
	network, arn := awsapi.String(properties, "GlobalNetworkId"), awsapi.String(properties, "TransitGatewayConnectPeerArn")
	if network == "" || arn == "" {
		return "", nil
	}
	return network + "|" + arn, nil
}

// Validate checks every value of the template before UCP reads AWS or saves anything for it. It leaves "" to Create,
// because AWS reports a LinkId the association doesn't have as absent, so a redeploy that sets it to "" changes nothing.
func (h *TransitGatewayConnectPeerAssociation) Validate(properties map[string]any) error {
	set := maps.Clone(properties)
	maps.DeleteFunc(set, func(_ string, v any) bool { return v == "" })
	return awsapi.CheckStrings(peerAssocType, set, peerAssocRules...)
}

// split returns the global network and the Connect peer ARN of an identifier.
func (h *TransitGatewayConnectPeerAssociation) split(identifier string) (string, string, error) {
	network, arn, _ := strings.Cut(identifier, "|")
	if checked, err := h.Identifier(map[string]any{"GlobalNetworkId": network, "TransitGatewayConnectPeerArn": arn}); err != nil || checked != identifier {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be GlobalNetworkId|TransitGatewayConnectPeerArn", identifier, peerAssocType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return network, arn, nil
}

// networkMissing reports whether err is AWS's answer for a global network it doesn't have: a ValidationException
// that names the globalNetworkId field.
func networkMissing(err error) bool {
	var invalid *types.ValidationException
	return errors.As(err, &invalid) && slices.ContainsFunc(invalid.Fields, func(f types.ValidationExceptionField) bool {
		return aws.ToString(f.Name) == globalNetworkField
	})
}

// notFound returns err wrapped with native.ErrNotFound when AWS doesn't have the global network or the association.
func notFound(err error) error {
	if err != nil && networkMissing(err) {
		return fmt.Errorf("%w: %w", native.ErrNotFound, err)
	}
	return awsapi.NotFound(err, notFoundCode)
}

// gone reports whether AWS is removing the association, or has removed it.
func gone(a *types.TransitGatewayConnectPeerAssociation) bool {
	return a.State == types.TransitGatewayConnectPeerAssociationStateDeleting || a.State == types.TransitGatewayConnectPeerAssociationStateDeleted
}

// association returns the Connect peer's association in the global network, or ErrNotFound. AWS's docs don't say
// whether a read lists an association it removed, next to a new one of the same Connect peer, so the handler prefers
// one AWS isn't removing.
func (h *TransitGatewayConnectPeerAssociation) association(ctx context.Context, region string, network string, arn string) (*types.TransitGatewayConnectPeerAssociation, error) {
	var found *types.TransitGatewayConnectPeerAssociation
	pages := networkmanager.NewGetTransitGatewayConnectPeerAssociationsPaginator(h.api, &networkmanager.GetTransitGatewayConnectPeerAssociationsInput{
		GlobalNetworkId:               aws.String(network),
		TransitGatewayConnectPeerArns: []string{arn},
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, managerRegion(region))
		if err != nil {
			return nil, notFound(err)
		}
		for _, a := range page.TransitGatewayConnectPeerAssociations {
			if aws.ToString(a.GlobalNetworkId) != network || aws.ToString(a.TransitGatewayConnectPeerArn) != arn {
				continue
			}
			if found == nil || gone(found) && !gone(&a) {
				found = &a
			}
		}
	}
	if found == nil {
		return nil, native.ErrNotFound
	}
	return found, nil
}

// propertiesOf returns the association's properties.
func propertiesOf(a *types.TransitGatewayConnectPeerAssociation) map[string]any {
	properties := map[string]any{
		"GlobalNetworkId":              aws.ToString(a.GlobalNetworkId),
		"TransitGatewayConnectPeerArn": aws.ToString(a.TransitGatewayConnectPeerArn),
		"DeviceId":                     aws.ToString(a.DeviceId),
	}
	if link := aws.ToString(a.LinkId); link != "" {
		properties["LinkId"] = link
	}
	return properties
}

// Read returns the association's properties, or ErrNotFound when the Connect peer has no association in the global
// network, or AWS is removing it.
func (h *TransitGatewayConnectPeerAssociation) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	network, arn, err := h.split(identifier)
	if err != nil {
		return nil, err
	}
	a, err := h.association(ctx, region, network, arn)
	if err != nil {
		return nil, err
	}
	if gone(a) {
		return nil, native.ErrNotFound
	}
	return propertiesOf(a), nil
}

// busyFailure is the failure of a call AWS answered with ConflictException, because the global network, device, or
// link is changing. AWS changed nothing, so the caller deploys again later.
func busyFailure(err error) error {
	return &native.Failure{
		Message:     "AWS Network Manager can't make the change now, because a resource it depends on is changing. Deploy again later: " + err.Error(),
		ClientError: true,
		Conflict:    true,
		Outcome:     native.OutcomeRejected,
	}
}

// Create associates the Connect peer with the device and link. AWS answers an association with the same device and
// link as one the Connect peer already has with the association, so a create sent again finds the first.
func (h *TransitGatewayConnectPeerAssociation) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if err := awsapi.CheckStrings(peerAssocType, request.Properties, peerAssocRules...); err != nil {
		return "", err
	}
	identifier, _ := h.Identifier(request.Properties)
	device := awsapi.String(request.Properties, "DeviceId")
	if identifier == "" || device == "" {
		return "", awsapi.Invalid(peerAssocType, "GlobalNetworkId, TransitGatewayConnectPeerArn, and DeviceId", "set")
	}
	network, arn, _ := strings.Cut(identifier, "|")
	input := &networkmanager.AssociateTransitGatewayConnectPeerInput{
		GlobalNetworkId:              aws.String(network),
		TransitGatewayConnectPeerArn: aws.String(arn),
		DeviceId:                     aws.String(device),
	}
	if link := awsapi.String(request.Properties, "LinkId"); link != "" {
		input.LinkId = aws.String(link)
	}
	_, err := h.api.AssociateTransitGatewayConnectPeer(ctx, input, managerRegion(request.Region))
	switch {
	case err == nil:
		return identifier, nil
	case awsapi.Retried(err):
	case awsapi.HasCode(err, conflictCode):
		return "", busyFailure(err)
	case peerUnknown(err):
		if pending := h.peerPending(ctx, request.Region, network, arn, err); pending != nil {
			return "", pending
		}
	}
	err = awsapi.Rejected(err)
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	// AWS may have made the association when it didn't reject the call, such as when the response was lost.
	return identifier, err
}

// peerUnknown reports whether err is AWS's answer for a Connect peer Network Manager doesn't show.
func peerUnknown(err error) bool {
	var missing *types.ResourceNotFoundException
	return errors.As(err, &missing) && aws.ToString(missing.ResourceType) == peerResourceType
}

// peerPending returns what a create gets when Network Manager doesn't show the Connect peer, answering unknown: nil
// when EC2 doesn't have the Connect peer, or has it in a state it won't leave, so AWS's answer stands; native.NotReady
// while EC2 is still creating it; and for an available Connect peer, what the registration of its transit gateway
// with the global network says (see registrationPending). It returns EC2's error when a read fails.
func (h *TransitGatewayConnectPeerAssociation) peerPending(ctx context.Context, region string, network string, arn string, unknown error) error {
	parts := connectPeerArn.FindStringSubmatch(arn)
	out, err := h.peers.DescribeTransitGatewayConnectPeers(ctx, &ec2.DescribeTransitGatewayConnectPeersInput{
		TransitGatewayConnectPeerIds: []string{parts[4]},
	}, peerRegion(parts[2]))
	switch {
	case awsapi.HasCode(err, peerNotFound):
		return nil
	case err != nil:
		return awsapi.RejectedRead(err)
	}
	i := slices.IndexFunc(out.TransitGatewayConnectPeers, func(p ec2types.TransitGatewayConnectPeer) bool {
		return aws.ToString(p.TransitGatewayConnectPeerId) == parts[4]
	})
	if i < 0 {
		return nil
	}
	switch peer := out.TransitGatewayConnectPeers[i]; peer.State {
	case ec2types.TransitGatewayConnectPeerStatePending:
		return &native.NotReady{Reason: fmt.Sprintf("the transit gateway Connect peer %q is %s", arn, peer.State)}
	case ec2types.TransitGatewayConnectPeerStateAvailable:
		return h.registrationPending(ctx, region, network, arn, aws.ToString(peer.TransitGatewayAttachmentId), unknown)
	}
	return nil
}

// registrationPending returns what a create gets for an available Connect peer that Network Manager doesn't show, by
// the registration of the transit gateway of the Connect peer's attachment with the global network: native.NotReady
// while the registration is PENDING, or AVAILABLE, which Network Manager may not show the Connect peer for yet, and a
// rejected failure that says to register the transit gateway when the global network has no such registration, such
// as for a transit gateway registered with another global network, or one that is being deleted, is deleted, or
// failed. It returns nil when EC2 doesn't have the attachment, so AWS's answer, unknown, stands.
func (h *TransitGatewayConnectPeerAssociation) registrationPending(ctx context.Context, region string, network string, arn string, attachment string, unknown error) error {
	parts := connectPeerArn.FindStringSubmatch(arn)
	out, err := h.peers.DescribeTransitGatewayAttachments(ctx, &ec2.DescribeTransitGatewayAttachmentsInput{
		TransitGatewayAttachmentIds: []string{attachment},
	}, peerRegion(parts[2]))
	switch {
	case awsapi.HasCode(err, attachmentNotFound):
		return nil
	case err != nil:
		return awsapi.RejectedRead(err)
	}
	i := slices.IndexFunc(out.TransitGatewayAttachments, func(a ec2types.TransitGatewayAttachment) bool {
		return aws.ToString(a.TransitGatewayAttachmentId) == attachment && aws.ToString(a.TransitGatewayId) != ""
	})
	if i < 0 {
		return nil
	}
	owner := aws.ToString(out.TransitGatewayAttachments[i].TransitGatewayOwnerId)
	if owner == "" {
		owner = parts[3]
	}
	gateway := fmt.Sprintf("arn:%s:ec2:%s:%s:transit-gateway/%s", parts[1], parts[2], owner, aws.ToString(out.TransitGatewayAttachments[i].TransitGatewayId))

	state := types.TransitGatewayRegistrationState("")
	pages := networkmanager.NewGetTransitGatewayRegistrationsPaginator(h.api, &networkmanager.GetTransitGatewayRegistrationsInput{
		GlobalNetworkId:    aws.String(network),
		TransitGatewayArns: []string{gateway},
	})
	for pages.HasMorePages() && state == "" {
		page, err := pages.NextPage(ctx, managerRegion(region))
		if err != nil {
			return awsapi.RejectedRead(err)
		}
		for _, r := range page.TransitGatewayRegistrations {
			if aws.ToString(r.GlobalNetworkId) == network && aws.ToString(r.TransitGatewayArn) == gateway && r.State != nil {
				state = r.State.Code
			}
		}
	}
	switch state {
	case types.TransitGatewayRegistrationStatePending:
		return &native.NotReady{Reason: fmt.Sprintf("the transit gateway %q of the Connect peer %q is registering with the global network %q", gateway, arn, network)}
	case types.TransitGatewayRegistrationStateAvailable:
		return &native.NotReady{Reason: fmt.Sprintf("AWS Network Manager doesn't show the transit gateway Connect peer %q yet, though its transit gateway is registered with the global network %q", arn, network)}
	}
	registration := "has no registration"
	if state != "" {
		registration = "has a registration that is " + string(state)
	}
	return &native.Failure{
		Message: fmt.Sprintf("%s. The transit gateway %q of the Connect peer %s with the global network %q. Register the transit gateway with the global network, then deploy again.",
			unknown.Error(), gateway, registration, network),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// MadeByCreate reports whether the association AWS has is what a create of properties made: one with the create's
// device and link (native.CreateChecker). AWS answers an association of a Connect peer that has one with another
// device or link with ValidationException, so an association another writer made with another device or link, before
// or after a create whose answer UCP lost, isn't the create's.
func (h *TransitGatewayConnectPeerAssociation) MadeByCreate(ctx context.Context, region string, identifier string, properties map[string]any) (bool, error) {
	got, err := h.Read(ctx, region, identifier)
	if err != nil {
		return false, err
	}
	return awsapi.String(got, "DeviceId") == awsapi.String(properties, "DeviceId") &&
		awsapi.String(got, "LinkId") == awsapi.String(properties, "LinkId"), nil
}

// Update changes nothing: AWS has no call that changes an association, so it rejects a change of the device or link,
// including a removal of LinkId, before any AWS call. UCP rejects a change to a create-only property before it calls
// the handler.
func (h *TransitGatewayConnectPeerAssociation) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := h.Validate(request.Desired); err != nil {
		return err
	}
	for _, name := range []string{"DeviceId", "LinkId"} {
		if awsapi.String(request.Desired, name) != awsapi.String(request.Current, name) {
			return awsapi.Invalid(peerAssocType, name, "the value AWS has, because AWS has no call that changes an association. Delete the association and deploy it again")
		}
	}
	return nil
}

// Delete disassociates the Connect peer from its device and link.
func (h *TransitGatewayConnectPeerAssociation) Delete(ctx context.Context, region string, identifier string) error {
	network, arn, err := h.split(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.DisassociateTransitGatewayConnectPeer(ctx, &networkmanager.DisassociateTransitGatewayConnectPeerInput{
		GlobalNetworkId:              aws.String(network),
		TransitGatewayConnectPeerArn: aws.String(arn),
	}, managerRegion(region))
	if awsapi.HasCode(err, conflictCode) && !awsapi.Retried(err) {
		return busyFailure(err)
	}
	return awsapi.Rejected(notFound(err))
}

// List returns the associations of every global network of the account, which the account has in every Region.
func (h *TransitGatewayConnectPeerAssociation) List(ctx context.Context, region string) ([]native.Resource, error) {
	out := []native.Resource{}
	networks := networkmanager.NewDescribeGlobalNetworksPaginator(h.api, &networkmanager.DescribeGlobalNetworksInput{})
	for networks.HasMorePages() {
		page, err := networks.NextPage(ctx, managerRegion(region))
		if err != nil {
			return nil, err
		}
		for _, network := range page.GlobalNetworks {
			id := aws.ToString(network.GlobalNetworkId)
			associations, err := h.listNetwork(ctx, region, id)
			if errors.Is(err, native.ErrNotFound) {
				// The global network was deleted after AWS listed it.
				continue
			} else if err != nil {
				return nil, err
			}
			out = append(out, associations...)
		}
	}
	return out, nil
}

// listNetwork returns the associations of the global network.
func (h *TransitGatewayConnectPeerAssociation) listNetwork(ctx context.Context, region string, network string) ([]native.Resource, error) {
	out := []native.Resource{}
	pages := networkmanager.NewGetTransitGatewayConnectPeerAssociationsPaginator(h.api, &networkmanager.GetTransitGatewayConnectPeerAssociationsInput{
		GlobalNetworkId: aws.String(network),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, managerRegion(region))
		if err != nil {
			return nil, notFound(err)
		}
		for _, a := range page.TransitGatewayConnectPeerAssociations {
			if gone(&a) || aws.ToString(a.GlobalNetworkId) != network {
				continue
			}
			properties := propertiesOf(&a)
			identifier, err := h.Identifier(properties)
			if err != nil || identifier == "" {
				continue
			}
			out = append(out, native.Resource{Identifier: identifier, Properties: properties})
		}
	}
	return out, nil
}

// Progress reads the association. A create or update is done once AWS reports it AVAILABLE, and a delete once AWS no
// longer lists it, or reports it DELETED.
func (h *TransitGatewayConnectPeerAssociation) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	network, arn, err := h.split(identifier)
	if err != nil {
		return native.Progress{}, err
	}
	a, err := h.association(ctx, region, network, arn)
	switch {
	case err != nil:
		return native.Progress{}, err
	case a.State == types.TransitGatewayConnectPeerAssociationStateDeleted:
		return native.Progress{}, native.ErrNotFound
	case op == native.OperationDelete:
		return native.Progress{State: string(a.State), Waiting: string(types.TransitGatewayConnectPeerAssociationStateDeleted)}, nil
	case gone(a):
		// AWS is removing the association a create or update waits for, such as after a delete outside Radius.
		return native.Progress{}, native.ErrNotFound
	}
	return awsapi.States{Done: []string{string(types.TransitGatewayConnectPeerAssociationStateAvailable)}}.Progress(string(a.State)), nil
}

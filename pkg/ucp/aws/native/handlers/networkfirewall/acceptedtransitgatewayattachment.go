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
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	networkfirewallsdk "github.com/aws/aws-sdk-go-v2/service/networkfirewall"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const acceptedAttachmentType = "AWS::NetworkFirewall::AcceptedTransitGatewayAttachment"

// AttachmentAPI is the part of the Network Firewall client AcceptedTransitGatewayAttachment uses.
type AttachmentAPI interface {
	AcceptNetworkFirewallTransitGatewayAttachment(ctx context.Context, params *networkfirewallsdk.AcceptNetworkFirewallTransitGatewayAttachmentInput, optFns ...func(*networkfirewallsdk.Options)) (*networkfirewallsdk.AcceptNetworkFirewallTransitGatewayAttachmentOutput, error)
	DeleteNetworkFirewallTransitGatewayAttachment(ctx context.Context, params *networkfirewallsdk.DeleteNetworkFirewallTransitGatewayAttachmentInput, optFns ...func(*networkfirewallsdk.Options)) (*networkfirewallsdk.DeleteNetworkFirewallTransitGatewayAttachmentOutput, error)
}

// TransitGatewayAPI is the part of the EC2 client AcceptedTransitGatewayAttachment uses, to read the attachment. The
// account that accepts can't describe the firewall, which another account owns.
type TransitGatewayAPI interface {
	DescribeTransitGatewayAttachments(ctx context.Context, params *ec2.DescribeTransitGatewayAttachmentsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeTransitGatewayAttachmentsOutput, error)
}

// AccountAPI is the part of the STS client AcceptedTransitGatewayAttachment uses, to learn the account that owns the
// transit gateway.
type AccountAPI interface {
	GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

var (
	_ native.Handler   = (*AcceptedTransitGatewayAttachment)(nil)
	_ native.Validator = (*AcceptedTransitGatewayAttachment)(nil)

	// attachmentID is the form of a transit gateway attachment ID. EC2 answers any other form, such as one in
	// uppercase, as malformed, so one attachment has one identifier.
	attachmentID = regexp.MustCompile(`^tgw-attach-[0-9a-f]{17}$`)
)

const (
	// attachmentNotFound is the code of an attachment EC2 doesn't have. firewallDenied is Network Firewall's answer to
	// an accept or delete of an attachment it doesn't have, or that the caller may not change, and firewallInvalid its
	// answer to a call it can't make in the attachment's state.
	attachmentNotFound = "InvalidTransitGatewayAttachmentID.NotFound"
	firewallDenied     = "AccessDeniedException"
	firewallInvalid    = "InvalidRequestException"

	// attachmentVisibility is how long after an accept EC2 may still describe the attachment as pending acceptance
	// (native.Options.CreateVisibility). AWS doesn't document it, so this is a margin.
	attachmentVisibility = 30 * time.Second

	// attachmentTimeout is how long UCP waits for an attachment to become available, or deleted. AWS says the accept
	// can take several minutes. In runs against real AWS, EC2 described an accepted attachment as pending for about 9
	// minutes, and a deleted one as deleting for about 4.
	attachmentTimeout = 30 * time.Minute
)

// attachmentAccepted are the states of an attachment the transit gateway owner has accepted and nobody has ended. The
// others are before the accept (pendingAcceptance, as EC2 described a new firewall's attachment at once in runs
// against real AWS), or the end of the attachment (rejecting, rejected, deleting, deleted, failing, failed).
// rollingBack follows modifying when AWS undoes a change it failed to make, and the attachment can then be available
// again, as AWS's transit gateway guide says, so it was accepted before, and a delete still ends it in AWS.
var attachmentAccepted = []ec2types.TransitGatewayAttachmentState{
	ec2types.TransitGatewayAttachmentStatePending,
	ec2types.TransitGatewayAttachmentStateAvailable,
	ec2types.TransitGatewayAttachmentStateModifying,
	ec2types.TransitGatewayAttachmentStateRollingBack,
}

// acceptsAttachment reports whether the account accepts a: the transit gateway is the account's and the firewall
// another account's, and a is accepted. AWS attaches a firewall of the transit gateway's own account without a
// request, and answers its delete by the transit gateway owner with access denied, as a run against real AWS showed,
// so the alias never takes it over.
func acceptsAttachment(a *ec2types.TransitGatewayAttachment, account string) bool {
	return aws.ToString(a.TransitGatewayOwnerId) == account && aws.ToString(a.ResourceOwnerId) != account && slices.Contains(attachmentAccepted, a.State)
}

// AcceptedTransitGatewayAttachment serves AWS::NetworkFirewall::AcceptedTransitGatewayAttachment: the attachment of a
// Network Firewall firewall in another account to a transit gateway of this account, accepted. Its identifier,
// TransitGatewayAttachmentId, is the ID of the attachment, which the template gives. The resource is the acceptance:
// an attachment pending acceptance reads as absent, so the first deploy accepts it, and one accepted before reads as
// present, so a deploy takes it over. An attachment AWS doesn't have, or that was rejected or deleted, fails the
// deploy with AWS's error, and UCP keeps nothing. Nothing can change after the accept. Delete deletes the attachment,
// which the transit gateway owner may do.
//
// This account can't describe the firewall, which the other account owns, so the handler reads the attachment with
// EC2's DescribeTransitGatewayAttachments, and checks that this account owns the transit gateway.
//
// There is no busy parent: AWS documents no state of the transit gateway or the firewall in which it takes no accept
// or delete, and it took the accept while the new firewall was still PROVISIONING in runs against real AWS. Once the
// transit gateway owner deletes the attachment, the firewall can't be attached again: its owner deletes it and creates
// a new one.
type AcceptedTransitGatewayAttachment struct {
	api      AttachmentAPI
	ec2      TransitGatewayAPI
	accounts AccountAPI
}

// NewAcceptedTransitGatewayAttachment returns the handler for accepted firewall transit gateway attachments. ec2 reads
// the attachment, and accounts gives the current account, so the handler reads only attachments to transit gateways
// this account owns.
func NewAcceptedTransitGatewayAttachment(api AttachmentAPI, ec2 TransitGatewayAPI, accounts AccountAPI) *AcceptedTransitGatewayAttachment {
	return &AcceptedTransitGatewayAttachment{api: api, ec2: ec2, accounts: accounts}
}

// TypeName returns AWS::NetworkFirewall::AcceptedTransitGatewayAttachment.
func (h *AcceptedTransitGatewayAttachment) TypeName() string {
	return acceptedAttachmentType
}

// Options returns how UCP uses the handler.
func (h *AcceptedTransitGatewayAttachment) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: attachmentVisibility,
		CreateTimeout:    attachmentTimeout,
		DeleteTimeout:    attachmentTimeout,
	}
}

// attachmentForm is what an attachment ID must be.
const attachmentForm = "the ID of a transit gateway attachment, such as tgw-attach-0123456789abcdef0, in lowercase"

// Validate rejects a template AWS wouldn't take before UCP saves anything.
func (h *AcceptedTransitGatewayAttachment) Validate(properties map[string]any) error {
	_, err := attachmentTemplate(properties)
	return err
}

// attachmentTemplate returns the attachment ID properties set, or a client failure for a value AWS wouldn't take.
func attachmentTemplate(properties map[string]any) (string, error) {
	rule := awsapi.StringRule{Name: "TransitGatewayAttachmentId", Want: attachmentForm, Valid: attachmentID.MatchString}
	if err := awsapi.CheckStrings(acceptedAttachmentType, properties, rule); err != nil {
		return "", err
	}
	return awsapi.String(properties, "TransitGatewayAttachmentId"), nil
}

// account returns the ID of the account the handler calls AWS as.
func (h *AcceptedTransitGatewayAttachment) account(ctx context.Context, region string) (string, error) {
	return awsapi.CallerAccount(h.accounts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, stsInRegion(region)))
}

// describe returns the firewall attachment with the ID, as EC2 describes it to the account. EC2 answers an attachment
// it doesn't have with ErrNotFound, and so does the handler for an attachment of another resource type.
func (h *AcceptedTransitGatewayAttachment) describe(ctx context.Context, region string, id string) (*ec2types.TransitGatewayAttachment, error) {
	if !attachmentID.MatchString(id) {
		return nil, awsapi.Invalid(acceptedAttachmentType, "the identifier", attachmentForm)
	}
	// AWS can answer with an empty page and a NextToken, so the handler reads every page.
	pages := ec2.NewDescribeTransitGatewayAttachmentsPaginator(h.ec2, &ec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{id}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, ec2InRegion(region))
		if err != nil {
			return nil, awsapi.NotFound(err, attachmentNotFound)
		}
		for _, a := range page.TransitGatewayAttachments {
			if aws.ToString(a.TransitGatewayAttachmentId) == id && a.ResourceType == ec2types.TransitGatewayAttachmentResourceTypeNetworkFunction {
				return &a, nil
			}
		}
	}
	return nil, native.ErrNotFound
}

// accepted returns the attachment with the ID when it is to a transit gateway of the account and accepted, and
// ErrNotFound when it is pending acceptance, ended, to another account's transit gateway, or AWS doesn't have it.
func (h *AcceptedTransitGatewayAttachment) accepted(ctx context.Context, region string, id string) (*ec2types.TransitGatewayAttachment, error) {
	a, err := h.describe(ctx, region, id)
	if err != nil {
		return nil, err
	}
	return h.acceptedBy(ctx, region, a)
}

// acceptedBy returns a when it is a firewall of another account, to a transit gateway of the account, and accepted, and
// ErrNotFound otherwise.
func (h *AcceptedTransitGatewayAttachment) acceptedBy(ctx context.Context, region string, a *ec2types.TransitGatewayAttachment) (*ec2types.TransitGatewayAttachment, error) {
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	if !acceptsAttachment(a, account) {
		return nil, native.ErrNotFound
	}
	return a, nil
}

// attachmentProperties returns the properties of an accepted attachment.
func attachmentProperties(a *ec2types.TransitGatewayAttachment) map[string]any {
	out := map[string]any{"TransitGatewayAttachmentId": aws.ToString(a.TransitGatewayAttachmentId)}
	for name, value := range map[string]*string{
		"TransitGatewayId": a.TransitGatewayId,
		"ResourceId":       a.ResourceId,
		"ResourceOwnerId":  a.ResourceOwnerId,
	} {
		if aws.ToString(value) != "" {
			out[name] = *value
		}
	}
	return out
}

// Read returns the acceptance's properties, or ErrNotFound when the attachment isn't accepted, or isn't to a transit
// gateway of this account.
func (h *AcceptedTransitGatewayAttachment) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	a, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return attachmentProperties(a), nil
}

// Create accepts the attachment.
func (h *AcceptedTransitGatewayAttachment) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	id, err := attachmentTemplate(request.Properties)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", awsapi.Invalid(acceptedAttachmentType, "TransitGatewayAttachmentId", "set")
	}
	_, err = h.api.AcceptNetworkFirewallTransitGatewayAttachment(ctx, &networkfirewallsdk.AcceptNetworkFirewallTransitGatewayAttachmentInput{TransitGatewayAttachmentId: aws.String(id)}, firewallInRegion(request.Region))
	if err == nil {
		return id, nil
	}
	if awsapi.HasCode(err, firewallInvalid) {
		// AWS answers an accept of an attachment that isn't pending acceptance anymore with an error, so read it once:
		// an earlier attempt, or someone else, may have accepted it. The read changes nothing, so it runs after a
		// retried accept too.
		if _, readErr := h.accepted(ctx, request.Region, id); readErr == nil {
			return id, nil
		}
	}
	// An attachment AWS doesn't have, or one it can't accept, such as a rejected one, made nothing, so AWS's answer
	// stands. A call that may have reached AWS keeps the identifier, so UCP reads the attachment next time.
	return awsapi.CreateOutcome(id, err)
}

// Update changes nothing, because every property but the identifier is what AWS reports, and the identifier is
// create-only.
func (h *AcceptedTransitGatewayAttachment) Update(ctx context.Context, request native.UpdateRequest) error {
	_, err := attachmentTemplate(request.Desired)
	return err
}

// Delete deletes the attachment, which ends it for both accounts.
func (h *AcceptedTransitGatewayAttachment) Delete(ctx context.Context, region string, identifier string) error {
	if _, err := h.accepted(ctx, region, identifier); err != nil {
		// The read changed nothing, so an AWS 4xx such as an access denial is the request's fault, not unknown.
		return awsapi.RejectedRead(err)
	}
	_, err := h.api.DeleteNetworkFirewallTransitGatewayAttachment(ctx, &networkfirewallsdk.DeleteNetworkFirewallTransitGatewayAttachmentInput{TransitGatewayAttachmentId: aws.String(identifier)}, firewallInRegion(region))
	if awsapi.HasCode(err, firewallInvalid, firewallDenied) && !awsapi.Retried(err) {
		// The attachment ended since the read, such as the firewall owner deleting it.
		if _, readErr := h.accepted(ctx, region, identifier); errors.Is(readErr, native.ErrNotFound) {
			return readErr
		}
	}
	return awsapi.Rejected(err)
}

// List returns every firewall attachment to a transit gateway of the account in the region that is accepted and
// nobody has ended.
func (h *AcceptedTransitGatewayAttachment) List(ctx context.Context, region string) ([]native.Resource, error) {
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	states := []string{}
	for _, s := range attachmentAccepted {
		states = append(states, string(s))
	}
	out := []native.Resource{}
	pages := ec2.NewDescribeTransitGatewayAttachmentsPaginator(h.ec2, &ec2.DescribeTransitGatewayAttachmentsInput{Filters: []ec2types.Filter{
		{Name: aws.String("resource-type"), Values: []string{string(ec2types.TransitGatewayAttachmentResourceTypeNetworkFunction)}},
		{Name: aws.String("transit-gateway-owner-id"), Values: []string{account}},
		{Name: aws.String("state"), Values: states},
	}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, ec2InRegion(region))
		if err != nil {
			return nil, err
		}
		for _, a := range page.TransitGatewayAttachments {
			if a.ResourceType != ec2types.TransitGatewayAttachmentResourceTypeNetworkFunction || !acceptsAttachment(&a, account) {
				continue
			}
			out = append(out, native.Resource{Identifier: aws.ToString(a.TransitGatewayAttachmentId), Properties: attachmentProperties(&a)})
		}
	}
	return out, nil
}

// Progress reads the attachment. A create waits until it is available, and fails when AWS reports it failed or
// rejected. An update is done at once, because it changes nothing. A delete waits until AWS no longer describes it as
// accepted or deleting.
func (h *AcceptedTransitGatewayAttachment) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	a, err := h.describe(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		if a.State != ec2types.TransitGatewayAttachmentStateDeleting && !slices.Contains(attachmentAccepted, a.State) {
			return native.Progress{}, native.ErrNotFound
		}
		return native.Progress{State: string(a.State), Waiting: string(ec2types.TransitGatewayAttachmentStateDeleted)}, nil
	}
	if op == native.OperationCreate && slices.Contains([]ec2types.TransitGatewayAttachmentState{
		ec2types.TransitGatewayAttachmentStateFailing,
		ec2types.TransitGatewayAttachmentStateFailed,
		ec2types.TransitGatewayAttachmentStateRejecting,
		ec2types.TransitGatewayAttachmentStateRejected,
	}, a.State) {
		return native.Progress{Done: true, State: string(a.State), Failure: &native.Failure{
			Message: fmt.Sprintf("AWS reports the transit gateway attachment %q %s", identifier, a.State),
			Outcome: native.OutcomeApplied,
		}}, nil
	}
	if a, err = h.acceptedBy(ctx, region, a); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationUpdate {
		return native.Progress{Done: true, State: string(a.State)}, nil
	}
	return awsapi.States{Done: []string{string(ec2types.TransitGatewayAttachmentStateAvailable)}}.Progress(string(a.State)), nil
}

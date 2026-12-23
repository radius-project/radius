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
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	networkmanagersdk "github.com/aws/aws-sdk-go-v2/service/networkmanager"
	"github.com/aws/aws-sdk-go-v2/service/networkmanager/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const acceptedAttachmentType = "AWS::NetworkManager::AcceptedAttachment"

// AttachmentAPI is the part of the Network Manager client AcceptedAttachment uses.
type AttachmentAPI interface {
	AcceptAttachment(ctx context.Context, params *networkmanagersdk.AcceptAttachmentInput, optFns ...func(*networkmanagersdk.Options)) (*networkmanagersdk.AcceptAttachmentOutput, error)
	DeleteAttachment(ctx context.Context, params *networkmanagersdk.DeleteAttachmentInput, optFns ...func(*networkmanagersdk.Options)) (*networkmanagersdk.DeleteAttachmentOutput, error)
	ListAttachments(ctx context.Context, params *networkmanagersdk.ListAttachmentsInput, optFns ...func(*networkmanagersdk.Options)) (*networkmanagersdk.ListAttachmentsOutput, error)
	GetCoreNetwork(ctx context.Context, params *networkmanagersdk.GetCoreNetworkInput, optFns ...func(*networkmanagersdk.Options)) (*networkmanagersdk.GetCoreNetworkOutput, error)
}

// AccountAPI is the part of the STS client AcceptedAttachment uses, to learn the account that owns the core network.
type AccountAPI interface {
	GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

var (
	_ native.Handler   = (*AcceptedAttachment)(nil)
	_ native.Validator = (*AcceptedAttachment)(nil)

	// attachmentID is the form of an attachment ID, as AWS's API reference and its validation give it. AWS answers an
	// ID in uppercase as access denied, so the handler takes only the lowercase IDs AWS assigns.
	attachmentID = regexp.MustCompile(`^attachment-[0-9a-f]{8,17}$`)
)

const (
	// acceptedAttachmentNotFound is the code of an attachment or core network AWS doesn't have, and attachmentInvalid of an
	// accept AWS can't make in the attachment's state, such as of one that is available or rejected ("Attachment state
	// is invalid"), or in the core network's state, while it is UPDATING ("Core network state is invalid"), as runs
	// against real AWS showed.
	acceptedAttachmentNotFound = "ResourceNotFoundException"
	attachmentInvalid          = "ValidationException"

	// coreNetworkStateInvalid is how AWS's message of attachmentInvalid starts for an accept the core network's state
	// blocks.
	coreNetworkStateInvalid = "Core network state is invalid"

	// attachmentVisibility is how long after an accept AWS may still list the attachment as pending acceptance
	// (native.Options.CreateVisibility). AWS doesn't document it, so this is a margin.
	attachmentVisibility = 30 * time.Second

	// attachmentTimeout is how long UCP waits for an attachment to become available, or deleted, and
	// attachmentReadyTimeout how long it waits for a busy core network to take the accept. AWS documents neither. In
	// runs against real AWS, an accepted attachment was available after 4 minutes, a deleted one gone after about 15,
	// and a change to the core network's policy ran for about 2.
	attachmentTimeout      = 30 * time.Minute
	attachmentReadyTimeout = 30 * time.Minute
)

// attachmentAccepted are the states of an attachment the core network owner has accepted and nobody has ended. The
// others are before the accept (PENDING_ATTACHMENT_ACCEPTANCE), or the end of the attachment (REJECTED, FAILED,
// DELETING). PENDING_TAG_ACCEPTANCE is an accepted attachment whose new tags would move it to another segment or
// network function group, which waits for the core network owner to approve the move. A deploy reads it as accepted, so
// it never approves a move nobody looked at, and State and the proposed change show the decision that waits.
var attachmentAccepted = []types.AttachmentState{
	types.AttachmentStateCreating,
	types.AttachmentStatePendingNetworkUpdate,
	types.AttachmentStateAvailable,
	types.AttachmentStateUpdating,
	types.AttachmentStatePendingTagAcceptance,
}

// AcceptedAttachment serves AWS::NetworkManager::AcceptedAttachment: an attachment to a Cloud WAN core network of this
// account, such as a VPC attachment another account made, that the core network policy requires the core network
// owner to accept. Its identifier, AttachmentId, is the ID of the attachment, which the template gives. The resource
// is the acceptance: an attachment pending acceptance reads as absent, so the first deploy accepts it, and one accepted
// before reads as present, so a deploy takes it over. An attachment AWS doesn't have, or that was rejected or deleted,
// fails the deploy with AWS's error, and UCP keeps nothing. Nothing in the template can change after the accept, and a
// deploy never approves a move to another segment or network function group (PENDING_TAG_ACCEPTANCE). Delete deletes
// the attachment, which the core network owner may do.
//
// The busy parent is the core network: AWS takes no accept of its attachments while a change to its policy runs (the
// core network is UPDATING), and answers ValidationException, so the handler returns native.NotReady and UCP sends
// the accept again once the core network is free. AWS took a delete while the core network was UPDATING in a run
// against real AWS.
//
// Network Manager is a global service. The handler reads the attachment with ListAttachments, because it lists every
// attachment type, while each Get*Attachment call reads only one type.
type AcceptedAttachment struct {
	api      AttachmentAPI
	accounts AccountAPI
}

// NewAcceptedAttachment returns the handler for accepted Cloud WAN attachments. accounts gives the current account,
// so the handler reads only attachments to core networks this account owns.
func NewAcceptedAttachment(api AttachmentAPI, accounts AccountAPI) *AcceptedAttachment {
	return &AcceptedAttachment{api: api, accounts: accounts}
}

// TypeName returns AWS::NetworkManager::AcceptedAttachment.
func (h *AcceptedAttachment) TypeName() string {
	return acceptedAttachmentType
}

// Options returns how UCP uses the handler.
func (h *AcceptedAttachment) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: attachmentVisibility,
		CreateTimeout:    attachmentTimeout,
		DeleteTimeout:    attachmentTimeout,
		ReadyTimeout:     attachmentReadyTimeout,
	}
}

// attachmentForm is what an attachment ID must be.
const attachmentForm = "the ID of a Cloud WAN attachment, such as attachment-0123456789abcdef0, in lowercase"

// Validate rejects a template AWS wouldn't take before UCP saves anything.
func (h *AcceptedAttachment) Validate(properties map[string]any) error {
	_, err := attachmentTemplate(properties)
	return err
}

// attachmentTemplate returns the attachment ID properties set, or a client failure for a value AWS wouldn't take.
func attachmentTemplate(properties map[string]any) (string, error) {
	rule := awsapi.StringRule{Name: "AttachmentId", Want: attachmentForm, Valid: attachmentID.MatchString}
	if err := awsapi.CheckStrings(acceptedAttachmentType, properties, rule); err != nil {
		return "", err
	}
	return awsapi.String(properties, "AttachmentId"), nil
}

// account returns the ID of the account the handler calls AWS as.
func (h *AcceptedAttachment) account(ctx context.Context, region string) (string, error) {
	return awsapi.CallerAccount(h.accounts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, stsInRegion(region)))
}

// find returns the attachment with the ID, as AWS lists it to the account, or ErrNotFound when AWS doesn't list it.
func (h *AcceptedAttachment) find(ctx context.Context, region string, id string) (*types.Attachment, error) {
	if !attachmentID.MatchString(id) {
		return nil, awsapi.Invalid(acceptedAttachmentType, "the identifier", attachmentForm)
	}
	pages := networkmanagersdk.NewListAttachmentsPaginator(h.api, &networkmanagersdk.ListAttachmentsInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, a := range page.Attachments {
			if aws.ToString(a.AttachmentId) == id {
				return &a, nil
			}
		}
	}
	return nil, native.ErrNotFound
}

// coreNetworkOwner returns the account that owns the core network of the attachment, from the core network's ARN.
func coreNetworkOwner(a *types.Attachment) string {
	parsed, err := arn.Parse(aws.ToString(a.CoreNetworkArn))
	if err != nil {
		return ""
	}
	return parsed.AccountID
}

// ownedBy reports whether a is an attachment to a core network of account in one of states.
func ownedBy(a *types.Attachment, account string, states []types.AttachmentState) bool {
	return coreNetworkOwner(a) == account && slices.Contains(states, a.State)
}

// accepted returns the attachment with the ID when it is to a core network of the account and accepted, and
// ErrNotFound when it is pending acceptance, ended, to another account's core network, or AWS doesn't have it.
func (h *AcceptedAttachment) accepted(ctx context.Context, region string, id string) (*types.Attachment, error) {
	a, err := h.find(ctx, region, id)
	if err != nil {
		return nil, err
	}
	return h.acceptedBy(ctx, region, a)
}

// acceptedBy returns a when it is to a core network of the account and accepted, and ErrNotFound otherwise.
func (h *AcceptedAttachment) acceptedBy(ctx context.Context, region string, a *types.Attachment) (*types.Attachment, error) {
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	if !ownedBy(a, account, attachmentAccepted) {
		return nil, native.ErrNotFound
	}
	return a, nil
}

// attachmentProperties returns the properties of an accepted attachment.
func attachmentProperties(a *types.Attachment) map[string]any {
	out := map[string]any{"AttachmentId": aws.ToString(a.AttachmentId), "AttachmentType": string(a.AttachmentType)}
	for name, value := range map[string]*string{
		"CoreNetworkId":            a.CoreNetworkId,
		"CoreNetworkArn":           a.CoreNetworkArn,
		"OwnerAccountId":           a.OwnerAccountId,
		"ResourceArn":              a.ResourceArn,
		"EdgeLocation":             a.EdgeLocation,
		"SegmentName":              a.SegmentName,
		"NetworkFunctionGroupName": a.NetworkFunctionGroupName,
	} {
		if aws.ToString(value) != "" {
			out[name] = *value
		}
	}
	if a.State != "" {
		out["State"] = string(a.State)
	}
	if c := a.ProposedSegmentChange; c != nil {
		out["ProposedSegmentChange"] = proposedChange("SegmentName", c.SegmentName, c.AttachmentPolicyRuleNumber)
	}
	if c := a.ProposedNetworkFunctionGroupChange; c != nil {
		out["ProposedNetworkFunctionGroupChange"] = proposedChange("NetworkFunctionGroupName", c.NetworkFunctionGroupName, c.AttachmentPolicyRuleNumber)
	}
	if len(a.EdgeLocations) > 0 {
		locations := []any{}
		for _, l := range a.EdgeLocations {
			locations = append(locations, l)
		}
		out["EdgeLocations"] = locations
	}
	return out
}

// proposedChange returns the properties of a move AWS proposes for an attachment, to the segment or network function
// group name names, which a rule of the core network policy calls for.
func proposedChange(field string, name *string, rule *int32) map[string]any {
	out := map[string]any{}
	if aws.ToString(name) != "" {
		out[field] = *name
	}
	if rule != nil {
		out["AttachmentPolicyRuleNumber"] = int(*rule)
	}
	return out
}

// Read returns the acceptance's properties, or ErrNotFound when the attachment isn't accepted, or isn't to a core
// network of this account.
func (h *AcceptedAttachment) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	a, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return attachmentProperties(a), nil
}

// coreNetworkBusy returns why the core network of a can't take an accept, such as while a change to its policy runs,
// or "" when it can, and the read's error when it fails. acceptErr is AWS's answer to the accept. A run against real
// AWS rejected an accept for the core network's state when the read right after it already showed the core network
// AVAILABLE, at the end of a change, so AWS's message that names the core network's state also counts as busy.
func (h *AcceptedAttachment) coreNetworkBusy(ctx context.Context, region string, a *types.Attachment, acceptErr error) (string, error) {
	out, err := h.api.GetCoreNetwork(ctx, &networkmanagersdk.GetCoreNetworkInput{CoreNetworkId: a.CoreNetworkId}, inRegion(region))
	if err != nil {
		return "", err
	}
	if out.CoreNetwork != nil && out.CoreNetwork.State == types.CoreNetworkStateUpdating {
		return fmt.Sprintf("the Cloud WAN core network %q is %s, and AWS accepts its attachments only once that finishes", aws.ToString(a.CoreNetworkId), out.CoreNetwork.State), nil
	}
	if strings.Contains(acceptErr.Error(), coreNetworkStateInvalid) {
		return fmt.Sprintf("the Cloud WAN core network %q was finishing a change when AWS got the accept", aws.ToString(a.CoreNetworkId)), nil
	}
	return "", nil
}

// unreadCoreNetwork returns the failure of an accept AWS rejected with acceptErr, when the read of the core network
// that would show whether it is busy failed with readErr, such as for a role without networkmanager:GetCoreNetwork.
// The accept applied nothing, so its outcome is rejected. It is throttled, and not the request's fault, when AWS
// throttled the read.
func unreadCoreNetwork(id string, acceptErr error, readErr error) error {
	throttled := awsapi.Throttled(readErr)
	// The read changed nothing, so AWS's 4xx is the request's fault even when the SDK leaves its fault unknown.
	var read *native.Failure
	client := errors.As(awsapi.RejectedRead(readErr), &read) && read.ClientError
	return &native.Failure{
		Message: fmt.Sprintf("AWS rejected the accept of the Cloud WAN attachment %q: %s. Reading its core network to see whether "+
			"it is busy with a change failed: %s", id, acceptErr.Error(), readErr.Error()),
		ClientError: client,
		Throttled:   throttled,
		Outcome:     native.OutcomeRejected,
	}
}

// Create accepts the attachment.
func (h *AcceptedAttachment) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	id, err := attachmentTemplate(request.Properties)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", awsapi.Invalid(acceptedAttachmentType, "AttachmentId", "set")
	}
	_, err = h.api.AcceptAttachment(ctx, &networkmanagersdk.AcceptAttachmentInput{AttachmentId: aws.String(id)}, inRegion(request.Region))
	if err == nil {
		return id, nil
	}
	if awsapi.HasCode(err, attachmentInvalid) {
		// AWS answers an accept of an attachment that isn't pending acceptance anymore with an error, so read it once:
		// an earlier attempt, or someone else, may have accepted it. The read changes nothing, so it runs after a
		// retried accept too. One still pending acceptance waits while its core network is busy, but only on a first
		// attempt: UCP waits only for a call AWS can't have applied, and an earlier attempt of a retried accept may have
		// reached AWS.
		if a, readErr := h.find(ctx, request.Region, id); readErr == nil {
			if _, acceptedErr := h.acceptedBy(ctx, request.Region, a); acceptedErr == nil {
				return id, nil
			}
			if a.State == types.AttachmentStatePendingAttachmentAcceptance && !awsapi.Retried(err) {
				reason, readErr := h.coreNetworkBusy(ctx, request.Region, a, err)
				if readErr != nil {
					return "", unreadCoreNetwork(id, err, readErr)
				}
				if reason != "" {
					return "", &native.NotReady{Reason: reason}
				}
			}
		}
	}
	// An attachment AWS doesn't have, or one it can't accept, such as a rejected one, made nothing, so AWS's answer
	// stands. A call that may have reached AWS keeps the identifier, so UCP reads the attachment next time.
	return awsapi.CreateOutcome(id, err)
}

// Update changes nothing, because every property but the identifier is what AWS reports, and the identifier is
// create-only.
func (h *AcceptedAttachment) Update(ctx context.Context, request native.UpdateRequest) error {
	_, err := attachmentTemplate(request.Desired)
	return err
}

// Delete deletes the attachment, which ends it for both accounts.
func (h *AcceptedAttachment) Delete(ctx context.Context, region string, identifier string) error {
	if _, err := h.accepted(ctx, region, identifier); err != nil {
		// The read changed nothing, so an AWS 4xx such as an access denial is the request's fault, not unknown.
		return awsapi.RejectedRead(err)
	}
	_, err := h.api.DeleteAttachment(ctx, &networkmanagersdk.DeleteAttachmentInput{AttachmentId: aws.String(identifier)}, inRegion(region))
	if awsapi.HasCode(err, attachmentInvalid) && !awsapi.Retried(err) {
		// The attachment ended since the read, such as the attachment owner deleting it.
		if _, readErr := h.accepted(ctx, region, identifier); errors.Is(readErr, native.ErrNotFound) {
			return readErr
		}
	}
	return awsapi.Rejected(awsapi.NotFound(err, acceptedAttachmentNotFound))
}

// List returns every attachment to a core network of the account that is accepted and nobody has ended.
func (h *AcceptedAttachment) List(ctx context.Context, region string) ([]native.Resource, error) {
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	out := []native.Resource{}
	pages := networkmanagersdk.NewListAttachmentsPaginator(h.api, &networkmanagersdk.ListAttachmentsInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, a := range page.Attachments {
			if ownedBy(&a, account, attachmentAccepted) {
				out = append(out, native.Resource{Identifier: aws.ToString(a.AttachmentId), Properties: attachmentProperties(&a)})
			}
		}
	}
	return out, nil
}

// attachmentErrors returns the errors AWS reports for the attachment's last change, or its state when there are none.
func attachmentErrors(a *types.Attachment) string {
	messages := []string{}
	for _, e := range a.LastModificationErrors {
		messages = append(messages, fmt.Sprintf("%s: %s", e.Code, aws.ToString(e.Message)))
	}
	if len(messages) == 0 {
		return string(a.State)
	}
	return strings.Join(messages, "; ")
}

// Progress reads the attachment. A create waits until it is available, and fails when AWS reports it failed or
// rejected. An update is done at once, because it changes nothing. A delete waits until AWS no longer lists it.
func (h *AcceptedAttachment) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	a, err := h.find(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	account, err := h.account(ctx, region)
	if err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		if !ownedBy(a, account, append([]types.AttachmentState{types.AttachmentStateDeleting}, attachmentAccepted...)) {
			return native.Progress{}, native.ErrNotFound
		}
		return native.Progress{State: string(a.State), Waiting: "deleted"}, nil
	}
	if op == native.OperationCreate && ownedBy(a, account, []types.AttachmentState{types.AttachmentStateFailed, types.AttachmentStateRejected}) {
		return native.Progress{Done: true, State: string(a.State), Failure: &native.Failure{
			Message: fmt.Sprintf("AWS reports the Cloud WAN attachment %q %s: %s", identifier, a.State, attachmentErrors(a)),
			Outcome: native.OutcomeApplied,
		}}, nil
	}
	if !ownedBy(a, account, attachmentAccepted) {
		return native.Progress{}, native.ErrNotFound
	}
	if op == native.OperationUpdate {
		return native.Progress{Done: true, State: string(a.State)}, nil
	}
	// An attachment whose move to another segment waits for the core network owner is accepted, and the decision isn't
	// the deploy's.
	return awsapi.States{Done: []string{string(types.AttachmentStateAvailable), string(types.AttachmentStatePendingTagAcceptance)}}.Progress(string(a.State)), nil
}

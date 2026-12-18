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
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const acceptedTgwPeeringType = "AWS::EC2::AcceptedTransitGatewayPeeringAttachment"

// TgwPeeringAPI is the part of the EC2 client AcceptedTransitGatewayPeeringAttachment uses.
type TgwPeeringAPI interface {
	AcceptTransitGatewayPeeringAttachment(ctx context.Context, params *awsec2.AcceptTransitGatewayPeeringAttachmentInput, optFns ...func(*awsec2.Options)) (*awsec2.AcceptTransitGatewayPeeringAttachmentOutput, error)
	DescribeTransitGatewayPeeringAttachments(ctx context.Context, params *awsec2.DescribeTransitGatewayPeeringAttachmentsInput, optFns ...func(*awsec2.Options)) (*awsec2.DescribeTransitGatewayPeeringAttachmentsOutput, error)
	DescribeTransitGatewayAttachments(ctx context.Context, params *awsec2.DescribeTransitGatewayAttachmentsInput, optFns ...func(*awsec2.Options)) (*awsec2.DescribeTransitGatewayAttachmentsOutput, error)
	DeleteTransitGatewayPeeringAttachment(ctx context.Context, params *awsec2.DeleteTransitGatewayPeeringAttachmentInput, optFns ...func(*awsec2.Options)) (*awsec2.DeleteTransitGatewayPeeringAttachmentOutput, error)
}

var (
	_ native.Handler   = (*AcceptedTransitGatewayPeeringAttachment)(nil)
	_ native.Validator = (*AcceptedTransitGatewayPeeringAttachment)(nil)

	// tgwAttachmentID is the form of a transit gateway attachment ID. AWS answers an ID without 17 lowercase hex
	// digits after tgw-attach-, including one in uppercase, as malformed, so one attachment has one identifier.
	tgwAttachmentID = regexp.MustCompile(`^tgw-attach-[0-9a-f]{17}$`)
)

const (
	// tgwAttachmentNotFound is the code of an attachment AWS doesn't have, or one the account can't see, such as a VPC
	// attachment the requester tries to accept. tgwAttachmentState is the code of a call AWS can't make in the
	// attachment's state, such as accepting one that was accepted, rejected, or deleted, or deleting a rejected one.
	tgwAttachmentNotFound = "InvalidTransitGatewayAttachmentID.NotFound"
	tgwAttachmentState    = "IncorrectState"

	// tgwPeeringSource is the code of an accept of the requester's side of an intra-Region peering, which has its own
	// attachment ID.
	tgwPeeringSource = "InvalidParameterValue"

	// tgwVisibility is how long after an accept AWS may still describe the attachment as pending acceptance
	// (native.Options.CreateVisibility). Runs against real AWS described it as pending at once, but AWS doesn't
	// document it, so this is a margin.
	tgwVisibility = 30 * time.Second

	// tgwTimeout is how long UCP waits for an attachment to become available, or deleted. AWS documents no time; runs
	// took about 2 minutes to become available and 3 minutes to delete.
	tgwTimeout = 20 * time.Minute
)

// tgwAccepted are the states of an attachment the accepter has accepted and nobody has ended. The others are before
// the accept (initiating, initiatingRequest, pendingAcceptance), or the end of the attachment (rejecting, rejected,
// deleting, deleted, failing, failed). rollingBack is AWS undoing a change it failed to make, which the API reference
// doesn't tie to an accept, so it reads as absent too.
var tgwAccepted = []types.TransitGatewayAttachmentState{
	types.TransitGatewayAttachmentStatePending,
	types.TransitGatewayAttachmentStateAvailable,
	types.TransitGatewayAttachmentStateModifying,
}

// tgwFailed are the states of an attachment AWS failed to make.
var tgwFailed = []types.TransitGatewayAttachmentState{
	types.TransitGatewayAttachmentStateFailing,
	types.TransitGatewayAttachmentStateFailed,
}

// tgwStates returns states as strings, for a filter.
func tgwStates(states []types.TransitGatewayAttachmentState) []string {
	out := []string{}
	for _, s := range states {
		out = append(out, string(s))
	}
	return out
}

// AcceptedTransitGatewayPeeringAttachment serves AWS::EC2::AcceptedTransitGatewayPeeringAttachment: a peering another
// transit gateway requested with a transit gateway of this account, accepted. Its identifier,
// TransitGatewayAttachmentId, is the ID of the accepter's side of the peering, which the template gives. An
// intra-Region peering has an ID on each side, and only the accepter's can be accepted; across Regions, both sides
// have the same ID. The resource is the acceptance: an attachment pending acceptance reads as absent, so the first
// deploy accepts it, and one accepted before, such as by hand, reads as present, so a deploy takes it over. AWS answers
// an accept of an attachment that isn't pending acceptance with IncorrectState, so Create then reads it, and takes an
// accepted one as an earlier accept. A request AWS doesn't have, or that was rejected or deleted, fails the deploy with
// AWS's error, and UCP keeps nothing. Nothing can change after the accept. Delete deletes the peering, which either
// side may do.
//
// The parent is the accepter's transit gateway. It has no busy state the handler waits for: AWS answered accepts and
// deletes with IncorrectState only for the attachment's own state, and runs that changed the transit gateway's options
// (DnsSupport) kept it available.
type AcceptedTransitGatewayPeeringAttachment struct {
	api      TgwPeeringAPI
	accounts AccountAPI
}

// NewAcceptedTransitGatewayPeeringAttachment returns the handler for accepted transit gateway peering attachments.
// accounts gives the current account, so the handler reads only attachments this account accepts.
func NewAcceptedTransitGatewayPeeringAttachment(api TgwPeeringAPI, accounts AccountAPI) *AcceptedTransitGatewayPeeringAttachment {
	return &AcceptedTransitGatewayPeeringAttachment{api: api, accounts: accounts}
}

// TypeName returns AWS::EC2::AcceptedTransitGatewayPeeringAttachment.
func (h *AcceptedTransitGatewayPeeringAttachment) TypeName() string {
	return acceptedTgwPeeringType
}

// Options returns how UCP uses the handler.
func (h *AcceptedTransitGatewayPeeringAttachment) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: tgwVisibility,
		CreateTimeout:    tgwTimeout,
		DeleteTimeout:    tgwTimeout,
	}
}

// invalidTgwAttachment is the failure of a template value the handler can't send for typeName. It names the property
// and what it must be, never the value.
func invalidTgwAttachment(typeName string, name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, typeName, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// tgwAttachmentWant says what a TransitGatewayAttachmentId must be.
const tgwAttachmentWant = "the ID of a transit gateway attachment, such as tgw-attach-0123456789abcdef0, in lowercase"

// tgwAttachmentTemplate returns the attachment ID properties set for typeName, "" when they leave it out, or a client
// failure for a value AWS wouldn't take.
func tgwAttachmentTemplate(typeName string, properties map[string]any) (string, error) {
	value, ok := properties["TransitGatewayAttachmentId"]
	if !ok || value == nil {
		return "", nil
	}
	s, ok := value.(string)
	switch {
	case ok && s == "":
		return "", awsapi.Empty("TransitGatewayAttachmentId", tgwAttachmentWant)
	case !ok || !tgwAttachmentID.MatchString(s):
		return "", invalidTgwAttachment(typeName, "TransitGatewayAttachmentId", tgwAttachmentWant)
	}
	return s, nil
}

// Validate rejects a template AWS wouldn't take before UCP saves anything.
func (h *AcceptedTransitGatewayPeeringAttachment) Validate(properties map[string]any) error {
	_, err := tgwAttachmentTemplate(acceptedTgwPeeringType, properties)
	return err
}

// acceptingAccount returns the ID of the account accounts calls AWS as.
func acceptingAccount(ctx context.Context, accounts AccountAPI, region string) (string, error) {
	out, err := accounts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, stsInRegion(region))
	if err != nil {
		return "", err
	}
	if aws.ToString(out.Account) == "" {
		return "", errors.New("AWS STS returned no account for the caller")
	}
	return aws.ToString(out.Account), nil
}

// describe returns the peering attachment with the ID, as AWS describes it to the account. AWS answers an attachment
// it doesn't have with ErrNotFound.
func (h *AcceptedTransitGatewayPeeringAttachment) describe(ctx context.Context, region string, id string) (*types.TransitGatewayPeeringAttachment, error) {
	if !tgwAttachmentID.MatchString(id) {
		return nil, invalidTgwAttachment(acceptedTgwPeeringType, "the identifier", tgwAttachmentWant)
	}
	out, err := h.api.DescribeTransitGatewayPeeringAttachments(ctx, &awsec2.DescribeTransitGatewayPeeringAttachmentsInput{TransitGatewayAttachmentIds: []string{id}}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, tgwAttachmentNotFound)
	}
	for _, a := range out.TransitGatewayPeeringAttachments {
		if aws.ToString(a.TransitGatewayAttachmentId) == id {
			return &a, nil
		}
	}
	return nil, native.ErrNotFound
}

// acceptsPeering reports whether the account accepts a, in the region, and a is accepted.
func acceptsPeering(a *types.TransitGatewayPeeringAttachment, account string, region string) bool {
	info := a.AccepterTgwInfo
	return info != nil && aws.ToString(info.OwnerId) == account && aws.ToString(info.Region) == region && slices.Contains(tgwAccepted, a.State)
}

// accepterSide reports whether own, the transit gateway that owns a, is the accepter's.
func accepterSide(a *types.TransitGatewayPeeringAttachment, own string) bool {
	return a.AccepterTgwInfo != nil && own != "" && aws.ToString(a.AccepterTgwInfo.TransitGatewayId) == own
}

// owner returns the transit gateway that owns the attachment with the ID, or "" when AWS doesn't describe it.
func (h *AcceptedTransitGatewayPeeringAttachment) owner(ctx context.Context, region string, id string) (string, error) {
	out, err := h.api.DescribeTransitGatewayAttachments(ctx, &awsec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{id}}, inRegion(region))
	if err != nil {
		return "", awsapi.NotFound(err, tgwAttachmentNotFound)
	}
	for _, a := range out.TransitGatewayAttachments {
		if aws.ToString(a.TransitGatewayAttachmentId) == id {
			return aws.ToString(a.TransitGatewayId), nil
		}
	}
	return "", nil
}

// accepted returns the attachment with the ID when the account accepts it and it is accepted, and ErrNotFound when it
// is pending acceptance, ended, the requester's side, another account accepts it, or AWS doesn't have it.
func (h *AcceptedTransitGatewayPeeringAttachment) accepted(ctx context.Context, region string, id string) (*types.TransitGatewayPeeringAttachment, error) {
	a, err := h.describe(ctx, region, id)
	if err != nil {
		return nil, err
	}
	return h.acceptedBy(ctx, region, a)
}

// acceptedBy returns a when the account accepts it and it is accepted, and ErrNotFound otherwise. AWS describes both
// sides of an intra-Region peering, each under its own ID, with the same requester and accepter, so the handler checks
// that the accepter's transit gateway owns the attachment.
func (h *AcceptedTransitGatewayPeeringAttachment) acceptedBy(ctx context.Context, region string, a *types.TransitGatewayPeeringAttachment) (*types.TransitGatewayPeeringAttachment, error) {
	account, err := acceptingAccount(ctx, h.accounts, region)
	if err != nil {
		return nil, err
	}
	if !acceptsPeering(a, account, region) {
		return nil, native.ErrNotFound
	}
	own, err := h.owner(ctx, region, aws.ToString(a.TransitGatewayAttachmentId))
	if err != nil {
		return nil, err
	}
	if !accepterSide(a, own) {
		return nil, native.ErrNotFound
	}
	return a, nil
}

// tgwInfo returns the properties of one side of a peering.
func tgwInfo(info *types.PeeringTgwInfo) map[string]any {
	out := map[string]any{}
	for name, value := range map[string]*string{"TransitGatewayId": info.TransitGatewayId, "OwnerId": info.OwnerId, "Region": info.Region} {
		if value != nil {
			out[name] = *value
		}
	}
	return out
}

// tgwPeeringProperties returns the properties of an accepted attachment.
func tgwPeeringProperties(a *types.TransitGatewayPeeringAttachment) map[string]any {
	out := map[string]any{"TransitGatewayAttachmentId": aws.ToString(a.TransitGatewayAttachmentId)}
	if a.AccepterTgwInfo != nil {
		out["AccepterTgwInfo"] = tgwInfo(a.AccepterTgwInfo)
	}
	if a.RequesterTgwInfo != nil {
		out["RequesterTgwInfo"] = tgwInfo(a.RequesterTgwInfo)
	}
	return out
}

// Read returns the acceptance's properties, or ErrNotFound when the attachment isn't accepted by this account.
func (h *AcceptedTransitGatewayPeeringAttachment) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	a, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return tgwPeeringProperties(a), nil
}

// acceptOutcome returns what a create returns for id when AWS answered its accept with err.
func acceptOutcome(id string, err error) (string, error) {
	err = awsapi.Rejected(err)
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	return id, err
}

// Create accepts the attachment.
func (h *AcceptedTransitGatewayPeeringAttachment) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	id, err := tgwAttachmentTemplate(acceptedTgwPeeringType, request.Properties)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", invalidTgwAttachment(acceptedTgwPeeringType, "TransitGatewayAttachmentId", "set")
	}
	_, err = h.api.AcceptTransitGatewayPeeringAttachment(ctx, &awsec2.AcceptTransitGatewayPeeringAttachmentInput{TransitGatewayAttachmentId: aws.String(id)}, inRegion(request.Region))
	if err == nil {
		return id, nil
	}
	if awsapi.HasCode(err, tgwAttachmentState) {
		// The attachment isn't pending acceptance anymore. An earlier attempt of this create, or someone else, may
		// have accepted it.
		if _, readErr := h.accepted(ctx, request.Region, id); readErr == nil {
			return id, nil
		}
	}
	// An attachment AWS doesn't have, or one it can't accept, such as a rejected one, made nothing, so AWS's answer
	// stands. A call that may have reached AWS keeps the identifier, so UCP reads the attachment next time.
	return acceptOutcome(id, err)
}

// Update changes nothing in AWS: every property but the identifier, which can't change, is read-only.
func (h *AcceptedTransitGatewayPeeringAttachment) Update(ctx context.Context, request native.UpdateRequest) error {
	return h.Validate(request.Desired)
}

// Delete deletes the peering, which ends it for both accounts.
func (h *AcceptedTransitGatewayPeeringAttachment) Delete(ctx context.Context, region string, identifier string) error {
	if _, err := h.accepted(ctx, region, identifier); err != nil {
		return err
	}
	_, err := h.api.DeleteTransitGatewayPeeringAttachment(ctx, &awsec2.DeleteTransitGatewayPeeringAttachmentInput{TransitGatewayAttachmentId: aws.String(identifier)}, inRegion(region))
	if awsapi.HasCode(err, tgwAttachmentState) && !awsapi.Retried(err) {
		// The attachment ended since the read, such as the requester rejecting or deleting it.
		if _, readErr := h.accepted(ctx, region, identifier); errors.Is(readErr, native.ErrNotFound) {
			return readErr
		}
	}
	return awsapi.Rejected(awsapi.NotFound(err, tgwAttachmentNotFound))
}

// List returns every peering attachment the account accepted in the region, and nobody has ended.
func (h *AcceptedTransitGatewayPeeringAttachment) List(ctx context.Context, region string) ([]native.Resource, error) {
	account, err := acceptingAccount(ctx, h.accounts, region)
	if err != nil {
		return nil, err
	}
	// AWS's describe of peering attachments doesn't say which transit gateway owns each, so the handler reads that
	// from the account's attachments.
	owners := map[string]string{}
	attachments := awsec2.NewDescribeTransitGatewayAttachmentsPaginator(h.api, &awsec2.DescribeTransitGatewayAttachmentsInput{Filters: []types.Filter{
		filter("resource-type", string(types.TransitGatewayAttachmentResourceTypePeering)),
		filter("transit-gateway-owner-id", account),
		filter("state", tgwStates(tgwAccepted)...),
	}})
	for attachments.HasMorePages() {
		page, err := attachments.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, a := range page.TransitGatewayAttachments {
			owners[aws.ToString(a.TransitGatewayAttachmentId)] = aws.ToString(a.TransitGatewayId)
		}
	}
	out := []native.Resource{}
	pages := awsec2.NewDescribeTransitGatewayPeeringAttachmentsPaginator(h.api, &awsec2.DescribeTransitGatewayPeeringAttachmentsInput{Filters: []types.Filter{
		filter("state", tgwStates(tgwAccepted)...),
	}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, a := range page.TransitGatewayPeeringAttachments {
			if !acceptsPeering(&a, account, region) || !accepterSide(&a, owners[aws.ToString(a.TransitGatewayAttachmentId)]) {
				continue
			}
			out = append(out, native.Resource{Identifier: aws.ToString(a.TransitGatewayAttachmentId), Properties: tgwPeeringProperties(&a)})
		}
	}
	return out, nil
}

// tgwPeeringMessage returns AWS's message for the attachment's status, or its state when AWS gives none.
func tgwPeeringMessage(a *types.TransitGatewayPeeringAttachment) string {
	if a.Status != nil && aws.ToString(a.Status.Message) != "" {
		return aws.ToString(a.Status.Message)
	}
	return string(a.State)
}

// Progress reads the attachment. A create waits until it is available, and fails when AWS reports it failed. An update
// is done at once, because it changes nothing. A delete waits until AWS no longer describes it as accepted or
// deleting.
func (h *AcceptedTransitGatewayPeeringAttachment) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	a, err := h.describe(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		if a.State != types.TransitGatewayAttachmentStateDeleting && !slices.Contains(tgwAccepted, a.State) {
			return native.Progress{}, native.ErrNotFound
		}
		return native.Progress{State: string(a.State), Waiting: string(types.TransitGatewayAttachmentStateDeleted)}, nil
	}
	if op == native.OperationCreate && slices.Contains(tgwFailed, a.State) {
		return native.Progress{Done: true, State: string(a.State), Failure: &native.Failure{
			Message: fmt.Sprintf("AWS failed the transit gateway peering attachment %q: %s", identifier, tgwPeeringMessage(a)),
			Outcome: native.OutcomeApplied,
		}}, nil
	}
	if a, err = h.acceptedBy(ctx, region, a); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationUpdate {
		return native.Progress{Done: true, State: string(a.State)}, nil
	}
	return awsapi.States{Done: []string{string(types.TransitGatewayAttachmentStateAvailable)}}.Progress(string(a.State)), nil
}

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
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const acceptedTgwVpcType = "AWS::EC2::AcceptedTransitGatewayVpcAttachment"

// TgwVpcAttachmentAPI is the part of the EC2 client AcceptedTransitGatewayVpcAttachment uses.
type TgwVpcAttachmentAPI interface {
	AcceptTransitGatewayVpcAttachment(ctx context.Context, params *awsec2.AcceptTransitGatewayVpcAttachmentInput, optFns ...func(*awsec2.Options)) (*awsec2.AcceptTransitGatewayVpcAttachmentOutput, error)
	DescribeTransitGatewayVpcAttachments(ctx context.Context, params *awsec2.DescribeTransitGatewayVpcAttachmentsInput, optFns ...func(*awsec2.Options)) (*awsec2.DescribeTransitGatewayVpcAttachmentsOutput, error)
	DescribeTransitGatewayAttachments(ctx context.Context, params *awsec2.DescribeTransitGatewayAttachmentsInput, optFns ...func(*awsec2.Options)) (*awsec2.DescribeTransitGatewayAttachmentsOutput, error)
	DeleteTransitGatewayVpcAttachment(ctx context.Context, params *awsec2.DeleteTransitGatewayVpcAttachmentInput, optFns ...func(*awsec2.Options)) (*awsec2.DeleteTransitGatewayVpcAttachmentOutput, error)
}

var (
	_ native.Handler   = (*AcceptedTransitGatewayVpcAttachment)(nil)
	_ native.Validator = (*AcceptedTransitGatewayVpcAttachment)(nil)
)

// AcceptedTransitGatewayVpcAttachment serves AWS::EC2::AcceptedTransitGatewayVpcAttachment: an attachment another
// account requested of its VPC to a transit gateway this account shares with it, accepted. Its identifier,
// TransitGatewayAttachmentId, is the ID of the request, which the template gives. The resource is the acceptance: an
// attachment pending acceptance reads as absent, so the first deploy accepts it, and one accepted before, such as by
// hand or by a transit gateway that accepts shared attachments itself, reads as present, so a deploy takes it over. An
// attachment of the account's own VPC was never a request to accept, so it reads as absent too. AWS answers an accept
// of an attachment that isn't pending acceptance with IncorrectState, so Create then reads it, and takes an accepted
// one as an earlier accept. A request AWS doesn't have, or that was rejected or deleted, fails the deploy with AWS's
// error, and UCP keeps nothing. Nothing can change after the accept. Delete deletes the attachment, which the transit
// gateway's owner may do.
//
// The parent is the transit gateway. It has no busy state the handler waits for: AWS answered accepts and deletes
// with IncorrectState only for the attachment's own state, and runs that changed the transit gateway's options (a CIDR
// block) kept it available.
type AcceptedTransitGatewayVpcAttachment struct {
	api      TgwVpcAttachmentAPI
	accounts AccountAPI
}

// NewAcceptedTransitGatewayVpcAttachment returns the handler for accepted transit gateway VPC attachments. accounts
// gives the current account, so the handler reads only attachments to this account's transit gateways.
func NewAcceptedTransitGatewayVpcAttachment(api TgwVpcAttachmentAPI, accounts AccountAPI) *AcceptedTransitGatewayVpcAttachment {
	return &AcceptedTransitGatewayVpcAttachment{api: api, accounts: accounts}
}

// TypeName returns AWS::EC2::AcceptedTransitGatewayVpcAttachment.
func (h *AcceptedTransitGatewayVpcAttachment) TypeName() string {
	return acceptedTgwVpcType
}

// Options returns how UCP uses the handler.
func (h *AcceptedTransitGatewayVpcAttachment) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: tgwVisibility,
		CreateTimeout:    tgwTimeout,
		DeleteTimeout:    tgwTimeout,
	}
}

// Validate rejects a template AWS wouldn't take before UCP saves anything.
func (h *AcceptedTransitGatewayVpcAttachment) Validate(properties map[string]any) error {
	_, err := tgwAttachmentTemplate(acceptedTgwVpcType, properties)
	return err
}

// describe returns the attachment with the ID as AWS's list of the account's transit gateway attachments has it, which
// names the owner of the transit gateway and of the VPC. AWS answers an attachment it doesn't have with ErrNotFound.
func (h *AcceptedTransitGatewayVpcAttachment) describe(ctx context.Context, region string, id string) (*types.TransitGatewayAttachment, error) {
	if !tgwAttachmentID.MatchString(id) {
		return nil, awsapi.Invalid(acceptedTgwVpcType, "the identifier", tgwAttachmentWant)
	}
	// AWS can answer with an empty page and a NextToken, so the handler reads every page.
	pages := awsec2.NewDescribeTransitGatewayAttachmentsPaginator(h.api, &awsec2.DescribeTransitGatewayAttachmentsInput{TransitGatewayAttachmentIds: []string{id}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, awsapi.NotFound(err, tgwAttachmentNotFound)
		}
		for _, a := range page.TransitGatewayAttachments {
			if aws.ToString(a.TransitGatewayAttachmentId) == id && a.ResourceType == types.TransitGatewayAttachmentResourceTypeVpc {
				return &a, nil
			}
		}
	}
	return nil, native.ErrNotFound
}

// acceptsVpcAttachment reports whether the account accepts a: the transit gateway is the account's and the VPC
// another account's, and a is accepted.
func acceptsVpcAttachment(a *types.TransitGatewayAttachment, account string) bool {
	return aws.ToString(a.TransitGatewayOwnerId) == account && aws.ToString(a.ResourceOwnerId) != account && slices.Contains(tgwAccepted, a.State)
}

// accepted returns the attachment with the ID when the account accepts it and it is accepted, and ErrNotFound when it
// is pending acceptance, ended, of another account's transit gateway or of the account's own VPC, or AWS doesn't have
// it.
func (h *AcceptedTransitGatewayVpcAttachment) accepted(ctx context.Context, region string, id string) (*types.TransitGatewayAttachment, error) {
	a, err := h.describe(ctx, region, id)
	if err != nil {
		return nil, err
	}
	return h.acceptedBy(ctx, region, a)
}

// acceptedBy returns a when the account accepts it and it is accepted, and ErrNotFound otherwise.
func (h *AcceptedTransitGatewayVpcAttachment) acceptedBy(ctx context.Context, region string, a *types.TransitGatewayAttachment) (*types.TransitGatewayAttachment, error) {
	account, err := acceptingAccount(ctx, h.accounts, region)
	if err != nil {
		return nil, err
	}
	if !acceptsVpcAttachment(a, account) {
		return nil, native.ErrNotFound
	}
	return a, nil
}

// tgwVpcProperties returns the properties of an accepted attachment.
func tgwVpcProperties(a *types.TransitGatewayVpcAttachment) map[string]any {
	subnets := []any{}
	for _, s := range a.SubnetIds {
		subnets = append(subnets, s)
	}
	out := map[string]any{"TransitGatewayAttachmentId": aws.ToString(a.TransitGatewayAttachmentId), "SubnetIds": subnets}
	for name, value := range map[string]*string{"TransitGatewayId": a.TransitGatewayId, "VpcId": a.VpcId, "VpcOwnerId": a.VpcOwnerId} {
		if value != nil {
			out[name] = *value
		}
	}
	return out
}

// vpcAttachments returns the VPC attachments with the IDs, which AWS describes in full, from every page.
func (h *AcceptedTransitGatewayVpcAttachment) vpcAttachments(ctx context.Context, region string, ids []string) ([]types.TransitGatewayVpcAttachment, error) {
	out := []types.TransitGatewayVpcAttachment{}
	pages := awsec2.NewDescribeTransitGatewayVpcAttachmentsPaginator(h.api, &awsec2.DescribeTransitGatewayVpcAttachmentsInput{TransitGatewayAttachmentIds: ids})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, awsapi.NotFound(err, tgwAttachmentNotFound)
		}
		out = append(out, page.TransitGatewayVpcAttachments...)
	}
	return out, nil
}

// Read returns the acceptance's properties, or ErrNotFound when the attachment isn't accepted by this account.
func (h *AcceptedTransitGatewayVpcAttachment) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	if _, err := h.accepted(ctx, region, identifier); err != nil {
		return nil, err
	}
	attachments, err := h.vpcAttachments(ctx, region, []string{identifier})
	if err != nil {
		return nil, err
	}
	for _, a := range attachments {
		if aws.ToString(a.TransitGatewayAttachmentId) == identifier && slices.Contains(tgwAccepted, a.State) {
			return tgwVpcProperties(&a), nil
		}
	}
	return nil, native.ErrNotFound
}

// Create accepts the attachment.
func (h *AcceptedTransitGatewayVpcAttachment) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	id, err := tgwAttachmentTemplate(acceptedTgwVpcType, request.Properties)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", awsapi.Invalid(acceptedTgwVpcType, "TransitGatewayAttachmentId", "set")
	}
	_, err = h.api.AcceptTransitGatewayVpcAttachment(ctx, &awsec2.AcceptTransitGatewayVpcAttachmentInput{TransitGatewayAttachmentId: aws.String(id)}, inRegion(request.Region))
	if err == nil {
		return id, nil
	}
	if awsapi.HasCode(err, tgwAttachmentState) {
		// The attachment isn't pending acceptance anymore. An earlier attempt of this create, or someone else, may
		// have accepted it. A read tells which, and changes nothing, so it runs after a retried accept too.
		if _, readErr := h.accepted(ctx, request.Region, id); readErr == nil {
			return id, nil
		}
	}
	// An attachment AWS doesn't have, or one it can't accept, such as a rejected one, made nothing, so AWS's answer
	// stands. A call that may have reached AWS keeps the identifier, so UCP reads the attachment next time.
	return awsapi.CreateOutcome(id, err)
}

// Update changes nothing in AWS: every property but the identifier, which can't change, is read-only.
func (h *AcceptedTransitGatewayVpcAttachment) Update(ctx context.Context, request native.UpdateRequest) error {
	return h.Validate(request.Desired)
}

// Delete deletes the attachment, which ends it for both accounts.
func (h *AcceptedTransitGatewayVpcAttachment) Delete(ctx context.Context, region string, identifier string) error {
	if _, err := h.accepted(ctx, region, identifier); err != nil {
		// The read changed nothing, so an AWS 4xx such as an access denial is the request's fault, not unknown.
		return awsapi.RejectedRead(err)
	}
	_, err := h.api.DeleteTransitGatewayVpcAttachment(ctx, &awsec2.DeleteTransitGatewayVpcAttachmentInput{TransitGatewayAttachmentId: aws.String(identifier)}, inRegion(region))
	if awsapi.HasCode(err, tgwAttachmentState) && !awsapi.Retried(err) {
		// The attachment ended since the read, such as the requester deleting it.
		if _, readErr := h.accepted(ctx, region, identifier); errors.Is(readErr, native.ErrNotFound) {
			return readErr
		}
	}
	return awsapi.Rejected(awsapi.NotFound(err, tgwAttachmentNotFound))
}

// List returns every VPC attachment of another account the account accepted to its transit gateways in the region,
// and nobody has ended.
func (h *AcceptedTransitGatewayVpcAttachment) List(ctx context.Context, region string) ([]native.Resource, error) {
	account, err := acceptingAccount(ctx, h.accounts, region)
	if err != nil {
		return nil, err
	}
	out := []native.Resource{}
	pages := awsec2.NewDescribeTransitGatewayAttachmentsPaginator(h.api, &awsec2.DescribeTransitGatewayAttachmentsInput{Filters: []types.Filter{
		filter("resource-type", string(types.TransitGatewayAttachmentResourceTypeVpc)),
		filter("transit-gateway-owner-id", account),
		filter("state", tgwStates(tgwAccepted)...),
	}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		ids := []string{}
		for _, a := range page.TransitGatewayAttachments {
			if a.ResourceType == types.TransitGatewayAttachmentResourceTypeVpc && acceptsVpcAttachment(&a, account) {
				ids = append(ids, aws.ToString(a.TransitGatewayAttachmentId))
			}
		}
		if len(ids) == 0 {
			continue
		}
		attachments, err := h.vpcAttachments(ctx, region, ids)
		if err != nil {
			return nil, err
		}
		for _, a := range attachments {
			if slices.Contains(ids, aws.ToString(a.TransitGatewayAttachmentId)) && slices.Contains(tgwAccepted, a.State) {
				out = append(out, native.Resource{Identifier: aws.ToString(a.TransitGatewayAttachmentId), Properties: tgwVpcProperties(&a)})
			}
		}
	}
	return out, nil
}

// Progress reads the attachment. A create waits until it is available, and fails when AWS reports it failed. An update
// is done at once, because it changes nothing. A delete waits until AWS no longer describes it as accepted or
// deleting.
func (h *AcceptedTransitGatewayVpcAttachment) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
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
			Message: fmt.Sprintf("AWS failed the transit gateway VPC attachment %q: it is %s", identifier, a.State),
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

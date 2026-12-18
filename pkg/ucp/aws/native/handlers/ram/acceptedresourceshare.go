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
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsram "github.com/aws/aws-sdk-go-v2/service/ram"
	"github.com/aws/aws-sdk-go-v2/service/ram/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const acceptedShareType = "AWS::RAM::AcceptedResourceShare"

// ShareAPI is the part of the RAM client AcceptedResourceShare uses.
type ShareAPI interface {
	GetResourceShareInvitations(ctx context.Context, params *awsram.GetResourceShareInvitationsInput, optFns ...func(*awsram.Options)) (*awsram.GetResourceShareInvitationsOutput, error)
	AcceptResourceShareInvitation(ctx context.Context, params *awsram.AcceptResourceShareInvitationInput, optFns ...func(*awsram.Options)) (*awsram.AcceptResourceShareInvitationOutput, error)
	GetResourceShares(ctx context.Context, params *awsram.GetResourceSharesInput, optFns ...func(*awsram.Options)) (*awsram.GetResourceSharesOutput, error)
	DisassociateResourceShare(ctx context.Context, params *awsram.DisassociateResourceShareInput, optFns ...func(*awsram.Options)) (*awsram.DisassociateResourceShareOutput, error)
}

// AccountAPI is the part of the STS client AcceptedResourceShare uses, to learn the account that leaves a share.
type AccountAPI interface {
	GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

var (
	_ native.Handler   = (*AcceptedResourceShare)(nil)
	_ native.Validator = (*AcceptedResourceShare)(nil)

	// shareARN is the form of a resource share's ARN, with its Region as the first group. AWS answers an ARN whose
	// Region isn't the Region of the call, or that isn't an ARN, with MalformedArnException, and a share ID in uppercase
	// as a share it doesn't have, so the handler takes only the lowercase IDs AWS assigns, and one share has one
	// identifier.
	shareARN = regexp.MustCompile(`^arn:aws[a-z-]*:ram:([a-z0-9-]+):[0-9]{12}:resource-share/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

const (
	// shareNotFound is the code of a share that isn't shared with the account, or that AWS doesn't have.
	shareNotFound = "UnknownResourceException"

	// Codes of an accept of an invitation that isn't pending anymore, or that AWS doesn't have.
	invitationAccepted = "ResourceShareInvitationAlreadyAcceptedException"
	invitationRejected = "ResourceShareInvitationAlreadyRejectedException"
	invitationExpired  = "ResourceShareInvitationExpiredException"
	invitationNotFound = "ResourceShareInvitationArnNotFoundException"

	// shareNotPermitted is the code of a leave AWS refuses, such as of a share with a resource type an account can't
	// leave, and shareState of a call AWS can't make in the share's state, such as a share being deleted.
	shareNotPermitted = "OperationNotPermittedException"
	shareState        = "InvalidStateTransitionException"

	// shareVisibility is how long after an accept AWS may still not list the share for the account
	// (native.Options.CreateVisibility). AWS lists it once the account's association with the share is ASSOCIATED,
	// which took about a second in runs against real AWS. AWS doesn't document it, so this is a margin.
	shareVisibility = 30 * time.Second

	// shareTimeout is how long UCP waits for an accept, or a leave. AWS documents no time; runs took a second.
	shareTimeout = 5 * time.Minute
)

// AcceptedResourceShare serves AWS::RAM::AcceptedResourceShare: a resource share another account shared with this
// one, accepted. Its identifier, ResourceShareArn, is the ARN of the share, which the template gives. The template
// names the share, not its invitation, because AWS makes a new invitation each time the owner shares the share with the
// account again, and an invitation it doesn't accept expires. The resource is the acceptance: a share the account is a
// member of reads as present, so a deploy takes over one accepted before, such as by hand, and any other share reads as
// absent, so the first deploy accepts the share's pending invitation. A share with no pending invitation for the
// account, such as one AWS doesn't have, whose invitation was rejected or expired, or that the account left, fails the
// deploy, and UCP keeps nothing. Delete leaves the share, which AWS allows only for some resource types: when AWS
// refuses, the delete fails, and the share's owner must remove the account from the share, after which a delete removes
// only the record.
//
// There is no busy parent. AWS documents no error for a share or invitation that is busy, and accepts and leaves took
// effect within a second in runs against real AWS. InvalidStateTransitionException, which a leave can get, is for a share
// being deleted, which ends the share rather than holding it up.
type AcceptedResourceShare struct {
	api      ShareAPI
	accounts AccountAPI
}

// NewAcceptedResourceShare returns the handler for accepted resource shares. accounts gives the current account, the
// principal that leaves a share.
func NewAcceptedResourceShare(api ShareAPI, accounts AccountAPI) *AcceptedResourceShare {
	return &AcceptedResourceShare{api: api, accounts: accounts}
}

// TypeName returns AWS::RAM::AcceptedResourceShare.
func (h *AcceptedResourceShare) TypeName() string {
	return acceptedShareType
}

// Options returns how UCP uses the handler.
func (h *AcceptedResourceShare) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: shareVisibility,
		CreateTimeout:    shareTimeout,
		DeleteTimeout:    shareTimeout,
	}
}

// invalidShare is the failure of a template value the handler can't send. It names the property and what it must be,
// never the value.
func invalidShare(name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, acceptedShareType, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

const shareARNForm = "the ARN of a resource share, such as arn:aws:ram:us-west-2:111122223333:resource-share/01234567-89ab-cdef-0123-456789abcdef, in lowercase"

// Validate rejects a template AWS wouldn't take before UCP saves anything.
func (h *AcceptedResourceShare) Validate(properties map[string]any) error {
	_, err := shareTemplate(properties)
	return err
}

// shareTemplate returns the share ARN properties set, "" when they leave it out, or a client failure for a value AWS
// wouldn't take.
func shareTemplate(properties map[string]any) (string, error) {
	value, ok := properties["ResourceShareArn"]
	if !ok || value == nil {
		return "", nil
	}
	s, ok := value.(string)
	switch {
	case ok && s == "":
		return "", awsapi.Empty("ResourceShareArn", "the ARN of a resource share")
	case !ok || !shareARN.MatchString(s):
		return "", invalidShare("ResourceShareArn", shareARNForm)
	}
	return s, nil
}

// checkShare returns a client failure when arn isn't the ARN of a resource share in region, which AWS can't take.
func checkShare(region string, arn string) error {
	match := shareARN.FindStringSubmatch(arn)
	switch {
	case match == nil:
		return invalidShare("the identifier", shareARNForm)
	case match[1] != region:
		return invalidShare("ResourceShareArn", "the ARN of a resource share in the Region of the deployment, "+region)
	}
	return nil
}

// account returns the ID of the account the handler calls AWS as.
func (h *AcceptedResourceShare) account(ctx context.Context, region string) (string, error) {
	out, err := h.accounts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, stsInRegion(region))
	if err != nil {
		return "", err
	}
	if aws.ToString(out.Account) == "" {
		return "", errors.New("AWS STS returned no account for the caller")
	}
	return aws.ToString(out.Account), nil
}

// accepted returns the share with the ARN when the account is a member of it and it is active, and ErrNotFound when
// it isn't shared with the account, the account hasn't accepted it or left it, it is ending, or AWS doesn't have it.
// AWS lists a share another account owns for the account only once the account is a member of it.
func (h *AcceptedResourceShare) accepted(ctx context.Context, region string, arn string) (*types.ResourceShare, error) {
	if err := checkShare(region, arn); err != nil {
		return nil, err
	}
	out, err := h.api.GetResourceShares(ctx, &awsram.GetResourceSharesInput{
		ResourceOwner:     types.ResourceOwnerOtherAccounts,
		ResourceShareArns: []string{arn},
	}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, shareNotFound)
	}
	for _, s := range out.ResourceShares {
		if aws.ToString(s.ResourceShareArn) == arn && s.Status == types.ResourceShareStatusActive {
			return &s, nil
		}
	}
	return nil, native.ErrNotFound
}

// shareProperties returns the properties of an accepted share.
func shareProperties(s *types.ResourceShare) map[string]any {
	out := map[string]any{"ResourceShareArn": aws.ToString(s.ResourceShareArn)}
	if s.Name != nil {
		out["Name"] = *s.Name
	}
	if s.OwningAccountId != nil {
		out["OwningAccountId"] = *s.OwningAccountId
	}
	return out
}

// Read returns the acceptance's properties, or ErrNotFound when the account isn't a member of the share.
func (h *AcceptedResourceShare) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	s, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return shareProperties(s), nil
}

// invitation returns the pending invitation of the share for the account, or nil and the status of the latest
// invitation, or "" when AWS has none. AWS returns only the invitations the account received.
func (h *AcceptedResourceShare) invitation(ctx context.Context, region string, arn string) (*types.ResourceShareInvitation, types.ResourceShareInvitationStatus, error) {
	var latest *types.ResourceShareInvitation
	pages := awsram.NewGetResourceShareInvitationsPaginator(h.api, &awsram.GetResourceShareInvitationsInput{ResourceShareArns: []string{arn}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, "", err
		}
		for _, i := range page.ResourceShareInvitations {
			if aws.ToString(i.ResourceShareArn) != arn {
				continue
			}
			if i.Status == types.ResourceShareInvitationStatusPending {
				return &i, "", nil
			}
			if latest == nil || aws.ToTime(i.InvitationTimestamp).After(aws.ToTime(latest.InvitationTimestamp)) {
				latest = &i
			}
		}
	}
	if latest == nil {
		return nil, "", nil
	}
	return nil, latest.Status, nil
}

// Create accepts the share's pending invitation. With none, it sends nothing, and fails unless the account is a member
// of the share already, such as after an earlier attempt.
func (h *AcceptedResourceShare) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	arn, err := shareTemplate(request.Properties)
	if err != nil {
		return "", err
	}
	if arn == "" {
		return "", invalidShare("ResourceShareArn", "set")
	}
	if err := checkShare(request.Region, arn); err != nil {
		return "", err
	}
	pending, status, err := h.invitation(ctx, request.Region, arn)
	if err != nil {
		return "", awsapi.RejectedRead(err)
	}
	if pending == nil {
		if _, readErr := h.accepted(ctx, request.Region, arn); readErr == nil {
			return arn, nil
		} else if !errors.Is(readErr, native.ErrNotFound) {
			return "", awsapi.RejectedRead(readErr)
		}
		latest := "AWS has no invitation of the share for this account"
		if status != "" {
			latest = fmt.Sprintf("the share's latest invitation for this account is %s", status)
		}
		return "", &native.Failure{
			Message:     fmt.Sprintf("AWS has no pending invitation for the resource share %q, and %s. Ask the share's owner to share it with this account again.", arn, latest),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	input := &awsram.AcceptResourceShareInvitationInput{ResourceShareInvitationArn: pending.ResourceShareInvitationArn}
	if request.ClientToken != "" {
		input.ClientToken = aws.String(request.ClientToken)
	}
	_, err = h.api.AcceptResourceShareInvitation(ctx, input, inRegion(request.Region))
	if err == nil {
		return arn, nil
	}
	if awsapi.HasCode(err, invitationAccepted, invitationRejected, invitationExpired, invitationNotFound) && !awsapi.Retried(err) {
		// The invitation isn't pending anymore: the account accepted it since the read, such as in another attempt, or
		// it ended.
		if _, readErr := h.accepted(ctx, request.Region, arn); readErr == nil {
			return arn, nil
		}
	}
	// An invitation AWS can't accept made nothing, so AWS's answer stands. A call that may have reached AWS keeps the
	// identifier, so UCP reads the share next time.
	err = awsapi.Rejected(err)
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	return arn, err
}

// Update changes nothing: the share's ARN is the only property a template sets, and it is create-only.
func (h *AcceptedResourceShare) Update(ctx context.Context, request native.UpdateRequest) error {
	_, err := shareTemplate(request.Desired)
	return err
}

// Delete leaves the share. AWS refuses when the share has a resource type an account can't leave, or the account is
// a member through its organization, and only the share's owner can then remove the account.
func (h *AcceptedResourceShare) Delete(ctx context.Context, region string, identifier string) error {
	if _, err := h.accepted(ctx, region, identifier); err != nil {
		return err
	}
	account, err := h.account(ctx, region)
	if err != nil {
		return err
	}
	_, err = h.api.DisassociateResourceShare(ctx, &awsram.DisassociateResourceShareInput{
		ResourceShareArn: aws.String(identifier),
		Principals:       []string{account},
	}, inRegion(region))
	switch {
	case err == nil || awsapi.Retried(err):
	case awsapi.HasCode(err, shareNotPermitted):
		return &native.Failure{
			Message: fmt.Sprintf("AWS doesn't let this account leave the resource share %q, so the share's owner must remove this account "+
				"from the share. After that, a delete removes only the record: %s", identifier, err.Error()),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	case awsapi.HasCode(err, shareState):
		// The share ended since the read, such as the owner deleting it.
		if _, readErr := h.accepted(ctx, region, identifier); errors.Is(readErr, native.ErrNotFound) {
			return readErr
		}
	}
	return awsapi.Rejected(awsapi.NotFound(err, shareNotFound))
}

// List returns every share the account is a member of in the region.
func (h *AcceptedResourceShare) List(ctx context.Context, region string) ([]native.Resource, error) {
	out := []native.Resource{}
	pages := awsram.NewGetResourceSharesPaginator(h.api, &awsram.GetResourceSharesInput{ResourceOwner: types.ResourceOwnerOtherAccounts})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, s := range page.ResourceShares {
			if s.Status != types.ResourceShareStatusActive {
				continue
			}
			out = append(out, native.Resource{Identifier: aws.ToString(s.ResourceShareArn), Properties: shareProperties(&s)})
		}
	}
	return out, nil
}

// Progress reads the share. A create or an update is done once the account is a member of it, which AWS shows about a
// second after the accept. A delete waits until AWS no longer lists the share for the account.
func (h *AcceptedResourceShare) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	s, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: string(s.Status), Waiting: "left"}, nil
	}
	return native.Progress{Done: true, State: string(s.Status)}, nil
}

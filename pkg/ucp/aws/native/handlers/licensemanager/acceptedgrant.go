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

package licensemanager

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslicensemanager "github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/google/uuid"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const acceptedGrantType = "AWS::LicenseManager::AcceptedGrant"

// GrantAPI is the part of the License Manager client AcceptedGrant uses.
type GrantAPI interface {
	AcceptGrant(ctx context.Context, params *awslicensemanager.AcceptGrantInput, optFns ...func(*awslicensemanager.Options)) (*awslicensemanager.AcceptGrantOutput, error)
	CreateGrantVersion(ctx context.Context, params *awslicensemanager.CreateGrantVersionInput, optFns ...func(*awslicensemanager.Options)) (*awslicensemanager.CreateGrantVersionOutput, error)
	GetGrant(ctx context.Context, params *awslicensemanager.GetGrantInput, optFns ...func(*awslicensemanager.Options)) (*awslicensemanager.GetGrantOutput, error)
	ListReceivedGrants(ctx context.Context, params *awslicensemanager.ListReceivedGrantsInput, optFns ...func(*awslicensemanager.Options)) (*awslicensemanager.ListReceivedGrantsOutput, error)
	RejectGrant(ctx context.Context, params *awslicensemanager.RejectGrantInput, optFns ...func(*awslicensemanager.Options)) (*awslicensemanager.RejectGrantOutput, error)
}

// AccountAPI is the part of the STS client AcceptedGrant uses, to learn the account that accepts.
type AccountAPI interface {
	GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

var (
	_ native.Handler   = (*AcceptedGrant)(nil)
	_ native.Validator = (*AcceptedGrant)(nil)

	// grantARN is the form of a grant's ARN. AWS answers an ARN with uppercase letters, a Region, or another resource
	// type with InvalidParameterValueException, and one of another length as a grant it doesn't have, so the handler
	// takes only the form AWS assigns, and one grant has one identifier.
	grantARN = regexp.MustCompile(`^arn:aws[a-z-]*:license-manager::[0-9]{12}:grant:g-[0-9a-f]{32}$`)

	// granteeAccount is the form of a grantee that is an account, with the account's ID as the first group.
	granteeAccount = regexp.MustCompile(`^arn:aws[a-z-]*:iam::([0-9]{12}):root$`)
)

const (
	// grantInvalid is the code of a grant AWS doesn't have in the Region, and of a call AWS can't make in the grant's
	// status, such as accepting an accepted grant, rejecting a rejected one, or a version that changes nothing. The ARN
	// is checked before every call, so for a read it means AWS doesn't have the grant.
	grantInvalid = "ValidationException"

	// grantVisibility is how long after an accept AWS may still describe the grant as pending acceptance
	// (native.Options.CreateVisibility). Runs against real AWS described it as accepted at once, but AWS doesn't
	// document it, so this is a margin.
	grantVisibility = 30 * time.Second

	// grantTimeout is how long UCP waits for an accept, or a reject. AWS applies both in the call.
	grantTimeout = 5 * time.Minute
)

// grantAccepted are the statuses of a grant the grantee accepted and nobody ended. AcceptGrant makes a grant DISABLED,
// and the grantee activates it with a new version. The others are before the accept (PENDING_WORKFLOW,
// PENDING_ACCEPT), the end of the grant (REJECTED, DELETED, PENDING_DELETE, FAILED_WORKFLOW), or of a workflow AWS runs
// for the grantor (WORKFLOW_COMPLETED), which AWS doesn't document as an accepted grant.
var grantAccepted = []types.GrantStatus{types.GrantStatusActive, types.GrantStatusDisabled}

// AcceptedGrant serves AWS::LicenseManager::AcceptedGrant: a grant of a license another account gave this one,
// accepted and activated. Its identifier, GrantArn, is the ARN of the grant, which the template gives. The resource is
// the acceptance: a grant pending acceptance reads as absent, so the first deploy accepts it with AcceptGrant, and one
// accepted before, such as by hand, reads as present, so a deploy takes it over. A grant AWS doesn't have, or that was
// rejected or deleted, fails the deploy with AWS's error, and UCP keeps nothing. Status, ACTIVE or DISABLED, is the only
// property a deploy can change, with CreateGrantVersion. Delete rejects the grant with RejectGrant, which is how the
// grantee ends it.
//
// There is no busy parent. AWS documents no state in which a grant or its license holds up these calls, and the
// accept, each version, and the reject took effect in the call in runs against real AWS.
type AcceptedGrant struct {
	api      GrantAPI
	accounts AccountAPI
}

// NewAcceptedGrant returns the handler for accepted grants. accounts gives the current account, so the handler reads
// only grants this account is the grantee of.
func NewAcceptedGrant(api GrantAPI, accounts AccountAPI) *AcceptedGrant {
	return &AcceptedGrant{api: api, accounts: accounts}
}

// TypeName returns AWS::LicenseManager::AcceptedGrant.
func (h *AcceptedGrant) TypeName() string {
	return acceptedGrantType
}

// Options returns how UCP uses the handler.
func (h *AcceptedGrant) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: grantVisibility,
		CreateTimeout:    grantTimeout,
		DeleteTimeout:    grantTimeout,
	}
}

// invalidGrant is the failure of a template value the handler can't send. It names the property and what it must be,
// never the value.
func invalidGrant(name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, acceptedGrantType, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

const grantARNForm = "the ARN of a grant, such as arn:aws:license-manager::111122223333:grant:g-0123456789abcdef0123456789abcdef, in lowercase"

// Validate rejects a template AWS wouldn't take before UCP saves anything.
func (h *AcceptedGrant) Validate(properties map[string]any) error {
	_, err := grantTemplate(properties)
	return err
}

// grantSettings is what a template sets. status is ACTIVE when the template leaves it out.
type grantSettings struct {
	arn    string
	status types.GrantStatus
}

// grantTemplate returns what properties set, or a client failure for a value AWS wouldn't take.
func grantTemplate(properties map[string]any) (grantSettings, error) {
	out := grantSettings{status: types.GrantStatusActive}
	if value, ok := properties["GrantArn"]; ok && value != nil {
		s, ok := value.(string)
		switch {
		case ok && s == "":
			return out, awsapi.Empty("GrantArn", "the ARN of a grant")
		case !ok || !grantARN.MatchString(s):
			return out, invalidGrant("GrantArn", grantARNForm)
		}
		out.arn = s
	}
	if value, ok := properties["Status"]; ok && value != nil {
		s, ok := value.(string)
		switch {
		case ok && s == "":
			return out, awsapi.Empty("Status", "ACTIVE or DISABLED")
		case !ok || !slices.Contains(grantAccepted, types.GrantStatus(s)):
			return out, invalidGrant("Status", "ACTIVE or DISABLED")
		}
		out.status = types.GrantStatus(s)
	}
	return out, nil
}

// account returns the ID of the account the handler calls AWS as.
func (h *AcceptedGrant) account(ctx context.Context, region string) (string, error) {
	out, err := h.accounts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, stsInRegion(region))
	if err != nil {
		return "", err
	}
	if aws.ToString(out.Account) == "" {
		return "", errors.New("AWS STS returned no account for the caller")
	}
	return aws.ToString(out.Account), nil
}

// describe returns the grant with the ARN, as AWS describes it to the account. AWS answers a grant it doesn't have in
// the Region with ErrNotFound.
func (h *AcceptedGrant) describe(ctx context.Context, region string, arn string) (*types.Grant, error) {
	if !grantARN.MatchString(arn) {
		return nil, invalidGrant("the identifier", grantARNForm)
	}
	out, err := h.api.GetGrant(ctx, &awslicensemanager.GetGrantInput{GrantArn: aws.String(arn)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, grantInvalid)
	}
	if out.Grant == nil || aws.ToString(out.Grant.GrantArn) != arn {
		return nil, native.ErrNotFound
	}
	return out.Grant, nil
}

// acceptedBy reports whether account is the grantee of g, g's home is region, and the grantee accepted it.
func acceptedBy(g *types.Grant, region string, account string) bool {
	match := granteeAccount.FindStringSubmatch(aws.ToString(g.GranteePrincipalArn))
	return match != nil && match[1] == account && aws.ToString(g.HomeRegion) == region && slices.Contains(grantAccepted, g.GrantStatus)
}

// accepted returns the grant with the ARN when the account is its grantee and accepted it, and ErrNotFound when it is
// pending acceptance, ended, another account is its grantee, or AWS doesn't have it.
func (h *AcceptedGrant) accepted(ctx context.Context, region string, arn string) (*types.Grant, error) {
	g, err := h.describe(ctx, region, arn)
	if err != nil {
		return nil, err
	}
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	if !acceptedBy(g, region, account) {
		return nil, native.ErrNotFound
	}
	return g, nil
}

// grantProperties returns the properties of an accepted grant.
func grantProperties(g *types.Grant) map[string]any {
	out := map[string]any{
		"GrantArn": aws.ToString(g.GrantArn),
		"Status":   string(g.GrantStatus),
	}
	for name, value := range map[string]*string{"GrantName": g.GrantName, "LicenseArn": g.LicenseArn, "ParentArn": g.ParentArn} {
		if value != nil {
			out[name] = *value
		}
	}
	if len(g.GrantedOperations) > 0 {
		operations := []any{}
		for _, o := range g.GrantedOperations {
			operations = append(operations, string(o))
		}
		out["GrantedOperations"] = operations
	}
	return out
}

// Read returns the acceptance's properties, or ErrNotFound when the account didn't accept the grant.
func (h *AcceptedGrant) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	g, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return grantProperties(g), nil
}

// setStatus makes a version of the grant with status, sending token, or a new token when it is "". It leaves out the
// version the new one follows (SourceVersion), so AWS builds on the grant's latest version, as it does without it.
func (h *AcceptedGrant) setStatus(ctx context.Context, region string, arn string, status types.GrantStatus, token string) error {
	if token == "" {
		token = uuid.NewString()
	}
	_, err := h.api.CreateGrantVersion(ctx, &awslicensemanager.CreateGrantVersionInput{
		GrantArn:    aws.String(arn),
		ClientToken: aws.String(token),
		Status:      status,
	}, inRegion(region))
	return err
}

// Create accepts the grant, and makes a version with the template's status when it isn't DISABLED, the status an
// accepted grant has.
func (h *AcceptedGrant) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	settings, err := grantTemplate(request.Properties)
	if err != nil {
		return "", err
	}
	if settings.arn == "" {
		return "", invalidGrant("GrantArn", "set")
	}
	out, err := h.api.AcceptGrant(ctx, &awslicensemanager.AcceptGrantInput{GrantArn: aws.String(settings.arn)}, inRegion(request.Region))
	var status types.GrantStatus
	switch {
	case err == nil:
		status = out.Status
	case awsapi.HasCode(err, grantInvalid) && !awsapi.Retried(err):
		// The grant isn't pending acceptance: the account accepted it since UCP read it, such as in another attempt, or
		// it ended, or AWS doesn't have it.
		if g, readErr := h.accepted(ctx, request.Region, settings.arn); readErr == nil {
			status = g.GrantStatus
			break
		}
		fallthrough
	default:
		// A grant AWS doesn't have, or can't accept, made nothing, so AWS's answer stands. A call that may have reached
		// AWS keeps the identifier, so UCP reads the grant next time.
		err = awsapi.Rejected(err)
		var failure *native.Failure
		if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
			return "", err
		}
		return settings.arn, err
	}
	if status == settings.status {
		return settings.arn, nil
	}
	if err := h.setStatus(ctx, request.Region, settings.arn, settings.status, request.ClientToken); err != nil {
		return settings.arn, &native.Failure{
			Message:   fmt.Sprintf("AWS accepted the grant %q, but setting its Status to %s failed: %s. Deploy again to set it.", settings.arn, settings.status, err.Error()),
			Throttled: awsapi.Throttled(err),
			Outcome:   native.OutcomePartial,
		}
	}
	return settings.arn, nil
}

// Update sets the grant's status when the template's differs from AWS's. A template that leaves it out sets it to
// ACTIVE.
func (h *AcceptedGrant) Update(ctx context.Context, request native.UpdateRequest) error {
	settings, err := grantTemplate(request.Desired)
	if err != nil {
		return err
	}
	if request.Current["Status"] == string(settings.status) {
		return nil
	}
	err = h.setStatus(ctx, request.Region, request.Identifier, settings.status, request.Token)
	if awsapi.HasCode(err, grantInvalid) && !awsapi.Retried(err) {
		// AWS answers a version that changes nothing with this code too, such as when the grant got the status outside
		// Radius since UCP read it.
		if g, readErr := h.accepted(ctx, request.Region, request.Identifier); readErr == nil && g.GrantStatus == settings.status {
			return nil
		}
	}
	return awsapi.Rejected(err)
}

// Delete rejects the grant, which ends it for the account.
func (h *AcceptedGrant) Delete(ctx context.Context, region string, identifier string) error {
	if _, err := h.accepted(ctx, region, identifier); err != nil {
		return err
	}
	_, err := h.api.RejectGrant(ctx, &awslicensemanager.RejectGrantInput{GrantArn: aws.String(identifier)}, inRegion(region))
	if awsapi.HasCode(err, grantInvalid) && !awsapi.Retried(err) {
		// The grant ended since the read, such as the grantor deleting it.
		if _, readErr := h.accepted(ctx, region, identifier); errors.Is(readErr, native.ErrNotFound) {
			return readErr
		}
	}
	return awsapi.Rejected(err)
}

// List returns every grant the account accepted whose home is the region, and nobody has ended. AWS lists the grants
// the account received in every Region.
func (h *AcceptedGrant) List(ctx context.Context, region string) ([]native.Resource, error) {
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	out := []native.Resource{}
	input := &awslicensemanager.ListReceivedGrantsInput{}
	for {
		page, err := h.api.ListReceivedGrants(ctx, input, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, g := range page.Grants {
			if acceptedBy(&g, region, account) {
				out = append(out, native.Resource{Identifier: aws.ToString(g.GrantArn), Properties: grantProperties(&g)})
			}
		}
		if aws.ToString(page.NextToken) == "" {
			return out, nil
		}
		input.NextToken = page.NextToken
	}
}

// Progress reads the grant. A create or an update is done once the account accepted it, because AWS applies the
// accept and each version in the call. A delete waits until the grant no longer reads as accepted.
func (h *AcceptedGrant) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	g, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: string(g.GrantStatus), Waiting: string(types.GrantStatusRejected)}, nil
	}
	return native.Progress{Done: true, State: string(g.GrantStatus)}, nil
}

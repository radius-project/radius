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

const acceptedPeeringType = "AWS::EC2::AcceptedVPCPeeringConnection"

// PeeringAPI is the part of the EC2 client AcceptedVPCPeeringConnection uses.
type PeeringAPI interface {
	AcceptVpcPeeringConnection(ctx context.Context, params *awsec2.AcceptVpcPeeringConnectionInput, optFns ...func(*awsec2.Options)) (*awsec2.AcceptVpcPeeringConnectionOutput, error)
	DescribeVpcPeeringConnections(ctx context.Context, params *awsec2.DescribeVpcPeeringConnectionsInput, optFns ...func(*awsec2.Options)) (*awsec2.DescribeVpcPeeringConnectionsOutput, error)
	ModifyVpcPeeringConnectionOptions(ctx context.Context, params *awsec2.ModifyVpcPeeringConnectionOptionsInput, optFns ...func(*awsec2.Options)) (*awsec2.ModifyVpcPeeringConnectionOptionsOutput, error)
	DeleteVpcPeeringConnection(ctx context.Context, params *awsec2.DeleteVpcPeeringConnectionInput, optFns ...func(*awsec2.Options)) (*awsec2.DeleteVpcPeeringConnectionOutput, error)
}

// AccountAPI is the part of the STS client the acceptance handlers use, to learn the account that accepts.
type AccountAPI interface {
	GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

var (
	_ native.Handler   = (*AcceptedVPCPeeringConnection)(nil)
	_ native.Validator = (*AcceptedVPCPeeringConnection)(nil)

	stsInRegion = awsapi.InRegion[sts.Options]

	// peeringID is the form of a VPC peering connection ID. AWS takes any ID that starts with pcx- and answers one it
	// doesn't have as not found, and it reads an ID in uppercase as the same connection in lowercase, so the handler
	// takes only the lowercase IDs AWS assigns, and one connection has one identifier.
	peeringID = regexp.MustCompile(`^pcx-([0-9a-f]{8}|[0-9a-f]{17})$`)
)

const (
	// peeringNotFound is the code of a connection AWS doesn't have, peeringState of a call AWS can't make in the
	// connection's status, such as accepting a rejected one, and peeringNotPermitted of options set on a connection
	// that isn't active yet, or of a call by an account that isn't the accepter.
	peeringNotFound     = "InvalidVpcPeeringConnectionID.NotFound"
	peeringState        = "InvalidStateTransition"
	peeringNotPermitted = "OperationNotPermitted"

	// peeringVisibility is how long after an accept AWS may still describe the connection as pending acceptance
	// (native.Options.CreateVisibility). A run against real AWS described it as provisioning at once, but AWS doesn't
	// document it, so this is a margin.
	peeringVisibility = 30 * time.Second

	// peeringTimeout is how long UCP waits for a connection to become active, or deleted. AWS documents no time; runs
	// took seconds.
	peeringTimeout = 15 * time.Minute
)

// peeringAccepted are the statuses of a connection the accepter has accepted and nobody has ended. The others are
// before the accept (initiating-request, pending-acceptance), or the end of the connection (deleting, deleted,
// rejected, expired, failed).
var peeringAccepted = []types.VpcPeeringConnectionStateReasonCode{
	types.VpcPeeringConnectionStateReasonCodeProvisioning,
	types.VpcPeeringConnectionStateReasonCodeActive,
}

// AcceptedVPCPeeringConnection serves AWS::EC2::AcceptedVPCPeeringConnection: a VPC peering connection another VPC
// requested with a VPC of this account, accepted. Its identifier, VpcPeeringConnectionId, is the ID of the request,
// which the template gives. The resource is the acceptance: a connection pending acceptance reads as absent, so the
// first deploy accepts it, and one accepted before, such as by hand, reads as present, so a deploy takes it over.
// AcceptVpcPeeringConnection of a connection AWS already accepted changes nothing, as a run against real AWS showed. A
// request AWS doesn't have, or that was rejected, deleted, or has expired, fails the deploy with AWS's error, and UCP
// keeps nothing. The accepter's options are the only property a deploy can change. Delete deletes the connection,
// which the accepter may do.
type AcceptedVPCPeeringConnection struct {
	api      PeeringAPI
	accounts AccountAPI
}

// NewAcceptedVPCPeeringConnection returns the handler for accepted VPC peering connections. accounts gives the
// current account, so the handler reads only connections this account accepts.
func NewAcceptedVPCPeeringConnection(api PeeringAPI, accounts AccountAPI) *AcceptedVPCPeeringConnection {
	return &AcceptedVPCPeeringConnection{api: api, accounts: accounts}
}

// TypeName returns AWS::EC2::AcceptedVPCPeeringConnection.
func (h *AcceptedVPCPeeringConnection) TypeName() string {
	return acceptedPeeringType
}

// Options returns how UCP uses the handler.
func (h *AcceptedVPCPeeringConnection) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: peeringVisibility,
		CreateTimeout:    peeringTimeout,
		DeleteTimeout:    peeringTimeout,
	}
}

// Validate rejects a template AWS wouldn't take before UCP saves anything.
func (h *AcceptedVPCPeeringConnection) Validate(properties map[string]any) error {
	_, err := peeringTemplate(properties)
	return err
}

// peeringSettings is what a template sets. dns is nil when the template leaves the accepter's DNS option out.
type peeringSettings struct {
	id  string
	dns *bool
}

// peeringTemplate returns what properties set, or a client failure for a value AWS wouldn't take.
func peeringTemplate(properties map[string]any) (peeringSettings, error) {
	var out peeringSettings
	rule := awsapi.StringRule{Name: "VpcPeeringConnectionId", Want: "the ID of a VPC peering connection, such as pcx-0123456789abcdef0, in lowercase", Valid: peeringID.MatchString}
	if err := awsapi.CheckStrings(acceptedPeeringType, properties, rule); err != nil {
		return out, err
	}
	out.id = awsapi.String(properties, "VpcPeeringConnectionId")
	value, ok := properties["AccepterPeeringConnectionOptions"]
	if !ok || value == nil {
		return out, nil
	}
	options, ok := value.(map[string]any)
	if !ok {
		return out, awsapi.Invalid(acceptedPeeringType, "AccepterPeeringConnectionOptions", "an object")
	}
	for name, v := range options {
		if name != "AllowDnsResolutionFromRemoteVpc" {
			return out, awsapi.Invalid(acceptedPeeringType, "AccepterPeeringConnectionOptions", "an object with only AllowDnsResolutionFromRemoteVpc")
		}
		if v == nil {
			continue
		}
		b, ok := v.(bool)
		if !ok {
			return out, awsapi.Invalid(acceptedPeeringType, "AccepterPeeringConnectionOptions.AllowDnsResolutionFromRemoteVpc", "true or false")
		}
		out.dns = &b
	}
	return out, nil
}

// account returns the ID of the account the handler calls AWS as.
func (h *AcceptedVPCPeeringConnection) account(ctx context.Context, region string) (string, error) {
	return awsapi.CallerAccount(h.accounts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, stsInRegion(region)))
}

// describe returns the connection with the ID, as AWS describes it to the account. AWS answers a connection it doesn't
// have with ErrNotFound.
func (h *AcceptedVPCPeeringConnection) describe(ctx context.Context, region string, id string) (*types.VpcPeeringConnection, error) {
	if !peeringID.MatchString(id) {
		return nil, awsapi.Invalid(acceptedPeeringType, "the identifier", "the ID of a VPC peering connection, such as pcx-0123456789abcdef0, in lowercase")
	}
	// AWS can answer with an empty page and a NextToken, so the handler reads every page.
	pages := awsec2.NewDescribeVpcPeeringConnectionsPaginator(h.api, &awsec2.DescribeVpcPeeringConnectionsInput{VpcPeeringConnectionIds: []string{id}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, awsapi.NotFound(err, peeringNotFound)
		}
		for _, c := range page.VpcPeeringConnections {
			if aws.ToString(c.VpcPeeringConnectionId) == id {
				return &c, nil
			}
		}
	}
	return nil, native.ErrNotFound
}

// peeringStatus returns the status of the connection.
func peeringStatus(c *types.VpcPeeringConnection) types.VpcPeeringConnectionStateReasonCode {
	if c.Status == nil {
		return ""
	}
	return c.Status.Code
}

// accepted returns the connection with the ID when the account accepts it in the Region and it is accepted, and
// ErrNotFound when it is pending acceptance, ended, accepted by another account or in another Region, or AWS doesn't
// have it.
func (h *AcceptedVPCPeeringConnection) accepted(ctx context.Context, region string, id string) (*types.VpcPeeringConnection, error) {
	c, err := h.describe(ctx, region, id)
	if err != nil {
		return nil, err
	}
	return h.acceptedBy(ctx, region, c)
}

// acceptedBy returns c when the account accepts it and it is accepted, and ErrNotFound otherwise.
func (h *AcceptedVPCPeeringConnection) acceptedBy(ctx context.Context, region string, c *types.VpcPeeringConnection) (*types.VpcPeeringConnection, error) {
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	if !acceptsVPCPeering(c, account, region) {
		return nil, native.ErrNotFound
	}
	return c, nil
}

// acceptsVPCPeering reports whether the account accepts c with a VPC in region, and c is accepted. AWS describes a
// connection between Regions in both, so the Region tells this side's acceptance from the requester's view of it.
func acceptsVPCPeering(c *types.VpcPeeringConnection, account string, region string) bool {
	return c.AccepterVpcInfo != nil && aws.ToString(c.AccepterVpcInfo.OwnerId) == account && aws.ToString(c.AccepterVpcInfo.Region) == region &&
		slices.Contains(peeringAccepted, peeringStatus(c))
}

// vpcInfo returns the properties of one side of a connection.
func vpcInfo(info *types.VpcPeeringConnectionVpcInfo) map[string]any {
	out := map[string]any{}
	for name, value := range map[string]*string{"OwnerId": info.OwnerId, "VpcId": info.VpcId, "Region": info.Region, "CidrBlock": info.CidrBlock} {
		if value != nil {
			out[name] = *value
		}
	}
	return out
}

// peeringProperties returns the properties of an accepted connection.
func peeringProperties(c *types.VpcPeeringConnection) map[string]any {
	out := map[string]any{"VpcPeeringConnectionId": aws.ToString(c.VpcPeeringConnectionId)}
	if c.AccepterVpcInfo != nil {
		out["AccepterVpcInfo"] = vpcInfo(c.AccepterVpcInfo)
		if options := c.AccepterVpcInfo.PeeringOptions; options != nil {
			out["AccepterPeeringConnectionOptions"] = map[string]any{"AllowDnsResolutionFromRemoteVpc": aws.ToBool(options.AllowDnsResolutionFromRemoteVpc)}
		}
	}
	if c.RequesterVpcInfo != nil {
		out["RequesterVpcInfo"] = vpcInfo(c.RequesterVpcInfo)
	}
	return out
}

// Read returns the acceptance's properties, or ErrNotFound when the connection isn't accepted by this account.
func (h *AcceptedVPCPeeringConnection) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	c, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return peeringProperties(c), nil
}

// setOptions sets the accepter's DNS option of the connection to dns.
func (h *AcceptedVPCPeeringConnection) setOptions(ctx context.Context, region string, id string, dns bool) error {
	_, err := h.api.ModifyVpcPeeringConnectionOptions(ctx, &awsec2.ModifyVpcPeeringConnectionOptionsInput{
		VpcPeeringConnectionId:           aws.String(id),
		AccepterPeeringConnectionOptions: &types.PeeringConnectionOptionsRequest{AllowDnsResolutionFromRemoteVpc: aws.Bool(dns)},
	}, inRegion(region))
	return err
}

// Create accepts the connection, and sets the accepter's options the template sets. AWS takes the options while the
// connection is provisioning, as a run against real AWS showed.
func (h *AcceptedVPCPeeringConnection) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	settings, err := peeringTemplate(request.Properties)
	if err != nil {
		return "", err
	}
	if settings.id == "" {
		return "", awsapi.Invalid(acceptedPeeringType, "VpcPeeringConnectionId", "set")
	}
	if _, err := h.api.AcceptVpcPeeringConnection(ctx, &awsec2.AcceptVpcPeeringConnectionInput{VpcPeeringConnectionId: aws.String(settings.id)}, inRegion(request.Region)); err != nil {
		// A connection AWS doesn't have, or one it can't accept, such as a rejected one, made nothing, so AWS's answer
		// stands. A call that may have reached AWS keeps the identifier, so UCP reads the connection next time.
		err = awsapi.Rejected(err)
		var failure *native.Failure
		if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
			return "", err
		}
		return settings.id, err
	}
	if settings.dns == nil {
		return settings.id, nil
	}
	if err := h.setOptions(ctx, request.Region, settings.id, *settings.dns); err != nil {
		return settings.id, &native.Failure{
			Message:   fmt.Sprintf("AWS accepted the VPC peering connection %q, but setting AccepterPeeringConnectionOptions failed: %s. Deploy again to set them.", settings.id, err.Error()),
			Throttled: awsapi.Throttled(err),
			Outcome:   native.OutcomePartial,
		}
	}
	return settings.id, nil
}

// Update sets the accepter's DNS option when the template's differs from AWS's. A template that leaves it out sets it
// back to false, AWS's default.
func (h *AcceptedVPCPeeringConnection) Update(ctx context.Context, request native.UpdateRequest) error {
	settings, err := peeringTemplate(request.Desired)
	if err != nil {
		return err
	}
	current, _ := request.Current["AccepterPeeringConnectionOptions"].(map[string]any)
	if dns, ok := current["AllowDnsResolutionFromRemoteVpc"].(bool); ok && dns == aws.ToBool(settings.dns) {
		return nil
	}
	return awsapi.Rejected(awsapi.NotFound(h.setOptions(ctx, request.Region, request.Identifier, aws.ToBool(settings.dns)), peeringNotFound))
}

// Delete deletes the connection, which ends it for both accounts.
func (h *AcceptedVPCPeeringConnection) Delete(ctx context.Context, region string, identifier string) error {
	if _, err := h.accepted(ctx, region, identifier); err != nil {
		// The read changed nothing, so an AWS 4xx such as an access denial is the request's fault, not unknown.
		return awsapi.RejectedRead(err)
	}
	_, err := h.api.DeleteVpcPeeringConnection(ctx, &awsec2.DeleteVpcPeeringConnectionInput{VpcPeeringConnectionId: aws.String(identifier)}, inRegion(region))
	if awsapi.HasCode(err, peeringState) && !awsapi.Retried(err) {
		// The connection ended since the read, such as the requester deleting it.
		if _, readErr := h.accepted(ctx, region, identifier); errors.Is(readErr, native.ErrNotFound) {
			return readErr
		}
	}
	return awsapi.Rejected(awsapi.NotFound(err, peeringNotFound))
}

// List returns every connection the account accepted in the region, and nobody has ended.
func (h *AcceptedVPCPeeringConnection) List(ctx context.Context, region string) ([]native.Resource, error) {
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	statuses := []string{}
	for _, s := range peeringAccepted {
		statuses = append(statuses, string(s))
	}
	out := []native.Resource{}
	pages := awsec2.NewDescribeVpcPeeringConnectionsPaginator(h.api, &awsec2.DescribeVpcPeeringConnectionsInput{Filters: []types.Filter{
		filter("accepter-vpc-info.owner-id", account),
		filter("status-code", statuses...),
	}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, c := range page.VpcPeeringConnections {
			if !acceptsVPCPeering(&c, account, region) {
				continue
			}
			out = append(out, native.Resource{Identifier: aws.ToString(c.VpcPeeringConnectionId), Properties: peeringProperties(&c)})
		}
	}
	return out, nil
}

// Progress reads the connection. A create waits until it is active, and fails when AWS reports it failed. An update
// is done at once, because AWS applies options in the call. A delete waits until AWS no longer describes it as
// accepted or deleting.
func (h *AcceptedVPCPeeringConnection) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	if op == native.OperationDelete {
		c, err := h.describe(ctx, region, identifier)
		if err != nil {
			return native.Progress{}, err
		}
		status := peeringStatus(c)
		if status != types.VpcPeeringConnectionStateReasonCodeDeleting && !slices.Contains(peeringAccepted, status) {
			return native.Progress{}, native.ErrNotFound
		}
		return native.Progress{State: string(status), Waiting: string(types.VpcPeeringConnectionStateReasonCodeDeleted)}, nil
	}
	c, err := h.describe(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationCreate && peeringStatus(c) == types.VpcPeeringConnectionStateReasonCodeFailed {
		return native.Progress{Done: true, State: string(types.VpcPeeringConnectionStateReasonCodeFailed), Failure: &native.Failure{
			Message: fmt.Sprintf("AWS failed the VPC peering connection %q: %s", identifier, aws.ToString(c.Status.Message)),
			Outcome: native.OutcomeApplied,
		}}, nil
	}
	if c, err = h.acceptedBy(ctx, region, c); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationUpdate {
		return native.Progress{Done: true, State: string(peeringStatus(c))}, nil
	}
	return awsapi.States{Done: []string{string(types.VpcPeeringConnectionStateReasonCodeActive)}}.Progress(string(peeringStatus(c))), nil
}

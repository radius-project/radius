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
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const acceptedEndpointConnType = "AWS::EC2::AcceptedVPCEndpointConnection"

// EndpointConnectionAPI is the part of the EC2 client AcceptedVPCEndpointConnection uses.
type EndpointConnectionAPI interface {
	AcceptVpcEndpointConnections(ctx context.Context, params *awsec2.AcceptVpcEndpointConnectionsInput, optFns ...func(*awsec2.Options)) (*awsec2.AcceptVpcEndpointConnectionsOutput, error)
	DescribeVpcEndpointConnections(ctx context.Context, params *awsec2.DescribeVpcEndpointConnectionsInput, optFns ...func(*awsec2.Options)) (*awsec2.DescribeVpcEndpointConnectionsOutput, error)
	RejectVpcEndpointConnections(ctx context.Context, params *awsec2.RejectVpcEndpointConnectionsInput, optFns ...func(*awsec2.Options)) (*awsec2.RejectVpcEndpointConnectionsOutput, error)
}

var (
	_ native.Handler           = (*AcceptedVPCEndpointConnection)(nil)
	_ native.Validator         = (*AcceptedVPCEndpointConnection)(nil)
	_ native.IdentifierEncoder = (*AcceptedVPCEndpointConnection)(nil)

	// endpointServiceID and endpointID are the forms of an endpoint service ID and a VPC endpoint ID. AWS answers an ID
	// with an uppercase letter as malformed, and any other lowercase one after the prefix as one it doesn't have, so
	// the handler takes the lengths AWS assigns, and one connection has one identifier.
	endpointServiceID = regexp.MustCompile(`^vpce-svc-([0-9a-f]{8}|[0-9a-f]{17})$`)
	endpointID        = regexp.MustCompile(`^vpce-([0-9a-f]{8}|[0-9a-f]{17})$`)
)

const (
	// endpointServiceNotFound is the code of a service AWS doesn't have, or that isn't the account's, and
	// endpointNotFound the code AWS reports for an endpoint it doesn't have, or that no longer connects to the service,
	// such as one deleted.
	endpointServiceNotFound = "InvalidVpcEndpointServiceId.NotFound"
	endpointNotFound        = "InvalidVpcEndpoint.NotFound"

	// endpointBusy is the code, and endpointBusyMessage part of the message, AWS reports for an accept of an endpoint
	// still busy with a reject, for about a minute and a half after it in runs against real AWS.
	endpointBusy        = "InvalidParameter"
	endpointBusyMessage = "idempotent operation"

	// endpointVisibility is how long after an accept AWS may still describe the connection as pending acceptance
	// (native.Options.CreateVisibility). Runs against real AWS described it as pending at once, but AWS doesn't
	// document it, so this is a margin.
	endpointVisibility = 30 * time.Second

	// endpointTimeout is how long UCP waits for a connection to become available, or rejected, and endpointReady how
	// long it waits for a busy endpoint to take an accept. AWS documents neither; runs took under a minute to become
	// available, and an endpoint was busy for about 85 seconds after a reject.
	endpointTimeout = 10 * time.Minute
	endpointReady   = 5 * time.Minute
)

// endpointAccepted are the states of a connection the service owner has accepted and nobody has ended, and
// endpointDone those of one AWS finished, as AWS names them. The others are before the accept (pendingAcceptance), or the end of the
// connection (rejected, deleting, deleted, failed, expired). AWS names the states in camel case, and the SDK in
// Pascal case, so the handler compares them ignoring case.
var (
	endpointAccepted = []types.State{types.StatePending, types.StateAvailable, types.StatePartial}
	endpointDone     = []string{"available", "partial"}

	// endpointEnded are the states of a connection whose endpoint the requester is deleting or deleted, which no accept
	// brings back.
	endpointEnded = []types.State{types.StateDeleting, types.StateDeleted}
)

// endpointIs reports whether state is one of states, ignoring case.
func endpointIs(state types.State, states ...types.State) bool {
	return slices.ContainsFunc(states, func(s types.State) bool { return strings.EqualFold(string(s), string(state)) })
}

// AcceptedVPCEndpointConnection serves AWS::EC2::AcceptedVPCEndpointConnection: a connection a VPC endpoint requested
// with an endpoint service of this account that requires acceptance, accepted. An endpoint of the same account
// requests one too. Its identifier is ServiceId and VpcEndpointId joined with "|", which the template gives. The
// resource is the acceptance: a connection pending acceptance reads as absent, so the first deploy accepts it, and one
// accepted before, such as by hand, reads as present, so a deploy takes it over. AWS describes only the connections of
// the account's services, so the account is always the one that accepts. AcceptVpcEndpointConnections of a connection
// AWS already accepted changes nothing, as a run against real AWS showed. A service or endpoint AWS doesn't have,
// including one the requester deleted, fails the deploy with AWS's error, and UCP keeps nothing. AWS answers an accept
// of an endpoint the requester is deleting with success, so Create reads the connection first, and fails the deploy
// for one the requester is deleting. An endpoint whose deletion starts between the read and the accept still slips
// through: the deploy then fails once AWS no longer has it, and UCP keeps the record until a delete. Nothing can change
// after the accept. Delete rejects the connection, which is how the service owner ends it. AWS accepts a rejected
// connection again, so a deploy after a delete accepts it again.
//
// The parent is the VPC endpoint. AWS keeps it busy for about a minute and a half after a reject, and answers an
// accept then with InvalidParameter, so Create returns native.NotReady and UCP sends the accept again once the endpoint
// is free. The service has no busy state: AWS makes it available at once, and doesn't delete one with connections.
type AcceptedVPCEndpointConnection struct {
	api EndpointConnectionAPI
}

// NewAcceptedVPCEndpointConnection returns the handler for accepted VPC endpoint connections.
func NewAcceptedVPCEndpointConnection(api EndpointConnectionAPI) *AcceptedVPCEndpointConnection {
	return &AcceptedVPCEndpointConnection{api: api}
}

// TypeName returns AWS::EC2::AcceptedVPCEndpointConnection.
func (h *AcceptedVPCEndpointConnection) TypeName() string {
	return acceptedEndpointConnType
}

// Options returns how UCP uses the handler.
func (h *AcceptedVPCEndpointConnection) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: endpointVisibility,
		CreateTimeout:    endpointTimeout,
		DeleteTimeout:    endpointTimeout,
		ReadyTimeout:     endpointReady,
	}
}

// endpointChecks are the rules of the template's values, so UCP rejects one AWS wouldn't take, such as "", before any
// AWS call.
var endpointChecks = []awsapi.StringRule{
	{Name: "ServiceId", Want: "the ID of an endpoint service, such as vpce-svc-0123456789abcdef0, in lowercase", Valid: endpointServiceID.MatchString},
	{Name: "VpcEndpointId", Want: "the ID of a VPC endpoint, such as vpce-0123456789abcdef0, in lowercase", Valid: endpointID.MatchString},
}

// Identifier checks the template's values, so UCP rejects one AWS wouldn't take before any AWS call, and returns
// ServiceId and VpcEndpointId joined with "|", or "" when the template leaves either out.
func (h *AcceptedVPCEndpointConnection) Identifier(properties map[string]any) (string, error) {
	if err := awsapi.CheckStrings(acceptedEndpointConnType, properties, endpointChecks...); err != nil {
		return "", err
	}
	service, endpoint := awsapi.String(properties, "ServiceId"), awsapi.String(properties, "VpcEndpointId")
	if service == "" || endpoint == "" {
		return "", nil
	}
	return service + "|" + endpoint, nil
}

// Validate rejects a template AWS wouldn't take before UCP saves anything.
func (h *AcceptedVPCEndpointConnection) Validate(properties map[string]any) error {
	_, err := h.Identifier(properties)
	return err
}

// split returns the service and the endpoint of an identifier.
func (h *AcceptedVPCEndpointConnection) split(identifier string) (string, string, error) {
	service, endpoint, _ := strings.Cut(identifier, "|")
	if checked, err := h.Identifier(map[string]any{"ServiceId": service, "VpcEndpointId": endpoint}); err != nil || checked != identifier {
		return "", "", awsapi.Invalid(acceptedEndpointConnType, "the identifier", "ServiceId|VpcEndpointId")
	}
	return service, endpoint, nil
}

// describe returns the connection of the endpoint to the service, or ErrNotFound when AWS doesn't describe one, such as
// for a service or endpoint it doesn't have, or a service of another account.
func (h *AcceptedVPCEndpointConnection) describe(ctx context.Context, region string, identifier string) (*types.VpcEndpointConnection, error) {
	service, endpoint, err := h.split(identifier)
	if err != nil {
		return nil, err
	}
	// AWS can answer with an empty page and a NextToken, so the handler reads every page.
	pages := awsec2.NewDescribeVpcEndpointConnectionsPaginator(h.api, &awsec2.DescribeVpcEndpointConnectionsInput{Filters: []types.Filter{
		filter("service-id", service),
		filter("vpc-endpoint-id", endpoint),
	}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, c := range page.VpcEndpointConnections {
			if aws.ToString(c.ServiceId) == service && aws.ToString(c.VpcEndpointId) == endpoint {
				return &c, nil
			}
		}
	}
	return nil, native.ErrNotFound
}

// accepted returns the connection when it is accepted, and ErrNotFound when it is pending acceptance, ended, or AWS
// doesn't have it.
func (h *AcceptedVPCEndpointConnection) accepted(ctx context.Context, region string, identifier string) (*types.VpcEndpointConnection, error) {
	c, err := h.describe(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	if !endpointIs(c.VpcEndpointState, endpointAccepted...) {
		return nil, native.ErrNotFound
	}
	return c, nil
}

// endpointConnProperties returns the properties of an accepted connection.
func endpointConnProperties(c *types.VpcEndpointConnection) map[string]any {
	out := map[string]any{}
	for name, value := range map[string]*string{
		"ServiceId":               c.ServiceId,
		"VpcEndpointId":           c.VpcEndpointId,
		"VpcEndpointOwner":        c.VpcEndpointOwner,
		"VpcEndpointConnectionId": c.VpcEndpointConnectionId,
	} {
		if value != nil {
			out[name] = *value
		}
	}
	return out
}

// Read returns the acceptance's properties, or ErrNotFound when the connection isn't accepted.
func (h *AcceptedVPCEndpointConnection) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	c, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return endpointConnProperties(c), nil
}

// endpointUnsuccessful returns the error AWS reported for the endpoint in a 200 response, as an AWS API error with
// AWS's code, or nil when it reported none. AWS reports such an error for each endpoint of the call it didn't change.
func endpointUnsuccessful(items []types.UnsuccessfulItem) error {
	for _, item := range items {
		if item.Error != nil {
			return &smithy.GenericAPIError{Code: aws.ToString(item.Error.Code), Message: aws.ToString(item.Error.Message), Fault: smithy.FaultClient}
		}
	}
	return nil
}

// Create accepts the connection.
func (h *AcceptedVPCEndpointConnection) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier, err := h.Identifier(request.Properties)
	if err != nil {
		return "", err
	}
	if identifier == "" {
		return "", awsapi.Invalid(acceptedEndpointConnType, "ServiceId and VpcEndpointId", "set")
	}
	// AWS answers an accept of a connection the requester is deleting with success and changes nothing, so the handler
	// reads the connection first, and fails the deploy before UCP keeps anything. A connection AWS doesn't describe
	// goes to the accept, whose error says why.
	c, err := h.describe(ctx, request.Region, identifier)
	switch {
	case err == nil && endpointIs(c.VpcEndpointState, endpointEnded...):
		return "", &native.Failure{
			Message:     fmt.Sprintf("the requester of the connection of %q to %q is deleting the VPC endpoint (AWS reports it %s), so it can't be accepted", aws.ToString(c.VpcEndpointId), aws.ToString(c.ServiceId), c.VpcEndpointState),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	case err != nil && !errors.Is(err, native.ErrNotFound):
		// The read changed nothing, so an AWS 4xx such as an access denial is the request's fault, not unknown.
		return "", awsapi.RejectedRead(err)
	}
	service, endpoint, _ := strings.Cut(identifier, "|")
	out, err := h.api.AcceptVpcEndpointConnections(ctx, &awsec2.AcceptVpcEndpointConnectionsInput{
		ServiceId:      aws.String(service),
		VpcEndpointIds: []string{endpoint},
	}, inRegion(request.Region))
	if err != nil {
		// A service AWS doesn't have made nothing, so AWS's answer stands. A call that may have reached AWS keeps the
		// identifier, so UCP reads the connection next time.
		return awsapi.CreateOutcome(identifier, err)
	}
	err = endpointUnsuccessful(out.Unsuccessful)
	switch {
	case err == nil:
		return identifier, nil
	case awsapi.HasCode(err, endpointBusy) && strings.Contains(err.Error(), endpointBusyMessage):
		return "", &native.NotReady{Reason: fmt.Sprintf("the VPC endpoint %q is busy with an earlier change of its connection", endpoint)}
	}
	return "", awsapi.Unapplied(fmt.Sprintf("AWS didn't accept the connection of %q to %q: %s", endpoint, service, err.Error()), err)
}

// Update changes nothing in AWS: every property but the identifier, which can't change, is read-only.
func (h *AcceptedVPCEndpointConnection) Update(ctx context.Context, request native.UpdateRequest) error {
	return h.Validate(request.Desired)
}

// Delete rejects the connection, which ends it for the endpoint.
func (h *AcceptedVPCEndpointConnection) Delete(ctx context.Context, region string, identifier string) error {
	c, err := h.accepted(ctx, region, identifier)
	if err != nil {
		// The read changed nothing, so an AWS 4xx such as an access denial is the request's fault, not unknown.
		return awsapi.RejectedRead(err)
	}
	out, err := h.api.RejectVpcEndpointConnections(ctx, &awsec2.RejectVpcEndpointConnectionsInput{
		ServiceId:      c.ServiceId,
		VpcEndpointIds: []string{aws.ToString(c.VpcEndpointId)},
	}, inRegion(region))
	if err != nil {
		return awsapi.Rejected(awsapi.NotFound(err, endpointServiceNotFound))
	}
	err = endpointUnsuccessful(out.Unsuccessful)
	switch {
	case err == nil:
		return nil
	case awsapi.HasCode(err, endpointNotFound):
		// The requester deleted the endpoint since the read.
		return awsapi.NotFound(err, endpointNotFound)
	}
	return awsapi.Unapplied(fmt.Sprintf("AWS didn't reject the connection of %q to %q: %s", aws.ToString(c.VpcEndpointId), aws.ToString(c.ServiceId), err.Error()), err)
}

// List returns every connection to the account's services in the region that the account accepted, and nobody has
// ended.
func (h *AcceptedVPCEndpointConnection) List(ctx context.Context, region string) ([]native.Resource, error) {
	states := []string{}
	for _, s := range endpointAccepted {
		// AWS's filter takes the states as AWS names them, in camel case.
		states = append(states, strings.ToLower(string(s)))
	}
	out := []native.Resource{}
	pages := awsec2.NewDescribeVpcEndpointConnectionsPaginator(h.api, &awsec2.DescribeVpcEndpointConnectionsInput{Filters: []types.Filter{
		filter("vpc-endpoint-state", states...),
	}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, c := range page.VpcEndpointConnections {
			if !endpointIs(c.VpcEndpointState, endpointAccepted...) {
				continue
			}
			out = append(out, native.Resource{Identifier: aws.ToString(c.ServiceId) + "|" + aws.ToString(c.VpcEndpointId), Properties: endpointConnProperties(&c)})
		}
	}
	return out, nil
}

// Progress reads the connection. A create waits until it is available, and fails when AWS reports it failed. An update
// is done at once, because it changes nothing. A delete waits until AWS no longer describes it as accepted.
func (h *AcceptedVPCEndpointConnection) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	c, err := h.describe(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	state := c.VpcEndpointState
	if op == native.OperationCreate && endpointIs(state, types.StateFailed) {
		return native.Progress{Done: true, State: string(state), Failure: &native.Failure{
			Message: fmt.Sprintf("AWS failed the connection of the VPC endpoint %q to %q", aws.ToString(c.VpcEndpointId), aws.ToString(c.ServiceId)),
			Outcome: native.OutcomeApplied,
		}}, nil
	}
	if !endpointIs(state, endpointAccepted...) {
		return native.Progress{}, native.ErrNotFound
	}
	switch op {
	case native.OperationDelete:
		return native.Progress{State: string(state), Waiting: "rejected"}, nil
	case native.OperationUpdate:
		return native.Progress{Done: true, State: string(state)}, nil
	}
	return awsapi.States{Done: endpointDone}.Progress(string(state)), nil
}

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

package opensearch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/opensearch"
	"github.com/aws/aws-sdk-go-v2/service/opensearch/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const acceptedInboundType = "AWS::OpenSearchService::AcceptedInboundConnection"

// InboundConnectionAPI is the part of the Amazon OpenSearch Service client AcceptedInboundConnection uses.
type InboundConnectionAPI interface {
	AcceptInboundConnection(ctx context.Context, params *opensearch.AcceptInboundConnectionInput, optFns ...func(*opensearch.Options)) (*opensearch.AcceptInboundConnectionOutput, error)
	DescribeInboundConnections(ctx context.Context, params *opensearch.DescribeInboundConnectionsInput, optFns ...func(*opensearch.Options)) (*opensearch.DescribeInboundConnectionsOutput, error)
	DeleteInboundConnection(ctx context.Context, params *opensearch.DeleteInboundConnectionInput, optFns ...func(*opensearch.Options)) (*opensearch.DeleteInboundConnectionOutput, error)
}

var (
	_ native.Handler   = (*AcceptedInboundConnection)(nil)
	_ native.Validator = (*AcceptedInboundConnection)(nil)
)

const (
	// inboundNotFound is the code of a connection AWS doesn't have, or whose destination domain isn't the caller's, and
	// inboundRefused of a call AWS can't make in the connection's status, such as accepting a deleted one or deleting
	// one that is provisioning, as live runs showed.
	inboundNotFound = "ResourceNotFoundException"
	inboundRefused  = "ValidationException"

	// inboundIDFilter is the DescribeInboundConnections filter of a connection's ID. The API reference doesn't name the
	// filters; a live run listed only the connection with the ID, and none for an ID AWS doesn't have.
	inboundIDFilter = "connection-id"

	// inboundVisibility is how long after an accept AWS may still describe the connection as pending acceptance
	// (native.Options.CreateVisibility). Live runs described it as APPROVED at once, but AWS doesn't document it, so
	// this is a margin.
	inboundVisibility = 30 * time.Second

	// inboundTimeout is how long UCP waits for a connection to become active, or deleted. AWS documents no time; live
	// runs took seconds.
	inboundTimeout = 15 * time.Minute
)

// inboundAccepted are the statuses of a connection the destination domain's owner accepted and nobody has ended. The
// others are before the accept (PENDING_ACCEPTANCE), or the end of the connection (REJECTING, REJECTED, DELETING,
// DELETED).
var inboundAccepted = []types.InboundConnectionStatusCode{
	types.InboundConnectionStatusCodeApproved,
	types.InboundConnectionStatusCodeProvisioning,
	types.InboundConnectionStatusCodeActive,
}

// AcceptedInboundConnection serves AWS::OpenSearchService::AcceptedInboundConnection: a cross-cluster connection a
// source domain requested to a destination domain of this account, accepted. Its identifier, ConnectionId, is the ID
// of the request, which the template gives. The resource is the acceptance: a connection pending acceptance reads as
// absent, so the first deploy accepts it, and one accepted before, such as by hand, reads as present, so a deploy
// takes it over. AcceptInboundConnection of a connection AWS already made active changes nothing, as a live run showed.
// A request AWS doesn't have, or that was rejected or deleted, fails the deploy with AWS's error, and UCP keeps nothing. Every property but ConnectionId is what AWS reports, so a deploy changes nothing. Delete deletes
// the connection, which the destination domain's owner may do.
//
// It has no busy parent. Live runs accepted and deleted connections while the destination domain was processing a
// change of its configuration, both a dynamic EBS change and a blue/green deployment. AWS can't delete a connection
// that is APPROVED or PROVISIONING, which lasts seconds after the accept, so a delete of one gets 409 (native.NotReady
// without Options.ReadyTimeout) and sends nothing.
type AcceptedInboundConnection struct {
	api      InboundConnectionAPI
	accounts ConnectionAccountAPI
}

// NewAcceptedInboundConnection returns the handler for accepted OpenSearch Service inbound connections. accounts gives
// the current account, so the handler reads only connections to a domain of this account.
func NewAcceptedInboundConnection(api InboundConnectionAPI, accounts ConnectionAccountAPI) *AcceptedInboundConnection {
	return &AcceptedInboundConnection{api: api, accounts: accounts}
}

// TypeName returns AWS::OpenSearchService::AcceptedInboundConnection.
func (h *AcceptedInboundConnection) TypeName() string {
	return acceptedInboundType
}

// Options returns how UCP uses the handler.
func (h *AcceptedInboundConnection) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: inboundVisibility,
		CreateTimeout:    inboundTimeout,
		DeleteTimeout:    inboundTimeout,
	}
}

// inboundIDWant is what an identifier must be, for the failure of one AWS wouldn't take.
const inboundIDWant = "the ID of an OpenSearch Service inbound connection: 10 to 256 lowercase letters, digits, and hyphens, starting with a letter"

// checkInboundID returns a client failure for an identifier that isn't a connection ID, so it is never sent.
func checkInboundID(id string) error {
	if len(id) < 10 || len(id) > 256 || !connectionIDPattern.MatchString(id) {
		return invalid(acceptedInboundType, "ConnectionId must be %s", inboundIDWant)
	}
	return nil
}

// Validate rejects a template AWS wouldn't take before UCP saves anything.
func (h *AcceptedInboundConnection) Validate(properties map[string]any) error {
	_, err := inboundTemplate(properties)
	return err
}

// inboundTemplate returns the ConnectionId properties set, "" when it leaves it out, or a client failure for a value AWS
// wouldn't take.
func inboundTemplate(properties map[string]any) (string, error) {
	value, ok := properties["ConnectionId"]
	if !ok || value == nil {
		return "", nil
	}
	id, ok := value.(string)
	switch {
	case ok && id == "":
		return "", awsapi.Empty("ConnectionId", inboundIDWant)
	case !ok:
		return "", invalid(acceptedInboundType, "ConnectionId must be %s", inboundIDWant)
	}
	return id, checkInboundID(id)
}

// account returns the ID of the account the handler calls AWS as.
func (h *AcceptedInboundConnection) account(ctx context.Context, region string) (string, error) {
	out, err := h.accounts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, connSTSInRegion(region))
	if err != nil {
		return "", err
	}
	if aws.ToString(out.Account) == "" {
		return "", errors.New("AWS STS returned no account for the caller")
	}
	return aws.ToString(out.Account), nil
}

// describe returns the connection with the ID, in any status, or ErrNotFound when AWS doesn't list it.
func (h *AcceptedInboundConnection) describe(ctx context.Context, region string, id string) (*types.InboundConnection, error) {
	if err := checkInboundID(id); err != nil {
		return nil, err
	}
	input := &opensearch.DescribeInboundConnectionsInput{Filters: []types.Filter{{Name: aws.String(inboundIDFilter), Values: []string{id}}}}
	for {
		page, err := h.api.DescribeInboundConnections(ctx, input, inRegion(region))
		if err != nil {
			return nil, err
		}
		for i := range page.Connections {
			if aws.ToString(page.Connections[i].ConnectionId) == id {
				return &page.Connections[i], nil
			}
		}
		if input.NextToken = page.NextToken; aws.ToString(input.NextToken) == "" {
			return nil, native.ErrNotFound
		}
	}
}

// inboundStatus returns the status of the connection.
func inboundStatus(c *types.InboundConnection) types.InboundConnectionStatusCode {
	if c.ConnectionStatus == nil {
		return ""
	}
	return c.ConnectionStatus.StatusCode
}

// inboundDestinationOwner returns the owner of the connection's destination domain, which AWS reports as
// RemoteDomainInfo, and the source domain as LocalDomainInfo, as a live run showed.
func inboundDestinationOwner(c *types.InboundConnection) string {
	if c.RemoteDomainInfo == nil || c.RemoteDomainInfo.AWSDomainInformation == nil {
		return ""
	}
	return aws.ToString(c.RemoteDomainInfo.AWSDomainInformation.OwnerId)
}

// accepted returns the connection with the ID when its destination domain is the account's and it is accepted, and
// ErrNotFound when it is pending acceptance, ended, to a domain of another account, or AWS doesn't have it.
func (h *AcceptedInboundConnection) accepted(ctx context.Context, region string, id string) (*types.InboundConnection, error) {
	c, err := h.describe(ctx, region, id)
	if err != nil {
		return nil, err
	}
	return h.acceptedBy(ctx, region, c)
}

// acceptedBy returns c when its destination domain is the account's and it is accepted, and ErrNotFound otherwise.
func (h *AcceptedInboundConnection) acceptedBy(ctx context.Context, region string, c *types.InboundConnection) (*types.InboundConnection, error) {
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	if inboundDestinationOwner(c) != account || !slices.Contains(inboundAccepted, inboundStatus(c)) {
		return nil, native.ErrNotFound
	}
	return c, nil
}

// inboundProperties returns the properties of an accepted connection.
func inboundProperties(c *types.InboundConnection) (map[string]any, error) {
	return awsapi.EncodeObject(&types.InboundConnection{
		ConnectionId:     c.ConnectionId,
		ConnectionMode:   c.ConnectionMode,
		LocalDomainInfo:  c.LocalDomainInfo,
		RemoteDomainInfo: c.RemoteDomainInfo,
	})
}

// Read returns the acceptance's properties, or ErrNotFound when the connection isn't accepted.
func (h *AcceptedInboundConnection) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	c, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return inboundProperties(c)
}

// inboundSettling returns that AWS can't delete the connection yet because it is status, which it leaves on its own in
// seconds. The handler sets no ReadyTimeout, so UCP answers 409 with the reason and sends nothing.
func inboundSettling(id string, status types.InboundConnectionStatusCode) error {
	return &native.NotReady{Reason: fmt.Sprintf("the OpenSearch Service inbound connection %q is %s, and AWS deletes it only once that finishes. Try again in a minute", id, status)}
}

// Create accepts the connection.
func (h *AcceptedInboundConnection) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	id, err := inboundTemplate(request.Properties)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", invalid(acceptedInboundType, "set ConnectionId")
	}
	_, err = h.api.AcceptInboundConnection(ctx, &opensearch.AcceptInboundConnectionInput{ConnectionId: aws.String(id)}, inRegion(request.Region))
	switch {
	case err == nil:
		return id, nil
	case inboundStateRefused(err) && !awsapi.Retried(err):
		// AWS accepts only a connection pending acceptance, or one that is active, which changes nothing. One accepted
		// moments ago, by an earlier attempt or by hand, is the acceptance, so the create is done.
		if _, readErr := h.accepted(ctx, request.Region, id); readErr == nil {
			return id, nil
		}
	}
	// A connection AWS doesn't have, or one it can't accept, such as a rejected one, made nothing, so AWS's answer
	// stands. A call that may have reached AWS keeps the identifier, so UCP reads the connection next time.
	err = awsapi.Rejected(err)
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	return id, err
}

// Update changes nothing, because every property but the create-only ConnectionId is what AWS reports.
func (h *AcceptedInboundConnection) Update(ctx context.Context, request native.UpdateRequest) error {
	_, err := inboundTemplate(request.Desired)
	return err
}

// Delete deletes the connection, which ends it for both domains. A connection AWS is still approving or provisioning
// can't be deleted yet, so the delete gets 409 and sends nothing.
func (h *AcceptedInboundConnection) Delete(ctx context.Context, region string, identifier string) error {
	c, err := h.accepted(ctx, region, identifier)
	if err != nil {
		return beforeChange(err)
	}
	if status := inboundStatus(c); status != types.InboundConnectionStatusCodeActive {
		return inboundSettling(identifier, status)
	}
	_, err = h.api.DeleteInboundConnection(ctx, &opensearch.DeleteInboundConnectionInput{ConnectionId: aws.String(identifier)}, inRegion(region))
	if inboundStateRefused(err) && !awsapi.Retried(err) {
		// The connection moved to a status AWS can't delete it in since the read, such as the source domain's owner
		// deleting it.
		c, readErr := h.accepted(ctx, region, identifier)
		switch {
		case errors.Is(readErr, native.ErrNotFound):
			return readErr
		case readErr == nil:
			return inboundSettling(identifier, inboundStatus(c))
		}
	}
	return awsapi.Rejected(awsapi.NotFound(err, inboundNotFound))
}

// inboundStateRefused reports whether err is AWS's answer to a call it can't make in the connection's status, such as
// "Connection cc-... existing status is PROVISIONING, unable to make necessary change", as live runs showed.
func inboundStateRefused(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == inboundRefused && strings.Contains(apiErr.ErrorMessage(), "existing status is")
}

// List returns every connection to a domain of the account in the region that the account accepted, and nobody has
// ended.
func (h *AcceptedInboundConnection) List(ctx context.Context, region string) ([]native.Resource, error) {
	account, err := h.account(ctx, region)
	if err != nil {
		return nil, err
	}
	out := []native.Resource{}
	input := &opensearch.DescribeInboundConnectionsInput{}
	for {
		page, err := h.api.DescribeInboundConnections(ctx, input, inRegion(region))
		if err != nil {
			return nil, err
		}
		for i := range page.Connections {
			c := &page.Connections[i]
			if inboundDestinationOwner(c) != account || !slices.Contains(inboundAccepted, inboundStatus(c)) {
				continue
			}
			properties, err := inboundProperties(c)
			if err != nil {
				return nil, err
			}
			out = append(out, native.Resource{Identifier: aws.ToString(c.ConnectionId), Properties: properties})
		}
		if input.NextToken = page.NextToken; aws.ToString(input.NextToken) == "" {
			return out, nil
		}
	}
}

// Progress reads the connection. A create waits until it is active, and fails when the connection ends while it waits,
// such as when its source domain's owner deletes it. An update is done at once, because it changes nothing. A delete
// waits until AWS no longer describes the connection as accepted or deleting.
func (h *AcceptedInboundConnection) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	c, err := h.describe(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	status := inboundStatus(c)
	if op == native.OperationDelete {
		if status != types.InboundConnectionStatusCodeDeleting && !slices.Contains(inboundAccepted, status) {
			return native.Progress{}, native.ErrNotFound
		}
		return native.Progress{State: string(status), Waiting: string(types.InboundConnectionStatusCodeDeleted)}, nil
	}
	if op == native.OperationCreate && (status == types.InboundConnectionStatusCodeRejecting || status == types.InboundConnectionStatusCodeRejected) {
		message := ""
		if c.ConnectionStatus != nil && aws.ToString(c.ConnectionStatus.Message) != "" {
			message = ": " + aws.ToString(c.ConnectionStatus.Message)
		}
		return native.Progress{Done: true, State: string(status), Failure: &native.Failure{
			Message: fmt.Sprintf("The OpenSearch Service inbound connection %q is %s%s", identifier, status, message),
			Outcome: native.OutcomeApplied,
		}}, nil
	}
	if c, err = h.acceptedBy(ctx, region, c); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationUpdate {
		return native.Progress{Done: true, State: string(inboundStatus(c))}, nil
	}
	return awsapi.States{Done: []string{string(types.InboundConnectionStatusCodeActive)}}.Progress(string(status)), nil
}

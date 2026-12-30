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
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	prefixListReferenceType = "AWS::EC2::TransitGatewayPrefixListReference"

	// referenceNotFound are the codes of a reference, route table, or prefix list EC2 doesn't have. EC2 answers a
	// reference the route table doesn't have with the prefix list's code. referenceExists is the code of a create of a
	// reference the route table already has, and referenceBusy of a change while the route table, its transit
	// gateway, or the prefix list is in a state that can't take it, such as a new route table that is pending.
	referenceRouteTableNotFound = "InvalidRouteTableID.NotFound"
	referencePrefixListNotFound = "InvalidPrefixListID.NotFound"
	referenceExists             = "AssociationAlreadyExists"
	referenceBusy               = "IncorrectState"

	// referenceReadyTimeout is how long UCP waits for a busy route table before it sends a change. A new route table
	// is pending for about a minute.
	referenceReadyTimeout = 15 * time.Minute

	// ec2CreateVisibility is how long after a create EC2's reads may not show it (native.Options.CreateVisibility).
	// EC2's API is eventually consistent, and AWS doesn't say how long a new resource takes to show, so this is a
	// margin, not a measurement.
	ec2CreateVisibility = 30 * time.Second
)

var (
	_ native.Handler           = (*TransitGatewayPrefixListReference)(nil)
	_ native.IdentifierEncoder = (*TransitGatewayPrefixListReference)(nil)
	_ native.Validator         = (*TransitGatewayPrefixListReference)(nil)
	_ native.CreateChecker     = (*TransitGatewayPrefixListReference)(nil)

	referenceRouteTableID = idProperty("TransitGatewayRouteTableId", "tgw-rtb", "tgw-rtb-0123456789abcdef0")
	referencePrefixListID = idProperty("PrefixListId", "pl", "pl-0123456789abcdef0")
	referenceAttachmentID = idProperty("TransitGatewayAttachmentId", "tgw-attach", "tgw-attach-0123456789abcdef0")

	// referenceStates are the states a create or an update waits for.
	referenceStates = awsapi.States{
		Done:   []string{string(types.TransitGatewayPrefixListReferenceStateAvailable)},
		Failed: []string{string(types.TransitGatewayPrefixListReferenceStateDeleting)},
	}
)

// PrefixListReferenceAPI is the part of the EC2 client TransitGatewayPrefixListReference uses.
type PrefixListReferenceAPI interface {
	CreateTransitGatewayPrefixListReference(ctx context.Context, params *awsec2.CreateTransitGatewayPrefixListReferenceInput, optFns ...func(*awsec2.Options)) (*awsec2.CreateTransitGatewayPrefixListReferenceOutput, error)
	ModifyTransitGatewayPrefixListReference(ctx context.Context, params *awsec2.ModifyTransitGatewayPrefixListReferenceInput, optFns ...func(*awsec2.Options)) (*awsec2.ModifyTransitGatewayPrefixListReferenceOutput, error)
	DeleteTransitGatewayPrefixListReference(ctx context.Context, params *awsec2.DeleteTransitGatewayPrefixListReferenceInput, optFns ...func(*awsec2.Options)) (*awsec2.DeleteTransitGatewayPrefixListReferenceOutput, error)
	GetTransitGatewayPrefixListReferences(ctx context.Context, params *awsec2.GetTransitGatewayPrefixListReferencesInput, optFns ...func(*awsec2.Options)) (*awsec2.GetTransitGatewayPrefixListReferencesOutput, error)
}

// TransitGatewayPrefixListReference serves AWS::EC2::TransitGatewayPrefixListReference, a route in a transit gateway
// route table to the CIDR blocks of a managed prefix list. Its identifier is TransitGatewayRouteTableId and
// PrefixListId joined with "|", which the template gives. A route table has at most one reference to a prefix list.
// The route sends traffic to an attachment, TransitGatewayAttachmentId, or drops it, Blackhole, and an update changes
// which with ModifyTransitGatewayPrefixListReference.
type TransitGatewayPrefixListReference struct {
	api PrefixListReferenceAPI
}

// NewTransitGatewayPrefixListReference returns the handler for transit gateway prefix list references.
func NewTransitGatewayPrefixListReference(api PrefixListReferenceAPI) *TransitGatewayPrefixListReference {
	return &TransitGatewayPrefixListReference{api: api}
}

// TypeName returns AWS::EC2::TransitGatewayPrefixListReference.
func (h *TransitGatewayPrefixListReference) TypeName() string {
	return prefixListReferenceType
}

// Options returns how UCP uses the handler. A change waits while the route table is busy, such as a new one that is
// pending.
func (h *TransitGatewayPrefixListReference) Options() native.Options {
	return native.Options{
		// AWS lists references only per route table, which UCP's list can't name.
		List:             native.ListParent,
		Recovery:         native.RecoverByIdentifier,
		ReadyTimeout:     referenceReadyTimeout,
		CreateVisibility: ec2CreateVisibility,
	}
}

// Identifier checks the IDs, so one AWS wouldn't take is rejected before any AWS call, and returns
// TransitGatewayRouteTableId and PrefixListId joined with "|", or "" when the properties leave either out.
func (h *TransitGatewayPrefixListReference) Identifier(properties map[string]any) (string, error) {
	if err := checkIDs(prefixListReferenceType, properties, referenceRouteTableID, referencePrefixListID); err != nil {
		return "", err
	}
	table, list := awsapi.String(properties, "TransitGatewayRouteTableId"), awsapi.String(properties, "PrefixListId")
	if table == "" || list == "" {
		return "", nil
	}
	return table + "|" + list, nil
}

// Validate rejects a template AWS wouldn't take, before UCP saves anything or calls AWS: AWS takes exactly one of an
// attachment and Blackhole set to true, so a template that sets both, or neither, such as an update that removes
// both, gets 400.
func (h *TransitGatewayPrefixListReference) Validate(properties map[string]any) error {
	_, err := referenceTarget(properties)
	return err
}

// referenceTarget checks the template's values and returns where the route sends traffic: the attachment, or "" for
// a blackhole.
func referenceTarget(properties map[string]any) (string, error) {
	if err := checkIDs(prefixListReferenceType, properties, referenceRouteTableID, referencePrefixListID, referenceAttachmentID); err != nil {
		return "", err
	}
	if err := requireIDs(prefixListReferenceType, properties, referenceRouteTableID, referencePrefixListID); err != nil {
		return "", err
	}
	blackhole, ok := properties["Blackhole"].(bool)
	if value, set := properties["Blackhole"]; set && value != nil && !ok {
		return "", &native.Failure{Message: "Blackhole of an " + prefixListReferenceType + " must be true or false", ClientError: true, Outcome: native.OutcomeRejected}
	}
	attachment := awsapi.String(properties, "TransitGatewayAttachmentId")
	if blackhole == (attachment != "") {
		return "", &native.Failure{
			Message:     fmt.Sprintf("an %s sends traffic to an attachment or drops it: set TransitGatewayAttachmentId, or set Blackhole to true, not both", prefixListReferenceType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return attachment, nil
}

// splitReference returns the route table and prefix list of an identifier.
func splitReference(identifier string) (string, string, error) {
	table, list, _ := strings.Cut(identifier, "|")
	properties := map[string]any{"TransitGatewayRouteTableId": table, "PrefixListId": list}
	if checked, err := (&TransitGatewayPrefixListReference{}).Identifier(properties); err != nil || checked != identifier {
		return "", "", invalidIdentifier(prefixListReferenceType, identifier, "TransitGatewayRouteTableId|PrefixListId")
	}
	return table, list, nil
}

// describe returns the reference with the identifier, or ErrNotFound when EC2 has no such reference or route table.
func (h *TransitGatewayPrefixListReference) describe(ctx context.Context, region string, identifier string) (*types.TransitGatewayPrefixListReference, error) {
	table, list, err := splitReference(identifier)
	if err != nil {
		return nil, err
	}
	pages := awsec2.NewGetTransitGatewayPrefixListReferencesPaginator(h.api, &awsec2.GetTransitGatewayPrefixListReferencesInput{
		TransitGatewayRouteTableId: aws.String(table),
		Filters:                    []types.Filter{filter("prefix-list-id", list)},
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, awsapi.NotFound(err, referenceRouteTableNotFound)
		}
		for i, r := range page.TransitGatewayPrefixListReferences {
			if aws.ToString(r.PrefixListId) == list && aws.ToString(r.TransitGatewayRouteTableId) == table {
				return &page.TransitGatewayPrefixListReferences[i], nil
			}
		}
	}
	return nil, native.ErrNotFound
}

// Read returns the reference's properties, or ErrNotFound when EC2 has no such reference.
func (h *TransitGatewayPrefixListReference) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	r, err := h.describe(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	p := map[string]any{
		"TransitGatewayRouteTableId": aws.ToString(r.TransitGatewayRouteTableId),
		"PrefixListId":               aws.ToString(r.PrefixListId),
		"Blackhole":                  aws.ToBool(r.Blackhole),
	}
	if owner := aws.ToString(r.PrefixListOwnerId); owner != "" {
		p["PrefixListOwnerId"] = owner
	}
	if r.TransitGatewayAttachment != nil && aws.ToString(r.TransitGatewayAttachment.TransitGatewayAttachmentId) != "" {
		p["TransitGatewayAttachmentId"] = aws.ToString(r.TransitGatewayAttachment.TransitGatewayAttachmentId)
	}
	return p, nil
}

// referenceError returns AWS's error of a call that changes a reference as UCP reports it. A route table, transit
// gateway, or prefix list in a state that can't take the call, such as a new route table that is pending, changed
// nothing, so the call is sent again once it is free (native.NotReady).
func referenceError(err error) error {
	if awsapi.HasCode(err, referenceBusy) && !awsapi.Retried(err) {
		return &native.NotReady{Reason: "AWS can't take the change of the transit gateway prefix list reference yet: " + err.Error()}
	}
	return awsapi.Rejected(err)
}

// alreadyReferenced is the failure of a create AWS answered with AssociationAlreadyExists when no earlier attempt of the
// call could have made the reference (see awsapi.Retried). The route table referenced the prefix list before the
// create, and the create made nothing: the outcome is rejected and the create returns no identifier, so UCP keeps
// no record that a later delete could use on it. A create the SDK sent again gets awsapi.Rejected's unknown outcome
// instead, because an earlier attempt may have made the reference.
func alreadyReferenced(identifier string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("AWS already has the transit gateway prefix list reference %q, which this deploy didn't make, so UCP changed nothing and took nothing. Deploy again to take the reference over, or delete it in AWS.", identifier),
		ClientError: true,
		Conflict:    true,
		Outcome:     native.OutcomeRejected,
	}
}

// Create creates the reference and returns its identifier.
func (h *TransitGatewayPrefixListReference) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	attachment, err := referenceTarget(request.Properties)
	if err != nil {
		return "", err
	}
	identifier, _ := h.Identifier(request.Properties)
	table, list, _ := strings.Cut(identifier, "|")
	input := &awsec2.CreateTransitGatewayPrefixListReferenceInput{TransitGatewayRouteTableId: aws.String(table), PrefixListId: aws.String(list)}
	if attachment != "" {
		input.TransitGatewayAttachmentId = aws.String(attachment)
	} else {
		input.Blackhole = aws.Bool(true)
	}
	_, err = h.api.CreateTransitGatewayPrefixListReference(ctx, input, inRegion(request.Region))
	switch {
	case err == nil:
		return identifier, nil
	case awsapi.HasCode(err, referenceExists) && !awsapi.Retried(err):
		return "", alreadyReferenced(identifier)
	}
	err = referenceError(err)
	var failure *native.Failure
	var notReady *native.NotReady
	if errors.As(err, &notReady) || errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	// AWS may have made the reference when it didn't reject the call, such as when the response was lost.
	return identifier, err
}

// MadeByCreate reports whether the reference is what a create of properties made: it sends traffic to the create's
// attachment, or drops it as the create's Blackhole does. Another writer can create the route table's reference to the
// prefix list, or change where it sends traffic, under the same identifier, so finding the reference doesn't show that
// the create made it. It returns ErrNotFound when AWS has no such reference.
func (h *TransitGatewayPrefixListReference) MadeByCreate(ctx context.Context, region string, identifier string, properties map[string]any) (bool, error) {
	attachment, err := referenceTarget(properties)
	if err != nil {
		return false, err
	}
	got, err := h.Read(ctx, region, identifier)
	if err != nil {
		return false, err
	}
	return awsapi.String(got, "TransitGatewayAttachmentId") == attachment && got["Blackhole"] == (attachment == ""), nil
}

// Update sends traffic to the template's attachment, or drops it. AWS replaces the reference's target, so a template
// that removes the attachment and sets Blackhole removes the attachment.
func (h *TransitGatewayPrefixListReference) Update(ctx context.Context, request native.UpdateRequest) error {
	attachment, err := referenceTarget(request.Desired)
	if err != nil {
		return err
	}
	table, list, err := splitReference(request.Identifier)
	if err != nil {
		return err
	}
	input := &awsec2.ModifyTransitGatewayPrefixListReferenceInput{TransitGatewayRouteTableId: aws.String(table), PrefixListId: aws.String(list)}
	if attachment != "" {
		input.TransitGatewayAttachmentId = aws.String(attachment)
	} else {
		input.Blackhole = aws.Bool(true)
	}
	_, err = h.api.ModifyTransitGatewayPrefixListReference(ctx, input, inRegion(request.Region))
	return referenceError(awsapi.NotFound(err, referencePrefixListNotFound, referenceRouteTableNotFound))
}

// Delete deletes the reference.
func (h *TransitGatewayPrefixListReference) Delete(ctx context.Context, region string, identifier string) error {
	table, list, err := splitReference(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.DeleteTransitGatewayPrefixListReference(ctx, &awsec2.DeleteTransitGatewayPrefixListReferenceInput{
		TransitGatewayRouteTableId: aws.String(table),
		PrefixListId:               aws.String(list),
	}, inRegion(region))
	return referenceError(awsapi.NotFound(err, referencePrefixListNotFound, referenceRouteTableNotFound))
}

// List is not supported: AWS lists references only per route table (native.ListParent). UCP calls it only for types
// it can list in a region.
func (h *TransitGatewayPrefixListReference) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", prefixListReferenceType)
}

// Progress reads the reference's state. A create or an update waits for available, and a delete until AWS no longer
// has the reference.
func (h *TransitGatewayPrefixListReference) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	r, err := h.describe(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	state := string(r.State)
	if op == native.OperationDelete {
		return native.Progress{State: state, Waiting: "deleted"}, nil
	}
	return referenceStates.Progress(state), nil
}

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
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const vpnGatewayRoutePropagationType = "AWS::EC2::VPNGatewayRoutePropagation"

var (
	_ native.Handler       = (*VPNGatewayRoutePropagation)(nil)
	_ native.ScopedReader  = (*VPNGatewayRoutePropagation)(nil)
	_ native.ScopedDeleter = (*VPNGatewayRoutePropagation)(nil)
	_ native.Validator     = (*VPNGatewayRoutePropagation)(nil)
)

// VPNGatewayRoutePropagation serves AWS::EC2::VPNGatewayRoutePropagation: route tables a template has a virtual
// private gateway propagate its routes to. Others can turn on propagation from the same gateway to other route
// tables, so the handler reads, changes, and deletes only the route tables the alias manages. Its identifier, Id, is
// VpnGatewayId and a name made from the record's client token, joined with "|". Turning propagation on for a route
// table that already has it changes nothing, so UCP finds a lost create by sending it again. Every call takes effect
// at once.
type VPNGatewayRoutePropagation struct {
	api API
}

// NewVPNGatewayRoutePropagation returns the handler for route propagation from virtual private gateways.
func NewVPNGatewayRoutePropagation(api API) *VPNGatewayRoutePropagation {
	return &VPNGatewayRoutePropagation{api: api}
}

// TypeName returns AWS::EC2::VPNGatewayRoutePropagation.
func (h *VPNGatewayRoutePropagation) TypeName() string {
	return vpnGatewayRoutePropagationType
}

// Options returns how UCP uses the handler.
func (h *VPNGatewayRoutePropagation) Options() native.Options {
	return native.Options{
		// Only this handler reads and removes just the members the alias manages.
		Routing:  native.KeepNative,
		List:     native.ListNone,
		Recovery: native.RecoverByResend,
		Members:  &native.Members{Parent: "VpnGatewayId", List: "RouteTableIds"},
	}
}

// gatewayOf returns the gateway ID in identifier. An identifier without one, such as one another handler assigned,
// takes VpnGatewayId from the first of properties that sets it.
func gatewayOf(identifier string, properties ...map[string]any) (string, error) {
	if gateway, _, ok := strings.Cut(identifier, "|"); ok && gateway != "" {
		return gateway, nil
	}
	for _, p := range properties {
		if gateway := awsapi.String(p, "VpnGatewayId"); gateway != "" {
			return gateway, nil
		}
	}
	return "", invalidIdentifier(vpnGatewayRoutePropagationType, identifier, "VpnGatewayId|name")
}

// checkRouteTables rejects a RouteTableIds item set to "", which names no route table. routeTables would leave it out,
// so the template would read as changed on every deploy.
func checkRouteTables(properties map[string]any) error {
	if slices.Contains(awsapi.Strings(properties, "RouteTableIds"), "") {
		return awsapi.Empty("RouteTableIds/*", "set the ID of a route table")
	}
	return nil
}

// Validate rejects a route table ID of "" before UCP saves the template, so a lost create's record never holds the
// template's route tables for a DELETE to turn on and then off.
func (h *VPNGatewayRoutePropagation) Validate(properties map[string]any) error {
	return checkRouteTables(properties)
}

// routeTables returns the RouteTableIds property, without repeats.
func routeTables(properties map[string]any) []string {
	out := []string{}
	for _, id := range awsapi.Strings(properties, "RouteTableIds") {
		if id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// propagating returns the IDs of the route tables the gateway propagates to, sorted. When ids is not nil, it looks
// only at those route tables.
func (h *VPNGatewayRoutePropagation) propagating(ctx context.Context, region string, gateway string, ids []string) ([]string, error) {
	input := &awsec2.DescribeRouteTablesInput{}
	if ids != nil {
		if len(ids) == 0 {
			return []string{}, nil
		}
		// A filter, unlike RouteTableIds, leaves out a route table that no longer exists instead of failing.
		input.Filters = []types.Filter{filter("route-table-id", ids...)}
	}
	out := []string{}
	pages := awsec2.NewDescribeRouteTablesPaginator(h.api, input)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, table := range page.RouteTables {
			if slices.ContainsFunc(table.PropagatingVgws, func(v types.PropagatingVgw) bool { return aws.ToString(v.GatewayId) == gateway }) {
				out = append(out, aws.ToString(table.RouteTableId))
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// Read returns every route table the gateway propagates to.
func (h *VPNGatewayRoutePropagation) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	return h.ReadScoped(ctx, scope, identifier, nil)
}

// ReadScoped returns the route tables the gateway propagates to that one of managed lists, or every one when managed
// is nil. It returns ErrNotFound when there are none.
func (h *VPNGatewayRoutePropagation) ReadScoped(ctx context.Context, scope cloudresource.Scope, identifier string, managed []map[string]any) (map[string]any, error) {
	region := native.Region(scope)
	gateway, err := gatewayOf(identifier, managed...)
	if err != nil {
		return nil, err
	}
	var ids []string
	if managed != nil {
		ids = []string{}
		for _, properties := range managed {
			for _, id := range routeTables(properties) {
				if !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
	}
	tables, err := h.propagating(ctx, region, gateway, ids)
	if err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, native.ErrNotFound
	}
	list := []any{}
	for _, id := range tables {
		list = append(list, id)
	}
	return map[string]any{"Id": identifier, "VpnGatewayId": gateway, "RouteTableIds": list}, nil
}

// enable returns the call that turns on propagation from the gateway to one route table. AWS takes one per call.
func (h *VPNGatewayRoutePropagation) enable(ctx context.Context, region string, gateway string, table string) func() error {
	return func() error {
		_, err := h.api.EnableVgwRoutePropagation(ctx, &awsec2.EnableVgwRoutePropagationInput{GatewayId: aws.String(gateway), RouteTableId: aws.String(table)}, inRegion(region))
		return err
	}
}

// disable returns the call that turns off propagation from the gateway to one route table. AWS takes one per call.
func (h *VPNGatewayRoutePropagation) disable(ctx context.Context, region string, gateway string, table string) func() error {
	return func() error {
		_, err := h.api.DisableVgwRoutePropagation(ctx, &awsec2.DisableVgwRoutePropagationInput{GatewayId: aws.String(gateway), RouteTableId: aws.String(table)}, inRegion(region))
		return err
	}
}

// Create turns on propagation to each route table that didn't have it before the create (request.Current), one call
// each, and returns the identifier. When a call fails, the alias owns the route tables it owned (request.Owned), and
// those a call turned on or may have turned on (see awsapi.ChangeMembers), never one that had propagation before. A
// create that fails after the first call returns the identifier with the failure, so UCP saves it.
func (h *VPNGatewayRoutePropagation) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if !request.FromRecord {
		if err := checkRouteTables(request.Properties); err != nil {
			return "", err
		}
	}
	gateway := awsapi.String(request.Properties, "VpnGatewayId")
	tables := routeTables(request.Properties)
	if gateway == "" || len(tables) == 0 {
		return "", &native.Failure{Message: "set VpnGatewayId and at least one route table in RouteTableIds", ClientError: true, Outcome: native.OutcomeRejected}
	}
	identifier := gateway + "|" + native.GenerateName(request.ClientToken)
	current := routeTables(request.Current)
	calls := []awsapi.MemberCall{}
	for _, table := range tables {
		if !slices.Contains(current, table) {
			calls = append(calls, awsapi.MemberCall{Adds: []any{table}, Call: h.enable(ctx, request.Region(), gateway, table)})
		}
	}
	if err := awsapi.ChangeMembers(h.Options().Members, request.Owned, request.Checkpoint, gateway, calls...); err != nil {
		return awsapi.CreatedMembers(identifier, err)
	}
	return identifier, nil
}

// Update turns off propagation to the route tables Current has and Desired doesn't, then turns it on for the ones
// Desired has and Current doesn't, one call each. When a call fails, the alias owns the route tables it owned, without
// those a call before turned off, and with those a call before turned on, and the route table the failed call turns
// on unless EC2 rejected it (see awsapi.ChangeMembers).
func (h *VPNGatewayRoutePropagation) Update(ctx context.Context, request native.UpdateRequest) error {
	gateway, err := gatewayOf(request.Identifier, request.Desired, request.Current)
	if err != nil {
		return err
	}
	if err := checkRouteTables(request.Desired); err != nil {
		return err
	}
	current, desired := routeTables(request.Current), routeTables(request.Desired)
	calls := []awsapi.MemberCall{}
	for _, table := range current {
		if !slices.Contains(desired, table) {
			calls = append(calls, awsapi.MemberCall{Removes: []any{table}, Call: h.disable(ctx, request.Region(), gateway, table)})
		}
	}
	for _, table := range desired {
		if !slices.Contains(current, table) {
			calls = append(calls, awsapi.MemberCall{Adds: []any{table}, Call: h.enable(ctx, request.Region(), gateway, table)})
		}
	}
	return awsapi.ChangeMembers(h.Options().Members, request.Owned, request.Checkpoint, request.Desired["VpnGatewayId"], calls...)
}

// Delete is not used: UCP deletes with DeleteScoped, so propagation Radius doesn't manage stays on.
func (h *VPNGatewayRoutePropagation) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	return fmt.Errorf("the native handler for %s deletes only the route propagation Radius manages, with DeleteScoped", vpnGatewayRoutePropagationType)
}

// DeleteScoped turns off propagation to the route tables managed lists that still have it, one call each. It returns
// ErrNotFound when none have it.
func (h *VPNGatewayRoutePropagation) DeleteScoped(ctx context.Context, scope cloudresource.Scope, identifier string, managed []map[string]any) error {
	region := native.Region(scope)
	if managed == nil {
		// With no record of what the alias turned on, turn off nothing rather than every propagation from the gateway.
		managed = []map[string]any{}
	}
	current, err := h.ReadScoped(ctx, scope, identifier, managed)
	if err != nil {
		return err
	}
	gateway := awsapi.String(current, "VpnGatewayId")
	calls := []func() error{}
	for _, table := range routeTables(current) {
		disable := h.disable(ctx, region, gateway, table)
		calls = append(calls, func() error {
			if err := disable(); err != nil && !awsapi.HasCode(err, "InvalidRouteTableID.NotFound") {
				return err
			}
			return nil
		})
	}
	return awsapi.Calls(calls...)
}

// List is not supported: UCP calls it only for types it can list (native.ListRegion).
func (h *VPNGatewayRoutePropagation) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", vpnGatewayRoutePropagationType)
}

// Progress reports every operation as finished, because turning propagation on and off takes effect at once.
func (h *VPNGatewayRoutePropagation) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	return native.Progress{Done: true}, nil
}

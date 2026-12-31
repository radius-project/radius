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

package globalaccelerator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const endpointGroupType = "AWS::GlobalAccelerator::CustomRoutingEndpointGroup"

const (
	// maxDestinations is how many destination port ranges an endpoint group has at most.
	maxDestinations = 100

	// endpointBatch is how many endpoints one AddCustomRoutingEndpoints call takes at most. The handler removes them
	// in batches of the same size.
	endpointBatch = 20
)

var (
	_ native.Handler        = (*CustomRoutingEndpointGroup)(nil)
	_ native.Finder         = (*CustomRoutingEndpointGroup)(nil)
	_ native.Validator      = (*CustomRoutingEndpointGroup)(nil)
	_ native.UpdatePreparer = (*CustomRoutingEndpointGroup)(nil)

	// regionName is the form of an AWS Region's name.
	regionName = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)

	// subnetID is the form of a subnet ID, the ID of a custom routing endpoint.
	subnetID = regexp.MustCompile(`^subnet-[0-9a-f]+$`)
)

// CustomRoutingEndpointGroup serves AWS::GlobalAccelerator::CustomRoutingEndpointGroup: the endpoints of a custom
// routing listener in one Region, which are VPC subnets, and the destination ports of their EC2 instances. AWS makes it
// with CreateCustomRoutingEndpointGroup and assigns its identifier, EndpointGroupArn. A listener has at most one
// endpoint group in a Region, so Find looks for the group of the create's listener in its Region, and sends the create
// again to learn whether the create made it (native.RecoverBySearch). AWS has no call that changes the destination
// ports, so they and the listener and Region are create-only, and the endpoints change with AddCustomRoutingEndpoints
// and RemoveCustomRoutingEndpoints.
//
// Which destinations of an endpoint take traffic isn't part of this type. AllowCustomRoutingTraffic and
// DenyCustomRoutingTraffic change it address by address on top of earlier calls, and AWS reports it only as one port
// mapping for each address and port, which ListCustomRoutingPortMappings pages through, so it has no value a template
// could set and a read could compare.
type CustomRoutingEndpointGroup struct {
	api API
}

// NewCustomRoutingEndpointGroup returns the handler for Global Accelerator custom routing endpoint groups.
func NewCustomRoutingEndpointGroup(api API) *CustomRoutingEndpointGroup {
	return &CustomRoutingEndpointGroup{api: api}
}

// TypeName returns AWS::GlobalAccelerator::CustomRoutingEndpointGroup.
func (h *CustomRoutingEndpointGroup) TypeName() string {
	return endpointGroupType
}

// Options returns how UCP uses the handler.
func (h *CustomRoutingEndpointGroup) Options() native.Options {
	return native.Options{
		List:          native.ListNone,
		Recovery:      native.RecoverBySearch,
		FindMayCreate: true,
		CreateTimeout: timeout,
		UpdateTimeout: timeout,
		DeleteTimeout: timeout,
	}
}

// destination is a destination port range of an endpoint group, and its protocols.
type destination struct {
	portRange
	protocols []string
}

// endpointGroupTemplate is a template's values, checked.
type endpointGroupTemplate struct {
	listener     string
	region       string
	destinations []destination
	endpoints    []string
}

// Validate rejects a template AWS wouldn't take, before UCP saves anything.
func (h *CustomRoutingEndpointGroup) Validate(properties map[string]any) error {
	_, err := checkEndpointGroup(properties)
	return err
}

// checkEndpointGroup returns the template's values, or a rejected client failure for a value AWS wouldn't take, so
// nothing is sent.
func checkEndpointGroup(properties map[string]any) (endpointGroupTemplate, error) {
	t := endpointGroupTemplate{}
	var ok bool
	var err error
	if t.listener, ok, err = stringProp(endpointGroupType, properties, "ListenerArn", "the ARN of a custom routing listener"); err != nil {
		return t, err
	} else if !ok || len(t.listener) > maxArn || !listenerArnPattern.MatchString(t.listener) {
		return t, invalid(endpointGroupType, "ListenerArn must be the ARN of a custom routing listener")
	}
	if t.region, ok, err = stringProp(endpointGroupType, properties, "EndpointGroupRegion", "the name of an AWS Region, such as us-east-1"); err != nil {
		return t, err
	} else if !ok || !regionName.MatchString(t.region) {
		return t, invalid(endpointGroupType, "EndpointGroupRegion must be the name of an AWS Region, such as us-east-1")
	}
	ranges, items, err := portRangesOf(endpointGroupType, properties, "DestinationConfigurations", 1, maxDestinations)
	if err != nil {
		return t, err
	}
	for i, r := range ranges {
		protocols, ok := items[i]["Protocols"].([]any)
		d := destination{portRange: r}
		for _, p := range protocols {
			s, _ := p.(string)
			if s == "" {
				return t, awsapi.Empty("DestinationConfigurations/*/Protocols/*", "TCP or UDP")
			}
			if s != string(types.CustomRoutingProtocolTcp) && s != string(types.CustomRoutingProtocolUdp) || slices.Contains(d.protocols, s) {
				ok = false
			}
			d.protocols = append(d.protocols, s)
		}
		if !ok || len(d.protocols) == 0 {
			return t, invalid(endpointGroupType, "DestinationConfigurations[%d].Protocols must be TCP, UDP, or both, each once", i)
		}
		for j := range i {
			if o := t.destinations[j]; o.FromPort <= r.ToPort && r.FromPort <= o.ToPort {
				return t, invalid(endpointGroupType, "the port ranges of DestinationConfigurations can't overlap, and items %d and %d do", j, i)
			}
		}
		t.destinations = append(t.destinations, d)
	}
	if t.endpoints, err = endpointsOf(properties); err != nil {
		return t, err
	}
	return t, nil
}

// endpointsOf returns the subnets of the template's EndpointConfigurations.
func endpointsOf(properties map[string]any) ([]string, error) {
	v, ok := properties["EndpointConfigurations"]
	if !ok || v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, invalid(endpointGroupType, "EndpointConfigurations must be a list of objects with EndpointId")
	}
	out := []string{}
	for i, item := range list {
		m, _ := item.(map[string]any)
		id, isString := m["EndpointId"].(string)
		switch {
		case isString && id == "":
			return nil, awsapi.Empty("EndpointConfigurations/*/EndpointId", "the ID of a VPC subnet")
		case !isString || len(id) > maxArn || !subnetID.MatchString(id):
			return nil, invalid(endpointGroupType, "EndpointConfigurations[%d].EndpointId must be the ID of a VPC subnet, such as subnet-0123456789abcdef0", i)
		case slices.Contains(out, id):
			return nil, invalid(endpointGroupType, "EndpointConfigurations lists the subnet %q more than once", id)
		}
		out = append(out, id)
	}
	return out, nil
}

// endpointGroupListener returns the ARNs of the listener and the accelerator of an endpoint group, or a rejected
// client failure for an identifier that isn't the ARN of an endpoint group.
func endpointGroupListener(identifier string) (string, string, error) {
	if err := checkArn(endpointGroupType, "endpoint group", identifier, endpointGroupArnPattern); err != nil {
		return "", "", err
	}
	m := endpointGroupArnPattern.FindStringSubmatch(identifier)
	return m[1], m[2], nil
}

// describe returns the endpoint group with the ARN, or ErrNotFound.
func (h *CustomRoutingEndpointGroup) describe(ctx context.Context, arn string) (*types.CustomRoutingEndpointGroup, error) {
	out, err := h.api.DescribeCustomRoutingEndpointGroup(ctx, &globalaccelerator.DescribeCustomRoutingEndpointGroupInput{EndpointGroupArn: aws.String(arn)}, inAPIRegion)
	if err != nil {
		return nil, awsapi.NotFound(err, codeEndpointGroupNotFound)
	}
	if out.EndpointGroup == nil {
		return nil, native.ErrNotFound
	}
	return out.EndpointGroup, nil
}

// groupEndpoints returns the subnets of an endpoint group.
func groupEndpoints(g *types.CustomRoutingEndpointGroup) []string {
	out := []string{}
	for _, e := range g.EndpointDescriptions {
		out = append(out, aws.ToString(e.EndpointId))
	}
	return out
}

// endpointGroupProperties returns the endpoint group's properties.
func endpointGroupProperties(g *types.CustomRoutingEndpointGroup, listener string) map[string]any {
	destinations := []any{}
	for _, d := range g.DestinationDescriptions {
		protocols := []any{}
		for _, p := range d.Protocols {
			protocols = append(protocols, string(p))
		}
		destinations = append(destinations, map[string]any{
			"FromPort":  float64(aws.ToInt32(d.FromPort)),
			"ToPort":    float64(aws.ToInt32(d.ToPort)),
			"Protocols": protocols,
		})
	}
	p := map[string]any{
		"EndpointGroupArn":          aws.ToString(g.EndpointGroupArn),
		"ListenerArn":               listener,
		"EndpointGroupRegion":       aws.ToString(g.EndpointGroupRegion),
		"DestinationConfigurations": destinations,
	}
	endpoints := []any{}
	for _, id := range groupEndpoints(g) {
		endpoints = append(endpoints, map[string]any{"EndpointId": id})
	}
	if len(endpoints) > 0 {
		p["EndpointConfigurations"] = endpoints
	}
	return p
}

// Read returns the endpoint group's properties.
func (h *CustomRoutingEndpointGroup) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	listener, _, err := endpointGroupListener(identifier)
	if err != nil {
		return nil, err
	}
	g, err := h.describe(ctx, identifier)
	if err != nil {
		return nil, err
	}
	return endpointGroupProperties(g, listener), nil
}

// refused reports whether AWS answered a call that changes AWS with err and changed nothing.
func refused(err error) bool {
	var failure *native.Failure
	return errors.As(startError(err), &failure) && failure.Outcome == native.OutcomeRejected
}

// endpointSwap is one attempt to change the endpoints of the group arn. before is what the group had before the
// update began, now what it has as far as this attempt's calls and reads show, and changed whether a call of this
// attempt changed AWS.
type endpointSwap struct {
	ctx     context.Context
	arn     string
	before  []string
	now     []string
	changed bool
}

// addEndpoints adds the subnets to the group of c in one call, sent once: AWS answers a second attempt that the first
// applied with EndpointAlreadyExistsException.
func (h *CustomRoutingEndpointGroup) addEndpoints(c *endpointSwap, ids []string) error {
	configurations := []types.CustomRoutingEndpointConfiguration{}
	for _, id := range ids {
		configurations = append(configurations, types.CustomRoutingEndpointConfiguration{EndpointId: aws.String(id)})
	}
	_, err := h.api.AddCustomRoutingEndpoints(c.ctx, &globalaccelerator.AddCustomRoutingEndpointsInput{EndpointGroupArn: aws.String(c.arn), EndpointConfigurations: configurations}, inAPIRegion, sendOnce)
	if err == nil {
		c.now, c.changed = append(c.now, ids...), true
	}
	return err
}

// removeEndpoints removes the subnets from the group of c in one call, sent once: AWS answers a second attempt that
// the first applied with EndpointNotFoundException.
func (h *CustomRoutingEndpointGroup) removeEndpoints(c *endpointSwap, ids []string) error {
	_, err := h.api.RemoveCustomRoutingEndpoints(c.ctx, &globalaccelerator.RemoveCustomRoutingEndpointsInput{EndpointGroupArn: aws.String(c.arn), EndpointIds: ids}, inAPIRegion, sendOnce)
	if err == nil {
		c.now, c.changed = slices.DeleteFunc(c.now, func(id string) bool { return slices.Contains(ids, id) }), true
	}
	return err
}

// missing returns the subnets the group had before the update began and doesn't have now.
func (c *endpointSwap) missing() []string {
	return slices.DeleteFunc(slices.Clone(c.before), func(id string) bool { return slices.Contains(c.now, id) })
}

// failed returns err, from a call that failed, as it is when no call of this attempt changed AWS, and otherwise as a
// failure whose outcome is partly applied, naming the subnets the group had before the update and no longer has.
func (c *endpointSwap) failed(err error) error {
	if !c.changed {
		return err
	}
	if missing := c.missing(); len(missing) > 0 {
		err = fmt.Errorf("%w. The endpoint group no longer has these subnets it had before the update: %s", err, strings.Join(missing, ", "))
	}
	return partly(startError(err))
}

// changeEndpoints changes the group's endpoints from have to want, in batches of endpointBatch. before is what the
// group had before the update began, which UpdateState saved, or have when there is no saved state, such as for a
// create or an update an older UCP started.
//
// It adds the new subnets first, then removes the old ones, so a subnet AWS refuses leaves every old one in place.
// AWS answers an add with LimitExceededException when the listener has too few free ports for the old and the new
// subnets at once, and then it removes the old ones first and adds the rest, as the AWS Load Balancer Controller does.
// When AWS doesn't add new subnets and the group lacks subnets it had before the update, it adds those back (see
// addFailed), so an add AWS refuses never leaves the group without them. UCP can stop between any two calls, and a
// response can be lost, but every attempt of the update gets the same before, so the attempt that finds the add
// refused adds back what an earlier attempt removed. It returns the error of the first call as it is, and a
// native.Failure once a call changed AWS.
func (h *CustomRoutingEndpointGroup) changeEndpoints(ctx context.Context, arn string, have []string, want []string, before []string) error {
	c := &endpointSwap{ctx: ctx, arn: arn, before: before, now: slices.Clone(have)}
	remove := slices.DeleteFunc(slices.Clone(have), func(id string) bool { return slices.Contains(want, id) })
	add := slices.DeleteFunc(slices.Clone(want), func(id string) bool { return slices.Contains(have, id) })
	for batch := range slices.Chunk(add, endpointBatch) {
		err := h.addEndpoints(c, batch)
		if awsapi.HasCode(err, codeLimitExceeded) && len(remove) > 0 {
			if err := h.removeFirst(c, remove, batch, err); err != nil {
				return err
			}
			remove = nil
			err = h.addEndpoints(c, batch)
		}
		if err != nil {
			if err := h.addFailed(c, batch, err); err != nil {
				return err
			}
		}
	}
	for batch := range slices.Chunk(remove, endpointBatch) {
		if err := h.removeEndpoints(c, batch); err != nil {
			return c.failed(err)
		}
	}
	return nil
}

// removeFirst removes the subnets in remove, after AWS answered the add of batch with limitErr,
// LimitExceededException. When AWS refuses a removal, the new subnets can't be added, so it adds back what the group
// had before the update.
func (h *CustomRoutingEndpointGroup) removeFirst(c *endpointSwap, remove []string, batch []string, limitErr error) error {
	for ids := range slices.Chunk(remove, endpointBatch) {
		if err := h.removeEndpoints(c, ids); err != nil {
			err = fmt.Errorf("AWS answered adding the subnets %s with %v, so Radius removed the subnets the template drops first, and removing %s failed: %w", strings.Join(batch, ", "), limitErr, strings.Join(ids, ", "), err)
			if missing := c.missing(); refused(err) && len(missing) > 0 {
				return h.addBack(c, missing, batch, err)
			}
			return c.failed(err)
		}
	}
	return nil
}

// addFailed handles err, AWS's answer to adding the subnets of batch. When the answer was lost and the group lacks
// subnets it had before the update, it reads the group, and returns nil when the group has the batch. When AWS didn't
// add the batch and the group lacks such subnets, it adds them back.
func (h *CustomRoutingEndpointGroup) addFailed(c *endpointSwap, batch []string, err error) error {
	if len(c.missing()) == 0 {
		return c.failed(err)
	}
	if !refused(err) {
		g, readErr := h.describe(c.ctx, c.arn)
		if readErr != nil {
			return &native.Failure{
				Message: fmt.Sprintf("AWS's answer to adding the subnets %s was lost (%v), and reading the endpoint group failed: %v. The group may no longer have these "+
					"subnets it had before the update: %s. Deploy again.", strings.Join(batch, ", "), err, readErr, strings.Join(c.missing(), ", ")),
				Throttled: awsapi.Throttled(readErr),
				Outcome:   native.OutcomePartial,
			}
		}
		c.now = groupEndpoints(g)
		if !slices.ContainsFunc(batch, func(id string) bool { return !slices.Contains(c.now, id) }) {
			c.changed = true
			return nil
		}
	}
	return h.addBack(c, c.missing(), batch, err)
}

// addBack adds missing, subnets the group had before the update, back to the group, after AWS didn't add the subnets
// of batch with err.
func (h *CustomRoutingEndpointGroup) addBack(c *endpointSwap, missing []string, batch []string, err error) error {
	for ids := range slices.Chunk(missing, endpointBatch) {
		if restoreErr := h.addEndpoints(c, ids); restoreErr != nil {
			return &native.Failure{
				Message: fmt.Sprintf("AWS didn't add the subnets %s (%v), and adding back the subnets the endpoint group had before the update failed: %v. The group "+
					"no longer has %s. Deploy again.", strings.Join(batch, ", "), err, restoreErr, strings.Join(c.missing(), ", ")),
				Throttled: awsapi.Throttled(restoreErr),
				Outcome:   native.OutcomePartial,
			}
		}
	}
	// The group has the subnets it had, but AWS denies their traffic again, so the outcome is partly applied. A
	// refusal is the request's fault, so UCP answers 400.
	var failure *native.Failure
	return &native.Failure{
		Message: fmt.Sprintf("AWS didn't add the subnets %s, so Radius added back the subnets the endpoint group had before the update: %s. AWS denies all traffic "+
			"to a subnet it adds, so allow their traffic again: %v", strings.Join(batch, ", "), strings.Join(missing, ", "), err),
		ClientError: errors.As(startError(err), &failure) && failure.ClientError,
		Throttled:   awsapi.Throttled(err),
		Outcome:     native.OutcomePartial,
	}
}

// endpointGroupUpdateState is the update state (native.UpdatePreparer): the subnets the group had before the update.
// AWS reports nothing else of an endpoint, so a subnet is added back with its ID alone.
type endpointGroupUpdateState struct {
	EndpointIds []string
}

// UpdateState returns the subnets the endpoint group has before the update. UCP saves it with the update's token and
// passes it to every attempt of the update, so an attempt that finds subnets missing that an earlier attempt removed,
// before UCP stopped or a response was lost, can add them back when AWS refuses the new ones.
func (h *CustomRoutingEndpointGroup) UpdateState(ctx context.Context, region string, identifier string, _ map[string]any) (string, error) {
	if _, _, err := endpointGroupListener(identifier); err != nil {
		return "", err
	}
	g, err := h.describe(ctx, identifier)
	if err != nil {
		return "", readError(err)
	}
	b, err := json.Marshal(endpointGroupUpdateState{EndpointIds: groupEndpoints(g)})
	return string(b), err
}

// priorEndpoints returns the subnets the group had before the update, from its state, and whether the state says.
// An update an older UCP started has no state.
func priorEndpoints(state string) ([]string, bool) {
	var saved endpointGroupUpdateState
	if state == "" || json.Unmarshal([]byte(state), &saved) != nil || saved.EndpointIds == nil {
		return nil, false
	}
	return saved.EndpointIds, true
}

// UpdateProgress reads the endpoint group, as Progress does for an update. The state matters only to the update's
// calls.
func (h *CustomRoutingEndpointGroup) UpdateProgress(ctx context.Context, region string, identifier string, _ string) (native.Progress, error) {
	return h.Progress(ctx, region, identifier, native.OperationUpdate)
}

// Create starts creating the endpoint group, sending the record's client token as the idempotency token, then adds
// its endpoints. A create sent again with the same values returns the first group, with the endpoints it has, so it
// adds only the others.
func (h *CustomRoutingEndpointGroup) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	t, err := checkEndpointGroup(request.Properties)
	if err != nil {
		return "", err
	}
	g, err := h.create(ctx, t.listener, t.region, sentDestinations(request.Properties), request.ClientToken)
	if err != nil {
		return "", startError(err)
	}
	arn := aws.ToString(g.EndpointGroupArn)
	have := groupEndpoints(g)
	if err := h.changeEndpoints(ctx, arn, have, t.endpoints, have); err != nil {
		return arn, partly(startError(err))
	}
	return arn, nil
}

// create sends CreateCustomRoutingEndpointGroup with the values and the client token as the idempotency token. It
// returns the group, or AWS's error as it is.
func (h *CustomRoutingEndpointGroup) create(ctx context.Context, listener string, region string, destinations []types.CustomRoutingDestinationConfiguration, token string) (*types.CustomRoutingEndpointGroup, error) {
	out, err := h.api.CreateCustomRoutingEndpointGroup(ctx, &globalaccelerator.CreateCustomRoutingEndpointGroupInput{
		ListenerArn:               aws.String(listener),
		EndpointGroupRegion:       aws.String(region),
		DestinationConfigurations: destinations,
		IdempotencyToken:          aws.String(token),
	}, inAPIRegion)
	if err != nil {
		return nil, err
	}
	if aws.ToString(out.EndpointGroup.EndpointGroupArn) == "" {
		return nil, fmt.Errorf("AWS created a custom routing endpoint group of %q but returned no ARN", listener)
	}
	return out.EndpointGroup, nil
}

// Update changes the group's endpoints to the template's, reading them first so it adds and removes only what
// differs, and adding back the subnets the group had before the update (UpdateState) when AWS refuses the new ones.
// Every other property is create-only.
func (h *CustomRoutingEndpointGroup) Update(ctx context.Context, request native.UpdateRequest) error {
	t, err := checkEndpointGroup(request.Desired)
	if err != nil {
		return err
	}
	if _, _, err := endpointGroupListener(request.Identifier); err != nil {
		return err
	}
	g, err := h.describe(ctx, request.Identifier)
	if err != nil {
		return readError(err)
	}
	have := groupEndpoints(g)
	before, ok := priorEndpoints(request.State)
	if !ok {
		before = have
	}
	return startError(h.changeEndpoints(ctx, request.Identifier, have, t.endpoints, before), codeEndpointGroupNotFound)
}

// Delete deletes the endpoint group, with its endpoints.
func (h *CustomRoutingEndpointGroup) Delete(ctx context.Context, region string, identifier string) error {
	if _, _, err := endpointGroupListener(identifier); err != nil {
		return err
	}
	_, err := h.api.DeleteCustomRoutingEndpointGroup(ctx, &globalaccelerator.DeleteCustomRoutingEndpointGroupInput{EndpointGroupArn: aws.String(identifier)}, inAPIRegion)
	return startError(err, codeEndpointGroupNotFound)
}

// sentDestinations returns the DestinationConfigurations of properties as a create sent them, in their order. It reads
// them leniently: a record saved before UCP rejected "" can have empty protocols, which the create left out.
func sentDestinations(properties map[string]any) []types.CustomRoutingDestinationConfiguration {
	out := []types.CustomRoutingDestinationConfiguration{}
	list, _ := properties["DestinationConfigurations"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		from, _ := portOf(m["FromPort"])
		to, _ := portOf(m["ToPort"])
		protocols := []types.CustomRoutingProtocol{}
		for _, p := range awsapi.Strings(m, "Protocols") {
			if p != "" {
				protocols = append(protocols, types.CustomRoutingProtocol(p))
			}
		}
		out = append(out, types.CustomRoutingDestinationConfiguration{FromPort: aws.Int32(from), ToPort: aws.Int32(to), Protocols: protocols})
	}
	return out
}

// sameDestinations reports whether the group has the destinations, in any order. A destination without protocols,
// read from a record that saved them as "", matches on its ports alone.
func sameDestinations(g *types.CustomRoutingEndpointGroup, destinations []types.CustomRoutingDestinationConfiguration) bool {
	if len(destinations) != len(g.DestinationDescriptions) {
		return false
	}
	have := slices.Clone(g.DestinationDescriptions)
	for _, want := range destinations {
		i := slices.IndexFunc(have, func(d types.CustomRoutingDestinationDescription) bool {
			return samePorts(d, want) && (len(want.Protocols) == 0 || slices.Equal(sortedProtocols(d), slices.Sorted(slices.Values(want.Protocols))))
		})
		if i < 0 {
			return false
		}
		have = append(have[:i], have[i+1:]...)
	}
	return true
}

// samePorts reports whether the group's destination d has the ports of want.
func samePorts(d types.CustomRoutingDestinationDescription, want types.CustomRoutingDestinationConfiguration) bool {
	return aws.ToInt32(d.FromPort) == aws.ToInt32(want.FromPort) && aws.ToInt32(d.ToPort) == aws.ToInt32(want.ToPort)
}

// sortedProtocols returns the protocols of the group's destination d, sorted.
func sortedProtocols(d types.CustomRoutingDestinationDescription) []types.CustomRoutingProtocol {
	out := []types.CustomRoutingProtocol{}
	for _, p := range d.Protocols {
		out = append(out, types.CustomRoutingProtocol(p))
	}
	slices.Sort(out)
	return out
}

// endpointIDsOf returns the subnets of the EndpointConfigurations of properties, read leniently.
func endpointIDsOf(properties map[string]any) []string {
	out := []string{}
	list, _ := properties["EndpointConfigurations"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		out = append(out, awsapi.String(m, "EndpointId"))
	}
	return out
}

// List isn't supported: AWS lists endpoint groups only of one listener.
func (h *CustomRoutingEndpointGroup) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", endpointGroupType)
}

// Find returns the endpoint group of a lost create, or "" when AWS has none. It looks for the group of the create's
// listener in the create's Region with the create's destinations. A listener has at most one group in a Region. A
// group that also has endpoints the create doesn't list may be the create's, with endpoints added outside Radius, so it
// is a conflict rather than adopted. It reads the values leniently, as the create sent them, so a value UCP rejects
// now but saved before, such as an empty endpoint ID, doesn't stop it.
//
// The same values don't show that the create made the group: another writer can make one with them. So Find sends the
// create again with the lost create's values and client token, which AWS keeps as the create's idempotency token (see
// owned). That may create the group (Options.FindMayCreate), but only when AWS no longer has the one Find found.
func (h *CustomRoutingEndpointGroup) Find(ctx context.Context, request native.CreateRequest) (string, error) {
	listener, region := awsapi.String(request.Properties, "ListenerArn"), awsapi.String(request.Properties, "EndpointGroupRegion")
	if len(listener) > maxArn || !listenerArnPattern.MatchString(listener) {
		// AWS took no create without a listener, so it has no group of this create.
		return "", nil
	}
	found := []types.CustomRoutingEndpointGroup{}
	pages := globalaccelerator.NewListCustomRoutingEndpointGroupsPaginator(h.api, &globalaccelerator.ListCustomRoutingEndpointGroupsInput{ListenerArn: aws.String(listener)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inAPIRegion)
		if awsapi.HasCode(err, codeListenerNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		for i := range page.EndpointGroups {
			g := &page.EndpointGroups[i]
			if aws.ToString(g.EndpointGroupRegion) != region || !sameDestinations(g, sentDestinations(request.Properties)) {
				// AWS keeps one group of a listener in a Region and has no call that changes its destinations, so a
				// group with other destinations was never the create's.
				continue
			}
			arn := aws.ToString(g.EndpointGroupArn)
			if extra := slices.DeleteFunc(groupEndpoints(g), func(id string) bool { return slices.Contains(endpointIDsOf(request.Properties), id) }); len(extra) > 0 {
				// The create adds only its own endpoints, so these were added outside Radius, to this group or to another.
				return "", conflict("AWS has the custom routing endpoint group %q of %q in %s with the create's destinations, but also with endpoints the "+
					"create doesn't list (%s), so UCP can't tell whether the interrupted create made it, and adopted nothing. Delete that group, or "+
					"remove those endpoints, then retry", arn, listener, region, strings.Join(extra, ", "))
			}
			found = append(found, *g)
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return h.owned(ctx, &found[0], request)
	}
	arns := []string{}
	for _, g := range found {
		arns = append(arns, aws.ToString(g.EndpointGroupArn))
	}
	return "", awsapi.Ambiguous("custom routing endpoint groups", arns)
}

// owned sends the create of a lost create again, with its values and client token, once Find found the group with
// those values, and returns the group the create made. A destination the record has without protocols gets the
// group's: the token, not the values, shows whose group it is.
//
//   - The create made the group: AWS returns it for the token.
//   - Another writer made the group: AWS keeps one group of a listener in a Region, and answers
//     EndpointGroupAlreadyExistsException, so owned returns a conflict that says the create didn't make it
//     (native.Failure.NotMadeByCreate): a PUT gets 409, and a DELETE removes only the record.
//     AWS doesn't say how long it keeps a token, and a group the create made whose token AWS no longer keeps gets the
//     same answer, which is the safe one.
//   - AWS deleted the group since the search: AWS makes the group now, as the create's, so owned returns it, and UCP
//     manages it under the record. A deleted listener or accelerator took its groups with it, so AWS has none of the
//     create.
func (h *CustomRoutingEndpointGroup) owned(ctx context.Context, found *types.CustomRoutingEndpointGroup, request native.CreateRequest) (string, error) {
	destinations := sentDestinations(request.Properties)
	for i, d := range destinations {
		if len(d.Protocols) == 0 {
			j := slices.IndexFunc(found.DestinationDescriptions, func(have types.CustomRoutingDestinationDescription) bool { return samePorts(have, d) })
			for _, p := range found.DestinationDescriptions[j].Protocols {
				destinations[i].Protocols = append(destinations[i].Protocols, types.CustomRoutingProtocol(p))
			}
		}
	}
	arn := aws.ToString(found.EndpointGroupArn)
	g, err := h.create(ctx, awsapi.String(request.Properties, "ListenerArn"), awsapi.String(request.Properties, "EndpointGroupRegion"), destinations, request.ClientToken)
	switch {
	case awsapi.HasCode(err, codeGroupExists):
		return "", notMadeByCreate("AWS has the custom routing endpoint group %q with the interrupted create's listener, Region, and destinations, but "+
			"AWS refused that create sent again with its client token: %s. Another writer made the group, or AWS no longer keeps the token, so "+
			"UCP can't tell whether the interrupted create made it, and adopted nothing. Delete that group in AWS and retry, or delete this resource, which "+
			"removes only UCP's record and leaves the group in AWS, and deploy it with another listener or Region", arn, err.Error())
	case awsapi.HasCode(err, codeListenerNotFound, codeAcceleratorNotFound):
		return "", nil
	case err != nil:
		return "", err
	}
	return aws.ToString(g.EndpointGroupArn), nil
}

// Progress reads the endpoint group. A create or update is done once AWS reports its accelerator DEPLOYED, and a
// delete once AWS no longer has the group.
func (h *CustomRoutingEndpointGroup) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	_, acceleratorArn, err := endpointGroupListener(identifier)
	if err != nil {
		return native.Progress{}, err
	}
	if _, err := h.describe(ctx, identifier); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: "present", Waiting: "deleted"}, nil
	}
	return deployed(ctx, h.api, acceleratorArn)
}

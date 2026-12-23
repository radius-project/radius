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
	_ native.Handler   = (*CustomRoutingEndpointGroup)(nil)
	_ native.Finder    = (*CustomRoutingEndpointGroup)(nil)
	_ native.Validator = (*CustomRoutingEndpointGroup)(nil)

	// regionName is the form of an AWS Region's name.
	regionName = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)

	// subnetID is the form of a subnet ID, the ID of a custom routing endpoint.
	subnetID = regexp.MustCompile(`^subnet-[0-9a-f]+$`)
)

// CustomRoutingEndpointGroup serves AWS::GlobalAccelerator::CustomRoutingEndpointGroup: the endpoints of a custom
// routing listener in one Region, which are VPC subnets, and the destination ports of their EC2 instances. AWS makes it
// with CreateCustomRoutingEndpointGroup and assigns its identifier, EndpointGroupArn. A listener has at most one
// endpoint group in a Region, so Find looks for the group of the create's listener in its Region
// (native.RecoverBySearch). AWS has no call that changes the destination ports, so they and the listener and Region
// are create-only, and the endpoints change with AddCustomRoutingEndpoints and RemoveCustomRoutingEndpoints.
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

// addEndpoints adds the subnets to the group in one call, sent once: AWS answers a second attempt that the first
// applied with EndpointAlreadyExistsException.
func (h *CustomRoutingEndpointGroup) addEndpoints(ctx context.Context, arn string, ids []string) error {
	configurations := []types.CustomRoutingEndpointConfiguration{}
	for _, id := range ids {
		configurations = append(configurations, types.CustomRoutingEndpointConfiguration{EndpointId: aws.String(id)})
	}
	_, err := h.api.AddCustomRoutingEndpoints(ctx, &globalaccelerator.AddCustomRoutingEndpointsInput{EndpointGroupArn: aws.String(arn), EndpointConfigurations: configurations}, inAPIRegion, sendOnce)
	return err
}

// removeEndpoints removes the subnets from the group in one call, sent once: AWS answers a second attempt that the
// first applied with EndpointNotFoundException.
func (h *CustomRoutingEndpointGroup) removeEndpoints(ctx context.Context, arn string, ids []string) error {
	_, err := h.api.RemoveCustomRoutingEndpoints(ctx, &globalaccelerator.RemoveCustomRoutingEndpointsInput{EndpointGroupArn: aws.String(arn), EndpointIds: ids}, inAPIRegion, sendOnce)
	return err
}

// refused reports whether AWS answered a call that changes AWS with err and changed nothing.
func refused(err error) bool {
	var failure *native.Failure
	return errors.As(startError(err), &failure) && failure.Outcome == native.OutcomeRejected
}

// endpointFailure returns err, from a call after an earlier call of the change applied, as a failure whose outcome
// is partly applied, naming the subnets the change removed so far, which the group no longer has.
func endpointFailure(err error, removed []string) error {
	if len(removed) > 0 {
		err = fmt.Errorf("%w. The endpoint group no longer has the subnets Radius removed: %s", err, strings.Join(removed, ", "))
	}
	return partly(startError(err))
}

// changeEndpoints changes the group's endpoints from have to want, in batches of endpointBatch. It adds the new ones
// first, then removes the old ones, so a subnet AWS refuses leaves every old one in place. AWS answers an add with
// LimitExceededException when the listener has too few free ports for the old and the new endpoints at once, and
// then it removes the old ones first and adds the rest, as the AWS Load Balancer Controller does (see removeFirst).
// It returns the error of the first call as it is, and a native.Failure once a call changed AWS.
//
// UCP can stop between any two calls. The next attempt reads what AWS has, so it sends only the adds and removes still
// needed, except that it doesn't know which subnets an attempt that stopped in removeFirst removed, so it can't add
// them back when AWS then refuses a new one.
func (h *CustomRoutingEndpointGroup) changeEndpoints(ctx context.Context, arn string, have []string, want []string) error {
	remove := slices.DeleteFunc(slices.Clone(have), func(id string) bool { return slices.Contains(want, id) })
	add := slices.DeleteFunc(slices.Clone(want), func(id string) bool { return slices.Contains(have, id) })
	for i := 0; i < len(add); i += endpointBatch {
		err := h.addEndpoints(ctx, arn, add[i:min(i+endpointBatch, len(add))])
		switch {
		case err == nil:
			continue
		case awsapi.HasCode(err, codeLimitExceeded) && len(remove) > 0:
			return h.removeFirst(ctx, arn, remove, add[i:], i > 0, err)
		case i == 0:
			return err
		}
		return endpointFailure(err, nil)
	}
	for i := 0; i < len(remove); i += endpointBatch {
		if err := h.removeEndpoints(ctx, arn, remove[i:min(i+endpointBatch, len(remove))]); err != nil {
			if i == 0 && len(add) == 0 {
				return err
			}
			return endpointFailure(err, remove[:i])
		}
	}
	return nil
}

// removeFirst removes the subnets in remove, then adds those in add, after AWS answered the add of the first batch
// of add with limitErr, LimitExceededException. added is whether earlier batches were added. When AWS then refuses an
// add, or its answer is lost and the group doesn't have the batch, it adds the removed subnets back, so an add AWS
// refuses doesn't leave the group without them. AWS denies all traffic to a subnet it adds, even one it had before.
func (h *CustomRoutingEndpointGroup) removeFirst(ctx context.Context, arn string, remove []string, add []string, added bool, limitErr error) error {
	removed := []string{}
	for i := 0; i < len(remove); i += endpointBatch {
		batch := remove[i:min(i+endpointBatch, len(remove))]
		if err := h.removeEndpoints(ctx, arn, batch); err != nil {
			err = fmt.Errorf("AWS answered adding the subnets %s with %v, so Radius removed the subnets the template drops first, and removing %s failed: %w", strings.Join(add, ", "), limitErr, strings.Join(batch, ", "), err)
			if !added && len(removed) == 0 {
				return err
			}
			return endpointFailure(err, removed)
		}
		removed = append(removed, batch...)
	}
	for i := 0; i < len(add); i += endpointBatch {
		batch := add[i:min(i+endpointBatch, len(add))]
		err := h.addEndpoints(ctx, arn, batch)
		if err == nil {
			continue
		}
		if !refused(err) {
			g, readErr := h.describe(ctx, arn)
			if readErr != nil {
				return &native.Failure{
					Message: fmt.Sprintf("AWS's answer to adding the subnets %s was lost (%v), and reading the endpoint group failed: %v. The group may no longer have the subnets Radius "+
						"removed to free listener ports: %s. Deploy again.", strings.Join(batch, ", "), err, readErr, strings.Join(removed, ", ")),
					Throttled: awsapi.Throttled(readErr),
					Outcome:   native.OutcomePartial,
				}
			}
			if have := groupEndpoints(g); !slices.ContainsFunc(batch, func(id string) bool { return !slices.Contains(have, id) }) {
				continue
			}
		}
		return h.addBack(ctx, arn, removed, batch, err)
	}
	return nil
}

// addBack adds the subnets removeFirst removed back to the group, after AWS didn't add the subnets of batch with err.
func (h *CustomRoutingEndpointGroup) addBack(ctx context.Context, arn string, removed []string, batch []string, err error) error {
	for i := 0; i < len(removed); i += endpointBatch {
		if restoreErr := h.addEndpoints(ctx, arn, removed[i:min(i+endpointBatch, len(removed))]); restoreErr != nil {
			return &native.Failure{
				Message: fmt.Sprintf("AWS didn't add the subnets %s (%v), and adding back the subnets Radius removed to free listener ports failed: %v. The endpoint group "+
					"no longer has %s. Deploy again.", strings.Join(batch, ", "), err, restoreErr, strings.Join(removed[i:], ", ")),
				Throttled: awsapi.Throttled(restoreErr),
				Outcome:   native.OutcomePartial,
			}
		}
	}
	// The group has the subnets it had, but AWS denies their traffic again, so the outcome is partly applied. A
	// refusal is the request's fault, so UCP answers 400.
	var failure *native.Failure
	return &native.Failure{
		Message: fmt.Sprintf("AWS didn't add the subnets %s, so Radius added back the subnets it removed to free listener ports: %s. AWS denies all traffic to a subnet "+
			"it adds, so allow their traffic again: %v", strings.Join(batch, ", "), strings.Join(removed, ", "), err),
		ClientError: errors.As(startError(err), &failure) && failure.ClientError,
		Throttled:   awsapi.Throttled(err),
		Outcome:     native.OutcomePartial,
	}
}

// Create starts creating the endpoint group, sending the record's client token as the idempotency token, then adds
// its endpoints. A create sent again with the same values returns the first group, with the endpoints it has, so it
// adds only the others.
func (h *CustomRoutingEndpointGroup) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	t, err := checkEndpointGroup(request.Properties)
	if err != nil {
		return "", err
	}
	destinations := []types.CustomRoutingDestinationConfiguration{}
	for _, d := range t.destinations {
		protocols := []types.CustomRoutingProtocol{}
		for _, p := range d.protocols {
			protocols = append(protocols, types.CustomRoutingProtocol(p))
		}
		destinations = append(destinations, types.CustomRoutingDestinationConfiguration{FromPort: aws.Int32(d.FromPort), ToPort: aws.Int32(d.ToPort), Protocols: protocols})
	}
	out, err := h.api.CreateCustomRoutingEndpointGroup(ctx, &globalaccelerator.CreateCustomRoutingEndpointGroupInput{
		ListenerArn:               aws.String(t.listener),
		EndpointGroupRegion:       aws.String(t.region),
		DestinationConfigurations: destinations,
		IdempotencyToken:          aws.String(request.ClientToken),
	}, inAPIRegion)
	if err != nil {
		return "", startError(err)
	}
	arn := aws.ToString(out.EndpointGroup.EndpointGroupArn)
	if arn == "" {
		return "", fmt.Errorf("AWS created a custom routing endpoint group of %q but returned no ARN", t.listener)
	}
	if err := h.changeEndpoints(ctx, arn, groupEndpoints(out.EndpointGroup), t.endpoints); err != nil {
		return arn, partly(startError(err))
	}
	return arn, nil
}

// Update changes the group's endpoints to the template's, reading them first so it adds and removes only what
// differs. Every other property is create-only.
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
	return startError(h.changeEndpoints(ctx, request.Identifier, groupEndpoints(g), t.endpoints), codeEndpointGroupNotFound)
}

// Delete deletes the endpoint group, with its endpoints.
func (h *CustomRoutingEndpointGroup) Delete(ctx context.Context, region string, identifier string) error {
	if _, _, err := endpointGroupListener(identifier); err != nil {
		return err
	}
	_, err := h.api.DeleteCustomRoutingEndpointGroup(ctx, &globalaccelerator.DeleteCustomRoutingEndpointGroupInput{EndpointGroupArn: aws.String(identifier)}, inAPIRegion)
	return startError(err, codeEndpointGroupNotFound)
}

// sameDestinations reports whether the group has the destinations of properties, in any order. It reads properties
// leniently, as a lost create sent them: a record saved before UCP rejected "" can have empty protocols, which AWS
// never took, so a destination whose protocols are all empty matches on its ports alone.
func sameDestinations(g *types.CustomRoutingEndpointGroup, properties map[string]any) bool {
	list, _ := properties["DestinationConfigurations"].([]any)
	if len(list) != len(g.DestinationDescriptions) {
		return false
	}
	have := slices.Clone(g.DestinationDescriptions)
	for _, item := range list {
		m, _ := item.(map[string]any)
		from, _ := portOf(m["FromPort"])
		to, _ := portOf(m["ToPort"])
		protocols := slices.Sorted(slices.Values(slices.DeleteFunc(awsapi.Strings(m, "Protocols"), func(p string) bool { return p == "" })))
		i := slices.IndexFunc(have, func(d types.CustomRoutingDestinationDescription) bool {
			got := []string{}
			for _, p := range d.Protocols {
				got = append(got, string(p))
			}
			slices.Sort(got)
			return aws.ToInt32(d.FromPort) == from && aws.ToInt32(d.ToPort) == to && (len(protocols) == 0 || slices.Equal(got, protocols))
		})
		if i < 0 {
			return false
		}
		have = append(have[:i], have[i+1:]...)
	}
	return true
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

// Find returns the endpoint group of the create's listener in the create's Region with the create's destinations, or
// "" when AWS has none. A listener has at most one group in a Region. A group that also has endpoints the create
// doesn't list may be the create's, with endpoints added outside Radius, so it is a conflict rather than adopted. It
// reads the values leniently, as the create sent them, so a value UCP rejects now but saved before, such as an empty
// endpoint ID, doesn't stop it.
func (h *CustomRoutingEndpointGroup) Find(ctx context.Context, request native.CreateRequest) (string, error) {
	listener, region := awsapi.String(request.Properties, "ListenerArn"), awsapi.String(request.Properties, "EndpointGroupRegion")
	if len(listener) > maxArn || !listenerArnPattern.MatchString(listener) {
		// AWS took no create without a listener, so it has no group of this create.
		return "", nil
	}
	found := []string{}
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
			if aws.ToString(g.EndpointGroupRegion) != region || !sameDestinations(g, request.Properties) {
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
			found = append(found, arn)
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	}
	return "", awsapi.Ambiguous("custom routing endpoint groups", found)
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

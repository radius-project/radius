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
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const listenerType = "AWS::GlobalAccelerator::CustomRoutingListener"

// maxListenerRanges is how many port ranges a listener has at most.
const maxListenerRanges = 10

var (
	_ native.Handler   = (*CustomRoutingListener)(nil)
	_ native.Finder    = (*CustomRoutingListener)(nil)
	_ native.Validator = (*CustomRoutingListener)(nil)
)

// CustomRoutingListener serves AWS::GlobalAccelerator::CustomRoutingListener: the port ranges a custom routing
// accelerator takes connections on, made with CreateCustomRoutingListener. Its identifier is ListenerArn, which AWS
// assigns. AWS scopes the create's idempotency token to the call's values, and AWS can't tag a listener, so Find looks
// for the listener of the accelerator with the create's port ranges, which no other listener of the accelerator can
// overlap, and sends the create again to learn whether the create made it (native.RecoverBySearch).
// UpdateCustomRoutingListener only widens the port ranges, and the accelerator is create-only. AWS deletes a listener
// only once its endpoint groups are deleted, so Delete waits for them (native.NotReady).
type CustomRoutingListener struct {
	api API
}

// NewCustomRoutingListener returns the handler for Global Accelerator custom routing listeners.
func NewCustomRoutingListener(api API) *CustomRoutingListener {
	return &CustomRoutingListener{api: api}
}

// TypeName returns AWS::GlobalAccelerator::CustomRoutingListener.
func (h *CustomRoutingListener) TypeName() string {
	return listenerType
}

// Options returns how UCP uses the handler.
func (h *CustomRoutingListener) Options() native.Options {
	return native.Options{
		List:          native.ListNone,
		Recovery:      native.RecoverBySearch,
		FindMayCreate: true,
		CreateTimeout: timeout,
		UpdateTimeout: timeout,
		DeleteTimeout: timeout,
		ReadyTimeout:  readyTimeout,
	}
}

// Validate rejects a template AWS wouldn't take, before UCP saves anything.
func (h *CustomRoutingListener) Validate(properties map[string]any) error {
	_, _, err := checkListener(properties)
	return err
}

// checkListener returns the template's accelerator and port ranges, or a rejected client failure for a value AWS
// wouldn't take, so nothing is sent.
func checkListener(properties map[string]any) (string, []portRange, error) {
	arn, ok, err := stringProp(listenerType, properties, "AcceleratorArn", "the ARN of a custom routing accelerator")
	if err != nil {
		return "", nil, err
	}
	if !ok || len(arn) > maxArn || !acceleratorArnPattern.MatchString(arn) {
		return "", nil, invalid(listenerType, "AcceleratorArn must be the ARN of a custom routing accelerator")
	}
	ranges, _, err := portRangesOf(listenerType, properties, "PortRanges", 1, maxListenerRanges)
	if err != nil {
		return "", nil, err
	}
	return arn, ranges, nil
}

// listenerAccelerator returns the ARN of the accelerator of a listener, or a rejected client failure for an
// identifier that isn't the ARN of a listener.
func listenerAccelerator(identifier string) (string, error) {
	if err := checkArn(listenerType, "listener", identifier, listenerArnPattern); err != nil {
		return "", err
	}
	return listenerArnPattern.FindStringSubmatch(identifier)[1], nil
}

// describe returns the listener with the ARN, or ErrNotFound.
func (h *CustomRoutingListener) describe(ctx context.Context, arn string) (*types.CustomRoutingListener, error) {
	out, err := h.api.DescribeCustomRoutingListener(ctx, &globalaccelerator.DescribeCustomRoutingListenerInput{ListenerArn: aws.String(arn)}, inAPIRegion)
	if err != nil {
		return nil, awsapi.NotFound(err, codeListenerNotFound)
	}
	if out.Listener == nil {
		return nil, native.ErrNotFound
	}
	return out.Listener, nil
}

// listenerRanges returns a listener's port ranges.
func listenerRanges(l *types.CustomRoutingListener) []portRange {
	out := make([]portRange, 0, len(l.PortRanges))
	for _, r := range l.PortRanges {
		out = append(out, portRange{FromPort: aws.ToInt32(r.FromPort), ToPort: aws.ToInt32(r.ToPort)})
	}
	return out
}

// sdkRanges returns ranges in the SDK's form.
func sdkRanges(ranges []portRange) []types.PortRange {
	out := make([]types.PortRange, 0, len(ranges))
	for _, r := range ranges {
		out = append(out, types.PortRange{FromPort: aws.Int32(r.FromPort), ToPort: aws.Int32(r.ToPort)})
	}
	return out
}

// Read returns the listener's properties.
func (h *CustomRoutingListener) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	acceleratorArn, err := listenerAccelerator(identifier)
	if err != nil {
		return nil, err
	}
	l, err := h.describe(ctx, identifier)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ListenerArn":    aws.ToString(l.ListenerArn),
		"AcceleratorArn": acceleratorArn,
		"PortRanges":     rangeList(listenerRanges(l)),
	}, nil
}

// Create starts creating the listener, sending the record's client token as the idempotency token, so a create sent
// again with the same values returns the first listener.
func (h *CustomRoutingListener) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	acceleratorArn, ranges, err := checkListener(request.Properties)
	if err != nil {
		return "", err
	}
	arn, err := h.create(ctx, acceleratorArn, ranges, request.ClientToken)
	return arn, startError(err)
}

// create sends CreateCustomRoutingListener with the values and the client token as the idempotency token, and returns
// the listener's ARN, or AWS's error as it is.
func (h *CustomRoutingListener) create(ctx context.Context, acceleratorArn string, ranges []portRange, token string) (string, error) {
	out, err := h.api.CreateCustomRoutingListener(ctx, &globalaccelerator.CreateCustomRoutingListenerInput{
		AcceleratorArn:   aws.String(acceleratorArn),
		PortRanges:       sdkRanges(ranges),
		IdempotencyToken: aws.String(token),
	}, inAPIRegion)
	if err != nil {
		return "", err
	}
	arn := aws.ToString(out.Listener.ListenerArn)
	if arn == "" {
		return "", fmt.Errorf("AWS created a custom routing listener of %q but returned no ARN", acceleratorArn)
	}
	return arn, nil
}

// covers reports whether every port of have is in a range of want.
func covers(want []portRange, have []portRange) bool {
	for _, h := range have {
		for port := h.FromPort; ; {
			i := slices.IndexFunc(want, func(w portRange) bool { return w.FromPort <= port && port <= w.ToPort })
			if i < 0 {
				return false
			}
			if want[i].ToPort >= h.ToPort {
				break
			}
			port = want[i].ToPort + 1
		}
	}
	return true
}

// Update changes the listener's port ranges. AWS only widens them, so a template that leaves out a port the listener
// has is rejected before any call.
func (h *CustomRoutingListener) Update(ctx context.Context, request native.UpdateRequest) error {
	_, ranges, err := checkListener(request.Desired)
	if err != nil {
		return err
	}
	if _, err := listenerAccelerator(request.Identifier); err != nil {
		return err
	}
	l, err := h.describe(ctx, request.Identifier)
	if err != nil {
		return readError(err)
	}
	have := listenerRanges(l)
	if slices.Equal(sortRanges(have), sortRanges(ranges)) {
		return nil
	}
	if !covers(ranges, have) {
		return invalid(listenerType, "AWS only widens the port ranges of a listener, so PortRanges must keep every port the listener has: %s. Delete the listener and deploy again to narrow them", rangesText(have))
	}
	_, err = h.api.UpdateCustomRoutingListener(ctx, &globalaccelerator.UpdateCustomRoutingListenerInput{
		ListenerArn: aws.String(request.Identifier),
		PortRanges:  sdkRanges(ranges),
	}, inAPIRegion)
	return startError(err, codeListenerNotFound)
}

// Delete deletes the listener once AWS can: AWS deletes a listener only once its endpoint groups are deleted. Until
// then it returns native.NotReady, and UCP sends the delete again later.
func (h *CustomRoutingListener) Delete(ctx context.Context, region string, identifier string) error {
	if _, err := listenerAccelerator(identifier); err != nil {
		return err
	}
	groups, err := h.api.ListCustomRoutingEndpointGroups(ctx, &globalaccelerator.ListCustomRoutingEndpointGroupsInput{ListenerArn: aws.String(identifier), MaxResults: aws.Int32(1)}, inAPIRegion)
	if err != nil {
		return readError(awsapi.NotFound(err, codeListenerNotFound))
	}
	// A page can be empty and still have a NextToken, so either one means the listener may have endpoint groups.
	if len(groups.EndpointGroups) > 0 || aws.ToString(groups.NextToken) != "" {
		return &native.NotReady{Reason: fmt.Sprintf("the custom routing listener %q has endpoint groups, and AWS deletes a listener only once its endpoint groups are deleted", identifier)}
	}
	_, err = h.api.DeleteCustomRoutingListener(ctx, &globalaccelerator.DeleteCustomRoutingListenerInput{ListenerArn: aws.String(identifier)}, inAPIRegion)
	if awsapi.HasCode(err, codeEndpointGroupFound) && !awsapi.Retried(err) {
		return &native.NotReady{Reason: fmt.Sprintf("AWS can't delete the custom routing listener %q yet: %s", identifier, err.Error())}
	}
	return startError(err, codeListenerNotFound)
}

// List isn't supported: AWS lists listeners only of one accelerator.
func (h *CustomRoutingListener) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", listenerType)
}

// Find returns the listener of a lost create, or "" when AWS has none. It looks for the listener of the create's
// accelerator with exactly the create's port ranges. Listeners of one accelerator can't overlap, so at most one has
// them, and any other listener isn't the create's. A listener whose ranges include the create's but aren't the same may
// be the create's, widened outside Radius, so it is a conflict rather than adopted.
//
// The same ranges don't show that the create made the listener: another writer can make one with the same values. So
// Find sends the create again with the lost create's values and client token, which AWS keeps as the create's
// idempotency token (see owned). That may create the listener (Options.FindMayCreate), but only when AWS no longer has
// the one Find found.
func (h *CustomRoutingListener) Find(ctx context.Context, request native.CreateRequest) (string, error) {
	acceleratorArn, ranges, err := checkListener(request.Properties)
	if err != nil {
		// AWS took no create with these values, so it has no listener of this create.
		return "", nil
	}
	want := sortRanges(ranges)
	found := []string{}
	pages := globalaccelerator.NewListCustomRoutingListenersPaginator(h.api, &globalaccelerator.ListCustomRoutingListenersInput{AcceleratorArn: aws.String(acceleratorArn)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inAPIRegion)
		if awsapi.HasCode(err, codeAcceleratorNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		for i := range page.Listeners {
			l := &page.Listeners[i]
			have := listenerRanges(l)
			switch {
			case slices.Equal(sortRanges(have), want):
				found = append(found, aws.ToString(l.ListenerArn))
			case covers(have, ranges):
				// The create's listener widened outside Radius would look like this, and so would another listener.
				return "", conflict("AWS has the custom routing listener %q of %q, whose port ranges %s include the create's %s but aren't the same, so "+
					"UCP can't tell whether the interrupted create made it, and adopted nothing. Delete that listener, or deploy it under the alias with "+
					"its port ranges, then retry", aws.ToString(l.ListenerArn), acceleratorArn, rangesText(have), rangesText(ranges))
			}
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return h.owned(ctx, found[0], acceleratorArn, ranges, request.ClientToken)
	}
	return "", awsapi.Ambiguous("custom routing listeners", found)
}

// owned sends the create of a lost create again, with its values and client token, once Find found the listener arn
// with those values, and returns the listener the create made:
//
//   - The create made arn: AWS returns arn for the token.
//   - Another writer made arn: AWS can't make a second listener with the same ports, and answers
//     InvalidPortRangeException, so owned returns a conflict that says the create didn't make it
//     (native.Failure.NotMadeByCreate): a PUT gets 409, and a DELETE removes only the record. AWS doesn't
//     say how long it keeps a token, and a listener the create made whose token AWS no longer keeps gets the same
//     answer, which is the safe one.
//   - AWS deleted arn since the search: AWS makes the listener now, as the create's, so owned returns it, and UCP
//     manages it under the record. A deleted accelerator took its listeners with it, so AWS has none of the create.
func (h *CustomRoutingListener) owned(ctx context.Context, arn string, acceleratorArn string, ranges []portRange, token string) (string, error) {
	made, err := h.create(ctx, acceleratorArn, ranges, token)
	switch {
	case awsapi.HasCode(err, codeInvalidPortRange):
		return "", notMadeByCreate("AWS has the custom routing listener %q of %q with the interrupted create's port ranges %s, but AWS refused that create "+
			"sent again with its client token: %s. Another writer made the listener, or AWS no longer keeps the token, so UCP can't tell whether "+
			"the interrupted create made it, and adopted nothing. Delete that listener in AWS and retry, or delete this resource, which "+
			"removes only UCP's record and leaves the listener in AWS, and deploy it with other port ranges", arn, acceleratorArn, rangesText(ranges), err.Error())
	case awsapi.HasCode(err, codeAcceleratorNotFound):
		return "", nil
	}
	return made, err
}

// Progress reads the listener. A create or update is done once AWS reports its accelerator DEPLOYED, and a delete
// once AWS no longer has the listener.
func (h *CustomRoutingListener) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	acceleratorArn, err := listenerAccelerator(identifier)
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

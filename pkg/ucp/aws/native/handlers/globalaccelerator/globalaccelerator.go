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

// Package globalaccelerator has the native handlers for AWS Global Accelerator custom routing resources, which have
// no CloudFormation type. Global Accelerator serves its API only in us-west-2, so every call goes there, whatever the
// region of the request, and every identifier is an ARN that names one resource in the whole account.
package globalaccelerator

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

// API is the part of the Global Accelerator client the custom routing handlers use.
type API interface {
	CreateCustomRoutingAccelerator(ctx context.Context, params *globalaccelerator.CreateCustomRoutingAcceleratorInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.CreateCustomRoutingAcceleratorOutput, error)
	DescribeCustomRoutingAccelerator(ctx context.Context, params *globalaccelerator.DescribeCustomRoutingAcceleratorInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingAcceleratorOutput, error)
	UpdateCustomRoutingAccelerator(ctx context.Context, params *globalaccelerator.UpdateCustomRoutingAcceleratorInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.UpdateCustomRoutingAcceleratorOutput, error)
	DeleteCustomRoutingAccelerator(ctx context.Context, params *globalaccelerator.DeleteCustomRoutingAcceleratorInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.DeleteCustomRoutingAcceleratorOutput, error)
	ListCustomRoutingAccelerators(ctx context.Context, params *globalaccelerator.ListCustomRoutingAcceleratorsInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingAcceleratorsOutput, error)
	DescribeCustomRoutingAcceleratorAttributes(ctx context.Context, params *globalaccelerator.DescribeCustomRoutingAcceleratorAttributesInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingAcceleratorAttributesOutput, error)
	UpdateCustomRoutingAcceleratorAttributes(ctx context.Context, params *globalaccelerator.UpdateCustomRoutingAcceleratorAttributesInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.UpdateCustomRoutingAcceleratorAttributesOutput, error)
	ListTagsForResource(ctx context.Context, params *globalaccelerator.ListTagsForResourceInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.ListTagsForResourceOutput, error)
	TagResource(ctx context.Context, params *globalaccelerator.TagResourceInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.TagResourceOutput, error)
	UntagResource(ctx context.Context, params *globalaccelerator.UntagResourceInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.UntagResourceOutput, error)

	CreateCustomRoutingListener(ctx context.Context, params *globalaccelerator.CreateCustomRoutingListenerInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.CreateCustomRoutingListenerOutput, error)
	DescribeCustomRoutingListener(ctx context.Context, params *globalaccelerator.DescribeCustomRoutingListenerInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingListenerOutput, error)
	UpdateCustomRoutingListener(ctx context.Context, params *globalaccelerator.UpdateCustomRoutingListenerInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.UpdateCustomRoutingListenerOutput, error)
	DeleteCustomRoutingListener(ctx context.Context, params *globalaccelerator.DeleteCustomRoutingListenerInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.DeleteCustomRoutingListenerOutput, error)
	ListCustomRoutingListeners(ctx context.Context, params *globalaccelerator.ListCustomRoutingListenersInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingListenersOutput, error)

	CreateCustomRoutingEndpointGroup(ctx context.Context, params *globalaccelerator.CreateCustomRoutingEndpointGroupInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.CreateCustomRoutingEndpointGroupOutput, error)
	DescribeCustomRoutingEndpointGroup(ctx context.Context, params *globalaccelerator.DescribeCustomRoutingEndpointGroupInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingEndpointGroupOutput, error)
	DeleteCustomRoutingEndpointGroup(ctx context.Context, params *globalaccelerator.DeleteCustomRoutingEndpointGroupInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.DeleteCustomRoutingEndpointGroupOutput, error)
	ListCustomRoutingEndpointGroups(ctx context.Context, params *globalaccelerator.ListCustomRoutingEndpointGroupsInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingEndpointGroupsOutput, error)
	AddCustomRoutingEndpoints(ctx context.Context, params *globalaccelerator.AddCustomRoutingEndpointsInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.AddCustomRoutingEndpointsOutput, error)
	RemoveCustomRoutingEndpoints(ctx context.Context, params *globalaccelerator.RemoveCustomRoutingEndpointsInput, optFns ...func(*globalaccelerator.Options)) (*globalaccelerator.RemoveCustomRoutingEndpointsOutput, error)
}

// apiRegion is the only region that serves the Global Accelerator API. Every call goes there, whatever the region of
// the request, because accelerators are global and their ARNs have no region.
const apiRegion = "us-west-2"

// inAPIRegion is the option of every call: it sends the call to apiRegion.
var inAPIRegion = awsapi.InRegion[globalaccelerator.Options](apiRegion)

// sendOnce makes the SDK send a call once. Global Accelerator answers a second attempt of some calls that the first
// attempt applied with an error, such as enabling flow logs that are already on or adding an endpoint the group
// already has, which would read as AWS rejecting the change. A lost response instead reaches UCP as an unknown
// outcome, and the next deploy reads what AWS has.
func sendOnce(o *globalaccelerator.Options) {
	o.RetryMaxAttempts = 1
}

const (
	// maxArn is the longest ARN the API takes.
	maxArn = 255

	// timeout is how long UCP waits for each operation. A change took up to five minutes to deploy in runs against
	// real AWS.
	timeout = 30 * time.Minute

	// readyTimeout is how long UCP waits for AWS to take a delete that must wait, such as the delete of an
	// accelerator AWS is still deploying.
	readyTimeout = 30 * time.Minute
)

// The error codes the handlers act on.
const (
	codeAcceleratorNotFound   = "AcceleratorNotFoundException"
	codeListenerNotFound      = "ListenerNotFoundException"
	codeEndpointGroupNotFound = "EndpointGroupNotFoundException"
	codeNotDisabled           = "AcceleratorNotDisabledException"
	codeListenerFound         = "AssociatedListenerFoundException"
	codeEndpointGroupFound    = "AssociatedEndpointGroupFoundException"
	codeTransaction           = "TransactionInProgressException"
	codeInternal              = "InternalServiceErrorException"
	codeInvalid               = "InvalidArgumentException"
	codeInvalidPortRange      = "InvalidPortRangeException"
	codeEndpointExists        = "EndpointAlreadyExistsException"
	codeEndpointNotFound      = "EndpointNotFoundException"
	codeGroupExists           = "EndpointGroupAlreadyExistsException"
	codeLimitExceeded         = "LimitExceededException"
)

// statusDeployed is the status of an accelerator once AWS has deployed every change to it, its listeners, and its
// endpoint groups. It is IN_PROGRESS while a change is still deploying.
const statusDeployed = string(types.CustomRoutingAcceleratorStatusDeployed)

var (
	// acceleratorArnPattern is the form of an accelerator's ARN, whose ID is a UUID. Global Accelerator runs only in
	// the aws partition, and the ARN has no region. AWS answers InvalidArgumentException for an ID it can't parse, so
	// the handlers send only IDs of the form AWS assigns: 8 hex digits for a listener, and 12 for an endpoint group.
	acceleratorArnPattern = regexp.MustCompile(`^arn:aws:globalaccelerator::[0-9]{12}:accelerator/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

	// listenerArnPattern is the form of a listener's ARN. Its group is the accelerator's ARN.
	listenerArnPattern = regexp.MustCompile(`^(arn:aws:globalaccelerator::[0-9]{12}:accelerator/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/listener/[0-9a-f]{8}$`)

	// endpointGroupArnPattern is the form of an endpoint group's ARN. Its groups are the listener's ARN and the
	// accelerator's ARN.
	endpointGroupArnPattern = regexp.MustCompile(`^((arn:aws:globalaccelerator::[0-9]{12}:accelerator/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/listener/[0-9a-f]{8})/endpoint-group/[0-9a-f]{12}$`)
)

// invalid returns the rejected client failure of a template value the handler of typeName can't send.
func invalid(typeName string, format string, args ...any) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s: %s", typeName, fmt.Sprintf(format, args...)),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// conflict returns the failure of a lost create's search that found a resource that may or may not be the create's,
// which UCP answers with 409, adopting nothing.
func conflict(format string, args ...any) error {
	return &native.Failure{Message: fmt.Sprintf(format, args...), ClientError: true, Conflict: true, Outcome: native.OutcomeRejected}
}

// notMadeByCreate returns the conflict of a lost create's search that found a resource with the create's values, when
// AWS refused the create sent again with its client token, so the create didn't make it. UCP answers a PUT with 409,
// and a DELETE removes only the record, leaving the resource in AWS.
func notMadeByCreate(format string, args ...any) error {
	return &native.Failure{Message: fmt.Sprintf(format, args...), ClientError: true, Conflict: true, NotMadeByCreate: true, Outcome: native.OutcomeRejected}
}

// checkArn returns a rejected client failure when identifier isn't an ARN of the form pattern, so it is never sent.
func checkArn(typeName string, what string, identifier string, pattern *regexp.Regexp) error {
	if len(identifier) > maxArn || !pattern.MatchString(identifier) {
		return invalid(typeName, "%q is not the ARN of a custom routing %s", identifier, what)
	}
	return nil
}

// startError returns the error of a call that changes AWS as UCP reports it. AWS answers its own failure,
// InternalServiceErrorException, with HTTP status 400, so it stays as it is, an unknown outcome, rather than reading as
// AWS rejecting the call. Any other error goes through awsapi.Rejected, with notFound as not found.
func startError(err error, notFound ...string) error {
	if err == nil || awsapi.HasCode(err, codeInternal) {
		return err
	}
	return awsapi.Rejected(awsapi.NotFound(err, notFound...))
}

// readError returns the error of a read before a change as UCP reports it: a read changes nothing, so AWS's last
// answer decides (awsapi.RejectedRead), except for AWS's own failure, which stays as it is.
func readError(err error) error {
	if err == nil || awsapi.HasCode(err, codeInternal) || errors.Is(err, native.ErrNotFound) {
		return err
	}
	return awsapi.RejectedRead(err)
}

// busy reports whether err is AWS saying it is still processing another change, TransactionInProgressException, and
// no earlier attempt of the call may have started the change. AWS changed nothing, so the handler returns NotReady.
func busy(err error) bool {
	return awsapi.HasCode(err, codeTransaction) && !awsapi.Retried(err)
}

// accelerator returns the accelerator with the ARN, or ErrNotFound.
func accelerator(ctx context.Context, api API, arn string) (*types.CustomRoutingAccelerator, error) {
	out, err := api.DescribeCustomRoutingAccelerator(ctx, &globalaccelerator.DescribeCustomRoutingAcceleratorInput{AcceleratorArn: aws.String(arn)}, inAPIRegion)
	if err != nil {
		return nil, awsapi.NotFound(err, codeAcceleratorNotFound)
	}
	if out.Accelerator == nil {
		return nil, native.ErrNotFound
	}
	return out.Accelerator, nil
}

// deployed returns the progress of a change to the accelerator with the ARN, its listeners, or its endpoint groups:
// done once AWS reports the accelerator DEPLOYED, so the change is in effect. An accelerator AWS no longer has took
// its listeners and endpoint groups with it, so the progress is ErrNotFound.
func deployed(ctx context.Context, api API, arn string) (native.Progress, error) {
	a, err := accelerator(ctx, api, arn)
	if err != nil {
		return native.Progress{}, err
	}
	if status := string(a.Status); status != statusDeployed {
		return native.Progress{State: status, Waiting: statusDeployed}, nil
	}
	return native.Progress{Done: true, State: statusDeployed}, nil
}

// portRange is a range of ports, as the schemas give it.
type portRange struct {
	FromPort int32
	ToPort   int32
}

// maxPort is the highest port AWS takes.
const maxPort = 65535

// portOf returns v as a port when it is a whole number from 1 to maxPort.
func portOf(v any) (int32, bool) {
	var f float64
	switch n := v.(type) {
	case float64:
		f = n
	case int:
		f = float64(n)
	default:
		return 0, false
	}
	if f < 1 || f > maxPort || f != float64(int32(f)) {
		return 0, false
	}
	return int32(f), true
}

// portRangesOf returns the list property name of properties, each item an object with FromPort and ToPort from 1 to
// maxPort, FromPort no higher than ToPort, with from minItems to maxItems items. It also returns the items.
func portRangesOf(typeName string, properties map[string]any, name string, minItems int, maxItems int) ([]portRange, []map[string]any, error) {
	list, ok := properties[name].([]any)
	if !ok || len(list) < minItems || len(list) > maxItems {
		return nil, nil, invalid(typeName, "%s must be a list of %d to %d port ranges", name, minItems, maxItems)
	}
	out := make([]portRange, 0, len(list))
	items := make([]map[string]any, 0, len(list))
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, nil, invalid(typeName, "%s[%d] must be an object with FromPort and ToPort", name, i)
		}
		from, okFrom := portOf(m["FromPort"])
		to, okTo := portOf(m["ToPort"])
		if !okFrom || !okTo || from > to {
			return nil, nil, invalid(typeName, "%s[%d] must have FromPort and ToPort from 1 to %d, with FromPort no higher than ToPort", name, i, maxPort)
		}
		out = append(out, portRange{FromPort: from, ToPort: to})
		items = append(items, m)
	}
	return out, items, nil
}

// sortRanges returns the ranges sorted by FromPort, then ToPort, so two lists AWS may order differently compare.
func sortRanges(ranges []portRange) []portRange {
	out := slices.Clone(ranges)
	slices.SortFunc(out, func(a, b portRange) int {
		if a.FromPort != b.FromPort {
			return int(a.FromPort - b.FromPort)
		}
		return int(a.ToPort - b.ToPort)
	})
	return out
}

// rangeList returns ranges as a list property, sorted.
func rangeList(in []portRange) []any {
	out := make([]any, 0, len(in))
	for _, r := range sortRanges(in) {
		out = append(out, map[string]any{"FromPort": float64(r.FromPort), "ToPort": float64(r.ToPort)})
	}
	return out
}

// rangesText returns ranges as a message shows them, sorted, such as "5000-5099, 6000-6009".
func rangesText(in []portRange) string {
	out := make([]string, 0, len(in))
	for _, r := range sortRanges(in) {
		out = append(out, fmt.Sprintf("%d-%d", r.FromPort, r.ToPort))
	}
	return strings.Join(out, ", ")
}

// stringProp returns the string property name of properties and whether it is set. A value that isn't a string, or
// is "", is a rejected client failure that says what it must be.
func stringProp(typeName string, properties map[string]any, name string, want string) (string, bool, error) {
	v, ok := properties[name]
	if !ok || v == nil {
		return "", false, nil
	}
	s, isString := v.(string)
	switch {
	case !isString:
		return "", false, invalid(typeName, "%s must be %s", name, want)
	case s == "":
		return "", false, awsapi.Empty(name, want)
	}
	return s, true, nil
}

// boolProp returns the boolean property name of properties, or nil when it isn't set. A value that isn't a boolean is
// a rejected client failure.
func boolProp(typeName string, properties map[string]any, name string) (*bool, error) {
	v, ok := properties[name]
	if !ok || v == nil {
		return nil, nil
	}
	b, isBool := v.(bool)
	if !isBool {
		return nil, invalid(typeName, "%s must be true or false", name)
	}
	return &b, nil
}

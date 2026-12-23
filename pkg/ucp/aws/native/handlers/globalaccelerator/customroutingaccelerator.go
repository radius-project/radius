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
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const acceleratorType = "AWS::GlobalAccelerator::CustomRoutingAccelerator"

var (
	_ native.Handler        = (*CustomRoutingAccelerator)(nil)
	_ native.Finder         = (*CustomRoutingAccelerator)(nil)
	_ native.Cleaner        = (*CustomRoutingAccelerator)(nil)
	_ native.Validator      = (*CustomRoutingAccelerator)(nil)
	_ native.RecordReader   = (*CustomRoutingAccelerator)(nil)
	_ native.UpdatePreparer = (*CustomRoutingAccelerator)(nil)

	// acceleratorName is the form of a name AWS takes. AWS's reference says a name has only letters, digits, and
	// hyphens and doesn't start or end with a hyphen, but in runs against real AWS, CreateCustomRoutingAccelerator and
	// UpdateCustomRoutingAccelerator also took periods and underscores anywhere, and a hyphen or period at either end.
	acceleratorName = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

	// bucketName is the form of an S3 bucket name.
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

const (
	// maxTags is how many tags AWS allows on an accelerator. Radius keeps up to two of its own on it: the create's
	// awsapi.OperationTag, until Cleanup removes it, and disableTag.
	maxTags = 50

	// radiusTags is how many of maxTags Radius may use.
	radiusTags = 2

	// disableTag is the tag a delete puts on an accelerator before it disables it. A delete that waits for AWS to
	// deploy the disable can be replaced by a deploy of the template, which then finds the accelerator disabled. While
	// the tag is there, ReadRecorded reports Name as unknown, so that deploy sends an update even when the template is
	// unchanged, and Update sets Enabled to the template's value, true when the template leaves it out, and removes
	// the tag. An accelerator that already has maxTags tags is disabled without it (see disable).
	disableTag = "radius-disabled-for-delete"

	// maxPrefix is the longest flow logs prefix AWS took in a run against real AWS.
	maxPrefix = 1024

	// maxIPAddresses is how many static IPv4 addresses an accelerator has.
	maxIPAddresses = 2

	// ipv4 is the only IP address type of a custom routing accelerator.
	ipv4 = string(types.IpAddressTypeIpv4)
)

// CustomRoutingAccelerator serves AWS::GlobalAccelerator::CustomRoutingAccelerator: a custom routing accelerator, made
// with CreateCustomRoutingAccelerator, with its flow logs settings and tags. Its identifier is AcceleratorArn, which AWS
// assigns. AWS scopes the create's idempotency token to the call's values, so a create sent again with another name
// makes a second accelerator. So the create also tags the accelerator with the record's client token, and Find looks
// for that tag (native.RecoverBySearch). AWS deletes only a disabled accelerator with no listeners whose last change is
// deployed, so Delete disables it first and waits as for a busy parent (native.NotReady), marking it with disableTag so
// a deploy that replaces the waiting delete enables it again.
type CustomRoutingAccelerator struct {
	api API
}

// NewCustomRoutingAccelerator returns the handler for Global Accelerator custom routing accelerators.
func NewCustomRoutingAccelerator(api API) *CustomRoutingAccelerator {
	return &CustomRoutingAccelerator{api: api}
}

// TypeName returns AWS::GlobalAccelerator::CustomRoutingAccelerator.
func (h *CustomRoutingAccelerator) TypeName() string {
	return acceleratorType
}

// Options returns how UCP uses the handler.
func (h *CustomRoutingAccelerator) Options() native.Options {
	return native.Options{
		List:          native.ListRegion,
		Recovery:      native.RecoverBySearch,
		CreateTimeout: timeout,
		UpdateTimeout: timeout,
		DeleteTimeout: timeout,
		ReadyTimeout:  readyTimeout,
	}
}

// acceleratorTemplate is a template's values, checked.
type acceleratorTemplate struct {
	name          string
	ipAddressType string
	ipAddresses   []string
	enabled       bool
	flowLogs      bool
	bucket        string
	prefix        string
	tags          []awsapi.Tag
}

// Validate rejects a template AWS wouldn't take, before UCP saves anything.
func (h *CustomRoutingAccelerator) Validate(properties map[string]any) error {
	_, err := checkAccelerator(properties)
	return err
}

// checkAccelerator returns the template's values, or a rejected client failure for one AWS wouldn't take, so nothing
// is sent.
func checkAccelerator(properties map[string]any) (acceleratorTemplate, error) {
	t := acceleratorTemplate{enabled: true}
	var err error
	var ok bool
	if t.name, ok, err = stringProp(acceleratorType, properties, "Name", "a name of up to 64 letters, digits, periods, underscores, and hyphens"); err != nil {
		return t, err
	} else if !ok || !acceleratorName.MatchString(t.name) {
		return t, invalid(acceleratorType, "Name must be a name of up to 64 letters, digits, periods, underscores, and hyphens")
	}
	if t.ipAddressType, ok, err = stringProp(acceleratorType, properties, "IpAddressType", ipv4); err != nil {
		return t, err
	} else if ok && t.ipAddressType != ipv4 {
		return t, invalid(acceleratorType, "IpAddressType must be %s, the only IP address type of a custom routing accelerator", ipv4)
	}
	if t.ipAddresses, err = ipAddressesOf(properties); err != nil {
		return t, err
	}
	enabled, err := boolProp(acceleratorType, properties, "Enabled")
	if err != nil {
		return t, err
	}
	t.enabled = enabled == nil || *enabled
	flowLogs, err := boolProp(acceleratorType, properties, "FlowLogsEnabled")
	if err != nil {
		return t, err
	}
	t.flowLogs = flowLogs != nil && *flowLogs
	bucket, hasBucket, err := stringProp(acceleratorType, properties, "FlowLogsS3Bucket", "the name of an S3 bucket")
	if err != nil {
		return t, err
	}
	if hasBucket && !bucketName.MatchString(bucket) {
		return t, invalid(acceleratorType, "FlowLogsS3Bucket must be the name of an S3 bucket")
	}
	prefix, hasPrefix, err := stringProp(acceleratorType, properties, "FlowLogsS3Prefix", "a prefix of up to 1024 characters")
	if err != nil {
		return t, err
	}
	if utf8.RuneCountInString(prefix) > maxPrefix {
		return t, invalid(acceleratorType, "FlowLogsS3Prefix must be a prefix of up to %d characters", maxPrefix)
	}
	switch {
	case t.flowLogs && (!hasBucket || !hasPrefix):
		return t, invalid(acceleratorType, "FlowLogsS3Bucket and FlowLogsS3Prefix must be set when FlowLogsEnabled is true")
	case !t.flowLogs && (hasBucket || hasPrefix):
		// AWS keeps the bucket and prefix of flow logs that are off, but reports and uses them only while they are on.
		return t, invalid(acceleratorType, "FlowLogsS3Bucket and FlowLogsS3Prefix can be set only when FlowLogsEnabled is true")
	}
	t.bucket, t.prefix = bucket, prefix
	if t.tags, err = tagsOf(properties); err != nil {
		return t, err
	}
	return t, nil
}

// ipAddressesOf returns the template's IpAddresses: at most two IPv4 addresses from the account's own address pools.
func ipAddressesOf(properties map[string]any) ([]string, error) {
	v, ok := properties["IpAddresses"]
	if !ok || v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok || len(list) > maxIPAddresses {
		return nil, invalid(acceleratorType, "IpAddresses must be a list of at most %d IPv4 addresses", maxIPAddresses)
	}
	out := []string{}
	for _, item := range list {
		s, _ := item.(string)
		if addr, err := netip.ParseAddr(s); err != nil || !addr.Is4() || slices.Contains(out, s) {
			return nil, invalid(acceleratorType, "IpAddresses must be a list of at most %d different IPv4 addresses, such as 192.0.2.10", maxIPAddresses)
		}
		out = append(out, s)
	}
	return out, nil
}

// tagsOf returns the template's Tags. AWS takes keys of 1 to 128 characters and values of up to 256, counting
// characters rather than bytes, and keeps keys that start with aws: for itself.
func tagsOf(properties map[string]any) ([]awsapi.Tag, error) {
	v, ok := properties["Tags"]
	if !ok || v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, invalid(acceleratorType, "Tags must be a list of objects with Key and Value")
	}
	keys := []string{}
	for _, item := range list {
		m, _ := item.(map[string]any)
		key, keyOK := m["Key"].(string)
		value, valueOK := m["Value"].(string)
		switch {
		case !keyOK || !valueOK || utf8.RuneCountInString(key) < 1 || utf8.RuneCountInString(key) > 128 || utf8.RuneCountInString(value) > 256:
			return nil, invalid(acceleratorType, "each tag must have a Key of 1 to 128 characters and a Value of up to 256")
		case strings.HasPrefix(strings.ToLower(key), "aws:"):
			return nil, invalid(acceleratorType, "AWS keeps tag keys that start with aws: for itself, so Tags can't set %q", key)
		case slices.Contains(keys, key):
			return nil, invalid(acceleratorType, "Tags sets the key %q more than once", key)
		}
		keys = append(keys, key)
	}
	if err := awsapi.ReservedTags(properties, awsapi.OperationTag, disableTag); err != nil {
		return nil, err
	}
	if err := awsapi.TagLimit(properties, maxTags, radiusTags, "a Global Accelerator accelerator"); err != nil {
		return nil, err
	}
	return awsapi.Tags(properties), nil
}

// attributes returns the accelerator's flow logs settings.
func (h *CustomRoutingAccelerator) attributes(ctx context.Context, arn string) (*types.CustomRoutingAcceleratorAttributes, error) {
	out, err := h.api.DescribeCustomRoutingAcceleratorAttributes(ctx, &globalaccelerator.DescribeCustomRoutingAcceleratorAttributesInput{AcceleratorArn: aws.String(arn)}, inAPIRegion)
	if err != nil {
		return nil, awsapi.NotFound(err, codeAcceleratorNotFound)
	}
	if out.AcceleratorAttributes == nil {
		return &types.CustomRoutingAcceleratorAttributes{}, nil
	}
	return out.AcceleratorAttributes, nil
}

// tags returns the accelerator's tags, including the operation tag.
func (h *CustomRoutingAccelerator) tags(ctx context.Context, arn string) ([]types.Tag, error) {
	out, err := h.api.ListTagsForResource(ctx, &globalaccelerator.ListTagsForResourceInput{ResourceArn: aws.String(arn)}, inAPIRegion)
	if err != nil {
		return nil, awsapi.NotFound(err, codeAcceleratorNotFound)
	}
	return out.Tags, nil
}

// acceleratorProperties returns the properties of the accelerator, its flow logs settings, and its tags. AWS keeps the
// bucket and prefix of flow logs that are off, so they are left out then.
func acceleratorProperties(a *types.CustomRoutingAccelerator, attrs *types.CustomRoutingAcceleratorAttributes, tags []types.Tag) map[string]any {
	p := map[string]any{
		"AcceleratorArn":  aws.ToString(a.AcceleratorArn),
		"Name":            aws.ToString(a.Name),
		"Enabled":         aws.ToBool(a.Enabled),
		"FlowLogsEnabled": aws.ToBool(attrs.FlowLogsEnabled),
	}
	if s := string(a.IpAddressType); s != "" {
		p["IpAddressType"] = s
	}
	if s := aws.ToString(a.DnsName); s != "" {
		p["DnsName"] = s
	}
	addresses := []any{}
	for _, set := range a.IpSets {
		if set.IpAddressFamily == types.IpAddressFamilyIPv4 {
			for _, ip := range set.IpAddresses {
				addresses = append(addresses, ip)
			}
		}
	}
	if len(addresses) > 0 {
		p["Ipv4Addresses"] = addresses
	}
	if aws.ToBool(attrs.FlowLogsEnabled) {
		if s := aws.ToString(attrs.FlowLogsS3Bucket); s != "" {
			p["FlowLogsS3Bucket"] = s
		}
		if s := aws.ToString(attrs.FlowLogsS3Prefix); s != "" {
			p["FlowLogsS3Prefix"] = s
		}
	}
	if list := awsapi.TagListOf(tags, disableTag); list != nil {
		p["Tags"] = list
	}
	return p
}

// properties reads the accelerator's flow logs settings and tags, and returns its properties and whether a delete
// disabled it (disableTag).
func (h *CustomRoutingAccelerator) properties(ctx context.Context, a *types.CustomRoutingAccelerator) (map[string]any, bool, error) {
	arn := aws.ToString(a.AcceleratorArn)
	attrs, err := h.attributes(ctx, arn)
	if err != nil {
		return nil, false, err
	}
	tags, err := h.tags(ctx, arn)
	if err != nil {
		return nil, false, err
	}
	return acceleratorProperties(a, attrs, tags), hasTag(tags, disableTag), nil
}

// hasTag reports whether tags have the key.
func hasTag(tags []types.Tag, key string) bool {
	return slices.ContainsFunc(tags, func(t types.Tag) bool { return aws.ToString(t.Key) == key })
}

// Read returns the accelerator's properties.
func (h *CustomRoutingAccelerator) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	if err := checkArn(acceleratorType, "accelerator", identifier, acceleratorArnPattern); err != nil {
		return nil, err
	}
	a, err := accelerator(ctx, h.api, identifier)
	if err != nil {
		return nil, err
	}
	p, _, err := h.properties(ctx, a)
	return p, err
}

// ReadRecorded returns the accelerator's properties, as Read does. While a delete's disableTag is on the accelerator,
// it reports Name as unknown, so the next deploy of the template sends an update, which enables the accelerator again
// when the template enables it, even when the template leaves Enabled out and is otherwise unchanged.
func (h *CustomRoutingAccelerator) ReadRecorded(ctx context.Context, region string, identifier string, recorded map[string]any) (map[string]any, []string, error) {
	if err := checkArn(acceleratorType, "accelerator", identifier, acceleratorArnPattern); err != nil {
		return nil, nil, err
	}
	a, err := accelerator(ctx, h.api, identifier)
	if err != nil {
		return nil, nil, err
	}
	p, disabled, err := h.properties(ctx, a)
	if err != nil || !disabled {
		return p, nil, err
	}
	delete(p, "Name")
	return p, []string{"Name"}, nil
}

// Create starts creating the accelerator, tagged with the record's client token, which it also sends as the
// idempotency token, and turns its flow logs on when the template does.
func (h *CustomRoutingAccelerator) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	t, err := checkAccelerator(request.Properties)
	if err != nil {
		return "", err
	}
	tags := append(awsapi.SDKTags[types.Tag](t.tags), types.Tag{Key: aws.String(awsapi.OperationTag), Value: aws.String(request.ClientToken)})
	input := &globalaccelerator.CreateCustomRoutingAcceleratorInput{
		Name:             aws.String(t.name),
		Enabled:          aws.Bool(t.enabled),
		IdempotencyToken: aws.String(request.ClientToken),
		IpAddresses:      t.ipAddresses,
		Tags:             tags,
	}
	if t.ipAddressType != "" {
		input.IpAddressType = types.IpAddressType(t.ipAddressType)
	}
	out, err := h.api.CreateCustomRoutingAccelerator(ctx, input, inAPIRegion)
	if err != nil {
		if busy(err) {
			return "", &native.NotReady{Reason: "AWS is processing another change to Global Accelerator: " + err.Error()}
		}
		return "", startError(err)
	}
	arn := aws.ToString(out.Accelerator.AcceleratorArn)
	if arn == "" {
		return "", fmt.Errorf("AWS created a custom routing accelerator named %q but returned no ARN", t.name)
	}
	if !t.flowLogs {
		return arn, nil
	}
	calls, err := h.flowLogCalls(ctx, arn, t, nil)
	if err == nil {
		err = awsapi.Calls(calls...)
	}
	if err != nil {
		return arn, partly(startError(err))
	}
	return arn, nil
}

// partly returns the failure of a call that failed after an earlier call of the operation changed AWS.
func partly(err error) error {
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome != native.OutcomeRejected {
		return err
	}
	return &native.Failure{Message: err.Error(), ClientError: failure != nil && failure.ClientError, Throttled: awsapi.Throttled(err), Outcome: native.OutcomePartial}
}

// flowLogCalls returns the calls that change the accelerator's flow logs to the template's, reading them first. AWS
// changes the bucket or prefix of flow logs that are on only by turning them off and on again: a call that turns on
// flow logs that are already on fails, even with the same values. So a change of destination is one call that turns
// them off, then on with the template's destination, sent once, and, when AWS doesn't turn that on, on again with the
// earlier destination, so a bucket AWS refuses never leaves the accelerator without flow logs. prior is where flow
// logs were on before the update started (UpdateState), or nil, so an attempt of the update that finds them off,
// because an earlier attempt turned them off and stopped, also puts them back there when AWS refuses the new one.
func (h *CustomRoutingAccelerator) flowLogCalls(ctx context.Context, arn string, t acceleratorTemplate, prior *flowLogState) ([]func() error, error) {
	attrs, err := h.attributes(ctx, arn)
	if err != nil {
		return nil, err
	}
	on := aws.ToBool(attrs.FlowLogsEnabled)
	old := flowLogState{bucket: aws.ToString(attrs.FlowLogsS3Bucket), prefix: aws.ToString(attrs.FlowLogsS3Prefix)}
	want := flowLogState{bucket: t.bucket, prefix: t.prefix}
	switch {
	case on && t.flowLogs && old == want, !on && !t.flowLogs:
		return nil, nil
	case on && !t.flowLogs:
		return []func() error{func() error { return h.setFlowLogs(ctx, arn, nil) }}, nil
	case on:
		return []func() error{func() error { return h.moveFlowLogs(ctx, arn, old, want, false) }}, nil
	case prior != nil && *prior != want:
		return []func() error{func() error { return h.moveFlowLogs(ctx, arn, *prior, want, true) }}, nil
	}
	return []func() error{func() error { return h.setFlowLogs(ctx, arn, &want) }}, nil
}

// flowLogUpdateState is the update state (native.UpdatePreparer): where flow logs were on before the update.
type flowLogUpdateState struct {
	FlowLogsS3Bucket string
	FlowLogsS3Prefix string
}

// UpdateState returns where the accelerator's flow logs are on before the update, or "" when they are off. UCP saves
// it with the update's token and passes it to every attempt of the update, so an attempt that finds flow logs off,
// because an earlier attempt turned them off to change their destination and then stopped, can turn them on again
// there when AWS refuses the new destination.
func (h *CustomRoutingAccelerator) UpdateState(ctx context.Context, region string, identifier string, _ map[string]any) (string, error) {
	if err := checkArn(acceleratorType, "accelerator", identifier, acceleratorArnPattern); err != nil {
		return "", err
	}
	attrs, err := h.attributes(ctx, identifier)
	if err != nil {
		return "", readError(err)
	}
	if !aws.ToBool(attrs.FlowLogsEnabled) {
		return "", nil
	}
	b, err := json.Marshal(flowLogUpdateState{FlowLogsS3Bucket: aws.ToString(attrs.FlowLogsS3Bucket), FlowLogsS3Prefix: aws.ToString(attrs.FlowLogsS3Prefix)})
	return string(b), err
}

// priorFlowLogs returns where flow logs were on before the update, from its state, or nil when they were off or the
// state doesn't say.
func priorFlowLogs(state string) *flowLogState {
	var saved flowLogUpdateState
	if state == "" || json.Unmarshal([]byte(state), &saved) != nil || saved.FlowLogsS3Bucket == "" || saved.FlowLogsS3Prefix == "" {
		return nil
	}
	return &flowLogState{bucket: saved.FlowLogsS3Bucket, prefix: saved.FlowLogsS3Prefix}
}

// UpdateProgress reads the accelerator, as Progress does for an update. The state matters only to the update's calls.
func (h *CustomRoutingAccelerator) UpdateProgress(ctx context.Context, region string, identifier string, _ string) (native.Progress, error) {
	return h.Progress(ctx, region, identifier, native.OperationUpdate)
}

// flowLogState is a destination of flow logs.
type flowLogState struct {
	bucket string
	prefix string
}

// setFlowLogs turns the accelerator's flow logs on with the destination, or off when it is nil. Turning them on is
// sent once, because AWS answers a second attempt that the first applied with an error.
func (h *CustomRoutingAccelerator) setFlowLogs(ctx context.Context, arn string, to *flowLogState) error {
	input := &globalaccelerator.UpdateCustomRoutingAcceleratorAttributesInput{AcceleratorArn: aws.String(arn), FlowLogsEnabled: aws.Bool(to != nil)}
	opts := []func(*globalaccelerator.Options){inAPIRegion}
	if to != nil {
		input.FlowLogsS3Bucket, input.FlowLogsS3Prefix = aws.String(to.bucket), aws.String(to.prefix)
		opts = append(opts, sendOnce)
	}
	_, err := h.api.UpdateCustomRoutingAcceleratorAttributes(ctx, input, opts...)
	return err
}

// moveFlowLogs moves flow logs from old to want, first turning them off unless off says an earlier attempt already
// did. When AWS refuses want, or its answer is lost and a read doesn't show want, it turns them on with old again, so
// the accelerator keeps logging where it did.
func (h *CustomRoutingAccelerator) moveFlowLogs(ctx context.Context, arn string, old flowLogState, want flowLogState, off bool) error {
	if !off {
		if err := h.setFlowLogs(ctx, arn, nil); err != nil {
			return err
		}
	}
	err := h.setFlowLogs(ctx, arn, &want)
	if err == nil {
		return nil
	}
	var failure *native.Failure
	refused := errors.As(startError(err), &failure) && failure.Outcome == native.OutcomeRejected
	if !refused {
		attrs, readErr := h.attributes(ctx, arn)
		switch {
		case readErr != nil:
			return &native.Failure{Message: fmt.Sprintf("AWS's answer to turning on flow logs to %s/%s was lost (%v), and reading them failed: %v. Deploy again.", want.bucket, want.prefix, err, readErr), Throttled: awsapi.Throttled(readErr), Outcome: native.OutcomeUnknown}
		case aws.ToBool(attrs.FlowLogsEnabled):
			if (flowLogState{bucket: aws.ToString(attrs.FlowLogsS3Bucket), prefix: aws.ToString(attrs.FlowLogsS3Prefix)}) == want {
				return nil
			}
			return &native.Failure{Message: fmt.Sprintf("AWS's answer to turning on flow logs to %s/%s was lost (%v), and AWS now writes them to %s/%s. Deploy again.", want.bucket, want.prefix, err, aws.ToString(attrs.FlowLogsS3Bucket), aws.ToString(attrs.FlowLogsS3Prefix)), Outcome: native.OutcomeUnknown}
		}
	}
	if restoreErr := h.setFlowLogs(ctx, arn, &old); restoreErr != nil {
		return &native.Failure{
			Message:   fmt.Sprintf("AWS didn't turn on flow logs to %s/%s (%v), and turning them on again to %s/%s failed: %v. Flow logs are off. Deploy again.", want.bucket, want.prefix, err, old.bucket, old.prefix, restoreErr),
			Throttled: awsapi.Throttled(restoreErr),
			Outcome:   native.OutcomePartial,
		}
	}
	// Flow logs are on as they were, but they were off for a moment, so the outcome is partly applied: the next
	// deploy reads AWS and sends what is still needed. A refusal is the request's fault, so UCP answers 400.
	return &native.Failure{
		Message:     fmt.Sprintf("AWS didn't turn on flow logs to %s/%s, so Radius turned them on again to %s/%s: %v", want.bucket, want.prefix, old.bucket, old.prefix, err),
		ClientError: refused && failure.ClientError,
		Throttled:   awsapi.Throttled(err),
		Outcome:     native.OutcomePartial,
	}
}

// touches reports whether the patch of request changes one of the top-level properties, or replaces every property.
func touches(request native.UpdateRequest, names ...string) bool {
	return slices.ContainsFunc(request.Patch, func(op jsondiff.Operation) bool {
		return op.Path == "" || slices.ContainsFunc(names, func(name string) bool {
			return op.Path == "/"+name || strings.HasPrefix(op.Path, "/"+name+"/")
		})
	})
}

// Update changes what the patch changes: the accelerator's name, whether it is enabled, its flow logs, and its tags.
// A property the patch leaves alone stays as AWS has it, such as flow logs or tags set outside Radius, and a property
// the patch removes goes back to AWS's default: enabled, flow logs off, or no tags but Radius's own. It reads AWS
// first, so it sends only what differs. IpAddresses is create-only, and IpAddressType has one value. While a delete's
// disableTag is on the accelerator, it also sets Enabled to the template's value, and removes the tag.
func (h *CustomRoutingAccelerator) Update(ctx context.Context, request native.UpdateRequest) error {
	t, err := checkAccelerator(request.Desired)
	if err != nil {
		return err
	}
	arn := request.Identifier
	if err := checkArn(acceleratorType, "accelerator", arn, acceleratorArnPattern); err != nil {
		return err
	}
	a, err := accelerator(ctx, h.api, arn)
	if err != nil {
		return readError(err)
	}
	current, err := h.tags(ctx, arn)
	if err != nil {
		return readError(err)
	}
	disabled := hasTag(current, disableTag)
	// Flow logs go first, so a destination AWS refuses stops the update before it changes anything else.
	calls := []func() error{}
	if touches(request, "FlowLogsEnabled", "FlowLogsS3Bucket", "FlowLogsS3Prefix") {
		flowLogs, err := h.flowLogCalls(ctx, arn, t, priorFlowLogs(request.State))
		if err != nil {
			return readError(err)
		}
		calls = append(calls, flowLogs...)
	}
	input := &globalaccelerator.UpdateCustomRoutingAcceleratorInput{AcceleratorArn: aws.String(arn)}
	if touches(request, "Name") && t.name != aws.ToString(a.Name) {
		input.Name = aws.String(t.name)
	}
	if (touches(request, "Enabled") || disabled) && t.enabled != aws.ToBool(a.Enabled) {
		input.Enabled = aws.Bool(t.enabled)
	}
	if input.Name != nil || input.Enabled != nil {
		calls = append(calls, func() error {
			_, err := h.api.UpdateCustomRoutingAccelerator(ctx, input, inAPIRegion)
			return err
		})
	}
	calls = append(calls, h.tagCalls(ctx, arn, current, t.tags, touches(request, "Tags"), disabled)...)
	err = awsapi.Calls(calls...)
	if busy(err) {
		return &native.NotReady{Reason: fmt.Sprintf("AWS is processing another change to the custom routing accelerator %q: %s", arn, err.Error())}
	}
	return startError(err, codeAcceleratorNotFound)
}

// tagCalls returns the calls that change the accelerator's tags from current to desired when retag is true, leaving
// Radius's own tags, and that remove disableTag when clear is true, after the calls before them enabled the
// accelerator. When the tags to add would take the accelerator over maxTags, it removes first.
func (h *CustomRoutingAccelerator) tagCalls(ctx context.Context, arn string, current []types.Tag, desired []awsapi.Tag, retag bool, clear bool) []func() error {
	var set []awsapi.Tag
	var remove []string
	if retag {
		var have []awsapi.Tag
		for _, tag := range current {
			if key := aws.ToString(tag.Key); key != awsapi.OperationTag && key != disableTag && !strings.HasPrefix(key, "aws:") {
				have = append(have, awsapi.Tag{Key: key, Value: aws.ToString(tag.Value)})
			}
		}
		set, remove = awsapi.TagChanges(have, desired)
	}
	if clear {
		remove = append(remove, disableTag)
	}
	added := 0
	for _, tag := range set {
		if !hasTag(current, tag.Key) {
			added++
		}
	}
	tagging := func() error {
		_, err := h.api.TagResource(ctx, &globalaccelerator.TagResourceInput{ResourceArn: aws.String(arn), Tags: awsapi.SDKTags[types.Tag](set)}, inAPIRegion)
		return err
	}
	untagging := func() error {
		_, err := h.api.UntagResource(ctx, &globalaccelerator.UntagResourceInput{ResourceArn: aws.String(arn), TagKeys: remove}, inAPIRegion)
		return err
	}
	calls := []func() error{}
	switch {
	case len(set) > 0 && len(remove) > 0 && len(current)+added > maxTags:
		calls = append(calls, untagging, tagging)
	default:
		if len(set) > 0 {
			calls = append(calls, tagging)
		}
		if len(remove) > 0 {
			calls = append(calls, untagging)
		}
	}
	return calls
}

// Delete deletes the accelerator once AWS can: AWS deletes only a disabled accelerator with no listeners whose last
// change is deployed. Until then it returns native.NotReady, and UCP sends the delete again later. It first waits for
// the accelerator's listeners to be deleted, then disables it, which AWS takes minutes to deploy, then deletes it.
// A deploy can replace a delete that is still waiting, so before it disables the accelerator, it tags it with
// disableTag, and that deploy enables it again (see ReadRecorded). Each wait after the delete tagged or disabled the
// accelerator says that AWS changed part of the delete (native.NotReady.Changed).
func (h *CustomRoutingAccelerator) Delete(ctx context.Context, region string, identifier string) error {
	if err := checkArn(acceleratorType, "accelerator", identifier, acceleratorArnPattern); err != nil {
		return err
	}
	a, err := accelerator(ctx, h.api, identifier)
	if err != nil {
		return readError(err)
	}
	listeners, err := h.api.ListCustomRoutingListeners(ctx, &globalaccelerator.ListCustomRoutingListenersInput{AcceleratorArn: aws.String(identifier), MaxResults: aws.Int32(1)}, inAPIRegion)
	if err != nil {
		return readError(awsapi.NotFound(err, codeAcceleratorNotFound))
	}
	// A page can be empty and still have a NextToken, so either one means the accelerator may have listeners.
	if len(listeners.Listeners) > 0 || aws.ToString(listeners.NextToken) != "" {
		return &native.NotReady{Reason: fmt.Sprintf("the custom routing accelerator %q has listeners, and AWS deletes an accelerator only once its listeners are deleted", identifier)}
	}
	if aws.ToBool(a.Enabled) {
		return h.disable(ctx, identifier)
	}
	// The accelerator is disabled, the delete's first change, so each wait from here on says AWS changed part of it.
	if status := string(a.Status); status != statusDeployed {
		return &native.NotReady{
			Reason:  fmt.Sprintf("the custom routing accelerator %q is disabled, and AWS is deploying that (%s); AWS deletes an accelerator only once its last change is deployed", identifier, status),
			Changed: true,
		}
	}
	_, err = h.api.DeleteCustomRoutingAccelerator(ctx, &globalaccelerator.DeleteCustomRoutingAcceleratorInput{AcceleratorArn: aws.String(identifier)}, inAPIRegion)
	if (awsapi.HasCode(err, codeNotDisabled, codeListenerFound) && !awsapi.Retried(err)) || busy(err) {
		// AWS answers AcceleratorNotDisabledException for a disabled accelerator whose change is still deploying, as
		// a run against real AWS showed, and the read before the call may be older than a change made since.
		return &native.NotReady{Reason: fmt.Sprintf("the custom routing accelerator %q is disabled, but AWS can't delete it yet: %s", identifier, err.Error()), Changed: true}
	}
	return startError(err, codeAcceleratorNotFound)
}

// disable tags the accelerator with disableTag, when AWS has room for another tag, then disables it, and returns
// native.NotReady, because AWS deletes the accelerator only once it has deployed the disable. The NotReady says AWS
// changed part of the delete (native.NotReady.Changed) once the accelerator carries the tag or AWS took the disable.
func (h *CustomRoutingAccelerator) disable(ctx context.Context, arn string) error {
	tags, err := h.tags(ctx, arn)
	if err != nil {
		return readError(err)
	}
	// Only a delete puts disableTag on, and a deploy that replaces the delete removes it.
	marked, tagged := hasTag(tags, disableTag), false
	// AWS allows maxTags tags, so an accelerator that has them all, such as one tagged outside Radius, is disabled
	// without the tag: the delete must still go on. A deploy that replaces that delete while it waits then doesn't
	// enable the accelerator on its own.
	if !marked && len(tags) < maxTags {
		_, err := h.api.TagResource(ctx, &globalaccelerator.TagResourceInput{ResourceArn: aws.String(arn), Tags: []types.Tag{{Key: aws.String(disableTag), Value: aws.String("true")}}}, inAPIRegion)
		if err != nil {
			return startError(err, codeAcceleratorNotFound)
		}
		marked, tagged = true, true
	}
	_, err = h.api.UpdateCustomRoutingAccelerator(ctx, &globalaccelerator.UpdateCustomRoutingAcceleratorInput{AcceleratorArn: aws.String(arn), Enabled: aws.Bool(false)}, inAPIRegion)
	switch {
	case busy(err) && marked:
		return &native.NotReady{
			Reason:  fmt.Sprintf("the custom routing accelerator %q carries the tag %s to disable it, and AWS is processing another change to it: %s", arn, disableTag, err.Error()),
			Changed: true,
		}
	case busy(err):
		return &native.NotReady{Reason: fmt.Sprintf("AWS is processing another change to the custom routing accelerator %q, which it must disable before it deletes it: %s", arn, err.Error())}
	case err != nil:
		err = startError(err, codeAcceleratorNotFound)
		if tagged && !errors.Is(err, native.ErrNotFound) {
			return partly(err)
		}
		return err
	}
	return &native.NotReady{
		Reason:  fmt.Sprintf("the custom routing accelerator %q is disabled, and AWS is deploying that, which it must finish before it deletes the accelerator", arn),
		Changed: true,
	}
}

// List returns every custom routing accelerator in the account. Accelerators are global, so every region lists the
// same ones.
func (h *CustomRoutingAccelerator) List(ctx context.Context, region string) ([]native.Resource, error) {
	out := []native.Resource{}
	pages := globalaccelerator.NewListCustomRoutingAcceleratorsPaginator(h.api, &globalaccelerator.ListCustomRoutingAcceleratorsInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inAPIRegion)
		if err != nil {
			return nil, err
		}
		for i := range page.Accelerators {
			a := &page.Accelerators[i]
			p, _, err := h.properties(ctx, a)
			if errors.Is(err, native.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, native.Resource{Identifier: aws.ToString(a.AcceleratorArn), Properties: p})
		}
	}
	return out, nil
}

// Find returns the accelerator tagged with the record's client token, or "" when AWS has none. AWS lists accelerators
// without their tags, so it reads the tags of each.
func (h *CustomRoutingAccelerator) Find(ctx context.Context, request native.CreateRequest) (string, error) {
	found := []string{}
	pages := globalaccelerator.NewListCustomRoutingAcceleratorsPaginator(h.api, &globalaccelerator.ListCustomRoutingAcceleratorsInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inAPIRegion)
		if err != nil {
			return "", err
		}
		for _, a := range page.Accelerators {
			arn := aws.ToString(a.AcceleratorArn)
			tags, err := h.tags(ctx, arn)
			if errors.Is(err, native.ErrNotFound) {
				continue
			}
			if err != nil {
				return "", err
			}
			if hasOperationTag(tags, request.ClientToken) {
				found = append(found, arn)
			}
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	}
	return "", awsapi.Ambiguous("custom routing accelerators", found)
}

// hasOperationTag reports whether tags have the operation tag with the client token.
func hasOperationTag(tags []types.Tag, token string) bool {
	return token != "" && slices.ContainsFunc(tags, func(t types.Tag) bool {
		return aws.ToString(t.Key) == awsapi.OperationTag && aws.ToString(t.Value) == token
	})
}

// Cleanup removes the operation tag, which only Find needs, so the accelerator carries no tag of Radius's. It removes
// the tag only when it holds createToken, so never the tag of a create another alias lost.
func (h *CustomRoutingAccelerator) Cleanup(ctx context.Context, region string, identifier string, createToken string) error {
	if err := checkArn(acceleratorType, "accelerator", identifier, acceleratorArnPattern); err != nil {
		return err
	}
	tags, err := h.tags(ctx, identifier)
	if err != nil || !hasOperationTag(tags, createToken) {
		return err
	}
	_, err = h.api.UntagResource(ctx, &globalaccelerator.UntagResourceInput{ResourceArn: aws.String(identifier), TagKeys: []string{awsapi.OperationTag}}, inAPIRegion)
	return err
}

// Progress reads the accelerator. A create or update is done once AWS reports it DEPLOYED, and a delete once AWS no
// longer has it.
func (h *CustomRoutingAccelerator) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	if err := checkArn(acceleratorType, "accelerator", identifier, acceleratorArnPattern); err != nil {
		return native.Progress{}, err
	}
	if op != native.OperationDelete {
		return deployed(ctx, h.api, identifier)
	}
	a, err := accelerator(ctx, h.api, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	return native.Progress{State: string(a.Status), Waiting: "deleted"}, nil
}

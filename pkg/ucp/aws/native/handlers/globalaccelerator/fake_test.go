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
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// testAccount owns the fake's resources.
	testAccount = "123456789012"

	// testSubnet and testOtherSubnet are subnets the fake knows, each with 16 addresses, in VPCs with an internet
	// gateway. testNoGatewaySubnet is in a VPC without one.
	testSubnet          = "subnet-0123456789abcdef0"
	testOtherSubnet     = "subnet-0fedcba9876543210"
	testNoGatewaySubnet = "subnet-00000000000000000"

	// testBucket is an S3 bucket the fake knows, for flow logs.
	testBucket = "radius-flow-logs"

	// subnetSize is how many addresses each subnet of the fake has.
	subnetSize = 16

	// busyReads is how many reads of an accelerator report it IN_PROGRESS after each change to it, its listeners, or
	// its endpoint groups. AWS doesn't say how long a change takes to deploy; it took minutes in runs against real AWS.
	busyReads = 2

	// maxFakeTags is how many tags AWS allows on an accelerator.
	maxFakeTags = 50

	// codeInvalidNextToken is the code of a NextToken AWS didn't return.
	codeInvalidNextToken = "InvalidNextTokenException"
)

var (
	// fakeName is the form of a name AWS took in runs against real AWS.
	fakeName = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

	// fakeRegions are the Regions the fake knows. AWS answered us-nowhere-1 with InvalidArgumentException in a run.
	fakeRegions = []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2", "eu-west-1", "ap-southeast-1"}

	// fakeSubnets are the subnets the fake knows, and whether their VPC has an internet gateway.
	fakeSubnets = map[string]bool{testSubnet: true, testOtherSubnet: true, testNoGatewaySubnet: false}

	// fakePools are the addresses of the address pools the account brought to AWS (BYOIP).
	fakePools = []string{"198.51.100.10", "198.51.100.11"}
)

// apiFault returns the client fault AWS returns with the code. AWS answers every error of the API with HTTP status 400.
func apiFault(code string, message string) error {
	return nativefake.ClientError(code, message)
}

// fake is an in-memory Global Accelerator API for custom routing accelerators, listeners, and endpoint groups. It
// keeps each in an awsfake store in its type's property format, so the suite sees the same resources, and keeps what
// AWS doesn't report, such as the operation tag and flow logs that are off, on its own. It follows the rules in the
// API tables, and where AWS's docs are silent it takes the side that is harder for the handler: an accelerator reads
// IN_PROGRESS for busyReads reads after each change, an idempotency token is scoped to the call's values, as runs
// against real AWS showed, and reads return exactly what they are asked for.
type fake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int

	// busy is how many more reads report each accelerator IN_PROGRESS, held the accelerators a test keeps
	// IN_PROGRESS, and transaction the accelerators whose changes AWS answers with TransactionInProgressException.
	busy        map[string]int
	held        map[string]bool
	transaction map[string]bool

	// tokens maps a create's idempotency token and values to the ARN it made, opTags maps an accelerator to the
	// value of its operation tag, and flowLogs keeps each accelerator's flow logs bucket and prefix, which AWS keeps
	// after they are turned off.
	tokens   map[string]string
	opTags   map[string]string
	flowLogs map[string]flowLogState

	// failer fails a call that changes AWS, for Suite.FailCall.
	failer nativetest.Failer

	next int
}

var _ API = (*fake)(nil)

func newFake(store *awsfake.CloudControl) *fake {
	return &fake{
		store: store, errs: map[string]error{}, calls: map[string]int{}, busy: map[string]int{}, held: map[string]bool{},
		transaction: map[string]bool{}, tokens: map[string]string{}, opTags: map[string]string{}, flowLogs: map[string]flowLogState{},
	}
}

func (f *fake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// hold keeps the accelerator IN_PROGRESS until the returned function releases it.
func (f *fake) hold(arn string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held[arn] = true
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.held, arn)
	}
}

// changed marks the accelerator IN_PROGRESS after a change to it, a listener, or an endpoint group.
func (f *fake) changed(arn string) {
	f.busy[arn] = busyReads
}

// inProgress reports whether the accelerator is still deploying a change.
func (f *fake) inProgress(arn string) bool {
	return f.held[arn] || f.busy[arn] > 0
}

// newID returns a new number for an ARN.
func (f *fake) newID() int {
	f.next++
	return f.next
}

// idempotent returns the ARN a create with the token and values made, or "" when there is none. AWS made a new
// resource for a token sent again with other values in runs against real AWS, so the values are part of the key.
func (f *fake) idempotent(kind string, token *string, values any, typeName string) (key string, arn string) {
	b, _ := json.Marshal(values)
	key = kind + "|" + aws.ToString(token) + "|" + string(b)
	arn = f.tokens[key]
	if arn != "" && f.store.Resource(typeName, arn) == nil {
		return key, ""
	}
	return key, arn
}

// accelerator returns the stored accelerator, or AcceleratorNotFoundException.
func (f *fake) accelerator(arn *string) (map[string]any, error) {
	a := f.store.Resource(acceleratorType, aws.ToString(arn))
	if a == nil {
		return nil, apiFault(codeAcceleratorNotFound, "Accelerator "+aws.ToString(arn)+" not found.")
	}
	return a, nil
}

// checkTransaction returns TransactionInProgressException for an accelerator a test made busy that way.
func (f *fake) checkTransaction(arn string) error {
	if f.transaction[arn] {
		return apiFault(codeTransaction, "There's already a transaction in progress. Another transaction can't be processed.")
	}
	return nil
}

// checkTags returns the error AWS gives tags it doesn't take.
func checkTags(tags []types.Tag) error {
	for _, t := range tags {
		if n := utf8.RuneCountInString(aws.ToString(t.Key)); n < 1 || n > 128 || utf8.RuneCountInString(aws.ToString(t.Value)) > 256 {
			return apiFault(codeInvalid, "Invalid tag")
		}
	}
	return nil
}

// setTags merges tags into the accelerator's, keeping the operation tag apart.
func (f *fake) setTags(arn string, a map[string]any, tags []types.Tag) error {
	if err := checkTags(tags); err != nil {
		return err
	}
	m := map[string]string{}
	for _, t := range awsapi.Tags(a) {
		m[t.Key] = t.Value
	}
	op, hasOp := f.opTags[arn]
	for _, t := range tags {
		if aws.ToString(t.Key) == awsapi.OperationTag {
			op, hasOp = aws.ToString(t.Value), true
			continue
		}
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	n := len(m)
	if hasOp {
		n++
	}
	if n > maxFakeTags {
		return apiFault(codeInvalid, "Too many tags")
	}
	if hasOp {
		f.opTags[arn] = op
	}
	if list := awsapi.TagList(m); list != nil {
		a["Tags"] = list
	} else {
		delete(a, "Tags")
	}
	return nil
}

func (f *fake) CreateCustomRoutingAccelerator(ctx context.Context, in *globalaccelerator.CreateCustomRoutingAcceleratorInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.CreateCustomRoutingAcceleratorOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateCustomRoutingAccelerator"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	if in.IdempotencyToken == nil || in.Name == nil {
		return nil, apiFault(codeInvalid, "Name and IdempotencyToken are required")
	}
	if !fakeName.MatchString(*in.Name) {
		return nil, apiFault(codeInvalid, "Accelerator name must only contain alphanumeric characters or hyphen")
	}
	if in.IpAddressType != "" && in.IpAddressType != types.IpAddressTypeIpv4 {
		return nil, apiFault(codeInvalid, "Custom routing accelerators do not support dual stack ip address type")
	}
	if len(in.IpAddresses) > maxIPAddresses {
		return nil, apiFault(codeInvalid, "At most two IP addresses")
	}
	for _, ip := range in.IpAddresses {
		if !slices.Contains(fakePools, ip) {
			return nil, apiFault(codeInvalid, "The IP address "+ip+" isn't in an address pool you brought to AWS")
		}
	}
	key, arn := f.idempotent("accelerator", in.IdempotencyToken, []any{in.Name, in.Enabled, in.IpAddressType, in.IpAddresses, in.Tags}, acceleratorType)
	if arn == "" {
		id := f.newID()
		arn = fmt.Sprintf("arn:aws:globalaccelerator::%s:accelerator/%08x-0000-4000-8000-%012x", testAccount, id, id)
		addresses := []any{}
		for _, ip := range in.IpAddresses {
			addresses = append(addresses, ip)
		}
		for i := len(addresses); i < maxIPAddresses; i++ {
			addresses = append(addresses, fmt.Sprintf("192.0.2.%d", (id*2+i)%250+1))
		}
		a := map[string]any{
			"AcceleratorArn":  arn,
			"Name":            *in.Name,
			"Enabled":         in.Enabled == nil || *in.Enabled,
			"IpAddressType":   ipv4,
			"Ipv4Addresses":   addresses,
			"DnsName":         fmt.Sprintf("a%016x.awsglobalaccelerator.com", id),
			"FlowLogsEnabled": false,
		}
		if len(in.IpAddresses) > 0 {
			a["IpAddresses"] = slices.Clone(addresses[:len(in.IpAddresses)])
		}
		if err := f.setTags(arn, a, in.Tags); err != nil {
			delete(f.opTags, arn)
			return nil, err
		}
		f.store.Put(acceleratorType, arn, a)
		f.tokens[key] = arn
	}
	f.changed(arn)
	out := f.acceleratorOf(arn)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.CreateCustomRoutingAcceleratorOutput{Accelerator: &out}, nil
}

// acceleratorOf returns the stored accelerator as AWS describes it.
func (f *fake) acceleratorOf(arn string) types.CustomRoutingAccelerator {
	a := f.store.Resource(acceleratorType, arn)
	status := types.CustomRoutingAcceleratorStatusDeployed
	if f.inProgress(arn) {
		status = types.CustomRoutingAcceleratorStatusInProgress
	}
	enabled, _ := a["Enabled"].(bool)
	out := types.CustomRoutingAccelerator{
		AcceleratorArn: aws.String(arn),
		Name:           aws.String(awsapi.String(a, "Name")),
		Enabled:        aws.Bool(enabled),
		IpAddressType:  types.IpAddressType(awsapi.String(a, "IpAddressType")),
		DnsName:        aws.String(awsapi.String(a, "DnsName")),
		Status:         status,
	}
	if addresses := awsapi.Strings(a, "Ipv4Addresses"); len(addresses) > 0 {
		out.IpSets = []types.IpSet{{IpAddressFamily: types.IpAddressFamilyIPv4, IpAddresses: addresses}}
	}
	return out
}

func (f *fake) DescribeCustomRoutingAccelerator(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingAcceleratorInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingAcceleratorOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeCustomRoutingAccelerator"); err != nil {
		return nil, err
	}
	if _, err := f.accelerator(in.AcceleratorArn); err != nil {
		return nil, err
	}
	arn := *in.AcceleratorArn
	out := f.acceleratorOf(arn)
	if f.busy[arn] > 0 {
		f.busy[arn]--
	}
	return &globalaccelerator.DescribeCustomRoutingAcceleratorOutput{Accelerator: &out}, nil
}

func (f *fake) UpdateCustomRoutingAccelerator(ctx context.Context, in *globalaccelerator.UpdateCustomRoutingAcceleratorInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.UpdateCustomRoutingAcceleratorOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateCustomRoutingAccelerator"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	a, err := f.accelerator(in.AcceleratorArn)
	if err != nil {
		return nil, err
	}
	arn := *in.AcceleratorArn
	if err := f.checkTransaction(arn); err != nil {
		return nil, err
	}
	if in.Name != nil && !fakeName.MatchString(*in.Name) {
		return nil, apiFault(codeInvalid, "Accelerator name must only contain alphanumeric characters or hyphen")
	}
	if in.IpAddressType != "" && in.IpAddressType != types.IpAddressTypeIpv4 {
		return nil, apiFault(codeInvalid, "Custom routing accelerators do not support dual stack ip address type")
	}
	if len(in.IpAddresses) > 0 && a["IpAddresses"] == nil {
		return nil, apiFault(codeInvalid, "An accelerator created with addresses from AWS can't change to addresses you brought")
	}
	if in.Name != nil {
		a["Name"] = *in.Name
	}
	if in.Enabled != nil {
		a["Enabled"] = *in.Enabled
	}
	f.store.Put(acceleratorType, arn, a)
	f.changed(arn)
	out := f.acceleratorOf(arn)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.UpdateCustomRoutingAcceleratorOutput{Accelerator: &out}, nil
}

func (f *fake) DeleteCustomRoutingAccelerator(ctx context.Context, in *globalaccelerator.DeleteCustomRoutingAcceleratorInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.DeleteCustomRoutingAcceleratorOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteCustomRoutingAccelerator"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	a, err := f.accelerator(in.AcceleratorArn)
	if err != nil {
		return nil, err
	}
	arn := *in.AcceleratorArn
	if err := f.checkTransaction(arn); err != nil {
		return nil, err
	}
	if enabled, _ := a["Enabled"].(bool); enabled || f.inProgress(arn) {
		// AWS answers a disabled accelerator whose change is still deploying the same way, as a run showed.
		return nil, apiFault(codeNotDisabled, "Please disable accelerator "+arn+" before deleting it.")
	}
	if len(f.listenersOf(arn)) > 0 {
		return nil, apiFault(codeListenerFound, "Cannot delete accelerator "+arn+" because an associated listener was found.")
	}
	f.store.Remove(acceleratorType, arn)
	delete(f.opTags, arn)
	delete(f.flowLogs, arn)
	delete(f.busy, arn)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.DeleteCustomRoutingAcceleratorOutput{}, nil
}

// page returns the items of a list call's page: from NextToken, at most MaxResults, which must be from 1 to 100.
func page[T any](items []T, maxResults *int32, nextToken *string) ([]T, *string, error) {
	limit := 100
	if maxResults != nil {
		if *maxResults < 1 || *maxResults > 100 {
			return nil, nil, apiFault(codeInvalid, "MaxResults must be from 1 to 100")
		}
		limit = int(*maxResults)
	}
	start := 0
	if nextToken != nil {
		var err error
		if start, err = strconv.Atoi(*nextToken); err != nil || start > len(items) {
			return nil, nil, apiFault(codeInvalidNextToken, "invalid NextToken")
		}
	}
	end := min(start+limit, len(items))
	var next *string
	if end < len(items) {
		next = aws.String(strconv.Itoa(end))
	}
	return items[start:end], next, nil
}

func (f *fake) ListCustomRoutingAccelerators(ctx context.Context, in *globalaccelerator.ListCustomRoutingAcceleratorsInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingAcceleratorsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListCustomRoutingAccelerators"); err != nil {
		return nil, err
	}
	arns, next, err := page(f.store.List(acceleratorType), in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	out := &globalaccelerator.ListCustomRoutingAcceleratorsOutput{NextToken: next}
	for _, arn := range arns {
		out.Accelerators = append(out.Accelerators, f.acceleratorOf(arn))
	}
	return out, nil
}

func (f *fake) DescribeCustomRoutingAcceleratorAttributes(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingAcceleratorAttributesInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingAcceleratorAttributesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeCustomRoutingAcceleratorAttributes"); err != nil {
		return nil, err
	}
	a, err := f.accelerator(in.AcceleratorArn)
	if err != nil {
		return nil, err
	}
	on, _ := a["FlowLogsEnabled"].(bool)
	attrs := &types.CustomRoutingAcceleratorAttributes{FlowLogsEnabled: aws.Bool(on)}
	if s, ok := f.flowLogs[*in.AcceleratorArn]; ok {
		attrs.FlowLogsS3Bucket, attrs.FlowLogsS3Prefix = aws.String(s.bucket), aws.String(s.prefix)
	}
	return &globalaccelerator.DescribeCustomRoutingAcceleratorAttributesOutput{AcceleratorAttributes: attrs}, nil
}

func (f *fake) UpdateCustomRoutingAcceleratorAttributes(ctx context.Context, in *globalaccelerator.UpdateCustomRoutingAcceleratorAttributesInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.UpdateCustomRoutingAcceleratorAttributesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateCustomRoutingAcceleratorAttributes"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	a, err := f.accelerator(in.AcceleratorArn)
	if err != nil {
		return nil, err
	}
	arn := *in.AcceleratorArn
	if err := f.checkTransaction(arn); err != nil {
		return nil, err
	}
	on, _ := a["FlowLogsEnabled"].(bool)
	state := f.flowLogs[arn]
	if in.FlowLogsS3Prefix != nil && *in.FlowLogsS3Prefix == "" {
		return nil, apiFault(codeInvalid, "Flow logs prefix should not be empty.")
	}
	if aws.ToBool(in.FlowLogsEnabled) {
		if on {
			return nil, apiFault(codeInvalid, "Subscription already exists. Please delete and recreate the subscription if you want to change the config of your subscription.")
		}
		if in.FlowLogsS3Bucket != nil {
			state.bucket = *in.FlowLogsS3Bucket
		}
		if in.FlowLogsS3Prefix != nil {
			state.prefix = *in.FlowLogsS3Prefix
		}
		switch {
		case state.bucket == "" || state.prefix == "":
			return nil, apiFault(codeInvalid, "FlowLogsS3Bucket and FlowLogsS3Prefix are required when flow logs are enabled")
		case utf8.RuneCountInString(state.prefix) > maxPrefix:
			return nil, apiFault(codeInvalid, "Invalid arguments passed while trying to enable access logs.")
		case state.bucket != testBucket:
			return nil, apiFault(codeInvalid, "Looks like your S3 bucket has some permissions issue or does not exist.")
		}
		a["FlowLogsEnabled"], a["FlowLogsS3Bucket"], a["FlowLogsS3Prefix"] = true, state.bucket, state.prefix
	} else {
		// AWS keeps a bucket and prefix sent with flow logs off, and reports them, as a run showed.
		if in.FlowLogsS3Bucket != nil {
			state.bucket = *in.FlowLogsS3Bucket
		}
		if in.FlowLogsS3Prefix != nil {
			state.prefix = *in.FlowLogsS3Prefix
		}
		a["FlowLogsEnabled"] = false
		delete(a, "FlowLogsS3Bucket")
		delete(a, "FlowLogsS3Prefix")
	}
	if state != (flowLogState{}) {
		f.flowLogs[arn] = state
	}
	f.store.Put(acceleratorType, arn, a)
	f.changed(arn)
	on, _ = a["FlowLogsEnabled"].(bool)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.UpdateCustomRoutingAcceleratorAttributesOutput{AcceleratorAttributes: &types.CustomRoutingAcceleratorAttributes{
		FlowLogsEnabled: aws.Bool(on), FlowLogsS3Bucket: aws.String(state.bucket), FlowLogsS3Prefix: aws.String(state.prefix),
	}}, nil
}

// tagged returns the accelerator a tag call names. AWS tags only accelerators.
func (f *fake) tagged(arn *string) (map[string]any, error) {
	if !acceleratorArnPattern.MatchString(aws.ToString(arn)) {
		return nil, apiFault(codeInvalid, "Tagging operations are only supported for accelerators")
	}
	return f.accelerator(arn)
}

func (f *fake) ListTagsForResource(ctx context.Context, in *globalaccelerator.ListTagsForResourceInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.ListTagsForResourceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListTagsForResource"); err != nil {
		return nil, err
	}
	a, err := f.tagged(in.ResourceArn)
	if err != nil {
		return nil, err
	}
	out := &globalaccelerator.ListTagsForResourceOutput{Tags: awsapi.SDKTags[types.Tag](awsapi.Tags(a))}
	if op, ok := f.opTags[*in.ResourceArn]; ok {
		out.Tags = append(out.Tags, types.Tag{Key: aws.String(awsapi.OperationTag), Value: aws.String(op)})
	}
	return out, nil
}

func (f *fake) TagResource(ctx context.Context, in *globalaccelerator.TagResourceInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.TagResourceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("TagResource"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	a, err := f.tagged(in.ResourceArn)
	if err != nil {
		return nil, err
	}
	if len(in.Tags) == 0 {
		return nil, apiFault(codeInvalid, "Tags are required")
	}
	if err := f.setTags(*in.ResourceArn, a, in.Tags); err != nil {
		return nil, err
	}
	f.store.Put(acceleratorType, *in.ResourceArn, a)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.TagResourceOutput{}, nil
}

func (f *fake) UntagResource(ctx context.Context, in *globalaccelerator.UntagResourceInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.UntagResourceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UntagResource"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	a, err := f.tagged(in.ResourceArn)
	if err != nil {
		return nil, err
	}
	if len(in.TagKeys) > 200 {
		return nil, apiFault(codeInvalid, "At most 200 tag keys")
	}
	m := map[string]string{}
	for _, t := range awsapi.Tags(a) {
		m[t.Key] = t.Value
	}
	for _, key := range in.TagKeys {
		if key == awsapi.OperationTag {
			delete(f.opTags, *in.ResourceArn)
		}
		delete(m, key)
	}
	if list := awsapi.TagList(m); list != nil {
		a["Tags"] = list
	} else {
		delete(a, "Tags")
	}
	f.store.Put(acceleratorType, *in.ResourceArn, a)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.UntagResourceOutput{}, nil
}

// fakeRanges returns the port ranges of a stored listener or endpoint group property.
func fakeRanges(v any) []portRange {
	out := []portRange{}
	list, _ := v.([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		from, _ := portOf(m["FromPort"])
		to, _ := portOf(m["ToPort"])
		out = append(out, portRange{FromPort: from, ToPort: to})
	}
	return out
}

// listenersOf returns the ARNs of the accelerator's listeners.
func (f *fake) listenersOf(acceleratorArn string) []string {
	return slices.DeleteFunc(f.store.List(listenerType), func(arn string) bool { return !strings.HasPrefix(arn, acceleratorArn+"/listener/") })
}

// groupsOf returns the ARNs of the listener's endpoint groups.
func (f *fake) groupsOf(listenerArn string) []string {
	return slices.DeleteFunc(f.store.List(endpointGroupType), func(arn string) bool { return !strings.HasPrefix(arn, listenerArn+"/endpoint-group/") })
}

// checkListenerRanges returns the error AWS gives port ranges of a listener of the accelerator: 1 to 10 ranges, of
// ports from 1 to 65535, that overlap no range of the accelerator's other listeners. AWS took ranges of one listener
// that overlap each other in a run, and so does the fake.
func (f *fake) checkListenerRanges(acceleratorArn string, self string, in []types.PortRange) error {
	if len(in) == 0 {
		return apiFault(codeInvalid, "PortRanges is required")
	}
	if len(in) > maxListenerRanges {
		return apiFault(codeLimitExceeded, "Limit Exceeded for the number of Port Ranges allowed in a List")
	}
	for _, r := range in {
		from, to := aws.ToInt32(r.FromPort), aws.ToInt32(r.ToPort)
		if from < 1 || from > maxPort || to < 1 || to > maxPort {
			return apiFault(codeInvalid, "1 validation error detected: a port must be from 1 to 65535")
		}
		if from > to {
			return apiFault(codeInvalidPortRange, "FromPort should be less than or equal to ToPort")
		}
		for _, other := range f.listenersOf(acceleratorArn) {
			if other == self {
				continue
			}
			for _, o := range fakeRanges(f.store.Resource(listenerType, other)["PortRanges"]) {
				if o.FromPort <= to && from <= o.ToPort {
					return apiFault(codeInvalidPortRange, "Invalid port range, which overlaps with a port range taken by listener "+other+".")
				}
			}
		}
	}
	return nil
}

// rangesProperty returns SDK port ranges as a stored property.
func rangesProperty(in []types.PortRange) []any {
	out := []portRange{}
	for _, r := range in {
		out = append(out, portRange{FromPort: aws.ToInt32(r.FromPort), ToPort: aws.ToInt32(r.ToPort)})
	}
	return rangeList(out)
}

// listenerOf returns the stored listener as AWS describes it.
func (f *fake) listenerOf(arn string) types.CustomRoutingListener {
	return types.CustomRoutingListener{ListenerArn: aws.String(arn), PortRanges: sdkRanges(fakeRanges(f.store.Resource(listenerType, arn)["PortRanges"]))}
}

func (f *fake) CreateCustomRoutingListener(ctx context.Context, in *globalaccelerator.CreateCustomRoutingListenerInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.CreateCustomRoutingListenerOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateCustomRoutingListener"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	if in.IdempotencyToken == nil {
		return nil, apiFault(codeInvalid, "IdempotencyToken is required")
	}
	if _, err := f.accelerator(in.AcceleratorArn); err != nil {
		return nil, apiFault(codeAcceleratorNotFound, "Could not find accelerator.")
	}
	key, arn := f.idempotent("listener", in.IdempotencyToken, []any{in.AcceleratorArn, in.PortRanges}, listenerType)
	if arn == "" {
		if err := f.checkListenerRanges(*in.AcceleratorArn, "", in.PortRanges); err != nil {
			return nil, err
		}
		arn = fmt.Sprintf("%s/listener/%08x", *in.AcceleratorArn, f.newID())
		f.store.Put(listenerType, arn, map[string]any{"ListenerArn": arn, "AcceleratorArn": *in.AcceleratorArn, "PortRanges": rangesProperty(in.PortRanges)})
		f.tokens[key] = arn
	}
	f.changed(*in.AcceleratorArn)
	out := f.listenerOf(arn)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.CreateCustomRoutingListenerOutput{Listener: &out}, nil
}

// listener returns the stored listener, or ListenerNotFoundException.
func (f *fake) listener(arn *string) (map[string]any, error) {
	l := f.store.Resource(listenerType, aws.ToString(arn))
	if l == nil {
		return nil, apiFault(codeListenerNotFound, "Listener "+aws.ToString(arn)+" not found.")
	}
	return l, nil
}

func (f *fake) DescribeCustomRoutingListener(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingListenerInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingListenerOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeCustomRoutingListener"); err != nil {
		return nil, err
	}
	if _, err := f.listener(in.ListenerArn); err != nil {
		return nil, err
	}
	out := f.listenerOf(*in.ListenerArn)
	return &globalaccelerator.DescribeCustomRoutingListenerOutput{Listener: &out}, nil
}

// portCount returns how many ports ranges have.
func portCount(ranges []portRange) int {
	n := 0
	for _, r := range ranges {
		n += int(r.ToPort-r.FromPort) + 1
	}
	return n
}

// portsNeeded returns how many listener ports the endpoint groups of the listener use: each endpoint needs one for
// each address of its subnet and destination port.
func (f *fake) portsNeeded(listenerArn string) int {
	n := 0
	for _, g := range f.groupsOf(listenerArn) {
		stored := f.store.Resource(endpointGroupType, g)
		n += len(endpointIDs(stored)) * subnetSize * portCount(fakeRanges(stored["DestinationConfigurations"]))
	}
	return n
}

func (f *fake) UpdateCustomRoutingListener(ctx context.Context, in *globalaccelerator.UpdateCustomRoutingListenerInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.UpdateCustomRoutingListenerOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateCustomRoutingListener"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	l, err := f.listener(in.ListenerArn)
	if err != nil {
		return nil, err
	}
	acceleratorArn := awsapi.String(l, "AcceleratorArn")
	if err := f.checkListenerRanges(acceleratorArn, *in.ListenerArn, in.PortRanges); err != nil {
		return nil, err
	}
	have := fakeRanges(l["PortRanges"])
	want := fakeRanges(rangesProperty(in.PortRanges))
	if !covers(want, have) {
		return nil, apiFault(codeInvalidPortRange, "Custom Routing Listener port ranges may only be expanded, not reduced.")
	}
	l["PortRanges"] = rangeList(want)
	f.store.Put(listenerType, *in.ListenerArn, l)
	f.changed(acceleratorArn)
	out := f.listenerOf(*in.ListenerArn)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.UpdateCustomRoutingListenerOutput{Listener: &out}, nil
}

func (f *fake) DeleteCustomRoutingListener(ctx context.Context, in *globalaccelerator.DeleteCustomRoutingListenerInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.DeleteCustomRoutingListenerOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteCustomRoutingListener"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	l, err := f.listener(in.ListenerArn)
	if err != nil {
		return nil, err
	}
	if len(f.groupsOf(*in.ListenerArn)) > 0 {
		return nil, apiFault(codeEndpointGroupFound, "Cannot delete listener "+*in.ListenerArn+" because an associated endpoint group was found.")
	}
	f.store.Remove(listenerType, *in.ListenerArn)
	f.changed(awsapi.String(l, "AcceleratorArn"))
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.DeleteCustomRoutingListenerOutput{}, nil
}

func (f *fake) ListCustomRoutingListeners(ctx context.Context, in *globalaccelerator.ListCustomRoutingListenersInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingListenersOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListCustomRoutingListeners"); err != nil {
		return nil, err
	}
	if _, err := f.accelerator(in.AcceleratorArn); err != nil {
		return nil, err
	}
	arns, next, err := page(f.listenersOf(*in.AcceleratorArn), in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	out := &globalaccelerator.ListCustomRoutingListenersOutput{NextToken: next}
	for _, arn := range arns {
		out.Listeners = append(out.Listeners, f.listenerOf(arn))
	}
	return out, nil
}

// endpointIDs returns the subnets of a stored endpoint group.
func endpointIDs(stored map[string]any) []any {
	out := []any{}
	list, _ := stored["EndpointConfigurations"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		out = append(out, m["EndpointId"])
	}
	return out
}

// groupOf returns the stored endpoint group as AWS describes it.
func (f *fake) groupOf(arn string) types.CustomRoutingEndpointGroup {
	stored := f.store.Resource(endpointGroupType, arn)
	out := types.CustomRoutingEndpointGroup{EndpointGroupArn: aws.String(arn), EndpointGroupRegion: aws.String(awsapi.String(stored, "EndpointGroupRegion"))}
	list, _ := stored["DestinationConfigurations"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		from, _ := portOf(m["FromPort"])
		to, _ := portOf(m["ToPort"])
		d := types.CustomRoutingDestinationDescription{FromPort: aws.Int32(from), ToPort: aws.Int32(to)}
		for _, p := range awsapi.Strings(m, "Protocols") {
			d.Protocols = append(d.Protocols, types.Protocol(p))
		}
		out.DestinationDescriptions = append(out.DestinationDescriptions, d)
	}
	out.EndpointDescriptions = []types.CustomRoutingEndpointDescription{}
	for _, id := range endpointIDs(stored) {
		s, _ := id.(string)
		out.EndpointDescriptions = append(out.EndpointDescriptions, types.CustomRoutingEndpointDescription{EndpointId: aws.String(s)})
	}
	return out
}

// checkDestinations returns the error AWS gives destination configurations: 1 to 100, ports from 1 to 65535 with
// FromPort no higher than ToPort, TCP, UDP, or both, each once, and ranges that don't overlap. AWS answered each with
// InvalidArgumentException in runs against real AWS.
func checkDestinations(in []types.CustomRoutingDestinationConfiguration) error {
	if len(in) < 1 || len(in) > maxDestinations {
		return apiFault(codeInvalid, "DestinationConfigurations must have 1 to 100 items")
	}
	for i, d := range in {
		from, to := aws.ToInt32(d.FromPort), aws.ToInt32(d.ToPort)
		if from < 1 || to > maxPort || from > to {
			return apiFault(codeInvalid, "Invalid FromPort or ToPort")
		}
		if len(d.Protocols) < 1 || len(d.Protocols) > 2 {
			return apiFault(codeInvalid, "Protocols must have 1 or 2 items")
		}
		for j, p := range d.Protocols {
			if p != types.CustomRoutingProtocolTcp && p != types.CustomRoutingProtocolUdp || slices.Contains(d.Protocols[:j], p) {
				return apiFault(codeInvalid, "Custom Routing Destination Configuration Protocols list must contain distinct protocols without duplicates")
			}
		}
		for _, o := range in[:i] {
			if aws.ToInt32(o.FromPort) <= to && from <= aws.ToInt32(o.ToPort) {
				return apiFault(codeInvalid, "Port ranges that you configure for a custom routing endpoint group cannot overlap.")
			}
		}
	}
	return nil
}

func (f *fake) CreateCustomRoutingEndpointGroup(ctx context.Context, in *globalaccelerator.CreateCustomRoutingEndpointGroupInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.CreateCustomRoutingEndpointGroupOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateCustomRoutingEndpointGroup"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	if in.IdempotencyToken == nil || in.EndpointGroupRegion == nil {
		return nil, apiFault(codeInvalid, "IdempotencyToken and EndpointGroupRegion are required")
	}
	l, err := f.listener(in.ListenerArn)
	if err != nil {
		return nil, err
	}
	key, arn := f.idempotent("group", in.IdempotencyToken, []any{in.ListenerArn, in.EndpointGroupRegion, in.DestinationConfigurations}, endpointGroupType)
	if arn == "" {
		if !slices.Contains(fakeRegions, *in.EndpointGroupRegion) {
			return nil, apiFault(codeInvalid, "Invalid Endpoint Group region "+*in.EndpointGroupRegion)
		}
		if err := checkDestinations(in.DestinationConfigurations); err != nil {
			return nil, err
		}
		for _, g := range f.groupsOf(*in.ListenerArn) {
			if awsapi.String(f.store.Resource(endpointGroupType, g), "EndpointGroupRegion") == *in.EndpointGroupRegion {
				return nil, apiFault(codeGroupExists, "Endpoint group already exists.")
			}
		}
		arn = fmt.Sprintf("%s/endpoint-group/%012x", *in.ListenerArn, f.newID())
		destinations := []any{}
		for _, d := range in.DestinationConfigurations {
			protocols := []any{}
			for _, p := range d.Protocols {
				protocols = append(protocols, string(p))
			}
			destinations = append(destinations, map[string]any{"FromPort": float64(aws.ToInt32(d.FromPort)), "ToPort": float64(aws.ToInt32(d.ToPort)), "Protocols": protocols})
		}
		f.store.Put(endpointGroupType, arn, map[string]any{
			"EndpointGroupArn": arn, "ListenerArn": *in.ListenerArn, "EndpointGroupRegion": *in.EndpointGroupRegion, "DestinationConfigurations": destinations,
		})
		f.tokens[key] = arn
	}
	f.changed(awsapi.String(l, "AcceleratorArn"))
	out := f.groupOf(arn)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.CreateCustomRoutingEndpointGroupOutput{EndpointGroup: &out}, nil
}

// group returns the stored endpoint group, or EndpointGroupNotFoundException.
func (f *fake) group(arn *string) (map[string]any, error) {
	g := f.store.Resource(endpointGroupType, aws.ToString(arn))
	if g == nil {
		return nil, apiFault(codeEndpointGroupNotFound, "EndpointGroup "+aws.ToString(arn)+" does not exist.")
	}
	return g, nil
}

func (f *fake) DescribeCustomRoutingEndpointGroup(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingEndpointGroupInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingEndpointGroupOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeCustomRoutingEndpointGroup"); err != nil {
		return nil, err
	}
	if _, err := f.group(in.EndpointGroupArn); err != nil {
		return nil, err
	}
	out := f.groupOf(*in.EndpointGroupArn)
	return &globalaccelerator.DescribeCustomRoutingEndpointGroupOutput{EndpointGroup: &out}, nil
}

// changedGroup marks the accelerator of an endpoint group IN_PROGRESS.
func (f *fake) changedGroup(g map[string]any) {
	if m := endpointGroupArnPattern.FindStringSubmatch(awsapi.String(g, "EndpointGroupArn")); m != nil {
		f.changed(m[2])
	}
}

func (f *fake) DeleteCustomRoutingEndpointGroup(ctx context.Context, in *globalaccelerator.DeleteCustomRoutingEndpointGroupInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.DeleteCustomRoutingEndpointGroupOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteCustomRoutingEndpointGroup"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	g, err := f.group(in.EndpointGroupArn)
	if err != nil {
		return nil, err
	}
	f.store.Remove(endpointGroupType, *in.EndpointGroupArn)
	f.changedGroup(g)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.DeleteCustomRoutingEndpointGroupOutput{}, nil
}

func (f *fake) ListCustomRoutingEndpointGroups(ctx context.Context, in *globalaccelerator.ListCustomRoutingEndpointGroupsInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingEndpointGroupsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListCustomRoutingEndpointGroups"); err != nil {
		return nil, err
	}
	if _, err := f.listener(in.ListenerArn); err != nil {
		return nil, err
	}
	arns, next, err := page(f.groupsOf(*in.ListenerArn), in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}
	out := &globalaccelerator.ListCustomRoutingEndpointGroupsOutput{NextToken: next}
	for _, arn := range arns {
		out.EndpointGroups = append(out.EndpointGroups, f.groupOf(arn))
	}
	return out, nil
}

// setEndpoints stores the group's subnets, sorted.
func (f *fake) setEndpoints(arn string, g map[string]any, ids []string) {
	slices.Sort(ids)
	list := []any{}
	for _, id := range ids {
		list = append(list, map[string]any{"EndpointId": id})
	}
	if len(list) > 0 {
		g["EndpointConfigurations"] = list
	} else {
		delete(g, "EndpointConfigurations")
	}
	f.store.Put(endpointGroupType, arn, g)
	f.changedGroup(g)
}

// storedIDs returns the subnets of a stored endpoint group as strings.
func storedIDs(g map[string]any) []string {
	out := []string{}
	for _, id := range endpointIDs(g) {
		s, _ := id.(string)
		out = append(out, s)
	}
	return out
}

func (f *fake) AddCustomRoutingEndpoints(ctx context.Context, in *globalaccelerator.AddCustomRoutingEndpointsInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.AddCustomRoutingEndpointsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AddCustomRoutingEndpoints"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	g, err := f.group(in.EndpointGroupArn)
	if err != nil {
		return nil, err
	}
	if len(in.EndpointConfigurations) < 1 || len(in.EndpointConfigurations) > endpointBatch {
		return nil, apiFault(codeInvalid, "EndpointConfigurations must have 1 to 20 items")
	}
	ids := storedIDs(g)
	added := []string{}
	for _, c := range in.EndpointConfigurations {
		id := aws.ToString(c.EndpointId)
		gateway, known := fakeSubnets[id]
		switch {
		case id == "":
			return nil, apiFault(codeInvalid, "EndpointConfiguration endpointId must not be null or empty.")
		case !known:
			return nil, apiFault(codeInvalid, "The subnet "+id+" does not exist")
		case !gateway:
			return nil, apiFault(codeInvalid, id+" does not have an internet gateway in its VPC")
		case slices.Contains(ids, id):
			return nil, apiFault(codeEndpointExists, "Endpoint[s] already exist: "+id)
		}
		ids = append(ids, id)
		added = append(added, id)
	}
	listenerArn := awsapi.String(g, "ListenerArn")
	need := f.portsNeeded(listenerArn) + len(added)*subnetSize*portCount(fakeRanges(g["DestinationConfigurations"]))
	if need > portCount(fakeRanges(f.store.Resource(listenerType, listenerArn)["PortRanges"])) {
		return nil, apiFault(codeLimitExceeded, "The listener doesn't have enough ports for the endpoints")
	}
	f.setEndpoints(*in.EndpointGroupArn, g, ids)
	out := &globalaccelerator.AddCustomRoutingEndpointsOutput{EndpointGroupArn: in.EndpointGroupArn}
	for _, id := range added {
		out.EndpointDescriptions = append(out.EndpointDescriptions, types.CustomRoutingEndpointDescription{EndpointId: aws.String(id)})
	}
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return out, nil
}

func (f *fake) RemoveCustomRoutingEndpoints(ctx context.Context, in *globalaccelerator.RemoveCustomRoutingEndpointsInput, _ ...func(*globalaccelerator.Options)) (*globalaccelerator.RemoveCustomRoutingEndpointsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RemoveCustomRoutingEndpoints"); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	g, err := f.group(in.EndpointGroupArn)
	if err != nil {
		return nil, err
	}
	if len(in.EndpointIds) == 0 {
		return nil, apiFault(codeInvalid, "EndpointIds cannot be empty or null.")
	}
	ids := storedIDs(g)
	for _, id := range in.EndpointIds {
		if !slices.Contains(ids, id) {
			return nil, apiFault(codeEndpointNotFound, "Endpoint "+id+" not found")
		}
		ids = slices.DeleteFunc(ids, func(s string) bool { return s == id })
	}
	f.setEndpoints(*in.EndpointGroupArn, g, ids)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &globalaccelerator.RemoveCustomRoutingEndpointsOutput{}, nil
}

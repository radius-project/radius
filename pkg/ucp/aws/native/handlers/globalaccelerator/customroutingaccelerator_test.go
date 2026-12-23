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
	"maps"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator/types"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// acceleratorProps returns a template for an accelerator with flow logs and a tag, with changes, where a nil value
// removes the property.
func acceleratorProps(changes map[string]any) map[string]any {
	return with(map[string]any{
		"Name":             "web",
		"IpAddressType":    ipv4,
		"Enabled":          true,
		"FlowLogsEnabled":  true,
		"FlowLogsS3Bucket": testBucket,
		"FlowLogsS3Prefix": "logs",
		"Tags":             []any{map[string]any{"Key": "team", "Value": "web"}},
		"IpAddresses":      []any{fakePools[0]},
	}, changes)
}

// manyTags returns n tags.
func manyTags(n int) []any {
	out := []any{}
	for i := range n {
		out = append(out, map[string]any{"Key": "k" + strings.Repeat("x", i), "Value": "v"})
	}
	return out
}

func Test_Suite_CustomRoutingAccelerator(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    acceleratorType,
		Schema:      readSchema(t, "aws-globalaccelerator-customroutingaccelerator.json"),
		Metadata:    readSchema(t, "aws-globalaccelerator-customroutingaccelerator.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			return NewCustomRoutingAccelerator(newFake(store))
		},
		IdentifierProperty: "AcceleratorArn",
		WriteOnly:          []string{"IpAddresses"},
		Properties:         acceleratorProps(nil),
		Changed: acceleratorProps(map[string]any{
			"Name":             "web-2",
			"FlowLogsS3Prefix": "other",
			"Tags":             []any{map[string]any{"Key": "team", "Value": "api"}},
		}),
		Removable:        "Tags",
		CreateOnlyChange: acceleratorProps(map[string]any{"IpAddresses": []any{fakePools[1]}}),
		MultiCall: acceleratorProps(map[string]any{
			"Name":             "web-2",
			"FlowLogsS3Prefix": "other",
			"Tags":             []any{map[string]any{"Key": "env", "Value": "dev"}},
		}),
		Calls: 5,
		FailCall: nativetest.FailCall(5, func(h native.Handler) *nativetest.Failer {
			return &h.(*CustomRoutingAccelerator).api.(*fake).failer
		}),
		Invalid: []map[string]any{
			acceleratorProps(map[string]any{"Name": "a b"}),
			acceleratorProps(map[string]any{"Name": strings.Repeat("a", 65)}),
			acceleratorProps(map[string]any{"Name": nil}),
			acceleratorProps(map[string]any{"IpAddressType": "DUAL_STACK"}),
			acceleratorProps(map[string]any{"IpAddresses": []any{"198.51.100.10", "198.51.100.11", "198.51.100.12"}}),
			acceleratorProps(map[string]any{"IpAddresses": []any{"2001:db8::1"}}),
			acceleratorProps(map[string]any{"IpAddresses": []any{"198.51.100.10", "198.51.100.10"}}),
			acceleratorProps(map[string]any{"Enabled": "yes"}),
			acceleratorProps(map[string]any{"FlowLogsS3Prefix": nil}),
			acceleratorProps(map[string]any{"FlowLogsEnabled": false}),
			acceleratorProps(map[string]any{"FlowLogsS3Bucket": "Bad_Bucket"}),
			acceleratorProps(map[string]any{"FlowLogsS3Prefix": strings.Repeat("p", 1025)}),
			acceleratorProps(map[string]any{"Tags": []any{map[string]any{"Key": "aws:team", "Value": "web"}}}),
			acceleratorProps(map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "a"}, map[string]any{"Key": "team", "Value": "b"}}}),
			acceleratorProps(map[string]any{"Tags": manyTags(maxTags)}),
			acceleratorProps(map[string]any{"Tags": "team=web"}),
			acceleratorProps(map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": 5}}}),
			acceleratorProps(map[string]any{"Tags": []any{map[string]any{"Key": awsapi.OperationTag, "Value": "x"}}}),
			acceleratorProps(map[string]any{"Tags": []any{map[string]any{"Key": disableTag, "Value": "true"}}}),
			acceleratorProps(map[string]any{"FlowLogsEnabled": "yes"}),
			acceleratorProps(map[string]any{"Name": 5}),
		},
		EmptyRejected:  []string{"Name", "IpAddressType", "FlowLogsS3Bucket", "FlowLogsS3Prefix"},
		BusyOperations: []native.Operation{native.OperationDelete},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			api := handler.(*CustomRoutingAccelerator).api.(*fake)
			arns := store.List(acceleratorType)
			return api.hold(arns[0])
		},
		API: acceleratorAPI,
	})
}

// throttle is AWS limiting the rate of calls.
var throttle = nativefake.ClientError("ThrottlingException", "Rate exceeded")

// createAcc creates an accelerator from props through h, and requires it to succeed.
func createAcc(t *testing.T, h *CustomRoutingAccelerator, props map[string]any, token string) string {
	t.Helper()
	arn, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props, ClientToken: token})
	require.NoError(t, err)
	return arn
}

func Test_InAPIRegion(t *testing.T) {
	o := globalaccelerator.Options{Region: testRegion}
	inAPIRegion(&o)
	require.Equal(t, apiRegion, o.Region, "every call goes to us-west-2, whatever the request's region")
	sendOnce(&o)
	require.Equal(t, 1, o.RetryMaxAttempts)
}

func Test_CustomRoutingAccelerator_BadIdentifier(t *testing.T) {
	h := NewCustomRoutingAccelerator(newFake(awsfake.NewCloudControl()))
	for _, bad := range []string{"", "accelerator", testListenerArn, "arn:aws:globalaccelerator::123:accelerator/x"} {
		_, err := h.Read(t.Context(), testRegion, bad)
		requireFailure(t, err, native.OutcomeRejected, true)
		requireFailure(t, h.Delete(t.Context(), testRegion, bad), native.OutcomeRejected, true)
		requireFailure(t, h.Update(t.Context(), native.UpdateRequest{Identifier: bad, Desired: acceleratorProps(nil)}), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), testRegion, bad, native.OperationCreate)
		requireFailure(t, err, native.OutcomeRejected, true)
		requireFailure(t, h.Cleanup(t.Context(), testRegion, bad, "t"), native.OutcomeRejected, true)
	}
	require.Empty(t, h.api.(*fake).calls, "nothing is sent for an identifier that isn't an accelerator's ARN")
}

func Test_CustomRoutingAccelerator_Create(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	h := NewCustomRoutingAccelerator(api)
	arn := createAcc(t, h, acceleratorProps(nil), "t1")
	require.Equal(t, "t1", api.opTags[arn], "the create carries the operation tag")
	again := createAcc(t, h, acceleratorProps(nil), "t1")
	require.Equal(t, arn, again, "a create sent again with the same values gets the first accelerator")
	require.Equal(t, 1, api.calls["UpdateCustomRoutingAcceleratorAttributes"], "flow logs that are on with the template's values aren't sent again")

	api.transaction[""] = true
	api.errs["CreateCustomRoutingAccelerator"] = apiFault(codeTransaction, "busy")
	_, err := h.Create(t.Context(), native.CreateRequest{Properties: acceleratorProps(nil), ClientToken: "t2"})
	require.Contains(t, requireNotReady(t, err), "another change")
	api.errs["CreateCustomRoutingAccelerator"] = apiFault(codeInternal, "oops")
	_, err = h.Create(t.Context(), native.CreateRequest{Properties: acceleratorProps(nil), ClientToken: "t2"})
	require.False(t, errors.As(err, new(*native.Failure)), "AWS's own failure leaves the outcome unknown: %v", err)
	delete(api.errs, "CreateCustomRoutingAccelerator")

	_, err = h.Create(t.Context(), native.CreateRequest{Properties: acceleratorProps(map[string]any{"FlowLogsS3Bucket": "missing-bucket"}), ClientToken: "t3"})
	requireFailure(t, err, native.OutcomePartial, true)
	api.errs["DescribeCustomRoutingAcceleratorAttributes"] = throttle
	id, err := h.Create(t.Context(), native.CreateRequest{Properties: acceleratorProps(nil), ClientToken: "t4"})
	require.NotEmpty(t, id, "AWS made the accelerator")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomePartial, failure.Outcome)
	require.True(t, failure.Throttled)

	_, err = NewCustomRoutingAccelerator(&noARN{fake: api}).Create(t.Context(), native.CreateRequest{Properties: acceleratorProps(nil), ClientToken: "t5"})
	require.ErrorContains(t, err, "returned no ARN")
}

// noARN answers a create without the accelerator's ARN.
type noARN struct {
	*fake
}

func (n *noARN) CreateCustomRoutingAccelerator(ctx context.Context, in *globalaccelerator.CreateCustomRoutingAcceleratorInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.CreateCustomRoutingAcceleratorOutput, error) {
	return &globalaccelerator.CreateCustomRoutingAcceleratorOutput{Accelerator: &types.CustomRoutingAccelerator{}}, nil
}

// patchOf returns the patch UCP sends for a deploy of desired after a deploy of last: it sets what desired changes,
// and removes what last set and desired leaves out.
func patchOf(t *testing.T, last map[string]any, desired map[string]any) jsondiff.Patch {
	t.Helper()
	a, err := json.Marshal(last)
	require.NoError(t, err)
	b, err := json.Marshal(desired)
	require.NoError(t, err)
	patch, err := jsondiff.CompareJSON(a, b)
	require.NoError(t, err)
	return patch
}

// updater returns a function that updates the accelerator with arn to a template, as a deploy after the deploy of
// last does, and saves the template as the last deploy's when the update succeeds.
func updater(t *testing.T, h *CustomRoutingAccelerator, arn string, last map[string]any) func(desired map[string]any) error {
	return func(desired map[string]any) error {
		err := h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: arn, Desired: desired, Patch: patchOf(t, last, desired)})
		if err == nil {
			last = desired
		}
		return err
	}
}

func Test_CustomRoutingAccelerator_Update(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	h := NewCustomRoutingAccelerator(api)
	arn := createAcc(t, h, acceleratorProps(nil), "t")
	update := updater(t, h, arn, acceleratorProps(nil))

	before := maps.Clone(api.calls)
	require.NoError(t, update(acceleratorProps(nil)))
	for _, change := range []string{"UpdateCustomRoutingAccelerator", "UpdateCustomRoutingAcceleratorAttributes", "TagResource", "UntagResource"} {
		require.Equal(t, before[change], api.calls[change], "an unchanged template sends no %s", change)
	}

	require.NoError(t, update(map[string]any{"Name": "web", "Enabled": false}))
	got, err := h.Read(t.Context(), testRegion, arn)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"AcceleratorArn": arn, "Name": "web", "Enabled": false, "FlowLogsEnabled": false, "IpAddressType": ipv4,
		"DnsName": got["DnsName"], "Ipv4Addresses": got["Ipv4Addresses"],
	}, got, "the template removed flow logs and tags, so the update turned off flow logs and removed the tags")
	require.Equal(t, "t", api.opTags[arn], "the update keeps the operation tag")
	require.NoError(t, update(map[string]any{"Name": "web"}))
	got, _ = h.Read(t.Context(), testRegion, arn)
	require.Equal(t, true, got["Enabled"], "a template that removes Enabled enables the accelerator")

	api.transaction[arn] = true
	require.Contains(t, requireNotReady(t, update(map[string]any{"Name": "other"})), "another change")
	delete(api.transaction, arn)

	for _, read := range []string{"DescribeCustomRoutingAccelerator", "DescribeCustomRoutingAcceleratorAttributes", "ListTagsForResource"} {
		api.errs[read] = throttle
		requireFailure(t, update(acceleratorProps(map[string]any{"Name": "other"})), native.OutcomeRejected, false)
		delete(api.errs, read)
	}
	api.errs["DescribeCustomRoutingAccelerator"] = apiFault(codeInternal, "oops")
	require.ErrorContains(t, update(map[string]any{"Name": "other"}), codeInternal)
	delete(api.errs, "DescribeCustomRoutingAccelerator")

	api.store.Remove(acceleratorType, arn)
	require.ErrorIs(t, update(map[string]any{"Name": "other"}), native.ErrNotFound)
	requireFailure(t, update(map[string]any{"Name": "a b"}), native.OutcomeRejected, true)
}

// Test_CustomRoutingAccelerator_UpdateOnlyPatch checks that an update changes only what the template changed: a
// rename keeps an accelerator disabled, flow logs, and tags set outside Radius.
func Test_CustomRoutingAccelerator_UpdateOnlyPatch(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	h := NewCustomRoutingAccelerator(api)
	props := map[string]any{"Name": "web"}
	arn := createAcc(t, h, props, "t")
	_, err := api.UpdateCustomRoutingAccelerator(t.Context(), &globalaccelerator.UpdateCustomRoutingAcceleratorInput{AcceleratorArn: aws.String(arn), Enabled: aws.Bool(false)})
	require.NoError(t, err)
	_, err = api.UpdateCustomRoutingAcceleratorAttributes(t.Context(), &globalaccelerator.UpdateCustomRoutingAcceleratorAttributesInput{
		AcceleratorArn: aws.String(arn), FlowLogsEnabled: aws.Bool(true), FlowLogsS3Bucket: aws.String(testBucket), FlowLogsS3Prefix: aws.String("outside"),
	})
	require.NoError(t, err)
	_, err = api.TagResource(t.Context(), &globalaccelerator.TagResourceInput{ResourceArn: aws.String(arn), Tags: []types.Tag{tag("owner", "ops")}})
	require.NoError(t, err)

	require.NoError(t, updater(t, h, arn, props)(map[string]any{"Name": "web-2"}))
	got, err := h.Read(t.Context(), testRegion, arn)
	require.NoError(t, err)
	require.Equal(t, "web-2", got["Name"])
	require.Equal(t, false, got["Enabled"], "the template never set Enabled")
	require.Equal(t, "outside", got["FlowLogsS3Prefix"], "the template never set flow logs")
	require.Equal(t, []any{map[string]any{"Key": "owner", "Value": "ops"}}, got["Tags"], "the template never set tags")
}

// failEnable answers calls that turn on flow logs with err, after applying the call when apply is set, and makes
// reads of flow logs fail with readErr once a call failed.
type failEnable struct {
	*fake
	err     error
	apply   bool
	other   string
	all     bool
	readErr error
	failed  bool
}

func (f *failEnable) UpdateCustomRoutingAcceleratorAttributes(ctx context.Context, in *globalaccelerator.UpdateCustomRoutingAcceleratorAttributesInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.UpdateCustomRoutingAcceleratorAttributesOutput, error) {
	if !aws.ToBool(in.FlowLogsEnabled) || f.failed && !f.all {
		return f.fake.UpdateCustomRoutingAcceleratorAttributes(ctx, in, opts...)
	}
	f.failed = true
	if f.apply {
		if f.other != "" {
			in.FlowLogsS3Prefix = aws.String(f.other)
		}
		if _, err := f.fake.UpdateCustomRoutingAcceleratorAttributes(ctx, in, opts...); err != nil {
			return nil, err
		}
	}
	return nil, f.err
}

func (f *failEnable) DescribeCustomRoutingAcceleratorAttributes(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingAcceleratorAttributesInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingAcceleratorAttributesOutput, error) {
	if f.failed && f.readErr != nil {
		return nil, f.readErr
	}
	return f.fake.DescribeCustomRoutingAcceleratorAttributes(ctx, in, opts...)
}

// Test_CustomRoutingAccelerator_FlowLogsMove checks that a change of flow logs destination that AWS doesn't take
// leaves flow logs on with the earlier destination, and that a lost answer is read back before deciding.
func Test_CustomRoutingAccelerator_FlowLogsMove(t *testing.T) {
	lost := errors.New("connection reset")
	for name, tc := range map[string]struct {
		api       func(*fake) API
		bucket    string
		outcome   native.Outcome
		client    bool
		throttled bool
		want      string
	}{
		"AWS refuses the bucket": {
			api: func(f *fake) API { return f }, bucket: "missing-bucket", outcome: native.OutcomePartial, client: true, want: "true " + testBucket + " logs",
		},
		"the answer is lost, and AWS didn't turn them on": {
			api: func(f *fake) API { return &failEnable{fake: f, err: lost} }, outcome: native.OutcomePartial, want: "true " + testBucket + " logs",
		},
		"the answer is lost, and AWS turned them on": {
			api: func(f *fake) API { return &failEnable{fake: f, err: lost, apply: true} }, want: "true " + testBucket + " new",
		},
		"the answer is lost, and AWS turned them on elsewhere": {
			api:     func(f *fake) API { return &failEnable{fake: f, err: lost, apply: true, other: "elsewhere"} },
			outcome: native.OutcomeUnknown, want: "true " + testBucket + " elsewhere",
		},
		"the answer is lost, and the read back fails": {
			api:     func(f *fake) API { return &failEnable{fake: f, err: lost, readErr: throttle} },
			outcome: native.OutcomeUnknown, throttled: true, want: "false " + testBucket + " logs",
		},
		"AWS refuses the bucket, and turning the old one on again fails": {
			api:     func(f *fake) API { return &failEnable{fake: f, err: apiFault(codeInvalid, "no"), all: true} },
			outcome: native.OutcomePartial, want: "false " + testBucket + " logs",
		},
		"AWS throttles both calls that turn flow logs on": {
			api:     func(f *fake) API { return &failEnable{fake: f, err: throttle, all: true} },
			outcome: native.OutcomePartial, throttled: true, want: "false " + testBucket + " logs",
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFake(awsfake.NewCloudControl())
			arn := createAcc(t, NewCustomRoutingAccelerator(api), acceleratorProps(nil), "t")
			bucket := tc.bucket
			if bucket == "" {
				bucket = testBucket
			}
			desired := acceleratorProps(map[string]any{"FlowLogsS3Bucket": bucket, "FlowLogsS3Prefix": "new"})
			h := NewCustomRoutingAccelerator(tc.api(api))
			err := h.Update(t.Context(), native.UpdateRequest{Identifier: arn, Desired: desired, Patch: patchOf(t, acceleratorProps(nil), desired)})
			if tc.outcome == 0 && tc.want == "true "+testBucket+" new" {
				require.NoError(t, err)
			} else {
				requireFailure(t, err, tc.outcome, tc.client)
			}
			require.Equal(t, tc.throttled, awsapi.Throttled(err), "UCP answers 429 when AWS throttled the call that decides the outcome: %v", err)
			require.NoError(t, flowLogs(arn, tc.want)(t.Context(), api))
		})
	}
}

// Test_CustomRoutingAccelerator_LengthsInCharacters checks that tags and the flow logs prefix are limited in
// characters, as AWS counts them, not in bytes.
func Test_CustomRoutingAccelerator_LengthsInCharacters(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	h := NewCustomRoutingAccelerator(api)
	jp := func(n int) string { return strings.Repeat("あ", n) }
	tags := func(key string, value string) map[string]any {
		return acceleratorProps(map[string]any{"Tags": []any{map[string]any{"Key": key, "Value": value}}})
	}
	for i, props := range []map[string]any{
		tags(jp(100), jp(100)),
		tags(jp(128), jp(256)),
		acceleratorProps(map[string]any{"FlowLogsS3Prefix": jp(maxPrefix)}),
	} {
		require.NoError(t, h.Validate(props))
		createAcc(t, h, props, fmt.Sprintf("t%d", i))
	}
	for _, props := range []map[string]any{
		tags(jp(129), "v"),
		tags("k", jp(257)),
		acceleratorProps(map[string]any{"FlowLogsS3Prefix": jp(maxPrefix + 1)}),
	} {
		requireFailure(t, h.Validate(props), native.OutcomeRejected, true)
	}
}

// Test_CustomRoutingAccelerator_TagQuota checks that an update that replaces tags at the limit removes the old ones
// before it adds the new ones, so AWS never has more than 50.
func Test_CustomRoutingAccelerator_TagQuota(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	h := NewCustomRoutingAccelerator(api)
	props := acceleratorProps(map[string]any{"Tags": manyTags(maxTags - radiusTags)})
	arn := createAcc(t, h, props, "t")
	require.Len(t, api.store.Resource(acceleratorType, arn)["Tags"], maxTags-radiusTags)
	require.Equal(t, "t", api.opTags[arn], "the operation tag is still there, so AWS has 49 tags")

	tags := manyTags(maxTags - radiusTags)
	tags[0] = map[string]any{"Key": "new-a", "Value": "v"}
	tags[1] = map[string]any{"Key": "new-b", "Value": "v"}
	desired := acceleratorProps(map[string]any{"Tags": tags})
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Identifier: arn, Desired: desired, Patch: patchOf(t, props, desired)}))
	require.ElementsMatch(t, tags, api.store.Resource(acceleratorType, arn)["Tags"])
}

func Test_CustomRoutingAccelerator_Delete(t *testing.T) {
	api := newSeeded()
	h := NewCustomRoutingAccelerator(api)
	require.Contains(t, requireWait(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), false), "has listeners")
	require.True(t, api.store.Resource(acceleratorType, testAcceleratorArn)["Enabled"].(bool), "nothing changes while it has listeners")
	api.store.Remove(listenerType, testListenerArn)

	for method, err := range map[string]error{"ListTagsForResource": throttle, "TagResource": apiFault(codeInvalid, "no")} {
		api.errs[method] = err
		requireFailure(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), native.OutcomeRejected, method == "TagResource")
		delete(api.errs, method)
		require.True(t, api.store.Resource(acceleratorType, testAcceleratorArn)["Enabled"].(bool), "nothing is disabled before the tag is on")
	}
	api.errs["UpdateCustomRoutingAccelerator"] = apiFault(codeInvalid, "no")
	requireFailure(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), native.OutcomePartial, true)
	require.NoError(t, tagsAre(testAcceleratorArn, disableTag+"=true")(t.Context(), api), "AWS refused the disable after the delete tagged the accelerator, so it is partly applied")
	requireFailure(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), native.OutcomeRejected, true)
	api.errs["UpdateCustomRoutingAccelerator"] = apiFault(codeTransaction, "busy")
	require.Contains(t, requireWait(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), true), "carries the tag "+disableTag)
	delete(api.errs, "UpdateCustomRoutingAccelerator")

	tagCalls := api.calls["TagResource"]
	require.Contains(t, requireWait(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), true), "is disabled, and AWS is deploying that")
	require.False(t, api.store.Resource(acceleratorType, testAcceleratorArn)["Enabled"].(bool))
	require.Equal(t, tagCalls, api.calls["TagResource"], "the tag an earlier attempt put on isn't sent again")
	require.NoError(t, tagsAre(testAcceleratorArn, disableTag+"=true")(t.Context(), api), "the delete marks the accelerator before it disables it")
	require.Contains(t, requireWait(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), true), "is disabled, and AWS is deploying that (IN_PROGRESS)")

	free := api.hold(testAcceleratorArn)
	racing := &deployedOnce{fake: api}
	require.Contains(t, requireWait(t, NewCustomRoutingAccelerator(racing).Delete(t.Context(), testRegion, testAcceleratorArn), true), codeNotDisabled,
		"AWS's answer for an accelerator still deploying is NotReady")
	free()
	api.busy[testAcceleratorArn] = 0

	api.errs["DeleteCustomRoutingAccelerator"] = apiFault(codeInvalid, "no")
	requireFailure(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), native.OutcomeRejected, true)
	delete(api.errs, "DeleteCustomRoutingAccelerator")
	api.errs["ListCustomRoutingListeners"] = throttle
	requireFailure(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), native.OutcomeRejected, false)
	delete(api.errs, "ListCustomRoutingListeners")

	require.NoError(t, h.Delete(t.Context(), testRegion, testAcceleratorArn))
	_, err := h.Progress(t.Context(), testRegion, testAcceleratorArn, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, testAcceleratorArn), native.ErrNotFound)
}

// deployedOnce reports the accelerator DEPLOYED to the first read, as when a change starts between the read and the
// delete.
type deployedOnce struct {
	*fake
	read bool
}

func (d *deployedOnce) DescribeCustomRoutingAccelerator(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingAcceleratorInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingAcceleratorOutput, error) {
	out, err := d.fake.DescribeCustomRoutingAccelerator(ctx, in, opts...)
	if err == nil && !d.read {
		d.read = true
		out.Accelerator.Status = types.CustomRoutingAcceleratorStatusDeployed
	}
	return out, err
}

func Test_CustomRoutingAccelerator_ListFindCleanup(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	h := NewCustomRoutingAccelerator(api)
	arns := []string{}
	for i := range 105 {
		arns = append(arns, createAcc(t, h, map[string]any{"Name": "a"}, fmt.Sprintf("t%d", i)))
	}
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 105, "the list pages")
	require.Equal(t, map[string]any{"Name": "a", "Enabled": true}, map[string]any{"Name": resources[0].Properties["Name"], "Enabled": resources[0].Properties["Enabled"]})

	found, err := h.Find(t.Context(), native.CreateRequest{ClientToken: "t104"})
	require.NoError(t, err)
	require.Equal(t, arns[104], found)
	found, err = h.Find(t.Context(), native.CreateRequest{ClientToken: "missing"})
	require.NoError(t, err)
	require.Empty(t, found)
	api.opTags[arns[0]] = "t104"
	_, err = h.Find(t.Context(), native.CreateRequest{ClientToken: "t104"})
	require.ErrorContains(t, err, "can't tell which one")

	require.NoError(t, h.Cleanup(t.Context(), testRegion, arns[1], "other"))
	require.Equal(t, "t1", api.opTags[arns[1]], "Cleanup leaves the tag of another create")
	require.NoError(t, h.Cleanup(t.Context(), testRegion, arns[1], "t1"))
	require.NotContains(t, api.opTags, arns[1])

	gone := &goneAfterList{fake: api}
	resources, err = NewCustomRoutingAccelerator(gone).List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Empty(t, resources, "an accelerator deleted after the list is left out")
	found, err = NewCustomRoutingAccelerator(gone).Find(t.Context(), native.CreateRequest{ClientToken: "t5"})
	require.NoError(t, err)
	require.Empty(t, found)

	for _, method := range []string{"ListCustomRoutingAccelerators", "ListTagsForResource", "DescribeCustomRoutingAcceleratorAttributes"} {
		api.errs[method] = throttle
		_, err = h.List(t.Context(), testRegion)
		require.ErrorContains(t, err, "ThrottlingException", method)
		if method != "DescribeCustomRoutingAcceleratorAttributes" {
			_, err = h.Find(t.Context(), native.CreateRequest{ClientToken: "t5"})
			require.ErrorContains(t, err, "ThrottlingException", method)
		}
		delete(api.errs, method)
	}
}

// goneAfterList answers every read after a list as if the accelerator was deleted.
type goneAfterList struct {
	*fake
}

func (g *goneAfterList) DescribeCustomRoutingAcceleratorAttributes(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingAcceleratorAttributesInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingAcceleratorAttributesOutput, error) {
	return nil, apiFault(codeAcceleratorNotFound, "gone")
}

func (g *goneAfterList) ListTagsForResource(ctx context.Context, in *globalaccelerator.ListTagsForResourceInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.ListTagsForResourceOutput, error) {
	return nil, apiFault(codeAcceleratorNotFound, "gone")
}

func Test_CustomRoutingAccelerator_Progress(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	h := NewCustomRoutingAccelerator(api)
	arn := createAcc(t, h, map[string]any{"Name": "a"}, "t")
	progress, err := h.Progress(t.Context(), testRegion, arn, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "IN_PROGRESS", Waiting: statusDeployed}, progress)
	progress, err = h.Progress(t.Context(), testRegion, arn, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, "deleted", progress.Waiting)
	for range busyReads {
		_, _ = h.Progress(t.Context(), testRegion, arn, native.OperationUpdate)
	}
	progress, err = h.Progress(t.Context(), testRegion, arn, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	api.errs["DescribeCustomRoutingAccelerator"] = throttle
	_, err = h.Progress(t.Context(), testRegion, arn, native.OperationCreate)
	require.False(t, errors.As(err, new(*native.Failure)), "a throttled read leaves the operation waiting: %v", err)
	_, err = h.Read(t.Context(), testRegion, arn)
	require.ErrorContains(t, err, "ThrottlingException")
}

func Test_AcceleratorProperties(t *testing.T) {
	got := acceleratorProperties(&types.CustomRoutingAccelerator{
		AcceleratorArn: aws.String(testAcceleratorArn), Name: aws.String("a"), Enabled: aws.Bool(true),
		IpSets: []types.IpSet{
			{IpAddressFamily: types.IpAddressFamilyIPv4, IpAddresses: []string{"192.0.2.1"}},
			{IpAddressFamily: types.IpAddressFamilyIPv6, IpAddresses: []string{"2001:db8::1"}},
		},
	}, &types.CustomRoutingAcceleratorAttributes{FlowLogsEnabled: aws.Bool(false), FlowLogsS3Bucket: aws.String("kept"), FlowLogsS3Prefix: aws.String("kept")},
		[]types.Tag{{Key: aws.String(awsapi.OperationTag), Value: aws.String("t")}})
	require.Equal(t, map[string]any{
		"AcceleratorArn": testAcceleratorArn, "Name": "a", "Enabled": true, "FlowLogsEnabled": false, "Ipv4Addresses": []any{"192.0.2.1"},
	}, got, "IPv6 addresses, AWS's kept flow logs bucket, and the operation tag are left out")
}

func Test_StartError(t *testing.T) {
	require.NoError(t, startError(nil))
	internal := apiFault(codeInternal, "oops")
	require.Same(t, internal, startError(internal), "AWS's own failure, sent with status 400, is no rejection")
	require.NoError(t, readError(nil))
	require.ErrorIs(t, readError(native.ErrNotFound), native.ErrNotFound)

	partial := partly(&native.Failure{Message: "m", ClientError: true, Outcome: native.OutcomeRejected})
	requireFailure(t, partial, native.OutcomePartial, true)
	unknown := &native.Failure{Message: "m", Outcome: native.OutcomeUnknown}
	require.Same(t, unknown, partly(unknown))
	requireFailure(t, partly(errors.New("lost")), native.OutcomePartial, false)
}

// emptyOutputs answers every describe with no resource, as AWS never does.
type emptyOutputs struct {
	*fake
}

func (e *emptyOutputs) DescribeCustomRoutingAccelerator(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingAcceleratorInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingAcceleratorOutput, error) {
	return &globalaccelerator.DescribeCustomRoutingAcceleratorOutput{}, nil
}

func (e *emptyOutputs) DescribeCustomRoutingAcceleratorAttributes(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingAcceleratorAttributesInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingAcceleratorAttributesOutput, error) {
	return &globalaccelerator.DescribeCustomRoutingAcceleratorAttributesOutput{}, nil
}

func (e *emptyOutputs) DescribeCustomRoutingListener(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingListenerInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingListenerOutput, error) {
	return &globalaccelerator.DescribeCustomRoutingListenerOutput{}, nil
}

func (e *emptyOutputs) DescribeCustomRoutingEndpointGroup(ctx context.Context, in *globalaccelerator.DescribeCustomRoutingEndpointGroupInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.DescribeCustomRoutingEndpointGroupOutput, error) {
	return &globalaccelerator.DescribeCustomRoutingEndpointGroupOutput{}, nil
}

// Test_EmptyOutputs checks that a describe that returns no resource reads as not found, and attributes that return no
// settings as flow logs off.
func Test_EmptyOutputs(t *testing.T) {
	api := &emptyOutputs{fake: newSeeded()}
	_, err := NewCustomRoutingAccelerator(api).Read(t.Context(), testRegion, testAcceleratorArn)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = NewCustomRoutingListener(api).Read(t.Context(), testRegion, testListenerArn)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = NewCustomRoutingEndpointGroup(api).Read(t.Context(), testRegion, testListenerArn+"/endpoint-group/00000000000a")
	require.ErrorIs(t, err, native.ErrNotFound)
	attrs, err := NewCustomRoutingAccelerator(api).attributes(t.Context(), testAcceleratorArn)
	require.NoError(t, err)
	require.False(t, aws.ToBool(attrs.FlowLogsEnabled))
}

// Test_CustomRoutingAccelerator_DeployAfterReplacedDelete checks that a deploy of an unchanged template that leaves
// Enabled out enables an accelerator a delete disabled and didn't finish, as when the deploy replaces a delete that
// waits for AWS to deploy the disable.
func Test_CustomRoutingAccelerator_DeployAfterReplacedDelete(t *testing.T) {
	var api *fake
	d := nativetest.NewDeployment(t, nativetest.Suite{
		TypeName:    acceleratorType,
		Schema:      readSchema(t, "aws-globalaccelerator-customroutingaccelerator.json"),
		Metadata:    readSchema(t, "aws-globalaccelerator-customroutingaccelerator.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			api = newFake(store)
			return NewCustomRoutingAccelerator(api)
		},
		IdentifierProperty: "AcceleratorArn",
		WriteOnly:          []string{"IpAddresses"},
	})
	props := map[string]any{"Name": "web", "Tags": []any{map[string]any{"Key": "team", "Value": "web"}}}
	d.Deploy(props)
	arn := api.store.List(acceleratorType)[0]
	h := NewCustomRoutingAccelerator(api)
	require.Contains(t, requireWait(t, h.Delete(t.Context(), testRegion, arn), true), "is disabled")

	got, unknown, err := h.ReadRecorded(t.Context(), testRegion, arn, props)
	require.NoError(t, err)
	require.Equal(t, []string{"Name"}, unknown)
	require.NotContains(t, got, "Name")
	require.Equal(t, []any{map[string]any{"Key": "team", "Value": "web"}}, got["Tags"], "Radius's tag isn't a property")

	d.Deploy(props)
	require.True(t, api.store.Resource(acceleratorType, arn)["Enabled"].(bool), "the deploy enabled the accelerator again")
	require.NoError(t, tagsAre(arn, "team=web")(t.Context(), api), "and removed the delete's tag")
	got, unknown, err = h.ReadRecorded(t.Context(), testRegion, arn, props)
	require.NoError(t, err)
	require.Empty(t, unknown)
	require.Equal(t, "web", got["Name"])

	_, _, err = h.ReadRecorded(t.Context(), testRegion, "bad", nil)
	requireFailure(t, err, native.OutcomeRejected, true)
	api.errs["DescribeCustomRoutingAccelerator"] = throttle
	_, _, err = h.ReadRecorded(t.Context(), testRegion, arn, nil)
	require.ErrorContains(t, err, "ThrottlingException")
}

// lostDisable applies the first call that turns flow logs off, and loses its answer.
type lostDisable struct {
	*fake
	lost bool
}

func (l *lostDisable) UpdateCustomRoutingAcceleratorAttributes(ctx context.Context, in *globalaccelerator.UpdateCustomRoutingAcceleratorAttributesInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.UpdateCustomRoutingAcceleratorAttributesOutput, error) {
	out, err := l.fake.UpdateCustomRoutingAcceleratorAttributes(ctx, in, opts...)
	if err == nil && !aws.ToBool(in.FlowLogsEnabled) && !l.lost {
		l.lost = true
		return nil, errors.New("connection reset")
	}
	return out, err
}

// Test_CustomRoutingAccelerator_FlowLogsMoveResumed checks that an update whose first attempt turned flow logs off and
// lost the answer, sent again with the update's state, turns them on again where they were when AWS refuses the new
// bucket.
func Test_CustomRoutingAccelerator_FlowLogsMoveResumed(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	arn := createAcc(t, NewCustomRoutingAccelerator(api), acceleratorProps(nil), "t")
	h := NewCustomRoutingAccelerator(&lostDisable{fake: api})
	state, err := h.UpdateState(t.Context(), testRegion, arn, nil)
	require.NoError(t, err)
	require.JSONEq(t, `{"FlowLogsS3Bucket":"`+testBucket+`","FlowLogsS3Prefix":"logs"}`, state)

	desired := acceleratorProps(map[string]any{"FlowLogsS3Bucket": "missing-bucket"})
	request := native.UpdateRequest{Identifier: arn, Desired: desired, Patch: patchOf(t, acceleratorProps(nil), desired), State: state}
	err = h.Update(t.Context(), request)
	require.ErrorContains(t, err, "connection reset", "the first attempt stopped after AWS turned flow logs off")
	require.NoError(t, flowLogs(arn, "false "+testBucket+" logs")(t.Context(), api))

	require.Contains(t, requireFailure(t, h.Update(t.Context(), request), native.OutcomePartial, true), "turned them on again to "+testBucket+"/logs")
	require.NoError(t, flowLogs(arn, "true "+testBucket+" logs")(t.Context(), api), "flow logs are on where they were before the update")

	// An attempt whose state already names the template's destination only turns flow logs on.
	_, err = api.UpdateCustomRoutingAcceleratorAttributes(t.Context(), &globalaccelerator.UpdateCustomRoutingAcceleratorAttributesInput{AcceleratorArn: aws.String(arn), FlowLogsEnabled: aws.Bool(false)})
	require.NoError(t, err)
	request.Desired, request.Patch = acceleratorProps(nil), patchOf(t, desired, acceleratorProps(nil))
	require.NoError(t, h.Update(t.Context(), request))
	require.NoError(t, flowLogs(arn, "true "+testBucket+" logs")(t.Context(), api))

	progress, err := h.UpdateProgress(t.Context(), testRegion, arn, state)
	require.NoError(t, err)
	require.Equal(t, statusDeployed, progress.Waiting)
}

func Test_CustomRoutingAccelerator_UpdateState(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	h := NewCustomRoutingAccelerator(api)
	arn := createAcc(t, h, map[string]any{"Name": "a"}, "t")
	state, err := h.UpdateState(t.Context(), testRegion, arn, nil)
	require.NoError(t, err)
	require.Empty(t, state, "flow logs that are off have nothing to put back")
	_, err = h.UpdateState(t.Context(), testRegion, "bad", nil)
	requireFailure(t, err, native.OutcomeRejected, true)
	api.errs["DescribeCustomRoutingAcceleratorAttributes"] = throttle
	_, err = h.UpdateState(t.Context(), testRegion, arn, nil)
	requireFailure(t, err, native.OutcomeRejected, false)
	for _, bad := range []string{"", "{", `{"FlowLogsS3Bucket":"b"}`} {
		require.Nil(t, priorFlowLogs(bad), bad)
	}
}

// Test_CustomRoutingAccelerator_DeleteAtTagLimit checks that an accelerator with as many tags as AWS allows is
// deleted, disabled without the delete's tag, which AWS has no room for.
func Test_CustomRoutingAccelerator_DeleteAtTagLimit(t *testing.T) {
	api := newFake(awsfake.NewCloudControl())
	h := NewCustomRoutingAccelerator(api)
	arn := createAcc(t, h, map[string]any{"Name": "a"}, "t")
	require.NoError(t, h.Cleanup(t.Context(), testRegion, arn, "t"))
	require.NoError(t, tagAccelerator(arn, manySDKTags(maxTags)...)(t.Context(), api))

	api.errs["UpdateCustomRoutingAccelerator"] = apiFault(codeTransaction, "busy")
	require.Contains(t, requireWait(t, h.Delete(t.Context(), testRegion, arn), false), "another change", "AWS has changed nothing")
	delete(api.errs, "UpdateCustomRoutingAccelerator")
	require.Contains(t, requireWait(t, h.Delete(t.Context(), testRegion, arn), true), "is disabled")
	require.False(t, api.store.Resource(acceleratorType, arn)["Enabled"].(bool))
	require.Zero(t, api.calls["TagResource"]-1, "the delete sent no tag AWS has no room for")
	for range busyReads {
		require.Contains(t, requireWait(t, h.Delete(t.Context(), testRegion, arn), true), "IN_PROGRESS")
	}
	require.NoError(t, h.Delete(t.Context(), testRegion, arn))
	require.Nil(t, api.store.Resource(acceleratorType, arn))
}

// emptyFirstPage is the fake answering a list of listeners or endpoint groups with an empty page that still has a
// NextToken, which AWS's paginated lists may do.
type emptyFirstPage struct {
	*fake
}

func (e emptyFirstPage) ListCustomRoutingListeners(ctx context.Context, in *globalaccelerator.ListCustomRoutingListenersInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingListenersOutput, error) {
	return &globalaccelerator.ListCustomRoutingListenersOutput{NextToken: aws.String("more")}, nil
}

func (e emptyFirstPage) ListCustomRoutingEndpointGroups(ctx context.Context, in *globalaccelerator.ListCustomRoutingEndpointGroupsInput, opts ...func(*globalaccelerator.Options)) (*globalaccelerator.ListCustomRoutingEndpointGroupsOutput, error) {
	return &globalaccelerator.ListCustomRoutingEndpointGroupsOutput{NextToken: aws.String("more")}, nil
}

// Test_Delete_EmptyPageWithNextToken checks that a delete takes an empty page with a NextToken as children that may
// exist: the accelerator delete waits without disabling the accelerator, and the listener delete waits without
// deleting the listener.
func Test_Delete_EmptyPageWithNextToken(t *testing.T) {
	api := newSeeded()
	paged := emptyFirstPage{fake: api}
	require.Contains(t, requireWait(t, NewCustomRoutingAccelerator(paged).Delete(t.Context(), testRegion, testAcceleratorArn), false), "has listeners")
	require.True(t, api.store.Resource(acceleratorType, testAcceleratorArn)["Enabled"].(bool), "the accelerator isn't disabled")
	require.Zero(t, api.calls["UpdateCustomRoutingAccelerator"]+api.calls["TagResource"])

	require.Contains(t, requireNotReady(t, NewCustomRoutingListener(paged).Delete(t.Context(), testRegion, testListenerArn)), "has endpoint groups")
	require.Zero(t, api.calls["DeleteCustomRoutingListener"])
}

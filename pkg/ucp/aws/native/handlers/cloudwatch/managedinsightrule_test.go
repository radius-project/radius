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

package cloudwatch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

func handWritten(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

func tags(pairs ...string) []any {
	out := []any{}
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, map[string]any{"Key": pairs[i], "Value": pairs[i+1]})
	}
	return out
}

// ruleTemplate returns a template for the rule of template for endpointService.
func ruleTemplate(template string) map[string]any {
	return map[string]any{"ResourceARN": endpointService, "TemplateName": template}
}

func newRuleHandler() (*ManagedInsightRule, *fakeRuleAPI) {
	api := newFakeRuleAPI(awsfake.NewCloudControl())
	return newTestRuleHandler(api), api
}

// newTestRuleHandler returns the handler with api, waiting no time between the reads that confirm a change.
func newTestRuleHandler(api *fakeRuleAPI) *ManagedInsightRule {
	h := NewManagedInsightRule(api, api)
	h.confirmEvery = 0
	return h
}

func Test_Suite_ManagedInsightRule(t *testing.T) {
	ruleSuite(t, with(ruleTemplate(newConnections), map[string]any{"Tags": tags("env", "dev", "team", "network")}), false)
}

// Test_Suite_ManagedInsightRule_LowercaseState runs the suite for a template that sets State, while AWS returns the
// state in lowercase, which its docs don't rule out, so an unchanged redeploy only reads AWS.
func Test_Suite_ManagedInsightRule_LowercaseState(t *testing.T) {
	ruleSuite(t, with(ruleTemplate(newConnections), map[string]any{"State": ruleEnabled}), true)
}

// Test_Suite_ManagedInsightRule_EmptyTags runs the suite for a template that sets Tags to an empty list, so an
// unchanged redeploy only reads AWS.
func Test_Suite_ManagedInsightRule_EmptyTags(t *testing.T) {
	ruleSuite(t, with(ruleTemplate(newConnections), map[string]any{"Tags": []any{}}), false)
}

// Test_Suite_ManagedInsightRule_NoTags runs the suite for a template that leaves Tags out.
func Test_Suite_ManagedInsightRule_NoTags(t *testing.T) {
	ruleSuite(t, ruleTemplate(newConnections), false)
}

// ruleSuite runs the suite for properties. lowercase makes the fake return a rule's state in lowercase.
func ruleSuite(t *testing.T, properties map[string]any, lowercase bool) {
	// MultiCall disables the rule and sets one tag, and removes the template's tags when it has any.
	// Removing an empty tag list changes nothing in AWS, so only a template with tags has a property to remove.
	removable, calls := "", 2
	if list, _ := properties["Tags"].([]any); len(list) > 0 {
		removable, calls = "Tags", 3
	}
	// AWS keeps tags as a set, so tags in another order are the same.
	var otherForm map[string]any
	if list, _ := properties["Tags"].([]any); len(list) > 1 {
		otherForm = map[string]any{"Tags": append([]any{list[len(list)-1]}, list[:len(list)-1]...)}
	}
	tooManyTags := []any{}
	for i := range maxRuleTags + 1 {
		tooManyTags = append(tooManyTags, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
	}
	nativetest.Run(t, nativetest.Suite{
		TypeName:    managedInsightRuleType,
		Schema:      handWritten(t, "aws-cloudwatch-managedinsightrule.json"),
		Metadata:    handWritten(t, "aws-cloudwatch-managedinsightrule.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			api := newFakeRuleAPI(store)
			api.lowercase = lowercase
			return newTestRuleHandler(api)
		},
		Properties:       properties,
		Identifier:       endpointService + "|" + newConnections,
		Changed:          with(properties, map[string]any{"State": ruleDisabled, "Tags": tags("team", "platform")}),
		Removable:        removable,
		CreateOnlyChange: with(properties, map[string]any{"TemplateName": rejectedConnections}),
		OtherForm:        otherForm,
		Invalid: []map[string]any{
			with(properties, map[string]any{"TemplateName": "-dash"}),
			with(properties, map[string]any{"ResourceARN": "vpce-svc-0a1b2c3d4e5f60718"}),
			with(properties, map[string]any{"State": "enabled"}),
			with(properties, map[string]any{"Tags": tags("a", "1", "a", "2")}),
			with(properties, map[string]any{"Tags": tags("aws:team", "network")}),
			with(properties, map[string]any{"Tags": tags("team!", "network")}),
			with(properties, map[string]any{"Tags": tags("team", "net#work")}),
			with(properties, map[string]any{"Tags": tags("radius-operation-id", "x")}),
			with(properties, map[string]any{"Tags": tooManyTags}),
		},
		IdentifierProperties: func(identifier string) map[string]any {
			id, err := parseRuleID(identifier)
			require.NoError(t, err)
			return ruleTemplate(id.template)
		},
		MultiCall: with(properties, map[string]any{"State": ruleDisabled, "Tags": tags("team", "platform")}),
		Calls:     calls,
		FailCall: nativetest.FailCall(calls, func(h native.Handler) *nativetest.Failer {
			return &h.(*ManagedInsightRule).api.(*fakeRuleAPI).failer
		}),
		API: ruleAPI,
	})
}

// waitRule calls Progress until op finishes, and fails the test when it doesn't within 10 reads.
func waitRule(t *testing.T, h *ManagedInsightRule, identifier string, op native.Operation) {
	t.Helper()
	for range 10 {
		p, err := h.Progress(t.Context(), region, identifier, op)
		if op == native.OperationDelete && errors.Is(err, native.ErrNotFound) {
			return
		}
		require.NoError(t, err)
		if p.Done {
			require.Nil(t, p.Failure)
			return
		}
	}
	require.FailNow(t, "the operation never finished")
}

func createRule(t *testing.T, h *ManagedInsightRule, properties map[string]any) string {
	t.Helper()
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
	require.NoError(t, err)
	waitRule(t, h, id, native.OperationCreate)
	return id
}

// ruleUpdate returns the update of the rule from what Read returns to desired.
func ruleUpdate(t *testing.T, h *ManagedInsightRule, identifier string, desired map[string]any) native.UpdateRequest {
	t.Helper()
	current, err := h.Read(t.Context(), region, identifier)
	require.NoError(t, err)
	readable := with(current, map[string]any{"RuleName": nil, "Arn": nil})
	patch, err := jsondiff.Compare(readable, desired)
	require.NoError(t, err)
	return native.UpdateRequest{Region: region, Identifier: identifier, Current: current, Desired: desired, Patch: patch}
}

// requireRuleFailure checks that err is a native.Failure with outcome, and a message that has want.
func requireRuleFailure(t *testing.T, err error, outcome native.Outcome, want string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, "%v", err)
	require.Contains(t, failure.Message, want)
}

func Test_ManagedInsightRule_Identifier(t *testing.T) {
	h, api := newRuleHandler()
	id, err := h.Identifier(ruleTemplate(newConnections))
	require.NoError(t, err)
	require.Equal(t, endpointService+"|"+newConnections, id)
	for _, partial := range []map[string]any{{"ResourceARN": endpointService}, {"TemplateName": newConnections}} {
		id, err := h.Identifier(partial)
		require.NoError(t, err)
		require.Empty(t, id)
	}
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: map[string]any{"ResourceARN": endpointService}})
	requireRuleFailure(t, err, native.OutcomeRejected, "set ResourceARN and TemplateName")

	// An ARN with "|" is split at the last one, because a template name can't have one.
	parsed, err := parseRuleID("arn:aws:s3:::a|b|" + newConnections)
	require.NoError(t, err)
	require.Equal(t, ruleID{resourceARN: "arn:aws:s3:::a|b", template: newConnections}, parsed)

	for _, identifier := range []string{newConnections, "x|" + newConnections, endpointService + "|-x", endpointService + "|"} {
		_, err := h.Read(t.Context(), region, identifier)
		requireRuleFailure(t, err, native.OutcomeRejected, "")
		requireRuleFailure(t, h.Delete(t.Context(), region, identifier), native.OutcomeRejected, "")
		_, err = h.Progress(t.Context(), region, identifier, native.OperationCreate)
		requireRuleFailure(t, err, native.OutcomeRejected, "")
	}
	for _, properties := range []map[string]any{
		with(ruleTemplate(newConnections), map[string]any{"State": 1}),
		with(ruleTemplate(newConnections), map[string]any{"Tags": "team"}),
		with(ruleTemplate(newConnections), map[string]any{"Tags": []any{map[string]any{"Key": "", "Value": "v"}}}),
		with(ruleTemplate(newConnections), map[string]any{"ResourceARN": "arn:aws:ec2:us-west-2:1:" + string(make([]byte, maxResourceARN))}),
	} {
		_, err := h.Identifier(properties)
		requireRuleFailure(t, err, native.OutcomeRejected, "")
	}
	require.Zero(t, api.calls["ListManagedInsightRules"], "nothing invalid reaches AWS")
}

// Test_ManagedInsightRule_FirstLook checks the rule a create makes, and that a deleted rule AWS still lists keeps the
// delete waiting.
func Test_ManagedInsightRule_FirstLook(t *testing.T) {
	h, _ := newRuleHandler()
	id := createRule(t, h, ruleTemplate(newConnections))
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"ResourceARN": endpointService, "TemplateName": newConnections, "State": ruleEnabled,
		"RuleName": ruleNameOf(newConnections), "Arn": ruleARNOf(newConnections), "Tags": []any{},
	}, got)

	require.NoError(t, h.Delete(t.Context(), region, id))
	p, err := h.Progress(t.Context(), region, id, native.OperationDelete)
	require.NoError(t, err)
	require.False(t, p.Done, "AWS still lists the deleted rule")
	waitRule(t, h, id, native.OperationDelete)
	require.ErrorIs(t, h.Delete(t.Context(), region, id), native.ErrNotFound)
}

// Test_ManagedInsightRule_ListLag checks what happens if AWS lists a new rule only after a while, which its docs don't
// rule out. A create's progress reads again for up to listReads reads, so a short delay still finishes the create.
// After that UCP takes a create AWS doesn't list as one that never reached AWS, so the create fails asking for another
// deploy. That deploy finds the rule, or sends the create again, which AWS takes as the same rule, so AWS never has two.
func Test_ManagedInsightRule_ListLag(t *testing.T) {
	h, api := newRuleHandler()
	api.createLag = listReads - 1
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: ruleTemplate(rejectedConnections)})
	require.NoError(t, err)
	p, err := h.Progress(t.Context(), region, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, p.Done)

	// A rule AWS doesn't list within listReads reads.
	h, api = newRuleHandler()
	api.createLag = listReads + 2
	properties := with(ruleTemplate(newConnections), map[string]any{"Tags": tags("team", "a")})
	id, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
	require.NoError(t, err)
	_, err = h.Progress(t.Context(), region, id, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound)

	// The next deploy reads AWS, which may still not list the rule, and sends the create again.
	_, err = h.Read(t.Context(), region, id)
	require.ErrorIs(t, err, native.ErrNotFound)
	again, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
	require.NoError(t, err)
	require.Equal(t, id, again)
	waitRule(t, h, id, native.OperationCreate)
	require.Len(t, api.store.List(managedInsightRuleType), 1)
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, tags("team", "a"), got["Tags"])
}

// Test_ManagedInsightRule_CreateAgain checks that a create sent again, as UCP does after it lost the first, makes no
// second rule.
func Test_ManagedInsightRule_CreateAgain(t *testing.T) {
	h, api := newRuleHandler()
	properties := with(ruleTemplate(newConnections), map[string]any{"Tags": tags("team", "a")})
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
	require.NoError(t, err)
	again, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
	require.NoError(t, err)
	require.Equal(t, id, again)
	waitRule(t, h, id, native.OperationCreate)
	require.Len(t, api.store.List(managedInsightRuleType), 1)
}

// Test_ManagedInsightRule_ResponseFailures checks that a failure AWS reports in a 200 response of each call that
// changes a rule fails the operation, with AWS's message, instead of being taken as done.
func Test_ManagedInsightRule_ResponseFailures(t *testing.T) {
	h, api := newRuleHandler()
	api.failures["PutManagedInsightRules"] = failure("LimitExceededException", endpointService, "too many rules")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: ruleTemplate(newConnections)})
	require.Equal(t, endpointService+"|"+newConnections, id)
	requireRuleFailure(t, err, native.OutcomeUnknown, "too many rules")
	require.Empty(t, api.store.List(managedInsightRuleType))

	// A resource or a template AWS doesn't have.
	delete(api.failures, "PutManagedInsightRules")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(ruleTemplate("Other-Template"), nil)})
	requireRuleFailure(t, err, native.OutcomeUnknown, "no managed rule template")

	id = createRule(t, h, ruleTemplate(newConnections))
	for _, method := range []string{"DisableInsightRules", "DeleteInsightRules"} {
		api.failures[method] = failure("InternalServiceError", ruleNameOf(newConnections), method+" failed")
	}
	err = h.Update(t.Context(), ruleUpdate(t, h, id, with(ruleTemplate(newConnections), map[string]any{"State": ruleDisabled})))
	requireRuleFailure(t, err, native.OutcomeUnknown, "DisableInsightRules failed")
	requireRuleFailure(t, h.Delete(t.Context(), region, id), native.OutcomeUnknown, "DeleteInsightRules failed")
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, ruleEnabled, got["State"])
}

// Test_ManagedInsightRule_CreateDisabled checks a template that asks for a disabled rule. AWS makes a rule enabled, so
// Create disables it once AWS lists it, and when AWS still doesn't after findNew's reads, fails as partly applied, and
// the next deploy disables it.
func Test_ManagedInsightRule_CreateDisabled(t *testing.T) {
	h, api := newRuleHandler()
	api.createLag = listReads
	properties := with(ruleTemplate(newConnections), map[string]any{"State": ruleDisabled})
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
	requireRuleFailure(t, err, native.OutcomePartial, "Deploy again to disable it")
	require.Equal(t, endpointService+"|"+newConnections, id)
	waitRule(t, h, id, native.OperationCreate)
	require.NoError(t, h.Update(t.Context(), ruleUpdate(t, h, id, properties)))
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, ruleDisabled, got["State"])

	// When AWS lists the rule within findNew's reads, the create disables it.
	h, api = newRuleHandler()
	properties = with(ruleTemplate(rejectedConnections), map[string]any{"State": ruleDisabled})
	id, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
	require.NoError(t, err)
	got, err = h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, ruleDisabled, got["State"])
	require.Equal(t, 1, api.calls["DisableInsightRules"])
}

// Test_ManagedInsightRule_StateCase checks that a state AWS returns in lowercase reads as the template's, so a deploy
// of the same template changes nothing.
func Test_ManagedInsightRule_StateCase(t *testing.T) {
	h, api := newRuleHandler()
	api.lowercase = true
	properties := with(ruleTemplate(newConnections), map[string]any{"State": ruleEnabled})
	id := createRule(t, h, properties)
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, ruleEnabled, got["State"])

	// A patch that names State, such as after an update UCP can't confirm, sends nothing when AWS has the state.
	request := ruleUpdate(t, h, id, properties)
	request.Patch = jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/State", Value: ruleEnabled}}
	require.NoError(t, h.Update(t.Context(), request))
	require.Zero(t, api.calls["EnableInsightRules"])
}

// Test_ManagedInsightRule_Update checks that an update changes only what its patch names, from what AWS has now, and
// that a State the template no longer sets goes back to ENABLED.
func Test_ManagedInsightRule_Update(t *testing.T) {
	h, api := newRuleHandler()
	properties := with(ruleTemplate(newConnections), map[string]any{"State": ruleDisabled, "Tags": tags("a", "1", "b", "2")})
	id := createRule(t, h, with(properties, map[string]any{"State": nil}))
	require.NoError(t, h.Update(t.Context(), ruleUpdate(t, h, id, properties)))

	// Tags change outside Radius. A patch that names only State leaves them.
	_, err := api.TagResource(t.Context(), tagInput(ruleARNOf(newConnections), tag("c", "3")))
	require.NoError(t, err)
	request := ruleUpdate(t, h, id, with(properties, map[string]any{"State": nil}))
	request.Patch = jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/State"}}
	require.NoError(t, h.Update(t.Context(), request))
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, ruleEnabled, got["State"])
	require.ElementsMatch(t, tags("a", "1", "b", "2", "c", "3"), got["Tags"])

	// A patch that names Tags sets the template's and removes the rest, read from AWS, not from the request.
	request = ruleUpdate(t, h, id, with(properties, map[string]any{"State": nil, "Tags": tags("a", "9")}))
	request.Current = with(request.Current, map[string]any{"Tags": nil})
	require.NoError(t, h.Update(t.Context(), request))
	got, err = h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, tags("a", "9"), got["Tags"])

	// A patch that replaces every property changes both.
	request = ruleUpdate(t, h, id, properties)
	request.Patch = jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "", Value: properties}}
	require.NoError(t, h.Update(t.Context(), request))
	got, err = h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, ruleDisabled, got["State"])
	require.Equal(t, tags("a", "1", "b", "2"), got["Tags"])

	// An update that changes nothing reads nothing.
	calls := api.calls["ListManagedInsightRules"]
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: id, Desired: properties}))
	require.Equal(t, calls, api.calls["ListManagedInsightRules"])
	p, err := h.Progress(t.Context(), region, id, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, p.Done)
}

// Test_ManagedInsightRule_AWSTags checks that tags AWS adds are never read, so a deploy never removes them.
func Test_ManagedInsightRule_AWSTags(t *testing.T) {
	h, api := newRuleHandler()
	id := createRule(t, h, ruleTemplate(newConnections))
	// Only AWS can add a tag with the aws: prefix, so it goes straight into the store.
	stored := api.store.Resource(managedInsightRuleType, id)
	stored["Tags"] = tags("aws:cloudformation:stack-name", "s")
	api.store.Put(managedInsightRuleType, id, stored)
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, []any{}, got["Tags"])

	require.NoError(t, h.Update(t.Context(), ruleUpdate(t, h, id, with(ruleTemplate(newConnections), map[string]any{"Tags": tags("a", "1")}))))
	require.Zero(t, api.calls["UntagResource"])
}

// Test_ManagedInsightRule_FailsBeforeChange checks that a read that fails before an update or delete sends anything
// is reported as rejected, so UCP drops the update's values instead of counting them as possibly applied.
func Test_ManagedInsightRule_FailsBeforeChange(t *testing.T) {
	h, api := newRuleHandler()
	id := createRule(t, h, ruleTemplate(newConnections))
	disable := ruleUpdate(t, h, id, with(ruleTemplate(newConnections), map[string]any{"State": ruleDisabled, "Tags": tags("a", "1")}))
	for _, method := range []string{"ListManagedInsightRules", "GetCallerIdentity", "ListTagsForResource"} {
		api.errs[method] = errors.New(method + " down")
		requireRuleFailure(t, h.Update(t.Context(), disable), native.OutcomeRejected, method+" down")
		delete(api.errs, method)
	}
	api.errs["ListManagedInsightRules"] = errors.New("list down")
	requireRuleFailure(t, h.Delete(t.Context(), region, id), native.OutcomeRejected, "list down")
	require.Zero(t, api.calls["DisableInsightRules"]+api.calls["TagResource"]+api.calls["DeleteInsightRules"])
}

// Test_ManagedInsightRule_CallErrors checks how the errors of the calls that change AWS are reported: the first call
// of an update AWS rejects changed nothing, and a later one fails partly applied.
func Test_ManagedInsightRule_CallErrors(t *testing.T) {
	h, api := newRuleHandler()
	id := createRule(t, h, ruleTemplate(newConnections))
	rejected := &smithy.GenericAPIError{Code: invalidValue, Message: "bad", Fault: smithy.FaultClient}

	api.errs["DisableInsightRules"] = rejected
	err := h.Update(t.Context(), ruleUpdate(t, h, id, with(ruleTemplate(newConnections), map[string]any{"State": ruleDisabled, "Tags": tags("a", "1")})))
	require.ErrorIs(t, err, rejected)
	require.Zero(t, api.calls["TagResource"])

	delete(api.errs, "DisableInsightRules")
	api.errs["TagResource"] = rejected
	err = h.Update(t.Context(), ruleUpdate(t, h, id, with(ruleTemplate(newConnections), map[string]any{"State": ruleDisabled, "Tags": tags("a", "1")})))
	requireRuleFailure(t, err, native.OutcomePartial, "bad")

	api.errs["PutManagedInsightRules"] = rejected
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: ruleTemplate(rejectedConnections)})
	require.ErrorIs(t, err, rejected)

	api.errs["DeleteInsightRules"] = errors.New("delete down")
	require.ErrorContains(t, h.Delete(t.Context(), region, id), "delete down")

	// A rule deleted between the list and the tags reads as not found.
	api.errs["ListTagsForResource"] = &smithy.GenericAPIError{Code: ruleNotFound, Fault: smithy.FaultClient}
	_, err = h.Read(t.Context(), region, id)
	require.ErrorIs(t, err, native.ErrNotFound)

	// STS without an account or ARN.
	delete(api.errs, "ListTagsForResource")
	h = NewManagedInsightRule(api, noIdentity{})
	_, err = h.Read(t.Context(), region, id)
	require.ErrorContains(t, err, "no account ID")
}

// Test_ManagedInsightRule_Pages checks that a rule on a later page of the resource's templates is found, and that List
// returns nothing, because AWS lists managed rules only by resource.
func Test_ManagedInsightRule_Pages(t *testing.T) {
	h, _ := newRuleHandler()
	id := createRule(t, h, ruleTemplate(bytesByEndpoint))
	_, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	_, err = h.Read(t.Context(), region, endpointService+"|"+newConnections)
	require.ErrorIs(t, err, native.ErrNotFound)
	list, err := h.List(t.Context(), region)
	require.NoError(t, err)
	require.Empty(t, list)
}

func tagInput(arn string, tags ...types.Tag) *cloudwatch.TagResourceInput {
	return &cloudwatch.TagResourceInput{ResourceARN: aws.String(arn), Tags: tags}
}

// noIdentity is an STS client that returns no account or ARN.
type noIdentity struct{}

func (noIdentity) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	return &sts.GetCallerIdentityOutput{}, nil
}

// Test_ManagedInsightRule_InvalidInputs checks that a create or update with a value AWS would reject, or of an
// identifier that isn't a rule's, sends nothing, and that the errors of the calls that set State are returned.
func Test_ManagedInsightRule_InvalidInputs(t *testing.T) {
	h, api := newRuleHandler()
	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(ruleTemplate(newConnections), map[string]any{"State": "PAUSED"})})
	requireRuleFailure(t, err, native.OutcomeRejected, "State must be")
	requireRuleFailure(t, h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: "x"}), native.OutcomeRejected, "is not the identifier")
	id := createRule(t, h, ruleTemplate(newConnections))
	lists := api.calls["ListManagedInsightRules"]
	requireRuleFailure(t, h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: id, Desired: map[string]any{"Tags": "x"}}), native.OutcomeRejected, "Tags must be")
	require.Equal(t, 1, api.calls["PutManagedInsightRules"])
	require.Equal(t, lists, api.calls["ListManagedInsightRules"], "the update read nothing")

	// The calls that set State.
	disabled := with(ruleTemplate(newConnections), map[string]any{"State": ruleDisabled})
	require.NoError(t, h.Update(t.Context(), ruleUpdate(t, h, id, disabled)))
	api.errs["EnableInsightRules"] = errors.New("enable down")
	require.ErrorContains(t, h.Update(t.Context(), ruleUpdate(t, h, id, ruleTemplate(newConnections))), "enable down")

	// A create whose list fails after the rule was made fails partly applied.
	api.errs["ListManagedInsightRules"] = errors.New("list down")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: with(disabled, map[string]any{"TemplateName": rejectedConnections})})
	requireRuleFailure(t, err, native.OutcomePartial, "list down")
}

// Test_ManagedInsightRule_FullTags checks that an update of a rule with 50 tags that replaces a key removes the old key
// before it adds the new one, so the rule never has more than AWS allows. Tags AWS adds don't count.
func Test_ManagedInsightRule_FullTags(t *testing.T) {
	h, api := newRuleHandler()
	full := []any{}
	for i := range maxRuleTags {
		full = append(full, map[string]any{"Key": fmt.Sprintf("k%02d", i), "Value": "v"})
	}
	properties := with(ruleTemplate(newConnections), map[string]any{"Tags": full})
	id := createRule(t, h, properties)
	stored := api.store.Resource(managedInsightRuleType, id)
	stored["Tags"] = append(stored["Tags"].([]any), map[string]any{"Key": "aws:created-by", "Value": "aws"})
	api.store.Put(managedInsightRuleType, id, stored)

	replaced := append(slices.Clone(full[1:]), map[string]any{"Key": "new", "Value": "v"})
	require.NoError(t, h.Update(t.Context(), ruleUpdate(t, h, id, with(properties, map[string]any{"Tags": replaced}))))
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.ElementsMatch(t, replaced, got["Tags"])
}

// Test_ManagedInsightRule_ResourceDeleted checks a delete after the rule's resource was deleted, when AWS rejects the
// list of its managed rules. Nothing AWS documents ties a rule to its resource, so while the Region has a managed rule
// that may be this one, the delete fails with 400 naming it and changes nothing. Once the Region has no managed rule,
// this one doesn't exist, and the delete reports it gone, so UCP removes the record.
func Test_ManagedInsightRule_ResourceDeleted(t *testing.T) {
	h, api := newRuleHandler()
	id := createRule(t, h, ruleTemplate(newConnections))
	api.gone[endpointService] = true
	api.others["custom-rule"] = false

	err := h.Delete(t.Context(), region, id)
	requireRuleFailure(t, err, native.OutcomeRejected, ruleNameOf(newConnections))
	for _, want := range []string{endpointService, newConnections, "the record stays until the resource exists again"} {
		require.Contains(t, err.Error(), want)
	}
	require.NotErrorIs(t, err, native.ErrNotFound, "the rule may still exist")
	require.NotContains(t, err.Error(), "custom-rule", "a rule that isn't managed can't be this one")
	require.Len(t, api.store.List(managedInsightRuleType), 1)

	// The user deletes the rule in CloudWatch, but another resource's managed rule is still there.
	_, err = api.DeleteInsightRules(t.Context(), &cloudwatch.DeleteInsightRulesInput{RuleNames: []string{ruleNameOf(newConnections)}})
	require.NoError(t, err)
	api.others["other-resource-rule"] = true
	requireRuleFailure(t, h.Delete(t.Context(), region, id), native.OutcomeRejected, "other-resource-rule")

	delete(api.others, "other-resource-rule")
	require.ErrorIs(t, h.Delete(t.Context(), region, id), native.ErrNotFound)

	// A list that fails another way, or a failed DescribeInsightRules, is returned, never taken as not found.
	calls := api.calls["DescribeInsightRules"]
	api.errs["ListManagedInsightRules"] = errors.New("list down")
	requireRuleFailure(t, h.Delete(t.Context(), region, id), native.OutcomeRejected, "list down")
	require.Equal(t, calls, api.calls["DescribeInsightRules"])
	delete(api.errs, "ListManagedInsightRules")
	api.errs["DescribeInsightRules"] = errors.New("describe down")
	err = h.Delete(t.Context(), region, id)
	require.ErrorContains(t, err, "describe down")
	require.NotErrorIs(t, err, native.ErrNotFound)
}

// Test_ManagedInsightRule_IsManaged checks that a rule counts as managed by ManagedRule or by the schema AWS documents
// for managed rules.
func Test_ManagedInsightRule_IsManaged(t *testing.T) {
	require.True(t, isManaged(types.InsightRule{ManagedRule: aws.Bool(true)}))
	require.True(t, isManaged(types.InsightRule{Schema: aws.String(managedSchema)}))
	require.False(t, isManaged(types.InsightRule{Schema: aws.String(customSchema), ManagedRule: aws.Bool(false)}))
	// AWS's API reference marks ManagedRule optional, so a rule only counts as one the caller made when AWS says so.
	require.False(t, isManaged(types.InsightRule{Schema: aws.String("not json"), ManagedRule: aws.Bool(false)}))
	require.False(t, isManaged(types.InsightRule{Schema: aws.String(customSchema)}))
	require.True(t, isManaged(types.InsightRule{Schema: aws.String("not json")}))
	require.True(t, isManaged(types.InsightRule{}))
}

// Test_ManagedInsightRule_DeleteProgressResourceDeleted checks a delete's progress after the rule's resource was
// deleted, when AWS rejects the list of its managed rules: it is done once the Region has no managed rule, and fails
// with an unknown outcome that says what to do while one may be this rule. A throttled list stays an error, so the
// worker reads again, and so does one AWS failed.
func Test_ManagedInsightRule_DeleteProgressResourceDeleted(t *testing.T) {
	h, api := newRuleHandler()
	id := createRule(t, h, ruleTemplate(newConnections))
	require.NoError(t, h.Delete(t.Context(), region, id))
	api.gone[endpointService] = true

	_, err := h.Progress(t.Context(), region, id, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	api.others["other-resource-rule"] = true
	_, err = h.Progress(t.Context(), region, id, native.OperationDelete)
	requireRuleFailure(t, err, native.OutcomeUnknown, "other-resource-rule")
	require.NotErrorIs(t, err, native.ErrNotFound, "the rule may still exist")

	calls := api.calls["DescribeInsightRules"]
	throttled := &smithy.GenericAPIError{Code: "Throttling", Message: "slow down", Fault: smithy.FaultClient}
	for _, listErr := range []error{throttled, errors.New("list down")} {
		api.errs["ListManagedInsightRules"] = listErr
		_, err = h.Progress(t.Context(), region, id, native.OperationDelete)
		require.ErrorIs(t, err, listErr)
		var failure *native.Failure
		require.False(t, errors.As(err, &failure), "a read that failed for now ends nothing")
	}
	require.Equal(t, calls, api.calls["DescribeInsightRules"])

	// Delete takes a throttled list the same way: no fallback, and AWS's error.
	api.errs["ListManagedInsightRules"] = throttled
	err = h.Delete(t.Context(), region, id)
	require.ErrorContains(t, err, "slow down")
	require.NotErrorIs(t, err, native.ErrNotFound)
	require.Equal(t, calls, api.calls["DescribeInsightRules"])
}

// Test_ManagedInsightRule_IsThrottle checks that a throttle is told by AWS's code or by a 429 status, and that another
// rejection isn't one.
func Test_ManagedInsightRule_IsThrottle(t *testing.T) {
	status := func(code int) error {
		return &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code}}, Err: errors.New("rejected")}
	}
	require.True(t, isThrottle(status(http.StatusTooManyRequests)))
	require.True(t, isThrottle(&smithy.GenericAPIError{Code: "Throttling"}))
	require.False(t, isThrottle(status(http.StatusBadRequest)))
	require.False(t, isThrottle(&smithy.GenericAPIError{Code: invalidValue}))
}

// Test_ManagedInsightRule_BareManagedRule checks that a managed rule DescribeInsightRules gives without ManagedRule,
// which AWS's API reference marks optional, still counts as one that may be this rule, so a delete after the resource
// was deleted never drops the record while it may exist.
func Test_ManagedInsightRule_BareManagedRule(t *testing.T) {
	h, api := newRuleHandler()
	id := createRule(t, h, ruleTemplate(newConnections))
	api.gone[endpointService] = true
	api.bareManaged = true
	api.others["other-resource-rule"] = true
	_, err := api.DeleteInsightRules(t.Context(), &cloudwatch.DeleteInsightRulesInput{RuleNames: []string{ruleNameOf(newConnections)}})
	require.NoError(t, err)

	err = h.Delete(t.Context(), region, id)
	requireRuleFailure(t, err, native.OutcomeRejected, "other-resource-rule")
	_, err = h.Progress(t.Context(), region, id, native.OperationDelete)
	requireRuleFailure(t, err, native.OutcomeUnknown, "other-resource-rule")
}

// Test_ManagedInsightRule_OmittedListFields checks a list that leaves out TemplateName or RuleName, which AWS's API
// reference marks optional, for a template that has a rule. The handler can't tell whether that rule is this one, so
// a read, a delete, and progress fail and keep the record, and never take the rule as gone.
func Test_ManagedInsightRule_OmittedListFields(t *testing.T) {
	for _, omit := range []string{"TemplateName", "RuleName"} {
		t.Run(omit, func(t *testing.T) {
			h, api := newRuleHandler()
			id := createRule(t, h, ruleTemplate(newConnections))
			api.omitTemplate, api.omitRuleName = omit == "TemplateName", omit == "RuleName"

			_, err := h.Read(t.Context(), region, id)
			require.ErrorContains(t, err, omit)
			require.NotErrorIs(t, err, native.ErrNotFound)
			for _, op := range []native.Operation{native.OperationCreate, native.OperationDelete} {
				_, err = h.Progress(t.Context(), region, id, op)
				require.ErrorContains(t, err, omit)
				require.NotErrorIs(t, err, native.ErrNotFound)
			}
			err = h.Delete(t.Context(), region, id)
			require.ErrorContains(t, err, omit)
			require.NotErrorIs(t, err, native.ErrNotFound)
			require.Len(t, api.store.List(managedInsightRuleType), 1)
		})
	}
}

// Test_ManagedInsightRule_CreateUnknownKeepsIdentifier checks that a create whose outcome is unknown, such as a lost
// response after AWS made the rule, returns the rule's identifier, so UCP keeps the record and a recording registers
// cleanup. Only a create AWS rejected returns none.
func Test_ManagedInsightRule_CreateUnknownKeepsIdentifier(t *testing.T) {
	h, api := newRuleHandler()
	api.failer.FailOn(0, errors.New("connection reset"), true)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: ruleTemplate(newConnections)})
	require.ErrorContains(t, err, "connection reset")
	require.Equal(t, endpointService+"|"+newConnections, id)
	require.Len(t, api.store.List(managedInsightRuleType), 1, "AWS made the rule")

	api.errs["PutManagedInsightRules"] = &smithy.GenericAPIError{Code: invalidValue, Message: "bad", Fault: smithy.FaultClient}
	id, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: ruleTemplate(rejectedConnections)})
	require.Error(t, err)
	require.Empty(t, id, "AWS rejected the create")
}

// Test_ManagedInsightRule_UpdateConfirmed checks that an update waits for AWS's reads to show the change, which AWS
// may not do at once, and fails with an unknown outcome that asks for another deploy when they never do.
func Test_ManagedInsightRule_UpdateConfirmed(t *testing.T) {
	h, api := newRuleHandler()
	id := createRule(t, h, ruleTemplate(newConnections))
	api.stateLag, api.tagLag = 2, 2
	desired := with(ruleTemplate(newConnections), map[string]any{"State": ruleDisabled, "Tags": tags("team", "a")})
	request := ruleUpdate(t, h, id, desired)
	require.NoError(t, h.Update(t.Context(), request))
	got, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, ruleDisabled, got["State"])
	require.Equal(t, tags("team", "a"), got["Tags"])

	// AWS never shows the change.
	api.stateLag = confirmAttempts + 1
	err = h.Update(t.Context(), ruleUpdate(t, h, id, ruleTemplate(newConnections)))
	requireRuleFailure(t, err, native.OutcomeUnknown, "Deploy again")

	api.stateLag = 0
	api.tagLag = confirmAttempts + 1
	err = h.Update(t.Context(), ruleUpdate(t, h, id, with(ruleTemplate(newConnections), map[string]any{"Tags": tags("team", "b")})))
	requireRuleFailure(t, err, native.OutcomeUnknown, "Deploy again")
}

// Test_ManagedInsightRule_CreateDisabledConfirmed checks that a create that disables the new rule waits for AWS's list
// to show it disabled, and otherwise fails with an unknown outcome and the rule's identifier.
func Test_ManagedInsightRule_CreateDisabledConfirmed(t *testing.T) {
	h, api := newRuleHandler()
	api.stateLag = confirmAttempts + 1
	properties := with(ruleTemplate(newConnections), map[string]any{"State": ruleDisabled})
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
	require.Equal(t, endpointService+"|"+newConnections, id)
	requireRuleFailure(t, err, native.OutcomeUnknown, "Deploy again")

	h, api = newRuleHandler()
	api.stateLag = 2
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
	require.NoError(t, err)
}

// Test_ManagedInsightRule_ConfirmReadFails checks that a read that fails while a change is confirmed counts as one that
// doesn't show it, so the change fails with an unknown outcome that names the read's error.
func Test_ManagedInsightRule_ConfirmReadFails(t *testing.T) {
	h, api := newRuleHandler()
	id := createRule(t, h, ruleTemplate(newConnections))
	rule, err := parseRuleID(id)
	require.NoError(t, err)
	api.errs["ListManagedInsightRules"] = errors.New("list down")
	api.errs["ListTagsForResource"] = errors.New("tags down")
	err = h.confirm(t.Context(), rule, "disabling", h.showsState(t.Context(), region, rule, ruleDisabled))
	requireRuleFailure(t, err, native.OutcomeUnknown, "list down")
	err = h.confirm(t.Context(), rule, "tag change", h.showsTags(t.Context(), region, ruleARNOf(newConnections), nil))
	requireRuleFailure(t, err, native.OutcomeUnknown, "tags down")

}

// Test_ManagedInsightRule_CreateProgressCanceled checks that a create's progress, which reads again while AWS doesn't
// list the new rule, reads nothing once the request is canceled, and returns the cancellation.
func Test_ManagedInsightRule_CreateProgressCanceled(t *testing.T) {
	h, api := newRuleHandler()
	api.createLag = listReads + 2
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: ruleTemplate(newConnections)})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	lists := api.calls["ListManagedInsightRules"]
	_, err = h.Progress(ctx, region, id, native.OperationCreate)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, lists, api.calls["ListManagedInsightRules"])

	// Canceled after the first read.
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	api.onList = cancel
	_, err = h.Progress(ctx, region, id, native.OperationCreate)
	require.ErrorIs(t, err, context.Canceled)
}

// Test_ManagedInsightRule_ConfirmCanceledBeforeRead checks that a request canceled before confirm starts reads nothing,
// and fails with an unknown outcome whose cause is the cancellation.
func Test_ManagedInsightRule_ConfirmCanceledBeforeRead(t *testing.T) {
	h, _ := newRuleHandler()
	rule := ruleID{resourceARN: endpointService, template: newConnections}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reads := 0
	err := h.confirm(ctx, rule, "disabling", func() (bool, error) { reads++; return false, nil })
	requireRuleFailure(t, err, native.OutcomeUnknown, "canceled")
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, reads, "a canceled request reads nothing")
}

// Test_ManagedInsightRule_ConfirmCanceledBetweenReads checks that a request canceled after a read stops before the
// next one, even when the wait between reads is zero, and fails with the cancellation as its cause, not the read's
// error.
func Test_ManagedInsightRule_ConfirmCanceledBetweenReads(t *testing.T) {
	h, _ := newRuleHandler()
	rule := ruleID{resourceARN: endpointService, template: newConnections}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads := 0
	err := h.confirm(ctx, rule, "disabling", func() (bool, error) {
		reads++
		cancel()
		return false, errors.New("list down")
	})
	requireRuleFailure(t, err, native.OutcomeUnknown, "canceled")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, reads, "no read after the cancellation")
}

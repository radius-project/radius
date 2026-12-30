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

package codecommit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/codecommit"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	awsoperations "github.com/radius-project/radius/pkg/aws/operations"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const testRegion = "us-west-2"

// readSchema returns the hand-written schema file with the name.
func readSchema(t *testing.T, name string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + name)
	require.NoError(t, err)
	return string(b)
}

// with returns properties with changes, where a nil value removes the property.
func with(properties map[string]any, changes map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range properties {
		out[k] = v
	}
	for k, v := range changes {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// requireFailure checks that err is a native.Failure with the outcome and client error, and returns its message.
func requireFailure(t *testing.T, err error, outcome native.Outcome, clientError bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, clientError, failure.ClientError, failure.Message)
	return failure.Message
}

// requireNotReady checks that err is native.NotReady, and returns its reason.
func requireNotReady(t *testing.T, err error) string {
	t.Helper()
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	return notReady.Reason
}

// of returns the fake of a handler NewHandler returned.
func of(h native.Handler) *fake {
	switch h := h.(type) {
	case *ApprovalRuleTemplate:
		return h.api.(*fake)
	case *ApprovalRuleTemplateAssociation:
		return h.api.(*fake)
	}
	panic("not a CodeCommit handler")
}

// testTemplate is a template with a description, which the suite of ApprovalRuleTemplate deploys.
var testTemplate = map[string]any{
	"ApprovalRuleTemplateName":        testName,
	"ApprovalRuleTemplateContent":     testContent,
	"ApprovalRuleTemplateDescription": "Two approvers from the team",
}

func Test_Suite_ApprovalRuleTemplate(t *testing.T) {
	nativetest.Run(t, templateSuite(t))
}

// templateSuite returns the suite of ApprovalRuleTemplate.
func templateSuite(t *testing.T) nativetest.Suite {
	return nativetest.Suite{
		TypeName:    templateType,
		Schema:      readSchema(t, "aws-codecommit-approvalruletemplate.json"),
		Metadata:    readSchema(t, "aws-codecommit-approvalruletemplate.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addRepositories(store)
			api := newFake(store)
			api.awsForm = false
			return NewApprovalRuleTemplate(api)
		},
		IdentifierProperty: "ApprovalRuleTemplateName",
		Properties:         testTemplate,
		Identifier:         testName,
		Changed:            with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":2}]}`}),
		Removable:          "ApprovalRuleTemplateDescription",
		CreateOnlyChange:   with(testTemplate, map[string]any{"ApprovalRuleTemplateName": "one-approver"}),
		// AWS's form of the content, without whitespace, as AWS returned it in a recording.
		OtherForm: map[string]any{"ApprovalRuleTemplateContent": `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":1}]}`},
		MultiCall: with(testTemplate, map[string]any{
			"ApprovalRuleTemplateContent":     `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":3}]}`,
			"ApprovalRuleTemplateDescription": "Three approvers",
		}),
		Calls: 2,
		FailCall: nativetest.FailCall(2, func(h native.Handler) *nativetest.Failer {
			return &of(h).failer
		}),
		Invalid: []map[string]any{
			with(testTemplate, map[string]any{"ApprovalRuleTemplateName": "a/b"}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateName": " leading"}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateName": "trailing "}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateName": strings.Repeat("a", 101)}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateName": 5}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": "not json"}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": `["Version"]`}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": testContent + " {}"}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": map[string]any{"Version": "2018-11-08"}}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": `{"Version":"2018-11-08","DestinationReferences":["` + strings.Repeat("a", 3000) + `"],"Statements":[]}`}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": strings.Repeat("\U0001F600", 501)}),
			with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": 5}),
		},
		EmptyRejected:  []string{"ApprovalRuleTemplateName", "ApprovalRuleTemplateContent"},
		BusyOperations: []native.Operation{native.OperationDelete},
		Busy: func(h native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			id := properties["ApprovalRuleTemplateName"].(string) + "|" + testRepository
			store.Put(associationType, id, map[string]any{"ApprovalRuleTemplateName": properties["ApprovalRuleTemplateName"], "RepositoryName": testRepository})
			return func() { store.Remove(associationType, id) }
		},
		API: templateAPI,
	}
}

// newTemplateAPI returns a fake with the fake's repositories, which returns content in AWS's form.
func newTemplateAPI() *fake {
	store := awsfake.NewCloudControl()
	addRepositories(store)
	return newFake(store)
}

// createTemplate creates the template properties give, and fails the test unless AWS has it.
func createTemplate(t *testing.T, h *ApprovalRuleTemplate, properties map[string]any) {
	t.Helper()
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties})
	require.NoError(t, err)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
}

// templateUpdate reads the template and sends an update to desired, with the patch UCP computes from the template
// and the last deploy, lastApplied.
func templateUpdate(t *testing.T, h *ApprovalRuleTemplate, lastApplied map[string]any, desired map[string]any) error {
	t.Helper()
	current, err := h.Read(t.Context(), testRegion, testName)
	require.NoError(t, err)
	c, err := json.Marshal(current)
	require.NoError(t, err)
	d, err := json.Marshal(desired)
	require.NoError(t, err)
	patch, err := awsoperations.GeneratePatchWithOptions(c, d, []byte(readSchema(t, "aws-codecommit-approvalruletemplate.json")), awsoperations.PatchOptions{LastApplied: lastApplied, Equivalent: h.Options().Equivalent})
	require.NoError(t, err)
	return h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testName, Current: current, Desired: desired, Patch: patch})
}

// contentOf returns content whose DestinationReferences fill it to n characters in AWS's form, each reference made of
// fill, which is one character.
func contentOf(t *testing.T, n int, fill string) string {
	t.Helper()
	refs := []string{}
	encode := func(refs []string) string {
		b, err := json.Marshal(map[string]any{"Version": contentVersion, "DestinationReferences": refs, "Statements": []any{map[string]any{"Type": "Approvers"}}})
		require.NoError(t, err)
		return string(b)
	}
	for {
		next := encode(append(refs, strings.Repeat(fill, 200)))
		parsed, _ := parseContent(next)
		if contentLength(parsed) >= n {
			break
		}
		refs = append(refs, strings.Repeat(fill, 200))
	}
	parsed, _ := parseContent(encode(append(refs, "")))
	units := utf16Length(fill)
	refs = append(refs, strings.Repeat(fill, (n-contentLength(parsed))/units))
	content := encode(refs)
	parsed, _ = parseContent(content)
	require.Equal(t, n, contentLength(parsed))
	return content
}

func Test_ApprovalRuleTemplate_Validate(t *testing.T) {
	h := NewApprovalRuleTemplate(newTemplateAPI())
	valid := []map[string]any{
		with(testTemplate, map[string]any{"ApprovalRuleTemplateName": strings.Repeat("a", 100)}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateName": "."}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateName": "two  approvers_v1.0"}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": contentOf(t, 3000, "a")}),
		// AWS counted é as one character and 🙂 as two, as UTF-16 does.
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": contentOf(t, 3000, "\u00e9")}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": contentOf(t, 3000, "\U0001F642")}),
		// AWS doesn't count whitespace, and counts an escape such as \u002F as the character it stands for.
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": strings.Replace(contentOf(t, 3000, "/"), "/", `\u002F`, 100) + strings.Repeat(" ", 4000)}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": strings.Repeat("\u00e9", 1000)}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": strings.Repeat("\U0001F600", 500)}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": ""}),
		// A control character such as \u0001 counts as the six characters of its escape.
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": strings.Replace(contentOf(t, 2995, "a"), "a", `\u0001`, 1)}),
	}
	for _, properties := range valid {
		require.NoError(t, h.Validate(properties))
	}
	invalid := []map[string]any{
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": contentOf(t, 3001, "a")}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": strings.Replace(contentOf(t, 3000, "a"), "a", "\U0001F642", 1)}),
		// A quote, a backslash, and a control character are escaped in AWS's form, so they count more than once.
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": strings.Replace(contentOf(t, 3000, "a"), "a", `\"`, 1)}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": strings.Replace(contentOf(t, 3000, "a"), "a", `\\`, 1)}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": strings.Replace(contentOf(t, 3000, "a"), "a", `\n`, 1)}),
		with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": strings.Replace(contentOf(t, 2996, "a"), "a", `\u0001`, 1)}),
	}
	for _, properties := range invalid {
		require.Contains(t, requireFailure(t, h.Validate(properties), native.OutcomeRejected, true), "ApprovalRuleTemplateContent")
	}

	parsed, ok := parseContent(`{"a": true, "b": false, "c": null, "d": 1.50, "e": [], "f": {}}`)
	require.True(t, ok)
	require.Equal(t, len(`{"a":true,"b":false,"c":null,"d":1.50,"e":[],"f":{}}`), contentLength(parsed))
}

func Test_ApprovalRuleTemplate_Equivalent(t *testing.T) {
	stored := `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","ApprovalPoolMembers":["arn:aws:iam::123456789012:user/a/b"]}]}`
	for _, tc := range []struct {
		path     string
		template any
		stored   any
		want     bool
	}{
		{"ApprovalRuleTemplateContent", `{"Version": "2018-11-08", "Statements": [{"Type": "Approvers", "ApprovalPoolMembers": ["arn:aws:iam::123456789012:user/a\u002Fb"]}]}`, stored, true},
		{"ApprovalRuleTemplateContent", `{"Statements":[{"ApprovalPoolMembers":["arn:aws:iam::123456789012:user/a/b"],"Type":"Approvers"}],"Version":"2018-11-08"}`, stored, true},
		{"ApprovalRuleTemplateContent", `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","ApprovalPoolMembers":["arn:aws:iam::123456789012:user/a/c"]}]}`, stored, false},
		{"ApprovalRuleTemplateContent", `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":1}]}`, `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":1.0}]}`, false},
		{"ApprovalRuleTemplateContent", "not json", stored, false},
		{"ApprovalRuleTemplateContent", stored, "not json", false},
		{"ApprovalRuleTemplateContent", map[string]any{"Version": "2018-11-08"}, stored, false},
		{"ApprovalRuleTemplateContent", stored, nil, false},
		{"ApprovalRuleTemplateDescription", "a", "a", false},
	} {
		require.Equal(t, tc.want, templateEquivalent(tc.path, tc.template, tc.stored), "%v and %v", tc.template, tc.stored)
	}
}

func Test_ApprovalRuleTemplate_Create(t *testing.T) {
	api := newTemplateAPI()
	h := NewApprovalRuleTemplate(api)
	createTemplate(t, h, with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": ""}))
	properties, err := h.Read(t.Context(), testRegion, testName)
	require.NoError(t, err)
	require.NotContains(t, properties, "ApprovalRuleTemplateDescription", "an empty description is no description")
	require.Equal(t, `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":1}]}`, properties["ApprovalRuleTemplateContent"])
	for _, name := range []string{"ApprovalRuleTemplateId", "RuleContentSha256", "CreationDate", "LastModifiedDate", "LastModifiedUser"} {
		require.NotEmpty(t, properties[name], name)
	}

	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: testTemplate})
	require.Empty(t, id, "AWS rejected the only attempt, so the template with the name is another client's")
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "made outside this deploy")
	api.errs["CreateApprovalRuleTemplate"] = &awsretry.MaxAttemptsError{Attempt: 2, Err: apiFault(templateExists, "The template already exists.")}
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: testTemplate})
	require.Equal(t, testName, id, "an earlier attempt may have made the template, which UCP keeps")
	require.Contains(t, requireFailure(t, err, native.OutcomeUnknown, true), "an earlier attempt of this deploy may have made")
	delete(api.errs, "CreateApprovalRuleTemplate")

	for _, properties := range []map[string]any{with(testTemplate, map[string]any{"ApprovalRuleTemplateName": nil}), with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": nil})} {
		_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties})
		require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	}
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": "[]"})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be a JSON object")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(testTemplate, map[string]any{"ApprovalRuleTemplateName": "other", "ApprovalRuleTemplateContent": `{"Version":"2018-11-08","Statements":[]}`})})
	require.ErrorContains(t, err, invalidContent, "AWS's answer stands for content the handler can't check")
	require.Equal(t, 4, api.calls["CreateApprovalRuleTemplate"], "a template without a name or content is never sent")

	api.errs["CreateApprovalRuleTemplate"] = errors.New("connection reset")
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(testTemplate, map[string]any{"ApprovalRuleTemplateName": "other"})})
	require.Equal(t, "other", id, "AWS may have made the template")
	require.False(t, errors.As(err, new(*native.Failure)))
}

// Test_ApprovalRuleTemplate_MadeByCreate checks that a lost create's template is the create's only with the create's
// content, as JSON, and description.
func Test_ApprovalRuleTemplate_MadeByCreate(t *testing.T) {
	h := NewApprovalRuleTemplate(newTemplateAPI())
	_, err := h.MadeByCreate(t.Context(), testRegion, testName, testTemplate)
	require.ErrorIs(t, err, native.ErrNotFound)

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": nil})})
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		properties map[string]any
		made       bool
	}{
		"the create's values":  {properties: with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": nil}), made: true},
		"an empty description": {properties: with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": ""}), made: true},
		"the content with whitespace and keys in another order": {properties: with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": nil, "ApprovalRuleTemplateContent": `{ "Statements": [{"NumberOfApprovalsNeeded": 1, "Type": "Approvers"}], "Version": "2018-11-08" }`}), made: true},
		"another description": {properties: testTemplate},
		"other content":       {properties: with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": nil, "ApprovalRuleTemplateContent": `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":2}]}`})},
	} {
		t.Run(name, func(t *testing.T) {
			made, err := h.MadeByCreate(t.Context(), testRegion, testName, tc.properties)
			require.NoError(t, err)
			require.Equal(t, tc.made, made)
		})
	}
}

// Test_ApprovalRuleTemplate_NameTakenBeforeCreate checks a deploy whose name another client takes after UCP read AWS
// by it and before the create: AWS rejects the create, so the deploy gets 400 and UCP keeps no record, and a delete of
// the alias never touches the other client's template.
func Test_ApprovalRuleTemplate_NameTakenBeforeCreate(t *testing.T) {
	s := templateSuite(t)
	var api *takenOnCreate
	s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		addRepositories(store)
		f := newFake(store)
		f.awsForm = false
		api = &takenOnCreate{fake: f}
		return NewApprovalRuleTemplate(api)
	}
	d := nativetest.NewDeployment(t, s)
	other := map[string]any{"ApprovalRuleTemplateName": testName, "ApprovalRuleTemplateContent": `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":5}]}`}

	status, identifier := d.Put(testTemplate)
	require.Equal(t, http.StatusBadRequest, status)
	require.Empty(t, identifier, "UCP keeps no record of the other client's template")
	require.Equal(t, 1, api.calls["CreateApprovalRuleTemplate"])

	require.Less(t, d.Delete(), http.StatusBadRequest)
	require.Zero(t, api.calls["DeleteApprovalRuleTemplate"]+api.calls["UpdateApprovalRuleTemplateContent"]+api.calls["UpdateApprovalRuleTemplateDescription"])
	require.Equal(t, other, api.store.Resource(templateType, testName), "the other client's template is as it made it")
}

// takenOnCreate makes another client create a template named testName just before the handler's create reaches AWS.
type takenOnCreate struct {
	*fake
}

func (c *takenOnCreate) CreateApprovalRuleTemplate(ctx context.Context, in *codecommit.CreateApprovalRuleTemplateInput, opts ...func(*codecommit.Options)) (*codecommit.CreateApprovalRuleTemplateOutput, error) {
	if c.store.Resource(templateType, testName) == nil {
		_, err := c.fake.CreateApprovalRuleTemplate(ctx, &codecommit.CreateApprovalRuleTemplateInput{
			ApprovalRuleTemplateName:    aws.String(testName),
			ApprovalRuleTemplateContent: aws.String(`{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":5}]}`),
		})
		if err != nil {
			return nil, err
		}
		c.calls["CreateApprovalRuleTemplate"]--
	}
	return c.fake.CreateApprovalRuleTemplate(ctx, in, opts...)
}

// Test_ApprovalRuleTemplate_CreateSentOnce checks that a create whose first answer was lost, which AWS may have
// applied, is never sent again, so AWS's answer to a retry, ApprovalRuleTemplateNameAlreadyExistsException, never
// reads as AWS rejecting it.
func Test_ApprovalRuleTemplate_CreateSentOnce(t *testing.T) {
	cfg, calls := transport(func(operation string, n int) (int, string) {
		if n == 0 {
			return http.StatusInternalServerError, errorJSON("InternalFailure")
		}
		return http.StatusBadRequest, errorJSON(templateExists)
	})
	id, err := NewApprovalRuleTemplate(codecommit.NewFromConfig(cfg)).Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: testTemplate})
	require.Error(t, err)
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have made the template, so the outcome is unknown: %v", err)
	require.Equal(t, testName, id)
	require.Equal(t, 1, calls["CreateApprovalRuleTemplate"])
}

func Test_ApprovalRuleTemplate_Update(t *testing.T) {
	api := newTemplateAPI()
	h := NewApprovalRuleTemplate(api)
	createTemplate(t, h, testTemplate)

	spaced := with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": `{ "Version" : "2018-11-08", "Statements" : [ { "Type" : "Approvers", "NumberOfApprovalsNeeded" : 1 } ] }`})
	require.NoError(t, templateUpdate(t, h, spaced, spaced))
	require.Zero(t, api.calls["UpdateApprovalRuleTemplateContent"]+api.calls["UpdateApprovalRuleTemplateDescription"], "content in another form sends nothing")

	remove := jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/ApprovalRuleTemplateDescription"}}
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testName, Desired: with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": nil}), Patch: remove}))
	require.Equal(t, 0, api.calls["UpdateApprovalRuleTemplateContent"])
	require.Equal(t, 1, api.calls["UpdateApprovalRuleTemplateDescription"])
	properties, err := h.Read(t.Context(), testRegion, testName)
	require.NoError(t, err)
	require.NotContains(t, properties, "ApprovalRuleTemplateDescription", "a removed description is sent as empty, which AWS keeps as none")

	changed := with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":2}]}`})
	require.NoError(t, templateUpdate(t, h, testTemplate, changed))
	require.Equal(t, 1, api.calls["UpdateApprovalRuleTemplateContent"])
	require.Equal(t, 2, api.calls["UpdateApprovalRuleTemplateDescription"])

	api.errs["UpdateApprovalRuleTemplateDescription"] = apiFault(invalidDescription, "no")
	err = templateUpdate(t, h, changed, with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": "other"}))
	require.Contains(t, requireFailure(t, err, native.OutcomePartial, true), invalidDescription, "the content changed before AWS rejected the description")
	api.errs["UpdateApprovalRuleTemplateContent"] = apiFault(invalidContent, "no")
	err = templateUpdate(t, h, testTemplate, changed)
	require.ErrorContains(t, err, invalidContent, "AWS rejected the first call, so UCP takes the client fault as rejected")
	require.False(t, errors.As(err, new(*native.Failure)))

	patch := jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/ApprovalRuleTemplateContent"}}
	err = h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testName, Desired: with(testTemplate, map[string]any{"ApprovalRuleTemplateContent": nil}), Patch: patch})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	err = h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testName, Desired: with(testTemplate, map[string]any{"ApprovalRuleTemplateDescription": 5}), Patch: patch})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "ApprovalRuleTemplateDescription")
	err = h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: "a/b", Desired: testTemplate})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be an ApprovalRuleTemplateName")
	require.Equal(t, 3, api.calls["UpdateApprovalRuleTemplateContent"], "an update the handler rejects is never sent")

	delete(api.errs, "UpdateApprovalRuleTemplateContent")
	api.store.Remove(templateType, testName)
	patch = jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/ApprovalRuleTemplateContent", Value: testContent}}
	err = h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testName, Desired: testTemplate, Patch: patch})
	require.ErrorIs(t, err, native.ErrNotFound)
}

func Test_ApprovalRuleTemplate_Delete(t *testing.T) {
	api := newTemplateAPI()
	h := NewApprovalRuleTemplate(api)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, testName), native.ErrNotFound, "AWS answers a template it doesn't have without its ID")
	createTemplate(t, h, testTemplate)

	_, err := api.AssociateApprovalRuleTemplateWithRepository(t.Context(), &codecommit.AssociateApprovalRuleTemplateWithRepositoryInput{
		ApprovalRuleTemplateName: aws.String(testName), RepositoryName: aws.String(testRepository),
	})
	require.NoError(t, err)
	require.Equal(t, `the approval rule template "two-approvers" is associated with one or more repositories`, requireNotReady(t, h.Delete(t.Context(), testRegion, testName)))
	api.store.Remove(associationType, testName+"|"+testRepository)

	api.errs["DeleteApprovalRuleTemplate"] = apiFault("Throttling", "Rate exceeded")
	require.Contains(t, requireFailure(t, h.Delete(t.Context(), testRegion, testName), native.OutcomeRejected, false), "limited the rate")
	delete(api.errs, "DeleteApprovalRuleTemplate")
	require.NoError(t, h.Delete(t.Context(), testRegion, testName))
	progress, err := h.Progress(t.Context(), testRegion, testName, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound, "%v", progress)

	_ = requireFailure(t, h.Delete(t.Context(), testRegion, " "+testName), native.OutcomeRejected, true)
}

func Test_ApprovalRuleTemplate_Read(t *testing.T) {
	api := newTemplateAPI()
	h := NewApprovalRuleTemplate(api)
	createTemplate(t, h, testTemplate)
	progress, err := h.Progress(t.Context(), testRegion, testName, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "present", Waiting: "deleted"}, progress)

	_, err = NewApprovalRuleTemplate(&otherName{fake: api}).Read(t.Context(), testRegion, testName)
	require.ErrorIs(t, err, native.ErrNotFound, "AWS returns a template of another name")

	api.errs["GetApprovalRuleTemplate"] = apiFault("ThrottlingException", "Rate exceeded")
	_, err = h.Progress(t.Context(), testRegion, testName, native.OperationCreate)
	require.ErrorContains(t, err, "ThrottlingException")
	require.False(t, errors.As(err, new(*native.Failure)), "a throttled read leaves the operation waiting")
	for _, bad := range []string{"", "a/b", " " + testName, strings.Repeat("a", 101)} {
		_, err := h.Read(t.Context(), testRegion, bad)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
	}
}

// otherName answers a read of a template with a template of another name.
type otherName struct {
	*fake
}

func (o *otherName) GetApprovalRuleTemplate(ctx context.Context, in *codecommit.GetApprovalRuleTemplateInput, opts ...func(*codecommit.Options)) (*codecommit.GetApprovalRuleTemplateOutput, error) {
	out, err := o.fake.GetApprovalRuleTemplate(ctx, in, opts...)
	if err == nil {
		out.ApprovalRuleTemplate.ApprovalRuleTemplateName = aws.String(strings.ToUpper(testName))
	}
	return out, err
}

func Test_ApprovalRuleTemplate_List(t *testing.T) {
	api := newTemplateAPI()
	h := NewApprovalRuleTemplate(api)
	for i := range 1001 {
		api.store.Put(templateType, fmt.Sprintf("t%04d", i), map[string]any{"ApprovalRuleTemplateName": fmt.Sprintf("t%04d", i), "ApprovalRuleTemplateContent": testContent})
	}
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 1001, "the templates across pages")
	require.Equal(t, "t0000", resources[0].Identifier)
	require.Equal(t, `{"Version":"2018-11-08","Statements":[{"Type":"Approvers","NumberOfApprovalsNeeded":1}]}`, resources[0].Properties["ApprovalRuleTemplateContent"])

	resources, err = NewApprovalRuleTemplate(&deletedOnGet{fake: api, name: "t0001"}).List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 1000, "a template deleted since AWS listed it is left out")

	api.errs["GetApprovalRuleTemplate"] = apiFault("ThrottlingException", "Rate exceeded")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "ThrottlingException")
	api.errs["ListApprovalRuleTemplates"] = apiFault("ThrottlingException", "Rate exceeded")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "ThrottlingException")
}

// deletedOnGet deletes the template with the name just before AWS reads it.
type deletedOnGet struct {
	*fake
	name string
}

func (d *deletedOnGet) GetApprovalRuleTemplate(ctx context.Context, in *codecommit.GetApprovalRuleTemplateInput, opts ...func(*codecommit.Options)) (*codecommit.GetApprovalRuleTemplateOutput, error) {
	if aws.ToString(in.ApprovalRuleTemplateName) == d.name {
		d.store.Remove(templateType, d.name)
	}
	return d.fake.GetApprovalRuleTemplate(ctx, in, opts...)
}

// transport returns a config whose CodeCommit calls answer returns, by operation and how many times it was called
// before, and the calls made by operation. The SDK retries without waiting.
func transport(answer func(operation string, n int) (int, string)) (aws.Config, map[string]int) {
	calls := map[string]int{}
	rt := roundTripper(func(req *http.Request) (*http.Response, error) {
		_, operation, _ := strings.Cut(req.Header.Get("X-Amz-Target"), ".")
		status, body := answer(operation, calls[operation])
		calls[operation]++
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/x-amz-json-1.1"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return aws.Config{
		Region:      testRegion,
		Credentials: credentials.NewStaticCredentialsProvider("AKIATEST", "test", ""),
		HTTPClient:  &http.Client{Transport: rt},
		APIOptions:  []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: func() aws.Retryer {
			return awsretry.NewStandard(func(o *awsretry.StandardOptions) {
				o.Backoff = awsretry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			})
		},
	}, calls
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// errorJSON returns the body of AWS's error with the code.
func errorJSON(code string) string {
	return `{"__type":"` + code + `","message":"m"}`
}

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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"time"
	"unicode/utf16"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codecommit"
	"github.com/aws/aws-sdk-go-v2/service/codecommit/types"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	templateType = "AWS::CodeCommit::ApprovalRuleTemplate"

	// templateNotFound is the code of a template AWS doesn't have, templateExists of a name another template has, and
	// templateInUse of a template AWS won't delete while it is associated with a repository.
	templateNotFound = "ApprovalRuleTemplateDoesNotExistException"
	templateExists   = "ApprovalRuleTemplateNameAlreadyExistsException"
	templateInUse    = "ApprovalRuleTemplateInUseException"

	// templateMaxContent is the longest content AWS takes, and templateMaxDescription the longest description, both
	// in UTF-16 code units, as AWS counts them. AWS counts the content in its own form, without whitespace.
	templateMaxContent     = 3000
	templateMaxDescription = 1000

	// templateCreateVisibility is how long after a create GetApprovalRuleTemplate may still not find the template
	// (native.Options.CreateVisibility). AWS doesn't document how soon CodeCommit shows a new template. It showed every
	// one at once in runs against real AWS, so this is a margin.
	templateCreateVisibility = 10 * time.Second

	// templateReadyTimeout is how long UCP waits for the repositories of a template to be disassociated before it
	// deletes the template. A delete of an app can remove a template and its associations at the same time.
	templateReadyTimeout = 5 * time.Minute
)

// TemplateAPI is the part of the CodeCommit client ApprovalRuleTemplate uses.
type TemplateAPI interface {
	CreateApprovalRuleTemplate(ctx context.Context, params *codecommit.CreateApprovalRuleTemplateInput, optFns ...func(*codecommit.Options)) (*codecommit.CreateApprovalRuleTemplateOutput, error)
	GetApprovalRuleTemplate(ctx context.Context, params *codecommit.GetApprovalRuleTemplateInput, optFns ...func(*codecommit.Options)) (*codecommit.GetApprovalRuleTemplateOutput, error)
	UpdateApprovalRuleTemplateContent(ctx context.Context, params *codecommit.UpdateApprovalRuleTemplateContentInput, optFns ...func(*codecommit.Options)) (*codecommit.UpdateApprovalRuleTemplateContentOutput, error)
	UpdateApprovalRuleTemplateDescription(ctx context.Context, params *codecommit.UpdateApprovalRuleTemplateDescriptionInput, optFns ...func(*codecommit.Options)) (*codecommit.UpdateApprovalRuleTemplateDescriptionOutput, error)
	DeleteApprovalRuleTemplate(ctx context.Context, params *codecommit.DeleteApprovalRuleTemplateInput, optFns ...func(*codecommit.Options)) (*codecommit.DeleteApprovalRuleTemplateOutput, error)
	ListApprovalRuleTemplates(ctx context.Context, params *codecommit.ListApprovalRuleTemplatesInput, optFns ...func(*codecommit.Options)) (*codecommit.ListApprovalRuleTemplatesOutput, error)
}

var (
	_ native.Handler           = (*ApprovalRuleTemplate)(nil)
	_ native.IdentifierEncoder = (*ApprovalRuleTemplate)(nil)
	_ native.Validator         = (*ApprovalRuleTemplate)(nil)
	_ native.CreateChecker     = (*ApprovalRuleTemplate)(nil)

	inRegion = awsapi.InRegion[codecommit.Options]

	// templateName is the form of a template name AWS keeps as it is: letters, digits, periods, underscores, hyphens,
	// and spaces, from 1 to 100 characters. AWS also takes a name with leading or trailing spaces, but removes them,
	// so it would keep the template under another name. Names are case sensitive.
	templateName = regexp.MustCompile(`^[A-Za-z0-9._-]([A-Za-z0-9._ -]{0,98}[A-Za-z0-9._-])?$`)
)

// sendOnce makes the SDK send a create once. A create whose response is lost may have made the template, and a retry
// would then get ApprovalRuleTemplateNameAlreadyExistsException, which reads as AWS rejecting it.
func sendOnce(o *codecommit.Options) {
	o.RetryMaxAttempts = 1
}

// ApprovalRuleTemplate serves AWS::CodeCommit::ApprovalRuleTemplate: a template of the approval rule CodeCommit adds to
// each new pull request of the repositories it is associated with, made with CreateApprovalRuleTemplate. Its
// identifier is ApprovalRuleTemplateName. A rename can't be an update, because the name is the identifier UCP keeps on
// the record and the name an association uses, so the name is create-only. AWS keeps the content without whitespace,
// so the handler compares it as JSON.
type ApprovalRuleTemplate struct {
	api TemplateAPI
}

// NewApprovalRuleTemplate returns the handler for CodeCommit approval rule templates.
func NewApprovalRuleTemplate(api TemplateAPI) *ApprovalRuleTemplate {
	return &ApprovalRuleTemplate{api: api}
}

// TypeName returns AWS::CodeCommit::ApprovalRuleTemplate.
func (h *ApprovalRuleTemplate) TypeName() string {
	return templateType
}

// Options returns how UCP uses the handler.
func (h *ApprovalRuleTemplate) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		NameProperty:     "ApprovalRuleTemplateName",
		Equivalent:       templateEquivalent,
		ReadyTimeout:     templateReadyTimeout,
		CreateVisibility: templateCreateVisibility,
	}
}

// utf16Length returns the length of s in UTF-16 code units, as AWS counts it.
func utf16Length(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// templateNameRule is the rule of a template name, which both types take.
var templateNameRule = awsapi.StringRule{
	Name:  "ApprovalRuleTemplateName",
	Want:  "1 to 100 letters, digits, periods, underscores, hyphens, and spaces, without a space at either end",
	Valid: templateName.MatchString,
}

// Validate checks the template's values, so UCP rejects one AWS wouldn't take before it saves anything or calls AWS.
func (h *ApprovalRuleTemplate) Validate(properties map[string]any) error {
	if value, ok := properties["ApprovalRuleTemplateContent"]; ok && value != nil {
		const want = "a JSON object of at most 3000 characters without whitespace"
		content, ok := value.(string)
		if ok && content == "" {
			return awsapi.Empty("ApprovalRuleTemplateContent", want)
		}
		if parsed, valid := parseContent(content); !ok || !valid || contentLength(parsed) > templateMaxContent {
			return awsapi.Invalid(templateType, "ApprovalRuleTemplateContent", want)
		}
	}
	if value, ok := properties["ApprovalRuleTemplateDescription"]; ok && value != nil {
		if description, ok := value.(string); !ok || utf16Length(description) > templateMaxDescription {
			return awsapi.Invalid(templateType, "ApprovalRuleTemplateDescription", "a string of at most 1000 characters")
		}
	}
	_, err := h.Identifier(properties)
	return err
}

// Identifier returns ApprovalRuleTemplateName, or "" when the template leaves it out. It checks only the name, because
// an `existing` lookup reads other values as left out.
func (h *ApprovalRuleTemplate) Identifier(properties map[string]any) (string, error) {
	if err := awsapi.CheckStrings(templateType, properties, templateNameRule); err != nil {
		return "", err
	}
	return awsapi.String(properties, "ApprovalRuleTemplateName"), nil
}

// parseContent returns content decoded, with numbers as AWS keeps them, and false when it isn't one JSON object.
func parseContent(content string) (map[string]any, bool) {
	decoder := json.NewDecoder(bytes.NewReader([]byte(content)))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil || object == nil {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	return object, true
}

// contentLength returns the length of v in AWS's form of the content, in UTF-16 code units: JSON without whitespace,
// with strings escaped only where JSON needs it.
func contentLength(v any) int {
	switch v := v.(type) {
	case map[string]any:
		n := 2 + max(len(v)-1, 0)
		for key, item := range v {
			n += stringLength(key) + 1 + contentLength(item)
		}
		return n
	case []any:
		n := 2 + max(len(v)-1, 0)
		for _, item := range v {
			n += contentLength(item)
		}
		return n
	case string:
		return stringLength(v)
	case json.Number:
		return len(v)
	case bool:
		return len(fmt.Sprint(v))
	}
	return len("null")
}

// stringLength returns the length of s as a JSON string, in UTF-16 code units.
func stringLength(s string) int {
	n := 2
	for _, r := range s {
		switch {
		case r == '"' || r == '\\' || r == '\b' || r == '\f' || r == '\n' || r == '\r' || r == '\t':
			n += 2
		case r < 0x20:
			n += len(`\u0000`)
		default:
			n += utf16.RuneLen(r)
		}
	}
	return n
}

// templateEquivalent reports whether AWS's ApprovalRuleTemplateContent is the template's: AWS removes the whitespace
// and decodes escapes such as \u002F.
func templateEquivalent(path string, template any, stored any) bool {
	if path != "ApprovalRuleTemplateContent" {
		return false
	}
	t, ok := template.(string)
	if !ok {
		return false
	}
	s, ok := stored.(string)
	if !ok {
		return false
	}
	want, ok := parseContent(t)
	if !ok {
		return false
	}
	got, ok := parseContent(s)
	return ok && reflect.DeepEqual(want, got)
}

// templateProperties returns the properties of a template as AWS returns it. AWS returns no description for one
// that is empty.
func templateProperties(t *types.ApprovalRuleTemplate) map[string]any {
	properties := map[string]any{
		"ApprovalRuleTemplateName":    aws.ToString(t.ApprovalRuleTemplateName),
		"ApprovalRuleTemplateContent": aws.ToString(t.ApprovalRuleTemplateContent),
	}
	for name, value := range map[string]*string{
		"ApprovalRuleTemplateDescription": t.ApprovalRuleTemplateDescription,
		"ApprovalRuleTemplateId":          t.ApprovalRuleTemplateId,
		"RuleContentSha256":               t.RuleContentSha256,
		"LastModifiedUser":                t.LastModifiedUser,
	} {
		if aws.ToString(value) != "" {
			properties[name] = *value
		}
	}
	for name, value := range map[string]*time.Time{"CreationDate": t.CreationDate, "LastModifiedDate": t.LastModifiedDate} {
		if value != nil {
			properties[name] = value.UTC().Format(time.RFC3339Nano)
		}
	}
	return properties
}

// get returns the template with the name, or ErrNotFound.
func (h *ApprovalRuleTemplate) get(ctx context.Context, region string, name string) (*types.ApprovalRuleTemplate, error) {
	out, err := h.api.GetApprovalRuleTemplate(ctx, &codecommit.GetApprovalRuleTemplateInput{ApprovalRuleTemplateName: aws.String(name)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, templateNotFound)
	}
	if out.ApprovalRuleTemplate == nil || aws.ToString(out.ApprovalRuleTemplate.ApprovalRuleTemplateName) != name {
		return nil, native.ErrNotFound
	}
	return out.ApprovalRuleTemplate, nil
}

// checkedName returns the identifier as a template name, or a failure when it isn't one.
func checkedName(identifier string) (string, error) {
	if !templateNameRule.Valid(identifier) {
		return "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be an ApprovalRuleTemplateName", identifier, templateType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return identifier, nil
}

// Read returns the template's properties.
func (h *ApprovalRuleTemplate) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	name, err := checkedName(identifier)
	if err != nil {
		return nil, err
	}
	template, err := h.get(ctx, region, name)
	if err != nil {
		return nil, err
	}
	return templateProperties(template), nil
}

// MadeByCreate reports whether the template AWS has is what a create of properties made: one with the create's content,
// compared as JSON, and description (native.CreateChecker). Another writer can make a template with the name, or
// change its content or description, before or after a create whose answer UCP lost.
func (h *ApprovalRuleTemplate) MadeByCreate(ctx context.Context, region string, identifier string, properties map[string]any) (bool, error) {
	got, err := h.Read(ctx, region, identifier)
	if err != nil {
		return false, err
	}
	return templateEquivalent("ApprovalRuleTemplateContent", properties["ApprovalRuleTemplateContent"], got["ApprovalRuleTemplateContent"]) &&
		awsapi.String(properties, "ApprovalRuleTemplateDescription") == awsapi.String(got, "ApprovalRuleTemplateDescription"), nil
}

// templateExisted is the failure of a create AWS answers with a name another template has, after an earlier attempt
// of the call may have reached AWS. UCP reads AWS by the name before it creates a template, so it may be the template
// that attempt made. The outcome is unknown, so UCP keeps the record and the next deploy finds it.
func templateExisted(name string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("AWS already has an approval rule template named %q, which an earlier attempt of this deploy may have made. Deploy again to manage it.", name),
		ClientError: true,
		Outcome:     native.OutcomeUnknown,
	}
}

// nameTaken is the failure of a create AWS answers, on its only attempt, with a name another template has. AWS
// rejected the create, so the template is another client's, made after UCP read AWS by the name. The outcome is
// rejected and the create returns no identifier, so UCP keeps no record that a later delete could use on it.
func nameTaken(name string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("AWS already has an approval rule template named %q, made outside this deploy. Use another name.", name),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// Create creates the template.
func (h *ApprovalRuleTemplate) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if err := h.Validate(request.Properties); err != nil {
		return "", err
	}
	name, _ := h.Identifier(request.Properties)
	if name == "" {
		return "", awsapi.Invalid(templateType, "ApprovalRuleTemplateName", "set")
	}
	content := awsapi.String(request.Properties, "ApprovalRuleTemplateContent")
	if content == "" {
		return "", awsapi.Invalid(templateType, "ApprovalRuleTemplateContent", "set")
	}
	in := &codecommit.CreateApprovalRuleTemplateInput{
		ApprovalRuleTemplateName:    aws.String(name),
		ApprovalRuleTemplateContent: aws.String(content),
	}
	if description := awsapi.String(request.Properties, "ApprovalRuleTemplateDescription"); description != "" {
		in.ApprovalRuleTemplateDescription = aws.String(description)
	}
	_, err := h.api.CreateApprovalRuleTemplate(ctx, in, inRegion(request.Region), sendOnce)
	if err == nil {
		return name, nil
	}
	switch {
	case awsapi.HasCode(err, templateExists) && awsapi.Retried(err):
		return name, templateExisted(name)
	case awsapi.HasCode(err, templateExists):
		return "", nameTaken(name)
	}
	err = awsapi.Rejected(err)
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	// AWS may have made the template when it didn't reject the call, such as when the response was lost.
	return name, err
}

// Update sends the template's content and description when the template changed them. AWS replaces the whole
// content, so the template's content is sent as it is. The handler doesn't send ExistingRuleContentSha256, which AWS
// doesn't require: the template is what AWS must have, and a retry of a content update AWS applied would no longer
// match it. A description the template leaves out is sent as "", which AWS keeps as no description.
func (h *ApprovalRuleTemplate) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := h.Validate(request.Desired); err != nil {
		return err
	}
	name, err := checkedName(request.Identifier)
	if err != nil {
		return err
	}
	changed := awsapi.Changed(request)
	calls := []func() error{}
	if slices.Contains(changed, "ApprovalRuleTemplateContent") {
		content := awsapi.String(request.Desired, "ApprovalRuleTemplateContent")
		if content == "" {
			return awsapi.Invalid(templateType, "ApprovalRuleTemplateContent", "set")
		}
		calls = append(calls, func() error {
			_, err := h.api.UpdateApprovalRuleTemplateContent(ctx, &codecommit.UpdateApprovalRuleTemplateContentInput{
				ApprovalRuleTemplateName: aws.String(name),
				NewRuleContent:           aws.String(content),
			}, inRegion(request.Region))
			return err
		})
	}
	if slices.Contains(changed, "ApprovalRuleTemplateDescription") {
		description := awsapi.String(request.Desired, "ApprovalRuleTemplateDescription")
		calls = append(calls, func() error {
			_, err := h.api.UpdateApprovalRuleTemplateDescription(ctx, &codecommit.UpdateApprovalRuleTemplateDescriptionInput{
				ApprovalRuleTemplateName:        aws.String(name),
				ApprovalRuleTemplateDescription: aws.String(description),
			}, inRegion(request.Region))
			return err
		})
	}
	return awsapi.Rejected(awsapi.NotFound(awsapi.Calls(calls...), templateNotFound))
}

// Delete deletes the template. AWS answers a delete of a template it doesn't have without the template's ID, and
// rejects a delete of a template associated with a repository, which UCP sends again once the associations are gone.
func (h *ApprovalRuleTemplate) Delete(ctx context.Context, region string, identifier string) error {
	name, err := checkedName(identifier)
	if err != nil {
		return err
	}
	out, err := h.api.DeleteApprovalRuleTemplate(ctx, &codecommit.DeleteApprovalRuleTemplateInput{ApprovalRuleTemplateName: aws.String(name)}, inRegion(region))
	switch {
	case awsapi.HasCode(err, templateInUse):
		// AWS answers so only while it has the template, so it deleted nothing, whichever attempt of the SDK's got it.
		return &native.NotReady{Reason: fmt.Sprintf("the approval rule template %q is associated with one or more repositories", name)}
	case err != nil:
		return awsapi.Rejected(err)
	case aws.ToString(out.ApprovalRuleTemplateId) == "":
		return native.ErrNotFound
	}
	return nil
}

// List returns every template in the region.
func (h *ApprovalRuleTemplate) List(ctx context.Context, region string) ([]native.Resource, error) {
	names, err := templateNames(ctx, h.api, region)
	if err != nil {
		return nil, err
	}
	out := []native.Resource{}
	for _, name := range names {
		template, err := h.get(ctx, region, name)
		switch {
		case errors.Is(err, native.ErrNotFound):
			// Deleted since AWS listed it.
			continue
		case err != nil:
			return nil, err
		}
		out = append(out, native.Resource{Identifier: name, Properties: templateProperties(template)})
	}
	return out, nil
}

// templateLister is the call that lists the names of the templates in a region.
type templateLister interface {
	ListApprovalRuleTemplates(ctx context.Context, params *codecommit.ListApprovalRuleTemplatesInput, optFns ...func(*codecommit.Options)) (*codecommit.ListApprovalRuleTemplatesOutput, error)
}

// templateNames returns the names of every template in the region.
func templateNames(ctx context.Context, api templateLister, region string) ([]string, error) {
	names := []string{}
	pages := codecommit.NewListApprovalRuleTemplatesPaginator(api, &codecommit.ListApprovalRuleTemplatesInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, err
		}
		names = append(names, page.ApprovalRuleTemplateNames...)
	}
	return names, nil
}

// Progress reads the template once. A create or an update is done once AWS has the template, because AWS applies
// them at once, and a delete waits until AWS no longer has it.
func (h *ApprovalRuleTemplate) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	if _, err := h.Read(ctx, region, identifier); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: "present", Waiting: "deleted"}, nil
	}
	return native.Progress{Done: true, State: "present"}, nil
}

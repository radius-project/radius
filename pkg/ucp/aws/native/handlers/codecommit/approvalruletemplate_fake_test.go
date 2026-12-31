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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codecommit"
	"github.com/aws/aws-sdk-go-v2/service/codecommit/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// testAccount is the fake's account, and testRepository and testOtherRepository are repositories it has.
	testAccount         = "123456789012"
	testRepository      = "payments"
	testOtherRepository = "ledger"

	// repositoryType keeps the fake's repositories in the store, apart from the types the handlers serve.
	repositoryType = "AWS::CodeCommit::Repository"

	// templateQuota is how many templates AWS keeps in a region, and repositoryTemplateQuota how many templates a
	// repository is associated with at most.
	templateQuota           = 1000
	repositoryTemplateQuota = 25

	// Codes of values AWS doesn't take.
	nameRequired          = "ApprovalRuleTemplateNameRequiredException"
	invalidName           = "InvalidApprovalRuleTemplateNameException"
	contentRequired       = "ApprovalRuleTemplateContentRequiredException"
	invalidContent        = "InvalidApprovalRuleTemplateContentException"
	invalidDescription    = "InvalidApprovalRuleTemplateDescriptionException"
	templateQuotaCode     = "NumberOfRuleTemplatesExceededException"
	invalidSha            = "InvalidRuleContentSha256Exception"
	invalidMaxResults     = "InvalidMaxResultsException"
	invalidToken          = "InvalidContinuationTokenException"
	repositoryRequired    = "RepositoryNameRequiredException"
	invalidRepositoryName = "InvalidRepositoryNameException"
	repositoryQuotaCode   = "MaximumRuleTemplatesAssociatedWithRepositoryException"

	// maxDestinationReferences is how many branches the content of a template names at most.
	maxDestinationReferences = 100

	// contentVersion is the only Version of a template's content AWS takes.
	contentVersion = "2018-11-08"
)

// apiFault returns the client fault AWS returns with the code.
func apiFault(code string, message string) error {
	return &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient}
}

type templateMeta struct {
	id       string
	created  time.Time
	modified time.Time
}

// fake is an in-memory CodeCommit API for approval rule templates and their associations. It keeps them in an awsfake
// store, in the types' property format, so the suite's Cloud Control sees the same resources, and the repositories
// under repositoryType. It follows the rules in templateAPI and associationAPI. Where AWS's docs are silent it does
// what AWS did in runs against real AWS: it takes a name with spaces at either end and keeps it without them, answers
// an association or a disassociation that changes nothing as one that did, and answers a delete of a template it
// doesn't have without the template's ID.
type fake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// meta holds what AWS keeps of each template besides its properties, by name.
	meta map[string]*templateMeta

	// awsForm makes reads return the content in AWS's own form, without whitespace, as AWS does. The suite leaves it
	// unset, because its checks compare reads with the template, and sets AWS's form with Suite.OtherForm instead.
	awsForm bool

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int

	// failer fails calls that change AWS, for Suite.FailCall.
	failer nativetest.Failer
}

var (
	_ TemplateAPI    = (*fake)(nil)
	_ AssociationAPI = (*fake)(nil)
)

func newFake(store *awsfake.CloudControl) *fake {
	return &fake{store: store, meta: map[string]*templateMeta{}, awsForm: true, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *fake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// change runs apply, a call that changes AWS, between the failer's checks.
func (f *fake) change(apply func()) error {
	if err := f.failer.Before(); err != nil {
		return err
	}
	apply()
	return f.failer.After()
}

// checkName checks a template name a call sends.
func checkName(name *string) error {
	switch {
	case name == nil || *name == "":
		return apiFault(nameRequired, "An approval rule template name is required, but was not specified.")
	case utf16Length(strings.TrimSpace(*name)) > 100 || !templateName.MatchString(strings.TrimSpace(*name)):
		return apiFault(invalidName, "The name of the approval rule template is not valid.")
	}
	return nil
}

// checkContent checks the content of a template, as AWS did in runs against real AWS, and returns it in AWS's form.
func checkContent(content *string) (string, error) {
	if content == nil || *content == "" {
		return "", apiFault(contentRequired, "The content for the approval rule template is empty.")
	}
	object, ok := parseContent(*content)
	if !ok {
		return "", apiFault(invalidContent, "The JSON in the approval rule template is not valid.")
	}
	for key := range object {
		if !slices.Contains([]string{"Version", "DestinationReferences", "Statements"}, key) {
			return "", apiFault(invalidContent, key+" is not a valid field.")
		}
	}
	if object["Version"] != contentVersion {
		return "", apiFault(invalidContent, "A version for the approval rule template is required, but no version was provided.")
	}
	if statements, ok := object["Statements"].([]any); !ok || len(statements) == 0 {
		return "", apiFault(invalidContent, "An approval rule template must include a valid statement.")
	}
	if references, _ := object["DestinationReferences"].([]any); len(references) > maxDestinationReferences {
		return "", apiFault(invalidContent, "The destination reference is not valid because the number of references exceeds the maximum.")
	}
	if contentLength(object) > templateMaxContent {
		return "", apiFault(invalidContent, "The content for the approval rule template exceeds the maximum allowed.")
	}
	return awsContent(*content), nil
}

// awsContent returns content in AWS's form: the same JSON, with its keys in the same order, without whitespace, and
// with strings escaped only where JSON needs it, so \u002F reads as /.
func awsContent(content string) string {
	decoder := json.NewDecoder(strings.NewReader(content))
	decoder.UseNumber()
	type level struct {
		object bool
		n      int
	}
	var b strings.Builder
	stack := []level{}
	separate := func() {
		if len(stack) == 0 {
			return
		}
		top := &stack[len(stack)-1]
		switch {
		case top.object && top.n%2 == 1:
			b.WriteByte(':')
		case top.n > 0:
			b.WriteByte(',')
		}
		top.n++
	}
	for {
		token, err := decoder.Token()
		if err != nil {
			return b.String()
		}
		switch v := token.(type) {
		case json.Delim:
			if v == '{' || v == '[' {
				separate()
				stack = append(stack, level{object: v == '{'})
			} else {
				stack = stack[:len(stack)-1]
			}
			b.WriteRune(rune(v))
		case string:
			separate()
			var s bytes.Buffer
			encoder := json.NewEncoder(&s)
			encoder.SetEscapeHTML(false)
			_ = encoder.Encode(v)
			b.WriteString(strings.TrimSuffix(s.String(), "\n"))
		case nil:
			separate()
			b.WriteString("null")
		default:
			separate()
			b.WriteString(fmt.Sprint(v))
		}
	}
}

// checkDescription checks the description of a template.
func checkDescription(description *string) error {
	if description != nil && utf16Length(*description) > templateMaxDescription {
		return apiFault(invalidDescription, "The description for the approval rule template is not valid.")
	}
	return nil
}

// template returns the template with the name as AWS returns it, or false when AWS doesn't have it.
func (f *fake) template(name string) (*types.ApprovalRuleTemplate, bool) {
	stored := f.store.Resource(templateType, name)
	if stored == nil {
		return nil, false
	}
	content := awsapi.String(stored, "ApprovalRuleTemplateContent")
	form := awsContent(content)
	sum := sha256.Sum256([]byte(form))
	if f.awsForm {
		content = form
	}
	meta := f.metaOf(name)
	template := &types.ApprovalRuleTemplate{
		ApprovalRuleTemplateName:    aws.String(name),
		ApprovalRuleTemplateContent: aws.String(content),
		ApprovalRuleTemplateId:      aws.String(meta.id),
		RuleContentSha256:           aws.String(hex.EncodeToString(sum[:])),
		CreationDate:                aws.Time(meta.created),
		LastModifiedDate:            aws.Time(meta.modified),
		LastModifiedUser:            aws.String("arn:aws:iam::" + testAccount + ":user/radius"),
	}
	if description := awsapi.String(stored, "ApprovalRuleTemplateDescription"); description != "" {
		template.ApprovalRuleTemplateDescription = aws.String(description)
	}
	return template, true
}

// metaOf returns what AWS keeps of the template with the name, making it for a template the suite put in the store.
func (f *fake) metaOf(name string) *templateMeta {
	meta, ok := f.meta[name]
	if !ok {
		now := time.Now()
		meta = &templateMeta{id: fmt.Sprintf("%08x-0000-4000-8000-%012d", len(f.meta)+1, len(f.meta)+1), created: now, modified: now}
		f.meta[name] = meta
	}
	return meta
}

func (f *fake) notFound(name string) error {
	return apiFault(templateNotFound, "No approval rule template exists in this AWS Region with the following name: "+name)
}

func (f *fake) CreateApprovalRuleTemplate(ctx context.Context, in *codecommit.CreateApprovalRuleTemplateInput, _ ...func(*codecommit.Options)) (*codecommit.CreateApprovalRuleTemplateOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateApprovalRuleTemplate"); err != nil {
		return nil, err
	}
	if err := checkName(in.ApprovalRuleTemplateName); err != nil {
		return nil, err
	}
	if _, err := checkContent(in.ApprovalRuleTemplateContent); err != nil {
		return nil, err
	}
	if err := checkDescription(in.ApprovalRuleTemplateDescription); err != nil {
		return nil, err
	}
	// AWS keeps the name without spaces at either end.
	name := strings.TrimSpace(*in.ApprovalRuleTemplateName)
	if f.store.Resource(templateType, name) != nil {
		return nil, apiFault(templateExists, "The approval rule template cannot be created because a template with that name already exists in your AWS account.")
	}
	if f.store.Count(templateType) >= templateQuota {
		return nil, apiFault(templateQuotaCode, "The maximum number of approval rule templates has been exceeded for this AWS Region.")
	}
	properties := map[string]any{"ApprovalRuleTemplateName": name, "ApprovalRuleTemplateContent": *in.ApprovalRuleTemplateContent}
	if description := aws.ToString(in.ApprovalRuleTemplateDescription); description != "" {
		properties["ApprovalRuleTemplateDescription"] = description
	}
	if err := f.change(func() {
		delete(f.meta, name)
		f.store.Put(templateType, name, properties)
	}); err != nil {
		return nil, err
	}
	template, _ := f.template(name)
	return &codecommit.CreateApprovalRuleTemplateOutput{ApprovalRuleTemplate: template}, nil
}

func (f *fake) GetApprovalRuleTemplate(ctx context.Context, in *codecommit.GetApprovalRuleTemplateInput, _ ...func(*codecommit.Options)) (*codecommit.GetApprovalRuleTemplateOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetApprovalRuleTemplate"); err != nil {
		return nil, err
	}
	if err := checkName(in.ApprovalRuleTemplateName); err != nil {
		return nil, err
	}
	template, ok := f.template(*in.ApprovalRuleTemplateName)
	if !ok {
		return nil, f.notFound(*in.ApprovalRuleTemplateName)
	}
	return &codecommit.GetApprovalRuleTemplateOutput{ApprovalRuleTemplate: template}, nil
}

// update applies change to the stored properties of the template with the name, as a call that changes AWS.
func (f *fake) update(name string, change func(properties map[string]any)) (*types.ApprovalRuleTemplate, error) {
	stored := f.store.Resource(templateType, name)
	if err := f.change(func() {
		change(stored)
		f.store.Put(templateType, name, stored)
		f.metaOf(name).modified = time.Now()
	}); err != nil {
		return nil, err
	}
	template, _ := f.template(name)
	return template, nil
}

func (f *fake) UpdateApprovalRuleTemplateContent(ctx context.Context, in *codecommit.UpdateApprovalRuleTemplateContentInput, _ ...func(*codecommit.Options)) (*codecommit.UpdateApprovalRuleTemplateContentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateApprovalRuleTemplateContent"); err != nil {
		return nil, err
	}
	if err := checkName(in.ApprovalRuleTemplateName); err != nil {
		return nil, err
	}
	if _, err := checkContent(in.NewRuleContent); err != nil {
		return nil, err
	}
	current, ok := f.template(*in.ApprovalRuleTemplateName)
	if !ok {
		return nil, f.notFound(*in.ApprovalRuleTemplateName)
	}
	if in.ExistingRuleContentSha256 != nil && *in.ExistingRuleContentSha256 != *current.RuleContentSha256 {
		return nil, apiFault(invalidSha, "The SHA-256 hash for the current rule content does not match the hash you provided.")
	}
	template, err := f.update(*in.ApprovalRuleTemplateName, func(properties map[string]any) {
		properties["ApprovalRuleTemplateContent"] = *in.NewRuleContent
	})
	if err != nil {
		return nil, err
	}
	return &codecommit.UpdateApprovalRuleTemplateContentOutput{ApprovalRuleTemplate: template}, nil
}

func (f *fake) UpdateApprovalRuleTemplateDescription(ctx context.Context, in *codecommit.UpdateApprovalRuleTemplateDescriptionInput, _ ...func(*codecommit.Options)) (*codecommit.UpdateApprovalRuleTemplateDescriptionOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateApprovalRuleTemplateDescription"); err != nil {
		return nil, err
	}
	if err := checkName(in.ApprovalRuleTemplateName); err != nil {
		return nil, err
	}
	if err := checkDescription(in.ApprovalRuleTemplateDescription); err != nil {
		return nil, err
	}
	if f.store.Resource(templateType, *in.ApprovalRuleTemplateName) == nil {
		return nil, f.notFound(*in.ApprovalRuleTemplateName)
	}
	template, err := f.update(*in.ApprovalRuleTemplateName, func(properties map[string]any) {
		if description := aws.ToString(in.ApprovalRuleTemplateDescription); description == "" {
			delete(properties, "ApprovalRuleTemplateDescription")
		} else {
			properties["ApprovalRuleTemplateDescription"] = description
		}
	})
	if err != nil {
		return nil, err
	}
	return &codecommit.UpdateApprovalRuleTemplateDescriptionOutput{ApprovalRuleTemplate: template}, nil
}

// repositoriesOf returns the repositories the template with the name is associated with, sorted.
func (f *fake) repositoriesOf(name string) []string {
	out := []string{}
	for _, id := range f.store.List(associationType) {
		if template, repository, _ := strings.Cut(id, "|"); template == name {
			out = append(out, repository)
		}
	}
	slices.Sort(out)
	return out
}

func (f *fake) DeleteApprovalRuleTemplate(ctx context.Context, in *codecommit.DeleteApprovalRuleTemplateInput, _ ...func(*codecommit.Options)) (*codecommit.DeleteApprovalRuleTemplateOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteApprovalRuleTemplate"); err != nil {
		return nil, err
	}
	if err := checkName(in.ApprovalRuleTemplateName); err != nil {
		return nil, err
	}
	name := *in.ApprovalRuleTemplateName
	template, ok := f.template(name)
	if !ok {
		// AWS answers a template it doesn't have with 200 and no ID.
		return &codecommit.DeleteApprovalRuleTemplateOutput{}, nil
	}
	if len(f.repositoriesOf(name)) > 0 {
		return nil, apiFault(templateInUse, "The approval rule template cannot be deleted because it is associated with one or more repositories.")
	}
	if err := f.change(func() {
		f.store.Remove(templateType, name)
		delete(f.meta, name)
	}); err != nil {
		return nil, err
	}
	return &codecommit.DeleteApprovalRuleTemplateOutput{ApprovalRuleTemplateId: template.ApprovalRuleTemplateId}, nil
}

// page returns the page of names that starts at token, of at most maxResults names, from 1 to limit, and the token of
// the next page, or nil when it is the last.
func page(names []string, token *string, maxResults *int32, limit int32) ([]string, *string, error) {
	size := limit
	if maxResults != nil {
		if *maxResults < 1 || *maxResults > limit {
			return nil, nil, apiFault(invalidMaxResults, fmt.Sprintf("A valid limit is between 1 and %d", limit))
		}
		size = *maxResults
	}
	start := 0
	if token != nil {
		var err error
		if start, err = strconv.Atoi(strings.TrimPrefix(*token, "page-")); err != nil || !strings.HasPrefix(*token, "page-") || start > len(names) {
			return nil, nil, apiFault(invalidToken, "Error parsing next token: "+*token)
		}
	}
	end := min(start+int(size), len(names))
	var next *string
	if end < len(names) {
		next = aws.String("page-" + strconv.Itoa(end))
	}
	return names[start:end], next, nil
}

func (f *fake) ListApprovalRuleTemplates(ctx context.Context, in *codecommit.ListApprovalRuleTemplatesInput, _ ...func(*codecommit.Options)) (*codecommit.ListApprovalRuleTemplatesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListApprovalRuleTemplates"); err != nil {
		return nil, err
	}
	names := f.store.List(templateType)
	slices.Sort(names)
	listed, next, err := page(names, in.NextToken, in.MaxResults, 1000)
	if err != nil {
		return nil, err
	}
	return &codecommit.ListApprovalRuleTemplatesOutput{ApprovalRuleTemplateNames: listed, NextToken: next}, nil
}

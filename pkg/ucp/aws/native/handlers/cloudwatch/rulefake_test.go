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
	"fmt"
	"hash/fnv"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
)

const (
	// ruleRegion is the region of the fake's rules.
	ruleRegion = "us-west-2"

	// rulePageSize is how many templates a ListManagedInsightRules page has. AWS doesn't document its page size, and
	// its default MaxResults is 100.
	rulePageSize = 2

	// ruleSettleReads is how many reads of a resource's managed rules still show a deleted rule. AWS doesn't say how
	// soon its list shows the change, so the first read never sees it.
	ruleSettleReads = 2

	// maxRules is the quota of Contributor Insights rules in a region.
	maxRules = 100

	// The error codes of CloudWatch's API reference.
	invalidValue     = "InvalidParameterValue"
	missingParameter = "MissingParameter"
	invalidNextToken = "InvalidNextToken"
	validationError  = "ValidationError"
	ruleNotFound     = "ResourceNotFoundException"
)

// The resources the fake has managed rule templates for, and their templates.
var (
	endpointService      = "arn:aws:ec2:us-west-2:123456789012:vpc-endpoint-service/vpce-svc-0a1b2c3d4e5f60718"
	otherEndpointService = "arn:aws:ec2:us-west-2:123456789012:vpc-endpoint-service/vpce-svc-0f1e2d3c4b5a69788"

	newConnections      = "VpcEndpointService-NewConnectionsByEndpointId-v1"
	rejectedConnections = "VpcEndpointService-RejectedConnectionsByEndpointId-v1"
	bytesByEndpoint     = "VpcEndpointService-BytesByEndpointId-v1"

	ruleTemplates = map[string][]string{
		endpointService:      {newConnections, rejectedConnections, bytesByEndpoint},
		otherEndpointService: {newConnections, rejectedConnections, bytesByEndpoint},
	}
)

var (
	// ruleNamePattern is the documented pattern of a Contributor Insights rule's name.
	ruleNamePattern = regexp.MustCompile(`^[\x20-\x7E]+$`)

	// fakeTagPattern matches the characters CloudWatch allows in a tag's key and value: letters, numbers, spaces, and
	// . : + = @ _ / -.
	fakeTagPattern = regexp.MustCompile(`^[\p{L}\p{N}\p{Z}.:+=@_/\-]*$`)
)

// ghost is a deleted rule AWS's list still shows.
type ghost struct {
	state *types.ManagedRuleState
	reads int
}

// createSettleTime is how long after a create the list may still not show the new rule, however few reads came in
// between. AWS's list lags behind a create in time, so a rule shows after createLag reads or createSettleTime,
// whichever comes first, and a lag UCP waits out in time never adds reads to it.
const createSettleTime = 5 * time.Second

// pendingRule is a created rule the list doesn't show yet: the next reads reads of its resource's rules don't, until
// shownAt.
type pendingRule struct {
	reads   int
	shownAt time.Time
}

// fakeRuleAPI is an in-memory CloudWatch API for managed Contributor Insights rules, with the STS call that gives the
// current account. It keeps rules in an awsfake store, keyed by their identifier, in the type's property format, so
// the suite's Cloud Control sees the same rules. It rejects the requests CloudWatch's API reference says AWS rejects
// (see ruleAPI), and where the docs are silent it takes the pessimistic side:
//
//   - After a rule is enabled or disabled, ListManagedInsightRules shows its old state for stateLag more lists, 1 by
//     default, so the first read after a change never shows it.
//   - A deleted rule stays in ListManagedInsightRules for ruleSettleReads reads of its resource's rules, though the rule
//     calls already see the change. A created rule stays out of the list for createLag reads, 2 by default, within
//     createSettleTime, so the first reads after a create never show it (see Test_ManagedInsightRule_CreateLooksOnce).
//   - PutManagedInsightRules reports a rule it can't make, for a resource or template it doesn't have, or past the
//     quota, as a failure in a 200 response, and so do the calls that take rule names for a name it doesn't have.
//   - ListManagedInsightRules rejects a resource it has no templates for, or one in gone, as deleted, with
//     InvalidParameterValue. Deleting a resource leaves its managed rules in place.
type fakeRuleAPI struct {
	store  *awsfake.CloudControl
	failer nativetest.Failer

	mu sync.Mutex

	// pending holds the created rules the list doesn't show yet, and ghosts the deleted rules the list still shows.
	// createLag is how many reads a new rule stays out of the list.
	pending   map[string]*pendingRule
	ghosts    map[string]*ghost
	createLag int

	// lowercase makes ListManagedInsightRules return a rule's state in lowercase.
	lowercase bool

	// AWS's API reference marks these response fields optional. omitTemplate makes ListManagedInsightRules leave out
	// TemplateName for a template that has a rule, and omitRuleName the RuleName of a rule's state. bareManaged makes
	// DescribeInsightRules leave out ManagedRule, and give a Schema the handler can't read, for managed rules in others.
	omitTemplate, omitRuleName, bareManaged bool

	// stale holds what reads still show of a rule after a change, by identifier. stateLag is how many lists of the
	// rule's resource show its old state after it is enabled or disabled.
	stale    map[string]*staleRule
	stateLag int

	// gone holds the resources that were deleted. others holds rules the store doesn't, by name: true for a managed
	// rule of another resource, and false for a rule made with PutInsightRule.
	gone   map[string]bool
	others map[string]bool

	// calls counts the calls that reached the fake, by method. onList, when set, runs at the start of every
	// ListManagedInsightRules.
	calls  map[string]int
	onList func()

	// errs maps a method name to an error the call returns instead of acting, and failures to a failure it reports in
	// its response instead of acting.
	errs     map[string]error
	failures map[string]types.PartialFailure
}

var (
	_ InsightRuleAPI = (*fakeRuleAPI)(nil)
	_ AccountAPI     = (*fakeRuleAPI)(nil)
)

func newFakeRuleAPI(store *awsfake.CloudControl) *fakeRuleAPI {
	return &fakeRuleAPI{
		store:     store,
		pending:   map[string]*pendingRule{},
		ghosts:    map[string]*ghost{},
		calls:     map[string]int{},
		errs:      map[string]error{},
		failures:  map[string]types.PartialFailure{},
		gone:      map[string]bool{},
		others:    map[string]bool{},
		stale:     map[string]*staleRule{},
		stateLag:  1,
		createLag: 2,
	}
}

// staleRule is what reads still show of a rule after a change: its old state for stateReads more lists.
type staleRule struct {
	state      string
	stateReads int
}

// staleOf returns the stale reads of the rule, adding them when there are none.
func (f *fakeRuleAPI) staleOf(identifier string) *staleRule {
	if f.stale[identifier] == nil {
		f.stale[identifier] = &staleRule{}
	}
	return f.stale[identifier]
}

// changeState sets the rule's state, and keeps its old state in reads for stateLag lists.
func (f *fakeRuleAPI) changeState(identifier string, p map[string]any, state string) {
	if old := p["State"].(string); old != state && f.stateLag > 0 {
		st := f.staleOf(identifier)
		if st.stateReads == 0 {
			st.state = old
		}
		st.stateReads = f.stateLag
	}
	p["State"] = state
	f.store.Put(managedInsightRuleType, identifier, p)
}

// begin counts a call and returns the error errs holds for it.
func (f *fakeRuleAPI) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// failed returns the failure failures holds for method, as a response's Failures.
func (f *fakeRuleAPI) failed(method string) []types.PartialFailure {
	if failure, ok := f.failures[method]; ok {
		return []types.PartialFailure{failure}
	}
	return nil
}

func (f *fakeRuleAPI) change(apply func()) error {
	if err := f.failer.Before(); err != nil {
		return err
	}
	apply()
	return f.failer.After()
}

func (f *fakeRuleAPI) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetCallerIdentity"); err != nil {
		return nil, err
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String(fakeAccount), Arn: aws.String("arn:aws:iam::" + fakeAccount + ":user/radius")}, nil
}

// fakeRuleName returns the name AWS gives the rule of a template for a resource.
func fakeRuleName(resourceARN string, template string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(resourceARN))
	return fmt.Sprintf("%.119s-%08x", template, h.Sum32())
}

// rule returns the stored rule with the identifier, filling in what the record leaves out, as for a record the suite
// writes, or nil when there is none.
func (f *fakeRuleAPI) rule(identifier string) map[string]any {
	p := f.store.Resource(managedInsightRuleType, identifier)
	if p == nil {
		return nil
	}
	id, err := parseRuleID(identifier)
	if err != nil {
		return nil
	}
	if s, _ := p["RuleName"].(string); s == "" {
		p["RuleName"] = fakeRuleName(id.resourceARN, id.template)
	}
	if s, _ := p["State"].(string); s == "" {
		p["State"] = ruleEnabled
	}
	p["Arn"] = "arn:aws:cloudwatch:" + ruleRegion + ":" + fakeAccount + ":insight-rule/" + p["RuleName"].(string)
	return p
}

// byName returns the identifier of the stored rule with the name, or "".
func (f *fakeRuleAPI) byName(name string) string {
	for _, identifier := range f.store.List(managedInsightRuleType) {
		if p := f.rule(identifier); p != nil && p["RuleName"] == name {
			return identifier
		}
	}
	return ""
}

// checkRuleNames checks the rule names a call takes.
func checkRuleNames(names []string) error {
	if len(names) == 0 {
		return ruleFault(missingParameter, "RuleNames is required")
	}
	for _, name := range names {
		if utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > 128 || !ruleNamePattern.MatchString(name) {
			return ruleFault(invalidValue, "the rule name %q doesn't match the pattern", name)
		}
	}
	return nil
}

// checkTagList checks tags a call sets: at most maxRuleTags, with a Key of 1 to 128 characters and a Value of up to
// 256, of the allowed characters, and no key with the aws: prefix.
func checkTagList(tags []types.Tag) error {
	if len(tags) > maxRuleTags {
		return ruleFault(invalidValue, "a rule can have at most %d tags", maxRuleTags)
	}
	for _, tag := range tags {
		if tag.Key == nil || tag.Value == nil {
			return ruleFault(missingParameter, "a tag needs a Key and a Value")
		}
		if n := utf8.RuneCountInString(*tag.Key); n < 1 || n > maxTagKey || utf8.RuneCountInString(*tag.Value) > maxTagValue {
			return ruleFault(invalidValue, "a tag's Key must be 1 to 128 characters and its Value at most 256")
		}
		if !fakeTagPattern.MatchString(*tag.Key) || !fakeTagPattern.MatchString(*tag.Value) || strings.HasPrefix(*tag.Key, "aws:") {
			return ruleFault(invalidValue, "the tag %q has a character or a prefix AWS doesn't allow", *tag.Key)
		}
	}
	return nil
}

// checkARN checks a ResourceARN parameter, which must be 1 to 1024 characters.
func checkARN(value *string) error {
	if value == nil {
		return ruleFault(missingParameter, "ResourceARN is required")
	}
	if n := utf8.RuneCountInString(*value); n < 1 || n > maxResourceARN {
		return ruleFault(invalidValue, "ResourceARN must be 1 to 1024 characters")
	}
	return nil
}

func ruleFault(code string, format string, args ...any) error {
	return &smithy.GenericAPIError{Code: code, Message: fmt.Sprintf(format, args...), Fault: smithy.FaultClient}
}

// failure returns a failure in a response for the rule or resource.
func failure(code string, resource string, description string) types.PartialFailure {
	return types.PartialFailure{ExceptionType: aws.String(code), FailureCode: aws.String(code), FailureResource: aws.String(resource), FailureDescription: aws.String(description)}
}

func (f *fakeRuleAPI) PutManagedInsightRules(ctx context.Context, in *cloudwatch.PutManagedInsightRulesInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.PutManagedInsightRulesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("PutManagedInsightRules"); err != nil {
		return nil, err
	}
	if len(in.ManagedRules) == 0 {
		return nil, ruleFault(missingParameter, "ManagedRules is required")
	}
	for _, r := range in.ManagedRules {
		if err := checkARN(r.ResourceARN); err != nil {
			return nil, err
		}
		if r.TemplateName == nil {
			return nil, ruleFault(missingParameter, "TemplateName is required")
		}
		if !templateNamePattern.MatchString(*r.TemplateName) {
			return nil, ruleFault(invalidValue, "TemplateName doesn't match the pattern")
		}
		if err := checkTagList(r.Tags); err != nil {
			return nil, err
		}
	}
	out := &cloudwatch.PutManagedInsightRulesOutput{Failures: f.failed("PutManagedInsightRules")}
	if len(out.Failures) > 0 {
		return out, nil
	}
	err := f.change(func() {
		for _, r := range in.ManagedRules {
			resource, template := aws.ToString(r.ResourceARN), aws.ToString(r.TemplateName)
			identifier := resource + "|" + template
			if !slices.Contains(ruleTemplates[resource], template) {
				out.Failures = append(out.Failures, failure(invalidValue, resource, fmt.Sprintf("no managed rule template %s for the resource", template)))
				continue
			}
			if p := f.rule(identifier); p != nil {
				// AWS re-enables a rule that is there, and ignores the tags of the call.
				f.changeState(identifier, p, ruleEnabled)
				continue
			}
			if len(f.store.List(managedInsightRuleType)) >= maxRules {
				out.Failures = append(out.Failures, failure("LimitExceededException", resource, "too many Contributor Insights rules"))
				continue
			}
			p := map[string]any{"ResourceARN": resource, "TemplateName": template, "State": ruleEnabled, "RuleName": fakeRuleName(resource, template), "Tags": tagList(r.Tags)}
			f.store.Put(managedInsightRuleType, identifier, p)
			if f.createLag > 0 {
				f.pending[identifier] = &pendingRule{reads: f.createLag, shownAt: records.Now().Add(createSettleTime)}
			}
			delete(f.ghosts, identifier)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// tagList returns tags in the type's property format.
func tagList(tags []types.Tag) []any {
	out := []any{}
	for _, tag := range tags {
		out = append(out, map[string]any{"Key": aws.ToString(tag.Key), "Value": aws.ToString(tag.Value)})
	}
	return out
}

func (f *fakeRuleAPI) ListManagedInsightRules(ctx context.Context, in *cloudwatch.ListManagedInsightRulesInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.ListManagedInsightRulesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onList != nil {
		f.onList()
	}
	if err := f.begin("ListManagedInsightRules"); err != nil {
		return nil, err
	}
	if err := checkARN(in.ResourceARN); err != nil {
		return nil, err
	}
	if in.MaxResults != nil && (*in.MaxResults < 1 || *in.MaxResults > 500) {
		return nil, ruleFault(invalidValue, "MaxResults must be 1 to 500")
	}
	resource := aws.ToString(in.ResourceARN)
	templates := slices.Clone(ruleTemplates[resource])
	for _, identifier := range f.store.List(managedInsightRuleType) {
		if id, err := parseRuleID(identifier); err == nil && id.resourceARN == resource && !slices.Contains(templates, id.template) {
			templates = append(templates, id.template)
		}
	}
	if len(templates) == 0 || f.gone[resource] {
		return nil, ruleFault(invalidValue, "the resource %s has no managed rules", resource)
	}
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(aws.ToString(in.NextToken)); err != nil || start < 0 || start >= len(templates) {
			return nil, ruleFault(invalidNextToken, "the next token is invalid")
		}
	}
	size := rulePageSize
	if in.MaxResults != nil && int(*in.MaxResults) < size {
		size = int(*in.MaxResults)
	}
	end := min(start+size, len(templates))
	out := &cloudwatch.ListManagedInsightRulesOutput{}
	for _, template := range templates[start:end] {
		// AWS lists a template no rule was made from with its ResourceARN and an empty RuleState.
		d := types.ManagedRuleDescription{TemplateName: aws.String(template), ResourceARN: aws.String(resource), RuleState: &types.ManagedRuleState{}}
		if state := f.listed(resource + "|" + template); state != nil {
			d.RuleState = state
			if f.omitTemplate {
				d.TemplateName = nil
			}
			if f.omitRuleName {
				// A ghost's state is shared, so the copy leaves it as it is.
				bare := *state
				bare.RuleName = nil
				d.RuleState = &bare
			}
		}
		out.ManagedRules = append(out.ManagedRules, d)
	}
	if end < len(templates) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	if in.NextToken == nil {
		// A read of the first page counts as a read of the resource's rules, once it returned what AWS had before.
		f.settle(resource)
	}
	return out, nil
}

// listed returns the state of the rule with the identifier as AWS's list shows it, or nil when the list shows none.
func (f *fakeRuleAPI) listed(identifier string) *types.ManagedRuleState {
	if g, ok := f.ghosts[identifier]; ok {
		return g.state
	}
	p := f.rule(identifier)
	if p == nil || f.unlisted(identifier) {
		return nil
	}
	state := p["State"].(string)
	if st := f.stale[identifier]; st != nil && st.stateReads > 0 {
		state = st.state
	}
	if f.lowercase {
		state = strings.ToLower(state)
	}
	return &types.ManagedRuleState{RuleName: aws.String(p["RuleName"].(string)), State: aws.String(state)}
}

// unlisted reports whether the list doesn't show the created rule with the identifier yet.
func (f *fakeRuleAPI) unlisted(identifier string) bool {
	p, ok := f.pending[identifier]
	if ok && !records.Now().Before(p.shownAt) {
		delete(f.pending, identifier)
		return false
	}
	return ok
}

// settle counts a read of the resource's rules toward the changes that list doesn't show yet.
func (f *fakeRuleAPI) settle(resource string) {
	prefix := resource + "|"
	for identifier, p := range f.pending {
		if strings.HasPrefix(identifier, prefix) {
			if p.reads--; p.reads <= 0 {
				delete(f.pending, identifier)
			}
		}
	}
	for identifier, g := range f.ghosts {
		if strings.HasPrefix(identifier, prefix) {
			if g.reads--; g.reads <= 0 {
				delete(f.ghosts, identifier)
			}
		}
	}
	for identifier, st := range f.stale {
		if strings.HasPrefix(identifier, prefix) && st.stateReads > 0 {
			st.stateReads--
		}
	}
}

// The schemas DescribeInsightRules gives a rule a caller made and a managed rule.
const (
	customSchema  = `{"Name": "CloudWatchLogRule", "Version": 1}`
	managedSchema = `{"Name": "ServiceLogRule", "Version": 1}`
)

func (f *fakeRuleAPI) DescribeInsightRules(ctx context.Context, in *cloudwatch.DescribeInsightRulesInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.DescribeInsightRulesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeInsightRules"); err != nil {
		return nil, err
	}
	if in.MaxResults != nil && (*in.MaxResults < 1 || *in.MaxResults > 500) {
		return nil, ruleFault(validationError, "MaxResults must be 1 to 500")
	}
	rules := []types.InsightRule{}
	for _, identifier := range f.store.List(managedInsightRuleType) {
		p := f.rule(identifier)
		rules = append(rules, types.InsightRule{
			Name: aws.String(p["RuleName"].(string)), State: aws.String(p["State"].(string)), Schema: aws.String(managedSchema),
			Definition: aws.String("{}"), ManagedRule: aws.Bool(true),
		})
	}
	for _, name := range slices.Sorted(maps.Keys(f.others)) {
		rule := types.InsightRule{Name: aws.String(name), State: aws.String(ruleEnabled), Schema: aws.String(customSchema), Definition: aws.String("{}")}
		if f.others[name] {
			rule.Schema, rule.ManagedRule = aws.String(managedSchema), aws.Bool(true)
			if f.bareManaged {
				rule.Schema, rule.ManagedRule = aws.String(""), nil
			}
		}
		rules = append(rules, rule)
	}
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(aws.ToString(in.NextToken)); err != nil || start < 0 || start >= len(rules) {
			return nil, ruleFault(invalidNextToken, "the next token is invalid")
		}
	}
	end := min(start+rulePageSize, len(rules))
	out := &cloudwatch.DescribeInsightRulesOutput{InsightRules: rules[start:end]}
	if end < len(rules) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}

// setState sets the state of the named rules, and reports the names it doesn't have as failures.
func (f *fakeRuleAPI) setState(method string, names []string, state string) ([]types.PartialFailure, error) {
	if err := f.begin(method); err != nil {
		return nil, err
	}
	if err := checkRuleNames(names); err != nil {
		return nil, err
	}
	if failures := f.failed(method); failures != nil {
		return failures, nil
	}
	failures := []types.PartialFailure{}
	err := f.change(func() {
		for _, name := range names {
			identifier := f.byName(name)
			if identifier == "" {
				failures = append(failures, failure(ruleNotFound, name, "no such rule"))
				continue
			}
			f.changeState(identifier, f.rule(identifier), state)
		}
	})
	return failures, err
}

func (f *fakeRuleAPI) EnableInsightRules(ctx context.Context, in *cloudwatch.EnableInsightRulesInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.EnableInsightRulesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	failures, err := f.setState("EnableInsightRules", in.RuleNames, ruleEnabled)
	if err != nil {
		return nil, err
	}
	return &cloudwatch.EnableInsightRulesOutput{Failures: failures}, nil
}

func (f *fakeRuleAPI) DisableInsightRules(ctx context.Context, in *cloudwatch.DisableInsightRulesInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.DisableInsightRulesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	failures, err := f.setState("DisableInsightRules", in.RuleNames, ruleDisabled)
	if err != nil {
		return nil, err
	}
	return &cloudwatch.DisableInsightRulesOutput{Failures: failures}, nil
}

func (f *fakeRuleAPI) DeleteInsightRules(ctx context.Context, in *cloudwatch.DeleteInsightRulesInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.DeleteInsightRulesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteInsightRules"); err != nil {
		return nil, err
	}
	if err := checkRuleNames(in.RuleNames); err != nil {
		return nil, err
	}
	out := &cloudwatch.DeleteInsightRulesOutput{Failures: f.failed("DeleteInsightRules")}
	if len(out.Failures) > 0 {
		return out, nil
	}
	err := f.change(func() {
		for _, name := range in.RuleNames {
			// AWS reports no failure for a name it doesn't have, as a recording shows.
			identifier := f.byName(name)
			if identifier == "" {
				continue
			}
			p := f.rule(identifier)
			f.ghosts[identifier] = &ghost{state: &types.ManagedRuleState{RuleName: aws.String(name), State: aws.String(p["State"].(string))}, reads: ruleSettleReads}
			delete(f.pending, identifier)
			delete(f.stale, identifier)
			f.store.Remove(managedInsightRuleType, identifier)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

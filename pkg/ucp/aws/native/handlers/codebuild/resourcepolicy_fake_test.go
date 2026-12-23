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

package codebuild

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/codebuild"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// policyAccount is the fake's account, and missingPrefix starts the name of a project or report group CodeBuild
	// doesn't have.
	policyAccount = "123456789012"
	missingPrefix = "missing"

	// policyStaleReads is how many reads after a change still return the earlier policy.
	policyStaleReads = 2
)

// sharedActions are the actions CodeBuild lets a policy share, by resource type, as live calls took them. Any other
// action, including a wildcard, gets InvalidInputException.
var sharedActions = map[string][]string{
	"project":      {"codebuild:BatchGetProjects", "codebuild:BatchGetBuilds", "codebuild:ListBuildsForProject"},
	"report-group": {"codebuild:BatchGetReportGroups", "codebuild:BatchGetReports", "codebuild:ListReportsForReportGroup", "codebuild:DescribeTestCases"},
}

// policyFake is an in-memory CodeBuild API for resource policies. It keeps each policy in an awsfake store, in the
// type's property format, so the suite's Cloud Control sees the same resources. Every project and report group in the
// fake's account and region exists, except those whose name starts with missingPrefix. It follows the rules
// resourcePolicyAPI records, and, as CodeBuild may, returns the earlier policy for policyStaleReads reads after a
// change.
type policyFake struct {
	store  *awsfake.CloudControl
	failer nativetest.Failer

	mu    sync.Mutex
	calls []string
	stale map[string]*staleRead

	// errs maps a method name to an error the call returns instead of acting.
	errs map[string]error
}

// staleRead is what reads of a policy return for a while after a change: before, or "" for none, for reads more
// reads, while AWS has after.
type staleRead struct {
	before string
	after  string
	reads  int
}

var _ PolicyAPI = (*policyFake)(nil)

func newPolicyFake(store *awsfake.CloudControl) *policyFake {
	return &policyFake{store: store, stale: map[string]*staleRead{}, errs: map[string]error{}}
}

// policyError returns CodeBuild's error with code, which it answers with HTTP status 400.
func policyError(code string, message string) error {
	return &smithy.OperationError{
		ServiceID:     "CodeBuild",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient},
		},
	}
}

// invalid returns CodeBuild's error for input it doesn't take.
func invalid(message string) error {
	return policyError(invalidInput, message)
}

// begin records the call, and fails it when the handler didn't set the region.
func (f *policyFake) begin(name string, opts []func(*codebuild.Options)) error {
	f.calls = append(f.calls, name)
	o := codebuild.Options{}
	for _, opt := range opts {
		opt(&o)
	}
	if o.Region == "" {
		return errors.New(name + " was called without a region")
	}
	return f.errs[name]
}

// parent returns the resource type, project or report-group, of the ARN, and an error when CodeBuild doesn't take it
// or has no such resource. CodeBuild answers an ARN of another account or region, or of another resource type, as
// invalid.
func parent(resourceArn string) (string, error) {
	parsed, err := arn.Parse(resourceArn)
	if err != nil || parsed.Service != "codebuild" || parsed.Region != region || parsed.AccountID != policyAccount {
		return "", invalid("Resource ARN is invalid")
	}
	kind, name, ok := strings.Cut(parsed.Resource, "/")
	if _, shared := sharedActions[kind]; !ok || !shared || name == "" {
		return "", invalid("Resource ARN is invalid")
	}
	if strings.HasPrefix(name, missingPrefix) {
		return "", policyError(notFound, "Resource ARN does not exist")
	}
	return kind, nil
}

// read returns the policy of the resource as a read sees it, or "" when it has none.
func (f *policyFake) read(resourceArn string) string {
	current, _ := f.store.Read(resourcePolicyType, resourceArn)
	policy, _ := current["Policy"].(string)
	if s := f.stale[resourceArn]; s != nil {
		if s.reads > 0 && policy == s.after {
			s.reads--
			return s.before
		}
		delete(f.stale, resourceArn)
	}
	return policy
}

// write sets the policy of the resource, or removes it when policy is "". Reads return the earlier policy for
// policyStaleReads reads.
func (f *policyFake) write(resourceArn string, policy string) {
	before, _ := f.store.Read(resourcePolicyType, resourceArn)
	if policy == "" {
		f.store.Remove(resourcePolicyType, resourceArn)
	} else {
		f.store.Put(resourcePolicyType, resourceArn, map[string]any{"ResourceArn": resourceArn, "Policy": policy})
	}
	earlier, _ := before["Policy"].(string)
	f.stale[resourceArn] = &staleRead{before: earlier, after: policy, reads: policyStaleReads}
}

func (f *policyFake) PutResourcePolicy(ctx context.Context, in *codebuild.PutResourcePolicyInput, opts ...func(*codebuild.Options)) (*codebuild.PutResourcePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("PutResourcePolicy", opts); err != nil {
		return nil, err
	}
	resourceArn := aws.ToString(in.ResourceArn)
	kind, err := parent(resourceArn)
	if err != nil {
		return nil, err
	}
	stored, err := storedResourcePolicy(resourceArn, kind, aws.ToString(in.Policy))
	if err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	f.write(resourceArn, stored)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &codebuild.PutResourcePolicyOutput{ResourceArn: in.ResourceArn}, nil
}

func (f *policyFake) GetResourcePolicy(ctx context.Context, in *codebuild.GetResourcePolicyInput, opts ...func(*codebuild.Options)) (*codebuild.GetResourcePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetResourcePolicy", opts); err != nil {
		return nil, err
	}
	resourceArn := aws.ToString(in.ResourceArn)
	if _, err := parent(resourceArn); err != nil {
		return nil, err
	}
	policy := f.read(resourceArn)
	if policy == "" {
		return nil, policyError(notFound, "Resource ARN resource policy does not exist")
	}
	return &codebuild.GetResourcePolicyOutput{Policy: aws.String(policy)}, nil
}

func (f *policyFake) DeleteResourcePolicy(ctx context.Context, in *codebuild.DeleteResourcePolicyInput, opts ...func(*codebuild.Options)) (*codebuild.DeleteResourcePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteResourcePolicy", opts); err != nil {
		return nil, err
	}
	resourceArn := aws.ToString(in.ResourceArn)
	if _, err := parent(resourceArn); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	// CodeBuild answers a delete of a resource with no policy with success.
	if _, ok := f.store.Read(resourcePolicyType, resourceArn); ok {
		f.write(resourceArn, "")
	}
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &codebuild.DeleteResourcePolicyOutput{}, nil
}

// storedResourcePolicy returns policy as CodeBuild stores it for the resource of kind, or CodeBuild's error for a
// policy it doesn't take: one that isn't a JSON object with at least one statement, or has a statement that doesn't
// allow, whose resource isn't the resource, whose action isn't one kind shares, or whose principal is "*" without a
// condition. CodeBuild stores an account ID in a principal as the account's root ARN, a list of one value as the
// value, without whitespace, and with Version 2008-10-17 when the policy has none. It returned principals in a
// different order in two reads, so the fake reverses them.
func storedResourcePolicy(resourceArn string, kind string, policy string) (string, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(policy), &doc); err != nil || doc == nil {
		return "", invalid("Problem parsing given policy")
	}
	statements, _ := doc["Statement"].([]any)
	if s, ok := doc["Statement"].(map[string]any); ok {
		statements = []any{s}
	}
	if len(statements) == 0 {
		return "", invalid("Problem parsing given policy")
	}
	if _, ok := doc["Version"]; !ok {
		doc["Version"] = defaultPolicyVersion
	}
	for _, s := range statements {
		statement, _ := s.(map[string]any)
		if statement == nil || !stringOrStrings(statement["Action"]) || !stringOrStrings(statement["Resource"]) || statement["Principal"] == nil {
			return "", invalid("Problem parsing given policy")
		}
		if statement["Effect"] != "Allow" {
			return "", invalid("Proposed policy was not valid: InvalidPolicy: Only the Allow effect is supported")
		}
		for _, resource := range values(statement["Resource"]) {
			if resource != resourceArn {
				return "", invalid("Proposed policy was not valid: InvalidPolicy: The supplied policy contains different resource or incorrect ARN format: " + resourceArn + " and " + resource)
			}
		}
		for _, action := range values(statement["Action"]) {
			if !slices.Contains(sharedActions[kind], action) {
				return "", invalid("Proposed policy was not valid: InvalidPolicy: Input policy containing action that is not allowed for resource type codebuild:" + kind)
			}
		}
		if statement["Principal"] == "*" && statement["Condition"] == nil {
			return "", invalid("Proposed policy was not valid: InvalidPolicy: Principal cannot equal * without an organizations condition or principal account condition")
		}
		if principal, ok := statement["Principal"].(map[string]any); ok {
			if ids := values(principal["AWS"]); len(ids) > 0 {
				arns := []any{}
				for _, id := range slices.Backward(ids) {
					if len(id) == 12 && strings.Trim(id, "0123456789") == "" {
						id = "arn:aws:iam::" + id + ":root"
					}
					arns = append(arns, id)
				}
				principal["AWS"] = single(arns)
			}
		}
		for _, key := range []string{"Action", "Resource"} {
			statement[key] = single(statement[key])
		}
	}
	// AWS stores a boolean or number, such as true in a Condition, as a string.
	b, _ := json.Marshal(nativetest.QuotedScalars(doc))
	return string(b), nil
}

// stringOrStrings reports whether v is a string or a nonempty list of strings, the forms a policy's Action and
// Resource take.
func stringOrStrings(v any) bool {
	switch v := v.(type) {
	case string:
		return true
	case []any:
		for _, item := range v {
			if _, ok := item.(string); !ok {
				return false
			}
		}
		return len(v) > 0
	}
	return false
}

// values returns v, a string or a list of strings, as a list.
func values(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		out := []string{}
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// single returns a list of one value as the value, and v otherwise.
func single(v any) any {
	if list, ok := v.([]any); ok && len(list) == 1 {
		return list[0]
	}
	return v
}

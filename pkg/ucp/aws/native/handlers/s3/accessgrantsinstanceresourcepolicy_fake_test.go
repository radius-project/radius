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

package s3

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// noSuchAccount is an account ID AWS has no account for, which a policy's principal can't name.
	noSuchAccount = "999999999999"

	// grantsStaleReads is how many reads after a change still return the earlier policy.
	grantsStaleReads = 2

	// maxGrantsPolicyLength is the most characters PutAccessGrantsInstanceResourcePolicy takes as Policy.
	maxGrantsPolicyLength = 350000

	// accessDeniedStatus, notExistsStatus, and badRequestStatus are the HTTP statuses of S3 Control's errors.
	accessDeniedStatus = http.StatusForbidden
	notExistsStatus    = http.StatusNotFound
	badRequestStatus   = http.StatusBadRequest
)

// grantsActions are the actions a policy can give, as live calls took them. Any other action, including a wildcard,
// gets InvalidResourcePolicy.
var grantsActions = []string{"s3:GetDataAccess", "s3:ListAccessGrants", "s3:ListAccessGrantsLocations", "s3:ListCallerAccessGrants", "s3:GetAccessGrantsInstanceForPrefix"}

var (
	// rootARN matches the root ARN of an account, with its ID.
	rootARN = regexp.MustCompile(`^arn:aws:iam::([0-9]{12}):root$`)
)

// grantsInstanceARN returns the ARN of the S3 Access Grants instance of account in region.
func grantsInstanceARN(region string, account string) string {
	return "arn:aws:s3:" + region + ":" + account + ":access-grants/default"
}

// grantsPolicyFake is an in-memory S3 Control API for the resource policies of S3 Access Grants instances. It keeps
// each policy in an awsfake store, in the type's property format, so the suite's Cloud Control sees the same
// resources. The caller is account, which has an instance in region and none in any other Region. It follows the
// rules grantsPolicyAPI records, and, as S3 may, returns the earlier policy for grantsStaleReads reads after a change.
// While busy is set, another change to the policy is in flight.
type grantsPolicyFake struct {
	store  *awsfake.CloudControl
	failer nativetest.Failer

	mu    sync.Mutex
	calls []string
	stale *staleGrantsPolicy
	busy  bool

	// errs maps a method name to an error the call returns instead of acting.
	errs map[string]error
}

// staleGrantsPolicy is what reads of the policy return for a while after a change: before, or "" for none, for reads
// more reads, while AWS has after.
type staleGrantsPolicy struct {
	before string
	after  string
	reads  int
}

var _ GrantsPolicyAPI = (*grantsPolicyFake)(nil)

func newGrantsPolicyFake(store *awsfake.CloudControl) *grantsPolicyFake {
	return &grantsPolicyFake{store: store, errs: map[string]error{}}
}

// grantsError returns S3 Control's error with code and status, whose body holds validationFailure when it isn't "",
// as the handler's client leaves it (capturedBody).
func grantsError(status int, code string, message string, validationFailure string) error {
	var body bytes.Buffer
	body.WriteString("<ErrorResponse><Error><Code>" + code + "</Code><Message>" + message + "</Message>")
	if validationFailure != "" {
		body.WriteString("<ValidationFailure>")
		_ = xml.EscapeText(&body, []byte(validationFailure))
		body.WriteString("</ValidationFailure>")
	}
	body.WriteString("</Error></ErrorResponse>")
	data := body.Bytes()
	return &smithy.OperationError{
		ServiceID:     "S3 Control",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status, Body: capturedBody(status, data)}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient},
		},
	}
}

// capturedBody returns an error body with data as the handler's client leaves it: captured whole for status 400, and
// as is otherwise (keepErrorBody).
func capturedBody(status int, data []byte) io.ReadCloser {
	if status != http.StatusBadRequest {
		return io.NopCloser(bytes.NewReader(data))
	}
	return &errorBody{Reader: bytes.NewReader(data), closer: io.NopCloser(nil), captured: data, complete: true}
}

// invalidGrantsPolicy returns S3's error for a policy it doesn't take, with its ValidationFailure.
func invalidGrantsPolicy(validationFailure string) error {
	return grantsError(badRequestStatus, invalidGrantsPolicyCode, "The specified Resource Policy is invalid", validationFailure)
}

// invalidGrantsRequest returns S3's error for a parameter it doesn't take.
func invalidGrantsRequest() error {
	return grantsError(badRequestStatus, invalidRequestCode, "Invalid Request", "")
}

// begin records the call, and fails it when the handler didn't set the region.
func (f *grantsPolicyFake) begin(name string, opts []func(*s3control.Options)) (string, error) {
	f.calls = append(f.calls, name)
	o := s3control.Options{}
	for _, opt := range opts {
		opt(&o)
	}
	if o.Region == "" {
		return "", errors.New(name + " was called without a region")
	}
	return o.Region, f.errs[name]
}

// instance returns an error when the caller can't reach the S3 Access Grants instance of accountID in callRegion: the
// SDK's error for no AccountId, AccessDenied for any account but the caller's, and AccessGrantsInstanceNotExistsError
// for a Region where the caller has no instance.
func instance(operation string, accountID *string, callRegion string) error {
	switch {
	case accountID == nil:
		return missing(operation, "AccountId")
	case *accountID != account:
		return grantsError(accessDeniedStatus, accessDeniedCode, "Access Denied", "")
	case callRegion != region:
		return grantsError(notExistsStatus, noGrantsInstanceCode, "Access Grants Instance does not exist", "")
	}
	return nil
}

// read returns the policy as a read sees it, or "" when the instance has none.
func (f *grantsPolicyFake) read() string {
	current, _ := f.store.Read(grantsPolicyType, account)
	policy, _ := current["Policy"].(string)
	if s := f.stale; s != nil {
		if s.reads > 0 && policy == s.after {
			s.reads--
			return s.before
		}
		f.stale = nil
	}
	return policy
}

// write sets the policy, or removes it when policy is "". Reads return the earlier policy for grantsStaleReads reads.
func (f *grantsPolicyFake) write(policy string) {
	before, _ := f.store.Read(grantsPolicyType, account)
	if policy == "" {
		f.store.Remove(grantsPolicyType, account)
	} else {
		f.store.Put(grantsPolicyType, account, map[string]any{"AccountId": account, "Policy": policy})
	}
	earlier, _ := before["Policy"].(string)
	f.stale = &staleGrantsPolicy{before: earlier, after: policy, reads: grantsStaleReads}
}

// SetBusy sets whether another change to the policy is in flight.
func (f *grantsPolicyFake) SetBusy(busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.busy = busy
}

func (f *grantsPolicyFake) PutAccessGrantsInstanceResourcePolicy(ctx context.Context, in *s3control.PutAccessGrantsInstanceResourcePolicyInput, opts ...func(*s3control.Options)) (*s3control.PutAccessGrantsInstanceResourcePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	callRegion, err := f.begin("PutAccessGrantsInstanceResourcePolicy", opts)
	if err != nil {
		return nil, err
	}
	if in.Policy == nil {
		return nil, missing("PutAccessGrantsInstanceResourcePolicy", "Policy")
	}
	if err := instance("PutAccessGrantsInstanceResourcePolicy", in.AccountId, callRegion); err != nil {
		return nil, err
	}
	policy := aws.ToString(in.Policy)
	if policy == "" || len(policy) > maxGrantsPolicyLength {
		return nil, invalidGrantsRequest()
	}
	if f.busy {
		return nil, invalidGrantsPolicy("InflightPolicy: There is an existing policy inflight for resource: " + grantsInstanceARN(callRegion, account))
	}
	stored, err := storedGrantsPolicy(grantsInstanceARN(callRegion, account), policy)
	if err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	f.write(stored)
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &s3control.PutAccessGrantsInstanceResourcePolicyOutput{Policy: in.Policy}, nil
}

func (f *grantsPolicyFake) GetAccessGrantsInstanceResourcePolicy(ctx context.Context, in *s3control.GetAccessGrantsInstanceResourcePolicyInput, opts ...func(*s3control.Options)) (*s3control.GetAccessGrantsInstanceResourcePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	callRegion, err := f.begin("GetAccessGrantsInstanceResourcePolicy", opts)
	if err != nil {
		return nil, err
	}
	if err := instance("GetAccessGrantsInstanceResourcePolicy", in.AccountId, callRegion); err != nil {
		return nil, err
	}
	policy := f.read()
	if policy == "" {
		return nil, grantsError(notExistsStatus, noGrantsPolicyCode, "Access Grants Instance Resource Policy does not exist", "")
	}
	return &s3control.GetAccessGrantsInstanceResourcePolicyOutput{Policy: aws.String(policy)}, nil
}

func (f *grantsPolicyFake) DeleteAccessGrantsInstanceResourcePolicy(ctx context.Context, in *s3control.DeleteAccessGrantsInstanceResourcePolicyInput, opts ...func(*s3control.Options)) (*s3control.DeleteAccessGrantsInstanceResourcePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	callRegion, err := f.begin("DeleteAccessGrantsInstanceResourcePolicy", opts)
	if err != nil {
		return nil, err
	}
	if err := instance("DeleteAccessGrantsInstanceResourcePolicy", in.AccountId, callRegion); err != nil {
		return nil, err
	}
	if _, ok := f.store.Read(grantsPolicyType, account); !ok {
		return nil, grantsError(notExistsStatus, noGrantsPolicyCode, "Access Grants Instance Resource Policy does not exist", "")
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	f.write("")
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &s3control.DeleteAccessGrantsInstanceResourcePolicyOutput{}, nil
}

// storedGrantsPolicy returns policy as S3 stores it for the instance instanceARN, or S3's error for a policy it doesn't
// take: one that isn't a JSON object with at least one statement, has a Version but 2008-10-17 or 2012-10-17, or has a
// statement that doesn't allow, has no principal or action, has a resource that isn't the instance, an action that
// isn't one of grantsActions, or a principal that isn't an account. A principal "*" needs a condition on
// aws:PrincipalOrgID and on aws:PrincipalAccount, as live calls took it. S3 stores an account ID in a principal as the
// account's root ARN, a statement as a list of one statement, a list of one action, resource, or principal as the
// value, without whitespace, and with Version 2008-10-17 when the policy has none.
func storedGrantsPolicy(instanceARN string, policy string) (string, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(policy), &doc); err != nil || doc == nil {
		return "", invalidGrantsPolicy("Parse Exception")
	}
	statements, _ := doc["Statement"].([]any)
	if s, ok := doc["Statement"].(map[string]any); ok {
		statements = []any{s}
	}
	if len(statements) == 0 {
		return "", invalidGrantsPolicy("Parse Exception")
	}
	switch doc["Version"] {
	case nil:
		doc["Version"] = grantsPolicyVersion
	case "2008-10-17", "2012-10-17":
	default:
		return "", invalidGrantsPolicy("Parse Exception")
	}
	for _, s := range statements {
		statement, _ := s.(map[string]any)
		if statement == nil || statement["Action"] == nil || statement["Principal"] == nil {
			return "", invalidGrantsPolicy("Parse Exception")
		}
		effect, ok := statement["Effect"].(string)
		if !ok {
			return "", invalidGrantsPolicy("Parse Exception")
		}
		if effect != "Allow" {
			return "", invalidGrantsPolicy("InvalidPolicy: Only the Allow effect is supported")
		}
		actions, ok := stringList(statement["Action"])
		if !ok {
			return "", invalidGrantsPolicy("Parse Exception")
		}
		if len(actions) == 0 {
			return "", invalidGrantsPolicy("InvalidPolicy: Input policy missing required field in policy statement: Action")
		}
		resources, ok := stringList(statement["Resource"])
		if !ok && statement["Resource"] != nil {
			return "", invalidGrantsPolicy("Parse Exception")
		}
		for _, resource := range resources {
			if resource != instanceARN {
				return "", invalidGrantsPolicy("InvalidPolicy: The supplied policy contains different resource or incorrect ARN format: " + instanceARN + " and " + resource)
			}
		}
		for _, action := range actions {
			if !slices.Contains(grantsActions, action) {
				return "", invalidGrantsPolicy("InvalidPolicy: Input policy containing action that is not allowed for resource type s3:AccessGrants")
			}
		}
		if err := grantsPrincipal(statement); err != nil {
			return "", err
		}
		for _, key := range []string{"Action", "Resource"} {
			if statement[key] != nil {
				statement[key] = single(statement[key])
			}
		}
	}
	doc["Statement"] = statements
	// AWS stores a boolean or number, such as true in a Condition, as a string.
	b, _ := json.Marshal(nativetest.QuotedScalars(doc))
	return string(b), nil
}

// grantsPrincipal checks the principal of statement, and writes each account ID in it as the account's root ARN.
func grantsPrincipal(statement map[string]any) error {
	if statement["Principal"] == "*" {
		condition, _ := json.Marshal(statement["Condition"])
		if !strings.Contains(string(condition), `"aws:PrincipalOrgID"`) || !strings.Contains(string(condition), `"aws:PrincipalAccount"`) {
			return invalidGrantsPolicy("InvalidPolicy: Principal cannot equal * without an organizations condition or principal account condition")
		}
		return nil
	}
	principal, _ := statement["Principal"].(map[string]any)
	if _, ok := principal["AWS"]; !ok || len(principal) != 1 {
		return invalidGrantsPolicy("InvalidPolicy: Invalid principal")
	}
	ids, ok := stringList(principal["AWS"])
	if !ok {
		return invalidGrantsPolicy("Parse Exception")
	}
	if len(ids) == 0 {
		return invalidGrantsPolicy("Resource Policy is Invalid.")
	}
	arns := []any{}
	for _, id := range ids {
		if match := rootARN.FindStringSubmatch(id); match != nil {
			id = match[1]
		}
		if !accountIDFormat.MatchString(id) || id == noSuchAccount {
			return invalidGrantsPolicy("Resource Policy is Invalid.")
		}
		arns = append(arns, "arn:aws:iam::"+id+":root")
	}
	principal["AWS"] = single(arns)
	return nil
}

// stringList returns v, a string or a list of strings, as a list, and false for any other value, such as true or a
// list with a number, which S3 can't parse. The list may be empty.
func stringList(v any) ([]string, bool) {
	switch v := v.(type) {
	case string:
		return []string{v}, true
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

// single returns a list of one value as the value, and v otherwise.
func single(v any) any {
	if list, ok := v.([]any); ok && len(list) == 1 {
		return list[0]
	}
	return v
}

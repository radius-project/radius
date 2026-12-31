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

package acmpca

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/acmpca"
	"github.com/aws/aws-sdk-go-v2/service/acmpca/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// region is the fake's region, policyAccount its account, and missingPrefix starts the ID of a CA AWS doesn't
	// have.
	region        = "us-west-2"
	policyAccount = "123456789012"
	missingPrefix = "00000000-"

	// policyStaleReads is how many reads after a change still return the earlier policy.
	policyStaleReads = 2

	// maxPolicyLength is the longest policy AWS takes.
	maxPolicyLength = 81920

	// Error codes AWS Private CA returns that the handler doesn't name.
	validation   = "ValidationException"
	invalidArn   = "InvalidArnException"
	accessDenied = "AccessDeniedException"
)

var (
	// sharedActions are the actions a CA's policy can share, as the guide lists them. AWS takes them in any case, and
	// takes no wildcard.
	sharedActions = []string{
		"acm-pca:DescribeCertificateAuthority",
		"acm-pca:GetCertificate",
		"acm-pca:GetCertificateAuthorityCertificate",
		"acm-pca:ListPermissions",
		"acm-pca:ListTags",
		"acm-pca:IssueCertificate",
		"acm-pca:RevokeCertificate",
	}

	// arnPattern and policyPattern are the patterns the API reference gives for ResourceArn and Policy.
	arnPattern    = regexp.MustCompile(`^arn:[\w+=/,.@-]+:acm-pca:[\w+=/,.@-]*:[0-9]*:[\w+=,.@-]+(/[\w+=,.@-]+)*$`)
	policyPattern = regexp.MustCompile(`^[\x{0009}\x{000A}\x{000D}\x{0020}-\x{00FF}]+$`)

	// rootARN matches the root ARN of an account in the aws partition, and accountID an account ID.
	rootARN   = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:root$`)
	accountID = regexp.MustCompile(`^[0-9]{12}$`)
)

// policyFake is an in-memory AWS Private CA API for CA policies. It keeps each policy in an awsfake store, in the
// type's property format, so the suite's Cloud Control sees the same resources. Every CA in the fake's account and
// region is ACTIVE, except those whose ID starts with missingPrefix, which don't exist, and those status sets. It
// follows the rules policyAPI records, and, as AWS may, returns the earlier policy for policyStaleReads reads after a
// change.
type policyFake struct {
	store  *awsfake.CloudControl
	failer nativetest.Failer

	mu    sync.Mutex
	calls []string
	stale map[string]*staleRead

	// status is the status of a CA that isn't ACTIVE, and inflight holds CAs with another change of their policy in
	// flight.
	status   map[string]types.CertificateAuthorityStatus
	inflight map[string]bool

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
	return &policyFake{
		store:    store,
		stale:    map[string]*staleRead{},
		status:   map[string]types.CertificateAuthorityStatus{},
		inflight: map[string]bool{},
		errs:     map[string]error{},
	}
}

// policyError returns AWS Private CA's error with code, which it answers with HTTP status 400.
func policyError(code string, message string) error {
	return &smithy.OperationError{
		ServiceID:     "ACM PCA",
		OperationName: "Call",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient},
		},
	}
}

// invalid returns AWS's error for a policy it doesn't take.
func invalid(message string) error {
	return policyError(invalidPolicy, message)
}

// begin records the call, and fails it when the handler didn't set the region.
func (f *policyFake) begin(name string, opts []func(*acmpca.Options)) error {
	f.calls = append(f.calls, name)
	o := acmpca.Options{}
	for _, opt := range opts {
		opt(&o)
	}
	if o.Region == "" {
		return errors.New(name + " was called without a region")
	}
	return f.errs[name]
}

// ca returns the status of the CA, or AWS's error for an ARN it doesn't take or a CA it doesn't have. AWS answers an
// ARN of another account with AccessDeniedException, because no policy lets the caller call it, and a CA of another
// region, or with an ID that isn't a CA's, as one it doesn't have.
func (f *policyFake) ca(resourceArn string) (types.CertificateAuthorityStatus, error) {
	if !arnPattern.MatchString(resourceArn) {
		return "", policyError(validation, "1 validation error detected: Value at 'resourceArn' failed to satisfy constraint")
	}
	parsed, err := arn.Parse(resourceArn)
	if err != nil || !strings.HasPrefix(parsed.Resource, "certificate-authority/") {
		return "", policyError(invalidArn, "Not a valid arn.")
	}
	if parsed.AccountID != policyAccount {
		return "", policyError(accessDenied, "User is not authorized to perform this action because no resource-based policy allows it")
	}
	if parsed.Region != region || !caResource.MatchString(parsed.Resource) || strings.HasPrefix(strings.TrimPrefix(parsed.Resource, "certificate-authority/"), missingPrefix) {
		return "", policyError(notFound, "Could not find specified CA")
	}
	if status, ok := f.status[resourceArn]; ok {
		return status, nil
	}
	return types.CertificateAuthorityStatusActive, nil
}

// changeable returns AWS's error for a change of the policy of a CA in status. Live calls changed the policy of a CA in
// PENDING_CERTIFICATE, ACTIVE, DISABLED, and DELETED. The fake rejects a change while AWS is still creating the CA,
// which live calls couldn't catch, and of a CA AWS failed to create, as the pessimistic side.
func changeable(status types.CertificateAuthorityStatus) error {
	switch status {
	case types.CertificateAuthorityStatusCreating, types.CertificateAuthorityStatusFailed:
		return policyError(invalidState, "The certificate authority is in the "+string(status)+" state")
	}
	return nil
}

// read returns the policy of the CA as a read sees it, or "" when it has none.
func (f *policyFake) read(resourceArn string) string {
	current, _ := f.store.Read(policyType, resourceArn)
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

// write sets the policy of the CA, or removes it when policy is "". Reads return the earlier policy for
// policyStaleReads reads.
func (f *policyFake) write(resourceArn string, policy string) {
	before, _ := f.store.Read(policyType, resourceArn)
	if policy == "" {
		f.store.Remove(policyType, resourceArn)
	} else {
		f.store.Put(policyType, resourceArn, map[string]any{"ResourceArn": resourceArn, "Policy": policy})
	}
	earlier, _ := before["Policy"].(string)
	f.stale[resourceArn] = &staleRead{before: earlier, after: policy, reads: policyStaleReads}
}

// hold makes another change of the CA's policy in flight, and returns a function that ends it.
func (f *policyFake) hold(resourceArn string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inflight[resourceArn] = true
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.inflight, resourceArn)
	}
}

func (f *policyFake) PutPolicy(ctx context.Context, in *acmpca.PutPolicyInput, opts ...func(*acmpca.Options)) (*acmpca.PutPolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("PutPolicy", opts); err != nil {
		return nil, err
	}
	resourceArn, policy := aws.ToString(in.ResourceArn), aws.ToString(in.Policy)
	if len(policy) > maxPolicyLength || !policyPattern.MatchString(policy) {
		return nil, policyError(validation, "1 validation error detected: Value at 'policy' failed to satisfy constraint")
	}
	status, err := f.ca(resourceArn)
	if err != nil {
		return nil, err
	}
	if err := changeable(status); err != nil {
		return nil, err
	}
	if f.inflight[resourceArn] {
		return nil, invalid(inflightPolicy + " There is an existing policy inflight for resource: " + resourceArn)
	}
	stored, err := storedPolicy(resourceArn, policy)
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
	return &acmpca.PutPolicyOutput{}, nil
}

func (f *policyFake) GetPolicy(ctx context.Context, in *acmpca.GetPolicyInput, opts ...func(*acmpca.Options)) (*acmpca.GetPolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("GetPolicy", opts); err != nil {
		return nil, err
	}
	resourceArn := aws.ToString(in.ResourceArn)
	if _, err := f.ca(resourceArn); err != nil {
		return nil, err
	}
	policy := f.read(resourceArn)
	if policy == "" {
		return nil, policyError(notFound, "Could not find policy for specified resource.")
	}
	return &acmpca.GetPolicyOutput{Policy: aws.String(policy)}, nil
}

func (f *policyFake) DeletePolicy(ctx context.Context, in *acmpca.DeletePolicyInput, opts ...func(*acmpca.Options)) (*acmpca.DeletePolicyOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeletePolicy", opts); err != nil {
		return nil, err
	}
	resourceArn := aws.ToString(in.ResourceArn)
	status, err := f.ca(resourceArn)
	if err != nil {
		return nil, err
	}
	if err := changeable(status); err != nil {
		return nil, err
	}
	if err := f.failer.Before(); err != nil {
		return nil, err
	}
	// AWS answers a delete of a CA with no policy with success.
	if _, ok := f.store.Read(policyType, resourceArn); ok {
		f.write(resourceArn, "")
	}
	if err := f.failer.After(); err != nil {
		return nil, err
	}
	return &acmpca.DeletePolicyOutput{}, nil
}

func (f *policyFake) DescribeCertificateAuthority(ctx context.Context, in *acmpca.DescribeCertificateAuthorityInput, opts ...func(*acmpca.Options)) (*acmpca.DescribeCertificateAuthorityOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeCertificateAuthority", opts); err != nil {
		return nil, err
	}
	resourceArn := aws.ToString(in.CertificateAuthorityArn)
	status, err := f.ca(resourceArn)
	if err != nil {
		return nil, err
	}
	return &acmpca.DescribeCertificateAuthorityOutput{CertificateAuthority: &types.CertificateAuthority{Arn: aws.String(resourceArn), Status: status}}, nil
}

// storedPolicy returns policy as AWS stores it for the CA, or AWS's error for a policy it doesn't take, as live calls
// showed: one that isn't a JSON object with a known Version and at least one statement with a principal, or has a
// statement that doesn't allow, uses NotAction, names another resource, an action a CA can't share, a service
// principal, an AWS principal that isn't an account, or "*" without the conditions AWS asks for. AWS stores an
// account ID in a principal as the account's root ARN, a statement object or a list of one value as the value, without
// whitespace, and with Version 2008-10-17 when the policy has none. The fake reverses the principals, which the API
// reference doesn't promise to keep in order.
func storedPolicy(resourceArn string, policy string) (string, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(policy), &doc); err != nil || doc == nil {
		return "", invalid("InvalidPolicy: " + policy)
	}
	statements, _ := doc["Statement"].([]any)
	if s, ok := doc["Statement"].(map[string]any); ok {
		statements = []any{s}
	}
	version, hasVersion := doc["Version"]
	if len(statements) == 0 || hasVersion && version != "2012-10-17" && version != defaultPolicyVersion {
		return "", invalid("InvalidPolicy: " + policy)
	}
	if !hasVersion {
		doc["Version"] = defaultPolicyVersion
	}
	for _, s := range statements {
		statement, _ := s.(map[string]any)
		if statement == nil || statement["Principal"] == nil {
			return "", invalid("InvalidPolicy: " + policy)
		}
		if err := allowed(resourceArn, statement); err != nil {
			return "", err
		}
		if principal, ok := statement["Principal"].(map[string]any); ok {
			ids := values(principal["AWS"])
			slices.Reverse(ids)
			arns := []any{}
			for _, id := range ids {
				if accountID.MatchString(id) {
					id = "arn:aws:iam::" + id + ":root"
				}
				arns = append(arns, id)
			}
			principal["AWS"] = single(arns)
		}
		for _, key := range []string{"Action", "Resource"} {
			if v, ok := statement[key]; ok {
				statement[key] = single(v)
			}
		}
	}
	doc["Statement"] = statements
	// AWS stores a boolean or number, such as true in a Condition, as a string.
	b, _ := json.Marshal(nativetest.QuotedScalars(doc))
	return string(b), nil
}

// allowed returns AWS's error for a statement AWS doesn't take in a policy of the CA.
func allowed(resourceArn string, statement map[string]any) error {
	if _, ok := statement["NotAction"]; ok {
		return invalid("InvalidPolicy: The supplied policy contains NotAction, which is not supported")
	}
	if statement["Effect"] != "Allow" {
		return invalid("InvalidPolicy: Only the Allow effect is supported")
	}
	for _, resource := range values(statement["Resource"]) {
		if resource != resourceArn {
			return invalid("InvalidPolicy: The supplied policy contains different resource or incorrect ARN format: " + resourceArn + " and " + resource)
		}
	}
	if actions, ok := statement["Action"].([]any); ok && len(values(actions)) != len(actions) || len(values(statement["Action"])) == 0 {
		return invalid("InvalidPolicy: Each statement must have at least one action, each a string")
	}
	for _, action := range values(statement["Action"]) {
		if !slices.ContainsFunc(sharedActions, func(shared string) bool { return strings.EqualFold(shared, action) }) {
			return invalid("InvalidPolicy: Input policy containing action that is not allowed for resource type acm-pca:CertificateAuthority")
		}
	}
	if statement["Principal"] == "*" {
		return everyone(statement)
	}
	principal, _ := statement["Principal"].(map[string]any)
	if _, ok := principal["Service"]; ok {
		return invalid("InvalidPolicy: Provided service principal is not permitted for resource sharing through RAM")
	}
	ids := values(principal["AWS"])
	if len(ids) == 0 {
		return invalid("InvalidPolicy: Principal not found.")
	}
	for _, id := range ids {
		switch {
		case accountID.MatchString(id), rootARN.MatchString(id):
		case strings.HasPrefix(id, "arn:aws-"):
			return invalid("InvalidPolicy: the principal " + id + " is in another partition")
		default:
			// AWS looks a principal up in IAM; the fake knows no roles or users.
			return invalid("InvalidPolicy: Principal not found.")
		}
	}
	return nil
}

// everyone returns AWS's error for a statement whose principal is "*", which AWS takes only with a condition on the
// principal's organization and one that leaves out the CA's own account.
func everyone(statement map[string]any) error {
	condition, _ := statement["Condition"].(map[string]any)
	var org bool
	var account []string
	for _, keys := range condition {
		keys, _ := keys.(map[string]any)
		for key, value := range keys {
			switch key {
			case "aws:PrincipalOrgID", "aws:PrincipalOrgPaths":
				org = true
			case "aws:PrincipalAccount":
				account = append(account, values(value)...)
			}
		}
	}
	switch {
	case !org && account == nil:
		return invalid("InvalidPolicy: Principal cannot equal * without an organizations condition or principal account condition")
	case account == nil:
		return invalid("InvalidPolicy: aws:PrincipalAccount should exist to deny intra-account sharing if aws:PrincipalOrgID/aws:PrincipalOrgPaths is specified in the same statement")
	case !slices.Equal(account, []string{policyAccount}):
		return invalid("InvalidPolicy: Principal account has to be resource owner")
	}
	return nil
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

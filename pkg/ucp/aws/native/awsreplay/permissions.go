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

package awsreplay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go/encoding/cbor"

	"github.com/radius-project/radius/pkg/aws/schemas"
)

const (
	// RoleEnv names a role to record as, for credentials that aren't an IAM user's or a handler that calls IAM. A
	// phase then assumes the role with its session policy instead of getting a federation token.
	RoleEnv = "RADIUS_REC_ROLE_ARN"

	// scopedDuration is how long the credentials of a phase last, and scopedRenew how long before they expire the
	// session gets new ones.
	scopedDuration = time.Hour
	scopedRenew    = 5 * time.Minute

	// maxPolicy is the most characters AWS takes in a session policy (see sts:GetFederationToken and sts:AssumeRole).
	maxPolicy = 2048

	// maxDenied is how much of AWS's answer to a denied call the error keeps.
	maxDenied = 1000
)

// deniedAction finds the IAM action in AWS's access denied message, such as "is not authorized to perform:
// ses:CreateEmailIdentityPolicy on resource".
var deniedAction = regexp.MustCompile(`not authorized to perform:? ([A-Za-z0-9-]+:[A-Za-z0-9*]+)`)

// scope is a phase of a handler, such as the create of AWS::SES::EmailIdentityPolicy, and the credentials that allow
// only the permissions its schema lists for the phase.
type scope struct {
	typeName, op string
	credentials  *aws.CredentialsCache
}

// caller is an identity the recording called AWS as, whose names a cassette never holds.
type caller struct{ arn, id string }

// Scope makes the AWS calls of the session's clients, until end is called, run with only the permissions the schema
// of typeName lists for op, one of its handlers: create, read, update, delete, or list. A call AWS denies then fails
// the test, naming the action the schema misses, so a recorded cassette shows the schema's permissions are enough.
// Calls outside a scope, such as a test's setup of supporting resources, run with the recording identity's own
// permissions. It logs each phase's policy the first time, so a reviewer can run the handler with it.
//
// The credentials come from sts:GetFederationToken with the policy as its session policy, so the recording identity
// must be an IAM user with long-term credentials, as for UCP's registered access keys. AWS denies every IAM call and
// most STS calls to such credentials (see refused). To record as a role instead, such as for a handler that
// calls IAM, set RADIUS_REC_ROLE_ARN to a role in the same account that the identity can assume. When replaying, or
// when the test never called Config, so no client calls AWS through the session, Scope does nothing.
func (s *Session) Scope(typeName string, op string) (end func()) {
	s.t.Helper()
	s.mu.Lock()
	sc, ok := s.scopes[typeName+" "+op]
	configured := s.sts != nil
	s.mu.Unlock()
	if !s.recording || !configured {
		return func() {}
	}
	if !ok {
		policy, err := policyOf(typeName, op)
		if err != nil {
			s.t.Fatalf("awsreplay: %v", err)
		}
		sc = &scope{typeName: typeName, op: op}
		sc.credentials = aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			return s.scopedCredentials(ctx, policy)
		}), func(o *aws.CredentialsCacheOptions) { o.ExpiryWindow = scopedRenew })
		// Getting the credentials now fails the test here, with STS's reason, rather than in the handler's first call.
		if _, err := sc.credentials.Retrieve(s.t.Context()); err != nil {
			s.t.Fatalf("awsreplay: failed to get credentials for the %s of %s: %v", op, typeName, err)
		}
		indented, _ := json.MarshalIndent(json.RawMessage(policy), "", "  ")
		s.t.Logf("awsreplay: recording the %s of %s with only this policy:\n%s", op, typeName, indented)
		s.mu.Lock()
		if s.scopes == nil {
			s.scopes = map[string]*scope{}
		}
		s.scopes[typeName+" "+op] = sc
		s.mu.Unlock()
	}
	s.mu.Lock()
	previous := s.scope
	s.scope = sc
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.scope = previous
	}
}

// policyOf returns the IAM policy, as JSON, that allows only the permissions the schema of typeName lists for op. It
// allows every action and denies every action the schema doesn't list, so each action appears once and the policy
// stays under AWS's limit of maxPolicy characters. The explicit deny also covers a resource policy that names the
// session as its principal, which grants more than the session policy allows. It denies everything when the schema
// lists none, such as for a handler that doesn't list.
func policyOf(typeName string, op string) (string, error) {
	catalog, err := schemas.Load()
	if err != nil {
		return "", err
	}
	var raw string
	for _, schemas := range []map[string]string{catalog.Native, catalog.HandWritten} {
		for name, schema := range schemas {
			if strings.EqualFold(name, typeName) {
				raw = schema
			}
		}
	}
	if raw == "" {
		return "", fmt.Errorf("pkg/aws/schemas has no schema for %s", typeName)
	}
	var schema struct {
		Handlers map[string]struct {
			Permissions []string `json:"permissions"`
		} `json:"handlers"`
	}
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		return "", fmt.Errorf("the schema of %s can't be read: %w", typeName, err)
	}
	return policyFor(typeName, op, schema.Handlers[op].Permissions)
}

// policyFor returns the policy of the op phase of typeName, as policyOf says, from the permissions its schema lists.
func policyFor(typeName string, op string, permissions []string) (string, error) {
	actions := slices.Clone(permissions)
	slices.Sort(actions)
	actions = slices.Compact(actions)
	statements := []any{
		map[string]any{"Effect": "Allow", "Action": "*", "Resource": "*"},
		map[string]any{"Effect": "Deny", "NotAction": actions, "Resource": "*"},
	}
	if len(actions) == 0 {
		statements = []any{map[string]any{"Effect": "Deny", "Action": "*", "Resource": "*"}}
	}
	b, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
	if err == nil && len(b) > maxPolicy {
		err = fmt.Errorf("the policy of the %s of %s has %d characters, but AWS takes a session policy of at most %d", op, typeName, len(b), maxPolicy)
	}
	return string(b), err
}

// scopedCredentials returns credentials that allow only what policy allows, and what the recording identity may do.
// It adds their identity to the callers a cassette never holds.
func (s *Session) scopedCredentials(ctx context.Context, policy string) (aws.Credentials, error) {
	s.mu.Lock()
	client, roleARN, account := s.sts, s.roleARN, ""
	if s.identity != nil {
		account = aws.ToString(s.identity.Account)
	}
	s.mu.Unlock()
	var creds *ststypes.Credentials
	var who caller
	if roleARN != "" {
		// Setup, cleanup, and scrubbing all use the recording identity's account, so the role must be in it too.
		if parsed, err := arn.Parse(roleARN); err != nil || parsed.AccountID != account {
			return aws.Credentials{}, fmt.Errorf("%s must name a role in the recording identity's account %s, not %q", RoleEnv, account, roleARN)
		}
		out, err := client.AssumeRole(ctx, &sts.AssumeRoleInput{
			RoleArn: aws.String(roleARN), RoleSessionName: aws.String(Principal), Policy: aws.String(policy),
			DurationSeconds: aws.Int32(int32(scopedDuration / time.Second)),
		})
		if err != nil {
			return aws.Credentials{}, fmt.Errorf("assume the role %s, which %s names: %w", roleARN, RoleEnv, err)
		}
		creds = out.Credentials
		if out.AssumedRoleUser != nil {
			who = caller{arn: aws.ToString(out.AssumedRoleUser.Arn), id: aws.ToString(out.AssumedRoleUser.AssumedRoleId)}
		}
	} else {
		out, err := client.GetFederationToken(ctx, &sts.GetFederationTokenInput{
			Name: aws.String(Principal), Policy: aws.String(policy), DurationSeconds: aws.Int32(int32(scopedDuration / time.Second)),
		})
		if err != nil {
			return aws.Credentials{}, fmt.Errorf("get a federation token, which needs an IAM user's long-term credentials. "+
				"To record as a role, set %s to a role your identity can assume: %w", RoleEnv, err)
		}
		creds = out.Credentials
		if out.FederatedUser != nil {
			who = caller{arn: aws.ToString(out.FederatedUser.Arn), id: aws.ToString(out.FederatedUser.FederatedUserId)}
		}
	}
	if creds == nil {
		return aws.Credentials{}, errors.New("STS returned no credentials")
	}
	s.mu.Lock()
	if !slices.Contains(s.callers, who) {
		s.callers = append(s.callers, who)
	}
	s.mu.Unlock()
	return aws.Credentials{
		AccessKeyID: aws.ToString(creds.AccessKeyId), SecretAccessKey: aws.ToString(creds.SecretAccessKey),
		SessionToken: aws.ToString(creds.SessionToken), CanExpire: true, Expires: aws.ToTime(creds.Expiration),
		Source: "awsreplay.Scope",
	}, nil
}

// phased is the credentials of the session's clients when recording: those of the current scope, or base outside
// any.
type phased struct {
	s    *Session
	base aws.CredentialsProvider
}

func (p phased) Retrieve(ctx context.Context) (aws.Credentials, error) {
	p.s.mu.Lock()
	sc := p.s.scope
	p.s.mu.Unlock()
	if sc == nil {
		return p.base.Retrieve(ctx)
	}
	return sc.credentials.Retrieve(ctx)
}

// denialCodes are parts of AWS's codes for a denied call, such as AccessDeniedException, EC2's UnauthorizedOperation,
// SNS's AuthorizationError, and Chime's ForbiddenException and UnauthorizedClientException.
var denialCodes = []string{"AccessDenied", "Unauthorized", "Forbidden", "AuthorizationError"}

// isDenial reports whether text holds one of denialCodes.
func isDenial(text string) bool {
	return slices.ContainsFunc(denialCodes, func(code string) bool { return strings.Contains(text, code) })
}

var (
	// xmlCode finds the code of an XML error, as the query and REST XML protocols send it.
	xmlCode = regexp.MustCompile(`<Code>([^<]+)</Code>`)
)

// errorCode returns the code of an AWS error response: from X-Amzn-Errortype or X-Amzn-Query-Error, or from the
// body's __type, code, or Code of JSON or CBOR, or Code of XML. It returns "" when it finds none.
func errorCode(header http.Header, body string) string {
	if v := header.Get("X-Amzn-Errortype"); v != "" {
		code, _, _ := strings.Cut(v, ":")
		return code
	}
	if v := header.Get("X-Amzn-Query-Error"); v != "" {
		code, _, _ := strings.Cut(v, ";")
		return code
	}
	var doc map[string]any
	if json.Unmarshal([]byte(body), &doc) != nil {
		doc = nil
	}
	if v, err := cbor.Decode([]byte(body)); err == nil {
		if m, ok := v.(cbor.Map); ok {
			doc = map[string]any{}
			for key, value := range m {
				if s, ok := value.(cbor.String); ok {
					doc[key] = string(s)
				}
			}
		}
	}
	for _, key := range []string{"__type", "code", "Code"} {
		if code, ok := doc[key].(string); ok && code != "" {
			return code[strings.LastIndex(code, "#")+1:]
		}
	}
	if m := xmlCode.FindStringSubmatch(body); m != nil {
		return m[1]
	}
	return ""
}

// refused returns the error for a call made in sc that AWS denies to every federation token, whatever its policy: any
// IAM call, and any STS call but GetCallerIdentity, GetScopedCredentials, and GetDelegatedAccessToken. It returns nil
// outside a scope, or when federated is false because the scope assumes a role.
func refused(sc *scope, federated bool, service string, operation string) error {
	allowedSTS := []string{"GetCallerIdentity", "GetScopedCredentials", "GetDelegatedAccessToken"}
	if sc == nil || !federated || service != "IAM" && (service != "STS" || slices.Contains(allowedSTS, operation)) {
		return nil
	}
	return fmt.Errorf("awsreplay: AWS denies %s %s to federation tokens, so the %s of %s can't be recorded as an IAM user. "+
		"Set %s to a role to record as", service, operation, sc.op, sc.typeName, RoleEnv)
}

// denied returns the error for a response that denied a call made in sc, or nil when AWS didn't deny it. body is the
// scrubbed response body. AWS denied the call when its error code is a denial, or its message is IAM's, "not
// authorized to perform". Only when the response has no error code it can read, such as a CBOR body, does a denial
// code anywhere in the body count, so another error whose message mentions one doesn't.
func denied(sc *scope, service string, operation string, status int, header http.Header, body string) error {
	if sc == nil || status < http.StatusBadRequest {
		return nil
	}
	code := errorCode(header, body)
	text := code
	if code == "" {
		text = body
	}
	if !isDenial(text) && !strings.Contains(body, "not authorized to perform") {
		return nil
	}
	action := "the IAM action of " + service + " " + operation
	if m := deniedAction.FindStringSubmatch(body); m != nil {
		action = m[1]
	}
	if len(body) > maxDenied {
		body = body[:maxDenied] + "..."
	}
	return fmt.Errorf("AWS denied %s %s in the %s of %s, which runs with only the permissions its schema lists for %s. "+
		"Add %s to handlers.%s.permissions in the schema, then record again. AWS answered: %s",
		service, operation, sc.op, sc.typeName, sc.op, action, sc.op, body)
}

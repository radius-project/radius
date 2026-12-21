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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/encoding/cbor"
	"github.com/aws/smithy-go/middleware"
	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/stretchr/testify/require"
)

const (
	federationResponse = `<GetFederationTokenResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetFederationTokenResult>
<Credentials><AccessKeyId>ASIASCOPED</AccessKeyId><SecretAccessKey>scoped</SecretAccessKey><SessionToken>token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials>
<FederatedUser><Arn>arn:aws:sts::999988887777:federated-user/radius-recording</Arn><FederatedUserId>999988887777:radius-recording</FederatedUserId></FederatedUser>
</GetFederationTokenResult><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></GetFederationTokenResponse>`

	assumeRoleResponse = `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult>
<Credentials><AccessKeyId>ASIAROLE</AccessKeyId><SecretAccessKey>scoped</SecretAccessKey><SessionToken>token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials>
<AssumedRoleUser><Arn>arn:aws:sts::999988887777:assumed-role/recorder-role/radius-recording</Arn><AssumedRoleId>AROAROLEID:radius-recording</AssumedRoleId></AssumedRoleUser>
</AssumeRoleResult><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></AssumeRoleResponse>`

	// sesPolicyCreate is the policy of the create of AWS::SES::EmailIdentityPolicy, from its schema.
	sesPolicyCreate = `{"Statement":[{"Action":"*","Effect":"Allow","Resource":"*"},` +
		`{"Effect":"Deny","NotAction":["ses:CreateEmailIdentityPolicy","ses:GetEmailIdentityPolicies"],"Resource":"*"}],"Version":"2012-10-17"}`
)

// fakeSTS is an STS that answers GetFederationToken and AssumeRole with fixed credentials, and GetCallerIdentity with
// the recording identity. It keeps each call's action, access key, and policy. It rejects what AWS's API reference
// says STS rejects: a federation token asked for with temporary credentials, a name or session name that isn't 2 to
// 32 (or 64) of the allowed characters, a policy over 2,048 characters, and a duration outside 900 seconds to 36 hours,
// or to 1 hour for a role assumed with temporary credentials, which AWS caps as role chaining.
type fakeSTS struct {
	mu    sync.Mutex
	calls []stsCall
}

type stsCall struct{ action, key, policy string }

func (f *fakeSTS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(b))
	key, _, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential="), "/")
	f.mu.Lock()
	f.calls = append(f.calls, stsCall{action: form.Get("Action"), key: key, policy: form.Get("Policy")})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "text/xml")
	if reason := invalidSTS(form, r.Header.Get("X-Amz-Security-Token") != ""); reason != "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`<ErrorResponse><Error><Type>Sender</Type><Code>ValidationError</Code><Message>` + reason + `</Message></Error></ErrorResponse>`))
		return
	}
	switch form.Get("Action") {
	case "GetFederationToken":
		_, _ = w.Write([]byte(federationResponse))
	case "AssumeRole":
		_, _ = w.Write([]byte(assumeRoleResponse))
	default:
		_, _ = w.Write([]byte(strings.ReplaceAll(identityResponse, "123456789012", "999988887777")))
	}
}

// invalidSTS returns why STS rejects a GetFederationToken or AssumeRole request, or "" when it takes it. temporary
// is whether the request was signed with temporary credentials.
func invalidSTS(form url.Values, temporary bool) string {
	name, maxName, maxDuration := form.Get("Name"), 32, 129600
	switch form.Get("Action") {
	case "GetFederationToken":
		if temporary {
			return "GetFederationToken takes an IAM user's long-term credentials"
		}
	case "AssumeRole":
		name, maxName, maxDuration = form.Get("RoleSessionName"), 64, 43200
		if temporary {
			maxDuration = 3600
		}
	default:
		return ""
	}
	duration, err := strconv.Atoi(form.Get("DurationSeconds"))
	switch {
	case !regexp.MustCompile(`^[\w+=,.@-]{2,` + strconv.Itoa(maxName) + `}$`).MatchString(name):
		return "invalid name " + name
	case len(form.Get("Policy")) > 2048:
		return "the policy is over 2048 characters"
	case err != nil || duration < 900 || duration > maxDuration:
		return "invalid DurationSeconds " + form.Get("DurationSeconds")
	}
	return ""
}

// keys returns the access key of each call of action.
func (f *fakeSTS) keys(action string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for _, c := range f.calls {
		if c.action == action {
			keys = append(keys, c.key)
		}
	}
	return keys
}

// scopedSession returns a recording session whose STS calls, and the calls of the config it returns, go to fake.
func scopedSession(t *testing.T, fake *fakeSTS, roleARN string, sessionToken string) (*Session, aws.Config) {
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	base := aws.Config{
		Region:       Region,
		Credentials:  credentials.NewStaticCredentialsProvider("AKIABASE", "secret", sessionToken),
		BaseEndpoint: aws.String(server.URL),
	}
	s := &Session{
		t: t, file: filepath.Join(t.TempDir(), "cassette.json"), recording: true,
		identity: &sts.GetCallerIdentityOutput{Account: aws.String("999988887777"), Arn: aws.String("arn:aws:iam::999988887777:user/me"), UserId: aws.String("AIDAME")},
		cassette: Cassette{Source: SourceRecorded, Inputs: map[string]string{}},
		sts:      sts.NewFromConfig(base), roleARN: roleARN,
	}
	cfg := base.Copy()
	cfg.Credentials = phased{s: s, base: base.Credentials}
	cfg.HTTPClient = &http.Client{Transport: recorder{s: s, next: http.DefaultTransport}}
	return s, cfg
}

// Test_Scope checks that only the calls in a scope use credentials limited to the schema's permissions for the phase,
// that each phase's credentials are got once, and that the cassette never holds the scoped identity.
func Test_Scope(t *testing.T) {
	fake := &fakeSTS{}
	s, cfg := scopedSession(t, fake, "", "")
	client := sts.NewFromConfig(cfg)
	call := func() {
		_, err := client.GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
		require.NoError(t, err)
	}

	call()
	end := s.Scope("AWS::SES::EmailIdentityPolicy", "create")
	call()
	call()
	end()
	call()
	end = s.Scope("AWS::SES::EmailIdentityPolicy", "create")
	call()
	end()

	require.Equal(t, []string{"AKIABASE", "ASIASCOPED", "ASIASCOPED", "AKIABASE", "ASIASCOPED"}, fake.keys("GetCallerIdentity"))
	require.Equal(t, []string{"AKIABASE"}, fake.keys("GetFederationToken"), "the recording identity gets a phase's credentials once")
	require.Equal(t, sesPolicyCreate, fake.calls[1].policy)
	require.Len(t, s.cassette.Interactions, 5, "the cassette holds the handler's calls, not the session's STS calls")

	require.NoError(t, s.save())
	b, err := os.ReadFile(s.file)
	require.NoError(t, err)
	require.NotContains(t, string(b), "999988887777")
	require.NotContains(t, string(b), "AKIA")
	require.NotContains(t, string(b), "ASIA")
}

// Test_Scope_Role checks that a scope assumes the role RoleEnv names with the phase's policy, including from role
// credentials, which AWS limits to a 1-hour chained session, and that the cassette never holds the role's name or ID.
func Test_Scope_Role(t *testing.T) {
	fake := &fakeSTS{}
	s, cfg := scopedSession(t, fake, "arn:aws:iam::999988887777:role/recorder-role", "temporary")
	end := s.Scope("AWS::SES::EmailIdentityPolicy", "create")
	_, err := sts.NewFromConfig(cfg).GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
	require.NoError(t, err)
	end()

	require.Equal(t, []string{"ASIAROLE"}, fake.keys("GetCallerIdentity"))
	require.Equal(t, []string{"AKIABASE"}, fake.keys("AssumeRole"))
	require.Equal(t, sesPolicyCreate, fake.calls[0].policy)
	require.Empty(t, fake.keys("GetFederationToken"))

	got := replaceNames("arn:aws:sts::123456789012:assumed-role/recorder-role/radius-recording AROAROLEID:radius-recording AROAROLEID", s.identityReplacements())
	require.Equal(t, "arn:aws:sts::123456789012:assumed-role/radius-recording/radius-recording AIDAREPLAY AIDAREPLAY", got)
}

// Test_ScopedCredentials_OtherAccount checks that a role in another account than the recording identity's is refused
// before it is assumed, because setup, cleanup, and scrubbing use the recording identity's account.
func Test_ScopedCredentials_OtherAccount(t *testing.T) {
	fake := &fakeSTS{}
	for _, role := range []string{"arn:aws:iam::111122223333:role/recorder-role", "not-an-arn"} {
		s, _ := scopedSession(t, fake, role, "")
		_, err := s.scopedCredentials(t.Context(), sesPolicyCreate)
		require.ErrorContains(t, err, "must name a role in the recording identity's account 999988887777")
	}
	require.Empty(t, fake.calls)
}

// Test_ScopedCredentials_Fails checks that a phase's credentials fail with STS's reason, and say how to record as a
// role when a federation token is refused.
func Test_ScopedCredentials_Fails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>no</Message></Error></ErrorResponse>`))
	}))
	defer server.Close()
	client := sts.NewFromConfig(aws.Config{Region: Region, Credentials: credentials.NewStaticCredentialsProvider("AKIA", "s", ""), BaseEndpoint: aws.String(server.URL)})

	identity := &sts.GetCallerIdentityOutput{Account: aws.String("999988887777")}
	_, err := (&Session{t: t, sts: client, identity: identity}).scopedCredentials(t.Context(), sesPolicyCreate)
	require.ErrorContains(t, err, "To record as a role, set RADIUS_REC_ROLE_ARN")
	require.ErrorContains(t, err, "AccessDenied")

	_, err = (&Session{t: t, sts: client, identity: identity, roleARN: "arn:aws:iam::999988887777:role/r"}).scopedCredentials(t.Context(), sesPolicyCreate)
	require.ErrorContains(t, err, "assume the role arn:aws:iam::999988887777:role/r")
}

// Test_Scope_Unused checks that a scope changes nothing when replaying, or when recording a test that never called
// Config, whose handler doesn't call AWS through the session.
func Test_Scope_Unused(t *testing.T) {
	for _, s := range []*Session{{t: t}, {t: t, recording: true}} {
		end := s.Scope("AWS::Radius::Missing", "create")
		require.Nil(t, s.scope)
		end()
		require.Empty(t, s.scopes)
	}
}

func Test_PolicyOf(t *testing.T) {
	policy, err := policyOf("aws::ses::emailidentitypolicy", "create")
	require.NoError(t, err)
	require.Equal(t, sesPolicyCreate, policy, "the type's name is matched without case, and actions are sorted")
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(policy), &doc))

	policy, err = policyOf("AWS::SES::EmailIdentityPolicy", "list")
	require.NoError(t, err)
	require.Equal(t, `{"Statement":[{"Action":"*","Effect":"Deny","Resource":"*"}],"Version":"2012-10-17"}`, policy, "no permissions allow nothing")

	_, err = policyOf("AWS::Radius::Missing", "create")
	require.ErrorContains(t, err, "no schema for AWS::Radius::Missing")
}

// Test_PolicyOf_FitsEveryType checks that the policy of every phase of every type in pkg/aws/schemas fits AWS's limit,
// so a type whose permissions don't fit fails here, not in a recording.
func Test_PolicyOf_FitsEveryType(t *testing.T) {
	catalog, err := schemas.Load()
	require.NoError(t, err)
	checked := 0
	for _, all := range []map[string]string{catalog.Native, catalog.HandWritten} {
		for typeName := range all {
			for _, op := range []string{"create", "read", "update", "delete", "list"} {
				policy, err := policyOf(typeName, op)
				require.NoError(t, err)
				require.LessOrEqual(t, len(policy), maxPolicy, "%s %s", typeName, op)
				checked++
			}
		}
	}
	require.Greater(t, checked, 100)
}

// Test_PolicyOf_TooLarge checks that a policy over AWS's limit fails with the type and phase, before any STS call.
func Test_PolicyOf_TooLarge(t *testing.T) {
	actions := make([]string, 0, 200)
	for i := range 200 {
		actions = append(actions, fmt.Sprintf("test:Action%03d", i))
	}
	_, err := policyFor("AWS::Test::Big", "create", actions)
	require.ErrorContains(t, err, "the policy of the create of AWS::Test::Big has ")
	require.ErrorContains(t, err, "at most 2048")
}

func Test_Refused(t *testing.T) {
	sc := &scope{typeName: "AWS::IAM::UserPolicy", op: "create"}
	require.ErrorContains(t, refused(sc, true, "IAM", "PutUserPolicy"), "Set RADIUS_REC_ROLE_ARN")
	require.Error(t, refused(sc, true, "STS", "AssumeRole"))
	for _, op := range []string{"GetCallerIdentity", "GetScopedCredentials", "GetDelegatedAccessToken"} {
		require.NoError(t, refused(sc, true, "STS", op), "AWS lets a federation token call %s", op)
	}
	require.NoError(t, refused(sc, true, "SESv2", "CreateEmailIdentityPolicy"))
	require.NoError(t, refused(sc, false, "IAM", "PutUserPolicy"), "a role can call IAM")
	require.NoError(t, refused(nil, true, "IAM", "PutUserPolicy"), "setup outside a scope can call IAM")
}

func Test_Denied(t *testing.T) {
	sc := &scope{typeName: "AWS::SES::EmailIdentityPolicy", op: "update"}
	jsonDenied := http.Header{"X-Amzn-Errortype": {"AccessDeniedException"}}
	tests := []struct {
		name   string
		sc     *scope
		status int
		header http.Header
		body   string
		want   string
	}{
		{"names the action AWS names", sc, 403, jsonDenied,
			`{"message":"User: arn:aws:sts::123456789012:federated-user/radius-recording is not authorized to perform: ses:UpdateEmailIdentityPolicy on resource: x because no session policy allows the ses:UpdateEmailIdentityPolicy action"}`,
			"Add ses:UpdateEmailIdentityPolicy to handlers.update.permissions"},
		{"names the call when AWS names no action", sc, 400, nil,
			`<ErrorResponse><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error></ErrorResponse>`,
			"Add the IAM action of SESv2 UpdateEmailIdentityPolicy to handlers.update.permissions"},
		{"EC2's error", sc, 403, nil, `<Response><Errors><Error><Code>UnauthorizedOperation</Code></Error></Errors></Response>`, "in the update of AWS::SES::EmailIdentityPolicy"},
		{"Chime's forbidden", sc, 403, http.Header{"X-Amzn-Errortype": {"ForbiddenException"}}, `{"Message":"denied"}`, "Add the IAM action of SESv2"},
		{"Chime's unauthorized client", sc, 401, http.Header{"X-Amzn-Errortype": {"UnauthorizedClientException"}}, `{"Message":"denied"}`, "Add the IAM action of SESv2"},
		{"another error", sc, 404, nil, `{"__type":"NotFoundException"}`, ""},
		{"another error whose message mentions a denial", sc, 400, http.Header{"X-Amzn-Errortype": {"ValidationException:http://internal.amazon.com/coral/"}},
			`{"message":"The Unauthorized and Forbidden tags are reserved"}`, ""},
		{"a query error whose message mentions a denial", sc, 400, nil,
			`<ErrorResponse><Error><Type>Sender</Type><Code>InvalidParameterValue</Code><Message>AccessDenied is not a valid name</Message></Error></ErrorResponse>`, ""},
		{"a JSON code with a namespace", sc, 400, nil, `{"__type":"com.amazonaws.kms#AccessDeniedException","message":"no"}`, "Add the IAM action of SESv2"},
		{"the query error header", sc, 403, http.Header{"X-Amzn-Query-Error": {"AccessDenied;Sender"}}, `{}`, "Add the IAM action of SESv2"},
		{"IAM's message on another code", sc, 400, http.Header{"X-Amzn-Errortype": {"ClientException"}},
			`{"message":"User is not authorized to perform: iam:PassRole on resource: r"}`, "Add iam:PassRole"},
		{"a body with no code it can read", sc, 403, nil, "\xff AccessDeniedException", "Add the IAM action of SESv2"},
		{"a CBOR denial", sc, 400, nil,
			string(cbor.Encode(cbor.Map{"__type": cbor.String("com.amazonaws.cloudwatch#AccessDeniedException"), "message": cbor.String("no")})), "Add the IAM action of SESv2"},
		{"a CBOR error whose message mentions a denial", sc, 400, nil,
			string(cbor.Encode(cbor.Map{"__type": cbor.String("InvalidParameterValueException"), "message": cbor.String("RuleName 'AccessDenied!' does not match the pattern")})), ""},
		{"an expired token", sc, 403, nil, `<Error><Code>ExpiredToken</Code></Error>`, ""},
		{"a success that mentions it", sc, 200, nil, `{"Name":"AccessDenied"}`, ""},
		{"outside a scope", nil, 403, jsonDenied, `{}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := denied(tt.sc, "SESv2", "UpdateEmailIdentityPolicy", tt.status, tt.header, tt.body)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}

	long := strings.Repeat("x", 2*maxDenied) + " not authorized to perform: ses:GetEmailIdentityPolicies"
	err := denied(sc, "SESv2", "GetEmailIdentityPolicies", 403, nil, long)
	require.ErrorContains(t, err, "Add ses:GetEmailIdentityPolicies", "the action is found before AWS's answer is shortened")
	require.Less(t, len(err.Error()), 2*maxDenied)
}

// errorsTB is a testing.TB that keeps the errors a test reports instead of failing it.
type errorsTB struct {
	testing.TB
	mu     sync.Mutex
	errors []string
}

func (e *errorsTB) Error(args ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.errors = append(e.errors, fmt.Sprint(args...))
}

func (e *errorsTB) Errorf(format string, args ...any) { e.Error(fmt.Sprintf(format, args...)) }

// countingTransport counts the requests it sends to next.
type countingTransport struct {
	calls *atomic.Int32
	next  http.RoundTripper
}

func (c countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return c.next.RoundTrip(r)
}

// Test_Refused_AnsweredOnce checks that an IAM call a federation token can't make, sent through the SDK's standard
// retryer, is answered with AWS's 403 once: the SDK doesn't retry it, the test reports the refusal once, and the
// handler sees a call AWS denied, not one whose send failed and may have reached AWS.
func Test_Refused_AnsweredOnce(t *testing.T) {
	tb := &errorsTB{TB: t}
	s := &Session{t: tb, recording: true, scope: &scope{typeName: "AWS::IAM::UserPolicy", op: "create"}}
	var calls atomic.Int32
	cfg := aws.Config{
		Region:      Region,
		Credentials: credentials.NewStaticCredentialsProvider("AKIA", "s", ""),
		HTTPClient:  &http.Client{Transport: countingTransport{calls: &calls, next: recorder{s: s, next: http.DefaultTransport}}},
		APIOptions:  []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			})
		},
	}
	_, err := iam.NewFromConfig(cfg).GetUser(t.Context(), &iam.GetUserInput{})

	require.Equal(t, int32(1), calls.Load(), "the SDK doesn't retry the refusal")
	require.Len(t, tb.errors, 1)
	require.Contains(t, tb.errors[0], "AWS denies IAM GetUser to federation tokens")
	var apiErr smithy.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, "AccessDenied", apiErr.ErrorCode())
	require.False(t, awsapi.Retried(err))
	require.Empty(t, s.cassette.Interactions, "a refused call never reaches AWS or the cassette")
}

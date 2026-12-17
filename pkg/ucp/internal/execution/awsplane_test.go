/*
Copyright 2026 The Radius Authors.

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

package execution

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	awsPathBase   = "/apis/api.ucp.dev/v1alpha3"
	awsScope      = "/planes/aws/aws/accounts/123456789012/regions/us-east-1"
	awsCollection = awsScope + "/providers/AWS.S3/Bucket"
	awsBucket     = awsCollection + "/b1"
	awsOther      = awsCollection + "/b2"
)

var awsBucketID = strings.ToLower(awsBucket)

// awsRecord creates an active record, submitted by the fixture's component,
// that plans actions on targets as requests.
func awsRecord(t *testing.T, f *authorityFixture, r *Runtime, actions []string, targets ...string) *model.Record {
	t.Helper()
	return awsRecordPlanning(t, f, r, func(model.ActionTarget) bool { return true }, actions, targets...)
}

// awsRecordPlanning creates a record that approves actions on targets, and
// plans as requests (routes) the pairs routed reports.
func awsRecordPlanning(t *testing.T, f *authorityFixture, r *Runtime, routed func(model.ActionTarget) bool, actions []string, targets ...string) *model.Record {
	t.Helper()
	base := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
	approval := base.Approval
	approval.Actions, approval.Targets, approval.Bounds, approval.Routes = actions, targets, nil, nil
	approval.Bodies = nil
	for _, target := range targets {
		for _, action := range actions {
			approval.Bounds = append(approval.Bounds, model.ActionTarget{Action: action, Target: target})
			if strings.HasSuffix(action, "/write") {
				approval.Bodies = append(approval.Bodies, approvedBody(t, http.MethodPut, target, "{}"))
			}
		}
	}
	for _, bound := range approval.Bounds {
		if routed(bound) {
			approval.Routes = append(approval.Routes, bound)
		}
	}
	record, _, err := f.store.CreateRecord(t.Context(), approval, f.now.Add(time.Hour))
	require.NoError(t, err)
	f.evaluations = 0
	return record
}

// awsRequest returns a request whose ARM request context, which the server
// sets on every request, names the resource of path.
func awsRequest(ctx context.Context, method, path, recordID string) *http.Request {
	req := httptest.NewRequest(method, awsPathBase+path, nil)
	if method == http.MethodPut {
		req = httptest.NewRequest(method, awsPathBase+path, strings.NewReader("{}"))
	}
	id, _ := resources.Parse(strings.TrimPrefix(req.URL.Path, awsPathBase))
	req = req.WithContext(v1.WithARMRequestContext(ctx, &v1.ARMRequestContext{ResourceID: id}))
	if recordID != "" {
		req.Header.Set(RecordHeader, recordID)
	}
	return req
}

func requireResponse(t *testing.T, response rest.Response, status int, code string) {
	t.Helper()
	require.NotNil(t, response)
	rec := httptest.NewRecorder()
	require.NoError(t, response.Apply(t.Context(), rec, httptest.NewRequest(http.MethodGet, "/", nil)))
	requireHTTPCode(t, rec, status, code)
}

// withStrayAttempt adds a proof-bearing attempt header, under both its
// canonical and a raw lowercase key, to an AWS-plane request. The AWS plane
// never treats it as authority and never forwards it.
func withStrayAttempt(t *testing.T, req *http.Request) *http.Request {
	t.Helper()
	value, err := model.FormatAttemptHeader(model.Attempt{ID: uuid.NewString(), Generation: 1, Proof: strings.Repeat("A", 43)})
	require.NoError(t, err)
	req.Header.Set(AttemptHeader, value)
	req.Header["x-radius-execution-attempt"] = []string{value}
	return req
}

func requireNoAttempt(t *testing.T, h http.Header) {
	t.Helper()
	for name := range h {
		require.False(t, strings.EqualFold(name, AttemptHeader), "attempt header %q is forwarded", name)
	}
}

func TestCheckRecordID(t *testing.T) {
	const canonical = "12345678-9abc-4def-8123-456789abcdef"
	require.NoError(t, checkRecordID(canonical, http.MethodPut, awsBucket))
	for _, id := range []string{
		"urn:uuid:" + canonical,
		"{" + canonical + "}",
		strings.ReplaceAll(canonical, "-", ""),
		strings.ToUpper(canonical),
		canonical + "\n",
	} {
		t.Run(id, func(t *testing.T) {
			requireWorkDenied(t, checkRecordID(id, http.MethodPut, awsBucket), v1.CodeExecutionRecordNotActive)
		})
	}
}

func TestBindAWSPlaneRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		path   string
		action string
	}{
		{name: "put", method: http.MethodPut, path: awsBucket, action: "aws.s3/bucket/write"},
		{name: "delete", method: http.MethodDelete, path: awsBucket, action: "aws.s3/bucket/delete"},
		{name: "get", method: http.MethodGet, path: awsBucket, action: "aws.s3/bucket/read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := enforcedRuntime(t)
			record := awsRecord(t, f, r, []string{"aws.s3/bucket/write", "aws.s3/bucket/delete", "aws.s3/bucket/read"}, awsBucketID)
			req := withStrayAttempt(t, awsRequest(componentContext(t.Context(), "bicep-de"), tc.method, tc.path, record.ID))
			bound, response := r.BindAWSPlaneRequest(req, awsPathBase)
			require.Nil(t, response)
			require.Empty(t, bound.Header.Values(RecordHeader))
			requireNoAttempt(t, bound.Header)
			work, ok := BoundAWSPlaneWork(bound.Context())
			require.True(t, ok)
			require.Equal(t, AWSPlaneWork{RecordID: record.ID, ResourceID: awsBucketID, Action: tc.action}, work)
			adapted, ok := AWSPlaneBinding{}.BoundAWSPlaneWork(bound.Context())
			require.True(t, ok)
			require.Equal(t, work, adapted)
			require.Equal(t, 1, f.evaluations, "the recorded user is checked once")
			require.Equal(t, "System.AWS/credentials/use/action", f.policyChecks[0].Permission)
		})
	}
}

// TestBindAWSPlaneIssuedRecord binds AWS-plane requests and work to a record
// that Authority.Issue planned, rather than one the test constructs.
func TestBindAWSPlaneIssuedRecord(t *testing.T) {
	const approved = `{"properties":{"grantee":"approved"}}`
	issue := func(t *testing.T) (*authorityFixture, *Runtime, *model.Record) {
		t.Helper()
		f, r := enforcedRuntime(t)
		r.options.Environments = &fakeEnvironments{scope: CloudScope{AWS: awsScope}}
		f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: awsBucket}, Route{Method: http.MethodDelete, Path: awsBucket})
		f.plan.Bodies = append(f.plan.Bodies, approvedBody(t, http.MethodPut, awsBucketID, approved))
		record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
		for _, action := range []string{"aws.s3/bucket/write", "aws.s3/bucket/delete"} {
			pair := model.ActionTarget{Action: action, Target: awsBucketID}
			require.Contains(t, record.Approval.Routes, pair)
			require.Contains(t, record.Approval.Bounds, pair)
		}
		return f, r, record
	}
	bind := func(t *testing.T, r *Runtime, method, path, recordID, body string) (*http.Request, rest.Response) {
		req := awsRequest(componentContext(t.Context(), "bicep-de"), method, path, recordID)
		if body != "" {
			req.Body = io.NopCloser(strings.NewReader(body))
		}
		return r.BindAWSPlaneRequest(req, awsPathBase)
	}

	for _, tc := range []struct {
		method, action, body string
	}{
		{method: http.MethodPut, action: "aws.s3/bucket/write", body: approved},
		{method: http.MethodDelete, action: "aws.s3/bucket/delete"},
	} {
		t.Run("binds "+tc.method, func(t *testing.T) {
			_, r, record := issue(t)
			bound, response := bind(t, r, tc.method, awsBucket, record.ID, tc.body)
			require.Nil(t, response)
			want := AWSPlaneWork{RecordID: record.ID, ResourceID: awsBucketID, Action: tc.action}
			work, ok := BoundAWSPlaneWork(bound.Context())
			require.True(t, ok)
			require.Equal(t, want, work)
			ctx, err := r.BindAWSPlaneWork(t.Context(), want)
			require.NoError(t, err)
			work, ok = BoundAWSPlaneWork(ctx)
			require.True(t, ok)
			require.Equal(t, want, work)
		})
	}

	for _, tc := range []struct {
		name, method, path, body string
	}{
		{name: "changed body", method: http.MethodPut, path: awsBucket, body: `{"properties":{"grantee":"attacker"}}`},
		{name: "unplanned verb", method: http.MethodGet, path: awsBucket},
		{name: "other resource", method: http.MethodPut, path: awsOther, body: approved},
	} {
		t.Run("denies "+tc.name, func(t *testing.T) {
			_, r, record := issue(t)
			bound, response := bind(t, r, tc.method, tc.path, record.ID, tc.body)
			require.Nil(t, bound)
			requireResponse(t, response, http.StatusForbidden, v1.CodeGrantScopeExceeded)
		})
	}

	t.Run("denies unplanned work", func(t *testing.T) {
		_, r, record := issue(t)
		_, err := r.BindAWSPlaneWork(t.Context(), AWSPlaneWork{RecordID: record.ID, ResourceID: strings.ToLower(awsOther), Action: "aws.s3/bucket/write"})
		requireWorkDenied(t, err, v1.CodeGrantScopeExceeded)
	})
}

// requireWorkDenied requires a BindAWSPlaneWork error to be a denial, not an
// outage, with code.
func requireWorkDenied(t *testing.T, err error, code string) {
	t.Helper()
	require.Error(t, err)
	details, retry := AWSPlaneFailure(t.Context(), err, AWSPlaneWork{})
	require.False(t, retry, "a denial is not retried")
	require.Equal(t, code, details.Code)
}

func TestBindAWSPlaneRequestDenied(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		path   string
		ctx    func(context.Context) context.Context
		record func(*testing.T, *authorityFixture, *model.Record) string
		header func(*http.Request)
		setup  func(*authorityFixture)
		status int
		code   string
	}{
		{name: "other resource", method: http.MethodPut, path: awsOther, status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded},
		{name: "list", method: http.MethodGet, path: awsCollection, status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded},
		{name: "other post", method: http.MethodPost, path: awsBucket, status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded},
		// The router splits an escaped path where the binder does not, so it could dispatch to another handler.
		{name: "escaped path", method: http.MethodPut, path: awsCollection + "%2Fb1", status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded},
		{name: "unverified caller", method: http.MethodPut, path: awsBucket, ctx: func(ctx context.Context) context.Context { return ctx },
			status: http.StatusUnauthorized, code: v1.CodeInvalidAuthenticationInfo},
		{name: "other caller", method: http.MethodPut, path: awsBucket,
			ctx:    func(ctx context.Context) context.Context { return componentContext(ctx, "dynamic-rp") },
			status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
		{name: "uppercase record ID", method: http.MethodPut, path: awsBucket,
			record: func(_ *testing.T, _ *authorityFixture, r *model.Record) string { return strings.ToUpper(r.ID) },
			status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		// The callback path rejects a request naming more than one record alike.
		{name: "two records", method: http.MethodPut, path: awsBucket,
			header: func(req *http.Request) { req.Header.Add(RecordHeader, "00000000-0000-4000-8000-000000000000") },
			status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		{name: "unknown record", method: http.MethodPut, path: awsBucket,
			record: func(*testing.T, *authorityFixture, *model.Record) string {
				return "00000000-0000-4000-8000-000000000000"
			},
			status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		{name: "ended record", method: http.MethodPut, path: awsBucket,
			record: func(t *testing.T, f *authorityFixture, r *model.Record) string {
				_, etag, err := f.store.GetRecord(t.Context(), r.ID)
				require.NoError(t, err)
				_, err = f.store.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
				require.NoError(t, err)
				return r.ID
			},
			status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		{name: "user denied", method: http.MethodPut, path: awsBucket, setup: func(f *authorityFixture) { f.denied = true },
			status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
		{name: "policy unavailable", method: http.MethodPut, path: awsBucket, setup: func(f *authorityFixture) { f.policyErr = errors.New("down") },
			status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := enforcedRuntime(t)
			record := awsRecord(t, f, r, []string{"aws.s3/bucket/write"}, awsBucketID)
			recordID := record.ID
			if tc.record != nil {
				recordID = tc.record(t, f, record)
			}
			if tc.setup != nil {
				tc.setup(f)
			}
			ctx := componentContext(t.Context(), "bicep-de")
			if tc.ctx != nil {
				ctx = tc.ctx(t.Context())
			}
			req := awsRequest(ctx, tc.method, tc.path, recordID)
			if tc.header != nil {
				tc.header(req)
			}
			bound, response := r.BindAWSPlaneRequest(req, awsPathBase)
			require.Nil(t, bound)
			requireResponse(t, response, tc.status, tc.code)
		})
	}
}

func TestBindAWSPlaneRequestBody(t *testing.T) {
	for _, tc := range []struct {
		name, approved, sent string
		unpinned             bool
		slotted              bool
		pass                 bool
	}{
		{name: "canonical equivalent", approved: `{"a":1,"b":2}`, sent: "{ \"b\": 2, \"a\": 1 }", pass: true},
		{name: "secure value follows masked pin", approved: `{"properties":{"password":{"$secure":true},"grantee":"approved"}}`, sent: `{"properties":{"password":"secret","grantee":"approved"}}`, pass: true},
		{name: "changed grantee", approved: `{"properties":{"grantee":"approved"}}`, sent: `{"properties":{"grantee":"attacker"}}`},
		{name: "missing pin", approved: "{}", sent: "{}", unpinned: true},
		{name: "duplicate key", approved: `{"grantee":"approved"}`, sent: `{"grantee":"approved","grantee":"attacker"}`},
		// UCP records no output evidence on the AWS plane, so a slotted body
		// never matches there.
		{name: "runtime slot", approved: `{"properties":{"grantee":{"$runtime":true}}}`, sent: `{"properties":{"grantee":"approved"}}`, slotted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := enforcedRuntime(t)
			record := awsRecord(t, f, r, []string{"aws.s3/bucket/write"}, awsBucketID)
			record.Approval.Bodies = nil
			switch {
			case tc.slotted:
				digest, _, runtime, err := preflight.PinSlotBody([]byte(tc.approved))
				require.NoError(t, err)
				require.Equal(t, []string{"/properties/grantee"}, runtime)
				record.Approval.Bodies = []model.ApprovedBody{{Method: http.MethodPut, Target: awsBucketID, Digest: digest,
					Slots: []model.BodySlot{{Path: "/properties/grantee", Source: awsBucketID, Output: "/properties/grantee"}}}}
			case !tc.unpinned:
				record.Approval.Bodies = []model.ApprovedBody{approvedBody(t, http.MethodPut, awsBucketID, tc.approved)}
			}
			key, err := model.RecordKey(record.ID)
			require.NoError(t, err)
			obj, err := f.store.db.Get(t.Context(), key)
			require.NoError(t, err)
			obj.Data = record
			require.NoError(t, f.store.db.Save(t.Context(), obj))
			req := awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, awsBucket, record.ID)
			req.Body = io.NopCloser(strings.NewReader(tc.sent))
			bound, response := r.BindAWSPlaneRequest(req, awsPathBase)
			if tc.pass {
				require.Nil(t, response)
				body, err := io.ReadAll(bound.Body)
				require.NoError(t, err)
				require.Equal(t, tc.sent, string(body), "the AWS controller must receive the original body")
			} else {
				require.Nil(t, bound)
				requireResponse(t, response, http.StatusForbidden, v1.CodeGrantScopeExceeded)
			}
		})
	}
}

func TestBindAWSPlaneRequestEngineRequiresRecord(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, method := range []string{http.MethodDelete, http.MethodGet} {
			for _, caller := range []string{"engine", "other namespace", "unverified"} {
				t.Run(string(mode)+"/"+method+"/"+caller, func(t *testing.T) {
					ctx := t.Context()
					switch caller {
					case "engine":
						ctx = authz.WithIdentity(ctx, authz.Identity{Component: "bicep-de", Namespace: "custom-system"})
					case "other namespace":
						ctx = componentContext(ctx, "bicep-de")
					}
					var logs []string
					ctx = logr.NewContext(ctx, funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{}))
					r := NewRuntime(RuntimeOptions{ComponentMode: mode, Submitter: "bicep-de.custom-system.svc"})
					req := awsRequest(ctx, method, awsBucket, "")
					// A spoofed caller header is never engine identity.
					req.Header.Set("X-Radius-Caller", "bicep-de.custom-system.svc")
					bound, response := r.BindAWSPlaneRequest(req, awsPathBase)
					denial := caller == "engine" && method == http.MethodDelete
					if denial && mode == authz.ModeEnforce {
						require.Nil(t, bound)
						requireResponse(t, response, http.StatusForbidden, v1.CodeExecutionRecordNotActive)
					} else {
						require.Nil(t, response)
						require.Same(t, req, bound)
						_, ok := BoundAWSPlaneWork(bound.Context())
						require.False(t, ok)
					}
					require.Equal(t, denial && mode == authz.ModeDryRun, strings.Contains(strings.Join(logs, "\n"), `"authzWouldDeny":true`))
				})
			}
		}
	}
	t.Run("empty anchor denied", func(t *testing.T) {
		_, r := enforcedRuntime(t)
		req := awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, awsBucket, "")
		req.Header[RecordHeader] = []string{""}
		_, response := r.BindAWSPlaneRequest(req, awsPathBase)
		requireResponse(t, response, http.StatusForbidden, v1.CodeExecutionRecordNotActive)
		require.Empty(t, req.Header.Values(RecordHeader))
	})
	t.Run("malformed path cannot bypass", func(t *testing.T) {
		r := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Submitter: "bicep-de.radius-system.svc"})
		_, response := r.BindAWSPlaneRequest(awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, awsCollection+"%2Fb1", ""), awsPathBase)
		requireResponse(t, response, http.StatusForbidden, v1.CodeExecutionRecordNotActive)
	})
}

func TestBindAWSPlaneWork(t *testing.T) {
	f, r := enforcedRuntime(t)
	record := awsRecord(t, f, r, []string{"aws.s3/bucket/write", "aws.s3/bucket/delete"}, awsBucketID)
	work := AWSPlaneWork{RecordID: record.ID, ResourceID: awsBucketID, Action: "aws.s3/bucket/write"}

	for _, action := range []string{"aws.s3/bucket/write", "aws.s3/bucket/delete"} {
		work := AWSPlaneWork{RecordID: record.ID, ResourceID: awsBucketID, Action: action}
		ctx, err := r.BindAWSPlaneWork(t.Context(), work)
		require.NoError(t, err)
		got, ok := BoundAWSPlaneWork(ctx)
		require.True(t, ok)
		require.Equal(t, work, got)
	}
	require.Zero(t, f.evaluations, "a worker continues approved work and does not re-check the user")

	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		ctx, err := NewRuntime(RuntimeOptions{ComponentMode: mode}).BindAWSPlaneWork(t.Context(), work)
		require.NoError(t, err)
		_, ok := BoundAWSPlaneWork(ctx)
		require.False(t, ok)
	}

	for name, denied := range map[string]AWSPlaneWork{
		"other resource":   {RecordID: record.ID, ResourceID: strings.ToLower(awsOther), Action: "aws.s3/bucket/write"},
		"read":             {RecordID: record.ID, ResourceID: awsBucketID, Action: "aws.s3/bucket/read"},
		"other type":       {RecordID: record.ID, ResourceID: awsBucketID, Action: "aws.sqs/queue/write"},
		"long s action":    {RecordID: record.ID, ResourceID: awsBucketID, Action: "aw\u017f.s3/bucket/write"},
		"not lowercase":    {RecordID: record.ID, ResourceID: awsBucket, Action: "aws.s3/bucket/write"},
		"not aws":          {RecordID: record.ID, ResourceID: strings.ToLower(authorityTarget), Action: "applications.core/containers/write"},
		"malformed":        {RecordID: record.ID, ResourceID: "bucket", Action: "aws.s3/bucket/write"},
		"unknown record":   {RecordID: "00000000-0000-4000-8000-000000000000", ResourceID: awsBucketID, Action: "aws.s3/bucket/write"},
		"malformed record": {RecordID: "record", ResourceID: awsBucketID, Action: "aws.s3/bucket/write"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, err := r.BindAWSPlaneWork(t.Context(), denied)
			require.Error(t, err)
			require.Nil(t, ctx)
			details, retry := AWSPlaneFailure(t.Context(), err, denied)
			require.False(t, retry, "a denial is not retried")
			require.Equal(t, http.StatusForbidden, authz.StatusForCode(details.Code))
		})
	}

	_, etag, err := f.store.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	_, err = f.store.EndRecord(t.Context(), record.ID, etag, model.RecordRevoked)
	require.NoError(t, err)
	_, err = r.BindAWSPlaneWork(t.Context(), work)
	requireWorkDenied(t, err, v1.CodeExecutionRecordNotActive)
}

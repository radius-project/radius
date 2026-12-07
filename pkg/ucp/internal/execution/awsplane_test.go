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
	"cmp"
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
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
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
	value, err := FormatAttemptHeader(model.Attempt{ID: uuid.NewString(), Generation: 1, Proof: strings.Repeat("A", 43)})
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

// A read by AWS identifier, the resource ID header, is never bound, even when
// the record approves reading the alias of the same name: the alias may manage
// another AWS resource, and the identifier's case, which AWS may keep, is
// lost. A header that is not one ID in the collection is malformed; "K"
// (U+212A) lowercases to "k", while "ſ" (U+017F) only case-folds to "s".
func TestBindAWSPlaneRequestReadByIdentifierHeader(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		status       int
		code         string
	}{
		{"alias", awsBucket, http.StatusForbidden, v1.CodeGrantScopeExceeded},
		{"empty", "", http.StatusForbidden, v1.CodeGrantScopeExceeded},
		{"Kelvin type", strings.Replace(awsBucket, "Bucket", "Buc\u212aet", 1), http.StatusForbidden, v1.CodeGrantScopeExceeded},
		{"long s scope", strings.Replace(awsBucket, "/aws/accounts", "/aw\u017f/accounts", 1), http.StatusBadRequest, v1.CodeInvalid},
		{"long s type", strings.Replace(awsBucket, "AWS.S3", "AWS.\u017f3", 1), http.StatusBadRequest, v1.CodeInvalid},
		{"malformed", "not-an-id", http.StatusBadRequest, v1.CodeInvalid},
		{"other type", awsScope + "/providers/AWS.SQS/Queue/b1", http.StatusBadRequest, v1.CodeInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := enforcedRuntime(t)
			record := awsRecord(t, f, r, []string{"aws.s3/bucket/read"}, awsBucketID, strings.ToLower(awsCollection))
			req := awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPost, awsCollection+"/:get", record.ID)
			req.Header.Set(sdkclients.AWSResourceIDHeader, tc.header)
			bound, response := r.BindAWSPlaneRequest(req, awsPathBase)
			require.Nil(t, bound)
			requireResponse(t, response, tc.status, tc.code)
			require.Zero(t, f.evaluations, "no record is checked")
		})
	}
}

// A Bicep existing read by name or identifier properties, a POST
// <collection>/:get with no resource ID header, is the read of the lowercased
// collection and is bound when the record plans that read and pins its exact
// body.
func TestBindAWSPlaneRequestLookup(t *testing.T) {
	collection := strings.ToLower(awsCollection)
	const pinned = `{"alias":"shared","name":"b1"}`
	pin := approvedBody(t, http.MethodPost, awsCollection+"/:get", pinned)
	// run binds a POST of body to path, under a record that plans action on
	// the collection and pins bodies, with the ARM request context naming
	// context, or path when empty.
	run := func(t *testing.T, action string, bodies []model.ApprovedBody, path, body, context string) (*authorityFixture, *model.Record, *http.Request, rest.Response) {
		f, r := enforcedRuntime(t)
		record := awsRecord(t, f, r, []string{action}, collection)
		approval := record.Approval
		approval.Bodies = bodies
		record, _, err := f.store.CreateRecord(t.Context(), approval, f.now.Add(time.Hour))
		require.NoError(t, err)
		f.evaluations = 0
		req := awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPost, path, record.ID)
		req.Body = io.NopCloser(strings.NewReader(body))
		if context != "" {
			id, err := resources.Parse(context)
			require.NoError(t, err)
			req = req.WithContext(v1.WithARMRequestContext(req.Context(), &v1.ARMRequestContext{ResourceID: id}))
		}
		bound, response := r.BindAWSPlaneRequest(req, awsPathBase)
		return f, record, bound, response
	}

	t.Run("bound", func(t *testing.T) {
		f, record, bound, response := run(t, "aws.s3/bucket/read", []model.ApprovedBody{pin},
			strings.Replace(awsCollection, "Bucket", "BUCKET", 1)+"/:get", pinned, "")
		require.Nil(t, response)
		work, ok := BoundAWSPlaneWork(bound.Context())
		require.True(t, ok)
		require.Equal(t, AWSPlaneWork{RecordID: record.ID, ResourceID: collection, Action: "aws.s3/bucket/read"}, work)
		body, err := io.ReadAll(bound.Body)
		require.NoError(t, err)
		require.Equal(t, pinned, string(body), "the controller reads the checked body")
		require.Equal(t, 1, f.evaluations)
		require.Equal(t, "System.AWS/credentials/use/action", f.policyChecks[0].Permission)
	})

	for _, tc := range []struct {
		name, action, path, body, context string
		bodies                            []model.ApprovedBody
	}{
		{name: "other body", body: `{"alias":"shared","name":"b2"}`},
		{name: "body pinned on another route", bodies: []model.ApprovedBody{
			approvedBody(t, http.MethodPut, awsCollection+"/:get", pinned), approvedBody(t, http.MethodPost, awsBucket, pinned)}},
		{name: "write planned instead", action: "aws.s3/bucket/write"},
		{name: "context names another collection", context: awsScope + "/providers/AWS.SQS/Queue/:get"},
		{name: "global collection", path: "/planes/aws/aws/accounts/123456789012/providers/AWS.S3/Bucket/:get"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := tc.bodies
			if bodies == nil {
				bodies = []model.ApprovedBody{pin}
			}
			f, _, _, response := run(t, cmp.Or(tc.action, "aws.s3/bucket/read"), bodies,
				cmp.Or(tc.path, awsCollection+"/:get"), cmp.Or(tc.body, pinned), tc.context)
			requireResponse(t, response, http.StatusForbidden, v1.CodeGrantScopeExceeded)
			require.Zero(t, f.evaluations, "no user check runs for work outside the record")
		})
	}
}

// A resource is approved only by its own lowercased ID. "ſ" (U+017F) case-folds
// to "s" but is its own lowercase, so the resource it names is stored apart
// from the approved one, whether the path or the ARM request context, which
// the controller acts on and a Referer may set, names it.
func TestBindAWSPlaneCaseFoldedTarget(t *testing.T) {
	approved := strings.ToLower(awsCollection + "/s1")
	for _, tc := range []struct {
		name, path, context string
		bound               bool
	}{
		{name: "path", path: awsCollection + "/%C5%BF1"},
		{name: "request context", path: awsCollection + "/s1", context: awsCollection + "/\u017f1"},
		{name: "cased request context", path: awsCollection + "/s1", context: awsCollection + "/S1", bound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := enforcedRuntime(t)
			record := awsRecord(t, f, r, []string{"aws.s3/bucket/write"}, approved)
			req := awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, tc.path, record.ID)
			if tc.context != "" {
				id, err := resources.ParseResource(tc.context)
				require.NoError(t, err)
				req = req.WithContext(v1.WithARMRequestContext(req.Context(), &v1.ARMRequestContext{ResourceID: id}))
			}
			bound, response := r.BindAWSPlaneRequest(req, awsPathBase)
			if !tc.bound {
				require.Nil(t, bound)
				requireResponse(t, response, http.StatusForbidden, v1.CodeGrantScopeExceeded)
				return
			}
			require.Nil(t, response)
			work, ok := BoundAWSPlaneWork(bound.Context())
			require.True(t, ok)
			require.Equal(t, approved, work.ResourceID)
		})
	}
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

// A route authorizes only its own pair: another bound of the same record,
// with the same action, is a semantic check, such as using the environment,
// and authorizes no AWS-plane request or worker run.
func TestBindAWSPlaneMixedRoutes(t *testing.T) {
	f, r := enforcedRuntime(t)
	other := strings.ToLower(awsOther)
	record := awsRecordPlanning(t, f, r, func(b model.ActionTarget) bool { return b.Target == awsBucketID }, []string{"aws.s3/bucket/write"}, awsBucketID, other)
	ctx := componentContext(t.Context(), "bicep-de")

	bound, response := r.BindAWSPlaneRequest(awsRequest(ctx, http.MethodPut, awsBucket, record.ID), awsPathBase)
	require.Nil(t, response)
	require.NotNil(t, bound)
	bound, response = r.BindAWSPlaneRequest(awsRequest(ctx, http.MethodPut, awsOther, record.ID), awsPathBase)
	require.Nil(t, bound)
	requireResponse(t, response, http.StatusForbidden, v1.CodeGrantScopeExceeded)

	_, err := r.BindAWSPlaneWork(t.Context(), AWSPlaneWork{RecordID: record.ID, ResourceID: awsBucketID, Action: "aws.s3/bucket/write"})
	require.NoError(t, err)
	_, err = r.BindAWSPlaneWork(t.Context(), AWSPlaneWork{RecordID: record.ID, ResourceID: other, Action: "aws.s3/bucket/write"})
	requireWorkDenied(t, err, v1.CodeGrantScopeExceeded)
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

func TestBindAWSPlaneRequestRecordChanges(t *testing.T) {
	f, r := enforcedRuntime(t)
	record := awsRecord(t, f, r, []string{"aws.s3/bucket/write"}, awsBucketID)
	f.onEvaluate = func() {
		_, etag, err := f.store.GetRecord(t.Context(), record.ID)
		require.NoError(t, err)
		_, err = f.store.EndRecord(t.Context(), record.ID, etag, model.RecordRevoked)
		require.NoError(t, err)
	}
	_, response := r.BindAWSPlaneRequest(awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, awsBucket, record.ID), awsPathBase)
	requireResponse(t, response, http.StatusForbidden, v1.CodeExecutionRecordNotActive)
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

func TestBindAWSPlaneRequestUnbound(t *testing.T) {
	f, r := enforcedRuntime(t)
	record := awsRecord(t, f, r, []string{"aws.s3/bucket/write"}, awsBucketID)

	unnamed := withStrayAttempt(t, awsRequest(requestHeaderContext(t, t.Context(), "alice"), http.MethodPut, awsBucket, ""))
	bound, response := r.BindAWSPlaneRequest(unnamed, awsPathBase)
	require.Nil(t, response)
	requireNoAttempt(t, bound.Header)
	_, ok := BoundAWSPlaneWork(bound.Context())
	require.False(t, ok, "a request that names no record is not bound, even with an attempt header")

	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			off := NewRuntime(RuntimeOptions{ComponentMode: mode, Store: f.store})
			req := withStrayAttempt(t, awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, awsBucket, record.ID))
			bound, response := off.BindAWSPlaneRequest(req, awsPathBase)
			require.Nil(t, response)
			require.Empty(t, bound.Header.Values(RecordHeader), "the header is removed in every mode")
			requireNoAttempt(t, bound.Header)
			_, ok := BoundAWSPlaneWork(bound.Context())
			require.False(t, ok)
		})
	}

	var none *Runtime
	bound, response = none.BindAWSPlaneRequest(withStrayAttempt(t, awsRequest(t.Context(), http.MethodPut, awsBucket, record.ID)), awsPathBase)
	require.Nil(t, response)
	require.Empty(t, bound.Header.Values(RecordHeader))
	requireNoAttempt(t, bound.Header)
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

func TestBindAWSPlaneRequestUnavailable(t *testing.T) {
	f, r := enforcedRuntime(t)
	record := awsRecord(t, f, r, []string{"aws.s3/bucket/write"}, awsBucketID)

	missing := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: f.store})
	_, response := missing.BindAWSPlaneRequest(awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, awsBucket, record.ID), awsPathBase)
	requireResponse(t, response, http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable)

	serveNonEnforce(t, f.store)
	_, response = r.BindAWSPlaneRequest(awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, awsBucket, record.ID), awsPathBase)
	requireResponse(t, response, http.StatusServiceUnavailable, CodeExecutionModeFenced)
}

func TestAWSPlaneMiddleware(t *testing.T) {
	f, r := enforcedRuntime(t)
	record := awsRecord(t, f, r, []string{"aws.s3/bucket/write"}, awsBucketID)
	var got []AWSPlaneWork
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		require.Empty(t, req.Header.Values(RecordHeader))
		requireNoAttempt(t, req.Header)
		if work, ok := BoundAWSPlaneWork(req.Context()); ok {
			got = append(got, work)
		}
		w.WriteHeader(http.StatusOK)
	})
	handler := AWSPlaneMiddleware(r, awsPathBase)(next)

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, withStrayAttempt(t, awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, awsBucket, record.ID)))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, []AWSPlaneWork{{RecordID: record.ID, ResourceID: awsBucketID, Action: "aws.s3/bucket/write"}}, got)

	w = httptest.NewRecorder()
	handler.ServeHTTP(w, awsRequest(componentContext(t.Context(), "bicep-de"), http.MethodPut, awsOther, record.ID))
	requireHTTPCode(t, w, http.StatusForbidden, v1.CodeGrantScopeExceeded)
	require.Len(t, got, 1, "a denied request is not served")

	w = httptest.NewRecorder()
	AWSPlaneStatusMiddleware(next).ServeHTTP(w, withStrayAttempt(t, awsRequest(t.Context(), http.MethodGet, awsScope+"/providers/AWS.S3/locations/global/operationStatuses/x", record.ID)))
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, got, 1, "status requests are never bound")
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

func TestBindAWSPlaneWorkUnavailable(t *testing.T) {
	f, r := enforcedRuntime(t)
	record := awsRecord(t, f, r, []string{"aws.s3/bucket/write"}, awsBucketID)
	work := AWSPlaneWork{RecordID: record.ID, ResourceID: awsBucketID, Action: "aws.s3/bucket/write"}

	_, err := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce}).BindAWSPlaneWork(t.Context(), work)
	_, retry := AWSPlaneFailure(t.Context(), err, work)
	require.True(t, retry, "missing adapters are an outage")

	var none *Runtime
	ctx, err := none.BindAWSPlaneWork(t.Context(), work)
	require.NoError(t, err, "a nil runtime is off")
	_, ok := BoundAWSPlaneWork(ctx)
	require.False(t, ok)

	unavailable := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: NewStore(failingDB{Client: f.store.db, fail: "get"}, f.store.now),
		Catalog: r.options.Catalog, Now: r.options.Now})
	_, err = unavailable.BindAWSPlaneWork(t.Context(), work)
	details, retry := AWSPlaneFailure(t.Context(), err, work)
	require.True(t, retry, "a store outage is retried: %+v", details)

	serveNonEnforce(t, f.store)
	_, err = r.BindAWSPlaneWork(t.Context(), work)
	details, retry = AWSPlaneFailure(t.Context(), err, work)
	require.True(t, retry)
	require.Equal(t, CodeExecutionModeFenced, details.Code)
}

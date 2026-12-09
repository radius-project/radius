// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"cmp"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"

	model "github.com/radius-project/radius/pkg/authz/execution"

	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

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
		Catalog: r.options.Catalog, Now: r.options.Now, IsolationReadiness: isolationReady})
	_, err = unavailable.BindAWSPlaneWork(t.Context(), work)
	require.ErrorIs(t, err, errUnavailable)
	details, retry := AWSPlaneFailure(t.Context(), err, work)
	require.True(t, retry, "a store outage is retried: %+v", details)

	serveNonEnforce(t, f.store)
	_, err = r.BindAWSPlaneWork(t.Context(), work)
	details, retry = AWSPlaneFailure(t.Context(), err, work)
	require.True(t, retry)
	require.Equal(t, CodeExecutionModeFenced, details.Code)
}

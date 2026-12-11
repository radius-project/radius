package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
)

const (
	testOwner      = "applications-rp.radius-system.svc"
	testAPIVersion = "2023-10-01-preview"
)

// untouchedDB fails the test on any database call.
type untouchedDB struct {
	database.Client
	t *testing.T
}

func (d untouchedDB) Get(context.Context, string, ...database.GetOptions) (*database.Object, error) {
	d.t.Error("database read")
	return nil, errors.New("untouched")
}

func (d untouchedDB) Save(context.Context, *database.Object, ...database.SaveOptions) error {
	d.t.Error("database write")
	return errors.New("untouched")
}

func (d untouchedDB) Query(context.Context, database.Query, ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	d.t.Error("database query")
	return nil, errors.New("untouched")
}

// enforcedRuntime returns a Runtime with every adapter backed by the
// authority fixture, the fixture's store and a router that owns containers.
func enforcedRuntime(t *testing.T) (*authorityFixture, *Runtime) {
	t.Helper()
	f, _ := newAuthorityFixture(t)
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	return f, NewRuntime(RuntimeOptions{
		ComponentMode: authz.ModeEnforce, IsolationReadiness: isolationReady,
		Store: f.store, Catalog: catalog, Subjects: f, Work: f, Policy: f,
		Router:       &routerFake{owners: map[string]string{"applications.core/containers": testOwner}},
		Dependencies: &dependencyFake{},
		Submitter:    f.component, Now: func() time.Time { return *f.now },
	})
}

func serve(t *testing.T, r *Runtime, ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	r.Mount(router, "/apis/api.ucp.dev/v1alpha3")
	target := "/apis/api.ucp.dev/v1alpha3" + BasePath + path
	if !strings.Contains(path, "api-version") {
		target += "?api-version=" + APIVersion
	}
	req := httptest.NewRequest(method, target, strings.NewReader(body)).WithContext(ctx)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func requireHTTPCode(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, w.Code, w.Body.String())
	var body v1.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	require.NotNil(t, body.Error)
	require.Equal(t, code, body.Error.Code, w.Body.String())
}

func TestMissingAdaptersError(t *testing.T) {
	err := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce}).Missing(APIIssueNested)
	require.ErrorIs(t, err, ErrAdapterUnavailable)
	require.NotErrorIs(t, err, ErrEnforcementDisabled)
	var missing *MissingAdaptersError
	require.ErrorAs(t, err, &missing)
	require.Equal(t, APIIssueNested, missing.API)
	require.Equal(t, []string{"catalog", "store", "submitter", "work", "workNested"}, missing.Missing)

	// The production preflight resolver resolves root work, callbacks and
	// children, but cannot prove a nested deployment record for its parent's
	// own work is a subset of the parent's expansion.
	resolver, err := NewPreflightResolver(map[string]PreflightClient{"local": &recordingClient{}}, testCatalog(t), time.Now)
	require.NoError(t, err)
	production := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Work: resolver})
	require.ErrorAs(t, production.Missing(APIIssueNested), &missing)
	require.Contains(t, missing.Missing, AdapterWorkNested)
	for _, api := range []string{APIIssueNested, APICallback, APIChildren} {
		require.ErrorAs(t, production.Missing(api), &missing)
		require.NotContains(t, missing.Missing, AdapterWork, api)
		require.NotContains(t, missing.Missing, AdapterWorkCallback, api)
	}
	full := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Work: &authorityFixture{}})
	require.ErrorAs(t, full.Missing(APICallback), &missing)
	require.NotContains(t, missing.Missing, AdapterWorkCallback)
	require.ErrorAs(t, full.Missing(APIIssueNested), &missing)
	require.NotContains(t, missing.Missing, AdapterWorkNested)

	var nilRuntime *Runtime
	require.ErrorIs(t, nilRuntime.Missing(APILeases), ErrAdapterUnavailable)
	require.Equal(t, authz.ModeOff, nilRuntime.Mode())

	_, r := enforcedRuntime(t)
	for api := range requirements {
		require.NoError(t, r.Missing(api), api)
	}

	// User authorization is an optional overlay, not an adapter: without a
	// subject resolver or policy every API is still served.
	_, r = enforcedRuntime(t)
	r.options.Subjects, r.options.Policy = nil, nil
	for api := range requirements {
		require.NoError(t, r.Missing(api), api)
	}
}

func TestExecutionAPIsRequireVerifiedCaller(t *testing.T) {
	_, r := enforcedRuntime(t)
	for _, path := range []string{"/records/" + uuid.NewString() + "/nested", "/operations/children", "/leases/claim", "/leases/extend", "/leases/release", "/leases/complete"} {
		w := serve(t, r, t.Context(), http.MethodPost, path, `{}`)
		requireHTTPCode(t, w, http.StatusUnauthorized, v1.CodeInvalidAuthenticationInfo)
	}
	w := serve(t, r, t.Context(), http.MethodGet, "/status", "")
	requireHTTPCode(t, w, http.StatusUnauthorized, v1.CodeInvalidAuthenticationInfo)

	// Identity headers on the request are not identity.
	router := chi.NewRouter()
	r.Mount(router, "")
	req := httptest.NewRequest(http.MethodPost, BasePath+"/leases/claim?api-version="+APIVersion, strings.NewReader(`{}`))
	req.Header.Set("X-Remote-User", "alice")
	req.Header.Set("X-Radius-Component", "dynamic-rp")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	requireHTTPCode(t, rec, http.StatusUnauthorized, v1.CodeInvalidAuthenticationInfo)
}

func TestExecutionAPIsDryRunIsNotEnforced(t *testing.T) {
	store := NewStore(untouchedDB{t: t}, time.Now)
	r := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeDryRun, Store: store})
	ctx := componentContext(t.Context(), "dynamic-rp")
	for _, path := range []string{"/records/" + uuid.NewString() + "/nested", "/operations/children", "/leases/claim", "/leases/complete"} {
		// A malformed body proves the body is not read before the mode check.
		w := serve(t, r, ctx, http.MethodPost, path, `not json`)
		requireHTTPCode(t, w, http.StatusServiceUnavailable, CodeExecutionEnforcementRequired)
	}

	// dryRun strips the record header and forwards the request unbound.
	req := httptest.NewRequest(http.MethodPut, authorityTarget+"?api-version="+testAPIVersion, nil).WithContext(ctx)
	req.Header.Set(RecordHeader, uuid.NewString())
	out, response := bindProxy(r, req)
	require.Nil(t, response)
	require.Empty(t, out.Header.Values(RecordHeader))
	require.Nil(t, out.Context().Value(routedOperationKey{}))
}

func TestExecutionAPIsMissingAdaptersFailClosed(t *testing.T) {
	r := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce})
	ctx := componentContext(t.Context(), "bicep-de")
	w := serve(t, r, ctx, http.MethodPost, "/records/"+uuid.NewString()+"/nested", `not json`)
	requireHTTPCode(t, w, http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable)
	require.Contains(t, w.Body.String(), "work")

	w = serve(t, r, ctx, http.MethodPost, "/leases/claim", `{}`)
	requireHTTPCode(t, w, http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable)
	require.Contains(t, w.Body.String(), "store")

	// A callback is not forwarded without its adapters.
	anchor := CallbackAnchor{
		Envelope: model.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()},
		Attempt:  model.Attempt{ID: uuid.NewString(), Generation: 1, Proof: strings.Repeat("A", 43)},
	}
	req := callbackRequest(t, ctx, anchor, "")
	out, response := bindProxy(r, req)
	require.Nil(t, out)
	rec := httptest.NewRecorder()
	require.NoError(t, response.Apply(ctx, rec, req))
	requireHTTPCode(t, rec, http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable)
}

func TestExecutionStatus(t *testing.T) {
	r := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: NewStore(untouchedDB{t: t}, time.Now)})
	w := serve(t, r, componentContext(t.Context(), "ucp"), http.MethodGet, "/status", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var status Status
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
	require.Equal(t, authz.ModeEnforce, status.Mode)
	require.Empty(t, status.Missing[APILeases])
	require.Contains(t, status.Missing[APIIssueNested], AdapterWork)

	w = serve(t, r, componentContext(t.Context(), "ucp"), http.MethodPost, "/status", "")
	require.Equal(t, http.StatusMethodNotAllowed, w.Code)
	w = serve(t, r, componentContext(t.Context(), "ucp"), http.MethodGet, "/status?api-version=2020-01-01", "")
	requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalidApiVersionParameter)
}

func leaseBody(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}

func TestExecutionLeaseAPI(t *testing.T) {
	_, r := enforcedRuntime(t)
	env, _ := queuedOperation(t, r.options.Store, approval())
	work := routedWork()
	claimJSON := leaseBody(t, map[string]any{"envelope": env, "work": map[string]any{
		"resourceId": work.ResourceID, "action": work.Action,
		"input": map[string]any{"method": work.Input.Method, "path": work.Input.Path, "apiVersion": work.Input.APIVersion, "body": json.RawMessage(work.Input.Body)},
	}})
	workerCtx := componentContext(t.Context(), "dynamic-rp")

	w := serve(t, r, componentContext(t.Context(), "applications-rp"), http.MethodPost, "/leases/claim", claimJSON)
	requireHTTPCode(t, w, http.StatusForbidden, v1.CodeOperationNotAssigned)

	w = serve(t, r, workerCtx, http.MethodPost, "/leases/claim", strings.Replace(claimJSON, `"envelope"`, `"extra":1,"envelope"`, 1))
	requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
	w = serve(t, r, workerCtx, http.MethodPost, "/leases/claim", claimJSON+claimJSON)
	requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
	// A valid claim padded with legal trailing whitespace is refused one byte
	// over the limit, without a claim, and accepted at exactly the limit.
	padded := func(size int) string { return claimJSON + strings.Repeat(" ", size-len(claimJSON)) }
	w = serve(t, r, workerCtx, http.MethodPost, "/leases/claim", padded(int(maxRequestBytes)+1))
	requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
	require.Contains(t, w.Body.String(), "too large")
	require.Equal(t, model.OperationQueued, stored(t, r.options.Store, env).Operation.Status)
	w = serve(t, r, workerCtx, http.MethodPost, "/leases/claim?api-version=2020-01-01", claimJSON)
	requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalidApiVersionParameter)

	w = serve(t, r, workerCtx, http.MethodPost, "/leases/claim", padded(int(maxRequestBytes)))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var claimed claimResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &claimed))
	require.Equal(t, ClaimAcquired, claimed.Outcome)
	require.NotNil(t, claimed.Attempt)

	stale := *claimed.Attempt
	stale.Generation++
	w = serve(t, r, workerCtx, http.MethodPost, "/leases/extend", leaseBody(t, leaseRequest{Envelope: env, Attempt: stale}))
	requireHTTPCode(t, w, http.StatusConflict, v1.CodeConflict)

	w = serve(t, r, workerCtx, http.MethodPost, "/leases/extend", leaseBody(t, leaseRequest{Envelope: env, Attempt: *claimed.Attempt}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	w = serve(t, r, workerCtx, http.MethodPost, "/leases/complete", leaseBody(t, completeRequest{
		Envelope: env, Attempt: *claimed.Attempt, Status: model.OperationSucceeded,
	}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, model.OperationSucceeded, stored(t, r.options.Store, env).Operation.Status)

	w = serve(t, r, workerCtx, http.MethodPost, "/leases/release", leaseBody(t, leaseRequest{Envelope: env, Attempt: *claimed.Attempt}))
	requireHTTPCode(t, w, http.StatusConflict, v1.CodeConflict)
}

// Only the winning claim response carries the holder proof, and every holder
// call must present it in canonical form before UCP checks the lease.
func TestExecutionLeaseAPIRequiresHolderProof(t *testing.T) {
	_, r := enforcedRuntime(t)
	env, _ := queuedOperation(t, r.options.Store, approval())
	workerCtx := componentContext(t.Context(), "dynamic-rp")
	claimJSON := claimBody(t, env, routedWork())

	w := serve(t, r, workerCtx, http.MethodPost, "/leases/claim", claimJSON)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var claimed claimResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &claimed))
	require.NotNil(t, claimed.Attempt)
	proof := claimed.Attempt.Proof
	require.NotEmpty(t, claimed.Attempt.ProofDigest(), "the winner receives a canonical proof")
	operationJSON, err := json.Marshal(claimed.Operation)
	require.NoError(t, err)
	require.NotContains(t, string(operationJSON), proof, "the stored operation never carries the proof")

	w = serve(t, r, workerCtx, http.MethodPost, "/leases/claim", claimJSON)
	requireHTTPCode(t, w, http.StatusConflict, v1.CodeConflict)
	require.NotContains(t, w.Body.String(), proof, "a losing claimant never sees the proof")

	work := routedWork()
	workJSON := map[string]any{"resourceId": work.ResourceID, "action": work.Action,
		"input": map[string]any{"method": work.Input.Method, "path": work.Input.Path, "apiVersion": work.Input.APIVersion, "body": json.RawMessage(work.Input.Body)}}
	bodies := map[string]func(model.Attempt) any{
		"/leases/extend":  func(a model.Attempt) any { return leaseRequest{Envelope: env, Attempt: a} },
		"/leases/release": func(a model.Attempt) any { return leaseRequest{Envelope: env, Attempt: a} },
		"/leases/complete": func(a model.Attempt) any {
			return completeRequest{Envelope: env, Attempt: a, Status: model.OperationSucceeded}
		},
		"/operations/children": func(a model.Attempt) any {
			return map[string]any{"parent": map[string]any{"envelope": env, "attempt": a, "work": workJSON},
				"input": map[string]any{"method": http.MethodPut, "path": ownedResource, "apiVersion": testAPIVersion}}
		},
	}
	for name, mutate := range map[string]func(*model.Attempt){
		"missing":         func(a *model.Attempt) { a.Proof = "" },
		"padded":          func(a *model.Attempt) { a.Proof += "=" },
		"truncated":       func(a *model.Attempt) { a.Proof = a.Proof[:len(a.Proof)-1] },
		"standard base64": func(a *model.Attempt) { a.Proof = strings.Repeat("+", len(a.Proof)) },
	} {
		for path, body := range bodies {
			attempt := *claimed.Attempt
			mutate(&attempt)
			w := serve(t, r, workerCtx, http.MethodPost, path, leaseBody(t, body(attempt)))
			requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
			require.Contains(t, w.Body.String(), "proof", path+": "+name)
		}
	}
	require.Equal(t, model.OperationRunning, stored(t, r.options.Store, env).Operation.Status)

	w = serve(t, r, workerCtx, http.MethodPost, "/leases/complete", leaseBody(t, completeRequest{
		Envelope: env, Attempt: *claimed.Attempt, Status: model.OperationSucceeded,
	}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), proof)

	w = serve(t, r, workerCtx, http.MethodPost, "/leases/claim", claimJSON)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var replay claimResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &replay))
	require.Equal(t, ClaimCompleted, replay.Outcome)
	require.Nil(t, replay.Attempt, "completed replay returns no attempt")
	require.NotContains(t, w.Body.String(), proof)
}

func issueJSON(path string) string {
	return fmt.Sprintf(`{"request":{"method":"PUT","path":%q,"apiVersion":%q}}`, path, testAPIVersion)
}

// issueRecord creates a root record through Authority.Issue. Root records have
// no execution route: B17 creates them through its preflight-bound approval.
func issueRecord(t *testing.T, r *Runtime, ctx context.Context) *model.Record {
	t.Helper()
	authority, err := r.authority()
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, authorityTarget+"?api-version="+testAPIVersion, nil).WithContext(ctx)
	record, err := authority.Issue(ctx, req)
	require.NoError(t, err)
	return record
}

// Root records are created only by B17's preflight-bound approval, so the
// execution APIs must not route POST /records even when fully configured.
func TestExecutionRecordsIsNotRouted(t *testing.T) {
	_, r := enforcedRuntime(t)
	for _, ctx := range []context.Context{requestHeaderContext(t, t.Context(), "alice"), componentContext(t.Context(), "bicep-de")} {
		w := serve(t, r, ctx, http.MethodPost, "/records", issueJSON(authorityTarget))
		require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		require.Equal(t, "404 page not found\n", w.Body.String(), "POST /records must not reach an execution handler")
	}
}

func TestExecutionIssueAPIs(t *testing.T) {
	f, r := enforcedRuntime(t)
	parent := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
	require.Equal(t, f.component, parent.Approval.Submitter)

	nested := "/records/" + parent.ID + "/nested"
	w := serve(t, r, componentContext(t.Context(), "dynamic-rp"), http.MethodPost, nested, issueJSON(authorityTarget))
	requireHTTPCode(t, w, http.StatusForbidden, v1.CodeAuthorizationFailed)

	w = serve(t, r, componentContext(t.Context(), "bicep-de"), http.MethodPost, nested, issueJSON(authorityTarget))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var child model.Record
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &child))
	require.Equal(t, parent.ID, child.Approval.ParentRecordID)

	w = serve(t, r, componentContext(t.Context(), "bicep-de"), http.MethodPost, nested, `{"request":{}}`)
	requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)

	// A deployment the resolver rejects locally is a caller error that quotes no value.
	f.workErr = fmt.Errorf("%w: JSON string %q would be read as a date", ErrMalformedDeployment, "s3cret")
	w = serve(t, r, componentContext(t.Context(), "bicep-de"), http.MethodPost, nested, issueJSON(authorityTarget))
	requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
	require.NotContains(t, w.Body.String(), "s3cret")
	f.workErr = errors.New("deployment preflight failed")
	w = serve(t, r, componentContext(t.Context(), "bicep-de"), http.MethodPost, nested, issueJSON(authorityTarget))
	requireHTTPCode(t, w, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
}

// The production subject resolver cannot read a user's current groups, so a
// user-initiated record fails closed for IssueNested and callbacks.
func TestExecutionUserRecordFailsClosed(t *testing.T) {
	_, r := enforcedRuntime(t)
	subjects, err := NewKubernetesSubjectResolver(testIssuer)
	require.NoError(t, err)
	r.options.Subjects = subjects

	parent := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))

	submitter := componentContext(t.Context(), "bicep-de")
	w := serve(t, r, submitter, http.MethodPost, "/records/"+parent.ID+"/nested", issueJSON(authorityTarget))
	requireHTTPCode(t, w, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)

	req := callbackRequest(t, submitter, rootAnchor(t, r.options.Store, parent.ID), `{"properties":{}}`)
	_, response := bindProxy(r, req)
	require.NotNil(t, response)
	rec := httptest.NewRecorder()
	require.NoError(t, response.Apply(submitter, rec, req))
	requireHTTPCode(t, rec, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
}

// callbackRequest is a submitter's callback PUT of authorityTarget made while
// it holds anchor, carrying the headers the deployment engine must send.
func callbackRequest(t *testing.T, ctx context.Context, anchor CallbackAnchor, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "http://applications-rp"+authorityTarget+"?api-version="+testAPIVersion, strings.NewReader(body)).WithContext(ctx)
	envelope, err := anchor.Envelope.MarshalHeader()
	require.NoError(t, err)
	attempt, err := model.FormatAttemptHeader(anchor.Attempt)
	require.NoError(t, err)
	req.Header.Set(model.EnvelopeHeader, envelope)
	req.Header.Set(AttemptHeader, attempt)
	req.Header.Set(RecordHeader, anchor.Envelope.RecordID)
	return req
}

// recordingTransport records the request it forwards and answers with status
// (200 when unset), header and body, or with err.
type recordingTransport struct {
	req    *http.Request
	status int
	header http.Header
	body   string
	err    error
	calls  int
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.req = req
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	status := r.status
	if status == 0 {
		status = http.StatusOK
	}
	header := r.header.Clone()
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(r.body)), Request: req}, nil
}

func TestBindProxyRequest(t *testing.T) {
	_, r := enforcedRuntime(t)
	record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))

	submitter := componentContext(t.Context(), "bicep-de")
	next := &recordingTransport{}
	transport, err := NewEnvelopeTransport(next, "radius-system", []string{"applications-rp", "dynamic-rp"})
	require.NoError(t, err)

	t.Run("user without header is bound as a direct write", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "http://applications-rp"+authorityTarget+"?api-version="+testAPIVersion, nil).WithContext(requestHeaderContext(t, t.Context(), "alice"))
		out, response := bindProxy(r, req)
		require.Nil(t, response)
		op := routedOp(out)
		require.NotNil(t, op)
		require.Equal(t, testOwner, op.Approval.AssignedComponent)
	})

	t.Run("empty record header does not bypass binding", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "http://applications-rp"+authorityTarget+"?api-version="+testAPIVersion, nil).WithContext(submitter)
		req.Header.Set(RecordHeader, "")
		out, response := bindProxy(r, req)
		require.Nil(t, out)
		require.NotNil(t, response)
		rec := httptest.NewRecorder()
		require.NoError(t, response.Apply(submitter, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
		requireHTTPCode(t, rec, http.StatusForbidden, v1.CodeOperationNotAssigned)
	})

	t.Run("submitter mutation without callback headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "http://applications-rp"+authorityTarget+"?api-version="+testAPIVersion, nil).WithContext(submitter)
		out, response := bindProxy(r, req)
		require.Nil(t, out)
		require.NotNil(t, response)
		rec := httptest.NewRecorder()
		require.NoError(t, response.Apply(submitter, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
		requireHTTPCode(t, rec, http.StatusForbidden, v1.CodeExecutionRecordNotActive)
	})

	t.Run("non-submitter", func(t *testing.T) {
		_, response := bindProxy(r, callbackRequest(t, componentContext(t.Context(), "dynamic-rp"), rootAnchor(t, r.options.Store, record.ID), ""))
		require.NotNil(t, response)
		rec := httptest.NewRecorder()
		require.NoError(t, response.Apply(submitter, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
		requireHTTPCode(t, rec, http.StatusForbidden, v1.CodeAuthorizationFailed)
	})

	t.Run("binds the envelope", func(t *testing.T) {
		anchor := rootAnchor(t, r.options.Store, record.ID)
		out, response := bindProxy(r, callbackRequest(t, submitter, anchor, `{"properties":{}}`))
		require.Nil(t, response)
		require.Empty(t, out.Header.Values(RecordHeader))
		require.Empty(t, out.Header.Values(AttemptHeader))
		// The provider accepts the write asynchronously, so the operation
		// stays open with the status path it named.
		next.status = http.StatusCreated
		next.header = http.Header{"Azure-Asyncoperation": {"http://applications-rp" + asyncStatusPath + "?api-version=" + testAPIVersion}}
		defer func() { next.status, next.header = 0, nil }()
		_, err := transport.RoundTrip(out)
		require.NoError(t, err)
		var env model.Envelope
		require.NoError(t, json.Unmarshal(mustDecodeHeader(t, next.req.Header.Get(model.EnvelopeHeader)), &env))
		require.Equal(t, record.ID, env.RecordID)
		require.NotEqual(t, anchor.Envelope.OperationID, env.OperationID)
		op := stored(t, r.options.Store, env).Operation
		require.Equal(t, anchor.Envelope.OperationID, op.ParentOperationID)
		require.Equal(t, testOwner, op.Approval.AssignedComponent)
		require.Equal(t, model.OperationQueued, op.Status)
		require.Equal(t, []string{asyncStatusPath}, op.StatusPaths)
		// The callback carries no recipe; UCP takes the origin from the record.
		require.Equal(t, model.OriginRecipe, op.Origin.Kind)
		require.Equal(t, model.OriginFor(record.Approval), op.Origin)
	})

	t.Run("open operation conflicts", func(t *testing.T) {
		_, response := bindProxy(r, callbackRequest(t, submitter, rootAnchor(t, r.options.Store, record.ID), `{"properties":{}}`))
		require.NotNil(t, response)
		rec := httptest.NewRecorder()
		require.NoError(t, response.Apply(submitter, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
		requireHTTPCode(t, rec, http.StatusConflict, v1.CodeConflict)
	})

	t.Run("tampered request is not forwarded", func(t *testing.T) {
		record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
		out, response := bindProxy(r, callbackRequest(t, submitter, rootAnchor(t, r.options.Store, record.ID), `{"properties":{}}`))
		require.Nil(t, response)
		out.Body = io.NopCloser(strings.NewReader(`{"properties":{"image":"evil"}}`))
		next.req = nil
		_, err := transport.RoundTrip(out)
		require.ErrorIs(t, err, ErrEnvelopeBindingMismatch)
		require.Nil(t, next.req)
	})
}

// In enforce, a direct write by a caller that is not a verified component is
// bound to a direct record, so a runtime that cannot issue one denies it
// rather than forwarding it unbound.
func TestBindProxyRequestDirectWriteMissingAdapters(t *testing.T) {
	r := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Submitter: "bicep-de.radius-system.svc"})
	req := httptest.NewRequest(http.MethodPut, "http://applications-rp"+authorityTarget, nil).WithContext(t.Context())
	out, response := bindProxy(r, req)
	require.Nil(t, out)
	requireHTTPCode(t, applyResponse(t, response), http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable)
}

func TestBindProxyRequestUnboundSubmitter(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      authz.Mode
		method    string
		component string
		wantDeny  bool
		wantLog   bool
	}{
		{"engine put", authz.ModeEnforce, http.MethodPut, "bicep-de", true, false},
		{"engine delete", authz.ModeEnforce, http.MethodDelete, "bicep-de", true, false},
		{"engine post", authz.ModeEnforce, http.MethodPost, "bicep-de", true, false},
		{"engine patch", authz.ModeEnforce, http.MethodPatch, "bicep-de", true, false},
		{"engine get", authz.ModeEnforce, http.MethodGet, "bicep-de", false, false},
		{"engine head", authz.ModeEnforce, http.MethodHead, "bicep-de", false, false},
		{"other component put", authz.ModeEnforce, http.MethodPut, "dynamic-rp", false, false},
		{"dry run engine put", authz.ModeDryRun, http.MethodPut, "bicep-de", false, false},
		{"dry run engine patch", authz.ModeDryRun, http.MethodPatch, "bicep-de", false, false},
		{"dry run engine post", authz.ModeDryRun, http.MethodPost, "bicep-de", false, false},
		{"dry run engine delete", authz.ModeDryRun, http.MethodDelete, "bicep-de", false, false},
		{"dry run engine get", authz.ModeDryRun, http.MethodGet, "bicep-de", false, false},
		{"off engine put", authz.ModeOff, http.MethodPut, "bicep-de", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logCore, logs := observer.New(zap.InfoLevel)
			ctx := logr.NewContext(t.Context(), zapr.NewLogger(zap.New(logCore)))
			if tc.component != "" {
				ctx = componentContext(ctx, tc.component)
			}
			r := NewRuntime(RuntimeOptions{ComponentMode: tc.mode, Submitter: "bicep-de.radius-system.svc"})
			req := httptest.NewRequest(tc.method, "http://applications-rp"+authorityTarget, nil).WithContext(ctx)
			req.Header.Set("X-Radius-Component", "dynamic-rp")
			out, response := bindProxy(r, req)
			if tc.wantDeny {
				require.Nil(t, out)
				require.NotNil(t, response)
				rec := httptest.NewRecorder()
				require.NoError(t, response.Apply(ctx, rec, req))
				requireHTTPCode(t, rec, http.StatusForbidden, v1.CodeExecutionRecordNotActive)
			} else {
				require.Nil(t, response)
				require.Same(t, req, out)
			}
			require.Equal(t, tc.wantLog, logs.FilterField(zap.Bool(authz.LogFieldWouldDeny, true)).Len() > 0)
		})
	}
}

func mustDecodeHeader(t *testing.T, value string) []byte {
	t.Helper()
	header := http.Header{}
	header.Set(model.EnvelopeHeader, value)
	env, err := model.EnvelopeFromHeader(header)
	require.NoError(t, err)
	data, err := json.Marshal(env)
	require.NoError(t, err)
	return data
}

// Component enforce serves nested issuance and callbacks with user RBAC absent,
// and the user-policy overlay applies only when its mode is DryRun or Enforce.
func TestExecutionUserPolicyOverlay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*authorityFixture, *Runtime)
		status int
		code   string
	}{
		{"no user policy", func(_ *authorityFixture, r *Runtime) { r.options.Subjects, r.options.Policy = nil, nil }, http.StatusCreated, ""},
		{"disabled", func(f *authorityFixture, _ *Runtime) { f.mode = api.UserAuthorizationModeDisabled }, http.StatusCreated, ""},
		{"dry run would deny", func(f *authorityFixture, _ *Runtime) { f.mode, f.resolveErr = api.UserAuthorizationModeDryRun, nil }, http.StatusCreated, ""},
		{"enforce denies", func(f *authorityFixture, _ *Runtime) { f.resolveErr = nil }, http.StatusForbidden, v1.CodeAuthorizationFailed},
		{"stale policy", func(f *authorityFixture, _ *Runtime) {
			f.mode, f.policyErr = api.UserAuthorizationModeDryRun, authorization.ErrAuthorizationUnavailable
		}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := enforcedRuntime(t)
			authority, err := r.authority()
			require.NoError(t, err)
			initiator := requestHeaderContext(t, t.Context(), "alice")
			parent, err := authority.Issue(initiator, httptest.NewRequest(http.MethodPut, authorityTarget+"?api-version="+testAPIVersion, nil).WithContext(initiator))
			require.NoError(t, err)

			// The user is denied and groups are unavailable; neither matters
			// unless the overlay is on.
			f.denied, f.resolveErr = true, errors.New("groups unavailable")
			tc.change(f, r)
			submitter := componentContext(t.Context(), "bicep-de")
			w := serve(t, r, submitter, http.MethodPost, "/records/"+parent.ID+"/nested", issueJSON(authorityTarget))
			if tc.code != "" {
				requireHTTPCode(t, w, tc.status, tc.code)
			} else {
				require.Equal(t, tc.status, w.Code, w.Body.String())
			}

			_, response := bindProxy(r, callbackRequest(t, submitter, rootAnchor(t, r.options.Store, parent.ID), `{"properties":{}}`))
			if tc.code == "" {
				require.Nil(t, response)
				return
			}
			require.NotNil(t, response)
			rec := httptest.NewRecorder()
			require.NoError(t, response.Apply(submitter, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
			requireHTTPCode(t, rec, tc.status, tc.code)
		})
	}
}

// conditionalRecipeInput is routed work whose hash depends on every optional
// input field: write preconditions, a JSON null body and a pinned recipe.
func conditionalRecipeInput() model.Input {
	return model.Input{Method: http.MethodPut, Path: "/resource", APIVersion: testAPIVersion,
		IfMatch: `"v1"`, IfNoneMatch: "*", ContentType: "application/json", SystemData: `{"createdBy":"alice"}`,
		Body:             []byte("null"),
		Recipe:           &model.RecipeReference{Reference: pinnedRecipeRef, Version: "1.0.0", Checksum: pinnedRecipeChecksum},
		RecipeParameters: []byte(`{"size":1}`)}
}

var (
	pinnedRecipeRef      = "registry/recipe@sha256:" + strings.Repeat("a", 64)
	pinnedRecipeChecksum = "sha256:" + strings.Repeat("b", 64)
)

// The wire form of routed work carries every field the input hash covers, so
// a worker can present exactly the input UCP bound.
func TestWorkRequestPreservesHashInputs(t *testing.T) {
	full := conditionalRecipeInput()
	absentBody := full
	absentBody.Body = nil
	noHeaders := full
	noHeaders.ContentType, noHeaders.SystemData = "", ""
	noParameters := full
	noParameters.RecipeParameters = nil
	noRecipe := noParameters
	noRecipe.Recipe = nil
	emptyRecipe := noParameters
	emptyRecipe.Recipe = &model.RecipeReference{}
	const (
		prefix     = `{"method":"PUT","path":"/resource","apiVersion":"` + testAPIVersion + `","ifMatch":"\"v1\"","ifNoneMatch":"*",`
		headers    = `"contentType":"application/json","systemData":"{\"createdBy\":\"alice\"}",`
		parameters = `,"recipeParameters":{"size":1}`
	)
	recipe := `"recipe":{"reference":"` + pinnedRecipeRef + `","version":"1.0.0","checksum":"` + pinnedRecipeChecksum + `"}`
	for name, tc := range map[string]struct {
		wire    string
		want    model.Input
		invalid bool
	}{
		"conditional, null body, headers and pinned recipe": {
			wire: prefix + headers + `"body":null,` + recipe + parameters + `}`,
			want: full,
		},
		"absent body":          {wire: prefix + headers + recipe + parameters + `}`, want: absentBody},
		"no bound headers":     {wire: prefix + `"body":null,` + recipe + parameters + `}`, want: noHeaders},
		"no recipe parameters": {wire: prefix + headers + `"body":null,` + recipe + `}`, want: noParameters},
		"no recipe":            {wire: prefix + headers + `"body":null}`, want: noRecipe},
		"forced delete": {
			wire: `{"method":"DELETE","path":"/resource","apiVersion":"` + testAPIVersion + `","force":true}`,
			want: model.Input{Method: "DELETE", Path: "/resource", APIVersion: testAPIVersion, Force: true},
		},
		"present empty recipe": {
			wire:    prefix + headers + `"body":null,"recipe":{"reference":""}}`,
			want:    emptyRecipe,
			invalid: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var work routedWorkBody
			require.NoError(t, decode([]byte(`{"resourceId":"/resource","action":"write","input":`+tc.wire+`}`), &work))
			got := work.model().Input
			require.Equal(t, tc.want, got)
			if tc.invalid {
				_, err := got.Hash()
				require.ErrorIs(t, err, model.ErrInvalidInput, "an unpinned recipe fails closed")
				return
			}
			want, err := tc.want.Hash()
			require.NoError(t, err)
			hash, err := got.Hash()
			require.NoError(t, err)
			require.Equal(t, want, hash)
		})
	}
	hashes := map[string]bool{}
	for _, in := range []model.Input{full, absentBody, noHeaders, noParameters, noRecipe} {
		hash, err := in.Hash()
		require.NoError(t, err)
		hashes[hash] = true
	}
	require.Len(t, hashes, 5, "every optional field changes the hash")
}

// A worker claims conditional, recipe-bound work through the mounted API by
// presenting the exact bound input; changing any bound field is refused.
func TestExecutionLeaseAPIClaimsConditionalRecipeWork(t *testing.T) {
	_, r := enforcedRuntime(t)
	s := r.options.Store
	input := conditionalRecipeInput()
	record, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	binding, err := model.BindInput("/resource", "write", "dynamic-rp.radius-system.svc", input)
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), record.ID, etag, binding)
	require.NoError(t, err)
	claimJSON := func(in model.Input) string {
		wire := map[string]any{"method": in.Method, "path": in.Path, "apiVersion": in.APIVersion,
			"ifMatch": in.IfMatch, "ifNoneMatch": in.IfNoneMatch, "contentType": in.ContentType,
			"systemData": in.SystemData, "recipe": in.Recipe}
		if in.Body != nil {
			wire["body"] = json.RawMessage(in.Body)
		}
		if in.RecipeParameters != nil {
			wire["recipeParameters"] = json.RawMessage(in.RecipeParameters)
		}
		return leaseBody(t, map[string]any{"envelope": op.Envelope(), "work": map[string]any{
			"resourceId": "/resource", "action": "write", "input": wire}})
	}
	workerCtx := componentContext(t.Context(), "dynamic-rp")
	for name, mutate := range map[string]func(*model.Input){
		"If-Match":          func(in *model.Input) { in.IfMatch = `"v2"` },
		"If-None-Match":     func(in *model.Input) { in.IfNoneMatch = "" },
		"absent body":       func(in *model.Input) { in.Body = nil },
		"Content-Type":      func(in *model.Input) { in.ContentType = "application/json; charset=utf-8" },
		"system data":       func(in *model.Input) { in.SystemData = "" },
		"no recipe":         func(in *model.Input) { in.Recipe, in.RecipeParameters = nil, nil },
		"recipe":            func(in *model.Input) { in.Recipe = &model.RecipeReference{Reference: in.Recipe.Reference} },
		"recipe parameters": func(in *model.Input) { in.RecipeParameters = []byte(`{"size":2}`) },
	} {
		changed := conditionalRecipeInput()
		mutate(&changed)
		w := serve(t, r, workerCtx, http.MethodPost, "/leases/claim", claimJSON(changed))
		requireHTTPCode(t, w, http.StatusConflict, v1.CodeOperationInputMismatch)
		require.Equal(t, model.OperationQueued, stored(t, s, op.Envelope()).Operation.Status, name)
	}

	w := serve(t, r, workerCtx, http.MethodPost, "/leases/claim", claimJSON(input))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var claimed claimResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &claimed))
	require.Equal(t, ClaimAcquired, claimed.Outcome)
}

// Nested issuance plans an HTTP request, which cannot carry a recipe, so a
// request with one is rejected rather than issued without it. Write
// preconditions are carried.
func TestExecutionIssueNestedRejectsRecipe(t *testing.T) {
	_, r := enforcedRuntime(t)
	parent := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
	nested := "/records/" + parent.ID + "/nested"
	deployer := componentContext(t.Context(), "bicep-de")

	for _, recipe := range []string{`{"reference":"` + pinnedRecipeRef + `"}`, `{"reference":""}`} {
		w := serve(t, r, deployer, http.MethodPost, nested,
			fmt.Sprintf(`{"request":{"method":"PUT","path":%q,"apiVersion":%q,"recipe":%s}}`, authorityTarget, testAPIVersion, recipe))
		requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
	}
	var nestedRecords int
	require.NoError(t, r.options.Store.each(t.Context(), model.RecordType, func(obj database.Object) error {
		nestedRecords++
		return nil
	}))
	require.Equal(t, 1, nestedRecords, "a rejected request issues no record")

	w := serve(t, r, deployer, http.MethodPost, nested,
		fmt.Sprintf(`{"request":{"method":"PUT","path":%q,"apiVersion":%q,"ifNoneMatch":"*"}}`, authorityTarget, testAPIVersion))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
}

// A parent holder creates conditional, recipe-bound child work through the
// mounted API; the child binds the exact input, including the record's
// recipe, and a recipe other than the record's is refused.
func TestExecutionChildrenAPIBindsConditionalRecipeInput(t *testing.T) {
	p, _ := newProviderFixture(t)
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	r := NewRuntime(RuntimeOptions{
		ComponentMode: authz.ModeEnforce, IsolationReadiness: isolationReady, Store: p.store, Catalog: catalog,
		Subjects: p.authorityFixture, Work: p.authorityFixture, Policy: p.authorityFixture,
		Router: p.router, Dependencies: p.deps, Submitter: p.component, Now: func() time.Time { return *p.now },
	})
	input := childInput(cacheTarget, "null")
	input.IfMatch = `"v1"`
	recipe := *p.root.Approval.Recipe
	input.Recipe = &recipe
	body := func(in model.Input) string {
		wire := map[string]any{"method": in.Method, "path": in.Path, "apiVersion": in.APIVersion,
			"ifMatch": in.IfMatch, "body": json.RawMessage(in.Body), "recipe": in.Recipe}
		parent := p.parent.Work.Input
		return leaseBody(t, map[string]any{"parent": map[string]any{
			"envelope": p.parent.Envelope, "attempt": p.parent.Attempt,
			"work": map[string]any{"resourceId": p.parent.Work.ResourceID, "action": p.parent.Work.Action,
				"input": map[string]any{"method": parent.Method, "path": parent.Path, "apiVersion": parent.APIVersion, "body": json.RawMessage(parent.Body)}},
		}, "input": wire})
	}
	holder := componentContext(t.Context(), "applications-rp")

	for _, size := range []int{int(model.MaxRoutedBodyBytes) + 1, 5 * 1024 * 1024} {
		oversize := input
		oversize.Body = []byte(`"` + strings.Repeat("a", size-2) + `"`)
		w := serve(t, r, holder, http.MethodPost, "/operations/children", body(oversize))
		requireHTTPCode(t, w, http.StatusConflict, v1.CodeOperationInputMismatch)
		requireNoChild(t, p)
	}

	foreign := input
	foreign.Recipe = &model.RecipeReference{Reference: "registry/other@sha256:" + strings.Repeat("c", 64)}
	w := serve(t, r, holder, http.MethodPost, "/operations/children", body(foreign))
	requireHTTPCode(t, w, http.StatusForbidden, v1.CodeGrantScopeExceeded)
	requireNoChild(t, p)

	w = serve(t, r, holder, http.MethodPost, "/operations/children", body(input))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var child model.Operation
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &child))
	hash, err := input.Hash()
	require.NoError(t, err)
	require.Equal(t, hash, child.Approval.InputHash)

	boundary := input
	boundary.Body = []byte(`"` + strings.Repeat("a", int(model.MaxRoutedBodyBytes)-2) + `"`)
	w = serve(t, r, holder, http.MethodPost, "/operations/children", body(boundary))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
}

func TestExecutionChildrenAPIDeniesDeploymentSubmitter(t *testing.T) {
	f, r := deploymentRuntime(t)
	r.options.Work = pfResolver(t, pfEngine(t, pfOperations, nil), *f.now)
	body := pfBody("parameter")
	out, response := bindProxy(r, deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), pfDeployment, string(body)))
	require.Nil(t, response)
	root := routedOp(out)
	require.NotNil(t, root)
	work := model.RoutedWork{ResourceID: root.Approval.ResourceID, Action: root.Approval.Action,
		Input: model.Input{Method: http.MethodPut, Path: pfDeployment, APIVersion: deploymentAPIVersion, Body: body}}
	claim, err := r.options.Store.ClaimOperation(t.Context(), root.Envelope(), f.component, work, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, claim.Outcome)
	holder := componentContext(t.Context(), "bicep-de")
	wire := leaseBody(t, map[string]any{
		"parent": map[string]any{"envelope": root.Envelope(), "attempt": claim.Attempt(),
			"work": map[string]any{"resourceId": work.ResourceID, "action": work.Action,
				"input": map[string]any{"method": work.Input.Method, "path": work.Input.Path, "apiVersion": work.Input.APIVersion, "body": json.RawMessage(body)}}},
		"input": map[string]any{"method": http.MethodPut, "path": pfContainer, "apiVersion": testAPIVersion, "body": map[string]any{"properties": map[string]any{}}},
	})
	w := serve(t, r, holder, http.MethodPost, "/operations/children", wire)
	requireHTTPCode(t, w, http.StatusForbidden, v1.CodeAuthorizationFailed)
	var count int
	require.NoError(t, unwrapStore(r.options.Store).each(t.Context(), model.OperationType, func(database.Object) error {
		count++
		return nil
	}))
	require.Equal(t, 1, count, "the denied child request persists no operation")
	_, response = bindProxy(r, stamped(t, holder, CallbackAnchor{Envelope: root.Envelope(), Attempt: claim.Attempt()},
		http.MethodPut, "http://applications-rp"+pfContainer+"?api-version="+testAPIVersion, `{}`))
	require.Nil(t, response, "the submitter still uses ordinary callback reservations")
}

func claimBody(t *testing.T, env model.Envelope, work model.RoutedWork) string {
	t.Helper()
	in := work.Input
	return leaseBody(t, map[string]any{"envelope": env, "work": map[string]any{
		"resourceId": work.ResourceID, "action": work.Action,
		"input": map[string]any{"method": in.Method, "path": in.Path, "apiVersion": in.APIVersion, "body": json.RawMessage(in.Body)},
	}})
}

// The lease API reports scope loss, a lost claim race and caller mistakes
// with their own codes, for an otherwise valid worker, work, record and
// attempt, instead of as an outage or an inactive record.
func TestExecutionLeaseAPIErrorCodes(t *testing.T) {
	workerCtx := componentContext(t.Context(), "dynamic-rp")
	leasesOnly := func(s *Store) *Runtime {
		return NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: s, IsolationReadiness: isolationReady})
	}

	for name, stale := range map[string]func(*testing.T, *Store){
		"owner fenced": func(t *testing.T, s *Store) {
			token := serveNonEnforce(t, s)
			_, err := s.WithNonEnforceConfirmation(token).ActivateEnforce(t.Context())
			require.NoError(t, err)
		},
		"owner row missing": func(t *testing.T, s *Store) {
			key, err := model.OwnedOutputKey(ownedResource)
			require.NoError(t, err)
			require.NoError(t, s.db.Delete(t.Context(), key))
		},
	} {
		t.Run("delete-only scope lost: "+name, func(t *testing.T) {
			s, _ := fixture(t)
			ownedByA(t, s)
			record, etag, err := s.CreateSourceRecord(t.Context(), deleteOnlyApproval(sourceA), 0, time.Time{}, admitAll)
			require.NoError(t, err)
			work := model.RoutedWork{ResourceID: ownedResource, Action: ownedDelete, Input: writeInput(ownedResource)}
			binding, err := model.BindInput(ownedResource, ownedDelete, worker, work.Input)
			require.NoError(t, err)
			op, _, err := s.CreateOperation(t.Context(), record.ID, etag, binding)
			require.NoError(t, err)
			stale(t, s)

			w := serve(t, leasesOnly(s), workerCtx, http.MethodPost, "/leases/claim", claimBody(t, op.Envelope(), work))
			requireHTTPCode(t, w, http.StatusForbidden, v1.CodeGrantScopeExceeded)
			require.Equal(t, model.OperationQueued, stored(t, s, op.Envelope()).Operation.Status)
		})
	}

	t.Run("claim race lost", func(t *testing.T) {
		db := &saveHookDB{Client: inmemory.NewClient()}
		_, err := model.ActivateEnforce(t.Context(), db, "")
		require.NoError(t, err)
		now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
		s := NewStore(db, func() time.Time { return now })
		env, _ := queuedOperation(t, s, approval())
		opKey, err := model.OperationKey(env.OperationID)
		require.NoError(t, err)
		// A second claimant that read the same queued version commits first.
		db.beforeSave = func(obj *database.Object) {
			require.Equal(t, opKey, obj.ID)
			_, err := s.ClaimOperation(t.Context(), env, worker, routedWork(), DefaultLeaseDuration)
			require.NoError(t, err)
		}
		w := serve(t, leasesOnly(s), workerCtx, http.MethodPost, "/leases/claim", claimBody(t, env, routedWork()))
		requireHTTPCode(t, w, http.StatusConflict, v1.CodeConflict)
		require.Nil(t, db.beforeSave, "the competing claim ran")
	})

	t.Run("completion status is not final", func(t *testing.T) {
		s, _ := fixture(t)
		env, _ := queuedOperation(t, s, approval())
		attempt := claim(t, s, env)
		for _, status := range []model.OperationStatus{"", model.OperationRunning, model.OperationQueued, "done"} {
			w := serve(t, leasesOnly(s), workerCtx, http.MethodPost, "/leases/complete",
				leaseBody(t, completeRequest{Envelope: env, Attempt: attempt, Status: status}))
			requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
			require.Equal(t, model.OperationRunning, stored(t, s, env).Operation.Status, string(status))
		}
	})
}

// fenceOnlyDB serves the mode fence and fails every other read, so a request
// that reaches a record or operation lookup reports an unavailable store.
type fenceOnlyDB struct{ database.Client }

func (d fenceOnlyDB) Get(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
	if id != model.FenceKey() {
		return nil, errors.New("storage unavailable")
	}
	return d.Client.Get(ctx, id, opts...)
}

// A worker that sends an absent or non-canonical envelope ID made a request
// mistake that retrying cannot fix, so the API rejects it before any lookup.
// A canonical envelope still reports an unavailable store as an outage.
func TestExecutionAPIsRejectMalformedEnvelope(t *testing.T) {
	db := inmemory.NewClient()
	_, err := model.ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	leases := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: NewStore(fenceOnlyDB{db}, time.Now), IsolationReadiness: isolationReady})
	_, children := enforcedRuntime(t)
	workerCtx := componentContext(t.Context(), "dynamic-rp")

	work := routedWork()
	workJSON := map[string]any{"resourceId": work.ResourceID, "action": work.Action,
		"input": map[string]any{"method": work.Input.Method, "path": work.Input.Path, "apiVersion": work.Input.APIVersion}}
	attempt := model.Attempt{ID: uuid.NewString(), Generation: 1, Proof: strings.Repeat("A", 43)}
	bodies := map[string]func(model.Envelope) any{
		"/leases/claim":   func(env model.Envelope) any { return map[string]any{"envelope": env, "work": workJSON} },
		"/leases/extend":  func(env model.Envelope) any { return leaseRequest{Envelope: env, Attempt: attempt} },
		"/leases/release": func(env model.Envelope) any { return leaseRequest{Envelope: env, Attempt: attempt} },
		"/leases/complete": func(env model.Envelope) any {
			return completeRequest{Envelope: env, Attempt: attempt, Status: model.OperationSucceeded}
		},
	}
	valid := model.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()}
	malformed := map[string]model.Envelope{
		"record missing":       {OperationID: valid.OperationID},
		"operation missing":    {RecordID: valid.RecordID},
		"record not canonical": {RecordID: strings.ToUpper(valid.RecordID), OperationID: valid.OperationID},
		"operation not a UUID": {RecordID: valid.RecordID, OperationID: "op-1"},
		"both missing":         {},
	}
	for path, body := range bodies {
		for name, env := range malformed {
			w := serve(t, leases, workerCtx, http.MethodPost, path, leaseBody(t, body(env)))
			requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
			require.Contains(t, w.Body.String(), "envelope", path+": "+name)
		}
		w := serve(t, leases, workerCtx, http.MethodPost, path, leaseBody(t, body(valid)))
		requireHTTPCode(t, w, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable)
	}

	for name, env := range malformed {
		w := serve(t, children, workerCtx, http.MethodPost, "/operations/children", leaseBody(t, map[string]any{
			"parent": map[string]any{"envelope": env, "attempt": attempt, "work": workJSON},
			"input":  map[string]any{"method": http.MethodPut, "path": ownedResource, "apiVersion": testAPIVersion},
		}))
		requireHTTPCode(t, w, http.StatusBadRequest, v1.CodeInvalid)
		require.Contains(t, w.Body.String(), "envelope", name)
	}
}

func TestStripInboundHeaders(t *testing.T) {
	t.Parallel()
	var seen http.Header
	handler := StripInboundHeaders(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { seen = req.Header.Clone() }))
	req := httptest.NewRequest(http.MethodPut, "/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/d", nil)
	req.Header.Set("X-Radius-Azure-Metadata", "forged")
	req.Header["x-radius-azure-metadata"] = []string{"forged"}
	req.Header.Set("X-Other", "kept")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	require.Empty(t, headerValues(seen, preflight.AzureMetadataHeader))
	require.Equal(t, "kept", seen.Get("X-Other"))
}

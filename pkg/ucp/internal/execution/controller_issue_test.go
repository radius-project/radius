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
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/components/database"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
)

const (
	issuePathBase = "/apis/api.ucp.dev/v1alpha3"
	// issueScope is authorityScope as UCP's router normalizes it.
	issueScope      = "/planes/radius/local/resourcegroups/dev"
	issueDeployment = issueScope + "/providers/Microsoft.Resources/deployments/deploymenttemplate-22222222222242228222222222222222-1"
)

type fakeIssuer struct {
	record   *model.Record
	err      error
	issued   int
	previews int
	verified []string
	request  *http.Request
	source   model.ObjectKey
	activate bool
}

func (f *fakeIssuer) Issue(ctx context.Context, req *http.Request, source model.ObjectKey, activate func(context.Context) error) (*model.Record, error) {
	f.issued++
	f.request, f.source = req, source
	if f.activate {
		if err := activate(ctx); err != nil {
			return nil, err
		}
	}
	return f.record, f.err
}

func (f *fakeIssuer) Preview(_ context.Context, req *http.Request, source model.ObjectKey) error {
	f.previews++
	f.request, f.source = req, source
	return f.err
}

func (f *fakeIssuer) Verify(_ context.Context, req *http.Request, source model.ObjectKey, recordID string) error {
	f.verified = append(f.verified, recordID)
	f.request, f.source = req, source
	return f.err
}

// fixtureDeployment is the body controllerSourceFixture's inputs normalize to.
func fixtureDeployment(t *testing.T) []byte {
	t.Helper()
	inputs, err := (&controllerSourceFixture{}).LoadDeploymentInputs(t.Context(), model.Provenance{})
	require.NoError(t, err)
	body, err := json.Marshal(inputs.Deployment)
	require.NoError(t, err)
	return body
}

func issueBody(t *testing.T, edit func(*ControllerIssueRequest)) string {
	t.Helper()
	in := ControllerIssueRequest{
		Source: ControllerIssueSource{Namespace: "team-a", Name: "web", UID: sourceUID},
		Request: ControllerIssueInput{
			Method: http.MethodPut, Path: issueDeployment, APIVersion: controllerDeploymentAPIVersion,
			ContentType: "application/json", Body: fixtureDeployment(t),
		},
	}
	if edit != nil {
		edit(&in)
	}
	data, err := json.Marshal(in)
	require.NoError(t, err)
	return string(data)
}

func controllerIssueRequest(ctx context.Context, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, issuePathBase+BasePath+ControllerIssuePath+"?api-version="+APIVersion, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req.WithContext(ctx)
}

func controllerCtx(ctx context.Context) context.Context {
	return authz.WithIdentity(ctx, authz.Identity{Component: "controller", Namespace: "radius-system"})
}

func serveIssue(t *testing.T, runtime *Runtime, issuer controllerIssuer, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	controllerIssueHandler(runtime, issuer).ServeHTTP(recorder, req)
	return recorder
}

func issueErrorCode(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct{ Code string } `json:"error"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body), recorder.Body.String())
	return body.Error.Code
}

func TestControllerIssueEnforceReturnsRecordForExactRequest(t *testing.T) {
	expires := time.Date(2026, 11, 5, 1, 0, 0, 0, time.UTC)
	issuer := &fakeIssuer{record: &model.Record{ID: "00000000-0000-4000-8000-0000000000aa", ExpiresAt: expires}}
	runtime := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce})
	recorder := serveIssue(t, runtime, issuer, controllerIssueRequest(controllerCtx(t.Context()), issueBody(t, nil)))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var out ControllerIssueResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &out))
	require.Equal(t, issuer.record.ID, out.RecordID)
	require.True(t, expires.Equal(*out.ExpiresAt))
	require.False(t, out.DryRun)
	require.Equal(t, model.ObjectKey{Group: "radapp.io", Kind: "DeploymentTemplate", Namespace: "team-a", Name: "web", UID: sourceUID}, issuer.source)

	// The authority plans the same input the controller will PUT, so the
	// returned hash equals the hash of that PUT as UCP will receive it.
	put := httptest.NewRequest(http.MethodPut, issuePathBase+issueDeployment+"?api-version="+controllerDeploymentAPIVersion, bytes.NewReader(fixtureDeployment(t)))
	put.Header.Set("Content-Type", "application/json")
	put.Header.Set("User-Agent", "radius-controller")
	put.Header.Set("Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	sent, err := model.InputFromRequest(put, issuePathBase, model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	sentHash, err := sent.Hash()
	require.NoError(t, err)
	planned, err := model.InputFromRequest(issuer.request, "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	plannedHash, err := planned.Hash()
	require.NoError(t, err)
	require.Equal(t, sentHash, plannedHash)
	require.Equal(t, sentHash, out.InputHash)
}

func TestControllerIssueRejectsInvalidRequests(t *testing.T) {
	runtime := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce})
	tests := map[string]func(*ControllerIssueRequest){
		"missing uid":   func(in *ControllerIssueRequest) { in.Source.UID = "" },
		"post method":   func(in *ControllerIssueRequest) { in.Request.Method = http.MethodPost },
		"delete method": func(in *ControllerIssueRequest) { in.Request.Method = http.MethodDelete },
		"api version":   func(in *ControllerIssueRequest) { in.Request.APIVersion = "2022-01-01" },
		"content type":  func(in *ControllerIssueRequest) { in.Request.ContentType = "text/plain" },
		"empty body":    func(in *ControllerIssueRequest) { in.Request.Body = nil },
		"invalid body":  func(in *ControllerIssueRequest) { in.Request.Body = []byte("{") },
		"escaped path": func(in *ControllerIssueRequest) {
			in.Request.Path = issueScope + "/providers/Microsoft.Resources/deployments/a%2Fb"
		},
		"not a deployment": func(in *ControllerIssueRequest) { in.Request.Path = authorityTarget },
		"another template's deployment": func(in *ControllerIssueRequest) {
			in.Request.Path = issueScope + "/providers/Microsoft.Resources/deployments/deploymenttemplate-33333333333343338333333333333333-1"
		},
		"bare prefix":      func(in *ControllerIssueRequest) { in.Request.Path = strings.TrimSuffix(issueDeployment, "1") },
		"deployment child": func(in *ControllerIssueRequest) { in.Request.Path = issueDeployment + "/operations/x" },
		"nested deployment": func(in *ControllerIssueRequest) {
			in.Request.Path = issueScope + "/providers/Microsoft.Resources/deployments/d/providers/Microsoft.Resources/deployments/deploymenttemplate-22222222222242228222222222222222-1"
		},
		"relative path": func(in *ControllerIssueRequest) { in.Request.Path = "planes/radius/local" },
		"unnormalized routing segment": func(in *ControllerIssueRequest) {
			in.Request.Path = strings.Replace(issueDeployment, "/resourcegroups/", "/resourceGroups/", 1)
		},
		"path that needs escaping": func(in *ControllerIssueRequest) {
			in.Request.Path = issueScope + "/providers/Microsoft.Resources/deployments/a{b"
		},
		"suffix with a dot":   func(in *ControllerIssueRequest) { in.Request.Path = issueDeployment + ".x" },
		"suffix with a dash":  func(in *ControllerIssueRequest) { in.Request.Path = issueDeployment + "-x" },
		"suffix too long":     func(in *ControllerIssueRequest) { in.Request.Path = issueDeployment + strings.Repeat("a", 12) },
		"suffix with a query": func(in *ControllerIssueRequest) { in.Request.Path = issueDeployment + "?x=1" },
	}
	bodies := map[string]string{
		"unknown field":         strings.Replace(issueBody(t, nil), `"source":{`, `"source":{"group":"apps",`, 1),
		"asserted bound header": strings.Replace(issueBody(t, nil), `"request":{`, `"request":{"ifMatch":"*",`, 1),
		"route api version":     issueBody(t, nil),
		"oversized request":     strings.Repeat(" ", int(maxRequestBytes)+1),
	}
	for name, edit := range tests {
		bodies[name] = issueBody(t, edit)
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			issuer := &fakeIssuer{}
			req := controllerIssueRequest(controllerCtx(t.Context()), body)
			if name == "route api version" {
				req.URL.RawQuery = "api-version=2020-10-01"
			}
			recorder := serveIssue(t, runtime, issuer, req)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Zero(t, issuer.issued+issuer.previews)
		})
	}
}

const verifyRecordID = "00000000-0000-4000-8000-0000000000aa"

func verifyBody(t *testing.T, edit func(*ControllerIssueRequest)) string {
	t.Helper()
	return issueBody(t, func(in *ControllerIssueRequest) {
		in.Request = ControllerIssueInput{}
		in.Verify = &kubeauthz.SourceVerifyInput{RecordID: verifyRecordID, DeploymentID: issueDeployment}
		if edit != nil {
			edit(in)
		}
	})
}

// A verify request is read-only: it names a record and the confined
// deployment, carries no input, and never starts the enforce epoch.
func TestControllerIssueVerify(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mode   authz.Mode
		edit   func(*ControllerIssueRequest)
		err    error
		nilFn  bool
		status int
		code   string
	}{
		{name: "enforce", mode: authz.ModeEnforce, status: http.StatusOK},
		{name: "dry run", mode: authz.ModeDryRun, status: http.StatusOK},
		{name: "refused", mode: authz.ModeEnforce, err: deny(v1.CodeAuthorizationFailed, http.MethodGet, issueDeployment, nil), status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
		{name: "not retained", mode: authz.ModeEnforce, err: deny(v1.CodeExecutionRecordNotActive, http.MethodGet, issueDeployment, nil), status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		{name: "no issuer", mode: authz.ModeEnforce, nilFn: true, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "carries input", mode: authz.ModeEnforce, edit: func(in *ControllerIssueRequest) { in.Request.Method = http.MethodPut }, status: http.StatusBadRequest},
		{name: "carries a body", mode: authz.ModeEnforce, edit: func(in *ControllerIssueRequest) { in.Request.Body = []byte("{}") }, status: http.StatusBadRequest},
		{name: "preview", mode: authz.ModeEnforce, edit: func(in *ControllerIssueRequest) { in.Preview = true }, status: http.StatusBadRequest},
		{name: "missing uid", mode: authz.ModeEnforce, edit: func(in *ControllerIssueRequest) { in.Source.UID = "" }, status: http.StatusBadRequest},
		{name: "invalid record", mode: authz.ModeEnforce, edit: func(in *ControllerIssueRequest) { in.Verify.RecordID = "../x" }, status: http.StatusBadRequest},
		{name: "unnormalized deployment", mode: authz.ModeEnforce, edit: func(in *ControllerIssueRequest) {
			in.Verify.DeploymentID = strings.Replace(issueDeployment, "/resourcegroups/", "/resourceGroups/", 1)
		}, status: http.StatusBadRequest},
		{name: "another template's deployment", mode: authz.ModeEnforce, edit: func(in *ControllerIssueRequest) {
			in.Verify.DeploymentID = issueScope + "/providers/Microsoft.Resources/deployments/deploymenttemplate-33333333333343338333333333333333-1"
		}, status: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			issuer := &fakeIssuer{activate: true, err: tt.err}
			var served controllerIssuer = issuer
			if tt.nilFn {
				served = nil
			}
			runtime := NewRuntime(RuntimeOptions{ComponentMode: tt.mode})
			recorder := serveIssue(t, runtime, served, controllerIssueRequest(controllerCtx(t.Context()), verifyBody(t, tt.edit)))
			require.Equal(t, tt.status, recorder.Code, recorder.Body.String())
			require.Zero(t, issuer.issued+issuer.previews, "verify neither issues nor previews")
			if tt.code != "" {
				require.Equal(t, tt.code, issueErrorCode(t, recorder))
			}
			if tt.status == http.StatusBadRequest {
				require.Empty(t, issuer.verified)
				return
			}
			if tt.status != http.StatusOK {
				return
			}
			require.Equal(t, []string{verifyRecordID}, issuer.verified)
			require.Equal(t, http.MethodGet, issuer.request.Method)
			require.Equal(t, issueDeployment, issuer.request.URL.Path)
			require.Equal(t, sourceUID, issuer.source.UID)
			var out ControllerIssueResponse
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &out))
			require.Equal(t, ControllerIssueResponse{RecordID: verifyRecordID, Verified: true}, out)
		})
	}
}

func TestControllerIssueErrors(t *testing.T) {
	enforce := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce})
	store, _ := fixture(t)
	isolated := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: store})
	activated := &fakeIssuer{activate: true, record: &model.Record{ID: "r"}}
	var noHost *ControllerHost
	for _, tt := range []struct {
		name    string
		issuer  controllerIssuer
		runtime *Runtime
		ctx     func(context.Context) context.Context
		status  int
		code    string
	}{
		{name: "namespace denied", issuer: &fakeIssuer{err: deny(v1.CodeAuthorizationFailed, "controller/reconcile", authorityScope, nil)}, status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
		{name: "source changed", issuer: &fakeIssuer{err: deny(v1.CodeExecutionRecordNotActive, http.MethodPut, issueDeployment, model.ErrSourceChanged)}, status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		{name: "source deleting", issuer: &fakeIssuer{err: deny(v1.CodeSourceDeleting, http.MethodPut, issueDeployment, ErrSourceDeleting)}, status: http.StatusConflict, code: v1.CodeSourceDeleting},
		{name: "not the controller", issuer: &fakeIssuer{err: deny(v1.CodeInvalidAuthenticationInfo, http.MethodPut, issueDeployment, nil)}, status: http.StatusUnauthorized, code: v1.CodeInvalidAuthenticationInfo},
		{name: "unavailable", issuer: &fakeIssuer{err: ErrControllerAuthorityUnavailable}, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "unknown", issuer: &fakeIssuer{err: errors.New("boom")}, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "malformed", issuer: &fakeIssuer{err: badRequest(ErrMalformedDeployment)}, status: http.StatusBadRequest},
		{name: "missing record", issuer: &fakeIssuer{record: &model.Record{}}, status: http.StatusServiceUnavailable},
		{name: "unverified caller", issuer: &fakeIssuer{}, ctx: func(ctx context.Context) context.Context { return ctx }, status: http.StatusUnauthorized},
		{name: "no host", issuer: noHost, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "no issuer", status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "isolation unavailable", issuer: activated, runtime: isolated, status: http.StatusServiceUnavailable},
		{name: "no store", issuer: activated, status: http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runtime, ctx := enforce, controllerCtx(t.Context())
			if tt.runtime != nil {
				runtime = tt.runtime
			}
			if tt.ctx != nil {
				ctx = tt.ctx(t.Context())
			}
			recorder := serveIssue(t, runtime, tt.issuer, controllerIssueRequest(ctx, issueBody(t, nil)))
			require.Equal(t, tt.status, recorder.Code, recorder.Body.String())
			if tt.code != "" {
				require.Equal(t, tt.code, issueErrorCode(t, recorder))
			}
			if fake, ok := tt.issuer.(*fakeIssuer); ok && tt.status == http.StatusUnauthorized && fake.err == nil {
				require.Zero(t, fake.issued, "an unverified caller never reaches the issuer")
			}
		})
	}
}

func TestControllerIssueModes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mode    authz.Mode
		preview bool
		err     error
		status  int
	}{
		{name: "dry run previews", mode: authz.ModeDryRun, status: http.StatusOK},
		{name: "enforce honors a preview", mode: authz.ModeEnforce, preview: true, status: http.StatusOK},
		{name: "dry run reports would-deny", mode: authz.ModeDryRun, err: deny(v1.CodeAuthorizationFailed, "controller/reconcile", authorityScope, nil), status: http.StatusForbidden},
		{name: "off", status: http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			issuer := &fakeIssuer{activate: true, record: &model.Record{ID: "r"}, err: tt.err}
			var runtime *Runtime
			if tt.mode != "" {
				runtime = NewRuntime(RuntimeOptions{ComponentMode: tt.mode})
			}
			body := issueBody(t, func(in *ControllerIssueRequest) { in.Preview = tt.preview })
			recorder := serveIssue(t, runtime, issuer, controllerIssueRequest(controllerCtx(t.Context()), body))
			require.Equal(t, tt.status, recorder.Code, recorder.Body.String())
			require.Zero(t, issuer.issued, "a preview never issues")
			if tt.status == http.StatusOK {
				var out ControllerIssueResponse
				require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &out))
				require.True(t, out.DryRun)
				require.Empty(t, out.RecordID)
				require.NotEmpty(t, out.InputHash)
				require.Equal(t, 1, issuer.previews)
			}
		})
	}
}

func TestMountControllerIssuanceBesideExecutionAPIs(t *testing.T) {
	router := chi.NewRouter()
	runtime := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce})
	runtime.Mount(router, issuePathBase)
	MountControllerIssuance(router, issuePathBase, runtime, nil)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, controllerIssueRequest(controllerCtx(t.Context()), issueBody(t, nil)))
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code, "a missing host is unavailable, not unrouted")
	require.Equal(t, v1.CodeAuthorizationUnavailable, issueErrorCode(t, recorder))

	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, issuePathBase+BasePath+ControllerIssuePath, nil))
	require.Equal(t, http.StatusMethodNotAllowed, recorder.Code)

	recorder = httptest.NewRecorder()
	status := httptest.NewRequest(http.MethodGet, issuePathBase+BasePath+"/status?api-version="+APIVersion, nil)
	router.ServeHTTP(recorder, status.WithContext(controllerCtx(t.Context())))
	require.Equal(t, http.StatusOK, recorder.Code, "existing execution routes stay reachable")
}

// newIssueHost returns a published host whose sources capture the team-a
// DeploymentTemplate that hostMappings admits.
func newIssueHost(t *testing.T, mode authz.Mode, mappings authz.NamespaceMappings) (*ControllerHost, *hostSourceFixture) {
	t.Helper()
	store, _ := fixture(t)
	sources := newHostSources()
	sources.prov = sourceProvenance()
	sources.prov.Source.Kind = "DeploymentTemplate"
	h := newTestHost(t, store, sources, mode, mappings)
	require.NoError(t, h.publishWith(t.Context(), h.store))
	return h, sources
}

func previewRequest(t *testing.T, body []byte) *http.Request {
	t.Helper()
	req, err := childRequest(t.Context(), model.Input{
		Method: http.MethodPut, Path: issueDeployment, APIVersion: controllerDeploymentAPIVersion,
		ContentType: "application/json", Body: body,
	})
	require.NoError(t, err)
	return req
}

func TestControllerHostIssueVerifiesCallerBeforeActivation(t *testing.T) {
	h, sources := newIssueHost(t, authz.ModeEnforce, hostMappings(1))
	for _, ctx := range []context.Context{
		t.Context(),
		authz.WithIdentity(t.Context(), authz.Identity{Component: "bicep-de", Namespace: "radius-system"}),
		authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "other"}),
	} {
		activated := false
		_, err := h.Issue(ctx, previewRequest(t, fixtureDeployment(t)), sources.prov.Source, func(context.Context) error {
			activated = true
			return nil
		})
		requireAuthorityCode(t, err, v1.CodeInvalidAuthenticationInfo)
		require.False(t, activated, "other callers must not start the enforce epoch")
	}
	require.Zero(t, sources.loads)

	_, err := h.Issue(controllerCtx(t.Context()), previewRequest(t, fixtureDeployment(t)), sources.prov.Source, func(context.Context) error {
		return ErrIsolationUnavailable
	})
	require.ErrorIs(t, err, ErrIsolationUnavailable)
	require.Zero(t, sources.loads, "isolation is checked before any source read")

	unpublished := newTestHost(t, h.store, sources, authz.ModeEnforce, hostMappings(1))
	_, err = unpublished.Issue(controllerCtx(t.Context()), previewRequest(t, fixtureDeployment(t)), sources.prov.Source, func(context.Context) error { return nil })
	require.ErrorIs(t, err, ErrControllerAuthorityUnavailable)
}

// countingWork records that the host reached the deployment preflight.
type countingWork struct{ expands int }

func (w *countingWork) Expand(context.Context, *http.Request) (DeploymentPlan, error) {
	w.expands++
	return DeploymentPlan{}, fmt.Errorf("%w: test stops at preflight", ErrAdapterUnavailable)
}

func (w *countingWork) Callback(context.Context, CallbackWork) (WorkBounds, []authorization.Check, error) {
	return WorkBounds{}, nil, errors.New("controller work makes no callbacks")
}

// The host plans controller work with the runtime's slot key and environment
// reader. Missing either leaves issuance unavailable rather than planning
// without them.
func TestControllerHostWorkRequiresSlotKeyAndEnvironments(t *testing.T) {
	key := bytes.Repeat([]byte{'k'}, MinSlotKeyBytes)
	environments := &fakeEnvironments{}
	for name, tt := range map[string]struct {
		key          []byte
		environments EnvironmentScopes
		preflight    bool
	}{
		"all present":     {key: key, environments: environments, preflight: true},
		"no slot key":     {environments: environments},
		"short slot key":  {key: key[:MinSlotKeyBytes-1], environments: environments},
		"no environments": {key: key},
	} {
		t.Run(name, func(t *testing.T) {
			store, _ := fixture(t)
			sources := newHostSources()
			sources.prov = sourceProvenance()
			sources.prov.Source.Kind = "DeploymentTemplate"
			catalog, err := authorization.NewCatalog(nil)
			require.NoError(t, err)
			work := &countingWork{}
			h, err := NewControllerHost(ControllerHostOptions{
				Store: store, Catalog: catalog, Sources: sources, ClusterID: sourceCluster, Now: time.Now,
				Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system", NamespaceMappings: hostMappings(1)},
				Work:          work, SlotKey: tt.key, Environments: tt.environments,
			})
			require.NoError(t, err)
			require.NoError(t, h.publishWith(t.Context(), h.store))
			require.Equal(t, tt.key, h.authority.authority.options.SlotKey)
			require.Equal(t, tt.environments, h.authority.authority.options.Environments)

			_, err = h.Issue(controllerCtx(t.Context()), previewRequest(t, fixtureDeployment(t)), sources.prov.Source, func(context.Context) error { return nil })
			requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			require.ErrorIs(t, err, ErrAdapterUnavailable)
			if tt.preflight {
				require.Equal(t, 1, work.expands)
			} else {
				require.Zero(t, work.expands, "issuance must not plan without the runtime's slot key and environments")
			}
		})
	}
}

// issuingHost is a published Enforce host whose work resolver plans the
// team-a DeploymentTemplate, so Issue reaches user policy, group creation and
// the record write. f, which may back a runtime on the same store, is the
// host's work and user policy.
type issuingHost struct {
	*ControllerHost
	f       *authorityFixture
	sources *hostSourceFixture
	groups  *recordingGroups
	body    []byte
}

func newIssuingHost(t *testing.T, f *authorityFixture) *issuingHost {
	t.Helper()
	h, sources := newPlanningHost(t, f, authz.ModeEnforce, "radius-system", hostMappings(1))
	groups := &recordingGroups{store: f.store}
	h.authority.groups = groups
	inputs, err := sources.LoadDeploymentInputs(t.Context(), sources.prov)
	require.NoError(t, err)
	body, err := json.Marshal(inputs.Deployment)
	require.NoError(t, err)
	return &issuingHost{ControllerHost: h, f: f, sources: sources, groups: groups, body: body}
}

// newPlanningHost is a published host whose work and user policy are f's, so
// issuance and preview plan the source's deployment.
func newPlanningHost(t *testing.T, f *authorityFixture, mode authz.Mode, namespace string, mappings authz.NamespaceMappings) (*ControllerHost, *hostSourceFixture) {
	t.Helper()
	f.bounds.Recipe = nil
	f.plan.Bounds = f.bounds
	sources := newHostSources()
	sources.prov = sourceProvenance()
	sources.prov.Source.Kind = "DeploymentTemplate"
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	h, err := NewControllerHost(ControllerHostOptions{
		Store: f.store, Catalog: catalog, Sources: sources, ClusterID: sourceCluster, Now: func() time.Time { return *f.now },
		Authorization: authz.Options{Mode: mode, Namespace: namespace, NamespaceMappings: mappings},
		Work:          &controllerWorkFixture{authorityFixture: f, source: sources.prov},
		SlotKey:       bytes.Repeat([]byte{'k'}, MinSlotKeyBytes), Environments: &fakeEnvironments{},
		Policy: f,
	})
	require.NoError(t, err)
	require.NoError(t, h.publishWith(t.Context(), f.store))
	return h, sources
}

func (h *issuingHost) issue(t *testing.T) (*model.Record, error) {
	t.Helper()
	ctx := controllerCtx(t.Context())
	return h.Issue(ctx, deploymentRequest(ctx, deploymentTarget, string(h.body)), h.sources.prov.Source,
		func(context.Context) error { return nil })
}

// bindIssued persists the issued record's root operation for deployment, as
// the runtime's bindLoadedSource leaves it after binding the controller's PUT.
func (h *issuingHost) bindIssued(t *testing.T, record *model.Record, deployment string) {
	t.Helper()
	op := &model.Operation{ID: sourceRootOperationID(record.ID), RecordID: record.ID, Status: model.OperationQueued,
		AsyncOperationID: uuid.NewString(), Origin: model.OriginFor(record.Approval), Approval: model.OperationApproval{ResourceID: strings.ToLower(deployment), Action: "Microsoft.Resources/deployments/write",
			AssignedComponent: adapterControllerComponent, InputHash: "input:v2:sha256:" + strings.Repeat("0", 64)}}
	key, err := model.OperationKey(op.ID)
	require.NoError(t, err)
	_, err = h.f.store.save(t.Context(), key, op, database.WithCreateOnly())
	require.NoError(t, err)
}

// Verify treats the status record ID as a lookup key: it confirms against the
// live source that the controller was issued the record for this template and
// that the record's root operation is this exact deployment.
func TestControllerHostVerifiesBoundDeployment(t *testing.T) {
	other := "33333333-3333-4333-8333-333333333333"
	for name, tt := range map[string]struct {
		unbound bool
		bound   string
		edit    func(t *testing.T, h *issuingHost, record *model.Record) string
		ctx     func(context.Context) context.Context
		code    string
	}{
		"bound":                       {},
		"bound to another deployment": {bound: deploymentTarget + "2", code: v1.CodeAuthorizationFailed},
		"another source's record": {edit: func(_ *testing.T, h *issuingHost, record *model.Record) string {
			h.sources.prov.Source.UID = other
			return record.ID
		}, code: v1.CodeAuthorizationFailed},
		"not a controller record": {edit: func(t *testing.T, h *issuingHost, record *model.Record) string {
			stored, etag, err := h.f.store.GetRecord(t.Context(), record.ID)
			require.NoError(t, err)
			stored.Approval.Submitter = "radius-cli.radius-system.svc"
			key, err := model.RecordKey(record.ID)
			require.NoError(t, err)
			_, err = h.f.store.save(t.Context(), key, stored, database.WithETag(etag))
			require.NoError(t, err)
			return record.ID
		}, code: v1.CodeAuthorizationFailed},
		"revoked before routing": {edit: func(t *testing.T, h *issuingHost, record *model.Record) string {
			_, etag, err := h.f.store.GetRecord(t.Context(), record.ID)
			require.NoError(t, err)
			_, err = h.f.store.EndRecord(t.Context(), record.ID, etag, model.RecordRevoked)
			require.NoError(t, err)
			return record.ID
		}, code: v1.CodeExecutionRecordNotActive},
		"closed": {edit: func(t *testing.T, h *issuingHost, record *model.Record) string {
			_, etag, err := h.f.store.GetRecord(t.Context(), record.ID)
			require.NoError(t, err)
			_, err = h.f.store.EndRecord(t.Context(), record.ID, etag, model.RecordClosed)
			require.NoError(t, err)
			return record.ID
		}},
		"never bound":        {unbound: true, code: v1.CodeExecutionRecordNotActive},
		"retention deleted":  {edit: func(*testing.T, *issuingHost, *model.Record) string { return verifyRecordID }, code: v1.CodeExecutionRecordNotActive},
		"not the controller": {ctx: func(ctx context.Context) context.Context { return ctx }, code: v1.CodeInvalidAuthenticationInfo},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newAuthorityFixture(t)
			h := newIssuingHost(t, f)
			record, err := h.issue(t)
			require.NoError(t, err)
			if !tt.unbound {
				bound := deploymentTarget
				if tt.bound != "" {
					bound = tt.bound
				}
				h.bindIssued(t, record, bound)
			}
			id := record.ID
			if tt.edit != nil {
				id = tt.edit(t, h, record)
			}
			ctx := controllerCtx(t.Context())
			if tt.ctx != nil {
				ctx = tt.ctx(t.Context())
			}
			req := (&http.Request{Method: http.MethodGet, URL: &url.URL{Path: deploymentTarget}}).WithContext(ctx)
			err = h.Verify(ctx, req, h.sources.prov.Source, id)
			if tt.code == "" {
				require.NoError(t, err)
				return
			}
			requireAuthorityCode(t, err, tt.code)
		})
	}
	t.Run("unavailable host", func(t *testing.T) {
		var none *ControllerHost
		err := none.Verify(controllerCtx(t.Context()), &http.Request{URL: &url.URL{Path: deploymentTarget}}, model.ObjectKey{}, verifyRecordID)
		require.ErrorIs(t, err, ErrControllerAuthorityUnavailable)
	})
}

// The host checks live user policy for the namespace principal before it
// creates the source's group or writes a record.
func TestControllerHostIssueChecksUserPolicy(t *testing.T) {
	for name, tt := range map[string]struct {
		denied    bool
		policyErr error
		code      string
	}{
		"allowed":     {},
		"denied":      {denied: true, code: v1.CodeAuthorizationFailed},
		"unavailable": {policyErr: errors.New("policy store unavailable"), code: v1.CodeAuthorizationUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newAuthorityFixture(t)
			h := newIssuingHost(t, f)
			h.f.denied, h.f.policyErr = tt.denied, tt.policyErr
			record, err := h.issue(t)
			if tt.code == "" {
				require.NoError(t, err)
				require.Equal(t, 2, h.f.evaluations, "user policy is evaluated for the plan and for creating the missing group")
				require.Equal(t, []int{0}, h.groups.records, "the group is ensured after policy, before the record")
				subject, err := encodeSubject(namespaceIdentity(h.sources.prov.Namespace.Name).Principal)
				require.NoError(t, err)
				require.Equal(t, subject, record.Approval.Subject)
				return
			}
			require.Nil(t, record)
			requireAuthorityCode(t, err, tt.code)
			require.Empty(t, h.groups.scopes, "no group is created")
			require.Empty(t, activeRecords(t, h.f.store), "no record is written")
		})
	}
}

func TestControllerHostPreview(t *testing.T) {
	sourceChanged := func(s *hostSourceFixture, _ *authorityFixture) {
		s.controllerSourceFixture.err = model.ErrSourceChanged
	}
	specChanged := func(s *hostSourceFixture, _ *authorityFixture) { s.inputErr = model.ErrSourceChanged }
	malformed := func(s *hostSourceFixture, _ *authorityFixture) {
		s.inputErr = fmt.Errorf("%w: duplicate provider key", kubeauthz.ErrInvalidDeploymentInputs)
	}
	readerDown := func(s *hostSourceFixture, _ *authorityFixture) { s.inputErr = errors.New("source API unavailable") }
	otherSource := func(s *hostSourceFixture, _ *authorityFixture) {
		s.prov.Source.UID = "00000000-0000-4000-8000-000000000009"
	}
	cloudScope := func(s *hostSourceFixture, _ *authorityFixture) {
		s.config = &sdkclients.ProviderConfig{
			Deployments: &sdkclients.Deployments{Value: sdkclients.Value{Scope: authorityScope}},
			AWS:         &sdkclients.AWS{Value: sdkclients.Value{Scope: "/planes/aws/aws/accounts/1/regions/us-east-1"}},
		}
	}
	userDenied := func(_ *hostSourceFixture, f *authorityFixture) { f.denied = true }
	userUnavailable := func(_ *hostSourceFixture, f *authorityFixture) { f.policyErr = errors.New("policy store unavailable") }
	preflightDown := func(_ *hostSourceFixture, f *authorityFixture) {
		f.workErr = fmt.Errorf("%w: preflight unavailable", ErrAdapterUnavailable)
	}
	recipe := func(_ *hostSourceFixture, f *authorityFixture) {
		f.plan.Bounds.Recipe = &model.RecipeReference{Reference: "registry/recipe@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	}
	unmappedTarget := func(_ *hostSourceFixture, f *authorityFixture) {
		f.plan.Requests = []Route{{Method: http.MethodPut, Path: "/planes/radius/local/resourceGroups/other/providers/Applications.Core/containers/web"}}
	}
	otherBody := func(b []byte) []byte {
		return bytes.Replace(b, []byte(`"properties":{`), []byte(`"properties":{"mode":"Complete",`), 1)
	}
	for _, tt := range []struct {
		name, caller string
		mode         authz.Mode
		mappings     authz.NamespaceMappings
		// installation is the host's namespace; source is the template's.
		installation, source string
		edit                 func(*hostSourceFixture, *authorityFixture)
		body                 func([]byte) []byte
		status               int
		code                 string
	}{
		{name: "dry run allowed", mode: authz.ModeDryRun, mappings: hostMappings(1)},
		{name: "enforce allowed", mode: authz.ModeEnforce, mappings: hostMappings(1)},
		{name: "unmapped namespace", mode: authz.ModeDryRun, mappings: authz.NamespaceMappings{}, status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
		{name: "other group", mode: authz.ModeDryRun, mappings: hostMappings(1, "/planes/radius/local/resourceGroups/other"), status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
		{name: "not the controller", caller: "bicep-de", mode: authz.ModeDryRun, mappings: hostMappings(1), status: http.StatusUnauthorized, code: v1.CodeInvalidAuthenticationInfo},
		{name: "recreated template", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: sourceChanged, status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		{name: "spec changed after capture", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: specChanged, status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		{name: "malformed source content", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: malformed, status: http.StatusBadRequest},
		{name: "source reader outage", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: readerDown, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "live reader returns another source", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: otherSource, status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded},
		{name: "cloud provider scope", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: cloudScope, status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded},
		{name: "another body", mode: authz.ModeDryRun, mappings: hostMappings(1), body: otherBody, status: http.StatusBadRequest},
		{name: "user policy denies the plan", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: userDenied, status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
		{name: "user policy unavailable", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: userUnavailable, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "preflight unavailable", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: preflightDown, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "unresolved recipe registration", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: recipe, status: http.StatusForbidden, code: v1.CodeGrantScopeExceeded},
		{name: "expanded target outside the mapping", mode: authz.ModeDryRun, mappings: hostMappings(1), edit: unmappedTarget, status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
		{name: "default control-plane source namespace", mode: authz.ModeDryRun, mappings: hostMappings(1), installation: "radius-custom", source: "radius-system", status: http.StatusForbidden, code: v1.CodeAdmissionPolicyDenied},
		{name: "installation source namespace", mode: authz.ModeDryRun, mappings: hostMappings(1), installation: "radius-custom", source: "radius-custom", status: http.StatusForbidden, code: v1.CodeAdmissionPolicyDenied},
	} {
		t.Run(tt.name, func(t *testing.T) {
			installation := cmp.Or(tt.installation, "radius-system")
			f, _ := newAuthorityFixture(t)
			h, sources := newPlanningHost(t, f, tt.mode, installation, tt.mappings)
			source := sources.prov.Source
			if tt.source != "" {
				source.Namespace = tt.source
			}
			if tt.edit != nil {
				tt.edit(sources, f)
			}
			ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: cmp.Or(tt.caller, "controller"), Namespace: installation})
			body := fixtureDeployment(t)
			if tt.body != nil {
				body = tt.body(body)
			}
			err := h.Preview(ctx, previewRequest(t, body), source)
			_, groupErr := f.store.db.Get(t.Context(), authorityScope)
			require.ErrorIs(t, groupErr, &database.ErrNotFound{}, "a preview never creates the group")
			require.Empty(t, activeRecords(t, f.store), "a preview never writes a record")
			if tt.source != "" {
				require.Zero(t, sources.captures+sources.loads, "a control-plane source is refused before it is read")
			}
			if tt.status == 0 {
				require.NoError(t, err)
				require.Equal(t, 2, f.evaluations, "a preview evaluates user policy for the plan and the missing group's creation")
				entries := h.Coverage().entries
				require.Len(t, entries, 1)
				require.Equal(t, source.UID, entries[0].source)
				require.Equal(t, issueDeployment, entries[0].deployment)
				require.Equal(t, authorityScope, entries[0].group)
				require.NotEmpty(t, entries[0].approval.RootInputHash, "coverage pins the previewed input")
				return
			}
			require.Empty(t, h.Coverage().entries, "a failed preview covers nothing")
			require.Error(t, err)
			if _, ok := errors.AsType[*invalidRequestError](err); ok {
				require.Equal(t, http.StatusBadRequest, tt.status)
				return
			}
			recorder := httptest.NewRecorder()
			require.NoError(t, ErrorResponse(t.Context(), err, http.MethodPut, issueDeployment).Apply(t.Context(), recorder, httptest.NewRequest(http.MethodPut, issueDeployment, nil)))
			require.Equal(t, tt.status, recorder.Code, recorder.Body.String())
			require.Equal(t, tt.code, issueErrorCode(t, recorder))
		})
	}
	t.Run("unavailable authority or policy", func(t *testing.T) {
		var none *ControllerHost
		require.ErrorIs(t, none.Preview(controllerCtx(t.Context()), previewRequest(t, fixtureDeployment(t)), model.ObjectKey{}), ErrControllerAuthorityUnavailable)
		h, sources := newIssueHost(t, authz.ModeDryRun, hostMappings(1))
		authority, err := h.Authority()
		require.NoError(t, err)
		err = authority.PreviewSource(controllerCtx(t.Context()), previewRequest(t, fixtureDeployment(t)), sources.prov.Source, nil)
		requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	})
}

type recordingWork struct {
	expands, callbacks int
	body               []byte
}

func (w *recordingWork) Expand(_ context.Context, req *http.Request) (DeploymentPlan, error) {
	w.expands++
	w.body, _ = io.ReadAll(req.Body)
	return DeploymentPlan{}, nil
}

func (w *recordingWork) Callback(context.Context, CallbackWork) (WorkBounds, []authorization.Check, error) {
	w.callbacks++
	return WorkBounds{}, nil, nil
}

func TestControllerSourceWorkBindsRequestToSource(t *testing.T) {
	prov := sourceProvenance()
	prov.Source.Kind = "DeploymentTemplate"
	sourced := context.WithValue(t.Context(), controllerSourceKey{}, prov)
	body := fixtureDeployment(t)
	other := "/planes/radius/local/resourceGroups/other"

	var indented bytes.Buffer
	require.NoError(t, json.Indent(&indented, body, "", "  "))
	for name, tt := range map[string]struct {
		ctx  context.Context
		body []byte
		edit func(*http.Request)
		load error
		want error
	}{
		"matching request":       {ctx: sourced, body: body},
		"reformatted equivalent": {ctx: sourced, body: indented.Bytes()},
		"no source":              {ctx: t.Context(), body: body, want: errControllerWorkUnavailable},
		"source changed":         {ctx: sourced, body: body, load: model.ErrSourceChanged, want: model.ErrSourceChanged},
		"other scope":            {ctx: sourced, body: body, edit: func(r *http.Request) { r.URL.Path = other + "/providers/Microsoft.Resources/deployments/d" }, want: ErrMalformedDeployment},
		"other body":             {ctx: sourced, body: []byte(`{"properties":{"mode":"Incremental"}}`), want: ErrMalformedDeployment},
		"not a put":              {ctx: sourced, body: body, edit: func(r *http.Request) { r.Method = http.MethodPost }, want: ErrMalformedDeployment},
		"no body":                {ctx: sourced, body: body, edit: func(r *http.Request) { r.Body = nil }, want: ErrMalformedDeployment},
		"oversized body": {ctx: sourced, body: body, edit: func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(strings.Repeat(" ", int(model.MaxRoutedBodyBytes)+1)))
		}, want: ErrMalformedDeployment},
	} {
		t.Run(name, func(t *testing.T) {
			inner := &recordingWork{}
			req := previewRequest(t, tt.body)
			if tt.edit != nil {
				tt.edit(req)
			}
			_, err := controllerSourceWork{inner: inner, sources: &controllerSourceFixture{inputErr: tt.load}}.Expand(tt.ctx, req)
			if tt.want != nil {
				require.ErrorIs(t, err, tt.want)
				require.Zero(t, inner.expands)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, inner.expands)
			require.Equal(t, tt.body, inner.body, "the body is restored for the preflight")
		})
	}
	t.Run("unencodable source deployment", func(t *testing.T) {
		inputs := kubeauthz.DeploymentInputs{Scope: authorityScope, Deployment: sdkclients.Deployment{
			Properties: &sdkclients.DeploymentProperties{Parameters: math.Inf(1)},
		}}
		require.ErrorIs(t, bindControllerDeployment(previewRequest(t, body), inputs), ErrMalformedDeployment)
	})
	t.Run("no preflight", func(t *testing.T) {
		_, err := controllerSourceWork{sources: &controllerSourceFixture{}}.Expand(sourced, previewRequest(t, body))
		require.ErrorIs(t, err, ErrAdapterUnavailable)
		_, _, err = controllerSourceWork{sources: &controllerSourceFixture{}}.Callback(sourced, CallbackWork{})
		require.ErrorIs(t, err, ErrAdapterUnavailable)
	})
	t.Run("callback requires source", func(t *testing.T) {
		inner := &recordingWork{}
		work := controllerSourceWork{inner: inner, sources: &controllerSourceFixture{}}
		_, _, err := work.Callback(t.Context(), CallbackWork{})
		require.ErrorIs(t, err, errControllerWorkUnavailable)
		require.Zero(t, inner.callbacks)
		_, _, err = work.Callback(sourced, CallbackWork{})
		require.NoError(t, err)
		require.Equal(t, 1, inner.callbacks)
	})
}

func TestControllerHostSourcesMatchIssuance(t *testing.T) {
	var none *ControllerHost
	require.Nil(t, none.Sources())

	h, sources := newIssueHost(t, authz.ModeEnforce, hostMappings(1))
	got := h.Sources()
	require.Equal(t, adapterControllerComponent, got.Component)
	require.Equal(t, h.authority.authority.options.Controller.ClusterID, got.ClusterID)
	verifier, ok := got.Verifier.(deletionVerifier)
	require.True(t, ok, "the runtime checks stored deletion provenance as issuance does")
	require.Same(t, sources, verifier.sources)
	require.Same(t, h.deletions, verifier.deletions)
	require.Equal(t, adapterControllerComponent, verifier.component)
	require.NoError(t, got.Validate(h.authority.authority.options.Submitter), "the runtime accepts these sources")

	got.Component = "other.radius-system.svc"
	require.Equal(t, adapterControllerComponent, h.Sources().Component, "callers get a copy")
}

func TestControllerIssueWireMatchesRuntime(t *testing.T) {
	require.Equal(t, RecordHeader, kubeauthz.RecordHeader)
	require.Equal(t, AttemptHeader, kubeauthz.AttemptHeader)
	require.Equal(t, APIVersion, kubeauthz.SourceIssueAPIVersion)
	require.Equal(t, BasePath+ControllerIssuePath, kubeauthz.SourceIssuePath)
}

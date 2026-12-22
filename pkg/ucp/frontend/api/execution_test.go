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

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/ucp"
	authapi "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

const executionPathBase = "/apis/api.ucp.dev/v1alpha3"

func executionService(t *testing.T, mode authz.Mode, configured bool) (*Service, http.Handler) {
	t.Helper()
	options := frontendRequestOptions(t, executionPathBase)
	options.Config.Authorization = authz.Options{Mode: mode, Namespace: "radius-system"}
	// The default planes build mTLS downstream transports; the execution routes need none.
	options.Modules = []modules.Initializer{}
	if configured {
		db, err := options.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)
		options.Execution, err = ucp.NewExecutionRuntime(options.Config, db, nil, nil, ucp.ControllerSource{})
		require.NoError(t, err)
		require.NotNil(t, options.Execution)
	}
	service := newIngressTestService(t, options)
	_, err := service.Initialize(t.Context())
	require.NoError(t, err)
	// Route-level tests supply authenticated context below the listener gate.
	// Aggregated transport authentication is exercised in ingress_test.go.
	return service, service.applicationHandler
}

func executionRequest(ctx context.Context, method, path, body string) *http.Request {
	request := httptest.NewRequest(method, executionPathBase+execution.BasePath+path+"?api-version="+execution.APIVersion, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return request.WithContext(ctx)
}

func component(ctx context.Context, name string) context.Context {
	return authz.WithIdentity(ctx, authz.Identity{Namespace: "radius-system", Component: name})
}

func errorCode(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body), recorder.Body.String())
	return body.Error.Code
}

func TestExecutionRoutesOffUnregistered(t *testing.T) {
	options := frontendRequestOptions(t, executionPathBase)
	require.Nil(t, options.Execution, "off mode must not build an execution runtime")
	_, handler := executionService(t, authz.ModeOff, false)

	unknown := httptest.NewRecorder()
	handler.ServeHTTP(unknown, executionRequest(component(t.Context(), "bicep-de"), http.MethodGet, "/unknown", ""))
	require.Equal(t, http.StatusNotFound, unknown.Code)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/status"},
		{http.MethodPost, "/records"},
		{http.MethodPost, "/records/" + uuid.NewString() + "/nested"},
		{http.MethodPost, "/operations/children"},
		{http.MethodPost, "/leases/claim"},
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, executionRequest(component(t.Context(), "bicep-de"), route.method, route.path, "{}"))
		require.Equal(t, unknown.Code, recorder.Code, route.path)
		require.Equal(t, errorCode(t, unknown), errorCode(t, recorder), route.path)
		require.Equal(t, unknown.Header(), recorder.Header(), route.path)
	}
}

func TestExecutionRoutesBehindSharedMiddleware(t *testing.T) {
	t.Setenv("RADIUS_POD_UID", uuid.NewString())
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			service, handler := executionService(t, mode, true)
			internal := service.internalServer(&http.Server{Handler: handler})
			for name, serve := range map[string]http.Handler{"application": handler, "internal": internal.Handler} {
				t.Run(name, func(t *testing.T) {
					recorder := httptest.NewRecorder()
					serve.ServeHTTP(recorder, executionRequest(t.Context(), http.MethodGet, "/status", ""))
					require.Equal(t, http.StatusUnauthorized, recorder.Code, recorder.Body.String())

					recorder = httptest.NewRecorder()
					serve.ServeHTTP(recorder, executionRequest(component(t.Context(), "dynamic-rp"), http.MethodGet, "/status", ""))
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var status execution.Status
					require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &status))
					require.Equal(t, mode, status.Mode)
					require.Contains(t, status.Missing[execution.APIIssueNested], execution.AdapterWork)
					require.Empty(t, status.Missing[execution.APILeases])

					recorder = httptest.NewRecorder()
					serve.ServeHTTP(recorder, executionRequest(component(t.Context(), "bicep-de"), http.MethodPost, "/records/"+uuid.NewString()+"/nested", `{}`))
					require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
					if mode == authz.ModeEnforce {
						require.Equal(t, execution.CodeExecutionAdapterUnavailable, errorCode(t, recorder))
					} else {
						require.Equal(t, execution.CodeExecutionEnforcementRequired, errorCode(t, recorder))
					}
				})
			}

			for name, serve := range map[string]http.Handler{"application": handler, "internal": internal.Handler} {
				recorder := httptest.NewRecorder()
				request := executionRequest(component(t.Context(), "dynamic-rp"), http.MethodGet, "/status", "")
				request.Header.Set("X-Remote-User", "admin")
				serve.ServeHTTP(recorder, request)
				require.Equal(t, http.StatusUnauthorized, recorder.Code, "%s must reject forged request headers", name)
			}
		})
	}
}

// B17's preflight-bound approval is the only way to create a root record, so
// POST /records is not an execution route even in enforce.
func TestExecutionRecordsNotRoutedInEnforce(t *testing.T) {
	t.Setenv("RADIUS_POD_UID", uuid.NewString())
	_, handler := executionService(t, authz.ModeEnforce, true)
	ctx := component(t.Context(), "bicep-de")

	unknown := httptest.NewRecorder()
	handler.ServeHTTP(unknown, executionRequest(ctx, http.MethodPost, "/unknown", "{}"))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, executionRequest(ctx, http.MethodPost, "/records", "{}"))
	require.Equal(t, unknown.Code, recorder.Code, recorder.Body.String())
	require.Equal(t, errorCode(t, unknown), errorCode(t, recorder))
	require.NotContains(t, []string{execution.CodeExecutionAdapterUnavailable, execution.CodeExecutionEnforcementRequired}, errorCode(t, recorder))
}

func TestExecutionRoutesFailClosedWithoutRuntime(t *testing.T) {
	_, handler := executionService(t, authz.ModeEnforce, false)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, executionRequest(component(t.Context(), "dynamic-rp"), http.MethodPost, "/leases/claim", `{}`))
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
	require.Equal(t, execution.CodeExecutionAdapterUnavailable, errorCode(t, recorder))

	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, executionRequest(component(t.Context(), "dynamic-rp"), http.MethodGet, "/status", ""))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var status execution.Status
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &status))
	require.Contains(t, status.Missing[execution.APILeases], execution.AdapterStore)
}

// In user-authorization Enforce the installed frontend's ObserveRequests guard
// answers every nondiscovery request, including the execution APIs and
// callbacks, with 503 AuthorizationUnavailable before the router dispatches it,
// so the runtime's 403 user denial is not reachable through the public
// frontend. The same request without user policy reaches the runtime.
func TestExecutionRoutesUnavailableInUserEnforce(t *testing.T) {
	t.Setenv("RADIUS_POD_UID", uuid.NewString())
	serve := func(t *testing.T, userEnforce bool) (http.Handler, func() string) {
		options := frontendRequestOptions(t, executionPathBase)
		options.Config.Authorization = authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system"}
		options.Modules = []modules.Initializer{}
		db, err := options.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)
		options.Execution, err = ucp.NewExecutionRuntime(options.Config, db, nil, nil, ucp.ControllerSource{})
		require.NoError(t, err)
		if userEnforce {
			_, options.UserAuthorization = frontendRequestPolicy(t, db, authapi.UserAuthorizationModeEnforce)
		}
		service := newIngressTestService(t, options)
		_, err = service.Initialize(t.Context())
		require.NoError(t, err)
		fence := func() string {
			_, etag, err := model.ReadModeFence(t.Context(), db)
			require.NoError(t, err)
			return etag
		}
		return service.applicationHandler, fence
	}
	ctx := component(t.Context(), "dynamic-rp")

	control, controlFence := serve(t, false)
	controlBefore := controlFence()
	recorder := httptest.NewRecorder()
	control.ServeHTTP(recorder, executionRequest(ctx, http.MethodPost, "/leases/claim", `{}`))
	require.Equal(t, v1.CodeAuthorizationUnavailable, errorCode(t, recorder), "without user policy the request reaches the isolation-readiness gate")
	require.Equal(t, controlBefore, controlFence(), "missing isolation verifier must not change the fence")

	handler, fence := serve(t, true)
	before := fence()
	callback := httptest.NewRequest(http.MethodPut, executionPathBase+"/planes/radius/local/resourceGroups/dev/providers/Applications.Core/containers/web?api-version=2023-10-01-preview",
		strings.NewReader(`{"properties":{}}`)).WithContext(component(t.Context(), "bicep-de"))
	callback.Header.Set(execution.RecordHeader, uuid.NewString())
	for name, request := range map[string]*http.Request{
		"status":   executionRequest(ctx, http.MethodGet, "/status", ""),
		"claim":    executionRequest(ctx, http.MethodPost, "/leases/claim", `{}`),
		"callback": callback,
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusServiceUnavailable, recorder.Code, "%s: %s", name, recorder.Body.String())
		require.Equal(t, "AuthorizationUnavailable", errorCode(t, recorder), name)
	}
	require.Equal(t, before, fence(), "no request reached enforce activation")
}

// The controller issuance route is mounted beside the execution APIs and only
// the verified controller reaches it. Without a controller host it is
// unavailable, never unrouted or open.
func TestControllerIssuanceRoute(t *testing.T) {
	t.Setenv("RADIUS_POD_UID", uuid.NewString())
	uid := uuid.NewString()
	body, err := json.Marshal(execution.ControllerIssueRequest{
		Source: execution.ControllerIssueSource{Namespace: "team-a", Name: "web", UID: uid},
		Request: execution.ControllerIssueInput{
			Method: http.MethodPut, Path: "/planes/radius/local/resourcegroups/dev/providers/Microsoft.Resources/deployments/" + kubeauthz.SourceDeploymentPrefix(uid) + "1",
			APIVersion: "2020-10-01", ContentType: "application/json", Body: []byte(`{"properties":{}}`),
		},
	})
	require.NoError(t, err)
	issue := func(ctx context.Context) *http.Request {
		return executionRequest(ctx, http.MethodPost, execution.ControllerIssuePath, string(body))
	}

	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			_, handler := executionService(t, mode, true)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, issue(component(t.Context(), "controller")))
			require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
			require.Equal(t, "AuthorizationUnavailable", errorCode(t, recorder))

			recorder = httptest.NewRecorder()
			handler.ServeHTTP(recorder, issue(t.Context()))
			require.Equal(t, http.StatusUnauthorized, recorder.Code, recorder.Body.String())

			if mode == authz.ModeEnforce {
				recorder = httptest.NewRecorder()
				handler.ServeHTTP(recorder, issue(component(t.Context(), "bicep-de")))
				require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
			}
		})
	}

	t.Run("off", func(t *testing.T) {
		_, handler := executionService(t, authz.ModeOff, false)
		unknown := httptest.NewRecorder()
		handler.ServeHTTP(unknown, executionRequest(component(t.Context(), "controller"), http.MethodPost, "/unknown", string(body)))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, issue(component(t.Context(), "controller")))
		require.Equal(t, unknown.Code, recorder.Code, recorder.Body.String())
	})
}

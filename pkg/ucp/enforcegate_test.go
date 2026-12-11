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

package ucp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/radius-project/radius/pkg/authz/mtls"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

// countingVerifier records how often enforce activation consulted it.
type countingVerifier struct {
	calls int
	err   error
}

func (v *countingVerifier) Verify(context.Context) error {
	v.calls++
	return v.err
}

// openWith returns a gate opener that yields verifier and err.
func openWith(verifier ActivationVerifier, err error) func(context.Context, *Config) (ActivationVerifier, error) {
	return func(context.Context, *Config) (ActivationVerifier, error) { return verifier, err }
}

// neverOpen fails the test if the gate is opened, which happens only in enforce mode.
func neverOpen(t *testing.T) func(context.Context, *Config) (ActivationVerifier, error) {
	return func(context.Context, *Config) (ActivationVerifier, error) {
		t.Error("the revocation gate is opened only in enforce mode")
		return nil, errors.New("unexpected")
	}
}

func TestGateEnforceActivationRunsOnlyWhenAnEpochStarts(t *testing.T) {
	t.Parallel()
	raw := inmemory.NewClient()
	verifier := &countingVerifier{err: errors.New("provider credentials not revoked")}
	db := GateEnforceActivation(raw, verifier)
	store := execution.NewStore(db, nil)
	// activate runs one activation and checks its error and the verifier's running call count.
	activate := func(s *execution.Store, wantErr string, wantCalls int) uint64 {
		t.Helper()
		epoch, err := s.ActivateEnforce(t.Context())
		if wantErr == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, wantErr)
		}
		require.Equal(t, wantCalls, verifier.calls)
		return epoch
	}

	activate(store, "provider credentials not revoked", 1)
	_, _, err := model.ReadModeFence(t.Context(), raw)
	require.ErrorIs(t, err, &database.ErrNotFound{}, "a failed gate must not write the fence")

	verifier.err = nil
	require.Equal(t, uint64(1), activate(store, "", 2))

	// Reusing the active epoch writes nothing, so the per-request path never runs the gate.
	verifier.err = errors.New("must not be consulted")
	for range 3 {
		require.Equal(t, uint64(1), activate(store, "", 2))
	}

	// Publishing the non-enforce latch and other saves pass through without the gate.
	fence, err := model.PublishNonEnforce(t.Context(), db)
	require.NoError(t, err)
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/applications/a"}, Data: map[string]any{}}))
	require.Equal(t, 2, verifier.calls)

	// Resuming enforce after the confirmed latch starts a new epoch, so the gate runs again.
	confirmed := execution.NewStore(db, nil).WithNonEnforceConfirmation(fence.NonEnforceToken)
	activate(confirmed, "must not be consulted", 3)
	current, _, err := model.ReadModeFence(t.Context(), raw)
	require.NoError(t, err)
	require.Equal(t, model.FenceNonEnforce, current.Mode, "a failed gate must leave the latch in place")

	verifier.err = nil
	require.Equal(t, fence.Epoch+1, activate(confirmed, "", 4))

	verifier.err = errors.New("closed")
	err = db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: model.FenceKey()}, Data: "not a fence"})
	require.ErrorContains(t, err, "closed", "an undecodable fence write is treated as an activation")
	require.Equal(t, 5, verifier.calls)
}

func TestExecutionDatabaseGatesOnlyEnforce(t *testing.T) {
	t.Parallel()
	raw := inmemory.NewClient()
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		config := &Config{Authorization: authz.Options{Mode: mode}}
		db, verifier, err := executionDatabase(t.Context(), config, raw, neverOpen(t))
		require.NoError(t, err)
		require.Same(t, raw, db)
		require.Nil(t, verifier)
	}

	// TestExecutionServicesGateOnlyEnforce covers enforce startup failing when the gate cannot open.
	verifier := &countingVerifier{err: errors.New("revocation incomplete")}
	db, opened, err := executionDatabase(t.Context(), &Config{Authorization: authz.Options{Mode: authz.ModeEnforce}}, raw, openWith(verifier, nil))
	require.NoError(t, err)
	require.Same(t, verifier, opened)
	_, err = execution.NewStore(db, nil).ActivateEnforce(t.Context())
	require.ErrorContains(t, err, "revocation incomplete")
	require.Equal(t, 1, verifier.calls)
}

func TestIsolationReadinessCachesOnlySuccess(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	verifier := &countingVerifier{}
	ready := IsolationReadiness(verifier, 5*time.Second, func() time.Time { return now })

	require.NoError(t, ready(t.Context()))
	now = now.Add(4 * time.Second)
	require.NoError(t, ready(t.Context()))
	require.Equal(t, 1, verifier.calls, "a recent success is reused")

	now = now.Add(time.Second)
	verifier.err = errors.New("applications_rp can log in")
	require.ErrorContains(t, ready(t.Context()), "applications_rp can log in", "a success expires after the interval")
	require.ErrorContains(t, ready(t.Context()), "applications_rp can log in")
	require.Equal(t, 3, verifier.calls, "a failure is never cached")

	verifier.err = nil
	require.NoError(t, ready(t.Context()))
	require.Equal(t, 4, verifier.calls)
	require.Error(t, IsolationReadiness(nil, time.Second, time.Now)(t.Context()), "no verifier fails closed")
}

// isolatedExecutionConfig enables every execution adapter, including deployment approval's work
// adapter, so only isolation readiness decides whether a request passes the runtime's gate.
func isolatedExecutionConfig(t *testing.T, mode authz.Mode) *Config {
	t.Helper()
	config := &Config{Authorization: authz.Options{
		Mode: mode, TLSProvider: authz.TLSProviderExternal,
		Namespace: "radius-test", TokenDirectory: t.TempDir(),
	}}
	for _, receiver := range append(authenticatedDownstreams, "bicep-de") {
		require.NoError(t, os.Mkdir(filepath.Join(config.Authorization.TokenDirectory, receiver), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(config.Authorization.TokenDirectory, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
	}
	config.Routing.AuthenticateDeploymentEngine = true
	config.Initialization.Planes = []Plane{{ID: "/planes/radius/local", Properties: PlaneProperties{
		ResourceProviders: map[string]string{"Microsoft.Resources": "http://bicep-de.radius-test.svc:6443"},
	}}}
	config.KubernetesCallerAuthentication = &authorization.KubernetesRequestHeaderOptions{KubernetesIssuer: "kubernetes:cluster.local"}
	return config
}

// claimMalformed sends a lease claim with an invalid body. The runtime checks isolation before it
// validates the body, so 400 means the request passed the isolation gate.
func claimMalformed(t *testing.T, runtime *execution.Runtime) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	runtime.Mount(router, "")
	req := httptest.NewRequest(http.MethodPost, execution.BasePath+"/leases/claim?api-version="+execution.APIVersion, strings.NewReader("{}"))
	req = req.WithContext(authz.WithIdentity(t.Context(), authz.Identity{Component: "dynamic-rp", Namespace: "radius-test"}))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// approveNonCanonical asks for approval of a deployment PUT whose caller spelling is not the
// canonical escaping. The runtime checks isolation before the route, so 409
// OperationInputMismatch means the request passed the isolation gate.
func approveNonCanonical(t *testing.T, runtime *execution.Runtime) *httptest.ResponseRecorder {
	t.Helper()
	const target = "/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/app"
	req := httptest.NewRequest(http.MethodPut, "http://bicep-de"+target+"?api-version=2020-10-01", strings.NewReader(`{"properties":{"mode":"Incremental","template":{"resources":{}}}}`))
	escaped := strings.Replace(req.URL.EscapedPath(), "/deployments/app", "/deployments/%61pp", 1)
	rec := httptest.NewRecorder()
	out, response := runtime.BindProxyRequest(req, escaped)
	if response == nil {
		require.NotNil(t, out)
		rec.Code = http.StatusOK
		return rec
	}
	require.NoError(t, response.Apply(t.Context(), rec, httptest.NewRequest(http.MethodPut, "/", nil)))
	return rec
}

// UCP's production construction gives the execution runtime the provider revocation gate as its
// isolation readiness check, so enforce execution mutations and deployment approvals serve only
// while provider write isolation verifies.
func TestExecutionServicesWireIsolationReadiness(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		verifier ActivationVerifier
		ready    bool
	}{
		"verifier passes": {verifier: &countingVerifier{}, ready: true},
		"verifier fails":  {verifier: &countingVerifier{err: errors.New("applications_rp can log in")}},
		"verifier absent": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			config := isolatedExecutionConfig(t, authz.ModeEnforce)
			runtime, err := newExecutionServices(t.Context(), config, inmemory.NewClient(), nil, nil, nil, openWith(tc.verifier, nil))
			require.NoError(t, err)
			require.NoError(t, runtime.Missing(execution.APIIssue), "only isolation may decide the outcome")

			claim, approval := claimMalformed(t, runtime), approveNonCanonical(t, runtime)
			if tc.ready {
				require.Equal(t, http.StatusBadRequest, claim.Code, claim.Body.String())
				require.Equal(t, http.StatusConflict, approval.Code, approval.Body.String())
				require.Contains(t, approval.Body.String(), "OperationInputMismatch")
				require.Equal(t, 1, tc.verifier.(*countingVerifier).calls, "a success is reused within the interval")
				return
			}
			for _, rec := range []*httptest.ResponseRecorder{claim, approval} {
				require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), "AuthorizationUnavailable")
			}
		})
	}
}

// Outside enforce mode the gate is not opened, so off and dry-run behave as before; in enforce a
// failure to open the gate still stops startup.
func TestExecutionServicesGateOnlyEnforce(t *testing.T) {
	t.Parallel()
	runtime, err := newExecutionServices(t.Context(), isolatedExecutionConfig(t, authz.ModeOff), inmemory.NewClient(), nil, nil, nil, neverOpen(t))
	require.NoError(t, err)
	require.Nil(t, runtime)

	runtime, err = newExecutionServices(t.Context(), isolatedExecutionConfig(t, authz.ModeDryRun), inmemory.NewClient(), nil, nil, nil, neverOpen(t))
	require.NoError(t, err)
	require.NotNil(t, runtime)
	require.NotContains(t, claimMalformed(t, runtime).Body.String(), "AuthorizationUnavailable", "dry-run mutations report that enforcement is required")
	require.Equal(t, http.StatusOK, approveNonCanonical(t, runtime).Code, "dry-run previews a deployment and forwards it")

	_, err = newExecutionServices(t.Context(), isolatedExecutionConfig(t, authz.ModeEnforce), inmemory.NewClient(), nil, nil, nil, openWith(nil, errors.New("no kubernetes config")))
	require.ErrorContains(t, err, "no kubernetes config")
}

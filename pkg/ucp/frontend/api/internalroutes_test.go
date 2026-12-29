// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

// B13's execution APIs mount on the shared router, while data access and the credential broker are
// dispatched only by the internal listener. Enforce authenticates every aggregated request before
// dispatch. Data access and the broker are served only in enforce, and in dryRun the broker paths
// answer 503 rather than falling through.
func TestInternalRoutesCoexist(t *testing.T) {
	t.Setenv("RADIUS_POD_UID", uuid.NewString())
	routes := []struct {
		name, method, path string
		aggregated         bool
	}{
		{"execution", http.MethodGet, execution.BasePath + "/status?api-version=" + execution.APIVersion, true},
		{"execution lease", http.MethodPost, execution.BasePath + "/leases/claim?api-version=" + execution.APIVersion, true},
		{"data access", http.MethodPost, dataaccess.Path + "/claim", false},
		{"data access authority", http.MethodPost, dataaccess.Path + "/authority", false},
		{"credential broker", http.MethodPost, credentialbroker.AWSTokenPath, false},
	}
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			options := brokerTestOptions(t, mode, brokerIssuers(true, false), ucp.AuthUCPCredential)
			db, err := options.DatabaseProvider.GetClient(t.Context())
			require.NoError(t, err)
			options.Execution, err = ucp.NewExecutionRuntime(options.Config, db, nil, nil, ucp.ControllerSource{})
			require.NoError(t, err)
			s := newIngressTestService(t, options)
			aggregation, err := s.Initialize(t.Context())
			require.NoError(t, err)
			require.NoError(t, s.initializeDataAccess(t.Context()))
			require.NoError(t, s.initializeCredentialBroker(t.Context()))
			internal := s.internalServer(aggregation)

			for _, route := range routes {
				for name, handler := range map[string]http.Handler{"aggregation": aggregation.Handler, "internal": internal.Handler} {
					w := postJSON(handler, route.method, route.path, `{}`)
					internalOnly := !route.aggregated && name == "internal"
					want := http.StatusNotFound
					switch {
					case name == "aggregation" && mode == authz.ModeEnforce,
						route.aggregated && mode != authz.ModeOff, internalOnly && mode == authz.ModeEnforce:
						want = http.StatusUnauthorized
					case internalOnly && mode == authz.ModeDryRun && route.name == "credential broker":
						want = http.StatusServiceUnavailable
					}
					require.Equal(t, want, w.Code, "%s via %s: %s", route.name, name, w.Body.String())
				}
			}
		})
	}
}

func TestDataAccessStartup(t *testing.T) {
	config := func(namespace, backend string) *ucp.Config {
		c := &ucp.Config{Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: namespace}}
		if backend != "" {
			c.Routing.ComponentOwners = []execution.ComponentOwnership{{Component: "applications-rp.radius-system.svc", Namespaces: []string{"Applications.Core"}}}
			c.DataAccess.Backends = []ucp.DataAccessBackend{{Component: backend, Database: databaseprovider.Options{Provider: databaseprovider.TypeInMemory}}}
		}
		return c
	}
	t.Run("component routes", func(t *testing.T) {
		s := NewService(identityTestOptions(t, config("radius-system", "applications-rp.radius-system.svc"), nil))
		require.NoError(t, s.initializeDataAccess(t.Context()))
		for _, path := range []string{"/list", "/owned/get", "/status/delete"} {
			require.Equal(t, http.StatusUnauthorized, postJSON(s.dataAccess, http.MethodPost, dataaccess.Path+path, `{}`).Code, path)
		}
	})
	t.Run("without backends", func(t *testing.T) {
		require.NoError(t, NewService(identityTestOptions(t, config("radius-system", ""), nil)).initializeDataAccess(t.Context()))
	})
	t.Run("missing trusted namespace", func(t *testing.T) {
		require.Error(t, NewService(identityTestOptions(t, config("", ""), nil)).initializeDataAccess(t.Context()))
	})
	t.Run("UCP as a backend", func(t *testing.T) {
		s := NewService(identityTestOptions(t, config("radius-system", "ucp.radius-system.svc"), nil))
		require.ErrorContains(t, s.initializeDataAccess(t.Context()), "UCP")
	})
}

func TestDataAccessDispatchCapturesAggregationBoundary(t *testing.T) {
	service := NewService(identityTestOptions(t, &ucp.Config{Authorization: authz.Options{Mode: authz.ModeOff}}, nil))
	aggregation := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })}
	internal := service.internalServer(aggregation)
	shared := aggregation.Handler
	aggregation.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(mtls.AggregationPodUIDHeader, "aggregation-only")
		shared.ServeHTTP(w, r)
	})
	out := httptest.NewRecorder()
	internal.Handler.ServeHTTP(out, httptest.NewRequest("GET", "/test", nil))
	require.Equal(t, http.StatusNoContent, out.Code)
	require.Empty(t, out.Header().Get(mtls.AggregationPodUIDHeader))
}

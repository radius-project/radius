// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package api

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

// B13's execution APIs mount on the shared router, while data access and the credential broker are
// dispatched only by the internal listener. Outside off mode the execution APIs reach their handler,
// which rejects an unauthenticated caller; data access and the broker are served only in enforce,
// and in dryRun the broker paths answer 503 rather than falling through. In enforce, caller admission
// rejects an unverified aggregation caller before dispatch, so a verified proxy confirms the
// internal-only routes stay unrouted on the aggregation listener.
func TestInternalRoutesCoexist(t *testing.T) {
	t.Setenv("RADIUS_POD_UID", uuid.NewString())
	caFile, proxy := frontendProxyCertificate(t, "front-proxy-client")
	leaf, err := x509.ParseCertificate(proxy.Certificate[0])
	require.NoError(t, err)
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
			options.Config.CallerAuthentication = &authorization.RequestHeaderOptions{
				CAFile: caFile, AllowedNames: []string{"front-proxy-client"}, KubernetesIssuer: "kubernetes:test-cluster",
			}
			options.Config.Server.TLSCertificateDirectory = t.TempDir()
			db, err := options.DatabaseProvider.GetClient(t.Context())
			require.NoError(t, err)
			options.Execution, err = ucp.NewExecutionRuntime(options.Config, db, nil, nil, ucp.ControllerSource{})
			require.NoError(t, err)
			s := NewService(options)
			aggregation, err := s.Initialize(t.Context())
			require.NoError(t, err)
			require.NoError(t, s.initializeDataAccess(t.Context()))
			require.NoError(t, s.initializeCredentialBroker(t.Context()))
			internal := s.internalServer(aggregation)

			for _, route := range routes {
				for name, handler := range map[string]http.Handler{"aggregation": aggregation.Handler, "internal": internal.Handler} {
					w := httptest.NewRecorder()
					r := httptest.NewRequest(route.method, route.path, strings.NewReader(`{}`))
					r.Header.Set("Content-Type", "application/json")
					handler.ServeHTTP(w, r)
					internalOnly := !route.aggregated && name == "internal"
					want := http.StatusNotFound
					switch {
					case route.aggregated && mode != authz.ModeOff, internalOnly && mode == authz.ModeEnforce,
						name == "aggregation" && mode == authz.ModeEnforce:
						want = http.StatusUnauthorized
					case internalOnly && mode == authz.ModeDryRun && route.name == "credential broker":
						want = http.StatusServiceUnavailable
					}
					require.Equal(t, want, w.Code, "%s via %s: %s", route.name, name, w.Body.String())
				}
				if route.aggregated {
					continue
				}
				w := httptest.NewRecorder()
				r := httptest.NewRequest(route.method, route.path, strings.NewReader(`{}`))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Remote-User", "alice")
				r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}
				aggregation.Handler.ServeHTTP(w, r)
				require.Equal(t, http.StatusNotFound, w.Code, "%s via verified proxy: %s", route.name, w.Body.String())
			}
		})
	}
}

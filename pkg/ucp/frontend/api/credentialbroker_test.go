// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
)

func brokerIssuers(aws, azure bool) ucp.CredentialBrokerConfig {
	return ucp.CredentialBrokerConfig{AWS: &ucp.CredentialIssuerConfig{Enabled: aws}, Azure: &ucp.CredentialIssuerConfig{Enabled: azure}}
}

func brokerTestOptions(t *testing.T, mode authz.Mode, broker ucp.CredentialBrokerConfig, authMethod string) *ucp.Options {
	t.Helper()
	options := identityTestOptions(t, &ucp.Config{
		Authorization:    authz.Options{Mode: mode, Namespace: "radius-system"},
		CredentialBroker: broker,
		Identity:         ucp.IdentityConfig{AuthMethod: authMethod},
	}, nil)
	conn, err := sdk.NewDirectConnection("http://localhost:9443/apis/api.ucp.dev/v1alpha3")
	require.NoError(t, err)
	options.UCP = conn
	return options
}

func postBroker(handler http.Handler, path string) int {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{}`))
	r.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(w, r)
	return w.Code
}

func TestCredentialBrokerInternalRegistration(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			s := NewService(brokerTestOptions(t, mode, brokerIssuers(true, true), ucp.AuthUCPCredential))
			require.NoError(t, s.initializeCredentialBroker(t.Context()))
			aggregation := &http.Server{Handler: http.NotFoundHandler()}
			internal := s.internalServer(aggregation)
			for _, path := range []string{credentialbroker.AWSTokenPath, credentialbroker.AzureTokenPath} {
				switch mode {
				case authz.ModeOff:
					require.Nil(t, s.credentialBroker)
					require.Equal(t, http.StatusNotFound, postBroker(internal.Handler, path))
				case authz.ModeDryRun:
					// The paths are reserved in dryRun but refuse rather than issue.
					require.Nil(t, s.credentialBroker)
					require.Equal(t, http.StatusServiceUnavailable, postBroker(internal.Handler, path))
				default:
					// The holder check runs first and rejects a caller with no verified identity.
					require.Equal(t, http.StatusUnauthorized, postBroker(internal.Handler, path))
				}
				// The broker is never reachable through the aggregated API server.
				require.Equal(t, http.StatusNotFound, postBroker(aggregation.Handler, path))
			}
		})
	}
}

func TestCredentialBrokerWithoutEnabledIssuersIsNotServed(t *testing.T) {
	s := NewService(brokerTestOptions(t, authz.ModeEnforce, brokerIssuers(false, false), ucp.AuthDefault))
	require.NoError(t, s.initializeCredentialBroker(t.Context()))
	require.Nil(t, s.credentialBroker)
	internal := s.internalServer(&http.Server{Handler: http.NotFoundHandler()})
	require.Equal(t, http.StatusServiceUnavailable, postBroker(internal.Handler, credentialbroker.AWSTokenPath))
	require.Equal(t, http.StatusServiceUnavailable, postBroker(internal.Handler, credentialbroker.AzureTokenPath))
}

func TestCredentialBrokerConfigFailsStartup(t *testing.T) {
	cases := []struct {
		name       string
		broker     ucp.CredentialBrokerConfig
		authMethod string
		namespace  string
	}{
		{name: "missing broker config", broker: ucp.CredentialBrokerConfig{}, authMethod: ucp.AuthUCPCredential},
		{name: "missing AWS issuer config", broker: ucp.CredentialBrokerConfig{Azure: &ucp.CredentialIssuerConfig{}}, authMethod: ucp.AuthUCPCredential},
		{name: "missing Azure issuer config", broker: ucp.CredentialBrokerConfig{AWS: &ucp.CredentialIssuerConfig{}}, authMethod: ucp.AuthUCPCredential},
		{name: "AWS issuer without registered credentials", broker: brokerIssuers(true, false), authMethod: ucp.AuthDefault},
		{name: "Azure issuer without registered credentials", broker: brokerIssuers(false, true), authMethod: ""},
		{name: "missing trusted namespace", broker: brokerIssuers(true, true), authMethod: ucp.AuthUCPCredential, namespace: "-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := brokerTestOptions(t, authz.ModeEnforce, tc.broker, tc.authMethod)
			if tc.namespace == "-" {
				options.Config.Authorization.Namespace = ""
			}
			require.Error(t, NewService(options).initializeCredentialBroker(t.Context()))
		})
	}
}

// DryRun binds no execution records, so like off it builds no broker and ignores its configuration.
func TestCredentialBrokerIgnoresMissingConfigOutsideEnforceMode(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		s := NewService(brokerTestOptions(t, mode, ucp.CredentialBrokerConfig{}, ucp.AuthDefault))
		require.NoError(t, s.initializeCredentialBroker(t.Context()))
		require.Nil(t, s.credentialBroker)
	}
}

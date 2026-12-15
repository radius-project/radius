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

package config

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

func Test_NewDataAccessClientFromUCPConfig(t *testing.T) {
	certDir, tokenDir, _ := writeCertificate(t, "ucp")
	on := func(mode authz.Mode) authz.Options {
		return authz.Options{Mode: mode, CertificateDirectory: certDir, TokenDirectory: tokenDir, Namespace: "radius-system"}
	}
	direct := func(endpoint string) *UCPOptions {
		return &UCPOptions{Kind: UCPConnectionKindDirect, Direct: &UCPDirectConnectionOptions{Endpoint: endpoint}}
	}

	tests := []struct {
		name          string
		option        *UCPOptions
		authorization authz.Options
		wantNil       bool
		wantErr       string
	}{
		{name: "off returns no client", option: direct("http://localhost:9000/apis/api.ucp.dev/v1alpha3"), wantNil: true},
		{name: "off kubernetes returns no client", option: &UCPOptions{Kind: UCPConnectionKindKubernetes}, wantNil: true},
		{name: "enforce direct path is reduced to origin", option: direct("https://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3"), authorization: on(authz.ModeEnforce)},
		{name: "dryRun returns no client", option: direct("https://ucp.radius-system.svc:9444"), authorization: on(authz.ModeDryRun), wantNil: true},
		{name: "dryRun kubernetes returns no client", option: &UCPOptions{Kind: UCPConnectionKindKubernetes}, authorization: on(authz.ModeDryRun), wantNil: true},
		{name: "enforce kubernetes has no internal endpoint", option: &UCPOptions{Kind: UCPConnectionKindKubernetes}, authorization: on(authz.ModeEnforce), wantErr: "requires a direct UCP connection"},
		{name: "enforce missing endpoint", option: &UCPOptions{Kind: UCPConnectionKindDirect}, authorization: on(authz.ModeEnforce), wantErr: ".ucp.direct.endpoint is required"},
		{name: "enforce http rejected", option: direct("http://ucp.radius-system.svc:9444"), authorization: on(authz.ModeEnforce), wantErr: "scheme must match"},
		{name: "enforce userinfo rejected", option: direct("https://user@ucp.radius-system.svc:9444/apis"), authorization: on(authz.ModeEnforce), wantErr: "must not carry credentials, query, or fragment"},
		{name: "enforce query rejected", option: direct("https://ucp.radius-system.svc:9444/apis?x=1"), authorization: on(authz.ModeEnforce), wantErr: "must not carry credentials, query, or fragment"},
		{name: "enforce missing token", option: direct("https://ucp.radius-system.svc:9444"), authorization: authz.Options{Mode: authz.ModeEnforce, CertificateDirectory: certDir, TokenDirectory: t.TempDir(), Namespace: "radius-system"}, wantErr: "token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewDataAccessClientFromUCPConfig(tt.option, tt.authorization)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, client)
				return
			}
			require.NoError(t, err)
			if tt.wantNil {
				require.Nil(t, client)
				return
			}
			require.NotNil(t, client)
		})
	}
}

// The configured business endpoint carries the UCP API path; data access
// must call the internal route at the origin, with this component's token.
func Test_NewDataAccessClientFromUCPConfig_CallsOrigin(t *testing.T) {
	_, tokenDir, _ := writeCertificate(t, "ucp")
	var path, bearer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, bearer = r.URL.Path, r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"NotFound","message":"missing"}}`))
	}))
	defer server.Close()

	client, err := NewDataAccessClientFromUCPConfig(
		&UCPOptions{Kind: UCPConnectionKindDirect, Direct: &UCPDirectConnectionOptions{Endpoint: server.URL + "/apis/api.ucp.dev/v1alpha3"}},
		authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokenDir, Namespace: "radius-system"})
	require.NoError(t, err)

	_, err = client.Get(t.Context(), dataaccess.Read{Target: "/planes/radius/local/resourceGroups/g/providers/Applications.Core/containers/c"})
	require.ErrorIs(t, err, &database.ErrNotFound{})
	require.Equal(t, dataaccess.Path+"/get", path)
	require.Equal(t, "Bearer "+testToken, bearer)
}

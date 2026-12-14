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
	// The business connection never supplies the data-access origin.
	endpoint := func(origin string) *UCPOptions {
		return &UCPOptions{Kind: UCPConnectionKindKubernetes, DataAccessEndpoint: origin}
	}
	const origin = "https://ucp.radius-system.svc:9444"

	tests := []struct {
		name          string
		option        *UCPOptions
		authorization authz.Options
		wantNil       bool
		wantErr       string
	}{
		{name: "off returns no client", option: endpoint(origin), wantNil: true},
		{name: "off kubernetes returns no client", option: &UCPOptions{Kind: UCPConnectionKindKubernetes}, wantNil: true},
		{name: "enforce kubernetes business connection with endpoint", option: endpoint(origin), authorization: on(authz.ModeEnforce)},
		{name: "dryRun returns no client", option: endpoint(origin), authorization: on(authz.ModeDryRun), wantNil: true},
		{name: "dryRun without endpoint returns no client", option: &UCPOptions{Kind: UCPConnectionKindKubernetes}, authorization: on(authz.ModeDryRun), wantNil: true},
		{name: "enforce direct business connection with endpoint", option: &UCPOptions{Kind: UCPConnectionKindDirect, Direct: &UCPDirectConnectionOptions{Endpoint: "http://localhost:9000/apis/api.ucp.dev/v1alpha3"}, DataAccessEndpoint: origin}, authorization: on(authz.ModeEnforce)},
		{name: "enforce trailing slash origin", option: endpoint(origin + "/"), authorization: on(authz.ModeEnforce)},
		{name: "enforce nil options", authorization: on(authz.ModeEnforce), wantErr: ".ucp.dataAccessEndpoint is required"},
		{name: "enforce missing endpoint", option: &UCPOptions{Kind: UCPConnectionKindKubernetes}, authorization: on(authz.ModeEnforce), wantErr: ".ucp.dataAccessEndpoint is required"},
		{name: "enforce direct endpoint is not a fallback", option: &UCPOptions{Kind: UCPConnectionKindDirect, Direct: &UCPDirectConnectionOptions{Endpoint: origin}}, authorization: on(authz.ModeEnforce), wantErr: ".ucp.dataAccessEndpoint is required"},
		{name: "enforce http rejected", option: endpoint("http://ucp.radius-system.svc:9444"), authorization: on(authz.ModeEnforce), wantErr: "scheme must match"},
		{name: "enforce path rejected", option: endpoint(origin + "/apis/api.ucp.dev/v1alpha3"), authorization: on(authz.ModeEnforce), wantErr: "must be an origin"},
		{name: "enforce userinfo rejected", option: endpoint("https://user@ucp.radius-system.svc:9444"), authorization: on(authz.ModeEnforce), wantErr: "must be an origin"},
		{name: "enforce query rejected", option: endpoint(origin + "?x=1"), authorization: on(authz.ModeEnforce), wantErr: "must be an origin"},
		{name: "enforce fragment rejected", option: endpoint(origin + "#f"), authorization: on(authz.ModeEnforce), wantErr: "must be an origin"},
		{name: "enforce relative rejected", option: endpoint("ucp.radius-system.svc:9444"), authorization: on(authz.ModeEnforce), wantErr: "must be an origin"},
		{name: "enforce missing token", option: endpoint(origin), authorization: authz.Options{Mode: authz.ModeEnforce, CertificateDirectory: certDir, TokenDirectory: t.TempDir(), Namespace: "radius-system"}, wantErr: "token"},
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

// Data access calls the internal route at the configured origin with this
// component's token, independent of the business connection.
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
		&UCPOptions{Kind: UCPConnectionKindKubernetes, DataAccessEndpoint: server.URL},
		authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokenDir, Namespace: "radius-system"})
	require.NoError(t, err)

	_, err = client.Get(t.Context(), dataaccess.Read{Target: "/planes/radius/local/resourceGroups/g/providers/Applications.Core/containers/c"})
	require.ErrorIs(t, err, &database.ErrNotFound{})
	require.Equal(t, dataaccess.Path+"/get", path)
	require.Equal(t, "Bearer "+testToken, bearer)
}

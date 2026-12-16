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

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

const providerTarget = "/planes/radius/local/resourceGroups/g/providers/Applications.Core/containers/c"

// Data access and the credential broker share the internal origin and its rules.
func Test_ClientsFromUCPConfig(t *testing.T) {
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
			dataAccess, err := NewDataAccessClientFromUCPConfig(tt.option, tt.authorization)
			broker, brokerErr := NewCredentialBrokerClientFromUCPConfig(tt.option, tt.authorization)
			for _, result := range []struct {
				isNil bool
				err   error
			}{{dataAccess == nil, err}, {broker == nil, brokerErr}} {
				if tt.wantErr != "" {
					require.ErrorContains(t, result.err, tt.wantErr)
				} else {
					require.NoError(t, result.err)
				}
				require.Equal(t, tt.wantNil || tt.wantErr != "", result.isNil)
			}
		})
	}
}

// Both clients call their internal route at the configured origin with this
// component's token, independent of the business connection.
func Test_ClientsFromUCPConfig_CallOrigin(t *testing.T) {
	_, tokenDir, _ := writeCertificate(t, "ucp")
	var paths []string
	var bearer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths, bearer = append(paths, r.URL.Path), r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"NotFound","message":"missing"}}`))
	}))
	defer server.Close()
	option := &UCPOptions{Kind: UCPConnectionKindKubernetes, DataAccessEndpoint: server.URL}
	external := authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokenDir, Namespace: "radius-system"}

	client, err := NewDataAccessClientFromUCPConfig(option, external)
	require.NoError(t, err)
	_, err = client.Get(t.Context(), dataaccess.Read{Target: providerTarget})
	require.ErrorIs(t, err, &database.ErrNotFound{})
	require.Equal(t, "Bearer "+testToken, bearer)

	broker, err := NewCredentialBrokerClientFromUCPConfig(option, external)
	require.NoError(t, err)
	_, err = broker.AWSToken(t.Context(), credentialbroker.Grant{})
	require.Error(t, err)
	require.Equal(t, []string{dataaccess.Path + "/get", credentialbroker.AWSTokenPath}, paths)
}

func Test_NewProviderDatabase(t *testing.T) {
	_, tokenDir, _ := writeCertificate(t, "ucp")
	ucp := &UCPOptions{Kind: UCPConnectionKindKubernetes, DataAccessEndpoint: "http://ucp.radius-system.svc:9444"}
	// Unreachable credentials: any attempt to open the backend fails the test.
	postgres := databaseprovider.Options{Provider: databaseprovider.TypePostgreSQL, PostgreSQL: databaseprovider.PostgreSQLOptions{URL: "postgres://applications_rp@127.0.0.1:1/applications_rp?connect_timeout=1"}}
	object := &database.Object{Metadata: database.Metadata{ID: providerTarget}, Data: map[string]any{}}

	store, client, err := NewProviderDatabase(t.Context(), ucp, authz.Options{}, databaseprovider.Options{Provider: databaseprovider.TypeInMemory})
	require.NoError(t, err)
	require.Nil(t, client, "off opens the configured backend")
	require.NoError(t, store.Save(t.Context(), object))

	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		options := authz.Options{Mode: mode, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokenDir, Namespace: "radius-system"}
		store, client, err := NewProviderDatabase(t.Context(), ucp, options, postgres)
		require.NoError(t, err, "%s never opens the backend", mode)
		require.NotNil(t, client)
		// Writes without a held operation are denied locally, never written directly.
		var denied *authz.DeniedError
		require.ErrorAs(t, store.Save(t.Context(), object), &denied)
		require.Equal(t, v1.CodeOperationNotAssigned, denied.Code)

		_, _, err = NewProviderDatabase(t.Context(), &UCPOptions{Kind: UCPConnectionKindKubernetes}, options, postgres)
		require.ErrorContains(t, err, ".ucp.dataAccessEndpoint is required", "%s without an endpoint fails startup", mode)
	}
}

func Test_ProviderProducerQueue(t *testing.T) {
	q := NewProviderProducerQueue()
	require.ErrorIs(t, q.Enqueue(t.Context(), &queue.Message{}), ErrProviderEnqueue)
	_, err := q.Dequeue(t.Context(), queue.QueueClientConfig{})
	require.ErrorIs(t, err, ErrProviderEnqueue)
	require.ErrorIs(t, q.FinishMessage(t.Context(), &queue.Message{}), ErrProviderEnqueue)
	require.ErrorIs(t, q.ExtendMessage(t.Context(), &queue.Message{}), ErrProviderEnqueue)
}

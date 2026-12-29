// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package armauth

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	azcred "github.com/radius-project/radius/pkg/azure/credential"
	ucpconfig "github.com/radius-project/radius/pkg/ucp/config"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/test/testutil"
)

func TestNewArmConfigForAuthorization(t *testing.T) {
	t.Setenv("ARM_AUTH_METHOD", UCPCredentialAuth)
	tokenDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokenDir, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokenDir, "ucp", mtls.TokenFile), []byte("internal"), 0o600))

	var request credentialbroker.AzureTokenRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, credentialbroker.AzureTokenPath, r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(credentialbroker.AzureToken{Token: "brokered", ExpiresOn: time.Now().Add(time.Hour)})
	}))
	defer server.Close()

	tests := []struct {
		name           string
		mode           authz.Mode
		endpoint       string
		wantRegistered bool
		wantErr        string
	}{
		{name: "unset uses the registered credential", mode: "", wantRegistered: true, wantErr: "registered"},
		{name: "off uses the registered credential", mode: authz.ModeOff, wantRegistered: true, wantErr: "registered"},
		{name: "dryRun uses the registered credential", mode: authz.ModeDryRun, wantRegistered: true, wantErr: "registered"},
		{name: "enforce requires the data access endpoint", mode: authz.ModeEnforce, wantErr: ".ucp.dataAccessEndpoint is required"},
		{name: "enforce uses the broker", mode: authz.ModeEnforce, endpoint: server.URL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			authorization := authz.Options{Mode: tt.mode, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokenDir, Namespace: "radius-system"}
			ucp := &ucpconfig.UCPOptions{Kind: ucpconfig.UCPConnectionKindKubernetes, DataAccessEndpoint: tt.endpoint}
			registered := false
			config, err := NewArmConfigForAuthorization(ucp, authorization, func() (*Options, error) {
				registered = true
				return nil, errors.New("registered")
			})
			require.Equal(t, tt.wantRegistered, registered, "only off and dryRun build the registered credential")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.IsType(t, &azcred.BrokeredCredential{}, config.ClientOptions.Cred)

			op := testutil.HeldOperation("/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/c", "write")
			token, err := config.ClientOptions.Cred.GetToken(dataaccess.WithOperation(t.Context(), op), policy.TokenRequestOptions{Scopes: []string{"https://management.core.windows.net//.default"}})
			require.NoError(t, err)
			require.Equal(t, "brokered", token.Token)
			require.Equal(t, credentialbroker.AzureResourceManagerScope, request.Scope)
			require.Equal(t, credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work), request.Grant)
		})
	}
}

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package credentialbroker

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

func testGrant() Grant {
	return NewGrant(
		execution.Envelope{RecordID: "record", OperationID: "operation"},
		execution.Attempt{ID: "attempt", Generation: 3},
		execution.RoutedWork{ResourceID: "/target", Action: "Contoso.Test/widgets/write", Input: execution.Input{
			Method: "PUT", Path: "/target", APIVersion: "2023-10-01-preview", Body: []byte(`{"a":1}`),
		}},
	)
}

func TestGrantRoundTrip(t *testing.T) {
	grant := testGrant()
	work := execution.RoutedWork{ResourceID: "/target", Action: "Contoso.Test/widgets/write", Input: execution.Input{
		Method: "PUT", Path: "/target", APIVersion: "2023-10-01-preview", IfMatch: `"etag"`, IfNoneMatch: "*",
		ContentType: "application/json", SystemData: `{"createdBy":"user"}`, Body: []byte(`{"a":1}`),
		Recipe:           &execution.RecipeReference{Reference: "registry/recipe", Version: "1.0.0", Checksum: "sha256:" + strings.Repeat("a", 64)},
		RecipeParameters: []byte(`{"size":"small"}`),
	}}
	grant = NewGrant(grant.Envelope, grant.Attempt, work)
	require.Equal(t, work, grant.RoutedWork())
	want, err := work.Input.Hash()
	require.NoError(t, err)

	data, err := json.Marshal(grant)
	require.NoError(t, err)
	var decoded Grant
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, grant, decoded)
	got, err := decoded.RoutedWork().Input.Hash()
	require.NoError(t, err)
	require.Equal(t, want, got)

	forced := execution.RoutedWork{ResourceID: "/target", Action: "Contoso.Test/widgets/delete",
		Input: execution.Input{Method: "DELETE", Path: "/target", APIVersion: "2023-10-01-preview", Force: true}}
	data, err = json.Marshal(NewGrant(grant.Envelope, grant.Attempt, forced))
	require.NoError(t, err)
	decoded = Grant{}
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, forced, decoded.RoutedWork(), "a forced delete's grant keeps force")
}

// externalOptions returns external token transport options with the receiver
// token for UCP written under a temporary token directory.
func externalOptions(t *testing.T, token string) authz.Options {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "ucp"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ucp", "token"), []byte(token), 0600))
	return authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: "radius-system", TokenDirectory: dir}
}

func TestClient(t *testing.T) {
	expires := time.Date(2026, 11, 10, 1, 0, 0, 0, time.UTC)
	issued := map[string]any{
		AWSTokenPath:   &AWSToken{AccessKeyID: "ASIA", SecretAccessKey: "s", SessionToken: "t", Expiration: expires, AccountID: "123456789012", Region: "us-west-2"},
		AzureTokenPath: &AzureToken{Token: "arm", ExpiresOn: expires},
		KubernetesTokenPath: &KubernetesToken{
			Token: "issued", ExpirationTimestamp: expires, Namespace: "team",
			ServiceAccount: "system:serviceaccount:radius-deployers:radius-template",
			Endpoint:       KubernetesEndpoint{Server: "https://target.example:6443", CertificateAuthorityData: []byte("ca"), TLSServerName: "target"},
		},
	}
	incomplete := map[string]any{
		AWSTokenPath: AWSToken{}, AzureTokenPath: AzureToken{Token: "no-expiry"}, KubernetesTokenPath: KubernetesToken{Token: "no-expiry"},
	}
	var mode atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.Equal(t, "Bearer projected-ucp-token", r.Header.Get("Authorization"))
		var request AzureTokenRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.Equal(t, testGrant(), request.Grant)
		switch {
		case mode.Load() == "redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		case mode.Load() == "denied", r.URL.Path == AzureTokenPath && request.Scope != AzureResourceManagerScope:
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeCredentialIssuanceDenied, Message: "denied"}})
		case mode.Load() == "incomplete":
			_ = json.NewEncoder(w).Encode(incomplete[r.URL.Path])
		default:
			_ = json.NewEncoder(w).Encode(issued[r.URL.Path])
		}
	}))
	t.Cleanup(server.Close)

	client, err := NewClient(server.URL, externalOptions(t, "projected-ucp-token"))
	require.NoError(t, err)
	var responseErr *ResponseError
	for path, call := range map[string]func() (any, error){
		AWSTokenPath:        func() (any, error) { return client.AWSToken(t.Context(), testGrant()) },
		AzureTokenPath:      func() (any, error) { return client.AzureToken(t.Context(), testGrant(), AzureResourceManagerScope) },
		KubernetesTokenPath: func() (any, error) { return client.KubernetesToken(t.Context(), testGrant()) },
	} {
		t.Run(path, func(t *testing.T) {
			mode.Store("issued")
			token, err := call()
			require.NoError(t, err)
			require.Equal(t, issued[path], token)

			mode.Store("denied")
			_, err = call()
			require.ErrorAs(t, err, &responseErr)
			require.Equal(t, ResponseError{StatusCode: http.StatusForbidden, Code: v1.CodeCredentialIssuanceDenied, Message: "denied"}, *responseErr)

			mode.Store("redirect")
			_, err = call()
			require.ErrorAs(t, err, &responseErr)
			require.Equal(t, http.StatusTemporaryRedirect, responseErr.StatusCode)

			mode.Store("incomplete")
			_, err = call()
			require.ErrorContains(t, err, "incomplete")
		})
	}

	mode.Store("issued")
	_, err = client.AzureToken(t.Context(), testGrant(), "https://vault.azure.net/.default")
	require.ErrorAs(t, err, &responseErr, "the broker issues only the ARM scope")
	require.Equal(t, v1.CodeCredentialIssuanceDenied, responseErr.Code)
}

func TestNewClientRequiresRealTokenTransportConfiguration(t *testing.T) {
	options := externalOptions(t, "projected-ucp-token")
	for name, origin := range map[string]string{
		"empty":    "",
		"path":     "http://ucp:9444/internal",
		"query":    "http://ucp:9444?x=1",
		"fragment": "http://ucp:9444#x",
		"no host":  "http:///",
		"userinfo": "http://user:pass@ucp:9444",
		"scheme":   "ftp://ucp:9444",
		"tls":      "https://ucp:9444",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewClient(origin, options)
			require.Error(t, err)
		})
	}

	_, err := NewClient("http://ucp:9444", authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: "radius-system", TokenDirectory: t.TempDir()})
	require.Error(t, err, "a missing projected token must fail construction")

	off := options
	off.Mode = authz.ModeOff
	_, err = NewClient("http://ucp:9444", off)
	require.Error(t, err)

	managed := options
	managed.TLSProvider = authz.TLSProviderRadius
	_, err = NewClient("http://ucp:9444", managed)
	require.Error(t, err, "managed TLS requires an https origin")

	client, err := NewClient("http://ucp:9444", options)
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://unconfigured:9444"+AWSTokenPath, nil)
	require.NoError(t, err)
	_, err = client.http.Transport.RoundTrip(request)
	require.ErrorContains(t, err, "unconfigured destination")
}

func TestResponseErrorUnwrapsToDownstreamErrorWithoutMessage(t *testing.T) {
	err := fmt.Errorf("retrieve AWS credentials: %w", &ResponseError{StatusCode: http.StatusForbidden, Code: v1.CodeGrantScopeExceeded, Message: "role arn:aws:iam::123:role/secret"})

	downstream, ok := errors.AsType[*v1.DownstreamError](err)
	require.True(t, ok)
	require.Equal(t, http.StatusForbidden, downstream.StatusCode)
	require.Equal(t, v1.CodeGrantScopeExceeded, downstream.Code)
	status, details := downstream.Public()
	require.Equal(t, http.StatusForbidden, status)
	require.Equal(t, v1.CodeGrantScopeExceeded, details.Code)
	require.NotContains(t, details.Message, "secret")
}

func TestResponseErrorKeepsTargetClusterNotReadyMessage(t *testing.T) {
	err := fmt.Errorf("retrieve Kubernetes token: %w", &ResponseError{StatusCode: http.StatusServiceUnavailable, Code: v1.CodeTargetClusterNotReady, Message: "Create ServiceAccount radius-system/radius-recipe."})

	downstream, ok := errors.AsType[*v1.DownstreamError](err)
	require.True(t, ok)
	status, details := downstream.Public()
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Equal(t, v1.CodeTargetClusterNotReady, details.Code)
	require.Equal(t, "Create ServiceAccount radius-system/radius-recipe.", details.Message)

	long := &ResponseError{StatusCode: http.StatusServiceUnavailable, Code: v1.CodeTargetClusterNotReady, Message: strings.Repeat("x", 4096)}
	_, details = long.Unwrap().(*v1.DownstreamError).Public()
	require.Len(t, details.Message, 2048)
}

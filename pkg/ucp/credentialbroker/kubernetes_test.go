// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package credentialbroker

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

type fakeKubernetesIssuer struct {
	mu     sync.Mutex
	tokens []KubernetesToken
	calls  int
	err    error
}

func (f *fakeKubernetesIssuer) KubernetesToken(_ context.Context, grant Grant) (*KubernetesToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if grant.Envelope != testGrant().Envelope {
		return nil, errors.New("unexpected grant")
	}
	if f.err != nil {
		return nil, f.err
	}
	token := f.tokens[min(f.calls, len(f.tokens)-1)]
	f.calls++
	return &token, nil
}

func (f *fakeKubernetesIssuer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// targetServer records the bearer token on each request to a fake API server.
func targetServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Success"}`))
	}))
	t.Cleanup(server.Close)
	return server, &seen
}

// get sends a request through config's client and returns the transport error.
func get(t *testing.T, config *rest.Config, url string) error {
	t.Helper()
	client, err := rest.HTTPClientFor(config)
	require.NoError(t, err)
	response, err := client.Get(url)
	if err == nil {
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode)
	}
	return err
}

func endpointFor(server *httptest.Server) KubernetesEndpoint {
	return KubernetesEndpoint{Server: server.URL, CertificateAuthorityData: certificatePEM(server)}
}

func TestRESTConfig(t *testing.T) {
	t.Run("uses only the brokered bearer token for the brokered endpoint", func(t *testing.T) {
		server, seen := targetServer(t)
		issuer := &fakeKubernetesIssuer{tokens: []KubernetesToken{{
			Token: "first", ExpirationTimestamp: time.Now().Add(time.Hour), Endpoint: endpointFor(server),
		}}}
		config, err := RESTConfig(t.Context(), issuer, testGrant(), nil)
		require.NoError(t, err)
		require.Equal(t, server.URL, config.Host)
		require.Empty(t, config.BearerToken)
		require.Empty(t, config.BearerTokenFile)
		require.Empty(t, config.CertData)
		require.Empty(t, config.KeyData)
		require.Nil(t, config.ExecProvider)
		require.Nil(t, config.AuthProvider)

		require.NoError(t, get(t, config, server.URL+"/api"))
		require.NoError(t, get(t, config, server.URL+"/api"))
		require.Equal(t, []string{"Bearer first", "Bearer first"}, *seen)
		require.Equal(t, 1, issuer.count())
	})

	for _, tt := range []struct {
		name string
		// refresh is the issuer's next token for the original endpoint; nil issues none.
		refresh func(KubernetesEndpoint) KubernetesToken
		err     error
		wantErr string
	}{
		{name: "refreshes a token before it expires", refresh: func(e KubernetesEndpoint) KubernetesToken {
			return KubernetesToken{Token: "fresh", ExpirationTimestamp: time.Now().Add(time.Hour), Endpoint: e}
		}},
		{name: "refuses a refreshed token for another endpoint", wantErr: "different Kubernetes endpoint", refresh: func(e KubernetesEndpoint) KubernetesToken {
			e.Server = "https://other.example"
			return KubernetesToken{Token: "elsewhere", ExpirationTimestamp: time.Now().Add(time.Hour), Endpoint: e}
		}},
		{name: "does not send a request when refresh is denied", wantErr: v1.CodeExecutionRecordNotActive,
			err: &ResponseError{StatusCode: http.StatusForbidden, Code: v1.CodeExecutionRecordNotActive}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, seen := targetServer(t)
			issuer := &fakeKubernetesIssuer{tokens: []KubernetesToken{
				{Token: "expiring", ExpirationTimestamp: time.Now().Add(time.Second), Endpoint: endpointFor(server)},
			}}
			if tt.refresh != nil {
				issuer.tokens = append(issuer.tokens, tt.refresh(endpointFor(server)))
			}
			config, err := RESTConfig(t.Context(), issuer, testGrant(), nil)
			require.NoError(t, err)
			issuer.err = tt.err
			if tt.wantErr != "" {
				require.ErrorContains(t, get(t, config, server.URL+"/api"), tt.wantErr)
				require.Empty(t, *seen)
				return
			}
			require.NoError(t, get(t, config, server.URL+"/api"))
			require.NoError(t, get(t, config, server.URL+"/api"))
			require.Equal(t, []string{"Bearer fresh", "Bearer fresh"}, *seen)
			require.Equal(t, 2, issuer.count())
		})
	}

	t.Run("an in-cluster endpoint keeps only the in-cluster address and CA", func(t *testing.T) {
		server, seen := targetServer(t)
		issuer := &fakeKubernetesIssuer{tokens: []KubernetesToken{{Token: "in-cluster", ExpirationTimestamp: time.Now().Add(time.Hour)}}}
		_, err := RESTConfig(t.Context(), issuer, testGrant(), nil)
		require.ErrorContains(t, err, "in-cluster")

		inCluster := &rest.Config{
			Host: server.URL, BearerToken: "pod-token", BearerTokenFile: "/var/run/secrets/token",
			TLSClientConfig: rest.TLSClientConfig{CAData: certificatePEM(server)},
		}
		config, err := RESTConfig(t.Context(), issuer, testGrant(), inCluster)
		require.NoError(t, err)
		require.Empty(t, config.BearerToken)
		require.Empty(t, config.BearerTokenFile)
		require.NoError(t, get(t, config, server.URL+"/api"))
		require.Equal(t, []string{"Bearer in-cluster"}, *seen)
	})

	t.Run("never sends the token to another origin, including on redirect", func(t *testing.T) {
		other, otherSeen := targetServer(t)
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("plain-HTTP server received a request with Authorization %q", r.Header.Get("Authorization"))
		}))
		t.Cleanup(plain.Close)
		for _, target := range []string{other.URL, plain.URL} {
			server, seen := targetServer(t)
			redirecting := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target+"/api", http.StatusFound)
			}))
			t.Cleanup(redirecting.Close)
			for _, inCluster := range []bool{false, true} {
				issuer := &fakeKubernetesIssuer{tokens: []KubernetesToken{{
					Token: "secret", ExpirationTimestamp: time.Now().Add(time.Hour), Endpoint: endpointFor(redirecting),
				}}}
				var cluster *rest.Config
				if inCluster {
					issuer.tokens[0].Endpoint = KubernetesEndpoint{}
					cluster = &rest.Config{Host: redirecting.URL, TLSClientConfig: rest.TLSClientConfig{CAData: certificatePEM(redirecting)}}
				}
				config, err := RESTConfig(t.Context(), issuer, testGrant(), cluster)
				require.NoError(t, err)
				require.ErrorContains(t, get(t, config, redirecting.URL+"/api"), "refusing to send a brokered Kubernetes token")
				require.ErrorContains(t, get(t, config, server.URL+"/api"), "refusing to send a brokered Kubernetes token")
			}
			require.Empty(t, *seen)
		}
		require.Empty(t, *otherSeen)
	})

	t.Run("fails when the broker denies the first token", func(t *testing.T) {
		issuer := &fakeKubernetesIssuer{err: &ResponseError{StatusCode: http.StatusForbidden, Code: v1.CodeCredentialIssuanceDenied}}
		_, err := RESTConfig(t.Context(), issuer, testGrant(), nil)
		require.ErrorContains(t, err, v1.CodeCredentialIssuanceDenied)
		_, err = RESTConfig(t.Context(), nil, testGrant(), nil)
		require.Error(t, err)
	})
}

func TestTargetRESTConfigForMode(t *testing.T) {
	server, _ := targetServer(t)
	mounted := &rest.Config{Host: "https://mounted.example", BearerToken: "mounted-kubeconfig-token"}
	mountedCalls := 0
	loadMounted := func() (*rest.Config, error) {
		mountedCalls++
		return mounted, nil
	}
	issuer := &fakeKubernetesIssuer{tokens: []KubernetesToken{{Token: "brokered", ExpirationTimestamp: time.Now().Add(time.Hour), Endpoint: endpointFor(server)}}}
	grant := testGrant()

	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		config, err := TargetRESTConfigForMode(t.Context(), mode, loadMounted, issuer, nil, nil)
		require.NoError(t, err)
		require.Same(t, mounted, config)
		require.Zero(t, issuer.count())
	}

	mountedCalls = 0
	_, err := TargetRESTConfigForMode(t.Context(), authz.ModeEnforce, loadMounted, issuer, nil, nil)
	require.ErrorContains(t, err, "operation grant")
	_, err = TargetRESTConfigForMode(t.Context(), authz.ModeEnforce, loadMounted, nil, &grant, nil)
	require.ErrorContains(t, err, "broker")

	config, err := TargetRESTConfigForMode(t.Context(), authz.ModeEnforce, loadMounted, issuer, &grant, nil)
	require.NoError(t, err)
	require.Equal(t, server.URL, config.Host)
	require.Empty(t, config.BearerToken)
	require.Zero(t, mountedCalls, "enforce must never read the mounted kubeconfig")

	_, err = TargetRESTConfigForMode(t.Context(), authz.Mode("bogus"), loadMounted, issuer, &grant, nil)
	require.Error(t, err)
}

func certificatePEM(server *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
}

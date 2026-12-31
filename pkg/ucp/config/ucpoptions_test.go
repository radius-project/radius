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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"k8s.io/client-go/rest"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/sdk"
)

const testToken = "test-token"

type requestRecorder []string

func (r *requestRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	*r = append(*r, req.URL.String())
	return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: http.NoBody}, nil
}

func TestRPIdentityUnavailablePreservesBusinessConnection(t *testing.T) {
	t.Setenv("RADIUS_POD_UID", "2806f94b-e497-4b9e-9af0-16864031818f")
	for _, tt := range []struct {
		kind, host, component string
		mode                  authz.Mode
	}{
		{UCPConnectionKindKubernetes, "https://kube:6443", "applications-rp", authz.ModeEnforce},
		// Even a matching authority does not make the API server's transport a direct UCP client.
		{UCPConnectionKindKubernetes, "https://ucp.radius-system.svc:9444", "dynamic-rp", authz.ModeDryRun},
		{UCPConnectionKindDirect, "https://other.example:9444", "applications-rp", authz.ModeDryRun},
	} {
		t.Run(tt.component+"/"+tt.kind, func(t *testing.T) {
			authorization := authz.Options{Mode: tt.mode, Namespace: "radius-system"}
			options := UCPOptions{Kind: tt.kind}
			var calls requestRecorder
			var conn sdk.Connection
			var err error
			if tt.kind == UCPConnectionKindKubernetes {
				conn, err = NewConnectionFromUCPConfig(&options, &rest.Config{Host: tt.host, Transport: &calls}, authorization)
			} else {
				conn, err = sdk.NewDirectConnectionWithTransport(tt.host, &calls)
			}
			require.NoError(t, err)
			business := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				resp, err := conn.Client().Get(conn.Endpoint())
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				w.WriteHeader(resp.StatusCode)
			})
			handler, err := options.WithRPIdentityHandler(business, authorization, tt.component, conn)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/business", nil))
			require.Equal(t, http.StatusNoContent, w.Code)

			req := httptest.NewRequest(http.MethodGet, "https://rp"+mtls.InternalIdentityPath+"?challenge=f4acf1fc-cd83-481e-bfad-6ad706746aa3", nil)
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
			req = req.WithContext(authz.WithIdentity(req.Context(), authz.Identity{Namespace: authorization.Namespace, Component: "ucp"}))
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			require.Equal(t, requestRecorder{conn.Endpoint()}, calls, "only the business request may use the transport")
		})
	}
}

func TestExternalSDKRedirectStaysAtConfiguredOrigin(t *testing.T) {
	_, tokenDir, _ := writeCertificate(t, "ucp")
	var otherHits atomic.Int32
	var sawAuthorization, sawToken atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		if _, ok := r.Header["Authorization"]; ok {
			sawAuthorization.Store(true)
		}
		for _, values := range r.Header {
			for _, value := range values {
				if strings.Contains(value, testToken) {
					sawToken.Store(true)
				}
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer other.Close()
	configured := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+testToken, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/next", http.StatusFound)
		case "/absolute":
			http.Redirect(w, r, other.URL+"/next", http.StatusFound)
		case "/scheme-relative":
			w.Header().Set("Location", "//"+other.Listener.Addr().String()+"/x")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/async":
			w.Header().Set("Location", other.URL+"/result")
			w.Header().Set("Azure-AsyncOperation", other.URL+"/status")
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer configured.Close()
	options := UCPOptions{Kind: UCPConnectionKindDirect, Direct: &UCPDirectConnectionOptions{Endpoint: configured.URL}}
	conn, err := NewConnectionFromUCPConfig(&options, nil, authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: "custom-ns", TokenDirectory: tokenDir})
	require.NoError(t, err)
	client := conn.Client()
	defer client.CloseIdleConnections()
	response, err := client.Get(configured.URL + "/start")
	require.NoError(t, err)
	require.Equal(t, "/next", response.Request.URL.Path)
	require.NoError(t, response.Body.Close())

	response, err = client.Get(configured.URL + "/absolute")
	require.NoError(t, err)
	require.Equal(t, configured.URL+"/next", response.Request.URL.String())
	require.NoError(t, response.Body.Close())

	response, err = client.Get(configured.URL + "/async")
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusAccepted, response.StatusCode)
	for header, path := range map[string]string{"Location": "/result", "Azure-AsyncOperation": "/status"} {
		target := response.Header.Get(header)
		require.Equal(t, configured.URL+path, target)
		poll, err := client.Get(target)
		require.NoError(t, err)
		require.NoError(t, poll.Body.Close())
	}

	response, err = client.Get(configured.URL + "/scheme-relative")
	if response != nil {
		require.NoError(t, response.Body.Close())
	}
	require.Zero(t, otherHits.Load())
	require.False(t, sawAuthorization.Load())
	require.False(t, sawToken.Load())
	require.ErrorContains(t, err, "external token transport refuses unconfigured destination")
}

func TestUCPClientAsyncPollingAuthentication(t *testing.T) {
	for _, provider := range []authz.TLSProvider{authz.TLSProviderRadius, authz.TLSProviderExternal} {
		t.Run(string(provider), func(t *testing.T) {
			certDir, tokenDir, cert := writeCertificate(t, "ucp")
			var calls []string
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.URL.Path)
				require.Equal(t, "Bearer "+testToken, r.Header.Get("Authorization"))
				if r.URL.Path == "/start" {
					w.Header().Set("Location", "https://ucp.radius-system.svc:443/result?api-version=test")
					w.Header().Set("Azure-AsyncOperation", "https://ucp.radius-system.svc:9443/status?api-version=test")
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			if provider == authz.TLSProviderRadius {
				server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
				server.StartTLS()
			} else {
				server.Start()
			}
			t.Cleanup(server.Close)
			connection, err := NewConnectionFromUCPConfig(
				&UCPOptions{Kind: UCPConnectionKindDirect, Direct: &UCPDirectConnectionOptions{Endpoint: server.URL}},
				nil, authz.Options{Mode: authz.ModeEnforce, TLSProvider: provider, CertificateDirectory: certDir, TokenDirectory: tokenDir, Namespace: "radius-system"})
			require.NoError(t, err)
			client := connection.Client()
			t.Cleanup(client.CloseIdleConnections)
			response, err := client.Get(server.URL + "/start")
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusAccepted, response.StatusCode)
			for _, header := range []struct{ name, path string }{
				{"Location", "/result"}, {"Azure-AsyncOperation", "/status"},
			} {
				target := response.Header.Get(header.name)
				require.Equal(t, server.URL+header.path+"?api-version=test", target)
				poll, err := client.Get(target)
				require.NoError(t, err)
				require.NoError(t, poll.Body.Close())
				require.Equal(t, http.StatusNoContent, poll.StatusCode)
			}
			require.Equal(t, []string{"/start", "/result", "/status"}, calls)
		})
	}
}

func TestUCPKubernetesConnectionUsesAPIServerCredentials(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer api-server-token", r.Header.Get("Authorization"))
		require.Equal(t, "/apis/api.ucp.dev/v1alpha3/planes", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("api-server-token"), 0o600))
	kube := &rest.Config{
		Host: server.URL, BearerTokenFile: tokenFile,
		TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})},
	}
	connection, err := NewConnectionFromUCPConfig(&UCPOptions{Kind: UCPConnectionKindKubernetes}, kube, authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal})
	require.NoError(t, err)
	require.Equal(t, server.URL+"/apis/api.ucp.dev/v1alpha3", connection.Endpoint())
	client := connection.Client()
	defer client.CloseIdleConnections()
	response, err := client.Get(connection.Endpoint() + "/planes")
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusNoContent, response.StatusCode)
}

// writeCertificate writes a self-signed certificate, key, and CA to a new directory, and a
// projected token for UCP to a new token directory. The certificate carries the SPIFFE ID
// of serviceAccount as its URI SAN, as the chart issues it, plus ips as IP SANs.
func writeCertificate(t *testing.T, serviceAccount string, ips ...net.IP) (string, string, tls.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	spiffeID, err := url.Parse(mtls.SPIFFEID(mtls.DefaultTrustDomain, "radius-system", serviceAccount))
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: serviceAccount},
		URIs:                  []*url.URL{spiffeID},
		IPAddresses:           ips,
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, mtls.CertFile), certPEM, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, mtls.KeyFile), keyPEM, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, mtls.CAFile), certPEM, 0o600))

	tokenDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokenDir, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokenDir, "ucp", mtls.TokenFile), []byte(testToken), 0o600))

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	return dir, tokenDir, cert
}

func Test_NewConnectionFromUCPConfig(t *testing.T) {
	certDir, tokenDir, _ := writeCertificate(t, "ucp")
	on := func(mode authz.Mode) authz.Options {
		return authz.Options{Mode: mode, CertificateDirectory: certDir, TokenDirectory: tokenDir, Namespace: "radius-system"}
	}
	direct := func(endpoint string) *UCPOptions {
		return &UCPOptions{Kind: UCPConnectionKindDirect, Direct: &UCPDirectConnectionOptions{Endpoint: endpoint}}
	}
	external := func(mode authz.Mode) authz.Options {
		return authz.Options{Mode: mode, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokenDir, Namespace: "radius-system"}
	}

	tests := []struct {
		name          string
		option        *UCPOptions
		authorization authz.Options
		wantEndpoint  string
		wantErr       string
	}{
		{name: "off direct http", option: direct("http://localhost:9000/apis/api.ucp.dev/v1alpha3"), wantEndpoint: "http://localhost:9000/apis/api.ucp.dev/v1alpha3"},
		{name: "off kubernetes", option: &UCPOptions{Kind: UCPConnectionKindKubernetes}, wantEndpoint: "https://kube:6443/apis/api.ucp.dev/v1alpha3"},
		{name: "dryRun direct https", option: direct("https://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3"), authorization: on(authz.ModeDryRun), wantEndpoint: "https://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3"},
		{name: "enforce direct https", option: direct("https://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3"), authorization: on(authz.ModeEnforce), wantEndpoint: "https://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3"},
		{name: "enforce kubernetes", option: &UCPOptions{Kind: UCPConnectionKindKubernetes}, authorization: on(authz.ModeEnforce), wantEndpoint: "https://kube:6443/apis/api.ucp.dev/v1alpha3"},
		{name: "enforce direct http", option: direct("http://ucp.radius-system.svc:9444"), authorization: on(authz.ModeEnforce), wantErr: "must use https when the authorization mode is \"enforce\""},
		{name: "dryRun direct http", option: direct("http://ucp.radius-system.svc:9444"), authorization: on(authz.ModeDryRun), wantErr: "must use https when the authorization mode is \"dryRun\""},
		{name: "external enforce http", option: direct("http://ucp.radius-system.svc:9444"), authorization: external(authz.ModeEnforce), wantEndpoint: "http://ucp.radius-system.svc:9444"},
		{name: "external dryRun http", option: direct("http://ucp.radius-system.svc:9444"), authorization: external(authz.ModeDryRun), wantEndpoint: "http://ucp.radius-system.svc:9444"},
		{name: "external does not coerce https", option: direct("https://ucp.radius-system.svc:9444"), authorization: external(authz.ModeEnforce), wantErr: "must use http with the external TLS provider"},
		{name: "enforce missing certificate directory", option: direct("https://ucp.radius-system.svc:9444"), authorization: authz.Options{Mode: authz.ModeEnforce, TokenDirectory: tokenDir, Namespace: "radius-system"}, wantErr: "requires caDirectory or certificateDirectory, tokenDirectory, and namespace"},
		{name: "enforce missing token directory", option: direct("https://ucp.radius-system.svc:9444"), authorization: authz.Options{Mode: authz.ModeEnforce, CertificateDirectory: certDir, Namespace: "radius-system"}, wantErr: "requires caDirectory or certificateDirectory, tokenDirectory, and namespace"},
		{name: "enforce missing token", option: direct("https://ucp.radius-system.svc:9444"), authorization: authz.Options{Mode: authz.ModeEnforce, CertificateDirectory: certDir, TokenDirectory: t.TempDir(), Namespace: "radius-system"}, wantErr: "failed to read ServiceAccount token"},
		{name: "direct missing endpoint", option: &UCPOptions{Kind: UCPConnectionKindDirect}, wantErr: ".ucp.direct.endpoint is required"},
		{name: "invalid kind", option: &UCPOptions{Kind: "other"}, wantErr: "invalid connection kind"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := NewConnectionFromUCPConfig(tt.option, &rest.Config{Host: "https://kube:6443"}, tt.authorization)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantEndpoint, conn.Endpoint())
		})
	}
}

// Test_NewConnectionFromUCPConfig_Transport checks which transport a direct connection uses
// by calling a TLS server at 127.0.0.1 whose certificate comes from the Radius CA. The default
// transport rejects the unknown CA; in that case the certificate also carries 127.0.0.1, so
// the error does not depend on whether the platform verifier checks the host name first. The authenticated transport sends UCP's token to a server
// with UCP's SPIFFE ID, and rejects any other SPIFFE ID without sending the token.
func Test_NewConnectionFromUCPConfig_Transport(t *testing.T) {
	tests := []struct {
		name           string
		mode           authz.Mode
		serviceAccount string
		ips            []net.IP
		wantErr        string
		wantAuth       string
	}{
		{name: "off", mode: authz.ModeOff, serviceAccount: "ucp", ips: []net.IP{net.IPv4(127, 0, 0, 1)}, wantErr: "x509: certificate signed by unknown authority"},
		{name: "dryRun ucp", mode: authz.ModeDryRun, serviceAccount: "ucp", wantAuth: "Bearer " + testToken},
		{name: "enforce ucp", mode: authz.ModeEnforce, serviceAccount: "ucp", wantAuth: "Bearer " + testToken},
		{name: "enforce wrong SPIFFE ID", mode: authz.ModeEnforce, serviceAccount: "controller", wantErr: authz.CodePeerCertificateInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			certDir, tokenDir, cert := writeCertificate(t, tt.serviceAccount, tt.ips...)
			var gotAuth []string
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = append(gotAuth, r.Header.Get("Authorization"))
			}))
			srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
			srv.StartTLS()
			t.Cleanup(srv.Close)

			options := authz.Options{Mode: tt.mode, CertificateDirectory: certDir, TokenDirectory: tokenDir, Namespace: "radius-system"}
			conn, err := NewConnectionFromUCPConfig(&UCPOptions{Kind: UCPConnectionKindDirect, Direct: &UCPDirectConnectionOptions{Endpoint: srv.URL}}, nil, options)
			require.NoError(t, err)
			require.IsType(t, otelhttp.NewTransport(http.DefaultTransport), conn.Client().Transport)

			resp, err := conn.Client().Get(srv.URL)
			if err == nil {
				_ = resp.Body.Close()
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Empty(t, gotAuth)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{tt.wantAuth}, gotAuth)
		})
	}
}

func TestStartLoadedTrustReporting(t *testing.T) {
	const endpoint = "http://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3"
	conn, err := sdk.NewDirectConnection(endpoint)
	require.NoError(t, err)
	external := authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system", TLSProvider: authz.TLSProviderExternal}
	direct := UCPOptions{Kind: UCPConnectionKindDirect, Direct: &UCPDirectConnectionOptions{Endpoint: endpoint}}
	podUID := "0b6f4b3e-7c55-4a8e-9a43-2f1c3d4e5f60"

	// Off reports nothing, and components without a direct connection read as missing.
	require.NoError(t, direct.StartLoadedTrustReporting(t.Context(), authz.Options{Mode: authz.ModeOff}, "controller", "", nil))
	require.NoError(t, UCPOptions{Kind: UCPConnectionKindKubernetes}.StartLoadedTrustReporting(t.Context(), external, "controller", "", conn))
	require.NoError(t, direct.StartLoadedTrustReporting(t.Context(), external, "controller", "", nil))

	require.ErrorContains(t, direct.StartLoadedTrustReporting(t.Context(), external, "controller", "not-a-uid", conn), "RADIUS_POD_UID")
	other, err := sdk.NewDirectConnection("http://other.example:9444/apis/api.ucp.dev/v1alpha3")
	require.NoError(t, err)
	require.ErrorContains(t, direct.StartLoadedTrustReporting(t.Context(), external, "controller", podUID, other), "loaded-trust")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, direct.StartLoadedTrustReporting(ctx, external, "controller", podUID, conn))
}

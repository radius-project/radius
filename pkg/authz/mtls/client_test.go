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

package mtls

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/idna"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// TestReloadContext checks that reload errors from a shared Source are logged rather than
// discarded.
func TestReloadContext(t *testing.T) {
	require.NotNil(t, ucplog.FromContextOrDiscard(reloadContext()).GetSink())
}

type recordingTransport struct {
	urls []string
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.urls = append(r.urls, req.URL.String())
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

// clientOptions returns options for mode that trust caPEM and hold a token for each Radius
// receiver, minted for ucp.
func clientOptions(t *testing.T, caPEM []byte, mode authz.Mode) authz.Options {
	t.Helper()
	return callerOptions(t, caPEM, mode, "ucp")
}

// callerOptions returns options for mode that trust caPEM and hold a token minted for
// caller for each Radius receiver.
func callerOptions(t *testing.T, caPEM []byte, mode authz.Mode, caller string) authz.Options {
	t.Helper()
	// Like the chart, the CA bundle is in its own directory, not in certificateDirectory.
	certDir, caDir, tokenDir := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(caDir, CAFile), caPEM, 0o600))
	for _, receiver := range []string{"ucp", "applications-rp", "dynamic-rp"} {
		writeToken(t, tokenDir, receiver, mintToken(t, caller, receiver))
	}
	return authz.Options{Mode: mode, CertificateDirectory: certDir, CADirectory: caDir, TokenDirectory: tokenDir, Namespace: testNamespace}
}

func TestNewUpgradeTransport_Off(t *testing.T) {
	plain := &recordingTransport{}
	rt, err := NewUpgradeTransport(authz.Options{Mode: authz.ModeOff}, plain, []string{"applications-rp"})
	require.NoError(t, err)
	require.Same(t, plain, rt)
}

func TestNewUpgradeTransport_EngineProviders(t *testing.T) {
	t.Parallel()
	for _, provider := range []authz.TLSProvider{authz.TLSProviderRadius, authz.TLSProviderExternal} {
		for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
			t.Run(string(provider)+"/"+string(mode), func(t *testing.T) {
				t.Parallel()
				ca := newCA(t)
				options := authz.Options{Mode: mode, TLSProvider: provider, Namespace: testNamespace}
				if provider == authz.TLSProviderRadius {
					options.CertificateDirectory = t.TempDir()
					options.CADirectory = options.CertificateDirectory
					writeFiles(t, options.CertificateDirectory, ca.issue(t, certOptions{uris: spiffeURIs("bicep-de")}), ca.pem)
				}
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					id, ok := authz.IdentityFromContext(r.Context())
					require.True(t, ok)
					require.Equal(t, "ucp."+testNamespace+".svc", id.String())
					require.Empty(t, r.Header.Get("Authorization"))
					w.WriteHeader(http.StatusNoContent)
				})}
				done := make(chan error, 1)
				serverOptions := options
				go func() {
					done <- Serve(t.Context(), srv, ln, serverOptions, Receiver{Name: "bicep-de", AllowedCallers: []string{"ucp"}, KeySource: &staticKeys{}})
				}()
				t.Cleanup(func() {
					_ = srv.Close()
					require.ErrorIs(t, <-done, http.ErrServerClosed)
				})

				options.TokenDirectory = t.TempDir()
				writeToken(t, options.TokenDirectory, "bicep-de", mintToken(t, "ucp", "bicep-de"))
				plain := &recordingTransport{}
				rt, err := NewUpgradeTransport(options, plain, []string{"bicep-de"}, "http://bicep-de."+testNamespace+".svc:6443")
				require.NoError(t, err)
				upgraded := rt.(*upgradeTransport)
				var transport *http.Transport
				switch engine := upgraded.secure["bicep-de"].(type) {
				case *clientTransport:
					transport = engine.Transport
				case *externalTransport:
					transport = engine.Transport
				default:
					t.Fatalf("unexpected engine transport %T", engine)
				}
				dial := transport.DialContext
				transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
					return dial(ctx, network, ln.Addr().String())
				}
				c := &http.Client{Transport: rt, Timeout: 5 * time.Second}
				t.Cleanup(transport.CloseIdleConnections)
				for _, host := range []string{"bicep-de", "bicep-de." + testNamespace, "bicep-de." + testNamespace + ".svc"} {
					request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host+":6443/deployments", nil)
					require.NoError(t, err)
					request.Header.Set("Authorization", "Bearer must-not-be-forwarded")
					request.Header["authorization"] = []string{"Bearer also-must-not-be-forwarded"}
					response, err := c.Do(request)
					require.NoError(t, err)
					require.NoError(t, response.Body.Close())
					require.Equal(t, http.StatusNoContent, response.StatusCode)
					require.Equal(t, "Bearer must-not-be-forwarded", request.Header.Get("Authorization"))
					require.Equal(t, "http", request.URL.Scheme)
				}
				require.Empty(t, plain.urls, "never fall back to the unauthenticated transport")
			})
		}
	}
}

func TestExternalClientTransport_RotationAndErrors(t *testing.T) {
	t.Parallel()
	options := authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: testNamespace, TokenDirectory: t.TempDir()}
	options.CertificateDirectory, options.CADirectory = "/does-not-exist", "/does-not-exist"
	writeToken(t, options.TokenDirectory, "ucp", "first-token")
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	rt, err := NewClientTransport(options, "ucp", srv.Listener.Addr().String())
	require.NoError(t, err, "external must not read certificate or CA material")
	c := &http.Client{Transport: rt}
	defer c.CloseIdleConnections()
	for _, value := range []string{"first-token", "rotated-token-with-different-length"} {
		writeToken(t, options.TokenDirectory, "ucp", value)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		req.Header = nil
		response, err := rt.RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Nil(t, req.Header)
	}

	require.Equal(t, []string{"Bearer first-token", "Bearer rotated-token-with-different-length"}, got)
	require.NoError(t, os.Remove(filepath.Join(options.TokenDirectory, "ucp", TokenFile)))
	_, err = c.Get(srv.URL)
	require.ErrorContains(t, err, "failed to read ServiceAccount token")
	_, err = c.Get("https://ucp." + testNamespace + ".svc:9444")
	require.ErrorContains(t, err, "requires http")
	require.Len(t, got, 2)
	options.TLSProvider = "typo"
	_, err = NewClientTransport(options, "ucp")
	require.ErrorContains(t, err, "invalid TLS provider")
}

func TestTokenTransportRejectClosesBody(t *testing.T) {
	const authority = "ucp.custom.svc:12345"
	token := newTokenFile(filepath.Join(t.TempDir(), "missing"))
	external := &externalTransport{token: token, authorities: []string{authority}}
	for _, tt := range []struct {
		rt              http.RoundTripper
		url, host, want string
	}{
		{external, "https://" + authority, "", "requires http"},
		{external, "http://ucp.custom.svc:12346", "", "unconfigured destination"},
		{external, "http://elsewhere:12345", "", "unconfigured destination"},
		{external, "http://" + authority, "elsewhere", "unconfigured destination"},
		{external, "http://" + authority, "", "failed to read ServiceAccount token"},
	} {
		pr, pw := io.Pipe()
		req, err := http.NewRequest(http.MethodPut, tt.url, pr)
		require.NoError(t, err)
		req.Host = tt.host
		_, err = tt.rt.RoundTrip(req)
		require.ErrorContains(t, err, tt.want)
		// Close the writer so a leak returns EOF rather than blocking.
		require.NoError(t, pw.Close())
		_, err = pr.Read(make([]byte, 1))
		require.ErrorIs(t, err, io.ErrClosedPipe)
	}
}

// TestNewClientTransport_ClientOnly checks that a caller without a server certificate needs only
// the CA directory.
func TestNewClientTransport_ClientOnly(t *testing.T) {
	ca := newCA(t)
	options := clientOptions(t, ca.pem, authz.ModeEnforce)
	options.CertificateDirectory = ""
	_, err := NewClientTransport(options, "ucp")
	require.NoError(t, err)
}

func TestNewClientTransport_ConfigErrors(t *testing.T) {
	ca := newCA(t)
	valid := clientOptions(t, ca.pem, authz.ModeEnforce)

	tests := []struct {
		name     string
		modify   func(o *authz.Options)
		receiver string
		want     string
	}{
		{name: "missing CA directory", modify: func(o *authz.Options) { o.CertificateDirectory, o.CADirectory = "", "" }, want: "requires caDirectory or certificateDirectory, tokenDirectory, and namespace"},
		{name: "missing token directory", modify: func(o *authz.Options) { o.TokenDirectory = "" }, want: "requires caDirectory or certificateDirectory, tokenDirectory, and namespace"},
		{name: "missing namespace", modify: func(o *authz.Options) { o.Namespace = "" }, want: "requires caDirectory or certificateDirectory, tokenDirectory, and namespace"},
		{name: "missing receiver", receiver: "-", want: "receiver is required"},
		{name: "no CA bundle", modify: func(o *authz.Options) { o.CertificateDirectory, o.CADirectory = t.TempDir(), "" }, want: "failed to load CA bundle"},
		{name: "no CA bundle in CA directory", modify: func(o *authz.Options) { o.CADirectory = t.TempDir() }, want: "failed to load CA bundle"},
		{name: "no token for receiver", receiver: "bicep-de", want: "failed to read ServiceAccount token"},
		{name: "empty token", modify: func(o *authz.Options) {
			o.TokenDirectory = t.TempDir()
			writeToken(t, o.TokenDirectory, "ucp", "")
		}, want: "is empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options := valid
			if tt.modify != nil {
				tt.modify(&options)
			}
			receiver := "ucp"
			if tt.receiver == "-" {
				receiver = ""
			} else if tt.receiver != "" {
				receiver = tt.receiver
			}
			_, err := NewClientTransport(options, receiver)
			require.ErrorContains(t, err, tt.want)
		})
	}

	_, err := NewUpgradeTransport(valid, &recordingTransport{}, []string{"bicep-de"})
	require.ErrorContains(t, err, "failed to read ServiceAccount token")
}

func TestUpgradeTransport_Routing(t *testing.T) {
	ca := newCA(t)
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			plain, secure := &recordingTransport{}, &recordingTransport{}
			rt, err := NewUpgradeTransport(clientOptions(t, ca.pem, mode), plain, []string{"applications-rp", "dynamic-rp"})
			require.NoError(t, err)
			for host := range rt.(*upgradeTransport).secure {
				rt.(*upgradeTransport).secure[host] = secure
			}

			for _, u := range []string{
				"http://applications-rp:5443/a",
				"http://applications-rp.radius-system:5443/a",
				"http://dynamic-rp.radius-system.svc:8082/a",
				"https://dynamic-rp.radius-system:8082/a",
				"http://dynamic-rp.radius-system.svc.cluster.local:8082/a",
				"http://DYNAMIC-RP.radius-system:8082/a",
				"http://applications-rp.radius-system.svc.cluster.local.:5443/a",
				"http://bicep-de.radius-system:6443/a",
				"http://applications-rp.other:5443/a",
				"http://applications-rp.radius-systemx:5443/a",
				"http://applications-rp.radius-system.svcx:5443/a",
				"https://example.com/a",
			} {
				req, err := http.NewRequest(http.MethodGet, u, nil)
				require.NoError(t, err)
				_, err = rt.RoundTrip(req)
				require.NoError(t, err)
				require.Equalf(t, u, req.URL.String(), "the caller's request must not be modified")
			}

			require.Equal(t, []string{
				"https://applications-rp:5443/a",
				"https://applications-rp.radius-system:5443/a",
				"https://dynamic-rp.radius-system.svc:8082/a",
				"https://dynamic-rp.radius-system:8082/a",
				"https://dynamic-rp.radius-system.svc.cluster.local:8082/a",
				"https://DYNAMIC-RP.radius-system:8082/a",
				"https://applications-rp.radius-system.svc.cluster.local.:5443/a",
			}, secure.urls)
			require.Equal(t, []string{
				"http://bicep-de.radius-system:6443/a",
				"http://applications-rp.other:5443/a",
				"http://applications-rp.radius-systemx:5443/a",
				"http://applications-rp.radius-system.svcx:5443/a",
				"https://example.com/a",
			}, plain.urls)
		})
	}
}

// TestUpgradeTransport_SendsToken sends a plain http URL through the upgrade transport to an
// enforcing applications-rp that only allows ucp.
func TestUpgradeTransport_SendsToken(t *testing.T) {
	ca := newCA(t)
	srv := startServer(t, ca, authz.ModeEnforce)

	tests := []struct {
		caller string
		want   int
	}{
		{caller: "ucp", want: http.StatusOK},
		{caller: "controller", want: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.caller, func(t *testing.T) {
			rt, err := NewUpgradeTransport(callerOptions(t, ca.pem, authz.ModeEnforce, tt.caller), http.DefaultTransport, []string{"applications-rp"})
			require.NoError(t, err)
			dialTo(t, rt, "applications-rp.radius-system.svc", srv.url)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://applications-rp.radius-system.svc:5443/", nil)
			require.NoError(t, err)
			// A caller-supplied Authorization header is replaced.
			req.Header.Set("Authorization", "Bearer "+mintToken(t, "ucp", "applications-rp")+"x")
			resp, err := (&http.Client{Transport: rt}).Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()
			require.Equal(t, tt.want, resp.StatusCode)
			if tt.want == http.StatusOK {
				require.Equal(t, "ucp.radius-system.svc", (<-srv.seen).identity.String())
			}
		})
	}
}

// TestUpgradeTransport_ReplacesCaseVariantAuthorization checks that caller-supplied
// Authorization values under non-canonical keys are dropped, so the receiver sees only the
// transport's token, and that the caller's request is left unchanged.
func TestUpgradeTransport_ReplacesCaseVariantAuthorization(t *testing.T) {
	ca := newCA(t)
	srv := startServer(t, ca, authz.ModeEnforce)
	rt, err := NewUpgradeTransport(callerOptions(t, ca.pem, authz.ModeEnforce, "ucp"), http.DefaultTransport, []string{"applications-rp"})
	require.NoError(t, err)
	dialTo(t, rt, "applications-rp.radius-system.svc", srv.url)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://applications-rp.radius-system.svc:5443/", nil)
	require.NoError(t, err)
	req.Header["authorization"] = []string{"Bearer caller-lower"}
	req.Header["AUTHORIZATION"] = []string{"Bearer caller-upper"}
	before := req.Header.Clone()

	resp, err := (&http.Client{Transport: rt}).Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "ucp.radius-system.svc", (<-srv.seen).identity.String())
	require.Equal(t, before, req.Header)
}

// TestUpgradeTransport_NilHeader calls RoundTrip directly with a request that has no
// Header, which http.Client would otherwise allocate, and checks that the token is sent.
func TestUpgradeTransport_NilHeader(t *testing.T) {
	ca := newCA(t)
	srv := startServer(t, ca, authz.ModeEnforce)
	rt, err := NewUpgradeTransport(callerOptions(t, ca.pem, authz.ModeEnforce, "ucp"), http.DefaultTransport, []string{"applications-rp"})
	require.NoError(t, err)
	dialTo(t, rt, "applications-rp.radius-system.svc", srv.url)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://applications-rp.radius-system.svc:5443/", nil)
	require.NoError(t, err)
	req.Header = nil

	resp, err := rt.RoundTrip(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "ucp.radius-system.svc", (<-srv.seen).identity.String())
	require.Nil(t, req.Header)
}

// TestUpgradeTransport_RejectsWrongServer sends a request for dynamic-rp to applications-rp.
// The client must reject the server's SPIFFE ID during the handshake and send no token.
func TestUpgradeTransport_RejectsWrongServer(t *testing.T) {
	ca := newCA(t)
	srv := startServer(t, ca, authz.ModeDryRun)

	rt, err := NewUpgradeTransport(clientOptions(t, ca.pem, authz.ModeEnforce), http.DefaultTransport, []string{"dynamic-rp"})
	require.NoError(t, err)
	dialTo(t, rt, "dynamic-rp.radius-system.svc", srv.url)

	_, err = (&http.Client{Transport: rt}).Get("http://dynamic-rp.radius-system.svc:8082/")
	requireCode(t, err, authz.CodePeerCertificateInvalid)
	require.ErrorContains(t, err, "is not \""+spiffeID("dynamic-rp")+"\"")
	// In dryRun the server would serve and log a request without a token, so an empty log
	// and no served request show that the client sent nothing.
	require.Empty(t, srv.seen)
	require.Empty(t, srv.logs.All())
}

// TestClientTransport_NoTokenWithoutVerifiedServer checks that a token is never written to a
// connection whose server failed verification, using a raw TLS listener that records every
// byte the client sends after the handshake.
func TestClientTransport_NoTokenWithoutVerifiedServer(t *testing.T) {
	ca := newCA(t)
	for name, cert := range map[string]testCert{
		"wrong SPIFFE ID":             ca.issue(t, certOptions{uris: spiffeURIs("controller")}),
		"wrong CA":                    newCA(t).issue(t, certOptions{uris: spiffeURIs("applications-rp")}),
		"DNS SAN only":                ca.issue(t, certOptions{dnsNames: []string{"applications-rp.radius-system.svc"}}),
		"no extended key usage":       ca.issue(t, certOptions{uris: spiffeURIs("applications-rp"), extKeyUsage: []x509.ExtKeyUsage{}}),
		"any extended key usage only": ca.issue(t, certOptions{uris: spiffeURIs("applications-rp"), extKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}),
	} {
		t.Run(name, func(t *testing.T) {
			ln, err := tls.Listen("tcp", "127.0.0.1:0", staticServer(t, cert))
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close() })
			received := make(chan []byte, 1)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				data, _ := io.ReadAll(conn)
				received <- data
			}()

			options := clientOptions(t, ca.pem, authz.ModeEnforce)
			transport, err := newClientTransport(options, "applications-rp")
			require.NoError(t, err)
			t.Cleanup(transport.CloseIdleConnections)

			_, err = (&http.Client{Transport: transport}).Get("https://" + ln.Addr().String())
			requireCode(t, err, authz.CodePeerCertificateInvalid)
			require.Empty(t, <-received)
		})
	}
}

func TestClientTransport_RefusesPlainHTTP(t *testing.T) {
	ca := newCA(t)
	srv := startServer(t, ca, authz.ModeDryRun)
	transport, err := newClientTransport(clientOptions(t, ca.pem, authz.ModeEnforce), "applications-rp")
	require.NoError(t, err)

	_, err = (&http.Client{Transport: transport}).Get("http://" + srv.url)
	require.ErrorContains(t, err, "must use https")
	require.Empty(t, srv.seen)
}

// closeRecorder is a request body that records whether it was closed.
type closeRecorder struct {
	io.Reader
	closed atomic.Bool
}

func (b *closeRecorder) Close() error {
	b.closed.Store(true)
	return nil
}

// TestClientTransport_ClosesBodyOnEarlyError checks the RoundTripper contract: RoundTrip
// closes the request body when it fails before the underlying transport takes the request,
// and the underlying transport closes it otherwise.
func TestClientTransport_ClosesBodyOnEarlyError(t *testing.T) {
	ca := newCA(t)
	srv := startServer(t, ca, authz.ModeEnforce)
	options := clientOptions(t, ca.pem, authz.ModeEnforce)
	transport, err := newClientTransport(options, "applications-rp")
	require.NoError(t, err)
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.url)
	}
	t.Cleanup(transport.CloseIdleConnections)

	roundTrip := func(t *testing.T, url string) (*closeRecorder, error) {
		t.Helper()
		body := &closeRecorder{Reader: strings.NewReader("body")}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, body)
		require.NoError(t, err)
		resp, err := transport.RoundTrip(req)
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		return body, err
	}

	t.Run("success", func(t *testing.T) {
		body, err := roundTrip(t, "https://applications-rp.radius-system.svc:5443/")
		require.NoError(t, err)
		require.Equal(t, "ucp.radius-system.svc", (<-srv.seen).identity.String())
		require.Eventually(t, body.closed.Load, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("plain HTTP", func(t *testing.T) {
		body, err := roundTrip(t, "http://applications-rp.radius-system.svc:5443/")
		require.ErrorContains(t, err, "must use https")
		require.True(t, body.closed.Load())
	})

	t.Run("unreadable token", func(t *testing.T) {
		// Both transports read the token when they are created, so create them first.
		upgrade, err := NewUpgradeTransport(options, http.DefaultTransport, []string{"applications-rp"})
		require.NoError(t, err)
		require.NoError(t, os.Remove(filepath.Join(options.TokenDirectory, "applications-rp", TokenFile)))

		body, err := roundTrip(t, "https://applications-rp.radius-system.svc:5443/")
		require.ErrorContains(t, err, "failed to read ServiceAccount token")
		require.True(t, body.closed.Load())

		body = &closeRecorder{Reader: strings.NewReader("body")}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://applications-rp.radius-system.svc:5443/", body)
		require.NoError(t, err)
		_, err = upgrade.RoundTrip(req)
		require.ErrorContains(t, err, "failed to read ServiceAccount token")
		require.True(t, body.closed.Load(), "the upgrade transport must close the body too")
	})
	require.Empty(t, srv.seen)
}

// TestClientTransport_TokenRotation replaces the projected token, as the kubelet does, and
// checks that the next request sends the new token.
func TestClientTransport_TokenRotation(t *testing.T) {
	ca := newCA(t)
	srv := startServer(t, ca, authz.ModeEnforce)
	options := callerOptions(t, ca.pem, authz.ModeEnforce, "controller")
	transport, err := newClientTransport(options, "applications-rp")
	require.NoError(t, err)
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.url)
	}
	t.Cleanup(transport.CloseIdleConnections)
	c := &http.Client{Transport: transport}
	url := "https://applications-rp.radius-system.svc:5443/"

	require.Equal(t, http.StatusForbidden, send(t, c, url, ""))

	path := filepath.Join(options.TokenDirectory, "applications-rp", TokenFile)
	writeToken(t, options.TokenDirectory, "applications-rp", mintToken(t, "ucp", "applications-rp"))
	// Make the change visible even on file systems with coarse timestamps.
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, later, later))

	require.Equal(t, http.StatusOK, send(t, c, url, ""))
	require.Equal(t, "ucp.radius-system.svc", (<-srv.seen).identity.String())
}

type fakeFileInfo struct {
	fs.FileInfo
	modTime time.Time
	size    int64
}

func (f fakeFileInfo) ModTime() time.Time { return f.modTime }
func (f fakeFileInfo) Size() int64        { return f.size }

func TestTokenFile(t *testing.T) {
	now := time.Now()
	info := fakeFileInfo{modTime: now, size: 6}
	content := "first\n"
	var reads, statErrs int
	var statErr, readErr error
	f := newTokenFile("token")
	f.now = func() time.Time { return now }
	f.stat = func(string) (os.FileInfo, error) {
		if statErr != nil {
			statErrs++
			return nil, statErr
		}
		return info, nil
	}
	f.readFile = func(string) ([]byte, error) {
		reads++
		return []byte(content), readErr
	}

	tok, err := f.Token()
	require.NoError(t, err)
	require.Equal(t, "first", tok)
	require.Equal(t, 1, reads)

	// Unchanged files are served from the cache.
	tok, err = f.Token()
	require.NoError(t, err)
	require.Equal(t, "first", tok)
	require.Equal(t, 1, reads)

	// A new modification time is read.
	content = "second"
	info.modTime = now.Add(time.Second)
	tok, err = f.Token()
	require.NoError(t, err)
	require.Equal(t, "second", tok)
	require.Equal(t, 2, reads)

	// A new size is read.
	content = "third!"
	info.size = 7
	tok, err = f.Token()
	require.NoError(t, err)
	require.Equal(t, "third!", tok)
	require.Equal(t, 3, reads)

	// An unchanged file is read again after tokenMaxAge.
	content = "fourth"
	now = now.Add(tokenMaxAge)
	tok, err = f.Token()
	require.NoError(t, err)
	require.Equal(t, "fourth", tok)
	require.Equal(t, 4, reads)

	// A missing or empty file is an error, not the cached token.
	statErr = fs.ErrNotExist
	_, err = f.Token()
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Equal(t, 1, statErrs)
	statErr = nil
	content = " \n"
	info.size = 2
	_, err = f.Token()
	require.ErrorContains(t, err, "is empty")
	readErr = errors.New("read failed")
	info.size = 3
	_, err = f.Token()
	require.ErrorContains(t, err, "read failed")
}

// dialTo sends every connection of the transport for host to addr.
func dialTo(t *testing.T, rt http.RoundTripper, host, addr string) {
	t.Helper()
	upgraded := rt.(*upgradeTransport)
	_, component, err := NormalizeComponentHost(host, upgraded.namespace, upgraded.components)
	require.NoError(t, err)
	secure := upgraded.secure[component].(*clientTransport)
	secure.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	t.Cleanup(secure.CloseIdleConnections)
}

// TestClientTransport_RotationMidHandshake rotates the client's CA bundle to a new CA while
// the server is handling the client hello. The connection must finish with the bundle it
// started with, but must not enter the HTTP pool after that bundle is retired.
func TestClientTransport_RotationMidHandshake(t *testing.T) {
	oldCA, newCA := newCA(t), newCA(t)
	options := clientOptions(t, oldCA.pem, authz.ModeEnforce)
	source, err := sharedTrustSource(options.EffectiveCADirectory())
	require.NoError(t, err)

	serverCert := oldCA.issue(t, certOptions{uris: spiffeURIs("applications-rp")}).tlsCertificate(t)
	var rotate sync.Once
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			rotate.Do(func() {
				assert.NoError(t, os.WriteFile(filepath.Join(options.EffectiveCADirectory(), CAFile), newCA.pem, 0o600))
				changed, err := source.Reload()
				assert.NoError(t, err)
				assert.True(t, changed)
			})
			return &serverCert, nil
		},
	})
	require.NoError(t, err)

	var received atomic.Int32
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received.Add(1)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	transport, err := newClientTransport(options, "applications-rp")
	require.NoError(t, err)
	require.Nil(t, transport.Proxy)
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}

	resp, err := client.Get("https://applications-rp.radius-system.svc:5443/")
	if resp != nil {
		require.NoError(t, resp.Body.Close())
	}
	require.ErrorContains(t, err, "retired")

	// A new connection uses the rotated bundle, which does not trust the old server.
	_, err = client.Get("https://applications-rp.radius-system.svc:5443/")
	require.ErrorContains(t, err, "unknown authority")
	require.Zero(t, received.Load(), "neither request may reach the retired peer")
}

func expiringCA(t *testing.T, parent *testCA, notAfter time.Time) testCA {
	t.Helper()
	ca := newCA(t)
	template := *ca.cert
	template.NotAfter = notAfter
	if parent == nil {
		parent = &ca
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, parent.cert, ca.key.Public(), parent.key)
	require.NoError(t, err)
	ca.cert, err = x509.ParseCertificate(der)
	require.NoError(t, err)
	ca.pem = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return ca
}

// delayedReadErrorConn keeps HTTP/2's read loop from removing a closed connection
// from its pool until the next request has tried to select a connection.
type delayedReadErrorConn struct {
	net.Conn
	release <-chan struct{}
}

func (c *delayedReadErrorConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		<-c.release
	}
	return n, err
}

func TestClientTransport_PeerExpiresOnOpenConnection(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		for _, kind := range []string{"leaf", "intermediate", "root"} {
			for _, renewed := range []bool{false, true} {
				t.Run(fmt.Sprintf("http2=%t/%s/renewed=%t", http2, kind, renewed), func(t *testing.T) {
					now := time.Now().UTC().Truncate(time.Second)
					expires := now.Add(10 * time.Minute)
					root := expiringCA(t, nil, now.Add(4*time.Hour))
					if kind == "root" {
						root = expiringCA(t, nil, expires)
					}
					issuer := root
					if kind == "intermediate" {
						issuer = expiringCA(t, &root, expires)
					}
					leafExpiry := now.Add(2 * time.Hour)
					if kind == "leaf" {
						leafExpiry = expires
					}
					first := issuer.issue(t, certOptions{uris: spiffeURIs("applications-rp"), notAfter: leafExpiry}).tlsCertificate(t)
					if kind == "intermediate" {
						first.Certificate = append(first.Certificate, issuer.cert.Raw)
					}
					var served atomic.Pointer[tls.Certificate]
					served.Store(&first)
					streamCanceled := make(chan struct{})
					srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/stream" {
							w.WriteHeader(http.StatusOK)
							w.(http.Flusher).Flush()
							<-r.Context().Done()
							close(streamCanceled)
							return
						}
						fmt.Fprint(w, r.RemoteAddr)
					}))
					srv.EnableHTTP2 = http2
					srv.TLS = &tls.Config{
						MinVersion: tls.VersionTLS12,
						GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
							return served.Load(), nil
						},
					}
					srv.StartTLS()
					t.Cleanup(srv.Close)

					options := clientOptions(t, root.pem, authz.ModeEnforce)
					transport, err := newClientTransport(options, "applications-rp")
					require.NoError(t, err)
					t.Cleanup(transport.CloseIdleConnections)
					releaseReadError := make(chan struct{})
					var releaseOnce sync.Once
					release := func() { releaseOnce.Do(func() { close(releaseReadError) }) }
					defer release()
					// httptest serves its own certificate to clients that send no SNI, so use a
					// host name and dial the test server.
					var dials atomic.Int32
					transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
						conn, err := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
						if err == nil && http2 && dials.Add(1) == 1 {
							return &delayedReadErrorConn{Conn: conn, release: releaseReadError}, nil
						}
						return conn, err
					}
					baseURL := "https://applications-rp.radius-system.svc:5443"
					client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
					request := func() (bool, error) {
						var reused bool
						req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
							GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
						}), http.MethodGet, baseURL, nil)
						require.NoError(t, err)
						response, err := client.Do(req)
						if err != nil {
							return reused, err
						}
						defer response.Body.Close()
						_, err = io.Copy(io.Discard, response.Body)
						require.NoError(t, err)
						require.Equal(t, http.StatusOK, response.StatusCode)
						if http2 {
							require.Equal(t, 2, response.ProtoMajor)
						}
						return reused, nil
					}
					reused, err := request()
					require.NoError(t, err)
					require.False(t, reused)
					reused, err = request()
					require.NoError(t, err)
					require.True(t, reused, "keep a real TLS connection open across expiry")

					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					var stream *http.Response
					if http2 {
						var streamReused bool
						req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
							GotConn: func(info httptrace.GotConnInfo) { streamReused = info.Reused },
						}), http.MethodGet, baseURL+"/stream", nil)
						require.NoError(t, err)
						stream, err = client.Do(req)
						require.NoError(t, err)
						defer stream.Body.Close()
						require.Equal(t, http.StatusOK, stream.StatusCode)
						require.Equal(t, 2, stream.ProtoMajor)
						require.True(t, streamReused, "hold a stream open on the connection whose certificate will expire")
						select {
						case <-streamCanceled:
							t.Fatal("stream ended before certificate expiry")
						default:
						}
					}

					transport.source.mu.Lock()
					transport.source.now = func() time.Time { return now.Add(30 * time.Minute) }
					transport.source.mu.Unlock()
					if renewed {
						nextRoot := expiringCA(t, nil, now.Add(4*time.Hour))
						next := nextRoot.issue(t, certOptions{uris: spiffeURIs("applications-rp"), notAfter: now.Add(2 * time.Hour)}).tlsCertificate(t)
						served.Store(&next)
						require.NoError(t, os.WriteFile(filepath.Join(options.EffectiveCADirectory(), CAFile), nextRoot.pem, 0o600))
						changed, err := transport.source.Reload()
						require.NoError(t, err)
						require.True(t, changed)
					}
					reused, err = request()
					release()
					if renewed {
						require.NoError(t, err)
						require.False(t, reused, "renewal must replace the expired peer connection")
					} else {
						if kind == "root" {
							requireCode(t, err, authz.CodeCertificateExpired)
						} else {
							require.ErrorContains(t, err, "certificate has expired")
						}
					}
					if http2 {
						_, err := io.Copy(io.Discard, stream.Body)
						require.Error(t, err, "closing the expired connection must interrupt the active response")
						require.NotErrorIs(t, err, context.DeadlineExceeded)
						select {
						case <-streamCanceled:
						case <-ctx.Done():
							t.Fatal("server did not observe cancellation of the active stream")
						}
					}
				})
			}
		}
	}
}

// TestClientTransport_RetiredPool holds a request open on a connection to one server while a
// connection to another server expires. The connection that stays valid must not keep its
// retired pool open: it closes once it goes idle, or once it expires, without replacing the
// current pool again.
func TestClientTransport_RetiredPool(t *testing.T) {
	for _, tc := range []struct {
		name    string
		http2   bool
		expireB bool
	}{
		{name: "http1/expireB=false"},
		{name: "http1/expireB=true", expireB: true},
		{name: "http2/expireB=false", http2: true},
		{name: "http2/expireB=true", http2: true, expireB: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expireB := tc.expireB
			wantProto := 1
			if tc.http2 {
				wantProto = 2
			}
			now := time.Now().UTC().Truncate(time.Second)
			root := expiringCA(t, nil, now.Add(5*time.Hour))
			issue := func(notAfter time.Time) *tls.Certificate {
				cert := root.issue(t, certOptions{uris: spiffeURIs("applications-rp"), notAfter: notAfter}).tlsCertificate(t)
				return &cert
			}
			start := func(cert *atomic.Pointer[tls.Certificate], handler http.HandlerFunc) *httptest.Server {
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, wantProto, r.ProtoMajor)
					handler(w, r)
				}))
				srv.EnableHTTP2 = tc.http2
				srv.TLS = &tls.Config{
					MinVersion: tls.VersionTLS12,
					GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
						return cert.Load(), nil
					},
				}
				srv.StartTLS()
				t.Cleanup(srv.Close)
				return srv
			}

			var certA, certB atomic.Pointer[tls.Certificate]
			certA.Store(issue(now.Add(10 * time.Minute)))
			certB.Store(issue(now.Add(time.Hour)))
			srvA := start(&certA, func(http.ResponseWriter, *http.Request) {})
			entered := make(chan struct{})
			unblock := make(chan struct{})
			srvB := start(&certB, func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				select {
				case <-unblock:
				case <-r.Context().Done():
				}
			})

			transport, err := newClientTransport(clientOptions(t, root.pem, authz.ModeEnforce), "applications-rp")
			require.NoError(t, err)
			// Both servers present the applications-rp SPIFFE ID; separate host names give
			// each its own connection.
			urlA, urlB := "https://a.applications-rp.radius-system.svc", "https://b.applications-rp.radius-system.svc"
			transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				target := srvA.Listener.Addr().String()
				if strings.HasPrefix(addr, "b.") {
					target = srvB.Listener.Addr().String()
				}
				return (&net.Dialer{}).DialContext(ctx, network, target)
			}
			t.Cleanup(transport.CloseIdleConnections)
			client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
			setNow := func(at time.Time) {
				transport.source.mu.Lock()
				transport.source.now = func() time.Time { return at }
				transport.source.mu.Unlock()
			}

			status, err := get(client, urlA)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status)
			pending := make(chan error, 1)
			go func() {
				_, err := get(client, urlB)
				pending <- err
			}()
			select {
			case <-entered:
			case err := <-pending:
				t.Fatalf("request to B ended before reaching its handler: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("request to B did not reach its handler")
			}

			// A's connection expires while B's request is in flight, which retires their pool.
			setNow(now.Add(30 * time.Minute))
			certA.Store(issue(now.Add(4 * time.Hour)))
			status, err = get(client, urlA)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status)
			current := transport.pool()
			require.Equal(t, 2, transport.openConns())

			if expireB {
				setNow(now.Add(2 * time.Hour))
			} else {
				close(unblock)
				require.NoError(t, <-pending)
			}
			status, err = get(client, urlA)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status)
			if expireB {
				require.Error(t, <-pending, "closing the expired connection must interrupt its request")
			}
			require.Same(t, current, transport.pool(), "a connection in a retired pool must not replace the current pool")
			// The retired pool already had CloseIdleConnections called, so net/http's read loop
			// closes B's connection after it delivers B's response rather than pooling it.
			require.Eventually(t, func() bool { return transport.openConns() == 1 }, 5*time.Second, 10*time.Millisecond)

			_, err = get(client, urlA)
			require.NoError(t, err)
			require.Zero(t, transport.retiredPools())
		})
	}
}

func (t *clientTransport) pool() *http.Transport {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current
}

func (t *clientTransport) retiredPools() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.retired)
}

func (t *clientTransport) openConns() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.conns)
}

// get sends GET url and returns the status code.
func get(c *http.Client, url string) (int, error) {
	resp, err := c.Get(url)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func TestNormalizeComponentHostIDNA(t *testing.T) {
	for _, host := range []string{
		"applications-rp.radius-system",
		"ａｐｐｌｉｃａｔｉｏｎｓ-rp.radius-system",
		"applications-rp\u3002radius-system",
		"applications\u00ad-rp.radius-system.svc.cluster.local",
	} {
		_, component, err := NormalizeComponentHost(host, "radius-system", []string{"applications-rp"})
		require.NoError(t, err, host)
		require.Equal(t, "applications-rp", component, host)
	}
	_, component, err := NormalizeComponentHost("applications-rp.other", "radius-system", []string{"applications-rp"})
	require.NoError(t, err)
	require.Empty(t, component)
	_, _, err = NormalizeComponentHost("applications-rp\u200d.radius-system", "radius-system", []string{"applications-rp"})
	require.Error(t, err, "invalid IDNA must fail before classification")
}

// TestNewUpgradeTransport_ExternalEndpointFQDN checks that the external provider accepts an
// endpoint spelled with the cluster domain, and the short aliases, as configured authorities.
func TestNewUpgradeTransport_ExternalEndpointFQDN(t *testing.T) {
	options := authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: testNamespace, TokenDirectory: t.TempDir()}
	writeToken(t, options.TokenDirectory, "dynamic-rp", mintToken(t, "ucp", "dynamic-rp"))
	fqdn := "dynamic-rp." + testNamespace + ".svc.cluster.local:8082"
	rt, err := NewUpgradeTransport(options, &recordingTransport{}, []string{"dynamic-rp"}, "http://"+fqdn)
	require.NoError(t, err)
	external, ok := rt.(*upgradeTransport).secure["dynamic-rp"].(*externalTransport)
	require.True(t, ok)
	require.Contains(t, external.authorities, fqdn)
	require.Contains(t, external.authorities, "dynamic-rp:8082")
	require.Contains(t, external.authorities, "dynamic-rp."+testNamespace+".svc:8082")

	// A trailing dot names the same host on either side of the comparison, but the request
	// dials the configured endpoint, never a short or rooted alias.
	for _, tc := range []struct{ configured, requested, dialed string }{
		{configured: fqdn, requested: "dynamic-rp." + testNamespace + ".svc.cluster.local.:8082", dialed: fqdn},
		{configured: "dynamic-rp." + testNamespace + ".svc.cluster.local.:8082", requested: fqdn, dialed: "dynamic-rp." + testNamespace + ".svc.cluster.local.:8082"},
		{configured: fqdn, requested: "dynamic-rp.:8082", dialed: fqdn},
		{configured: fqdn, requested: "DYNAMIC-RP." + testNamespace + ".:8082", dialed: fqdn},
		// A short alias may resolve elsewhere through the search list, so it dials the configured endpoint.
		{configured: fqdn, requested: "dynamic-rp:8082", dialed: fqdn},
		{configured: fqdn, requested: "dynamic-rp." + testNamespace + ".svc:8082", dialed: fqdn},
		// A full name of a configured short endpoint dials the configured endpoint.
		{configured: "dynamic-rp." + testNamespace + ":8082", requested: fqdn, dialed: "dynamic-rp." + testNamespace + ":8082"},
		{configured: "dynamic-rp." + testNamespace + ":8082", requested: "dynamic-rp." + testNamespace + ".svc.cluster.local.:8082", dialed: "dynamic-rp." + testNamespace + ":8082"},
		{configured: "dynamic-rp." + testNamespace + ":8082", requested: "ｄｙｎａｍｉｃ-rp." + testNamespace + ":8082", dialed: "dynamic-rp." + testNamespace + ":8082"},
	} {
		t.Run(tc.requested, func(t *testing.T) {
			recorder := &recordingTransport{}
			rt, err := NewUpgradeTransport(options, recorder, []string{"dynamic-rp"}, "http://"+tc.configured)
			require.NoError(t, err)
			external := rt.(*upgradeTransport).secure["dynamic-rp"].(*externalTransport)
			reached := errors.New("reached the network")
			var dialed string
			external.Transport = &http.Transport{DialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
				dialed = addr
				return nil, reached
			}}
			req, err := http.NewRequest(http.MethodGet, "http://"+tc.requested+"/", nil)
			require.NoError(t, err)
			requested := req.URL.String()
			resp, err := rt.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			require.ErrorIs(t, err, reached)
			require.Equal(t, tc.dialed, dialed)
			require.Equal(t, requested, req.URL.String(), "caller's request is unchanged")
		})
	}

	t.Run("full name at another port", func(t *testing.T) {
		rt, err := NewUpgradeTransport(options, &recordingTransport{}, []string{"dynamic-rp"}, "http://dynamic-rp."+testNamespace+":8082")
		require.NoError(t, err)
		external := rt.(*upgradeTransport).secure["dynamic-rp"].(*externalTransport)
		external.Transport = &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("an unconfigured port must not be dialed")
			return nil, nil
		}}
		req, err := http.NewRequest(http.MethodGet, "http://dynamic-rp."+testNamespace+".svc.cluster.local:9999/", nil)
		require.NoError(t, err)
		_, err = rt.RoundTrip(req)
		require.ErrorContains(t, err, "refuses unconfigured destination")
	})
}

// TestNewUpgradeTransport_ExternalEndpointsSharePort checks that, with two configured endpoints for
// one component at the same port, an exact configured authority dials itself in either order and an
// alias that names both is refused.
func TestNewUpgradeTransport_ExternalEndpointsSharePort(t *testing.T) {
	options := authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: testNamespace, TokenDirectory: t.TempDir()}
	writeToken(t, options.TokenDirectory, "dynamic-rp", mintToken(t, "ucp", "dynamic-rp"))
	local := "dynamic-rp." + testNamespace + ".svc.cluster.local:8082"
	remote := "dynamic-rp." + testNamespace + ".svc.remote.example:8082"
	svc := "dynamic-rp." + testNamespace + ".svc:8082"

	// dial sends a request for host through a transport configured with endpoints and returns
	// the address dialed, or "" with the error when the request is refused.
	dial := func(t *testing.T, host string, endpoints ...string) (string, error) {
		rt, err := NewUpgradeTransport(options, &recordingTransport{}, []string{"dynamic-rp"}, endpoints...)
		require.NoError(t, err)
		external := rt.(*upgradeTransport).secure["dynamic-rp"].(*externalTransport)
		reached := errors.New("reached the network")
		var dialed string
		external.Transport = &http.Transport{DialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
			dialed = addr
			return nil, reached
		}}
		req, err := http.NewRequest(http.MethodGet, "http://"+host+"/", nil)
		require.NoError(t, err)
		resp, err := rt.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if errors.Is(err, reached) {
			return dialed, nil
		}
		require.Empty(t, dialed)
		return "", err
	}

	for _, tc := range []struct{ configured [2]string }{{[2]string{local, remote}}, {[2]string{remote, local}}} {
		endpoints := []string{"http://" + tc.configured[0], "http://" + tc.configured[1]}
		t.Run(tc.configured[0], func(t *testing.T) {
			for requested, want := range map[string]string{
				local:  local,
				remote: remote,
				"DYNAMIC-RP." + testNamespace + ".svc.remote.example.:8082": remote,
			} {
				dialed, err := dial(t, requested, endpoints...)
				require.NoError(t, err, requested)
				require.Equal(t, want, dialed, requested)
			}
			for _, ambiguous := range []string{"dynamic-rp:8082", svc, "dynamic-rp." + testNamespace + ".svc.other.example:8082"} {
				_, err := dial(t, ambiguous, endpoints...)
				require.ErrorContains(t, err, "refuses unconfigured destination", ambiguous)
			}
		})
	}

	t.Run("exact authority wins over another endpoint's alias", func(t *testing.T) {
		for _, order := range [][]string{{svc, local}, {local, svc}} {
			for _, host := range []string{svc, local} {
				dialed, err := dial(t, host, "http://"+order[0], "http://"+order[1])
				require.NoError(t, err)
				require.Equal(t, host, dialed)
			}
			// Another qualified spelling names both endpoints, so it is refused without dialing.
			_, err := dial(t, "dynamic-rp."+testNamespace+".svc.other.example:8082", "http://"+order[0], "http://"+order[1])
			require.ErrorContains(t, err, "refuses unconfigured destination")
		}
	})
}

// TestUpgradeTransport_IDNAEquivalentHosts checks that a component name spelled in a form net/http
// maps to the component's ASCII name before dialing never takes the plain transport.
func TestUpgradeTransport_IDNAEquivalentHosts(t *testing.T) {
	equivalent := []string{
		"http://ａｐｐｌｉｃａｔｉｏｎｓ-rp.radius-system:5443/a",
		"http://applications-rp\u3002radius-system:5443/a",
		"http://applications\u00ad-rp.radius-system.svc.cluster.local:5443/a",
	}
	for _, u := range equivalent {
		reached := errors.New("reached the network")
		var dialed string
		dialer := &http.Transport{DialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
			dialed = addr
			return nil, reached
		}}
		req, err := http.NewRequest(http.MethodGet, u, nil)
		require.NoError(t, err)
		_, err = dialer.RoundTrip(req)
		require.ErrorIs(t, err, reached)
		require.True(t, strings.HasPrefix(dialed, "applications-rp.radius-system"), "net/http dials %q for %s", dialed, u)
	}

	ca := newCA(t)
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			plain, secure := &recordingTransport{}, &recordingTransport{}
			rt, err := NewUpgradeTransport(clientOptions(t, ca.pem, mode), plain, []string{"applications-rp"})
			require.NoError(t, err)
			rt.(*upgradeTransport).secure["applications-rp"] = secure
			for _, u := range equivalent {
				req, err := http.NewRequest(http.MethodGet, u, nil)
				require.NoError(t, err)
				_, err = rt.RoundTrip(req)
				require.NoError(t, err)
			}
			require.Empty(t, plain.urls)
			require.Len(t, secure.urls, len(equivalent))

			// A host net/http cannot convert would be dialed as spelled, so it is refused.
			body := &closeRecorder{Reader: strings.NewReader("body")}
			req, err := http.NewRequest(http.MethodGet, "http://applications-rp\u200d.radius-system:5443/a", body)
			require.NoError(t, err)
			_, err = rt.RoundTrip(req)
			require.Error(t, err)
			require.Empty(t, plain.urls)
			require.True(t, body.closed.Load())
		})
	}
}

// TestNewUpgradeTransport_ExternalEndpointsShareAlias checks that, when several configured
// endpoints spell one component, a request for a configured authority dials that authority in
// either declaration order, and a short alias that names more than one endpoint is refused rather
// than sent to whichever endpoint was declared first.
func TestNewUpgradeTransport_ExternalEndpointsShareAlias(t *testing.T) {
	options := authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: testNamespace, TokenDirectory: t.TempDir()}
	writeToken(t, options.TokenDirectory, "bicep-de", mintToken(t, "ucp", "bicep-de"))
	remote := "bicep-de." + testNamespace + ".svc.east.example:6443"
	local := "bicep-de:6443"
	relative := "bicep-de." + testNamespace + ".svc:6443"
	rooted := "bicep-de." + testNamespace + ".svc.:6443"

	for _, tc := range []struct {
		name              string
		endpoints         []string
		requested, dialed string
	}{
		{name: "explicit after alias owner", endpoints: []string{remote, local}, requested: local, dialed: local},
		{name: "explicit before alias owner", endpoints: []string{local, remote}, requested: local, dialed: local},
		{name: "fqdn with short endpoint", endpoints: []string{local, remote}, requested: remote, dialed: remote},
		{name: "unique alias", endpoints: []string{remote}, requested: "bicep-de." + testNamespace + ":6443", dialed: remote},
		// A rooted name skips the resolver search list, so it is a different dial target from its relative spelling.
		{name: "relative beside rooted", endpoints: []string{rooted, relative}, requested: relative, dialed: relative},
		{name: "rooted beside relative", endpoints: []string{relative, rooted}, requested: rooted, dialed: rooted},
		{name: "unconfigured spelling of two targets", endpoints: []string{relative, rooted}, requested: "BICEP-DE." + testNamespace + ".SVC:6443", dialed: relative},
		// An alias of two endpoints stays refused even when it is the relative form of a rooted endpoint.
		{name: "ambiguous relative of rooted", endpoints: []string{rooted, remote}, requested: relative},
		{name: "ambiguous relative of rooted reversed", endpoints: []string{remote, rooted}, requested: relative},
		// A configured spelling that is also an alias of another endpoint dials itself, but its
		// rooted form is ambiguous.
		{name: "configured relative shared with fqdn", endpoints: []string{relative, remote}, requested: relative, dialed: relative},
		{name: "rooted form of shared relative", endpoints: []string{relative, remote}, requested: rooted},
		{name: "rooted form of shared relative reversed", endpoints: []string{remote, relative}, requested: rooted},
		{name: "ambiguous alias", endpoints: []string{remote, "bicep-de." + testNamespace + ".svc.west.example:6443"}, requested: local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var endpoints []string
			for _, e := range tc.endpoints {
				endpoints = append(endpoints, "http://"+e)
			}
			rt, err := NewUpgradeTransport(options, &recordingTransport{}, []string{"bicep-de"}, endpoints...)
			require.NoError(t, err)
			external := rt.(*upgradeTransport).secure["bicep-de"].(*externalTransport)
			reached := errors.New("reached the network")
			var dialed string
			external.Transport = &http.Transport{DialContext: func(_ context.Context, _ string, addr string) (net.Conn, error) {
				dialed = addr
				return nil, reached
			}}
			req, err := http.NewRequest(http.MethodGet, "http://"+tc.requested+"/", nil)
			require.NoError(t, err)
			resp, err := rt.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if tc.dialed == "" {
				require.ErrorContains(t, err, "refuses unconfigured destination")
				require.Empty(t, dialed)
				return
			}
			require.ErrorIs(t, err, reached)
			require.Equal(t, tc.dialed, dialed)
		})
	}
}

func TestNewUpgradeTransport_ExternalEffectivePorts(t *testing.T) {
	t.Parallel()
	east := "bicep-de." + testNamespace + ".svc.east.example"
	west := "bicep-de." + testNamespace + ".svc.west.example"
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		for _, tc := range []struct {
			name      string
			endpoints []string
			refused   []string
			allowed   map[string]string
		}{
			{
				name: "default port ambiguity", endpoints: []string{east, west + ":80"},
				refused: []string{"bicep-de", "bicep-de:80", "bicep-de:080", "bicep-de." + testNamespace + ".svc:80"},
				allowed: map[string]string{east: east, west + ":80": west + ":80"},
			},
			{
				name: "padded port ambiguity", endpoints: []string{east + ":6443", west + ":06443"},
				refused: []string{"bicep-de:6443", "bicep-de:06443"},
				allowed: map[string]string{east + ":6443": east + ":6443", west + ":06443": west + ":06443"},
			},
			{
				name: "repeated destination", endpoints: []string{east, east},
				allowed: map[string]string{"bicep-de": east, "bicep-de:80": east, "bicep-de:080": east},
			},
			{
				name: "same destination different port spelling", endpoints: []string{east, east + ":80"},
				allowed: map[string]string{east: east, east + ":80": east + ":80", "bicep-de": east, "bicep-de:080": east},
			},
			{
				name: "empty port", endpoints: []string{east + ":"},
				allowed: map[string]string{east + ":": east, east: east, "bicep-de:80": east},
			},
			{
				name: "rooted empty port", endpoints: []string{east + ".:"},
				allowed: map[string]string{east + ".:": east + ".", east + ".": east + ".", "bicep-de:80": east + "."},
			},
		} {
			for _, reversed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/reversed=%t", mode, tc.name, reversed), func(t *testing.T) {
					t.Parallel()
					options := authz.Options{Mode: mode, TLSProvider: authz.TLSProviderExternal, Namespace: testNamespace, TokenDirectory: t.TempDir()}
					writeToken(t, options.TokenDirectory, "bicep-de", "engine-token")
					var endpoints []string
					for i := range tc.endpoints {
						if reversed {
							i = len(tc.endpoints) - 1 - i
						}

						endpoints = append(endpoints, "http://"+tc.endpoints[i])
					}
					plain := &recordingTransport{}
					rt, err := NewUpgradeTransport(options, plain, []string{"bicep-de"}, endpoints...)
					require.NoError(t, err)
					external := rt.(*upgradeTransport).secure["bicep-de"].(*externalTransport)
					var dialed string
					hosts := make(chan string, 1)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						hosts <- r.Host
						w.WriteHeader(http.StatusNoContent)
					}))
					t.Cleanup(server.Close)
					dialer := &net.Dialer{}
					external.Transport = &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						dialed = addr
						return dialer.DialContext(ctx, network, server.Listener.Addr().String())
					}}
					t.Cleanup(external.CloseIdleConnections)
					client := &http.Client{Transport: rt, Timeout: 5 * time.Second}
					for _, host := range tc.refused {
						dialed = ""
						request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host+"/", nil)
						require.NoError(t, err)
						response, err := client.Do(request)
						if response != nil {
							require.NoError(t, response.Body.Close())
						}
						require.ErrorContains(t, err, "refuses unconfigured destination", host)
						require.Empty(t, dialed, host)
						require.Empty(t, hosts, "no receiver sees an ambiguous request")
					}
					for host, target := range tc.allowed {
						// Equivalent configured destinations retain the first spelling for aliases.
						if reversed && tc.name == "same destination different port spelling" && (host == "bicep-de" || strings.HasPrefix(host, "bicep-de:")) {
							target = east + ":80"
						}
						request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host+"/", nil)
						require.NoError(t, err)
						response, err := client.Do(request)
						require.NoError(t, err, host)
						require.NoError(t, response.Body.Close())
						require.Equal(t, http.StatusNoContent, response.StatusCode)
						address := target
						if !strings.Contains(address, ":") {
							address += ":80"
						}
						require.Equal(t, address, dialed, host)
						select {
						case got := <-hosts:
							require.Equal(t, target, got, host)
						default:
							t.Fatal("response completed without reaching the receiver")
						}
					}
					require.Empty(t, plain.urls)
				})
			}
		}
	}
}

func TestNewUpgradeTransport_ExternalUnicodeDestinations(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		for _, labels := range [][2]string{{"\u03bf\u03c2", "\u03bf\u03c3"}, {"\u0130", "i"}} {
			for _, reversed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/%s/reversed=%t", mode, labels[0], labels[1], reversed), func(t *testing.T) {
					t.Parallel()
					options := authz.Options{Mode: mode, TLSProvider: authz.TLSProviderExternal, Namespace: testNamespace, TokenDirectory: t.TempDir()}
					writeToken(t, options.TokenDirectory, "bicep-de", "test-engine-token")
					hosts := []string{
						"bicep-de." + testNamespace + ".svc." + labels[0] + ":6443",
						"bicep-de." + testNamespace + ".svc." + labels[1] + ":6443",
					}
					if reversed {
						hosts[0], hosts[1] = hosts[1], hosts[0]
					}
					plain := &recordingTransport{}
					rt, err := NewUpgradeTransport(options, plain, []string{"bicep-de"}, "http://"+hosts[0], "http://"+hosts[1])
					require.NoError(t, err)
					external := rt.(*upgradeTransport).secure["bicep-de"].(*externalTransport)
					type received struct{ host, body, token string }
					seen := make(chan received, 1)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, err := io.ReadAll(r.Body)
						if err != nil {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						seen <- received{r.Host, string(body), r.Header.Get("Authorization")}
						w.WriteHeader(http.StatusNoContent)
					}))
					t.Cleanup(server.Close)
					var dialed string
					dialer := &net.Dialer{}
					external.Transport = &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						dialed = addr
						return dialer.DialContext(ctx, network, server.Listener.Addr().String())
					}}
					t.Cleanup(external.CloseIdleConnections)
					client := &http.Client{Transport: rt, Timeout: 5 * time.Second}
					for _, host := range hosts {
						for _, requested := range []string{host, "BICEP-DE." + strings.TrimPrefix(host, "bicep-de.")} {
							const body = `{"parameters":{"secret":{"value":"harmless-sentinel"}}}`
							request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+requested+"/preflight", strings.NewReader(body))
							require.NoError(t, err)
							response, err := client.Do(request)
							require.NoError(t, err)
							require.NoError(t, response.Body.Close())
							require.Equal(t, http.StatusNoContent, response.StatusCode)
							// HTTP uses different IDNA profiles for dialing and the Host header.
							name, port, err := net.SplitHostPort(host)
							require.NoError(t, err)
							wantDial, err := idna.Lookup.ToASCII(name)
							require.NoError(t, err)
							wantHost, err := idna.ToASCII(name)
							require.NoError(t, err)
							require.Equal(t, net.JoinHostPort(wantDial, port), dialed, requested)
							select {
							case got := <-seen:
								require.Equal(t, received{net.JoinHostPort(wantHost, port), body, "Bearer test-engine-token"}, got, requested)
							default:
								t.Fatal("response completed without receiver dispatch")
							}
						}
					}
					dialed = ""
					request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://bicep-de:6443/preflight", strings.NewReader("must-not-arrive"))
					require.NoError(t, err)
					response, err := client.Do(request)
					if response != nil {
						require.NoError(t, response.Body.Close())
					}
					require.ErrorContains(t, err, "refuses unconfigured destination")
					require.Empty(t, dialed)
					require.Empty(t, seen)
					require.Empty(t, plain.urls)
				})
			}
		}
	}
}

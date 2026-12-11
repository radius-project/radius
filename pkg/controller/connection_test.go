// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package controller

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/authz/token"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/config"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/client-go/rest"
)

func controllerTrust(t *testing.T) (string, *x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(cert)
	require.NoError(t, err)
	dir := t.TempDir()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert})
	require.NoError(t, os.WriteFile(filepath.Join(dir, mtls.CAFile), certPEM, 0o600))
	return dir, ca, key
}

func controllerToken(t *testing.T, key *ecdsa.PrivateKey, audience string, serial int) string {
	t.Helper()
	now := time.Now()
	signed := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": "https://kubernetes.test", "sub": "system:serviceaccount:radius-system:controller",
		"aud": []string{audience}, "exp": now.Add(time.Hour).Unix(), "nbf": now.Add(-time.Minute).Unix(),
		"jti": fmt.Sprint(serial),
		"kubernetes.io": map[string]any{
			"namespace":      "radius-system",
			"serviceaccount": map[string]string{"name": "controller", "uid": "controller-uid"},
		},
	})
	signed.Header["kid"] = "cluster-key"
	value, err := signed.SignedString(key)
	require.NoError(t, err)
	return value
}

func writeControllerToken(t *testing.T, dir, receiver, value string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, receiver), 0o700))
	path := filepath.Join(dir, receiver, mtls.TokenFile)
	require.NoError(t, os.WriteFile(path, []byte(value), 0o600))
	return path
}

func TestControllerConnection(t *testing.T) {
	dir, _, signingKey := controllerTrust(t)
	tokens := t.TempDir()
	writeControllerToken(t, tokens, "ucp", controllerToken(t, signingKey, "ucp", 1))
	wrongReceiver := t.TempDir()
	writeControllerToken(t, wrongReceiver, "applications-rp", controllerToken(t, signingKey, "applications-rp", 1))
	legacy, err := sdk.NewDirectConnection("http://legacy-ucp:9000")
	require.NoError(t, err)
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			for _, tc := range []struct {
				name, kind, endpoint, trust, tokens string
				wantError                           bool
				provider                            authz.TLSProvider
			}{
				{"CA and UCP token without client certificate", "direct", "https://ucp.radius-system.svc:9444/apis/api.ucp.dev/v1alpha3", dir, tokens, false, ""},
				{"Service FQDN", "direct", "https://ucp.radius-system.svc.cluster.local:9444/apis/api.ucp.dev/v1alpha3", dir, tokens, false, ""},
				{"rooted Service FQDN", "direct", "https://UCP.RADIUS-SYSTEM.SVC.CLUSTER.LOCAL.:9444", dir, tokens, false, ""},
				{"rooted Service name", "direct", "https://UCP.RADIUS-SYSTEM.SVC.:9444", dir, tokens, false, ""},
				{"rooted short name", "direct", "https://ucp.:9444", dir, tokens, true, ""},
				{"rooted namespace alias", "direct", "https://ucp.radius-system.:9444", dir, tokens, true, ""},
				{"unrelated Service suffix", "direct", "https://ucp.radius-system.svc.attacker.invalid:9444", dir, tokens, true, ""},
				{"ambient Kubernetes user", "kubernetes", "", dir, tokens, true, ""},
				{"plaintext endpoint", "direct", "http://ucp.radius-system.svc:9444", dir, tokens, true, ""},
				{"other component endpoint", "direct", "https://applications-rp.radius-system.svc:9444", dir, tokens, true, ""},
				{"other namespace endpoint", "direct", "https://ucp.other.svc:9444", dir, tokens, true, ""},
				{"URL credentials", "direct", "https://user:password@ucp.radius-system.svc:9444", dir, tokens, true, ""},
				{"missing CA", "direct", "https://ucp.radius-system.svc:9444", t.TempDir(), tokens, true, ""},
				{"missing token", "direct", "https://ucp.radius-system.svc:9444", dir, t.TempDir(), true, ""},
				{"wrong receiver token directory", "direct", "https://ucp.radius-system.svc:9444", dir, wrongReceiver, true, ""},
				{"external", "direct", "http://ucp.radius-system.svc:9444", "", tokens, false, authz.TLSProviderExternal},
				{"external FQDN", "direct", "http://ucp.radius-system.svc.cluster.local:9444", "", tokens, false, authz.TLSProviderExternal},
				{"external rooted FQDN", "direct", "http://UCP.RADIUS-SYSTEM.SVC.CLUSTER.LOCAL.:9444", "", tokens, false, authz.TLSProviderExternal},
				{"external rooted Service", "direct", "http://UCP.RADIUS-SYSTEM.SVC.:9444", "", tokens, false, authz.TLSProviderExternal},
				{"external rooted short name", "direct", "http://ucp.:9444", "", tokens, true, authz.TLSProviderExternal},
				{"external rooted namespace alias", "direct", "http://ucp.radius-system.:9444", "", tokens, true, authz.TLSProviderExternal},
				{"external unrelated suffix", "direct", "http://ucp.radius-system.svc.attacker.invalid:9444", "", tokens, true, authz.TLSProviderExternal},
				{"external HTTPS", "direct", "https://ucp.radius-system.svc:9444", "", tokens, true, authz.TLSProviderExternal},
				{"external other namespace", "direct", "http://ucp.other.svc:9444", "", tokens, true, authz.TLSProviderExternal},
				{"external other component", "direct", "http://applications-rp.radius-system.svc:9444", "", tokens, true, authz.TLSProviderExternal},
				{"external missing token", "direct", "http://ucp.radius-system.svc:9444", "", t.TempDir(), true, authz.TLSProviderExternal},
			} {
				t.Run(tc.name, func(t *testing.T) {
					options := hostoptions.HostOptions{
						Config: &hostoptions.ProviderConfig{
							Authorization: authz.Options{Mode: mode, TLSProvider: tc.provider, Namespace: "radius-system", CertificateDirectory: tc.trust, TokenDirectory: tc.tokens},
							UCP: config.UCPOptions{
								Kind: tc.kind, Direct: &config.UCPDirectConnectionOptions{Endpoint: tc.endpoint},
							},
						},
						UCPConnection: legacy,
					}
					connection, err := controllerConnection(options)
					if mode == authz.ModeOff {
						require.NoError(t, err)
						require.Same(t, legacy, connection)
						issuer, err := sourceIssuer(options.Config.Authorization, connection)
						require.NoError(t, err)
						require.Nil(t, issuer, "Off never issues records")
					} else if tc.wantError {
						require.Error(t, err)
						require.Nil(t, connection)
					} else {
						require.NoError(t, err)
						require.NotSame(t, legacy, connection, "enabled controller never trusts an injected ambient-user connection")
						require.Equal(t, tc.endpoint, connection.Endpoint())
						require.NotNil(t, connection.Client().Transport)
						issuer, err := sourceIssuer(options.Config.Authorization, connection)
						require.NoError(t, err)
						require.NotNil(t, issuer)
						_, err = sourceIssuer(options.Config.Authorization, relativeConnection{connection})
						require.Error(t, err)
						if tc.provider == authz.TLSProviderExternal {
							req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://unconfigured.invalid:9444/", nil)
							require.NoError(t, err)
							_, err = connection.Client().Transport.RoundTrip(req)
							require.ErrorContains(t, err, "unconfigured destination")
						}
					}
				})
			}
		})
	}
}

// relativeConnection reports an endpoint the issuer must refuse.
type relativeConnection struct{ sdk.Connection }

func (relativeConnection) Endpoint() string { return "relative" }

func TestControllerConnectionMissingConfiguration(t *testing.T) {
	for _, config := range []*hostoptions.ProviderConfig{
		nil, {},
		{Authorization: authz.Options{Mode: "invalid"}},
		{Authorization: authz.Options{Mode: authz.ModeEnforce, TLSProvider: "invalid"}},
		{Authorization: authz.Options{Mode: authz.ModeEnforce}, UCP: config.UCPOptions{
			Kind: "direct", Direct: &config.UCPDirectConnectionOptions{Endpoint: "://invalid"},
		}},
	} {
		_, err := controllerConnection(hostoptions.HostOptions{Config: config})
		require.Error(t, err)
	}
	require.ErrorContains(t, (&Service{}).Run(t.Context()), "configure controller UCP identity:")
}

func controllerServiceFixture(t *testing.T) (*Service, map[string][]byte) {
	t.Helper()
	dir, _, signingKey := controllerTrust(t)
	tokens := t.TempDir()
	writeControllerToken(t, tokens, "ucp", controllerToken(t, signingKey, "ucp", 1))
	responses := map[string][]byte{
		"/api":                          []byte(`{"kind":"APIVersions","apiVersion":"v1","versions":["v1"]}`),
		"/apis":                         []byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"apiextensions.k8s.io","versions":[{"groupVersion":"apiextensions.k8s.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apiextensions.k8s.io/v1","version":"v1"}}]}`),
		"/api/v1":                       []byte(`{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"v1","resources":[]}`),
		"/apis/apiextensions.k8s.io/v1": []byte(`{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"apiextensions.k8s.io/v1","resources":[{"name":"customresourcedefinitions","kind":"CustomResourceDefinition","namespaced":false,"verbs":["get"]}]}`),
	}
	resource, template := deploymentStatusCRDs(t)
	for _, crd := range []*apiextensionsv1.CustomResourceDefinition{resource, template} {
		data, err := json.Marshal(crd)
		require.NoError(t, err)
		responses["/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"+crd.Name] = data
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, ok := responses[req.URL.Path]
		if !ok {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(data); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(api.Close)
	port := int32(0)
	s := &Service{Options: hostoptions.HostOptions{
		K8sConfig: &rest.Config{Host: api.URL},
		Config: &hostoptions.ProviderConfig{
			Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system", CertificateDirectory: dir, TokenDirectory: tokens},
			UCP: config.UCPOptions{Kind: "direct", Direct: &config.UCPDirectConnectionOptions{
				Endpoint: "https://ucp.radius-system.svc:9444",
			}},
			WorkerServer: &hostoptions.WorkerServerOptions{Port: &port},
		},
	}}
	return s, responses
}

func TestControllerServiceWiresAuthenticatedConnection(t *testing.T) {
	s, _ := controllerServiceFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.Run(ctx))
}

func TestC3ServiceWiresAuthorization(t *testing.T) {
	for _, tc := range []struct {
		failure, prefix string
		modify          func(*authz.Options, map[string][]byte)
	}{
		{"invalid mapping", "configure controller namespace policy", func(o *authz.Options, _ map[string][]byte) {
			o.NamespaceMappings = authz.NamespaceMappings{"team-a": {}}
		}},
		{"invalid gitops source", "configure controller gitops sources", func(o *authz.Options, _ map[string][]byte) {
			o.GitOpsSources = authz.GitOpsSources{{Namespace: "flux-system", Name: "platform"}}
		}},
		{"missing CRD", "failed to migrate deployment status schemas", func(_ *authz.Options, responses map[string][]byte) {
			delete(responses, "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/deploymentresources.radapp.io")
		}},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			s, responses := controllerServiceFixture(t)
			tc.modify(&s.Options.Config.Authorization, responses)
			require.ErrorContains(t, s.Run(t.Context()), tc.prefix)
		})
	}
}

type controllerSigningKeys struct {
	key   crypto.PublicKey
	reads atomic.Int32
}

func (s *controllerSigningKeys) Fetch(context.Context) (token.KeySet, error) {
	s.reads.Add(1)
	return token.KeySet{
		Issuer: "https://kubernetes.test", Keys: map[string]crypto.PublicKey{"cluster-key": s.key},
	}, nil
}

func controllerServerCertificate(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, component string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	uri, err := url.Parse(mtls.SPIFFEID(mtls.DefaultTrustDomain, "radius-system", component))
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), URIs: []*url.URL{uri},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, key.Public(), caKey)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestControllerConnectionTokenTransport(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			caDir, ca, key := controllerTrust(t)
			signingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(t, err)
			keys := &controllerSigningKeys{key: signingKey.Public()}
			var verificationTime atomic.Int64
			verificationTime.Store(time.Now().Unix())
			verifier, err := token.New(token.Config{
				Namespace: "radius-system", Audience: "ucp", Keys: keys,
				Now: func() time.Time { return time.Unix(verificationTime.Load(), 0) },
			})
			require.NoError(t, err)
			require.NoError(t, verifier.Refresh(t.Context()))
			var received atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received.Add(1)
				if len(r.TLS.PeerCertificates) != 0 {
					t.Error("controller sent a client certificate")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				id, err := verifier.VerifyRequest(r)
				if err != nil {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if id.String() != "controller.radius-system.svc" {
					t.Errorf("unexpected verified caller: %s", id.String())
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			server.TLS = &tls.Config{
				MinVersion: tls.VersionTLS12, ClientAuth: tls.RequestClientCert,
				Certificates: []tls.Certificate{controllerServerCertificate(t, ca, key, "ucp")},
			}
			server.StartTLS()
			t.Cleanup(server.Close)
			tokenDir := t.TempDir()
			tokenPath := writeControllerToken(t, tokenDir, "ucp", controllerToken(t, signingKey, "ucp", 1))
			conn, err := controllerConnection(hostoptions.HostOptions{Config: &hostoptions.ProviderConfig{
				Authorization: authz.Options{
					Mode: mode, Namespace: "radius-system", CADirectory: caDir,
					CertificateDirectory: t.TempDir(), TokenDirectory: tokenDir,
				},
				UCP: config.UCPOptions{
					Kind: "direct", Direct: &config.UCPDirectConnectionOptions{Endpoint: "https://ucp.radius-system.svc:9444"},
				},
			}})
			require.NoError(t, err)
			c := conn.Client()
			t.Cleanup(c.CloseIdleConnections)
			check := func(status int) {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer ambient-user-must-not-be-forwarded")
				resp, err := c.Do(req)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, status, resp.StatusCode)
			}
			check(http.StatusNoContent)
			require.Equal(t, int32(1), keys.reads.Load(), "known tokens verify offline without a key fetch")
			rotate := func(audience string, serial int) {
				t.Helper()
				// Replace the projection, as kubelet does, with a different-sized token.
				require.NoError(t, os.WriteFile(tokenPath+".rotated", []byte(controllerToken(t, signingKey, audience, serial)), 0o600))
				require.NoError(t, os.Rename(tokenPath+".rotated", tokenPath))
			}
			rotate("applications-rp", 22)
			check(http.StatusUnauthorized)
			rotate("ucp", 333)
			check(http.StatusNoContent)
			require.Equal(t, int32(1), keys.reads.Load(), "token rotation must not require TokenReview or new signing keys")
			verificationTime.Store(time.Now().Add(token.DefaultMaxKeyAge + time.Minute).Unix())
			check(http.StatusUnauthorized)
			require.Equal(t, int32(1), keys.reads.Load(), "stale cached signing keys must fail closed")
			require.NoError(t, os.Remove(tokenPath))
			_, err = c.Get(server.URL)
			require.ErrorContains(t, err, "ServiceAccount token")
			require.Equal(t, int32(4), received.Load(), "missing token must not fall back to another identity")
			writeControllerToken(t, tokenDir, "ucp", controllerToken(t, signingKey, "ucp", 4444))

			other := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("controller sent its UCP token to a server with another SPIFFE identity")
			}))
			other.TLS = &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{controllerServerCertificate(t, ca, key, "applications-rp")},
			}
			other.StartTLS()
			t.Cleanup(other.Close)
			_, err = c.Get(other.URL)
			require.ErrorContains(t, err, "SPIFFE ID")
			require.Equal(t, int32(4), received.Load())
		})
	}
}

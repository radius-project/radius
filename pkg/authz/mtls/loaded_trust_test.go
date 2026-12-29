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
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
)

const testReportPodUID = "6c1f5b0e-2a4b-4d1e-9f3a-0b7e5c2d8a11"

// mintPodBoundToken is mintToken with the kubernetes.io.pod claim of a pod-bound token.
func mintPodBoundToken(t *testing.T, account, audience string) string {
	t.Helper()
	claims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(mintToken(t, account, audience), claims)
	require.NoError(t, err)
	claims["kubernetes.io"].(map[string]any)["pod"] = map[string]any{"name": account + "-0", "uid": testReportPodUID}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = testKeyID
	signed, err := tok.SignedString(signingKey)
	require.NoError(t, err)
	return signed
}

func TestSourceLoadedAuthority(t *testing.T) {
	t.Parallel()
	ca, other := newCA(t), newCA(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, CAFile), ca.pem, 0o600))
	source, err := NewTrustSource(dir)
	require.NoError(t, err)

	first, err := source.LoadedAuthority()
	require.NoError(t, err)
	digest, fingerprints, err := TrustBundleDigest(ca.pem, time.Now())
	require.NoError(t, err)
	require.Equal(t, digest, first.TrustBundleSHA256)
	require.Equal(t, fingerprints, first.CASHA256)
	require.NotZero(t, first.Generation)

	unchanged, err := source.LoadedAuthority()
	require.NoError(t, err)
	require.Equal(t, first, unchanged)

	require.NoError(t, os.WriteFile(filepath.Join(dir, CAFile), bytes.Join([][]byte{ca.pem, other.pem}, nil), 0o600))
	rotated, err := source.LoadedAuthority()
	require.NoError(t, err)
	require.Greater(t, rotated.Generation, first.Generation)
	require.Len(t, rotated.CASHA256, 2)

	serving := t.TempDir()
	writeFiles(t, serving, ca.issue(t, certOptions{dnsNames: []string{"ucp.radius-system.svc"}}), ca.pem)
	pair, err := NewCertificateSource(serving)
	require.NoError(t, err)
	_, err = pair.LoadedAuthority()
	require.Error(t, err)
}

func TestSharedClientTrustSourceRequiresRadiusProvider(t *testing.T) {
	t.Parallel()
	_, err := SharedClientTrustSource(authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: testNamespace})
	require.Error(t, err)

	ca := newCA(t)
	options := clientOptions(t, ca.pem, authz.ModeEnforce)
	shared, err := SharedClientTrustSource(options)
	require.NoError(t, err)
	again, err := sharedTrustSource(options.EffectiveCADirectory())
	require.NoError(t, err)
	require.Same(t, again, shared, "reports must describe the transport's own Source")
}

func TestAuthorizeCallerLoadedTrustReport(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	callers := make(chan LoadedTrustCaller, 4)
	srv := startServerWithHandler(t, ca, authz.ModeDryRun, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, ok := LoadedTrustCallerFromContext(r.Context())
		if ok {
			callers <- caller
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	c := client(t, ca)
	report := "https://" + srv.url + LoadedTrustReportPath
	_, roots, err := TrustBundleDigest(ca.pem, time.Now())
	require.NoError(t, err)

	t.Run("pod-bound token attaches pod and served roots", func(t *testing.T) {
		require.Equal(t, http.StatusNoContent, send(t, c, report, "Bearer "+mintPodBoundToken(t, "ucp", "applications-rp")))
		caller := <-callers
		require.Equal(t, testReportPodUID, caller.Pod.UID)
		require.Equal(t, roots, caller.Served.RootSHA256)
		require.Len(t, caller.Served.LeafSHA256, 64)
	})

	t.Run("unbound token is denied even in dryRun", func(t *testing.T) {
		require.Equal(t, http.StatusUnauthorized, send(t, c, report, "Bearer "+mintToken(t, "ucp", "applications-rp")))
		require.Equal(t, http.StatusUnauthorized, send(t, c, report, ""))
	})

	t.Run("other routes keep dryRun behavior and never carry a report caller", func(t *testing.T) {
		require.Equal(t, http.StatusNoContent, send(t, c, "https://"+srv.url+"/other", ""))
		require.Equal(t, http.StatusNoContent, send(t, c, "https://"+srv.url+"/other", "Bearer "+mintPodBoundToken(t, "ucp", "applications-rp")))
		require.Empty(t, callers)
	})
}

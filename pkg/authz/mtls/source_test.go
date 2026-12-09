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
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// kubeletDir mimics a Secret volume: files are symlinks into ..data, which points at
// a timestamped directory that kubelet swaps atomically on update.
type kubeletDir struct {
	root string
	n    int
}

// currentCert returns the certificate of the source's current material.
func currentCert(src *Source) (*tls.Certificate, error) {
	m, err := src.load()
	if err != nil {
		return nil, err
	}
	return m.cert, nil
}

func newKubeletDir(t *testing.T, cert testCert, caPEM []byte) *kubeletDir {
	t.Helper()
	k := &kubeletDir{root: t.TempDir()}
	k.update(t, cert, caPEM)
	for _, name := range []string{CertFile, KeyFile, CAFile} {
		require.NoError(t, os.Symlink(filepath.Join("..data", name), filepath.Join(k.root, name)))
	}
	return k
}

func (k *kubeletDir) update(t *testing.T, cert testCert, caPEM []byte) {
	t.Helper()
	require.NoError(t, k.stage(t, cert, caPEM)())
}

// stage writes a new version and returns a function that swaps ..data to it, as kubelet does.
func (k *kubeletDir) stage(t *testing.T, cert testCert, caPEM []byte) func() error {
	t.Helper()
	k.n++
	version := filepath.Join(k.root, fmt.Sprintf("..version%d", k.n))
	require.NoError(t, os.Mkdir(version, 0o700))
	writeFiles(t, version, cert, caPEM)

	tmp := filepath.Join(k.root, "..data_tmp")
	require.NoError(t, os.Symlink(filepath.Base(version), tmp))
	return func() error { return os.Rename(tmp, filepath.Join(k.root, "..data")) }
}

func TestNewSource_Errors(t *testing.T) {
	t.Parallel()
	ca := newCA(t)

	t.Run("missing files", func(t *testing.T) {
		t.Parallel()
		_, err := NewSource(t.TempDir())
		require.Error(t, err)
	})

	t.Run("expired own certificate", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFiles(t, dir, ca.issue(t, certOptions{
			uris:      spiffeURIs("ucp"),
			notBefore: time.Now().Add(-2 * time.Hour),
			notAfter:  time.Now().Add(-time.Hour),
		}), ca.pem)
		_, err := NewSource(dir)
		requireCode(t, err, "CertificateExpired")
	})

	t.Run("empty CA bundle", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFiles(t, dir, ca.issue(t, certOptions{uris: spiffeURIs("ucp")}), []byte("not a certificate"))
		_, err := NewSource(dir)
		require.Error(t, err)
	})

	t.Run("certificate from another CA", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeFiles(t, dir, newCA(t).issue(t, certOptions{uris: spiffeURIs("ucp")}), ca.pem)
		_, err := NewSource(dir)
		require.ErrorContains(t, err, "not issued by the CA bundle")
	})
}

func TestSource_DedicatedIntermediateCA(t *testing.T) {
	t.Parallel()
	root := newCA(t)
	newIntermediate := func(t *testing.T, parent testCA, name string) testCA {
		t.Helper()
		key := ecKey(t, elliptic.P256())
		template := &x509.Certificate{
			SerialNumber:                big.NewInt(2),
			Subject:                     pkix.Name{CommonName: name},
			NotBefore:                   parent.cert.NotBefore,
			NotAfter:                    parent.cert.NotAfter,
			IsCA:                        true,
			BasicConstraintsValid:       true,
			MaxPathLenZero:              true,
			KeyUsage:                    x509.KeyUsageCertSign,
			PermittedDNSDomainsCritical: true,
			PermittedDNSDomains:         []string{testNamespace + ".svc"},
			PermittedURIDomains:         []string{DefaultTrustDomain},
		}
		der, err := x509.CreateCertificate(rand.Reader, template, parent.cert, key.Public(), parent.key)
		require.NoError(t, err)
		cert, err := x509.ParseCertificate(der)
		require.NoError(t, err)
		return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
	}
	dedicated := newIntermediate(t, root, "radius-dedicated-ca")
	sibling := newIntermediate(t, root, "other-team-ca")

	newSource := func(t *testing.T, ca testCA, component string, trust []byte) *Source {
		t.Helper()
		cert := ca.issue(t, certOptions{uris: spiffeURIs(component)})
		// cert-manager may return the organization chain in tls.crt. Only the
		// separately projected dedicated CA is a trust anchor, not that chain.
		cert.certPEM = append(cert.certPEM, ca.pem...)
		cert.certPEM = append(cert.certPEM, root.pem...)
		dir := t.TempDir()
		writeFiles(t, dir, cert, trust)
		src, err := NewSource(dir)
		require.NoError(t, err)
		return src
	}
	server := newSource(t, dedicated, "ucp", dedicated.pem)
	caDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(caDir, CAFile), dedicated.pem, 0o600))
	client, err := NewTrustSource(caDir)
	require.NoError(t, err)
	var verified []*x509.Certificate
	config, err := client.clientConfig(spiffeID("ucp"), func(chain []*x509.Certificate) { verified = chain })
	require.NoError(t, err)
	result := handshake(t, server.ServerConfig(), config)
	require.NoError(t, result.serverErr)
	require.NoError(t, result.clientErr)
	require.Len(t, verified, 2)
	require.Equal(t, dedicated.cert.Raw, verified[1].Raw)
	require.Empty(t, result.serverState.PeerCertificates, "callers never present a component client certificate")
	dnsLeaf := dedicated.issue(t, certOptions{dnsNames: []string{"ucp." + testNamespace + ".svc"}})
	roots := x509.NewCertPool()
	roots.AddCert(dedicated.cert)
	_, err = dnsLeaf.cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: "ucp." + testNamespace + ".svc"})
	require.NoError(t, err, "the same provided intermediate supports the distinct aggregation DNS profile")

	for _, tt := range []struct {
		name string
		ca   testCA
	}{
		{name: "organization root", ca: root},
		{name: "sibling intermediate", ca: sibling},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// A canonical URI under a sibling or organization root is not trusted.
			otherServer := newSource(t, tt.ca, "ucp", root.pem)
			result := handshake(t, otherServer.ServerConfig(), clientConfig(t, client, "ucp"))
			require.ErrorContains(t, result.clientErr, "unknown authority")
		})
	}

	t.Run("name constraint rejects another namespace", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cert := dedicated.issue(t, certOptions{dnsNames: []string{"ucp.other-system.svc"}})
		writeFiles(t, dir, cert, dedicated.pem)
		_, err := NewSource(dir)
		require.ErrorContains(t, err, "not issued by the CA bundle")
	})

	t.Run("URI constraint rejects another trust domain", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		cert := dedicated.issue(t, certOptions{uris: []string{"spiffe://other.example/ns/" + testNamespace + "/sa/ucp"}})
		writeFiles(t, dir, cert, dedicated.pem)
		_, err := NewSource(dir)
		require.ErrorContains(t, err, "not issued by the CA bundle")
	})

	t.Run("path length zero rejects a subordinate CA", func(t *testing.T) {
		t.Parallel()
		subordinate := newIntermediate(t, dedicated, "subordinate-ca")
		cert := subordinate.issue(t, certOptions{uris: spiffeURIs("ucp")})
		cert.certPEM = append(cert.certPEM, subordinate.pem...)
		dir := t.TempDir()
		writeFiles(t, dir, cert, dedicated.pem)
		_, err := NewSource(dir)
		require.ErrorContains(t, err, "too many intermediates")
	})
}

func TestSource_CertificateExpiresAfterLoad(t *testing.T) {
	t.Parallel()
	src := newTestSource(t, newCA(t), "ucp")
	src.now = func() time.Time { return time.Now().Add(2 * time.Hour) }

	_, err := src.load()
	requireCode(t, err, "CertificateExpired")
}

func TestServingPairReload(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	first := ca.issue(t, certOptions{})
	second := newCA(t).issue(t, certOptions{})
	dir := newKubeletDir(t, first, ca.pem)
	require.NoError(t, os.Remove(filepath.Join(dir.root, CAFile)))
	src, err := NewCertificateSource(dir.root)
	require.NoError(t, err)
	config := src.ServerConfigFrom(nil)
	before, err := config.GetConfigForClient(nil)
	require.NoError(t, err)

	// A mismatched projection invalidates new handshakes until the pair recovers.
	key, err := os.ReadFile(filepath.Join(dir.root, KeyFile))
	require.NoError(t, err)
	dir.update(t, second, nil)
	require.NoError(t, os.WriteFile(filepath.Join(dir.root, KeyFile), key, 0o600))
	changed, err := src.Reload()
	require.Error(t, err)
	require.False(t, changed)
	_, err = config.GetConfigForClient(nil)
	require.Error(t, err)

	dir.update(t, second, nil)
	changed, err = src.Reload()
	require.NoError(t, err)
	require.True(t, changed)
	after, err := config.GetConfigForClient(nil)
	require.NoError(t, err)
	require.Equal(t, second.cert.Raw, after.Certificates[0].Leaf.Raw)
	require.Equal(t, first.cert.Raw, before.Certificates[0].Leaf.Raw)

	src.now = func() time.Time { return second.cert.NotAfter.Add(time.Second) }
	_, err = config.GetConfigForClient(nil)
	requireCode(t, err, "CertificateExpired")
}

func TestSource_Reload(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	first := ca.issue(t, certOptions{uris: spiffeURIs("ucp")})
	dir := newKubeletDir(t, first, ca.pem)

	src, err := NewSource(dir.root)
	require.NoError(t, err)

	changed, err := src.Reload()
	require.NoError(t, err)
	require.False(t, changed)

	// Invalid files invalidate the prior generation until a valid projection returns.
	require.NoError(t, os.WriteFile(filepath.Join(dir.root, "..data", KeyFile), []byte("bad"), 0o600))
	_, err = src.Reload()
	require.Error(t, err)
	_, err = currentCert(src)
	require.Error(t, err)

	// A rotated certificate and CA are picked up by Start.
	rotatedCA := newCA(t)
	second := rotatedCA.issue(t, certOptions{uris: spiffeURIs("ucp")})
	dir.update(t, second, rotatedCA.pem)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go src.Start(ctx, 10*time.Millisecond)

	require.Eventually(t, func() bool {
		cert, err := currentCert(src)
		return err == nil && string(cert.Leaf.Raw) == string(second.cert.Raw)
	}, 5*time.Second, 10*time.Millisecond)

	// Handshakes use the reloaded certificate and CA without a new config.
	result := handshake(t, src.ServerConfig(), trustClient(t, rotatedCA.pem, "ucp"))
	require.NoError(t, result.serverErr)
	require.NoError(t, result.clientErr)
	require.Equal(t, second.cert.Raw, result.clientState.PeerCertificates[0].Raw)
}

func TestSource_ReloadDuringUpdate(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	dir := newKubeletDir(t, ca.issue(t, certOptions{uris: spiffeURIs("ucp")}), ca.pem)
	src, err := NewSource(dir.root)
	require.NoError(t, err)

	// Swap the Secret after reading the key. The attempt must stay bound to the
	// old target, detect the swap and retry the complete new generation.
	rotatedCA := newCA(t)
	second := rotatedCA.issue(t, certOptions{uris: spiffeURIs("ucp")})
	swapped := false
	src.readFile = func(name string) ([]byte, error) {
		data, err := os.ReadFile(name)
		if !swapped && filepath.Base(name) == KeyFile {
			swapped = true
			dir.update(t, second, rotatedCA.pem)
		}
		return data, err
	}

	changed, err := src.Reload()
	require.NoError(t, err)
	require.True(t, changed)
	require.True(t, swapped)

	m, err := src.load()
	require.NoError(t, err)
	require.Equal(t, second.cert.Raw, m.cert.Leaf.Raw)
	_, err = m.cert.Leaf.Verify(x509.VerifyOptions{Roots: m.pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	require.NoError(t, err)
}

func TestSource_ReloadSuccessiveProjectionSwaps(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	leaf := ca.issue(t, certOptions{uris: spiffeURIs("ucp")})
	pair := newKubeletDir(t, leaf, ca.pem)
	trust := newKubeletDir(t, leaf, ca.pem)
	src, err := NewSourceWithCA(pair.root, trust.root)
	require.NoError(t, err)

	renewed := ca.renew(t)
	swapPair := pair.stage(t, leaf, ca.pem)
	swapTrust := trust.stage(t, leaf, renewed.pem)
	caReads := 0
	src.readFile = func(name string) ([]byte, error) {
		data, err := os.ReadFile(name)
		if filepath.Base(name) == CAFile {
			caReads++
			switch caReads {
			case 1:
				require.NoError(t, swapPair())
			case 2:
				require.NoError(t, swapTrust())
			}
		}
		return data, err
	}

	changed, err := src.Reload()
	require.NoError(t, err)
	require.True(t, changed)
	m, err := src.loadCurrent()
	require.NoError(t, err)
	require.Equal(t, leaf.cert.Raw, m.cert.Leaf.Raw)
	require.Equal(t, renewed.pem, m.caPEM)
}

func TestSource_ReloadRemovedProjection(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	dir := newKubeletDir(t, ca.issue(t, certOptions{uris: spiffeURIs("ucp")}), ca.pem)
	src, err := NewSource(dir.root)
	require.NoError(t, err)

	rotatedCA := newCA(t)
	leaf := rotatedCA.issue(t, certOptions{uris: spiffeURIs("ucp")})
	swap := dir.stage(t, leaf, rotatedCA.pem)
	src.readFile = func(name string) ([]byte, error) {
		require.NoError(t, swap())
		require.NoError(t, os.RemoveAll(filepath.Dir(name)))
		src.readFile = os.ReadFile
		return os.ReadFile(name)
	}

	changed, err := src.Reload()
	require.NoError(t, err)
	require.True(t, changed)
	m, err := src.loadCurrent()
	require.NoError(t, err)
	require.Equal(t, leaf.cert.Raw, m.cert.Leaf.Raw)
	require.Equal(t, rotatedCA.pem, m.caPEM)
}

func TestSource_ReloadStableMissingFile(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	dir := newKubeletDir(t, ca.issue(t, certOptions{uris: spiffeURIs("ucp")}), ca.pem)
	src, err := NewSource(dir.root)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(dir.root, "..data", CertFile)))

	_, err = src.Reload()
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = src.loadCurrent()
	require.Error(t, err)
}

func TestSource_ReloadKeepsChanging(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	dir := newKubeletDir(t, ca.issue(t, certOptions{uris: spiffeURIs("ucp")}), ca.pem)
	src, err := NewSource(dir.root)
	require.NoError(t, err)
	_, err = currentCert(src)
	require.NoError(t, err)

	reads := 0
	src.readFile = func(name string) ([]byte, error) {
		reads++
		data, err := os.ReadFile(name)
		return append(data, byte(reads)), err
	}

	_, err = src.Reload()
	require.ErrorContains(t, err, "kept changing")
	_, err = currentCert(src)
	require.Error(t, err)
}

// TestNewSourceWithCA covers the <receiver>-spiffe volume contract: it projects only tls.crt
// and tls.key, so the Radius CA bundle comes from a separate directory.
func TestNewSourceWithCA(t *testing.T) {
	t.Parallel()
	ca := newCA(t)

	writeServerVolume := func(t *testing.T, cert testCert) string {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, CertFile), cert.certPEM, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, KeyFile), cert.keyPEM, 0o600))
		return dir
	}
	writeCADir := func(t *testing.T, pem []byte) string {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, CAFile), pem, 0o600))
		return dir
	}

	t.Run("server volume without ca.crt cannot be loaded alone", func(t *testing.T) {
		t.Parallel()
		_, err := NewSource(writeServerVolume(t, ca.issue(t, certOptions{uris: spiffeURIs("ucp")})))
		require.ErrorContains(t, err, "failed to read ca.crt")
	})

	t.Run("loads the certificate and the separate CA bundle", func(t *testing.T) {
		t.Parallel()
		certDir := writeServerVolume(t, ca.issue(t, certOptions{uris: spiffeURIs("ucp")}))
		src, err := NewSourceWithCA(certDir, writeCADir(t, ca.pem))
		require.NoError(t, err)
		m, err := src.load()
		require.NoError(t, err)
		require.NotNil(t, m.cert)
	})

	t.Run("certificate from another CA is rejected", func(t *testing.T) {
		t.Parallel()
		certDir := writeServerVolume(t, newCA(t).issue(t, certOptions{uris: spiffeURIs("ucp")}))
		_, err := NewSourceWithCA(certDir, writeCADir(t, ca.pem))
		require.ErrorContains(t, err, "not issued by the CA bundle")
	})

	t.Run("reloads a renewed CA bundle with the same key", func(t *testing.T) {
		t.Parallel()
		leaf := ca.issue(t, certOptions{uris: spiffeURIs("ucp")})
		certDir := writeServerVolume(t, leaf)
		caDir := writeCADir(t, ca.pem)
		src, err := NewSourceWithCA(certDir, caDir)
		require.NoError(t, err)

		// cert-manager renews radius-ca with rotationPolicy Never, so the new CA certificate keeps the key.
		renewed := ca.renew(t)
		require.NoError(t, os.WriteFile(filepath.Join(caDir, CAFile), renewed.pem, 0o600))
		changed, err := src.Reload()
		require.NoError(t, err)
		require.True(t, changed)
		m, err := src.loadCurrent()
		require.NoError(t, err)
		_, err = leaf.cert.Verify(x509.VerifyOptions{Roots: m.pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
		require.NoError(t, err, "certificates issued before the CA renewal must still verify")
	})
}

func TestNewTrustSource(t *testing.T) {
	t.Parallel()
	ca := newCA(t)

	t.Run("reads only the CA bundle", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, CAFile), ca.pem, 0o600))
		src, err := NewTrustSource(dir)
		require.NoError(t, err)
		m, err := src.load()
		require.NoError(t, err)
		require.Nil(t, m.cert)
		_, err = ca.cert.Verify(x509.VerifyOptions{Roots: m.pool})
		require.NoError(t, err)
	})

	t.Run("missing CA bundle", func(t *testing.T) {
		t.Parallel()
		_, err := NewTrustSource(t.TempDir())
		require.ErrorContains(t, err, "failed to read ca.crt")
	})

	t.Run("empty CA bundle", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, CAFile), []byte("not a certificate"), 0o600))
		_, err := NewTrustSource(dir)
		require.ErrorContains(t, err, "only CA certificates")
	})

	t.Run("reloads the CA bundle", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, CAFile), ca.pem, 0o600))
		src, err := NewTrustSource(dir)
		require.NoError(t, err)

		rotated := newCA(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, CAFile), rotated.pem, 0o600))
		changed, err := src.Reload()
		require.NoError(t, err)
		require.True(t, changed)
		m, err := src.load()
		require.NoError(t, err)
		_, err = rotated.cert.Verify(x509.VerifyOptions{Roots: m.pool})
		require.NoError(t, err)
	})
}

// UCP's aggregated API server reads its certificate from a directory that documents only tls.crt and tls.key.
func TestNewCertificateSource(t *testing.T) {
	t.Parallel()
	ca := newCA(t)
	writeCertDir := func(t *testing.T, cert testCert) string {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, CertFile), cert.certPEM, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, KeyFile), cert.keyPEM, 0o600))
		return dir
	}

	t.Run("loads and reloads without ca.crt", func(t *testing.T) {
		t.Parallel()
		first := ca.issue(t, certOptions{uris: spiffeURIs("ucp")})
		dir := writeCertDir(t, first)
		src, err := NewCertificateSource(dir)
		require.NoError(t, err)
		cert, err := currentCert(src)
		require.NoError(t, err)
		require.Equal(t, first.cert.Raw, cert.Leaf.Raw)

		second := newCA(t).issue(t, certOptions{uris: spiffeURIs("ucp")})
		require.NoError(t, os.WriteFile(filepath.Join(dir, CertFile), second.certPEM, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, KeyFile), second.keyPEM, 0o600))
		changed, err := src.Reload()
		require.NoError(t, err)
		require.True(t, changed)
		cert, err = currentCert(src)
		require.NoError(t, err)
		require.Equal(t, second.cert.Raw, cert.Leaf.Raw)

		_, err = src.clientConfig("spiffe://radius.internal/ns/radius-system/sa/ucp", nil)
		require.ErrorContains(t, err, "no CA bundle")
	})

	t.Run("missing key", func(t *testing.T) {
		t.Parallel()
		dir := writeCertDir(t, ca.issue(t, certOptions{uris: spiffeURIs("ucp")}))
		require.NoError(t, os.Remove(filepath.Join(dir, KeyFile)))
		_, err := NewCertificateSource(dir)
		require.ErrorContains(t, err, "failed to read tls.key")
	})

	t.Run("expired certificate", func(t *testing.T) {
		t.Parallel()
		dir := writeCertDir(t, ca.issue(t, certOptions{
			uris:      spiffeURIs("ucp"),
			notBefore: time.Now().Add(-2 * time.Hour),
			notAfter:  time.Now().Add(-time.Hour),
		}))
		_, err := NewCertificateSource(dir)
		requireCode(t, err, "CertificateExpired")
	})
}

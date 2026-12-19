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

package loadedtrust

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/stretchr/testify/require"
)

const (
	testNamespace = "radius-system"
	testPodUID    = "6c1f5b0e-2a4b-4d1e-9f3a-0b7e5c2d8a11"
	testBootID    = "0f8d2c8e-6a7b-4b3c-8d9e-1a2b3c4d5e6f"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "radius-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// writeServing writes a server-auth leaf for dnsName issued by ca into dir.
func (ca testCA) writeServing(t *testing.T, dir, dnsName string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), DNSNames: []string{dnsName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, mtls.CertFile), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, mtls.KeyFile), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
}

func caFingerprints(t *testing.T, bundle []byte) (string, []string) {
	t.Helper()
	digest, fingerprints, err := mtls.TrustBundleDigest(bundle, time.Now())
	require.NoError(t, err)
	return digest, fingerprints
}

// radiusOptions returns caller options whose CA directory holds bundle.
func radiusOptions(t *testing.T, bundle []byte) authz.Options {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, mtls.CAFile), bundle, 0o600))
	return authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderRadius, Namespace: testNamespace, CADirectory: dir}
}

func validReport(t *testing.T, component string, caSHA []string) Report {
	t.Helper()
	receivers, err := ExpectedReceivers(component, "", testNamespace)
	require.NoError(t, err)
	notBefore, notAfter := time.Now().UTC().Add(-time.Hour).Truncate(time.Second), time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	digest := "a" + caSHA[0][1:]
	return Report{SchemaVersion: SchemaVersion, Component: component, Namespace: testNamespace, PodUID: testPodUID, BootID: testBootID,
		Sequence: 1, InitializedAt: time.Now().UTC().Truncate(time.Second), Provider: authz.TLSProviderRadius, Mode: authz.ModeEnforce,
		Authorities: []Authority{{Name: AuthorityInternalComponent, Receivers: receivers, TrustBundleSHA256: digest, CASHA256: caSHA,
			NotBefore: &notBefore, NotAfter: &notAfter, Generation: 1}}}
}

// encodeReport marshals a valid controller report after applying edit.
func encodeReport(t *testing.T, caSHA []string, edit func(*Report)) []byte {
	t.Helper()
	report := validReport(t, ComponentController, caSHA)
	edit(&report)
	data, err := json.Marshal(report)
	require.NoError(t, err)
	return data
}

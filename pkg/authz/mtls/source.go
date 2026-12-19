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
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// CertFile, KeyFile, and CAFile are the file names of a mounted kubernetes.io/tls Secret.
	CertFile = "tls.crt"
	KeyFile  = "tls.key"
	CAFile   = "ca.crt"

	// DefaultPollInterval is how often Start checks the files for changes.
	DefaultPollInterval = 10 * time.Second

	// maxReadAttempts bounds how many times Reload reads the files while they keep changing.
	maxReadAttempts = 5
)

type sourceKind int

const (
	certAndTrust sourceKind = iota
	trustOnly
	servingPairOnly
)

// material is one consistent snapshot of the files required by the source kind.
type material struct {
	cert          *tls.Certificate
	pool          *x509.CertPool
	intermediates *x509.CertPool
	trust         [sha256.Size]byte
	notBefore     time.Time
	notAfter      time.Time
	caPEM         []byte
	epoch         uint64
	// generation increases each time the Source installs changed material.
	generation uint64
}

// Source holds a component's certificate, key, and CA bundle loaded from a directory,
// such as a mounted Secret volume. Start reloads them when the files change. Kubelet
// updates Secret volumes by swapping a symlink, so Source polls file contents
// rather than watching individual files.
type Source struct {
	dir      string
	caDir    string
	kind     sourceKind
	now      func() time.Time
	readFile func(string) ([]byte, error)

	mu                   sync.Mutex
	generations          uint64
	digest               [sha256.Size]byte
	current              atomic.Pointer[material]
	serving              sync.Map
	guardServing         atomic.Bool
	expectedTrust        string
	proofMode            atomic.Bool
	invalidations        uint64
	startupProof         *StartupProof
	trustProof           *TrustProof
	proofNamespace       string
	aggregationNamespace string
}

// NewSource loads the certificate, key, and CA bundle from dir. It returns an error if
// any file is missing or invalid, or if the certificate has expired. Servers use it.
func NewSource(dir string) (*Source, error) {
	return newSource(dir, dir, certAndTrust)
}

// NewSourceWithCA loads the certificate and key from dir and the CA bundle (ca.crt) from
// caDir. Radius receivers use it because their <receiver>-spiffe Secret volume projects only
// tls.crt and tls.key; the Radius CA bundle is mounted separately from the radius-ca Secret.
func NewSourceWithCA(dir, caDir string) (*Source, error) {
	return newSource(dir, caDir, certAndTrust)
}

// NewTrustSource loads only the CA bundle (ca.crt) from dir. Clients use it to verify
// servers; they do not present a certificate.
func NewTrustSource(dir string) (*Source, error) {
	return newSource(dir, dir, trustOnly)
}

// NewCertificateSource loads only the serving certificate and its private key.
func NewCertificateSource(dir string) (*Source, error) {
	return newSource(dir, "", servingPairOnly)
}

// NewServingConfig loads only tls.crt and tls.key and reloads them until ctx is
// canceled. Peer trust (including request-header client CAs) belongs to base.
// The returned source binds request guards to the same handshake generations.
func NewServingConfig(ctx context.Context, dir string, base *tls.Config) (*tls.Config, *Source, error) {
	s, err := NewCertificateSource(dir)
	if err != nil {
		return nil, nil, err
	}
	go s.Start(ctx, DefaultPollInterval)
	return s.ServerConfigFrom(base), s, nil
}

func newSource(dir, caDir string, kind sourceKind) (*Source, error) {
	s := &Source{dir: dir, caDir: caDir, kind: kind, now: time.Now, readFile: os.ReadFile}
	if _, err := s.Reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// files returns the paths of the files the Source reads, in the order parse expects.
func (s *Source) files() []string {
	ca := filepath.Join(s.caDir, CAFile)
	if s.kind == trustOnly {
		return []string{ca}
	}
	pair := []string{filepath.Join(s.dir, CertFile), filepath.Join(s.dir, KeyFile)}
	if s.kind == servingPairOnly {
		return pair
	}
	return append(pair, ca)
}

// Reload reads the files and, if they changed and are valid, replaces the current
// material. Invalid projections retire the previous generation rather than allowing
// new requests to send tokens over stale trust.
func (s *Source) Reload() (changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if err != nil {
			s.invalidations++
			s.current.Store(nil)
		}
	}()

	raw, digest, err := s.readStable()
	if err != nil {
		return false, err
	}
	if s.current.Load() != nil && digest == s.digest {
		return false, s.checkMaterial(s.current.Load())
	}

	m, err := s.parse(raw)
	if err != nil {
		return false, err
	}
	m.epoch = s.invalidations
	if s.proofNamespace != "" {
		if err := s.validateProofIdentity(m, s.proofNamespace); err != nil {
			return false, err
		}
	}
	if s.aggregationNamespace != "" {
		if err := s.validateAggregationIdentity(m, s.aggregationNamespace); err != nil {
			return false, err
		}
	}
	if s.expectedTrust != "" {
		trust, err := parsePublicTrust(raw[len(raw)-1], s.now())
		if err != nil || trust.digest != s.expectedTrust {
			return false, errors.New("CA bundle differs from pinned startup trust")
		}
		boundPublicTrust(m, trust)
	}

	s.generations++
	m.generation = s.generations
	s.digest = digest
	s.retireServingGenerations(m)
	s.current.Store(m)
	return true, nil
}

// readStable reads the files until two consecutive reads match, so a Secret update
// between individual file reads cannot mix files from two versions.
func (s *Source) readStable() ([][]byte, [sha256.Size]byte, error) {
	var prev [sha256.Size]byte
	havePrev := false
	paths := s.files()
attempts:
	for range maxReadAttempts {
		generations := map[string]string{}
		raw := make([][]byte, len(paths))
		for i, path := range paths {
			directory := filepath.Dir(path)
			projection := filepath.Join(directory, "..data")
			target, known := generations[projection]
			if !known {
				var err error
				target, err = os.Readlink(projection)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, prev, errors.New("cannot resolve projected TLS generation")
				}
				if err == nil && !filepath.IsLocal(target) {
					return nil, prev, errors.New("invalid projected TLS generation")
				}
				generations[projection] = target
			}
			readPath := path
			if target != "" {
				readPath = filepath.Join(directory, target, filepath.Base(path))
			}
			data, err := s.readFile(readPath)
			if err != nil {
				if target != "" {
					current, linkErr := os.Readlink(projection)
					if linkErr == nil && current != target {
						havePrev = false
						continue attempts
					}
				}
				return nil, prev, fmt.Errorf("failed to read %s: %w", filepath.Base(path), err)
			}
			for projection, target := range generations {
				current, err := os.Readlink(projection)
				if target == "" && errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil || current != target {
					havePrev = false
					continue attempts
				}
			}
			raw[i] = data
		}

		digest := sha256.Sum256(bytes.Join(raw, []byte{0}))
		if havePrev && digest == prev {
			return raw, digest, nil
		}
		prev = digest
		havePrev = true
	}
	return nil, prev, errors.New("certificate files kept changing while being read")
}

// parse builds material from the file contents read in the order of files.
func (s *Source) parse(raw [][]byte) (*material, error) {
	var caPEM []byte
	var trust publicTrust
	var pool *x509.CertPool
	if s.kind != servingPairOnly {
		caPEM = raw[len(raw)-1]
		var err error
		trust, err = parsePublicTrust(caPEM, s.now())
		if err != nil {
			return nil, err
		}
		pool = x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("failed to load CA bundle: no certificates found")
		}
		if s.kind == trustOnly {
			return &material{pool: pool, trust: sha256.Sum256(caPEM), caPEM: bytes.Clone(caPEM),
				notBefore: trust.notBefore, notAfter: trust.notAfter}, nil
		}
	}

	cert, err := tls.X509KeyPair(raw[0], raw[1])
	if err != nil {
		return nil, fmt.Errorf("failed to load certificate and key: %w", err)
	}
	if err := s.checkExpiry(&cert); err != nil {
		return nil, err
	}
	if s.kind == servingPairOnly {
		m := &material{cert: &cert, notBefore: cert.Leaf.NotBefore, notAfter: cert.Leaf.NotAfter}
		for _, der := range cert.Certificate[1:] {
			intermediate, err := x509.ParseCertificate(der)
			if err != nil {
				return nil, fmt.Errorf("failed to parse presented certificate: %w", err)
			}
			if intermediate.NotAfter.Before(m.notAfter) {
				m.notAfter = intermediate.NotAfter
			}
			if intermediate.NotBefore.After(m.notBefore) {
				m.notBefore = intermediate.NotBefore
			}
		}
		return m, s.checkMaterial(m)
	}

	// The certificate must chain to the CA bundle it is loaded with, so peers that trust
	// this bundle also accept this certificate.
	intermediates := x509.NewCertPool()
	for _, der := range cert.Certificate[1:] {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("failed to parse intermediate certificate: %w", err)
		}
		intermediates.AddCert(c)
	}
	chains, err := cert.Leaf.Verify(x509.VerifyOptions{
		Roots:         pool,
		Intermediates: intermediates,
		CurrentTime:   s.now(),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return nil, fmt.Errorf("certificate is not issued by the CA bundle: %w", err)
	}

	m := &material{cert: &cert, pool: pool, intermediates: intermediates, trust: sha256.Sum256(caPEM), caPEM: bytes.Clone(caPEM),
		notBefore: cert.Leaf.NotBefore, notAfter: cert.Leaf.NotAfter}
	for _, c := range chains[0] {
		if c.NotBefore.After(m.notBefore) {
			m.notBefore = c.NotBefore
		}
		boundPublicTrust(m, trust)
		if c.NotAfter.Before(m.notAfter) {
			m.notAfter = c.NotAfter
		}
	}
	return m, nil
}

func (s *Source) checkExpiry(cert *tls.Certificate) error {
	if !s.isValid(cert.Leaf) {
		return &Error{Code: authz.CodeCertificateExpired, Reason: "own certificate is outside its validity period"}
	}
	return nil
}

// isValid reports whether leaf is within its validity period.
func (s *Source) isValid(leaf *x509.Certificate) bool {
	now := s.now()
	return !now.After(leaf.NotAfter) && !now.Before(leaf.NotBefore)
}

// Start polls the files every interval until ctx is done, reloading them when they
// change. Errors are logged and invalidate the loaded generation.
func (s *Source) Start(ctx context.Context, interval time.Duration) {
	logger := ucplog.FromContextOrDiscard(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			changed, err := s.Reload()
			if err != nil {
				logger.Error(err, "Failed to reload TLS certificate", "dir", s.dir)
			} else if changed {
				logger.Info("Reloaded TLS certificate", "dir", s.dir)
			}
		}
	}
}

// load returns the current material, so callers use a certificate and CA bundle from
// the same version. It fails closed if the certificate has expired, for example after
// a failed rotation.
func (s *Source) load() (*material, error) {
	if _, err := s.Reload(); err != nil {
		return nil, err
	}
	return s.loadCurrent()
}

func (s *Source) loadCurrent() (*material, error) {
	m := s.current.Load()
	if err := s.checkMaterial(m); err != nil {
		return nil, err
	}
	return m, nil
}

func (s *Source) checkMaterial(m *material) error {
	if m == nil {
		return errors.New("mTLS material is not initialized")
	}
	if m.cert != nil {
		if err := s.checkExpiry(m.cert); err != nil {
			return err
		}
	}
	now := s.now()
	if now.Before(m.notBefore) || now.After(m.notAfter) {
		return &Error{Code: authz.CodeCertificateExpired, Reason: "own certificate chain has expired or is not yet valid"}
	}
	return nil
}

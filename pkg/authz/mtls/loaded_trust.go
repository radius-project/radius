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
	"crypto/x509"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/token"
)

// LoadedTrustReportPath is the UCP internal-listener route that receives loaded-trust
// reports. Its caller token must be pod-bound and is checked strictly in every mode
// except Off, where the route does not exist.
const LoadedTrustReportPath = "/internal/loaded-trust/v1/reports"

// LoadedAuthority is the public view of the trust anchors a Source has loaded now.
// It contains only CA fingerprints and validity, never certificates or keys.
type LoadedAuthority struct {
	// Generation increases each time the Source installs changed material.
	Generation        uint64
	TrustBundleSHA256 string
	CASHA256          []string
	NotBefore         time.Time
	NotAfter          time.Time
}

// SharedClientTrustSource returns the process-wide trust Source that NewClientTransport
// uses with options, so reports describe the anchors business calls actually verify with.
func SharedClientTrustSource(options authz.Options) (*Source, error) {
	if err := options.ValidateTLSProvider(); err != nil {
		return nil, err
	}
	if options.EffectiveTLSProvider() != authz.TLSProviderRadius || options.EffectiveCADirectory() == "" {
		return nil, errors.New("loaded Radius trust requires the Radius TLS provider and a CA directory")
	}
	return sharedTrustSource(options.EffectiveCADirectory())
}

// LoadedAuthority refreshes the Source and reads its current trust anchors under the
// generation lock. Serving-only sources have no local anchors and are rejected.
func (s *Source) LoadedAuthority() (LoadedAuthority, error) {
	if s == nil || s.kind == servingPairOnly {
		return LoadedAuthority{}, errors.New("source has no loaded trust anchors")
	}
	if _, err := s.Reload(); err != nil {
		return LoadedAuthority{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.loadCurrent()
	if err != nil {
		return LoadedAuthority{}, err
	}
	trust, err := parsePublicTrust(m.caPEM, s.now())
	if err != nil {
		return LoadedAuthority{}, err
	}
	return LoadedAuthority{Generation: m.generation, TrustBundleSHA256: trust.digest,
		CASHA256: trust.fingerprints, NotBefore: trust.notBefore.UTC(), NotAfter: trust.notAfter.UTC()}, nil
}

// ServedConnection describes the certificate this server presented on one connection.
type ServedConnection struct {
	// LeafSHA256 is the SHA-256 of the presented leaf certificate's DER.
	LeafSHA256 string
	// RootSHA256 are the sorted anchors in the Source's own trust that verify the leaf.
	// It is empty for a serving-only Source, which has no local anchors.
	RootSHA256 []string
}

// ServedConnection returns what this Source presented on the request's connection.
// It requires GuardServingGeneration and returns false for plain HTTP or a connection
// whose handshake generation is no longer tracked.
func (s *Source) ServedConnection(r *http.Request) (ServedConnection, bool) {
	if s == nil || r.TLS == nil {
		return ServedConnection{}, false
	}
	value, ok := s.serving.Load(r.Context().Value(servingConnectionKey{}))
	if !ok {
		return ServedConnection{}, false
	}
	handshake := value.(*material)
	if handshake.cert == nil || handshake.cert.Leaf == nil {
		return ServedConnection{}, false
	}
	result := ServedConnection{LeafSHA256: fingerprint(handshake.cert.Leaf.Raw)}
	if s.kind == servingPairOnly {
		return result, true
	}
	chains, err := handshake.cert.Leaf.Verify(x509.VerifyOptions{Roots: handshake.pool,
		Intermediates: handshake.intermediates, CurrentTime: s.now(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	if err != nil {
		return ServedConnection{}, false
	}
	for _, chain := range chains {
		root := fingerprint(chain[len(chain)-1].Raw)
		if !slices.Contains(result.RootSHA256, root) {
			result.RootSHA256 = append(result.RootSHA256, root)
		}
	}
	slices.Sort(result.RootSHA256)
	return result, true
}

// LoadedTrustCaller is what the receiving listener verified about a report's sender.
type LoadedTrustCaller struct {
	// Pod comes from the caller's pod-bound projected token, never from the report.
	Pod token.PodBinding
	// Served is the receiver's own certificate on the report's connection. It is empty
	// with the external provider, which has no Radius-managed TLS.
	Served ServedConnection
}

type loadedTrustCallerKey struct{}

// WithLoadedTrustCaller attaches the verified sender of a loaded-trust report.
// Only the strict, pod-bound path in authorizeCaller calls it.
func WithLoadedTrustCaller(ctx context.Context, caller LoadedTrustCaller) context.Context {
	return context.WithValue(ctx, loadedTrustCallerKey{}, caller)
}

// LoadedTrustCallerFromContext returns the verified sender of a loaded-trust report.
func LoadedTrustCallerFromContext(ctx context.Context) (LoadedTrustCaller, bool) {
	caller, ok := ctx.Value(loadedTrustCallerKey{}).(LoadedTrustCaller)
	return caller, ok
}

func withoutLoadedTrustCaller(ctx context.Context) context.Context {
	if _, ok := ctx.Value(loadedTrustCallerKey{}).(LoadedTrustCaller); !ok {
		return ctx
	}
	return context.WithValue(ctx, loadedTrustCallerKey{}, nil)
}

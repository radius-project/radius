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

// Package gcpauth creates the token sources that UCP's GCP plane uses to call Google APIs, from the GCP credential
// registered with UCP.
package gcpauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"

	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/gcp"
	"github.com/radius-project/radius/pkg/ucp/gcp/credentialconfig"
)

// DefaultScope is the OAuth 2.0 scope UCP requests when the caller passes none.
const DefaultScope = "https://www.googleapis.com/auth/cloud-platform"

// NewTokenSource returns a token source for a GCP credential. kind is datamodel.GCPWorkloadIdentityFederationCredentialKind,
// with configJSON the external_account credential config, or datamodel.GCPServiceAccountKeyCredentialKind, with configJSON
// the service account key. It validates configJSON but does not call Google: Token fetches and caches the tokens.
func NewTokenSource(ctx context.Context, kind string, configJSON []byte, scopes ...string) (gcp.TokenSource, error) {
	var credType credentials.CredType
	switch kind {
	case datamodel.GCPWorkloadIdentityFederationCredentialKind:
		if err := credentialconfig.ValidateWorkloadIdentityFederationConfig(configJSON); err != nil {
			return nil, err
		}
		credType = credentials.ExternalAccount
	case datamodel.GCPServiceAccountKeyCredentialKind:
		if err := credentialconfig.ValidateServiceAccountKey(configJSON); err != nil {
			return nil, err
		}
		credType = credentials.ServiceAccount
	default:
		return nil, fmt.Errorf("unsupported GCP credential kind %q, expected %q or %q", kind, datamodel.GCPWorkloadIdentityFederationCredentialKind, datamodel.GCPServiceAccountKeyCredentialKind)
	}

	creds, err := credentials.NewCredentialsFromJSON(credType, configJSON, &credentials.DetectOptions{Scopes: scopesOrDefault(scopes)})
	if err != nil {
		return nil, fmt.Errorf("failed to load the GCP %s credential: %w", kind, err)
	}
	return &providerTokenSource{provider: creds}, nil
}

// newDefaultTokenSource returns a token source for Application Default Credentials. Detection runs on the first call
// to Token, so creating the token source never probes the environment.
func newDefaultTokenSource(scopes ...string) gcp.TokenSource {
	return &providerTokenSource{detect: func() (auth.TokenProvider, error) {
		return credentials.DetectDefault(&credentials.DetectOptions{Scopes: scopesOrDefault(scopes)})
	}}
}

// newFileTokenSource returns a token source for the external_account credential config in path. It reads and checks
// the file on the first call to Token, so a missing or bad file fails GCP calls, not UCP's start.
func newFileTokenSource(path string, scopes ...string) gcp.TokenSource {
	return &providerTokenSource{detect: func() (auth.TokenProvider, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("failed to read the GCP credential config %s: %w", path, err)
		}
		if err := credentialconfig.ValidateWorkloadIdentityFederationConfig(data); err != nil {
			return nil, fmt.Errorf("invalid GCP credential config %s: %w", path, err)
		}
		return credentials.NewCredentialsFromJSON(credentials.ExternalAccount, data, &credentials.DetectOptions{Scopes: scopesOrDefault(scopes)})
	}}
}

func scopesOrDefault(scopes []string) []string {
	if len(scopes) == 0 {
		return []string{DefaultScope}
	}
	return scopes
}

// providerTokenSource adapts an auth.TokenProvider, which caches and refreshes tokens, to gcp.TokenSource.
type providerTokenSource struct {
	mu       sync.Mutex
	provider auth.TokenProvider
	detect   func() (auth.TokenProvider, error)
}

// Token returns an access token.
func (s *providerTokenSource) Token(ctx context.Context) (string, error) {
	provider, err := s.tokenProvider()
	if err != nil {
		return "", err
	}
	token, err := provider.Token(ctx)
	if err != nil {
		return "", err
	}
	if token == nil || token.Value == "" {
		return "", errors.New("the GCP token provider returned an empty token")
	}
	return token.Value, nil
}

func (s *providerTokenSource) tokenProvider() (auth.TokenProvider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provider == nil {
		provider, err := s.detect()
		if err != nil {
			return nil, fmt.Errorf("failed to load GCP credentials: %w", err)
		}
		s.provider = provider
	}
	return s.provider, nil
}

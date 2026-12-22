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

package gcpauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	"github.com/radius-project/radius/pkg/authz"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/ucp"
	sdk_cred "github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/gcp"
)

const (
	// DefaultCredentialRefreshInterval is how long UCPTokenSource uses a fetched credential before it reads the
	// registered credential again, so a credential registered again takes effect within this interval.
	DefaultCredentialRefreshInterval = 30 * time.Second

	// DefaultCredentialName is the name of the GCP credential UCP uses.
	DefaultCredentialName = "default"
)

var (
	// ErrNoCredential means no GCP credential is registered with UCP.
	ErrNoCredential = errors.New("no GCP credential is registered with UCP; register one with 'rad credential register gcp wif' or 'rad credential register gcp key'")

	// ErrEnforceNotSupported means component authorization is enforced, and the credential broker has no GCP issuer,
	// so UCP cannot get a GCP token that is scoped to an execution record.
	ErrEnforceNotSupported = errors.New("GCP resources are not supported when component authorization is enforced yet: the credential broker has no GCP issuer")
)

// UCPTokenSource returns tokens for the GCP credential registered with UCP. It reads the credential at most once per
// refresh interval and keeps the underlying token source, and its cached token, while the credential is unchanged.
type UCPTokenSource struct {
	provider        sdk_cred.CredentialProvider[sdk_cred.GCPCredential]
	scopes          []string
	refreshInterval time.Duration
	now             func() time.Time
	newTokenSource  func(ctx context.Context, kind string, configJSON []byte, scopes ...string) (gcp.TokenSource, error)

	mu         sync.Mutex
	fetchedAt  time.Time
	kind       string
	configJSON []byte
	source     gcp.TokenSource
}

var _ gcp.TokenSource = (*UCPTokenSource)(nil)

// NewUCPTokenSource returns a token source for the "default" credential of the "gcp" plane, read through provider.
// It requests scopes, or DefaultScope when scopes is empty.
func NewUCPTokenSource(provider sdk_cred.CredentialProvider[sdk_cred.GCPCredential], scopes ...string) *UCPTokenSource {
	return &UCPTokenSource{
		provider:        provider,
		scopes:          scopes,
		refreshInterval: DefaultCredentialRefreshInterval,
		now:             time.Now,
		newTokenSource:  NewTokenSource,
	}
}

// Token returns an access token for the registered GCP credential.
func (s *UCPTokenSource) Token(ctx context.Context) (string, error) {
	source, err := s.tokenSource(ctx)
	if err != nil {
		return "", err
	}
	return source.Token(ctx)
}

func (s *UCPTokenSource) tokenSource(ctx context.Context) (gcp.TokenSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if s.source != nil && now.Sub(s.fetchedAt) < s.refreshInterval {
		return s.source, nil
	}

	cred, err := s.provider.Fetch(ctx, sdk_cred.GCPPublic, DefaultCredentialName)
	if isNotFound(err) {
		return nil, ErrNoCredential
	} else if err != nil {
		return nil, fmt.Errorf("failed to read the GCP credential registered with UCP: %w", err)
	}
	configJSON := cred.CredentialJSON()
	if configJSON == nil {
		return nil, fmt.Errorf("the GCP credential registered with UCP is not valid: kind %q has no credential", cred.Kind)
	}

	if s.source == nil || s.kind != cred.Kind || !bytes.Equal(s.configJSON, configJSON) {
		source, err := s.newTokenSource(ctx, cred.Kind, configJSON, s.scopes...)
		if err != nil {
			return nil, fmt.Errorf("the GCP credential registered with UCP is not valid: %w", err)
		}
		s.source, s.kind, s.configJSON = source, cred.Kind, configJSON
	}
	s.fetchedAt = now
	return s.source, nil
}

func isNotFound(err error) bool {
	var respErr *azcore.ResponseError
	return errors.As(err, &respErr) && respErr.StatusCode == http.StatusNotFound
}

// NewPlaneTokenSource returns the token source for UCP's GCP plane in the component authorization mode. Off and DryRun
// use the credential config in gcp.credentialFile when it is set, then the GCP credential registered with UCP, or Application Default Credentials when identity.authMethod is not
// UCPCredential. Enforce returns a token source that always fails with ErrEnforceNotSupported, so GCP requests fail
// closed until the credential broker has a GCP issuer.
func NewPlaneTokenSource(options *ucp.Options) (gcp.TokenSource, error) {
	if options == nil || options.Config == nil {
		return nil, errors.New("the GCP plane token source requires UCP options")
	}

	switch mode := options.Config.Authorization.EffectiveMode(); mode {
	case authz.ModeOff, authz.ModeDryRun:
		if path := options.Config.GCP.CredentialFile; path != "" {
			return newFileTokenSource(path), nil
		}
		if options.Config.Identity.AuthMethod != ucp.AuthUCPCredential {
			return newDefaultTokenSource(), nil
		}
		provider, err := sdk_cred.NewGCPCredentialProvider(options.SecretProvider, options.UCP, &aztoken.AnonymousCredential{})
		if err != nil {
			return nil, err
		}
		return NewUCPTokenSource(provider), nil
	case authz.ModeEnforce:
		return gcp.TokenSourceFunc(func(context.Context) (string, error) {
			return "", ErrEnforceNotSupported
		}), nil
	default:
		return nil, fmt.Errorf("unknown authorization mode %q", mode)
	}
}

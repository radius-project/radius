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
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp"
	sdk_cred "github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/gcp"
)

const (
	testWIFConfig = `{"type":"external_account","audience":"//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/radius/providers/kubernetes","subject_token_type":"urn:ietf:params:oauth:token-type:jwt","token_url":"https://sts.googleapis.com/v1/token","credential_source":{"file":"/var/run/secrets/gcp/serviceaccount/token"}}`
	testKey       = `{"type":"service_account","project_id":"p","client_email":"radius@p.iam.gserviceaccount.com","private_key_id":"1","private_key":"fake-private-key"}`
)

func Test_NewTokenSource(t *testing.T) {
	tests := []struct {
		name string
		kind string
		data string
		err  string
	}{
		{name: "workload identity federation", kind: datamodel.GCPWorkloadIdentityFederationCredentialKind, data: testWIFConfig},
		{name: "service account key", kind: datamodel.GCPServiceAccountKeyCredentialKind, data: testKey},
		{name: "unknown kind", kind: "AccessKey", data: testKey, err: "unsupported GCP credential kind"},
		{name: "wif config is a key", kind: datamodel.GCPWorkloadIdentityFederationCredentialKind, data: testKey, err: "is a service account key"},
		{name: "wif config has wrong type", kind: datamodel.GCPWorkloadIdentityFederationCredentialKind, data: `{"type":"authorized_user"}`, err: "external_account"},
		{name: "key without private key", kind: datamodel.GCPServiceAccountKeyCredentialKind, data: `{"type":"service_account","client_email":"e"}`, err: "private_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, err := NewTokenSource(t.Context(), tt.kind, []byte(tt.data))
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, source)
		})
	}
}

type fakeProvider struct {
	cred  *sdk_cred.GCPCredential
	err   error
	calls int
}

func (p *fakeProvider) Fetch(ctx context.Context, planeName, name string) (*sdk_cred.GCPCredential, error) {
	p.calls++
	if planeName != sdk_cred.GCPPublic || name != DefaultCredentialName {
		return nil, errors.New("unexpected credential")
	}
	return p.cred, p.err
}

func wifCredential(config string) *sdk_cred.GCPCredential {
	return &sdk_cred.GCPCredential{
		Kind:                       datamodel.GCPWorkloadIdentityFederationCredentialKind,
		WorkloadIdentityFederation: &datamodel.GCPWorkloadIdentityFederationCredentialProperties{CredentialConfig: config},
	}
}

func newTestUCPTokenSource(provider *fakeProvider, now *time.Time, built *int) *UCPTokenSource {
	s := NewUCPTokenSource(provider)
	s.now = func() time.Time { return *now }
	s.newTokenSource = func(_ context.Context, kind string, configJSON []byte, _ ...string) (gcp.TokenSource, error) {
		*built++
		return gcp.StaticToken(kind + ":" + string(configJSON)), nil
	}
	return s
}

func Test_UCPTokenSource(t *testing.T) {
	t.Run("caches the credential and rebuilds when it changes", func(t *testing.T) {
		provider := &fakeProvider{cred: wifCredential("a")}
		now, built := time.Now(), 0
		s := newTestUCPTokenSource(provider, &now, &built)

		token, err := s.Token(t.Context())
		require.NoError(t, err)
		require.Equal(t, "WorkloadIdentityFederation:a", token)

		_, err = s.Token(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, provider.calls)

		// After the refresh interval the credential is read again, but an unchanged credential keeps its token source.
		now = now.Add(DefaultCredentialRefreshInterval)
		_, err = s.Token(t.Context())
		require.NoError(t, err)
		require.Equal(t, 2, provider.calls)
		require.Equal(t, 1, built)

		now = now.Add(DefaultCredentialRefreshInterval)
		provider.cred = wifCredential("b")
		token, err = s.Token(t.Context())
		require.NoError(t, err)
		require.Equal(t, "WorkloadIdentityFederation:b", token)
		require.Equal(t, 2, built)
	})

	t.Run("no credential registered", func(t *testing.T) {
		provider := &fakeProvider{err: &azcore.ResponseError{StatusCode: http.StatusNotFound}}
		now, built := time.Now(), 0
		_, err := newTestUCPTokenSource(provider, &now, &built).Token(t.Context())
		require.ErrorIs(t, err, ErrNoCredential)
		require.ErrorContains(t, err, "rad credential register gcp")
	})

	t.Run("fetch failure", func(t *testing.T) {
		provider := &fakeProvider{err: errors.New("boom")}
		now, built := time.Now(), 0
		_, err := newTestUCPTokenSource(provider, &now, &built).Token(t.Context())
		require.ErrorContains(t, err, "boom")
	})

	t.Run("credential without config", func(t *testing.T) {
		provider := &fakeProvider{cred: &sdk_cred.GCPCredential{Kind: datamodel.GCPServiceAccountKeyCredentialKind}}
		now, built := time.Now(), 0
		_, err := newTestUCPTokenSource(provider, &now, &built).Token(t.Context())
		require.ErrorContains(t, err, "is not valid")
	})

	t.Run("invalid stored credential", func(t *testing.T) {
		provider := &fakeProvider{cred: wifCredential(testKey)}
		_, err := NewUCPTokenSource(provider).Token(t.Context())
		require.ErrorContains(t, err, "is a service account key")
	})
}

func Test_NewPlaneTokenSource(t *testing.T) {
	connection, err := sdk.NewDirectConnection("http://localhost:9999")
	require.NoError(t, err)

	newOptions := func(mode authz.Mode, authMethod string) *ucp.Options {
		config := &ucp.Config{Authorization: authz.Options{Mode: mode}}
		config.Identity.AuthMethod = authMethod
		return &ucp.Options{
			Config:         config,
			SecretProvider: secretprovider.NewSecretProvider(secretprovider.SecretProviderOptions{}),
			UCP:            connection,
		}
	}

	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode)+" uses the UCP credential", func(t *testing.T) {
			source, err := NewPlaneTokenSource(newOptions(mode, ucp.AuthUCPCredential))
			require.NoError(t, err)
			require.IsType(t, &UCPTokenSource{}, source)
		})
	}

	t.Run("off without UCPCredential uses Application Default Credentials", func(t *testing.T) {
		source, err := NewPlaneTokenSource(newOptions(authz.ModeOff, ucp.AuthDefault))
		require.NoError(t, err)
		require.IsType(t, &providerTokenSource{}, source)
	})

	t.Run("a credential file comes first", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "credential.json")
		options := newOptions(authz.ModeOff, ucp.AuthUCPCredential)
		options.Config.GCP.CredentialFile = path
		source, err := NewPlaneTokenSource(options)
		require.NoError(t, err)
		require.IsType(t, &providerTokenSource{}, source)

		// The file is read when the first token is needed, so a missing or bad file fails the call, not UCP's start.
		_, err = source.Token(t.Context())
		require.ErrorContains(t, err, "failed to read the GCP credential config")
		require.NoError(t, os.WriteFile(path, []byte(`{"type":"service_account"}`), 0o600))
		source, err = NewPlaneTokenSource(options)
		require.NoError(t, err)
		_, err = source.Token(t.Context())
		require.ErrorContains(t, err, "invalid GCP credential config")
	})

	t.Run("enforce fails closed", func(t *testing.T) {
		source, err := NewPlaneTokenSource(newOptions(authz.ModeEnforce, ucp.AuthUCPCredential))
		require.NoError(t, err)
		_, err = source.Token(t.Context())
		require.ErrorIs(t, err, ErrEnforceNotSupported)
	})

	t.Run("unknown mode", func(t *testing.T) {
		_, err := NewPlaneTokenSource(newOptions(authz.Mode("bad"), ucp.AuthUCPCredential))
		require.ErrorContains(t, err, "unknown authorization mode")
	})

	t.Run("nil options", func(t *testing.T) {
		_, err := NewPlaneTokenSource(nil)
		require.Error(t, err)
	})
}

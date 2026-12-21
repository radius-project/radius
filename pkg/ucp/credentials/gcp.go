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

package credentials

import (
	"context"
	"errors"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"

	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/to"
	ucpapi "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	ucp_dm "github.com/radius-project/radius/pkg/ucp/datamodel"
)

const (
	// GCPPublic represents the GCP plane name for UCP.
	GCPPublic = "gcp"

	// GCPWorkloadIdentityFederationCredentialKind represents the kind of GCP Workload Identity Federation credential.
	GCPWorkloadIdentityFederationCredentialKind = ucp_dm.GCPWorkloadIdentityFederationCredentialKind

	// GCPServiceAccountKeyCredentialKind represents the kind of GCP service account key credential.
	GCPServiceAccountKeyCredentialKind = ucp_dm.GCPServiceAccountKeyCredentialKind
)

type (
	// GCPCredential represents a credential for GCP.
	GCPCredential = ucp_dm.GCPCredentialProperties
	// GCPWorkloadIdentityFederationCredential represents a GCP Workload Identity Federation credential config.
	GCPWorkloadIdentityFederationCredential = ucp_dm.GCPWorkloadIdentityFederationCredentialProperties
	// GCPServiceAccountKeyCredential represents a GCP service account key.
	GCPServiceAccountKeyCredential = ucp_dm.GCPServiceAccountKeyCredentialProperties
)

var _ CredentialProvider[GCPCredential] = (*GCPCredentialProvider)(nil)

// GCPCredentialProvider is UCP credential provider for GCP.
type GCPCredentialProvider struct {
	secretProvider *secretprovider.SecretProvider
	client         *ucpapi.GcpCredentialsClient
}

// NewGCPCredentialProvider creates a new GCPCredentialProvider using the given SecretProvider, UCP connection and
// TokenCredential.
func NewGCPCredentialProvider(provider *secretprovider.SecretProvider, ucpConn sdk.Connection, credential azcore.TokenCredential) (*GCPCredentialProvider, error) {
	cli, err := ucpapi.NewGcpCredentialsClient(credential, sdk.NewClientOptions(ucpConn))
	if err != nil {
		return nil, err
	}

	return &GCPCredentialProvider{
		secretProvider: provider,
		client:         cli,
	}, nil
}

// Fetch fetches the GCP credential resource from UCP and then the credential from internal storage (e.g. Kubernetes
// secret store). It returns the credential kind and its JSON (the external_account config or the service account key).
func (p *GCPCredentialProvider) Fetch(ctx context.Context, planeName, name string) (*GCPCredential, error) {
	// 1. Fetch the secret name of the GCP credential from UCP.
	cred, err := p.client.Get(ctx, planeName, name, &ucpapi.GcpCredentialsClientGetOptions{})
	if err != nil {
		return nil, err
	}

	// We support only kubernetes secret, but we may support multiple secret stores.
	var storage *ucpapi.InternalCredentialStorageProperties

	switch p := cred.Properties.(type) {
	case *ucpapi.GcpWorkloadIdentityFederationCredentialProperties:
		storage, err = getStorageProperties(p.Storage)
	case *ucpapi.GcpServiceAccountKeyCredentialProperties:
		storage, err = getStorageProperties(p.Storage)
	default:
		return nil, errors.New("invalid InternalCredentialStorageProperties")
	}

	if err != nil {
		return nil, err
	}

	secretName := to.String(storage.SecretName)
	if secretName == "" {
		return nil, errors.New("unspecified SecretName for internal storage")
	}

	// 2. Fetch the credential from internal storage (e.g. Kubernetes secret store)
	secretClient, err := p.secretProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}

	s, err := secret.GetSecret[GCPCredential](ctx, secretClient, secretName)
	if err != nil {
		return nil, errors.New("failed to get credential info: " + err.Error())
	}

	return &s, nil
}

/*
Copyright 2023 The Radius Authors.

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

package authclient

import (
	"context"
	"fmt"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/containers/azcontainerregistry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"
)

var _ AuthClient = (*azureWorkloadIdentity)(nil)

type azureWorkloadIdentity struct {
	clientID string
	tenantID string
}

// NewAzureWorkloadIdentity creates a new azureWorkloadIdentity instance.
func NewAzureWorkloadIdentity(clientID string, tenantID string) AuthClient {
	return &azureWorkloadIdentity{clientID: clientID, tenantID: tenantID}
}

// GetAuthClient retrieves an authenticated client for accessing Azure Container Registry (ACR) using
// Azure Workload Identity. It first acquires an Azure Active Directory (AAD) access token by leveraging
// the federated token provided by AKS. The AAD access token is then exchanged for an ACR refresh token.
// The function returns a remote.Client that can authenticate and interact with the container registry
// using the obtained refresh token.
func (wi *azureWorkloadIdentity) GetAuthClient(ctx context.Context, templatePath string) (remote.Client, error) {
	if _, err := acrRegistry(templatePath); err != nil {
		return nil, err
	}

	opt := &azidentity.WorkloadIdentityCredentialOptions{
		ClientID: wi.clientID,
		TenantID: wi.tenantID,
	}

	// Get AAD access token by sending projected federated token from AKS
	cred, err := azidentity.NewWorkloadIdentityCredential(opt)
	if err != nil {
		return nil, err
	}

	aadToken, err := cred.GetToken(ctx, policy.TokenRequestOptions{
		Scopes: []string{"https://containerregistry.azure.net/.default"}})
	if err != nil {
		return nil, err
	}

	return wi.exchangeForACRClient(ctx, templatePath, aadToken.Token, &azcontainerregistry.AuthenticationClientOptions{})
}

// exchangeForACRClient takes options so that tests can replace the transport.
func (wi *azureWorkloadIdentity) exchangeForACRClient(ctx context.Context, templatePath string, aadToken string, options *azcontainerregistry.AuthenticationClientOptions) (remote.Client, error) {
	registryName, err := acrRegistry(templatePath)
	if err != nil {
		return nil, err
	}

	clientOptions := *options
	if clientOptions.Transport == nil {
		clientOptions.Transport = newACRHTTPClient(registryName)
	}
	ac, err := azcontainerregistry.NewAuthenticationClient(fmt.Sprintf("https://%s", registryName), &clientOptions)
	if err != nil {
		return nil, err
	}

	rt, err := ac.ExchangeAADAccessTokenForACRRefreshToken(ctx, "access_token", registryName, &azcontainerregistry.AuthenticationClientExchangeAADAccessTokenForACRRefreshTokenOptions{
		AccessToken: new(aadToken),
		Tenant:      new(wi.tenantID),
	})

	if err != nil {
		return nil, err
	}
	if rt.RefreshToken == nil || *rt.RefreshToken == "" {
		return nil, fmt.Errorf("ACR token exchange returned no refresh token")
	}

	registryClient := newACRHTTPClient(registryName)
	registryClient.Transport = retry.NewTransport(registryClient.Transport)

	// Return a new auth.Client using the retrieved refresh token for ACR
	return &auth.Client{
		Client: registryClient,
		Credential: auth.StaticCredential(registryName, auth.Credential{
			RefreshToken: *rt.RefreshToken,
		}),
	}, nil
}

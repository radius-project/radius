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

package credential

import (
	"context"
	"net/http"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	ucp "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
)

//go:generate go tool mockgen -typed -destination=./mock_gcp_credential_management.go -package=credential -self_package github.com/radius-project/radius/pkg/cli/credential github.com/radius-project/radius/pkg/cli/credential GCPCredentialManagementClientInterface

const (
	GCPCredential = "gcp"
	GCPPlaneName  = "gcp"
)

// GCPCredentialManagementClient is used to interface with GCP credentials.
type GCPCredentialManagementClient struct {
	GCPCredentialClient ucp.GcpCredentialsClient
}

// GCPCredentialProperties are the properties of a registered GCP credential. The credential JSON is not returned.
type GCPCredentialProperties struct {
	// Kind is the credential kind (WorkloadIdentityFederation or ServiceAccountKey)
	Kind *string
}

// GCPCredentialManagementClientInterface is used to interface with GCP credentials.
type GCPCredentialManagementClientInterface interface {
	// Get gets the credential registered with the GCP plane.
	Get(ctx context.Context, name string) (ProviderCredentialConfiguration, error)
	// List lists the credentials registered with the GCP plane.
	List(ctx context.Context) ([]CloudProviderStatus, error)
	// Put registers a GCP credential with the GCP plane.
	Put(ctx context.Context, credential_config ucp.GcpCredentialResource) error
	// Delete unregisters a credential from the GCP plane.
	Delete(ctx context.Context, name string) (bool, error)
}

// Put creates or updates the credential in the GCP plane when the credential type is "gcp", otherwise it returns an error.
func (cpm *GCPCredentialManagementClient) Put(ctx context.Context, credential ucp.GcpCredentialResource) error {
	if credential.Type != nil && strings.EqualFold(*credential.Type, GCPCredential) {
		_, err := cpm.GCPCredentialClient.CreateOrUpdate(ctx, GCPPlaneName, defaultSecretName, credential, nil)
		return err
	}
	return &ErrUnsupportedCloudProvider{}
}

// Get retrieves the GCP credential registered with UCP. It returns the credential kind, not the credential JSON.
func (cpm *GCPCredentialManagementClient) Get(ctx context.Context, credentialName string) (ProviderCredentialConfiguration, error) {
	resp, err := cpm.GCPCredentialClient.Get(ctx, GCPPlaneName, credentialName, nil)
	if err != nil {
		return ProviderCredentialConfiguration{}, err
	}

	var kind *ucp.GCPCredentialKind
	switch p := resp.GcpCredentialResource.Properties.(type) {
	case *ucp.GcpWorkloadIdentityFederationCredentialProperties:
		kind = p.Kind
	case *ucp.GcpServiceAccountKeyCredentialProperties:
		kind = p.Kind
	default:
		return ProviderCredentialConfiguration{}, clierrors.Message("Unable to find credentials for cloud provider %s.", GCPCredential)
	}

	return ProviderCredentialConfiguration{
		CloudProviderStatus: CloudProviderStatus{
			Name:    GCPCredential,
			Enabled: true,
		},
		GCPCredentials: &GCPCredentialProperties{
			Kind: (*string)(kind),
		},
	}, nil
}

// List returns the GCP status: enabled when a GCP credential is registered. A UCP without the GCP plane has no GCP
// credential, so a not found error returns an empty list.
func (cpm *GCPCredentialManagementClient) List(ctx context.Context) ([]CloudProviderStatus, error) {
	var providerList []*ucp.GcpCredentialResource

	pager := cpm.GCPCredentialClient.NewListPager(GCPPlaneName, nil)
	for pager.More() {
		nextPage, err := pager.NextPage(ctx)
		if clients.Is404Error(err) {
			return []CloudProviderStatus{}, nil
		} else if err != nil {
			return nil, err
		}
		providerList = append(providerList, nextPage.GcpCredentialResourceListResult.Value...)
	}

	res := []CloudProviderStatus{}
	if len(providerList) > 0 {
		res = append(res, CloudProviderStatus{
			Name:    GCPCredential,
			Enabled: true,
		})
	}
	return res, nil
}

// Delete deletes the GCP credential. It returns false when no credential was registered.
func (cpm *GCPCredentialManagementClient) Delete(ctx context.Context, name string) (bool, error) {
	var respFromCtx *http.Response
	ctxWithResp := policy.WithCaptureResponse(ctx, &respFromCtx)
	_, err := cpm.GCPCredentialClient.Delete(ctxWithResp, GCPPlaneName, name, nil)
	if err != nil {
		return false, err
	}
	return respFromCtx.StatusCode != 204, nil
}

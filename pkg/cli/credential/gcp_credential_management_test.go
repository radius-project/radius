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
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azfake "github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/radius-project/radius/pkg/to"
	ucp "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview/fake"
)

func newFakeGCPClient(t *testing.T, srv *fake.GcpCredentialsServer) *GCPCredentialManagementClient {
	client, err := ucp.NewGcpCredentialsClient(&azfake.TokenCredential{}, &arm.ClientOptions{
		ClientOptions: azcore.ClientOptions{Transport: fake.NewGcpCredentialsServerTransport(srv)},
	})
	require.NoError(t, err)
	return &GCPCredentialManagementClient{GCPCredentialClient: *client}
}

func Test_GCPCredentialManagementClient_Get(t *testing.T) {
	client := newFakeGCPClient(t, &fake.GcpCredentialsServer{
		Get: func(ctx context.Context, planeName, credentialName string, _ *ucp.GcpCredentialsClientGetOptions) (resp azfake.Responder[ucp.GcpCredentialsClientGetResponse], errResp azfake.ErrorResponder) {
			require.Equal(t, GCPPlaneName, planeName)
			resp.SetResponse(http.StatusOK, ucp.GcpCredentialsClientGetResponse{GcpCredentialResource: ucp.GcpCredentialResource{
				Properties: &ucp.GcpWorkloadIdentityFederationCredentialProperties{
					Kind:             to.Ptr(ucp.GCPCredentialKindWorkloadIdentityFederation),
					CredentialConfig: new("{}"),
				},
			}}, nil)
			return
		},
	})

	cred, err := client.Get(t.Context(), "default")
	require.NoError(t, err)
	require.Equal(t, CloudProviderStatus{Name: GCPCredential, Enabled: true}, cred.CloudProviderStatus)
	require.Equal(t, "WorkloadIdentityFederation", *cred.GCPCredentials.Kind)
}

func Test_GCPCredentialManagementClient_List(t *testing.T) {
	t.Run("registered", func(t *testing.T) {
		client := newFakeGCPClient(t, &fake.GcpCredentialsServer{
			NewListPager: func(string, *ucp.GcpCredentialsClientListOptions) (resp azfake.PagerResponder[ucp.GcpCredentialsClientListResponse]) {
				resp.AddPage(http.StatusOK, ucp.GcpCredentialsClientListResponse{GcpCredentialResourceListResult: ucp.GcpCredentialResourceListResult{
					Value: []*ucp.GcpCredentialResource{{Name: new("default")}},
				}}, nil)
				return
			},
		})
		list, err := client.List(t.Context())
		require.NoError(t, err)
		require.Equal(t, []CloudProviderStatus{{Name: GCPCredential, Enabled: true}}, list)
	})

	t.Run("UCP without the GCP plane", func(t *testing.T) {
		client := newFakeGCPClient(t, &fake.GcpCredentialsServer{
			NewListPager: func(string, *ucp.GcpCredentialsClientListOptions) (resp azfake.PagerResponder[ucp.GcpCredentialsClientListResponse]) {
				resp.AddResponseError(http.StatusNotFound, "NotFound")
				return
			},
		})
		list, err := client.List(t.Context())
		require.NoError(t, err)
		require.Empty(t, list)
	})
}

func Test_UCPCredentialManagementClient_GCP(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	gcpClient := NewMockGCPCredentialManagementClientInterface(mockCtrl)
	client := UCPCredentialManagementClient{GCPClient: gcpClient}

	credential := ucp.GcpCredentialResource{Type: new(GCPCredential)}
	gcpClient.EXPECT().Put(gomock.Any(), credential).Return(nil).Times(1)
	require.NoError(t, client.PutGCP(t.Context(), credential))

	gcpClient.EXPECT().Get(gomock.Any(), "default").Return(ProviderCredentialConfiguration{}, errCredentialNotFound).Times(1)
	cred, err := client.Get(t.Context(), GCPCredential)
	require.NoError(t, err)
	require.Equal(t, CloudProviderStatus{Name: GCPCredential, Enabled: false}, cred.CloudProviderStatus)

	gcpClient.EXPECT().Delete(gomock.Any(), "default").Return(true, nil).Times(1)
	deleted, err := client.Delete(t.Context(), GCPCredential)
	require.NoError(t, err)
	require.True(t, deleted)
}

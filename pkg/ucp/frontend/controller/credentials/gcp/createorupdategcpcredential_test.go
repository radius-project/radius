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
package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/test/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func Test_GCP_Credential(t *testing.T) {
	tests := []struct {
		name       string
		filename   string
		headerfile string
		expected   armrpc_rest.Response
		fn         func(mockDatabaseClient *database.MockClient, mockSecretClient *secret.MockClient)
		err        error
	}{
		{
			name:       "test_wif_credential_creation",
			filename:   "gcp-credential-wif.json",
			headerfile: testHeaderFile,
			expected:   getGCPWIFResponse(t),
			fn:         setupCredentialSuccessMocks,
		},
		{
			name:       "test_key_credential_creation",
			filename:   "gcp-credential-key.json",
			headerfile: testHeaderFile,
			expected:   getGCPKeyResponse(),
			fn:         setupKeyCredentialSuccessMocks,
		},
		{
			name:       "test_invalid_key_credential",
			filename:   "gcp-credential-invalid-key.json",
			headerfile: testHeaderFile,
			expected:   armrpc_rest.NewBadRequestResponse("the service account key is a Workload Identity Federation credential config; use the WorkloadIdentityFederation credential kind for it"),
			fn:         setupEmptyMocks,
		},
		{
			name:       "test_invalid_version_credential_resource",
			filename:   "gcp-credential-wif.json",
			headerfile: testHeaderFileWithBadAPIVersion,
			fn:         setupEmptyMocks,
			err:        v1.ErrUnsupportedAPIVersion,
		},
		{
			name:       "test_invalid_credential_request",
			filename:   "invalid-request-gcp-credential.json",
			headerfile: testHeaderFile,
			fn:         setupEmptyMocks,
			err:        &v1.ErrModelConversion{PropertyName: "$.properties", ValidValue: "not nil"},
		},
		{
			name:       "test_credential_get_failure",
			filename:   "gcp-credential-wif.json",
			headerfile: testHeaderFile,
			fn:         setupCredentialGetFailMocks,
			err:        errors.New("Failed Get"),
		},
		{
			name:       "test_credential_secret_save_failure",
			filename:   "gcp-credential-wif.json",
			headerfile: testHeaderFile,
			fn:         setupCredentialSecretSaveFailMocks,
			err:        errors.New("Secret Save Failure"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			mockDatabaseClient := database.NewMockClient(mockCtrl)
			mockSecretClient := secret.NewMockClient(mockCtrl)
			tt.fn(mockDatabaseClient, mockSecretClient)

			credentialCtrl, err := NewCreateOrUpdateGCPCredential(armrpc_controller.Options{DatabaseClient: mockDatabaseClient}, mockSecretClient)
			require.NoError(t, err)

			credentialVersionedInput := &v20231001preview.GcpCredentialResource{}
			err = json.Unmarshal(testutil.ReadFixture(tt.filename), credentialVersionedInput)
			require.NoError(t, err)

			request, err := rpctest.NewHTTPRequestFromJSON(t.Context(), http.MethodPut, tt.headerfile, credentialVersionedInput)
			require.NoError(t, err)

			ctx := rpctest.NewARMRequestContext(request)

			response, err := credentialCtrl.Run(ctx, nil, request)
			if tt.err != nil {
				require.Equal(t, tt.err, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.expected, response)
			}
		})
	}
}

func getGCPWIFResponse(t *testing.T) armrpc_rest.Response {
	input := &v20231001preview.GcpCredentialResource{}
	require.NoError(t, json.Unmarshal(testutil.ReadFixture("gcp-credential-wif.json"), input))
	config := input.Properties.(*v20231001preview.GcpWorkloadIdentityFederationCredentialProperties).CredentialConfig

	return armrpc_rest.NewOKResponseWithHeaders(&v20231001preview.GcpCredentialResource{
		Location: new("West US"),
		ID:       new("/planes/gcp/gcp/providers/System.GCP/credentials/default"),
		Name:     new("default"),
		Type:     new("System.GCP/credentials"),
		Tags:     map[string]*string{"env": new("dev")},
		Properties: &v20231001preview.GcpWorkloadIdentityFederationCredentialProperties{
			Kind:             to.Ptr(v20231001preview.GCPCredentialKindWorkloadIdentityFederation),
			CredentialConfig: config,
			Storage: &v20231001preview.InternalCredentialStorageProperties{
				Kind:       to.Ptr(v20231001preview.CredentialStorageKindInternal),
				SecretName: new("gcp-gcp-default"),
			},
		},
	}, map[string]string{"ETag": ""})
}

func getGCPKeyResponse() armrpc_rest.Response {
	return armrpc_rest.NewOKResponseWithHeaders(&v20231001preview.GcpCredentialResource{
		Location: new("West US"),
		ID:       new("/planes/gcp/gcp/providers/System.GCP/credentials/default"),
		Name:     new("default"),
		Type:     new("System.GCP/credentials"),
		Tags:     map[string]*string{"env": new("dev")},
		Properties: &v20231001preview.GcpServiceAccountKeyCredentialProperties{
			Kind: to.Ptr(v20231001preview.GCPCredentialKindServiceAccountKey),
			Storage: &v20231001preview.InternalCredentialStorageProperties{
				Kind:       to.Ptr(v20231001preview.CredentialStorageKindInternal),
				SecretName: new("gcp-gcp-default"),
			},
		},
	}, map[string]string{"ETag": ""})
}

func setupNotFoundGet(mockDatabaseClient *database.MockClient) {
	mockDatabaseClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Times(1).
		DoAndReturn(func(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
			return nil, &database.ErrNotFound{ID: id}
		})
}

func setupCredentialSuccessMocks(mockDatabaseClient *database.MockClient, mockSecretClient *secret.MockClient) {
	setupNotFoundGet(mockDatabaseClient)
	mockSecretClient.EXPECT().Save(gomock.Any(), "gcp-gcp-default", gomock.Any()).Return(nil).Times(1)
	mockDatabaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
}

// setupKeyCredentialSuccessMocks checks that the key is saved to the secret store and not to the database.
func setupKeyCredentialSuccessMocks(mockDatabaseClient *database.MockClient, mockSecretClient *secret.MockClient) {
	setupNotFoundGet(mockDatabaseClient)
	mockSecretClient.EXPECT().Save(gomock.Any(), "gcp-gcp-default", gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, value []byte) error {
			saved := datamodel.GCPCredentialProperties{}
			if err := json.Unmarshal(value, &saved); err != nil {
				return err
			}
			if saved.ServiceAccountKey == nil || saved.ServiceAccountKey.ServiceAccountKey == "" {
				return errors.New("the secret does not have the service account key")
			}
			return nil
		}).Times(1)
	mockDatabaseClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, obj *database.Object, _ ...database.SaveOptions) error {
			cred := obj.Data.(*datamodel.GCPCredential)
			if cred.Properties.GCPCredential.ServiceAccountKey.ServiceAccountKey != "" {
				return errors.New("the service account key was saved to the database")
			}
			return nil
		}).Times(1)
}

func setupEmptyMocks(mockDatabaseClient *database.MockClient, mockSecretClient *secret.MockClient) {
}

func setupCredentialGetFailMocks(mockDatabaseClient *database.MockClient, mockSecretClient *secret.MockClient) {
	mockDatabaseClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(nil, errors.New("Failed Get")).Times(1)
}

func setupCredentialSecretSaveFailMocks(mockDatabaseClient *database.MockClient, mockSecretClient *secret.MockClient) {
	setupNotFoundGet(mockDatabaseClient)
	mockSecretClient.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("Secret Save Failure")).Times(1)
}

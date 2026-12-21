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

package planes

import (
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/sdk"
	sdk_cred "github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/testhost"
)

const (
	gcpPlaneCollectionURL          = "/planes/gcp?api-version=2023-10-01-preview"
	gcpPlaneResourceURL            = "/planes/gcp/gcp?api-version=2023-10-01-preview"
	gcpPlaneRequestFixture         = "testdata/gcpplane_v20231001preview_requestbody.json"
	gcpPlaneResponseFixture        = "testdata/gcpplane_v20231001preview_responsebody.json"
	gcpPlaneListResponseFixture    = "testdata/gcpplane_v20231001preview_list_responsebody.json"
	gcpPlaneUpdatedRequestFixture  = "testdata/gcpplane_updated_v20231001preview_requestbody.json"
	gcpPlaneUpdatedResponseFixture = "testdata/gcpplane_updated_v20231001preview_responsebody.json"
)

func Test_GCPPlane_PUT_Create(t *testing.T) {
	server := testhost.Start(t)
	defer server.Close()

	response := server.MakeFixtureRequest("PUT", gcpPlaneResourceURL, gcpPlaneRequestFixture)
	response.EqualsFixture(200, gcpPlaneResponseFixture)
}

func Test_GCPPlane_PUT_Update(t *testing.T) {
	server := testhost.Start(t)
	defer server.Close()

	response := server.MakeFixtureRequest("PUT", gcpPlaneResourceURL, gcpPlaneRequestFixture)
	response.EqualsFixture(200, gcpPlaneResponseFixture)

	response = server.MakeFixtureRequest("PUT", gcpPlaneResourceURL, gcpPlaneUpdatedRequestFixture)
	response.EqualsFixture(200, gcpPlaneUpdatedResponseFixture)
}

func Test_GCPPlane_GET_Empty(t *testing.T) {
	server := testhost.Start(t)
	defer server.Close()

	response := server.MakeRequest("GET", gcpPlaneResourceURL, nil)
	response.EqualsErrorCode(404, v1.CodeNotFound)
}

func Test_GCPPlane_GET_Found(t *testing.T) {
	server := testhost.Start(t)
	defer server.Close()

	response := server.MakeFixtureRequest("PUT", gcpPlaneResourceURL, gcpPlaneRequestFixture)
	response.EqualsFixture(200, gcpPlaneResponseFixture)

	response = server.MakeRequest("GET", gcpPlaneResourceURL, nil)
	response.EqualsFixture(200, gcpPlaneResponseFixture)
}

func Test_GCPPlane_LIST(t *testing.T) {
	server := testhost.Start(t)
	defer server.Close()

	response := server.MakeFixtureRequest("PUT", gcpPlaneResourceURL, gcpPlaneRequestFixture)
	response.EqualsFixture(200, gcpPlaneResponseFixture)

	response = server.MakeRequest("GET", gcpPlaneCollectionURL, nil)
	response.EqualsFixture(200, gcpPlaneListResponseFixture)
}

func Test_GCPPlane_DELETE_DoesNotExist(t *testing.T) {
	server := testhost.Start(t)
	defer server.Close()

	response := server.MakeRequest("DELETE", gcpPlaneResourceURL, nil)
	response.EqualsResponse(204, nil)
}

func Test_GCPPlane_DELETE_Found(t *testing.T) {
	server := testhost.Start(t)
	defer server.Close()

	response := server.MakeFixtureRequest("PUT", gcpPlaneResourceURL, gcpPlaneRequestFixture)
	response.EqualsFixture(200, gcpPlaneResponseFixture)

	response = server.MakeRequest("DELETE", gcpPlaneResourceURL, nil)
	response.EqualsResponse(200, nil)
}

const (
	gcpCredentialURL = "/planes/gcp/gcp/providers/System.GCP/credentials/default?api-version=2023-10-01-preview"
	gcpWIFConfig     = `{"type":"external_account","audience":"//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/radius/providers/kubernetes","subject_token_type":"urn:ietf:params:oauth:token-type:jwt","token_url":"https://sts.googleapis.com/v1/token","credential_source":{"file":"/var/run/secrets/gcp/serviceaccount/token"}}`
)

func gcpCredentialBody(kind, field, value string) map[string]any {
	return map[string]any{
		"location": "global",
		"properties": map[string]any{
			"kind":    kind,
			field:     value,
			"storage": map[string]any{"kind": "Internal"},
		},
	}
}

func Test_GCPCredential_PUT_GET_Fetch_DELETE(t *testing.T) {
	server := testhost.Start(t)
	defer server.Close()

	response := server.MakeTypedRequest("PUT", gcpCredentialURL, gcpCredentialBody("WorkloadIdentityFederation", "credentialConfig", gcpWIFConfig))
	response.EqualsStatusCode(200)

	response = server.MakeRequest("GET", gcpCredentialURL, nil)
	response.EqualsStatusCode(200)

	// The credential provider reads the credential through the UCP API and the secret store.
	connection, err := sdk.NewDirectConnection(server.BaseURL())
	require.NoError(t, err)
	provider, err := sdk_cred.NewGCPCredentialProvider(server.Options().SecretProvider, connection, &aztoken.AnonymousCredential{})
	require.NoError(t, err)
	cred, err := provider.Fetch(t.Context(), sdk_cred.GCPPublic, "default")
	require.NoError(t, err)
	require.Equal(t, sdk_cred.GCPWorkloadIdentityFederationCredentialKind, cred.Kind)
	require.JSONEq(t, gcpWIFConfig, string(cred.CredentialJSON()))

	response = server.MakeRequest("DELETE", gcpCredentialURL, nil)
	response.EqualsStatusCode(200)
}

func Test_GCPCredential_PUT_Invalid(t *testing.T) {
	server := testhost.Start(t)
	defer server.Close()

	// A Workload Identity Federation config is not a service account key.
	response := server.MakeTypedRequest("PUT", gcpCredentialURL, gcpCredentialBody("ServiceAccountKey", "serviceAccountKey", gcpWIFConfig))
	response.EqualsErrorCode(400, v1.CodeInvalid)
}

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

package clients

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments/v3"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/stretchr/testify/require"
)

func TestGetForRecovery(t *testing.T) {
	const resourceID = "/planes/radius/local/resourceGroups/default/providers/Microsoft.Resources/deployments/recovery"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, resourceID, r.URL.Path)
		require.Equal(t, DeploymentsClientAPIVersion, r.URL.Query().Get("api-version"))
		require.Zero(t, r.ContentLength)
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"properties":{"provisioningState":"Succeeded","outputResources":[{"id":"/resources/example"}]}}`))
		require.NoError(t, err)
	}))
	defer server.Close()
	client, err := NewResourceDeploymentsClient(&Options{
		Cred: &aztoken.AnonymousCredential{}, BaseURI: server.URL,
		ARMClientOptions: &arm.ClientOptions{ClientOptions: policy.ClientOptions{InsecureAllowCredentialWithHTTP: true}},
	})
	require.NoError(t, err)
	response, err := client.Get(t.Context(), resourceID, DeploymentsClientAPIVersion)
	require.NoError(t, err)
	require.Equal(t, armdeployments.ProvisioningStateSucceeded, *response.Properties.ProvisioningState)
	require.Len(t, response.Properties.OutputResources, 1)

	missing := httptest.NewServer(http.NotFoundHandler())
	defer missing.Close()
	client, err = NewResourceDeploymentsClient(&Options{
		Cred: &aztoken.AnonymousCredential{}, BaseURI: missing.URL,
		ARMClientOptions: &arm.ClientOptions{ClientOptions: policy.ClientOptions{InsecureAllowCredentialWithHTTP: true}},
	})
	require.NoError(t, err)
	_, err = client.Get(t.Context(), resourceID, DeploymentsClientAPIVersion)
	var responseError *azcore.ResponseError
	require.ErrorAs(t, err, &responseError)
	require.Equal(t, http.StatusNotFound, responseError.StatusCode)
}

func TestCreateOrUpdateRawSendsExactRequestOnce(t *testing.T) {
	const resourceID = "/planes/radius/local/resourceGroups/dev/providers/Microsoft.Resources/deployments/d"
	body := []byte(`{"properties":{"mode":"Incremental","template":{"b":1,"a":2}},"tags":null}`)
	var hits atomic.Int32
	status := http.StatusServiceUnavailable
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		got, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, http.MethodPut, r.Method)
		require.Equal(t, "/apis/api.ucp.dev/v1alpha3"+resourceID, r.URL.EscapedPath())
		require.Equal(t, "api-version=2020-10-01", r.URL.RawQuery)
		require.Equal(t, body, got)
		require.Equal(t, []string{"application/json"}, r.Header.Values("Content-Type"))
		require.Equal(t, []string{"record-1"}, r.Header.Values("X-Radius-Execution-Record"))
		require.Empty(t, r.Header.Values("X-Radius-Execution-Attempt"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"properties":{"provisioningState":"Succeeded"}}`))
	}))
	t.Cleanup(server.Close)

	client, err := NewResourceDeploymentsClient(&Options{BaseURI: server.URL + "/apis/api.ucp.dev/v1alpha3"})
	require.NoError(t, err)
	raw, ok := client.(interface {
		CreateOrUpdateRaw(ctx context.Context, resourceID, apiVersion string, body []byte, header http.Header) (Poller[ClientCreateOrUpdateResponse], error)
	})
	require.True(t, ok)
	header := http.Header{"X-Radius-Execution-Record": {"record-1"}}

	_, err = raw.CreateOrUpdateRaw(t.Context(), resourceID, "2020-10-01", body, header)
	require.Error(t, err)
	require.Equal(t, int32(1), hits.Load(), "a single-use request must not be retried")

	status = http.StatusOK
	poller, err := raw.CreateOrUpdateRaw(t.Context(), resourceID, "2020-10-01", body, header)
	require.NoError(t, err)
	require.True(t, poller.Done())

	for _, id := range []string{"relative", "/not/a/resource/id/x"} {
		_, err = raw.CreateOrUpdateRaw(t.Context(), id, "2020-10-01", body, header)
		require.Error(t, err, id)
	}
	require.Equal(t, int32(2), hits.Load())

	server.Close()
	_, err = raw.CreateOrUpdateRaw(t.Context(), resourceID, "2020-10-01", body, header)
	require.Error(t, err, "a transport failure is returned, not retried")
	bad, err := NewResourceDeploymentsClient(&Options{BaseURI: "http://[::1"})
	require.NoError(t, err)
	_, err = bad.(*ResourceDeploymentsClientImpl).CreateOrUpdateRaw(t.Context(), resourceID, "2020-10-01", body, header)
	require.Error(t, err)
}

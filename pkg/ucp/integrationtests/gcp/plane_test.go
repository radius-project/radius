package gcp_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gcpfake "github.com/radius-project/radius/pkg/gcp/fake"
	"github.com/radius-project/radius/pkg/ucp"
	ucpapi "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/frontend/gcp"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	"github.com/radius-project/radius/pkg/ucp/testhost"
	"github.com/stretchr/testify/require"
)

func TestFakePlaneLifecycle(t *testing.T) {
	fake := httptest.NewServer(gcpfake.New())
	t.Cleanup(fake.Close)
	host := testhost.Start(t, testhost.TestHostOptionFunc(func(options *ucp.Options) {
		options.Config.GCPFakeEndpoint = fake.URL
		options.Modules = []modules.Initializer{gcp.NewModule(options)}
	}))
	send := func(t *testing.T, method, path, body string, status int) map[string]any {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, host.BaseURL()+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		res, err := fake.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		result := map[string]any{}
		if res.StatusCode != http.StatusNoContent {
			require.NoError(t, json.NewDecoder(res.Body).Decode(&result))
		}

		require.Equal(t, status, res.StatusCode, "%v", result)
		return result
	}
	root := "/planes/gcp/gcp"
	send(t, http.MethodGet, root, "", http.StatusOK)
	scope := root + "/projects/demo-project/locations/global/providers/"
	for _, resource := range []struct{ resourceType, providerPath string }{
		{"GCP.Storage/Bucket", "/storage/v1/b/radius-demo"},
		{"GCP.PubSub/Topic", "/v1/projects/demo-project/topics/radius-demo"},
	} {
		t.Run(resource.resourceType, func(t *testing.T) {
			id := scope + resource.resourceType + "/radius-demo"
			first := `{"properties":{"labels":{"purpose":"first"}}}`
			second := `{"properties":{"labels":{"purpose":"second"}}}`
			created := send(t, http.MethodPut, id, first, http.StatusCreated)
			require.Equal(t, id, created["id"])
			require.Equal(t, created, send(t, http.MethodGet, id, "", http.StatusOK))
			require.Equal(t, created, send(t, http.MethodPut, id, first, http.StatusOK))
			updated := send(t, http.MethodPut, id, second, http.StatusOK)
			require.NotEqual(t, created["properties"], updated["properties"])
			require.Equal(t, updated, send(t, http.MethodGet, id, "", http.StatusOK))
			send(t, http.MethodDelete, id, "", http.StatusNoContent)
			send(t, http.MethodGet, id, "", http.StatusNotFound)
			send(t, http.MethodDelete, id, "", http.StatusNoContent)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fake.URL+resource.providerPath, nil)
			require.NoError(t, err)
			res, err := fake.Client().Do(req)
			require.NoError(t, err)
			defer res.Body.Close()
			require.Equal(t, http.StatusNotFound, res.StatusCode)
		})
	}
}

func TestFakePlaneCredentialRegistration(t *testing.T) {
	fake := httptest.NewServer(gcpfake.New())
	t.Cleanup(fake.Close)
	host := testhost.Start(t, testhost.TestHostOptionFunc(func(options *ucp.Options) {
		options.Config.GCPFakeEndpoint = fake.URL
		options.Modules = []modules.Initializer{gcp.NewModule(options)}
	}))
	client := host.UCP().NewGcpCredentialsClient()
	config := `{
		"type":"external_account",
		"audience":"//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/demo/providers/demo",
		"subject_token_type":"urn:ietf:params:oauth:token-type:jwt",
		"token_url":"https://sts.googleapis.com/v1/token",
		"credential_source":{"file":"/var/run/secrets/radius/gcp/token"}
	}`
	result, err := client.CreateOrUpdate(t.Context(), "gcp", "default", ucpapi.GcpCredentialResource{
		Location:   new("global"),
		Properties: &ucpapi.GcpWorkloadIdentityFederationCredentialProperties{ExternalAccount: &config},
	}, nil)
	require.NoError(t, err)
	require.Nil(t, result.Properties.(*ucpapi.GcpWorkloadIdentityFederationCredentialProperties).ExternalAccount)
	fetched, err := client.Get(t.Context(), "gcp", "default", nil)
	require.NoError(t, err)
	require.Nil(t, fetched.Properties.(*ucpapi.GcpWorkloadIdentityFederationCredentialProperties).ExternalAccount)
	_, err = client.Delete(t.Context(), "gcp", "default", nil)
	require.NoError(t, err)
	_, err = client.Get(t.Context(), "gcp", "default", nil)
	require.Error(t, err)
}

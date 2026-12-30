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

package resourceproviders

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/radius-project/radius/pkg/cli/manifest"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/initializer"
	"github.com/radius-project/radius/pkg/ucp/testhost"
	"github.com/stretchr/testify/require"
)

const (
	restartUserManifest = `
namespace: Radius.Messaging
types:
  queues:
    description: A type that a user added to a built-in namespace.
    defaultApiVersion: "2026-01-01-preview"
    apiVersions:
      "2025-01-01-preview":
        schema: {type: object, properties: {size: {type: string}}}
      "2026-01-01-preview":
        schema: {type: object, properties: {depth: {type: integer}}}
`

	restartReleaseManifest = `
namespace: Radius.Messaging
types:
  rabbitMQ:
    description: First release.
    apiVersions:
      "2025-08-01-preview":
        schema: {type: object, properties: {}}
  retired:
    apiVersions:
      "2025-08-01-preview":
        schema: {type: object, properties: {}}
`

	restartNextReleaseManifest = `
namespace: Radius.Messaging
types:
  rabbitMQ:
    description: Next release.
    apiVersions:
      "2025-08-01-preview":
        schema: {type: object, properties: {}}
      "2026-08-01-preview":
        schema: {type: object, properties: {}}
  kafka:
    apiVersions:
      "2026-08-01-preview":
        schema: {type: object, properties: {}}
`
)

// Test_ResourceProvider_Restart_KeepsUserTypes registers a type in a built-in namespace the way
// `rad resource-type create` does, and then runs the startup registration again for a restart, an upgrade and a
// restart after the type is deleted.
func Test_ResourceProvider_Restart_KeepsUserTypes(t *testing.T) {
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer downstream.Close()

	server := testhost.Start(t, testhost.TestHostOptionFunc(func(options *ucp.Options) {
		options.Config.Routing.DefaultDownstreamEndpoint = downstream.URL
	}))
	defer server.Close()
	createRadiusPlane(server)

	const (
		plane       = "/planes/radius/local"
		summaryURL  = plane + "/providers/Radius.Messaging" + radiusAPIVersion
		locationURL = plane + "/providers/System.Resources/resourceproviders/Radius.Messaging/locations/global" + radiusAPIVersion
		groupURL    = plane + "/resourceGroups/test-group"
	)
	server.MakeRequest(http.MethodPut, groupURL+radiusAPIVersion, []byte(`{"location":"global"}`)).EqualsStatusCode(http.StatusOK)

	writeFile := func(name string, content string) string {
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))
		return path
	}
	startUCP := func(releaseManifest string) {
		options := *server.Options()
		config := *options.Config
		config.Initialization.ManifestDirectory = filepath.Dir(writeFile("messaging.yaml", releaseManifest))
		options.Config = &config
		require.NoError(t, initializer.NewService(&options).Run(t.Context()))
	}
	// registeredTypes returns the namespace's types as listed by `rad resource-type list` and as used for routing.
	registeredTypes := func() (listed map[string]any, routed map[string]any) {
		get := func(url string) map[string]any {
			response := server.MakeRequest(http.MethodGet, url, nil)
			response.EqualsStatusCode(http.StatusOK)
			body := map[string]any{}
			response.ReadAs(&body)
			if properties, ok := body["properties"].(map[string]any); ok {
				body = properties
			}
			return body["resourceTypes"].(map[string]any)
		}
		return get(summaryURL), get(locationURL)
	}
	requireRouted := func(resourceType string, apiVersion string) {
		server.MakeRequest(http.MethodGet, groupURL+"/providers/Radius.Messaging/"+resourceType+"/test?api-version="+apiVersion, nil).EqualsStatusCode(http.StatusOK)
	}

	startUCP(restartReleaseManifest)
	icon := writeFile("queues.svg", `<svg xmlns="http://www.w3.org/2000/svg"></svg>`)
	require.NoError(t, manifest.RegisterType(t.Context(), server.UCP(), "local", writeFile("queues.yaml", restartUserManifest), "queues", icon, nil))
	listedBefore, routedBefore := registeredTypes()
	require.Contains(t, listedBefore, "queues")
	requireRouted("queues", "2025-01-01-preview")

	// A restart changes nothing.
	startUCP(restartReleaseManifest)
	listed, routed := registeredTypes()
	require.Equal(t, listedBefore, listed)
	require.Equal(t, routedBefore, routed)
	requireRouted("queues", "2025-01-01-preview")
	requireRouted("queues", "2026-01-01-preview")

	// An upgrade updates, adds and drops built-in types, and keeps the user's type as it was.
	startUCP(restartNextReleaseManifest)
	listed, routed = registeredTypes()
	require.Equal(t, listedBefore["queues"], listed["queues"])
	require.Equal(t, routedBefore["queues"], routed["queues"])
	for _, types := range []map[string]any{listed, routed} {
		require.Len(t, types, 3)
		require.Contains(t, types, "kafka")
		require.Contains(t, types["rabbitMQ"].(map[string]any)["apiVersions"], "2026-08-01-preview")
	}
	require.Equal(t, "Next release.", listed["rabbitMQ"].(map[string]any)["description"])
	requireRouted("queues", "2026-01-01-preview")

	// A type the user deletes stays deleted.
	poller, err := server.UCP().NewResourceTypesClient().BeginDelete(t.Context(), "local", "Radius.Messaging", "queues", nil)
	require.NoError(t, err)
	_, err = poller.PollUntilDone(t.Context(), nil)
	require.NoError(t, err)
	startUCP(restartNextReleaseManifest)
	listed, routed = registeredTypes()
	require.NotContains(t, listed, "queues")
	require.NotContains(t, routed, "queues")
}

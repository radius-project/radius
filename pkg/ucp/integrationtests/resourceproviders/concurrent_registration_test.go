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
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	resourceprovider_create "github.com/radius-project/radius/pkg/cli/cmd/resourceprovider/create"
	resourcetype_create "github.com/radius-project/radius/pkg/cli/cmd/resourcetype/create"
	"github.com/radius-project/radius/pkg/cli/manifest"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/initializer"
	"github.com/radius-project/radius/pkg/ucp/testhost"
	"github.com/stretchr/testify/require"
)

const (
	concurrentAPIVersion  = "2025-08-01-preview"
	concurrentLocationURL = "/planes/radius/local/providers/System.Resources/resourceproviders/Radius.Messaging/locations/global" + radiusAPIVersion
	concurrentSummaryURL  = "/planes/radius/local/providers/Radius.Messaging" + radiusAPIVersion
)

// Test_ResourceType_Create_DuringStartup runs `rad resource-type create` while UCP startup registers the built-in
// types of the same namespace, at the points where the command is about to save the location.
func Test_ResourceType_Create_DuringStartup(t *testing.T) {
	tests := []struct {
		name string
		// locationSave is the location save of the command that startup runs just ahead of.
		locationSave int
	}{
		{name: "before the command creates the empty location", locationSave: 1},
		{name: "before the command adds its type to the location", locationSave: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := startRegistrationHost(t)

			startupRan := false
			client := host.clientWithHook(tt.locationSave, func() {
				startupRan = true
				host.startUCP("kafka", "rabbitMQ")
			})
			require.NoError(t, host.createResourceType(client, "queues"))
			require.True(t, startupRan)

			host.requireRouted("kafka", "queues", "rabbitMQ")
			require.ElementsMatch(t, []string{"kafka", "queues", "rabbitMQ"}, slices.Collect(maps.Keys(host.resourceTypes(concurrentSummaryURL))))
		})
	}
}

// Test_ResourceType_Create_WhenProviderAppears runs `rad resource-type create` as soon as the first UCP startup has saved
// the provider, which the command takes to mean that it can register a type.
func Test_ResourceType_Create_WhenProviderAppears(t *testing.T) {
	host := startRegistrationHost(t)
	db, err := host.server.Options().DatabaseProvider.GetClient(t.Context())
	require.NoError(t, err)

	created := false
	host.server.Options().DatabaseProvider = databaseprovider.FromClient(&providerSaveHook{Client: db, after: func() {
		created = true
		require.NoError(t, host.createResourceType(host.server.UCP(), "queues"))
	}})
	host.startUCP("rabbitMQ")
	require.True(t, created)

	host.requireRouted("queues", "rabbitMQ")
	require.Len(t, host.resourceTypes(concurrentSummaryURL), 2)
}

type providerSaveHook struct {
	database.Client
	after func()
}

// Save implements database.Client.
func (h *providerSaveHook) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	err := h.Client.Save(ctx, obj, options...)
	if strings.HasSuffix(obj.ID, "/resourceProviders/Radius.Messaging") {
		h.after()
	}
	return err
}

// Test_ResourceType_Create_TwoUsers registers a second type after the first command read the location and before it
// saves it.
func Test_ResourceType_Create_TwoUsers(t *testing.T) {
	host := startRegistrationHost(t)
	host.startUCP("rabbitMQ")

	client := host.clientWithHook(1, func() {
		require.NoError(t, host.createResourceType(host.server.UCP(), "topics"))
	})
	require.NoError(t, host.createResourceType(client, "queues"))

	host.requireRouted("queues", "rabbitMQ", "topics")
	require.Len(t, host.resourceTypes(concurrentSummaryURL), 3)
}

// Test_ResourceProvider_Create_KeepsOtherTypes runs `rad resource-provider create` with a manifest that doesn't list the
// types that are already registered in the namespace.
func Test_ResourceProvider_Create_KeepsOtherTypes(t *testing.T) {
	host := startRegistrationHost(t)
	host.startUCP("rabbitMQ")

	runner := &resourceprovider_create.Runner{
		UCPClientFactory:                 host.server.UCP(),
		Output:                           &output.MockOutput{},
		ResourceProviderManifestFilePath: host.writeManifest("queues"),
		ResourceProvider:                 &manifest.ResourceProvider{Namespace: "Radius.Messaging"},
	}
	require.NoError(t, runner.Run(t.Context()))

	host.requireRouted("queues", "rabbitMQ")
}

// registrationHost is a UCP server without built-in types. Tests run the startup registration themselves.
type registrationHost struct {
	t      *testing.T
	server *testhost.TestHost
}

func startRegistrationHost(t *testing.T) *registrationHost {
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(downstream.Close)

	server := testhost.Start(t, testhost.TestHostOptionFunc(func(options *ucp.Options) {
		options.Config.Routing.DefaultDownstreamEndpoint = downstream.URL
	}))
	t.Cleanup(server.Close)
	createRadiusPlane(server)
	server.MakeRequest(http.MethodPut, "/planes/radius/local/resourceGroups/test-group"+radiusAPIVersion, []byte(`{"location":"global"}`)).EqualsStatusCode(http.StatusOK)

	return &registrationHost{t: t, server: server}
}

// writeManifest writes a manifest that defines typeNames in the Radius.Messaging namespace and returns its path.
func (h *registrationHost) writeManifest(typeNames ...string) string {
	content := strings.Builder{}
	content.WriteString("namespace: Radius.Messaging\ntypes:\n")
	for _, name := range typeNames {
		content.WriteString("  " + name + ":\n    apiVersions:\n      '" + concurrentAPIVersion + "':\n        schema: {type: object, properties: {}}\n")
	}
	return h.writeFile("messaging.yaml", content.String())
}

// writeFile writes a file to its own directory and returns its path.
func (h *registrationHost) writeFile(name string, content string) string {
	path := filepath.Join(h.t.TempDir(), name)
	require.NoError(h.t, os.WriteFile(path, []byte(content), 0600))
	return path
}

// startUCP runs the registration that UCP runs when it starts, for a release that ships typeNames.
func (h *registrationHost) startUCP(typeNames ...string) {
	h.startUCPWithManifest(h.writeManifest(typeNames...))
}

// startUCPWithManifest runs the registration that UCP runs when it starts, for a release that ships the manifest.
func (h *registrationHost) startUCPWithManifest(path string) {
	options := *h.server.Options()
	config := *options.Config
	config.Initialization.ManifestDirectory = filepath.Dir(path)
	options.Config = &config
	require.NoError(h.t, initializer.NewService(&options).Run(h.t.Context()))
}

// createResourceType runs `rad resource-type create` for one type.
func (h *registrationHost) createResourceType(client *v20231001preview.ClientFactory, typeName string) error {
	path := h.writeManifest(typeName)
	resourceProvider, err := manifest.ValidateManifest(h.t.Context(), path)
	require.NoError(h.t, err)

	runner := &resourcetype_create.Runner{
		UCPClientFactory:                 client,
		Output:                           &output.MockOutput{},
		ResourceProviderManifestFilePath: path,
		ResourceProvider:                 resourceProvider,
	}
	return runner.Run(h.t.Context())
}

// clientWithHook returns a client that calls before ahead of sending its nth request that saves a location.
func (h *registrationHost) clientWithHook(n int, before func()) *v20231001preview.ClientFactory {
	connection, err := sdk.NewDirectConnection(h.server.BaseURL())
	require.NoError(h.t, err)

	options := sdk.NewClientOptions(connection)
	options.Transport = &locationSaveHook{Transporter: options.Transport, n: n, before: before}
	client, err := v20231001preview.NewClientFactory(&aztoken.AnonymousCredential{}, options)
	require.NoError(h.t, err)
	return client
}

type locationSaveHook struct {
	policy.Transporter
	n      int
	before func()
}

// Do implements policy.Transporter.
func (h *locationSaveHook) Do(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/locations/") {
		h.n--
		if h.n == 0 {
			h.before()
		}
	}
	return h.Transporter.Do(req)
}

// resourceTypes returns the resource types of the location or summary at url.
func (h *registrationHost) resourceTypes(url string) map[string]any {
	response := h.server.MakeRequest(http.MethodGet, url, nil)
	response.EqualsStatusCode(http.StatusOK)
	body := map[string]any{}
	response.ReadAs(&body)
	if properties, ok := body["properties"].(map[string]any); ok {
		body = properties
	}
	return body["resourceTypes"].(map[string]any)
}

// requireRouted requires that the location holds exactly typeNames and that UCP routes requests for each of them.
func (h *registrationHost) requireRouted(typeNames ...string) {
	located := []string{}
	for name := range h.resourceTypes(concurrentLocationURL) {
		located = append(located, name)
	}
	require.ElementsMatch(h.t, typeNames, located)

	for _, name := range typeNames {
		h.server.MakeRequest(http.MethodGet, "/planes/radius/local/resourceGroups/test-group/providers/Radius.Messaging/"+name+"/test?api-version="+concurrentAPIVersion, nil).EqualsStatusCode(http.StatusOK)
	}
}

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

// Package cloudplugin tests UCP's generic cloud plane through its HTTP API, with a cloud provider plugin built on the
// SDK serving the test cloud of pkg/cloudprovider/sdk/testdata over the protocol.
package cloudplugin

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rpctest"
	"github.com/radius-project/radius/pkg/cloudprovider/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/testhost"
)

const (
	path  = "/planes/example/example/projects/p/regions/eu01/providers/Example.Things/Widget/main"
	owner = "deploy;/planes/radius/local/resourceGroups/rg;;"
)

// widgets is a fake of the test cloud's widget API that answers a static token.
type widgets struct {
	mu    sync.Mutex
	items map[string]map[string]any
	calls []string
}

func (f *widgets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method)
	name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	item, ok := f.items[name]
	write := func(status int, body any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	switch {
	case r.Header.Get("Authorization") != "Bearer fake-token":
		write(http.StatusUnauthorized, map[string]any{"message": "no token"})
	case r.Method == http.MethodPut:
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["name"], body["state"] = name, "READY"
		f.items[name] = body
		write(http.StatusOK, map[string]any{"widget": body})
	case !ok:
		write(http.StatusNotFound, map[string]any{"message": "no widget"})
	case r.Method == http.MethodGet:
		write(http.StatusOK, map[string]any{"widget": item})
	case r.Method == http.MethodPatch:
		patch := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&patch)
		for k, v := range patch {
			item[k] = v
		}
		write(http.StatusOK, map[string]any{"widget": item})
	case r.Method == http.MethodDelete:
		delete(f.items, name)
		write(http.StatusOK, map[string]any{})
	}
}

func Test_CloudPlugin_Lifecycle(t *testing.T) {
	previous := cloudresource.PollInterval
	cloudresource.PollInterval = 10 * time.Millisecond
	t.Cleanup(func() { cloudresource.PollInterval = previous })

	fake := &widgets{items: map[string]map[string]any{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	provider, err := sdk.New(sdk.Options{Files: os.DirFS("../../../cloudprovider/sdk/testdata"), Endpoint: server.URL, StaticToken: "fake-token"})
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = provider.Serve(listener) }()
	t.Cleanup(func() { _ = listener.Close() })

	host := testhost.Start(t, testhost.TestHostOptionFunc(func(o *ucp.Options) {
		keyPath := filepath.Join(t.TempDir(), "key")
		require.NoError(t, os.WriteFile(keyPath, bytes.Repeat([]byte{1}, cloudresource.MinFingerprintKeyLength), 0o600))
		o.Config.AWS.FingerprintKeyFile = keyPath
		o.Config.CloudProviders.Providers = []ucp.CloudProviderConfig{{Name: "example", Endpoint: listener.Addr().String()}}
		o.Config.Server.PathBase = "/apis/api.ucp.dev/v1alpha3"
	}))

	send := func(method, url string, body any) (int, http.Header, map[string]any) {
		content, _ := json.Marshal(body)
		if body == nil {
			content = nil
		}
		if strings.HasPrefix(url, "/") {
			url = host.BaseURL() + url
		}
		request, err := rpctest.NewHTTPRequestWithContent(t.Context(), method, url, content)
		require.NoError(t, err)
		request.Header.Set(sdkclients.AWSResourceOwnerHeader, owner)
		resp, err := host.Client().Do(request)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, resp.Header, out
	}
	wait := func(headers http.Header) string {
		state := ""
		require.Eventually(t, func() bool {
			_, _, body := send(http.MethodGet, headers.Get("Azure-AsyncOperation"), nil)
			state, _ = body["status"].(string)
			return v1.ProvisioningState(state).IsTerminal()
		}, 10*time.Second, 20*time.Millisecond)
		return state
	}

	// UCP connected to the plugin the config lists and serves its plane.
	widget := map[string]any{"properties": map[string]any{"name": "w1", "size": 3}}
	status, headers, _ := send(http.MethodPut, path, widget)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "Succeeded", wait(headers))
	require.Equal(t, float64(3), fake.items["w1"]["size"])

	status, _, body := send(http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "READY", body["properties"].(map[string]any)["state"])

	// The same template again only reads the cloud.
	calls := len(fake.calls)
	status, _, _ = send(http.MethodPut, path, widget)
	require.Equal(t, http.StatusOK, status)
	for _, method := range fake.calls[calls:] {
		require.Equal(t, http.MethodGet, method)
	}

	widget["properties"].(map[string]any)["size"] = 5
	status, headers, _ = send(http.MethodPut, path, widget)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, "Succeeded", wait(headers))
	require.Equal(t, float64(5), fake.items["w1"]["size"])

	status, headers, _ = send(http.MethodDelete, path, nil)
	require.Equal(t, http.StatusAccepted, status)
	require.Equal(t, "Succeeded", wait(headers))
	require.Empty(t, fake.items)

	// A credential of a kind the plugin doesn't accept is refused.
	status, _, _ = send(http.MethodPut, "/planes/example/example/providers/System.Cloud/credentials/default", map[string]any{"properties": map[string]any{"kind": "password"}})
	require.Equal(t, http.StatusBadRequest, status)

	// The plane shows what its plugin described.
	status, _, body = send(http.MethodGet, "/planes/example/example", nil)
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, []any{"projects", "regions"}, body["properties"].(map[string]any)["scopeSegments"])

	// A plane type no plugin serves is an invalid plane type.
	status, _, _ = send(http.MethodGet, "/planes/stackit/stackit/projects/p/regions/eu01/providers/STACKIT.ObjectStorage/Bucket/b", nil)
	require.Equal(t, http.StatusBadRequest, status)
}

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

package plugintest

import (
	"context"
	"net"
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/plugin/protocol"
	"github.com/radius-project/radius/pkg/plugin/server"
	"github.com/radius-project/radius/pkg/ucp/frontend/cloudplane"
)

// Test_Install_ManyTypes installs a plugin with every type of a large repo, such as one rad cloud init made from
// Compute Engine's and Vertex AI's specs, through UCP. It runs only when RADIUS_PLUGIN_SCALE_DIR names the repo.
func Test_Install_ManyTypes(t *testing.T) {
	dir := os.Getenv("RADIUS_PLUGIN_SCALE_DIR")
	if dir == "" {
		t.Skip("set RADIUS_PLUGIN_SCALE_DIR to a plugin's repo with many types")
	}
	ctx := context.Background()
	p, err := server.New(server.Options{Dir: dir, IncludeUntested: true})
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = p.Serve(listener) }()
	defer listener.Close()

	total := 0
	for _, typ := range p.Plugin().Types {
		described, err := p.GetType(ctx, &protocol.GetTypeRequest{Name: typ.TypeName})
		require.NoError(t, err)
		total += len(described.GetSchemaJson())
	}
	t.Logf("%d types, %d bytes of schemas", len(p.Plugin().Types), total)

	h, err := start(ctx, p.Plugin().Name, "token", fakePollInterval)
	require.NoError(t, err)
	defer h.stop()
	require.NoError(t, h.install(ctx, p.Plugin().Name, listener.Addr().String()))

	for _, typ := range p.Plugin().Types {
		resp, err := h.send(ctx, http.MethodGet, cloudplane.TypeID(p.Plugin().Name, typ.TypeName), nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.status, typ.TypeName)
	}
	// Installing the same image again changes nothing.
	require.NoError(t, h.install(ctx, p.Plugin().Name, listener.Addr().String()))
}

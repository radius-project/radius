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

package ucp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/stretchr/testify/require"
)

const spoofedEnvelope = "v=1;recordId=00000000-0000-0000-0000-00000000000a;operationId=00000000-0000-0000-0000-000000000001"

// forward sends a request with a spoofed envelope through the downstream
// transport and returns the envelope values the downstream received.
func forward(t *testing.T, config *Config) []string {
	t.Helper()
	received := make(chan []string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Values(execution.EnvelopeHeader)
	}))
	t.Cleanup(server.Close)

	transport, err := NewDownstreamTransport(config)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL+"/resource?api-version=2023-10-01-preview", nil)
	require.NoError(t, err)
	req.Header.Set(execution.EnvelopeHeader, spoofedEnvelope)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return <-received
}

func TestDownstreamTransportEnvelopeHeader(t *testing.T) {
	t.Parallel()
	off, err := LoadConfig([]byte("logging:\n  level: info\n"))
	require.NoError(t, err)
	require.Equal(t, []string{spoofedEnvelope}, forward(t, off), "off mode forwards headers unchanged")

	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		config, err := LoadConfig([]byte("logging:\n  level: info\n"))
		require.NoError(t, err)
		config.Authorization = authz.Options{
			Mode: mode, TLSProvider: authz.TLSProviderExternal,
			Namespace: "radius-test", TokenDirectory: t.TempDir(),
		}
		for _, receiver := range authenticatedDownstreams {
			require.NoError(t, os.Mkdir(filepath.Join(config.Authorization.TokenDirectory, receiver), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(config.Authorization.TokenDirectory, receiver, mtls.TokenFile), []byte("test-token"), 0o600))
		}
		require.Empty(t, forward(t, config), "%s strips an inbound envelope", mode)
	}
}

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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/ucp/proxy"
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

// Not parallel, like TestDownstreamTransportForwardsTrailerValues: see the comment there.
func TestDownstreamTransportEnvelopeHeader(t *testing.T) {
	off, err := LoadConfig([]byte("logging:\n  level: info\n"))
	require.NoError(t, err)
	require.Equal(t, []string{spoofedEnvelope}, forward(t, off), "off mode forwards headers unchanged")

	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		require.Empty(t, forward(t, authorizedConfig(t, mode)), "%s strips an inbound envelope", mode)
	}
}

// authorizedConfig returns a config in mode, with a token for every receiver the
// downstream transport authenticates as.
func authorizedConfig(t *testing.T, mode authz.Mode) *Config {
	t.Helper()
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
	return config
}

// forwardTrailer streams a request whose trailer value is set only once the body
// ends, as a client does, and returns the value the downstream received. The
// request carries the live trailer map on its context, which is what the proxy
// does before handing a request to this transport.
func forwardTrailer(t *testing.T, config *Config) string {
	t.Helper()
	received := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A trailer's values exist only after the body reaches EOF.
		_, _ = io.Copy(io.Discard, r.Body)
		received <- r.Trailer.Get("X-Safe")
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(server.Close)

	transport, err := NewDownstreamTransport(config)
	require.NoError(t, err)

	trailer := http.Header{"X-Safe": nil}
	pipeReader, pipeWriter := io.Pipe()
	ctx := proxy.WithLiveTrailer(t.Context(), trailer)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/resource?api-version=2023-10-01-preview", pipeReader)
	require.NoError(t, err)
	req.Trailer = trailer

	go func() {
		_, _ = pipeWriter.Write([]byte("body"))
		trailer.Set("X-Safe", "v1")
		_ = pipeWriter.Close()
	}()

	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.NoError(t, resp.Body.Close())
	return <-received
}

// TestDownstreamTransportForwardsTrailerValues covers the transport composition
// itself, in every authorization mode. Trailer restoration has to sit below
// execution.NewEnvelopeTransport, which calls Request.Clone and so deep-copies
// the announced trailer while its values are still empty; the mtls transports
// below it copy with WithContext and keep the live map.
//
// Not parallel: these requests go through http.DefaultTransport, and httptest.Server.Close closes
// that transport's idle connections. For a response with no body the transport pools the
// connection just before handing the response back, so another test's Close can drop a request
// that is still in flight.
func TestDownstreamTransportForwardsTrailerValues(t *testing.T) {
	off, err := LoadConfig([]byte("logging:\n  level: info\n"))
	require.NoError(t, err)
	require.Equal(t, "v1", forwardTrailer(t, off), "off mode forwards the trailer value")

	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		require.Equal(t, "v1", forwardTrailer(t, authorizedConfig(t, mode)),
			"%s forwards the trailer value through the envelope transport", mode)
	}
}

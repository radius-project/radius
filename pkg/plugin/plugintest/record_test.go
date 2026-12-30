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
	"crypto/tls"
	"fmt"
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
	"google.golang.org/grpc"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/protocol"
	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/plugin/server"
)

// seenCloud is a cloud on TLS that keeps the headers of each call it got.
type seenCloud struct {
	mu    sync.Mutex
	calls []*http.Request
	reply func(w http.ResponseWriter, r *http.Request)
}

func (c *seenCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.calls = append(c.calls, r.Clone(context.Background()))
	c.mu.Unlock()
	c.reply(w, r)
}

func (c *seenCloud) last() *http.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[len(c.calls)-1]
}

// startSeenCloud starts c, and returns a client that sends a call for any host to it, as the proxy's calls go to the
// cloud.
func startSeenCloud(t *testing.T, c *seenCloud) *http.Client {
	server := httptest.NewTLSServer(c)
	t.Cleanup(server.Close)
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // the test's own server
	return &http.Client{Transport: transport, Timeout: time.Minute}
}

// A live run's proxy must send a call as the plugin signed it, and add its token only to a call that has the fake one.
func Test_Recorder_ForwardsTheCallsOwnHeaders(t *testing.T) {
	cloud := &seenCloud{reply: func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/denied":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>InvalidAccessKeyId</Code><AWSAccessKeyId>AKIDSECRET1</AWSAccessKeyId></Error>")
		case "/bucket":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, "<Tagging><TagSet/></Tagging>")
		default:
			_, _ = io.WriteString(w, `{"ok": true}`)
		}
	}}
	logs := []string{}
	proxy := &recorder{
		token:   func(context.Context) (string, error) { return "real-token", nil },
		header:  auth.HeaderBearer,
		client:  startSeenCloud(t, cloud),
		logf:    func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
		secrets: []string{"AKIDSECRET1"},
	}
	proxyServer := httptest.NewServer(proxy)
	t.Cleanup(proxyServer.Close)
	send := func(method, path, body string, headers map[string]string) *http.Request {
		req, err := http.NewRequest(method, proxyServer.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set(rest.HostHeader, "bucket.s3.example.com")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return cloud.last()
	}

	signed := map[string]string{
		"Authorization":        "AWS4-HMAC-SHA256 Credential=AKIDSECRET1/20261230/fr-par/s3/aws4_request, SignedHeaders=content-md5;host;x-amz-content-sha256;x-amz-date, Signature=abc",
		"X-Amz-Date":           "20261230T120000Z",
		"X-Amz-Content-Sha256": "e3b0",
		"Content-MD5":          "1B2M2Y8AsgTpgAmY7PhCfg==",
		"Content-Type":         "application/xml",
	}
	got := send(http.MethodPut, "/bucket?tagging", "<Tagging><TagSet/></Tagging>", signed)
	for k, v := range signed {
		require.Equal(t, v, got.Header.Get(k), k)
	}
	require.Equal(t, "bucket.s3.example.com", got.Host)
	require.Empty(t, got.Header.Get(rest.HostHeader))

	got = send(http.MethodGet, "/v1/x", "", map[string]string{"Authorization": "Bearer " + fakeToken})
	require.Equal(t, "Bearer real-token", got.Header.Get("Authorization"))
	got = send(http.MethodGet, "/v1/x", "", nil)
	require.Equal(t, "Bearer real-token", got.Header.Get("Authorization"))

	calls := proxy.calls()
	require.Equal(t, "<Tagging><TagSet/></Tagging>", calls[0].Request.Text)
	require.Equal(t, "<Tagging><TagSet/></Tagging>", calls[0].Reply.Text)
	require.Equal(t, map[string]string{"Content-Type": "application/xml"}, calls[0].Reply.Headers)
	require.Equal(t, map[string]any{"ok": true}, calls[1].Reply.Body)

	send(http.MethodGet, "/denied", "", signed)
	require.Contains(t, logs[len(logs)-1], "403")
	for _, line := range logs {
		require.NotContains(t, line, "AKIDSECRET1")
	}
}

// A live run with a credential registers it, so the plugin signs in with it as an installed one does, and the proxy
// leaves the plugin's own header alone.
func Test_RunLive_PluginSignsInWithTheCredential(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cloud := &seenCloud{reply: func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"name": "w1", "version": "1"}`)
	}}
	proxy := &recorder{header: "X-Widget-Key", client: startSeenCloud(t, cloud)}
	proxyServer := httptest.NewServer(proxy)
	t.Cleanup(proxyServer.Close)

	dir := widgetFolder(t, "")
	withKey := widgetCloud + "credentials:\n  - {kind: widgetKey, auth: apiKey, apiKey: {header: X-Widget-Key, field: key}, fields: [key]}\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cloud.yaml"), []byte(withKey), 0o644))
	plugin, err := server.New(server.Options{Dir: dir, Endpoint: proxyServer.URL, IncludeUntested: true})
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	protocol.RegisterPluginServer(grpcServer, plugin)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	h, err := start(ctx, "widgets", fakeToken, fakePollInterval)
	require.NoError(t, err)
	t.Cleanup(h.stop)
	require.NoError(t, h.install(ctx, "widgets", listener.Addr().String()))
	require.NoError(t, h.register(ctx, "widgets", LiveCredential{Kind: "widgetKey", Data: map[string]string{"key": "real-key"}}))

	resp, err := h.send(ctx, http.MethodPost, "/planes/widgets/widgets/projects/p/providers/Widgets.Widgets/Widget/:get", map[string]any{"properties": map[string]any{"name": "w1"}})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.status, resp.raw)
	got := cloud.last()
	require.Equal(t, "real-key", got.Header.Get("X-Widget-Key"))
	require.Equal(t, "widgets.example.com", got.Host)
}

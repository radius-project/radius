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

package sdk_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/cloudprovider/adapter"
	"github.com/radius-project/radius/pkg/cloudprovider/conformance"
	"github.com/radius-project/radius/pkg/cloudprovider/protocol"
	"github.com/radius-project/radius/pkg/cloudprovider/sdk"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// widgetFake is a hand-written fake of the test cloud's widget API: a token endpoint that checks the JWT's signature,
// and widgets that show CREATING on their first read, then READY.
type widgetFake struct {
	mu      sync.Mutex
	key     *rsa.PublicKey
	widgets map[string]map[string]any
	reads   map[string]int
}

func (f *widgetFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	if r.URL.Path == "/token" {
		_ = r.ParseForm()
		_, err := jwt.Parse(r.Form.Get("assertion"), func(*jwt.Token) (any, error) { return f.key, nil })
		if err != nil {
			reply(http.StatusUnauthorized, map[string]any{"message": err.Error()})
			return
		}
		reply(http.StatusOK, map[string]any{"access_token": "issued", "expires_in": 3600})
		return
	}
	if r.Header.Get("Authorization") != "Bearer issued" {
		reply(http.StatusUnauthorized, map[string]any{"message": "no token"})
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// v1/projects/p/regions/r/widgets[/name]
	if len(parts) == 6 && r.Method == http.MethodGet {
		items := []any{}
		for _, widget := range f.widgets {
			items = append(items, widget)
		}
		reply(http.StatusOK, map[string]any{"widgets": items})
		return
	}
	if len(parts) != 7 {
		reply(http.StatusNotFound, map[string]any{"message": "no route"})
		return
	}
	name := parts[6]
	widget, exists := f.widgets[name]
	switch r.Method {
	case http.MethodPut:
		if exists {
			reply(http.StatusConflict, map[string]any{"message": "the widget exists"})
			return
		}
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if size, ok := body["size"].(float64); ok && size <= 0 {
			reply(http.StatusBadRequest, map[string]any{"message": "size must be positive"})
			return
		}
		body["name"] = name
		body["state"] = "CREATING"
		f.widgets[name] = body
		reply(http.StatusOK, map[string]any{"widget": body})
	case http.MethodGet:
		if !exists {
			reply(http.StatusNotFound, map[string]any{"message": "no widget"})
			return
		}
		f.reads[name]++
		if f.reads[name] > 1 {
			widget["state"] = "READY"
		}
		reply(http.StatusOK, map[string]any{"widget": widget})
	case http.MethodPatch:
		if !exists {
			reply(http.StatusNotFound, map[string]any{"message": "no widget"})
			return
		}
		patch := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&patch)
		for k, v := range patch {
			if v == nil {
				delete(widget, k)
			} else {
				widget[k] = v
			}
		}
		reply(http.StatusOK, map[string]any{"widget": widget})
	case http.MethodDelete:
		if !exists {
			reply(http.StatusNotFound, map[string]any{"message": "no widget"})
			return
		}
		delete(f.widgets, name)
		reply(http.StatusOK, map[string]any{})
	}
}

// TestConformanceOverProtocol runs the conformance suite through UCP's adapter, the protocol over a real gRPC
// connection, and the SDK's generic REST handler, against a fake that checks the jwtBearer token.
func TestConformanceOverProtocol(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	fake := &widgetFake{key: &key.PublicKey, widgets: map[string]map[string]any{}, reads: map[string]int{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	provider, err := sdk.New(sdk.Options{Files: os.DirFS("testdata"), Endpoint: server.URL})
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = provider.Serve(listener) }()
	t.Cleanup(func() { _ = listener.Close() })

	client, err := protocol.Dial(listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	plugin, err := adapter.Connect(t.Context(), client)
	require.NoError(t, err)
	require.Equal(t, []string{"serviceAccountKey"}, plugin.Describe.Plane.CredentialKinds)

	pemKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: must(x509.MarshalPKCS8PrivateKey(key))})
	keyDocument, _ := json.Marshal(map[string]string{
		"private_key": string(pemKey), "private_key_id": "k1", "client_email": "sa@example.com", "token_uri": server.URL + "/token",
	})
	plane, err := plugin.Plane(func(context.Context, cloudresource.Scope) (*protocol.Credential, error) {
		return &protocol.Credential{Kind: "serviceAccountKey", Data: map[string]string{"key": string(keyDocument)}}, nil
	}, nil)
	require.NoError(t, err)

	cases := []conformance.Case{{
		Type:        "Example.Things/Widget",
		Scope:       map[string]string{"projects": "p", "regions": "eu01"},
		Create:      map[string]any{"name": "w1", "size": 3, "labels": map[string]any{"team": "a"}},
		Update:      map[string]any{"name": "w1", "size": 5},
		WantUpdated: map[string]any{"name": "w1", "size": 5},
		Invalid:     map[string]any{"name": "w2", "size": 0},
	}}
	results := conformance.Run(t.Context(), plane, cases, conformance.Options{Poll: time.Millisecond, Timeout: 5 * time.Second})
	require.Len(t, results, 5)
	for _, result := range results {
		require.NoError(t, result.Err, result.Check)
	}
	require.Empty(t, fake.widgets)
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

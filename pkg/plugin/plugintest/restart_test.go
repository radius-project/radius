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
	"google.golang.org/grpc"

	"github.com/radius-project/radius/pkg/plugin/protocol"
	"github.com/radius-project/radius/pkg/plugin/server"
)

// A Discovery document for a made-up widget API whose writes return a google.longrunning.Operation.
const widgetSpec = `{
  "discoveryVersion": "v1", "title": "Widgets API", "rootUrl": "https://widgets.example.com/", "servicePath": "",
  "resources": {"projects": {"resources": {"widgets": {"methods": {
    "get":    {"httpMethod": "GET",    "path": "v1/projects/{project}/widgets/{widget}", "parameters": {"project": {"location": "path"}, "widget": {"location": "path"}}, "response": {"$ref": "Widget"}},
    "create": {"httpMethod": "POST",   "path": "v1/projects/{project}/widgets", "parameters": {"project": {"location": "path"}, "widgetId": {"location": "query"}}, "request": {"$ref": "Widget"}, "response": {"$ref": "Operation"}},
    "patch":  {"httpMethod": "PATCH",  "path": "v1/projects/{project}/widgets/{widget}", "parameters": {"project": {"location": "path"}, "widget": {"location": "path"}}, "request": {"$ref": "Widget"}, "response": {"$ref": "Operation"}},
    "delete": {"httpMethod": "DELETE", "path": "v1/projects/{project}/widgets/{widget}", "parameters": {"project": {"location": "path"}, "widget": {"location": "path"}}, "response": {"$ref": "Operation"}}
  }}}}},
  "schemas": {
    "Widget": {"id": "Widget", "type": "object", "properties": {"name": {"type": "string"}, "version": {"type": "string"}, "size": {"type": "integer"}}},
    "Operation": {"id": "Operation", "type": "object", "properties": {"name": {"type": "string"}, "done": {"type": "boolean"}, "error": {"type": "object"}, "response": {"type": "object"}}}
  }
}`

const widgetCloud = `name: widgets
displayName: Widgets
namespace: Widgets
scope: [projects]
specs:
  - file: spec/widgets.json
types:
  - {type: Widgets.Widgets/Widget, spec: spec/widgets.json, resource: projects.widgets}
`

// The version goes in a write of its own, as Cloud SQL's maintenance version does.
const widgetFixes = `api:
  update:
    alone: [version]
`

// widgetCloudAPI is a fake widget API whose operations finish only when the test says. A write with a requestId it
// already took gets the same operation back, as Compute's do.
type widgetCloudAPI struct {
	mu       sync.Mutex
	widget   map[string]any
	done     map[string]bool
	calls    []string
	nextOp   int
	pending  map[string]map[string]any
	requests map[string]string

	// slowPatch, when set, is the PATCH whose reply waits slowFor after the call arrived, counting from 1.
	slowPatch int
	slowFor   time.Duration
}

func (f *widgetCloudAPI) finish(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.done[op] = true
	if change := f.pending[op]; change != nil {
		if f.widget == nil {
			f.widget = map[string]any{}
		}
		for k, v := range change {
			f.widget[k] = v
		}
		delete(f.pending, op)
	}
}

func (f *widgetCloudAPI) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.countLocked(prefix)
}

func (f *widgetCloudAPI) countLocked(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *widgetCloudAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, _ := io.ReadAll(r.Body)
	body := map[string]any{}
	_ = json.Unmarshal(data, &body)
	call := r.Method + " " + r.URL.Path + " " + string(data)
	if id := r.URL.Query().Get("requestId"); id != "" {
		call += " requestId=" + id
	}
	f.calls = append(f.calls, call)
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	operation := func(change map[string]any) {
		id := r.URL.Query().Get("requestId")
		if op, ok := f.requests[id]; ok && id != "" {
			reply(http.StatusOK, map[string]any{"name": op, "done": f.done[op]})
			return
		}
		f.nextOp++
		op := "projects/p/operations/op" + string(rune('0'+f.nextOp))
		f.pending[op] = change
		if id != "" {
			f.requests[id] = op
		}
		reply(http.StatusOK, map[string]any{"name": op, "done": false})
	}
	switch {
	case strings.Contains(r.URL.Path, "/operations/"):
		op := strings.TrimPrefix(r.URL.Path, "/v1/")
		reply(http.StatusOK, map[string]any{"name": op, "done": f.done[op]})
	case r.Method == http.MethodGet && f.widget == nil:
		reply(http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "not found"}})
	case r.Method == http.MethodGet:
		reply(http.StatusOK, f.widget)
	case r.Method == http.MethodPost:
		body["name"] = r.URL.Query().Get("widgetId")
		operation(body)
	case r.Method == http.MethodPatch:
		if f.slowPatch != 0 && f.countLocked("PATCH ") == f.slowPatch {
			// The call arrived, and the reply is late, so a plugin stopped now never hands UCP the next step.
			f.mu.Unlock()
			time.Sleep(f.slowFor)
			f.mu.Lock()
		}
		operation(body)
	default:
		reply(http.StatusBadRequest, map[string]any{"error": map[string]any{"code": 400, "message": "unexpected"}})
	}
}

// pluginProcess serves a plugin at a fixed address, and can stop and start again there, as a pod does when it
// restarts.
type pluginProcess struct {
	t       *testing.T
	dir     string
	cloud   string
	address string
	server  *grpc.Server
}

func (p *pluginProcess) start() {
	plugin, err := server.New(server.Options{Dir: p.dir, Endpoint: p.cloud, IncludeUntested: true})
	require.NoError(p.t, err)
	var listener net.Listener
	require.Eventually(p.t, func() bool {
		listener, err = net.Listen("tcp", p.address)
		return err == nil
	}, 5*time.Second, 50*time.Millisecond)
	p.address = listener.Addr().String()
	p.server = grpc.NewServer()
	protocol.RegisterPluginServer(p.server, plugin)
	go func() { _ = p.server.Serve(listener) }()
}

func (p *pluginProcess) stop() { p.server.Stop() }

// widgetFolder writes the repo of a plugin for the widget cloud with fixes, and returns its path.
func widgetFolder(t *testing.T, fixes string) string {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "spec"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "fixes"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "spec", "widgets.json"), []byte(widgetSpec), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cloud.yaml"), []byte(widgetCloud), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixes", "widgets-widgets-widget.yaml"), []byte(fixes), 0o644))
	return dir
}

// startWidgets starts the widget cloud, a plugin for it with fixes, and UCP, and installs the plugin.
func startWidgets(ctx context.Context, t *testing.T, fixes string) (*widgetCloudAPI, *pluginProcess, *host) {
	dir := widgetFolder(t, fixes)
	cloud := &widgetCloudAPI{done: map[string]bool{}, pending: map[string]map[string]any{}, requests: map[string]string{}}
	cloudServer := httptest.NewServer(cloud)
	t.Cleanup(cloudServer.Close)
	t.Cleanup(func() {
		if t.Failed() {
			cloud.mu.Lock()
			defer cloud.mu.Unlock()
			for _, c := range cloud.calls {
				t.Logf("the cloud got %s", c)
			}
		}
	})

	plugin := &pluginProcess{t: t, dir: dir, cloud: cloudServer.URL, address: "127.0.0.1:0"}
	plugin.start()
	t.Cleanup(func() { plugin.stop() })

	h, err := start(ctx, "widgets", "token", fakePollInterval)
	require.NoError(t, err)
	t.Cleanup(h.stop)
	require.NoError(t, h.install(ctx, "widgets", plugin.address))
	return cloud, plugin, h
}

// Test_PluginRestartsBetweenSteps stops the plugin while operations are in progress, and starts it again. UCP saved
// each step, so the create and the two-write update finish, and the cloud gets each write once.
func Test_PluginRestartsBetweenSteps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cloud, plugin, h := startWidgets(ctx, t, widgetFixes)
	id := "/planes/widgets/widgets/projects/p/providers/Widgets.Widgets/Widget/w"

	// Create: the plugin stops while the create's operation runs, and starts again after it finished.
	resp, err := h.send(ctx, http.MethodPut, id, map[string]any{"properties": map[string]any{"name": "w1", "version": "1", "size": 1}})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	plugin.stop()
	cloud.finish("projects/p/operations/op1")
	time.Sleep(500 * time.Millisecond)
	plugin.start()
	require.NoError(t, h.finish(ctx, resp))
	require.Equal(t, 1, cloud.count("POST "), "the create is sent once")

	// Update: a new version and size. The version goes first; the plugin stops while its operation runs. When it
	// starts again, UCP's saved step polls that operation, then the size goes in a second write.
	resp, err = h.send(ctx, http.MethodPut, id, map[string]any{"properties": map[string]any{"name": "w1", "version": "2", "size": 5}})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.status, resp.raw)
	plugin.stop()
	cloud.finish("projects/p/operations/op2")
	time.Sleep(500 * time.Millisecond)
	plugin.start()
	// UCP polls the second write's operation only after it saved that step, so the plugin stops after the save. A plugin
	// that stops between the write and the save is Test_PluginStopsBeforeUCPSavesAStep.
	require.Eventually(t, func() bool { return cloud.count("GET /v1/projects/p/operations/op3") > 0 }, 30*time.Second, 50*time.Millisecond)
	plugin.stop()
	cloud.finish("projects/p/operations/op3")
	time.Sleep(500 * time.Millisecond)
	plugin.start()
	require.NoError(t, h.finish(ctx, resp))

	patches := []string{}
	for _, c := range cloud.calls {
		if strings.HasPrefix(c, "PATCH ") {
			patches = append(patches, c)
		}
	}
	require.Len(t, patches, 2, "each write is sent once")
	require.Contains(t, patches[0], `"version":"2"`)
	require.NotContains(t, patches[0], `"size"`)
	require.Contains(t, patches[1], `"size":5`)
	require.NotContains(t, patches[1], `"version"`)
	require.Equal(t, map[string]any{"name": "w1", "version": "2", "size": float64(5)}, cloud.widget)

	// A plugin that is down fails its cloud's deploys, with a message that says so.
	plugin.stop()
	resp, err = h.send(ctx, http.MethodPut, id, map[string]any{"properties": map[string]any{"name": "w1", "version": "2", "size": 6}})
	require.NoError(t, err)
	require.GreaterOrEqual(t, resp.status, 400)
	require.Contains(t, resp.raw, "the Widgets plugin isn't reachable")
	plugin.start()
}

// Test_PluginStopsBeforeUCPSavesAStep stops the plugin after the cloud got an update's second write and before the
// plugin handed UCP the step that polls it. UCP doesn't know whether the write happened, so it sends it again, with
// the same request ID, and a cloud that takes request IDs applies it once.
func Test_PluginStopsBeforeUCPSavesAStep(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cloud, plugin, h := startWidgets(ctx, t, widgetFixes+"  requestIdParam: requestId\n")
	id := "/planes/widgets/widgets/projects/p/providers/Widgets.Widgets/Widget/w"

	resp, err := h.send(ctx, http.MethodPut, id, map[string]any{"properties": map[string]any{"name": "w1", "version": "1", "size": 1}})
	require.NoError(t, err)
	cloud.finish("projects/p/operations/op1")
	require.NoError(t, h.finish(ctx, resp))

	cloud.mu.Lock()
	cloud.slowPatch, cloud.slowFor = 2, time.Second
	cloud.mu.Unlock()
	resp, err = h.send(ctx, http.MethodPut, id, map[string]any{"properties": map[string]any{"name": "w1", "version": "2", "size": 5}})
	require.NoError(t, err)
	cloud.finish("projects/p/operations/op2")
	require.Eventually(t, func() bool { return cloud.count("PATCH ") == 2 }, 30*time.Second, 10*time.Millisecond)
	plugin.stop()
	require.Eventually(t, func() bool {
		cloud.mu.Lock()
		defer cloud.mu.Unlock()
		return cloud.nextOp == 3
	}, 10*time.Second, 10*time.Millisecond, "the cloud made the write's operation after the plugin stopped")
	cloud.finish("projects/p/operations/op3")
	plugin.start()
	require.NoError(t, h.finish(ctx, resp))

	sizes := []string{}
	for _, c := range cloud.calls {
		if strings.HasPrefix(c, "PATCH ") && strings.Contains(c, `"size":5`) {
			sizes = append(sizes, c)
		}
	}
	require.Len(t, sizes, 2, "UCP sends the write again: it can't know the cloud got it")
	_, key, _ := strings.Cut(sizes[0], " requestId=")
	require.NotEmpty(t, key)
	require.True(t, strings.HasSuffix(sizes[1], " requestId="+key), "with the same request ID, so the cloud applies it once")
	require.Equal(t, 3, cloud.nextOp, "the cloud made no operation for the write sent again")
	require.Equal(t, map[string]any{"name": "w1", "version": "2", "size": float64(5)}, cloud.widget)
}

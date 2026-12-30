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

// Package plugintest runs a plugin's tests: it runs the plugin with its cloud's calls sent to the replay fake,
// installs it in a UCP that runs in process with its real engine and worker, and deploys and deletes through UCP's
// API, so every call crosses the plugin protocol as it does in a cluster. The fake answers each call with the test's
// example replies, and a call the test doesn't expect fails the test.
package plugintest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/replay"
	"github.com/radius-project/radius/pkg/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
	"github.com/radius-project/radius/pkg/ucp/config"
	"github.com/radius-project/radius/pkg/ucp/frontend/cloudplane"
	"github.com/radius-project/radius/pkg/ucp/server"
)

const (
	apiVersion = "2023-10-01-preview"
	owner      = "deploy;/planes/radius/local/resourceGroups/test;;"
	fakeToken  = "fake-token"

	// fakePollInterval is how often Radius polls the fake, which answers at once.
	fakePollInterval = 20 * time.Millisecond
)

// Result is the result of one step of one test.
type Result struct {
	Type  string
	Test  string
	Step  string
	Error error
}

// Report is the result of a run.
type Report struct {
	Results []Result

	// Untested are the types with no test. rad cloud install leaves them out.
	Untested []string

	// Review are things a person should check that the tests and rules don't show, such as a field that looks like a
	// secret and has no write-only rule.
	Review []string
}

// Failed returns how many steps failed.
func (r *Report) Failed() int {
	n := 0
	for _, result := range r.Results {
		if result.Error != nil {
			n++
		}
	}
	return n
}

// Options configure a run.
type Options struct {
	// Timeout is how long a step may take. Default one minute.
	Timeout time.Duration
}

// Run runs the folder's tests.
func Run(ctx context.Context, folder *folder.Folder, options Options) (*Report, error) {
	if options.Timeout == 0 {
		options.Timeout = time.Minute
	}
	def, err := folder.Build()
	if err != nil {
		return nil, err
	}
	tests, err := folder.Tests()
	if err != nil {
		return nil, err
	}
	tested, untested := def.WithoutUntested(tests)
	report := &Report{Untested: untested}
	if report.Review, err = review(tested, tests); err != nil {
		return nil, err
	}
	if len(tested.Types) == 0 {
		return report, nil
	}

	files := []testFile{}
	for _, t := range tested.Types {
		for _, path := range tests[strings.ToLower(t.TypeName)] {
			files = append(files, testFile{typeName: t.TypeName, path: path})
		}
	}
	// Starting a shard takes a few seconds, so a few tests share one.
	shards := make([]*shard, min(maxShards, 1+len(files)/testsPerShard))
	for i := range shards {
		mine := []testFile{}
		for k := i; k < len(files); k += len(shards) {
			mine = append(mine, files[k])
		}
		if shards[i], err = startShard(ctx, folder, def, mine); err != nil {
			return nil, err
		}
		defer shards[i].stop()
	}
	// Results are in the order of files, whichever shard finishes first.
	results := make([][]Result, len(files))
	var wg sync.WaitGroup
	for i, s := range shards {
		wg.Go(func() {
			for k, file := range s.files {
				results[i+k*len(shards)] = s.run(ctx, def, file, options)
			}
		})
	}
	wg.Wait()
	for _, r := range results {
		report.Results = append(report.Results, r...)
	}
	return report, nil
}

const (
	// maxShards is how many tests run at once. Each shard is a plugin and a UCP of its own.
	maxShards = 6

	testsPerShard = 10
)

type testFile struct{ typeName, path string }

// shard runs some of the tests, one after another, with a fake, a plugin with only their types, and a UCP of its own.
type shard struct {
	files []testFile
	fake  *swappable
	host  *host
	stops []func()
}

func startShard(ctx context.Context, f *folder.Folder, def *folder.Plugin, files []testFile) (*shard, error) {
	s := &shard{files: files, fake: &swappable{}}
	types := []string{}
	for _, file := range files {
		types = append(types, file.typeName)
	}
	if err := s.start(ctx, f, def, types); err != nil {
		s.stop()
		return nil, err
	}
	return s, nil
}

func (s *shard) start(ctx context.Context, f *folder.Folder, def *folder.Plugin, types []string) error {
	fakeURL, stopFake, err := serve(s.fake)
	if err != nil {
		return err
	}
	s.stops = append(s.stops, stopFake)
	dir, err := only(f, types)
	if err != nil {
		return err
	}
	s.stops = append(s.stops, func() { _ = os.RemoveAll(dir) })
	endpoint, stopPlugin, err := startLivePlugin(ctx, f.Dir, def.Name, dir, fakeURL)
	if err != nil {
		return err
	}
	s.stops = append(s.stops, stopPlugin)
	if s.host, err = start(ctx, def.Name, fakeToken, fakePollInterval); err != nil {
		return err
	}
	s.stops = append(s.stops, s.host.stop)
	if err := s.host.install(ctx, def.Name, endpoint); err != nil {
		return fmt.Errorf("UCP refused the plugin: %w", err)
	}
	return nil
}

func (s *shard) stop() {
	for i := len(s.stops) - 1; i >= 0; i-- {
		s.stops[i]()
	}
}

func (s *shard) run(ctx context.Context, def *folder.Plugin, file testFile, options Options) []Result {
	scenario, err := replay.Load(file.path)
	if err != nil {
		return []Result{{Type: file.typeName, Test: filepath.Base(file.path), Step: "read", Error: err}}
	}
	return s.host.run(ctx, def, scenario, s.fake, options)
}

// run runs one test's steps, and stops at the first that fails.
func (h *host) run(ctx context.Context, def *folder.Plugin, s *replay.Scenario, fake *swappable, options Options) []Result {
	f := replay.New(s)
	vars := s.RunVars()
	f.Bind(s, vars)
	fake.set(f)
	id := "/planes/" + def.Name + "/" + def.Name
	for _, segment := range def.Scope {
		value := s.Scope[segment]
		if value == "" {
			return []Result{{Type: s.Type, Test: filepath.Base(s.File), Step: "scope", Error: fmt.Errorf("the test sets no scope value for %s", segment)}}
		}
		id += "/" + segment + "/" + value
	}
	id += "/providers/" + s.Type + "/" + s.Alias

	results := []Result{}
	last := map[string]any{}
	for i, step := range s.Steps {
		name := fmt.Sprintf("step %d: deploy", i+1)
		if step.Delete {
			name = fmt.Sprintf("step %d: delete", i+1)
		}
		f.Step(s, i)
		stepCtx, cancel := context.WithTimeout(ctx, options.Timeout)
		var err error
		if step.Delete {
			err = h.delete(stepCtx, id)
		} else {
			err = h.deploy(stepCtx, id, replay.Substitute(step.Deploy, vars).(map[string]any))
		}
		cancel()
		problems := []string{}
		switch {
		case step.Fails != "" && err == nil:
			problems = append(problems, fmt.Sprintf("the step succeeded, but the test expects it to fail with %q", step.Fails))
		case step.Fails != "" && !strings.Contains(err.Error(), step.Fails):
			problems = append(problems, fmt.Sprintf("the step failed with %q, which doesn't contain %q", err.Error(), step.Fails))
		case step.Fails == "" && err != nil:
			problems = append(problems, err.Error())
		}
		if !step.Delete {
			properties := replay.Substitute(step.Deploy, vars).(map[string]any)
			if err == nil && step.Fails == "" {
				problems = append(problems, h.kept(ctx, id, last, properties, step.Keeps)...)
			}
			last = properties
		}
		problems = append(problems, f.Failures()...)
		if unused := f.Unused(s, i); len(unused) > 0 {
			problems = append(problems, "Radius didn't make the calls "+strings.Join(unused, ", "))
		}
		if len(problems) == 0 && step.Want != nil {
			if err := h.want(ctx, id, replay.Substitute(step.Want, vars).(map[string]any)); err != nil {
				problems = append(problems, err.Error())
			}
		}
		result := Result{Type: s.Type, Test: filepath.Base(s.File), Step: name}
		if len(problems) > 0 {
			result.Error = fmt.Errorf("%s", strings.Join(problems, "; "))
		}
		results = append(results, result)
		if result.Error != nil {
			break
		}
	}
	return results
}

// swappable serves the fake of the test that runs now.
type swappable struct {
	mu   sync.Mutex
	fake *replay.Fake
}

func (s *swappable) set(f *replay.Fake) {
	s.mu.Lock()
	s.fake = f
	s.mu.Unlock()
}

func (s *swappable) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	f := s.fake
	s.mu.Unlock()
	if f == nil {
		http.Error(w, "no test is running", http.StatusServiceUnavailable)
		return
	}
	f.ServeHTTP(w, r)
}

func serve(handler http.Handler) (string, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	return "http://" + listener.Addr().String(), func() { _ = srv.Close() }, nil
}

// host is a UCP running in process.
type host struct {
	baseURL string
	client  *http.Client
	stop    func()
}

// start runs UCP in process with in-memory stores, polling the cloud every pollInterval. It sends the plugin the static token for cloud.
func start(ctx context.Context, cloud string, staticToken string, pollInterval time.Duration) (*host, error) {
	cloudresource.PollInterval = pollInterval
	dir, err := os.MkdirTemp("", "rad-cloud-test-*")
	if err != nil {
		return nil, err
	}
	keyFile := filepath.Join(dir, "fingerprint-key")
	if err := os.WriteFile(keyFile, bytes.Repeat([]byte{7}, cloudresource.MinFingerprintKeyLength), 0o600); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	baseURL := fmt.Sprintf("http://localhost:%d", port)

	cfg := &ucp.Config{
		Database:    databaseprovider.Options{Provider: databaseprovider.TypeInMemory},
		Environment: hostoptions.EnvironmentOptions{Name: "test", RoleLocation: v1.LocationGlobal},
		// In-memory queues with the same name are one queue, and each UCP needs its own.
		Queue:   queueprovider.QueueProviderOptions{Provider: queueprovider.TypeInmemory, Name: filepath.Base(dir)},
		Secrets: secretprovider.SecretProviderOptions{Provider: secretprovider.TypeInMemorySecret},
		Server:  hostoptions.ServerOptions{Host: "localhost", Port: port},
		UCP:     config.UCPOptions{Kind: config.UCPConnectionKindDirect, Direct: &config.UCPDirectConnectionOptions{Endpoint: baseURL}},
		Plugins: ucp.PluginsConfig{StaticTokens: map[string]string{cloud: staticToken}},
	}
	cfg.AWS.FingerprintKeyFile = keyFile
	cfg.SHA256Migration.Disabled = true
	options, err := ucp.NewOptions(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if options.UCP, err = sdk.NewDirectConnection(baseURL); err != nil {
		return nil, err
	}
	srv, err := server.NewServer(ctx, options)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	errs, messages := srv.RunAsync(runCtx)
	go func() {
		for range messages {
		}
	}()
	h := &host{baseURL: baseURL, client: &http.Client{Timeout: 5 * time.Minute}, stop: func() {
		cancel()
		<-errs
		_ = os.RemoveAll(dir)
	}}
	for deadline := time.Now().Add(20 * time.Second); ; {
		conn, err := net.Dial("tcp", fmt.Sprintf("localhost:%d", port))
		if err == nil {
			_ = conn.Close()
			return h, nil
		}
		if time.Now().After(deadline) {
			h.stop()
			return nil, fmt.Errorf("UCP didn't start: %w", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type response struct {
	status  int
	headers http.Header
	body    map[string]any
	raw     string
}

func (h *host) send(ctx context.Context, method, path string, body any) (response, error) {
	var content io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return response{}, err
		}
		content = bytes.NewReader(data)
	}
	url := path
	if strings.HasPrefix(path, "/") {
		url = h.baseURL + path
		if !strings.Contains(url, "api-version=") {
			url += "?api-version=" + apiVersion
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, content)
	if err != nil {
		return response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(sdkclients.AWSResourceOwnerHeader, owner)
	resp, err := h.client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := response{status: resp.StatusCode, headers: resp.Header, raw: strings.TrimSpace(string(raw)), body: map[string]any{}}
	_ = json.Unmarshal(raw, &out.body)
	return out, nil
}

func (h *host) install(ctx context.Context, name string, endpoint string) error {
	resp, err := h.send(ctx, http.MethodPut, cloudplane.PluginID(name), cloudplane.PluginResource{Properties: cloudplane.PluginProperties{Image: "local", Endpoint: endpoint}})
	if err != nil {
		return err
	}
	if resp.status >= 300 {
		return fmt.Errorf("%d %s", resp.status, resp.raw)
	}
	return nil
}

// register registers credential for the cloud's plane, as rad credential register cloud does.
func (h *host) register(ctx context.Context, cloud string, credential LiveCredential) error {
	path := "/planes/" + cloud + "/" + cloud + "/providers/System.Cloud/credentials/default"
	resp, err := h.send(ctx, http.MethodPut, path, map[string]any{"properties": map[string]any{"kind": credential.Kind, "data": credential.Data}})
	if err != nil {
		return err
	}
	if resp.status >= 300 {
		return fmt.Errorf("%d %s", resp.status, resp.raw)
	}
	return nil
}

func (h *host) deploy(ctx context.Context, id string, properties map[string]any) error {
	resp, err := h.send(ctx, http.MethodPut, id, map[string]any{"properties": properties})
	if err != nil {
		return err
	}
	return h.finish(ctx, resp)
}

func (h *host) delete(ctx context.Context, id string) error {
	resp, err := h.send(ctx, http.MethodDelete, id, nil)
	if err != nil {
		return err
	}
	return h.finish(ctx, resp)
}

// finish waits for an accepted operation, as the Deployment Engine does, and returns its error.
func (h *host) finish(ctx context.Context, resp response) error {
	switch resp.status {
	case http.StatusOK, http.StatusNoContent:
		return nil
	case http.StatusCreated, http.StatusAccepted:
	default:
		return fmt.Errorf("UCP answered %d: %s", resp.status, message(resp))
	}
	statusURL := resp.headers.Get("Azure-AsyncOperation")
	if statusURL == "" {
		return nil
	}
	for {
		status, err := h.send(ctx, http.MethodGet, statusURL, nil)
		if err != nil {
			return err
		}
		state, _ := status.body["status"].(string)
		switch v1.ProvisioningState(state) {
		case v1.ProvisioningStateSucceeded:
			return nil
		case v1.ProvisioningStateFailed, v1.ProvisioningStateCanceled:
			return fmt.Errorf("the operation %s: %s", strings.ToLower(state), message(status))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the operation didn't finish: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (h *host) want(ctx context.Context, id string, want map[string]any) error {
	resp, err := h.send(ctx, http.MethodGet, id, nil)
	if err != nil {
		return err
	}
	if resp.status != http.StatusOK {
		return fmt.Errorf("reading the resource after the step: %d %s", resp.status, message(resp))
	}
	got, _ := resp.body["properties"].(map[string]any)
	return subset("", want, got)
}

// kept returns a problem for each value the last deploy set and this one doesn't that the cloud still has, except those
// at allowed. An API that ignores the change leaves the next deploy with nothing to do, so nothing else shows it.
func (h *host) kept(ctx context.Context, id string, last map[string]any, properties map[string]any, allowed []string) []string {
	if len(propertypatch.RemovedPaths(last, properties)) == 0 && len(propertypatch.RemovedEmpty(last, properties)) == 0 {
		return nil
	}
	resp, err := h.send(ctx, http.MethodGet, id, nil)
	if err != nil {
		return []string{err.Error()}
	}
	shown, _ := resp.body["properties"].(map[string]any)
	return stillThere(last, properties, shown, allowed)
}

func stillThere(last map[string]any, properties map[string]any, shown map[string]any, allowed []string) []string {
	before, now := propertypatch.FlattenProperties(last), propertypatch.FlattenProperties(shown)
	out := []string{}
	nowEmpty := propertypatch.RemovedEmpty(shown, nil)
	for _, path := range propertypatch.RemovedEmpty(last, properties) {
		// An object with values in it is the cloud's own default.
		if dotted := strings.ReplaceAll(path, "/", "."); slices.Contains(nowEmpty, path) && !slices.Contains(allowed, dotted) {
			out = append(out, fmt.Sprintf("the template dropped %s, but the cloud still has it", dotted))
		}
	}
	for _, path := range propertypatch.RemovedPaths(last, properties) {
		dotted := strings.ReplaceAll(path, "/", ".")
		// The cloud may have added fields to the items of a list.
		if value, still := now[path]; still && subset("", before[path], value) == nil && !slices.Contains(allowed, dotted) {
			out = append(out, fmt.Sprintf("the template dropped %s, but the cloud still has %v. If the cloud has no way to clear it, or that is its default, list it in the step's keeps", dotted, value))
		}
	}
	return out
}

func message(resp response) string {
	if e, ok := resp.body["error"].(map[string]any); ok {
		if m, ok := e["message"].(string); ok {
			return m
		}
	}
	return resp.raw
}

func subset(path string, want any, got any) error {
	switch w := want.(type) {
	case map[string]any:
		g, _ := got.(map[string]any)
		for k, v := range w {
			if err := subset(path+"/"+k, v, g[k]); err != nil {
				return err
			}
		}
		return nil
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return fmt.Errorf("%s: want %v, got %v", path, want, got)
		}
		for i := range w {
			if err := subset(fmt.Sprintf("%s/%d", path, i), w[i], g[i]); err != nil {
				return err
			}
		}
		return nil
	}
	if fmt.Sprint(want) != fmt.Sprint(got) {
		return fmt.Errorf("the resource's %s is %v, and the test wants %v", strings.TrimPrefix(path, "/"), got, want)
	}
	return nil
}

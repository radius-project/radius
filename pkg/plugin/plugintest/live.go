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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/build"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/replay"
	"github.com/radius-project/radius/pkg/plugin/server"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// LiveOptions configure a run against the real cloud.
type LiveOptions struct {
	// Token returns the token each call to the cloud carries. Only the proxy has it: the plugin gets a fake one.
	Token func(ctx context.Context) (string, error)

	// Credential, when set, is registered in the run's UCP, so the plugin signs in with it as an installed one does,
	// and gets the fields its kind sends, such as the keys Go code signs requests with. The proxy then adds no token.
	Credential *LiveCredential

	// Scope are the scope's values by segment, such as projects: my-project.
	Scope map[string]string

	// Timeout is how long a step may take. Default 30 minutes.
	Timeout time.Duration

	// Hide are values the recorded examples must not hold, and what they show instead, such as a project number.
	Hide map[string]string

	// DropReplies drops the reply of the first write of each test after the cloud answered it, as a lost connection
	// does, so the run shows whether Radius finds what the create made.
	DropReplies bool

	// Pause is how long to wait between steps, for an API whose reads show an old value for some time after a write.
	Pause time.Duration

	// Save writes the recorded calls to the test's file.
	Save bool

	// AllowPermanent runs a test that makes something that can't be undone (see rest.Schema.Permanent).
	AllowPermanent bool

	// Logf logs each call to the cloud.
	Logf func(format string, args ...any)
}

// LiveCredential is a credential of one of the cloud's kinds, with its fields.
type LiveCredential struct {
	Kind string
	Data map[string]string
}

// RunLive runs a test's steps against the real cloud: the plugin calls it through a proxy that records each call. It
// deploys the test's setup first, and whatever happens deletes everything it made. A deploy that repeats the last one
// must change nothing, and after a delete the cloud must not have the resource.
func RunLive(ctx context.Context, f *folder.Folder, file string, options LiveOptions) ([]Result, error) {
	if options.Timeout == 0 {
		options.Timeout = 30 * time.Minute
	}
	s, err := replay.LoadSteps(file)
	if err != nil {
		return nil, err
	}
	if s.FakeOnly != "" {
		return nil, fmt.Errorf("%s runs only against the fake: %s", file, s.FakeOnly)
	}
	types := []string{s.Type}
	for _, setup := range s.Setup {
		types = append(types, setup.Type)
	}
	dir, err := only(f, types)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	repo, err := folder.Load(dir)
	if err != nil {
		return nil, err
	}
	plugin, err := repo.Build()
	if err != nil {
		return nil, err
	}
	for _, name := range types {
		if why := plugin.Type(name).PermanentReason(); why != "" && !options.AllowPermanent {
			return nil, fmt.Errorf("%s makes a %s, which can't be undone: %s Pass --allow-permanent to run it anyway", file, name, why)
		}
	}

	proxy := &recorder{token: options.Token, header: liveHeader(f), client: &http.Client{Timeout: 2 * time.Minute}, logf: options.Logf}
	if options.Credential != nil {
		proxy.token = nil
		options.Hide = maps.Clone(options.Hide)
		if options.Hide == nil {
			options.Hide = map[string]string{}
		}
		for _, value := range options.Credential.Data {
			if value == "" {
				continue
			}
			proxy.secrets = append(proxy.secrets, value)
			// The tests' plugin gets the fake token for each field it is sent, so a saved call matches it there.
			options.Hide[value] = fakeToken
		}
	}
	proxyURL, stopProxy, err := serve(proxy)
	if err != nil {
		return nil, err
	}
	defer stopProxy()
	endpoint, stopPlugin, err := startLivePlugin(ctx, f.Dir, f.Cloud.Name, dir, proxyURL)
	if err != nil {
		return nil, err
	}
	defer stopPlugin()
	h, err := start(ctx, f.Cloud.Name, fakeToken, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer h.stop()
	if err := h.install(ctx, f.Cloud.Name, endpoint); err != nil {
		return nil, fmt.Errorf("UCP refused the plugin: %w", err)
	}
	if options.Credential != nil {
		if err := h.register(ctx, f.Cloud.Name, *options.Credential); err != nil {
			return nil, fmt.Errorf("UCP refused the credential: %w", err)
		}
	}

	l := &live{host: h, proxy: proxy, scenario: s, options: options, vars: map[string]string{}, cloud: f.Cloud}
	l.stays = plugin.Type(s.Type).OnDeleteAction() == cloudresource.OnDeleteNothing
	return l.run(ctx)
}

// only returns a copy of the plugin's repo with only the types, so a run doesn't build the whole plugin.
func only(f *folder.Folder, types []string) (string, error) {
	c := *f.Cloud
	c.Types, c.Specs = nil, nil
	files := []string{}
	for _, t := range f.Cloud.Types {
		if slices.ContainsFunc(types, func(name string) bool { return strings.EqualFold(name, t.Type) }) {
			c.Types = append(c.Types, t)
			files = append(files, t.Spec)
		}
	}
	for _, name := range types {
		if !slices.ContainsFunc(c.Types, func(t folder.TypeRef) bool { return strings.EqualFold(name, t.Type) }) {
			return "", fmt.Errorf("the plugin has no type %s", name)
		}
	}
	for _, spec := range f.Cloud.Specs {
		if slices.Contains(files, spec.File) {
			c.Specs = append(c.Specs, spec)
		}
	}
	dir, err := os.MkdirTemp("", "rad-cloud-live-*")
	if err != nil {
		return "", err
	}
	data, err := yaml.Marshal(c)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, folder.FileName), data, 0o644)
	}
	root, _ := filepath.Abs(f.Dir)
	for _, name := range []string{"spec", "fixes", build.CodeDir} {
		if err == nil {
			err = os.Symlink(filepath.Join(root, name), filepath.Join(dir, name))
		}
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func startLivePlugin(ctx context.Context, repo string, name string, dir string, cloudEndpoint string) (string, func(), error) {
	if !build.HasCode(repo) {
		return startInProcess(server.Options{Dir: dir, Endpoint: cloudEndpoint, IncludeUntested: true})
	}
	tmp, err := os.MkdirTemp("", "rad-cloud-plugin-*")
	if err != nil {
		return "", nil, err
	}
	binary := filepath.Join(tmp, "plugin")
	if err := build.Binary(ctx, repo, name, runtime.GOOS, runtime.GOARCH, binary); err != nil {
		_ = os.RemoveAll(tmp)
		return "", nil, err
	}
	address, stop, err := startBinary(binary, dir, cloudEndpoint, server.EnvIncludeUntested+"=true")
	return address, func() { stop(); _ = os.RemoveAll(tmp) }, err
}

// live is one run.
type live struct {
	host     *host
	proxy    *recorder
	scenario *replay.Scenario
	options  LiveOptions
	cloud    *folder.Cloud
	vars     map[string]string

	// stays is true when a delete leaves the resource in the cloud, such as a setting that always exists.
	stays bool
}

func (l *live) id(typeName, alias string) string {
	id := "/planes/" + l.cloud.Name + "/" + l.cloud.Name
	for _, segment := range l.cloud.Scope {
		id += "/" + segment + "/" + l.options.Scope[segment]
	}
	return id + "/providers/" + typeName + "/" + alias
}

func (l *live) deploy(ctx context.Context, id string, properties map[string]any) error {
	ctx, cancel := context.WithTimeout(ctx, l.options.Timeout)
	defer cancel()
	return l.host.deploy(ctx, id, properties)
}

func (l *live) delete(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, l.options.Timeout)
	defer cancel()
	return l.host.delete(ctx, id)
}

func (l *live) run(ctx context.Context) (results []Result, err error) {
	s := l.scenario
	random := make([]byte, 3)
	_, _ = rand.Read(random)
	for k, v := range s.Vars {
		l.vars[k] = v
	}
	l.vars["run"] = hex.EncodeToString(random)
	for segment, value := range l.options.Scope {
		l.vars[strings.TrimSuffix(segment, "s")] = value
	}
	report := func(step string, problems ...string) bool {
		result := Result{Type: s.Type, Test: filepath.Base(s.File), Step: step}
		if len(problems) > 0 {
			result.Error = fmt.Errorf("%s", strings.Join(problems, "; "))
		}
		results = append(results, result)
		return len(problems) == 0
	}

	// Whatever happens, delete what the run made, last made first. Some can go only after what was made before them, such
	// as a group after its members, so what fails is tried again at the end.
	made := []string{}
	defer func() {
		again := []string{}
		for _, id := range slices.Backward(made) {
			if err := l.deleteAnyway(context.WithoutCancel(ctx), id); err != nil {
				again = append(again, id)
			}
		}
		for _, id := range again {
			if err := l.delete(context.WithoutCancel(ctx), id); err != nil {
				report("clean up "+id, err.Error()+". It may still exist in the cloud")
			}
		}
	}()

	for _, setup := range s.Setup {
		id := l.id(setup.Type, setup.Alias)
		made = append(made, id)
		if err := l.deploy(ctx, id, replay.Substitute(setup.Deploy, l.vars).(map[string]any)); err != nil {
			report("setup "+setup.Alias, err.Error())
			return results, nil
		}
		resp, err := l.host.send(ctx, http.MethodGet, id, nil)
		if err != nil {
			return results, err
		}
		shown, _ := resp.body["properties"].(map[string]any)
		for k, v := range shown {
			if text, ok := v.(string); ok {
				l.vars[setup.Alias+"_"+k] = text
			}
		}
	}

	id := l.id(s.Type, s.Alias)
	made = append(made, id)
	last, before := map[string]any{}, map[string]any{}
	recorded := [][]replay.Call{}
	for i, step := range s.Steps {
		if i > 0 {
			time.Sleep(l.options.Pause)
		}
		l.proxy.record(l.options.DropReplies && i == 0)
		name, problems, stepErr := fmt.Sprintf("step %d: deploy", i+1), []string{}, error(nil)
		if step.Delete {
			name = fmt.Sprintf("step %d: delete", i+1)
			if stepErr = l.delete(ctx, id); stepErr == nil {
				made = made[:len(made)-1]
			}
		} else {
			properties := replay.Substitute(step.Deploy, l.vars).(map[string]any)
			stepErr = l.deploy(ctx, id, properties)
			if l.proxy.dropped() && stepErr != nil {
				// The reply was lost, so the deploy may fail. The next one must find what the first made.
				name += ", its reply lost, and again"
				stepErr = l.deploy(ctx, id, properties)
			}
			if stepErr == nil && reflect.DeepEqual(properties, last) {
				problems = append(problems, l.writes()...)
			}
			last, before = properties, last
		}
		recorded = append(recorded, l.proxy.calls())
		switch {
		case step.Fails != "" && stepErr == nil:
			problems = append(problems, fmt.Sprintf("the step succeeded, but the test expects it to fail with %q", step.Fails))
		case step.Fails != "" && !strings.Contains(stepErr.Error(), step.Fails):
			problems = append(problems, fmt.Sprintf("the step failed with %q, which doesn't contain %q", stepErr.Error(), step.Fails))
		case step.Fails == "" && stepErr != nil:
			problems = append(problems, stepErr.Error())
		}
		if len(problems) == 0 && step.Want != nil {
			if err := l.host.want(ctx, id, replay.Substitute(step.Want, l.vars).(map[string]any)); err != nil {
				problems = append(problems, err.Error())
			}
		}
		if len(problems) == 0 && !step.Delete && step.Fails == "" {
			kept := l.host.kept(ctx, id, before, last, step.Keeps)
			// A read may show an old value for some time after a write.
			for try := 0; len(kept) > 0 && try < keptTries; try++ {
				time.Sleep(3 * time.Second)
				kept = l.host.kept(ctx, id, before, last, step.Keeps)
				// The recording needs the read that shows the new value.
				recorded[i] = l.proxy.calls()
			}
			problems = append(problems, kept...)
		}
		if len(problems) == 0 && step.Delete && !l.stays {
			problems = append(problems, l.left(ctx, id, last)...)
		}
		if !report(name, problems...) {
			return results, nil
		}
	}
	if l.options.Save {
		return results, l.save(recorded)
	}
	return results, nil
}

// keptTries is how many more times a live run reads a resource that still shows a value the template dropped.
const keptTries = 5

// readsWithPost matches a POST that only reads, such as projects/p/topics/t:getIamPolicy.
var readsWithPost = regexp.MustCompile(`[:/]get[A-Za-z]*$`)

// writes returns a problem for each call that changed the cloud, when none should have.
func (l *live) writes() []string {
	out := []string{}
	for _, c := range l.proxy.calls() {
		if c.Request.Method != http.MethodGet && !readsWithPost.MatchString(c.Request.URL) {
			out = append(out, "the template didn't change, but Radius sent "+c.Request.Method+" "+c.Request.URL)
		}
	}
	return out
}

// left reads the cloud for a resource that was deleted, by the properties it was deployed with, and returns what is
// wrong when it is still there. A type whose name the cloud picks can't be looked up this way.
func (l *live) left(ctx context.Context, id string, properties map[string]any) []string {
	resp, err := l.host.send(ctx, http.MethodPost, id[:strings.LastIndex(id, "/")]+"/:get", map[string]any{"properties": properties})
	if err != nil {
		return []string{err.Error()}
	}
	if resp.status == http.StatusOK {
		return []string{"the cloud still has the resource after the delete"}
	}
	return nil
}

// deleteAnyway deletes a resource, trying again while the cloud says it is busy or in use.
func (l *live) deleteAnyway(ctx context.Context, id string) error {
	for wait := 5 * time.Second; ; wait *= 2 {
		err := l.delete(ctx, id)
		if err == nil || wait > time.Minute {
			return err
		}
		time.Sleep(wait)
	}
}

// liveHeader returns the header a live run's token goes in: an apiKey credential's header when that is the only kind
// of credential the cloud takes, and otherwise Authorization.
func liveHeader(f *folder.Folder) string {
	header := ""
	for _, c := range f.Cloud.Credentials {
		if c.Auth != "apiKey" || c.APIKey == nil {
			return auth.HeaderBearer
		}
		if header == "" {
			header = c.APIKey.Header
		}
	}
	if header == "" {
		return auth.HeaderBearer
	}
	return header
}

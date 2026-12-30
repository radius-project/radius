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

// Package replay is the one fake cloud in Radius: it answers each call with an example reply from a cloud
// plugin's tests/, in the order the test lists them, and fails any call the test doesn't expect. The examples
// come from the cloud's documentation, so a test checks the plugin against what the cloud says it does, rather
// than against itself.
//
// A test file is a scenario of steps, each a deploy or a delete through Radius, with the calls Radius must make:
//
//	type: GCP.Storage/Bucket
//	sources: [https://cloud.google.com/storage/docs/json_api/v1/buckets/insert]
//	scope: {projects: my-project, locations: us-central1}
//	steps:
//	  - deploy: {name: my-bucket, location: US}
//	    calls:
//	      - request: {method: GET, url: https://storage.googleapis.com/storage/v1/b/my-bucket}
//	        reply: {status: 404, body: {error: {code: 404, message: Not Found}}}
//	      - ...
//
// ${name} in a request matches any value and binds it, and a reply uses the bound value, so one example serves any
// name. A request that repeats the last one, such as a poll, gets the same reply again.
package replay

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"

	"github.com/radius-project/radius/pkg/plugin/rest"
)

// Scenario is a test file.
type Scenario struct {
	// Type is the type the test is for, such as GCP.Storage/Bucket.
	Type string `json:"type"`

	// Sources link to the documentation the examples come from.
	Sources []string `json:"sources,omitempty"`

	// FakeOnly, when set, is why the test must not run against the real cloud, such as a resource the cloud sends emails
	// about. A live run refuses it.
	FakeOnly string `json:"fakeOnly,omitempty"`

	// Recorded says when rad cloud test --live recorded the examples from the real cloud, instead of Sources.
	Recorded string `json:"recorded,omitempty"`

	// Scope are the scope's values by segment, such as projects: my-project.
	Scope map[string]string `json:"scope"`

	// Alias is the alias the steps deploy under. Default: the file's name.
	Alias string `json:"alias,omitempty"`

	// Vars are the values rad cloud test gives the test's variables, such as bucket: my-bucket. Scope values are
	// variables too, by singular segment, such as project. When the fake serves without a test runner, variables
	// match any value.
	Vars map[string]string `json:"vars,omitempty"`

	// Setup are resources a live run deploys before the steps and deletes after them, such as the network of a subnet. A
	// property of one is a variable, such as ${net_selfLink}. A replay doesn't deploy them.
	Setup []Setup `json:"setup,omitempty"`

	Steps []Step `json:"steps"`

	// File is the file the scenario was read from.
	File string `json:"-"`
}

// Setup is a resource a live run needs.
type Setup struct {
	Alias  string         `json:"alias"`
	Type   string         `json:"type"`
	Deploy map[string]any `json:"deploy"`
}

// Step is a deploy or a delete through Radius, and the calls Radius must make for it.
type Step struct {
	// Deploy are the properties to deploy, which can be none.
	Deploy map[string]any `json:"deploy,omitzero"`

	// Delete deletes the resource.
	Delete bool `json:"delete,omitempty"`

	// Fails, when set, is text the step's error must contain. The step must fail.
	Fails string `json:"fails,omitempty"`

	// Want are properties the resource must have after a deploy, at least.
	Want map[string]any `json:"want,omitempty"`

	// Keeps are dotted paths of values the template dropped in this step that the cloud keeps, because they are its own
	// defaults or it has no way to clear them. A test fails on any other.
	Keeps []string `json:"keeps,omitempty"`

	Calls []Call `json:"calls,omitempty"`
}

// Call is one example request and its reply.
type Call struct {
	Request Request `json:"request"`
	Reply   Reply   `json:"reply"`
}

// Request is an example request. URL is the full URL, such as https://storage.googleapis.com/storage/v1/b?project=p,
// and Body the fields the request body must have, at least.
type Request struct {
	Method string         `json:"method"`
	URL    string         `json:"url"`
	Body   map[string]any `json:"body,omitempty"`

	// Text, for an API whose requests aren't JSON, such as S3's XML, is the body as it is. Leading and trailing white
	// space doesn't count.
	Text string `json:"text,omitempty"`

	// Headers are headers the call must have, such as X-Amz-Target, which names an SQS call.
	Headers map[string]string `json:"headers,omitempty"`
}

// Reply is an example reply.
type Reply struct {
	Status int `json:"status"`
	Body   any `json:"body,omitempty"`

	// Text, for an API whose replies aren't JSON, such as S3's XML, is the body as it is, instead of Body.
	Text string `json:"text,omitempty"`

	// Headers are the reply's headers, such as Content-Type: application/xml or an ETag.
	Headers map[string]string `json:"headers,omitempty"`
}

// received is a call the fake got.
type received struct {
	body   map[string]any
	text   string
	header http.Header
}

// Load reads a test file.
func Load(path string) (*Scenario, error) {
	s, err := LoadSteps(path)
	if err != nil {
		return nil, err
	}
	if len(s.Sources) == 0 && s.Recorded == "" {
		return nil, fmt.Errorf("%s: a test needs sources, links to the documentation its examples come from", path)
	}
	return s, nil
}

// LoadSteps reads a test file that may have no examples yet, for a live run to record.
func LoadSteps(path string) (*Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := &Scenario{}
	if err := yaml.UnmarshalStrict(data, s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s.File = path
	if s.Alias == "" {
		s.Alias = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	if s.Type == "" || len(s.Steps) == 0 {
		return nil, fmt.Errorf("%s: a test needs a type and steps", path)
	}
	for i, step := range s.Steps {
		if (step.Deploy == nil) == !step.Delete {
			return nil, fmt.Errorf("%s: step %d must deploy or delete", path, i+1)
		}
		for j, c := range step.Calls {
			if c.Request.Method == "" || c.Request.URL == "" || c.Reply.Status == 0 {
				return nil, fmt.Errorf("%s: step %d, call %d needs a request method and url, and a reply status", path, i+1, j+1)
			}
		}
	}
	return s, nil
}

// Seen is a call the fake got.
type Seen struct {
	Method string `json:"method"`
	URL    string `json:"url"`
	Status int    `json:"status"`
	Test   string `json:"test,omitempty"`
}

// Fake answers calls from scenarios. Each scenario is a track: the fake answers a call with the next example of the
// first track whose next example matches it.
type Fake struct {
	mu       sync.Mutex
	tracks   []*track
	failures []string
	seen     []Seen

	// serving is a fake for a live demo, which NewServing makes.
	serving bool

	// ReplaceFields are the hosts whose writes replace each top-level field they send, as Scaleway's do, rather than
	// merge into it. A serving fake uses it.
	ReplaceFields []string
}

type track struct {
	scenario *Scenario
	calls    []Call
	ends     []int // the index after each step's last call
	next     int
	last     int
	vars     map[string]string

	// limit, when not -1, is the index after the last example the track may use, so a step can't use the next
	// step's examples.
	limit int

	// written is what creates wrote, which a serving fake adds to the replies of reads.
	written map[string]any
}

// New returns a fake that answers from the scenarios.
func New(scenarios ...*Scenario) *Fake {
	f := &Fake{}
	for _, s := range scenarios {
		t := &track{scenario: s, last: -1, vars: map[string]string{}, limit: -1}
		for _, step := range s.Steps {
			t.calls = append(t.calls, step.Calls...)
			t.ends = append(t.ends, len(t.calls))
		}
		f.tracks = append(f.tracks, t)
	}
	return f
}

// NewServing returns a fake for a live demo rather than a test. It answers a call by method and URL with the first
// example of a scenario that matches it from where the scenario got to, skipping examples, and ignores request
// bodies. A read gets what the resource's create wrote on top of the example reply, so a resource reads back as it
// was deployed. rad cloud test uses New, which checks every call.
func NewServing(scenarios ...*Scenario) *Fake {
	f := New(scenarios...)
	f.serving = true
	return f
}

// Bind sets variables of a scenario before it runs, such as its scope's values.
func (f *Fake) Bind(s *Scenario, vars map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.tracks {
		if t.scenario == s {
			for k, v := range vars {
				t.vars[k] = v
			}
		}
	}
}

// Step lets a scenario's track use only the examples up to the end of step, as a test runs it one step at a time.
func (f *Fake) Step(s *Scenario, step int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.tracks {
		if t.scenario == s {
			t.limit = t.ends[step]
		}
	}
}

// Failures returns the calls the fake didn't expect, and clears them.
func (f *Fake) Failures() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.failures
	f.failures = nil
	return out
}

// Seen returns the calls the fake got.
func (f *Fake) Seen() []Seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Seen{}, f.seen...)
}

// Unused returns the examples of a scenario's step that no call used, as METHOD URL.
func (f *Fake) Unused(s *Scenario, step int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, t := range f.tracks {
		if t.scenario != s {
			continue
		}
		for i := t.next; i < t.ends[step]; i++ {
			out = append(out, t.calls[i].Request.Method+" "+substitute(t.calls[i].Request.URL, t.vars))
		}
	}
	return out
}

// ServeHTTP answers a call. /_fake/calls returns the calls the fake got.
func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/_fake/calls" {
		reply(w, http.StatusOK, f.seen)
		return
	}
	data, _ := io.ReadAll(r.Body)
	body := map[string]any{}
	_ = json.Unmarshal(data, &body)
	got := received{body: body, text: string(data), header: r.Header}
	host := r.Header.Get(rest.HostHeader)
	actual := r.URL.RequestURI()

	for _, t := range f.tracks {
		if t.next < len(t.calls) && (t.limit < 0 || t.next < t.limit) {
			if vars, ok := f.match(t.calls[t.next].Request, r.Method, host, r.URL, got, t.vars); ok {
				t.vars = vars
				t.last = t.next
				t.next++
				f.answer(w, r, t, t.calls[t.last], body)
				return
			}
		}
	}
	for _, t := range f.tracks {
		if t.last >= 0 {
			if _, ok := f.match(t.calls[t.last].Request, r.Method, host, r.URL, got, t.vars); ok {
				f.answer(w, r, t, t.calls[t.last], body)
				return
			}
		}
	}
	// A read again, such as the one that checks a step's want, gets the latest example it already used. A read can
	// take several calls, so the last example alone isn't enough.
	if r.Method == http.MethodGet {
		for _, t := range f.tracks {
			for i := t.last - 1; i >= 0; i-- {
				if strings.EqualFold(t.calls[i].Request.Method, http.MethodGet) {
					if _, ok := f.match(t.calls[i].Request, r.Method, host, r.URL, got, t.vars); ok {
						f.answer(w, r, t, t.calls[i], body)
						return
					}
				}
			}
		}
	}
	if f.serving {
		for _, t := range f.tracks {
			for i := t.next; i < len(t.calls); i++ {
				if vars, ok := f.match(t.calls[i].Request, r.Method, host, r.URL, got, t.vars); ok {
					t.vars = vars
					t.last = i
					t.next = i + 1
					f.answer(w, r, t, t.calls[i], body)
					return
				}
			}
		}
	}
	expected := []string{}
	for _, t := range f.tracks {
		if t.next < len(t.calls) {
			c := t.calls[t.next].Request
			example := fmt.Sprintf("%s %s (%s)", c.Method, substitute(c.URL, t.vars), filepath.Base(t.scenario.File))
			withoutBody := Request{Method: c.Method, URL: c.URL}
			if vars, ok := match(withoutBody, r.Method, host, r.URL, got, t.vars); ok {
				switch {
				case c.Text != "":
					example += fmt.Sprintf(", whose text or headers differ: want %q, got %q", substitute(strings.TrimSpace(c.Text), vars), strings.TrimSpace(got.text))
				case len(c.Headers) > 0 && difference("", c.Body, body, vars) == "":
					example += fmt.Sprintf(", whose headers differ: want %v", c.Headers)
				default:
					example += ", whose body differs: " + difference("", c.Body, body, vars)
				}
			}
			expected = append(expected, example)
		}
	}
	message := fmt.Sprintf("unexpected call %s %s", r.Method, actual)
	if len(expected) > 0 {
		message += "; the next examples are " + strings.Join(expected, ", ")
	} else {
		message += "; every example has been used"
	}
	f.failures = append(f.failures, message)
	f.seen = append(f.seen, Seen{Method: r.Method, URL: actual, Status: http.StatusNotImplemented})
	reply(w, http.StatusNotImplemented, map[string]any{"error": map[string]any{"code": 501, "message": message, "status": "UNIMPLEMENTED"}})
}

func (f *Fake) answer(w http.ResponseWriter, r *http.Request, t *track, c Call, body map[string]any) {
	f.seen = append(f.seen, Seen{Method: r.Method, URL: r.URL.RequestURI(), Status: c.Reply.Status, Test: filepath.Base(t.scenario.File)})
	out := substituteAll(c.Reply.Body, t.vars)
	if f.serving && c.Reply.Status < 300 && slices.Contains(f.ReplaceFields, r.Header.Get(rest.HostHeader)) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
			t.written = replaceFields(t.written, body)
		case http.MethodDelete:
			t.written = nil
		case http.MethodGet:
			if m, ok := out.(map[string]any); ok && len(t.written) > 0 {
				out = replaceFields(m, t.written)
			}
		}
	} else if f.serving && c.Reply.Status < 300 {
		switch r.Method {
		case http.MethodPost, http.MethodPut:
			t.written = merge(t.written, body)
		case http.MethodDelete:
			t.written = nil
		case http.MethodGet:
			if m, ok := out.(map[string]any); ok && len(t.written) > 0 {
				out = merge(m, t.written)
			}
		}
	}
	for name, value := range c.Reply.Headers {
		w.Header().Set(name, substitute(value, t.vars))
	}
	if c.Reply.Text != "" {
		w.WriteHeader(c.Reply.Status)
		_, _ = io.WriteString(w, substitute(c.Reply.Text, t.vars))
		return
	}
	if out == nil {
		w.WriteHeader(c.Reply.Status)
		return
	}
	reply(w, c.Reply.Status, out)
}

// replaceFields returns base with each top-level field of over in place of base's, and without those over sets to null.
func replaceFields(base, over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// merge returns base with over's values on top, object by object.
func merge(base, over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		if a, ok := out[k].(map[string]any); ok {
			if b, ok := v.(map[string]any); ok {
				out[k] = merge(a, b)
				continue
			}
		}
		out[k] = v
	}
	return out
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

var varPattern = regexp.MustCompile(`\$\{([A-Za-z0-9_]+)\}`)

// match matches a call against an example, ignoring the body when the fake is serving.
func (f *Fake) match(example Request, method, host string, actual *url.URL, got received, vars map[string]string) (map[string]string, bool) {
	if f.serving {
		example.Body, example.Text = nil, ""
	}
	return match(example, method, host, actual, got, vars)
}

// match reports whether a call matches an example, and returns the variables with the ones it binds.
func match(example Request, method, host string, actual *url.URL, got received, vars map[string]string) (map[string]string, bool) {
	if !strings.EqualFold(example.Method, method) {
		return nil, false
	}
	bound := map[string]string{}
	for k, v := range vars {
		bound[k] = v
	}
	want, err := url.Parse(example.URL)
	if err != nil {
		return nil, false
	}
	if host != "" && want.Host != "" && !matchString(want.Host, host, bound) {
		return nil, false
	}
	// Each side's path is compared unescaped, so an example can write a name as the docs show it.
	wantPath := want.Path
	if p, err := url.PathUnescape(want.EscapedPath()); err == nil {
		wantPath = p
	}
	if !matchString(wantPath, actual.Path, bound) {
		return nil, false
	}
	wantQuery := want.Query()
	gotQuery := actual.Query()
	if len(wantQuery) != len(gotQuery) {
		return nil, false
	}
	for k := range wantQuery {
		if !matchString(wantQuery.Get(k), gotQuery.Get(k), bound) {
			return nil, false
		}
	}
	for name, value := range example.Headers {
		if !matchString(value, got.header.Get(name), bound) {
			return nil, false
		}
	}
	if example.Text != "" && !matchString(strings.TrimSpace(example.Text), strings.TrimSpace(got.text), bound) {
		return nil, false
	}
	if difference("", example.Body, got.body, bound) != "" {
		return nil, false
	}
	return bound, true
}

// matchString matches a value against an example that may hold ${var}, binding each unbound variable.
func matchString(pattern, actual string, vars map[string]string) bool {
	expr := "^"
	names := []string{}
	last := 0
	for _, m := range varPattern.FindAllStringSubmatchIndex(pattern, -1) {
		expr += regexp.QuoteMeta(pattern[last:m[0]])
		name := pattern[m[2]:m[3]]
		if v, ok := vars[name]; ok {
			expr += regexp.QuoteMeta(v)
		} else {
			expr += "(.+?)"
			names = append(names, name)
		}
		last = m[1]
	}
	expr += regexp.QuoteMeta(pattern[last:]) + "$"
	found := regexp.MustCompile(expr).FindStringSubmatch(actual)
	if found == nil {
		return false
	}
	for i, name := range names {
		if v, ok := vars[name]; ok && v != found[i+1] {
			return false
		}
		vars[name] = found[i+1]
	}
	return true
}

// difference returns the first value of want that isn't in got, or an empty string when all are: objects key by key,
// arrays item by item, strings with variables, and numbers as numbers.
func difference(path string, want any, got any, vars map[string]string) string {
	same := true
	switch w := want.(type) {
	case nil:
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			same = len(w) == 0
			break
		}
		for _, k := range slices.Sorted(maps.Keys(w)) {
			name := substitute(k, vars)
			at := strings.TrimPrefix(path+"."+name, ".")
			gv, present := g[name]
			if w[k] == nil {
				if present && gv != nil {
					return fmt.Sprintf("the call has %s: %s, and the example says it doesn't", at, asJSON(gv))
				}
				continue
			}
			if !present {
				return fmt.Sprintf("the call has no %s, and the example has %s", at, asJSON(substituteAll(w[k], vars)))
			}
			if d := difference(at, w[k], gv, vars); d != "" {
				return d
			}
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			same = false
			break
		}
		for i := range w {
			if d := difference(fmt.Sprintf("%s[%d]", path, i), w[i], g[i], vars); d != "" {
				return d
			}
		}
	case string:
		g, ok := got.(string)
		same = ok && matchString(w, g, vars)
	case float64, int, int64:
		same = fmt.Sprint(toFloat(w)) == fmt.Sprint(toFloat(got))
	default:
		same = fmt.Sprint(want) == fmt.Sprint(got)
	}
	if same {
		return ""
	}
	return fmt.Sprintf("the call has %s: %s, and the example has %s", path, asJSON(got), asJSON(substituteAll(want, vars)))
}

// asJSON returns a value as short JSON for a message.
func asJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if len(data) > 200 {
		return string(data[:200]) + "..."
	}
	return string(data)
}

func toFloat(v any) any {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return v
}

func substitute(s string, vars map[string]string) string {
	return varPattern.ReplaceAllStringFunc(s, func(m string) string {
		if v, ok := vars[varPattern.FindStringSubmatch(m)[1]]; ok {
			return v
		}
		return m
	})
}

func substituteAll(v any, vars map[string]string) any {
	switch x := v.(type) {
	case string:
		return substitute(x, vars)
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			out[substitute(k, vars)] = substituteAll(val, vars)
		}
		return out
	case []any:
		out := []any{}
		for _, val := range x {
			out = append(out, substituteAll(val, vars))
		}
		return out
	}
	return v
}

// Substitute returns v with the variables replaced by their values, in every string.
func Substitute(v any, vars map[string]string) any {
	return substituteAll(v, vars)
}

// RunVars returns the values rad cloud test gives a scenario's variables: its vars, and its scope's values by
// singular segment, such as project.
func (s *Scenario) RunVars() map[string]string {
	out := map[string]string{}
	for segment, value := range s.Scope {
		out[strings.TrimSuffix(segment, "s")] = value
	}
	for k, v := range s.Vars {
		out[k] = v
	}
	return out
}

// CloudVars returns the values of the variables whose value the cloud picks, such as an identifier the create's reply
// returns: those that appear in a reply before any request or deploy uses them. A serving fake binds them, since no
// call carries them in.
func (s *Scenario) CloudVars() map[string]string {
	sent := map[string]bool{}
	out := map[string]string{}
	note := func(v any, into func(name string)) {
		data, _ := json.Marshal(v)
		for _, m := range varPattern.FindAllStringSubmatch(string(data), -1) {
			into(m[1])
		}
	}
	for _, step := range s.Steps {
		note(step.Deploy, func(name string) { sent[name] = true })
		for _, c := range step.Calls {
			note(c.Request, func(name string) { sent[name] = true })
			note(c.Reply.Body, func(name string) {
				if value, ok := s.Vars[name]; ok && !sent[name] {
					out[name] = value
				}
			})
		}
	}
	return out
}

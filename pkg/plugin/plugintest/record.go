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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/replay"
	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/plugin/spec"
)

// recorder is a proxy that sends the plugin's calls to the real cloud with a real token, and records them.
type recorder struct {
	// token returns the token of a call the plugin sent with the fake token or none. nil when a registered credential
	// signs the plugin in, as it does when installed.
	token func(ctx context.Context) (string, error)
	// header is where the token goes: Authorization, as a bearer token, or the header of an apiKey credential.
	header string
	client *http.Client
	logf   func(format string, args ...any)
	// secrets are values the logs must not show, such as the fields of a registered credential.
	secrets []string

	mu       sync.Mutex
	recorded []replay.Call

	// drop is true while the next write's reply is to be lost, and lost once it was.
	drop, lost bool
}

// record starts recording again, and loses the reply of the next write when drop is true.
func (r *recorder) record(drop bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recorded, r.drop, r.lost = nil, drop, false
}

func (r *recorder) dropped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lost
}

func (r *recorder) calls() []replay.Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.recorded)
}

// notForwarded are the headers of the plugin's call that belong to its connection to the proxy, not to the cloud.
var notForwarded = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer",
	"Transfer-Encoding", "Upgrade", "Host", "Content-Length", "Accept-Encoding", rest.HostHeader,
}

// ServeHTTP sends a call to the host the plugin meant it for, and records it with its reply. The call keeps its own
// headers, so a request that Go code signed, such as with AWS Signature Version 4, reaches the cloud as it was signed.
// The proxy's token replaces only the fake one the plugin gets when no credential is registered.
func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	target := "https://" + req.Header.Get(rest.HostHeader) + req.URL.RequestURI()
	out, err := http.NewRequestWithContext(req.Context(), req.Method, target, bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	out.Header = req.Header.Clone()
	for _, name := range notForwarded {
		out.Header.Del(name)
	}
	header := r.header
	if header == "" {
		header = auth.HeaderBearer
	}
	if sent := strings.TrimPrefix(out.Header.Get(header), "Bearer "); r.token != nil && (sent == "" || sent == fakeToken) {
		token, err := r.token(req.Context())
		if err != nil {
			http.Error(w, "failed to get a token: "+err.Error(), http.StatusBadGateway)
			return
		}
		if header == auth.HeaderBearer {
			out.Header.Set(header, "Bearer "+token)
		} else {
			out.Header.Set(header, token)
		}
	}
	resp, err := r.client.Do(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)

	call := replay.Call{Request: replay.Request{Method: req.Method, URL: target}, Reply: replay.Reply{Status: resp.StatusCode}}
	if len(body) > 0 && json.Unmarshal(body, &call.Request.Body) != nil {
		call.Request.Text = string(body)
	}
	if len(data) > 0 && json.Unmarshal(data, &call.Reply.Body) != nil {
		// A reply that isn't JSON, such as S3's XML, is kept as it is, with its type, so the fake can send it back.
		call.Reply.Body, call.Reply.Text = nil, string(data)
		if contentType := resp.Header.Get("Content-Type"); contentType != "" {
			call.Reply.Headers = map[string]string{"Content-Type": contentType}
		}
	}
	if r.logf != nil {
		note := ""
		if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
			note = " " + strings.Join(strings.Fields(string(data)), " ")
			note = note[:min(len(note), 600)]
		}
		// An error can repeat a credential's field, as S3's repeats the access key.
		hide := []string{}
		for _, secret := range r.secrets {
			hide = append(hide, secret, "***")
		}
		r.logf("%s", strings.NewReplacer(hide...).Replace(fmt.Sprintf("%s %s %d%s", req.Method, target, resp.StatusCode, note)))
		if resp.StatusCode == http.StatusNotFound && strings.Contains(req.URL.Path, "/operations/") {
			// Radius then reads the resource, which may show a create that is about to fail.
			r.logf("Warning: the cloud has no operation there. Check that the type polls the right address.")
		}
	}
	r.mu.Lock()
	r.recorded = append(r.recorded, call)
	drop := r.drop && req.Method != http.MethodGet && resp.StatusCode < 300
	if drop {
		r.drop, r.lost = false, true
	}
	r.mu.Unlock()
	if drop {
		if hijacker, ok := w.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

// recordedRun is the value of the run variable in a saved test.
const recordedRun = "a1b2c3"

func variable(name string) string { return "$" + "{" + name + "}" }

// save writes the test's file with the recorded calls, without the values that belong to the run.
func (l *live) save(recorded [][]replay.Call) error {
	s := *l.scenario
	account := l.cloud.Scope[0]
	accountVar := strings.TrimSuffix(account, "s")
	hide := []string{l.options.Scope[account], variable(accountVar), l.vars["run"], variable("run")}
	for value, shown := range l.options.Hide {
		hide = append(hide, value, shown)
	}
	hidden := strings.NewReplacer(hide...)

	s.Scope = map[string]string{}
	for segment, value := range l.options.Scope {
		s.Scope[segment] = value
	}
	s.Scope[account] = "my-" + accountVar
	s.Vars = map[string]string{"run": recordedRun}
	for k, v := range l.scenario.Vars {
		s.Vars[k] = v
	}
	// The steps may use a property of a setup resource, which a replay doesn't deploy.
	used, _ := json.Marshal(l.scenario.Steps)
	fixed := strings.NewReplacer(variable("run"), recordedRun, variable(accountVar), s.Scope[account])
	for k, v := range l.vars {
		if strings.Contains(k, "_") && strings.Contains(string(used), variable(k)) {
			s.Vars[k] = fixed.Replace(hidden.Replace(v))
		}
	}

	keys := map[string]string{}
	// The steps and the setup can have a hidden value too, such as a project number in a reference.
	given, err := json.Marshal(replay.Scenario{Setup: l.scenario.Setup, Steps: l.scenario.Steps})
	if err != nil {
		return err
	}
	shown := replay.Scenario{}
	if err := json.Unmarshal([]byte(hidden.Replace(string(given))), &shown); err != nil {
		return err
	}
	s.Setup, s.Steps = shown.Setup, shown.Steps
	for i := range s.Steps {
		s.Steps[i].Calls = []replay.Call{}
		for _, c := range collapse(recorded[i]) {
			data, err := json.Marshal(c)
			if err != nil {
				return err
			}
			out := replay.Call{}
			if err := json.Unmarshal([]byte(hidden.Replace(string(data))), &out); err != nil {
				return err
			}
			out.Request.URL = requestID.ReplaceAllStringFunc(out.Request.URL, func(match string) string {
				if keys[match] == "" {
					keys[match] = "requestId=" + variable(fmt.Sprintf("key%d", len(keys)+1))
				}
				return keys[match]
			})
			out.Reply.Body = withoutSecrets(out.Reply.Body, given)
			s.Steps[i].Calls = append(s.Steps[i].Calls, out)
		}
	}
	s.Recorded = time.Now().UTC().Format(time.DateOnly) + ", from " + l.cloud.DisplayName
	return writeScenario(&s)
}

// opaque matches the name of a field whose value may hold more than it shows, such as a project number in base64.
var opaque = regexp.MustCompile(`(?i)(source_?token|encrypted_?credential)$`)

// signedLink matches a link that gives access to whoever has it, such as a signed URL of Cloud Storage or S3.
var signedLink = regexp.MustCompile(`(?i)[?&](x-[a-z]+-)?(signature|sig)=`)

// withoutSecrets returns a reply with each secret in it replaced, by the names of its fields, such as a client secret the
// cloud made. A recording is a file people commit. A value the template gives, in given, is in the file already, such as
// the name of a secret.
func withoutSecrets(value any, given []byte) any {
	switch t := value.(type) {
	case map[string]any:
		for name, field := range t {
			if text, ok := field.(string); ok && text != "" && (spec.SecretName(name) || opaque.MatchString(name) || signedLink.MatchString(text)) && !bytes.Contains(given, []byte(`"`+text+`"`)) {
				t[name] = "hidden"
				continue
			}
			t[name] = withoutSecrets(field, given)
		}
	case []any:
		for i := range t {
			t[i] = withoutSecrets(t[i], given)
		}
	}
	return value
}

// requestID matches an idempotency key, which is new in each run.
var requestID = regexp.MustCompile(`requestId=[^&]+`)

// collapse leaves out the polls between the first and the last of a call that repeats.
func collapse(calls []replay.Call) []replay.Call {
	out := []replay.Call{}
	for i, c := range calls {
		repeats := func(j int) bool {
			return j >= 0 && j < len(calls) && c.Request.Method == http.MethodGet && calls[j].Request.Method == http.MethodGet && calls[j].Request.URL == c.Request.URL
		}
		if repeats(i-1) && (repeats(i+1) || reflect.DeepEqual(out[len(out)-1].Reply, c.Reply)) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// writeScenario writes a test file with its fields in the order a person reads them.
func writeScenario(s *replay.Scenario) error {
	var b bytes.Buffer
	name := strings.TrimSuffix(filepath.Base(s.File), filepath.Ext(s.File))
	for _, section := range []struct {
		key   string
		value any
		skip  bool
	}{
		{"type", s.Type, false},
		{"sources", s.Sources, len(s.Sources) == 0},
		{"recorded", s.Recorded, s.Recorded == ""},
		{"fakeOnly", s.FakeOnly, s.FakeOnly == ""},
		{"scope", s.Scope, false},
		{"alias", s.Alias, s.Alias == name},
		{"vars", s.Vars, len(s.Vars) == 0},
		{"setup", s.Setup, len(s.Setup) == 0},
		{"steps", s.Steps, false},
	} {
		if section.skip {
			continue
		}
		node, err := ordered(map[string]any{section.key: section.value})
		if err != nil {
			return err
		}
		encoder := yaml.NewEncoder(&b)
		encoder.SetIndent(2)
		if err := encoder.Encode(node); err != nil {
			return err
		}
	}
	return os.WriteFile(s.File, b.Bytes(), 0o644)
}

// fieldOrder is the order of a test file's own fields. Every other field is in alphabetical order.
var fieldOrder = []string{"alias", "type", "deploy", "delete", "fails", "want", "calls", "request", "reply", "method", "url", "status", "body"}

// ordered returns a value as YAML with a test file's own fields in fieldOrder.
func ordered(value any) (*yaml.Node, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var decoded any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	var node func(v any, own bool) *yaml.Node
	node = func(v any, own bool) *yaml.Node {
		switch v := v.(type) {
		case map[string]any:
			out := &yaml.Node{Kind: yaml.MappingNode}
			keys := []string{}
			for k := range v {
				keys = append(keys, k)
			}
			rank := func(k string) int {
				if i := slices.Index(fieldOrder, k); own && i >= 0 {
					return i
				}
				return len(fieldOrder)
			}
			slices.SortFunc(keys, func(a, b string) int {
				if rank(a) != rank(b) {
					return rank(a) - rank(b)
				}
				return strings.Compare(a, b)
			})
			for _, k := range keys {
				key := &yaml.Node{}
				key.SetString(k)
				out.Content = append(out.Content, key, node(v[k], own && k != "deploy" && k != "body" && k != "want"))
			}
			return out
		case []any:
			out := &yaml.Node{Kind: yaml.SequenceNode}
			for _, item := range v {
				out.Content = append(out.Content, node(item, own))
			}
			return out
		case json.Number:
			tag := "!!int"
			if strings.ContainsAny(v.String(), ".eE") {
				tag = "!!float"
			}
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: v.String()}
		}
		out := &yaml.Node{}
		_ = out.Encode(v)
		return out
	}
	return node(decoded, true), nil
}

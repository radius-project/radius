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

// Package spec reads a cloud's API specs, Google's Discovery format or OpenAPI 3, and finds the resource types in
// them: the resources a REST API creates, reads, updates, and deletes, with their fields and the calls that do it.
// A type that doesn't fit the pattern UCP's REST handler serves is left out, with the reason.
//
// Reading a spec doesn't need to know the cloud. A path parameter is a scope parameter when its name is a scope
// segment's, such as projectsId or project for projects, and the resource's own parameter is the last one in its
// path. Everything else is a reason to leave the type out.
package spec

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/radius-project/radius/pkg/plugin/auth"
	"github.com/radius-project/radius/pkg/plugin/rest"
)

// Document is a spec that has been read.
type Document struct {
	// Format is discovery or openapi.
	Format string

	// Title is the API's title, such as Cloud Pub/Sub API.
	Title string

	// Service is the service part of type names, such as PubSub. It comes from the title unless the reader is told.
	Service string

	// Candidates are the resources the spec has, whether or not they fit.
	Candidates []*Candidate

	// Credentials are the ways to sign in the spec's security schemes describe, such as an API key in a header.
	Credentials []auth.Credential
}

// Candidate is one resource a spec has.
type Candidate struct {
	// Kind is the resource's kind, such as Bucket, and Resource where the spec has it, such as buckets or
	// projects.topics.
	Kind     string
	Resource string

	// Reason is why the resource doesn't fit, or "".
	Reason string

	// ScopeSegments are the segments its path has before its own name, such as projects and locations, in order.
	ScopeSegments []string

	// build builds the schema for a scope and a type name.
	build func(typeName string, scope []string) (*rest.Schema, error)

	// path is the resource's path with its raw parameters.
	path string
}

// fits reports whether a candidate is a resource Radius can create, so other resources nest in it.
func (c *Candidate) fits() bool {
	return c.Reason == "" || (!strings.HasPrefix(c.Reason, "the API has no create") && !strings.HasPrefix(c.Reason, "the API has no delete"))
}

// markNested leaves out a resource whose path is under another resource's, such as an object in a bucket: its path
// needs the parent's name, which no scope has.
func markNested(candidates []*Candidate) {
	paths := map[string]*Candidate{}
	for _, c := range candidates {
		if c.fits() {
			paths[paramPattern.ReplaceAllString(c.path, "{}")] = c
		}
	}
	for _, c := range candidates {
		if c.Reason != "" {
			continue
		}
		parts := strings.Split(paramPattern.ReplaceAllString(c.path, "{}"), "/")
		for i := len(parts) - 2; i > 0; i-- {
			if parent := paths[strings.Join(parts[:i+1], "/")]; parent != nil && parent != c && parts[i] == "{}" {
				c.Reason = fmt.Sprintf("it is nested in %s, and its path needs that resource's name", parent.Kind)
				break
			}
		}
	}
}

var schemaPrefix = regexp.MustCompile(`^Google(Cloud)?[A-Z][A-Za-z]*?V\d+(alpha|beta)?\d*`)

// kindFromSchema returns a kind from the resource's schema name, without a versioned prefix such as
// GoogleCloudRunV2, or from its collection's name when that leaves nothing.
func kindFromSchema(schema, collection string) string {
	if kind := schemaPrefix.ReplaceAllString(schema, ""); kind != "" {
		return kind
	}
	return kindName(collection)
}

// Type returns the candidate's type name in a namespace, such as GCP.Storage/Bucket.
func (d *Document) Type(namespace string, c *Candidate) string {
	return namespace + "." + d.Service + "/" + c.Kind
}

// Build returns the candidate's schema for a scope, or the reason it doesn't fit.
func (d *Document) Build(namespace string, c *Candidate, scope []string) (*rest.Schema, error) {
	if c.Reason != "" {
		return nil, fmt.Errorf("%s", c.Reason)
	}
	return c.build(d.Type(namespace, c), scope)
}

// Find returns the candidate with the resource, or nil.
func (d *Document) Find(resource string) *Candidate {
	for _, c := range d.Candidates {
		if c.Resource == resource {
			return c
		}
	}
	return nil
}

// Read reads a spec in either format. service, when set, replaces the service name the title gives.
func Read(data []byte, service string) (*Document, error) {
	probe := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &probe); err != nil {
		// OpenAPI may be YAML.
		return readOpenAPI(data, service)
	}
	if _, ok := probe["discoveryVersion"]; ok {
		return readDiscovery(data, service)
	}
	if _, ok := probe["openapi"]; ok {
		return readOpenAPI(data, service)
	}
	return nil, fmt.Errorf("the spec is neither a Discovery document nor an OpenAPI 3 document")
}

// InferScope returns the scope most of the candidates that fit otherwise share: the segment list that the most
// candidates' paths are a prefix of. A longer list wins a tie, since a type whose path uses fewer segments still
// works under it.
func InferScope(docs []*Document) []string {
	seen := map[string][]string{}
	for _, d := range docs {
		for _, c := range d.Candidates {
			if c.Reason == "" {
				seen[strings.Join(c.ScopeSegments, "/")] = c.ScopeSegments
			}
		}
	}
	keys := []string{}
	for k := range seen {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var best []string
	bestCount := -1
	for _, k := range keys {
		scope := seen[k]
		count := 0
		for _, d := range docs {
			for _, c := range d.Candidates {
				if c.Reason == "" && isPrefix(c.ScopeSegments, scope) {
					count++
				}
			}
		}
		if count > bestCount || (count == bestCount && len(scope) > len(best)) {
			best, bestCount = scope, count
		}
	}
	return best
}

func isPrefix(prefix, of []string) bool {
	if len(prefix) > len(of) {
		return false
	}
	for i := range prefix {
		if normalize(prefix[i]) != normalize(of[i]) {
			return false
		}
	}
	return true
}

// paramPattern matches a path parameter, {name} or {+name}.
var paramPattern = regexp.MustCompile(`\{\+?([^}]+)\}`)

// normalize returns the scope segment a parameter name stands for, such as project for projectsId, project, or
// project_id. It removes an id suffix and a plural s, and compares the rest.
func normalize(name string) string {
	n := strings.ToLower(name)
	for _, suffix := range []string{"_id", "id"} {
		n = strings.TrimSuffix(n, suffix)
	}
	return strings.TrimSuffix(n, "s")
}

// singular returns a segment's placeholder, such as project for projects.
func singular(segment string) string {
	return strings.TrimSuffix(segment, "s")
}

// scopeParam returns the scope placeholder a parameter fills, such as {project}, or "".
func scopeParam(param string, scope []string) string {
	for _, segment := range scope {
		if normalize(param) == normalize(segment) {
			return "{" + singular(segment) + "}"
		}
	}
	return ""
}

// template turns a path with raw parameters into one with the scope's placeholders and {name}. A parameter that is
// neither is an error.
func template(path string, nameParam string, scope []string) (string, error) {
	var bad []string
	out := paramPattern.ReplaceAllStringFunc(path, func(match string) string {
		param := paramPattern.FindStringSubmatch(match)[1]
		if param == nameParam {
			return "{name}"
		}
		if placeholder := scopeParam(param, scope); placeholder != "" {
			return placeholder
		}
		bad = append(bad, param)
		return match
	})
	if len(bad) > 0 {
		return "", fmt.Errorf("its path needs %s, which isn't in the scope (%s)", strings.Join(bad, ", "), strings.Join(scope, ", "))
	}
	return strings.TrimPrefix(out, "/"), nil
}

// lastParam returns a path's last parameter.
func lastParam(path string) string {
	all := paramPattern.FindAllStringSubmatch(path, -1)
	if len(all) == 0 {
		return ""
	}
	return all[len(all)-1][1]
}

// scopeSegmentsOf returns the collection names before each parameter of a path except the last, such as projects and
// locations for projects/{projectsId}/locations/{locationsId}/services/{servicesId}.
func scopeSegmentsOf(path string) []string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	out := []string{}
	for i := 1; i < len(parts); i++ {
		if paramPattern.MatchString(parts[i]) && !paramPattern.MatchString(parts[i-1]) {
			out = append(out, parts[i-1])
		}
	}
	if len(out) > 0 {
		out = out[:len(out)-1]
	}
	return out
}

// serviceName turns an API title into the service part of type names: Cloud Pub/Sub API is PubSub, and Cloud
// Storage JSON API is Storage.
func serviceName(title string) string {
	drop := map[string]bool{"cloud": true, "api": true, "apis": true, "json": true, "admin": true, "google": true, "rest": true, "service": true, "amazon": true, "aws": true}
	out := ""
	for _, word := range strings.Fields(title) {
		if drop[strings.ToLower(word)] {
			continue
		}
		for _, part := range strings.FieldsFunc(word, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			out += strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return out
}

// kindName turns a collection name into a kind, such as Bucket for buckets and WorkerPool for workerPools.
func kindName(collection string) string {
	name := collection
	switch {
	case strings.HasSuffix(name, "ies"):
		name = strings.TrimSuffix(name, "ies") + "y"
	case strings.HasSuffix(name, "sses"), strings.HasSuffix(name, "xes"), strings.HasSuffix(name, "ches"), strings.HasSuffix(name, "shes"):
		name = strings.TrimSuffix(name, "es")
	case strings.HasSuffix(name, "s") && !strings.HasSuffix(name, "ss"):
		name = strings.TrimSuffix(name, "s")
	}
	if name == "" {
		return name
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// describedReadOnly reports whether a description says the cloud sets the field, as Google's do with Output only.
func describedReadOnly(description string) bool {
	d := strings.ToLower(first(description, 400))
	return strings.HasPrefix(d, "output only") || strings.Contains(d, "[output only]") || strings.Contains(d, "output only.")
}

// describedImmutable reports whether a description says the field can't change after create.
func describedImmutable(description string) bool {
	return strings.Contains(strings.ToLower(first(description, 400)), "immutable")
}

// describedRequired reports whether a description says a field is required, as Google's do with Required.
func describedRequired(description string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(description)), "required.")
}

func first(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "\n"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

type set map[string]bool

func (s set) add(v string) { s[v] = true }
func (s set) sorted() []string {
	out := []string{}
	for v, on := range s {
		if on {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

func toMap(v any) map[string]any {
	data, _ := json.Marshal(v)
	out := map[string]any{}
	_ = json.Unmarshal(data, &out)
	return out
}

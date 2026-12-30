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

package rest

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// IdentifierSeparator joins the values of a primary identifier, such as my-instance|my-database.
const IdentifierSeparator = "|"

// values are what a path template takes, by placeholder: the scope's values, such as project, the parents', such as
// instance, and name.
type values map[string]string

// Expand returns a template with its placeholders filled, such as projects/{project}/topics/{name}.
func (v values) expand(template string, escape func(string) string) string {
	pairs := []string{}
	for k, value := range v {
		pairs = append(pairs, "{"+k+"}", escape(value))
	}
	return strings.NewReplacer(pairs...).Replace(template)
}

func plain(s string) string { return s }

// setQuery sets query parameters from their templates. One that comes out empty is left out, such as
// ignoreWarnings: "{ignoreWarnings}" when the template doesn't set the Radius-only property ignoreWarnings.
func (v values) setQuery(query url.Values, templates map[string]string) {
	for name, template := range templates {
		if value := v.expand(template, plain); value != "" {
			query.Set(name, value)
		}
	}
}

// withRadiusOnly adds the resource's Radius-only properties to the values, so a query parameter can hold one.
func (h *Handler) withRadiusOnly(ctx context.Context, v values) values {
	set := cloudresource.RadiusOnly(ctx)
	for _, name := range h.schema.RadiusOnlyPaths() {
		v[name] = ""
		if value := set[name]; value != nil {
			v[name] = fmt.Sprint(value)
		}
	}
	return v
}

// parents returns the properties of the primary identifier before the resource's own name, such as instance for a
// database. They are placeholders in the type's paths.
func (h *Handler) parents() []string {
	out := []string{}
	for _, pointer := range h.schema.PrimaryIdentifier {
		out = append(out, pointer[strings.LastIndex(pointer, "/")+1:])
	}
	if len(out) == 0 {
		return out
	}
	return out[:len(out)-1]
}

// idField returns the property that holds the resource's own name: the last one of the primary identifier.
func (h *Handler) idField() string {
	n := len(h.schema.PrimaryIdentifier)
	if n == 0 {
		return "name"
	}
	pointer := h.schema.PrimaryIdentifier[n-1]
	return pointer[strings.LastIndex(pointer, "/")+1:]
}

// valuesOf returns the values of a resource's paths. The parents and the name come from the identifier, or, when the
// cloud picks the name and there is no identifier yet, the parents come from the properties.
func (h *Handler) valuesOf(scope cloudresource.Scope, identifier string, properties map[string]any) values {
	v := values{"name": ""}
	for _, segment := range scope.Segments {
		v[strings.TrimSuffix(segment.Type, "s")] = segment.Name
	}
	parents := h.parents()
	if identifier != "" {
		parts := strings.SplitN(identifier, IdentifierSeparator, len(parents)+1)
		v["name"] = parts[len(parts)-1]
		for i, part := range parts[:len(parts)-1] {
			v[parents[i]] = part
		}
		return v
	}
	defaults := h.schema.WithDefaults(properties, scope)
	for _, parent := range parents {
		if value, ok := defaults[parent]; ok && value != nil {
			v[parent] = fmt.Sprint(value)
		}
	}
	return v
}

// identifier joins the parents' values and the name.
func (h *Handler) identifier(v values, name string) string {
	parts := []string{}
	for _, parent := range h.parents() {
		parts = append(parts, v[parent])
	}
	return strings.Join(append(parts, name), IdentifierSeparator)
}

// identifierIn returns the identifier of a resource the API returned, or "" when it shows no name. A full name, such
// as projects/p/locations/l/agents/a/intents/i, holds the parents too.
func (h *Handler) identifierIn(body map[string]any, v values) string {
	if h.api().FullName {
		full, _ := body["name"].(string)
		return h.identifierInName(full, v)
	}
	name, ok := h.fromAPI(body, v)[h.idField()]
	if !ok || name == nil || fmt.Sprint(name) == "" {
		return ""
	}
	return h.identifier(v, fmt.Sprint(name))
}

var placeholder = regexp.MustCompile(`\\\{([A-Za-z0-9_]+)\\\}`)

// identifierInName reads the identifier from a full resource name, by the type's resource path.
func (h *Handler) identifierInName(full string, v values) string {
	if full == "" {
		return ""
	}
	names := []string{}
	pattern := placeholder.ReplaceAllStringFunc(regexp.QuoteMeta(h.api().ResourcePath), func(match string) string {
		names = append(names, placeholder.FindStringSubmatch(match)[1])
		if names[len(names)-1] == "name" {
			// The name itself may have slashes.
			return `(.+)`
		}
		return `([^/]+)`
	})
	found := regexp.MustCompile("^(?:.*/)?" + pattern + "$").FindStringSubmatch(full)
	if found == nil {
		return h.identifier(v, full[strings.LastIndex(full, "/")+1:])
	}
	in := values{}
	for k, value := range v {
		in[k] = value
	}
	for i, name := range names {
		in[name] = found[i+1]
		if parent, err := url.PathUnescape(found[i+1]); err == nil && name != "name" {
			// A parent with a slash, such as a metric, is escaped in the full name.
			in[name] = parent
		}
	}
	return h.identifier(in, in["name"])
}

// path returns a call's path from its template. A type whose API takes the full name in the path, as v1/{+name}, can have
// a name with slashes, such as a metric's custom.googleapis.com/orders, which stay as they are. A parent's slashes are
// escaped, since the API couldn't tell where the parent ends.
func (h *Handler) path(template string, v values) string {
	if h.api().FullName {
		template = strings.ReplaceAll(template, "{name}", escapeSegments(v["name"]))
	}
	return strings.TrimPrefix(strings.Trim(h.api().BasePath, "/")+"/"+v.expand(template, url.PathEscape), "/")
}

// escapeSegments escapes each segment of a name with slashes. A name with an empty segment, or one of dots, which could
// lead to another resource's path, is escaped as a whole.
func escapeSegments(name string) string {
	segments := strings.Split(name, "/")
	for i, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return url.PathEscape(name)
		}
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

func (h *Handler) host(v values) string {
	if h.api().GlobalHost != "" && (v["location"] == "global" || !strings.Contains(h.api().ResourcePath, "{location}")) {
		return h.api().GlobalHost
	}
	return v.expand(h.api().Host, plain)
}

// fullName returns the resource's full name, the resource path with its values.
func (h *Handler) fullName(v values) string {
	return v.expand(h.api().ResourcePath, plain)
}

// fieldAt returns the value at a dotted path, such as datasetReference.datasetId.
func fieldAt(body map[string]any, path string) (any, bool) {
	var current any = body
	for _, part := range strings.Split(path, ".") {
		m, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		if current, ok = m[part]; !ok {
			return nil, false
		}
	}
	return current, true
}

// textAt returns the string at a dotted path, or "".
func textAt(body map[string]any, path string) string {
	value, _ := fieldAt(body, path)
	text, _ := value.(string)
	return text
}

// setField sets the value at a dotted path, making the objects on the way.
func setField(body map[string]any, path string, value any) {
	parts := strings.Split(path, ".")
	for _, part := range parts[:len(parts)-1] {
		next, ok := body[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			body[part] = next
		}
		body = next
	}
	body[parts[len(parts)-1]] = value
}

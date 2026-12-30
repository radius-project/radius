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

package spec

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/plugin/rest"
)

// Google's Discovery format: https://developers.google.com/discovery/v1/reference/apis.
type discoveryDocument struct {
	Title       string                        `json:"title"`
	RootURL     string                        `json:"rootUrl"`
	ServicePath string                        `json:"servicePath"`
	Schemas     map[string]*discoverySchema   `json:"schemas"`
	Resources   map[string]*discoveryResource `json:"resources"`
}

type discoverySchema struct {
	Ref                  string                      `json:"$ref"`
	Type                 string                      `json:"type"`
	Format               string                      `json:"format"`
	Description          string                      `json:"description"`
	Enum                 []string                    `json:"enum"`
	Pattern              string                      `json:"pattern"`
	ReadOnly             bool                        `json:"readOnly"`
	Properties           map[string]*discoverySchema `json:"properties"`
	AdditionalProperties *discoverySchema            `json:"additionalProperties"`
	Items                *discoverySchema            `json:"items"`
	Annotations          struct {
		Required []string `json:"required"`
	} `json:"annotations"`
}

type discoveryResource struct {
	Methods   map[string]*discoveryMethod   `json:"methods"`
	Resources map[string]*discoveryResource `json:"resources"`
}

type discoveryMethod struct {
	ID         string                         `json:"id"`
	Path       string                         `json:"path"`
	FlatPath   string                         `json:"flatPath"`
	HTTPMethod string                         `json:"httpMethod"`
	Parameters map[string]*discoveryParameter `json:"parameters"`
	Request    *struct {
		Ref string `json:"$ref"`
	} `json:"request"`
	Response *struct {
		Ref string `json:"$ref"`
	} `json:"response"`
}

type discoveryParameter struct {
	Location string `json:"location"`
	Required bool   `json:"required"`
}

func (m *discoveryMethod) request() string {
	if m == nil || m.Request == nil {
		return ""
	}
	return m.Request.Ref
}

func (m *discoveryMethod) response() string {
	if m == nil || m.Response == nil {
		return ""
	}
	return m.Response.Ref
}

var versionSegment = regexp.MustCompile(`^v\d+[a-z0-9]*$`)

// split returns a method's base path and its path under it, from flatPath, whose parameters name each segment.
func (d *discoveryDocument) split(m *discoveryMethod) (string, string) {
	path := m.FlatPath
	if path == "" {
		path = m.Path
	}
	path = strings.TrimPrefix(path, "/")
	if base := strings.Trim(d.ServicePath, "/"); base != "" {
		return base, path
	}
	if first, rest, ok := strings.Cut(path, "/"); ok && versionSegment.MatchString(first) {
		return first, rest
	}
	return "", path
}

func readDiscovery(data []byte, service string) (*Document, error) {
	d := &discoveryDocument{}
	if err := json.Unmarshal(data, d); err != nil {
		return nil, fmt.Errorf("the Discovery document is not valid: %w", err)
	}
	if d.RootURL == "" {
		return nil, fmt.Errorf("the Discovery document has no rootUrl")
	}
	doc := &Document{Format: "discovery", Title: d.Title, Service: service}
	if doc.Service == "" {
		doc.Service = serviceName(d.Title)
	}
	var walk func(prefix string, resources map[string]*discoveryResource)
	walk = func(prefix string, resources map[string]*discoveryResource) {
		keys := []string{}
		for k := range resources {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, key := range keys {
			r := resources[key]
			full := strings.TrimPrefix(prefix+"."+key, ".")
			if c := d.candidate(full, key, r); c != nil {
				doc.Candidates = append(doc.Candidates, c)
			}
			walk(full, r.Resources)
		}
	}
	walk("", d.Resources)
	markNested(doc.Candidates)
	return doc, nil
}

// operation reports whether a schema is an operation resource Radius can poll: Google's {name, done, error,
// response}, which needs no settings, or one whose status field ends at DONE, such as Cloud SQL's and Compute
// Engine's, which longRunning describes.
func (d *discoveryDocument) operation(ref string) (*rest.LongRunningAPI, bool) {
	s := d.Schemas[ref]
	if s == nil {
		return nil, false
	}
	_, done := s.Properties["done"]
	_, name := s.Properties["name"]
	if done && name {
		return nil, true
	}
	status := s.Properties["status"]
	if status == nil || !slices.Contains(status.Enum, "DONE") || !name {
		return nil, false
	}
	lr := &rest.LongRunningAPI{StatusField: "status", DoneValue: "DONE", ErrorsField: "error"}
	if link := s.Properties["selfLink"]; link != nil && link.Type == "string" {
		lr.LinkField = "selfLink"
	}
	if e := s.Properties["error"]; e != nil {
		if errs := d.resolve(e).Properties["errors"]; errs != nil && errs.Type == "array" {
			lr.ErrorsField = "error.errors"
		}
	}
	return lr, true
}

// resolve follows a $ref.
func (d *discoveryDocument) resolve(s *discoverySchema) *discoverySchema {
	if s.Ref != "" && d.Schemas[s.Ref] != nil {
		return d.Schemas[s.Ref]
	}
	return s
}

// isEmpty reports whether a response carries nothing, such as Empty.
func (d *discoveryDocument) isEmpty(ref string) bool {
	return ref == "" || d.Schemas[ref] == nil || len(d.Schemas[ref].Properties) == 0
}

// candidate returns the resource whose get returns a schema, or nil when the collection has no get.
func (d *discoveryDocument) candidate(full, key string, r *discoveryResource) *Candidate {
	get := r.Methods["get"]
	if get == nil || get.response() == "" || d.Schemas[get.response()] == nil || len(d.Schemas[get.response()].Properties) == 0 {
		return nil
	}
	kind := get.response()
	_, getPath := d.split(get)
	c := &Candidate{Kind: kindFromSchema(kind, key), Resource: full, ScopeSegments: scopeSegmentsOf(getPath), path: getPath}
	create := r.Methods["create"]
	if create == nil {
		create = r.Methods["insert"]
	}
	del := r.Methods["delete"]
	style := rest.OperationNone
	switch {
	case create == nil:
		c.Reason = "the API has no create"
	case del == nil:
		c.Reason = "the API has no delete"
	case create.request() == "":
		c.Reason = "its create takes no resource in the body"
	case create.request() != kind:
		c.Reason = fmt.Sprintf("its create takes a %s, not the resource", create.request())
	}
	if c.Reason != "" {
		return c
	}
	var longRunning *rest.LongRunningAPI
	for _, m := range []*discoveryMethod{create, r.Methods["patch"], r.Methods["update"], del} {
		if m == nil {
			continue
		}
		ref := m.response()
		if ref == kind || d.isEmpty(ref) {
			continue
		}
		lr, ok := d.operation(ref)
		if !ok {
			c.Reason = fmt.Sprintf("its %s returns a %s, which reports progress in a way Radius doesn't support yet", m.HTTPMethod, ref)
			return c
		}
		style, longRunning = rest.OperationLongRunning, lr
	}
	c.build = func(typeName string, scope []string) (*rest.Schema, error) {
		s, err := d.build(typeName, kind, r, create, del, style, scope)
		if s != nil {
			s.API.LongRunning = longRunning
		}
		return s, err
	}
	return c
}

func (d *discoveryDocument) build(typeName, kind string, r *discoveryResource, create, del *discoveryMethod, style rest.OperationStyle, scope []string) (*rest.Schema, error) {
	get := r.Methods["get"]
	base, getPath := d.split(get)
	nameParam := lastParam(getPath)
	resourcePath, err := template(getPath, nameParam, scope)
	if err != nil {
		return nil, err
	}
	s := &rest.Schema{}
	s.TypeName = typeName
	s.Description = firstLine(d.Schemas[kind].Description)
	s.PrimaryIdentifier = []string{"/properties/name"}
	api := &s.API
	api.Host = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(d.RootURL, "https://"), "http://"), "/")
	api.BasePath = base
	api.ResourcePath = resourcePath
	api.Operation = style
	// A path that takes the full resource name, such as v1/{+name}, means the API's name field holds it too.
	api.FullName = strings.Contains(get.Path, "{+")

	_, createPath := d.split(create)
	collectionTemplate := ""
	if i := strings.LastIndex(resourcePath, "/"); i >= 0 {
		collectionTemplate = resourcePath[:i]
	}
	createTemplate, err := template(createPath, nameParam, scope)
	if err != nil {
		return nil, fmt.Errorf("its create: %w", err)
	}
	api.Create.Method = create.HTTPMethod
	switch createTemplate {
	case resourcePath:
		api.Create.Target = rest.CreateOnResource
	case collectionTemplate:
		api.Create.Target = rest.CreateOnCollection
		api.CollectionPath = collectionTemplate
	default:
		return nil, fmt.Errorf("its create goes to %s, not the resource or its collection", createPath)
	}
	kindSchema := d.Schemas[kind]
	for _, name := range sortedKeys(create.Parameters) {
		p := create.Parameters[name]
		if p.Location != "query" {
			continue
		}
		lower := strings.ToLower(name)
		switch {
		case scopeParam(name, scope) != "":
			if p.Required {
				if api.Create.Query == nil {
					api.Create.Query = map[string]string{}
				}
				api.Create.Query[name] = scopeParam(name, scope)
			}
		case api.Create.Target == rest.CreateOnCollection && api.Create.IDParam == "" && strings.HasSuffix(lower, "id") && lower != "requestid":
			api.Create.IDParam = name
		case p.Required:
			return nil, fmt.Errorf("its create needs the query parameter %s, which Radius can't fill", name)
		}
	}
	if api.Create.Target == rest.CreateOnCollection && api.Create.IDParam == "" && kindSchema.Properties["name"] == nil {
		return nil, fmt.Errorf("the cloud picks the resource's name, which Radius doesn't support yet")
	}

	// An update is a PATCH, with a field mask or as a merge patch, or a PUT of the whole resource.
	if patch := r.Methods["patch"]; patch != nil {
		api.Update.Method = http.MethodPatch
		api.Update.Mask = rest.MaskNone
		if _, ok := patch.Parameters["updateMask"]; ok {
			api.Update.Mask = rest.MaskInQuery
		} else if request := d.Schemas[patch.request()]; patch.request() != kind && request != nil {
			if request.Properties["updateMask"] == nil {
				return nil, fmt.Errorf("its patch takes a %s, which isn't the resource", patch.request())
			}
			api.Update.Mask = rest.MaskInBody
			for _, field := range sortedKeys(request.Properties) {
				if request.Properties[field].Ref == kind {
					api.Update.BodyField = field
				}
			}
		}
	} else if update := r.Methods["update"]; update != nil && update.request() == kind {
		api.Update.Method = http.MethodPut
		api.Update.Mask = rest.MaskNone
	}

	if list := r.Methods["list"]; list != nil && d.Schemas[list.response()] != nil {
		for _, field := range sortedKeys(d.Schemas[list.response()].Properties) {
			p := d.Schemas[list.response()].Properties[field]
			if p.Type == "array" && p.Items != nil && p.Items.Ref == kind {
				api.ListField = field
			}
		}
		if api.CollectionPath == "" {
			api.CollectionPath = collectionTemplate
		}
	}

	// The fields, and what their descriptions say about them.
	conv := &discoveryConverter{doc: d, definitions: map[string]any{}, readOnly: set{}, writeOnly: set{}, createOnly: set{}, createID: create.ID}
	properties := map[string]any{}
	required := []string{}
	for _, name := range sortedKeys(kindSchema.Properties) {
		p := kindSchema.Properties[name]
		properties[name] = conv.convert(p)
		conv.rules(p, "/properties/"+name, []string{})
		if describedRequired(p.Description) || slices.Contains(p.Annotations.Required, create.ID) {
			required = append(required, name)
		}
	}
	if !slices.Contains(required, "name") {
		required = append(required, "name")
	}
	if properties["name"] == nil {
		properties["name"] = map[string]any{"type": "string", "description": "The resource's name."}
	}
	conv.readOnly["/properties/name"] = false
	if api.FullName {
		// The handler shows the full resource name in id, which other resources reference.
		if properties["id"] == nil {
			properties["id"] = map[string]any{"type": "string", "description": "The resource's full name, such as projects/p/topics/t."}
		}
		conv.readOnly.add("/properties/id")
	}
	conv.createOnly.add("/properties/name")
	if api.Update.Method == "" {
		for name := range properties {
			conv.createOnly.add("/properties/" + name)
		}
	}
	for pointer, on := range conv.readOnly {
		if on {
			conv.createOnly[pointer] = false
		}
	}
	s.Properties = properties
	if len(conv.definitions) > 0 {
		s.Definitions = conv.definitions
	}
	slices.Sort(required)
	s.Required = required
	s.ReadOnlyProperties = conv.readOnly.sorted()
	s.WriteOnlyProperties = conv.writeOnly.sorted()
	s.CreateOnlyProperties = conv.createOnly.sorted()
	return s, nil
}

// discoveryConverter turns Discovery schemas into JSON Schemas, collecting the ones they reference as definitions,
// and the pointers of the fields whose descriptions say they are read-only or immutable.
type discoveryConverter struct {
	doc                             *discoveryDocument
	definitions                     map[string]any
	readOnly, writeOnly, createOnly set
	createID                        string
}

func (c *discoveryConverter) convert(s *discoverySchema) map[string]any {
	if s == nil {
		return map[string]any{}
	}
	if s.Ref != "" {
		if _, done := c.definitions[s.Ref]; !done && c.doc.Schemas[s.Ref] != nil {
			c.definitions[s.Ref] = map[string]any{}
			c.definitions[s.Ref] = c.convert(&discoverySchema{
				Type: c.doc.Schemas[s.Ref].Type, Description: c.doc.Schemas[s.Ref].Description,
				Properties: c.doc.Schemas[s.Ref].Properties, AdditionalProperties: c.doc.Schemas[s.Ref].AdditionalProperties,
				Items: c.doc.Schemas[s.Ref].Items, Enum: c.doc.Schemas[s.Ref].Enum, Format: c.doc.Schemas[s.Ref].Format,
			})
		}
		out := map[string]any{"$ref": "#/definitions/" + s.Ref}
		if s.Description != "" {
			out["description"] = firstLine(s.Description)
		}
		return out
	}
	out := map[string]any{}
	if s.Type != "" && s.Type != "any" {
		out["type"] = s.Type
	}
	if s.Format != "" {
		out["format"] = s.Format
	}
	if s.Description != "" {
		out["description"] = firstLine(s.Description)
	}
	if len(s.Enum) > 0 {
		out["enum"] = s.Enum
	}
	if s.Pattern != "" {
		out["pattern"] = s.Pattern
	}
	if s.Items != nil {
		out["items"] = c.convert(s.Items)
	}
	if len(s.Properties) > 0 {
		props := map[string]any{}
		required := []string{}
		for _, name := range sortedKeys(s.Properties) {
			props[name] = c.convert(s.Properties[name])
			if describedRequired(s.Properties[name].Description) {
				required = append(required, name)
			}
		}
		out["properties"] = props
		out["type"] = "object"
		if len(required) > 0 {
			out["required"] = required
		}
	}
	if s.AdditionalProperties != nil {
		out["type"] = "object"
		out["additionalProperties"] = c.convert(s.AdditionalProperties)
	}
	return out
}

// rules records what a field's description says, at pointer, and walks into its fields.
func (c *discoveryConverter) rules(s *discoverySchema, pointer string, stack []string) {
	if s == nil {
		return
	}
	if s.ReadOnly || describedReadOnly(s.Description) {
		c.readOnly.add(pointer)
		return
	}
	if describedImmutable(s.Description) {
		c.createOnly.add(pointer)
	}
	target := s
	if s.Ref != "" {
		if slices.Contains(stack, s.Ref) || c.doc.Schemas[s.Ref] == nil {
			return
		}
		stack = append(stack, s.Ref)
		target = c.doc.Schemas[s.Ref]
	}
	for _, name := range sortedKeys(target.Properties) {
		c.rules(target.Properties[name], pointer+"/"+name, stack)
	}
	if target.Items != nil {
		c.rules(target.Items, pointer+"/*", stack)
	}
	if target.AdditionalProperties != nil {
		c.rules(target.AdditionalProperties, pointer+"/*", stack)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

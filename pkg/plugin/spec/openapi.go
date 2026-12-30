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
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/radius-project/radius/pkg/plugin/bicep"
	"github.com/radius-project/radius/pkg/plugin/rest"
)

const componentsPrefix = "#/components/schemas/"

func readOpenAPI(data []byte, service string) (*Document, error) {
	loader := openapi3.NewLoader()
	loader.IsExternalRefsAllowed = false
	doc, err := loader.LoadFromData(data)
	if err != nil {
		return nil, fmt.Errorf("the OpenAPI document is not valid: %w", err)
	}
	title := ""
	if doc.Info != nil {
		title = doc.Info.Title
	}
	out := &Document{Format: "openapi", Title: title, Service: service}
	if out.Service == "" {
		out.Service = serviceName(title)
	}
	paths := doc.Paths.InMatchingOrder()
	slices.Sort(paths)
	for _, path := range paths {
		item := doc.Paths.Find(path)
		if item == nil || item.Get == nil || !strings.HasSuffix(path, "}") {
			continue
		}
		response := responseSchema(item.Get)
		if response == nil {
			continue
		}
		component := response.Ref
		envelope := ""
		if !strings.HasPrefix(component, componentsPrefix) && response.Value != nil {
			for _, name := range sortedKeys(response.Value.Properties) {
				if ref := response.Value.Properties[name].Ref; strings.HasPrefix(ref, componentsPrefix) {
					component, envelope = ref, name
					break
				}
			}
		}
		kind := strings.TrimPrefix(component, componentsPrefix)
		if kind == component || doc.Components.Schemas[kind] == nil {
			continue
		}
		c := &Candidate{Kind: strings.ToUpper(kind[:1]) + kind[1:], Resource: path, ScopeSegments: scopeSegmentsOf(path), path: path}
		parent := path[:strings.LastIndex(path, "/")]
		parentItem := doc.Paths.Find(parent)
		switch {
		case item.Delete == nil:
			c.Reason = "the API has no delete"
		case item.Put == nil && item.Post == nil && (parentItem == nil || parentItem.Post == nil):
			c.Reason = "the API has no create"
		}
		if c.Reason == "" {
			c.build = func(typeName string, scope []string) (*rest.Schema, error) {
				return buildOpenAPI(out, doc, typeName, path, kind, envelope, scope)
			}
		}
		out.Candidates = append(out.Candidates, c)
	}
	return out, nil
}

func buildOpenAPI(document *Document, doc *openapi3.T, typeName, path, kind, envelope string, scope []string) (*rest.Schema, error) {
	item := doc.Paths.Find(path)
	component := doc.Components.Schemas[kind]
	nameParam := lastParam(path)
	resource, err := template(path, nameParam, scope, document.PathDefaults)
	if err != nil {
		return nil, err
	}
	resourcePath := resource.path
	collectionTemplate := resourcePath[:strings.LastIndex(resourcePath, "/")]
	identifier := "name"
	if component.Value.Properties["name"] == nil && component.Value.Properties["id"] != nil {
		identifier = "id"
	}

	c := &collector{definitions: map[string]*bicep.Property{}, doc: doc}
	properties := map[string]*bicep.Property{}
	for name, ref := range component.Value.Properties {
		properties[name] = c.convert(ref)
	}
	if properties[identifier] == nil {
		properties[identifier] = &bicep.Property{Type: "string", Description: "The resource's identifier."}
	}

	s := &rest.Schema{}
	s.TypeName = typeName
	s.Description = firstLine(component.Value.Description)
	s.PrimaryIdentifier = []string{"/properties/" + identifier}
	api := &s.API
	api.Host = serverHost(doc)
	if document.Host != "" {
		api.Host = document.Host
	}
	api.ResourcePath = resourcePath
	api.ResponseField = envelope
	if identifier != "name" {
		api.NameField = identifier
	}

	var create *openapi3.Operation
	parentItem := doc.Paths.Find(path[:strings.LastIndex(path, "/")])
	switch {
	case item.Put != nil:
		create, api.Create.Target, api.Create.Method = item.Put, rest.CreateOnResource, http.MethodPut
	case item.Post != nil:
		create, api.Create.Target, api.Create.Method = item.Post, rest.CreateOnResource, http.MethodPost
	default:
		create, api.Create.Target, api.Create.Method = parentItem.Post, rest.CreateOnCollection, http.MethodPost
		api.CollectionPath = collectionTemplate
	}
	createBody := requestSchema(create)
	if create.RequestBody == nil {
		api.Create.NoBody = true
	}
	for _, p := range create.Parameters {
		if p.Value == nil || p.Value.In != "query" {
			continue
		}
		switch {
		case scopeParam(p.Value.Name, scope) != "":
			if p.Value.Required {
				if api.Create.Query == nil {
					api.Create.Query = map[string]string{}
				}
				api.Create.Query[p.Value.Name] = scopeParam(p.Value.Name, scope)
			}
		case api.Create.Target == rest.CreateOnCollection && api.Create.IDParam == "" && strings.HasSuffix(strings.ToLower(p.Value.Name), "id"):
			api.Create.IDParam = p.Value.Name
		case properties[p.Value.Name] != nil:
			api.Create.QueryProperties = append(api.Create.QueryProperties, p.Value.Name)
		case p.Value.Required:
			return nil, fmt.Errorf("its create needs the query parameter %s, which Radius can't fill", p.Value.Name)
		}
	}
	if api.Create.Target == rest.CreateOnCollection && api.Create.IDParam == "" && (createBody == nil || createBody.Properties[identifier] == nil) {
		return nil, fmt.Errorf("the cloud picks the resource's name, which Radius doesn't support yet")
	}

	// A list is a GET whose response holds an array of the resource.
	for _, other := range doc.Paths.InMatchingOrder() {
		otherItem := doc.Paths.Find(other)
		if other == path || otherItem.Get == nil {
			continue
		}
		if response := responseSchema(otherItem.Get); response != nil {
			if field := fieldOf(response, kind, true); field != "" {
				if t, err := template(other, "", scope, document.PathDefaults); err == nil && t.path == collectionTemplate {
					api.ListField, api.CollectionPath = field, t.path
					break
				}
			}
		}
	}

	readOnly, writeOnly, createOnly := set{}, set{}, set{}
	c.flags(component, "/properties", readOnly, writeOnly, map[string]bool{})
	readOnly["/properties/"+identifier] = false
	createOnly.add("/properties/" + identifier)
	switch {
	case item.Patch != nil:
		api.Update.Method, api.Update.Mask = http.MethodPatch, rest.MaskNone
		for _, p := range item.Patch.Parameters {
			if p.Value != nil && p.Value.In == "query" && p.Value.Name == "updateMask" {
				api.Update.Mask = rest.MaskInQuery
			}
		}
		updatable := requestSchema(item.Patch)
		for name := range properties {
			if updatable == nil || updatable.Properties[name] == nil {
				createOnly.add("/properties/" + name)
			}
		}
	case item.Put != nil && create != item.Put:
		api.Update.Method, api.Update.Mask = http.MethodPut, rest.MaskNone
	default:
		for name := range properties {
			createOnly.add("/properties/" + name)
		}
	}
	for pointer, on := range readOnly {
		if on {
			createOnly[pointer] = false
		}
	}

	required := set{identifier: true}
	if createBody != nil {
		for _, name := range createBody.Required {
			if properties[name] != nil && !readOnly["/properties/"+name] {
				required.add(name)
			}
		}
	}

	// A status field whose values end in SUCCEEDED and FAILED shows an operation's progress.
	if state := component.Value.Properties["state"]; state != nil && state.Value != nil && len(state.Value.Enum) > 0 {
		status := &rest.StatusAPI{Field: "state"}
		for _, v := range state.Value.Enum {
			value := fmt.Sprint(v)
			switch {
			case strings.HasSuffix(value, "SUCCEEDED") && !strings.HasPrefix(value, "DELETE"):
				status.Succeeded = append(status.Succeeded, value)
			case strings.HasSuffix(value, "FAILED") && !strings.HasPrefix(value, "DELETE"):
				status.Failed = append(status.Failed, value)
			}
		}
		if len(status.Succeeded) > 0 {
			api.Operation, api.Status = rest.OperationStatus, status
		}
	}

	s.Properties = toMap(properties)
	for _, p := range resource.parents {
		readOnly.clear("/properties/" + p.property)
		createOnly.add("/properties/" + p.property)
	}
	s.Required = addParents(s, resource, s.Properties, required.sorted())
	slices.Sort(s.Required)
	s.Metadata.IdentityScope = identityScope(resourcePath, scope)
	s.ReadOnlyProperties = readOnly.sorted()
	s.WriteOnlyProperties = writeOnly.sorted()
	s.CreateOnlyProperties = createOnly.sorted()
	if len(c.definitions) > 0 {
		s.Definitions = toMap(c.definitions)
	}
	return s, nil
}

// collector converts OpenAPI schemas, collecting the component schemas they reference as definitions.
type collector struct {
	doc         *openapi3.T
	definitions map[string]*bicep.Property
}

func (c *collector) convert(ref *openapi3.SchemaRef) *bicep.Property {
	if ref == nil {
		return &bicep.Property{}
	}
	if name, ok := strings.CutPrefix(ref.Ref, componentsPrefix); ok {
		if _, done := c.definitions[name]; !done {
			c.definitions[name] = &bicep.Property{}
			converted := c.inline(ref.Value)
			*c.definitions[name] = *converted
		}
		return &bicep.Property{Ref: "#/definitions/" + name}
	}
	return c.inline(ref.Value)
}

func (c *collector) inline(v *openapi3.Schema) *bicep.Property {
	if v == nil {
		return &bicep.Property{}
	}
	if len(v.AllOf) == 1 {
		p := c.convert(v.AllOf[0])
		if v.Description != "" && p.Ref == "" {
			p.Description = firstLine(v.Description)
		}
		return p
	}
	p := &bicep.Property{Format: v.Format, Description: firstLine(v.Description), Pattern: v.Pattern}
	if v.Type != nil && len(v.Type.Slice()) > 0 {
		p.Type = v.Type.Slice()[0]
	}
	for _, e := range v.Enum {
		p.Enum = append(p.Enum, fmt.Sprint(e))
	}
	if p.Type == "array" {
		p.Items = c.convert(v.Items)
	}
	if len(v.Properties) > 0 {
		p.Type = "object"
		p.Properties = map[string]*bicep.Property{}
		for name, ref := range v.Properties {
			p.Properties[name] = c.convert(ref)
		}
		p.Required = slices.Clone(v.Required)
	}
	if v.AdditionalProperties.Schema != nil {
		p.Type = "object"
		p.AdditionalProperties = c.convert(v.AdditionalProperties.Schema)
	}
	return p
}

// flags walks a schema and records the pointers of readOnly and writeOnly properties, through references.
func (c *collector) flags(ref *openapi3.SchemaRef, pointer string, readOnly, writeOnly set, visiting map[string]bool) {
	if ref == nil || ref.Value == nil {
		return
	}
	if ref.Ref != "" {
		if visiting[ref.Ref] {
			return
		}
		visiting[ref.Ref] = true
		defer delete(visiting, ref.Ref)
	}
	v := ref.Value
	for _, sub := range v.AllOf {
		c.flags(sub, pointer, readOnly, writeOnly, visiting)
	}
	for name, sub := range v.Properties {
		child := pointer + "/" + name
		if sub.Value != nil && sub.Value.ReadOnly {
			readOnly.add(child)
			continue
		}
		if sub.Value != nil && sub.Value.WriteOnly {
			writeOnly.add(child)
		}
		c.flags(sub, child, readOnly, writeOnly, visiting)
	}
	if v.Items != nil {
		c.flags(v.Items, pointer+"/*", readOnly, writeOnly, visiting)
	}
	if v.AdditionalProperties.Schema != nil {
		c.flags(v.AdditionalProperties.Schema, pointer+"/*", readOnly, writeOnly, visiting)
	}
}

func requestSchema(op *openapi3.Operation) *openapi3.Schema {
	if op == nil || op.RequestBody == nil || op.RequestBody.Value == nil {
		return nil
	}
	media := op.RequestBody.Value.Content.Get("application/json")
	if media == nil || media.Schema == nil {
		return nil
	}
	return media.Schema.Value
}

func responseSchema(op *openapi3.Operation) *openapi3.SchemaRef {
	if op == nil || op.Responses == nil {
		return nil
	}
	for _, status := range []int{http.StatusOK, http.StatusCreated} {
		response := op.Responses.Status(status)
		if response == nil || response.Value == nil {
			continue
		}
		media := response.Value.Content.Get("application/json")
		if media != nil && media.Schema != nil {
			return media.Schema
		}
	}
	return nil
}

// fieldOf returns the field of an envelope that holds the component schema, or its array when list is true, or ""
// when the response is the component itself or holds no such field.
func fieldOf(response *openapi3.SchemaRef, component string, list bool) string {
	if response.Ref == componentsPrefix+component || response.Value == nil {
		return ""
	}
	for name, field := range response.Value.Properties {
		target := field
		if list {
			if field.Value == nil || field.Value.Items == nil {
				continue
			}
			target = field.Value.Items
		}
		if target.Ref == componentsPrefix+component {
			return name
		}
	}
	return ""
}

func serverHost(doc *openapi3.T) string {
	if len(doc.Servers) == 0 {
		return ""
	}
	u, err := url.Parse(doc.Servers[0].URL)
	if err != nil {
		return ""
	}
	return u.Host
}

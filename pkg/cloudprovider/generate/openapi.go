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

package generate

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/radius-project/radius/pkg/cloudprovider/manifest"
	"github.com/radius-project/radius/pkg/cloudprovider/sdk/rest"
)

const componentsPrefix = "#/components/schemas/"

// fromOpenAPI builds one type's schema from an OpenAPI document. It reads the resource's operations to decide how
// the generic REST handler calls them, and the resource's component schema for its properties.
func fromOpenAPI(doc *openapi3.T, spec manifest.OpenAPI, gt manifest.GenerateType) (*rest.Schema, map[string]*Property, error) {
	resourceItem := doc.Paths.Find(gt.Resource)
	if resourceItem == nil {
		return nil, nil, fmt.Errorf("the document has no path %s", gt.Resource)
	}
	var collectionItem *openapi3.PathItem
	if gt.Collection != "" {
		if collectionItem = doc.Paths.Find(gt.Collection); collectionItem == nil {
			return nil, nil, fmt.Errorf("the document has no path %s", gt.Collection)
		}
	}
	component := doc.Components.Schemas[gt.Schema]
	if component == nil || component.Value == nil {
		return nil, nil, fmt.Errorf("the document has no component schema %s", gt.Schema)
	}
	resourcePath, err := placeholders(gt.Resource, gt.Params)
	if err != nil {
		return nil, nil, err
	}
	collectionPath := ""
	if gt.Collection != "" {
		if collectionPath, err = placeholders(gt.Collection, gt.Params); err != nil {
			return nil, nil, err
		}
	}
	identifier := gt.Identifier
	if identifier == "" {
		identifier = "name"
	}

	c := &collector{definitions: map[string]*Property{}, doc: doc}
	properties := map[string]*Property{}
	for name, ref := range component.Value.Properties {
		properties[name] = c.convert(ref)
	}
	if properties[identifier] == nil {
		properties[identifier] = &Property{Type: "string", Description: "The resource's identifier."}
	}

	s := &rest.Schema{}
	s.TypeName = gt.Type
	s.Description = firstLine(component.Value.Description)
	s.PrimaryIdentifier = []string{"/properties/" + identifier}
	api := &s.API
	api.Host = firstOf(gt.Host, spec.Host, serverHost(doc))
	api.ResourcePath = resourcePath
	api.CollectionPath = collectionPath
	if identifier != "name" {
		api.NameField = identifier
	}

	// How a create is sent: on the resource's own path, or on the collection.
	var create *openapi3.Operation
	switch {
	case resourceItem.Put != nil:
		create, api.Create.Target, api.Create.Method = resourceItem.Put, rest.CreateOnResource, http.MethodPut
	case resourceItem.Post != nil:
		create, api.Create.Target, api.Create.Method = resourceItem.Post, rest.CreateOnResource, http.MethodPost
	case collectionItem != nil && collectionItem.Post != nil:
		create, api.Create.Target, api.Create.Method = collectionItem.Post, rest.CreateOnCollection, http.MethodPost
	default:
		return nil, nil, fmt.Errorf("the document has no create of %s: no PUT or POST on %s, and no POST on its collection", gt.Type, gt.Resource)
	}
	createBody := requestSchema(create)
	if create.RequestBody == nil {
		api.Create.NoBody = true
	}
	idParam := paramFor(gt.Params, "name")
	for _, p := range create.Parameters {
		if p.Value == nil || p.Value.In != "query" {
			continue
		}
		if api.Create.Target == rest.CreateOnCollection && p.Value.Name == idParam {
			api.Create.IDParam = p.Value.Name
		} else if properties[p.Value.Name] != nil {
			api.Create.QueryProperties = append(api.Create.QueryProperties, p.Value.Name)
		}
	}
	if api.Create.Target == rest.CreateOnCollection && api.Create.IDParam == "" && (createBody == nil || createBody.Properties[identifier] == nil) {
		s.ServerAssignedName = true
	}

	// What a read returns: the resource, or an envelope with it in one field.
	if response := responseSchema(resourceItem.Get); response != nil {
		api.ResponseField = fieldOf(response, gt.Schema, false)
	}
	if collectionItem != nil {
		if response := responseSchema(collectionItem.Get); response != nil {
			api.ListField = fieldOf(response, gt.Schema, true)
		}
	}

	readOnly := set{}
	writeOnly := set{}
	c.flags(component, propertiesPointer, readOnly, writeOnly, map[string]bool{})
	readOnly.delete("/properties/" + identifier)
	if s.ServerAssignedName {
		readOnly.add("/properties/" + identifier)
	}

	// An update is a PATCH of the resource: a merge patch, or fields named in an updateMask query parameter. The
	// properties a PATCH body can't set, and every property when there is no PATCH, are create-only.
	createOnly := set{}
	if !s.ServerAssignedName {
		createOnly.add("/properties/" + identifier)
	}
	if patch := resourceItem.Patch; patch != nil {
		api.Update.Method = http.MethodPatch
		api.Update.Mask = rest.MaskNone
		for _, p := range patch.Parameters {
			if p.Value != nil && p.Value.In == "query" && p.Value.Name == "updateMask" {
				api.Update.Mask = rest.MaskInQuery
			}
		}
		updatable := requestSchema(patch)
		for name := range properties {
			if updatable == nil || updatable.Properties[name] == nil {
				createOnly.add("/properties/" + name)
			}
		}
	} else {
		for name := range properties {
			createOnly.add("/properties/" + name)
		}
	}
	for pointer := range readOnly {
		createOnly.delete(pointer)
	}

	// Required are the identifier, when the template sets it, and what a create requires that the resource has.
	required := set{}
	if !s.ServerAssignedName {
		required.add(identifier)
	}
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
			if component.Value.Properties["error"] != nil {
				status.ErrorField = "error"
			}
		}
	}

	s.Required = required.sorted()
	s.ReadOnlyProperties = readOnly.sorted()
	s.WriteOnlyProperties = writeOnly.sorted()
	s.CreateOnlyProperties = createOnly.sorted()
	return s, c.definitions, finish(s, properties, c.definitions)
}

// finish puts the properties and definitions on the schema, in the JSON form the schema file holds.
func finish(s *rest.Schema, properties map[string]*Property, definitions map[string]*Property) error {
	var err error
	if s.Properties, err = toMap(properties); err != nil {
		return err
	}
	if len(definitions) > 0 {
		s.Definitions, err = toMap(definitions)
	}
	return err
}

// collector converts OpenAPI schemas, collecting the component schemas they reference as definitions.
type collector struct {
	doc         *openapi3.T
	definitions map[string]*Property
}

func (c *collector) convert(ref *openapi3.SchemaRef) *Property {
	if ref == nil {
		return &Property{}
	}
	if name, ok := strings.CutPrefix(ref.Ref, componentsPrefix); ok {
		if _, done := c.definitions[name]; !done {
			c.definitions[name] = &Property{}
			converted := c.inline(ref.Value)
			*c.definitions[name] = *converted
		}
		return &Property{Ref: "#/definitions/" + name}
	}
	return c.inline(ref.Value)
}

func (c *collector) inline(v *openapi3.Schema) *Property {
	if v == nil {
		return &Property{}
	}
	if len(v.AllOf) == 1 {
		p := c.convert(v.AllOf[0])
		if v.Description != "" && p.Ref == "" {
			p.Description = firstLine(v.Description)
		}
		return p
	}
	p := &Property{Format: v.Format, Description: firstLine(v.Description), Pattern: v.Pattern}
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
		p.Properties = map[string]*Property{}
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

var paramPattern = regexp.MustCompile(`\{([^}]+)\}`)

// placeholders turns a document path into a template, such as /v2/project/{projectId}/regions/{region}/bucket/{bucketName}
// into v2/project/{project}/regions/{region}/bucket/{name}.
func placeholders(path string, params map[string]string) (string, error) {
	var missing []string
	out := paramPattern.ReplaceAllStringFunc(path, func(match string) string {
		param := match[1 : len(match)-1]
		placeholder, ok := params[param]
		if !ok {
			missing = append(missing, param)
			return match
		}
		return "{" + placeholder + "}"
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("params maps no placeholder for the path parameters %s of %s", strings.Join(missing, ", "), path)
	}
	return strings.TrimPrefix(out, "/"), nil
}

func paramFor(params map[string]string, placeholder string) string {
	for param, p := range params {
		if p == placeholder {
			return param
		}
	}
	return ""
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

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "\n"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

type set map[string]bool

func (s set) add(v string)    { s[v] = true }
func (s set) delete(v string) { delete(s, v) }
func (s set) sorted() []string {
	out := []string{}
	for v := range s {
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

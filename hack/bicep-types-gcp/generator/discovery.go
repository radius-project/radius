/*
Copyright 2023 The Radius Authors.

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

package generator

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"

	"github.com/radius-project/radius/hack/bicep-types-gcp/schema"
)

// discoveryDocument is the part of a Discovery document the generator reads. See
// https://developers.google.com/discovery/v1/reference/apis.
type discoveryDocument struct {
	ID                string                        `json:"id"`
	Revision          string                        `json:"revision"`
	RootURL           string                        `json:"rootUrl"`
	ServicePath       string                        `json:"servicePath"`
	DocumentationLink string                        `json:"documentationLink"`
	Schemas           map[string]*discoverySchema   `json:"schemas"`
	Resources         map[string]*discoveryResource `json:"resources"`
}

type discoverySchema struct {
	ID                   string                      `json:"id"`
	Ref                  string                      `json:"$ref"`
	Type                 string                      `json:"type"`
	Format               string                      `json:"format"`
	Description          string                      `json:"description"`
	Enum                 []string                    `json:"enum"`
	Pattern              string                      `json:"pattern"`
	Minimum              string                      `json:"minimum"`
	Maximum              string                      `json:"maximum"`
	Required             bool                        `json:"required"`
	ReadOnly             bool                        `json:"readOnly"`
	Deprecated           bool                        `json:"deprecated"`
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
	HTTPMethod string                         `json:"httpMethod"`
	Parameters map[string]*discoveryParameter `json:"parameters"`
	Request    *discoveryRef                  `json:"request"`
	Response   *discoveryRef                  `json:"response"`
}

type discoveryParameter struct {
	Location string `json:"location"`
	Required bool   `json:"required"`
}

type discoveryRef struct {
	Ref string `json:"$ref"`
}

// readDiscovery reads a vendored Discovery document, such as pubsub/v1.
func readDiscovery(inputs fs.FS, document string) (*discoveryDocument, error) {
	data, err := fs.ReadFile(inputs, discoveryPath(document))
	if err != nil {
		return nil, err
	}
	doc := &discoveryDocument{}
	if err := json.Unmarshal(data, doc); err != nil {
		return nil, fmt.Errorf("the Discovery document %s is not valid: %w", document, err)
	}
	if doc.RootURL == "" || doc.Revision == "" {
		return nil, fmt.Errorf("the Discovery document %s has no rootUrl or revision", document)
	}
	return doc, nil
}

// discoveryCollection is the Discovery resource that holds a kind's methods.
type discoveryCollection struct {
	name    string
	methods map[string]*discoveryMethod
}

// findCollection returns the collection whose get method returns kind. name, if set, picks one collection by its
// dotted path, such as projects.topics.
func (d *discoveryDocument) findCollection(kind, name string) (*discoveryCollection, error) {
	found := []*discoveryCollection{}
	var walk func(prefix string, resources map[string]*discoveryResource)
	walk = func(prefix string, resources map[string]*discoveryResource) {
		for _, key := range sortedKeys(resources) {
			resource := resources[key]
			full := strings.TrimPrefix(prefix+"."+key, ".")
			get := resource.Methods["get"]
			if get != nil && get.Response != nil && get.Response.Ref == kind && (name == "" || name == full) {
				found = append(found, &discoveryCollection{name: full, methods: resource.Methods})
			}
			walk(full, resource.Resources)
		}
	}
	walk("", d.Resources)
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("the Discovery document %s has no collection whose get returns %s", d.ID, kind)
	case 1:
		return found[0], nil
	default:
		names := []string{}
		for _, c := range found {
			names = append(names, c.name)
		}
		return nil, fmt.Errorf("the Discovery document %s has several collections whose get returns %s: %s. Set discoveryCollection in the override", d.ID, kind, strings.Join(names, ", "))
	}
}

// method returns the first of names the collection has.
func (c *discoveryCollection) method(names ...string) (*discoveryMethod, error) {
	for _, name := range names {
		if method := c.methods[name]; method != nil {
			return method, nil
		}
	}
	return nil, fmt.Errorf("the Discovery collection %s has no %s method", c.name, strings.Join(names, " or "))
}

// isScopeParameter reports whether a Discovery parameter is one UCP fills from the scope.
func isScopeParameter(name string) bool {
	return name == "project" || name == "location"
}

// discoveryCall turns a Discovery method into a call. The method's parameters that UCP fills must be project,
// location, or nameParameter, the one that holds the resource's short name. A list method's response isn't checked.
func (d *discoveryDocument) discoveryCall(method *discoveryMethod, kind, nameParameter string, list bool) (call, error) {
	result := call{method: method.HTTPMethod}
	path := method.Path
	for _, name := range sortedKeys(method.Parameters) {
		parameter := method.Parameters[name]
		variable := "{name}"
		if isScopeParameter(name) {
			variable = "{" + name + "}"
		} else if name != nameParameter {
			if parameter.Required {
				return call{}, fmt.Errorf("the Discovery method %s has a required parameter %s that UCP can't fill", method.ID, name)
			}
			continue
		}
		switch parameter.Location {
		case "path":
			if strings.Contains(path, "{+"+name+"}") {
				return call{}, fmt.Errorf("the Discovery method %s takes a full resource name in {+%s}. Read the type from its proto instead", method.ID, name)
			}
			path = strings.ReplaceAll(path, "{"+name+"}", variable)
		case "query":
			if result.query == nil {
				result.query = map[string]string{}
			}
			result.query[name] = variable
		}
	}
	result.path = strings.TrimPrefix(d.ServicePath+path, "/")
	if method.Request != nil && method.Request.Ref != kind {
		return call{}, fmt.Errorf("the Discovery method %s takes a %s, not a %s", method.ID, method.Request.Ref, kind)
	}
	if method.Response != nil && !list {
		switch method.Response.Ref {
		case kind:
		case "GoogleLongrunningOperation":
			result.longRunning = true
		default:
			return call{}, fmt.Errorf("the Discovery method %s returns a %s, which the generator doesn't know how to wait on", method.ID, method.Response.Ref)
		}
	}
	result.mask = schema.MaskNone
	if _, ok := method.Parameters["updateMask"]; ok {
		result.mask = schema.MaskInQuery
	}
	return result, nil
}

// discoveryCalls reads a collection's standard methods.
func (d *discoveryDocument) discoveryCalls(collection *discoveryCollection, kind string) (calls, error) {
	get, err := collection.method("get")
	if err != nil {
		return calls{}, err
	}
	// The name parameter is get's one required path parameter that isn't the project or location.
	nameParameter := ""
	for _, name := range sortedKeys(get.Parameters) {
		parameter := get.Parameters[name]
		if parameter.Location == "path" && parameter.Required && !isScopeParameter(name) {
			if nameParameter != "" {
				return calls{}, fmt.Errorf("the Discovery method %s has more than one name parameter: %s and %s", get.ID, nameParameter, name)
			}
			nameParameter = name
		}
	}
	if nameParameter == "" {
		return calls{}, fmt.Errorf("the Discovery method %s has no name parameter", get.ID)
	}
	c := calls{}
	methods := []struct {
		target *call
		names  []string
		list   bool
	}{
		{&c.create, []string{"insert", "create"}, false},
		{&c.get, []string{"get"}, false},
		{&c.update, []string{"patch"}, false},
		{&c.delete, []string{"delete"}, false},
		{&c.list, []string{"list"}, true},
	}
	for _, m := range methods {
		method, err := collection.method(m.names...)
		if err != nil {
			return calls{}, err
		}
		if *m.target, err = d.discoveryCall(method, kind, nameParameter, m.list); err != nil {
			return calls{}, err
		}
	}
	list, _ := collection.method("list")
	if c.list.itemsField, err = d.listItemsField(list, kind); err != nil {
		return calls{}, err
	}
	return c, nil
}

// listItemsField returns the field of a list response that holds the resources.
func (d *discoveryDocument) listItemsField(method *discoveryMethod, kind string) (string, error) {
	if method.Response == nil || d.Schemas[method.Response.Ref] == nil {
		return "", fmt.Errorf("the Discovery method %s has no response schema", method.ID)
	}
	response := d.Schemas[method.Response.Ref]
	for _, name := range sortedKeys(response.Properties) {
		property := response.Properties[name]
		if property.Type == "array" && property.Items != nil && property.Items.Ref == kind {
			return name, nil
		}
	}
	return "", fmt.Errorf("the Discovery method %s returns no array of %s", method.ID, kind)
}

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
	"fmt"
	"maps"
	"net/url"
	"strings"

	"github.com/radius-project/radius/hack/bicep-types-gcp/schema"
)

// call is one REST call of a type as a proto or a Discovery document describes it, before it is fitted into the api
// block. Paths are relative to the host and use the variables {project}, {location} and {name}.
type call struct {
	method string
	path   string
	// query holds the query parameters UCP fills, such as project: {project} or topicId: {name}.
	query map[string]string
	// bodyField is the field that wraps the resource in the request body, or "" for the resource itself.
	bodyField string
	// mask is where an update sends its field mask.
	mask schema.MaskLocation
	// longRunning is true when the call returns a google.longrunning.Operation.
	longRunning bool
	// itemsField is the field of a list response that holds the resources.
	itemsField string
}

// calls are a type's standard methods.
type calls struct {
	create, get, update, delete, list call
}

// fitAPI fits a type's calls into the api block UCP reads, and fails on a call the block can't express.
func fitAPI(typeName, rootURL, basePath string, c calls) (schema.API, error) {
	parsed, err := url.Parse(rootURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return schema.API{}, fmt.Errorf("%s: the API root %q is not an https URL", typeName, rootURL)
	}
	basePath = strings.Trim(basePath, "/")
	if basePath == "" {
		// An API whose Discovery document has no service path puts its version first in every path, such as v1.
		basePath, _, _ = strings.Cut(c.get.path, "/")
	}
	relative := func(name string, op call) (string, error) {
		path, ok := strings.CutPrefix(op.path, basePath+"/")
		if !ok {
			return "", fmt.Errorf("%s: the %s path %s isn't under the base path %s", typeName, name, op.path, basePath)
		}
		return path, nil
	}

	api := schema.API{Host: parsed.Host, BasePath: basePath, Operation: schema.OperationNone}
	if api.ResourcePath, err = relative("get", c.get); err != nil {
		return schema.API{}, err
	}
	if !strings.HasSuffix(api.ResourcePath, "{name}") {
		return schema.API{}, fmt.Errorf("%s: the get path %s doesn't end with the resource's name", typeName, c.get.path)
	}
	for name, op := range map[string]call{"update": c.update, "delete": c.delete} {
		if op.path != c.get.path {
			return schema.API{}, fmt.Errorf("%s: the %s path %s isn't the get path %s, which the api block can't express", typeName, name, op.path, c.get.path)
		}
	}
	if len(c.get.query) > 0 || len(c.update.query) > 0 || len(c.delete.query) > 0 {
		return schema.API{}, fmt.Errorf("%s: get, update and delete take query parameters, which the api block can't express", typeName)
	}
	if api.CollectionPath, err = relative("list", c.list); err != nil {
		return schema.API{}, err
	}

	createPath, err := relative("create", c.create)
	if err != nil {
		return schema.API{}, err
	}
	api.Create.Method = c.create.method
	switch createPath {
	case api.ResourcePath:
		api.Create.Target = schema.CreateOnResource
	case api.CollectionPath:
		api.Create.Target = schema.CreateOnCollection
	default:
		return schema.API{}, fmt.Errorf("%s: the create path %s is neither the resource nor the collection path", typeName, c.create.path)
	}
	if c.create.bodyField != "" {
		return schema.API{}, fmt.Errorf("%s: the create request wraps the resource in %s, which the api block can't express", typeName, c.create.bodyField)
	}
	query := maps.Clone(c.create.query)
	for parameter, value := range query {
		if value == "{name}" {
			api.Create.IDParam = parameter
			delete(query, parameter)
		}
	}
	// The api block has one set of extra query parameters, for both create and List.
	if !maps.Equal(query, c.list.query) {
		return schema.API{}, fmt.Errorf("%s: create sends the query %v and list sends %v, which the api block can't express", typeName, query, c.list.query)
	}
	if len(query) > 0 {
		api.Create.Query = query
	}

	api.Update = schema.UpdateAPI{Method: c.update.method, Mask: c.update.mask, BodyField: c.update.bodyField}
	if c.update.bodyField != "" && c.update.mask == schema.MaskInQuery {
		return schema.API{}, fmt.Errorf("%s: the update wraps the resource in %s and sends the mask in the query, which the api block can't express", typeName, c.update.bodyField)
	}
	for _, op := range []call{c.create, c.get, c.update, c.delete} {
		if op.longRunning {
			api.Operation = schema.OperationLongRunning
		}
	}
	api.ListField = c.list.itemsField
	return api, nil
}

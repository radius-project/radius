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

package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	jsonpatch "github.com/evanphx/json-patch/v5"

	"github.com/radius-project/radius/pkg/gcp/schemas"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
)

var _ cloudresource.Handler = (*Handler)(nil)

// Hooks are per-type code for what a schema's api block can't declare, such as a request or response field that
// needs encoding. Most types need none.
type Hooks struct {
	// RequestBody, when set, changes the body of a create or update before it is sent.
	RequestBody func(op cloudresource.Operation, body map[string]any) map[string]any

	// ResponseProperties, when set, changes the properties Read returns.
	ResponseProperties func(properties map[string]any) map[string]any
}

// Handler serves one GCP resource type through its REST API, as its schema's api block says. It implements
// cloudresource.Handler.
type Handler struct {
	schema *schemas.Schema
	client *Client
	hooks  Hooks
}

// NewHandler creates a Handler for the type the schema describes.
func NewHandler(schema *schemas.Schema, client *Client, hooks Hooks) *Handler {
	return &Handler{schema: schema, client: client, hooks: hooks}
}

// TypeName returns the type the handler serves.
func (h *Handler) TypeName() string {
	return h.schema.TypeName
}

// Options returns how UCP uses the handler. A name the template gives is known before the create, so a lost create
// is found by reading it. A type with a list field can be listed.
func (h *Handler) Options() cloudresource.Options {
	options := cloudresource.Options{
		Recovery:         cloudresource.RecoverByIdentifier,
		CreateVisibility: h.schema.API.CreateWait(),
	}
	if h.schema.API.ListField != "" {
		options.List = cloudresource.ListScope
	}
	if h.schema.ServerAssignedName {
		options.Recovery = cloudresource.RecoverBySearch
	}
	return options
}

// api returns the api block.
func (h *Handler) api() schemas.API {
	return h.schema.API
}

// expand fills a path template with the scope's project and location and the resource's ID.
func expand(template string, scope cloudresource.Scope, name string) string {
	return strings.NewReplacer(
		"{project}", url.PathEscape(scope.Value("projects")),
		"{location}", url.PathEscape(scope.Value("locations")),
		"{name}", url.PathEscape(name),
	).Replace(template)
}

// path returns the path of a call to the template relative to the base path.
func (h *Handler) path(template string, scope cloudresource.Scope, name string) string {
	return strings.Trim(h.api().BasePath, "/") + "/" + expand(template, scope, name)
}

func (h *Handler) host(scope cloudresource.Scope) string {
	return expand(h.api().Host, scope, "")
}

// fullName returns the resource's full name, the resource path with its values, such as projects/p/topics/t.
func (h *Handler) fullName(scope cloudresource.Scope, name string) string {
	return strings.NewReplacer("{project}", scope.Value("projects"), "{location}", scope.Value("locations"), "{name}", name).Replace(h.api().ResourcePath)
}

// Read reads the resource.
func (h *Handler) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	body := map[string]any{}
	err := h.client.do(ctx, call{method: http.MethodGet, host: h.host(scope), path: h.path(h.api().ResourcePath, scope, identifier)}, &body)
	if err != nil {
		return nil, err
	}
	return h.fromAPI(body), nil
}

// fromAPI returns the properties of a resource the API returned. With a full name, properties.name is the ID and
// properties.id the full name.
func (h *Handler) fromAPI(body map[string]any) map[string]any {
	properties := map[string]any{}
	for k, v := range body {
		properties[k] = v
	}
	if full, ok := body["name"].(string); ok && h.api().FullName {
		properties["id"] = full
		properties["name"] = full[strings.LastIndex(full, "/")+1:]
	}
	if h.hooks.ResponseProperties != nil {
		properties = h.hooks.ResponseProperties(properties)
	}
	return properties
}

// toAPI returns the API's form of properties: without read-only values, at any depth, and with name set to the ID,
// or the full name when the API takes one. An empty name leaves name out.
func (h *Handler) toAPI(op cloudresource.Operation, scope cloudresource.Scope, name string, properties map[string]any) map[string]any {
	body := map[string]any{}
	data, _ := json.Marshal(properties)
	_ = json.Unmarshal(data, &body)
	propertypatch.RemovePaths(body, h.schema.ReadOnlyPaths())
	delete(body, "name")
	if name != "" {
		if h.api().FullName {
			body["name"] = h.fullName(scope, name)
		} else {
			body["name"] = name
		}
	}
	if h.hooks.RequestBody != nil {
		body = h.hooks.RequestBody(op, body)
	}
	return body
}

// Create sends the create the api block describes: POST on the collection with the ID in a query parameter or in the
// body, or a PUT on the resource's path.
func (h *Handler) Create(ctx context.Context, request cloudresource.CreateRequest) (cloudresource.Started, error) {
	api := h.api()
	c := call{host: h.host(request.Scope), query: url.Values{}}
	for k, v := range api.Create.Query {
		c.query.Set(k, expand(v, request.Scope, request.Identifier))
	}
	switch api.Create.Target {
	case schemas.CreateOnResource:
		c.method = http.MethodPut
		c.path = h.path(api.ResourcePath, request.Scope, request.Identifier)
		// The path names the resource, so the body leaves name out.
		c.body = h.toAPI(cloudresource.OperationCreate, request.Scope, "", request.Properties)
	default:
		c.method = http.MethodPost
		c.path = h.path(api.CollectionPath, request.Scope, "")
		if api.Create.IDParam != "" {
			if request.Identifier != "" {
				c.query.Set(api.Create.IDParam, request.Identifier)
			}
			c.body = h.toAPI(cloudresource.OperationCreate, request.Scope, "", request.Properties)
		} else {
			c.body = h.toAPI(cloudresource.OperationCreate, request.Scope, request.Identifier, request.Properties)
		}
	}
	if api.Create.Method != "" {
		c.method = api.Create.Method
	}
	return h.start(ctx, c, true, request.Identifier == "")
}

// start sends a start call and returns the operation to poll, if the response is one.
func (h *Handler) start(ctx context.Context, c call, create bool, assigned bool) (cloudresource.Started, error) {
	response := map[string]any{}
	if err := h.client.do(ctx, c, &response); err != nil {
		return cloudresource.Started{}, startFailure(err, create)
	}
	poller := pollers[h.api().Operation]
	if poller != nil {
		token, done, failure := poller.started(response)
		if failure != nil {
			return cloudresource.Started{}, failure
		}
		if !done {
			return cloudresource.Started{Token: token}, nil
		}
		if result, ok := response["response"].(map[string]any); ok {
			response = result
		}
	}
	started := cloudresource.Started{}
	if assigned {
		if name, ok := h.fromAPI(response)["name"].(string); ok {
			started.Identifier = name
		}
	}
	return started, nil
}

// Update sends the update the api block describes. It sends the fields the patch changes, as UCP's comparison left
// them, so a field the template never set keeps the value GCP has. With a mask, the mask names those fields, and a
// field the update removes is in the mask and not in the body, which clears it. Without one, a removed field or map
// key is sent as null, as a JSON merge patch.
func (h *Handler) Update(ctx context.Context, request cloudresource.UpdateRequest) (cloudresource.Started, error) {
	target, err := patched(request)
	if err != nil {
		return cloudresource.Started{}, err
	}
	fields := []string{}
	for _, op := range request.Patch {
		field := strings.SplitN(strings.TrimPrefix(op.Path, "/"), "/", 2)[0]
		field = strings.NewReplacer("~1", "/", "~0", "~").Replace(field)
		if field != "" && !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	slices.Sort(fields)
	if len(fields) == 0 {
		return cloudresource.Started{}, nil
	}

	api := h.api()
	changed := map[string]any{}
	for _, f := range fields {
		if v, ok := target[f]; ok {
			changed[f] = v
		}
	}
	c := call{method: http.MethodPatch, host: h.host(request.Scope), path: h.path(api.ResourcePath, request.Scope, request.Identifier), query: url.Values{}}
	if api.Update.Method != "" {
		c.method = api.Update.Method
	}
	var resource map[string]any
	switch api.Update.Mask {
	case schemas.MaskNone:
		resource = mergePatch(request.Current, target, fields)
	default:
		resource = h.toAPI(cloudresource.OperationUpdate, request.Scope, "", changed)
		if api.FullName {
			resource["name"] = h.fullName(request.Scope, request.Identifier)
		}
	}
	if h.hooks.RequestBody != nil && api.Update.Mask == schemas.MaskNone {
		resource = h.hooks.RequestBody(cloudresource.OperationUpdate, resource)
	}
	mask := strings.Join(fields, ",")
	body := map[string]any{}
	if api.Update.BodyField != "" {
		body[api.Update.BodyField] = resource
	} else {
		body = resource
	}
	switch api.Update.Mask {
	case schemas.MaskInBody:
		body["updateMask"] = mask
	case schemas.MaskNone:
	default:
		c.query.Set("updateMask", mask)
	}
	c.body = body
	return h.start(ctx, c, false, false)
}

// patched returns the properties the update leaves the resource with: Current with Patch applied.
func patched(request cloudresource.UpdateRequest) (map[string]any, error) {
	current, _ := json.Marshal(request.Current)
	ops, _ := json.Marshal(request.Patch)
	patch, err := jsonpatch.DecodePatch(ops)
	if err == nil {
		current, err = patch.Apply(current)
	}
	if err != nil {
		return nil, &cloudresource.Failure{Message: "UCP's update doesn't apply to what GCP has: " + err.Error() + ". Deploy again.", Outcome: cloudresource.OutcomeRejected}
	}
	out := map[string]any{}
	_ = json.Unmarshal(current, &out)
	return out, nil
}

// mergePatch returns a JSON merge patch (RFC 7386) of fields from current to target: a removed field or map key is
// null, an object is patched key by key, and any other changed value is sent whole.
func mergePatch(current map[string]any, target map[string]any, fields []string) map[string]any {
	out := map[string]any{}
	for _, f := range fields {
		out[f] = mergeValue(current[f], target[f], hasKey(target, f))
	}
	return out
}

func mergeValue(current any, target any, present bool) any {
	if !present {
		return nil
	}
	currentObject, ok1 := current.(map[string]any)
	targetObject, ok2 := target.(map[string]any)
	if !ok1 || !ok2 {
		return target
	}
	out := map[string]any{}
	for k, v := range targetObject {
		if !reflect.DeepEqual(currentObject[k], v) || !hasKey(currentObject, k) {
			out[k] = mergeValue(currentObject[k], v, true)
		}
	}
	for k := range currentObject {
		if !hasKey(targetObject, k) {
			out[k] = nil
		}
	}
	return out
}

func hasKey(m map[string]any, k string) bool {
	_, ok := m[k]
	return ok
}

// Delete deletes the resource.
func (h *Handler) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) (cloudresource.Started, error) {
	started, err := h.start(ctx, call{method: http.MethodDelete, host: h.host(scope), path: h.path(h.api().ResourcePath, scope, identifier)}, false, false)
	if errors.Is(err, cloudresource.ErrNotFound) {
		return cloudresource.Started{}, cloudresource.ErrNotFound
	}
	return started, err
}

// List lists the resources of the type in the scope, following page tokens.
func (h *Handler) List(ctx context.Context, scope cloudresource.Scope) ([]cloudresource.Resource, error) {
	api := h.api()
	if api.ListField == "" {
		return nil, fmt.Errorf("the GCP type %s can't be listed", h.schema.TypeName)
	}
	out := []cloudresource.Resource{}
	pageToken := ""
	for {
		query := url.Values{}
		for k, v := range api.Create.Query {
			query.Set(k, expand(v, scope, ""))
		}
		if pageToken != "" {
			query.Set("pageToken", pageToken)
		}
		page := map[string]any{}
		if err := h.client.do(ctx, call{method: http.MethodGet, host: h.host(scope), path: h.path(api.CollectionPath, scope, ""), query: query}, &page); err != nil {
			return nil, err
		}
		items, _ := page[api.ListField].([]any)
		for _, item := range items {
			body, ok := item.(map[string]any)
			if !ok {
				continue
			}
			properties := h.fromAPI(body)
			name, _ := properties["name"].(string)
			out = append(out, cloudresource.Resource{Identifier: name, Properties: properties})
		}
		pageToken, _ = page["nextPageToken"].(string)
		if pageToken == "" {
			return out, nil
		}
	}
}

// Progress reads how far an operation has got. An operation GCP returned is polled at its name. Otherwise the call
// finished when it returned: a create or update is done once a read shows the resource, which an eventually
// consistent API may not do yet (see cloudresource.Options.CreateVisibility), and a delete once a read finds nothing.
func (h *Handler) Progress(ctx context.Context, request cloudresource.ProgressRequest) (cloudresource.Progress, error) {
	if request.Token != "" {
		poller := pollers[h.api().Operation]
		if poller == nil {
			return cloudresource.Progress{}, fmt.Errorf("the GCP type %s has an operation to poll, but its api block declares no operation style", h.schema.TypeName)
		}
		progress, err := poller.poll(ctx, h, request)
		if err != nil || !progress.Done || progress.Failure != nil {
			return progress, err
		}
		if request.Operation == cloudresource.OperationDelete {
			return progress, nil
		}
		if progress.Identifier != "" {
			request.Identifier = progress.Identifier
		}
	}
	if request.Operation == cloudresource.OperationCreate && request.Identifier == "" {
		return cloudresource.Progress{Done: true}, nil
	}
	_, err := h.Read(ctx, request.Scope, request.Identifier)
	switch {
	case request.Operation == cloudresource.OperationDelete && err == nil:
		return cloudresource.Progress{State: "exists", Waiting: "deleted"}, nil
	case err != nil:
		return cloudresource.Progress{}, err
	}
	return cloudresource.Progress{Done: true, Identifier: request.Identifier}, nil
}

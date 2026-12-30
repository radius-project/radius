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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	jsonpatch "github.com/evanphx/json-patch/v5"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
)

var _ cloudresource.Handler = (*Handler)(nil)

// Handler serves one resource type through its REST API, as its schema's api block says.
type Handler struct {
	schema *Schema
	client *Client
}

// NewHandler creates a Handler for the type the schema describes.
func NewHandler(schema *Schema, client *Client) *Handler {
	return &Handler{schema: schema, client: client}
}

// Schema returns the type's schema.
func (h *Handler) Schema() *Schema { return h.schema }

// TypeName returns the type the handler serves.
func (h *Handler) TypeName() string { return h.schema.TypeName }

// Options returns how UCP uses the handler. An identifier the template gives is known before the create, so a lost
// create is found by reading it. A type with a list field can be listed.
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

func (h *Handler) api() API { return h.schema.API }

// idField returns the property that holds the identifier: the last segment of the primary identifier, such as name or
// id.
func (h *Handler) idField() string {
	if len(h.schema.PrimaryIdentifier) == 0 {
		return "name"
	}
	pointer := h.schema.PrimaryIdentifier[0]
	return pointer[strings.LastIndex(pointer, "/")+1:]
}

// expand fills a template with the scope's values by singular segment type, such as {project}, and {name}.
func expand(template string, scope cloudresource.Scope, name string, escape func(string) string) string {
	pairs := []string{"{name}", escape(name)}
	for _, segment := range scope.Segments {
		pairs = append(pairs, "{"+strings.TrimSuffix(segment.Type, "s")+"}", escape(segment.Name))
	}
	return strings.NewReplacer(pairs...).Replace(template)
}

func plain(s string) string { return s }

func (h *Handler) path(template string, scope cloudresource.Scope, name string) string {
	return strings.Trim(h.api().BasePath, "/") + "/" + expand(template, scope, name, url.PathEscape)
}

func (h *Handler) host(scope cloudresource.Scope) string {
	return expand(h.api().Host, scope, "", plain)
}

// fullName returns the resource's full name, the resource path with its values.
func (h *Handler) fullName(scope cloudresource.Scope, name string) string {
	return expand(h.api().ResourcePath, scope, name, plain)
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

// fromAPI returns the properties of a resource the API returned.
func (h *Handler) fromAPI(body map[string]any) map[string]any {
	if field := h.api().ResponseField; field != "" {
		if inner, ok := body[field].(map[string]any); ok {
			body = inner
		}
	}
	properties := map[string]any{}
	for k, v := range body {
		properties[k] = v
	}
	if nameField, idField := h.api().nameField(), h.idField(); nameField != idField {
		if v, ok := body[nameField]; ok {
			properties[idField] = v
		}
	}
	if full, ok := body["name"].(string); ok && h.api().FullName {
		properties["id"] = full
		properties["name"] = full[strings.LastIndex(full, "/")+1:]
	}
	return properties
}

// toAPI returns the API's form of properties: without read-only values, and with name set to the identifier, or
// the full name when the API takes one. An empty name leaves name out.
func (h *Handler) toAPI(op cloudresource.Operation, scope cloudresource.Scope, name string, properties map[string]any) map[string]any {
	body := map[string]any{}
	data, _ := json.Marshal(properties)
	_ = json.Unmarshal(data, &body)
	propertypatch.RemovePaths(body, h.schema.ReadOnlyPaths())
	delete(body, h.idField())
	if name != "" {
		if h.api().FullName {
			body["name"] = h.fullName(scope, name)
		} else {
			body[h.api().nameField()] = name
		}
	}
	return body
}

// Create sends the create the api block describes.
func (h *Handler) Create(ctx context.Context, request cloudresource.CreateRequest) (cloudresource.Started, error) {
	api := h.api()
	c := call{host: h.host(request.Scope), query: url.Values{}}
	for k, v := range api.Create.Query {
		c.query.Set(k, expand(v, request.Scope, request.Identifier, plain))
	}
	switch api.Create.Target {
	case CreateOnResource:
		c.method = http.MethodPut
		c.path = h.path(api.ResourcePath, request.Scope, request.Identifier)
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
	for _, property := range api.Create.QueryProperties {
		if v, ok := request.Properties[property]; ok && v != nil {
			c.query.Set(property, fmt.Sprint(v))
		}
		if body, ok := c.body.(map[string]any); ok {
			delete(body, property)
		}
	}
	if api.Create.NoBody {
		c.body = nil
	}
	if api.Create.Method != "" {
		c.method = api.Create.Method
	}
	return h.start(ctx, h.withKey(c, request.ClientToken), true, request.Identifier == "")
}

// start sends a start call and returns the operation to poll, if the response is one.
func (h *Handler) start(ctx context.Context, c call, create bool, assigned bool) (cloudresource.Started, error) {
	response := map[string]any{}
	if err := h.send(ctx, c, &response); err != nil {
		var busy *errBusy
		if errors.As(err, &busy) {
			return cloudresource.Started{}, h.busyNotReady()
		}
		return cloudresource.Started{}, h.client.startFailure(err, create)
	}
	if h.api().Operation == OperationLongRunning {
		operation, token, failure := h.longRunningStarted(response)
		switch {
		case failure != nil:
			return cloudresource.Started{}, failure
		case token != "":
			return cloudresource.Started{Token: token}, nil
		case operation:
			// A finished operation holds the resource in response, if anywhere.
			response, _ = response["response"].(map[string]any)
		}
	}
	started := cloudresource.Started{}
	if assigned {
		if name, ok := h.fromAPI(response)[h.idField()].(string); ok {
			started.Identifier = name
		}
	}
	return started, nil
}

// Update sends the fields the patch changes. With a mask, the mask names those fields, and a removed field is in the
// mask and not in the body, which clears it. Without one, a removed field or map key is sent as null, as a JSON merge
// patch. A field the cloud takes only alone (api.update.alone) goes in a first write, and the rest in a saved step
// after it.
func (h *Handler) Update(ctx context.Context, request cloudresource.UpdateRequest) (cloudresource.Started, error) {
	target, err := h.patched(request)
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

	alone, others := []string{}, []string{}
	for _, f := range fields {
		if slices.Contains(h.api().Update.Alone, f) {
			alone = append(alone, f)
		} else {
			others = append(others, f)
		}
	}
	if len(alone) == 0 || len(others) == 0 || h.api().Update.Method == http.MethodPut {
		return h.start(ctx, h.withKey(h.updateCall(request, target, fields), request.Token), false, false)
	}

	// Two writes: the fields that go alone, then the rest once the first finishes. UCP saves the second write as the
	// next step, so it can't hold write-only values.
	for _, f := range others {
		for _, path := range h.schema.WriteOnlyPaths() {
			if strings.SplitN(path, "/", 2)[0] == f {
				return cloudresource.Started{}, &cloudresource.Failure{
					Message:     fmt.Sprintf("%s takes %s only in a change of its own, and this deploy also changes %s, which holds a value Radius doesn't save between steps. Deploy the change to %s first.", h.client.cloud(), strings.Join(alone, ", "), f, strings.Join(alone, ", ")),
					ClientError: true, Outcome: cloudresource.OutcomeRejected,
				}
			}
		}
	}
	first := h.updateCall(request, target, alone)
	second := h.updateCall(request, target, others)
	started, err := h.start(ctx, h.withKey(first, request.Token), false, false)
	if err != nil {
		return started, err
	}
	next := step{Operation: started.Token, Then: saveCall(second), Writes: 1}
	if started.Token == "" {
		next = step{Send: saveCall(second), Writes: 1}
	}
	return cloudresource.Started{Token: next.encode()}, nil
}

// updateCall returns the write that sets fields to their target values.
func (h *Handler) updateCall(request cloudresource.UpdateRequest, target map[string]any, fields []string) call {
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
	switch {
	case c.method == http.MethodPut:
		// A PUT replaces the resource, so it sends every field the update leaves it with, not only the changed ones,
		// and the write-only values the template sets, which Current never has.
		resource = h.toAPI(cloudresource.OperationUpdate, request.Scope, "", h.withWriteOnly(target, request.Desired))
		if api.FullName {
			resource["name"] = h.fullName(request.Scope, request.Identifier)
		} else {
			resource[h.api().nameField()] = request.Identifier
		}
	case api.Update.Mask == MaskNone:
		resource = mergePatch(request.Current, target, fields)
	default:
		resource = h.toAPI(cloudresource.OperationUpdate, request.Scope, "", changed)
		if api.FullName {
			resource["name"] = h.fullName(request.Scope, request.Identifier)
		}
	}
	mask := strings.Join(fields, ",")
	body := map[string]any{}
	if api.Update.BodyField != "" {
		body[api.Update.BodyField] = resource
	} else {
		body = resource
	}
	switch {
	case c.method == http.MethodPut || api.Update.Mask == MaskNone:
	case api.Update.Mask == MaskInBody:
		body["updateMask"] = mask
	default:
		c.query.Set("updateMask", mask)
	}
	c.body = body
	return c
}

// withWriteOnly returns target with the template's top-level write-only values from desired.
func (h *Handler) withWriteOnly(target map[string]any, desired map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range target {
		out[k] = v
	}
	for _, path := range h.schema.WriteOnlyPaths() {
		field := strings.SplitN(path, "/", 2)[0]
		if v, ok := desired[field]; ok {
			out[field] = v
		}
	}
	return out
}

// patched returns Current with Patch applied.
func (h *Handler) patched(request cloudresource.UpdateRequest) (map[string]any, error) {
	current, _ := json.Marshal(request.Current)
	ops, _ := json.Marshal(request.Patch)
	patch, err := jsonpatch.DecodePatch(ops)
	if err == nil {
		current, err = patch.Apply(current)
	}
	if err != nil {
		return nil, &cloudresource.Failure{Message: "UCP's update doesn't apply to what " + h.client.cloud() + " has: " + err.Error() + ". Deploy again.", Outcome: cloudresource.OutcomeRejected}
	}
	out := map[string]any{}
	_ = json.Unmarshal(current, &out)
	return out, nil
}

// mergePatch returns a JSON merge patch (RFC 7386) of fields from current to target.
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
		return nil, fmt.Errorf("the type %s can't be listed", h.schema.TypeName)
	}
	out := []cloudresource.Resource{}
	pageToken := ""
	for page := 1; ; page++ {
		query := url.Values{}
		for k, v := range api.Create.Query {
			query.Set(k, expand(v, scope, "", plain))
		}
		if paging := api.Paging; paging != nil {
			query.Set(paging.PageParam, fmt.Sprint(page))
			if paging.SizeParam != "" && paging.Size > 0 {
				query.Set(paging.SizeParam, fmt.Sprint(paging.Size))
			}
		} else if pageToken != "" {
			query.Set("pageToken", pageToken)
		}
		response := map[string]any{}
		if err := h.client.do(ctx, call{method: http.MethodGet, host: h.host(scope), path: h.path(api.CollectionPath, scope, ""), query: query}, &response); err != nil {
			return nil, err
		}
		items, _ := response[api.ListField].([]any)
		for _, item := range items {
			body, ok := item.(map[string]any)
			if !ok {
				continue
			}
			properties := h.fromAPI(body)
			name := fmt.Sprint(properties[h.idField()])
			out = append(out, cloudresource.Resource{Identifier: name, Properties: properties})
		}
		if api.Paging != nil {
			if len(items) == 0 {
				return out, nil
			}
			continue
		}
		pageToken, _ = response["nextPageToken"].(string)
		if pageToken == "" {
			return out, nil
		}
	}
}

// Progress reads how far an operation has got. An operation resource the API returned is polled at its name. With
// the status style, the resource's status field says. Otherwise the call finished when it returned: a create or
// update is done once a read shows the resource, and a delete once a read finds nothing.
func (h *Handler) Progress(ctx context.Context, request cloudresource.ProgressRequest) (cloudresource.Progress, error) {
	if request.Token != "" {
		s, err := parseStep(request.Token)
		if err != nil {
			return cloudresource.Progress{}, err
		}
		if s.Operation != "" && h.api().Operation != OperationLongRunning {
			return cloudresource.Progress{}, fmt.Errorf("the type %s has an operation to poll, but its api block declares no operation style", h.schema.TypeName)
		}
		progress, identifier, done, err := h.progressStep(ctx, request, s)
		switch {
		case err != nil || !done:
			return progress, err
		case request.Operation == cloudresource.OperationDelete && progress.Done:
			return progress, nil
		case identifier != "":
			request.Identifier = identifier
		}
	}
	if request.Operation == cloudresource.OperationCreate && request.Identifier == "" {
		return cloudresource.Progress{Done: true}, nil
	}
	properties, err := h.Read(ctx, request.Scope, request.Identifier)
	switch {
	case request.Operation == cloudresource.OperationDelete && err == nil:
		if status := h.api().Status; status != nil && h.api().Operation == OperationStatus {
			state, _ := properties[status.Field].(string)
			return cloudresource.Progress{State: state, Waiting: "deleted"}, nil
		}
		return cloudresource.Progress{State: "exists", Waiting: "deleted"}, nil
	case err != nil:
		return cloudresource.Progress{}, err
	}
	if h.api().Operation == OperationStatus {
		return h.statusProgress(request, properties), nil
	}
	return cloudresource.Progress{Done: true, Identifier: request.Identifier}, nil
}

// statusProgress reads the status field of a resource that shows the progress of its last operation.
func (h *Handler) statusProgress(request cloudresource.ProgressRequest, properties map[string]any) cloudresource.Progress {
	status := h.api().Status
	state, _ := properties[status.Field].(string)
	switch {
	case slices.Contains(status.Succeeded, state):
		return cloudresource.Progress{Done: true, Identifier: request.Identifier, State: state}
	case slices.Contains(status.Failed, state):
		message := fmt.Sprintf("%s reports %s %s", h.client.cloud(), status.Field, state)
		if status.ErrorField != "" {
			if reason, ok := properties[status.ErrorField].(string); ok && reason != "" {
				message += ": " + reason
			}
		}
		return cloudresource.Progress{Done: true, Failure: &cloudresource.Failure{Message: message}, State: state}
	}
	return cloudresource.Progress{State: state, Waiting: strings.Join(status.Succeeded, " or ")}
}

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
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
)

var _ cloudresource.Handler = (*Handler)(nil)

// Handler serves one resource type through its REST API, as its schema's api block says.
type Handler struct {
	schema *Schema
	client *Client

	// reader, when set, reads the resource instead of the api block's read (ReadWith).
	reader func(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error)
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
	if h.canList() {
		options.List = cloudresource.ListScope
	}
	if h.schema.ServerAssignedName {
		options.Recovery = cloudresource.RecoverBySearch
	}
	return options
}

func (h *Handler) api() API { return h.schema.API }

// canList reports whether UCP can list the type in a scope: its list path needs nothing the template would set.
func (h *Handler) canList() bool {
	if h.api().ListField == "" {
		return false
	}
	for _, parent := range h.parents() {
		if _, ok := h.schema.Defaults["/properties/"+parent]; !ok {
			return false
		}
	}
	return true
}

// Read reads the resource.
func (h *Handler) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	properties, err := h.read(ctx, scope, identifier)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != http.StatusNotFound {
		// Such as a credential that may not read the resource: the user can fix it, and trying again doesn't help.
		return nil, h.client.startFailure(err, true)
	}
	return properties, err
}

func (h *Handler) read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	if h.reader != nil {
		return h.reader(ctx, scope, identifier)
	}
	v := h.valuesOf(scope, identifier, nil)
	if read := h.api().Read; read != nil && read.FromList {
		return h.readFromList(ctx, v, identifier)
	}
	body := map[string]any{}
	if err := h.client.do(ctx, h.callOf(h.api().Read, http.MethodGet, v), &body); err != nil {
		return nil, err
	}
	if gone := h.api().Gone; gone != nil {
		if value, ok := fieldAt(body, gone.Field); ok && value != nil && value != epoch && (len(gone.Values) == 0 || slices.Contains(gone.Values, fmt.Sprint(value))) {
			return nil, cloudresource.ErrNotFound
		}
	}
	return h.fromAPI(body, v), nil
}

// epoch is a time some APIs return for one that isn't set, such as the deleteTime of a resource that exists.
const epoch = "1970-01-01T00:00:00Z"

// readFromList reads the resource from its collection's list.
func (h *Handler) readFromList(ctx context.Context, v values, identifier string) (map[string]any, error) {
	resources, err := h.listIn(ctx, v)
	if err != nil {
		return nil, err
	}
	for _, r := range resources {
		if r.Identifier == identifier {
			return r.Properties, nil
		}
	}
	return nil, cloudresource.ErrNotFound
}

// callOf returns a call on the resource, as c says, or the usual one: method on the resource's path.
func (h *Handler) callOf(c *CallAPI, method string, v values) call {
	out := call{method: method, host: h.host(v), path: h.path(h.api().ResourcePath, v), query: url.Values{}}
	if c == nil {
		return out
	}
	if c.Method != "" {
		out.method = c.Method
	}
	if c.Path != "" {
		out.path = h.path(c.Path, v)
	}
	v.setQuery(out.query, c.Query)
	if c.Body != nil {
		out.body = expandBody(c.Body, v)
	}
	return out
}

// expandBody returns a body with the templates in its strings expanded.
func expandBody(value any, v values) any {
	switch t := value.(type) {
	case string:
		return v.expand(t, plain)
	case map[string]any:
		out := map[string]any{}
		for name, field := range t {
			out[name] = expandBody(field, v)
		}
		return out
	case []any:
		out := []any{}
		for _, item := range t {
			out = append(out, expandBody(item, v))
		}
		return out
	}
	return value
}

// fromAPI returns the properties of a resource the API returned, with the parents its path has.
func (h *Handler) fromAPI(body map[string]any, v values) map[string]any {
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
		if name, ok := fieldAt(body, nameField); ok {
			properties[idField] = name
		}
	}
	if full, ok := body["name"].(string); ok && h.api().FullName {
		properties["id"] = full
		properties["name"] = full[strings.LastIndex(full, "/")+1:]
		if v["name"] != "" {
			properties["name"] = v["name"]
		}
	}
	for _, parent := range h.parents() {
		properties[parent] = v[parent]
	}
	if _, ok := properties[h.idField()]; !ok && v["name"] != "" {
		properties[h.idField()] = v["name"]
	}
	return properties
}

// toAPI returns the API's form of properties: without read-only values and without what the path already says. With
// named, it holds the resource's name, or its full name when the API takes one, and the fields that repeat the path.
func (h *Handler) toAPI(v values, named bool, properties map[string]any) map[string]any {
	body := map[string]any{}
	data, _ := json.Marshal(properties)
	_ = json.Unmarshal(data, &body)
	propertypatch.RemovePaths(body, h.schema.ReadOnlyPaths())
	delete(body, h.idField())
	for _, parent := range h.parents() {
		delete(body, parent)
	}
	if !named {
		return body
	}
	switch {
	case h.api().FullName:
		body["name"] = h.fullName(v)
	case v["name"] != "":
		setField(body, h.api().nameField(), v["name"])
	}
	for field, value := range h.api().Body {
		setField(body, field, v.expand(value, plain))
	}
	return body
}

// Create sends the create the api block describes.
func (h *Handler) Create(ctx context.Context, request cloudresource.CreateRequest) (cloudresource.Started, error) {
	api := h.api()
	if api.Create.Target == CreateNever && api.Update.Method != "" {
		// Some settings don't exist until the first update.
		update := cloudresource.UpdateRequest{Scope: request.Scope, Identifier: request.Identifier, Current: map[string]any{}, Desired: request.Properties, Token: request.ClientToken}
		for _, name := range slices.Sorted(maps.Keys(request.Properties)) {
			if !slices.Contains(h.schema.CreateOnlyPaths(), name) {
				update.Patch = append(update.Patch, jsondiff.Operation{Type: jsondiff.OperationAdd, Path: "/" + name, Value: request.Properties[name]})
			}
		}
		return h.Update(ctx, update)
	}
	if api.Create.Target == CreateNever {
		return cloudresource.Started{}, &cloudresource.Failure{Message: h.client.cloud() + " has no " + h.schema.TypeName + " to update here. It exists on its own, and can't be created.", ClientError: true, Outcome: cloudresource.OutcomeRejected}
	}
	v := h.withRadiusOnly(ctx, h.valuesOf(request.Scope, request.Identifier, request.Properties))
	c := call{method: http.MethodPost, host: h.host(v), query: url.Values{}}
	v.setQuery(c.query, api.Create.Query)
	// The name goes in the path, a query parameter, a field next to the resource, or the resource itself.
	named := request.Identifier != "" && api.Create.IDParam == "" && api.Create.IDField == ""
	switch {
	case api.Create.Target == CreateOnResource:
		c.method, c.path, named = http.MethodPut, h.path(api.ResourcePath, v), false
	case api.Create.Path != "":
		c.path = h.path(api.Create.Path, v)
	default:
		c.path = h.path(api.CollectionPath, v)
	}
	if api.Create.IDParam != "" && request.Identifier != "" {
		c.query.Set(api.Create.IDParam, v["name"])
	}
	resource := h.toAPI(v, named, request.Properties)
	later := []savedCall{}
	for _, field := range api.Create.After {
		if _, ok := resource[field]; ok {
			own := api.Update.Calls[field]
			w := write{call: h.fieldCall(own, v, field, resource), sendBack: sameFields(own.SendBack), noKey: true}
			later = append(later, w.save())
			delete(resource, field)
		}
	}
	if !named {
		for field, value := range api.Body {
			setField(resource, field, v.expand(value, plain))
		}
	}
	for _, property := range api.Create.QueryProperties {
		if value, ok := request.Properties[property]; ok && value != nil {
			c.query.Set(property, fmt.Sprint(value))
		}
		delete(resource, property)
	}
	body := resource
	if api.Create.BodyField != "" {
		body = map[string]any{api.Create.BodyField: resource}
		for _, property := range api.Create.Beside {
			if value, ok := resource[property]; ok {
				body[property] = value
				delete(resource, property)
			}
		}
	}
	if api.Create.IDField != "" && request.Identifier != "" {
		setField(body, api.Create.IDField, v["name"])
	}
	c.body = body
	if api.Create.NoBody {
		c.body = nil
	}
	if api.Create.Method != "" {
		c.method = api.Create.Method
	}
	started, err := h.start(ctx, h.withKey(c, request.ClientToken), true, h.schema.ServerAssignedName, v)
	if err != nil || len(later) == 0 {
		return started, err
	}
	started.Token = step{Operation: started.Token, Then: later, Writes: 1}.next().encode()
	return started, nil
}

// start sends a start call and returns the operation to poll, if the response is one.
func (h *Handler) start(ctx context.Context, c call, create bool, assigned bool, v values) (cloudresource.Started, error) {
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
		started.Identifier = h.identifierIn(response, v)
	}
	return started, nil
}

// Update sends the fields the patch changes, in one write or several: a field the cloud takes only alone
// (api.update.alone), then each field with a call of its own (api.update.calls), and then the rest. UCP saves each
// later write as a step, so a plugin that stops between two of them loses nothing.
func (h *Handler) Update(ctx context.Context, request cloudresource.UpdateRequest) (cloudresource.Started, error) {
	target, err := patched(request)
	if err != nil {
		return cloudresource.Started{}, err
	}
	fields := changedFields(request.Patch)
	if len(fields) == 0 {
		return cloudresource.Started{}, nil
	}
	h.setDropped(request.Current, target)
	return h.sendAll(ctx, request, h.writes(ctx, request, target, fields))
}

// setDropped sets each field the update clears to the value its type says to send instead (api.update.dropped).
func (h *Handler) setDropped(current map[string]any, target map[string]any) {
	for path, value := range h.api().Update.Dropped {
		_, was := fieldAt(current, path)
		_, is := fieldAt(target, path)
		if i := strings.LastIndex(path, "."); i > 0 && was {
			// The object that held the field may be gone too.
			_, was = fieldAt(target, path[:i])
		}
		if was && !is {
			setField(target, path, value)
		}
	}
}

// sendAll sends the first write of an update, and returns the step that sends the rest.
func (h *Handler) sendAll(ctx context.Context, request cloudresource.UpdateRequest, writes []write) (cloudresource.Started, error) {
	if err := h.checkSaved(writes[1:], request.Desired); err != nil {
		return cloudresource.Started{}, err
	}
	first := writes[0].call
	if err := h.sendBack(&first, writes[0].sendBack, request.Current); err != nil {
		return cloudresource.Started{}, err
	}
	if !writes[0].noKey {
		first = h.withKey(first, request.Token)
	}
	started, err := h.start(ctx, first, false, false, nil)
	if err != nil || len(writes) == 1 {
		return started, err
	}
	next := step{Operation: started.Token, Writes: 1}
	for _, w := range writes[1:] {
		next.Then = append(next.Then, w.save())
	}
	return cloudresource.Started{Token: next.next().encode()}, nil
}

// write is one call of an update.
type write struct {
	call   call
	fields []string

	// whole is true when the body has the whole resource and not only fields.
	whole bool

	// sendBack are fields of the body the call repeats from the resource as it is when the call is sent, by the
	// resource's field.
	sendBack map[string]string

	// noKey is true when the call takes no idempotency key, and always when it is sent even after an earlier one failed.
	noKey, always bool
}

func (w write) save() savedCall {
	return savedCall{Method: w.call.method, Path: w.call.path, Query: w.call.query, Body: w.call.body, SendBack: w.sendBack, NoKey: w.noKey, Always: w.always}
}

// sameFields returns fields that a body and the resource name the same.
func sameFields(fields []string) map[string]string {
	if len(fields) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, field := range fields {
		out[field] = field
	}
	return out
}

// writes returns the calls that set fields to their target values, in order.
func (h *Handler) writes(ctx context.Context, request cloudresource.UpdateRequest, target map[string]any, fields []string) []write {
	update := h.api().Update
	v := h.withRadiusOnly(ctx, h.valuesOf(request.Scope, request.Identifier, nil))
	out := []write{}
	alone, rest := []string{}, []string{}
	for _, f := range fields {
		own, ok := update.Calls[f]
		switch {
		case ok:
			out = append(out, write{call: h.fieldCall(own, v, f, h.withWriteOnly(target, request.Desired)), fields: []string{f}, sendBack: sameFields(own.SendBack), noKey: true})
		case slices.Contains(update.Alone, f) && update.Mask != MaskWhole:
			alone = append(alone, f)
		default:
			rest = append(rest, f)
		}
	}
	if len(alone) > 0 {
		out = append([]write{{call: h.updateCall(request, v, target, alone), fields: alone, whole: update.Mask == MaskWhole, sendBack: sameFields(update.SendBack)}}, out...)
	}
	if len(rest) > 0 {
		out = append(out, write{call: h.updateCall(request, v, target, rest), fields: rest, whole: update.Mask == MaskWhole, sendBack: sameFields(update.SendBack)})
	}
	return out
}

// checkSaved refuses an update whose later writes hold a write-only value, because UCP saves them on its records.
func (h *Handler) checkSaved(later []write, desired map[string]any) error {
	for _, w := range later {
		for _, f := range w.fields {
			for _, path := range h.schema.WriteOnlyPaths() {
				segments := propertypatch.PathSegments(path)
				if (w.whole || segments[0] == f) && propertypatch.SetsAt(desired, segments) {
					return &cloudresource.Failure{
						Message:     fmt.Sprintf("%s takes these changes one at a time, and this deploy also changes %s, which holds a value Radius doesn't save between steps. Deploy the change to %s in a deploy of its own.", h.client.cloud(), f, f),
						ClientError: true, Outcome: cloudresource.OutcomeRejected,
					}
				}
			}
		}
	}
	return nil
}

// fieldCall returns the call that sets one field. A field the template no longer sets is sent empty.
func (h *Handler) fieldCall(own FieldCallAPI, v values, field string, target map[string]any) call {
	c := call{method: http.MethodPost, host: h.host(v), path: h.path(own.Path, v), query: url.Values{}}
	if own.Method != "" {
		c.method = own.Method
	}
	name := own.BodyField
	if name == "" {
		name = field
	}
	c.body = map[string]any{name: target[field]}
	return c
}

// sendBack sets the fields a call repeats from the resource as it is now.
func (h *Handler) sendBack(c *call, fields map[string]string, current map[string]any) error {
	if len(fields) == 0 {
		return nil
	}
	body, ok := c.body.(map[string]any)
	if !ok {
		return fmt.Errorf("an update of %s has no body to send fields back in", h.schema.TypeName)
	}
	if field := h.api().Update.BodyField; field != "" {
		if inner, ok := body[field].(map[string]any); ok {
			body = inner
		}
	}
	for bodyField, field := range fields {
		if value, ok := fieldAt(current, field); ok {
			setField(body, bodyField, value)
		}
	}
	return nil
}

// updateCall returns the write that sets fields to their target values with the type's usual update. Without a mask, the
// body is a JSON merge patch of those fields, or each of them whole (MaskFields). Otherwise it is the whole resource, with a mask that names the fields: a
// removed field is in the mask and not in the body, which clears it. The body has the other fields too, because some
// APIs, such as Network Services, clear or check the fields a request leaves out, whatever the mask says.
func (h *Handler) updateCall(request cloudresource.UpdateRequest, v values, target map[string]any, fields []string) call {
	update := h.api().Update
	c := h.callOf(&CallAPI{Method: update.Method, Path: update.Path, Query: update.Query}, http.MethodPatch, v)
	var resource map[string]any
	switch {
	case update.Mask == MaskNone:
		resource = mergePatch(request.Current, target, fields)
	case update.Mask == MaskFields:
		resource = wholeFields(h.withWriteOnly(target, request.Desired), fields)
	case update.Mask == MaskWhole:
		resource = h.toAPI(v, true, h.withWriteOnly(target, request.Desired))
	default:
		// Each masked field goes with the write-only values in it, which the cloud would clear otherwise. Those of other
		// fields stay out: some APIs refuse a secret the mask doesn't name.
		masked := map[string]any{}
		for _, field := range h.maskOf(request, fields) {
			if value, ok := fieldAt(request.Desired, field); ok {
				setField(masked, field, value)
			}
		}
		resource = h.toAPI(v, true, h.withWriteOnly(target, masked))
	}
	body := resource
	if update.BodyField != "" {
		body = map[string]any{update.BodyField: resource}
	}
	masked := h.maskOf(request, fields)
	switch {
	case update.Mask == MaskNone || update.Mask == MaskFields || update.Mask == MaskWhole:
	case update.Mask == MaskInBody:
		maskField := update.MaskField
		if maskField == "" {
			maskField = "updateMask"
		}
		body[maskField] = strings.Join(masked, ",")
	default:
		c.query.Set("updateMask", strings.Join(masked, ","))
	}
	c.body = body
	return c
}

// maskOf returns the fields an update's mask names: the top-level ones it changes, or with deepMask the ones inside them.
func (h *Handler) maskOf(request cloudresource.UpdateRequest, fields []string) []string {
	if h.api().Update.DeepMask {
		return h.deepFields(request, fields)
	}
	return fields
}

// deepFields returns the dotted paths an update changes in the top-level fields given, sorted. A list or a map, such as
// labels, is one field, and an object that comes or goes is all the fields in it.
func (h *Handler) deepFields(request cloudresource.UpdateRequest, fields []string) []string {
	out := []string{}
	for _, op := range request.Patch {
		segments := propertypatch.PathSegments(strings.TrimPrefix(op.Path, "/"))
		if !slices.Contains(fields, segments[0]) {
			continue
		}
		end := 1
		for end < len(segments) && h.schema.HasFields(segments[:end]) {
			end++
		}
		path := strings.Join(segments[:end], ".")
		was, _ := fieldAt(request.Current, path)
		is, _ := fieldAt(request.Desired, path)
		out = append(append(out, h.leaves(segments[:end], was)...), h.leaves(segments[:end], is)...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// leaves returns the dotted paths of the fields a value at segments has, without read-only ones.
func (h *Handler) leaves(segments []string, value any) []string {
	object, _ := value.(map[string]any)
	switch {
	case value == nil || slices.Contains(h.schema.ReadOnlyProperties, "/properties/"+strings.Join(segments, "/")):
		return nil
	case len(object) == 0 || !h.schema.HasFields(segments):
		return []string{strings.Join(segments, ".")}
	}
	out := []string{}
	for name, field := range object {
		out = append(out, h.leaves(append(slices.Clone(segments), name), field)...)
	}
	return out
}

// withWriteOnly returns target with the template's write-only values from desired, which a read never returns.
func (h *Handler) withWriteOnly(target map[string]any, desired map[string]any) map[string]any {
	out := map[string]any{}
	data, _ := json.Marshal(target)
	_ = json.Unmarshal(data, &out)
	for _, path := range h.schema.WriteOnlyPaths() {
		copyValue(out, desired, propertypatch.PathSegments(path))
	}
	return out
}

// copyValue copies the values at segments, where * is every item of a list or map, from one object to another that has
// the same objects and lists on the way.
func copyValue(to any, from any, segments []string) {
	switch f := from.(type) {
	case map[string]any:
		t, ok := to.(map[string]any)
		if !ok {
			return
		}
		for key, value := range f {
			if segments[0] != "*" && segments[0] != key {
				continue
			}
			if len(segments) == 1 {
				t[key] = value
			} else {
				copyValue(t[key], value, segments[1:])
			}
		}
	case []any:
		t, ok := to.([]any)
		if !ok || segments[0] != "*" || len(segments) == 1 {
			return
		}
		for i := range f {
			if i < len(t) {
				copyValue(t[i], f[i], segments[1:])
			}
		}
	}
}

// patched returns Current with Patch applied.
func patched(request cloudresource.UpdateRequest) (map[string]any, error) {
	current, _ := json.Marshal(request.Current)
	ops, _ := json.Marshal(request.Patch)
	patch, err := jsonpatch.DecodePatch(ops)
	if err == nil {
		current, err = patch.Apply(current)
	}
	if err != nil {
		return nil, &cloudresource.Failure{Message: "UCP's update doesn't apply to what the cloud has: " + err.Error() + ". Deploy again.", Outcome: cloudresource.OutcomeRejected}
	}
	out := map[string]any{}
	_ = json.Unmarshal(current, &out)
	return out, nil
}

// changedFields returns the top-level fields a patch changes, in order.
func changedFields(patch jsondiff.Patch) []string {
	fields := []string{}
	for _, op := range patch {
		field := strings.SplitN(strings.TrimPrefix(op.Path, "/"), "/", 2)[0]
		field = strings.NewReplacer("~1", "/", "~0", "~").Replace(field)
		if field != "" && !slices.Contains(fields, field) {
			fields = append(fields, field)
		}
	}
	slices.Sort(fields)
	return fields
}

// mergePatch returns a JSON merge patch (RFC 7386) of fields from current to target.
// wholeFields returns each field's target value whole, or null for a field the target doesn't have.
func wholeFields(target map[string]any, fields []string) map[string]any {
	out := map[string]any{}
	for _, f := range fields {
		out[f] = target[f]
	}
	return out
}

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
	v := h.withRadiusOnly(ctx, h.valuesOf(scope, identifier, nil))
	started, err := h.start(ctx, h.callOf(h.api().Delete, http.MethodDelete, v), false, false, v)
	if errors.Is(err, cloudresource.ErrNotFound) {
		return cloudresource.Started{}, cloudresource.ErrNotFound
	}
	return started, err
}

// List lists the resources of the type in the scope, following page tokens.
func (h *Handler) List(ctx context.Context, scope cloudresource.Scope) ([]cloudresource.Resource, error) {
	return h.listIn(ctx, h.valuesOf(scope, "", nil))
}

// listIn lists the resources in the collection v names.
func (h *Handler) listIn(ctx context.Context, v values) ([]cloudresource.Resource, error) {
	api := h.api()
	if api.ListField == "" {
		return nil, fmt.Errorf("the type %s can't be listed", h.schema.TypeName)
	}
	out := []cloudresource.Resource{}
	pageToken := ""
	for page := 1; ; page++ {
		query := url.Values{}
		for k, value := range api.Create.Query {
			query.Set(k, v.expand(value, plain))
		}
		if api.Read != nil && api.Read.FromList {
			for k, value := range api.Read.Query {
				query.Set(k, v.expand(value, plain))
			}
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
		if err := h.client.do(ctx, call{method: http.MethodGet, host: h.host(v), path: h.path(api.CollectionPath, v), query: query}, &response); err != nil {
			return nil, err
		}
		items, _ := response[api.ListField].([]any)
		for _, item := range items {
			body, ok := item.(map[string]any)
			if !ok {
				continue
			}
			identifier := h.identifierIn(body, v)
			if identifier == "" {
				continue
			}
			out = append(out, cloudresource.Resource{Identifier: identifier, Properties: h.fromAPI(body, v)})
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
	properties, err := h.read(ctx, request.Scope, request.Identifier)
	switch {
	case request.Operation == cloudresource.OperationDelete && err == nil:
		if status := h.api().Status; status != nil && h.api().Operation == OperationStatus {
			return cloudresource.Progress{State: textAt(properties, status.Field), Waiting: "deleted"}, nil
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
	state := textAt(properties, status.Field)
	switch {
	case slices.Contains(status.Succeeded, state):
		return cloudresource.Progress{Done: true, Identifier: request.Identifier, State: state}
	case slices.Contains(status.Failed, state):
		message := fmt.Sprintf("%s reports %s %s", h.client.cloud(), status.Field, state)
		if reason := textAt(properties, status.ErrorField); reason != "" {
			message += ": " + reason
		}
		return cloudresource.Progress{Done: true, Failure: &cloudresource.Failure{Message: message}, State: state}
	}
	return cloudresource.Progress{State: state, Waiting: strings.Join(status.Succeeded, " or ")}
}

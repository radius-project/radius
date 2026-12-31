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
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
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
	Location    string   `json:"location"`
	Required    bool     `json:"required"`
	Description string   `json:"description"`
	Enum        []string `json:"enum"`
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

// basicByDefault matches a description that says a read shows only some fields unless it asks for more.
var basicByDefault = regexp.MustCompile(`(?i)defaults?( view)? (to|is) .{0,40}basic`)

// fullView returns the view that makes a read show every field, or "" when it shows them all without one.
func fullView(get *discoveryMethod) string {
	view := get.Parameters["view"]
	if view == nil || !basicByDefault.MatchString(view.Description) {
		return ""
	}
	for _, value := range view.Enum {
		if value == "FULL" || strings.HasSuffix(value, "_FULL") || strings.HasPrefix(value, "FULL_") {
			return value
		}
	}
	return ""
}

// idParam returns the query parameter that names the resource a create makes, such as topicId, or "" when none does.
func idParam(create *discoveryMethod, scope []string) string {
	if create == nil {
		return ""
	}
	for _, name := range sortedKeys(create.Parameters) {
		lower := strings.ToLower(name)
		if create.Parameters[name].Location == "query" && scopeParam(name, scope) == "" && strings.HasSuffix(lower, "id") && !notResourceID[lower] {
			return name
		}
	}
	return ""
}

// anyParent matches the parent of a path that takes any, such as {v1Id}/{v1Id1}/, which flatPath names after the
// version.
var anyParent = regexp.MustCompile(`\{v\d+[a-z0-9]*Id\}/\{v\d+[a-z0-9]*Id1\}/`)

var versionSegment = regexp.MustCompile(`^v\d+[a-z0-9]*$`)

// split returns a method's base path and its path under it, from flatPath, whose parameters name each segment.
func (d *discoveryDocument) split(m *discoveryMethod) (string, string) {
	path := m.FlatPath
	if path == "" {
		path = m.Path
	}
	// A path that takes any parent, such as v1/{+parent}/services, has no names for it. Radius's parent is a project.
	path = anyParent.ReplaceAllString(strings.TrimPrefix(path, "/"), "projects/{projectsId}/")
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
			if c := d.candidate(doc, full, key, r); c != nil {
				doc.Candidates = append(doc.Candidates, c)
			}
			doc.Candidates = append(doc.Candidates, d.settings(doc, full, r)...)
			walk(full, r.Resources)
		}
	}
	walk("", d.Resources)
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

// discoveryCalls are the calls the reader picked for a resource.
type discoveryCalls struct {
	get, create, patch, update, delete *discoveryMethod

	// kind is the schema of the resource, and wrapper the field of the create's body that holds it, if one does.
	kind, wrapper string

	// verbs are the resource's other calls, by name, such as setLabels.
	verbs map[string]*discoveryMethod

	// listed is true when the resource can be read only from its collection's list.
	listed bool

	operation   rest.OperationStyle
	longRunning *rest.LongRunningAPI
}

// candidate returns the resource whose get returns a schema, or nil when the collection has no get.
func (d *discoveryDocument) candidate(doc *Document, full, key string, r *discoveryResource) *Candidate {
	get := r.Methods["get"]
	if get == nil {
		return d.listed(doc, full, key, r)
	}
	if get.response() == "" || d.Schemas[get.response()] == nil || len(d.Schemas[get.response()].Properties) == 0 {
		return nil
	}
	calls := &discoveryCalls{get: get, create: r.Methods["create"], patch: r.Methods["patch"], update: r.Methods["update"], delete: r.Methods["delete"], kind: get.response(), verbs: r.Methods}
	if calls.create == nil {
		calls.create = r.Methods["insert"]
	}
	_, getPath := d.split(get)
	c := &Candidate{Kind: kindFromSchema(calls.kind, key), Collection: kindName(key), Resource: full, ScopeSegments: scopeSegmentsOf(getPath), path: getPath}
	d.pick(doc, c, calls)
	return c
}

// listed returns the resource of a collection the API lists but can't read one at a time, or nil when it isn't one.
func (d *discoveryDocument) listed(doc *Document, full, key string, r *discoveryResource) *Candidate {
	list, create, del := r.Methods["list"], r.Methods["create"], r.Methods["delete"]
	if list == nil || create == nil || del == nil || d.Schemas[list.response()] == nil {
		return nil
	}
	for _, name := range sortedKeys(d.Schemas[list.response()].Properties) {
		p := d.Schemas[list.response()].Properties[name]
		if p.Type != "array" || p.Items == nil || d.Schemas[p.Items.Ref] == nil || (create.request() != p.Items.Ref && d.fieldOf(create.request(), p.Items.Ref) == "") {
			continue
		}
		_, path := d.split(del)
		calls := &discoveryCalls{get: del, create: create, patch: r.Methods["patch"], update: r.Methods["update"], delete: del, kind: p.Items.Ref, verbs: r.Methods, listed: true}
		c := &Candidate{Kind: kindFromSchema(calls.kind, key), Collection: kindName(key), Resource: full, ScopeSegments: scopeSegmentsOf(path), path: path}
		d.pick(doc, c, calls)
		return c
	}
	return nil
}

// settings returns the resources a collection reads and updates with calls named after them, such as getSettings and
// updateSettings.
func (d *discoveryDocument) settings(doc *Document, full string, r *discoveryResource) []*Candidate {
	out := []*Candidate{}
	for _, name := range sortedKeys(r.Methods) {
		what, ok := strings.CutPrefix(name, "get")
		get := r.Methods[name]
		if !ok || what == "" || get.HTTPMethod != http.MethodGet || d.isEmpty(get.response()) {
			continue
		}
		update := r.Methods["update"+what]
		if update == nil {
			update = r.Methods["set"+what]
		}
		if update == nil || update.request() != get.response() {
			continue
		}
		_, path := d.split(get)
		resource := full + "." + strings.ToLower(what[:1]) + what[1:]
		c := &Candidate{Kind: kindFromSchema(get.response(), what), Collection: what, Resource: resource, ScopeSegments: scopeSegmentsOf(path), path: path}
		calls := &discoveryCalls{get: get, delete: r.Methods["delete"+what], kind: get.response()}
		if update.HTTPMethod == http.MethodPut {
			calls.update = update
		} else {
			calls.patch = update
		}
		d.pick(doc, c, calls)
		out = append(out, c)
	}
	return out
}

// pick works out how a candidate is created and how its calls report progress, or the reason it doesn't fit.
func (d *discoveryDocument) pick(doc *Document, c *Candidate, calls *discoveryCalls) {
	calls.operation = rest.OperationNone
	c.created = calls.create != nil
	switch create := calls.create; {
	case create == nil && calls.patch.request() != calls.kind && calls.update.request() != calls.kind:
		c.Reason = "the API has no create and no update"
	case create == nil:
		// It always exists, so a deploy only updates it.
	case create.request() == "":
		c.Reason = "its create takes no resource in the body"
	case create.request() != calls.kind:
		if calls.wrapper = d.fieldOf(create.request(), calls.kind); calls.wrapper == "" {
			c.Reason = fmt.Sprintf("its create takes a %s, not the resource", create.request())
		}
	}
	c.build = func(typeName string, scope []string) (*rest.Schema, error) {
		return d.build(doc, typeName, calls, scope)
	}
	for _, m := range []*discoveryMethod{calls.create, calls.patch, calls.update, calls.delete} {
		if m == nil {
			continue
		}
		ref := m.response()
		if ref == calls.kind || d.isEmpty(ref) {
			continue
		}
		lr, ok := d.operation(ref)
		switch {
		case ok:
			calls.operation, calls.longRunning = rest.OperationLongRunning, lr
		case m == calls.create && d.fieldOf(ref, calls.kind) == "" && c.Reason == "":
			c.Reason = fmt.Sprintf("its %s returns a %s, which reports progress in a way Radius doesn't support yet", m.HTTPMethod, ref)
		}
	}
}

// fieldOf returns the field of a schema that holds another, such as cluster for CreateClusterRequest and Cluster.
func (d *discoveryDocument) fieldOf(ref, kind string) string {
	if d.Schemas[ref] == nil {
		return ""
	}
	for _, name := range sortedKeys(d.Schemas[ref].Properties) {
		if d.Schemas[ref].Properties[name].Ref == kind {
			return name
		}
	}
	return ""
}

func (d *discoveryDocument) build(doc *Document, typeName string, calls *discoveryCalls, scope []string) (*rest.Schema, error) {
	kindSchema := d.Schemas[calls.kind]
	base, getPath := d.split(calls.get)
	nameParam := ownParam(getPath)
	if strings.Contains(getPath, "{name}") {
		// The name isn't always last, such as rrsets/{name}/{type}.
		nameParam = "name"
	}
	resource, err := template(getPath, nameParam, scope, doc.PathDefaults)
	if err != nil {
		return nil, err
	}
	s := &rest.Schema{}
	s.TypeName = typeName
	s.Description = firstLine(kindSchema.Description)
	s.PrimaryIdentifier = []string{"/properties/name"}
	api := &s.API
	api.Host = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(d.RootURL, "https://"), "http://"), "/")
	if doc.Host != "" {
		api.Host, api.GlobalHost = doc.Host, doc.GlobalHost
	}
	api.BasePath = base
	api.ResourcePath = resource.path
	api.Operation, api.LongRunning = calls.operation, calls.longRunning
	// A path that takes the full resource name, such as v1/{+name}, means the API's name field holds it too, unless its
	// description says it is only the last part. A create that takes the last part apart leaves a read-only name with
	// nothing else to hold.
	if name := kindSchema.Properties["name"]; name != nil {
		apart := idParam(calls.create, scope) != "" && (name.ReadOnly || describedReadOnly(name.Description))
		api.FullName = strings.Contains(calls.get.Path, "{+") && (name.Description == "" || apart || describedFullName(name.Description))
	}

	// The fields, and what their descriptions say about them.
	conv := &discoveryConverter{doc: d, definitions: map[string]any{}, readOnly: set{}, writeOnly: set{}, createOnly: set{}, reference: set{}}
	if calls.create != nil {
		conv.createID = calls.create.ID
	}
	properties := map[string]any{}
	required := []string{}
	for _, name := range sortedKeys(kindSchema.Properties) {
		p := kindSchema.Properties[name]
		properties[name] = conv.convert(p)
		conv.rules(p, "/properties/"+name, []string{})
		if describedRequired(p.Description) || (conv.createID != "" && slices.Contains(p.Annotations.Required, conv.createID)) {
			required = append(required, name)
		}
	}

	collection := ""
	if i := strings.LastIndex(resource.path, "/"); i >= 0 {
		collection = resource.path[:i]
	}
	switch {
	case calls.create == nil:
		api.Create.Target = rest.CreateNever
		if calls.delete == nil {
			s.Metadata.OnDelete = cloudresource.OnDeleteNothing
		}
		if nameParam == "" {
			// A resource with a fixed path has a fixed name too, its last part, such as settings.
			s.Defaults = map[string]string{"/properties/name": resource.path[strings.LastIndex(resource.path, "/")+1:]}
		}
	default:
		if err := d.readCreate(s, calls, collection, nameParam, scope, doc.PathDefaults, properties, conv); err != nil {
			return nil, err
		}
		if calls.delete == nil {
			// The cloud keeps it, such as a KMS key ring, so deleting it from Radius only forgets it.
			s.Metadata.OnDelete = cloudresource.OnDeleteNothing
		}
	}
	d.repeatPath(s, kindSchema, nameParam, resource, scope, conv)
	d.readUpdate(s, calls, resource, nameParam, scope, doc.PathDefaults, conv)
	if query := nameInQuery(calls.delete, nameParam); query != nil {
		_, path := d.split(calls.delete)
		if t, err := template(path, ownParam(path), scope, doc.PathDefaults); err == nil {
			api.Delete = &rest.CallAPI{Path: t.path, Query: query}
		}
	} else if query := scopeInQuery(calls.delete, scope); query != nil {
		api.Delete = &rest.CallAPI{Query: query}
	}
	if query := scopeInQuery(calls.get, scope); query != nil {
		api.Read = &rest.CallAPI{Query: query}
	}

	if list := calls.verbs["list"]; list != nil && d.Schemas[list.response()] != nil {
		for _, field := range sortedKeys(d.Schemas[list.response()].Properties) {
			p := d.Schemas[list.response()].Properties[field]
			if p.Type == "array" && p.Items != nil && p.Items.Ref == calls.kind {
				api.ListField = field
			}
		}
		if api.CollectionPath == "" {
			api.CollectionPath = collection
		}
	}
	api.Gone = goneState(kindSchema)
	if calls.listed {
		api.Read = &rest.CallAPI{FromList: true}
	} else if view := fullView(calls.get); view != "" {
		api.Read = &rest.CallAPI{Query: map[string]string{"view": view}}
	}

	if _, fixed := s.Defaults["/properties/name"]; !fixed && !slices.Contains(required, "name") {
		required = append(required, "name")
	}
	if properties["name"] == nil || api.NameField != "" {
		properties["name"] = map[string]any{"type": "string", "description": "The resource's name."}
	}
	conv.readOnly.clear("/properties/name")
	conv.createOnly.add("/properties/name")
	if api.FullName {
		// The handler shows the full resource name in id, which other resources reference.
		if properties["id"] == nil {
			properties["id"] = map[string]any{"type": "string", "description": "The resource's full name, such as projects/p/topics/t."}
		}
		conv.readOnly.add("/properties/id")
	}
	required = addParents(s, resource, properties, required)
	for _, p := range resource.parents {
		conv.readOnly.clear("/properties/" + p.property)
		conv.createOnly.add("/properties/" + p.property)
	}
	s.Metadata.IdentityScope = identityScope(resource.path, scope)
	if s.ServerAssignedName {
		if !conv.nameOptional {
			conv.readOnly.add("/properties/name")
		}
		required = slices.DeleteFunc(required, func(name string) bool { return name == "name" })
	}
	if api.Update.Method == "" {
		for name := range properties {
			if _, ok := api.Update.Calls[name]; !ok {
				conv.createOnly.add("/properties/" + name)
			}
		}
	}
	for pointer, on := range conv.readOnly {
		if on {
			conv.createOnly[pointer] = false
		}
	}
	required = slices.DeleteFunc(required, func(name string) bool { return conv.readOnly["/properties/"+name] })
	s.Properties = properties
	if len(conv.definitions) > 0 {
		s.Definitions = conv.definitions
	}
	slices.Sort(required)
	s.Required = slices.Compact(required)
	s.ReadOnlyProperties = conv.readOnly.sorted()
	s.WriteOnlyProperties = conv.writeOnly.sorted()
	s.CreateOnlyProperties = conv.createOnly.sorted()
	for _, pointer := range conv.reference.sorted() {
		if top := "/properties/" + strings.SplitN(strings.TrimPrefix(pointer, "/properties/"), "/", 2)[0]; !conv.readOnly[pointer] && !conv.readOnly[top] && top != "/properties/name" {
			s.ReferenceProperties = append(s.ReferenceProperties, pointer)
		}
	}
	return s, nil
}

// readCreate works out where the create goes, and where it puts the resource and its name.
func (d *discoveryDocument) readCreate(s *rest.Schema, calls *discoveryCalls, collection, nameParam string, scope []string, defaults map[string]string, properties map[string]any, conv *discoveryConverter) error {
	api, create := &s.API, calls.create
	_, createPath := d.split(create)
	path, err := template(createPath, nameParam, scope, defaults)
	if err != nil {
		return fmt.Errorf("its create: %w", err)
	}
	api.Create.Method = create.HTTPMethod
	switch path.path {
	case api.ResourcePath:
		api.Create.Target = rest.CreateOnResource
	case collection:
		api.Create.Target = rest.CreateOnCollection
		api.CollectionPath = collection
	default:
		for _, p := range path.parents {
			if !strings.Contains(api.ResourcePath, "{"+p.property+"}") {
				return fmt.Errorf("its create goes to %s, which needs %s", createPath, p.property)
			}
		}
		api.Create.Target, api.Create.Path = rest.CreateOnCollection, path.path
	}

	// Fields next to a wrapped resource: its name, and options such as a Bigtable instance's clusters.
	if calls.wrapper != "" {
		api.Create.BodyField = calls.wrapper
		request := d.Schemas[create.request()]
		for _, name := range sortedKeys(request.Properties) {
			p := request.Properties[name]
			switch {
			case name == calls.wrapper || name == "parent" || scopeParam(name, scope) != "" || propertyName(name) == "zone" || strings.EqualFold(name, "requestId") || name == "validateOnly" || describedDeprecated(p.Description):
			case api.Create.IDField == "" && p.Type == "string" && strings.HasSuffix(name, "Id"):
				api.Create.IDField = name
			case properties[name] == nil:
				properties[name] = conv.convert(p)
				conv.createOnly.add("/properties/" + name)
				conv.writeOnly.add("/properties/" + name)
				api.Create.Beside = append(api.Create.Beside, name)
			}
		}
	}

	for _, name := range sortedKeys(create.Parameters) {
		p := create.Parameters[name]
		if p.Location != "query" {
			continue
		}
		switch {
		case scopeParam(name, scope) != "":
			if p.Required {
				if api.Create.Query == nil {
					api.Create.Query = map[string]string{}
				}
				api.Create.Query[name] = scopeParam(name, scope)
			}
		case api.Create.Target == rest.CreateOnCollection && api.Create.IDField == "" && name == idParam(create, scope):
			api.Create.IDParam = name
		case p.Required:
			api.Create.QueryProperties = append(api.Create.QueryProperties, name)
			if properties[name] == nil {
				properties[name] = map[string]any{"type": "string", "description": "An option of the create."}
				conv.writeOnly.add("/properties/" + name)
			}
			conv.createOnly.add("/properties/" + name)
		}
	}
	if all := []*discoveryMethod{create, calls.patch, calls.update, calls.delete}; allTake(all, "requestId") {
		api.RequestIDParam = "requestId"
	}
	if name := d.Schemas[calls.kind].Properties["name"]; api.Create.IDParam != "" && api.FullName && name != nil && describedRequired(name.Description) {
		// Some APIs, such as Eventarc, want the full name in the body too, though the ID is a parameter.
		api.Body = map[string]string{"name": api.ResourcePath}
	}
	if api.Create.Target == rest.CreateOnResource || api.Create.IDParam != "" || api.Create.IDField != "" {
		return nil
	}

	kind := d.Schemas[calls.kind]
	name := kind.Properties["name"]
	listed := calls.verbs["list"] != nil
	switch {
	case name != nil && (!api.FullName || (!describedAssigned(name) && (describedGiven(name.Description) || !listed))):
	case name == nil && d.nameField(kind, calls.get, nameParam) != "":
		api.NameField = d.nameField(kind, calls.get, nameParam)
	default:
		// The cloud picks the name, unless the template sets one and the API may take it. A create whose reply is lost is
		// found by the display name it was made with.
		s.ServerAssignedName = true
		conv.nameOptional = name != nil && !describedAssigned(name)
		find := &rest.FindAPI{}
		for _, field := range []string{"displayName", "title", "description"} {
			if kind.Properties[field] != nil && find.Field == "" {
				find.Field = field
			}
		}
		for _, field := range []string{"createTime", "creationTime", "creationTimestamp"} {
			if kind.Properties[field] != nil && find.CreatedField == "" {
				find.CreatedField = field
			}
		}
		if kind.Properties["creationRecord"] != nil && find.CreatedField == "" {
			find.CreatedField = "creationRecord.mutateTime"
		}
		api.Find = find
	}
	return nil
}

// goneState returns the field that shows a resource the API still returns after a delete, such as deleted, or a state of
// DELETED, or nil when the resource has none.
func goneState(kind *discoverySchema) *rest.GoneAPI {
	if p := kind.Properties["deleted"]; p != nil && p.Type == "boolean" {
		return &rest.GoneAPI{Field: "deleted", Values: []string{"true"}}
	}
	for _, field := range []string{"state", "status", "lifecycleState"} {
		if kind.Properties[field] == nil {
			continue
		}
		values := []string{}
		for _, value := range kind.Properties[field].Enum {
			if value == "DELETED" || value == "SOFT_DELETED" || value == "DELETE_REQUESTED" {
				values = append(values, value)
			}
		}
		if len(values) > 0 {
			return &rest.GoneAPI{Field: field, Values: values}
		}
	}
	if p := kind.Properties["deleteTime"]; p != nil && p.ReadOnly {
		return &rest.GoneAPI{Field: "deleteTime"}
	}
	return nil
}

// setsField matches a call that gives a field a new value, such as setLabels or resize, and not one that adds to it, such
// as addResourcePolicies.
var setsField = regexp.MustCompile(`^(set|resize|expand)`)

// notResourceID are query parameters of a create that end in ID and name something else than the resource.
var notResourceID = map[string]bool{"requestid": true, "clientrequestid": true, "clientoperationid": true, "operationid": true, "parentid": true}

// allTake reports whether every method there is takes the query parameter.
func allTake(methods []*discoveryMethod, param string) bool {
	for _, m := range methods {
		if m == nil {
			continue
		}
		if _, ok := m.Parameters[param]; !ok {
			return false
		}
	}
	return true
}

// nameField returns the field that holds the resource's own name, when that isn't name: the one its path parameter is
// named after, such as clusterName, or datasetReference.datasetId.
func (d *discoveryDocument) nameField(kind *discoverySchema, get *discoveryMethod, nameParam string) string {
	// flatPath names a parameter after its collection, such as datasetsId, and path after the field, datasetId.
	for _, param := range []string{nameParam, lastParam(get.Path)} {
		if kind.Properties[param] != nil {
			return param
		}
		if field := param + "Name"; kind.Properties[field] != nil && kind.Properties[field].Type == "string" && !kind.Properties[field].ReadOnly {
			return field
		}
		for _, field := range sortedKeys(kind.Properties) {
			if strings.HasSuffix(field, "Reference") && d.resolve(kind.Properties[field]).Properties[param] != nil {
				return field + "." + param
			}
		}
	}
	return ""
}

// repeatPath finds the fields of a resource that repeat its path, such as projectId or datasetReference.projectId. The
// handler fills them in, so a template doesn't set them.
func (d *discoveryDocument) repeatPath(s *rest.Schema, kind *discoverySchema, nameParam string, resource resourceTemplate, scope []string, conv *discoveryConverter) {
	repeat := func(prefix string, fields map[string]*discoverySchema) {
		for _, field := range sortedKeys(fields) {
			value := scopeParam(field, scope)
			for _, p := range resource.parents {
				if p.param == field || (p.property == propertyName(field) && paramSuffix.MatchString(field)) {
					value = "{" + p.property + "}"
				}
			}
			if value == "" || field == nameParam || prefix+field == s.API.NameField || fields[field].Type != "string" || conv.readOnly["/properties/"+field] || !strings.Contains(resource.path, value) {
				continue
			}
			if s.API.Body == nil {
				s.API.Body = map[string]string{}
			}
			s.API.Body[prefix+field] = value
			if prefix == "" {
				conv.readOnly.add("/properties/" + field)
			}
		}
	}
	if !s.API.FullName {
		// With a full name in the body, a locationId says something else, such as a Redis instance's zone.
		repeat("", kind.Properties)
	}
	if reference, _, ok := strings.Cut(s.API.NameField, "."); ok {
		repeat(reference+".", d.resolve(kind.Properties[reference]).Properties)
		conv.readOnly.add("/properties/" + reference)
	} else if s.API.NameField != "" {
		conv.readOnly.add("/properties/" + s.API.NameField)
	}
}

// maskField returns the field of a request that holds the field mask, such as updateMask or fieldMask, or "".
func (d *discoveryDocument) maskField(ref string) string {
	fields := d.Schemas[ref].Properties
	for _, name := range sortedKeys(fields) {
		if name == "updateMask" || fields[name].Format == "google-fieldmask" {
			return name
		}
	}
	return ""
}

// nameInQuery returns the query that names the resource in a call on its collection, such as DELETE users?name=, or nil
// when the call's path names it.
func nameInQuery(m *discoveryMethod, nameParam string) map[string]string {
	if m == nil || nameParam == "" || m.Parameters[nameParam] == nil || m.Parameters[nameParam].Location != "query" {
		return nil
	}
	return map[string]string{nameParam: "{name}"}
}

// scopeInQuery returns the query parameters a call requires that are parts of the scope, such as projectId, or nil.
func scopeInQuery(m *discoveryMethod, scope []string) map[string]string {
	if m == nil {
		return nil
	}
	var query map[string]string
	for name, p := range m.Parameters {
		if value := scopeParam(name, scope); p.Location == "query" && p.Required && value != "" {
			if query == nil {
				query = map[string]string{}
			}
			query[name] = value
		}
	}
	return query
}

// readUpdate works out how the resource changes: a PATCH with a field mask, a PUT of the whole resource, or a PATCH as a
// merge patch, and the fields that have a call of their own.
func (d *discoveryDocument) readUpdate(s *rest.Schema, calls *discoveryCalls, resource resourceTemplate, nameParam string, scope []string, defaults map[string]string, conv *discoveryConverter) {
	api, kind := &s.API, d.Schemas[calls.kind]
	method := calls.patch
	masked := calls.patch != nil && calls.patch.Parameters["updateMask"] != nil
	switch {
	case masked && calls.patch.request() == calls.kind:
		api.Update.Method, api.Update.Mask = calls.patch.HTTPMethod, rest.MaskInQuery
	case calls.patch != nil && d.fieldOf(calls.patch.request(), calls.kind) != "" && d.maskField(calls.patch.request()) != "":
		api.Update.Method, api.Update.Mask = calls.patch.HTTPMethod, rest.MaskInBody
		if field := d.maskField(calls.patch.request()); field != "updateMask" {
			api.Update.MaskField = field
		}
		api.Update.BodyField = d.fieldOf(calls.patch.request(), calls.kind)
	case calls.update != nil && calls.update.request() == calls.kind && calls.update.HTTPMethod == http.MethodPut:
		// Without a mask, many a PATCH ignores a null, so the value a template drops would stay. A PUT clears it.
		method = calls.update
		api.Update.Method, api.Update.Mask = http.MethodPut, rest.MaskWhole
	case calls.patch != nil && calls.patch.request() == calls.kind:
		api.Update.Method, api.Update.Mask = calls.patch.HTTPMethod, rest.MaskNone
		if strings.Contains(calls.patch.Path, "{+") {
			// An API of this style without a mask replaces every field the body has, with all of its own fields.
			api.Update.Mask = rest.MaskWhole
		}
	case calls.update != nil && calls.update.request() == calls.kind:
		method = calls.update
		api.Update.Method, api.Update.Mask = calls.update.HTTPMethod, rest.MaskNone
		if _, ok := calls.update.Parameters["updateMask"]; ok {
			api.Update.Mask = rest.MaskInQuery
		}
	}
	if api.Update.Method != "" {
		_, path := d.split(method)
		if t, err := template(path, ownParam(path), scope, defaults); err == nil && t.path != api.ResourcePath {
			api.Update.Path = t.path
			api.Update.Query = nameInQuery(method, nameParam)
		}
		if kind.Properties["fingerprint"] != nil {
			api.Update.SendBack = []string{"fingerprint"}
		}
	}

	// A call on the resource whose body is one of its fields, such as setLabels, changes that field.
	for _, name := range sortedKeys(calls.verbs) {
		m := calls.verbs[name]
		_, path := d.split(m)
		_, getPath := d.split(calls.get)
		// A verb may name the resource's parameter differently, such as addresses/{resource}/setLabels.
		verb, ok := strings.CutPrefix(paramPattern.ReplaceAllString(path, "{}"), paramPattern.ReplaceAllString(getPath, "{}"))
		if !ok || !setsField.MatchString(name) || m.HTTPMethod != http.MethodPost || len(verb) < 2 || d.Schemas[m.request()] == nil {
			continue
		}
		field, sendBack := "", []string{}
		fields := 0
		for _, p := range sortedKeys(d.Schemas[m.request()].Properties) {
			switch {
			case strings.HasSuffix(strings.ToLower(p), "fingerprint") && kind.Properties[p] != nil:
				sendBack = append(sendBack, p)
			default:
				field, fields = p, fields+1
			}
		}
		if fields != 1 || kind.Properties[field] == nil || conv.readOnly["/properties/"+field] {
			continue
		}
		if api.Update.Calls == nil {
			api.Update.Calls = map[string]rest.FieldCallAPI{}
		}
		if _, taken := api.Update.Calls[field]; !taken {
			api.Update.Calls[field] = rest.FieldCallAPI{Path: resource.path + verb, SendBack: sendBack}
			conv.createOnly.clear("/properties/" + field)
			if calls.create != nil && describedLater(kind.Properties[field].Description) {
				api.Create.After = append(api.Create.After, field)
			}
		}
	}
}

// discoveryConverter turns Discovery schemas into JSON Schemas, collecting the ones they reference as definitions,
// and the pointers of the fields whose descriptions say they are read-only or immutable.
type discoveryConverter struct {
	doc                                        *discoveryDocument
	definitions                                map[string]any
	readOnly, writeOnly, createOnly, reference set
	createID                                   string

	// nameOptional is true when the cloud picks the name of a resource that has none.
	nameOptional bool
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
	secret := s.Type == "string" && holdsSecret(pointer[strings.LastIndex(pointer, "/")+1:], s.Description)
	if s.ReadOnly || describedReadOnly(s.Description) {
		c.readOnly.add(pointer)
		if secret {
			// A secret the cloud made and shows in every read. Radius doesn't pass it on.
			c.writeOnly.add(pointer)
		}
		return
	}
	if describedImmutable(s.Description) {
		c.createOnly.add(pointer)
	}
	if describedWriteOnly(s.Description) || secret {
		c.writeOnly.add(pointer)
	}
	if describedReference(s.Description) {
		switch {
		case s.Type == "string":
			c.reference.add(pointer)
		case s.Items != nil && s.Items.Type == "string":
			c.reference.add(pointer + "/*")
		}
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

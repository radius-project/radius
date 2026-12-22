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

// Package gcpfake is an in-memory fake of the Google APIs UCP's GCP plane calls, so every flow can be tested without
// a GCP project. It enforces each API's real request shape and rejects anything else with the error the real API
// returns, so a handler that sends the wrong shape fails against the fake first:
//
//   - Cloud Storage buckets: POST storage/v1/b?project=P with the name in the body, PATCH with no field mask (a
//     mask is rejected) and null to clear a field, no long-running operations.
//   - Pub/Sub topics and subscriptions: create by PUT v1/projects/P/topics/T (POST is rejected), PATCH with the mask
//     inside the body as {topic, updateMask} (a mask in the query is rejected), and eventual consistency: a read soon
//     after a create may answer 404 for Options.ConsistencyDelay. A subscription needs its topic's full name.
//   - Artifact Registry repositories, the long-running-operation variant: POST
//     v1/projects/P/locations/L/repositories?repositoryId=R returns a google.longrunning.Operation, which is done
//     after Options.OperationPolls reads of v1/{operation name}; PATCH takes the mask as the updateMask query
//     parameter.
//
// Every call needs an Authorization: Bearer header. A duplicate create gets 409 ALREADY_EXISTS, and a read after a
// delete 404 NOT_FOUND. The fake also runs as a binary (cmd/gcp-fake), so UCP can point its GCP endpoint at it.
package gcpfake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Options configure the fake.
type Options struct {
	// ConsistencyDelay is how long after a create Pub/Sub reads answer 404, as the real API may.
	ConsistencyDelay time.Duration

	// OperationPolls is how many reads of a long-running operation answer done: false before it is done.
	OperationPolls int

	// ProjectNumber is the number the fake reports for every project. Empty means 123456789012.
	ProjectNumber string

	// Now returns the current time. nil means time.Now.
	Now func() time.Time
}

// Request is a call the fake received.
type Request struct {
	Method string
	Path   string
	Query  url.Values
	Body   map[string]any
}

// Fake is the fake. It is an http.Handler.
type Fake struct {
	options Options

	mu         sync.Mutex
	resources  map[string]map[string]any
	createdAt  map[string]time.Time
	operations map[string]*operation
	nextOp     int
	requests   []Request
	inject     func(r *http.Request) (int, string)
}

type operation struct {
	name     string
	polls    int
	key      string
	resource map[string]any
	delete   bool
}

// New creates a Fake.
func New(options Options) *Fake {
	if options.ProjectNumber == "" {
		options.ProjectNumber = "123456789012"
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &Fake{options: options, resources: map[string]map[string]any{}, createdAt: map[string]time.Time{}, operations: map[string]*operation{}}
}

// NewServer starts an httptest server for a new Fake. Close the server when done.
func NewServer(options Options) (*Fake, *httptest.Server) {
	f := New(options)
	return f, httptest.NewServer(f)
}

// Requests returns the calls the fake received, in order.
func (f *Fake) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// Inject makes the fake answer a call with an error when fn returns a status other than 0, before anything else, for
// tests of failures such as a 503 the real API can return.
func (f *Fake) Inject(fn func(r *http.Request) (status int, message string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inject = fn
}

// Get returns a copy of the resource the fake holds at key, such as storage/b/NAME or pubsub/projects/P/topics/T, or
// nil.
func (f *Fake) Get(key string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return clone(f.resources[key])
}

// Put stores a resource at key as if it had been created long ago, for tests of resources made outside Radius.
func (f *Fake) Put(key string, resource map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resources[key] = clone(resource)
	f.createdAt[key] = time.Time{}
}

// Delete removes the resource at key, as if it had been deleted outside Radius.
func (f *Fake) Delete(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.resources, key)
	delete(f.createdAt, key)
}

// Keys returns the keys of the resources the fake holds.
func (f *Fake) Keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := []string{}
	for k := range f.resources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ServeHTTP serves a call.
func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	body := map[string]any{}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &body); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid JSON payload received: "+err.Error())
			return
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, Request{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Body: clone(body)})

	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Request is missing required authentication credential. Expected OAuth 2 access token.")
		return
	}
	if f.inject != nil {
		if status, message := f.inject(r); status != 0 {
			writeError(w, status, statusName(status), message)
			return
		}
	}

	path := strings.Trim(r.URL.Path, "/")
	segments := strings.Split(path, "/")
	switch {
	case path == "storage/v1/b" || strings.HasPrefix(path, "storage/v1/b/"):
		f.storage(w, r, segments[3:], body)
	case len(segments) >= 4 && segments[0] == "v1" && segments[1] == "projects" && (segments[3] == "topics" || segments[3] == "subscriptions"):
		f.pubsub(w, r, segments[1:], body)
	case len(segments) >= 6 && segments[0] == "v1" && segments[1] == "projects" && segments[3] == "locations" && segments[5] == "operations":
		f.getOperation(w, r, strings.Join(segments[1:], "/"))
	case len(segments) >= 6 && segments[0] == "v1" && segments[1] == "projects" && segments[3] == "locations" && segments[5] == "repositories":
		f.repositories(w, r, segments[1:], body)
	default:
		writeError(w, http.StatusNotFound, "NOT_FOUND", "The fake doesn't serve "+r.Method+" /"+path)
	}
}

// storage serves storage/v1/b and storage/v1/b/{bucket}.
func (f *Fake) storage(w http.ResponseWriter, r *http.Request, rest []string, body map[string]any) {
	query := r.URL.Query()
	if len(rest) == 0 {
		switch r.Method {
		case http.MethodPost:
			if query.Get("project") == "" {
				writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Required parameter: project")
				return
			}
			name, _ := body["name"].(string)
			if name == "" {
				writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Required: name")
				return
			}
			key := "storage/b/" + name
			if f.resources[key] != nil {
				writeError(w, http.StatusConflict, "ALREADY_EXISTS", "Your previous request to create the named bucket succeeded and you already own it.")
				return
			}
			now := f.options.Now().UTC().Format(time.RFC3339Nano)
			bucket := clone(body)
			setDefault(bucket, "location", "US")
			setDefault(bucket, "storageClass", "STANDARD")
			setDefault(bucket, "rpo", "DEFAULT")
			normalizeBucket(bucket)
			bucket["kind"] = "storage#bucket"
			bucket["id"] = name
			bucket["selfLink"] = "https://www.googleapis.com/storage/v1/b/" + name
			bucket["projectNumber"] = f.options.ProjectNumber
			bucket["metageneration"] = "1"
			bucket["etag"] = "CAE="
			bucket["timeCreated"] = now
			bucket["updated"] = now
			bucket["locationType"] = "region"
			bucket["x-project"] = query.Get("project")
			f.resources[key] = bucket
			f.createdAt[key] = f.options.Now()
			writeJSON(w, http.StatusOK, withoutInternal(bucket))
		case http.MethodGet:
			if query.Get("project") == "" {
				writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Required parameter: project")
				return
			}
			items := []any{}
			for _, k := range f.sortedKeys("storage/b/") {
				if f.resources[k]["x-project"] == query.Get("project") {
					items = append(items, withoutInternal(f.resources[k]))
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"kind": "storage#buckets", "items": items})
		default:
			writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", r.Method+" is not allowed on storage/v1/b")
		}
		return
	}

	key := "storage/b/" + rest[0]
	bucket := f.resources[key]
	if bucket == nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "The specified bucket does not exist.")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, withoutInternal(bucket))
	case http.MethodPatch:
		if query.Has("updateMask") || body["updateMask"] != nil {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid argument: updateMask. Cloud Storage patches the fields the request sets.")
			return
		}
		for _, field := range []string{"name", "location", "id", "kind", "selfLink", "projectNumber", "timeCreated"} {
			if v, ok := body[field]; ok && !reflect.DeepEqual(v, bucket[field]) {
				writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid argument: the field "+field+" can't be changed.")
				return
			}
		}
		mergePatch(bucket, body)
		normalizeBucket(bucket)
		bucket["metageneration"] = fmt.Sprint(atoi(bucket["metageneration"]) + 1)
		bucket["updated"] = f.options.Now().UTC().Format(time.RFC3339Nano)
		writeJSON(w, http.StatusOK, withoutInternal(bucket))
	case http.MethodDelete:
		delete(f.resources, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", r.Method+" is not allowed on a bucket")
	}
}

// pubsub serves v1/projects/{p}/topics[/{t}] and v1/projects/{p}/subscriptions[/{s}].
func (f *Fake) pubsub(w http.ResponseWriter, r *http.Request, segments []string, body map[string]any) {
	collection := segments[2]
	singular := strings.TrimSuffix(collection, "s")
	if len(segments) == 3 {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "Pub/Sub creates a "+singular+" with PUT on its name, not "+r.Method+" on the collection")
			return
		}
		prefix := "pubsub/" + strings.Join(segments, "/") + "/"
		items := []any{}
		for _, k := range f.sortedKeys(prefix) {
			if f.visible(k) {
				items = append(items, withoutInternal(f.resources[k]))
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{collection: items})
		return
	}
	if len(segments) != 4 {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Resource not found")
		return
	}
	full := strings.Join(segments, "/")
	key := "pubsub/" + full
	existing := f.resources[key]
	query := r.URL.Query()

	switch r.Method {
	case http.MethodPut:
		if name, ok := body["name"].(string); ok && name != full {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "The "+singular+" name in the body doesn't match the URL")
			return
		}
		if existing != nil {
			writeError(w, http.StatusConflict, "ALREADY_EXISTS", strings.ToUpper(singular[:1])+singular[1:]+" already exists")
			return
		}
		resource := clone(body)
		resource["name"] = full
		// tags are input only: they bind resource manager tags at create, and a read never returns them.
		delete(resource, "tags")
		if collection == "subscriptions" {
			topic, _ := resource["topic"].(string)
			if !strings.HasPrefix(topic, "projects/") || !strings.Contains(topic, "/topics/") {
				writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid resource name given (name="+topic+"). Refer to https://cloud.google.com/pubsub/docs/pubsub-basics#resource_names for more information.")
				return
			}
			if f.resources["pubsub/"+topic] == nil {
				writeError(w, http.StatusNotFound, "NOT_FOUND", "Resource not found (resource="+topic[strings.LastIndex(topic, "/")+1:]+").")
				return
			}
			setDefault(resource, "ackDeadlineSeconds", float64(10))
			setDefault(resource, "messageRetentionDuration", "604800s")
			setDefault(resource, "expirationPolicy", map[string]any{"ttl": "2678400s"})
		}
		resource["state"] = "ACTIVE"
		if collection == "topics" {
			setDefault(resource, "messageStoragePolicy", map[string]any{"allowedPersistenceRegions": []any{"us-central1", "us-east1", "europe-west1"}})
		}
		normalizePubSub(resource)
		f.resources[key] = resource
		f.createdAt[key] = f.options.Now()
		writeJSON(w, http.StatusOK, resource)
	case http.MethodGet:
		if existing == nil || !f.visible(key) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "Resource not found (resource="+segments[3]+").")
			return
		}
		writeJSON(w, http.StatusOK, existing)
	case http.MethodPatch:
		if query.Has("updateMask") {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Pub/Sub takes updateMask in the request body, not the query")
			return
		}
		if existing == nil {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "Resource not found (resource="+segments[3]+").")
			return
		}
		update, _ := body[singular].(map[string]any)
		mask, _ := body["updateMask"].(string)
		if update == nil || mask == "" {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "The request needs "+singular+" and updateMask in the body")
			return
		}
		if name, ok := update["name"].(string); ok && name != full {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "The "+singular+" name in the body doesn't match the URL")
			return
		}
		for _, field := range strings.Split(mask, ",") {
			field = strings.TrimSpace(field)
			if field == "name" || field == "topic" || field == "state" || field == "tags" {
				writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid update_mask provided: the field "+field+" can't be updated")
				return
			}
		}
		for _, field := range strings.Split(mask, ",") {
			field = strings.TrimSpace(field)
			if v, ok := update[field]; ok {
				existing[field] = v
			} else {
				delete(existing, field)
			}
		}
		normalizePubSub(existing)
		writeJSON(w, http.StatusOK, existing)
	case http.MethodDelete:
		if existing == nil {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "Resource not found (resource="+segments[3]+").")
			return
		}
		delete(f.resources, key)
		delete(f.createdAt, key)
		writeJSON(w, http.StatusOK, map[string]any{})
	default:
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", r.Method+" is not allowed")
	}
}

// visible reports whether a Pub/Sub read shows the resource yet.
func (f *Fake) visible(key string) bool {
	created, ok := f.createdAt[key]
	return !ok || f.options.Now().Sub(created) >= f.options.ConsistencyDelay
}

// repositories serves v1/projects/{p}/locations/{l}/repositories[/{r}] with long-running operations.
func (f *Fake) repositories(w http.ResponseWriter, r *http.Request, segments []string, body map[string]any) {
	query := r.URL.Query()
	parent := strings.Join(segments[:4], "/")
	if len(segments) == 5 {
		switch r.Method {
		case http.MethodPost:
			id := query.Get("repositoryId")
			if id == "" {
				writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Request is missing required field repository_id")
				return
			}
			full := parent + "/repositories/" + id
			key := "artifactregistry/" + full
			if f.resources[key] != nil {
				writeError(w, http.StatusConflict, "ALREADY_EXISTS", "the repository already exists")
				return
			}
			resource := clone(body)
			resource["name"] = full
			setDefault(resource, "format", "DOCKER")
			now := f.options.Now().UTC().Format(time.RFC3339Nano)
			resource["createTime"], resource["updateTime"] = now, now
			writeJSON(w, http.StatusOK, f.startOperation(parent, key, resource, false))
		case http.MethodGet:
			items := []any{}
			for _, k := range f.sortedKeys("artifactregistry/" + parent + "/repositories/") {
				items = append(items, f.resources[k])
			}
			writeJSON(w, http.StatusOK, map[string]any{"repositories": items})
		default:
			writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", r.Method+" is not allowed")
		}
		return
	}
	full := strings.Join(segments, "/")
	key := "artifactregistry/" + full
	existing := f.resources[key]
	if existing == nil {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Requested entity was not found.")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, existing)
	case http.MethodPatch:
		mask := query.Get("updateMask")
		if body["updateMask"] != nil {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid JSON payload received. Unknown name \"updateMask\": Cannot find field.")
			return
		}
		if mask == "" {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "update_mask is required")
			return
		}
		for _, field := range strings.Split(mask, ",") {
			if field == "format" || field == "name" {
				writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "the field "+field+" can't be updated")
				return
			}
			if v, ok := body[field]; ok {
				existing[field] = v
			} else {
				delete(existing, field)
			}
		}
		existing["updateTime"] = f.options.Now().UTC().Format(time.RFC3339Nano)
		writeJSON(w, http.StatusOK, existing)
	case http.MethodDelete:
		writeJSON(w, http.StatusOK, f.startOperation(parent, key, nil, true))
	default:
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", r.Method+" is not allowed")
	}
}

// startOperation starts a long-running operation that creates resource at key, or deletes it, when it is done.
func (f *Fake) startOperation(parent string, key string, resource map[string]any, del bool) map[string]any {
	f.nextOp++
	op := &operation{name: fmt.Sprintf("%s/operations/op-%d", parent, f.nextOp), key: key, resource: resource, delete: del}
	f.operations[op.name] = op
	if f.options.OperationPolls <= 0 {
		return f.finishOperation(op)
	}
	return map[string]any{"name": op.name, "done": false, "metadata": map[string]any{"@type": "type.googleapis.com/google.devtools.artifactregistry.v1.OperationMetadata"}}
}

func (f *Fake) getOperation(w http.ResponseWriter, r *http.Request, name string) {
	op := f.operations[name]
	if op == nil || r.Method != http.MethodGet {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Operation not found: "+name)
		return
	}
	op.polls++
	if op.polls <= f.options.OperationPolls {
		writeJSON(w, http.StatusOK, map[string]any{"name": op.name, "done": false})
		return
	}
	writeJSON(w, http.StatusOK, f.finishOperation(op))
}

func (f *Fake) finishOperation(op *operation) map[string]any {
	result := map[string]any{"name": op.name, "done": true}
	if op.delete {
		delete(f.resources, op.key)
		result["response"] = map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}
		return result
	}
	if f.resources[op.key] == nil {
		f.resources[op.key] = op.resource
		f.createdAt[op.key] = f.options.Now()
	}
	result["response"] = clone(op.resource)
	return result
}

func (f *Fake) sortedKeys(prefix string) []string {
	keys := []string{}
	for k := range f.resources {
		if strings.HasPrefix(k, prefix) && !strings.Contains(strings.TrimPrefix(k, prefix), "/") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// normalizeBucket stores a bucket the way Cloud Storage returns it: locations in upper case, custom placement data
// locations sorted, public access prevention inherited, and the legacy bucketPolicyOnly mirror of uniform
// bucket-level access.
func normalizeBucket(bucket map[string]any) {
	bucket["location"] = strings.ToUpper(fmt.Sprint(bucket["location"]))
	if placement, ok := bucket["customPlacementConfig"].(map[string]any); ok {
		if locations, ok := placement["dataLocations"].([]any); ok {
			upper := []string{}
			for _, l := range locations {
				upper = append(upper, strings.ToUpper(fmt.Sprint(l)))
			}
			sort.Sort(sort.Reverse(sort.StringSlice(upper)))
			out := []any{}
			for _, l := range upper {
				out = append(out, l)
			}
			placement["dataLocations"] = out
		}
	}
	iam, ok := bucket["iamConfiguration"].(map[string]any)
	if !ok {
		iam = map[string]any{}
		bucket["iamConfiguration"] = iam
	}
	setDefault(iam, "publicAccessPrevention", "inherited")
	uniform, _ := iam["uniformBucketLevelAccess"].(map[string]any)
	if uniform == nil {
		uniform = map[string]any{"enabled": false}
		iam["uniformBucketLevelAccess"] = uniform
	}
	iam["bucketPolicyOnly"] = clone(uniform)
}

// normalizePubSub stores a topic or subscription the way Pub/Sub returns it: durations in protobuf JSON form, with
// 0, 3, 6, or 9 fractional digits, and push attributes with the x-goog-version Pub/Sub adds.
func normalizePubSub(resource map[string]any) {
	normalizeDuration(resource, "messageRetentionDuration")
	if policy, ok := resource["expirationPolicy"].(map[string]any); ok {
		normalizeDuration(policy, "ttl")
	}
	if policy, ok := resource["retryPolicy"].(map[string]any); ok {
		normalizeDuration(policy, "minimumBackoff")
		normalizeDuration(policy, "maximumBackoff")
	}
	if push, ok := resource["pushConfig"].(map[string]any); ok && push["pushEndpoint"] != nil {
		attributes, _ := push["attributes"].(map[string]any)
		if attributes == nil {
			attributes = map[string]any{}
			push["attributes"] = attributes
		}
		setDefault(attributes, "x-goog-version", "v1")
	}
}

// normalizeDuration rewrites a duration such as 3.5s as 3.500s, as protobuf's JSON encoding does.
func normalizeDuration(m map[string]any, field string) {
	text, ok := m[field].(string)
	if !ok {
		return
	}
	d, err := time.ParseDuration(text)
	if err != nil {
		return
	}
	seconds, nanos := int64(d/time.Second), int64(d%time.Second)
	switch {
	case nanos == 0:
		m[field] = fmt.Sprintf("%ds", seconds)
	case nanos%1_000_000 == 0:
		m[field] = fmt.Sprintf("%d.%03ds", seconds, nanos/1_000_000)
	case nanos%1_000 == 0:
		m[field] = fmt.Sprintf("%d.%06ds", seconds, nanos/1_000)
	default:
		m[field] = fmt.Sprintf("%d.%09ds", seconds, nanos)
	}
}

// mergePatch applies a JSON merge patch (RFC 7386): null removes a field.
func mergePatch(target map[string]any, patch map[string]any) {
	for k, v := range patch {
		switch value := v.(type) {
		case nil:
			delete(target, k)
		case map[string]any:
			existing, ok := target[k].(map[string]any)
			if !ok {
				existing = map[string]any{}
			}
			mergePatch(existing, value)
			target[k] = existing
		default:
			target[k] = v
		}
	}
}

func setDefault(m map[string]any, k string, v any) {
	if _, ok := m[k]; !ok {
		m[k] = v
	}
}

func atoi(v any) int {
	n := 0
	_, _ = fmt.Sscan(fmt.Sprint(v), &n)
	return n
}

// withoutInternal returns a copy without the fake's own x- fields.
func withoutInternal(m map[string]any) map[string]any {
	out := clone(m)
	for k := range out {
		if strings.HasPrefix(k, "x-") {
			delete(out, k)
		}
	}
	return out
}

func clone(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	data, _ := json.Marshal(m)
	out := map[string]any{}
	_ = json.Unmarshal(data, &out)
	return out
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code string, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": status, "message": message, "status": code}})
}

func statusName(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusConflict:
		return "ALREADY_EXISTS"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	default:
		return "INTERNAL"
	}
}

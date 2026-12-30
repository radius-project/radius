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
	"net/http"
	"net/url"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// Call is one write of an update that a plugin's Go code sends with Handler.Send. Its paths are templates as in the
// type's api block, such as projects/{project}/zones/{zone}/instances/{name}/stop. In Send, a query parameter can also hold
// a Radius-only property, such as {allowRangeRemoval}, and is left out when the template doesn't set it.
type Call struct {
	// Method is the HTTP method. Empty means POST.
	Method string

	Path  string
	Query map[string]string
	Body  map[string]any

	// SendBack are fields of the body to fill in from the resource as it is when the call is sent, by the resource's
	// field, a dotted path, such as fingerprint: tags.fingerprint.
	SendBack map[string]string

	// Always sends the call even when an earlier one failed, such as starting a VM again that was stopped for a change.
	// The update still reports the failure.
	Always bool
}

// Send sends calls as one update, each after the one before it finishes. It sends the first and returns; Radius saves
// the rest and has Progress send them, so nothing is lost or sent twice when Radius or the plugin stops in between.
// Go code uses it when an update needs calls in an order files can't describe.
func (h *Handler) Send(ctx context.Context, request cloudresource.UpdateRequest, calls ...Call) (cloudresource.Started, error) {
	if len(calls) == 0 {
		return cloudresource.Started{}, nil
	}
	return h.sendAll(ctx, request, h.codeWrites(h.withRadiusOnly(ctx, h.valuesOf(request.Scope, request.Identifier, nil)), calls))
}

// Then returns started with calls to send once its operation finishes, each after the one before it, such as the call that
// enables what a create made. Radius saves them as it does those of Send.
func (h *Handler) Then(scope cloudresource.Scope, identifier string, started cloudresource.Started, calls ...Call) cloudresource.Started {
	next := step{Operation: started.Token, Writes: 1}
	for _, w := range h.codeWrites(h.valuesOf(scope, identifier, nil), calls) {
		next.Then = append(next.Then, w.save())
	}
	started.Token = next.next().encode()
	return started
}

// codeWrites returns the writes of the calls Go code sends.
func (h *Handler) codeWrites(v values, calls []Call) []write {
	writes := []write{}
	for _, c := range calls {
		out := call{method: http.MethodPost, host: h.host(v), path: h.path(c.Path, v), query: url.Values{}}
		if c.Method != "" {
			out.method = c.Method
		}
		v.setQuery(out.query, c.Query)
		if c.Body != nil {
			out.body = c.Body
		}
		writes = append(writes, write{call: out, sendBack: c.SendBack, always: c.Always})
	}
	return writes
}

// Request is a call that a type served only by Go code makes itself.
type Request struct {
	Method, Host, Path string
	Query              url.Values
	Body               any

	// Raw, when set, is the body as it is, with its ContentType, such as a file to upload, instead of Body as JSON.
	Raw         []byte
	ContentType string
}

// Do sends a request with the credential of the operation, and decodes the reply into out, when out is not nil. An error
// status is an *APIError.
func (cl *Client) Do(ctx context.Context, request Request, out any) error {
	return cl.do(ctx, call{method: request.Method, host: request.Host, path: request.Path, query: request.Query, body: request.Body, raw: request.Raw, contentType: request.ContentType}, out)
}

// Failure returns the cloudresource.Failure of a call that failed with err: the cloud rejected it and changed nothing when
// the status is below 500. It returns nil when err is nil, and other errors as they are.
func (cl *Client) Failure(err error) error {
	if err == nil {
		return nil
	}
	return cl.startFailure(err, true)
}

// Changes returns the top-level fields an update changes, with the values they get. A field the template no longer sets
// is nil.
func Changes(request cloudresource.UpdateRequest) (map[string]any, error) {
	target, err := patched(request)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, field := range changedFields(request.Patch) {
		out[field] = target[field]
	}
	return out, nil
}

// ReadWith makes the handler read the resource with read, for a type the API doesn't return at a path of its own, such as an
// entry of a list. Read returns cloudresource.ErrNotFound when the resource doesn't exist.
func (h *Handler) ReadWith(read func(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error)) {
	h.reader = read
}

// Get reads something the resource refers to, such as projects/{project}/zones/{zone}/machineTypes/e2-micro, with the
// resource's values in the path. It returns cloudresource.ErrNotFound when the cloud has no such thing.
func (h *Handler) Get(ctx context.Context, scope cloudresource.Scope, identifier string, path string) (map[string]any, error) {
	v := h.valuesOf(scope, identifier, nil)
	body := map[string]any{}
	if err := h.client.do(ctx, call{method: http.MethodGet, host: h.host(v), path: h.path(path, v)}, &body); err != nil {
		return nil, err
	}
	return body, nil
}

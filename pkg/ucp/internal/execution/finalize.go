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

package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// maxStatusBodyBytes bounds how much of a status response UCP reads to find
// the operation's status.
const maxStatusBodyBytes = 1 << 20

// statusTypes are the last type segments of the asynchronous status
// resources the proxy frontend dispatches without a registration: ARM
// operation statuses and results, and the older child "operations"
// resource. The deployment engine's deployments/{name}/operationStatuses/{n}
// is an operation status.
var statusTypes = []string{"operationstatuses", "operationresults", "operations"}

// statusType returns the lowercase last type segment of path when path names
// an asynchronous status resource the frontend can route, in a plane or one
// of its resource groups, and "" otherwise.
func statusType(path string) string {
	id, err := resources.ParseResource(path)
	if err != nil {
		return ""
	}
	scope := id.ScopeSegments()
	if len(scope) == 0 || len(scope) > 2 || (len(scope) == 2 && !model.SameID(scope[1].Type, "resourcegroups")) {
		return ""
	}
	segments := id.TypeSegments()
	if len(segments) < 2 || segments[len(segments)-1].Name == "" {
		return ""
	}
	last := strings.ToLower(segments[len(segments)-1].Type)
	if !slices.Contains(statusTypes, last) {
		return ""
	}
	return last
}

// statusLike reports whether path names an asynchronous status resource.
func statusLike(path string) bool {
	return statusType(path) != ""
}

// planeOf returns the /planes/<type>/<name> prefix of a UCP path, or "".
func planeOf(path string) string {
	planeType, planeName, _, err := resources.ExtractPlanesPrefixFromURLPath(path)
	if err != nil {
		return ""
	}
	return "/" + resources.PlanesSegment + "/" + planeType + "/" + planeName
}

// asyncHeaders are the response headers a provider names an asynchronous
// operation's status resource in.
var asyncHeaders = []string{"Azure-AsyncOperation", "Location"}

// writeOutcome derives a callback operation's state from the response to the
// request UCP forwarded for it. A pre-send refusal or rejected request ends the
// operation as failed. An unknown transport outcome leaves it open because the
// receiver may already have accepted the work. An accepted request whose response
// names a status resource stays open, with that resource's path recorded for the
// submitter's polls; any other success ends it as succeeded. Like the proxy's
// header rewrite, it reads status headers on 200, 201 and 202. mount and plane
// are the prefixes the proxy's header rewrite uses for the request.
func writeOutcome(resp *http.Response, err error, mount, plane string) (model.OperationStatus, []string) {
	if errors.Is(err, ErrEnvelopeBindingMismatch) || errors.Is(err, ErrEnvelopeBindingInvalid) {
		return model.OperationFailed, nil
	}
	if err != nil || resp == nil {
		return "", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return model.OperationFailed, nil
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusAccepted {
		var paths []string
		for _, name := range asyncHeaders {
			if path, ok := statusPath(resp.Header.Get(name), mount, plane); ok {
				paths = append(paths, path)
			}
		}
		if len(paths) > 0 {
			return "", paths
		}
	}
	return model.OperationSucceeded, nil
}

// writeOutcomeFor returns writeOutcome for a request whose header rewrite
// uses mount and plane.
func writeOutcomeFor(mount, plane string) func(context.Context, *http.Response, error) (model.OperationStatus, []string) {
	return func(_ context.Context, resp *http.Response, err error) (model.OperationStatus, []string) {
		return writeOutcome(resp, err, mount, plane)
	}
}

// rewritePrefixes returns the mount and plane prefixes the proxy's header
// rewrite (proxy.ProcessAsyncOperationHeaders) derives from req's referrer:
// the referrer path before its first planes segment, and that segment's
// /planes/<type>/<name>. Without a usable referrer they are "" and the plane
// of target.
func rewritePrefixes(req *http.Request, target string) (string, string) {
	if u, err := url.Parse(req.Header.Get(v1.RefererHeader)); err == nil {
		if i := strings.Index(strings.ToLower(u.Path), "/"+resources.PlanesSegment+"/"); i >= 0 {
			if plane := planeOf(u.Path[i:]); plane != "" {
				return u.Path[:i], plane
			}
		}
	}
	return "", planeOf(target)
}

// statusPath returns the UCP path of a status URL a provider returned: the
// path the proxy's header rewrite advertises to the client, without its
// mount or query. Like the rewrite, it compares only prefixes: a path that
// starts with the mount and plane, or with the plane, is kept, and any other
// path is relative to the plane. The rewritten path must name a status
// resource in the same plane and must not be escaped.
func statusPath(value, mount, plane string) (string, bool) {
	if value == "" || plane == "" {
		return "", false
	}
	u, err := url.Parse(value)
	if err != nil || u.EscapedPath() != u.Path || !strings.HasPrefix(u.Path, "/") {
		return "", false
	}
	path, lower := u.Path, strings.ToLower(u.Path)
	switch {
	case mount != "" && strings.HasPrefix(lower, strings.ToLower(mount+plane)):
		path = path[len(mount):]
	case strings.HasPrefix(lower, strings.ToLower(plane)):
	default:
		path = plane + path
	}
	if !model.SameID(planeOf(path), plane) || !statusLike(path) {
		return "", false
	}
	return path, true
}

// pollOutcome derives a callback operation's state from a read of the status
// resource at path. Only evidence that the operation ended ends it: a
// terminal status in a status document, a completed operation result, or a
// status resource that no longer exists. A transport error, a redirect, 202,
// a retryable or other error status, and a status document UCP cannot read
// in full before ctx ends, that is malformed or that has no terminal status
// change nothing. A result that UCP read in full and that is empty or has no
// status says only that the operation ended, so it ends the operation as
// succeeded only when the operation recorded no other status resource; paths
// are the operation's recorded status paths.
func pollOutcome(ctx context.Context, resp *http.Response, err error, path string, paths []string) model.OperationStatus {
	switch {
	case err != nil || resp == nil:
		return ""
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusGone:
		return model.OperationFailed
	case resp.StatusCode == http.StatusAccepted, resp.StatusCode < 200, resp.StatusCode >= 300:
		return ""
	}
	status, ok := bodyStatus(ctx, resp)
	if ok && status == "" && statusType(path) == "operationresults" && onlyResults(paths) {
		return model.OperationSucceeded
	}
	return status
}

// onlyResults reports whether every path in paths is an operation result.
func onlyResults(paths []string) bool {
	for _, path := range paths {
		if statusType(path) != "operationresults" {
			return false
		}
	}
	return true
}

// bodyStatus returns the terminal top-level status of resp's body, or "" when
// the body has no terminal status. ok reports whether UCP read the whole body
// and found it empty or a JSON object; it is false when the body is unreadable,
// larger than maxStatusBodyBytes, cut off when ctx ends, or malformed, so the
// caller cannot infer anything from a missing status. resp's body still reads
// in full, unless ctx ends during the read: then the body is closed, so the
// read cannot outlast the finalizer.
func bodyStatus(ctx context.Context, resp *http.Response) (model.OperationStatus, bool) {
	if resp.Body == nil || resp.Body == http.NoBody {
		return "", true
	}
	raw := resp.Body
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	body, err := io.ReadAll(io.LimitReader(raw, maxStatusBodyBytes+1))
	expired := !stop()
	resp.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(body), raw), Closer: raw}
	if err != nil || expired || len(body) > maxStatusBodyBytes {
		return "", false
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", true
	}
	var status struct {
		Status *string `json:"status"`
	}
	if trimmed[0] != '{' || json.Unmarshal(trimmed, &status) != nil {
		return "", false
	}
	if status.Status == nil {
		return "", true
	}
	switch strings.ToLower(*status.Status) {
	case "succeeded":
		return model.OperationSucceeded, true
	case "failed":
		return model.OperationFailed, true
	case "canceled", "cancelled":
		return model.OperationCancelled, true
	default:
		return "", true
	}
}

type readCloser struct {
	io.Reader
	io.Closer
}

// finishAttempts bounds the saves of one callback outcome.
const finishAttempts = 3

// finalizer records the outcome of a request forwarded for recordID's
// callback operation opID, retrying a failed save. The provider has already
// acted on the request, so the response reaches the caller even when the
// outcome cannot be saved: the Runtime then holds the outcome, saves it in
// the background and before it checks the record's next callback, so a
// known outcome is never lost while UCP runs.
func (r *Runtime) finalizer(recordID, opID string, outcome func(context.Context, *http.Response, error) (model.OperationStatus, []string)) callbackFinalizer {
	return func(ctx context.Context, resp *http.Response, err error) {
		status, paths := outcome(ctx, resp, err)
		if status == "" && len(paths) == 0 {
			return
		}
		var ferr error
		for range finishAttempts {
			if ferr = r.options.Store.finishCallbackOperation(ctx, recordID, opID, status, paths); ferr == nil || ctx.Err() != nil {
				break
			}
		}
		if ferr == nil {
			return
		}
		ucplog.FromContextOrDiscard(ctx).Error(ferr, "Failed to record a callback operation's outcome; holding it",
			"recordId", recordID, "operationId", opID)
		r.keep(ctx, recordID, opID, status, paths)
	}
}

// pollOutcomeFor returns pollOutcome for a read of the status resource at
// path.
func pollOutcomeFor(path string, paths []string) func(context.Context, *http.Response, error) (model.OperationStatus, []string) {
	return func(ctx context.Context, resp *http.Response, err error) (model.OperationStatus, []string) {
		return pollOutcome(ctx, resp, err, path, paths), nil
	}
}

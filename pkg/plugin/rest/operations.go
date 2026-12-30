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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// isOperation reports whether a response is an operation resource: {name, done, metadata, error, response}, or
// one with the status field longRunning names.
func (h *Handler) isOperation(response map[string]any) bool {
	if lr := h.api().LongRunning; lr != nil {
		_, ok := response[lr.StatusField].(string)
		return ok
	}
	name, _ := response["name"].(string)
	_, hasDone := response["done"]
	_, hasMetadata := response["metadata"]
	return strings.HasPrefix(name, "operations/") || strings.Contains(name, "/operations/") || (name != "" && (hasDone || hasMetadata) && !hasResourceFields(response))
}

func hasResourceFields(response map[string]any) bool {
	for k := range response {
		switch k {
		case "name", "done", "metadata", "error", "response":
		default:
			return true
		}
	}
	return false
}

// operationDone reports whether an operation finished.
func (h *Handler) operationDone(operation map[string]any) bool {
	if lr := h.api().LongRunning; lr != nil {
		status, _ := operation[lr.StatusField].(string)
		return status == lr.DoneValue
	}
	done, _ := operation["done"].(bool)
	return done
}

// operationToken returns what Progress polls: the operation's link, or its name.
func (h *Handler) operationToken(operation map[string]any) string {
	if lr := h.api().LongRunning; lr != nil && lr.LinkField != "" {
		if link, _ := operation[lr.LinkField].(string); link != "" {
			return link
		}
	}
	name, _ := operation["name"].(string)
	return name
}

// longRunningStarted reads a start call's response. It returns whether the response is an operation; if so, its token
// unless it finished well. An operation that already failed is polled too, so its failure is the answer of the operation
// UCP tracks, and not of a call that callers may send again.
func (h *Handler) longRunningStarted(response map[string]any) (operation bool, token string, failure *cloudresource.Failure) {
	if !h.isOperation(response) {
		return false, "", nil
	}
	token = h.operationToken(response)
	if !h.operationDone(response) {
		return true, token, nil
	}
	failure = h.operationFailure(response)
	if failure != nil && token != "" {
		return true, token, nil
	}
	return true, "", failure
}

// operationCall returns the call that reads the operation a token names. A link's path is read on the API's own host,
// whatever host the link has, so the handler never sends its credentials elsewhere. Compute Engine's links name
// www.googleapis.com, for example, and its own host serves the same paths.
func (h *Handler) operationCall(v values, token string) (call, error) {
	if !strings.HasPrefix(token, "https://") && !strings.HasPrefix(token, "http://") {
		return call{method: http.MethodGet, host: h.host(v), path: strings.TrimPrefix(strings.Trim(h.api().BasePath, "/")+"/"+strings.TrimPrefix(token, "/"), "/")}, nil
	}
	link, err := url.Parse(token)
	if err != nil {
		return call{}, fmt.Errorf("the operation link %q is not a URL: %w", token, err)
	}
	return call{method: http.MethodGet, host: h.host(v), path: strings.TrimPrefix(link.Path, "/"), query: link.Query()}, nil
}

// operationValues returns the values of an operation's paths. While the cloud hasn't named the resource yet, the
// operation's own name says where it is, such as projects/p/locations/us/operations/o.
func (h *Handler) operationValues(request cloudresource.ProgressRequest) values {
	v := h.valuesOf(request.Scope, request.Identifier, nil)
	if request.Identifier != "" {
		return v
	}
	parts := strings.Split(request.Token, "/")
	for _, segment := range request.Scope.Segments[1:] {
		for i := 0; i+1 < len(parts); i++ {
			if parts[i] == segment.Type {
				v[strings.TrimSuffix(segment.Type, "s")] = parts[i+1]
			}
		}
	}
	return v
}

// pollLongRunning reads the operation request.Token names. When the cloud no longer has the operation, such as one
// it expired, it reads the resource instead: errOperationGone tells Progress to.
func (h *Handler) pollLongRunning(ctx context.Context, request cloudresource.ProgressRequest) (cloudresource.Progress, error) {
	v := h.operationValues(request)
	c, err := h.operationCall(v, request.Token)
	if err != nil {
		return cloudresource.Progress{}, err
	}
	operation := map[string]any{}
	if err := h.client.do(ctx, c, &operation); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return cloudresource.Progress{}, errOperationGone
		}
		return cloudresource.Progress{}, err
	}
	if !h.operationDone(operation) {
		state := "running"
		if lr := h.api().LongRunning; lr != nil {
			state, _ = operation[lr.StatusField].(string)
		}
		return cloudresource.Progress{State: state, Waiting: "done"}, nil
	}
	if failure := h.operationFailure(operation); failure != nil {
		return cloudresource.Progress{Done: true, Failure: failure}, nil
	}
	progress := cloudresource.Progress{Done: true}
	if request.Identifier != "" {
		return progress, nil
	}
	if response, ok := operation["response"].(map[string]any); ok {
		progress.Identifier = h.identifierIn(response, v)
	}
	if target, ok := fieldAt(operation, "metadata.target"); ok && progress.Identifier == "" && h.api().FullName {
		progress.Identifier = h.identifierInName(fmt.Sprint(target), v)
	}
	return progress, nil
}

// errOperationGone is a poll of an operation the cloud no longer has. It doesn't match cloudresource.ErrNotFound,
// so it never reads as the resource being gone.
var errOperationGone = errors.New("the cloud no longer has the operation")

// operationFailure returns the failure of a finished operation, or nil when it succeeded. The errors are a status
// {code, message}, or a list of {code, message}.
func (h *Handler) operationFailure(operation map[string]any) *cloudresource.Failure {
	field := "error"
	if lr := h.api().LongRunning; lr != nil && lr.ErrorsField != "" {
		field = lr.ErrorsField
	}
	var value any = operation
	for _, part := range strings.Split(field, ".") {
		m, _ := value.(map[string]any)
		value = m[part]
	}
	switch errs := value.(type) {
	case map[string]any:
		return statusFailure(errs)
	case []any:
		if len(errs) == 0 {
			return nil
		}
		messages := []string{}
		for _, e := range errs {
			m, _ := e.(map[string]any)
			code, message := fmt.Sprint(m["code"]), fmt.Sprint(m["message"])
			messages = append(messages, code+": "+message)
		}
		failure := &cloudresource.Failure{Message: "the operation failed: " + strings.Join(messages, "; ")}
		// Compute Engine's operations say which HTTP status the failure has, such as 403 for a quota. With a 4xx, the
		// request was refused and nothing changed.
		switch status, _ := operation["httpErrorStatusCode"].(float64); {
		case status == http.StatusConflict:
			failure.Conflict, failure.Outcome = true, cloudresource.OutcomeRejected
		case status >= 400 && status < 500:
			failure.ClientError, failure.Outcome = true, cloudresource.OutcomeRejected
		}
		return failure
	}
	return nil
}

// statusFailure returns the failure a status reports. Its code is canonical: INVALID_ARGUMENT (3),
// PERMISSION_DENIED (7), FAILED_PRECONDITION (9), and OUT_OF_RANGE (11) are the request's fault, and ALREADY_EXISTS
// (6) and ABORTED (10) a conflict; the cloud changed nothing.
func statusFailure(status map[string]any) *cloudresource.Failure {
	code, _ := status["code"].(float64)
	message, _ := status["message"].(string)
	failure := &cloudresource.Failure{Message: fmt.Sprintf("the operation failed with code %d: %s", int(code), message)}
	switch int(code) {
	case 3, 7, 9, 11:
		failure.ClientError, failure.Outcome = true, cloudresource.OutcomeRejected
	case 6, 10:
		failure.Conflict, failure.Outcome = true, cloudresource.OutcomeRejected
	}
	return failure
}

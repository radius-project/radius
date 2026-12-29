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
	"strings"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// isOperation reports whether a response is an operation resource: {name, done, metadata, error, response}.
func isOperation(response map[string]any) bool {
	name, _ := response["name"].(string)
	_, hasDone := response["done"]
	_, hasMetadata := response["metadata"]
	return strings.Contains(name, "/operations/") || (name != "" && (hasDone || hasMetadata) && !hasResourceFields(response))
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

// longRunningStarted reads a start call's response. It returns the operation's token when the response is an
// operation that hasn't finished, done when the call finished, and the operation's failure when it finished with an
// error.
func longRunningStarted(response map[string]any) (string, bool, *cloudresource.Failure) {
	if !isOperation(response) {
		return "", true, nil
	}
	if done, _ := response["done"].(bool); done {
		return "", true, operationFailure(response)
	}
	name, _ := response["name"].(string)
	return name, false, nil
}

// pollLongRunning reads the operation request.Token names. When the cloud no longer has the operation, such as one
// it expired, it reads the resource instead: errOperationGone tells Progress to.
func (h *Handler) pollLongRunning(ctx context.Context, request cloudresource.ProgressRequest) (cloudresource.Progress, error) {
	operation := map[string]any{}
	path := strings.Trim(h.api().BasePath, "/") + "/" + strings.TrimPrefix(request.Token, "/")
	if err := h.client.do(ctx, call{method: http.MethodGet, host: h.host(request.Scope), path: path}, &operation); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return cloudresource.Progress{}, errOperationGone
		}
		return cloudresource.Progress{}, err
	}
	if done, _ := operation["done"].(bool); !done {
		return cloudresource.Progress{State: "running", Waiting: "done"}, nil
	}
	if failure := operationFailure(operation); failure != nil {
		return cloudresource.Progress{Done: true, Failure: failure}, nil
	}
	progress := cloudresource.Progress{Done: true}
	if response, ok := operation["response"].(map[string]any); ok {
		if name, ok := h.fromAPI(response)[h.idField()].(string); ok {
			progress.Identifier = name
		}
	}
	return progress, nil
}

// errOperationGone is a poll of an operation the cloud no longer has. It doesn't match cloudresource.ErrNotFound,
// so it never reads as the resource being gone.
var errOperationGone = errors.New("the cloud no longer has the operation")

// operationFailure returns the failure of a finished operation, or nil when it succeeded. Its error is a status with
// a canonical code: INVALID_ARGUMENT (3), PERMISSION_DENIED (7), FAILED_PRECONDITION (9), and OUT_OF_RANGE (11) are
// the request's fault, and ALREADY_EXISTS (6) and ABORTED (10) a conflict; the cloud changed nothing.
func operationFailure(operation map[string]any) *cloudresource.Failure {
	status, ok := operation["error"].(map[string]any)
	if !ok {
		return nil
	}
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

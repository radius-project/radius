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
	"fmt"
	"net/http"
	"strings"

	"github.com/radius-project/radius/pkg/gcp/schemas"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// poller reads one style of GCP operation. Cloud SQL, Compute (global, regional, and zonal), and GKE each report
// operations in a shape of their own, and each gets a poller here when a type needs it.
type poller interface {
	// started reads a start call's response. It returns the operation's token when the response is an operation that
	// hasn't finished, done when the call finished, and the operation's failure when it finished with an error.
	started(response map[string]any) (token string, done bool, failure *cloudresource.Failure)

	// poll reads the operation request.Token names.
	poll(ctx context.Context, h *Handler, request cloudresource.ProgressRequest) (cloudresource.Progress, error)
}

// pollers are the pollers by operation style. OperationNone has none: every call finished when it returned.
var pollers = map[schemas.OperationStyle]poller{
	schemas.OperationLongRunning: longRunning{},
}

// longRunning polls google.longrunning.Operation (AIP-151): {name, done, error, response}. Its name is relative to
// the API's base path, such as projects/p/locations/l/operations/o.
type longRunning struct{}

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

func (longRunning) started(response map[string]any) (string, bool, *cloudresource.Failure) {
	if !isOperation(response) {
		return "", true, nil
	}
	if done, _ := response["done"].(bool); done {
		return "", true, operationFailure(response)
	}
	name, _ := response["name"].(string)
	return name, false, nil
}

func (longRunning) poll(ctx context.Context, h *Handler, request cloudresource.ProgressRequest) (cloudresource.Progress, error) {
	operation := map[string]any{}
	path := strings.Trim(h.api().BasePath, "/") + "/" + strings.TrimPrefix(request.Token, "/")
	if err := h.client.do(ctx, call{method: http.MethodGet, host: h.host(request.Scope), path: path}, &operation); err != nil {
		if apiErr, ok := err.(*APIError); ok && apiErr.StatusCode == http.StatusNotFound {
			return cloudresource.Progress{}, fmt.Errorf("GCP no longer has the operation %s: %w", request.Token, err)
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
		if name, ok := h.fromAPI(response)["name"].(string); ok {
			progress.Identifier = name
		}
	}
	return progress, nil
}

// operationFailure returns the failure of a finished operation, or nil when it succeeded. Its error is a
// google.rpc.Status, whose code is a canonical code: INVALID_ARGUMENT (3), ALREADY_EXISTS (6), PERMISSION_DENIED (7),
// FAILED_PRECONDITION (9), and OUT_OF_RANGE (11) are the request's fault, and GCP changed nothing.
func operationFailure(operation map[string]any) *cloudresource.Failure {
	status, ok := operation["error"].(map[string]any)
	if !ok {
		return nil
	}
	code, _ := status["code"].(float64)
	message, _ := status["message"].(string)
	failure := &cloudresource.Failure{Message: fmt.Sprintf("the GCP operation failed with code %d: %s", int(code), message)}
	switch int(code) {
	case 3, 7, 9, 11:
		failure.ClientError, failure.Outcome = true, cloudresource.OutcomeRejected
	case 6, 10:
		failure.Conflict, failure.Outcome = true, cloudresource.OutcomeRejected
	}
	return failure
}

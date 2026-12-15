/*
Copyright 2023 The Radius Authors.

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

package v1

import (
	"errors"
	"fmt"
	"net/http"
)

var (
	ErrUnsupportedAPIVersion = errors.New("unsupported api-version")
	// ErrInvalidModelConversion is the error when converting model is invalid.
	ErrInvalidModelConversion = errors.New("invalid model conversion")
)

// ErrModelConversion represents an invalid property error.
type ErrModelConversion struct {
	PropertyName string
	ValidValue   string
}

// Error returns an error string describing the property name and valid value.
func (e *ErrModelConversion) Error() string {
	return fmt.Sprintf("%s must be %s.", e.PropertyName, e.ValidValue)
}

// Is checks if the target error is of type ErrModelConversion.
func (e *ErrModelConversion) Is(target error) bool {
	_, ok := target.(*ErrModelConversion)
	return ok
}

type ErrClientRP struct {
	Code    string
	Message string
}

// Error returns an error string describing the error code and message.
func (r *ErrClientRP) Error() string {
	return fmt.Sprintf("code %v: err %v", r.Code, r.Message)
}

// Is checks if the target error is the type of ErrClientRP and returns true if it is the same error type.
func (e *ErrClientRP) Is(target error) bool {
	_, ok := target.(*ErrClientRP)
	return ok
}

// NewClientErrInvalidRequest creates a new ErrClientRP error with a given message and sets the code to CodeInvalid.
func NewClientErrInvalidRequest(message string) *ErrClientRP {
	err := new(ErrClientRP)
	err.Message = message
	err.Code = CodeInvalid
	return err
}

// DownstreamError is a non-success response from an internal Radius service that a component
// called, such as UCP's data-access service or credential broker. It keeps only the HTTP status
// and the ARM error code. The downstream message is never kept, because it can name protected
// targets or describe credentials.
type DownstreamError struct {
	// Service names the called service in logs, such as "UCP data access".
	Service string

	// StatusCode is the downstream HTTP status.
	StatusCode int

	// Code is the downstream ARM error code.
	Code string

	// Message is the downstream message, kept only for codes whose message is public by
	// contract: TargetClusterNotReady names missing Kubernetes objects and permissions.
	Message string
}

// maxPublicDownstreamMessage bounds a downstream message reported to the caller.
const maxPublicDownstreamMessage = 2048

// PublicDownstreamMessage returns message when code's downstream message is public, truncated
// to a bounded length, and "" otherwise.
func PublicDownstreamMessage(code, message string) string {
	if code != CodeTargetClusterNotReady {
		return ""
	}
	if len(message) > maxPublicDownstreamMessage {
		return message[:maxPublicDownstreamMessage]
	}
	return message
}

// Error returns the service, status and code, never the downstream message.
func (e *DownstreamError) Error() string {
	return fmt.Sprintf("%s returned HTTP %d (%s)", e.Service, e.StatusCode, e.Code)
}

// downstreamForbiddenCodes and downstreamConflictCodes are the closed sets of downstream codes a
// caller reports unchanged. Any other code is replaced by the generic code for its status.
var (
	downstreamForbiddenCodes = map[string]bool{
		CodeAuthorizationFailed:      true,
		CodeExecutionRecordNotActive: true,
		CodeGrantScopeExceeded:       true,
		CodeOperationNotAssigned:     true,
		CodeQueueWaitLimitExceeded:   true,
		CodeCredentialIssuanceDenied: true,
		CodeAdmissionPolicyDenied:    true,
	}
	downstreamConflictCodes = map[string]bool{
		CodeConflict:               true,
		CodeOperationInputMismatch: true,
		CodeOperationCanceled:      true,
		CodeSourceDeleting:         true,
	}
)

// Public returns the HTTP status and error details a caller reports for e. A 403 stays 403 and a
// 409 stays 409, keeping the downstream code when it is in the closed set and otherwise using
// AuthorizationFailed or Conflict. A 503 TargetClusterNotReady stays 503 with its public message,
// which names what the deployment target cluster lacks. Every other status is reported as 500
// Internal. Every other message is fixed text, so no other downstream message reaches the caller.
func (e *DownstreamError) Public() (int, ErrorDetails) {
	switch e.StatusCode {
	case http.StatusServiceUnavailable:
		if e.Code == CodeTargetClusterNotReady {
			message := PublicDownstreamMessage(e.Code, e.Message)
			if message == "" {
				message = fmt.Sprintf("%s reported that the deployment target cluster is not ready.", e.Service)
			}
			return http.StatusServiceUnavailable, ErrorDetails{Code: e.Code, Message: message}
		}
	case http.StatusForbidden:
		code := CodeAuthorizationFailed
		if downstreamForbiddenCodes[e.Code] {
			code = e.Code
		}
		return http.StatusForbidden, ErrorDetails{Code: code, Message: fmt.Sprintf("%s denied the request.", e.Service)}
	case http.StatusConflict:
		code := CodeConflict
		if downstreamConflictCodes[e.Code] {
			code = e.Code
		}
		return http.StatusConflict, ErrorDetails{Code: code, Message: fmt.Sprintf("%s rejected the request because of a conflict.", e.Service)}
	}
	return http.StatusInternalServerError, ErrorDetails{Code: CodeInternal, Message: fmt.Sprintf("%s failed with HTTP %d.", e.Service, e.StatusCode)}
}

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

package authz

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/logging"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// Log-only codes for TLS certificate failures. A failed handshake has no HTTP response,
// so these codes are used only in logs and metrics and have no HTTP status.
const (
	// CodePeerCertificateInvalid is reported when a client rejects a server's certificate,
	// for example because it does not carry the expected SPIFFE ID.
	CodePeerCertificateInvalid = "PeerCertificateInvalid"

	// CodeCertificateExpired is logged when a component's own certificate has expired.
	CodeCertificateExpired = "CertificateExpired"
)

var statusForCode = map[string]int{
	v1.CodeInvalidAuthenticationInfo: http.StatusUnauthorized,
	v1.CodeAuthorizationFailed:       http.StatusForbidden,
	v1.CodeExecutionRecordNotActive:  http.StatusForbidden,
	v1.CodeGrantScopeExceeded:        http.StatusForbidden,
	v1.CodeOperationNotAssigned:      http.StatusForbidden,
	v1.CodeOperationInputMismatch:    http.StatusConflict,
	v1.CodeQueueWaitLimitExceeded:    http.StatusForbidden,
	v1.CodeCredentialIssuanceDenied:  http.StatusForbidden,
	v1.CodeAdmissionPolicyDenied:     http.StatusForbidden,
	v1.CodeSourceDeleting:            http.StatusConflict,
	v1.CodeAuthorizationUnavailable:  http.StatusServiceUnavailable,
	v1.CodeTargetClusterNotReady:     http.StatusServiceUnavailable,
}

// StatusForCode returns the HTTP status for an authorization error code. It returns
// http.StatusInternalServerError for log-only codes and unknown codes, since neither
// is expected in an HTTP response.
func StatusForCode(code string) int {
	if status, ok := statusForCode[code]; ok {
		return status
	}
	return http.StatusInternalServerError
}

// ruleIdentifierPattern limits public admission rule names to short identifiers so free-form
// diagnostics cannot leak into responses.
var ruleIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// code returns the denial's error code, defaulting to AuthorizationFailed when unset.
func (e *DeniedError) code() string {
	if e.Code == "" {
		return v1.CodeAuthorizationFailed
	}
	return e.Code
}

// ErrorResponse converts the denial to an ARM error response body. Action and Target
// must identify the caller's requested action and target; conversion fails if either
// is blank. AdmissionPolicyDenied responses also name Rule, which must be a short
// identifier. The public message varies by error code so unavailable checks and authentication
// failures are not described as authorization denials.
func (e *DeniedError) ErrorResponse() (v1.ErrorResponse, error) {
	if strings.TrimSpace(e.Action) == "" || strings.TrimSpace(e.Target) == "" {
		return v1.ErrorResponse{}, fmt.Errorf("authorization response requires an action and target")
	}

	message := messageForCode(e.code(), e.Action, e.Target)
	if e.code() == v1.CodeAdmissionPolicyDenied {
		if !ruleIdentifierPattern.MatchString(e.Rule) {
			return v1.ErrorResponse{}, fmt.Errorf("admission policy response requires a valid rule identifier")
		}
		message += fmt.Sprintf(" by admission rule %q", e.Rule)
	}
	message += e.publicDetail()
	if e.code() == v1.CodeTargetClusterNotReady && e.Detail != "" {
		message += " " + e.Detail
	}

	return v1.ErrorResponse{
		Error: &v1.ErrorDetails{
			Code:    e.code(),
			Message: message,
			Target:  e.Target,
		},
	}, nil
}

// inputFieldPattern limits public input field names to short identifiers.
var inputFieldPattern = regexp.MustCompile(`^[a-z][A-Za-z]{0,31}$`)

// maxPublicFields bounds the input field names a response lists.
const maxPublicFields = 16

// publicDetail returns the reason and mismatched field names for the response
// message. Only GrantScopeExceeded and OperationInputMismatch, which reach only
// authenticated callers, carry it. An invalid reason or field name omits that
// part.
func (e *DeniedError) publicDetail() string {
	code := e.code()
	if code != v1.CodeGrantScopeExceeded && code != v1.CodeOperationInputMismatch {
		return ""
	}
	var parts []string
	if ruleIdentifierPattern.MatchString(e.Reason) {
		parts = append(parts, "reason "+e.Reason)
	}
	if code == v1.CodeOperationInputMismatch && len(e.Fields) > 0 && len(e.Fields) <= maxPublicFields {
		valid := true
		for _, field := range e.Fields {
			valid = valid && inputFieldPattern.MatchString(field)
		}
		if valid {
			parts = append(parts, fmt.Sprintf("mismatched input fields: %s", strings.Join(e.Fields, ", ")))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

func messageForCode(code, action, target string) string {
	switch code {
	case v1.CodeAuthorizationUnavailable:
		return fmt.Sprintf("Authorization could not be checked for action %q on target %q. Try again later.", action, target)
	case v1.CodeInvalidAuthenticationInfo:
		return fmt.Sprintf("Authentication failed for action %q on target %q", action, target)
	case v1.CodeTargetClusterNotReady:
		return fmt.Sprintf("The deployment target cluster is not ready for action %q on target %q.", action, target)
	default:
		return fmt.Sprintf("Authorization denied for action %q on target %q", action, target)
	}
}

// GenericMessageForCode returns a public authorization error message for code when
// request action and target details are unavailable.
func GenericMessageForCode(code string) string {
	switch code {
	case v1.CodeAuthorizationUnavailable:
		return "Authorization could not be checked. Try again later."
	case v1.CodeInvalidAuthenticationInfo:
		return "Authentication failed"
	case v1.CodeTargetClusterNotReady:
		return "The deployment target cluster is not ready."
	default:
		return "Authorization denied"
	}
}

// Response converts the denial to a rest.Response with the HTTP status for its code.
// It returns an error if the requested action or target is blank.
func (e *DeniedError) Response() (rest.Response, error) {
	body, err := e.ErrorResponse()
	if err != nil {
		return nil, err
	}

	return &DeniedResponse{
		StatusCode: StatusForCode(e.code()),
		Body:       body,
	}, nil
}

// DeniedResponse is a rest.Response that writes an ARM error payload for an authorization failure.
type DeniedResponse struct {
	// StatusCode is the HTTP status to write.
	StatusCode int

	// Body is the ARM error payload.
	Body v1.ErrorResponse
}

// Apply writes the response status and JSON body to w.
func (r *DeniedResponse) Apply(ctx context.Context, w http.ResponseWriter, req *http.Request) error {
	logger := ucplog.FromContextOrDiscard(ctx)
	logger.Info(fmt.Sprintf("responding with status code: %d", r.StatusCode), logging.LogHTTPStatusCode, r.StatusCode)

	bytes, err := json.MarshalIndent(r.Body, "", "  ")
	if err != nil {
		return fmt.Errorf("error marshaling %T: %w", r.Body, err)
	}

	w.Header().Add("Content-Type", "application/json")
	w.WriteHeader(r.StatusCode)
	if _, err := w.Write(bytes); err != nil {
		return fmt.Errorf("error writing marshaled %T bytes to output: %w", r.Body, err)
	}

	return nil
}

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

// Package rest is the REST handler of cloud definitions: one cloudresource.Handler, driven by each type's schema
// file, that calls a cloud's REST API with the per-API differences the schema's api block declares. It started as
// UCP's GCP handler and has nothing GCP-specific left: paths take the scope's values by segment type.
package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// HostHeader carries the host a call was meant for when an endpoint override sends it to a fake instead, so the fake
// can check it.
const HostHeader = "X-Radius-Cloud-Host"

// TokenSource returns the bearer token of a call. Implementations cache tokens.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// TokenSourceFunc adapts a function to TokenSource.
type TokenSourceFunc func(ctx context.Context) (string, error)

// Token calls f.
func (f TokenSourceFunc) Token(ctx context.Context) (string, error) { return f(ctx) }

// Client sends authenticated calls to a cloud's REST APIs.
type Client struct {
	// HTTP sends the calls. nil means a client with a one-minute timeout.
	HTTP *http.Client

	// Tokens returns the bearer token of each call.
	Tokens TokenSource

	// Endpoint, when set, replaces https://{host} of every call, such as http://gcp-fake:8080 for a fake.
	Endpoint string

	// CloudName names the cloud in errors, such as GCP.
	CloudName string
}

// APIError is an error status an API returned.
type APIError struct {
	StatusCode int
	Status     string
	Message    string
}

// Error returns the status and the message.
func (e *APIError) Error() string {
	if e.Status != "" {
		return fmt.Sprintf("%d %s: %s", e.StatusCode, e.Status, e.Message)
	}
	return fmt.Sprintf("%d: %s", e.StatusCode, e.Message)
}

// Is makes an APIError with status 404 match cloudresource.ErrNotFound.
func (e *APIError) Is(target error) bool {
	return target == cloudresource.ErrNotFound && e.StatusCode == http.StatusNotFound
}

type call struct {
	method string
	host   string
	path   string
	query  url.Values
	body   any
}

func (cl *Client) cloud() string {
	if cl.CloudName == "" {
		return "the cloud"
	}
	return cl.CloudName
}

// do sends c and decodes a successful response into out, when out is not nil. An error status is an *APIError.
func (cl *Client) do(ctx context.Context, c call, out any) error {
	base := cl.Endpoint
	if base == "" {
		base = "https://" + c.host
	}
	target := strings.TrimSuffix(base, "/") + "/" + strings.TrimPrefix(c.path, "/")
	if len(c.query) > 0 {
		target += "?" + c.query.Encode()
	}

	var body io.Reader
	if c.body != nil {
		data, err := json.Marshal(c.body)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, c.method, target, body)
	if err != nil {
		return err
	}
	if c.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cl.Endpoint != "" {
		req.Header.Set(HostHeader, c.host)
	}
	if cl.Tokens == nil {
		return fmt.Errorf("there is no credential to call %s with", cl.cloud())
	}
	token, err := cl.Tokens.Token(ctx)
	if err != nil {
		return fmt.Errorf("failed to get an access token for %s: %w", cl.cloud(), err)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	httpClient := cl.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: time.Minute}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return apiError(resp.StatusCode, data)
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

// apiError reads an error body: {"error": {"message", "status"}} as Google returns it, {"message"} as most other
// APIs do, or the raw body.
func apiError(statusCode int, data []byte) *APIError {
	parsed := struct {
		Message string `json:"message"`
		Error   any    `json:"error"`
	}{}
	if err := json.Unmarshal(data, &parsed); err == nil {
		if nested, ok := parsed.Error.(map[string]any); ok {
			message, _ := nested["message"].(string)
			status, _ := nested["status"].(string)
			if message != "" {
				return &APIError{StatusCode: statusCode, Status: status, Message: message}
			}
		}
		if parsed.Message != "" {
			return &APIError{StatusCode: statusCode, Message: parsed.Message}
		}
		if s, ok := parsed.Error.(string); ok && s != "" {
			return &APIError{StatusCode: statusCode, Message: s}
		}
	}
	return &APIError{StatusCode: statusCode, Message: strings.TrimSpace(string(data))}
}

// startFailure returns the cloudresource.Failure of a start call that failed with err: an error status below 500
// means the cloud rejected the call and changed nothing. A 404 of an update or delete means the resource is gone, and
// is returned as it is (ErrNotFound). A 404 of a create names something the create refers to, so it is the request's
// fault. Errors without a status are returned as they are.
func (cl *Client) startFailure(err error, create bool) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || (apiErr.StatusCode == http.StatusNotFound && !create) {
		return err
	}
	failure := &cloudresource.Failure{Message: cl.cloud() + " returned " + apiErr.Error(), Outcome: cloudresource.OutcomeUnknown}
	switch {
	case apiErr.StatusCode == http.StatusTooManyRequests:
		failure.Throttled, failure.Outcome = true, cloudresource.OutcomeRejected
	case apiErr.StatusCode == http.StatusConflict:
		failure.Conflict, failure.Outcome = true, cloudresource.OutcomeRejected
	case apiErr.StatusCode >= 400 && apiErr.StatusCode < 500:
		failure.ClientError, failure.Outcome = true, cloudresource.OutcomeRejected
	}
	return failure
}

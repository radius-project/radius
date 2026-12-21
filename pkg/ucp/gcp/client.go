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

// Package gcp is UCP's GCP adapter: one handler, driven by each type's schema, that calls GCP's REST APIs as the
// AIPs describe them, with the per-API differences the schema's api block declares (see pkg/gcp/schemas.API).
package gcp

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

// Client sends authenticated calls to Google APIs.
type Client struct {
	// HTTP sends the calls. nil means a client with a one-minute timeout.
	HTTP *http.Client

	// Tokens returns the bearer token of each call.
	Tokens TokenSource

	// Endpoint, when set, replaces https://{host} of every call, such as http://gcp-fake:8080 for UCP's GCP fake.
	// The path stays the same, so one endpoint serves every API.
	Endpoint string
}

// APIError is an error a Google API returned, in the shape of google.rpc.Status
// (https://cloud.google.com/apis/design/errors).
type APIError struct {
	// StatusCode is the HTTP status code.
	StatusCode int

	// Status is the canonical code, such as ALREADY_EXISTS.
	Status string

	// Message is the API's message.
	Message string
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

// call is one API call.
type call struct {
	method string
	host   string
	path   string
	query  url.Values
	body   any
}

// do sends c and decodes a successful response into out, when out is not nil. A response with an error status is an
// *APIError.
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
	if cl.Tokens == nil {
		return errors.New("UCP has no GCP credential to call Google APIs with")
	}
	token, err := cl.Tokens.Token(ctx)
	if err != nil {
		return fmt.Errorf("failed to get a GCP access token: %w", err)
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

func apiError(statusCode int, data []byte) *APIError {
	parsed := struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}{}
	if err := json.Unmarshal(data, &parsed); err != nil || parsed.Error.Message == "" {
		return &APIError{StatusCode: statusCode, Message: strings.TrimSpace(string(data))}
	}
	return &APIError{StatusCode: statusCode, Status: parsed.Error.Status, Message: parsed.Error.Message}
}

// startFailure returns the cloudresource.Failure of a start call that failed with err, which says how much of it GCP
// applied: an error status below 500 means GCP rejected the call and changed nothing. A 404 of an update or delete
// means the resource is gone, and is returned as it is (ErrNotFound). A 404 of a create names something the create
// refers to, such as a subscription's topic, so it is the request's fault. Errors without a status are returned as
// they are.
func startFailure(err error, create bool) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || (apiErr.StatusCode == http.StatusNotFound && !create) {
		return err
	}
	failure := &cloudresource.Failure{Message: "GCP returned " + apiErr.Error(), Outcome: cloudresource.OutcomeUnknown}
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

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

// Package rest is the REST handler of plugins: one cloudresource.Handler, driven by each type's schema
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

// AuthSource returns the header a call sends to sign in: its name, such as Authorization, and its value without a
// Bearer prefix.
type AuthSource func(ctx context.Context) (header string, value string, err error)

type authKey struct{}

type authValue struct{ header, value string }

// WithAuth returns a context whose calls sign in with the header UCP sent. An empty header means Authorization.
func WithAuth(ctx context.Context, header string, value string) context.Context {
	if header == "" {
		header = "Authorization"
	}
	return context.WithValue(ctx, authKey{}, authValue{header: header, value: value})
}

// ContextAuth is an AuthSource that returns the header WithAuth put in the context.
func ContextAuth(ctx context.Context) (string, string, error) {
	v, ok := ctx.Value(authKey{}).(authValue)
	if !ok || v.value == "" {
		return "", "", errors.New("Radius sent no access token for the cloud: register a credential with rad credential register cloud")
	}
	return v.header, v.value, nil
}

type credentialFieldsKey struct{}

// WithCredentialFields returns a context with the credential's fields UCP sent for a call (auth.Credential.Send).
func WithCredentialFields(ctx context.Context, fields map[string]string) context.Context {
	return context.WithValue(ctx, credentialFieldsKey{}, fields)
}

// CredentialField returns a field of the call's credential that its kind sends the plugin, such as an access key,
// for Go code that signs each request. Keep it out of logs, errors, and the bodies of calls given to Send, which
// Radius saves.
func CredentialField(ctx context.Context, name string) (string, error) {
	fields, _ := ctx.Value(credentialFieldsKey{}).(map[string]string)
	if value := fields[name]; value != "" {
		return value, nil
	}
	return "", &cloudresource.CredentialError{Err: fmt.Errorf("Radius sent no %s with the call: list it in the credential kind's send in cloud.yaml, and register a credential that has it", name)}
}

// Client sends authenticated calls to a cloud's REST APIs.
type Client struct {
	// HTTP sends the calls. nil means a client with a one-minute timeout.
	HTTP *http.Client

	// Auth returns the sign-in header of each call.
	Auth AuthSource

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

	// Reason is the reason of the error's first detail, such as operationInProgress, when the API gives one.
	Reason string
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

	// raw, when set, is the body as it is, with its contentType, instead of body as JSON.
	raw         []byte
	contentType string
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
	contentType := ""
	switch {
	case c.raw != nil:
		body, contentType = bytes.NewReader(c.raw), c.contentType
	case c.body != nil:
		data, err := json.Marshal(c.body)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(data), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, c.method, target, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cl.Endpoint != "" {
		req.Header.Set(HostHeader, c.host)
	}
	if cl.Auth == nil {
		return fmt.Errorf("there is no credential to call %s with", cl.cloud())
	}
	header, value, err := cl.Auth(ctx)
	if err != nil {
		return fmt.Errorf("failed to sign in to %s: %w", cl.cloud(), err)
	}
	if strings.EqualFold(header, "Authorization") {
		value = "Bearer " + value
	}
	req.Header.Set(header, value)

	resp, err := cl.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		e := apiError(resp.StatusCode, data)
		if refusesCredential(e) {
			// Only a person can fix it, such as by registering a new credential or granting a permission.
			return &cloudresource.CredentialError{Err: e}
		}
		return e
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
			reason := ""
			if details, ok := nested["errors"].([]any); ok && len(details) > 0 {
				if first, ok := details[0].(map[string]any); ok {
					reason, _ = first["reason"].(string)
				}
			}
			if message != "" {
				return &APIError{StatusCode: statusCode, Status: status, Message: message, Reason: reason}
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

// refusesCredential reports whether the cloud refused the credential: a 401, such as an expired token, or a 403 for a
// missing permission. Some clouds, such as GCP, also answer 403 to too many calls, which waiting fixes.
func refusesCredential(e *APIError) bool {
	switch e.StatusCode {
	case http.StatusUnauthorized:
		return true
	case http.StatusForbidden:
		reason := strings.ToLower(e.Reason + " " + e.Status)
		return !strings.Contains(reason, "ratelimit") && !strings.Contains(reason, "rate_limit")
	}
	return false
}

func (cl *Client) httpClient() *http.Client {
	if cl.HTTP != nil {
		return cl.HTTP
	}
	return &http.Client{Timeout: time.Minute}
}

// DoHTTP sends a request that Go code built and signed itself, for an API that isn't REST with a token header, such as
// one that speaks the S3 or SQS protocol and signs each request with the credential's fields (CredentialField). It
// adds no sign-in header and returns the reply as it is; the caller closes its body. With an Endpoint, as in rad cloud
// test, the request goes there instead of to its host, which the fake reads from HostHeader, so the same code runs
// against the cloud and the fake.
func (cl *Client) DoHTTP(ctx context.Context, req *http.Request) (*http.Response, error) {
	req = req.Clone(ctx)
	if cl.Endpoint != "" {
		endpoint, err := url.Parse(cl.Endpoint)
		if err != nil {
			return nil, err
		}
		req.Header.Set(HostHeader, req.URL.Host)
		req.URL.Scheme, req.URL.Host = endpoint.Scheme, endpoint.Host
		req.URL.Path = strings.TrimSuffix(endpoint.Path, "/") + req.URL.Path
		if req.URL.RawPath != "" {
			req.URL.RawPath = strings.TrimSuffix(endpoint.Path, "/") + req.URL.RawPath
		}
		req.Host = ""
	}
	return cl.httpClient().Do(req)
}

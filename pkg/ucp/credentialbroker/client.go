// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package credentialbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
)

// maxResponseBytes bounds a token or error response.
const maxResponseBytes = 1 << 20

// ResponseError is a non-success broker response. Code and Message come from
// the ARM error body when the broker returned one.
type ResponseError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *ResponseError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("credential broker returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("credential broker returned HTTP %d %s: %s", e.StatusCode, e.Code, e.Message)
}

// Unwrap exposes the status and code, so callers report a broker denial or conflict as one
// instead of as an internal error. It keeps the message only when it is public by contract.
func (e *ResponseError) Unwrap() error {
	return &v1.DownstreamError{
		Service: "UCP credential broker", StatusCode: e.StatusCode, Code: e.Code,
		Message: v1.PublicDownstreamMessage(e.Code, e.Message),
	}
}

// Client calls the broker through the receiver-bound component token
// transport. It never follows redirects or accepts a supplied bearer token.
type Client struct {
	endpoint string
	http     *http.Client
}

var (
	_ AWSTokenIssuer   = (*Client)(nil)
	_ AzureTokenIssuer = (*Client)(nil)
)

// NewClient requires UCP's internal origin and the caller's actual
// authorization options; see NewOriginClient.
func NewClient(origin string, options authz.Options) (*Client, error) {
	endpoint, client, err := NewOriginClient("credential broker", origin, options)
	if err != nil {
		return nil, err
	}
	return &Client{endpoint: endpoint, http: client}, nil
}

// NewOriginClient validates origin as UCP's internal origin and returns it with
// a client whose transport presents the caller's projected token for receiver
// "ucp" and, with the external TLS provider, pins requests to origin's exact
// authority. Redirects are returned rather than followed, so the caller's
// identity is never forwarded to another host. name prefixes its errors.
func NewOriginClient(name, origin string, options authz.Options) (string, *http.Client, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Path != "" || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" {
		return "", nil, fmt.Errorf("%s client requires an absolute UCP internal origin", name)
	}
	if options.EffectiveMode() == authz.ModeOff {
		return "", nil, fmt.Errorf("%s client requires component authentication", name)
	}
	if (options.EffectiveTLSProvider() == authz.TLSProviderExternal) != (u.Scheme == "http") {
		return "", nil, fmt.Errorf("%s origin scheme must match the configured TLS provider", name)
	}
	transport, err := mtls.NewClientTransport(options, "ucp", u.Host)
	if err != nil {
		return "", nil, fmt.Errorf("create %s token transport: %w", name, err)
	}
	return u.String(), &http.Client{
		Transport: transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// AWSToken requests a temporary AWS credential for grant's operation attempt.
func (c *Client) AWSToken(ctx context.Context, grant Grant) (*AWSToken, error) {
	var token AWSToken
	if err := c.post(ctx, AWSTokenPath, AWSTokenRequest{Grant: grant}, &token); err != nil {
		return nil, err
	}
	if token.AccessKeyID == "" || token.SecretAccessKey == "" || token.SessionToken == "" || token.Expiration.IsZero() {
		return nil, errors.New("credential broker returned an incomplete AWS token")
	}
	return &token, nil
}

// AzureToken requests an Azure access token for scope for grant's operation
// attempt. The broker issues only AzureResourceManagerScope.
func (c *Client) AzureToken(ctx context.Context, grant Grant, scope string) (*AzureToken, error) {
	var token AzureToken
	if err := c.post(ctx, AzureTokenPath, AzureTokenRequest{Grant: grant, Scope: scope}, &token); err != nil {
		return nil, err
	}
	if token.Token == "" || token.ExpiresOn.IsZero() {
		return nil, errors.New("credential broker returned an incomplete Azure token")
	}
	return &token, nil
}

func (c *Client) post(ctx context.Context, path string, body, into any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode credential request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("create credential request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("call credential broker: %w", err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read credential broker response: %w", err)
	}
	if len(payload) > maxResponseBytes {
		return errors.New("credential broker response is too large")
	}
	if response.StatusCode != http.StatusOK {
		responseErr := &ResponseError{StatusCode: response.StatusCode}
		var armErr v1.ErrorResponse
		if json.Unmarshal(payload, &armErr) == nil && armErr.Error != nil {
			responseErr.Code, responseErr.Message = armErr.Error.Code, armErr.Error.Message
		}
		return responseErr
	}
	if err := json.Unmarshal(payload, into); err != nil {
		return fmt.Errorf("decode credential broker response: %w", err)
	}
	return nil
}

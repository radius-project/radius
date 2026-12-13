// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package preflight is UCP's client for the deployment engine's preflight
// endpoint, which expands a deployment without side effects.
package preflight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// APIVersion is the deployments API version the preflight endpoint serves.
	APIVersion = "2020-10-01"
	// DefaultTimeout bounds a preflight call, including reading the response.
	DefaultTimeout = 30 * time.Second
	// MaxResponseBytes bounds a preflight response body.
	MaxResponseBytes = 4 << 20
)

// RejectedError is a preflight response other than 200. Code is the first
// error detail code, or the error code when there are no details.
type RejectedError struct {
	StatusCode int
	Code       string
}

// Error implements error.
func (e *RejectedError) Error() string {
	return fmt.Sprintf("deployment preflight returned %d %s", e.StatusCode, e.Code)
}

// Client calls the preflight endpoint of one deployment engine.
type Client struct {
	endpoint *url.URL
	http     *http.Client
}

// ParseEndpoint returns endpoint if NewClient accepts it: an absolute http or
// https URL without user information, a query or a fragment. An explicit port
// must be a TCP destination port, 1 through 65535; an omitted one uses the
// scheme's default.
func ParseEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("deployment engine endpoint %q must be an absolute http or https URL", endpoint)
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, fmt.Errorf("deployment engine endpoint %q must use a port from 1 through 65535", endpoint)
		}
	}
	return u, nil
}

// NewClient returns a client for the deployment engine at endpoint, which
// ParseEndpoint must accept, using transport. Redirects are not followed. A
// timeout of zero uses DefaultTimeout.
func NewClient(endpoint string, transport http.RoundTripper, timeout time.Duration) (*Client, error) {
	u, err := ParseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if transport == nil {
		return nil, errors.New("deployment engine preflight requires a transport")
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{endpoint: u, http: &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Preflight posts body, unchanged, to the preflight endpoint of the
// deployment at deployment, a UCP resource path such as
// /planes/radius/local/resourcegroups/rg/providers/Microsoft.Resources/deployments/d.
// The caller must have validated deployment. A response other than 200
// returns *RejectedError, or *AzureMetadataRequiredError when the engine
// needs Azure metadata it was not given; a 200 response must decode with
// DecodeResult. Non-empty azure is sent as the one AzureMetadataHeader.
func (c *Client) Preflight(ctx context.Context, deployment string, body []byte, azure []AzureTarget) (*Result, error) {
	u := *c.endpoint
	u.Path = strings.TrimSuffix(u.Path, "/") + deployment + "/preflight"
	u.RawPath = ""
	u.RawQuery = url.Values{"api-version": {APIVersion}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if len(azure) > 0 {
		value, err := EncodeAzureMetadata(azure...)
		if err != nil {
			return nil, err
		}
		req.Header.Set(AzureMetadataHeader, value)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("deployment preflight failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("deployment preflight response failed: %w", err)
	}
	if len(data) > MaxResponseBytes {
		return nil, errors.New("deployment preflight response is too large")
	}
	if resp.StatusCode == http.StatusBadRequest {
		if required := azureMetadataRequired(data); required != nil {
			return nil, required
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &RejectedError{StatusCode: resp.StatusCode, Code: errorCode(data)}
	}
	if media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || media != "application/json" {
		return nil, errors.New("deployment preflight response is not JSON")
	}
	return DecodeResult(data)
}

// errorCode reads an ARM error body for reporting only.
func errorCode(data []byte) string {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Details []struct {
				Code string `json:"code"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	if len(body.Error.Details) > 0 && body.Error.Details[0].Code != "" {
		return body.Error.Details[0].Code
	}
	return body.Error.Code
}

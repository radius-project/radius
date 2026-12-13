// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/resourcegroups"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	// environmentReadTimeout bounds one read of an environment's cloud scope.
	environmentReadTimeout = 30 * time.Second
	// maxEnvironmentBody bounds the environment body UCP decodes.
	maxEnvironmentBody = 4 << 20
)

// environmentAPIVersions are the versions UCP reads each environment type at;
// both carry the cloud provider scope execution.EnvironmentCloudScope reads.
var environmentAPIVersions = map[string]string{
	"applications.core/environments": "2023-10-01-preview",
	"radius.core/environments":       "2025-08-01-preview",
}

// environmentScopes reads the cloud scope an existing environment declares
// from the resource provider that owns it, through the routing and transport
// UCP uses to proxy that environment.
type environmentScopes struct {
	client *http.Client
	// downstream returns the resource provider address for id.
	downstream func(ctx context.Context, id resources.ID, apiVersion string) (*url.URL, error)
}

// newEnvironmentScopes routes like the radius plane proxy: a registered
// resource type's address, else defaultDownstream.
func newEnvironmentScopes(db database.Client, transport http.RoundTripper, defaultDownstream string) (*environmentScopes, error) {
	fallback, err := url.Parse(defaultDownstream)
	if err != nil || defaultDownstream == "" {
		return nil, fmt.Errorf("invalid default downstream %q", defaultDownstream)
	}
	return &environmentScopes{
		client: &http.Client{Transport: transport},
		downstream: func(ctx context.Context, id resources.ID, apiVersion string) (*url.URL, error) {
			address, err := resourcegroups.ValidateDownstream(ctx, db, id, v1.LocationGlobal, apiVersion)
			if errors.Is(err, &resourcegroups.NotFoundError{}) {
				return nil, fmt.Errorf("%w: %w", execution.ErrEnvironmentNotFound, err)
			}
			if err != nil {
				return nil, err
			}
			if address == nil {
				address = fallback
			}
			return address, nil
		},
	}, nil
}

// CloudScope implements execution.EnvironmentScopes. Any failure other than a
// missing environment is an error, so the caller fails closed.
func (s *environmentScopes) CloudScope(ctx context.Context, environment string) (execution.CloudScope, error) {
	id, err := resources.ParseResource(environment)
	if err != nil {
		return execution.CloudScope{}, fmt.Errorf("environment %q is not a resource ID: %w", environment, err)
	}
	apiVersion, ok := environmentAPIVersions[strings.ToLower(id.Type())]
	if !ok {
		return execution.CloudScope{}, fmt.Errorf("%q is not an environment", environment)
	}
	address, err := s.downstream(ctx, id, apiVersion)
	if err != nil {
		return execution.CloudScope{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, environmentReadTimeout)
	defer cancel()
	destination := address.JoinPath(id.String())
	destination.RawQuery = url.Values{"api-version": {apiVersion}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, destination.String(), nil)
	if err != nil {
		return execution.CloudScope{}, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return execution.CloudScope{}, fmt.Errorf("read environment %q: %w", environment, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return execution.CloudScope{}, execution.ErrEnvironmentNotFound
	case resp.StatusCode != http.StatusOK:
		return execution.CloudScope{}, fmt.Errorf("read environment %q: status %d", environment, resp.StatusCode)
	}
	if media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || media != "application/json" {
		return execution.CloudScope{}, fmt.Errorf("read environment %q: response is not JSON", environment)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxEnvironmentBody+1))
	if err != nil {
		return execution.CloudScope{}, fmt.Errorf("read environment %q: %w", environment, err)
	}
	if len(body) > maxEnvironmentBody {
		return execution.CloudScope{}, fmt.Errorf("read environment %q: body exceeds %d bytes", environment, maxEnvironmentBody)
	}
	if !json.Valid(body) {
		return execution.CloudScope{}, fmt.Errorf("read environment %q: body is not JSON", environment)
	}
	return execution.EnvironmentCloudScope(id.Type(), body)
}

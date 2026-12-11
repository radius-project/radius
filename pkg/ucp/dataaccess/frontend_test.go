// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClaimFrontendInstallsHeldContextAndPersistedARMID(t *testing.T) {
	c := &Client{baseURL: "http://ucp", namespace: "radius-system", http: &http.Client{Transport: clientTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"outcome":"acquired","attempt":{"attemptId":"11111111-1111-4111-8111-111111111112","generation":2},"asyncOperationId":"11111111-1111-4111-8111-111111111111"}`))}, nil
	})}}
	target, err := resources.ParseResource("/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/test")
	require.NoError(t, err)
	arm := &v1.ARMRequestContext{ResourceID: target}
	request := ClaimRequest{}
	request.Envelope.RecordID = "record"
	request.Envelope.OperationID = "different-execution-id"
	request.Work.ResourceID = target.String()
	ctx, claim, err := c.ClaimFrontend(v1.WithARMRequestContext(authz.WithIdentity(t.Context(), authz.Identity{Component: "ucp", Namespace: "radius-system"}), arm), request)
	require.NoError(t, err)
	held, ok := OperationFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, claim.Attempt, held.Attempt)
	require.Equal(t, claim.AsyncOperationID, arm.OperationID.String())
	require.NotEqual(t, request.Envelope.OperationID, arm.OperationID.String())
}

func TestFrontendStatusEnqueueReleaseSequencing(t *testing.T) {
	for _, failed := range []string{"", "status/create", "enqueue", "release"} {
		t.Run(failed, func(t *testing.T) {
			var paths []string
			c := &Client{baseURL: "http://ucp", namespace: "radius-system", http: &http.Client{Transport: clientTransport(func(r *http.Request) (*http.Response, error) {
				step := strings.TrimPrefix(r.URL.Path, Path+"/")
				paths = append(paths, step)
				status, body := 200, `{}`
				if step == "save" {
					body = `{"id":"/target","etag":"saved","data":{}}`
				}
				if step == failed {
					status, body = 500, `{"error":{"code":"Internal","message":"partial outcome"}}`
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			held := Operation{Attempt: execution.Attempt{ID: "11111111-1111-4111-8111-111111111112", Generation: 1}}
			held.Envelope.RecordID = "record"
			held.Envelope.OperationID = "operation"
			held.Work.Input.Method = "PUT"
			held.Work.ResourceID = "/target"
			_, err := c.StartHeldAsync(WithOperation(t.Context(), held), Object{ID: "/target", Data: []byte(`{}`)}, "", time.Minute)
			if failed == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			want := []string{"save", "status/create", "enqueue", "release"}
			if failed == "status/create" {
				want = []string{"save", "status/create", "release"}
			}
			require.Equal(t, want, paths)
		})
	}
}

func TestClaimFrontendCompletedInstallsNoHeldOperation(t *testing.T) {
	c := &Client{baseURL: "http://ucp", namespace: "radius-system", http: &http.Client{Transport: clientTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"outcome":"completed","asyncOperationId":"11111111-1111-4111-8111-111111111111","result":{"done":true}}`))}, nil
	})}}
	arm := &v1.ARMRequestContext{}
	ctx, result, err := c.ClaimFrontend(v1.WithARMRequestContext(authz.WithIdentity(t.Context(), authz.Identity{Component: "ucp", Namespace: "radius-system"}), arm), ClaimRequest{})
	require.NoError(t, err)
	require.Equal(t, "completed", result.Outcome)
	require.Equal(t, "11111111-1111-4111-8111-111111111111", arm.OperationID.String())
	_, held := OperationFromContext(ctx)
	require.False(t, held)
}

func TestFrontendCannotClaimFromIdentityFreeDryRunOrAnotherCaller(t *testing.T) {
	c := &Client{namespace: "radius-system"}
	for _, ctx := range []context.Context{
		authz.WithoutIdentity(t.Context()),
		authz.WithIdentity(t.Context(), authz.Identity{Component: "dynamic-rp", Namespace: "radius-system"}),
		authz.WithIdentity(t.Context(), authz.Identity{Component: "ucp", Namespace: "other-system"}),
	} {
		_, _, err := c.ClaimFrontend(ctx, ClaimRequest{})
		var denied *authz.DeniedError
		require.ErrorAs(t, err, &denied)
	}
}

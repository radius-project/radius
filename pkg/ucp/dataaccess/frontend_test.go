// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
)

const asyncID = "11111111-1111-4111-8111-111111111111"

// claimFrontend calls ClaimFrontend as UCP against a stub claim response.
func claimFrontend(t *testing.T, response string, arm *v1.ARMRequestContext, request ClaimRequest) (context.Context, *ClaimResult) {
	t.Helper()
	c := stubClient(func(*http.Request) (int, string) { return 200, response })
	ctx := v1.WithARMRequestContext(authz.WithIdentity(t.Context(), authz.Identity{Component: "ucp", Namespace: "radius-system"}), arm)
	ctx, claim, err := c.ClaimFrontend(ctx, request)
	require.NoError(t, err)
	return ctx, claim
}

func TestClaimFrontendInstallsHeldContextAndPersistedARMID(t *testing.T) {
	target, err := resources.ParseResource("/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/test")
	require.NoError(t, err)
	arm := &v1.ARMRequestContext{ResourceID: target}
	request := ClaimRequest{}
	request.Envelope.RecordID = "record"
	request.Envelope.OperationID = "different-execution-id"
	request.Work.ResourceID = target.String()
	ctx, claim := claimFrontend(t, `{"outcome":"acquired","attempt":{"attemptId":"11111111-1111-4111-8111-111111111112","generation":2},"asyncOperationId":"`+asyncID+`"}`, arm, request)
	held, ok := OperationFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, claim.Attempt, held.Attempt)
	require.Equal(t, asyncID, arm.OperationID.String())
	require.NotEqual(t, request.Envelope.OperationID, arm.OperationID.String())
}

func TestClaimFrontendCompletedInstallsNoHeldOperation(t *testing.T) {
	arm := &v1.ARMRequestContext{}
	ctx, claim := claimFrontend(t, `{"outcome":"completed","asyncOperationId":"`+asyncID+`","result":{"done":true}}`, arm, ClaimRequest{})
	require.Equal(t, "completed", claim.Outcome)
	require.Equal(t, asyncID, arm.OperationID.String())
	_, held := OperationFromContext(ctx)
	require.False(t, held)
}

func TestFrontendStatusEnqueueReleaseSequencing(t *testing.T) {
	for _, failed := range []string{"", "status/create", "enqueue", "release"} {
		t.Run(failed, func(t *testing.T) {
			var paths []string
			c := stubClient(func(r *http.Request) (int, string) {
				step := strings.TrimPrefix(r.URL.Path, Path+"/")
				paths = append(paths, step)
				switch step {
				case failed:
					return 500, `{"error":{"code":"Internal","message":"partial outcome"}}`
				case "save":
					return 200, `{"id":"` + boundTarget + `","etag":"saved","data":{}}`
				}
				return 200, `{}`
			})
			_, err := c.StartHeldAsync(WithOperation(t.Context(), boundOperation), Object{ID: boundTarget, Data: []byte(`{}`)}, "", time.Minute)
			want := []string{"save", "status/create", "enqueue", "release"}
			if failed == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			if failed == "status/create" {
				want = []string{"save", "status/create", "state", "release"}
			}
			require.Equal(t, want, paths)
		})
	}
}

// heldFrontend records each data-access call and its body, failing the named step.
func heldFrontend(t *testing.T, method, failed string) (*Client, context.Context, *[]string, map[string]map[string]any) {
	paths := &[]string{}
	bodies := map[string]map[string]any{}
	c := &Client{baseURL: "http://ucp", namespace: "radius-system", http: &http.Client{Transport: clientTransport(func(r *http.Request) (*http.Response, error) {
		step := strings.TrimPrefix(r.URL.Path, Path+"/")
		*paths = append(*paths, step)
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if _, seen := bodies[step]; !seen {
			bodies[step] = body
		} else {
			bodies[step+"#2"] = body
		}
		status, response := 200, `{}`
		switch step {
		case "save":
			response = `{"id":"/target","etag":"saved","data":{}}`
		case "state":
			response = `{"id":"/target","etag":"deleting"}`
		}
		if step == failed {
			status, response = 500, `{"error":{"code":"Internal","message":"partial outcome"}}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}}
	held := Operation{Attempt: execution.Attempt{ID: "11111111-1111-4111-8111-111111111112", Generation: 1}}
	held.Envelope.RecordID = "record"
	held.Envelope.OperationID = "operation"
	held.Work.Input.Method = method
	held.Work.ResourceID = "/target"
	return c, WithOperation(t.Context(), held), paths, bodies
}

func TestFrontendUnpublishedHandoffFailsResourceAtSavedVersion(t *testing.T) {
	for _, tc := range []struct{ method, etag, written string }{
		{"PUT", "", "saved"},
		{"PUT", "before", "saved"},
		{"DELETE", "before", "deleting"},
	} {
		t.Run(tc.method+"/"+tc.etag, func(t *testing.T) {
			c, ctx, paths, bodies := heldFrontend(t, tc.method, "status/create")
			_, err := c.StartHeldAsync(ctx, Object{ID: "/target", Data: []byte(`{}`)}, tc.etag, time.Minute)
			require.ErrorContains(t, err, "partial outcome")
			first := "save"
			failState := "state"
			if tc.method == "DELETE" {
				first, failState = "state", "state#2"
			}
			require.Equal(t, []string{first, "status/create", "state", "release"}, *paths)
			require.Equal(t, string(v1.ProvisioningStateFailed), bodies[failState]["state"])
			require.Equal(t, tc.written, bodies[failState]["etag"], "recovery must not overwrite a newer resource")
		})
	}
}

func TestFrontendEnqueueFailureLeavesPublishedWork(t *testing.T) {
	c, ctx, paths, _ := heldFrontend(t, "PUT", "enqueue")
	_, err := c.StartHeldAsync(ctx, Object{ID: "/target", Data: []byte(`{}`)}, "", time.Minute)
	require.ErrorContains(t, err, "partial outcome")
	require.Equal(t, []string{"save", "status/create", "enqueue", "release"}, *paths)
}

func TestFrontendHeldDeleteCarriesIfMatch(t *testing.T) {
	c, ctx, _, bodies := heldFrontend(t, "DELETE", "")
	_, err := c.StartHeldAsync(ctx, Object{}, "client-etag", time.Minute)
	require.NoError(t, err)
	require.Equal(t, string(v1.ProvisioningStateDeleting), bodies["state"]["state"])
	require.Equal(t, "client-etag", bodies["state"]["etag"])

	c, ctx, _, bodies = heldFrontend(t, "DELETE", "")
	_, err = c.StartHeldAsync(ctx, Object{}, "", time.Minute)
	require.NoError(t, err)
	require.NotContains(t, bodies["state"], "etag")
}

// A PATCH saves the resource under its own held operation, whose work keeps the PATCH
// method; any other method is refused before UCP is asked to write.
func TestFrontendHeldAsyncMethods(t *testing.T) {
	for method, want := range map[string][]string{
		"PATCH":  {"save", "status/create", "enqueue", "release"},
		"DELETE": {"state", "status/create", "enqueue", "release"},
		"POST":   {"release"},
	} {
		t.Run(method, func(t *testing.T) {
			var paths []string
			var saved Save
			c := stubClient(func(r *http.Request) (int, string) {
				step := strings.TrimPrefix(r.URL.Path, Path+"/")
				paths = append(paths, step)
				if step == "save" {
					require.NoError(t, json.NewDecoder(r.Body).Decode(&saved))
					return 200, `{"id":"` + boundTarget + `","etag":"saved","data":{}}`
				}
				return 200, `{}`
			})
			op := boundOperation
			op.Work.Input.Method = method
			etag, err := c.StartHeldAsync(WithOperation(t.Context(), op), Object{ID: boundTarget, Data: []byte(`{}`)}, "current", time.Minute)
			require.Equal(t, want, paths)
			if method == "POST" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if method == "PATCH" {
				require.Equal(t, "saved", etag)
				require.Equal(t, "PATCH", saved.Work.Input.Method)
				require.Equal(t, "current", saved.ETag)
				require.False(t, saved.CreateOnly)
			}
		})
	}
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

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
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
				want = []string{"save", "status/create", "release"}
			}
			require.Equal(t, want, paths)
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

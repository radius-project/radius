// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package controller

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type frontendLifecycle struct {
	dataaccess.Caller
	calls int
}

func (c *frontendLifecycle) StartHeldAsync(ctx context.Context, obj dataaccess.Object, etag string, timeout time.Duration) (string, error) {
	if _, ok := dataaccess.OperationFromContext(ctx); !ok {
		panic("missing held operation")
	}
	c.calls++
	return "saved", nil
}

func TestProtectedFrontendRequiresHeldOperationWithoutLegacyWrites(t *testing.T) {
	id, err := resources.ParseResource("/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/test")
	require.NoError(t, err)
	ctx := v1.WithARMRequestContext(t.Context(), &v1.ARMRequestContext{ResourceID: id})
	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		db := database.NewMockClient(gomock.NewController(t))
		op := NewOperation[*v1.BaseResource, v1.BaseResource](Options{DatabaseClient: db, Authorization: authz.Options{Mode: mode}}, ResourceOptions[v1.BaseResource]{})
		etag := ""
		_, err := op.PrepareAsyncOperation(ctx, &v1.BaseResource{}, v1.ProvisioningStateAccepted, time.Minute, &etag)
		var denied *authz.DeniedError
		require.ErrorAs(t, err, &denied)
		require.Equal(t, v1.CodeOperationNotAssigned, denied.Code)
		client := &frontendLifecycle{}
		op.options.DataAccess = &dataaccess.Resolver{Mode: mode, Client: client}
		held := dataaccess.WithOperation(ctx, dataaccess.Operation{Envelope: execution.Envelope{RecordID: "record", OperationID: "op"}, Attempt: execution.Attempt{ID: "attempt", Generation: 1}})
		_, err = op.PrepareAsyncOperation(held, &v1.BaseResource{}, v1.ProvisioningStateAccepted, time.Minute, &etag)
		require.NoError(t, err)
		require.Equal(t, "saved", etag)
		require.Equal(t, 1, client.calls)
	}
}

func TestDryRunFrontendKeepsDirectWritesWithoutHeldOperation(t *testing.T) {
	id, err := resources.ParseResource("/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/test")
	require.NoError(t, err)
	ctx := v1.WithARMRequestContext(t.Context(), &v1.ARMRequestContext{ResourceID: id})
	db := database.NewMockClient(gomock.NewController(t))
	direct := errors.New("direct save")
	db.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).Return(direct)
	client := &frontendLifecycle{}
	op := NewOperation[*v1.BaseResource, v1.BaseResource](Options{
		DatabaseClient: db,
		Authorization:  authz.Options{Mode: authz.ModeDryRun},
		DataAccess:     &dataaccess.Resolver{Mode: authz.ModeDryRun, Client: client, Direct: db},
	}, ResourceOptions[v1.BaseResource]{})
	etag := ""
	_, err = op.PrepareAsyncOperation(ctx, &v1.BaseResource{}, v1.ProvisioningStateAccepted, time.Minute, &etag)
	require.ErrorIs(t, err, direct)
	require.Zero(t, client.calls)
}

func TestProtectedFrontendHeldDeleteForceMustMatchAuthorizedInput(t *testing.T) {
	id, err := resources.ParseResource("/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/test")
	require.NoError(t, err)
	for _, tc := range []struct {
		name       string
		authorized bool
		requested  bool
		allowed    bool
	}{
		{name: "authorized forced delete", authorized: true, requested: true, allowed: true},
		{name: "unforced delete", allowed: true},
		{name: "controller adds force", requested: true},
		{name: "controller drops force", authorized: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := v1.WithARMRequestContext(t.Context(), &v1.ARMRequestContext{ResourceID: id})
			client := &frontendLifecycle{}
			op := NewOperation[*v1.BaseResource, v1.BaseResource](Options{
				Authorization: authz.Options{Mode: authz.ModeEnforce},
				DataAccess:    &dataaccess.Resolver{Mode: authz.ModeEnforce, Client: client},
			}, ResourceOptions[v1.BaseResource]{})
			held := dataaccess.WithOperation(ctx, dataaccess.Operation{
				Envelope: execution.Envelope{RecordID: "record", OperationID: "op"},
				Attempt:  execution.Attempt{ID: "attempt", Generation: 1},
				Work:     execution.RoutedWork{Input: execution.Input{Method: http.MethodDelete, Force: tc.authorized}},
			})
			etag := "etag"
			_, err := op.PrepareAsyncDeleteOperation(held, &v1.BaseResource{}, time.Minute, &etag, tc.requested)
			if tc.allowed {
				require.NoError(t, err)
				require.Equal(t, 1, client.calls)
				require.Equal(t, "saved", etag)
				return
			}
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied)
			require.Equal(t, v1.CodeOperationInputMismatch, denied.Code)
			require.Zero(t, client.calls)
			require.Equal(t, "etag", etag)
		})
	}
}

func TestSaveResourceCreatesOnlyWhenBoundTargetWasAbsent(t *testing.T) {
	held := dataaccess.WithOperation(t.Context(), dataaccess.Operation{Envelope: execution.Envelope{RecordID: "record", OperationID: "op"}, Attempt: execution.Attempt{ID: "attempt", Generation: 1}})
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		etag       string
		createOnly bool
	}{
		{name: "bound create", ctx: held, createOnly: true},
		{name: "bound update", ctx: held, etag: "e1"},
		{name: "direct", ctx: t.Context()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := database.NewMockClient(gomock.NewController(t))
			db.EXPECT().Save(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ *database.Object, options ...database.SaveOptions) error {
				cfg := database.NewSaveConfig(options...)
				require.Equal(t, tc.createOnly, cfg.CreateOnly)
				require.Equal(t, tc.etag, cfg.ETag)
				return nil
			})
			op := NewOperation[*v1.BaseResource, v1.BaseResource](Options{DatabaseClient: db}, ResourceOptions[v1.BaseResource]{})
			_, err := op.SaveResource(tc.ctx, "/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/test", &v1.BaseResource{}, tc.etag)
			require.NoError(t, err)
		})
	}
}

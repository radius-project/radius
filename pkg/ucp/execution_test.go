// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

func TestNewExecutionRuntimeWithoutIsolationCheck(t *testing.T) {
	db := inmemory.NewClient()
	runtime, err := NewExecutionRuntime(&Config{Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system"}}, db, nil)
	require.NoError(t, err)
	router := chi.NewRouter()
	runtime.Mount(router, "")
	req := httptest.NewRequest(http.MethodPost, execution.BasePath+"/leases/claim?api-version="+execution.APIVersion, strings.NewReader("{}"))
	req = req.WithContext(authz.WithIdentity(t.Context(), authz.Identity{Component: "dynamic-rp", Namespace: "radius-system"}))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "AuthorizationUnavailable")
	_, err = db.Get(t.Context(), model.FenceKey())
	require.ErrorIs(t, err, &database.ErrNotFound{})
}

func TestNewExecutionRuntimeHyphenatedOwnership(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{authz.ModeDryRun, authz.ModeEnforce} {
		for name, owner := range map[string]execution.ComponentOwnership{
			"namespace": {Component: "applications-rp.radius-system.svc", Namespaces: []string{"Team-One.Data"}},
			"exact type": {Component: "applications-rp.radius-system.svc",
				ResourceTypes: []string{"Team-One.Data/my-widgets"}},
		} {
			t.Run(string(mode)+"/"+name, func(t *testing.T) {
				t.Parallel()
				config := &Config{Authorization: authz.Options{Mode: mode, Namespace: "radius-system"},
					Routing: RoutingConfig{ComponentOwners: []execution.ComponentOwnership{owner}}}
				runtime, err := NewExecutionRuntime(config, inmemory.NewClient(), nil)
				require.NoError(t, err)
				require.NotNil(t, runtime)
				status := runtime.Status()
				for _, api := range []string{execution.APICallback, execution.APIChildren} {
					require.Equal(t, []string{execution.AdapterWork}, status.Missing[api],
						"legal ownership must install routing; production work remains intentionally absent")
				}
				router, err := NewComponentRouter(config)
				require.NoError(t, err)
				component, err := router.ComponentFor(t.Context(), "Team-One.Data/my-widgets")
				require.NoError(t, err)
				require.Equal(t, owner.Component, component)
			})
		}
	}
}

// fenceWriteFailDB fails every mode fence write. With commit set, the write
// commits before it fails, as a lost acknowledgement would.
type fenceWriteFailDB struct {
	database.Client
	commit bool
}

func (d fenceWriteFailDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if obj.ID == model.FenceKey() {
		if d.commit {
			if err := d.Client.Save(ctx, obj, opts...); err != nil {
				return err
			}
		}
		return errors.New("unavailable")
	}
	return d.Client.Save(ctx, obj, opts...)
}

// Every mode other than enforce latches before UCP serves, so a later
// enforce UCP cannot resume an epoch from before it and stays closed until
// the latch is confirmed; enforce publishes nothing and logs the latch.
func TestPublishExecutionModeFence(t *testing.T) {
	t.Parallel()
	for _, mode := range []authz.Mode{"", authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			db := inmemory.NewClient()
			_, err := model.ActivateEnforce(t.Context(), db, "")
			require.NoError(t, err)
			config := &Config{Authorization: authz.Options{Mode: mode}}
			require.NoError(t, PublishExecutionModeFence(t.Context(), config, db))
			fence, _, err := model.ReadModeFence(t.Context(), db)
			require.NoError(t, err)
			if mode == authz.ModeEnforce {
				require.Equal(t, model.ModeFence{ID: fence.ID, Epoch: 1, Mode: model.FenceEnforce}, *fence)
				return
			}
			require.Equal(t, model.FenceNonEnforce, fence.Mode)
			require.Equal(t, uint64(2), fence.Epoch)
			_, err = model.ActivateEnforce(t.Context(), db, "")
			require.ErrorIs(t, err, model.ErrNonEnforceActive)

			// Startup fails whether or not a failed publication committed,
			// and a committed one is a fresh latch.
			for _, commit := range []bool{false, true} {
				err = PublishExecutionModeFence(t.Context(), config, fenceWriteFailDB{Client: db, commit: commit})
				require.Error(t, err, "startup fails when it cannot publish")
				after, _, err := model.ReadModeFence(t.Context(), db)
				require.NoError(t, err)
				if commit {
					require.NotEqual(t, fence.NonEnforceToken, after.NonEnforceToken)
				} else {
					require.Equal(t, fence, after)
				}
				_, err = model.ActivateEnforce(t.Context(), db, fence.NonEnforceToken)
				if commit {
					require.ErrorIs(t, err, model.ErrNonEnforceActive, "the earlier token does not confirm the committed latch")
				}
			}
		})
	}
	require.NoError(t, PublishExecutionModeFence(t.Context(), &Config{}, nil))
}

// An enforce UCP logs an unconfirmed latch, so an operator can read its
// token after every non-enforce process stopped, and stays closed until the
// token is configured.
func TestPublishExecutionModeFenceEnforceLogsLatch(t *testing.T) {
	t.Parallel()
	db := inmemory.NewClient()
	latch, err := model.PublishNonEnforce(t.Context(), db)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		confirmation string
		logged       bool
	}{
		"unconfirmed": {logged: true},
		"stale":       {confirmation: "11111111-1111-4111-8111-111111111111", logged: true},
		"confirmed":   {confirmation: latch.NonEnforceToken},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var logs []string
			ctx := logr.NewContext(t.Context(), funcr.New(func(prefix, args string) { logs = append(logs, args) }, funcr.Options{}))
			config := &Config{Authorization: authz.Options{Mode: authz.ModeEnforce}}
			config.ExecutionModeFence.ConfirmNonEnforceStopped = tc.confirmation
			require.NoError(t, PublishExecutionModeFence(ctx, config, db))
			joined := strings.Join(logs, "\n")
			if tc.logged {
				require.Contains(t, joined, latch.NonEnforceToken)
			} else {
				require.Empty(t, logs)
			}
			after, _, err := model.ReadModeFence(t.Context(), db)
			require.NoError(t, err)
			require.Equal(t, latch, after, "an enforce UCP never writes the fence at startup")
		})
	}
}

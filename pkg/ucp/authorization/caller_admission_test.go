// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package authorization

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRequireVerifiedCaller(t *testing.T) {
	t.Parallel()
	const pathBase = "/apis/api.ucp.dev/v1alpha3"
	proxy := func(ctx context.Context) context.Context {
		return context.WithValue(ctx, identityContextKey{}, Identity{})
	}
	component := func(ctx context.Context) context.Context {
		return authz.WithIdentity(ctx, authz.Identity{Component: "applications-rp", Namespace: "radius-system"})
	}
	for _, tt := range []struct {
		name     string
		method   string
		path     string
		identity func(context.Context) context.Context
		admitted bool
	}{
		{name: "unverified business request", method: http.MethodGet, path: pathBase + "/planes"},
		{name: "unverified write", method: http.MethodPut, path: pathBase + "/planes/radius/local"},
		{name: "proxy identity", method: http.MethodPut, path: pathBase + "/planes/radius/local", identity: proxy, admitted: true},
		{name: "component identity", method: http.MethodPut, path: pathBase + "/planes/radius/local", identity: component, admitted: true},
		{name: "discovery", method: http.MethodGet, path: pathBase, admitted: true},
		{name: "version", method: http.MethodGet, path: pathBase + "/version", admitted: true},
		{name: "openapi v2", method: http.MethodGet, path: "/openapi/v2", admitted: true},
		{name: "openapi v3", method: http.MethodGet, path: "/openapi/v3", admitted: true},
		{name: "write to public document", method: http.MethodPost, path: pathBase + "/version"},
		{name: "public prefix only", method: http.MethodGet, path: pathBase + "/version/extra"},
		{name: "trailing slash", method: http.MethodGet, path: pathBase + "/"},
		{name: "encoded public path", method: http.MethodGet, path: pathBase + "/%76ersion"},
	} {
		for _, mode := range []struct {
			mode        authz.Mode
			observeOnly bool
			enforced    bool
		}{
			{mode: authz.ModeOff},
			{mode: authz.ModeDryRun},
			{mode: authz.ModeEnforce, enforced: true},
			{mode: authz.ModeEnforce, observeOnly: true},
		} {
			t.Run(tt.name+"/"+string(mode.mode), func(t *testing.T) {
				t.Parallel()
				called := false
				handler := RequireVerifiedCaller(mode.mode, pathBase, CallerAdmissionOptions{ObserveOnly: mode.observeOnly})(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						called = true
						w.WriteHeader(http.StatusNoContent)
					}))
				request := httptest.NewRequest(tt.method, tt.path, nil)
				if tt.identity != nil {
					request = request.WithContext(tt.identity(request.Context()))
				}
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				if mode.enforced && !tt.admitted {
					require.False(t, called)
					require.Equal(t, http.StatusUnauthorized, response.Code)
					require.Contains(t, response.Body.String(), "InvalidAuthenticationInfo")
					return
				}
				require.True(t, called)
				require.Equal(t, http.StatusNoContent, response.Code)
			})
		}
	}
}

func TestRequireVerifiedCaller_NoPathBase(t *testing.T) {
	t.Parallel()
	handler := RequireVerifiedCaller(authz.ModeEnforce, "", CallerAdmissionOptions{})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for path, status := range map[string]int{
		"/version":    http.StatusNoContent,
		"/":           http.StatusUnauthorized,
		"/openapi/v2": http.StatusUnauthorized,
		"/planes":     http.StatusUnauthorized,
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, status, response.Code, path)
	}
}

func TestRequireVerifiedCaller_RedactsProtectedTargets(t *testing.T) {
	t.Parallel()
	handler := RequireVerifiedCaller(authz.ModeEnforce, "", CallerAdmissionOptions{})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/providers/Radius.Core/roleAssignments/private-id", nil))
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.NotContains(t, response.Body.String(), "private-id")
	require.Contains(t, response.Body.String(), redactedTarget)
}

func TestRequireVerifiedCaller_RuleNamesObserveOnly(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		mode        authz.Mode
		observeOnly bool
		rule        string
	}{
		{mode: authz.ModeDryRun, rule: RuleVerifiedCaller},
		{mode: authz.ModeDryRun, observeOnly: true, rule: RuleVerifiedCallerObserveOnly},
		{mode: authz.ModeEnforce, observeOnly: true, rule: RuleVerifiedCallerObserveOnly},
	} {
		t.Run(fmt.Sprintf("%s observeOnly=%t", tt.mode, tt.observeOnly), func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zap.InfoLevel)
			handler := RequireVerifiedCaller(tt.mode, "", CallerAdmissionOptions{ObserveOnly: tt.observeOnly})(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
			request := httptest.NewRequest(http.MethodPut, "/planes/radius/local", nil)
			request = request.WithContext(logr.NewContext(request.Context(), zapr.NewLogger(zap.New(core))))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			require.Equal(t, http.StatusNoContent, response.Code)
			entries := logs.FilterField(zap.Bool(authz.LogFieldWouldDeny, true)).All()
			require.Len(t, entries, 1)
			require.Equal(t, tt.rule, entries[0].ContextMap()[authz.LogFieldRule])
		})
	}
}

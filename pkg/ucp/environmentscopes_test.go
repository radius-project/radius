// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
)

func TestEnvironmentScopes(t *testing.T) {
	const (
		legacy  = "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/environments/env"
		current = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/environments/env"
	)
	type served struct {
		status int
		body   string
	}
	newReader := func(t *testing.T, responses map[string]served, downstreamErr error) (*environmentScopes, *[]string) {
		var seen []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = append(seen, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
			resp, ok := responses[strings.ToLower(r.URL.Path)]
			if !ok {
				resp = served{status: http.StatusNotFound, body: `{"error":{"code":"NotFound"}}`}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.status)
			_, _ = w.Write([]byte(resp.body))
		}))
		t.Cleanup(server.Close)
		base := must(url.Parse(server.URL))
		return &environmentScopes{
			client: server.Client(),
			downstream: func(context.Context, resources.ID, string) (*url.URL, error) {
				return base, downstreamErr
			},
		}, &seen
	}

	for name, tc := range map[string]struct {
		id            string
		response      served
		downstreamErr error
		want          execution.CloudScope
		request       string // the request sent, when the read succeeds
		err           error  // the error, when the read fails; nil for any error but ErrEnvironmentNotFound
	}{
		"applications core": {id: legacy, response: served{http.StatusOK,
			`{"properties":{"providers":{"aws":{"scope":"/planes/aws/aws/accounts/1/regions/r"},"azure":{"scope":"/subscriptions/s/resourceGroups/g"}}}}`},
			want:    execution.CloudScope{AWS: "/planes/aws/aws/accounts/1/regions/r", Azure: "/planes/azure/azure/subscriptions/s/resourcegroups/g"},
			request: "GET " + legacy + "?api-version=2023-10-01-preview"},
		"radius core": {id: current, response: served{http.StatusOK, `{"properties":{"providers":{"aws":{"accountId":"1","region":"r"}}}}`},
			want: execution.CloudScope{AWS: "/planes/aws/aws/accounts/1/regions/r"}, request: "GET " + current + "?api-version=2025-08-01-preview"},
		"not found":    {id: legacy, response: served{http.StatusNotFound, `{}`}, err: execution.ErrEnvironmentNotFound},
		"server error": {id: legacy, response: served{http.StatusInternalServerError, `{}`}},
		"not json":     {id: legacy, response: served{http.StatusOK, `not json`}},
		"other type":   {id: "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/applications/env"},
		"not an id":    {id: "env"},
		"no route":     {id: legacy, downstreamErr: errors.New("no route")},
	} {
		t.Run(name, func(t *testing.T) {
			r, seen := newReader(t, map[string]served{strings.ToLower(tc.id): tc.response}, tc.downstreamErr)
			scope, err := r.CloudScope(t.Context(), tc.id)
			switch {
			case tc.request != "":
				require.NoError(t, err)
				require.Equal(t, tc.want, scope)
				require.Equal(t, []string{tc.request}, *seen)
			case tc.err != nil:
				require.ErrorIs(t, err, tc.err)
			default:
				require.Error(t, err)
				require.NotErrorIs(t, err, execution.ErrEnvironmentNotFound, "only a missing environment declares no scope")
				if tc.response.status == 0 {
					require.Empty(t, *seen)
				}
			}
		})
	}
}

func TestApplicationEnvironment(t *testing.T) {
	const (
		legacy      = "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/applications/app"
		current     = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/applications/app"
		environment = "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/environments/env"
	)
	for name, tc := range map[string]struct {
		id            string
		status        int
		body          string
		downstreamErr error
		want          string
		request       string // the request sent, when the read succeeds
		err           error  // the error, when the read fails; nil for any error but ErrApplicationNotFound
	}{
		"applications core": {id: legacy, status: http.StatusOK, body: `{"properties":{"environment":"` + environment + `"}}`,
			want: environment, request: "GET " + legacy + "?api-version=2023-10-01-preview"},
		"radius core": {id: current, status: http.StatusOK, body: `{"properties":{"environment":"` + environment + `"}}`,
			want: environment, request: "GET " + current + "?api-version=2025-08-01-preview"},
		"agreeing case variants": {id: legacy, status: http.StatusOK,
			body: `{"properties":{"environment":"` + environment + `","Environment":"` + strings.ToUpper(environment) + `"}}`,
			want: environment, request: "GET " + legacy + "?api-version=2023-10-01-preview"},
		"conflicting case variants": {id: legacy, status: http.StatusOK,
			body: `{"properties":{"environment":"` + environment + `","Environment":"` + environment + `2"}}`},
		"no environment": {id: legacy, status: http.StatusOK, body: `{"properties":{}}`,
			request: "GET " + legacy + "?api-version=2023-10-01-preview"},
		"not found":            {id: legacy, status: http.StatusNotFound, body: `{}`, err: execution.ErrApplicationNotFound},
		"missing route target": {id: legacy, downstreamErr: errResourceNotFound, err: execution.ErrApplicationNotFound},
		"server error":         {id: legacy, status: http.StatusInternalServerError, body: `{}`},
		"not json":             {id: legacy, status: http.StatusOK, body: `not json`},
		"other type":           {id: environment},
		"not an id":            {id: "app"},
		"no route":             {id: legacy, downstreamErr: errors.New("no route")},
	} {
		t.Run(name, func(t *testing.T) {
			var seen []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = append(seen, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			r := &environmentScopes{
				client: server.Client(),
				downstream: func(context.Context, resources.ID, string) (*url.URL, error) {
					return must(url.Parse(server.URL)), tc.downstreamErr
				},
			}
			got, err := r.ApplicationEnvironment(t.Context(), tc.id)
			switch {
			case tc.request != "":
				require.NoError(t, err)
				require.True(t, strings.EqualFold(tc.want, got), "agreeing variants may return either spelling: %s", got)
				require.Equal(t, []string{tc.request}, seen)
			case tc.err != nil:
				require.ErrorIs(t, err, tc.err)
			default:
				require.Error(t, err)
				require.NotErrorIs(t, err, execution.ErrApplicationNotFound, "only a missing application has no record")
				if tc.status == 0 {
					require.Empty(t, seen)
				}
			}
		})
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestRecipeRegistration(t *testing.T) {
	const (
		legacy  = "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/environments/env"
		current = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/environments/env"
		packA   = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/recipePacks/a"
		packB   = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/recipePacks/b"
		redis   = "Applications.Datastores/redisCaches"
	)
	legacyEnv := `{"properties":{"recipes":{"applications.datastores/rediscaches":{"default":{"templateKind":"bicep","templatePath":"reg/redis:1"}}}}}`
	currentEnv := `{"properties":{"recipePacks":["` + packA + `","` + packB + `"]}}`
	packWithout := `{"properties":{"recipes":{"Radius.Data/mySqlDatabases":{"kind":"bicep","source":"reg/mysql:1"}}}}`
	packWith := `{"properties":{"recipes":{"Applications.Datastores/redisCaches":{"kind":"terraform","source":"git::redis"}}}}`

	for name, tc := range map[string]struct {
		env       string
		recipe    string
		responses map[string]string // path -> 200 body; others are 404
		want      execution.RecipeRegistration
		err       error // nil for any error but the ones the caller distinguishes
		wantErr   bool
	}{
		"applications core, case-insensitive type": {env: legacy, recipe: "default", responses: map[string]string{legacy: legacyEnv},
			want: execution.RecipeRegistration{Kind: "bicep", TemplatePath: "reg/redis:1"}},
		"applications core, other name": {env: legacy, recipe: "other", responses: map[string]string{legacy: legacyEnv}, err: execution.ErrRecipeNotRegistered},
		"applications core, other type": {env: legacy, recipe: "default", responses: map[string]string{legacy: `{"properties":{"recipes":{}}}`}, err: execution.ErrRecipeNotRegistered},
		"applications core, ambiguous type": {env: legacy, recipe: "default", responses: map[string]string{legacy: `{"properties":{"recipes":{"` + redis + `":{"default":{}},"applications.datastores/rediscaches":{"default":{}}}}}`},
			wantErr: true},
		"radius core, first pack with the type": {env: current, recipe: "default", responses: map[string]string{current: currentEnv, packA: packWithout, packB: packWith},
			want: execution.RecipeRegistration{Kind: "terraform", TemplatePath: "git::redis"}},
		"radius core, no pack has the type": {env: current, recipe: "default", responses: map[string]string{current: currentEnv, packA: packWithout, packB: packWithout}, err: execution.ErrRecipeNotRegistered},
		"radius core, unreadable pack":      {env: current, recipe: "default", responses: map[string]string{current: currentEnv, packB: packWith}, wantErr: true},
		"missing environment":               {env: legacy, recipe: "default", err: execution.ErrEnvironmentNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				for path, body := range tc.responses {
					if strings.EqualFold(path, r.URL.Path) {
						_, _ = w.Write([]byte(body))
						return
					}
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(server.Close)
			r := &environmentScopes{
				client: server.Client(),
				downstream: func(context.Context, resources.ID, string) (*url.URL, error) {
					return must(url.Parse(server.URL)), nil
				},
			}
			got, err := r.RecipeRegistration(t.Context(), tc.env, redis, tc.recipe)
			switch {
			case tc.err != nil:
				require.ErrorIs(t, err, tc.err)
			case tc.wantErr:
				require.Error(t, err)
				require.NotErrorIs(t, err, execution.ErrRecipeNotRegistered)
				require.NotErrorIs(t, err, execution.ErrEnvironmentNotFound)
			default:
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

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

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

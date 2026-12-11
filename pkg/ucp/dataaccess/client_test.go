// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

type clientTransport func(*http.Request) (*http.Response, error)

func (f clientTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// stubClient returns a radius-system client whose UCP answers each request with respond.
func stubClient(respond func(*http.Request) (int, string)) *Client {
	return &Client{baseURL: "http://ucp:9444", namespace: "radius-system", http: &http.Client{Transport: clientTransport(func(r *http.Request) (*http.Response, error) {
		status, body := respond(r)
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
}

func TestClientTypedRequestsAndErrors(t *testing.T) {
	status, body := 200, `{"id":"/target","etag":"one","data":{"ok":true}}`
	c := stubClient(func(r *http.Request) (int, string) {
		require.Equal(t, "POST", r.Method)
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.Equal(t, "/internal/dataaccess/v1/get", r.URL.Path)
		require.Empty(t, r.Header.Get("Authorization"))
		return status, body
	})
	obj, err := c.Get(t.Context(), Read{Target: "/target"})
	require.NoError(t, err)
	require.Equal(t, "one", obj.ETag)
	status, body = 409, `{"error":{"code":"Conflict","message":"Resource concurrency conflict"}}`
	_, err = c.Get(t.Context(), Read{Target: "/target"})
	require.ErrorIs(t, err, &database.ErrConcurrency{})
}

func TestClientRejectsUnicodeFoldedIdentity(t *testing.T) {
	respond := func(id string) *Client {
		return stubClient(func(*http.Request) (int, string) { return 200, `{"id":"` + id + `","etag":"one","data":{}}` })
	}
	_, err := respond("/TARGETS").Get(t.Context(), Read{Target: "/targets"})
	require.NoError(t, err)
	_, err = respond("/targetſ").Get(t.Context(), Read{Target: "/targets"})
	require.ErrorContains(t, err, "mismatched resource identity")
	_, err = respond("/targetſ").GetOwned(t.Context(), OwnedRead{Target: "/targets"})
	require.ErrorContains(t, err, "mismatched resource identity")
	_, err = respond("/targetſ").Save(t.Context(), Save{Object: Object{ID: "/targets"}, CreateOnly: true})
	require.ErrorContains(t, err, "invalid resource metadata")
}

// The origin and transport rules are covered by credentialbroker.NewOriginClient's tests.
func TestNewClientValidatesOrigin(t *testing.T) {
	_, err := NewClient("http://ucp/path", authz.Options{})
	require.ErrorContains(t, err, "data access client requires an absolute UCP internal origin")
}

func TestRemoteErrorUnwrapsToDownstreamErrorWithoutMessage(t *testing.T) {
	err := fmt.Errorf("save: %w", &RemoteError{Status: http.StatusForbidden, Details: v1.ErrorDetails{Code: v1.CodeOperationNotAssigned, Message: "token for /planes/secret-target"}})

	downstream, ok := errors.AsType[*v1.DownstreamError](err)
	require.True(t, ok)
	require.Equal(t, http.StatusForbidden, downstream.StatusCode)
	require.Equal(t, v1.CodeOperationNotAssigned, downstream.Code)
	require.NotContains(t, downstream.Error(), "secret-target")
	status, details := downstream.Public()
	require.Equal(t, http.StatusForbidden, status)
	require.NotContains(t, details.Message, "secret-target")
}

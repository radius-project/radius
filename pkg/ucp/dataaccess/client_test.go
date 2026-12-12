// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
)

type clientTransport func(*http.Request) (*http.Response, error)

func (f clientTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClientTypedRequestsAndErrors(t *testing.T) {
	c := &Client{baseURL: "http://ucp:9444", http: &http.Client{Transport: clientTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "POST", r.Method)
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.Equal(t, "/internal/dataaccess/v1/get", r.URL.Path)
		require.Empty(t, r.Header.Get("Authorization"))
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"id":"/target","etag":"one","data":{"ok":true}}`))}, nil
	})}}
	obj, err := c.Get(t.Context(), Read{Target: "/target"})
	require.NoError(t, err)
	require.Equal(t, "one", obj.ETag)
	c.http.Transport = clientTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 409, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"Conflict","message":"Resource concurrency conflict"}}`))}, nil
	})
	_, err = c.Get(t.Context(), Read{Target: "/target"})
	require.ErrorIs(t, err, &database.ErrConcurrency{})
}

func TestClientRequiresRealTokenTransportConfiguration(t *testing.T) {
	for _, base := range []string{"", "http://ucp/path", "http://user:pass@ucp", "http://ucp?token=x"} {
		_, err := NewClient(base, authz.Options{})
		require.Error(t, err)
	}
	dir := t.TempDir()
	options := authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: "radius-system", TokenDirectory: dir}
	_, err := NewClient("http://ucp:9444", options)
	require.Error(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "ucp"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ucp", "token"), []byte("actual-projected-token"), 0600))
	c, err := NewClient("http://ucp:9444", options)
	require.NoError(t, err)
	r, err := http.NewRequestWithContext(t.Context(), "POST", "http://unconfigured:9444"+Path+"/get", nil)
	require.NoError(t, err)
	_, err = c.http.Transport.RoundTrip(r)
	require.ErrorContains(t, err, "unconfigured destination")
	options.Mode = authz.ModeOff
	_, err = NewClient("http://ucp:9444", options)
	require.Error(t, err)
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

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package server

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNewReadHeaderTimeout(t *testing.T) {
	t.Parallel()
	server, err := New(t.Context(), Options{ServiceName: "test", Location: "local"})
	require.NoError(t, err)
	listener := httptest.NewUnstartedServer(nil)
	listener.Config = server
	listener.Start()
	t.Cleanup(listener.Close)

	response, err := listener.Client().Get(listener.URL + "/healthz")
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)

	conn, err := net.DialTimeout("tcp", listener.Listener.Addr().String(), 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(15*time.Second)))
	_, err = io.WriteString(conn, "GET /healthz HTTP/1.1\r\nHost: localhost\r\nX-Partial: ")
	require.NoError(t, err)
	var b [1]byte
	_, err = conn.Read(b[:])
	require.Error(t, err)
	require.False(t, os.IsTimeout(err), "the server must close before the client deadline")
}

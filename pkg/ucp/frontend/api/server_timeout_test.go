// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/ucp"
	"github.com/stretchr/testify/require"
)

func TestServiceReadHeaderTimeout(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []string{"aggregation", "internal"} {
		for _, request := range []string{"partial headers", "normal request", "slow body"} {
			t.Run(endpoint+"/"+request, func(t *testing.T) {
				t.Parallel()
				bodyStarted := make(chan struct{})
				service := NewService(identityTestOptions(t, &ucp.Config{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					close(bodyStarted)
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read request body: %v", err)
						return
					}
					if string(body) != "ab" {
						t.Errorf("unexpected request body: %q", body)
					}
					w.WriteHeader(http.StatusNoContent)
				})))
				server, err := service.Initialize(t.Context())
				require.NoError(t, err)
				if endpoint == "internal" {
					server = service.internalServer(server)
				}
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				done := make(chan error, 1)
				go func() { done <- server.Serve(listener) }()
				t.Cleanup(func() {
					require.NoError(t, server.Close())
					require.ErrorIs(t, <-done, http.ErrServerClosed)
				})

				conn, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })
				require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
				switch request {
				case "partial headers":
					start := time.Now()
					_, err = io.WriteString(conn, "GET /version HTTP/1.1\r\nHost: localhost\r\nX-Partial: ")
					require.NoError(t, err)
					var b [1]byte
					_, err = conn.Read(b[:])
					require.Error(t, err)
					require.False(t, os.IsTimeout(err), "the server must close before the client deadline")
					require.InDelta(t, 10*time.Second, time.Since(start), float64(3*time.Second))
				case "normal request":
					_, err = io.WriteString(conn, "GET /version HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
					require.NoError(t, err)
					response, err := http.ReadResponse(bufio.NewReader(conn), nil)
					require.NoError(t, err)
					defer response.Body.Close()
					require.Equal(t, http.StatusOK, response.StatusCode)
				case "slow body":
					_, err = io.WriteString(conn, "POST /planes/identity/local HTTP/1.1\r\nHost: localhost\r\nContent-Length: 2\r\nConnection: close\r\n\r\na")
					require.NoError(t, err)
					select {
					case <-bodyStarted:
					case <-time.After(5 * time.Second):
						t.Fatal("request body handler did not start")
					}
					time.Sleep(11 * time.Second)
					_, err = io.WriteString(conn, "b")
					require.NoError(t, err)
					response, err := http.ReadResponse(bufio.NewReader(conn), nil)
					require.NoError(t, err)
					defer response.Body.Close()
					require.Equal(t, http.StatusNoContent, response.StatusCode)
				}
			})
		}
	}
}

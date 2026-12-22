/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package resource_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_GetHealthEndpointOnLocalPort_HungServer(t *testing.T) {
	t.Parallel()

	// A server that accepts the request and never answers.
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	port := server.Listener.Addr().(*net.TCPAddr).Port

	result := make(chan error, 1)
	go func() {
		result <- getHealthEndpointOnLocalPort(t.Context(), t, 0, port, 100*time.Millisecond)
	}()

	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		require.Fail(t, "health check did not time out on a server that never answers")
	}
}

func Test_GetHealthEndpointOnLocalPort_RejectsNonSuccessStatus(t *testing.T) {
	t.Parallel()

	// Another process holding the port can answer HTTP without being magpie.
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	port := server.Listener.Addr().(*net.TCPAddr).Port

	err := getHealthEndpointOnLocalPort(t.Context(), t, 0, port, time.Second)
	require.ErrorContains(t, err, "404")
}

func Test_ExposeAndCheckHealth_RetriesTakenPort(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// takenPortAnswers is true when the process holding the taken port answers the health check.
		takenPortAnswers bool
	}{
		{name: "nothing answers on the taken port"},
		{name: "the process holding the port answers", takenPortAnswers: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ports := []int{1001, 1002}
			var tried []int
			getPort := func() (int, error) {
				port := ports[len(tried)]
				tried = append(tried, port)
				return port, nil
			}
			rad1001Exited := make(chan struct{})
			expose := func(ctx context.Context, port int) (string, error) {
				if port == 1001 {
					close(rad1001Exited)
					return "Error: failed to port-forward: unable to listen on any of the requested ports: [{1001 3000}]", context.DeadlineExceeded
				}
				<-ctx.Done()
				return "", context.Canceled
			}
			checkHealth := func(ctx context.Context, port int) error {
				if port == 1001 {
					if tc.takenPortAnswers {
						// Answer only after rad has exited, so its output shows the taken port.
						<-rad1001Exited
						return nil
					}
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				exposeAndCheckHealth(t.Context(), t, exposeAttempts, getPort, expose, checkHealth)
			}()

			select {
			case <-done:
			case <-time.After(10 * time.Second):
				require.Fail(t, "health check kept waiting after rad exited")
			}
			require.Equal(t, []int{1001, 1002}, tried)
		})
	}
}

func Test_ExposeAndCheckHealth_Fails(t *testing.T) {
	t.Parallel()

	const taken = "Error: failed to port-forward: unable to listen on any of the requested ports: [{1001 3000}]"
	for _, tc := range []struct {
		name string
		// output is what rad prints before it exits on its own.
		output  string
		tried   []int
		failure string
	}{
		{name: "the port is taken on every attempt", output: taken, tried: []int{1001, 1002, 1003}, failure: "port 1003 was taken on every attempt"},
		{name: "rad fails for another reason", output: "Error: the application app was not found", tried: []int{1001}, failure: "health check failed on port 1001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var tried []int
			getPort := func() (int, error) {
				port := 1001 + len(tried)
				tried = append(tried, port)
				return port, nil
			}
			expose := func(ctx context.Context, port int) (string, error) {
				return tc.output, errors.New("exit status 1")
			}
			checkHealth := func(ctx context.Context, port int) error {
				<-ctx.Done()
				return ctx.Err()
			}

			recorder := &failureRecorder{}
			done := make(chan struct{})
			go func() {
				defer close(done)
				exposeAndCheckHealth(t.Context(), recorder, 3, getPort, expose, checkHealth)
			}()

			select {
			case <-done:
			case <-time.After(10 * time.Second):
				require.Fail(t, "exposeAndCheckHealth kept retrying")
			}
			require.Equal(t, tc.tried, tried)
			require.Len(t, recorder.failures, 1)
			require.Contains(t, recorder.failures[0], tc.failure)
			require.Contains(t, recorder.failures[0], tc.output)
		})
	}
}

// failureRecorder records failures, and stops the goroutine that fails, as testing.T does.
type failureRecorder struct {
	failures []string
}

func (r *failureRecorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *failureRecorder) FailNow() {
	runtime.Goexit()
}

func (r *failureRecorder) Logf(format string, args ...any) {}

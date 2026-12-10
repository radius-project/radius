/*
Copyright 2023 The Radius Authors.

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

package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// proxyTrailerToDownstream sends a chunked request that announces a trailer and sets its value
// after the body, which is the only way a client can send one, and returns the value the
// downstream server saw. prepare stands in for a caller that prepares the request before the
// proxy handles it.
func proxyTrailerToDownstream(t *testing.T, transport http.RoundTripper, prepare func(*http.Request) *http.Request) string {
	t.Helper()

	got := make(chan string, 1)
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The trailer is only populated once the body has been fully read.
		_, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		got <- r.Trailer.Get("X-Safe")
		w.WriteHeader(http.StatusCreated)
	}))
	defer downstream.Close()

	downstreamURL, err := url.Parse(downstream.URL)
	require.NoError(t, err)

	var handler http.Handler = NewARMProxy(ReverseProxyOptions{RoundTripper: transport}, downstreamURL, nil)
	if prepare != nil {
		proxy := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, prepare(r))
		})
	}

	frontend := httptest.NewServer(handler)
	defer frontend.Close()

	pipeReader, pipeWriter := io.Pipe()
	request, err := http.NewRequest(http.MethodPut, frontend.URL+"/planes/azure/test/providers/Test.Namespace/tests/test", pipeReader)
	require.NoError(t, err)
	request.Trailer = http.Header{"X-Safe": nil}

	go func() {
		_, _ = pipeWriter.Write([]byte("body"))
		request.Trailer.Set("X-Safe", "v1")
		_ = pipeWriter.Close()
	}()

	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusCreated, response.StatusCode)

	return <-got
}

// Test_ARMProxy_ForwardsRequestTrailers verifies that a trailer the client sends after the request
// body reaches the downstream plane, through each request-cloning boundary the proxy sits behind
// in production.
//
// A trailer's values only exist once the body reaches EOF, and Request.Clone deep-copies Trailer,
// so every clone taken before then carries the announced key with an empty value. Each case below
// is a boundary where that happens.
func Test_ARMProxy_ForwardsRequestTrailers(t *testing.T) {
	t.Run("plain transport", func(t *testing.T) {
		// httputil.ReverseProxy clones the inbound request before its body has been read. The
		// alias rewrite installs is enough on its own when nothing clones again.
		require.Equal(t, "v1", proxyTrailerToDownstream(t, http.DefaultTransport, nil))
	})

	t.Run("otelhttp transport", func(t *testing.T) {
		// otelhttp.NewTransport clones the outbound request inside RoundTrip, which copies the
		// trailer map back to empty values and undoes the alias. RestoreTrailers, installed
		// below it as the UCP transports do, puts the live map on the request that is sent.
		transport := otelhttp.NewTransport(RestoreTrailers(http.DefaultTransport))
		require.Equal(t, "v1", proxyTrailerToDownstream(t, transport, nil))
	})

	t.Run("inbound request cloned before the proxy", func(t *testing.T) {
		// ProxyController.PrepareProxyRequest clones the inbound request before the proxy sees
		// it, so the request reaching rewrite already holds a dead copy of the map. The caller
		// has to point the clone back at the live map and carry it on the context, which is what
		// PrepareProxyRequest does; this stands in for it.
		prepare := func(r *http.Request) *http.Request {
			clone := r.Clone(WithLiveTrailer(r.Context(), r.Trailer))
			clone.Trailer = r.Trailer
			return clone
		}
		require.Equal(t, "v1", proxyTrailerToDownstream(t, http.DefaultTransport, prepare))
	})

	t.Run("inbound clone and otelhttp together", func(t *testing.T) {
		// Both boundaries at once, which is the real UCP radius proxy path.
		prepare := func(r *http.Request) *http.Request {
			clone := r.Clone(WithLiveTrailer(r.Context(), r.Trailer))
			clone.Trailer = r.Trailer
			return clone
		}
		transport := otelhttp.NewTransport(RestoreTrailers(http.DefaultTransport))
		require.Equal(t, "v1", proxyTrailerToDownstream(t, transport, prepare))
	})
}

// Test_RestoreTrailers_LeavesOtherRequestsAlone checks the RoundTripper is inert for requests that
// announce no trailer or carry no live map, and that it does not mutate the request it is given.
func Test_RestoreTrailers_LeavesOtherRequestsAlone(t *testing.T) {
	live := http.Header{"X-Safe": []string{"v1"}}

	t.Run("no trailer announced", func(t *testing.T) {
		var seen *http.Request
		rt := RestoreTrailers(&transportFunc{Func: func(r *http.Request) (*http.Response, error) {
			seen = r
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
		}})

		request := httptest.NewRequest(http.MethodGet, "http://localhost", nil)
		request = request.WithContext(WithLiveTrailer(t.Context(), live))
		_, err := rt.RoundTrip(request)
		require.NoError(t, err)
		require.Nil(t, seen.Trailer)
	})

	t.Run("no live trailer on the context", func(t *testing.T) {
		var seen *http.Request
		rt := RestoreTrailers(&transportFunc{Func: func(r *http.Request) (*http.Response, error) {
			seen = r
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
		}})

		request := httptest.NewRequest(http.MethodGet, "http://localhost", nil)
		request.Trailer = http.Header{"X-Safe": nil}
		request = request.WithContext(t.Context())
		_, err := rt.RoundTrip(request)
		require.NoError(t, err)
		require.Equal(t, http.Header{"X-Safe": nil}, seen.Trailer)
	})

	t.Run("does not modify the request it is given", func(t *testing.T) {
		var seen *http.Request
		rt := RestoreTrailers(&transportFunc{Func: func(r *http.Request) (*http.Response, error) {
			seen = r
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
		}})

		request := httptest.NewRequest(http.MethodGet, "http://localhost", nil)
		request.Trailer = http.Header{"X-Safe": nil}
		request = request.WithContext(WithLiveTrailer(t.Context(), live))
		_, err := rt.RoundTrip(request)
		require.NoError(t, err)

		require.Equal(t, live, seen.Trailer, "the request sent carries the live map")
		require.Equal(t, http.Header{"X-Safe": nil}, request.Trailer, "the caller's request is untouched")
	})
}

// Test_WithLiveTrailer_IgnoresEmpty checks an empty trailer map puts nothing on the context, so
// RestoreTrailers stays inert rather than installing a map with no keys.
func Test_WithLiveTrailer_IgnoresEmpty(t *testing.T) {
	require.Nil(t, LiveTrailer(WithLiveTrailer(t.Context(), nil)))
	require.Nil(t, LiveTrailer(WithLiveTrailer(t.Context(), http.Header{})))
	require.NotNil(t, LiveTrailer(WithLiveTrailer(t.Context(), http.Header{"X-Safe": nil})))
}

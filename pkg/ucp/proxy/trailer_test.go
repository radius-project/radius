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
)

// Test_ARMProxy_ForwardsRequestTrailers verifies that a trailer the client sends
// after the request body reaches the downstream plane. httputil.ReverseProxy
// clones the inbound request before the body has been read, and trailer values
// only exist once the body hits EOF, so without re-aliasing the trailer map the
// outbound request carries the announced key with an empty value.
func Test_ARMProxy_ForwardsRequestTrailers(t *testing.T) {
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

	frontend := httptest.NewServer(NewARMProxy(ReverseProxyOptions{RoundTripper: http.DefaultTransport}, downstreamURL, nil))
	defer frontend.Close()

	// A chunked request that announces X-Safe up front and sets it after the body,
	// which is the only way a client can send a trailer.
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

	require.Equal(t, "v1", <-got, "request trailer should reach the downstream plane")
}

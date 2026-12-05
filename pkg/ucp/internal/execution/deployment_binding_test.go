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

package execution

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/proxy"
)

// A deployment engine registered with a path base receives the deployment
// under that base. The envelope binds the path the engine resolves after
// removing its base, so the request is still sent with its envelope.
func TestDeploymentApprovalThroughPathBase(t *testing.T) {
	for _, downstream := range []string{"http://bicep-de", "http://bicep-de/engine"} {
		t.Run(downstream, func(t *testing.T) {
			_, r := deploymentRuntime(t)
			next, transport := deploymentTransport(t)
			out, response := bindProxy(r, deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, deploymentBody))
			require.Nil(t, response)
			op := routedOp(out)
			require.NotNil(t, op)

			base, err := url.Parse(downstream)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			proxy.NewARMProxy(proxy.ReverseProxyOptions{RoundTripper: transport}, base, nil).ServeHTTP(w, out)
			require.Equal(t, http.StatusOK, w.Code)
			require.NotNil(t, next.req)
			require.Equal(t, base.Path+deploymentTarget, next.req.URL.EscapedPath())
			var env model.Envelope
			require.NoError(t, json.Unmarshal(mustDecodeHeader(t, next.req.Header.Get(model.EnvelopeHeader)), &env))
			require.Equal(t, op.Envelope(), env)
			in, err := model.InputFromRequest(next.req, base.Path, model.MaxRoutedBodyBytes)
			require.NoError(t, err)
			hash, err := in.Hash()
			require.NoError(t, err)
			require.Equal(t, op.Approval.InputHash, hash, "the engine re-derives the bound hash after removing its base")
		})
	}
}

// A callback is bound with its path too, so a provider registered with a path
// base receives the callback with its envelope.
func TestCallbackApprovalThroughPathBase(t *testing.T) {
	for _, downstream := range []string{"http://applications-rp", "http://applications-rp/provider"} {
		t.Run(downstream, func(t *testing.T) {
			_, r := enforcedRuntime(t)
			record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
			anchor := rootAnchor(t, r.options.Store, record.ID)
			next, transport := deploymentTransport(t)
			out, response := bindProxy(r, callbackRequest(t, componentContext(t.Context(), "bicep-de"), anchor, `{"properties":{}}`))
			require.Nil(t, response)
			op := routedOp(out)
			require.NotNil(t, op)

			base, err := url.Parse(downstream)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			proxy.NewARMProxy(proxy.ReverseProxyOptions{RoundTripper: transport}, base, nil).ServeHTTP(w, out)
			require.Equal(t, http.StatusOK, w.Code)
			require.NotNil(t, next.req)
			require.Equal(t, base.Path+authorityTarget, next.req.URL.EscapedPath())
			var env model.Envelope
			require.NoError(t, json.Unmarshal(mustDecodeHeader(t, next.req.Header.Get(model.EnvelopeHeader)), &env))
			require.Equal(t, op.Envelope(), env)
		})
	}
}

// Only a path base in front of the bound path is removed; any other change to
// the path is not the approved work.
func TestEnvelopeTransportRejectsChangedBoundPath(t *testing.T) {
	_, r := deploymentRuntime(t)
	for _, path := range []string{"/engine/" + deploymentTarget, "engine" + deploymentTarget, deploymentTarget + "/x", "/engine" + strings.Replace(deploymentTarget, "/app", "/other", 1)} {
		t.Run(path, func(t *testing.T) {
			next, transport := deploymentTransport(t)
			out, response := bindProxy(r, deploymentRequest(requestHeaderContext(t, t.Context(), "alice"), deploymentTarget, deploymentBody))
			require.Nil(t, response)
			out.URL.Path, out.URL.RawPath = path, ""
			_, err := transport.RoundTrip(out)
			require.ErrorIs(t, err, ErrEnvelopeBindingMismatch)
			require.Nil(t, next.req)
		})
	}
}

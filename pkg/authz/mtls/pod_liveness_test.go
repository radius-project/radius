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

package mtls

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/token"
)

// livePods reports one pod, ucp-0, while alive is set.
type livePods struct {
	alive atomic.Bool
}

func (p *livePods) Pod(_ context.Context, _, name, _ string) (token.PodState, bool, error) {
	if name != "ucp-0" || !p.alive.Load() {
		return token.PodState{}, false, nil
	}
	return token.PodState{UID: testReportPodUID}, true, nil
}

// TestTokenMiddleware_RejectsTokenAfterPodDeleted checks that an ordinary component route,
// not only the loaded-trust report, stops accepting a token once its pod is gone.
func TestTokenMiddleware_RejectsTokenAfterPodDeleted(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		mode       authz.Mode
		deadStatus int
	}{
		{mode: authz.ModeEnforce, deadStatus: http.StatusUnauthorized},
		// dryRun logs the would-deny and still serves the request.
		{mode: authz.ModeDryRun, deadStatus: http.StatusOK},
	} {
		t.Run(string(tt.mode), func(t *testing.T) {
			t.Parallel()
			pods := &livePods{}
			pods.alive.Store(true)
			verifier, err := newTokenVerifier(authz.Options{Namespace: testNamespace}, Receiver{Name: "applications-rp", KeySource: &staticKeys{}, Pods: pods}, nil, nil)
			require.NoError(t, err)
			require.NoError(t, verifier.Refresh(t.Context()))

			var identified atomic.Bool
			handler := TokenMiddleware(verifier, tt.mode, []string{"ucp"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, ok := authz.IdentityFromContext(r.Context())
				identified.Store(ok)
			}))
			send := func() int {
				r := httptest.NewRequest(http.MethodGet, "/apis/api.ucp.dev/v1alpha3/planes", nil)
				r.Header.Set("Authorization", "Bearer "+mintPodBoundToken(t, "ucp", "applications-rp"))
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w.Code
			}

			require.Equal(t, http.StatusOK, send())
			require.True(t, identified.Load())

			pods.alive.Store(false)
			identified.Store(false)
			require.Equal(t, tt.deadStatus, send())
			require.False(t, identified.Load())
		})
	}
}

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

package gcp

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
)

func TestEnforceGuard(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	for mode, want := range map[authz.Mode]int{authz.ModeOff: http.StatusTeapot, authz.ModeDryRun: http.StatusTeapot, authz.ModeEnforce: http.StatusForbidden} {
		w := httptest.NewRecorder()
		enforceGuard(mode)(next).ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/planes/gcp/gcp/projects/p/locations/l/providers/GCP.PubSub/Topic/t", nil))
		require.Equal(t, want, w.Code, mode)
		if want == http.StatusForbidden {
			require.Contains(t, w.Body.String(), "credential broker has no GCP issuer")
		}
	}
}

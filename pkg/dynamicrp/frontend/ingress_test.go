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

package frontend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
)

const (
	widgetID  = "/planes/radius/local/resourceGroups/g/providers/Contoso.Example/widgets/w"
	widgetURL = widgetID + "?api-version=2025-01-01"
	// A syntactically valid envelope that UCP never issued.
	forgedEnvelope = "v=1;recordId=r;operationId=o"
)

// ingressFixture is a dynamic-rp frontend whose data-access client points at a UCP endpoint that
// records every call and refuses them all. The shared database is held so the test can prove it
// is never written.
type ingressFixture struct {
	handler http.Handler
	db      database.Client
	ucp     *atomic.Int32
}

func newIngressFixture(t *testing.T, mode authz.Mode) *ingressFixture {
	t.Helper()
	f := &ingressFixture{db: inmemory.NewClient(), ucp: &atomic.Int32{}}
	options := testOptions(t)
	options.DatabaseProvider = databaseprovider.FromClient(f.db)
	if mode == authz.ModeEnforce {
		ucp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.ucp.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(ucp.Close)
		tokens := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(tokens, "ucp"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(tokens, "ucp", mtls.TokenFile), []byte("token"), 0o600))
		client, err := dataaccess.NewClient(ucp.URL, authz.Options{
			Mode: mode, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokens, Namespace: "radius-system",
		})
		require.NoError(t, err)
		options.DataAccessClient = client
		options.DataAccess = &dataaccess.Resolver{Mode: mode, Client: client}
	}
	server, err := NewService(options).initialize(t.Context())
	require.NoError(t, err)
	f.handler = server.Handler
	return f
}

func (f *ingressFixture) serve(t *testing.T, caller, method, envelope string) *httptest.ResponseRecorder {
	t.Helper()
	body := ""
	if method == http.MethodPut {
		body = `{"properties":{}}`
	}
	r := httptest.NewRequest(method, widgetURL, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if envelope != "" {
		r.Header.Set(model.EnvelopeHeader, envelope)
	}
	r = r.WithContext(authz.WithIdentity(r.Context(), authz.Identity{Component: caller, Namespace: "radius-system"}))
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func responseCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var response v1.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response), w.Body.String())
	require.NotNil(t, response.Error, w.Body.String())
	return response.Error.Code
}

func TestFrontendAdmitsWritesOnlyThroughUCPInEnforceMode(t *testing.T) {
	for _, tt := range []struct{ name, caller, envelope, code string }{
		// Only the ingress verifies the caller; a controller would report OperationNotAssigned.
		{name: "from a component other than UCP", caller: "applications-rp", envelope: forgedEnvelope, code: v1.CodeAuthorizationFailed},
		{name: "routed by UCP without an envelope", caller: "ucp", code: v1.CodeOperationNotAssigned},
	} {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			t.Run(method+" "+tt.name, func(t *testing.T) {
				f := newIngressFixture(t, authz.ModeEnforce)
				w := f.serve(t, tt.caller, method, tt.envelope)
				require.Equal(t, authz.StatusForCode(tt.code), w.Code, w.Body.String())
				require.Equal(t, tt.code, responseCode(t, w))
				require.Zero(t, f.ucp.Load(), "a denied write never claims")
				_, err := f.db.Get(t.Context(), widgetID)
				require.ErrorIs(t, err, &database.ErrNotFound{ID: widgetID})
			})
		}
	}

	t.Run("reads pass through to the controller", func(t *testing.T) {
		f := newIngressFixture(t, authz.ModeEnforce)
		w := f.serve(t, "ucp", http.MethodGet, "")
		require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		require.Equal(t, v1.CodeNotFound, responseCode(t, w))
	})
}

// DryRun issues no execution records, so like off it installs no ingress: a write UCP routes
// without an envelope is admitted and served from the direct store, not UCP data access.
func TestFrontendHasNoIngressInOffOrDryRunMode(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			f := newIngressFixture(t, mode)
			w := f.serve(t, "ucp", http.MethodDelete, "")
			require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
			require.Zero(t, f.ucp.Load(), "no write goes through UCP data access")

			w = f.serve(t, "applications-rp", http.MethodPut, forgedEnvelope)
			require.NotEqual(t, http.StatusForbidden, w.Code, w.Body.String())
			require.NotEqual(t, http.StatusUnauthorized, w.Code, w.Body.String())
		})
	}
}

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

package authzcheck

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/authz"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
)

func TestAuthenticator(t *testing.T) {
	t.Parallel()

	const resourcePath = "/apis/api.ucp.dev/v1alpha3/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/c"
	alice := &authorization.Identity{
		Principal: api.Principal{Subject: new("alice")},
		Groups:    []api.Principal{{Subject: new("devs")}, {}},
	}

	cases := []struct {
		name       string
		mode       authz.Mode
		user       *authorization.Identity
		component  string
		path       string
		wantStatus int
		wantCaller Caller
	}{
		{name: "verified proxy user", mode: authz.ModeEnforce, user: alice, wantStatus: 200, wantCaller: Caller{Kind: CallerUser, Name: "alice", Groups: []string{"devs"}, VerifiedProxy: true}},
		{name: "verified token component", mode: authz.ModeEnforce, component: "dynamic-rp", wantStatus: 200, wantCaller: Caller{Kind: CallerComponent, Name: "dynamic-rp"}},
		{name: "verified engine token", mode: authz.ModeEnforce, component: ComponentDeploymentEngine, wantStatus: 200, wantCaller: Caller{Kind: CallerComponent, Name: ComponentDeploymentEngine}},
		{name: "unauthenticated resource", mode: authz.ModeEnforce, wantStatus: 401},
		{name: "unauthenticated resource dryRun", mode: authz.ModeDryRun, wantStatus: 200, wantCaller: Caller{Kind: CallerAnonymous}},
		{name: "anonymous discovery", mode: authz.ModeEnforce, path: "/apis/api.ucp.dev/v1alpha3", wantStatus: 200, wantCaller: Caller{Kind: CallerAnonymous}},
		{name: "off", mode: authz.ModeOff, wantStatus: 200},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got Caller
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, _ = CallerFromContext(r.Context())
				w.WriteHeader(200)
			})
			a := &Authenticator{Mode: tc.mode, UserIdentity: func(context.Context) (authorization.Identity, bool) {
				if tc.user == nil {
					return authorization.Identity{}, false
				}
				return *tc.user, true
			}}

			path := tc.path
			if path == "" {
				path = resourcePath
			}
			req := httptest.NewRequest(http.MethodPut, path, nil)
			// Unverified X-Remote-* headers never name a caller.
			req.Header.Set("X-Remote-User", "admin")
			if tc.component != "" {
				req = req.WithContext(authz.WithIdentity(req.Context(), authz.Identity{Component: tc.component, Namespace: "radius-system"}))
			}

			w := httptest.NewRecorder()
			a.Middleware(next).ServeHTTP(w, req)
			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			if tc.wantStatus == 200 && tc.mode != authz.ModeOff {
				require.Equal(t, tc.wantCaller, got)
			}
		})
	}
}

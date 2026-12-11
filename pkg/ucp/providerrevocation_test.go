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

package ucp

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/radius-project/radius/pkg/ucp/providerrevocation"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

const revocationKubernetes = `
providerRevocation:
  kubernetes:
    storeNamespace: radius-system
    serviceAccounts:
      - namespace: radius-system
        name: applications-rp
      - namespace: radius-system
        name: dynamic-rp
`

const revocationPostgreSQL = "\n  postgresql: {roles: [applications_rp, dynamic_rp]}\n"

const revocationUCPPostgreSQL = `
databaseProvider:
  provider: postgresql
  postgresql:
    url: postgresql://ucp:${UCP_REVOCATION_TEST_PASSWORD}@database:5432/ucp
`

const revocationUCPAPIServer = `
databaseProvider:
  provider: apiserver
  apiserver:
    context: ""
    namespace: radius-system
`

func loadRevocationConfig(t *testing.T, mode string, parts ...string) *Config {
	t.Helper()
	config, err := LoadConfig([]byte("authorization:\n  mode: " + mode + "\n" + strings.Join(parts, "")))
	require.NoError(t, err)
	return config
}

func TestValidateProviderRevocation(t *testing.T) {
	for name, test := range map[string]struct {
		mode  string
		parts []string
		error string
	}{
		"off without revocation":            {mode: "off", parts: []string{revocationUCPPostgreSQL}},
		"off with revocation":               {mode: "off", parts: []string{revocationUCPAPIServer, revocationKubernetes}, error: "off mode"},
		"enforce on the API server":         {mode: "enforce", parts: []string{revocationUCPAPIServer, revocationKubernetes}},
		"dryRun without revocation":         {mode: "dryRun", parts: []string{revocationUCPPostgreSQL}},
		"dryRun with revocation":            {mode: "dryRun", parts: []string{revocationUCPPostgreSQL, revocationKubernetes, revocationPostgreSQL}, error: "dryRun mode"},
		"enforce on PostgreSQL":             {mode: "enforce", parts: []string{revocationUCPPostgreSQL, revocationKubernetes, revocationPostgreSQL}},
		"enforce without revocation":        {mode: "enforce", parts: []string{revocationUCPAPIServer}, error: "providerRevocation.kubernetes is required"},
		"PostgreSQL without its check":      {mode: "enforce", parts: []string{revocationUCPPostgreSQL, revocationKubernetes}, error: "providerRevocation.postgresql is required"},
		"PostgreSQL check with no database": {mode: "enforce", parts: []string{revocationUCPAPIServer, revocationKubernetes, revocationPostgreSQL}, error: "PostgreSQL"},
		"no service accounts": {mode: "enforce", parts: []string{revocationUCPAPIServer,
			"\nproviderRevocation: {kubernetes: {storeNamespace: radius-system}}\n"}, error: "serviceAccounts"},
		"incomplete service account": {mode: "enforce", parts: []string{revocationUCPAPIServer,
			"\nproviderRevocation: {kubernetes: {storeNamespace: radius-system, serviceAccounts: [{name: applications-rp}]}}\n"}, error: "serviceAccounts[0]"},
		"no roles": {mode: "enforce", parts: []string{revocationUCPPostgreSQL, revocationKubernetes,
			"\n  postgresql: {roles: []}\n"}, error: "roles"},
		"UCP role": {mode: "enforce", parts: []string{revocationUCPPostgreSQL, revocationKubernetes,
			"\n  postgresql: {roles: [applications_rp, ucp]}\n"}, error: "UCP's own role"},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateProviderRevocation(loadRevocationConfig(t, test.mode, test.parts...))
			if test.error == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.error)
		})
	}
}

// revocationQuerier answers the PostgreSQL check with the roles that can still log in.
type revocationQuerier struct{ login []string }

func (q revocationQuerier) QueryRow(context.Context, string, ...any) pgx.Row { return q }

func (q revocationQuerier) Scan(dest ...any) error {
	*dest[0].(*[]string), *dest[1].(*[]string) = q.login, nil
	return nil
}

func deniedReviews(t *testing.T, allowed bool) *fake.Clientset {
	t.Helper()
	client := fake.NewClientset()
	client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		review.Status.Allowed = allowed
		return true, review, nil
	})
	return client
}

func TestNewProviderRevocationGate(t *testing.T) {
	config := loadRevocationConfig(t, "enforce", revocationUCPPostgreSQL, revocationKubernetes, revocationPostgreSQL)
	reviews := deniedReviews(t, false).AuthorizationV1().SubjectAccessReviews()
	verify := func(config *Config, allowed bool, db providerrevocation.RowQuerier) error {
		t.Helper()
		gate, err := NewProviderRevocationGate(config, deniedReviews(t, allowed).AuthorizationV1().SubjectAccessReviews(), db)
		require.NoError(t, err)
		return gate.Verify(t.Context())
	}

	require.NoError(t, verify(config, false, revocationQuerier{}))
	// Both backends gate activation: either one still admitting a provider blocks it.
	require.ErrorIs(t, verify(config, false, revocationQuerier{login: []string{"dynamic_rp"}}), providerrevocation.ErrNotRevoked)
	require.ErrorIs(t, verify(config, true, revocationQuerier{}), providerrevocation.ErrNotRevoked)
	require.NoError(t, verify(loadRevocationConfig(t, "enforce", revocationUCPAPIServer, revocationKubernetes), false, nil),
		"an API-server-only installation needs no PostgreSQL check")

	_, err := NewProviderRevocationGate(config, nil, revocationQuerier{})
	require.Error(t, err)
	_, err = NewProviderRevocationGate(config, reviews, nil)
	require.Error(t, err)
	_, err = NewProviderRevocationGate(loadRevocationConfig(t, "off"), reviews, revocationQuerier{})
	require.Error(t, err, "off mode has no enforce epoch to gate")
	_, err = NewProviderRevocationGate(loadRevocationConfig(t, "dryRun"), reviews, revocationQuerier{})
	require.Error(t, err, "dryRun mode has no enforce epoch to gate")
}

func TestOpenProviderRevocationGate(t *testing.T) {
	config := loadRevocationConfig(t, "enforce", revocationUCPPostgreSQL, revocationKubernetes, revocationPostgreSQL)
	restConfig := &rest.Config{Host: "https://127.0.0.1:1"}

	_, err := OpenProviderRevocationGate(t.Context(), config, restConfig)
	require.ErrorContains(t, err, "UCP_REVOCATION_TEST_PASSWORD")

	t.Setenv("UCP_REVOCATION_TEST_PASSWORD", "secret")
	gate, err := OpenProviderRevocationGate(t.Context(), config, restConfig)
	require.NoError(t, err)
	require.NotNil(t, gate)

	_, err = OpenProviderRevocationGate(t.Context(), config, nil)
	require.Error(t, err)
}

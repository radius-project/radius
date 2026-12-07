// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
)

const testIssuer = "kubernetes:cluster-id"

// requestHeaderContext returns the context UCP's real request-header
// middleware produces for a request from a trusted aggregation proxy.
func requestHeaderContext(t *testing.T, ctx context.Context, user string, groups ...string) context.Context {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "request-header-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0600))

	proxyKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	proxyDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "front-proxy-client"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca, &proxyKey.PublicKey, caKey)
	require.NoError(t, err)
	proxy, err := x509.ParseCertificate(proxyDER)
	require.NoError(t, err)

	authenticator, err := authorization.NewRequestHeaderAuthenticator(&authorization.RequestHeaderOptions{
		CAFile: file, AllowedNames: []string{"front-proxy-client"}, KubernetesIssuer: testIssuer,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{proxy}}
	req.Header.Set("X-Remote-User", user)
	for _, group := range groups {
		req.Header.Add("X-Remote-Group", group)
	}
	var out context.Context
	authenticator.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		out = r.Context()
	})).ServeHTTP(httptest.NewRecorder(), req)
	require.NotNil(t, out, "request-header authentication rejected the test request")
	return out
}

func principal(typ api.PrincipalType, issuer, subject string) api.Principal {
	return api.Principal{Type: to.Ptr(typ), Issuer: to.Ptr(issuer), Subject: to.Ptr(subject)}
}

func componentContext(ctx context.Context, component string) context.Context {
	return authz.WithIdentity(ctx, authz.Identity{Component: component, Namespace: "radius-system"})
}

func TestContextIdentitiesInitiator(t *testing.T) {
	ids := ContextIdentities{}

	_, ok := ids.Initiator(t.Context())
	require.False(t, ok, "missing identity")
	_, ok = ids.Initiator(componentContext(t.Context(), "bicep-de"))
	require.False(t, ok, "a component identity is not an initiator")

	identity, ok := ids.Initiator(requestHeaderContext(t, t.Context(), "alice", "developers"))
	require.True(t, ok)
	require.Equal(t, principal(api.PrincipalTypeUser, testIssuer, "alice"), identity.Principal)
	require.Equal(t, []api.Principal{principal(api.PrincipalTypeGroup, testIssuer, "developers")}, identity.Groups)

	identity, ok = ids.Initiator(requestHeaderContext(t, t.Context(), "system:serviceaccount:apps:deployer"))
	require.True(t, ok)
	require.Equal(t, principal(api.PrincipalTypeWorkload, testIssuer, "system:serviceaccount:apps:deployer"), identity.Principal)

}

func TestContextIdentitiesComponent(t *testing.T) {
	ids := ContextIdentities{}
	for name, ctx := range map[string]context.Context{
		"missing":           t.Context(),
		"masked":            authz.WithoutIdentity(componentContext(t.Context(), "bicep-de")),
		"noncanonical":      componentContext(t.Context(), "Bicep-DE"),
		"empty component":   componentContext(t.Context(), ""),
		"user identity":     requestHeaderContext(t, t.Context(), "alice"),
		"workload identity": requestHeaderContext(t, t.Context(), "system:serviceaccount:radius-system:bicep-de"),
	} {
		_, ok := ids.Component(ctx)
		require.False(t, ok, name)
	}
	component, ok := ids.Component(componentContext(t.Context(), "bicep-de"))
	require.True(t, ok)
	require.Equal(t, "bicep-de.radius-system.svc", component)
}

func TestNewKubernetesSubjectResolver(t *testing.T) {
	_, err := NewKubernetesSubjectResolver(testIssuer)
	require.NoError(t, err)
	for _, issuer := range []string{"", "kubernetes:", "kubernetes: ", "oidc:cluster-id", "kubernetes:cluster id"} {
		_, err := NewKubernetesSubjectResolver(issuer)
		require.Error(t, err, issuer)
	}
}

func TestKubernetesSubjectResolver(t *testing.T) {
	resolver, err := NewKubernetesSubjectResolver(testIssuer)
	require.NoError(t, err)

	workload := principal(api.PrincipalTypeWorkload, testIssuer, "system:serviceaccount:apps:deployer")
	workload.DisplayName = to.Ptr("deployer")
	identity, err := resolver.Resolve(t.Context(), workload)
	require.NoError(t, err)
	require.Equal(t, principal(api.PrincipalTypeWorkload, testIssuer, "system:serviceaccount:apps:deployer"), identity.Principal)
	require.Equal(t, []api.Principal{
		principal(api.PrincipalTypeGroup, testIssuer, "system:serviceaccounts"),
		principal(api.PrincipalTypeGroup, testIssuer, "system:serviceaccounts:apps"),
		principal(api.PrincipalTypeGroup, testIssuer, "system:authenticated"),
	}, identity.Groups)

	_, err = resolver.Resolve(t.Context(), principal(api.PrincipalTypeUser, testIssuer, "alice"))
	require.ErrorIs(t, err, ErrGroupsUnavailable, "a user's current groups cannot be resolved")

	for name, value := range map[string]api.Principal{
		"empty":               {},
		"wrong issuer":        principal(api.PrincipalTypeWorkload, "kubernetes:other-cluster", "system:serviceaccount:apps:deployer"),
		"group principal":     principal(api.PrincipalTypeGroup, testIssuer, "developers"),
		"anonymous":           principal(api.PrincipalTypeUser, testIssuer, "system:anonymous"),
		"unauthenticated":     principal(api.PrincipalTypeWorkload, testIssuer, "system:unauthenticated"),
		"not service account": principal(api.PrincipalTypeWorkload, testIssuer, "spiffe://cluster/deployer"),
		"missing namespace":   principal(api.PrincipalTypeWorkload, testIssuer, "system:serviceaccount::deployer"),
		"missing name":        principal(api.PrincipalTypeWorkload, testIssuer, "system:serviceaccount:apps:"),
		"extra segment":       principal(api.PrincipalTypeWorkload, testIssuer, "system:serviceaccount:apps:deployer:x"),
	} {
		_, err := resolver.Resolve(t.Context(), value)
		require.Error(t, err, name)
	}
}

// enforcedEvaluator applies a real policy evaluator as the user-policy
// overlay in Enforce mode.
type enforcedEvaluator struct{ *authorization.Evaluator }

func (e enforcedEvaluator) EvaluateChecks(resolve func() (authorization.Identity, error), checks []authorization.Check) (authorization.CheckEvaluation, error) {
	result := authorization.CheckEvaluation{Mode: api.UserAuthorizationModeEnforce}
	identity, err := resolve()
	if err != nil {
		return result, err
	}
	result.Decisions, err = e.Evaluate(identity, checks)
	return result, err
}

// TestAuthorityWithProductionIdentityAdapters runs Issue and CheckCallback
// with the production adapters, request contexts built by the real
// authenticating middleware, and the real policy evaluator.
func TestAuthorityWithProductionIdentityAdapters(t *testing.T) {
	setup := func(t *testing.T) *Authority {
		_, a := newAuthorityFixture(t)
		resolver, err := NewKubernetesSubjectResolver(testIssuer)
		require.NoError(t, err)
		group := principal(api.PrincipalTypeGroup, testIssuer, "system:serviceaccounts:apps")
		user := principal(api.PrincipalTypeUser, testIssuer, "alice")
		var assignments []api.RoleAssignmentResource
		for name, p := range map[string]api.Principal{"apps": group, "alice": user} {
			assignments = append(assignments, api.RoleAssignmentResource{
				ID: to.Ptr(authorityScope + "/providers/Radius.Core/roleAssignments/" + name),
				Properties: &api.RoleAssignmentProperties{
					Principal: to.Ptr(p), RoleDefinitionID: to.Ptr("/providers/Radius.Core/roleDefinitions/application-developer"),
				},
			})
		}
		evaluator, err := authorization.NewEvaluator(a.options.Catalog, nil, assignments)
		require.NoError(t, err)
		a.options.Identities, a.options.Subjects, a.options.Policy = ContextIdentities{}, resolver, enforcedEvaluator{evaluator}
		return a
	}
	callback := func(ctx context.Context) *http.Request {
		return authorityRequest().WithContext(ctx)
	}

	t.Run("workload", func(t *testing.T) {
		a := setup(t)
		initiator := requestHeaderContext(t, t.Context(), "system:serviceaccount:apps:deployer", "system:serviceaccounts", "system:serviceaccounts:apps", "system:authenticated")
		record, err := a.Issue(initiator, callback(initiator))
		require.NoError(t, err)

		submitter := componentContext(t.Context(), "bicep-de")
		require.NoError(t, a.CheckCallback(submitter, anchorFor(t, a, record.ID), callback(submitter)))

		for name, tc := range map[string]struct {
			ctx  context.Context
			code string
		}{
			"missing component":      {t.Context(), v1.CodeInvalidAuthenticationInfo},
			"masked component":       {authz.WithoutIdentity(submitter), v1.CodeInvalidAuthenticationInfo},
			"noncanonical component": {componentContext(t.Context(), "Bicep-DE"), v1.CodeInvalidAuthenticationInfo},
			"wrong component":        {componentContext(t.Context(), "applications-rp"), v1.CodeAuthorizationFailed},
			"initiator, not caller":  {initiator, v1.CodeInvalidAuthenticationInfo},
		} {
			t.Run(name, func(t *testing.T) {
				requireAuthorityCode(t, a.CheckCallback(tc.ctx, anchorFor(t, a, record.ID), callback(tc.ctx)), tc.code)
			})
		}
	})

	t.Run("user", func(t *testing.T) {
		a := setup(t)
		initiator := requestHeaderContext(t, t.Context(), "alice", "developers")
		record, err := a.Issue(initiator, callback(initiator))
		require.NoError(t, err)
		submitter := componentContext(t.Context(), "bicep-de")
		err = a.CheckCallback(submitter, anchorFor(t, a, record.ID), callback(submitter))
		requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
		require.ErrorIs(t, err, ErrGroupsUnavailable)
	})

	t.Run("user without user policy", func(t *testing.T) {
		// Without the user-policy overlay, no subject is resolved, so
		// ErrGroupsUnavailable does not apply.
		a := setup(t)
		a.options.Policy = nil
		initiator := requestHeaderContext(t, t.Context(), "alice", "developers")
		record, err := a.Issue(initiator, callback(initiator))
		require.NoError(t, err)
		submitter := componentContext(t.Context(), "bicep-de")
		require.NoError(t, a.CheckCallback(submitter, anchorFor(t, a, record.ID), callback(submitter)))
	})

	t.Run("unauthenticated initiator", func(t *testing.T) {
		a := setup(t)
		for _, ctx := range []context.Context{t.Context(), componentContext(t.Context(), "bicep-de")} {
			_, err := a.Issue(ctx, callback(ctx))
			requireAuthorityCode(t, err, v1.CodeInvalidAuthenticationInfo)
		}
	})
}

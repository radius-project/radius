// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/token"
	"github.com/radius-project/radius/pkg/components/database"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

func TestContextIdentityConfiguration(t *testing.T) {
	for _, namespace := range []string{"", " radius-system", "radius-system ", "Radius-System", "a/b", "a.b", "-a"} {
		t.Run(namespace, func(t *testing.T) {
			identity, err := NewContextIdentity(namespace)
			require.Error(t, err)
			require.Nil(t, identity)
		})
	}
	identity, err := NewContextIdentity("radius-system")
	require.NoError(t, err)
	for _, component := range authz.Components {
		ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: component, Namespace: "radius-system"})
		caller, ok := identity.VerifiedComponent(ctx)
		require.True(t, ok)
		require.Equal(t, component+".radius-system.svc", caller)
	}
}

func TestContextIdentityRejectsUnverifiedInputs(t *testing.T) {
	identity, err := NewContextIdentity("radius-system")
	require.NoError(t, err)
	rejects := func(verifier *ContextIdentity, ctx context.Context) {
		t.Helper()
		caller, ok := verifier.VerifiedComponent(ctx)
		require.False(t, ok)
		require.Empty(t, caller)
	}
	for _, id := range []authz.Identity{
		{}, {Component: "dynamic-rp"}, {Namespace: "radius-system"},
		{Component: "dynamic-rp", Namespace: "other"},
		{Component: "dynamic-rp", Namespace: "Radius-System"},
		{Component: "unknown", Namespace: "radius-system"},
		{Component: "dynamic-rp.radius-system.svc", Namespace: "radius-system"},
	} {
		rejects(identity, authz.WithIdentity(t.Context(), id))
	}
	request := httptest.NewRequest("POST", "https://ucp/dataaccess", nil)
	request.Header.Set("Authorization", "Bearer caller-asserted-token")
	request.Header.Set("X-Remote-User", holder)
	request.Header.Set("X-Radius-Component", holder)
	rejects(identity, request.Context())
	inherited := authz.WithIdentity(t.Context(), authz.Identity{Component: "dynamic-rp", Namespace: "radius-system"})
	rejects(&ContextIdentity{}, inherited)
	rejects(identity, context.WithValue(t.Context(), testIdentityKey{}, holder))
	rejects(identity, authz.WithoutIdentity(inherited))
	rejects(nil, inherited)
}

type identityKeySource struct {
	key crypto.PublicKey
	err error
}

func (s identityKeySource) Fetch(context.Context) (token.KeySet, error) {
	if s.err != nil {
		return token.KeySet{}, s.err
	}
	return token.KeySet{Issuer: "https://issuer.test", Keys: map[string]crypto.PublicKey{"fixture": s.key}}, nil
}

// verifiedTokenContext exercises the real signature verifier, then the trusted
// context handoff. It does not run the receiver's private HTTP middleware.
func verifiedTokenContext(t *testing.T, now time.Time, component string) context.Context {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	verifier, err := token.New(token.Config{
		Namespace: "radius-system", Audience: "ucp", Now: func() time.Time { return now },
		Keys: identityKeySource{key: &key.PublicKey},
	})
	require.NoError(t, err)
	require.NoError(t, verifier.Refresh(t.Context()))
	signed := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": "https://issuer.test", "aud": []string{"ucp"},
		"sub": "system:serviceaccount:radius-system:" + component,
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Minute).Unix(),
		"kubernetes.io": map[string]any{
			"namespace": "radius-system", "serviceaccount": map[string]any{"name": component, "uid": "fixture-uid"},
		},
	})
	signed.Header["kid"] = "fixture"
	encoded, err := signed.SignedString(key)
	require.NoError(t, err)
	request := httptest.NewRequest("POST", "https://ucp/dataaccess", nil)
	request.Header.Set("Authorization", "Bearer "+encoded)
	id, err := verifier.VerifyRequest(request)
	require.NoError(t, err)
	return authz.WithIdentity(request.Context(), id)
}

func TestContextIdentityComposesActualDataAuthority(t *testing.T) {
	identity, err := NewContextIdentity("radius-system")
	require.NoError(t, err)
	f := newServiceFixture(t, "PUT")
	f.options.Identity = identity
	f.service, err = NewService(f.options)
	require.NoError(t, err)
	ctx := verifiedTokenContext(t, f.now, "dynamic-rp")
	require.NoError(t, f.service.SaveResource(ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()))
	other := verifiedTokenContext(t, f.now, "applications-rp")
	denialCode(t, f.service.SaveResource(other, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()), v1.CodeOperationNotAssigned)
	require.Equal(t, 1, f.db.saves)
	f.revoke(t)
	denialCode(t, f.service.SaveResource(ctx, f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()), v1.CodeExecutionRecordNotActive)
	require.Equal(t, 1, f.db.saves)

	r := newReadFixture(t)
	r.options.Identity = identity
	r.rebuild(t)
	ctx = verifiedTokenContext(t, r.now, "dynamic-rp")
	_, err = r.reader.GetResource(ctx, executionstore.DependencyRead{Target: readResource})
	require.NoError(t, err)
	_, err = r.reader.GetResource(ctx, r.request)
	require.NoError(t, err)
	r.revoke(t)
	obj, err := r.reader.GetResource(ctx, r.request)
	denialCode(t, err, v1.CodeExecutionRecordNotActive)
	require.Nil(t, obj)
	require.Equal(t, 2, r.backend.reads)
}

func TestContextIdentityDryRunUnavailableKeysNeverGrantsStorage(t *testing.T) {
	f := newServiceFixture(t, "PUT")
	identity, err := NewContextIdentity("radius-system")
	require.NoError(t, err)
	f.options.Identity = identity
	f.service, err = NewService(f.options)
	require.NoError(t, err)
	verifier, err := token.New(token.Config{
		Namespace: "radius-system", Audience: "ucp", Now: func() time.Time { return f.now },
		Keys: identityKeySource{err: errors.New("signing keys unavailable")},
	})
	require.NoError(t, err)
	require.Error(t, verifier.Refresh(t.Context()))
	request := httptest.NewRequest("POST", "https://ucp/dataaccess", nil)
	request.Header.Set("Authorization", "Bearer asserted-token")
	id, err := verifier.VerifyRequest(request)
	var tokenErr *token.Error
	require.ErrorAs(t, err, &tokenErr)
	require.Equal(t, v1.CodeAuthorizationUnavailable, tokenErr.Code)
	require.Equal(t, authz.Identity{}, id)
	// The actual receiver masks inherited identity before handoff. Exercise
	// that shared context operation without copying its private middleware.
	inherited := authz.WithIdentity(request.Context(), authz.Identity{Component: "dynamic-rp", Namespace: "radius-system"})
	request = request.WithContext(authz.WithoutIdentity(inherited))
	decision := authz.Decision{Allowed: false, Code: tokenErr.Code, Action: request.Method, Target: request.URL.Path}
	require.NoError(t, authz.Apply(request.Context(), authz.ModeDryRun, decision))
	require.Error(t, authz.Apply(request.Context(), authz.ModeEnforce, decision))
	_, ok := authz.IdentityFromContext(request.Context())
	require.False(t, ok)
	denialCode(t, f.service.SaveResource(request.Context(), f.env, f.attempt, f.work, outputObject(f), database.WithCreateOnly()), v1.CodeInvalidAuthenticationInfo)
	require.Zero(t, f.db.saves)
	r := newReadFixture(t)
	r.options.Identity = identity
	r.rebuild(t)
	for _, read := range []executionstore.DependencyRead{{Target: readResource}, r.request} {
		obj, err := r.reader.GetResource(request.Context(), read)
		denialCode(t, err, v1.CodeInvalidAuthenticationInfo)
		require.Nil(t, obj)
	}
	require.Zero(t, r.backend.reads)
}

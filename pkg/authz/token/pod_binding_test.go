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

package token

import (
	"net/http/httptest"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/stretchr/testify/require"
)

const testPodUID = "3f8b2a52-6a51-4c55-9d4e-4f6f2f0b9b1e"

func podBoundClaims(account string, pod any) jwt.MapClaims {
	claims := claimsFor(account, start)
	k := claims["kubernetes.io"].(map[string]any)
	if pod != nil {
		k["pod"] = pod
	}
	return claims
}

func TestVerifyPodBound(t *testing.T) {
	t.Parallel()
	clock := &fakeClock{now: start}
	v := newTestVerifier(t, newFakeSource(defaultKeys()), clock)
	require.NoError(t, v.Refresh(t.Context()))

	valid := map[string]any{"name": "controller-7d9c-abcde", "uid": testPodUID}
	t.Run("valid", func(t *testing.T) {
		id, pod, err := v.VerifyPodBound(t.Context(), sign(t, jwt.SigningMethodES256, "ec", ecKey, podBoundClaims("controller", valid)))
		require.NoError(t, err)
		require.Equal(t, authz.Identity{Component: "controller", Namespace: testNamespace}, id)
		require.Equal(t, PodBinding{Name: "controller-7d9c-abcde", UID: testPodUID}, pod)
	})

	invalid := map[string]any{
		"no pod claim":      nil,
		"empty uid":         map[string]any{"name": "controller-1", "uid": ""},
		"non-canonical uid": map[string]any{"name": "controller-1", "uid": "3F8B2A52-6A51-4C55-9D4E-4F6F2F0B9B1E"},
		"nil uid":           map[string]any{"name": "controller-1", "uid": "00000000-0000-0000-0000-000000000000"},
		"missing name":      map[string]any{"uid": testPodUID},
		"invalid name":      map[string]any{"name": "Controller_1", "uid": testPodUID},
		"wrong type":        "controller-1",
		"missing uid":       map[string]any{"name": "controller-1"},
	}
	for name, pod := range invalid {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, _, err := v.VerifyPodBound(t.Context(), sign(t, jwt.SigningMethodES256, "ec", ecKey, podBoundClaims("controller", pod)))
			requireCode(t, err, v1.CodeInvalidAuthenticationInfo)
		})
	}

	t.Run("unbound token still verifies through Verify", func(t *testing.T) {
		id, err := v.Verify(t.Context(), sign(t, jwt.SigningMethodES256, "ec", ecKey, podBoundClaims("controller", nil)))
		require.NoError(t, err)
		require.Equal(t, "controller", id.Component)
	})

	t.Run("other token failures keep their codes", func(t *testing.T) {
		claims := podBoundClaims("controller", valid)
		claims["aud"] = []string{"dynamic-rp"}
		_, _, err := v.VerifyPodBound(t.Context(), sign(t, jwt.SigningMethodES256, "ec", ecKey, claims))
		requireCode(t, err, v1.CodeInvalidAuthenticationInfo)
	})
}

func TestVerifyRequestPodBound(t *testing.T) {
	t.Parallel()
	clock := &fakeClock{now: start}
	v := newTestVerifier(t, newFakeSource(defaultKeys()), clock)

	r := httptest.NewRequest("POST", "/", nil)
	_, _, err := v.VerifyRequestPodBound(r)
	requireCode(t, err, v1.CodeAuthorizationUnavailable)

	require.NoError(t, v.Refresh(t.Context()))
	r.Header.Set("Authorization", "Bearer "+sign(t, jwt.SigningMethodES256, "ec", ecKey,
		podBoundClaims("dynamic-rp", map[string]any{"name": "dynamic-rp-1", "uid": testPodUID})))
	id, pod, err := v.VerifyRequestPodBound(r)
	require.NoError(t, err)
	require.Equal(t, "dynamic-rp", id.Component)
	require.Equal(t, testPodUID, pod.UID)
}

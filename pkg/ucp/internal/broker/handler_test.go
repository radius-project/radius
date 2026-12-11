// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
)

func serve(t *testing.T, f *brokerFixture, ctx context.Context, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(data))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	NewHandler(f.broker).ServeHTTP(recorder, request)
	require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	return recorder
}

// responseBody requires a status code and decodes the response body.
func responseBody[T any](t *testing.T, response *httptest.ResponseRecorder, status int) T {
	t.Helper()
	require.Equal(t, status, response.Code, response.Body.String())
	var body T
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	return body
}

func TestHandler(t *testing.T) {
	t.Run("issues AWS, Azure and Kubernetes tokens", func(t *testing.T) {
		f := newFixture(t, fixtureConfig{})
		response := serve(t, f, f.ctx, http.MethodPost, credentialbroker.AWSTokenPath, credentialbroker.AWSTokenRequest{Grant: f.grant})
		require.Equal(t, "ASIATEMPORARY", responseBody[credentialbroker.AWSToken](t, response, http.StatusOK).AccessKeyID)
		response = serve(t, f, f.ctx, http.MethodPost, credentialbroker.AzureTokenPath, credentialbroker.AzureTokenRequest{
			Grant: f.grant, Scope: credentialbroker.AzureResourceManagerScope,
		})
		require.Equal(t, "arm-token", responseBody[credentialbroker.AzureToken](t, response, http.StatusOK).Token)

		remote := newRemoteFixture(t, remoteConfig{})
		response = serve(t, remote.brokerFixture, remote.ctx, http.MethodPost, credentialbroker.KubernetesTokenPath,
			credentialbroker.KubernetesTokenRequest{Grant: remote.grant})
		token := responseBody[credentialbroker.KubernetesToken](t, response, http.StatusOK)
		require.Equal(t, "issued-"+TemplateServiceAccountName(environmentID), token.Token)
		require.Equal(t, testEndpoint, token.Endpoint)
	})

	t.Run("maps denials to ARM errors", func(t *testing.T) {
		f := newFixture(t, fixtureConfig{})
		response := serve(t, f, t.Context(), http.MethodPost, credentialbroker.AWSTokenPath, credentialbroker.AWSTokenRequest{Grant: f.grant})
		require.Equal(t, v1.CodeInvalidAuthenticationInfo, responseBody[v1.ErrorResponse](t, response, http.StatusUnauthorized).Error.Code)

		f.revoke(t)
		response = serve(t, f, f.ctx, http.MethodPost, credentialbroker.AzureTokenPath, credentialbroker.AzureTokenRequest{
			Grant: f.grant, Scope: credentialbroker.AzureResourceManagerScope,
		})
		require.Equal(t, v1.CodeExecutionRecordNotActive, responseBody[v1.ErrorResponse](t, response, http.StatusForbidden).Error.Code)

		remote := newRemoteFixture(t, remoteConfig{target: clusterWithKubeSystem(controlPlaneUID, nil)})
		response = serve(t, remote.brokerFixture, remote.ctx, http.MethodPost, credentialbroker.KubernetesTokenPath,
			credentialbroker.KubernetesTokenRequest{Grant: remote.grant})
		require.Equal(t, v1.CodeCredentialIssuanceDenied, responseBody[v1.ErrorResponse](t, response, http.StatusForbidden).Error.Code)
	})

	t.Run("hides issuer failures", func(t *testing.T) {
		f := newFixture(t, fixtureConfig{})
		f.aws.err = errors.New("sts said secret-detail")
		response := serve(t, f, f.ctx, http.MethodPost, credentialbroker.AWSTokenPath, credentialbroker.AWSTokenRequest{Grant: f.grant})
		require.Equal(t, http.StatusInternalServerError, response.Code)
		require.NotContains(t, response.Body.String(), "secret-detail")
	})

	t.Run("rejects malformed requests", func(t *testing.T) {
		f := newFixture(t, fixtureConfig{})
		require.Equal(t, http.StatusMethodNotAllowed,
			serve(t, f, f.ctx, http.MethodGet, credentialbroker.AWSTokenPath, nil).Code)
		require.Equal(t, http.StatusNotFound,
			serve(t, f, f.ctx, http.MethodPost, "/internal/credentials/gcp/token", nil).Code)
		require.Equal(t, http.StatusBadRequest,
			serve(t, f, f.ctx, http.MethodPost, credentialbroker.AWSTokenPath, map[string]any{"grant": f.grant, "registered": true}).Code)
		require.Empty(t, f.aws.requests)
	})

	t.Run("decodes grants carrying a maximum-size body", func(t *testing.T) {
		f := newFixture(t, fixtureConfig{})
		grant := f.grant
		grant.Work.Input.Body = bytes.Repeat([]byte("a"), int(model.MaxRoutedBodyBytes))
		grant.Work.Input.RecipeParameters = bytes.Repeat([]byte("a"), int(model.MaxRoutedBodyBytes))
		response := serve(t, f, f.ctx, http.MethodPost, credentialbroker.AWSTokenPath, credentialbroker.AWSTokenRequest{Grant: grant})
		// The grant no longer matches the record, so the broker denies it after decoding.
		require.NotEqual(t, http.StatusBadRequest, response.Code, response.Body.String())
		require.Empty(t, f.aws.requests)
	})
}

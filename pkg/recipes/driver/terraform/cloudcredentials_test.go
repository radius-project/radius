// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package terraform

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	ucpconfig "github.com/radius-project/radius/pkg/ucp/config"
	"github.com/stretchr/testify/require"
)

func TestNewCloudCredentials(t *testing.T) {
	tokenDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokenDir, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokenDir, "ucp", mtls.TokenFile), []byte("token"), 0o600))
	endpoint := &ucpconfig.UCPOptions{DataAccessEndpoint: "http://ucp.radius-system.svc:9444"}

	t.Run("off keeps registered credentials", func(t *testing.T) {
		credentials, err := NewCloudCredentials(endpoint, authz.Options{})
		require.NoError(t, err)
		require.Equal(t, authz.ModeOff, credentials.Mode)
		require.Nil(t, credentials.Broker)
	})
	t.Run("dryRun", func(t *testing.T) {
		// DryRun keeps registered credentials, so a missing broker origin is not an error.
		credentials, err := NewCloudCredentials(&ucpconfig.UCPOptions{}, authz.Options{Mode: authz.ModeDryRun})
		require.NoError(t, err)
		require.Equal(t, authz.ModeDryRun, credentials.Mode)
		require.Nil(t, credentials.Broker)
		require.Nil(t, credentials.Kubernetes)
	})
	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			options := authz.Options{Mode: mode, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokenDir, Namespace: "radius-system"}
			credentials, err := NewCloudCredentials(endpoint, options)
			require.NoError(t, err)
			require.Equal(t, mode, credentials.Mode)
			require.NotNil(t, credentials.Broker)

			// A missing origin fails startup instead of falling back to registered credentials.
			_, err = NewCloudCredentials(&ucpconfig.UCPOptions{}, options)
			require.ErrorContains(t, err, ".ucp.dataAccessEndpoint is required")
		})
	}
}

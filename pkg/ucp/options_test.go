// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

func TestNewOptionsUserAuthorization(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			config, err := LoadConfig([]byte(fmt.Sprintf(`
databaseProvider:
  provider: inmemory
queueProvider:
  provider: inmemory
  name: test
ucp:
  kind: direct
  direct:
    endpoint: http://localhost:9000
userAuthorization:
  enabled: %t
`, enabled)))
			require.NoError(t, err)
			options, err := NewOptions(t.Context(), config)
			require.NoError(t, err)
			if !enabled {
				require.Nil(t, options.UserAuthorization)
				require.Equal(t, authorization.RuntimeNotConfigured, options.UserAuthorization.State().Status)
				return
			}
			require.NotNil(t, options.UserAuthorization)
			state := options.UserAuthorization.State()
			require.Equal(t, authorization.RuntimeUnavailable, state.Status)
			require.False(t, state.Running)
			require.Empty(t, state.LastKnownMode)
		})
	}
}

// Not parallel: it clears the in-cluster environment, so the local branch
// reads an invalid kubeconfig whether or not the test runs in a pod with a
// mounted service account token.
func TestNewOptionsKubernetesConfigUnavailable(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(kubeconfig, []byte("not: [a kubeconfig"), 0o600))
	home := clientcmd.RecommendedHomeFile
	clientcmd.RecommendedHomeFile = kubeconfig
	t.Cleanup(func() { clientcmd.RecommendedHomeFile = home })
	config, err := LoadConfig([]byte(`
databaseProvider:
  provider: inmemory
queueProvider:
  provider: inmemory
  name: test
ucp:
  kind: kubernetes
`))
	require.NoError(t, err)
	_, err = NewOptions(t.Context(), config)
	require.ErrorContains(t, err, "failed to get kubernetes config")
}

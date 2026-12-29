//go:build !windows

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

package helm

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDatabasePasswordAcrossEngineRollout(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	const namespace = "radius-test"
	kubeconfig, client := startTestAPIServer(t)
	configuration := helmTestConfiguration(t, kubeconfig, namespace)
	chart := loadStageTestChart(t)
	chart.Templates = slices.DeleteFunc(chart.Templates, func(file *common.File) bool {
		return !strings.HasSuffix(file.Name, ".tpl") && file.Name != "templates/database/configmaps.yaml" &&
			file.Name != "templates/ucp/deployment.yaml"
	})
	rad := NewHelmClient()
	values := map[string]any{
		"database": map[string]any{"enabled": true},
		"global":   map[string]any{"rbac": map[string]any{"enabled": true}},
	}
	_, err := rad.RunHelmInstall(configuration, chart, values, "radius", namespace, false, time.Minute, nil)
	require.NoError(t, err)

	startupConfig := func() (string, []byte) {
		t.Helper()
		deployment, err := client.AppsV1().Deployments(namespace).Get(t.Context(), "ucp", metav1.GetOptions{})
		require.NoError(t, err)
		for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
			if env.Name == "POSTGRES_PASSWORD" {
				ref := env.ValueFrom.SecretKeyRef
				secret, err := client.CoreV1().Secrets(namespace).Get(t.Context(), ref.Name, metav1.GetOptions{})
				require.NoError(t, err)
				return deployment.Spec.Template.Annotations["checksum/authz-config"], secret.Data[ref.Key]
			}
		}
		t.Fatal("UCP has no POSTGRES_PASSWORD")
		return "", nil
	}
	initialChecksum, initialPassword := startupConfig()
	require.NotEmpty(t, initialChecksum)
	// UCP reads its own per-component database Secret, not the shared database-secret.
	require.Len(t, initialPassword, 32)
	_, err = rad.RunHelmUpgrade(configuration, chart, map[string]any{
		"de": map[string]any{"tag": "test-fixture", "internalAuth": map[string]any{"enabled": true}},
	}, "radius", namespace, false, true, time.Minute)
	require.NoError(t, err)
	compatibleChecksum, compatiblePassword := startupConfig()
	require.Equal(t, initialChecksum, compatibleChecksum, "an explicit true override must not change mode-derived engine authentication")
	require.True(t, bytes.Equal(initialPassword, compatiblePassword), "reapplying engine authentication must preserve the database password")

	// Model an older release that stored the opt-out alongside its certificate settings.
	recorded, err := configuration.Releases.Last("radius")
	require.NoError(t, err)
	stored, ok := recorded.(*releasev1.Release)
	require.True(t, ok)
	stored.Config["de"].(map[string]any)["internalAuth"] = map[string]any{"enabled": false}
	stored.Config["global"].(map[string]any)["rbac"].(map[string]any)["certificates"] = map[string]any{"mode": "selfSigned"}
	require.NoError(t, configuration.Releases.Update(stored))
	overrides, err := parseUserValuesFromCLI(&RadiusChartOptions{SetArgs: []string{"de.internalAuth.enabled=null"}})
	require.NoError(t, err)
	recovered, err := rad.RunHelmUpgrade(configuration, chart, overrides, "radius", namespace, false, true, time.Minute)
	require.NoError(t, err)
	require.NotContains(t, recovered.Config["de"].(map[string]any)["internalAuth"], "enabled")
	require.Equal(t, "test-fixture", recovered.Config["de"].(map[string]any)["tag"])
	require.Equal(t, "selfSigned", certificateMode(recovered.Config), "null recovery must preserve stored certificate settings")
	recoveredChecksum, recoveredPassword := startupConfig()
	require.Equal(t, initialChecksum, recoveredChecksum)
	require.Equal(t, initialPassword, recoveredPassword)

	// The engine already follows Enforce. Change startup trust configuration to exercise an actual UCP rollout.
	_, err = rad.RunHelmUpgrade(configuration, chart, map[string]any{
		"global": map[string]any{"rbac": map[string]any{
			"spiffe": map[string]any{"trustDomain": "rollout.radius.internal"},
		}},
	}, "radius", namespace, false, true, time.Minute)
	require.NoError(t, err)
	upgradedChecksum, upgradedPassword := startupConfig()
	require.NotEqual(t, initialChecksum, upgradedChecksum)
	require.True(t, bytes.Equal(initialPassword, upgradedPassword), "upgraded UCP must receive the password used to initialize the database")

	_, err = rad.RunHelmRollback(configuration, "radius", 1, false)
	require.NoError(t, err)
	rollbackChecksum, rollbackPassword := startupConfig()
	require.Equal(t, initialChecksum, rollbackChecksum)
	require.True(t, bytes.Equal(initialPassword, rollbackPassword), "rolled-back UCP must receive the original password")
}

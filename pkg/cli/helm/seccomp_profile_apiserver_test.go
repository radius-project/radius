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
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The chart README documents how to change or remove a stored seccomp profile with rad upgrade, which keeps stored values.
func TestSeccompProfileUpgradeFromStoredLocalhost(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	const namespace = "radius-test"
	deployments := []string{"applications-rp", "dynamic-rp"}
	kubeconfig, client := startTestAPIServer(t)
	configuration := helmTestConfiguration(t, kubeconfig, namespace)
	chart := loadStageTestChart(t)
	chart.Templates = slices.DeleteFunc(chart.Templates, func(file *common.File) bool {
		return !strings.HasSuffix(file.Name, ".tpl") && file.Name != "templates/rp/deployment.yaml" &&
			file.Name != "templates/dynamic-rp/deployment.yaml"
	})
	rad := NewHelmClient()

	seccompProfile := func(name string) *corev1.SeccompProfile {
		t.Helper()
		deployment, err := client.AppsV1().Deployments(namespace).Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		if deployment.Spec.Template.Spec.SecurityContext == nil {
			return nil
		}
		return deployment.Spec.Template.Spec.SecurityContext.SeccompProfile
	}
	upgrade := func(setArgs ...string) error {
		t.Helper()
		overrides, err := parseUserValuesFromCLI(&RadiusChartOptions{SetArgs: setArgs})
		require.NoError(t, err)
		_, err = rad.RunHelmUpgrade(configuration, chart, overrides, "radius", namespace, false, true, time.Minute)
		return err
	}

	localhost := map[string]any{"type": "Localhost", "localhostProfile": "profiles/cve.json"}
	_, err := rad.RunHelmInstall(configuration, chart, map[string]any{
		"rp":        map[string]any{"seccompProfile": localhost},
		"dynamicrp": map[string]any{"seccompProfile": localhost},
	}, "radius", namespace, false, time.Minute, nil)
	require.NoError(t, err)
	for _, name := range deployments {
		profile := seccompProfile(name)
		require.NotNil(t, profile, name)
		require.Equal(t, corev1.SeccompProfileTypeLocalhost, profile.Type, name)
		require.Equal(t, "profiles/cve.json", *profile.LocalhostProfile, name)
	}

	// Changing only the type keeps the stored path, which the API server rejects for a non-Localhost type.
	err = upgrade("rp.seccompProfile.type=RuntimeDefault", "dynamicrp.seccompProfile.type=RuntimeDefault")
	require.ErrorContains(t, err, "can only be set when seccomp type is Localhost")

	require.NoError(t, upgrade(
		"rp.seccompProfile.type=RuntimeDefault", "rp.seccompProfile.localhostProfile=null",
		"dynamicrp.seccompProfile.type=RuntimeDefault", "dynamicrp.seccompProfile.localhostProfile=null",
	))
	for _, name := range deployments {
		profile := seccompProfile(name)
		require.NotNil(t, profile, name)
		require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, profile.Type, name)
		require.Nil(t, profile.LocalhostProfile, name)
	}

	require.NoError(t, upgrade("rp.seccompProfile=null", "dynamicrp.seccompProfile=null"))
	for _, name := range deployments {
		require.Nil(t, seccompProfile(name), name)
	}
	recorded, err := configuration.Releases.Last("radius")
	require.NoError(t, err)
	stored, ok := recorded.(*releasev1.Release)
	require.True(t, ok)
	for _, component := range []string{"rp", "dynamicrp"} {
		if values, ok := stored.Config[component].(map[string]any); ok {
			require.NotContains(t, values, "seccompProfile", component)
		}
	}
}

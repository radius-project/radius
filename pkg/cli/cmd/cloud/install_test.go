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


package cloud

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// A private image needs the pull secret on the plugin's pod, and a public one gets none.
func Test_PluginDeployment_ImagePullSecret(t *testing.T) {
	d := (&InstallRunner{ImagePullSecret: "ghcr", Env: []string{"A=b"}}).pluginDeployment("widgets", "ghcr.io/contoso/plugin-widgets@sha256:00")
	require.Equal(t, []corev1.LocalObjectReference{{Name: "ghcr"}}, d.Spec.Template.Spec.ImagePullSecrets)
	require.Equal(t, "plugin-widgets", d.Name)
	require.Equal(t, []corev1.EnvVar{{Name: "A", Value: "b"}}, d.Spec.Template.Spec.Containers[0].Env)

	require.Empty(t, (&InstallRunner{}).pluginDeployment("widgets", "x").Spec.Template.Spec.ImagePullSecrets)
}

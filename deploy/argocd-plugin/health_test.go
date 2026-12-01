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

package argocdplugin_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func Test_ArgoCDHealthCustomizations_ConfigSync(t *testing.T) {
	t.Parallel()

	// Verify argocd-cm-patch.yaml is valid YAML and includes the required customLabels and Lua scripts.
	cmPatchBytes, err := os.ReadFile("argocd-cm-patch.yaml")
	require.NoError(t, err)

	var cmPatch struct {
		APIVersion string            `yaml:"apiVersion"`
		Kind       string            `yaml:"kind"`
		Metadata   map[string]string `yaml:"metadata"`
		Data       map[string]string `yaml:"data"`
	}
	require.NoError(t, yaml.Unmarshal(cmPatchBytes, &cmPatch))
	require.Equal(t, "v1", cmPatch.APIVersion)
	require.Equal(t, "ConfigMap", cmPatch.Kind)
	require.Equal(t, "argocd-cm", cmPatch.Metadata["name"])
	require.Equal(t, "radapp.io/resource-type,radapp.io/phrase", cmPatch.Data["resource.customLabels"])

	dtLua := strings.TrimSpace(cmPatch.Data["resource.customizations.health.radapp.io_DeploymentTemplate"])
	drLua := strings.TrimSpace(cmPatch.Data["resource.customizations.health.radapp.io_DeploymentResource"])
	require.NotEmpty(t, dtLua)
	require.NotEmpty(t, drLua)

	// Verify argocd-values.yaml embeds the exact same Lua scripts, custom labels, and CMP sidecar configuration.
	valuesBytes, err := os.ReadFile("argocd-values.yaml")
	require.NoError(t, err)

	var values struct {
		Configs struct {
			CM map[string]string `yaml:"cm"`
		} `yaml:"configs"`
		RepoServer struct {
			ExtraContainers []struct {
				Name         string   `yaml:"name"`
				Image        string   `yaml:"image"`
				Command      []string `yaml:"command"`
				VolumeMounts []struct {
					Name      string `yaml:"name"`
					MountPath string `yaml:"mountPath"`
				} `yaml:"volumeMounts"`
			} `yaml:"extraContainers"`
			Volumes []struct {
				Name string `yaml:"name"`
			} `yaml:"volumes"`
		} `yaml:"repoServer"`
	}
	require.NoError(t, yaml.Unmarshal(valuesBytes, &values))
	require.Equal(t, "radapp.io/resource-type,radapp.io/phrase", values.Configs.CM["resource.customLabels"])
	require.Equal(t, dtLua, strings.TrimSpace(values.Configs.CM["resource.customizations.health.radapp.io_DeploymentTemplate"]),
		"argocd-values.yaml DeploymentTemplate Lua script drifted from argocd-cm-patch.yaml")
	require.Equal(t, drLua, strings.TrimSpace(values.Configs.CM["resource.customizations.health.radapp.io_DeploymentResource"]),
		"argocd-values.yaml DeploymentResource Lua script drifted from argocd-cm-patch.yaml")

	require.Len(t, values.RepoServer.ExtraContainers, 1)
	sidecar := values.RepoServer.ExtraContainers[0]
	require.Equal(t, "radius-bicep", sidecar.Name)
	require.Equal(t, "ghcr.io/radius-project/argocd-plugin:latest", sidecar.Image)
	require.Equal(t, []string{"/var/run/argocd/argocd-cmp-server"}, sidecar.Command)
	require.Len(t, sidecar.VolumeMounts, 3)

	// Verify argocd-repo-server-patch.yaml configures the matching sidecar container.
	repoPatchBytes, err := os.ReadFile("argocd-repo-server-patch.yaml")
	require.NoError(t, err)
	var repoPatch struct {
		APIVersion string            `yaml:"apiVersion"`
		Kind       string            `yaml:"kind"`
		Metadata   map[string]string `yaml:"metadata"`
		Spec       struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Name         string   `yaml:"name"`
						Image        string   `yaml:"image"`
						Command      []string `yaml:"command"`
						VolumeMounts []struct {
							Name      string `yaml:"name"`
							MountPath string `yaml:"mountPath"`
						} `yaml:"volumeMounts"`
					} `yaml:"containers"`
					Volumes []struct {
						Name string `yaml:"name"`
					} `yaml:"volumes"`
				} `yaml:"spec"`
			} `yaml:"template"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal(repoPatchBytes, &repoPatch))
	require.Equal(t, "apps/v1", repoPatch.APIVersion)
	require.Equal(t, "Deployment", repoPatch.Kind)
	require.Equal(t, "argocd-repo-server", repoPatch.Metadata["name"])
	require.Len(t, repoPatch.Spec.Template.Spec.Containers, 1)
	require.Equal(t, sidecar.Name, repoPatch.Spec.Template.Spec.Containers[0].Name)
	require.Equal(t, sidecar.Image, repoPatch.Spec.Template.Spec.Containers[0].Image)
	require.Equal(t, sidecar.Command, repoPatch.Spec.Template.Spec.Containers[0].Command)
	require.Equal(t, sidecar.VolumeMounts, repoPatch.Spec.Template.Spec.Containers[0].VolumeMounts)
	require.Equal(t, values.RepoServer.Volumes, repoPatch.Spec.Template.Spec.Volumes)
}

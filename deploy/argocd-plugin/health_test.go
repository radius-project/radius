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
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	sigsyaml "sigs.k8s.io/yaml"
)

type healthTestSuite struct {
	Tests []healthTestCase `yaml:"tests"`
}

type healthTestCase struct {
	InputPath    string       `yaml:"inputPath"`
	HealthStatus healthStatus `yaml:"healthStatus"`
}

type healthStatus struct {
	Status  string `yaml:"status"`
	Message string `yaml:"message"`
}

func Test_ArgoCDHealthCustomizations_ConfigSync(t *testing.T) {
	t.Parallel()

	dtLuaBytes, err := os.ReadFile(filepath.Join("resource_customizations", "radapp.io", "DeploymentTemplate", "health.lua"))
	require.NoError(t, err)
	drLuaBytes, err := os.ReadFile(filepath.Join("resource_customizations", "radapp.io", "DeploymentResource", "health.lua"))
	require.NoError(t, err)

	dtLua := strings.TrimSpace(string(dtLuaBytes))
	drLua := strings.TrimSpace(string(drLuaBytes))
	require.NotEmpty(t, dtLua)
	require.NotEmpty(t, drLua)

	// Verify argocd-cm-patch.yaml embeds the exact same Lua scripts and custom labels.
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
	require.Equal(t, dtLua, strings.TrimSpace(cmPatch.Data["resource.customizations.health.radapp.io_DeploymentTemplate"]),
		"argocd-cm-patch.yaml DeploymentTemplate Lua script drifted from resource_customizations/radapp.io/DeploymentTemplate/health.lua")
	require.Equal(t, drLua, strings.TrimSpace(cmPatch.Data["resource.customizations.health.radapp.io_DeploymentResource"]),
		"argocd-cm-patch.yaml DeploymentResource Lua script drifted from resource_customizations/radapp.io/DeploymentResource/health.lua")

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
		"argocd-values.yaml DeploymentTemplate Lua script drifted from resource_customizations/radapp.io/DeploymentTemplate/health.lua")
	require.Equal(t, drLua, strings.TrimSpace(values.Configs.CM["resource.customizations.health.radapp.io_DeploymentResource"]),
		"argocd-values.yaml DeploymentResource Lua script drifted from resource_customizations/radapp.io/DeploymentResource/health.lua")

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
						Name    string   `yaml:"name"`
						Image   string   `yaml:"image"`
						Command []string `yaml:"command"`
					} `yaml:"containers"`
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
}

func Test_DeploymentTemplate_Health(t *testing.T) {
	t.Parallel()

	baseDir := filepath.Join("resource_customizations", "radapp.io", "DeploymentTemplate")
	suiteBytes, err := os.ReadFile(filepath.Join(baseDir, "health_test.yaml"))
	require.NoError(t, err)

	var suite healthTestSuite
	require.NoError(t, yaml.Unmarshal(suiteBytes, &suite))
	require.NotEmpty(t, suite.Tests)

	argocdBin, _ := exec.LookPath("argocd")

	for _, tc := range suite.Tests {
		t.Run(tc.InputPath, func(t *testing.T) {
			t.Parallel()

			fixturePath := filepath.Join(baseDir, tc.InputPath)
			raw, err := os.ReadFile(fixturePath)
			require.NoError(t, err)

			var dt radappiov1alpha3.DeploymentTemplate
			require.NoError(t, sigsyaml.Unmarshal(raw, &dt))

			got := evaluateDeploymentTemplateHealth(&dt)
			require.Equal(t, tc.HealthStatus, got)

			if argocdBin != "" && dt.DeletionTimestamp == nil {
				cliGot := runArgoCDHealthCLI(t, argocdBin, fixturePath)
				require.Equal(t, tc.HealthStatus, cliGot)
			}
		})
	}
}

func Test_DeploymentResource_Health(t *testing.T) {
	t.Parallel()

	baseDir := filepath.Join("resource_customizations", "radapp.io", "DeploymentResource")
	suiteBytes, err := os.ReadFile(filepath.Join(baseDir, "health_test.yaml"))
	require.NoError(t, err)

	var suite healthTestSuite
	require.NoError(t, yaml.Unmarshal(suiteBytes, &suite))
	require.NotEmpty(t, suite.Tests)

	argocdBin, _ := exec.LookPath("argocd")

	for _, tc := range suite.Tests {
		t.Run(tc.InputPath, func(t *testing.T) {
			t.Parallel()

			fixturePath := filepath.Join(baseDir, tc.InputPath)
			raw, err := os.ReadFile(fixturePath)
			require.NoError(t, err)

			var dr radappiov1alpha3.DeploymentResource
			require.NoError(t, sigsyaml.Unmarshal(raw, &dr))

			got := evaluateDeploymentResourceHealth(&dr)
			require.Equal(t, tc.HealthStatus, got)

			if argocdBin != "" && dr.DeletionTimestamp == nil {
				cliGot := runArgoCDHealthCLI(t, argocdBin, fixturePath)
				require.Equal(t, tc.HealthStatus, cliGot)
			}
		})
	}
}

// evaluateDeploymentTemplateHealth mirrors resource_customizations/radapp.io/DeploymentTemplate/health.lua.
func evaluateDeploymentTemplateHealth(obj *radappiov1alpha3.DeploymentTemplate) healthStatus {
	if obj.DeletionTimestamp != nil {
		return healthStatus{
			Status:  "Progressing",
			Message: "Deleting Radius deployment template",
		}
	}

	st := obj.Status
	if st.ObservedGeneration == 0 || st.ObservedGeneration < obj.Generation {
		return healthStatus{
			Status:  "Progressing",
			Message: "Waiting for Radius to pick up this revision",
		}
	}

	n := 0
	if st.Coordinator != nil && st.Coordinator.Outputs != nil {
		n = len(st.Coordinator.Outputs)
	} else if st.OutputResources != nil {
		n = len(st.OutputResources)
	}

	rev := fmt.Sprintf("generation %d", st.ObservedGeneration)
	if srcRev := obj.Annotations["radapp.io/source-revision"]; srcRev != "" {
		rev = srcRev
	}

	errMsg := ""
	if st.Coordinator != nil && st.Coordinator.Message != "" {
		errMsg = ": " + st.Coordinator.Message
	}

	switch st.Phrase {
	case radappiov1alpha3.DeploymentTemplatePhraseReady:
		return healthStatus{
			Status:  "Healthy",
			Message: fmt.Sprintf("Ready (%s): %d outputs provisioned", rev, n),
		}
	case radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup:
		return healthStatus{
			Status:  "Progressing",
			Message: fmt.Sprintf("Cleaning up removed resources (%s)%s", rev, errMsg),
		}
	case radappiov1alpha3.DeploymentTemplatePhraseUpdating:
		return healthStatus{
			Status:  "Progressing",
			Message: fmt.Sprintf("Deploying revision %s%s", rev, errMsg),
		}
	case radappiov1alpha3.DeploymentTemplatePhraseFailed:
		return healthStatus{
			Status:  "Degraded",
			Message: fmt.Sprintf("Failed (%s)%s", rev, errMsg),
		}
	case radappiov1alpha3.DeploymentTemplatePhraseDeleting, radappiov1alpha3.DeploymentTemplatePhraseDeleted:
		return healthStatus{
			Status:  "Progressing",
			Message: "Deleting Radius deployment template" + errMsg,
		}
	default:
		return healthStatus{
			Status:  "Progressing",
			Message: fmt.Sprintf("Radius is %s%s", st.Phrase, errMsg),
		}
	}
}

// evaluateDeploymentResourceHealth mirrors resource_customizations/radapp.io/DeploymentResource/health.lua.
func evaluateDeploymentResourceHealth(obj *radappiov1alpha3.DeploymentResource) healthStatus {
	if obj.DeletionTimestamp != nil {
		return healthStatus{
			Status:  "Progressing",
			Message: "Cleanup in progress: removed from the desired template",
		}
	}

	st := obj.Status
	if st.Phrase == "" {
		return healthStatus{
			Status:  "Progressing",
			Message: "Waiting for Radius",
		}
	}

	if st.Phrase == radappiov1alpha3.DeploymentResourcePhraseDeleting || st.Phrase == radappiov1alpha3.DeploymentResourcePhraseDeleted {
		return healthStatus{
			Status:  "Progressing",
			Message: "Cleanup in progress: removed from the desired template",
		}
	}

	if rev := obj.Annotations["radapp.io/deploying-generation"]; rev != "" {
		return healthStatus{
			Status:  "Progressing",
			Message: "Deploying revision " + rev,
		}
	}

	switch st.Phrase {
	case radappiov1alpha3.DeploymentResourcePhraseReady:
		return healthStatus{
			Status:  "Healthy",
			Message: "Output provisioned (not runtime health)",
		}
	case radappiov1alpha3.DeploymentResourcePhraseFailed:
		return healthStatus{
			Status:  "Degraded",
			Message: "Radius operation failed",
		}
	default:
		return healthStatus{
			Status:  "Progressing",
			Message: "Radius is " + string(st.Phrase),
		}
	}
}

func runArgoCDHealthCLI(t *testing.T, argocdBin, fixturePath string) healthStatus {
	t.Helper()

	cmd := exec.Command(argocdBin, "admin", "settings", "resource-overrides", "health", fixturePath, "--argocd-cm-path", "argocd-cm-patch.yaml")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	require.NoError(t, err, "argocd CLI failed for %s: %s", fixturePath, stderr.String())

	var got healthStatus
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		if after, ok := strings.CutPrefix(line, "STATUS: "); ok {
			got.Status = strings.TrimSpace(after)
		} else if after, ok := strings.CutPrefix(line, "MESSAGE: "); ok {
			got.Message = strings.TrimSpace(after)
		}
	}
	return got
}

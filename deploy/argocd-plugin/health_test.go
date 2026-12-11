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
	lua "github.com/yuin/gopher-lua"
	"go.yaml.in/yaml/v3"
)

const (
	deploymentTemplateHealthKey = "resource.customizations.health.radapp.io_DeploymentTemplate"
	deploymentResourceHealthKey = "resource.customizations.health.radapp.io_DeploymentResource"
)

type healthResult struct {
	Status  string
	Message string
}

// loadHealthScripts returns the Lua health script for the given argocd-cm key from each shipped configuration file.
func loadHealthScripts(t *testing.T, key string) map[string]string {
	t.Helper()

	cmPatchBytes, err := os.ReadFile("argocd-cm-patch.yaml")
	require.NoError(t, err)
	var cmPatch struct {
		Data map[string]string `yaml:"data"`
	}
	require.NoError(t, yaml.Unmarshal(cmPatchBytes, &cmPatch))

	valuesBytes, err := os.ReadFile("argocd-values.yaml")
	require.NoError(t, err)
	var values struct {
		Configs struct {
			CM map[string]string `yaml:"cm"`
		} `yaml:"configs"`
	}
	require.NoError(t, yaml.Unmarshal(valuesBytes, &values))

	scripts := map[string]string{
		"argocd-cm-patch.yaml": cmPatch.Data[key],
		"argocd-values.yaml":   values.Configs.CM[key],
	}
	for file, script := range scripts {
		require.NotEmpty(t, script, "%s is missing %s", file, key)
	}
	return scripts
}

// runHealthScript executes an Argo CD Lua health script the same way Argo CD does: the resource is exposed as
// the global "obj" and the script returns a table with "status" and "message" fields.
func runHealthScript(t *testing.T, script string, objYAML string) healthResult {
	t.Helper()

	var obj map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(objYAML), &obj))

	L := lua.NewState()
	defer L.Close()
	L.SetGlobal("obj", toLuaValue(t, L, obj))
	require.NoError(t, L.DoString(script))

	hs, ok := L.Get(-1).(*lua.LTable)
	require.True(t, ok, "health script must return a table")
	return healthResult{
		Status:  lua.LVAsString(hs.RawGetString("status")),
		Message: lua.LVAsString(hs.RawGetString("message")),
	}
}

func toLuaValue(t *testing.T, L *lua.LState, v any) lua.LValue {
	t.Helper()

	switch v := v.(type) {
	case nil:
		return lua.LNil
	case string:
		return lua.LString(v)
	case bool:
		return lua.LBool(v)
	case int:
		return lua.LNumber(v)
	case float64:
		return lua.LNumber(v)
	case []any:
		tbl := L.NewTable()
		for _, item := range v {
			tbl.Append(toLuaValue(t, L, item))
		}
		return tbl
	case map[string]any:
		tbl := L.NewTable()
		for key, item := range v {
			tbl.RawSetString(key, toLuaValue(t, L, item))
		}
		return tbl
	default:
		require.FailNow(t, "unsupported YAML value", "%T", v)
		return lua.LNil
	}
}

type healthCase struct {
	name string
	obj  string
	want healthResult
}

func runHealthCases(t *testing.T, key string, tests []healthCase) {
	t.Helper()

	scripts := loadHealthScripts(t, key)
	for file, script := range scripts {
		for _, tt := range tests {
			t.Run(file+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				require.Equal(t, tt.want, runHealthScript(t, script, tt.obj))
			})
		}
	}
}

func Test_ArgoCDHealthCustomizations_DeploymentTemplateCases(t *testing.T) {
	t.Parallel()

	runHealthCases(t, deploymentTemplateHealthKey, []healthCase{
		{
			name: "missing status reports Progressing",
			obj: `
metadata:
  generation: 1
`,
			want: healthResult{Status: "Progressing", Message: "Waiting for Radius to pick up this revision"},
		},
		{
			name: "generation lag reports Progressing",
			obj: `
metadata:
  generation: 3
status:
  phrase: Ready
  observedGeneration: 2
`,
			want: healthResult{Status: "Progressing", Message: "Waiting for Radius to pick up this revision"},
		},
		{
			name: "Failed from prior generation with newer generation pending reports Progressing",
			obj: `
metadata:
  generation: 2
status:
  phrase: Failed
  observedGeneration: 1
  coordinator:
    message: prior failure
`,
			want: healthResult{Status: "Progressing", Message: "Waiting for Radius to pick up this revision"},
		},
		{
			name: "Failed before observedGeneration advances reports Degraded",
			obj: `
metadata:
  generation: 1
status:
  phrase: Failed
  coordinator:
    message: invalid template JSON
`,
			want: healthResult{Status: "Degraded", Message: "Failed (generation 0): invalid template JSON"},
		},
		{
			name: "invalid update after a successful deploy reports Degraded",
			obj: `
metadata:
  generation: 2
  annotations:
    radapp.io/source-revision: def5678
status:
  phrase: Failed
  observedGeneration: 2
  outputResources:
    - a
  coordinator:
    message: "invalid template: unexpected end of JSON input"
    outputs:
      - id: a
`,
			want: healthResult{Status: "Degraded", Message: "Failed (def5678): invalid template: unexpected end of JSON input"},
		},
		{
			name: "deletionTimestamp with active delete reports Progressing",
			obj: `
metadata:
  generation: 2
  deletionTimestamp: "2026-03-30T00:00:00Z"
status:
  phrase: Deleting
  observedGeneration: 2
`,
			want: healthResult{Status: "Progressing", Message: "Deleting Radius deployment template"},
		},
		{
			name: "deletionTimestamp combined with Failed reports Degraded",
			obj: `
metadata:
  generation: 2
  deletionTimestamp: "2026-03-30T00:00:00Z"
  annotations:
    radapp.io/source-revision: abc1234
status:
  phrase: Failed
  observedGeneration: 2
  coordinator:
    message: DELETE outcome is uncertain
`,
			want: healthResult{Status: "Degraded", Message: "Failed (abc1234): DELETE outcome is uncertain"},
		},
		{
			name: "Ready with source-revision annotation and coordinator outputs",
			obj: `
metadata:
  generation: 2
  annotations:
    radapp.io/source-revision: abc1234
status:
  phrase: Ready
  observedGeneration: 2
  coordinator:
    outputs:
      - id: a
      - id: b
`,
			want: healthResult{Status: "Healthy", Message: "Ready (abc1234): 2 outputs provisioned"},
		},
		{
			name: "Ready falls back to outputResources count",
			obj: `
metadata:
  generation: 2
status:
  phrase: Ready
  observedGeneration: 2
  outputResources:
    - a
    - b
    - c
`,
			want: healthResult{Status: "Healthy", Message: "Ready (generation 2): 3 outputs provisioned"},
		},
		{
			name: "ReadyPendingCleanup",
			obj: `
metadata:
  generation: 2
status:
  phrase: ReadyPendingCleanup
  observedGeneration: 2
`,
			want: healthResult{Status: "Progressing", Message: "Cleaning up removed resources (generation 2)"},
		},
		{
			name: "Updating",
			obj: `
metadata:
  generation: 2
status:
  phrase: Updating
  observedGeneration: 2
`,
			want: healthResult{Status: "Progressing", Message: "Deploying revision generation 2"},
		},
		{
			name: "Failed on current generation",
			obj: `
metadata:
  generation: 2
status:
  phrase: Failed
  observedGeneration: 2
  coordinator:
    message: "DeploymentFailed: container crash"
`,
			want: healthResult{Status: "Degraded", Message: "Failed (generation 2): DeploymentFailed: container crash"},
		},
		{
			name: "Deleting phrase without deletionTimestamp",
			obj: `
metadata:
  generation: 2
status:
  phrase: Deleting
  observedGeneration: 2
`,
			want: healthResult{Status: "Progressing", Message: "Deleting Radius deployment template"},
		},
		{
			name: "Deleted phrase reports Progressing",
			obj: `
metadata:
  generation: 2
status:
  phrase: Deleted
  observedGeneration: 2
`,
			want: healthResult{Status: "Progressing", Message: "Deleting Radius deployment template"},
		},
		{
			name: "unknown phrase reports Progressing",
			obj: `
metadata:
  generation: 2
status:
  phrase: Pending
  observedGeneration: 2
`,
			want: healthResult{Status: "Progressing", Message: "Radius is Pending"},
		},
	})
}

func Test_ArgoCDHealthCustomizations_DeploymentResourceCases(t *testing.T) {
	t.Parallel()

	runHealthCases(t, deploymentResourceHealthKey, []healthCase{
		{
			name: "missing status reports Progressing",
			obj: `
metadata:
  generation: 1
`,
			want: healthResult{Status: "Progressing", Message: "Waiting for Radius"},
		},
		{
			name: "Ready reports Healthy",
			obj: `
status:
  phrase: Ready
`,
			want: healthResult{Status: "Healthy", Message: "Output provisioned (not runtime health)"},
		},
		{
			name: "Ready with deploying-generation annotation reports Progressing",
			obj: `
metadata:
  annotations:
    radapp.io/deploying-generation: "4"
status:
  phrase: Ready
`,
			want: healthResult{Status: "Progressing", Message: "Deploying revision 4"},
		},
		{
			name: "Updating reports Progressing",
			obj: `
status:
  phrase: Updating
`,
			want: healthResult{Status: "Progressing", Message: "Radius is Updating"},
		},
		{
			name: "Failed reports Degraded",
			obj: `
status:
  phrase: Failed
`,
			want: healthResult{Status: "Degraded", Message: "Radius operation failed"},
		},
		{
			name: "Deleting phrase reports Progressing",
			obj: `
status:
  phrase: Deleting
`,
			want: healthResult{Status: "Progressing", Message: "Cleanup in progress: removed from the desired template"},
		},
		{
			name: "Deleted phrase reports Progressing",
			obj: `
status:
  phrase: Deleted
`,
			want: healthResult{Status: "Progressing", Message: "Cleanup in progress: removed from the desired template"},
		},
		{
			name: "deletionTimestamp with Ready reports Progressing",
			obj: `
metadata:
  deletionTimestamp: "2026-03-30T00:00:00Z"
status:
  phrase: Ready
`,
			want: healthResult{Status: "Progressing", Message: "Cleanup in progress: removed from the desired template"},
		},
		{
			name: "deletionTimestamp combined with Failed reports Degraded",
			obj: `
metadata:
  deletionTimestamp: "2026-03-30T00:00:00Z"
status:
  phrase: Failed
`,
			want: healthResult{Status: "Degraded", Message: "Radius operation failed"},
		},
	})
}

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

	dtLua := strings.TrimSpace(cmPatch.Data[deploymentTemplateHealthKey])
	drLua := strings.TrimSpace(cmPatch.Data[deploymentResourceHealthKey])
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
	require.Equal(t, dtLua, strings.TrimSpace(values.Configs.CM[deploymentTemplateHealthKey]),
		"argocd-values.yaml DeploymentTemplate Lua script drifted from argocd-cm-patch.yaml")
	require.Equal(t, drLua, strings.TrimSpace(values.Configs.CM[deploymentResourceHealthKey]),
		"argocd-values.yaml DeploymentResource Lua script drifted from argocd-cm-patch.yaml")

	require.Len(t, values.RepoServer.ExtraContainers, 1)
	sidecar := values.RepoServer.ExtraContainers[0]
	require.Equal(t, "radius-bicep", sidecar.Name)
	require.Equal(t, "ghcr.io/radius-project/argocd-plugin:edge", sidecar.Image)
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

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
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

type healthResult struct {
	Status  string
	Message string
}

type objMetadata struct {
	Generation        int64             `yaml:"generation"`
	DeletionTimestamp string            `yaml:"deletionTimestamp"`
	Annotations       map[string]string `yaml:"annotations"`
}

type coordinatorOutput struct {
	ID    string `yaml:"id"`
	State string `yaml:"state"`
}

type coordinatorStatus struct {
	Phase   string              `yaml:"phase"`
	Message string              `yaml:"message"`
	Outputs []coordinatorOutput `yaml:"outputs"`
}

type dtStatus struct {
	Phrase             string             `yaml:"phrase"`
	ObservedGeneration int64              `yaml:"observedGeneration"`
	OutputResources    []string           `yaml:"outputResources"`
	Coordinator        *coordinatorStatus `yaml:"coordinator"`
}

type dtObj struct {
	Metadata *objMetadata `yaml:"metadata"`
	Status   *dtStatus    `yaml:"status"`
}

type drStatus struct {
	Phrase string `yaml:"phrase"`
}

type drObj struct {
	Metadata *objMetadata `yaml:"metadata"`
	Status   *drStatus    `yaml:"status"`
}

func evalDeploymentTemplateHealth(obj dtObj) healthResult {
	st := obj.Status
	var obsGen int64
	if st != nil {
		obsGen = st.ObservedGeneration
	}

	rev := fmt.Sprintf("generation %d", obsGen)
	if obj.Metadata != nil && obj.Metadata.Annotations != nil {
		if srcRev := obj.Metadata.Annotations["radapp.io/source-revision"]; srcRev != "" {
			rev = srcRev
		}
	}

	errMsg := ""
	if st != nil && st.Coordinator != nil && st.Coordinator.Message != "" {
		errMsg = ": " + st.Coordinator.Message
	}

	if obj.Metadata != nil && obj.Metadata.DeletionTimestamp != "" {
		if st != nil && st.Phrase == "Failed" {
			return healthResult{Status: "Degraded", Message: "Failed (" + rev + ")" + errMsg}
		}
		return healthResult{Status: "Progressing", Message: "Deleting Radius deployment template" + errMsg}
	}

	var gen int64
	if obj.Metadata != nil {
		gen = obj.Metadata.Generation
	}

	if st == nil || st.ObservedGeneration == 0 {
		if st != nil && st.Phrase == "Failed" {
			return healthResult{Status: "Degraded", Message: "Failed (" + rev + ")" + errMsg}
		}
		return healthResult{Status: "Progressing", Message: "Waiting for Radius to pick up this revision"}
	}

	if st.ObservedGeneration < gen {
		return healthResult{Status: "Progressing", Message: "Waiting for Radius to pick up this revision"}
	}

	n := 0
	if st.Coordinator != nil && st.Coordinator.Outputs != nil {
		n = len(st.Coordinator.Outputs)
	} else if st.OutputResources != nil {
		n = len(st.OutputResources)
	}

	switch st.Phrase {
	case "Ready":
		return healthResult{Status: "Healthy", Message: fmt.Sprintf("Ready (%s): %d outputs provisioned", rev, n)}
	case "ReadyPendingCleanup":
		return healthResult{Status: "Progressing", Message: "Cleaning up removed resources (" + rev + ")" + errMsg}
	case "Updating":
		return healthResult{Status: "Progressing", Message: "Deploying revision " + rev + errMsg}
	case "Failed":
		return healthResult{Status: "Degraded", Message: "Failed (" + rev + ")" + errMsg}
	case "Deleting", "Deleted":
		return healthResult{Status: "Progressing", Message: "Deleting Radius deployment template" + errMsg}
	default:
		return healthResult{Status: "Progressing", Message: "Radius is " + st.Phrase + errMsg}
	}
}

func evalDeploymentResourceHealth(obj drObj) healthResult {
	st := obj.Status
	if obj.Metadata != nil && obj.Metadata.DeletionTimestamp != "" {
		if st != nil && st.Phrase == "Failed" {
			return healthResult{Status: "Degraded", Message: "Radius operation failed"}
		}
		return healthResult{Status: "Progressing", Message: "Cleanup in progress: removed from the desired template"}
	}

	if st == nil || st.Phrase == "" {
		return healthResult{Status: "Progressing", Message: "Waiting for Radius"}
	}

	if st.Phrase == "Deleting" || st.Phrase == "Deleted" {
		return healthResult{Status: "Progressing", Message: "Cleanup in progress: removed from the desired template"}
	}

	if obj.Metadata != nil && obj.Metadata.Annotations != nil {
		if rev := obj.Metadata.Annotations["radapp.io/deploying-generation"]; rev != "" {
			return healthResult{Status: "Progressing", Message: "Deploying revision " + rev}
		}
	}

	switch st.Phrase {
	case "Ready":
		return healthResult{Status: "Healthy", Message: "Output provisioned (not runtime health)"}
	case "Failed":
		return healthResult{Status: "Degraded", Message: "Radius operation failed"}
	default:
		return healthResult{Status: "Progressing", Message: "Radius is " + st.Phrase}
	}
}

func Test_ArgoCDHealthCustomizations_DeploymentTemplateCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		obj  dtObj
		want healthResult
	}{
		{
			name: "missing status reports Progressing",
			obj:  dtObj{Metadata: &objMetadata{Generation: 1}},
			want: healthResult{Status: "Progressing", Message: "Waiting for Radius to pick up this revision"},
		},
		{
			name: "generation lag reports Progressing",
			obj: dtObj{
				Metadata: &objMetadata{Generation: 3},
				Status:   &dtStatus{Phrase: "Ready", ObservedGeneration: 2},
			},
			want: healthResult{Status: "Progressing", Message: "Waiting for Radius to pick up this revision"},
		},
		{
			name: "Failed from prior generation with newer generation pending reports Progressing",
			obj: dtObj{
				Metadata: &objMetadata{Generation: 2},
				Status: &dtStatus{
					Phrase:             "Failed",
					ObservedGeneration: 1,
					Coordinator:        &coordinatorStatus{Message: "prior failure"},
				},
			},
			want: healthResult{Status: "Progressing", Message: "Waiting for Radius to pick up this revision"},
		},
		{
			name: "Failed before observedGeneration advances reports Degraded",
			obj: dtObj{
				Metadata: &objMetadata{Generation: 1},
				Status: &dtStatus{
					Phrase:             "Failed",
					ObservedGeneration: 0,
					Coordinator:        &coordinatorStatus{Message: "invalid template JSON"},
				},
			},
			want: healthResult{Status: "Degraded", Message: "Failed (generation 0): invalid template JSON"},
		},
		{
			name: "deletionTimestamp with active delete reports Progressing",
			obj: dtObj{
				Metadata: &objMetadata{Generation: 2, DeletionTimestamp: "2026-03-30T00:00:00Z"},
				Status:   &dtStatus{Phrase: "Deleting", ObservedGeneration: 2},
			},
			want: healthResult{Status: "Progressing", Message: "Deleting Radius deployment template"},
		},
		{
			name: "deletionTimestamp combined with Failed reports Degraded",
			obj: dtObj{
				Metadata: &objMetadata{
					Generation:        2,
					DeletionTimestamp: "2026-03-30T00:00:00Z",
					Annotations:       map[string]string{"radapp.io/source-revision": "abc1234"},
				},
				Status: &dtStatus{
					Phrase:             "Failed",
					ObservedGeneration: 2,
					Coordinator:        &coordinatorStatus{Message: "DELETE outcome is uncertain"},
				},
			},
			want: healthResult{Status: "Degraded", Message: "Failed (abc1234): DELETE outcome is uncertain"},
		},
		{
			name: "Ready with source-revision annotation and coordinator outputs",
			obj: dtObj{
				Metadata: &objMetadata{
					Generation:  2,
					Annotations: map[string]string{"radapp.io/source-revision": "abc1234"},
				},
				Status: &dtStatus{
					Phrase:             "Ready",
					ObservedGeneration: 2,
					Coordinator: &coordinatorStatus{
						Outputs: []coordinatorOutput{{ID: "a"}, {ID: "b"}},
					},
				},
			},
			want: healthResult{Status: "Healthy", Message: "Ready (abc1234): 2 outputs provisioned"},
		},
		{
			name: "ReadyPendingCleanup",
			obj: dtObj{
				Metadata: &objMetadata{Generation: 2},
				Status:   &dtStatus{Phrase: "ReadyPendingCleanup", ObservedGeneration: 2},
			},
			want: healthResult{Status: "Progressing", Message: "Cleaning up removed resources (generation 2)"},
		},
		{
			name: "Updating",
			obj: dtObj{
				Metadata: &objMetadata{Generation: 2},
				Status:   &dtStatus{Phrase: "Updating", ObservedGeneration: 2},
			},
			want: healthResult{Status: "Progressing", Message: "Deploying revision generation 2"},
		},
		{
			name: "Failed on current generation",
			obj: dtObj{
				Metadata: &objMetadata{Generation: 2},
				Status: &dtStatus{
					Phrase:             "Failed",
					ObservedGeneration: 2,
					Coordinator:        &coordinatorStatus{Message: "DeploymentFailed: container crash"},
				},
			},
			want: healthResult{Status: "Degraded", Message: "Failed (generation 2): DeploymentFailed: container crash"},
		},
		{
			name: "Deleting phrase without deletionTimestamp",
			obj: dtObj{
				Metadata: &objMetadata{Generation: 2},
				Status:   &dtStatus{Phrase: "Deleting", ObservedGeneration: 2},
			},
			want: healthResult{Status: "Progressing", Message: "Deleting Radius deployment template"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, evalDeploymentTemplateHealth(tt.obj))
		})
	}
}

func Test_ArgoCDHealthCustomizations_DeploymentResourceCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		obj  drObj
		want healthResult
	}{
		{
			name: "missing status reports Progressing",
			obj:  drObj{Metadata: &objMetadata{Generation: 1}},
			want: healthResult{Status: "Progressing", Message: "Waiting for Radius"},
		},
		{
			name: "Ready reports Healthy",
			obj:  drObj{Status: &drStatus{Phrase: "Ready"}},
			want: healthResult{Status: "Healthy", Message: "Output provisioned (not runtime health)"},
		},
		{
			name: "Ready with deploying-generation annotation reports Progressing",
			obj: drObj{
				Metadata: &objMetadata{Annotations: map[string]string{"radapp.io/deploying-generation": "4"}},
				Status:   &drStatus{Phrase: "Ready"},
			},
			want: healthResult{Status: "Progressing", Message: "Deploying revision 4"},
		},
		{
			name: "Updating reports Progressing",
			obj:  drObj{Status: &drStatus{Phrase: "Updating"}},
			want: healthResult{Status: "Progressing", Message: "Radius is Updating"},
		},
		{
			name: "Failed reports Degraded",
			obj:  drObj{Status: &drStatus{Phrase: "Failed"}},
			want: healthResult{Status: "Degraded", Message: "Radius operation failed"},
		},
		{
			name: "Deleting phrase reports Progressing",
			obj:  drObj{Status: &drStatus{Phrase: "Deleting"}},
			want: healthResult{Status: "Progressing", Message: "Cleanup in progress: removed from the desired template"},
		},
		{
			name: "deletionTimestamp with Ready reports Progressing",
			obj: drObj{
				Metadata: &objMetadata{DeletionTimestamp: "2026-03-30T00:00:00Z"},
				Status:   &drStatus{Phrase: "Ready"},
			},
			want: healthResult{Status: "Progressing", Message: "Cleanup in progress: removed from the desired template"},
		},
		{
			name: "deletionTimestamp combined with Failed reports Degraded",
			obj: drObj{
				Metadata: &objMetadata{DeletionTimestamp: "2026-03-30T00:00:00Z"},
				Status:   &drStatus{Phrase: "Failed"},
			},
			want: healthResult{Status: "Degraded", Message: "Radius operation failed"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, evalDeploymentResourceHealth(tt.obj))
		})
	}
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

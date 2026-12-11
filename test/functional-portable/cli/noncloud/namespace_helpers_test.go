/*
Copyright 2023 The Radius Authors.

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

package resource_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/rp"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func newCLIWithoutDefaultEnvironment(t *testing.T, options rp.RPTestOptions) *radcli.CLI {
	t.Helper()

	tempConfigFile, err := os.CreateTemp(t.TempDir(), "rad-test-config-*.yaml")
	require.NoError(t, err, "Failed to create temp config file")

	configYAML := fmt.Sprintf(`workspaces:
        default: test-workspace
        items:
          test-workspace:
            connection:
              kind: %v
              context: %v
        `, options.Workspace.Connection["kind"], options.Workspace.Connection["context"])

	_, err = tempConfigFile.WriteString(configYAML)
	require.NoError(t, err, "Failed to write config file")
	err = tempConfigFile.Close()
	require.NoError(t, err, "Failed to close config file")

	return radcli.NewCLI(t, tempConfigFile.Name())
}

// createEnvironmentNamespace creates namespace for the Radius.Core environment environmentID and
// binds the environment's template identity there in dryRun and enforce, which enforce requires
// before the environment can claim a namespace Radius did not create.
func createEnvironmentNamespace(ctx context.Context, t *testing.T, options rp.RPTestOptions, namespace, environmentID string) {
	t.Helper()

	client, err := rp.DeploymentTargetK8sClient(options)
	require.NoError(t, err, "failed to build deployment-target Kubernetes client")
	require.NoError(t, rp.PrepareEnvironmentNamespace(ctx, client, namespace, environmentID), "failed to prepare namespace %s", namespace)
}

// radiusCoreEnvironmentID returns the ID of Radius.Core environment name in resource group group
// of the local plane.
func radiusCoreEnvironmentID(group, name string) string {
	return fmt.Sprintf("/planes/radius/local/resourceGroups/%s/providers/Radius.Core/environments/%s", group, name)
}

func deleteKubernetesNamespace(ctx context.Context, t *testing.T, options rp.RPTestOptions, namespace string) {
	t.Helper()

	client, err := rp.DeploymentTargetK8sClient(options)
	if err != nil {
		t.Logf("Warning: Failed to build deployment-target Kubernetes client: %v", err)
		return
	}

	err = client.CoreV1().Namespaces().Delete(ctx, namespace, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Logf("Warning: Failed to delete namespace %s: %v", namespace, err)
	}
}

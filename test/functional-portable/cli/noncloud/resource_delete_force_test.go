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
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/clients_new/generated"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/testutil"
	"github.com/stretchr/testify/require"
)

const (
	// radiusAPIVersion is the API version Radius.Core and Radius.Compute resources are served at.
	radiusAPIVersion = "2025-08-01-preview"
	// resourceDeleteForceTimeout bounds the test and its cleanup.
	resourceDeleteForceTimeout = 10 * time.Minute
	// resourceDeleteForceAttempts bounds retries of a forced delete that raced the running create.
	resourceDeleteForceAttempts = 3
)

// Test_ResourceDeleteForce verifies that `rad resource delete --force` removes a resource stuck in a
// non-terminal provisioning state, which an unforced delete refuses. Under authorization enforce, the
// forced delete is admitted only because UCP binds force=true into the approved operation input.
func Test_ResourceDeleteForce(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), resourceDeleteForceTimeout)
	t.Cleanup(cancel)

	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	// Both the group and the namespace must be unique: namespaces are unique across the plane, and
	// a rerun must never deploy into a namespace the previous run's cleanup is still terminating.
	unique := time.Now().Unix()
	groupName := fmt.Sprintf("test-resource-delete-force-%d", unique)
	namespace := fmt.Sprintf("resource-delete-force-%d", unique)
	envName := "resource-delete-force-env"
	appName := "resource-delete-force-app"
	containerName := "resource-delete-force-ctnr"
	const containerType = "Radius.Compute/containers"

	// t.Cleanup is LIFO, so the namespace is removed after the group.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), resourceDeleteForceTimeout) //nolint:usetesting
		defer cleanupCancel()
		deleteKubernetesNamespace(cleanupCtx, t, options, namespace)
	})
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), resourceDeleteForceTimeout) //nolint:usetesting
		defer cleanupCancel()
		_ = cli.GroupDelete(cleanupCtx, groupName, radcli.DeleteOptions{Confirm: true})
	})

	require.NoError(t, cli.GroupCreate(ctx, groupName), "failed to create resource group")
	createEnvironmentNamespace(ctx, t, options, namespace, radiusCoreEnvironmentID(groupName, envName))

	cwd, err := os.Getwd()
	require.NoError(t, err)
	templateFilePath := filepath.Join(cwd, "testdata/resource-delete-force.bicep")
	require.NoError(t, cli.DeployWithGroup(ctx, templateFilePath, "", "", groupName,
		testutil.GetMagpieImage(),
		testutil.GetTerraformRecipeModuleServerURL(),
		"namespace="+namespace,
	), "failed to deploy recipe pack, environment and application")

	scope := "planes/radius/local/resourceGroups/" + groupName
	clientOptions := *options.ManagementClient.(*clients.UCPApplicationsManagementClient).ClientOptions
	clientOptions.APIVersion = radiusAPIVersion
	client, err := generated.NewGenericResourcesClient(containerType, scope, &aztoken.AnonymousCredential{}, &clientOptions)
	require.NoError(t, err)

	// The environment's containers recipe deploys a Deployment that never becomes ready, so the PUT
	// operation stays in a non-terminal state while Terraform waits for the rollout. The poller is
	// not awaited: the operation must still be running when the delete is attempted.
	_, err = client.BeginCreateOrUpdate(ctx, containerName, generated.GenericResource{
		Location: to.Ptr("global"),
		Properties: map[string]any{
			"environment": "/" + scope + "/providers/Radius.Core/environments/" + envName,
			"application": "/" + scope + "/providers/Radius.Core/applications/" + appName,
			"containers": map[string]any{
				"app": map[string]any{
					"image": strings.TrimPrefix(testutil.GetMagpieImage(), "magpieimage="),
				},
			},
		},
	}, nil)
	require.NoError(t, err, "failed to start container create")

	require.Eventually(t, func() bool {
		resource, err := client.Get(ctx, containerName, nil)
		if err != nil {
			return false
		}
		state, _ := resource.Properties["provisioningState"].(string)
		return state == "Updating"
	}, 2*time.Minute, 2*time.Second, "container never reached provisioning state Updating")

	out, err := cli.RunCommand(ctx, []string{"resource", "delete", containerType, containerName, "--group", groupName, "--yes"})
	require.Error(t, err, "an unforced delete of a resource in progress should fail: %s", out)
	require.Contains(t, out, "in progress state", "unexpected unforced delete output")

	// The forced delete is admitted while the create is still running. Its Terraform destroy waits for
	// the create's state lock, and the two operations' saves can then race on the resource's ETag,
	// failing the delete with a concurrency conflict. Retry that, but never an authorization denial.
	deleted := false
	for attempt := 1; attempt <= resourceDeleteForceAttempts && !deleted; attempt++ {
		out, err = cli.RunCommand(ctx, []string{"resource", "delete", containerType, containerName, "--group", groupName, "--force", "--yes"})
		require.NotContainsf(t, out, v1.CodeOperationInputMismatch, "forced delete attempt %d was denied", attempt)
		if err == nil {
			require.Contains(t, out, containerType+"/"+containerName+" deleted")
			deleted = true
			continue
		}
		require.Containsf(t, out, "concurrency conflict", "forced delete attempt %d failed: %s", attempt, out)
		t.Logf("forced delete attempt %d raced the running create; retrying: %s", attempt, out)
	}
	require.True(t, deleted, "forced delete did not succeed in %d attempts", resourceDeleteForceAttempts)

	_, err = client.Get(ctx, containerName, nil)
	require.Truef(t, clients.Is404Error(err), "container should be gone after forced delete, got: %v", err)
}

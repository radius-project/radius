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

	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/clients_new/generated"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/testutil"
	"github.com/stretchr/testify/require"
)

// Test_ResourceDeleteForce verifies that `rad resource delete --force` removes a resource stuck in a
// non-terminal provisioning state, which an unforced delete refuses. Under authorization enforce, the
// forced delete is admitted only because UCP binds force=true into the approved operation input.
func Test_ResourceDeleteForce(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	// The namespace is unique like the group, so a rerun never deploys into a namespace that the
	// previous run's cleanup is still terminating.
	unique := time.Now().Unix()
	groupName := fmt.Sprintf("test-resource-delete-force-%d", unique)
	envNamespace := fmt.Sprintf("resource-delete-force-%d", unique)
	appName := "resource-delete-force-app"
	containerName := "resource-delete-force-ctnr"
	const containerType = "Applications.Core/containers"

	t.Cleanup(func() {
		// Use a fresh context because t.Context() is cancelled before cleanup runs.
		cleanupCtx := context.Background() //nolint:usetesting
		_ = cli.GroupDelete(cleanupCtx, groupName, radcli.DeleteOptions{Confirm: true})
		// The forced delete may orphan the container's Kubernetes objects, so remove both namespaces.
		deleteKubernetesNamespace(cleanupCtx, t, options, envNamespace+"-"+appName)
		deleteKubernetesNamespace(cleanupCtx, t, options, envNamespace)
	})

	require.NoError(t, cli.GroupCreate(ctx, groupName), "failed to create resource group")

	cwd, err := os.Getwd()
	require.NoError(t, err)
	templateFilePath := filepath.Join(cwd, "testdata/corerp-resource-delete-force.bicep")
	require.NoError(t, cli.DeployWithGroup(ctx, templateFilePath, "", "", groupName, "namespace="+envNamespace), "failed to deploy environment and application")

	scope := "planes/radius/local/resourceGroups/" + groupName
	client, err := generated.NewGenericResourcesClient(containerType, scope, &aztoken.AnonymousCredential{},
		options.ManagementClient.(*clients.UCPApplicationsManagementClient).ClientOptions)
	require.NoError(t, err)

	// A readiness probe that can never pass keeps the container's PUT operation in a non-terminal state.
	// The poller is not awaited: the operation must still be running when the delete is attempted.
	magpieImage := strings.TrimPrefix(testutil.GetMagpieImage(), "magpieimage=")
	_, err = client.BeginCreateOrUpdate(ctx, containerName, generated.GenericResource{
		Location: to.Ptr("global"),
		Properties: map[string]any{
			"application": "/" + scope + "/providers/Applications.Core/applications/" + appName,
			"container": map[string]any{
				"image": magpieImage,
				"readinessProbe": map[string]any{
					"kind":                "tcp",
					"containerPort":       1,
					"initialDelaySeconds": 1,
					"periodSeconds":       2,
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

	out, err = cli.RunCommand(ctx, []string{"resource", "delete", containerType, containerName, "--group", groupName, "--force", "--yes"})
	require.NoErrorf(t, err, "forced delete failed: %s", out)
	require.Contains(t, out, containerType+"/"+containerName+" deleted")

	_, err = client.Get(ctx, containerName, nil)
	require.Truef(t, clients.Is404Error(err), "container should be gone after forced delete, got: %v", err)
}

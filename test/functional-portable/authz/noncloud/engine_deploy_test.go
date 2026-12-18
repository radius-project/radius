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

package authz

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/radius-project/radius/pkg/azure/tokencredentials"
	radiuscore "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/step"
	"github.com/radius-project/radius/test/testutil"
	"github.com/radius-project/radius/test/validation"
)

// Test_EngineDeploy runs `rad deploy` for each template shape, so each template goes through
// the deployment engine and, when internal authentication is on, through UCP's execution
// approval. Each case must reach a terminal deployed state in every mode. The templates use
// Radius.Core environments and applications and Radius.Compute containers.
func Test_EngineDeploy(t *testing.T) {
	mode := expectedInstalledMode(t)
	t.Logf("authorization mode: %s", mode)

	cases := []struct {
		name string
		// short keeps the generated namespace names within Kubernetes' 63 character limit.
		short    string
		template string
		// createEnv creates the environment with `rad env create`, and createApp also the
		// application directly through UCP, before the deployment.
		createEnv, createApp bool
		params               func(n engineDeployNames) []string
		step                 func(n engineDeployNames) rp.TestStep
	}{
		{
			// A recipe pack, an environment, an application and a container that reference each
			// other by .id.
			name:     "FullTemplate",
			short:    "full",
			template: "testdata/engine-deploy-full.bicep",
			params: func(n engineDeployNames) []string {
				return []string{testutil.GetMagpieImage(), "envName=" + n.env, "envNamespace=" + n.prefix, "appName=" + n.app}
			},
			step: func(n engineDeployNames) rp.TestStep {
				return rp.TestStep{
					RPResources: &validation.RPResourceSet{Resources: []validation.RPResource{
						{Name: n.env + "-pack", Type: validation.CoreRecipePacksResource},
						{Name: n.env, Type: validation.CoreEnvironmentsResource},
						{Name: n.app, Type: validation.CoreApplicationsResource},
						{Name: n.container, Type: validation.ComputeContainersResource, App: n.app},
					}},
					K8sObjects: n.containerPod(),
				}
			},
		},
		{
			name:     "EnvironmentOnly",
			short:    "env",
			template: "testdata/engine-deploy-env-only.bicep",
			params: func(n engineDeployNames) []string {
				return []string{"envName=" + n.env, "envNamespace=" + n.prefix}
			},
			step: func(n engineDeployNames) rp.TestStep {
				return rp.TestStep{
					RPResources: &validation.RPResourceSet{Resources: []validation.RPResource{
						{Name: n.env, Type: validation.CoreEnvironmentsResource},
					}},
					SkipObjectValidation: true,
				}
			},
		},
		{
			// Only a container, which names an existing application and environment by resource ID.
			name:      "ApplicationByID",
			short:     "appid",
			template:  "testdata/engine-deploy-container-by-app-id.bicep",
			createApp: true,
			params: func(n engineDeployNames) []string {
				return []string{testutil.GetMagpieImage(), "application=" + n.appID, "environment=" + n.envID, "containerName=" + n.container}
			},
			step: func(n engineDeployNames) rp.TestStep {
				return rp.TestStep{
					RPResources: &validation.RPResourceSet{Resources: []validation.RPResource{
						{Name: n.container, Type: validation.ComputeContainersResource, App: n.app},
					}},
					K8sObjects: n.containerPod(),
				}
			},
		},
		{
			// The first deployment of an application, with a ConfigMap written into the
			// environment's namespace through `extension kubernetes`.
			name:      "KubernetesExtensionFirstDeploy",
			short:     "k8s",
			template:  "testdata/engine-deploy-kubernetes-extension.bicep",
			createEnv: true,
			params: func(n engineDeployNames) []string {
				return []string{"environment=" + n.envID, "appName=" + n.app, "envNamespace=" + n.prefix, "configMapName=" + n.prefix + "-config"}
			},
			step: func(n engineDeployNames) rp.TestStep {
				configMap := n.prefix + "-config"
				return rp.TestStep{
					RPResources: &validation.RPResourceSet{Resources: []validation.RPResource{
						{Name: n.app, Type: validation.CoreApplicationsResource},
					}},
					SkipObjectValidation: true,
					PostStepVerify: func(ctx context.Context, t *testing.T, test rp.RPTest) {
						configMaps := test.Options.K8sClient.CoreV1().ConfigMaps(n.prefix)
						cleanupWithin(t, 30*time.Second, "ConfigMap "+n.prefix+"/"+configMap, func(ctx context.Context) error {
							if err := configMaps.Delete(ctx, configMap, metav1.DeleteOptions{}); !apierrors.IsNotFound(err) {
								return err
							}
							return nil
						})
						cm, err := configMaps.Get(ctx, configMap, metav1.GetOptions{})
						require.NoError(t, err)
						require.Equal(t, "authz-engine-deploy", cm.Data["deployedBy"])
					},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "authz-de-" + tc.short
			n := engineDeployNames{prefix: prefix, env: prefix + "-env", app: prefix + "-app"}
			n.container = n.app + "-web"

			// Resource names and IDs must be known before NewRPTest, and the workspace scope only
			// after, so the executor is set last.
			test := rp.NewRPTest(t, prefix, []rp.TestStep{tc.step(n)})
			scope := test.Options.Workspace.Scope
			n.envID = scope + "/providers/Radius.Core/environments/" + n.env
			n.appID = scope + "/providers/Radius.Core/applications/" + n.app
			executor := step.NewDeployExecutor(tc.template, tc.params(n)...)
			if tc.createEnv || tc.createApp {
				test.PreSetup = preCreateResources(n, tc.createApp)
				// Templates that do not create an environment deploy into the one created above,
				// so the case does not depend on the workspace's default environment.
				executor = executor.WithEnvironment(n.envID)
			} else {
				// A Radius.Core environment's namespace must already exist and, in enforce, be bound
				// to the environment's template identity. RPTest creates the namespace; this binds it.
				test.PreSetup = rp.NewEnvironmentNamespacePreSetup(n.env, n.prefix)
			}
			test.Steps[0].Executor = executor
			test.Test(t)
		})
	}
}

// engineDeployNames are the resource names of one Test_EngineDeploy case.
type engineDeployNames struct {
	prefix, env, app, container, envID, appID string
}

// containerPod expects the container's pod in the environment's namespace, where the
// Radius.Compute/containers recipe deploys it.
func (n engineDeployNames) containerPod() *validation.K8sObjectSet {
	return &validation.K8sObjectSet{Namespaces: map[string][]validation.K8sObject{
		n.prefix: {validation.NewK8sPodForResource(n.app, n.container)},
	}}
}

// preCreateResources returns a PreSetup that creates the environment with `rad env create`,
// which binds its namespace and registers the default recipe pack, and, when withApp is true,
// the application directly through UCP rather than the deployment engine. Both are deleted when
// the test ends.
func preCreateResources(n engineDeployNames, withApp bool) func(context.Context, *testing.T, rp.RPTest) {
	return func(ctx context.Context, t *testing.T, test rp.RPTest) {
		envSetup, envID := rp.NewPreviewEnvPreSetup(n.prefix, test.Options.Workspace.Scope, n.prefix)
		require.Equal(t, n.envID, envID)
		envSetup(ctx, t, test)
		if !withApp {
			return
		}
		connection, err := test.Options.Workspace.Connect(ctx)
		require.NoError(t, err)
		apps, err := radiuscore.NewApplicationsClient(&tokencredentials.AnonymousCredential{}, sdk.NewClientOptions(connection))
		require.NoError(t, err)
		_, err = apps.CreateOrUpdate(ctx, test.Options.Workspace.Scope, n.app, radiuscore.ApplicationResource{
			Location:   to.Ptr("global"),
			Properties: &radiuscore.ApplicationProperties{Environment: to.Ptr(n.envID)},
		}, nil)
		require.NoError(t, err)
		// t.Cleanup is last in, first out, so the application is deleted before its environment.
		// A Radius.Core application is deleted through the CLI, which deletes its resources first.
		cli := radcli.NewCLI(t, test.Options.ConfigFilePath)
		cleanupWithin(t, 5*time.Minute, "application "+n.appID, func(ctx context.Context) error {
			_, err := cli.ApplicationDelete(ctx, n.app, "")
			return err
		})
	}
}

// cleanupWithin registers a cleanup that deletes what with a fresh context bounded by timeout,
// because t.Context() is canceled before cleanup runs, and logs rather than fails on error.
func cleanupWithin(t *testing.T, timeout time.Duration, what string, del func(context.Context) error) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout) //nolint:usetesting // t.Context() is canceled before cleanup runs.
		defer cancel()
		if err := del(ctx); err != nil {
			t.Logf("failed to delete %s: %v", what, err)
		}
	})
}

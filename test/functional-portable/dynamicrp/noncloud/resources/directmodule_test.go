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
	"strings"
	"testing"

	"github.com/radius-project/radius/test"
	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/step"
	"github.com/radius-project/radius/test/testutil"
	"github.com/radius-project/radius/test/validation"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Test_DirectModule_Terraform tests deployment of a direct (non-wrapped) Terraform module
// via recipe packs. The module under test
// (test/testrecipes/test-terraform-recipes/direct-kubernetes) has no `context` input
// variable and no structured `result` output, so it exercises the direct-module code path.
//
// This validates:
//   - {{context.resource.name}} and {{context.runtime.kubernetes.namespace}} expression resolution
//   - outputs mapping from module output names to resource property names
//   - Terraform module download and execution via an HTTP archive source
//
// Steps:
//  1. Create the Kubernetes namespace (expected to be created by Ops).
//  2. Register the user-defined resource type "Test.Resources/userTypeAlpha".
//  3. Deploy a Bicep template with a direct-module recipe pack (outputs mapping + expression params).
//  4. Verify Kubernetes deployments are created in the target namespace, proving the namespace
//     expression resolved and the module executed.
func Test_DirectModule_Terraform(t *testing.T) {
	template := "testdata/directmodule-tf-test.bicep"
	appName := "directmodule-tf-app"
	appNamespace := "directmodule-tf-ns"
	parentResourceTypeName := "Test.Resources/userTypeAlpha"
	parentResourceTypeParam := strings.Split(parentResourceTypeName, "/")[1]
	filepath := "testdata/testresourcetypes.yaml"
	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	test := rp.NewRPTest(t, appName, []rp.TestStep{
		{
			// Create the Kubernetes namespace the recipe deploys into.
			Executor: step.NewFuncExecutor(func(ctx context.Context, t *testing.T, options test.TestOptions) {
				_, err := options.K8sClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
					Name: appNamespace,
				}, metav1.CreateOptions{})
				if err != nil && !apierrors.IsAlreadyExists(err) {
					require.NoError(t, err)
				}
			}),
			SkipKubernetesOutputResourceValidation: true,
			SkipObjectValidation:                   true,
			SkipResourceDeletion:                   true,
			PostStepVerify: func(ctx context.Context, t *testing.T, test rp.RPTest) {
				_, err := test.Options.K8sClient.CoreV1().Namespaces().Get(ctx, appNamespace, metav1.GetOptions{})
				require.NoError(t, err, "Namespace should be created")
			},
		},
		{
			// Register the user-defined resource type using the CLI.
			Executor: step.NewFuncExecutor(func(ctx context.Context, t *testing.T, options test.TestOptions) {
				_, err := cli.ResourceTypeCreate(ctx, parentResourceTypeParam, filepath)
				require.NoError(t, err)
			}),
			SkipKubernetesOutputResourceValidation: true,
			SkipObjectValidation:                   true,
			SkipResourceDeletion:                   true,
			PostStepVerify: func(ctx context.Context, t *testing.T, test rp.RPTest) {
				output, err := cli.RunCommand(ctx, []string{"resource-type", "show", parentResourceTypeName, "--output", "json"})
				require.NoError(t, err)
				require.Contains(t, output, parentResourceTypeName)
			},
		},
		{
			// Deploy the direct-module recipe pack and the resource that uses it.
			Executor:                               step.NewDeployExecutor(template, testutil.GetTerraformRecipeModuleServerURL(), "appName="+appName),
			SkipObjectValidation:                   true,
			SkipResourceDeletion:                   false,
			SkipKubernetesOutputResourceValidation: true,
			RPResources: &validation.RPResourceSet{
				Resources: []validation.RPResource{
					{
						Name: "directmodule-tf-recipe-pack",
						Type: "radius.core/recipepacks",
					},
					{
						Name: "directmodule-tf-env",
						Type: "radius.core/environments",
					},
					{
						Name: appName,
						Type: validation.ApplicationsResource,
						App:  appName,
					},
					{
						Name: "directmodule-tf-resource",
						Type: "test.resources/usertypealpha",
						App:  appName,
					},
				},
			},
			PostStepVerify: func(ctx context.Context, t *testing.T, test rp.RPTest) {
				// Verify that Terraform created Kubernetes deployments in the target namespace.
				// The direct module resolves {{context.runtime.kubernetes.namespace}} to the
				// namespace configured in the environment's providers, proving expression
				// resolution and module execution end-to-end.
				deployments, err := test.Options.K8sClient.AppsV1().Deployments(appNamespace).List(ctx, metav1.ListOptions{})
				require.NoError(t, err)
				require.NotEmpty(t, deployments.Items, "Expected Terraform module to create deployments in namespace %s", appNamespace)

				t.Logf("Found %d deployments in namespace %s", len(deployments.Items), appNamespace)
				for _, deploy := range deployments.Items {
					t.Logf("  Deployment: %s", deploy.Name)
				}

				// Verify the module's plain outputs (host, port) were mapped onto the
				// resource's properties via the recipe `outputs` field.
				verifyDirectModuleMappedOutputs(ctx, t, test, "directmodule-tf-resource")
			},
		},
	})

	// Delete the namespace created in the first step. This runs in the test-level
	// PostDeleteVerify, which executes after the RP cleanup phase (Terraform destroy), so the
	// namespace is not torn down while an in-flight destroy still needs it.
	test.PostDeleteVerify = func(ctx context.Context, t *testing.T, ct rp.RPTest) {
		err := ct.Options.K8sClient.CoreV1().Namespaces().Delete(ctx, appNamespace, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Logf("Warning: Failed to delete namespace %s: %v", appNamespace, err)
		}
	}

	// Radius.Core environments in namespaces the test pre-creates need the documented template
	// identity RoleBinding, which enforce requires.
	test.PreSetup = rp.NewEnvironmentNamespacePreSetup("directmodule-tf-env", appNamespace)
	test.Test(t)
}

// Test_DirectModule_Bicep tests deployment of a direct (non-wrapped) Bicep module via
// recipe packs. The module under test
// (test/testrecipes/test-bicep-recipes/directmodule-kubernetes.bicep) has no `context`
// parameter and no structured `result` output, so it exercises the direct-module code path
// for the Bicep driver. This is the Bicep analogue of Test_DirectModule_Terraform and is the
// closest CI-runnable proxy for direct Bicep modules such as Azure Verified Modules: it runs
// the same ARM deployment engine used by wrapped Bicep recipes, differing only in parameter
// resolution and output mapping.
//
// This validates:
//   - {{context.resource.name}} and {{context.runtime.kubernetes.namespace}} expression resolution
//     through the Bicep driver and ARM parameter wrapping
//   - outputs mapping from module output names to resource property names
//   - Bicep module download from an OCI registry and deployment via the ARM deployment engine
//   - Object enum parameters control conditional resources for both None and CanNotDelete
//
// Steps:
//  1. Create the Kubernetes namespaces, one per environment (expected to be created by Ops).
//  2. Register the user-defined resource type "Test.Resources/userTypeAlpha".
//  3. Deploy a Bicep template with direct-module recipe packs (outputs mapping + expression params).
//  4. Verify each resource's Kubernetes deployment is created in its environment's namespace and
//     the mapped outputs landed on the resource's properties.
func Test_DirectModule_Bicep(t *testing.T) {
	template := "testdata/directmodule-bicep-test.bicep"
	appName := "directmodule-bicep-app"
	// Each environment claims its own namespace because Radius rejects two environments that
	// share one.
	appNamespace := "directmodule-bicep-ns"
	lockedNamespace := "directmodule-bicep-locked-ns"
	namespaces := []string{appNamespace, lockedNamespace}
	parentResourceTypeName := "Test.Resources/userTypeAlpha"
	parentResourceTypeParam := strings.Split(parentResourceTypeName, "/")[1]
	filepath := "testdata/testresourcetypes.yaml"
	options := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, options.ConfigFilePath)

	test := rp.NewRPTest(t, appName, []rp.TestStep{
		{
			// Create the Kubernetes namespaces the recipes deploy into.
			Executor: step.NewFuncExecutor(func(ctx context.Context, t *testing.T, options test.TestOptions) {
				for _, namespace := range namespaces {
					_, err := options.K8sClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
						Name: namespace,
					}, metav1.CreateOptions{})
					if err != nil && !apierrors.IsAlreadyExists(err) {
						require.NoError(t, err)
					}
				}
			}),
			SkipKubernetesOutputResourceValidation: true,
			SkipObjectValidation:                   true,
			SkipResourceDeletion:                   true,
			PostStepVerify: func(ctx context.Context, t *testing.T, test rp.RPTest) {
				for _, namespace := range namespaces {
					_, err := test.Options.K8sClient.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
					require.NoError(t, err, "Namespace %s should be created", namespace)
				}
			},
		},
		{
			// Register the user-defined resource type using the CLI.
			Executor: step.NewFuncExecutor(func(ctx context.Context, t *testing.T, options test.TestOptions) {
				_, err := cli.ResourceTypeCreate(ctx, parentResourceTypeParam, filepath)
				require.NoError(t, err)
			}),
			SkipKubernetesOutputResourceValidation: true,
			SkipObjectValidation:                   true,
			SkipResourceDeletion:                   true,
			PostStepVerify: func(ctx context.Context, t *testing.T, test rp.RPTest) {
				output, err := cli.RunCommand(ctx, []string{"resource-type", "show", parentResourceTypeName, "--output", "json"})
				require.NoError(t, err)
				require.Contains(t, output, parentResourceTypeName)
			},
		},
		{
			// Deploy the direct-module recipe pack and the resource that uses it.
			Executor:                               step.NewDeployExecutor(template, testutil.GetBicepRecipeRegistry(), testutil.GetBicepRecipeVersion(), "appName="+appName, "appNamespace="+appNamespace, "lockedNamespace="+lockedNamespace),
			SkipObjectValidation:                   true,
			SkipResourceDeletion:                   false,
			SkipKubernetesOutputResourceValidation: true,
			RPResources: &validation.RPResourceSet{
				Resources: []validation.RPResource{
					{
						Name: "directmodule-bicep-recipe-pack",
						Type: "radius.core/recipepacks",
					},
					{
						Name: "directmodule-bicep-env",
						Type: "radius.core/environments",
					},
					{
						Name: "directmodule-bicep-locked-recipe-pack",
						Type: "radius.core/recipepacks",
					},
					{
						Name: "directmodule-bicep-locked-env",
						Type: "radius.core/environments",
					},
					{
						Name: appName,
						Type: validation.ApplicationsResource,
						App:  appName,
					},
					{
						Name: "directmodule-bicep-resource",
						Type: "test.resources/usertypealpha",
						App:  appName,
					},
					{
						Name: "directmodule-bicep-locked-resource",
						Type: "test.resources/usertypealpha",
						App:  appName,
					},
				},
			},
			PostStepVerify: func(ctx context.Context, t *testing.T, test rp.RPTest) {
				// Verify that the Bicep module created each resource's Deployment in the namespace
				// of that resource's environment. The direct module resolves
				// {{context.runtime.kubernetes.namespace}} to the namespace configured in the
				// environment's providers, proving expression resolution and module execution
				// end-to-end.
				for resourceName, namespace := range map[string]string{
					"directmodule-bicep-resource":        appNamespace,
					"directmodule-bicep-locked-resource": lockedNamespace,
				} {
					_, err := test.Options.K8sClient.AppsV1().Deployments(namespace).Get(ctx, resourceName, metav1.GetOptions{})
					require.NoError(t, err, "Expected Bicep module to create deployment %s in namespace %s", resourceName, namespace)
				}

				// Verify the module's plain outputs (host, port) were mapped onto the
				// resource's properties via the recipe `outputs` field.
				verifyDirectModuleMappedOutputs(ctx, t, test, "directmodule-bicep-resource")
				verifyDirectModuleMappedOutputs(ctx, t, test, "directmodule-bicep-locked-resource")

				_, err := test.Options.K8sClient.CoreV1().ConfigMaps(appNamespace).Get(ctx, "directmodule-bicep-resource-lock", metav1.GetOptions{})
				require.True(t, apierrors.IsNotFound(err), "kind None must skip the conditional resource, got: %v", err)
				marker, err := test.Options.K8sClient.CoreV1().ConfigMaps(lockedNamespace).Get(ctx, "directmodule-bicep-locked-resource-lock", metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, "CanNotDelete", marker.Data["kind"])
			},
		},
	})

	// Delete the namespaces created in the first step. This runs in the test-level
	// PostDeleteVerify, which executes after the RP cleanup phase, so the namespaces are not
	// torn down while an in-flight delete still needs them.
	test.PostDeleteVerify = func(ctx context.Context, t *testing.T, ct rp.RPTest) {
		for _, namespace := range namespaces {
			err := ct.Options.K8sClient.CoreV1().Namespaces().Delete(ctx, namespace, metav1.DeleteOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Logf("Warning: Failed to delete namespace %s: %v", namespace, err)
			}
		}
	}

	// Radius.Core environments in namespaces the test pre-creates need the documented template
	// identity RoleBinding, which enforce requires.
	test.PreSetup = rp.CombinePreSetups(
		rp.NewEnvironmentNamespacePreSetup("directmodule-bicep-env", appNamespace),
		rp.NewEnvironmentNamespacePreSetup("directmodule-bicep-locked-env", lockedNamespace),
	)
	test.Test(t)
}

// verifyDirectModuleMappedOutputs asserts that a direct module's plain outputs were mapped
// onto the resource's properties via the recipe `outputs` field. Both direct Kubernetes
// modules under test expose a `host` output (the in-cluster service DNS name) and a `port`
// output (the exposed container port, as a string).
func verifyDirectModuleMappedOutputs(ctx context.Context, t *testing.T, ct rp.RPTest, resourceName string) {
	t.Helper()

	resource, err := ct.Options.ManagementClient.GetResource(ctx, "Test.Resources/userTypeAlpha", resourceName)
	require.NoError(t, err)
	require.NotNil(t, resource.Properties, "resource should have properties populated from mapped outputs")

	host, ok := resource.Properties["host"].(string)
	require.True(t, ok, "mapped output 'host' should be present on resource properties as a string")
	require.Contains(t, host, resourceName, "mapped 'host' output should contain the resource name")
	require.Contains(t, host, ".svc.cluster.local", "mapped 'host' output should be the in-cluster service DNS name")

	require.Equal(t, "6379", resource.Properties["port"], "mapped output 'port' should be set on resource property 'port'")
}

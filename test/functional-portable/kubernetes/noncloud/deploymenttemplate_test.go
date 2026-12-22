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

package kubernetes_noncloud_test

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/clients_new/generated"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/controller/reconciler"
	"github.com/radius-project/radius/pkg/dynamicrp/backend/secret"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/testutil"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"
	controller_runtime "sigs.k8s.io/controller-runtime/pkg/client"
)

func Test_DeploymentTemplate_Env(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	opts := rp.NewRPTestOptions(t)

	name := "dt-env"
	namespace := "dt-env-ns"
	templateFilePath := path.Join("testdata", "env", "env.json")
	parameters := []string{
		fmt.Sprintf("name=%s", name),
		fmt.Sprintf("namespace=%s", namespace),
	}

	providerConfig, err := sdkclients.NewDefaultProviderConfig(name).String()
	require.NoError(t, err)

	parametersMap := createParametersMap(parameters)

	template, err := os.ReadFile(templateFilePath)
	require.NoError(t, err)

	// Create the namespace, if it already exists we can ignore the error.
	_, err = opts.K8sClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{Name: namespace}, metav1.CreateOptions{})
	require.NoError(t, controller_runtime.IgnoreAlreadyExists(err))

	// The environment uses this pre-created namespace, so bind its template identity as an
	// administrator would; enforce mode rejects an existing namespace without that binding. The
	// helper skips the binding when authorization is off.
	environmentID := fmt.Sprintf("/planes/radius/local/resourceGroups/%s/providers/Applications.Core/environments/%s-env", name, name)
	require.NoError(t, rp.BindEnvironmentTemplateIdentity(ctx, opts.K8sClient, namespace, environmentID))

	deploymentTemplate := makeDeploymentTemplate(types.NamespacedName{Name: name, Namespace: namespace}, string(template), providerConfig, parametersMap)

	t.Run("Create DeploymentTemplate", func(t *testing.T) {
		t.Log("Creating DeploymentTemplate")
		err = opts.Client.Create(ctx, deploymentTemplate)
		require.NoError(t, err)
	})

	t.Run("Check DeploymentTemplate status", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// Get resource version
		err = opts.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, deploymentTemplate)
		require.NoError(t, err)

		t.Log("Waiting for DeploymentTemplate ready")
		deploymentTemplate, err := waitForDeploymentTemplateReady(t, ctx, types.NamespacedName{Name: name, Namespace: namespace}, opts.Client, deploymentTemplate.ResourceVersion)
		require.NoError(t, err)

		scope, err := reconciler.ParseDeploymentScopeFromProviderConfig(deploymentTemplate.Spec.ProviderConfig)
		require.NoError(t, err)

		expectedResources := [][]string{
			{"Applications.Core/environments", fmt.Sprintf("%s-env", name)},
		}

		err = assertExpectedResourcesExist(ctx, scope, expectedResources, opts.Connection)
		require.NoError(t, err)
	})

	t.Run("Delete DeploymentTemplate", func(t *testing.T) {
		t.Log("Deleting DeploymentTemplate")
		err = opts.Client.Delete(ctx, deploymentTemplate)
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			err = opts.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, deploymentTemplate)
			return apierrors.IsNotFound(err)
		}, time.Second*60, time.Second*5, "waiting for deploymentTemplate to be deleted")
	})

	t.Run("Delete namespace", func(t *testing.T) {
		t.Log("Deleting namespace")

		err = opts.K8sClient.CoreV1().Namespaces().Delete(ctx, namespace, metav1.DeleteOptions{})
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			ns := &corev1.Namespace{Name: namespace}
			err = opts.Client.Get(ctx, types.NamespacedName{Name: namespace}, ns)
			return apierrors.IsNotFound(err)
		}, time.Minute*10, time.Second*10, "waiting for environment namespace to be deleted")
	})
}

func Test_DeploymentTemplate_Module(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	opts := rp.NewRPTestOptions(t)

	name := "dt-module"
	namespace := "dt-module-ns"
	envNamespace := fmt.Sprintf("%s-env", name)
	templateFilePath := path.Join("testdata", "module", "module.json")
	parameters := []string{
		fmt.Sprintf("name=%s", name),
		fmt.Sprintf("namespace=%s", namespace),
	}

	providerConfig, err := sdkclients.NewDefaultProviderConfig(name).String()
	require.NoError(t, err)

	parametersMap := createParametersMap(parameters)

	template, err := os.ReadFile(templateFilePath)
	require.NoError(t, err)

	// Create the namespace, if it already exists we can ignore the error.
	_, err = opts.K8sClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{Name: namespace}, metav1.CreateOptions{})
	require.NoError(t, controller_runtime.IgnoreAlreadyExists(err))

	deploymentTemplate := makeDeploymentTemplate(types.NamespacedName{Name: name, Namespace: namespace}, string(template), providerConfig, parametersMap)

	t.Run("Create DeploymentTemplate", func(t *testing.T) {
		t.Log("Creating DeploymentTemplate")
		err = opts.Client.Create(ctx, deploymentTemplate)
		require.NoError(t, err)
	})

	t.Run("Check DeploymentTemplate status", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// Get resource version
		err = opts.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, deploymentTemplate)
		require.NoError(t, err)

		t.Log("Waiting for DeploymentTemplate ready")
		deploymentTemplate, err := waitForDeploymentTemplateReady(t, ctx, types.NamespacedName{Name: name, Namespace: namespace}, opts.Client, deploymentTemplate.ResourceVersion)
		require.NoError(t, err)

		scope, err := reconciler.ParseDeploymentScopeFromProviderConfig(deploymentTemplate.Spec.ProviderConfig)
		require.NoError(t, err)

		expectedResources := [][]string{
			{"Applications.Core/environments", fmt.Sprintf("%s-env", name)},
			{"Applications.Core/applications", fmt.Sprintf("%s-app", name)},
		}

		err = assertExpectedResourcesExist(ctx, scope, expectedResources, opts.Connection)
		require.NoError(t, err)
	})

	t.Run("Delete DeploymentTemplate", func(t *testing.T) {
		t.Log("Deleting DeploymentTemplate")
		err = opts.Client.Delete(ctx, deploymentTemplate)
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			err = opts.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, deploymentTemplate)
			return apierrors.IsNotFound(err)
		}, time.Second*60, time.Second*5, "waiting for deploymentTemplate to be deleted")
	})

	t.Run("Delete namespace", func(t *testing.T) {
		t.Log("Deleting namespace")
		deleteNamespace(ctx, t, namespace, opts)
		deleteNamespace(ctx, t, envNamespace, opts)
	})
}

func Test_DeploymentTemplate_Recipe(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	opts := rp.NewRPTestOptions(t)

	name := "dt-recipe"
	namespace := "dt-recipe-ns"
	envNamespace := fmt.Sprintf("%s-env", name)
	templateFilePath := path.Join("testdata", "recipe", "recipe.json")
	parameters := []string{
		testutil.GetBicepRecipeRegistry(),
		testutil.GetBicepRecipeVersion(),
		fmt.Sprintf("name=%s", name),
		fmt.Sprintf("namespace=%s", namespace),
	}

	providerConfig, err := sdkclients.NewDefaultProviderConfig(name).String()
	require.NoError(t, err)

	parametersMap := createParametersMap(parameters)

	template, err := os.ReadFile(templateFilePath)
	require.NoError(t, err)

	// Create the namespace, if it already exists we can ignore the error.
	_, err = opts.K8sClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{Name: namespace}, metav1.CreateOptions{})
	require.NoError(t, controller_runtime.IgnoreAlreadyExists(err))

	// The application deploys the recipe's objects into this pre-created namespace, so bind the
	// environment's template identity there as an administrator would. The helper skips the
	// binding when authorization is off.
	environmentID := fmt.Sprintf("/planes/radius/local/resourceGroups/%s/providers/Applications.Core/environments/%s-env", name, name)
	require.NoError(t, rp.BindEnvironmentTemplateIdentity(ctx, opts.K8sClient, namespace, environmentID))

	deploymentTemplate := makeDeploymentTemplate(types.NamespacedName{Name: name, Namespace: namespace}, string(template), providerConfig, parametersMap)

	t.Run("Create DeploymentTemplate", func(t *testing.T) {
		t.Log("Creating DeploymentTemplate")
		err = opts.Client.Create(ctx, deploymentTemplate)
		require.NoError(t, err)
	})

	t.Run("Check DeploymentTemplate status", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// Get resource version
		err = opts.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, deploymentTemplate)
		require.NoError(t, err)

		t.Log("Waiting for DeploymentTemplate ready")
		deploymentTemplate, err := waitForDeploymentTemplateReady(t, ctx, types.NamespacedName{Name: name, Namespace: namespace}, opts.Client, deploymentTemplate.ResourceVersion)
		require.NoError(t, err)

		scope, err := reconciler.ParseDeploymentScopeFromProviderConfig(deploymentTemplate.Spec.ProviderConfig)
		require.NoError(t, err)

		expectedResources := [][]string{
			{"Applications.Core/environments", fmt.Sprintf("%s-env", name)},
			{"Applications.Core/applications", fmt.Sprintf("%s-app", name)},
			{"Applications.Datastores/redisCaches", fmt.Sprintf("%s-recipe", name)},
		}

		err = assertExpectedResourcesExist(ctx, scope, expectedResources, opts.Connection)
		require.NoError(t, err)
	})

	t.Run("Delete DeploymentTemplate", func(t *testing.T) {
		t.Log("Deleting DeploymentTemplate")
		// Enforce deletes recipe outputs through UCP's source cleanup, which can take longer than a
		// plain delete, so use the shared helper's longer deadline.
		deleteDeploymentTemplateAndWait(ctx, t, types.NamespacedName{Name: name, Namespace: namespace}, opts)
	})

	t.Run("Delete namespace", func(t *testing.T) {
		t.Log("Deleting namespace")
		deleteNamespace(ctx, t, namespace, opts)
		deleteNamespace(ctx, t, envNamespace, opts)
	})
}

// Test_DeploymentTemplate_FailedRecipe deploys the recipe template into a namespace where the
// environment's template identity is not bound, so enforce denies the recipe's Kubernetes writes
// and its deployment fails without an output inventory. As in off mode, deleting the template
// stops with RecipeCleanupInventoryUnavailable and a hint to force the output's delete; once the
// user does, the template's deletion resumes and leaves no Radius resources behind.
func Test_DeploymentTemplate_FailedRecipe(t *testing.T) {
	if os.Getenv(testutil.AuthzExpectedModeEnv) != string(authz.ModeEnforce) {
		t.Skip("skipping: the recipe fails only when enforce denies the unbound template identity")
	}
	t.Parallel()
	ctx := t.Context()
	opts := rp.NewRPTestOptions(t)

	name := "dt-recipe-fail"
	namespace := "dt-recipe-fail-ns"
	envNamespace := fmt.Sprintf("%s-env", name)
	nn := types.NamespacedName{Name: name, Namespace: namespace}
	templateFilePath := path.Join("testdata", "recipe", "recipe.json")
	parameters := []string{
		testutil.GetBicepRecipeRegistry(),
		testutil.GetBicepRecipeVersion(),
		fmt.Sprintf("name=%s", name),
		fmt.Sprintf("namespace=%s", namespace),
	}

	providerConfig, err := sdkclients.NewDefaultProviderConfig(name).String()
	require.NoError(t, err)
	scope, err := reconciler.ParseDeploymentScopeFromProviderConfig(providerConfig)
	require.NoError(t, err)

	template, err := os.ReadFile(templateFilePath)
	require.NoError(t, err)

	// The namespace exists without the template identity's binding, so the recipe's writes are denied.
	_, err = opts.K8sClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{Name: namespace}, metav1.CreateOptions{})
	require.NoError(t, controller_runtime.IgnoreAlreadyExists(err))
	t.Cleanup(func() {
		ctx := context.WithoutCancel(ctx)
		deleteNamespace(ctx, t, namespace, opts)
		deleteNamespace(ctx, t, envNamespace, opts)
	})

	deploymentTemplate := makeDeploymentTemplate(nn, string(template), providerConfig, createParametersMap(parameters))
	require.NoError(t, opts.Client.Create(ctx, deploymentTemplate))

	expectedResources := [][]string{
		{"Applications.Core/environments", fmt.Sprintf("%s-env", name)},
		{"Applications.Core/applications", fmt.Sprintf("%s-app", name)},
		{"Applications.Datastores/redisCaches", fmt.Sprintf("%s-recipe", name)},
	}

	t.Log("Waiting for the DeploymentTemplate to fail")
	require.Eventually(t, func() bool {
		got := &radappiov1alpha3.DeploymentTemplate{}
		if err := opts.Client.Get(ctx, nn, got); err != nil {
			return false
		}
		t.Logf("DeploymentTemplate status: %+v", got.Status)
		return got.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseFailed
	}, deploymentTemplateReadyTimeout, 10*time.Second, "the recipe deployment should fail")
	require.NoError(t, assertExpectedResourcesExist(ctx, scope, expectedResources, opts.Connection),
		"the failed recipe's resource is recorded and must be cleaned up")

	t.Log("Deleting the DeploymentTemplate")
	require.NoError(t, opts.Client.Delete(ctx, &radappiov1alpha3.DeploymentTemplate{Name: name, Namespace: namespace}))

	t.Log("Waiting for the deletion to stop on the failed recipe's cleanup")
	require.Eventually(t, func() bool {
		got := &radappiov1alpha3.DeploymentTemplate{}
		if err := opts.Client.Get(ctx, nn, got); err != nil {
			return false
		}
		condition := meta.FindStatusCondition(got.Status.Conditions, "DeletionAuthorized")
		t.Logf("DeletionAuthorized: %+v", condition)
		return condition != nil && condition.Status == metav1.ConditionFalse &&
			condition.Reason == recipes.RecipeCleanupInventoryUnavailable &&
			strings.Contains(condition.Message, recipes.ForceDeleteHint)
	}, 5*time.Minute, 10*time.Second, "the deletion should stop and tell the user to force the output's delete")

	t.Log("Force-deleting the failed recipe's resource as the user")
	cli := radcli.NewCLI(t, opts.ConfigFilePath)
	out, err := cli.RunCommand(ctx, []string{"resource", "delete", "Applications.Datastores/redisCaches", fmt.Sprintf("%s-recipe", name), "--group", name, "--force", "--yes"})
	require.NoErrorf(t, err, "forced delete failed: %s", out)

	t.Log("Waiting for the DeploymentTemplate deletion to finish")
	deleteDeploymentTemplateAndWait(ctx, t, nn, opts)
	require.NoError(t, assertExpectedResourcesToNotExist(ctx, scope, expectedResources, opts.Connection),
		"deleting the template leaves no Radius resources behind")
}

// Test_DeploymentTemplate_RadiusRecipe deploys recipe-backed Radius.* types through a
// DeploymentTemplate. Dynamic-rp deploys their recipes, and the managed Radius.Security/secrets
// resource for the redis recipe's secrets, as provider requests under the template's operation,
// which enforce admits only while the template still verifies. Deleting the template must delete
// the resources, the managed secret, and the Kubernetes objects the recipes created.
func Test_DeploymentTemplate_RadiusRecipe(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	opts := rp.NewRPTestOptions(t)
	cli := radcli.NewCLI(t, opts.ConfigFilePath)

	name := "dt-pack"
	namespace := "dt-pack-ns"
	envName := fmt.Sprintf("%s-env", name)
	envNamespace := envName
	environmentID := fmt.Sprintf("/planes/radius/local/resourceGroups/%s/providers/Radius.Core/environments/%s", name, envName)
	templateFilePath := path.Join("testdata", "radius-recipe", "radius-recipe.json")

	providerConfig, err := sdkclients.NewDefaultProviderConfig(name).String()
	require.NoError(t, err)

	template, err := os.ReadFile(templateFilePath)
	require.NoError(t, err)

	_, err = opts.K8sClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{Name: namespace}, metav1.CreateOptions{})
	require.NoError(t, controller_runtime.IgnoreAlreadyExists(err))

	// The environment is created outside the template, as `rad env create` registers the default
	// recipe pack that backs Radius.Compute/containers.
	envClient, err := rp.DeploymentTargetK8sClient(opts)
	require.NoError(t, err)
	require.NoError(t, cli.GroupCreate(ctx, name))
	require.NoError(t, rp.PrepareEnvironmentNamespace(ctx, envClient, envNamespace, environmentID))
	_, err = cli.EnvironmentCreatePreview(ctx, envName, name, envNamespace)
	require.NoError(t, err)

	deploymentTemplate := makeDeploymentTemplate(types.NamespacedName{Name: name, Namespace: namespace}, string(template), providerConfig, map[string]string{
		"name":        name,
		"environment": environmentID,
		"image":       strings.TrimPrefix(testutil.GetMagpieImage(), "magpieimage="),
	})

	redisID, err := resources.Parse(fmt.Sprintf("/planes/radius/local/resourceGroups/%s/providers/Radius.Data/redisCaches/%s-redis", name, name))
	require.NoError(t, err)
	managedSecretName := secret.ManagedSecretName(redisID)
	radiusResources := [][]string{
		{"Radius.Core/applications", fmt.Sprintf("%s-app", name)},
		{"Radius.Data/redisCaches", fmt.Sprintf("%s-redis", name)},
		{"Radius.Security/secrets", managedSecretName},
		{"Radius.Compute/containers", fmt.Sprintf("%s-ctnr", name)},
	}

	recipeDeployments := func(t *testing.T) int {
		deployments, err := envClient.AppsV1().Deployments(envNamespace).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		return len(deployments.Items)
	}

	t.Run("Create DeploymentTemplate", func(t *testing.T) {
		err = opts.Client.Create(ctx, deploymentTemplate)
		require.NoError(t, err)
	})

	t.Run("Check DeploymentTemplate status", func(t *testing.T) {
		err = opts.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, deploymentTemplate)
		require.NoError(t, err)

		deploymentTemplate, err := waitForDeploymentTemplateReady(t, ctx, types.NamespacedName{Name: name, Namespace: namespace}, opts.Client, deploymentTemplate.ResourceVersion)
		require.NoError(t, err)

		scope, err := reconciler.ParseDeploymentScopeFromProviderConfig(deploymentTemplate.Spec.ProviderConfig)
		require.NoError(t, err)

		err = assertExpectedResourcesExistAt(ctx, scope, radiusAPIVersion, radiusResources, opts.Connection)
		require.NoError(t, err)
		require.Positive(t, recipeDeployments(t), "the container's recipe creates its Deployment")
		_, err = envClient.CoreV1().Secrets(envNamespace).Get(ctx, managedSecretName, metav1.GetOptions{})
		require.NoError(t, err, "the managed secret's recipe creates its Kubernetes Secret")
	})

	t.Run("Delete DeploymentTemplate", func(t *testing.T) {
		err = opts.Client.Delete(ctx, deploymentTemplate)
		require.NoError(t, err)

		require.Eventually(t, func() bool {
			err = opts.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, deploymentTemplate)
			return apierrors.IsNotFound(err)
		}, time.Minute*7, time.Second*10, "waiting for deploymentTemplate to be deleted")
		require.Zero(t, recipeDeployments(t), "deleting the template deletes the recipe's Deployment")

		scope, err := reconciler.ParseDeploymentScopeFromProviderConfig(deploymentTemplate.Spec.ProviderConfig)
		require.NoError(t, err)
		require.NoError(t, assertExpectedResourcesToNotExistAt(ctx, scope, radiusAPIVersion, radiusResources, opts.Connection))
		_, err = envClient.CoreV1().Secrets(envNamespace).Get(ctx, managedSecretName, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "deleting the template deletes the managed secret's Kubernetes Secret: %v", err)
	})

	t.Run("Delete environment and namespaces", func(t *testing.T) {
		_, err = cli.EnvironmentDeletePreview(ctx, envName, name)
		require.NoError(t, err)
		require.NoError(t, cli.GroupDelete(ctx, name, radcli.DeleteOptions{Confirm: true}))
		deleteNamespace(ctx, t, namespace, opts)
		deleteNamespace(ctx, t, envNamespace, opts)
	})
}

// makeDeploymentTemplate returns a DeploymentTemplate object with the given name, template, providerConfig, and parameters.
func makeDeploymentTemplate(name types.NamespacedName, template, providerConfig string, parameters map[string]string) *radappiov1alpha3.DeploymentTemplate {
	deploymentTemplate := &radappiov1alpha3.DeploymentTemplate{
		Name:      name.Name,
		Namespace: name.Namespace,
		Spec: radappiov1alpha3.DeploymentTemplateSpec{
			Template:       template,
			Parameters:     parameters,
			ProviderConfig: providerConfig,
		},
	}

	return deploymentTemplate
}

// waitForDeploymentTemplateReady watches the creation of the DeploymentTemplate object
// and waits for it to be in the "Ready" state.
// deploymentTemplateReadyTimeout bounds waitForDeploymentTemplateReady, so a DeploymentTemplate
// that never becomes ready fails with its last status rather than hanging until the suite timeout.
const deploymentTemplateReadyTimeout = 5 * time.Minute

func waitForDeploymentTemplateReady(t *testing.T, ctx context.Context, name types.NamespacedName, client controller_runtime.WithWatch, initialVersion string) (*radappiov1alpha3.DeploymentTemplate, error) {
	ctx, cancel := context.WithTimeout(ctx, deploymentTemplateReadyTimeout)
	defer cancel()

	// Based on https://gist.github.com/PrasadG193/52faed6499d2ec739f9630b9d044ffdc
	lister := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			listOptions := &controller_runtime.ListOptions{Raw: &options, Namespace: name.Namespace, FieldSelector: fields.ParseSelectorOrDie("metadata.name=" + name.Name)}
			deploymentTemplates := &radappiov1alpha3.DeploymentTemplateList{}
			err := client.List(ctx, deploymentTemplates, listOptions)
			if err != nil {
				return nil, err
			}

			return deploymentTemplates, nil
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			listOptions := &controller_runtime.ListOptions{Raw: &options, Namespace: name.Namespace, FieldSelector: fields.ParseSelectorOrDie("metadata.name=" + name.Name)}
			deploymentTemplates := &radappiov1alpha3.DeploymentTemplateList{}
			return client.Watch(ctx, deploymentTemplates, listOptions)
		},
	}
	watcher, err := watchtools.NewRetryWatcherWithContext(ctx, initialVersion, lister)
	require.NoError(t, err)
	defer watcher.Stop()

	var last radappiov1alpha3.DeploymentTemplateStatus
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("DeploymentTemplate %s was not ready after %s; last status: %+v", name, deploymentTemplateReadyTimeout, last)
		case event, ok := <-watcher.ResultChan():
			if !ok {
				return nil, fmt.Errorf("watch on DeploymentTemplate %s closed before it was ready; last status: %+v", name, last)
			}
			r, ok := event.Object.(*radappiov1alpha3.DeploymentTemplate)
			if !ok {
				// Not a deploymentTemplate, likely an event.
				t.Logf("Received event: %+v", event)
				continue
			}

			t.Logf("Received deploymentTemplate. Status: %+v", r.Status)
			last = r.Status
			if r.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady {
				return r, nil
			}
		}
	}
}

// createParametersMap creates a map of parameters from a list of parameters
// in the form of key=value.
func createParametersMap(parameters []string) map[string]string {
	parametersMap := make(map[string]string)
	for _, param := range parameters {
		kv := strings.Split(param, "=")
		key := kv[0]
		value := kv[1]
		parametersMap[key] = value
	}

	return parametersMap
}

// assertExpectedResourcesExist asserts that the expected resources exist
// in Radius for the given scope.
func assertExpectedResourcesExist(ctx context.Context, scope string, expectedResources [][]string, connection sdk.Connection) error {
	return assertExpectedResourcesExistAt(ctx, scope, "", expectedResources, connection)
}

// radiusAPIVersion is the api-version of the Radius.* resource types the tests deploy.
const radiusAPIVersion = "2025-08-01-preview"

// assertExpectedResourcesExistAt asserts that the expected resources exist, reading them at
// apiVersion, or at the generic client's default when apiVersion is empty.
func assertExpectedResourcesExistAt(ctx context.Context, scope, apiVersion string, expectedResources [][]string, connection sdk.Connection) error {
	clientOptions := sdk.NewClientOptions(connection)
	clientOptions.APIVersion = apiVersion
	for _, resource := range expectedResources {
		resourceType := resource[0]
		resourceName := resource[1]

		client, err := generated.NewGenericResourcesClient(resourceType, scope, &aztoken.AnonymousCredential{}, clientOptions)
		if err != nil {
			return err
		}

		_, err = client.Get(ctx, resourceName, nil)
		if err != nil {
			return err
		}
	}

	return nil
}

// assertExpectedResourcesToNotExist asserts that the expected resources do not exist
// in Radius for the given scope. This is useful for testing cleanup after deletion.
func assertExpectedResourcesToNotExist(ctx context.Context, scope string, expectedResources [][]string, connection sdk.Connection) error {
	return assertExpectedResourcesToNotExistAt(ctx, scope, "", expectedResources, connection)
}

// assertExpectedResourcesToNotExistAt is assertExpectedResourcesToNotExist reading at apiVersion,
// or at the generic client's default when apiVersion is empty.
func assertExpectedResourcesToNotExistAt(ctx context.Context, scope, apiVersion string, expectedResources [][]string, connection sdk.Connection) error {
	clientOptions := sdk.NewClientOptions(connection)
	clientOptions.APIVersion = apiVersion
	for _, resource := range expectedResources {
		resourceType := resource[0]
		resourceName := resource[1]

		client, err := generated.NewGenericResourcesClient(resourceType, scope, &aztoken.AnonymousCredential{}, clientOptions)
		if err != nil {
			return err
		}

		_, err = client.Get(ctx, resourceName, nil)
		if err == nil {
			return fmt.Errorf("expected resource %s/%s to be not found, but was found", resourceType, resourceName)
		}

		if !clients.Is404Error(err) {
			return fmt.Errorf("Expected resource %s/%s to be not found, but instead got error: %v", resourceType, resourceName, err)
		}
	}

	return nil
}

func deleteNamespace(ctx context.Context, t *testing.T, namespace string, opts rp.RPTestOptions) {
	err := opts.K8sClient.CoreV1().Namespaces().Delete(ctx, namespace, metav1.DeleteOptions{})
	if !apierrors.IsNotFound(err) {
		require.NoError(t, err, "failed to delete namespace %s", namespace)
		t.Logf("Namespace %s deleted successfully", namespace)
	} else {
		t.Logf("Namespace %s already deleted or does not exist", namespace)
	}

	require.Eventually(t, func() bool {
		ns := &corev1.Namespace{Name: namespace}
		err = opts.Client.Get(ctx, types.NamespacedName{Name: namespace}, ns)
		return apierrors.IsNotFound(err)
	}, time.Minute*10, time.Second*10, "waiting for environment namespace to be deleted")
}

// deleteDeploymentTemplateAndWait deletes a DeploymentTemplate and blocks
// until it (and all its owned DeploymentResources / Radius finalizers) are
// fully removed from the API server. Used to sequence Radius-side teardown
// before the K8s namespace delete in functional tests.
func deleteDeploymentTemplateAndWait(ctx context.Context, t *testing.T, nn types.NamespacedName, opts rp.RPTestOptions) {
	dt := &radappiov1alpha3.DeploymentTemplate{
		Name: nn.Name, Namespace: nn.Namespace,
	}
	err := opts.Client.Delete(ctx, dt)
	if controller_runtime.IgnoreNotFound(err) != nil {
		require.NoErrorf(t, err, "failed to delete DeploymentTemplate %s/%s", nn.Namespace, nn.Name)
	}

	// Capture any non-NotFound Get error so we surface it instead of burning
	// the 10-minute budget masking a real API/RBAC/connectivity failure as
	// "still deleting".
	var lastErr error
	require.Eventuallyf(t, func() bool {
		got := &radappiov1alpha3.DeploymentTemplate{}
		err := opts.Client.Get(ctx, nn, got)
		switch {
		case apierrors.IsNotFound(err):
			lastErr = nil
			return true
		case err != nil:
			lastErr = err
			return true
		default:
			lastErr = nil
			return false
		}
	}, time.Minute*10, time.Second*5,
		"waiting for DeploymentTemplate %s/%s to be fully deleted", nn.Namespace, nn.Name)
	require.NoErrorf(t, lastErr, "unexpected error fetching DeploymentTemplate %s/%s", nn.Namespace, nn.Name)
}

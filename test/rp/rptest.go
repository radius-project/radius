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

package rp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/discovery"
	k8sclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/azure/clientv2"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/connections"
	"github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/test"
	"github.com/radius-project/radius/test/radcli"
	"github.com/radius-project/radius/test/step"
	"github.com/radius-project/radius/test/testutil"
	"github.com/radius-project/radius/test/validation"
)

var radiusControllerLogSync sync.Once

const (
	ContainerLogPathEnvVar = "RADIUS_CONTAINER_LOG_PATH"
	APIVersion             = "2023-10-01-preview"
	TestNamespace          = "kind-radius"
	AWSDeletionRetryLimit  = 5

	// externalKubeconfigEnvVar points at the kubeconfig of the external (workload)
	// cluster in multi-cluster runs. It mirrors the RADIUS_TARGET_KUBECONFIG
	// contract Radius honors, but is consumed by the test harness to provision the
	// application namespace on, and assert resources land on, the external cluster.
	externalKubeconfigEnvVar = "RADIUS_TEST_EXTERNAL_KUBECONFIG"

	// Used to check required features
	daprComponentCRD         = "components.dapr.io"
	daprFeatureMessage       = "This test requires Dapr installed in your Kubernetes cluster. Please install Dapr by following the instructions at https://docs.dapr.io/operations/hosting/kubernetes/kubernetes-deploy/."
	secretProviderClassesCRD = "secretproviderclasses.secrets-store.csi.x-k8s.io"
	csiDriverMessage         = "This test requires secret store CSI driver. Please install it by following https://secrets-store-csi-driver.sigs.k8s.io/."
	awsMessage               = "This test requires AWS. Please configure the test environment to include an AWS provider."
	azureMessage             = "This test requires Azure. Please configure the test environment to include an Azure provider."
)

// RequiredFeature is used to specify an optional feature that is required
// for the test to run.
type RequiredFeature string

const (
	// FeatureDapr should used with required features to indicate a test dependency
	// on Dapr.
	FeatureDapr RequiredFeature = "Dapr"

	// FeatureCSIDriver should be used with required features to indicate a test dependency
	// on the CSI driver.
	FeatureCSIDriver RequiredFeature = "CSIDriver"

	// FeatureAWS should be used with required features to indicate a test dependency on AWS cloud provider.
	FeatureAWS RequiredFeature = "AWS"

	// FeatureAzure should be used with required features to indicate a test dependency on Azure cloud provider.
	FeatureAzure RequiredFeature = "Azure"
)

// RequiredFeatureValidatorType is used to specify the type of validator to use
type RequiredFeatureValidatorType string

const (
	// Use CRD to check for required features
	RequiredFeatureValidatorTypeCRD RequiredFeatureValidatorType = "ValidatorCRD"

	// Use cloud provider API to check for required features
	RequiredFeatureValidatorTypeCloud RequiredFeatureValidatorType = "ValidatorCloud"
)

type RPTestOptions struct {
	test.TestOptions

	CustomAction     *clientv2.CustomActionClient
	ManagementClient clients.ApplicationsManagementClient
	AWSClient        aws.AWSCloudControlClient

	// Connection gets access to the Radius connection which can be used to create API clients.
	Connection sdk.Connection

	// Workspace gets access to the Radius workspace which can be used to create API clients.
	Workspace *workspaces.Workspace
}

type TestStep struct {
	Executor                               step.Executor
	RPResources                            *validation.RPResourceSet
	K8sOutputResources                     []unstructured.Unstructured
	K8sObjects                             *validation.K8sObjectSet
	AWSResources                           *validation.AWSResourceSet
	PostStepVerify                         func(ctx context.Context, t *testing.T, ct RPTest)
	SkipKubernetesOutputResourceValidation bool
	SkipObjectValidation                   bool
	SkipResourceDeletion                   bool

	// FailureDiagnostics runs only when the step fails, before any cleanup, so it
	// can record the state of resources that cleanup would delete. It must not
	// make assertions.
	FailureDiagnostics func(ctx context.Context, t *testing.T, ct RPTest)
}

type RPTest struct {
	Options          RPTestOptions
	Name             string
	Description      string
	InitialResources []unstructured.Unstructured
	Steps            []TestStep
	PostDeleteVerify func(ctx context.Context, t *testing.T, ct RPTest)

	// PreSetup is called after CreateInitialResources but before test steps.
	// Use this for setup that requires the CLI, such as creating preview environments
	// with recipe packs for tests using Radius.Core/Radius.Compute resource types.
	PreSetup func(ctx context.Context, t *testing.T, test RPTest)

	// RequiredFeatures specifies the optional features that are required
	// for this test to run.
	RequiredFeatures []RequiredFeature

	// FastCleanup when true, initiates resource deletion but doesn't wait for completion.
	// Useful when unique resource names are used and cluster cleanup handles orphaned resources.
	// This dramatically reduces test execution time by avoiding deletion timeouts.
	FastCleanup bool

	// RunSerial prevents the test from being marked parallel.
	// Use this only when the test relies on shared external state that cannot
	// safely handle concurrent operations, such as Terraform state locking.
	RunSerial bool
}

type TestOptions struct {
	test.TestOptions
	DiscoveryClient discovery.DiscoveryInterface
}

// NewRPTestOptions sets up the test environment by loading configs, creating a test context, creating an
// ApplicationsManagementClient, creating an AWSCloudControlClient, and returning an RPTestOptions struct.
func NewRPTestOptions(t *testing.T) RPTestOptions {
	registry, tag := testutil.SetDefault()
	t.Logf("Using container registry: %s - set DOCKER_REGISTRY to override", registry)
	t.Logf("Using container tag: %s - set REL_VERSION to override", tag)
	t.Logf("Using magpie image: %s/magpiego:%s", registry, tag)

	_, bicepRecipeRegistry, _ := strings.Cut(testutil.GetBicepRecipeRegistry(), "=")
	_, bicepRecipeTag, _ := strings.Cut(testutil.GetBicepRecipeVersion(), "=")
	t.Logf("Using recipe registry: %s - set BICEP_RECIPE_REGISTRY to override", bicepRecipeRegistry)
	t.Logf("Using recipe tag: %s - set BICEP_RECIPE_TAG_VERSION to override", bicepRecipeTag)

	_, terraformRecipeModuleServerURL, _ := strings.Cut(testutil.GetTerraformRecipeModuleServerURL(), "=")
	t.Logf("Using terraform recipe module server URL: %s - set TF_RECIPE_MODULE_SERVER_URL to override", terraformRecipeModuleServerURL)

	ctx := t.Context()

	config, err := cli.LoadConfig("")
	require.NoError(t, err, "failed to read radius config")

	workspace, err := cli.GetWorkspace(config, "")
	require.NoError(t, err, "failed to read default workspace")
	require.NotNil(t, workspace, "default workspace is not set")

	t.Logf("Loaded workspace: %s (%s)", workspace.Name, workspace.FmtConnection())

	client, err := connections.DefaultFactory.CreateApplicationsManagementClient(ctx, *workspace)
	require.NoError(t, err, "failed to create ApplicationsManagementClient")

	connection, err := workspace.Connect(ctx)
	require.NoError(t, err, "failed to connect to workspace")

	customAction, err := clientv2.NewCustomActionClient("", &clientv2.Options{
		BaseURI: strings.TrimRight(connection.Endpoint(), "/"),
		Cred:    &aztoken.AnonymousCredential{},
	}, sdk.NewClientOptions(connection))
	require.NoError(t, err, "failed to create CustomActionClient")

	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	require.NoError(t, err)
	var awsClient aws.AWSCloudControlClient = cloudcontrol.NewFromConfig(cfg)

	return RPTestOptions{
		TestOptions:      test.NewTestOptions(t),
		Workspace:        workspace,
		CustomAction:     customAction,
		ManagementClient: client,
		AWSClient:        awsClient,
		Connection:       connection,
	}
}

// NewTestOptions creates a new TestOptions object with the given testing.T object.
func NewTestOptions(t *testing.T) TestOptions {
	return TestOptions{TestOptions: test.NewTestOptions(t)}
}

// NewRPTest creates a new RPTest instance with the given name, steps and initial resources.
func NewRPTest(t *testing.T, name string, steps []TestStep, initialResources ...unstructured.Unstructured) RPTest {
	// Check if fast cleanup is enabled via environment variable
	// This is useful for CI environments where tests run in isolated clusters
	fastCleanup := os.Getenv("RADIUS_TEST_FAST_CLEANUP") == "true"

	return RPTest{
		Description:      name,
		Name:             name,
		Steps:            steps,
		Options:          NewRPTestOptions(t),
		FastCleanup:      fastCleanup,
		InitialResources: initialResources,
	}
}

// NewPreviewEnvPreSetup creates a PreSetup function that provisions a preview environment
// and configures its Kubernetes namespace for recipe-driven resource deployment.
// It returns the PreSetup function and the environment resource ID.
//
// The preview environment is created via `rad env create <name> --kubernetes-namespace <ns>`,
// which automatically registers a default recipe pack (including container recipes) and sets the
// Kubernetes namespace where recipes will deploy resources.
//
// The environment name is derived from the test name with "-env" suffix to avoid collisions.
// The kubernetesNamespace parameter specifies where recipes should deploy K8s resources —
// this typically matches the test's expected pod namespace (often the test name).
//
// t.Cleanup is registered immediately after env creation to prevent resource leaks.
func NewPreviewEnvPreSetup(testName string, workspaceScope string, kubernetesNamespace string) (preSetup func(ctx context.Context, t *testing.T, test RPTest), envID string) {
	envName := testName + "-env"
	envID = fmt.Sprintf("%s/providers/Radius.Core/environments/%s", workspaceScope, envName)

	preSetup = func(ctx context.Context, t *testing.T, test RPTest) {
		cli := radcli.NewCLI(t, test.Options.ConfigFilePath)

		// Radius.Core environments require their Kubernetes namespace to already exist. Only the
		// namespace named after the test (ct.Name) is auto-created by CreateInitialResources, so when
		// the preview environment uses a different namespace we must create it here before the CLI
		// call, otherwise env creation fails with "Namespace '<ns>' does not exist".
		//
		// In dryRun and enforce it also creates the operator-documented template RoleBinding:
		// enforce rejects the environment without it, and the authz dryRun leg switches the same
		// install to enforce partway through its job, so a dryRun test cannot tell from its own run
		// whether it will be needed. In dryRun the binding only prevents a would-deny; Off skips it.
		nsClient, err := DeploymentTargetK8sClient(test.Options)
		require.NoError(t, err, "failed to build deployment-target Kubernetes client")
		require.NoError(t, PrepareEnvironmentNamespace(ctx, nsClient, kubernetesNamespace, envID), "failed to prepare preview environment namespace")

		// Create the preview environment with the test-specific Kubernetes namespace so recipes
		// know where to deploy resources. Passing the namespace at create time (rather than via a
		// later update) avoids colliding on the default namespace, which the RP rejects when two
		// environments in the same scope share a namespace. Env create also registers the default
		// recipe pack.
		_, err = cli.EnvironmentCreatePreview(ctx, envName, "", kubernetesNamespace)
		require.NoError(t, err, "failed to create preview environment")

		// Register cleanup immediately after create to prevent leaks.
		t.Cleanup(func() {
			_, err := cli.EnvironmentDeletePreview(ctx, envName, "")
			if err != nil {
				t.Logf("failed to delete preview environment %s: %v", envName, err)
			}
		})
	}

	return preSetup, envID
}

const (
	// templateIdentityNamespace, templateIdentityPrefix and templateIdentityRole mirror the
	// chart defaults for the per-environment template identity (deploy/Chart/README.md).
	templateIdentityNamespace = "radius-deployers"
	templateIdentityPrefix    = "radius-template-"
	templateIdentityRole      = "radius-template"
)

// EnvironmentTemplateServiceAccount returns the template service account UCP issues tokens for
// on behalf of environmentID: the prefix and the first 20 hex characters of the SHA-256 of the
// lowercased environment ID.
func EnvironmentTemplateServiceAccount(environmentID string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(environmentID)))
	return templateIdentityPrefix + hex.EncodeToString(sum[:])[:20]
}

// BindEnvironmentTemplateIdentity creates RoleBinding radius-template in namespace,
// granting ClusterRole radius-template to environmentID's template service account. This is the
// administrator prerequisite for a namespace Radius did not create for the environment. Only
// dryRun and enforce check it, so with authorization off (testutil.AuthzInstallMode) it does
// nothing and tests keep the setup an off-mode user has.
func BindEnvironmentTemplateIdentity(ctx context.Context, client k8sclient.Interface, namespace, environmentID string) error {
	mode, err := testutil.AuthzInstallMode()
	if err != nil {
		return err
	}
	return bindEnvironmentTemplateIdentity(ctx, client, mode, namespace, environmentID)
}

func bindEnvironmentTemplateIdentity(ctx context.Context, client k8sclient.Interface, mode authz.Mode, namespace, environmentID string) error {
	if mode == authz.ModeOff {
		return nil
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: templateIdentityRole, Namespace: namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: templateIdentityRole},
		Subjects: []rbacv1.Subject{{
			Kind: rbacv1.ServiceAccountKind, Name: EnvironmentTemplateServiceAccount(environmentID), Namespace: templateIdentityNamespace,
		}},
	}
	// Replace any earlier binding: its role reference is immutable.
	bindings := client.RbacV1().RoleBindings(namespace)
	if err := bindings.Delete(ctx, binding.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	_, err := bindings.Create(ctx, binding, metav1.CreateOptions{})
	return err
}

// NewEnvironmentNamespacePreSetup returns a PreSetup function that prepares namespace for the
// Radius.Core environment environmentName that a test template deploys into the workspace scope,
// as PrepareEnvironmentNamespace does. Use it when a template's environment claims the namespace
// RPTest creates for the test.
func NewEnvironmentNamespacePreSetup(environmentName, namespace string) func(ctx context.Context, t *testing.T, test RPTest) {
	return environmentNamespacePreSetup("Radius.Core/environments", environmentName, namespace)
}

// NewApplicationsCoreEnvironmentNamespacePreSetup returns a PreSetup function that binds the
// template identity of the Applications.Core environment environmentName, which a test template
// deploys into the workspace scope, in namespace. Use it when an application of that environment
// deploys into a namespace RPTest creates for the test (for example the namespace named after
// the test through a kubernetesNamespace extension), because Radius binds only namespaces it
// created for the environment or application.
func NewApplicationsCoreEnvironmentNamespacePreSetup(environmentName, namespace string) func(ctx context.Context, t *testing.T, test RPTest) {
	return environmentNamespacePreSetup("Applications.Core/environments", environmentName, namespace)
}

func environmentNamespacePreSetup(environmentType, environmentName, namespace string) func(ctx context.Context, t *testing.T, test RPTest) {
	return func(ctx context.Context, t *testing.T, test RPTest) {
		nsClient, err := DeploymentTargetK8sClient(test.Options)
		require.NoError(t, err, "failed to build deployment-target Kubernetes client")
		envID := fmt.Sprintf("%s/providers/%s/%s", test.Options.Workspace.Scope, environmentType, environmentName)
		require.NoError(t, PrepareEnvironmentNamespace(ctx, nsClient, namespace, envID), "failed to prepare environment namespace")
	}
}

// NewWorkspaceEnvironmentNamespacePreSetup returns a PreSetup function that binds the template
// identity of the workspace's default environment in namespace, as PrepareEnvironmentNamespace
// does. Use it when a template deploys an application of the default environment into a
// namespace that RPTest creates for the test (for example through a kubernetesNamespace
// extension), because Radius binds only namespaces it created for the environment.
func NewWorkspaceEnvironmentNamespacePreSetup(namespace string) func(ctx context.Context, t *testing.T, test RPTest) {
	return func(ctx context.Context, t *testing.T, test RPTest) {
		require.NotEmpty(t, test.Options.Workspace.Environment, "the workspace has no default environment")
		nsClient, err := DeploymentTargetK8sClient(test.Options)
		require.NoError(t, err, "failed to build deployment-target Kubernetes client")
		require.NoError(t, PrepareEnvironmentNamespace(ctx, nsClient, namespace, test.Options.Workspace.Environment), "failed to prepare application namespace")
	}
}

// CombinePreSetups returns a PreSetup function that runs each of preSetups in order.
func CombinePreSetups(preSetups ...func(ctx context.Context, t *testing.T, test RPTest)) func(ctx context.Context, t *testing.T, test RPTest) {
	return func(ctx context.Context, t *testing.T, test RPTest) {
		for _, preSetup := range preSetups {
			preSetup(ctx, t, test)
		}
	}
}

// PrepareEnvironmentNamespace creates namespace if it does not exist and, in dryRun and enforce,
// binds environmentID's template identity there (BindEnvironmentTemplateIdentity), as an
// administrator does before a Radius.Core environment claims a
// namespace Radius did not create. Enforce rejects such an environment without the binding and
// dryRun logs a would-deny; with authorization off only the namespace is created.
func PrepareEnvironmentNamespace(ctx context.Context, client k8sclient.Interface, namespace, environmentID string) error {
	if err := kubernetes.EnsureNamespace(ctx, client, namespace); err != nil {
		return fmt.Errorf("create namespace %s: %w", namespace, err)
	}
	if err := BindEnvironmentTemplateIdentity(ctx, client, namespace, environmentID); err != nil {
		return fmt.Errorf("bind the template identity of %s in namespace %s: %w", environmentID, namespace, err)
	}
	return nil
}

// K8sSecretResource creates the secret resource from the given namespace, name, secretType and key-value pairs,
// for Initial Resource in NewRPTest().
func K8sSecretResource(namespace, name, secretType string, kv ...any) unstructured.Unstructured {
	if len(kv)%2 != 0 {
		panic("key value pairs must be even")
	}
	data := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		key, ok := kv[i].(string)
		if !ok {
			panic("key must be string")
		}
		switch v := kv[i+1].(type) {
		case string:
			data[key] = []byte(v)
		case []byte:
			data[key] = v
		default:
			panic("value must be string or byte array")
		}
	}

	if secretType == "" {
		secretType = "opaque"
	}

	return unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"type":       secretType,
			"metadata": map[string]any{
				"name":      name,
				"namespace": namespace,
			},
			"data": data,
		},
	}
}

// CreateInitialResources creates a namespace and creates initial resources from the InitialResources field of the
// RPTest struct. It returns an error if either of these operations fail.
func (ct RPTest) CreateInitialResources(ctx context.Context) error {
	nsClient, err := DeploymentTargetK8sClient(ct.Options)
	if err != nil {
		return fmt.Errorf("failed to build deployment-target Kubernetes client: %w", err)
	}

	if err := kubernetes.EnsureNamespace(ctx, nsClient, ct.Name); err != nil {
		return fmt.Errorf("failed to create namespace %s: %w", ct.Name, err)
	}

	for _, r := range ct.InitialResources {
		if err := kubernetes.EnsureNamespace(ctx, nsClient, r.GetNamespace()); err != nil {
			return fmt.Errorf("failed to create namespace %s: %w", r.GetNamespace(), err)
		}
		if err := ct.Options.Client.Create(ctx, &r); err != nil {
			return fmt.Errorf("failed to create resource %#v:  %w", r, err)
		}
	}

	return nil
}

// DeploymentTargetK8sClient returns the Kubernetes client for the cluster that an
// application's resources deploy to. In multi-cluster runs the test sets
// RADIUS_TEST_EXTERNAL_KUBECONFIG to the external (workload) cluster's kubeconfig;
// this mirrors the RADIUS_TARGET_KUBECONFIG contract Radius itself honors, so the
// harness provisions the application namespace on the same cluster Radius deploys
// to and the control-plane cluster is not populated with per-application
// namespaces. When the variable is unset (single-cluster runs) the control-plane
// client is returned unchanged.
func DeploymentTargetK8sClient(options RPTestOptions) (k8sclient.Interface, error) {
	kubeconfigPath := os.Getenv(externalKubeconfigEnvVar)
	if kubeconfigPath == "" {
		return options.K8sClient, nil
	}

	config, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load external kubeconfig from %s=%q: %w", externalKubeconfigEnvVar, kubeconfigPath, err)
	}

	return k8sclient.NewForConfig(config)
}

// Method CleanUpExtensionResources deletes all resources in the given slice of unstructured objects.
func (ct RPTest) CleanUpExtensionResources(ctx context.Context, resources []unstructured.Unstructured) {
	for i := len(resources) - 1; i >= 0; i-- {
		_ = ct.Options.Client.Delete(ctx, &resources[i])
	}
}

// CheckRequiredFeatures checks the test environment for the features that the test requires and skips the test if not, otherwise
// returns an error if there is an issue.
func (ct RPTest) CheckRequiredFeatures(ctx context.Context, t *testing.T) {
	for _, feature := range ct.RequiredFeatures {
		var crd, message, credential string
		var validatorType RequiredFeatureValidatorType
		switch feature {
		case FeatureDapr:
			crd = daprComponentCRD
			message = daprFeatureMessage
			validatorType = RequiredFeatureValidatorTypeCRD
		case FeatureCSIDriver:
			crd = secretProviderClassesCRD
			message = csiDriverMessage
			validatorType = RequiredFeatureValidatorTypeCRD
		case FeatureAWS:
			message = awsMessage
			credential = "aws"
			validatorType = RequiredFeatureValidatorTypeCloud
		case FeatureAzure:
			message = azureMessage
			credential = "azure"
			validatorType = RequiredFeatureValidatorTypeCloud
		default:
			panic(fmt.Sprintf("unsupported feature: %s", feature))
		}

		switch validatorType {
		case RequiredFeatureValidatorTypeCRD:
			err := ct.Options.Client.Get(ctx, client.ObjectKey{Name: crd}, &apiextv1.CustomResourceDefinition{})
			if apierrors.IsNotFound(err) {
				t.Skip(message)
			} else if err != nil {
				require.NoError(t, err, "failed to check for required features")
			}
		case RequiredFeatureValidatorTypeCloud:
			exists := validation.AssertCredentialExists(t, credential)
			if !exists {
				t.Skip(message)
			}
		default:
			panic(fmt.Sprintf("unsupported required features validator type: %s", validatorType))
		}
	}
}

func (ct RPTest) Test(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	ct.CheckRequiredFeatures(ctx, t)

	cli := radcli.NewCLI(t, ct.Options.ConfigFilePath)

	// Capture all logs from all pods (only run one of these as it will monitor everything)
	// This runs each application deployment step as a nested test, with the cleanup as part of the surrounding test.
	// This way we can catch deletion failures and report them as test failures.

	// Each of our tests should be isolated and can run in parallel by default.
	// Some external systems, such as Terraform backends, use shared locks and
	// need opt-in serialization to avoid cross-test contention.
	if !ct.RunSerial {
		t.Parallel()
	}

	logPrefix := os.Getenv(ContainerLogPathEnvVar)
	if logPrefix == "" {
		logPrefix = "./logs/RPTest"
	}

	// Only start capturing controller logs once.
	radiusControllerLogSync.Do(func() {
		_, err := validation.SaveContainerLogs(ctx, ct.Options.K8sClient, "radius-system", logPrefix)
		if err != nil {
			t.Errorf("failed to capture logs from radius controller: %v", err)
		}
	})

	// Start pod watchers for this test.
	watchers := map[string]watch.Interface{}
	for _, step := range ct.Steps {
		if step.K8sObjects == nil {
			continue
		}
		for ns := range step.K8sObjects.Namespaces {
			if _, ok := watchers[ns]; ok {
				continue
			}

			var err error
			watchers[ns], err = validation.SaveContainerLogs(ctx, ct.Options.K8sClient, ns, logPrefix)
			if err != nil {
				t.Errorf("failed to capture logs from radius controller: %v", err)
			}
		}
	}

	// Inside the integration test code we rely on the context for timeout/cancellation functionality.
	// We expect the caller to wire this out to the test timeout system, or a stricter timeout if desired.
	require.GreaterOrEqual(t, len(ct.Steps), 1, "at least one step is required")
	defer ct.CleanUpExtensionResources(ctx, ct.InitialResources)
	err := ct.CreateInitialResources(ctx)
	require.NoError(t, err, "failed to create initial resources")

	if ct.PreSetup != nil {
		ct.PreSetup(ctx, t, ct)
	}

	success := true
	for i, step := range ct.Steps {
		success = t.Run(step.Executor.GetDescription(), func(t *testing.T) {
			defer ct.CleanUpExtensionResources(ctx, step.K8sOutputResources)
			// Deferred after the cleanup so it runs first, including after require.FailNow.
			defer func() {
				if t.Failed() && step.FailureDiagnostics != nil {
					step.FailureDiagnostics(ctx, t, ct)
				}
			}()
			if !success {
				t.Skip("skipping due to previous step failure")
				return
			}

			t.Logf("running step %d of %d: %s", i, len(ct.Steps), step.Executor.GetDescription())
			step.Executor.Execute(ctx, t, ct.Options.TestOptions)
			t.Logf("finished running step %d of %d: %s", i, len(ct.Steps), step.Executor.GetDescription())

			if step.SkipKubernetesOutputResourceValidation {
				t.Logf("skipping validation of resources...")
			} else if step.RPResources == nil || len(step.RPResources.Resources) == 0 {
				require.Fail(t, "no resource set was specified and SkipKubernetesOutputResourceValidation == false, either specify a resource set or set SkipResourceValidation = true ")
			} else {
				// Validate that all expected output resources are created
				t.Logf("validating output resources for %s", step.Executor.GetDescription())
				validation.ValidateRPResources(ctx, t, step.RPResources, ct.Options.ManagementClient)
				t.Logf("finished validating output resources for %s", step.Executor.GetDescription())
			}

			// Validate AWS resources if specified
			if step.AWSResources == nil || len(step.AWSResources.Resources) == 0 {
				t.Logf("no AWS resource set was specified, skipping validation")
			} else {
				// Validate that all expected output resources are created
				t.Logf("validating output resources for %s", step.Executor.GetDescription())
				// Use the AWS CloudControl.Get method to validate that the resources are created
				validation.ValidateAWSResources(ctx, t, step.AWSResources, ct.Options.AWSClient)
				t.Logf("finished validating output resources for %s", step.Executor.GetDescription())
			}

			if step.SkipObjectValidation {
				t.Logf("skipping validation of objects...")
			} else if step.K8sObjects == nil && len(step.K8sOutputResources) == 0 {
				require.Fail(t, "no objects specified and SkipObjectValidation == false, either specify an object set or set SkipObjectValidation = true ")
			} else {
				if step.K8sObjects != nil {
					t.Logf("validating creation of objects for %s", step.Executor.GetDescription())
					validation.ValidateObjectsRunning(ctx, t, ct.Options.K8sClient, ct.Options.DynamicClient, *step.K8sObjects)
					t.Logf("finished validating creation of objects for %s", step.Executor.GetDescription())
				}
			}

			// Custom verification is expected to use `t` to trigger its own assertions
			if step.PostStepVerify != nil {
				t.Logf("running post-deploy verification for %s", step.Executor.GetDescription())
				step.PostStepVerify(ctx, t, ct)
				t.Logf("finished post-deploy verification for %s", step.Executor.GetDescription())
			}
		})
	}

	t.Logf("beginning cleanup phase of %s", ct.Description)

	// If test failed, wait a moment for resources to stabilize before attempting cleanup
	// This helps avoid 409 Conflicts when resources are stuck in "Updating" state after deployment failures
	if t.Failed() {
		t.Logf("test failed, waiting 10 seconds for resources to stabilize before cleanup")
		time.Sleep(10 * time.Second)
	}

	// Track background cleanups for informational logging
	backgroundCleanupCount := 0

	// Cleanup code here will run regardless of pass/fail of subtests
	for _, step := range ct.Steps {
		// Delete AWS resources if they were created. This delete logic is here because deleting a Radius Application
		// will not delete the AWS resources that were created as part of the Bicep deployment.
		if step.AWSResources != nil && len(step.AWSResources.Resources) > 0 {
			for _, resource := range step.AWSResources.Resources {
				if !resource.SkipDeletion {
					t.Logf("deleting %s", resource.Name)

					// Use the AWS CloudControl.Delete method to delete the resource
					err := validation.DeleteAWSResource(ctx, &resource, ct.Options.AWSClient)
					if err != nil {
						t.Logf("failed to delete %s: %s", resource.Name, err)
					}

					// Ensure that the resource is deleted with retries
					notFound := false
					baseWaitTime := 15 * time.Second
					var lastErr error

					for attempt := 1; attempt <= AWSDeletionRetryLimit; attempt++ {
						t.Logf("validating deletion of AWS resource for %s (attempt %d/%d)", ct.Description, attempt, AWSDeletionRetryLimit)

						// Use AWS CloudControl.Get method to validate that the resource is deleted
						notFound, lastErr = validation.IsAWSResourceNotFound(ctx, &resource, ct.Options.AWSClient)

						if notFound {
							t.Logf("AWS resource %s to be deleted was not found", resource.Identifier)
							break
						}

						if lastErr != nil {
							// A delete that is still in flight can surface as a transient error rather than
							// ResourceNotFoundException, so keep retrying instead of failing immediately.
							t.Logf("checking existence of resource %s failed with err: %s", resource.Name, lastErr)
						}

						if attempt == AWSDeletionRetryLimit {
							break
						}

						// Wait with linear backoff
						waitTime := baseWaitTime * time.Duration(attempt)
						t.Logf("waiting for %s before next attempt", waitTime)
						time.Sleep(waitTime)
					}

					require.Truef(t, notFound, "AWS resource %s was present, should be not found (last error: %v)", resource.Identifier, lastErr)
					t.Logf("finished validation of deletion of AWS resource %s for %s", resource.Name, ct.Description)
				} else {
					t.Logf("skipping deletion of %s", resource.Name)
				}
			}
		}

		if (step.RPResources == nil && step.SkipKubernetesOutputResourceValidation) || step.SkipResourceDeletion {
			continue
		}

		for _, resource := range validation.ResourcesInDeletionOrder(step.RPResources) {
			t.Logf("deleting %s", resource.Name)

			if ct.FastCleanup {
				// Fast cleanup: initiate deletion but don't wait for completion
				// This avoids timeout issues with recipe-based resources (like DynamicRP postgres)
				// The cluster cleanup will handle any orphaned resources at the end
				backgroundCleanupCount++
				go func(r validation.RPResource) {
					// Use a background context that won't be canceled when the test finishes
					// Use silent deletion to avoid "Log in goroutine after test has completed" panics
					bgCtx := context.Background() //nolint:usetesting
					_ = validation.DeleteRPResourceSilent(bgCtx, cli, ct.Options.ManagementClient, r)
					// Errors are ignored in fast cleanup mode since it's best-effort
				}(resource)
				t.Logf("initiated background deletion of %s", resource.Name)
			} else {
				// Standard cleanup: wait for deletion to complete
				err := validation.DeleteRPResource(ctx, t, cli, ct.Options.ManagementClient, resource)
				require.NoErrorf(t, err, "failed to delete %s", resource.Name)
				t.Logf("finished deleting %s", resource.Name)

				if step.SkipObjectValidation {
					t.Logf("skipping validation of deletion of pods...")
				} else {
					t.Logf("validating deletion of pods for %s", ct.Description)
					validation.ValidateNoPodsInApplication(ctx, t, ct.Options.K8sClient, TestNamespace, ct.Name)
					t.Logf("finished validation of deletion of pods for %s", ct.Description)
				}
			}
		}
	}

	// Custom verification is expected to use `t` to trigger its own assertions
	if ct.PostDeleteVerify != nil {
		if ct.FastCleanup {
			t.Logf("skipping post-delete verification in fast cleanup mode (background deletions may not be complete)")
		} else {
			t.Logf("running post-delete verification for %s", ct.Description)
			ct.PostDeleteVerify(ctx, t, ct)
			t.Logf("finished post-delete verification for %s", ct.Description)
		}
	}

	// Stop all watchers for the tests.
	for _, watcher := range watchers {
		watcher.Stop()
	}

	// Inform about background cleanups if any were initiated
	if backgroundCleanupCount > 0 {
		t.Logf("Fast cleanup mode: %d resources were deleted in the background", backgroundCleanupCount)
		t.Logf("If you need to debug cleanup issues, re-run with RADIUS_TEST_FAST_CLEANUP=false")
	}

	t.Logf("finished cleanup phase of %s", ct.Description)
}

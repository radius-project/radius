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

package terraform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"time"

	install "github.com/hashicorp/hc-install"
	"github.com/hashicorp/terraform-exec/tfexec"
	tfjson "github.com/hashicorp/terraform-json"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	goretry "github.com/sethvargo/go-retry"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/kubernetesclient/kubernetesclientprovider"
	"github.com/radius-project/radius/pkg/components/metrics"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/paramresolver"
	"github.com/radius-project/radius/pkg/recipes/recipecontext"
	"github.com/radius-project/radius/pkg/recipes/terraform/config"
	"github.com/radius-project/radius/pkg/recipes/terraform/config/backends"
	"github.com/radius-project/radius/pkg/recipes/terraform/config/providers"
	recipes_util "github.com/radius-project/radius/pkg/recipes/util"
	"github.com/radius-project/radius/pkg/retry"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"go.opentelemetry.io/otel/attribute"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	// ErrRecipeNameEmpty is the error when the recipe name is empty.
	ErrRecipeNameEmpty = errors.New("recipe name cannot be empty")
)

// outputMappingValidationMode controls declaration validation during configuration generation.
type outputMappingValidationMode int

const (
	requireValidOutputMappings outputMappingValidationMode = iota
	skipOutputMappingValidation
)

// parameterResolutionMode controls how direct-module {{context.*}} parameter expressions that cannot
// be resolved are handled during configuration generation.
type parameterResolutionMode int

const (
	// strictParameterResolution fails configuration generation on an unresolvable expression.
	strictParameterResolution parameterResolutionMode = iota
	// bestEffortParameterResolution logs unresolvable expressions and passes them through unchanged.
	// It is used when deleting so that a recipe whose expressions no longer resolve can still be destroyed.
	bestEffortParameterResolution
)

var _ TerraformExecutor = (*executor)(nil)

// NewExecutor creates a new Executor with the given UCP connection and secret provider, to execute a Terraform recipe.
func NewExecutor(ucpConn sdk.Connection, secretProvider *secretprovider.SecretProvider, kubernetesClients kubernetesclientprovider.KubernetesClientProvider) *executor {
	return &executor{ucpConn: ucpConn, secretProvider: secretProvider, kubernetesClients: kubernetesClients}
}

// CloudCredentials selects how recipe execution authenticates to the cloud: the AWS and azurerm
// provider configuration, the S3 and azurerm state backends, and state cleanup. The zero value is
// authorization mode off, which reads the registered UCP credential, as does dryRun. Enforce uses
// only temporary AWS tokens that Broker issues for the operation the worker holds, and fails closed
// for Azure. Its kubernetes provider uses tokens Kubernetes issues for that operation, never a
// mounted kubeconfig.
type CloudCredentials struct {
	Mode       authz.Mode
	Broker     credentialbroker.AWSTokenIssuer
	Kubernetes credentialbroker.KubernetesTokenIssuer
}

// registered reports whether recipe execution reads the registered UCP credential. Only enforce
// brokers tokens: dryRun binds no execution records, so a grant would never be held.
func (c CloudCredentials) registered() bool { return c.Mode != authz.ModeEnforce }

// terraformProviders returns the UCP-configured Terraform providers. Off and dryRun build them
// from registered UCP credentials; enforce uses only broker tokens for the held operation.
func (e *executor) terraformProviders() map[string]providers.Provider {
	if e.cloudCredentials.registered() {
		return providers.GetUCPConfiguredTerraformProviders(e.ucpConn, e.secretProvider)
	}
	return providers.GetBrokeredTerraformProviders(e.cloudCredentials.Mode, e.cloudCredentials.Broker, e.cloudCredentials.Kubernetes)
}

// WithCloudCredentials returns e configured to authenticate its cloud requests with c.
func (e *executor) WithCloudCredentials(c CloudCredentials) *executor {
	e.cloudCredentials = c
	return e
}

type executor struct {
	// ucpConn represents the configuration needed to connect to UCP, required to fetch cloud provider credentials.
	ucpConn sdk.Connection

	// secretProvider is the secret store provider used for managing credentials in UCP.
	secretProvider *secretprovider.SecretProvider

	// kubernetesClients provides access to the Kubernetes clients.
	kubernetesClients kubernetesclientprovider.KubernetesClientProvider

	awsCredentials   credentials.CredentialProvider[credentials.AWSCredential]
	azureCredentials credentials.CredentialProvider[credentials.AzureCredential]

	// cloudCredentials selects how Terraform providers, backends and state cleanup authenticate.
	cloudCredentials CloudCredentials

	// deleteStateObject removes a cloud backend's state object after destroy. It is overridden in
	// tests so that they do not reach a real bucket or container.
	deleteStateObject func(ctx context.Context, settings *datamodel.TerraformBackend, auth backends.CloudBackendAuth, key string) error

	// stateEndpointOverride redirects cloud state cleanup at a test storage endpoint. It is empty in
	// production, where the endpoint comes from the backend's region or storage account, and is set
	// only by tests that exercise the real storage SDKs against a stub server.
	stateEndpointOverride string

	// stateTransport carries the HTTP transport those same tests use to keep the Azure blob and token
	// requests inside the stub server. It is nil in production.
	stateTransport policy.Transporter
}

// backendResult carries the extra lifecycle operations each backend needs after Terraform runs.
type backendResult struct {
	// kubernetesSecretName is set only for the Kubernetes backend, whose state secret Radius manages.
	kubernetesSecretName string

	// cloudBackendType and cloudStateKey identify the cloud state object Terraform wrote.
	cloudBackendType string
	cloudStateKey    string
}

// Deploy ensures Terraform is available, creates a working directory, generates a config, and runs Terraform init and
// apply in the working directory, returning an error if any of these steps fail.
func (e *executor) Deploy(ctx context.Context, options Options) (*tfjson.State, error) {
	// Install Terraform
	i := install.NewInstaller()
	tf, err := Install(ctx, i, InstallOptions{RootDir: options.RootDir, LogLevel: options.LogLevel})
	if err != nil {
		return nil, err
	}

	// Set environment variables (including TF_CLI_CONFIG_FILE for the
	// generated .terraformrc) before generateConfig, because generateConfig
	// runs `terraform get` to download the module. Module downloads from
	// authenticated registries need credentials and provider_installation
	// rules in effect at fetch time, not just at apply time.
	auth, err := e.prepareExecution(ctx, tf, options)
	if err != nil {
		return nil, err
	}

	// Create Terraform config in the working directory
	backend, err := e.generateConfig(ctx, tf, options, auth, requireValidOutputMappings, strictParameterResolution)
	if err != nil {
		return nil, err
	}

	// Run TF Init and Apply in the working directory
	stateLockTimeout := getStateLockTimeout(options.StateLockTimeout)
	state, err := initAndApply(ctx, tf, stateLockTimeout)
	if err != nil {
		return nil, err
	}

	if backend.kubernetesSecretName == "" {
		return state, nil
	}

	// Kubernetes creates the state secret during apply. Cloud errors are handled by Terraform.
	kubernetesClient, err := e.kubernetesClients.ClientGoClient()
	if err != nil {
		return nil, fmt.Errorf("error getting kubernetes client: %w", err)
	}

	kubernetesBackend := backends.NewKubernetesBackend(kubernetesClient)
	backendExists, err := kubernetesBackend.ValidateBackendExists(ctx, backend.kubernetesSecretName)
	if err != nil {
		return nil, fmt.Errorf("error retrieving kubernetes secret for terraform state: %w", err)
	} else if !backendExists {
		// The SHA-256 migration can move the state to its other name once Terraform releases its lock.
		moved, err := movedKubernetesState(ctx, kubernetesBackend, options.ResourceRecipe, backend.kubernetesSecretName)
		if err != nil {
			return nil, err
		} else if moved == "" {
			return nil, errors.New("expected kubernetes secret for terraform state is not found")
		}
	}

	return state, nil
}

// Delete ensures Terraform is available, creates a working directory, generates a config, and runs Terraform destroy
// in the working directory, returning an error if any of these steps fail.
func (e *executor) Delete(ctx context.Context, options Options) error {
	logger := ucplog.FromContextOrDiscard(ctx)

	// A recipe whose deploy failed before apply, for example because enforce has no azurerm credentials, has no
	// Kubernetes state. Nothing can be destroyed, so skip before configuring providers, which could fail the same way
	// and leave the resource undeletable.
	if noState, err := e.kubernetesStateAbsent(ctx, options); err != nil {
		logger.Info(fmt.Sprintf("Error checking for Terraform state before delete: %s", err.Error()))
	} else if noState {
		logger.Info("Skipping deletion of recipe resources: Terraform state file backend does not exist.")
		return nil
	}

	// Install Terraform
	i := install.NewInstaller()
	tf, err := Install(ctx, i, InstallOptions{RootDir: options.RootDir, LogLevel: options.LogLevel})
	// Note: We use a global shared binary approach, so we should NOT call i.Remove()
	// as it would remove the shared global binary that other operations might be using.
	// The global binary will persist across operations to eliminate race conditions.
	if err != nil {
		return err
	}

	auth, err := e.prepareExecution(ctx, tf, options)
	if err != nil {
		return err
	}

	// Create Terraform config after setting registry and backend authentication.
	backend, err := e.generateConfig(ctx, tf, options, auth, skipOutputMappingValidation, bestEffortParameterResolution)
	if err != nil {
		return err
	}

	stateLockTimeout := getStateLockTimeout(options.StateLockTimeout)
	if backend.kubernetesSecretName == "" {
		// Native cloud backends handle missing state, locking and permissions.
		if err := initAndDestroy(ctx, tf, stateLockTimeout); err != nil {
			return err
		}

		// Terraform leaves an empty state object behind after destroy. Remove it so deleting a
		// Radius resource does not accumulate orphaned objects in the user's bucket or container.
		// This is best effort: the resources are already destroyed, so a cleanup failure must not
		// fail the delete. Operators can remove leftovers using the logged state key.
		e.deleteCloudState(ctx, options.EnvConfig.TerraformBackend, auth, backend.cloudStateKey)
		return nil
	}

	// Before running terraform init and destroy, ensure that the Terraform state file storage source exists.
	// If the state file source has been deleted or wasn't created due to a failure during apply then
	// terraform initialization will fail due to missing backend source.
	kubernetesClient, err := e.kubernetesClients.ClientGoClient()
	if err != nil {
		return fmt.Errorf("error getting kubernetes client: %w", err)
	}

	kubernetesBackend := backends.NewKubernetesBackend(kubernetesClient)
	backendExists, err := kubernetesBackend.ValidateBackendExists(ctx, backend.kubernetesSecretName)
	if err != nil {
		// Continue with the delete flow for all errors other than backend not found.
		// If it is an intermittent error then the delete flow will fail and should be retried from the client.
		logger.Info(fmt.Sprintf("Error retrieving Terraform state file backend: %s", err.Error()))
	} else if !backendExists {
		// The SHA-256 migration moves a state from its legacy name to its current name in the background. If it moved
		// the state after the backend was resolved, the state is not missing: resolve the backend again and destroy the
		// resources it records, rather than skip the destroy and orphan them.
		moved, err := movedKubernetesState(ctx, kubernetesBackend, options.ResourceRecipe, backend.kubernetesSecretName)
		if err != nil {
			return err
		} else if moved == "" {
			// Skip deletion if the backend does not exist. Delete can't be performed without Terraform state file.
			logger.Info("Skipping deletion of recipe resources: Terraform state file backend does not exist.")
			return nil
		}

		logger.Info("The Terraform state moved after the backend was resolved; resolving the backend again", "secret", moved)
		backend, err = e.generateConfig(ctx, tf, options, auth, skipOutputMappingValidation, bestEffortParameterResolution)
		if err != nil {
			return err
		} else if backend.kubernetesSecretName != moved {
			return fmt.Errorf("the Terraform state of the resource moved to Kubernetes Secret %s while the resource was being deleted; retry the operation", moved)
		}
	}

	// Run TF Destroy in the working directory to delete the resources deployed by the recipe
	err = initAndDestroy(ctx, tf, stateLockTimeout)
	if err != nil {
		return err
	}

	// The SHA-256 migration publishes a copy of a state under its current name before it deletes the legacy state. If
	// the destroy used such a copy before the migration deleted the legacy state, delete it now, or a resource created
	// again with the same ID would use it. It is deleted first, so a retry of a failed delete finds the copy again.
	if current, legacy, err := backends.SecretSuffixes(options.ResourceRecipe); err == nil && backend.kubernetesSecretName == backends.KubernetesBackendNamePrefix+current {
		if err := backends.RetireCopiedState(ctx, kubernetesClient, current, legacy); err != nil {
			return fmt.Errorf("error deleting the legacy copy of the terraform state: %w", err)
		}
	}

	// Delete the kubernetes secret created for terraform state file.
	err = kubernetesClient.CoreV1().
		Secrets(backends.RadiusNamespace).
		Delete(ctx, backend.kubernetesSecretName, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("error deleting kubernetes secret for terraform state: %w", err)
	}

	return nil
}

// kubernetesStateAbsent reports whether the resource uses the Kubernetes backend and neither its current nor its
// legacy state Secret exists. Errors other than not found are returned so the caller keeps the full delete flow.
func (e *executor) kubernetesStateAbsent(ctx context.Context, options Options) (bool, error) {
	if options.EnvConfig != nil && options.EnvConfig.TerraformBackend != nil {
		return false, nil
	}
	current, legacy, err := backends.SecretSuffixes(options.ResourceRecipe)
	if err != nil {
		return false, err
	}
	kubernetesClient, err := e.kubernetesClients.ClientGoClient()
	if err != nil {
		return false, err
	}
	kubernetesBackend := backends.NewKubernetesBackend(kubernetesClient)
	// The SHA-256 migration publishes the current name before it deletes the legacy one, so checking the legacy name
	// first cannot miss a state that moves between the two lookups.
	for _, suffix := range []string{legacy, current} {
		exists, err := kubernetesBackend.ValidateBackendExists(ctx, backends.KubernetesBackendNamePrefix+suffix)
		if err != nil || exists {
			return false, err
		}
	}
	return true, nil
}

// movedKubernetesState returns the name of the Kubernetes Secret that stores the state of the resource under the name
// other than resolved, if that Secret exists. A resource's state has a current (SHA-256) and a legacy (SHA-1) name, and
// the SHA-256 migration moves a state from its legacy name to its current name. See
// https://github.com/radius-project/radius/issues/8084.
func movedKubernetesState(ctx context.Context, backend backends.Backend, resource *recipes.ResourceMetadata, resolved string) (string, error) {
	current, legacy, err := backends.SecretSuffixes(resource)
	if err != nil {
		return "", err
	}

	other := backends.KubernetesBackendNamePrefix + current
	if resolved == other {
		other = backends.KubernetesBackendNamePrefix + legacy
	}

	exists, err := backend.ValidateBackendExists(ctx, other)
	if err != nil {
		return "", fmt.Errorf("error retrieving kubernetes secret for terraform state: %w", err)
	} else if !exists {
		return "", nil
	}

	return other, nil
}

func (e *executor) GetRecipeMetadata(ctx context.Context, options Options) (map[string]any, error) {
	// Install Terraform
	i := install.NewInstaller()
	tf, err := Install(ctx, i, InstallOptions{RootDir: options.RootDir, LogLevel: options.LogLevel})
	if err != nil {
		return nil, err
	}

	tfConfig, err := getTerraformConfig(ctx, tf.WorkingDir(), options)
	if err != nil {
		return nil, err
	}

	result, err := downloadAndInspect(ctx, tf, tfConfig, options)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"parameters": result.Parameters,
	}, nil
}

// prepareExecution merges all process configuration once, before module fetching and init. It returns
// any non-secret backend authentication to be rendered into the generated backend configuration.
func (e executor) prepareExecution(ctx context.Context, tf *tfexec.Terraform, options Options) (backends.CloudBackendAuth, error) {
	var auth backends.CloudBackendAuth
	if options.EnvConfig == nil {
		return auth, nil
	}

	// Populate envVars with the environment variables from current process
	envVars := splitEnvVar(os.Environ())
	recipeConfig := &options.EnvConfig.RecipeConfig
	var envVarUpdate bool

	if len(recipeConfig.Env.AdditionalProperties) > 0 {
		envVarUpdate = true
		maps.Copy(envVars, recipeConfig.Env.AdditionalProperties)
	}

	if len(recipeConfig.EnvSecrets) > 0 {
		for secretName, secretReference := range recipeConfig.EnvSecrets {
			// Extract secret value from the secrets input
			if secretData, ok := options.Secrets[secretReference.Source]; ok {
				if secretValue, ok := secretData.Data[secretReference.Key]; ok {
					envVarUpdate = true
					envVars[secretName] = secretValue
				} else {
					return auth, fmt.Errorf("missing secret key in secret store id: %s", secretReference.Source)
				}
			} else {
				return auth, fmt.Errorf("missing secret source: %s", secretReference.Source)
			}
		}
	}

	// Render a .terraformrc for provider_installation rules and credentials, and
	// point Terraform at it. Both inputs are populated only by the Radius.Core
	// path; Applications.Core leaves them nil/empty so this is a no-op there.
	if recipeConfig.Terraform.ProviderInstallation != nil || len(recipeConfig.Terraform.Credentials) > 0 {
		rcPath, err := writeTerraformCLIConfig(
			tf.WorkingDir(),
			recipeConfig.Terraform.ProviderInstallation,
			recipeConfig.Terraform.Credentials,
			options.Secrets,
		)
		if err != nil {
			return auth, err
		}
		if rcPath != "" {
			envVarUpdate = true
			envVars[envTFCLIConfigFile] = rcPath
		}
	}

	// Set the environment variables for the Terraform process
	if options.EnvConfig.TerraformBackend != nil {
		var err error
		auth, err = e.resolveBackendAuth(ctx, options.EnvConfig.TerraformBackend, tf.WorkingDir(), envVars)
		if err != nil {
			return auth, err
		}
		envVarUpdate = true
	}
	if envVarUpdate {
		if err := tf.SetEnv(envVars); err != nil {
			return auth, fmt.Errorf("failed to set environment variables: %w", err)
		}
	}

	return auth, nil
}

// splitEnvVar splits a slice of environment variables into a map of keys and values.
func splitEnvVar(envVars []string) map[string]string {
	parsedEnvVars := make(map[string]string)
	for _, item := range envVars {
		splits := strings.SplitN(item, "=", 2) // Split on the first "="
		if len(splits) == 2 {
			parsedEnvVars[splits[0]] = splits[1]
		}
	}

	return parsedEnvVars
}

// generateConfig generates Terraform configuration with required inputs for the module, providers and backend to be initialized and applied.
func (e *executor) generateConfig(ctx context.Context, tf *tfexec.Terraform, options Options, auth backends.CloudBackendAuth, validationMode outputMappingValidationMode, paramMode parameterResolutionMode) (*backendResult, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	workingDir := tf.WorkingDir()

	tfConfig, err := getTerraformConfig(ctx, workingDir, options)
	if err != nil {
		return nil, err
	}

	loadedModule, err := downloadAndInspect(ctx, tf, tfConfig, options)
	if err != nil {
		return nil, err
	}

	useOutputMappings := usesOutputMappings(options.EnvRecipe, loadedModule, validationMode)
	if useOutputMappings {
		if err := validateOutputMappings(options.EnvRecipe, loadedModule, validationMode); err != nil {
			return nil, err
		}
	}

	// Generate Terraform providers configuration for required providers and add it to the Terraform configuration.
	logger.Info(fmt.Sprintf("Adding provider config for required providers %+v", loadedModule.RequiredProviders))
	if err := tfConfig.AddProviders(ctx, loadedModule.RequiredProviders, e.terraformProviders(),
		options.EnvConfig, options.Secrets); err != nil {
		return nil, err
	}

	var backendBuilder backends.Builder
	if options.EnvConfig != nil && options.EnvConfig.TerraformBackend != nil {
		backendBuilder = backends.CloudBackend{Settings: options.EnvConfig.TerraformBackend, Auth: auth}
	} else {
		kubernetesClient, err := e.kubernetesClients.ClientGoClient()
		if err != nil {
			return nil, fmt.Errorf("error getting kubernetes client: %w", err)
		}
		backendBuilder = backends.NewKubernetesBackend(kubernetesClient)
	}

	backendConfig, err := tfConfig.AddTerraformBackend(options.ResourceRecipe, backendBuilder)
	if err != nil {
		return nil, err
	}

	result := &backendResult{}
	if backendDetails, ok := backendConfig[backends.BackendKubernetes]; ok {
		backendMap := backendDetails.(map[string]any)
		if secret, ok := backendMap["secret_suffix"]; ok {
			result.kubernetesSecretName = backends.KubernetesBackendNamePrefix + secret.(string)
		}
	}
	// The state key is an opaque hash, so record it: it is the only way an operator can map an
	// object in their bucket or container back to a Radius resource. It holds no credential.
	if backendType, key := backends.StateKey(backendConfig); key != "" {
		result.cloudBackendType = backendType
		result.cloudStateKey = key
		logger.Info(fmt.Sprintf("Using Terraform %s backend with state key %q", backendType, key))
	}

	// Add recipe context parameter to the generated Terraform config's module parameters.
	// This should only be added if the recipe context variable is declared in the downloaded module.
	if loadedModule.ContextVarExists {
		logger.Info("Adding recipe context module result")

		// Create the recipe context object to be passed to the recipe deployment
		recipectx, err := recipecontext.New(options.ResourceRecipe, options.EnvConfig)
		if err != nil {
			return nil, err
		}

		//update the recipe context with connected resources properties
		if options.ResourceRecipe != nil {
			recipectx.Resource.Connections = options.ResourceRecipe.ConnectedResourcesProperties
		}

		if err = tfConfig.AddRecipeContext(ctx, options.EnvRecipe.Name, recipectx); err != nil {
			return nil, err
		}
	} else {
		// Direct module path: the module does not declare a recipe context variable, so instead of
		// injecting context we resolve {{context.*}} expressions embedded in the recipe parameters.
		logger.Info("Direct module detected, resolving parameter expressions")

		recipectx, err := recipecontext.New(options.ResourceRecipe, options.EnvConfig)
		if err != nil {
			return nil, err
		}

		if options.ResourceRecipe != nil {
			recipectx.Resource.Connections = options.ResourceRecipe.ConnectedResourcesProperties
		}

		// Merge environment-level and resource-level parameters (resource parameters take precedence),
		// then resolve any {{context.*}} expressions against the recipe context.
		var resourceParams map[string]any
		if options.ResourceRecipe != nil {
			resourceParams = options.ResourceRecipe.Parameters
		}
		mergedParams := recipes_util.ShallowMergeParameters(options.EnvRecipe.Parameters, resourceParams)
		resolvedParams, err := resolveDirectModuleParameters(mergedParams, recipectx, paramMode)
		if err != nil {
			if paramMode != bestEffortParameterResolution {
				return nil, err
			}
			logger.Info("Some recipe parameter expressions could not be resolved and are passed through unchanged", "error", err.Error())
		}
		if resolvedParams != nil {
			tfConfig.Module[options.EnvRecipe.Name].SetParams(config.RecipeParams(resolvedParams))
		}
	}
	if useOutputMappings {
		// Explicit mappings take precedence over a wrapped result output during deployment, matching
		// prepareRecipeResponse. Generate each referenced output so it is available in Terraform state.
		if err = tfConfig.AddMappedOutputs(options.EnvRecipe.Name, options.EnvRecipe.Outputs, loadedModule.OutputSensitivity, false); err != nil {
			return nil, err
		}
		// SecretOutputs are always treated as secrets — force their generated output blocks sensitive so
		// a module output the module did not itself mark sensitive (e.g. AVM primaryConnectionString) is
		// still redacted in Terraform's stdout/stderr, which Radius streams into logs.
		if err = tfConfig.AddMappedOutputs(options.EnvRecipe.Name, options.EnvRecipe.SecretOutputs, loadedModule.OutputSensitivity, true); err != nil {
			return nil, err
		}
	} else if loadedModule.ResultOutputExists {
		if err = tfConfig.AddOutputs(options.EnvRecipe.Name); err != nil {
			return nil, err
		}
	} else {
		// Direct module without a mapping: re-export every module output so they are present in
		// the Terraform state and pass through unchanged (mirrors prepareRecipeResponse). Terraform
		// does not expose child module outputs as root outputs unless they are re-declared here.
		if err = tfConfig.AddAllOutputs(options.EnvRecipe.Name, loadedModule.OutputSensitivity); err != nil {
			return nil, err
		}
	}

	// Add more configurations here.

	// Ensure that we need to save the configuration after adding providers and recipecontext.
	if err := tfConfig.Save(ctx, workingDir); err != nil {
		return nil, err
	}

	return result, nil
}

// resolveDirectModuleParameters resolves {{context.*}} expressions in direct-module parameters. In
// best-effort mode unresolved expressions are kept verbatim and the returned error is informational.
func resolveDirectModuleParameters(params map[string]any, recipectx *recipecontext.Context, mode parameterResolutionMode) (map[string]any, error) {
	if mode == bestEffortParameterResolution {
		return paramresolver.ResolveParameterExpressionsBestEffort(params, recipectx)
	}
	return paramresolver.ResolveParameterExpressions(params, recipectx)
}

func usesOutputMappings(definition *recipes.EnvironmentDefinition, module *moduleInspectResult, validationMode outputMappingValidationMode) bool {
	hasMappings := len(definition.Outputs) > 0 || len(definition.SecretOutputs) > 0
	return hasMappings && (validationMode == requireValidOutputMappings || !module.ResultOutputExists)
}

func validateOutputMappings(definition *recipes.EnvironmentDefinition, module *moduleInspectResult, validationMode outputMappingValidationMode) error {
	if validationMode == skipOutputMappingValidation {
		return nil
	}

	declaredOutputs := make([]string, 0, len(module.OutputSensitivity))
	for outputName := range module.OutputSensitivity {
		declaredOutputs = append(declaredOutputs, outputName)
	}

	return recipes_util.ValidateOutputsMapping(
		definition.Name,
		definition.ResourceType,
		declaredOutputs,
		definition.Outputs,
		definition.SecretOutputs)
}

// getTerraformConfig initializes the Terraform json config with provided module source and saves it
func getTerraformConfig(ctx context.Context, workingDir string, options Options) (*config.TerraformConfig, error) {
	// Generate Terraform json config in the working directory
	// Use recipe name as a local reference to the module.
	// Modules are downloaded in a subdirectory in the working directory. Name of the module specified in the
	// configuration is used as subdirectory name under .terraform/modules directory.
	// https://developer.hashicorp.com/terraform/tutorials/modules/module-use#understand-how-modules-work
	localModuleName := options.EnvRecipe.Name
	if localModuleName == "" {
		return nil, ErrRecipeNameEmpty
	}

	// Create Terraform configuration containing module information with the given recipe parameters.
	tfConfig, err := config.New(ctx, localModuleName, options.EnvRecipe, options.ResourceRecipe)
	if err != nil {
		return nil, err
	}

	// Before downloading the module, Teraform configuration needs to be persisted in the working directory.
	// Terraform Get command uses this config file to download module from the source specified in the config.
	if err := tfConfig.Save(ctx, workingDir); err != nil {
		return nil, err
	}

	return tfConfig, nil
}

// getStateLockTimeout returns the configured state lock timeout or the default if not set.
func getStateLockTimeout(timeout string) string {
	if timeout == "" {
		return DefaultStateLockTimeout
	}
	return timeout
}

// initAndApply runs Terraform init and apply in the provided working directory.
func initAndApply(ctx context.Context, tf *tfexec.Terraform, stateLockTimeout string) (*tfjson.State, error) {
	logger := ucplog.FromContextOrDiscard(ctx)

	// Initialize Terraform
	logger.Info("Initializing Terraform")
	terraformInitStartTime := time.Now()
	if err := initializeTerraform(ctx, tf); err != nil {
		metrics.DefaultRecipeEngineMetrics.RecordTerraformInitializationDuration(ctx, terraformInitStartTime,
			[]attribute.KeyValue{metrics.OperationStateAttrKey.String(metrics.FailedOperationState)})

		return nil, fmt.Errorf("terraform init failure: %w", err)
	}
	metrics.DefaultRecipeEngineMetrics.RecordTerraformInitializationDuration(ctx, terraformInitStartTime,
		[]attribute.KeyValue{metrics.OperationStateAttrKey.String(metrics.SuccessfulOperationState)})

	// Apply Terraform configuration with state lock timeout
	logger.Info("Running Terraform apply with state lock timeout: " + stateLockTimeout)
	if err := tf.Apply(ctx, tfexec.Lock(true), tfexec.LockTimeout(stateLockTimeout)); err != nil {
		return nil, fmt.Errorf("terraform apply failure: %w", err)
	}

	// Load Terraform state to retrieve the outputs
	logger.Info("Fetching Terraform state")

	// Verify terraform binary is still accessible before state operation
	if execPath := tf.ExecPath(); execPath != "" {
		if _, err := os.Stat(execPath); err != nil {
			logger.Info(fmt.Sprintf("ERROR: Terraform binary missing at state fetch: %s", err.Error()))
			return nil, fmt.Errorf("terraform binary file not found: %w", err)
		}
	}

	// Suppress stdout during tf.Show to prevent Terraform state (which may
	// contain sensitive values) from being written to the Radius logs.
	tf.SetStdout(io.Discard)
	defer tf.SetStdout(&tfLogWrapper{logger: logger})

	return tf.Show(ctx)
}

// initAndDestroy runs Terraform init and destroy in the provided working directory.
func initAndDestroy(ctx context.Context, tf *tfexec.Terraform, stateLockTimeout string) error {
	logger := ucplog.FromContextOrDiscard(ctx)

	// Initialize Terraform
	logger.Info("Initializing Terraform")
	terraformInitStartTime := time.Now()
	if err := initializeTerraform(ctx, tf); err != nil {
		metrics.DefaultRecipeEngineMetrics.RecordTerraformInitializationDuration(ctx, terraformInitStartTime,
			[]attribute.KeyValue{metrics.OperationStateAttrKey.String(metrics.FailedOperationState)})

		return fmt.Errorf("terraform init failure: %w", err)
	}
	metrics.DefaultRecipeEngineMetrics.RecordTerraformInitializationDuration(ctx, terraformInitStartTime, nil)

	// Destroy Terraform configuration with state lock timeout
	logger.Info("Running Terraform destroy with state lock timeout: " + stateLockTimeout)
	if err := tf.Destroy(ctx, tfexec.Lock(true), tfexec.LockTimeout(stateLockTimeout)); err != nil {
		return fmt.Errorf("terraform destroy failure: %w", err)
	}

	return nil
}

func initializeTerraform(ctx context.Context, tf *tfexec.Terraform) error {
	backoff := goretry.WithMaxRetries(2, goretry.NewExponential(time.Second))
	retryer := retry.NewRetryer(&retry.RetryConfig{BackoffStrategy: backoff})
	return retryTerraformInit(ctx, retryer, func(ctx context.Context) error {
		return tf.Init(ctx)
	})
}

func retryTerraformInit(ctx context.Context, retryer *retry.Retryer, initFn func(context.Context) error) error {
	return retryer.RetryFunc(ctx, func(ctx context.Context) error {
		err := initFn(ctx)
		if err != nil && isTransientTerraformInitError(err) {
			return retry.RetryableError(err)
		}

		return err
	})
}

func isTransientTerraformInitError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}

	message := strings.ToLower(strings.Join(strings.Fields(err.Error()), " "))
	if !strings.Contains(message, "failed to request discovery document") {
		return false
	}

	transientErrors := []string{
		"client.timeout exceeded",
		"context deadline exceeded",
		"connection refused",
		"connection reset",
		"no such host",
		"temporary failure in name resolution",
		"tls handshake timeout",
		"unexpected eof",
	}
	for _, transientError := range transientErrors {
		if strings.Contains(message, transientError) {
			return true
		}
	}

	return false
}

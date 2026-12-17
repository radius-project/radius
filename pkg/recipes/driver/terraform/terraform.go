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
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/aws/arnproperties"
	"github.com/radius-project/radius/pkg/components/kubernetesclient/kubernetesclientprovider"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"

	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/driver"
	"github.com/radius-project/radius/pkg/recipes/terraform"
	recipes_util "github.com/radius-project/radius/pkg/recipes/util"
	"github.com/radius-project/radius/pkg/sdk"
	resources "github.com/radius-project/radius/pkg/ucp/resources"
	awsresources "github.com/radius-project/radius/pkg/ucp/resources/aws"
	kubernetesresources "github.com/radius-project/radius/pkg/ucp/resources/kubernetes"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/radius-project/radius/pkg/ucp/util"

	tfjson "github.com/hashicorp/terraform-json"
)

var _ driver.Driver = (*terraformDriver)(nil)

// NewTerraformDriver creates a new instance of driver to execute a Terraform recipe.
func NewTerraformDriver(ucpConn sdk.Connection, secretProvider *secretprovider.SecretProvider, options TerraformOptions, kubernetesClients kubernetesclientprovider.KubernetesClientProvider) driver.Driver {
	return &terraformDriver{
		terraformExecutor: terraform.NewExecutor(ucpConn, secretProvider, kubernetesClients).WithCloudCredentials(options.CloudCredentials),
		options:           options,
	}
}

// Options represents the options required for execution of Terraform driver.
type TerraformOptions struct {
	// Path is the path to the directory mounted to the container where terraform can be installed and executed.
	Path string

	// LogLevel is the log level for Terraform execution. Valid values: TRACE, DEBUG, INFO, WARN, ERROR, OFF. Default: ERROR.
	LogLevel string

	// CloudCredentials selects how state cleanup authenticates to cloud storage. The zero value is
	// authorization mode off, which reads the registered UCP credential, as does dryRun.
	CloudCredentials terraform.CloudCredentials
}

// terraformDriver represents a driver to interact with Terraform Recipe - deploy recipe, delete resources, etc.
type terraformDriver struct {
	// terraformExecutor is used to execute Terraform commands - deploy, destroy, etc.
	terraformExecutor terraform.TerraformExecutor

	// options contains options required to execute a Terraform recipe, such as the path to the directory mounted to the container where Terraform can be executed in sub directories.
	options TerraformOptions
}

// Execute creates a unique directory for each execution of terraform and deploys the recipe using the
// the Terraform CLI through terraform-exec. It returns a RecipeOutput or an error if the deployment fails.
func (d *terraformDriver) Execute(ctx context.Context, opts driver.ExecuteOptions) (*recipes.RecipeOutput, error) {
	if opts.Recipe.RecoverExecution {
		return nil, fmt.Errorf("terraform execution %s cannot be recovered safely: executor exposes Deploy/Delete but no operation-specific completion or process-quiescence proof; state locks and target state alone do not prove apply completed; refusing replay", opts.Recipe.ExecutionID)
	}
	logger := ucplog.FromContextOrDiscard(ctx)

	requestDirPath, err := d.createExecutionDirectory(ctx, opts.Recipe, opts.Definition)
	if err != nil {
		return nil, recipes.NewRecipeError(recipes.RecipeDeploymentFailed, err.Error(), recipes_util.RecipeSetupError, recipes.GetErrorDetails(err))
	}
	defer func() {
		if err := os.RemoveAll(requestDirPath); err != nil {
			logger.Info(fmt.Sprintf("Failed to cleanup Terraform execution directory %q. Err: %s", requestDirPath, err.Error()))
		}
	}()

	// Get the secret store ID associated with the git private terraform repository source.
	secretStoreID, err := GetPrivateGitRepoSecretStoreID(opts.Configuration, opts.Definition.TemplatePath)
	if err != nil {
		return nil, err
	}

	// Add credential information to .gitconfig for module source of type git if applicable.
	err = addSecretsToGitConfigIfApplicable(secretStoreID, opts.Secrets, requestDirPath, opts.Definition.TemplatePath)
	if err != nil {
		return nil, err
	}

	tfState, err := d.terraformExecutor.Deploy(ctx, terraform.Options{
		RootDir:          requestDirPath,
		EnvConfig:        &opts.Configuration,
		ResourceRecipe:   &opts.Recipe,
		EnvRecipe:        &opts.Definition,
		Secrets:          opts.Secrets,
		StateLockTimeout: terraform.DefaultStateLockTimeout,
		LogLevel:         d.options.LogLevel,
	})

	unsetError := unsetGitConfigForDirIfApplicable(secretStoreID, opts.Secrets, requestDirPath, opts.Definition.TemplatePath)
	if unsetError != nil {
		return nil, unsetError
	}

	if err != nil {
		// OutputMappingError is raised before apply and must be reported as a setup failure.
		if _, ok := errors.AsType[*recipes_util.OutputMappingError](err); ok {
			return nil, recipes.NewRecipeError(recipes.InvalidRecipeOutputs, err.Error(), recipes_util.RecipeSetupError, recipes.GetErrorDetails(err))
		}
		// Unresolvable parameter expressions are reported as execution errors, not setup errors, so a
		// later delete still cleans up resources from an earlier successful deployment.
		return nil, recipes.NewRecipeError(recipes.RecipeDeploymentFailed, err.Error(), recipes_util.ExecutionError, recipes.GetErrorDetails(err))
	}

	recipeOutputs, err := d.prepareRecipeResponse(ctx, opts.BaseOptions.Definition, opts.Configuration, tfState)
	if err != nil {
		if _, ok := errors.AsType[*recipes_util.MissingOutputValuesError](err); ok {
			return nil, recipes.NewRecipeError(recipes.InvalidRecipeOutputs, err.Error(), recipes_util.ExecutionError, recipes.GetErrorDetails(err))
		}
		return nil, recipes.NewRecipeError(recipes.InvalidRecipeOutputs, fmt.Sprintf("failed to read the recipe output %q: %s", recipes.ResultPropertyName, err.Error()), recipes_util.ExecutionError, recipes.GetErrorDetails(err))
	}

	return recipeOutputs, nil
}

// Delete creates a unique directory for each execution of terraform and deletes the resources deployed by the Terraform module
// using the Terraform CLI through terraform-exec. It returns an error if the deletion fails.
func (d *terraformDriver) Delete(ctx context.Context, opts driver.DeleteOptions) error {
	logger := ucplog.FromContextOrDiscard(ctx)

	requestDirPath, err := d.createExecutionDirectory(ctx, opts.Recipe, opts.Definition)
	if err != nil {
		return recipes.NewRecipeError(recipes.RecipeDeletionFailed, err.Error(), "", recipes.GetErrorDetails(err))
	}
	defer func() {
		if err := os.RemoveAll(requestDirPath); err != nil {
			logger.Info(fmt.Sprintf("Failed to cleanup Terraform execution directory %q. Err: %s", requestDirPath, err.Error()))
		}
	}()

	// Get the secret store ID associated with the git private terraform repository source.
	secretStoreID, err := GetPrivateGitRepoSecretStoreID(opts.Configuration, opts.Definition.TemplatePath)
	if err != nil {
		return err
	}

	// Add credential information to .gitconfig for module source of type git if applicable.
	err = addSecretsToGitConfigIfApplicable(secretStoreID, opts.Secrets, requestDirPath, opts.Definition.TemplatePath)
	if err != nil {
		return err
	}

	err = d.terraformExecutor.Delete(ctx, terraform.Options{
		RootDir:          requestDirPath,
		EnvConfig:        &opts.Configuration,
		ResourceRecipe:   &opts.Recipe,
		EnvRecipe:        &opts.Definition,
		Secrets:          opts.Secrets,
		StateLockTimeout: terraform.DefaultStateLockTimeout,
		LogLevel:         d.options.LogLevel,
	})

	unsetError := unsetGitConfigForDirIfApplicable(secretStoreID, opts.Secrets, requestDirPath, opts.Definition.TemplatePath)
	if unsetError != nil {
		return unsetError
	}

	if err != nil {
		return recipes.NewRecipeError(recipes.RecipeDeletionFailed, err.Error(), "", recipes.GetErrorDetails(err))
	}

	return nil
}

// prepareRecipeResponse populates the recipe response from the module output named "result" and the
// resources deployed by the Terraform module. The outputs and resources are retrieved from the input Terraform JSON state.
//
// Output resolution precedence (direct module support):
//   - If an `outputs` mapping is configured on the definition, it takes precedence: all module outputs
//     are collected flat and then renamed via the mapping.
//   - If no `outputs` mapping exists and the module has a `result` output, the module is treated as a
//     wrapped recipe (existing behavior).
//   - If neither is present, all module outputs pass through unchanged.
func (d *terraformDriver) prepareRecipeResponse(ctx context.Context, definition recipes.EnvironmentDefinition, configuration recipes.Configuration, tfState *tfjson.State) (*recipes.RecipeOutput, error) {
	// We need to use reflect.DeepEqual to compare the struct that has a slice with an empty struct.
	// The reason is that Go does not allow comparison of structs that contain slices.
	// Please see: https://go.dev/ref/spec#Comparison_operators.
	if tfState == nil || reflect.DeepEqual(*tfState, tfjson.State{}) {
		return &recipes.RecipeOutput{}, errors.New("terraform state is empty")
	}

	recipeResponse := &recipes.RecipeOutput{}
	var moduleOutputs map[string]*tfjson.StateOutput
	if tfState.Values != nil {
		moduleOutputs = tfState.Values.Outputs
	}

	hasOutputsMapping := len(definition.Outputs) > 0 || len(definition.SecretOutputs) > 0
	_, hasResultOutput := moduleOutputs[recipes.ResultPropertyName]

	if hasOutputsMapping {
		// Direct module with outputs mapping — collect all outputs flat, then apply mapping.
		values, secrets := collectFlatOutputs(moduleOutputs)
		mappedValues, mappedSecrets, err := recipes_util.ApplyOutputsMapping(values, secrets, definition.Outputs, definition.SecretOutputs)
		if err != nil {
			return &recipes.RecipeOutput{}, fmt.Errorf("recipe %q for resource type %q: %w", definition.Name, definition.ResourceType, err)
		}
		recipeResponse.Values = mappedValues
		recipeResponse.Secrets = mappedSecrets
	} else if moduleOutputs != nil {
		if hasResultOutput {
			// Wrapped recipe — use existing result output parsing.
			if result, ok := moduleOutputs[recipes.ResultPropertyName].Value.(map[string]any); ok {
				err := recipeResponse.PrepareRecipeResponse(result)
				if err != nil {
					return &recipes.RecipeOutput{}, err
				}
			}
		} else {
			// Direct module without mapping — pass through all outputs unchanged.
			values, secrets := collectFlatOutputs(moduleOutputs)
			recipeResponse.Values = values
			recipeResponse.Secrets = secrets
		}
	}

	recipeResponse.Status = &rpv1.RecipeStatus{
		TemplateKind:    recipes.TemplateKindTerraform,
		TemplatePath:    definition.TemplatePath,
		TemplateVersion: definition.TemplateVersion,
	}

	var deployedResources []string
	if tfState.Values != nil && tfState.Values.RootModule != nil {
		var err error
		deployedResources, err = d.getDeployedOutputResources(ctx, tfState.Values.RootModule, configuration, recipeResponse)
		if err != nil {
			return &recipes.RecipeOutput{}, err
		}
	}

	// Resources the recipe returns in result.resources take precedence over deployed resources with the same ID,
	// compared case-insensitively. Move the provider resource ID to the ID that is kept only when both IDs name the
	// same resource: AWS resource names are case-sensitive, so "orders" and "Orders" are different topics.
	resultResourceIDs := map[string]string{}
	for _, val := range recipeResponse.Resources {
		resultResourceIDs[strings.ToLower(val)] = val
	}

	for _, val := range deployedResources {
		kept, ok := resultResourceIDs[strings.ToLower(val)]
		if !ok {
			recipeResponse.Resources = append(recipeResponse.Resources, val)
			continue
		}
		providerResourceID := recipeResponse.ProviderResourceID(val)
		if kept == val || providerResourceID == "" {
			continue
		}
		if recipeResponse.ProviderResourceID(kept) == "" && sameResourceName(kept, val) {
			recipeResponse.SetProviderResourceID(kept, providerResourceID)
		}
		delete(recipeResponse.ProviderResourceIDs, val)
	}

	return recipeResponse, nil
}

// sameResourceName reports whether two resource IDs that are equal ignoring case also have the same resource names,
// compared case-sensitively. Scopes and resource types are compared ignoring case.
func sameResourceName(x string, y string) bool {
	xID, err := resources.ParseResource(x)
	if err != nil {
		return false
	}
	yID, err := resources.ParseResource(y)
	if err != nil {
		return false
	}

	xTypes, yTypes := xID.TypeSegments(), yID.TypeSegments()
	if len(xTypes) != len(yTypes) {
		return false
	}
	for i := range xTypes {
		if xTypes[i].Name != yTypes[i].Name {
			return false
		}
	}
	return true
}

// createExecutionDirectory creates a unique directory for each execution of terraform.
func (d *terraformDriver) createExecutionDirectory(ctx context.Context, recipe recipes.ResourceMetadata, definition recipes.EnvironmentDefinition) (string, error) {
	logger := ucplog.FromContextOrDiscard(ctx)

	if d.options.Path == "" {
		return "", fmt.Errorf("path is a required option for Terraform driver")
	}

	// We need a unique directory per execution of terraform. We generate this using the unique operation id of the async request so that names are always unique,
	// but we can also trace them to the resource we were working on through operationID. UUID is added to the path to prevent overwrite across retries for same ARM request.
	dirID := ""
	armCtx := v1.ARMRequestContextFromContext(ctx)
	if armCtx.OperationID != uuid.Nil() {
		dirID = armCtx.OperationID.String() + "-" + uuid.New().String()
	} else {
		// If the operationID is nil, we generate a new UUID for unique directory name combined with resource id so that we can trace it to the resource.
		// Ideally operationID should not be nil.
		logger.Info("Empty operation ID provided in the request context, using uuid to generate a unique directory name")
		dirID = util.NormalizeStringToLower(recipe.ResourceID) + "-" + uuid.New().String()
	}
	requestDirPath := filepath.Join(d.options.Path, dirID)

	logger.Info(fmt.Sprintf("Deploying terraform recipe: %q, template: %q, execution directory: %q", recipe.Name, definition.TemplatePath, requestDirPath))
	if err := os.MkdirAll(requestDirPath, 0755); err != nil {
		return "", fmt.Errorf("failed to create directory %q to execute terraform: %s", requestDirPath, err.Error())
	}

	return requestDirPath, nil
}

// GetRecipeMetadata returns the Terraform Recipe parameters by downloading the module and retrieving variable information
func (d *terraformDriver) GetRecipeMetadata(ctx context.Context, opts driver.BaseOptions) (map[string]any, error) {
	logger := ucplog.FromContextOrDiscard(ctx)

	requestDirPath, err := d.createExecutionDirectory(ctx, opts.Recipe, opts.Definition)
	if err != nil {
		return nil, recipes.NewRecipeError(recipes.RecipeGetMetadataFailed, err.Error(), "", recipes.GetErrorDetails(err))
	}
	defer func() {
		if err := os.RemoveAll(requestDirPath); err != nil {
			logger.Info(fmt.Sprintf("Failed to cleanup Terraform execution directory %q. Err: %s", requestDirPath, err.Error()))
		}
	}()

	// Get the secret store ID associated with the git private terraform repository source.
	secretStoreID, err := GetPrivateGitRepoSecretStoreID(opts.Configuration, opts.Definition.TemplatePath)
	if err != nil {
		return nil, err
	}

	// Add credential information to .gitconfig for module source of type git if applicable.
	err = addSecretsToGitConfigIfApplicable(secretStoreID, opts.Secrets, requestDirPath, opts.Definition.TemplatePath)
	if err != nil {
		return nil, err
	}

	recipeData, err := d.terraformExecutor.GetRecipeMetadata(ctx, terraform.Options{
		RootDir:        requestDirPath,
		ResourceRecipe: &opts.Recipe,
		EnvRecipe:      &opts.Definition,
		EnvConfig:      &opts.Configuration,
		LogLevel:       d.options.LogLevel,
	})

	unsetError := unsetGitConfigForDirIfApplicable(secretStoreID, opts.Secrets, requestDirPath, opts.Definition.TemplatePath)
	if unsetError != nil {
		return nil, unsetError
	}

	if err != nil {
		return nil, recipes.NewRecipeError(recipes.RecipeGetMetadataFailed, err.Error(), "", recipes.GetErrorDetails(err))
	}

	return recipeData, nil
}

// FindSecretIDs is used to retrieve a map of secretStoreIDs and corresponding secret keys.
// associated with the given environment configuration and environment definition.
func (d *terraformDriver) FindSecretIDs(ctx context.Context, envConfig recipes.Configuration, definition recipes.EnvironmentDefinition) (secretStoreIDResourceKeys map[string][]string, err error) {
	secretStoreIDResourceKeys = make(map[string][]string)

	// Get the secret store ID associated with the git private terraform repository source.
	secretStoreID, err := GetPrivateGitRepoSecretStoreID(envConfig, definition.TemplatePath)
	if err != nil {
		return nil, err
	}

	if secretStoreID != "" {
		secretStoreIDResourceKeys[secretStoreID] = []string{PrivateRegistrySecretKey_Pat, PrivateRegistrySecretKey_Username}
	}

	// Get the secret IDs and associated keys in provider configuration and environment variables
	providerSecretIDs := terraform.GetProviderEnvSecretIDs(envConfig)

	// Merge secretStoreIDResourceKeys with providerSecretIDs
	for secretStoreID, keys := range providerSecretIDs {
		if _, ok := secretStoreIDResourceKeys[secretStoreID]; !ok {
			secretStoreIDResourceKeys[secretStoreID] = keys
		} else {
			secretStoreIDResourceKeys[secretStoreID] = append(secretStoreIDResourceKeys[secretStoreID], keys...)
		}
	}

	// Include secrets referenced by terraformrc.credentials (Radius.Core path).
	// Each credentials entry references a secret store that must expose a "token"
	// key, which the driver writes into the generated .terraformrc.
	for _, cred := range envConfig.RecipeConfig.Terraform.Credentials {
		if cred.Secret == "" {
			continue
		}
		if _, ok := secretStoreIDResourceKeys[cred.Secret]; !ok {
			secretStoreIDResourceKeys[cred.Secret] = []string{terraform.TerraformCredentialsTokenKey}
		} else {
			secretStoreIDResourceKeys[cred.Secret] = append(secretStoreIDResourceKeys[cred.Secret], terraform.TerraformCredentialsTokenKey)
		}
	}

	return secretStoreIDResourceKeys, nil
}

// getDeployedOutputResources is used to the get the resource IDs by parsing the terraform state for resource information and using it to create UCP qualified IDs.
// Currently only Azure, AWS and Kubernetes providers are supported by output resources.
// It records the ARN of each AWS resource as its provider resource ID on output.
// It returns only resources that the recipe manages and skips resources that the recipe reads with a data block.
// Radius treats output resources as owned by the recipe resource and can delete them.
func (d *terraformDriver) getDeployedOutputResources(ctx context.Context, module *tfjson.StateModule, configuration recipes.Configuration, output *recipes.RecipeOutput) ([]string, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	recipeResources := []string{}
	if module == nil {
		return recipeResources, nil
	}

	for _, resource := range module.Resources {
		if resource.Mode != tfjson.ManagedResourceMode {
			continue
		}

		switch resource.ProviderName {
		case TerraformKubernetesProvider:
			var resourceType, resourceName, namespace, provider string
			// For resource type "kubernetes_manifest" get the required details from the manifest property.
			// https://registry.terraform.io/providers/hashicorp/kubernetes/latest/docs/resources/manifest
			if resource.Type == "kubernetes_manifest" {
				if manifest, ok := resource.AttributeValues["manifest"].(map[string]any); ok {
					if metadata, ok := manifest["metadata"].(map[string]any); ok {
						if name, ok := metadata["name"].(string); ok {
							resourceName = name
						}
						if ns, ok := metadata["namespace"].(string); ok {
							namespace = ns
						}
					}

					if apiVersion, ok := manifest["apiVersion"].(string); ok {
						providerVersion := strings.Split(apiVersion, "/")
						if len(providerVersion) == 0 {
							return []string{}, errors.New("apiVersion is empty")
						}
						provider = providerVersion[0]
					} else {
						return []string{}, errors.New("unable to get apiVersion information from the resource")
					}

					if kind, ok := manifest["kind"].(string); ok {
						resourceType = kind
					}
				}
			} else {
				// Kubernetes resource types are prefixed with "kubernetes_" keyword, remove the prefix
				// Removing the "_" separator from the resource type. Ex: kubernetes_service_account -> serviceaccount
				resourceType = strings.Join(strings.Split(resource.Type, "_")[1:], "")

				if resource.AttributeValues != nil {
					if metadataList, ok := resource.AttributeValues["metadata"].([]any); ok {
						if len(metadataList) == 0 {
							return []string{}, errors.New("")
						}
						metadata := metadataList[0].(map[string]any)
						if name, ok := metadata["name"].(string); ok {
							resourceName = name
						}
						if ns, ok := metadata["namespace"].(string); ok {
							namespace = ns
						}
					}

				}
			}
			kubernetesResourceID, err := kubernetesresources.ToUCPResourceID(namespace, resourceType, resourceName, provider)
			if err != nil {
				return []string{}, err
			}
			recipeResources = append(recipeResources, kubernetesResourceID)
		case TerraformAzureProvider:
			if resource.AttributeValues != nil {
				if id, ok := resource.AttributeValues["id"].(string); ok {
					_, err := resources.ParseResource(id)
					if err != nil {
						// The Azure resources Ids that doesnt not follow relative ID format are mostly Non ARM resources and not added to the recipe output.
						logger.Info("Resource ID does not represent ARM resource and is not added to recipe output", "ResourceID", id)
					} else {
						recipeResources = append(recipeResources, id)
					}
				}
			}
		case TerraformAWSProvider:
			if resource.AttributeValues != nil {
				if arn, ok := resource.AttributeValues["arn"].(string); ok {
					awsResourceID, err := terraformAWSResourceID(configuration.Providers.AWS.Scope, resource, arn)
					if err != nil {
						return []string{}, err
					}
					recipeResources = append(recipeResources, awsResourceID)
					output.SetProviderResourceID(awsResourceID, arnproperties.ProviderResourceID(arn))
				}
			}
		default:
			continue
		}
	}

	for _, childModule := range module.ChildModules {
		modResources, err := d.getDeployedOutputResources(ctx, childModule, configuration, output)
		if err != nil {
			return []string{}, err
		}
		recipeResources = append(recipeResources, modResources...)
	}

	return recipeResources, nil
}

// collectFlatOutputs collects all Terraform state outputs into flat value and secret maps.
// Sensitive outputs go into secrets, non-sensitive into values.
func collectFlatOutputs(outputs map[string]*tfjson.StateOutput) (map[string]any, map[string]any) {
	values := make(map[string]any)
	secrets := make(map[string]any)

	for name, output := range outputs {
		if output == nil {
			continue
		}
		if output.Sensitive {
			secrets[name] = output.Value
		} else {
			values[name] = output.Value
		}
	}

	return values, secrets
}

func terraformAWSResourceID(scope string, resource *tfjson.StateResource, arn string) (string, error) {
	arnSegments := strings.Split(arn, ":")
	if len(arnSegments) < 6 {
		return "", fmt.Errorf("\"%s\" is not a valid ARN", arn)
	}

	// Terraform state does not guarantee that the ARN contains an account. S3
	// bucket ARNs, for example, are globally unique and leave the account and
	// region segments empty. Use the configured AWS provider scope as the source
	// of truth for the account that owns this Terraform deployment.
	scopeID, err := resources.ParseScope(scope)
	if err != nil {
		return "", fmt.Errorf("invalid AWS provider scope %q is configured on the Environment: %w", scope, err)
	}

	account := scopeID.FindScope(awsresources.ScopeAccounts)
	if account == "" {
		return "", fmt.Errorf("invalid AWS provider scope %q is configured on the Environment, account is required in the scope", scope)
	}

	partition := arnSegments[1]
	region := arnSegments[3]
	if region == "" {
		// Radius AWS-plane resource IDs always include a region segment. AWS
		// resources with no ARN region, such as S3 buckets, are represented under
		// the synthetic "global" region.
		region = "global"
	}

	// Keep Terraform-discovered resources in a Terraform-specific namespace
	// instead of trying to infer a CloudControl type from the ARN. AWS ARN
	// formats are service-specific and often omit the type token needed to build
	// an AWS.<Service>/<Type> ID.
	resourceName := terraformAWSResourceName(resource, arnSegments)
	if resource.Type == "" {
		return "", fmt.Errorf("terraform AWS resource type is empty for ARN %q", arn)
	}
	if resourceName == "" {
		return "", fmt.Errorf("terraform AWS resource name is empty for ARN %q and Terraform resource type %q", arn, resource.Type)
	}

	ucpID := fmt.Sprintf(
		"/planes/aws/%s/accounts/%s/regions/%s/providers/Terraform.AWS/%s/%s",
		partition,
		account,
		region,
		resource.Type,
		url.PathEscape(resourceName),
	)

	if _, err := resources.ParseResource(ucpID); err != nil {
		return "", err
	}

	return ucpID, nil
}

func terraformAWSResourceName(resource *tfjson.StateResource, arnSegments []string) string {
	if id, ok := resource.AttributeValues["id"].(string); ok && id != "" {
		return id
	}

	resourcePath := strings.Join(arnSegments[5:], ":")
	resourcePath = strings.TrimRight(resourcePath, "/")
	if resourcePath != "" {
		parts := strings.Split(resourcePath, "/")
		return parts[len(parts)-1]
	}

	return ""
}

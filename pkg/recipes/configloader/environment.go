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

package configloader

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"
	recipes_util "github.com/radius-project/radius/pkg/recipes/util"
	"github.com/radius-project/radius/pkg/rp/kube"
	"github.com/radius-project/radius/pkg/rp/util"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/resources/radius"
)

var (
	ErrUnsupportedComputeKind = errors.New("unsupported compute kind in environment resource")
	ErrBadEnvID               = errors.New("could not parse environment ID")
)

//go:generate go tool mockgen -typed -destination=./mock_config_loader.go -package=configloader -self_package github.com/radius-project/radius/pkg/recipes/configloader github.com/radius-project/radius/pkg/recipes/configloader ConfigurationLoader

var _ ConfigurationLoader = (*environmentLoader)(nil)

// NewEnvironmentLoader creates a new environmentLoader instance with the given ARM Client Options.
func NewEnvironmentLoader(armOptions *arm.ClientOptions) ConfigurationLoader {
	return &environmentLoader{ArmClientOptions: armOptions}
}

// EnvironmentLoader struct is initialized with arm clients and provides functionality to get environment configuration and recipe information.
type environmentLoader struct {
	// ArmClientOptions represents the client options for ARM clients.
	ArmClientOptions *arm.ClientOptions
}

// LoadConfiguration fetches an environment and an application (if provided) and returns a configuration based on them. It returns
// an error if either the environment or the application (if provided) cannot be fetched.
func (e *environmentLoader) LoadConfiguration(ctx context.Context, recipe recipes.ResourceMetadata) (*recipes.Configuration, error) {
	envID, err := resources.Parse(recipe.EnvironmentID)
	if err != nil {
		return nil, ErrBadEnvID
	}

	var environment *v20231001preview.EnvironmentResource
	if strings.EqualFold(envID.ProviderNamespace(), radius.NamespaceApplicationsCore) {
		environment, err = util.FetchEnvironment(ctx, recipe.EnvironmentID, e.ArmClientOptions)
		if err != nil {
			return nil, err
		}

		var application *v20231001preview.ApplicationResource
		if recipe.ApplicationID != "" {
			application, err = util.FetchApplication(ctx, recipe.ApplicationID, e.ArmClientOptions)
			if err != nil {
				return nil, err
			}
		}

		return getConfiguration(environment, application)
	} else {
		envV20250801, err := util.FetchEnvironmentV20250801(ctx, recipe.EnvironmentID, e.ArmClientOptions)
		if err != nil {
			return nil, err
		}

		return getConfigurationV20250801(ctx, envV20250801, e.ArmClientOptions)
	}

}

func getConfiguration(environment *v20231001preview.EnvironmentResource, application *v20231001preview.ApplicationResource) (*recipes.Configuration, error) {
	config := recipes.Configuration{
		Runtime:      recipes.RuntimeConfiguration{},
		Providers:    datamodel.Providers{},
		RecipeConfig: datamodel.RecipeConfigProperties{},
	}

	switch environment.Properties.Compute.(type) {
	case *v20231001preview.KubernetesCompute:
		config.Runtime.Kubernetes = &recipes.KubernetesRuntime{}
		var err error

		// Environment-scoped namespace must be given all the time.
		config.Runtime.Kubernetes.EnvironmentNamespace, err = kube.FetchNamespaceFromEnvironmentResource(environment)
		if err != nil {
			return nil, err
		}

		if application != nil {
			config.Runtime.Kubernetes.Namespace, err = kube.FetchNamespaceFromApplicationResource(application)
			if err != nil {
				return nil, err
			}
		} else {
			// Use environment-scoped namespace if application is not set.
			config.Runtime.Kubernetes.Namespace = config.Runtime.Kubernetes.EnvironmentNamespace
		}

	default:
		return nil, ErrUnsupportedComputeKind
	}

	// convert versioned Environment resource to internal datamodel.
	env, err := environment.ConvertTo()
	if err != nil {
		return nil, err
	}

	envDatamodel := env.(*datamodel.Environment)
	if environment.Properties.Providers != nil {
		config.Providers = envDatamodel.Properties.Providers
	}

	if environment.Properties.RecipeConfig != nil {
		config.RecipeConfig = envDatamodel.Properties.RecipeConfig
	}

	if environment.Properties.Simulated != nil && *environment.Properties.Simulated {
		config.Simulated = true
	}

	return &config, nil
}

func getConfigurationV20250801(ctx context.Context, environment *v20250801preview.EnvironmentResource, armOptions *arm.ClientOptions) (*recipes.Configuration, error) {
	config := recipes.Configuration{
		Runtime:      recipes.RuntimeConfiguration{},
		Providers:    datamodel.Providers{},
		RecipeConfig: datamodel.RecipeConfigProperties{},
	}

	config.Runtime.Kubernetes = &recipes.KubernetesRuntime{}
	var err error

	env, err := environment.ConvertTo()
	if err != nil {
		return nil, err
	}

	envDatamodel := env.(*datamodel.Environment_v20250801preview)
	if envDatamodel.Properties.Providers != nil {
		if envDatamodel.Properties.Providers.Azure != nil {
			subscriptionID := strings.TrimSpace(envDatamodel.Properties.Providers.Azure.SubscriptionId)
			if subscriptionID == "" {
				return nil, fmt.Errorf("providers.azure.subscriptionId is required when the Azure provider is configured")
			}
			resourceGroupName := strings.TrimSpace(envDatamodel.Properties.Providers.Azure.ResourceGroupName)
			if resourceGroupName == "" {
				return nil, fmt.Errorf("providers.azure.resourceGroupName is required when the Azure provider is configured")
			}
			scope := "/subscriptions/" + subscriptionID + "/resourceGroups/" + resourceGroupName
			config.Providers.Azure = datamodel.ProvidersAzure{
				Scope: scope,
			}
		}
		if envDatamodel.Properties.Providers.AWS != nil {
			config.Providers.AWS = datamodel.ProvidersAWS{
				Scope: "/planes/aws/aws/accounts/" + envDatamodel.Properties.Providers.AWS.AccountID + "/regions/" + envDatamodel.Properties.Providers.AWS.Region,
			}
		}
	}
	// Radius enables keying in of a preexisting namespace for kubernetes resources using
	// properties.providers.kubernetes.namespace. However, it does not mandate configuring a
	// Kubernetes provider since the recipe can have the namespace details and deploy resources successfully.
	// We should converge EnvironmentNamespace and Namespace once we remove Applications.Core support, since
	// We no longer have Application Namespaces.
	config.Runtime.Kubernetes.EnvironmentNamespace = kube.FetchNamespaceFromEnvironmentResourceV20250801(environment)
	config.Runtime.Kubernetes.Namespace = config.Runtime.Kubernetes.EnvironmentNamespace

	if envDatamodel.Properties.Simulated {
		config.Simulated = true
	}

	// Resolve TerraformSettings resource if referenced.
	if envDatamodel.Properties.TerraformSettings != "" {
		tfConfig, err := util.FetchTerraformSettings(ctx, envDatamodel.Properties.TerraformSettings, armOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch terraformSettings %q: %w", envDatamodel.Properties.TerraformSettings, err)
		}

		tfDM, err := tfConfig.ConvertTo()
		if err != nil {
			return nil, fmt.Errorf("failed to convert terraformSettings: %w", err)
		}

		tfProps := tfDM.(*datamodel.TerraformSettings).Properties
		config.TerraformBackend = tfProps.Backend

		// Pass terraformrc.credentials through to the shared driver. The driver
		// renders these as native `credentials "host" {}` blocks in the generated
		// .terraformrc and resolves the `token` value from the referenced secret
		// store at execution time. We deliberately do NOT bridge into the legacy
		// `Authentication.Git.PAT` map here: that path is for git-based module
		// source authentication (key=`pat`), a different mechanism than HTTP
		// registry credentials (key=`token`).
		if len(tfProps.Terraformrc.Credentials) > 0 {
			config.RecipeConfig.Terraform.Credentials = make(map[string]datamodel.TerraformCredentialConfig, len(tfProps.Terraformrc.Credentials))
			maps.Copy(config.RecipeConfig.Terraform.Credentials, tfProps.Terraformrc.Credentials)
		}

		// Map env vars into the legacy shape.
		if len(tfProps.Env) > 0 {
			config.RecipeConfig.Env = datamodel.EnvironmentVariables{
				AdditionalProperties: tfProps.Env,
			}
		}

		// Map provider_installation through to the shared driver. The driver writes a
		// .terraformrc and points Terraform at it via TF_CLI_CONFIG_FILE when this is set.
		if tfProps.Terraformrc.ProviderInstallation != nil {
			config.RecipeConfig.Terraform.ProviderInstallation = tfProps.Terraformrc.ProviderInstallation
		}
	}

	// Resolve BicepSettings resource if referenced.
	if envDatamodel.Properties.BicepSettings != "" {
		bcConfig, err := util.FetchBicepSettings(ctx, envDatamodel.Properties.BicepSettings, armOptions)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch bicepSettings %q: %w", envDatamodel.Properties.BicepSettings, err)
		}

		bcDM, err := bcConfig.ConvertTo()
		if err != nil {
			return nil, fmt.Errorf("failed to convert bicepSettings: %w", err)
		}

		bcProps := bcDM.(*datamodel.BicepSettings).Properties

		// Map the new host-keyed map into the legacy BicepConfigProperties shape.
		// The Bicep driver looks up credentials by the host parsed from the recipe
		// template path, so the map key (registry hostname) is what matters. The
		// authenticationMethod is threaded through so the driver selects the auth
		// client from the bicepSettings configuration rather than the referenced
		// secret's kind; this lets a Radius.Security/secrets carry only credential
		// data (e.g. username/password) without a matching kind. Only BasicAuth is
		// wired today; AzureWI and AwsIrsa are accepted by the schema but their
		// (non-secret) inputs are not yet propagated.
		if len(bcProps.RegistryAuthentications) > 0 {
			authMap := make(map[string]datamodel.RegistrySecretConfig, len(bcProps.RegistryAuthentications))
			for host, auth := range bcProps.RegistryAuthentications {
				if auth.BasicAuthSecretId == "" {
					continue
				}
				// authenticationMethod is optional; basicAuthSecretId implies BasicAuth.
				method := auth.AuthenticationMethod
				if method == "" {
					method = "BasicAuth"
				}
				authMap[host] = datamodel.RegistrySecretConfig{
					Secret:               auth.BasicAuthSecretId,
					AuthenticationMethod: method,
				}
			}
			if len(authMap) > 0 {
				config.RecipeConfig.Bicep = datamodel.BicepConfigProperties{
					Authentication: authMap,
				}
			}
		}
	}

	return &config, nil
}

// LoadRecipe fetches the recipe information from the environment. It returns an error if the environment cannot be fetched.
func (e *environmentLoader) LoadRecipe(ctx context.Context, recipe *recipes.ResourceMetadata) (*recipes.EnvironmentDefinition, error) {
	envID, err := resources.Parse(recipe.EnvironmentID)
	if err != nil {
		return nil, ErrBadEnvID
	}
	var envDefinition *recipes.EnvironmentDefinition
	if strings.EqualFold(envID.ProviderNamespace(), radius.NamespaceApplicationsCore) {
		environment, err := util.FetchEnvironment(ctx, recipe.EnvironmentID, e.ArmClientOptions)
		if err != nil {
			return nil, err
		}
		envDefinition, err = getRecipeDefinition(environment, recipe)
		if err != nil {
			return nil, err
		}

	} else {
		environment, err := util.FetchEnvironmentV20250801(ctx, recipe.EnvironmentID, e.ArmClientOptions)
		if err != nil {
			return nil, err
		}
		envDefinition, err = getRecipeDefinitionFromEnvironmentV20250801(ctx, environment, recipe, e.ArmClientOptions)
		if err != nil {
			return nil, err
		}

	}
	return envDefinition, err
}

func getRecipeDefinition(environment *v20231001preview.EnvironmentResource, recipe *recipes.ResourceMetadata) (*recipes.EnvironmentDefinition, error) {
	if environment.Properties.Recipes == nil {
		err := fmt.Errorf("could not find recipe %q in environment %q", recipe.Name, recipe.EnvironmentID)
		return nil, recipes.NewRecipeError(recipes.RecipeNotFoundFailure, err.Error(), recipes_util.RecipeSetupError, recipes.GetErrorDetails(err))
	}

	resource, err := resources.ParseResource(recipe.ResourceID)
	if err != nil {
		err := fmt.Errorf("failed to parse resourceID: %q %w", recipe.ResourceID, err)
		return nil, recipes.NewRecipeError(recipes.RecipeValidationFailed, err.Error(), recipes_util.RecipeSetupError, recipes.GetErrorDetails(err))
	}
	recipeName := recipe.Name
	found, ok := environment.Properties.Recipes[resource.Type()][recipeName]
	if !ok {
		err := fmt.Errorf("could not find recipe %q in environment %q", recipe.Name, recipe.EnvironmentID)
		return nil, recipes.NewRecipeError(recipes.RecipeNotFoundFailure, err.Error(), recipes_util.RecipeSetupError, recipes.GetErrorDetails(err))
	}

	definition := &recipes.EnvironmentDefinition{
		Name:         recipeName,
		Driver:       *found.GetRecipeProperties().TemplateKind,
		ResourceType: resource.Type(),
		Parameters:   found.GetRecipeProperties().Parameters,
		TemplatePath: *found.GetRecipeProperties().TemplatePath,
	}
	switch c := found.(type) {
	case *v20231001preview.TerraformRecipeProperties:
		definition.TemplateVersion = *c.TemplateVersion
	case *v20231001preview.BicepRecipeProperties:
		if c.PlainHTTP != nil {
			definition.PlainHTTP = *c.PlainHTTP
		}
	}

	return definition, nil
}

func getRecipeDefinitionFromEnvironmentV20250801(ctx context.Context, environment *v20250801preview.EnvironmentResource, recipe *recipes.ResourceMetadata, armOptions *arm.ClientOptions) (*recipes.EnvironmentDefinition, error) {
	resource, err := resources.ParseResource(recipe.ResourceID)
	if err != nil {
		err := fmt.Errorf("failed to parse resourceID: %q %w", recipe.ResourceID, err)
		return nil, recipes.NewRecipeError(recipes.RecipeValidationFailed, err.Error(), recipes_util.RecipeSetupError, recipes.GetErrorDetails(err))
	}

	// First try to find recipe in environment's recipe packs
	env, err := environment.ConvertTo()
	if err != nil {
		return nil, err
	}
	envDatamodel := env.(*datamodel.Environment_v20250801preview)

	if envDatamodel.Properties.RecipePacks != nil {
		recipeDefinition, err := fetchRecipeDefinition(ctx, envDatamodel.Properties.RecipePacks, armOptions, resource.Type())
		if err != nil {
			return nil, err
		}

		// Reconcile parameters from recipe pack and environment-level recipe parameters
		parameters := reconcileRecipeParameters(recipeDefinition.Parameters, envDatamodel.Properties.RecipeParameters, resource.Type())

		// Recipe packs don't carry a separate version field, so for Terraform recipes the module
		// version is encoded in the recipe location using the "<source>:<version>" convention
		// (e.g. "terraform-aws-modules/rds/aws:6.1.0"), mirroring how Bicep/OCI recipes embed the
		// version in the image tag (see https://github.com/radius-project/radius/issues/12086).
		// Registry modules require the version as a separate Terraform "version" argument, so we
		// split it out here.
		templatePath := recipeDefinition.Source
		templateVersion := ""
		if strings.EqualFold(recipeDefinition.Kind, recipes.TemplateKindTerraform) {
			templatePath, templateVersion = parseTerraformModuleSource(recipeDefinition.Source)
		}

		// TODO: For now, we can set "Name" to default as recipe packs don't have named recipes.
		// We will remove this field from EnvironmentDefinition once we deprecate Applications.Core.
		definition := &recipes.EnvironmentDefinition{
			Name:                  "default",
			Driver:                recipeDefinition.Kind,
			ResourceType:          resource.Type(),
			Parameters:            parameters,
			TemplatePath:          templatePath,
			TemplateVersion:       templateVersion,
			PlainHTTP:             recipeDefinition.PlainHTTP,
			Outputs:               recipeDefinition.Outputs,
			SecretOutputs:         recipeDefinition.SecretOutputs,
			DelegatesTo:           recipeDefinition.DelegatesTo,
			AcceptsDelegationFrom: recipeDefinition.AcceptsDelegationFrom,
			DelegateWhen:          recipeDefinition.DelegateWhen,
		}
		return definition, nil
	}

	return nil, fmt.Errorf("could not find any recipe pack for %q in environment %q", resource.Type(), recipe.EnvironmentID)
}

// parseTerraformModuleSource splits a Terraform module reference of the form "<source>:<version>"
// into its source and version components, implementing the Radius convention for pinning Terraform
// registry modules (https://github.com/radius-project/radius/issues/12086). This mirrors the way
// Bicep/OCI recipes embed the version in the image tag (e.g. "ghcr.io/org/recipe:1.0.0"). Terraform
// registry addresses (e.g. "terraform-aws-modules/rds/aws") are not URLs and require the version to be
// supplied as a separate "version" argument rather than embedded in the source, so RecipePacks encode
// it as a ":<version>" suffix. For example "terraform-aws-modules/rds/aws:6.1.0" yields source
// "terraform-aws-modules/rds/aws" and version "6.1.0".
//
// The ":<version>" suffix is only recognized for registry-style addresses: the source must contain at
// least one "/", must not contain a "://" scheme (so HTTP, Git, and OCI URLs are left untouched), and
// the ":" must appear in the final path segment (after the last "/"), so a registry "host:port" such as
// "my.registry.com:8443/ns/name/aws" is not mistaken for a version. References without a recognized
// suffix are returned unchanged with an empty version.
func parseTerraformModuleSource(location string) (source string, version string) {
	if strings.Contains(location, "://") {
		return location, ""
	}

	// Registry-style addresses always contain at least one "/" (namespace/name/provider). Without a
	// slash there is nothing resembling a registry address, so leave shorthand forms such as the
	// SCP-style "git@host:repo" untouched rather than mistaking the colon for a version suffix.
	if !strings.Contains(location, "/") {
		return location, ""
	}

	// Only a colon in the final path segment denotes a version; a colon before the last "/" belongs to
	// a registry "host:port" (e.g. "my.registry.com:8443/...") or an SCP-style "git@host:org/repo" address.
	lastSlash := strings.LastIndex(location, "/")
	rel := strings.IndexByte(location[lastSlash+1:], ':')
	if rel < 0 {
		return location, ""
	}
	colon := lastSlash + 1 + rel

	candidateSource := location[:colon]
	candidateVersion := location[colon+1:]
	if candidateSource == "" || candidateVersion == "" {
		return location, ""
	}

	return candidateSource, candidateVersion
}

// fetchRecipeDefinition fetches recipe pack resources from the given recipe pack IDs and returns
// the recipe definition from the first recipe pack that has a recipe defined for the specified resource type.
// There cannot be more than one recipe pack with a recipe definition for the same resource type as part of an environment.
func fetchRecipeDefinition(ctx context.Context, recipePackIDs []string, armOptions *arm.ClientOptions, resourceType string) (*recipes.RecipeDefinition, error) {
	if recipePackIDs == nil {
		return nil, fmt.Errorf("no recipe packs configured")
	}

	if resourceType == "" {
		return nil, fmt.Errorf("resource type cannot be empty")
	}

	for _, recipePackID := range recipePackIDs {
		recipePackResource, err := FetchRecipePack(ctx, recipePackID, armOptions)
		if err != nil {
			return nil, err
		}

		// Convert recipes map
		for recipePackResourceType, definition := range recipePackResource.Properties.Recipes {
			if strings.EqualFold(recipePackResourceType, resourceType) {
				if definition == nil {
					return nil, fmt.Errorf("recipe for resource type %q in recipe pack %q is missing its definition", resourceType, recipePackID)
				}
				if definition.Kind == nil {
					return nil, fmt.Errorf("recipe for resource type %q in recipe pack %q is missing the required \"kind\" field", resourceType, recipePackID)
				}
				if definition.Source == nil && *definition.Kind != v20250801preview.RecipeKindDelegated {
					return nil, fmt.Errorf("recipe for resource type %q in recipe pack %q is missing the required \"source\" field", resourceType, recipePackID)
				}

				model, err := recipePackResource.ConvertTo()
				if err != nil {
					return nil, err
				}
				registrations := model.(*datamodel.RecipePack).Properties.Recipes
				if err := recipes.ValidateRecipePack(registrations); err != nil {
					return nil, err
				}
				recipeDefinition := registrations[recipePackResourceType]
				var plainHTTP bool
				if definition.PlainHTTP != nil {
					plainHTTP = *definition.PlainHTTP
				}
				outputs, secretOutputs := v20250801preview.SplitRecipeOutputs(definition.Outputs)
				return &recipes.RecipeDefinition{
					Kind:                  string(*definition.Kind),
					Source:                recipeDefinition.Source,
					Parameters:            definition.Parameters,
					PlainHTTP:             plainHTTP,
					Outputs:               outputs,
					SecretOutputs:         secretOutputs,
					DelegatesTo:           recipeDefinition.DelegatesTo,
					AcceptsDelegationFrom: recipeDefinition.AcceptsDelegationFrom,
					DelegateWhen:          recipeDefinition.DelegateWhen,
				}, nil
			}
		}
	}

	return nil, fmt.Errorf("no recipe pack found with recipe for resource type %q", resourceType)
}

// reconcileRecipeParameters merges recipe pack parameters with environment-level recipe parameters.
// Environment-level parameters override recipe pack parameters when the same key exists.
func reconcileRecipeParameters(recipePackParams map[string]any, envRecipeParams map[string]map[string]any, resourceType string) map[string]any {
	parameters := make(map[string]any)

	// Start with recipe pack parameters
	maps.Copy(parameters, recipePackParams)

	// Override with environment-level recipe parameters for this resource type
	if envRecipeParams != nil {
		if params, ok := envRecipeParams[resourceType]; ok {
			maps.Copy(parameters, params)
		}
	}

	return parameters
}

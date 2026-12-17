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

package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/components/metrics"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	recipedriver "github.com/radius-project/radius/pkg/recipes/driver"
	"github.com/radius-project/radius/pkg/recipes/util"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// NewEngine creates a new Engine to deploy recipe.
func NewEngine(options Options) *engine {
	return &engine{options: options}
}

var _ Engine = (*engine)(nil)

// Options represents the configuration loader and type of driver used to deploy recipe.
type Options struct {
	ConfigurationLoader configloader.ConfigurationLoader
	SecretsLoader       configloader.SecretsLoader
	Drivers             map[string]recipedriver.Driver
}

type engine struct {
	options Options
}

// Execute loads the recipe definition from the environment, finds the driver associated with the recipe, loads the
// configuration associated with the recipe, and then executes the recipe using the driver. It returns a RecipeOutput and
// an error if one occurs.
func (e *engine) Execute(ctx context.Context, opts ExecuteOptions) (*recipes.RecipeOutput, error) {
	executionStart := time.Now()
	result := metrics.SuccessfulOperationState

	recipeOutput, definition, err := e.executeCore(ctx, opts)
	if err != nil {
		result = metrics.FailedOperationState
		if errorDetails := recipes.GetErrorDetails(err); errorDetails != nil {
			result = errorDetails.Code
		}
	}

	metrics.DefaultRecipeEngineMetrics.RecordRecipeOperationDuration(ctx, executionStart,
		metrics.NewRecipeAttributes(metrics.RecipeEngineOperationExecute, opts.Recipe.Name,
			definition, result))

	return recipeOutput, err
}

// executeCore function is the core logic of the Execute function.
// Any changes to the core logic of the Execute function should be made here.
func (e *engine) executeCore(ctx context.Context, opts ExecuteOptions) (*recipes.RecipeOutput, *recipes.EnvironmentDefinition, error) {
	recipe := opts.Recipe
	logger := ucplog.FromContextOrDiscard(ctx)

	configuration, err := e.options.ConfigurationLoader.LoadConfiguration(ctx, recipe)
	if err != nil {
		return nil, nil, recipes.NewRecipeError(recipes.RecipeConfigurationFailure, err.Error(), util.RecipeSetupError, recipes.GetErrorDetails(err))
	}

	// No need to try executing the recipe if it's a simulated environment.
	if configuration.Simulated {
		logger.Info("simulated environment enabled, skipping deployment")
		return nil, nil, nil
	}

	definition, driver, err := e.getDriver(ctx, recipe)
	if err != nil {
		return nil, nil, err
	}
	if condition := definition.DelegateWhen; condition != nil && recipe.Properties[condition.Property] == condition.Equals {
		return nil, definition, recipes.NewRecipeError(recipes.RecipeValidationFailed, "a matching delegate must be provisioned through its target recipe", util.RecipeSetupError, nil)
	}
	if definition.DelegateWhen != nil || len(definition.AcceptsDelegationFrom) > 0 {
		for name := range recipe.Parameters {
			for operator := range definition.Parameters {
				if strings.EqualFold(name, operator) {
					return nil, definition, recipes.NewRecipeError(recipes.RecipeValidationFailed, "a delegation participant cannot override a registered recipe parameter", util.RecipeSetupError, nil)
				}
			}
		}
	}
	if len(definition.AcceptsDelegationFrom) > 0 && recipe.IncomingReferences == nil {
		err := fmt.Errorf("a recipe accepting delegation requires the complete related desired inputs before provisioning")
		return nil, definition, recipes.NewRecipeError(recipes.RecipeValidationFailed, err.Error(), util.RecipeSetupError, recipes.GetErrorDetails(err))
	}
	if recipe.IncomingReferences != nil {
		if err := recipes.ValidateIncomingReferences(recipe.IncomingReferences); err != nil {
			return nil, definition, recipes.NewRecipeError(recipes.RecipeValidationFailed, err.Error(), util.RecipeSetupError, recipes.GetErrorDetails(err))
		}
		for _, reference := range recipe.IncomingReferences {
			if !slices.ContainsFunc(definition.AcceptsDelegationFrom, func(accepted string) bool {
				return strings.EqualFold(accepted, reference.Type)
			}) {
				err := fmt.Errorf("the target recipe does not accept delegation from resource type %q", reference.Type)
				return nil, definition, recipes.NewRecipeError(recipes.RecipeValidationFailed, err.Error(), util.RecipeSetupError, recipes.GetErrorDetails(err))
			}
		}
	}

	secrets, err := e.getRecipeConfigSecrets(ctx, driver, configuration, definition)
	if err != nil {
		return nil, nil, err
	}

	res, err := driver.Execute(ctx, recipedriver.ExecuteOptions{
		Configuration:      *configuration,
		Recipe:             recipe,
		Definition:         *definition,
		Secrets:            secrets,
		PrevState:          opts.PreviousState,
		PendingDeployments: opts.PendingDeployments,
	})
	if err != nil {
		return res, definition, err
	}
	if recipe.IncomingReferences != nil || (res != nil && len(res.DelegatedOutputs) > 0) {
		if res == nil {
			err = fmt.Errorf("the target recipe did not return a result")
		} else {
			err = res.ValidateDelegatedOutputs(recipe.IncomingReferences)
		}
		if err != nil {
			return res, definition, recipes.NewRecipeError(recipes.RecipeValidationFailed, err.Error(), util.ExecutionError, recipes.GetErrorDetails(err))
		}
	}

	return res, definition, nil
}

// Delete calls the Delete method of the driver specified in the recipe definition to delete the output resources.
func (e *engine) Delete(ctx context.Context, opts DeleteOptions) error {
	deletionStart := time.Now()
	result := metrics.SuccessfulOperationState

	definition, err := e.deleteCore(ctx, opts)
	if err != nil {
		result = metrics.FailedOperationState
		if errorDetails := recipes.GetErrorDetails(err); errorDetails != nil {
			result = errorDetails.Code
		}
	}

	metrics.DefaultRecipeEngineMetrics.RecordRecipeOperationDuration(ctx, deletionStart,
		metrics.NewRecipeAttributes(metrics.RecipeEngineOperationDelete, opts.Recipe.Name,
			definition, result))

	return err
}

// deleteCore function is the core logic of the Delete function.
// Any changes to the core logic of the Delete function should be made here.
func (e *engine) deleteCore(ctx context.Context, opts DeleteOptions) (*recipes.EnvironmentDefinition, error) {
	recipe := opts.Recipe
	pendingDeployments := opts.PendingDeployments
	logger := ucplog.FromContextOrDiscard(ctx)
	configuration, err := e.options.ConfigurationLoader.LoadConfiguration(ctx, recipe)
	if err != nil {
		return nil, err
	}

	if configuration.Simulated {
		if len(pendingDeployments) > 0 && !opts.Force {
			return nil, recipes.NewRecipeError(recipes.RecipeCleanupInventoryUnavailable, "cannot clean up pending recipe deployments in a simulated environment. "+recipes.ForceDeleteHint, "", nil)
		}
		logger.Info("simulated environment enabled, skipping deleting resources")
		return nil, nil
	}

	definition, driver, err := e.getDriver(ctx, recipe)
	if err != nil {
		return nil, err
	}

	if len(pendingDeployments) > 0 && definition.Driver != recipes.TemplateKindBicep {
		if !opts.Force {
			return definition, recipes.NewRecipeError(recipes.RecipeCleanupInventoryUnavailable, "pending Bicep deployment cleanup requires a Bicep recipe driver. "+recipes.ForceDeleteHint, "", nil)
		}
		// Only the Bicep driver can read deployment inventory. The caller reports these deployments as skipped.
		logger.Info("Skipping pending Bicep deployments for a forced delete with a non-Bicep recipe driver", "pendingDeployments", pendingDeployments)
		pendingDeployments = nil
	}

	secrets, err := e.getRecipeConfigSecrets(ctx, driver, configuration, definition)
	if err != nil {
		return nil, err
	}
	err = driver.Delete(ctx, recipedriver.DeleteOptions{
		Configuration:      *configuration,
		Recipe:             recipe,
		Definition:         *definition,
		Secrets:            secrets,
		OutputResources:    opts.OutputResources,
		PendingDeployments: pendingDeployments,
		PersistCleanup:     opts.PersistCleanup,
		Force:              opts.Force,
	})
	if err != nil {
		return definition, err
	}

	return definition, nil
}

// Gets the Recipe metadata and parameters from Recipe's template path.
func (e *engine) GetRecipeMetadata(ctx context.Context, opts GetRecipeMetadataOptions) (map[string]any, error) {
	recipeData, err := e.getRecipeMetadataCore(ctx, opts)
	if err != nil {
		return nil, err
	}

	return recipeData, nil
}

// getRecipeMetadataCore function is the core logic of the GetRecipeMetadata function.
// Any changes to the core logic of the GetRecipeMetadata function should be made here.
func (e *engine) getRecipeMetadataCore(ctx context.Context, opts GetRecipeMetadataOptions) (map[string]any, error) {
	// Load environment configuration to get the recipe config information which contains the secrets.
	// Secrets are needed to download terraform recipes from private module sources, currently for private git repositories.
	configuration, err := e.options.ConfigurationLoader.LoadConfiguration(ctx, opts.Recipe)
	if err != nil {
		return nil, err
	}

	// Determine Recipe driver type
	driver, ok := e.options.Drivers[opts.RecipeDefinition.Driver]
	if !ok {
		return nil, fmt.Errorf("could not find driver %s", opts.RecipeDefinition.Driver)
	}

	secrets, err := e.getRecipeConfigSecrets(ctx, driver, configuration, &opts.RecipeDefinition)
	if err != nil {
		return nil, err
	}

	return driver.GetRecipeMetadata(ctx, recipedriver.BaseOptions{
		Recipe:        recipes.ResourceMetadata{},
		Definition:    opts.RecipeDefinition,
		Secrets:       secrets,
		Configuration: *configuration,
	})
}

func (e *engine) getDriver(ctx context.Context, recipeMetadata recipes.ResourceMetadata) (*recipes.EnvironmentDefinition, recipedriver.Driver, error) {
	// Load Recipe Definition from the environment.
	definition, err := e.options.ConfigurationLoader.LoadRecipe(ctx, &recipeMetadata)
	if err != nil {
		return nil, nil, err
	}
	if definition.Driver == "delegated" {
		err := fmt.Errorf("a delegating resource must be provisioned through its target recipe")
		return definition, nil, recipes.NewRecipeError(recipes.RecipeValidationFailed, err.Error(), util.RecipeSetupError, recipes.GetErrorDetails(err))
	}

	// Determine Recipe driver type
	driver, ok := e.options.Drivers[definition.Driver]
	if !ok {
		err := fmt.Errorf("could not find driver `%s`", definition.Driver)
		return nil, nil, recipes.NewRecipeError(recipes.RecipeDriverNotFoundFailure, err.Error(), util.RecipeSetupError, recipes.GetErrorDetails(err))
	}
	return definition, driver, nil
}

func (e *engine) getRecipeConfigSecrets(ctx context.Context, driver recipedriver.Driver, configuration *recipes.Configuration, definition *recipes.EnvironmentDefinition) (secretData map[string]recipes.SecretData, err error) {
	driverWithSecrets, ok := driver.(recipedriver.DriverWithSecrets)
	if !ok {
		return nil, nil
	}

	secretStoreIDResourceKeys, err := driverWithSecrets.FindSecretIDs(ctx, *configuration, *definition)
	if err != nil {
		return nil, err
	}

	// Retrieves the secret values from the secret store IDs and keys provided.
	if secretStoreIDResourceKeys != nil {
		secretData, err = e.options.SecretsLoader.LoadSecrets(ctx, secretStoreIDResourceKeys)
		if err != nil {
			return nil, recipes.NewRecipeError(recipes.LoadSecretsFailed, fmt.Sprintf("failed to fetch secrets for Terraform recipe %s deployment: %s", definition.TemplatePath, err.Error()), util.RecipeSetupError, recipes.GetErrorDetails(err))
		}
	}

	return secretData, nil
}

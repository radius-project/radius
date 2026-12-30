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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/crypto/encryption"
	"github.com/radius-project/radius/pkg/portableresources/datamodel"
	"github.com/radius-project/radius/pkg/portableresources/processors"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	"github.com/radius-project/radius/pkg/recipes/engine"
	"github.com/radius-project/radius/pkg/recipes/util"
	"github.com/radius-project/radius/pkg/resourceutil"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	schemautil "github.com/radius-project/radius/pkg/schema"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const securitySecretsResourceType = "Radius.Security/secrets"

// ErrSensitiveValuesRemoved is the failure of an operation that was interrupted after it removed the resource's
// sensitive values. Running the recipe again without them could clear a password that is in use.
var ErrSensitiveValuesRemoved = &v1.ErrClientRP{
	Code: v1.CodeInternal,
	Message: "The deployment was interrupted, for example by a Radius restart. Radius had already removed the resource's " +
		"sensitive values, such as passwords, so it can't finish the deployment. Deploy again to send them.",
}

// CreateOrUpdateResource is the async operation controller to create or update portable resources.
type CreateOrUpdateResource[P interface {
	*T
	rpv1.RadiusResourceModel
}, T any] struct {
	ctrl.BaseController
	processor           processors.ResourceProcessor[P, T]
	engine              engine.Engine
	configurationLoader configloader.ConfigurationLoader
}

// NewCreateOrUpdateResource creates a new controller for creating or updating a resource with the given processor, engine,
// client, configurationLoader and options. The processor function will be called to process updates to the resource.
func NewCreateOrUpdateResource[P interface {
	*T
	rpv1.RadiusResourceModel
}, T any](opts ctrl.Options, processor processors.ResourceProcessor[P, T], eng engine.Engine, configurationLoader configloader.ConfigurationLoader) (ctrl.Controller, error) {
	return &CreateOrUpdateResource[P, T]{
		ctrl.NewBaseAsyncController(opts),
		processor,
		eng,
		configurationLoader,
	}, nil
}

// Run retrieves an existing resource, executes a recipe if needed, loads runtime configuration,
// processes the resource, cleans up any obsolete output resources, and saves the updated resource.
func (c *CreateOrUpdateResource[P, T]) Run(ctx context.Context, req *ctrl.Request) (ctrl.Result, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	store, err := c.Store(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	storedResource, err := store.Get(ctx, req.ResourceID)
	if errors.Is(&database.ErrNotFound{ID: req.ResourceID}, err) {
		return ctrl.Result{}, err
	} else if err != nil {
		return ctrl.Result{}, err
	}

	resource := P(new(T))
	if err = storedResource.As(resource); err != nil {
		return ctrl.Result{}, err
	}

	// The recorded state is checked without the schema, which may no longer mark the removed values as sensitive.
	base := resource.GetBaseResource()
	if base.SensitiveFieldsState == v1.SensitiveFieldsStateRedacted {
		return sensitiveValuesRemovedResult(), nil
	}

	currentETag := storedResource.ETag
	var recipeProperties map[string]any
	redactionCompleted := false

	// Attempt to decrypt and redact sensitive fields before recipe execution.
	apiVersion := getResourceAPIVersion(resource)
	if apiVersion != "" {
		resourceType := resource.GetBaseResource().Type
		schema, schemaErr := schemautil.GetSchema(ctx, c.UcpClient(), req.ResourceID, resourceType, apiVersion)
		if schemaErr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to fetch schema for sensitive field detection: %w", schemaErr)
		} else if schema != nil {
			sensitiveFieldPaths := schemautil.ExtractSensitiveFieldPaths(schema, "")
			if len(sensitiveFieldPaths) > 0 {
				logger.Info("Sensitive fields detected for resource", "resourceID", req.ResourceID, "paths", sensitiveFieldPaths)

				properties, err := resourceutil.GetPropertiesFromResource(resource)
				if err != nil {
					return ctrl.Result{}, err
				}

				if SensitiveValuesRemoved(base.SensitiveFieldsState, properties, sensitiveFieldPaths) {
					return sensitiveValuesRemovedResult(), nil
				}

				recipeProperties, err = deepCopyProperties(properties)
				if err != nil {
					return ctrl.Result{}, err
				}

				if c.KubeClient() == nil {
					err = fmt.Errorf("kubernetes client not configured for sensitive data decryption")
					logger.Error(err, "Failed to initialize encryption key provider", "resourceID", req.ResourceID)
					return ctrl.NewFailedResult(v1.ErrorDetails{Message: err.Error()}), err
				}

				keyProvider := encryption.NewKubernetesKeyProvider(c.KubeClient(), nil)
				handler, err := encryption.NewSensitiveDataHandlerFromProvider(ctx, keyProvider)
				if err != nil {
					logger.Error(err, "Failed to initialize sensitive data handler", "resourceID", req.ResourceID)
					return ctrl.NewFailedResult(v1.ErrorDetails{Message: err.Error()}), err
				}

				if err = handler.DecryptSensitiveFieldsWithSchema(ctx, recipeProperties, sensitiveFieldPaths, req.ResourceID, schema); err != nil {
					logger.Error(err, "Failed to decrypt sensitive fields", "resourceID", req.ResourceID)
					return ctrl.NewFailedResult(v1.ErrorDetails{Message: err.Error()}), err
				}

				// Derive the redacted copy from the original encrypted properties,
				// NOT from the decrypted recipeProperties. recipeProperties
				// (decrypted) is kept exclusively for in-memory recipe execution.
				redactedProperties, err := deepCopyProperties(properties)
				if err != nil {
					return ctrl.Result{}, err
				}
				schemautil.RedactFields(redactedProperties, sensitiveFieldPaths)

				if err = applyPropertiesToResource(resource, redactedProperties); err != nil {
					logger.Error(err, "Failed to apply redacted properties", "resourceID", req.ResourceID)
					return ctrl.NewFailedResult(v1.ErrorDetails{Message: err.Error()}), err
				}
				// Saved together with the redaction, so a later run of this operation knows it can't run the recipe.
				// When there was nothing to remove, a later run has the same input and can continue.
				if hasNonNilValue(schemautil.GetFieldValues(properties, sensitiveFieldPaths)) {
					base.SensitiveFieldsState = v1.SensitiveFieldsStateRedacted
				}

				update := &database.Object{
					ID:   req.ResourceID,
					Data: resource,
				}
				if err = store.Save(ctx, update, database.WithETag(currentETag)); err != nil {
					logger.Error(err, "Failed to persist redacted resource", "resourceID", req.ResourceID)
					return ctrl.NewFailedResult(v1.ErrorDetails{Message: err.Error()}), err
				}
				currentETag = update.ETag
				redactionCompleted = true
			}
		}
	} else {
		logger.Info("Skipping sensitive field detection due to missing apiVersion", "resourceID", req.ResourceID)
	}

	// Clone existing output resources so we can diff them later.
	previousOutputResources := c.copyOutputResources(resource)
	previousOutputs := slices.Clone(resource.OutputResources())

	// Load configuration
	metadata := recipes.ResourceMetadata{EnvironmentID: resource.ResourceMetadata().EnvironmentID(), ApplicationID: resource.ResourceMetadata().ApplicationID(), ResourceID: resource.GetBaseResource().ID}
	config, err := c.configurationLoader.LoadConfiguration(ctx, metadata)
	if err != nil {
		if redactionCompleted {
			return ctrl.NewFailedResult(v1.ErrorDetails{Message: err.Error()}), err
		}
		return ctrl.Result{}, err
	}

	// Now we're ready to process recipes (if needed).
	recipeDataModel, supportsRecipes := any(resource).(datamodel.RecipeDataModel)
	var recipeOutput *recipes.RecipeOutput
	// cleanupErr is set when the recipe deployed but deleting resources from the previous deployment failed.
	// The new output is still saved, and the operation fails after the save.
	var cleanupErr *recipes.RecipeError
	if supportsRecipes && recipeDataModel.GetRecipe() != nil {
		recipeOutput, err = c.executeRecipeIfNeeded(ctx, store, resource, recipeDataModel, previousOutputResources, config.Simulated, recipeProperties)
		if recipeErr, ok := errors.AsType[*recipes.RecipeError](err); ok && recipeOutput != nil && recipeErr.ErrorDetails.Code == recipes.RecipeGarbageCollectionFailed {
			cleanupErr = recipeErr
		} else if err != nil {
			if recipeOutput != nil {
				if inventoryErr := retainFailedRecipeOutput(resource, recipeOutput); inventoryErr != nil {
					return ctrl.Result{}, fmt.Errorf("failed to retain cleanup inventory after recipe failure (%v): %w", err, inventoryErr)
				}
			}
			return c.handleRecipeError(ctx, store, err, recipeDataModel, req.ResourceID, currentETag, logger, redactionCompleted)
		}
	}

	if config.Simulated {
		logger.Info("The recipe was executed in simulation mode. No resources were deployed.")
	} else {
		// Now we're ready to process the resource. This will handle the updates to any user-visible state.
		err = c.processor.Process(ctx, resource, processors.Options{RecipeOutput: recipeOutput, RuntimeConfiguration: config.Runtime, UcpClient: c.BaseController.UcpClient()})
		if err != nil {
			if recipeOutput != nil {
				c.saveRecipeOutputResources(ctx, store, resource, recipeDataModel, recipeOutput, previousOutputs, cleanupErr != nil, req.ResourceID, currentETag, logger)
			}
			if redactionCompleted {
				return ctrl.NewFailedResult(v1.ErrorDetails{Message: err.Error()}), err
			}
			return ctrl.Result{}, err
		}
	}

	if supportsRecipes {
		recipeData := recipeDataModel.GetRecipe()
		if recipeData != nil {
			recipeData.DeploymentStatus = util.Success
			if cleanupErr != nil {
				recipeData.DeploymentStatus = util.RecipeDeploymentStatus(cleanupErr.DeploymentStatus)
			}
			recipeDataModel.SetRecipe(recipeData)
		}
		if recipeOutput != nil && recipeOutput.Status != nil {
			setRecipeStatus(resource, *recipeOutput.Status)
		}
		if recipeOutput != nil {
			clearResolvedPendingDeployments(resource, recipeOutput)
		}
		if cleanupErr != nil {
			keepUndeletedOutputResources(resource, previousOutputs, recipeOutput.UndeletedResources)
		}
	}

	update := &database.Object{
		ID:   req.ResourceID,
		Data: recipeDataModel.(rpv1.RadiusResourceModel),
	}
	err = store.Save(ctx, update, database.WithETag(currentETag))
	if err != nil {
		if redactionCompleted {
			return ctrl.NewFailedResult(v1.ErrorDetails{Message: err.Error()}), err
		}
		return ctrl.Result{}, err
	}

	if cleanupErr != nil {
		logger.Error(cleanupErr, "failed to delete output resources that the recipe no longer returns")
		return ctrl.NewFailedResult(cleanupErr.ErrorDetails), nil
	}

	return ctrl.Result{}, err
}

// SensitiveValuesRemoved reports whether an earlier run of the operation already replaced the resource's sensitive values
// with null. A null that the user set, or a field the user never set, doesn't count.
func SensitiveValuesRemoved(state v1.SensitiveFieldsState, properties map[string]any, sensitiveFieldPaths []string) bool {
	if state != "" {
		return state == v1.SensitiveFieldsStateRedacted
	}

	// An older version saved the resource. Redaction replaces every sensitive value at once, so it didn't run if any
	// value is left. If all of them are null, the user may have set them to null, but the recipe can't run on a guess.
	values := schemautil.GetFieldValues(properties, sensitiveFieldPaths)
	return len(values) > 0 && !hasNonNilValue(values)
}

func hasNonNilValue(values []any) bool {
	return slices.ContainsFunc(values, func(value any) bool { return value != nil })
}

func sensitiveValuesRemovedResult() ctrl.Result {
	return ctrl.NewFailedResult(v1.ErrorDetails{Code: ErrSensitiveValuesRemoved.Code, Message: ErrSensitiveValuesRemoved.Message})
}

func retainFailedRecipeOutput(resource rpv1.RadiusResourceModel, output *recipes.RecipeOutput) error {
	outputResources, err := processors.GetOutputResourcesFromRecipe(output)
	if err != nil {
		return err
	}

	metadata := resource.ResourceMetadata()
	status := metadata.GetResourceStatus()
	for _, outputResource := range outputResources {
		if !slices.ContainsFunc(status.OutputResources, func(existing rpv1.OutputResource) bool {
			return existing.ID.String() == outputResource.ID.String()
		}) {
			status.OutputResources = append(status.OutputResources, outputResource)
		}
	}
	status.PendingRecipeDeployments = withoutResolvedDeployments(status.PendingRecipeDeployments, output.ResolvedPendingDeployments)
	if output.PendingDeploymentID != "" && !slices.Contains(status.PendingRecipeDeployments, output.PendingDeploymentID) {
		status.PendingRecipeDeployments = append(status.PendingRecipeDeployments, output.PendingDeploymentID)
	}
	metadata.SetResourceStatus(status)
	return nil
}

// clearResolvedPendingDeployments removes the pending deployments that the recipe output resolved.
func clearResolvedPendingDeployments(resource rpv1.RadiusResourceModel, output *recipes.RecipeOutput) {
	metadata := resource.ResourceMetadata()
	status := metadata.GetResourceStatus()
	status.PendingRecipeDeployments = withoutResolvedDeployments(status.PendingRecipeDeployments, output.ResolvedPendingDeployments)
	metadata.SetResourceStatus(status)
}

func withoutResolvedDeployments(pending, resolved []string) []string {
	return slices.DeleteFunc(slices.Clone(pending), func(id string) bool {
		return slices.Contains(resolved, id)
	})
}

// handleRecipeError handles recipe execution errors: logs, updates status, persists, and returns the appropriate result.
// A RecipeError is always terminal and returns NewFailedResult with the recipe's error details, even if the
// best-effort status persistence fails, so the real recipe failure is never masked. For non-RecipeError failures,
// when redactionCompleted is true the failure is made terminal (NewFailedResult) to prevent a retry that would fail
// because sensitive data has already been nullified from the database.
func (c *CreateOrUpdateResource[P, T]) handleRecipeError(ctx context.Context, store database.Client, err error, recipeDataModel datamodel.RecipeDataModel, resourceID string, etag string, logger logr.Logger, redactionCompleted bool) (ctrl.Result, error) {
	if recipeErr, ok := errors.AsType[*recipes.RecipeError](err); ok {
		logger.Error(recipeErr, fmt.Sprintf("failed to execute recipe. Encountered error while processing %s ", recipeErr.ErrorDetails.Target))

		// Set the deployment status to the recipe error code
		recipe := recipeDataModel.GetRecipe()
		recipe.DeploymentStatus = util.RecipeDeploymentStatus(recipeErr.DeploymentStatus)
		recipeDataModel.SetRecipe(recipe)
		update := &database.Object{
			ID:   resourceID,
			Data: recipeDataModel.(rpv1.RadiusResourceModel),
		}

		// Save portable resource with updated deployment status to track errors during deletion.
		// This persistence is best-effort bookkeeping: if it fails we must still surface the
		// original recipe error to the caller rather than masking it with the save error (for
		// example a spurious ErrConcurrency). The operation is terminal either way, so there is
		// nothing to be gained by returning the save error instead of the real recipe failure.
		if saveErr := store.Save(ctx, update, database.WithETag(etag)); saveErr != nil {
			logger.Error(saveErr, "failed to persist recipe error status; returning the original recipe error")
		}

		return ctrl.NewFailedResult(recipeErr.ErrorDetails), nil
	}

	// For non-RecipeError: if sensitive data was redacted, prevent retry since
	// the data is gone from the database and retry would fail.
	if redactionCompleted {
		return ctrl.NewFailedResult(v1.ErrorDetails{Message: err.Error()}), err
	}

	return ctrl.Result{}, err
}

func (c *CreateOrUpdateResource[P, T]) copyOutputResources(resource P) []string {
	previousOutputResources := []string{}
	for _, outputResource := range resource.OutputResources() {
		previousOutputResources = append(previousOutputResources, outputResource.ID.String())
	}
	return previousOutputResources
}

func (c *CreateOrUpdateResource[P, T]) executeRecipeIfNeeded(ctx context.Context, store database.Client, resource P, recipeDataModel datamodel.RecipeDataModel, prevState []string, simulated bool, recipeProperties map[string]any) (*recipes.RecipeOutput, error) {
	// Caller ensures recipeDataModel supports recipes and has a non-nil recipe
	recipe := recipeDataModel.GetRecipe()

	resourceProperties := recipeProperties
	if resourceProperties == nil {
		var err error
		resourceProperties, err = resourceutil.GetPropertiesFromResource(resource)
		if err != nil {
			return nil, err
		}
	}

	connectionsAndSourceIDs, err := resourceutil.GetConnectionNameandSourceIDs(resource)
	if err != nil {
		return nil, fmt.Errorf("failed to get connected resource IDs: %w", err)
	}
	connectedResourcesMetadata := make(map[string]recipes.ConnectedResource)

	// If there are connected resources, we need to fetch their properties and add them to the recipe context.
	for connName, connectedResourceID := range connectionsAndSourceIDs {
		connectedResource, err := store.Get(ctx, connectedResourceID)
		if errors.Is(err, &database.ErrNotFound{ID: connectedResourceID}) {
			return nil, fmt.Errorf("connected resource %s not found: %w", connectedResourceID, err)
		} else if err != nil {
			return nil, fmt.Errorf("failed to get connected resource %s: %w", connectedResourceID, err)
		}

		connectedResourceMetadata, err := buildConnectedResource(ctx, store, connectedResource.Data)
		if err != nil {
			return nil, fmt.Errorf("failed to get metadata from connected resource %s: %w", connectedResourceID, err)
		}

		connectedResourcesMetadata[connName] = connectedResourceMetadata
	}

	metadata := recipes.ResourceMetadata{
		Name:                         recipe.Name,
		Parameters:                   recipe.Parameters,
		EnvironmentID:                resource.ResourceMetadata().EnvironmentID(),
		ApplicationID:                resource.ResourceMetadata().ApplicationID(),
		ResourceID:                   resource.GetBaseResource().ID,
		Properties:                   resourceProperties,
		ConnectedResourcesProperties: connectedResourcesMetadata,
	}

	return c.engine.Execute(ctx, engine.ExecuteOptions{
		Recipe:             metadata,
		PreviousState:      prevState,
		Simulated:          simulated,
		PendingDeployments: resource.ResourceMetadata().GetResourceStatus().PendingRecipeDeployments,
	})
}

func buildConnectedResource(ctx context.Context, databaseClient database.Client, resource any) (recipes.ConnectedResource, error) {
	metadata, err := resourceutil.GetAllPropertiesFromResource(resource)
	if err != nil {
		return recipes.ConnectedResource{}, err
	}
	encryption.RedactEncryptedValues(metadata.Properties)

	secretReferences, err := resolveManagedSecretReferences(ctx, databaseClient, metadata)
	if err != nil {
		return recipes.ConnectedResource{}, err
	}

	return recipes.ConnectedResource{
		ID:         metadata.ID,
		Name:       metadata.Name,
		Type:       metadata.Type,
		Properties: metadata.Properties,
		Secrets:    secretReferences,
	}, nil
}

func resolveManagedSecretReferences(ctx context.Context, databaseClient database.Client, owner *resourceutil.ResourceMetadata) (map[string]rpv1.ManagedSecretReference, error) {
	secrets, ok := owner.Properties[schemautil.SecretsBlockPropertyName].(map[string]any)
	if !ok {
		return nil, nil
	}

	rawSecretName, exists := secrets[schemautil.SecretNameReferenceKey]
	if !exists {
		return nil, nil
	}
	secretName, ok := rawSecretName.(string)
	if !ok || secretName == "" {
		return nil, fmt.Errorf("connected resource %q has an invalid %s.%s reference", owner.ID, schemautil.SecretsBlockPropertyName, schemautil.SecretNameReferenceKey)
	}

	ownerID, err := resources.ParseResource(owner.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to parse connected resource ID %q: %w", owner.ID, err)
	}
	secretID := fmt.Sprintf("%s/providers/%s/%s", ownerID.RootScope(), securitySecretsResourceType, secretName)

	managedSecret, err := databaseClient.Get(ctx, secretID)
	if err != nil {
		return nil, fmt.Errorf("failed to get managed secret %q for connected resource %q: %w", secretID, owner.ID, err)
	}
	properties, err := resourceutil.GetPropertiesFromResource(managedSecret.Data)
	if err != nil {
		return nil, fmt.Errorf("failed to read managed secret %q: %w", secretID, err)
	}

	data, ok := properties["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("managed secret %q has invalid data", secretID)
	}

	references := make(map[string]rpv1.ManagedSecretReference, len(data))
	for key := range data {
		references[key] = rpv1.ManagedSecretReference{Source: secretID, Key: key}
	}
	return references, nil
}

func getResourceAPIVersion[P rpv1.RadiusResourceModel](resource P) string {
	return resource.GetBaseResource().InternalMetadata.UpdatedAPIVersion
}

func deepCopyProperties(source map[string]any) (map[string]any, error) {
	if source == nil {
		return map[string]any{}, nil
	}

	bytes, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}

	var copy map[string]any
	if err = json.Unmarshal(bytes, &copy); err != nil {
		return nil, err
	}

	return copy, nil
}

func applyPropertiesToResource[P rpv1.RadiusResourceModel](resource P, properties map[string]any) error {
	payload := map[string]any{
		"properties": properties,
	}

	bytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	return json.Unmarshal(bytes, resource)
}

// setRecipeStatus sets the recipe status for the given resource model.
// It retrieves the resource metadata from the provided model, deep copies the current resource status,
// updates the Recipe field with the supplied recipeStatus, and then applies the updated status back to the resource.
func setRecipeStatus[P rpv1.RadiusResourceModel](data P, recipeStatus rpv1.RecipeStatus) {
	rm := data.ResourceMetadata()
	status := rm.GetResourceStatus().DeepCopyRecipeStatus()
	status.Recipe = &recipeStatus
	rm.SetResourceStatus(status)
}

// saveRecipeOutputResources saves the output resources of a recipe that deployed when processing its output failed,
// so a later deployment or delete still finds them. When cleanupFailed is true, the previous output resources that
// the recipe failed to delete are kept too. Saving is best effort: the caller returns the processing error either way.
func (c *CreateOrUpdateResource[P, T]) saveRecipeOutputResources(ctx context.Context, store database.Client, resource P, recipeDataModel datamodel.RecipeDataModel, output *recipes.RecipeOutput, previous []rpv1.OutputResource, cleanupFailed bool, resourceID string, etag string, logger logr.Logger) {
	// Parse each ID on its own: processing may have failed on an invalid ID, and the valid ones must still be kept.
	outputResources := []rpv1.OutputResource{}
	for _, id := range output.Resources {
		single := &recipes.RecipeOutput{Resources: []string{id}, ProviderResourceIDs: output.ProviderResourceIDs}
		parsed, err := processors.GetOutputResourcesFromRecipe(single)
		if err != nil {
			logger.Error(err, "skipping an invalid output resource of the recipe")
			continue
		}
		outputResources = append(outputResources, parsed...)
	}

	rm := resource.ResourceMetadata()
	status := rm.GetResourceStatus()
	status.OutputResources = outputResources
	rm.SetResourceStatus(status)
	if cleanupFailed {
		keepUndeletedOutputResources(resource, previous, output.UndeletedResources)
	}
	clearResolvedPendingDeployments(resource, output)

	// Delete skips the recipe for a setup error, so record an execution error.
	recipe := recipeDataModel.GetRecipe()
	recipe.DeploymentStatus = util.ExecutionError
	recipeDataModel.SetRecipe(recipe)

	if err := store.Save(ctx, &database.Object{ID: resourceID, Data: resource}, database.WithETag(etag)); err != nil {
		logger.Error(err, "failed to save the output resources of the recipe")
	}
}

// keepUndeletedOutputResources adds the previous output resources that the recipe failed to delete, so a later
// deployment or delete retries deleting them. Previous output resources that were deleted are not kept, so a later
// delete can't remove an unrelated resource created with the same ID. An undeleted ID that isn't a previous output
// resource came from a recovered pending deployment, so it is kept as a new output resource.
func keepUndeletedOutputResources[P rpv1.RadiusResourceModel](data P, previous []rpv1.OutputResource, undeleted []string) {
	rm := data.ResourceMetadata()
	status := rm.GetResourceStatus()
	isKept := func(id string) bool {
		return slices.ContainsFunc(status.OutputResources, func(current rpv1.OutputResource) bool {
			return current.ID.String() == id
		})
	}
	for _, output := range previous {
		id := output.ID.String()
		if slices.Contains(undeleted, id) && !isKept(id) {
			status.OutputResources = append(status.OutputResources, output)
		}
	}
	for _, id := range undeleted {
		if isKept(id) {
			continue
		}
		recovered, err := processors.GetOutputResourcesFromRecipe(&recipes.RecipeOutput{Resources: []string{id}})
		if err != nil {
			// The driver already validated recovered IDs, so this is not expected.
			continue
		}
		status.OutputResources = append(status.OutputResources, recovered...)
	}
	rm.SetResourceStatus(status)
}

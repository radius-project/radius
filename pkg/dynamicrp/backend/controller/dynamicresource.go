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
	"errors"
	"fmt"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/dynamicrp/backend/processor"
	"github.com/radius-project/radius/pkg/dynamicrp/backend/secret"
	recipecontroller "github.com/radius-project/radius/pkg/portableresources/backend/controller"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	"github.com/radius-project/radius/pkg/recipes/engine"
	"github.com/radius-project/radius/pkg/schema"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// DynamicResourceController is the async operation controller to perform processing on dynamic resources.
//
// This controller will use the capabilities and the operation to determine the correct controller to use.
type DynamicResourceController struct {
	ctrl.BaseController

	ucp                 *v20231001preview.ClientFactory
	engine              engine.Engine
	configurationLoader configloader.ConfigurationLoader
	secretMaterializer  secret.Materializer
	dataAccess          *dataaccess.Resolver
}

// NewDynamicResourceController creates a new DynamicResourcePutController.
func NewDynamicResourceController(opts ctrl.Options, ucp *v20231001preview.ClientFactory, secretMaterializer secret.Materializer, engine engine.Engine, configurationLoader configloader.ConfigurationLoader) (ctrl.Controller, error) {
	return &DynamicResourceController{
		BaseController:      ctrl.NewBaseAsyncController(opts),
		ucp:                 ucp,
		engine:              engine,
		configurationLoader: configurationLoader,
		secretMaterializer:  secretMaterializer,
		dataAccess:          opts.DataAccess,
	}, nil
}

// classifyValidationFailure turns a validateRequestSchema error into a terminal
// failed result. Schema validation reports a typed *v1.ErrClientRP, which is the
// request's own fault and keeps the code it carries. Anything else reached us
// from a dependency - reading the resource from the database, or fetching the
// schema from UCP - and is reported as Internal instead of being blamed on the
// request content.
//
// Both paths stay terminal, as they were before, and so is a returned error:
// worker.runOperation converts it with extractError and calls
// result.SetFailed(armErr, false), which completes the message rather than
// requeueing it. Classifying here instead keeps the distinction where both
// failure sources are known, and matches on the error chain with errors.As,
// where extractError type-asserts the error itself, so a wrapped
// *v1.ErrClientRP would lose its code. Schema validation returns it unwrapped
// today, so that part is robustness rather than a current bug.
func classifyValidationFailure(err error) ctrl.Result {
	var clientErr *v1.ErrClientRP
	if errors.As(err, &clientErr) {
		return ctrl.NewFailedResult(v1.ErrorDetails{
			Code:    clientErr.Code,
			Message: clientErr.Message,
		})
	}

	return ctrl.NewFailedResult(v1.ErrorDetails{
		Code:    v1.CodeInternal,
		Message: err.Error(),
	})
}

// Run implements the async controller interface.
func (c *DynamicResourceController) Run(ctx context.Context, request *ctrl.Request) (ctrl.Result, error) {
	operationType, resourceTypeDetails, err := c.extractOperationAndResourceTypeDetails(ctx, request)
	if err != nil {
		return ctrl.NewFailedResult(v1.ErrorDetails{
			Code:    v1.CodeInvalidRequestContent,
			Message: err.Error(),
		}), nil
	}

	// Validate request body against schema if available
	if err := c.validateRequestSchema(ctx, request, operationType, resourceTypeDetails); err != nil {
		return classifyValidationFailure(err), nil
	}

	// This is where we have the opportunity to branch out to different controllers based on:
	// - The operation type. (eg: PUT, DELETE, etc)
	// - The capabilities of the resource type. (eg: Does it support recipes?)
	controller, err := c.selectController(operationType, resourceTypeDetails)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create controller: %w", err)
	}

	return controller.Run(ctx, request)

}

// selectController determines which controller to use based on the operation and resource capabilities
func (c *DynamicResourceController) selectController(operationType v1.OperationType, resourceTypeDetails *v20231001preview.ResourceTypeResource) (ctrl.Controller, error) {
	if resourceTypeDetails.Name == nil {
		return nil, fmt.Errorf("resource type name is missing in response")
	}

	options := ctrl.Options{
		DatabaseClient: c.DatabaseClient(),
		ResourceType:   *resourceTypeDetails.Name,
		UcpClient:      c.ucp,
		KubeClient:     c.KubeClient(),
		DataAccess:     c.dataAccess,
	}

	switch operationType.Method {
	case v1.OperationDelete:
		if hasCapability(resourceTypeDetails, datamodel.CapabilityManualResourceProvisioning) {
			return NewInertDeleteController(options)
		}
		return NewRecipeDeleteController(options, c.engine, c.configurationLoader, c.secretMaterializer)

	case v1.OperationPut:
		if hasCapability(resourceTypeDetails, datamodel.CapabilityManualResourceProvisioning) {
			return NewInertPutController(options)
		}
		return NewRecipePutController(options, c.engine, c.configurationLoader, c.secretMaterializer)

	default:
		return nil, fmt.Errorf("unsupported operation type: %q", operationType)
	}
}

// validateRequestSchema validates the request body against the resource type's schema
func (c *DynamicResourceController) validateRequestSchema(ctx context.Context, request *ctrl.Request, operationType v1.OperationType, resourceTypeDetails *v20231001preview.ResourceTypeResource) error {
	if operationType.Method != v1.OperationPut {
		return nil
	}

	resourceData, err := c.getResourceDataFromStorage(ctx, request.ResourceID)
	if err != nil {
		return fmt.Errorf("failed to access and validate resource data: %w", err)
	}

	schemaData, err := processor.GetSchemaForResourceType(ctx, c.ucp, request.ResourceID, request.APIVersion)
	if err != nil {
		if errors.Is(err, processor.ErrNoSchemaFound) {
			logger := ucplog.FromContextOrDiscard(ctx)
			logger.V(ucplog.LevelDebug).Info("No schema found for resource type, skipping validation", "resourceType", *resourceTypeDetails.Name)
			return nil
		}
		return fmt.Errorf("failed to get schema: %w", err)
	}

	err = schema.ValidateResourceAgainstSchema(ctx, resourceData, schemaData)
	if err != nil {
		// An earlier run of the operation may have replaced required values with null. That isn't the request's fault.
		if sensitiveValuesRemoved(resourceData, schemaData) {
			return recipecontroller.ErrSensitiveValuesRemoved
		}
		return &v1.ErrClientRP{
			Code:    v1.CodeInvalidRequestContent,
			Message: fmt.Sprintf("Schema validation failed: %v", err),
		}
	}

	return nil
}

// sensitiveValuesRemoved reports whether the sensitive values of the stored resource were already removed.
func sensitiveValuesRemoved(resourceData map[string]any, schemaData any) bool {
	state, _ := resourceData["sensitiveFieldsState"].(string)
	properties, _ := resourceData["properties"].(map[string]any)
	schemaMap, _ := schemaData.(map[string]any)
	return recipecontroller.SensitiveValuesRemoved(v1.SensitiveFieldsState(state), properties, schema.ExtractSensitiveFieldPaths(schemaMap, ""))
}

// fetchResourceTypeDetails fetches the resource type details from the UCP API for the given resource ID.
func (c *DynamicResourceController) fetchResourceTypeDetails(ctx context.Context, id resources.ID) (*v20231001preview.ResourceTypeResource, error) {
	providerNamespace := id.ProviderNamespace()
	planeName := id.ScopeSegments()[0].Name
	resourceTypeName := strings.TrimPrefix(id.Type(), providerNamespace+resources.SegmentSeparator)
	response, err := c.ucp.NewResourceTypesClient().Get(
		ctx,
		planeName,
		providerNamespace,
		resourceTypeName,
		nil)
	if err != nil {
		return nil, err
	}

	return &response.ResourceTypeResource, nil
}

// extractOperationAndResourceTypeDetails parses the operation type and fetches resource type details.
// Returns the parsed operation type, resource type details from UCP, and any error encountered.
func (c *DynamicResourceController) extractOperationAndResourceTypeDetails(ctx context.Context, request *ctrl.Request) (v1.OperationType, *v20231001preview.ResourceTypeResource, error) {
	parsedOperationType, ok := v1.ParseOperationType(request.OperationType)
	if !ok {
		return v1.OperationType{}, nil, fmt.Errorf("invalid operation type: %q", request.OperationType)
	}

	id, err := resources.ParseResource(request.ResourceID)
	if err != nil {
		return v1.OperationType{}, nil, fmt.Errorf("invalid resource ID: %q", request.ResourceID)
	}

	resourceTypeDetails, err := c.fetchResourceTypeDetails(ctx, id)
	if err != nil {
		return v1.OperationType{}, nil, fmt.Errorf("failed to fetch resource type details: %w", err)
	}

	return parsedOperationType, resourceTypeDetails, nil
}

// getResourceDataFromStorage retrieves resource data from storage and converts it to a map
func (c *DynamicResourceController) getResourceDataFromStorage(ctx context.Context, resourceID string) (map[string]any, error) {
	storageClient, err := c.Store(ctx)
	if err != nil {
		return nil, err
	}
	obj, err := storageClient.Get(ctx, resourceID)
	if err != nil {
		return nil, err
	}

	resourceData := obj.Data
	if resourceData == nil {
		return nil, nil
	}

	var resourceMap map[string]any
	resourceMap, ok := resourceData.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("resource data is not a valid map[string]any")
	}

	return resourceMap, nil
}

// hasCapability determines if a resource type has a specific capability.
// It returns true when the given input capability string exists in the resource type's
// capabilities list, false otherwise.
func hasCapability(resourceType *v20231001preview.ResourceTypeResource, capability string) bool {
	for _, c := range resourceType.Properties.Capabilities {
		if c != nil && *c == capability {
			return true
		}
	}

	return false
}

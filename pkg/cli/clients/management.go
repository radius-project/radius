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

package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"golang.org/x/exp/maps"
	"golang.org/x/sync/errgroup"

	"github.com/radius-project/radius/pkg/azure/clientv2"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/cli/clients_new/generated"
	corerpv20231001 "github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	ucpv20231001 "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_radius "github.com/radius-project/radius/pkg/ucp/resources/radius"
)

type UCPApplicationsManagementClient struct {
	RootScope                                  string
	ClientOptions                              *arm.ClientOptions
	genericResourceClientFactory               func(scope string, resourceType string) (genericResourceClient, error)
	applicationResourceClientFactory           func(scope string) (applicationResourceClient, error)
	environmentResourceClientFactory           func(scope string) (environmentResourceClient, error)
	recipePackResourceClientFactory            func(scope string) (recipePackResourceClient, error)
	radiusCoreEnvironmentResourceClientFactory func(scope string) (radiusCoreEnvironmentResourceClient, error)
	resourceGroupClientFactory                 func() (resourceGroupClient, error)
	resourceProviderClientFactory              func() (resourceProviderClient, error)
	resourceTypeClientFactory                  func() (resourceTypeClient, error)
	apiVersionClientFactory                    func() (apiVersionClient, error)
	locationClientFactory                      func() (locationClient, error)
	capture                                    func(ctx context.Context, capture **http.Response) context.Context
}

var _ ApplicationsManagementClient = (*UCPApplicationsManagementClient)(nil)

// ListResourcesOfType lists all resources of a given type in the configured scope.
func (amc *UCPApplicationsManagementClient) ListResourcesOfType(ctx context.Context, resourceType string) ([]generated.GenericResource, error) {
	apiVersion, err := amc.getAPIVersionForResourceType(ctx, resourceType)
	if err != nil {
		return nil, fmt.Errorf("failed to get API versions for resource type %q: %w", resourceType, err)
	}

	return amc.listResourcesOfTypeAtAPIVersion(ctx, resourceType, apiVersion)
}

// listResourcesOfTypeAtAPIVersion lists all resources of a given type at apiVersion in the configured scope.
func (amc *UCPApplicationsManagementClient) listResourcesOfTypeAtAPIVersion(ctx context.Context, resourceType string, apiVersion string) ([]generated.GenericResource, error) {
	results := []generated.GenericResource{}

	client, err := amc.getGenericClient(amc.RootScope, resourceType, apiVersion, false)
	if err != nil {
		return nil, err
	}

	pager := client.NewListByRootScopePager(&generated.GenericResourcesClientListByRootScopeOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, resource := range page.Value {
			results = append(results, *resource)
		}
	}

	return results, nil
}

// ListResourcesOfTypeInApplication lists all resources of a given type in a given application in the configured scope.
// Names are qualified as Applications.Core applications; pass a full resource ID for other application types.
func (amc *UCPApplicationsManagementClient) ListResourcesOfTypeInApplication(ctx context.Context, applicationNameOrID string, resourceType string) ([]generated.GenericResource, error) {
	applicationID, err := amc.fullyQualifyID(applicationNameOrID, "Applications.Core/applications")
	if err != nil {
		return nil, err
	}

	resources, err := amc.ListResourcesOfType(ctx, resourceType)
	if err != nil {
		return nil, err
	}

	results := []generated.GenericResource{}
	for _, resource := range resources {
		if isResourceInApplication(resource, applicationID) {
			results = append(results, resource)
		}
	}

	return results, nil
}

// ListResourcesOfTypeInEnvironment lists all resources of a given type in a given environment in the configured scope.
// Names are qualified as Applications.Core environments; pass a full resource ID for other environment types.
func (amc *UCPApplicationsManagementClient) ListResourcesOfTypeInEnvironment(ctx context.Context, environmentNameOrID string, resourceType string) ([]generated.GenericResource, error) {
	environmentID, err := amc.fullyQualifyID(environmentNameOrID, "Applications.Core/environments")
	if err != nil {
		return nil, err
	}

	resources, err := amc.ListResourcesOfType(ctx, resourceType)
	if err != nil {
		return nil, err
	}

	results := []generated.GenericResource{}
	for _, resource := range resources {
		if isResourceInEnvironment(resource, environmentID) {
			results = append(results, resource)
		}
	}

	return results, nil
}

// GetResource retrieves a resource by its type and name (or id).
func (amc *UCPApplicationsManagementClient) GetResource(ctx context.Context, resourceType string, resourceNameOrID string) (generated.GenericResource, error) {
	apiVersion, err := amc.getAPIVersionForResourceType(ctx, resourceType)
	if err != nil {
		return generated.GenericResource{}, err
	}

	scope, name, err := amc.extractScopeAndName(resourceNameOrID)
	if err != nil {
		return generated.GenericResource{}, err
	}

	client, err := amc.getGenericClient(scope, resourceType, apiVersion, false)
	if err != nil {
		return generated.GenericResource{}, err
	}

	getResponse, err := client.Get(ctx, name, &generated.GenericResourcesClientGetOptions{})
	if err != nil {
		return generated.GenericResource{}, err
	}

	return getResponse.GenericResource, nil
}

// CreateOrUpdateResource creates or updates a resource using its type name (or id).
func (amc *UCPApplicationsManagementClient) CreateOrUpdateResource(ctx context.Context, resourceType string, resourceNameOrID string, resource *generated.GenericResource) (generated.GenericResource, error) {
	apiVersion, err := amc.getAPIVersionForResourceType(ctx, resourceType)
	if err != nil {
		return generated.GenericResource{}, err
	}

	scope, name, err := amc.extractScopeAndName(resourceNameOrID)
	if err != nil {
		return generated.GenericResource{}, err
	}

	client, err := amc.getGenericClient(scope, resourceType, apiVersion, false)
	if err != nil {
		return generated.GenericResource{}, err
	}

	poller, err := client.BeginCreateOrUpdate(ctx, name, *resource, &generated.GenericResourcesClientBeginCreateOrUpdateOptions{})
	if err != nil {
		return generated.GenericResource{}, err
	}

	response, err := poller.PollUntilDone(ctx, nil)
	if err != nil {
		return generated.GenericResource{}, err
	}

	return response.GenericResource, nil
}

// DeleteResource deletes a resource by its type and name (or id).
func (amc *UCPApplicationsManagementClient) DeleteResource(ctx context.Context, resourceType string, resourceNameOrID string, force bool) (DeleteResourceResult, error) {
	apiVersion, err := amc.getAPIVersionForResourceType(ctx, resourceType)
	if err != nil {
		return DeleteResourceResult{}, err
	}

	scope, name, err := amc.extractScopeAndName(resourceNameOrID)
	if err != nil {
		return DeleteResourceResult{}, err
	}

	var client genericResourceClient
	client, err = amc.getGenericClient(scope, resourceType, apiVersion, force)
	if err != nil {
		return DeleteResourceResult{}, err
	}

	var response *http.Response
	ctx = amc.captureResponse(ctx, &response)

	poller, err := client.BeginDelete(ctx, name, nil)
	if err != nil {
		return DeleteResourceResult{}, err
	}

	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil {
		return DeleteResourceResult{}, err
	}

	return DeleteResourceResult{
		Deleted:                  response.StatusCode != http.StatusNoContent,
		SkippedRecipeDeployments: skippedRecipeDeployments(response),
	}, nil
}

// skippedRecipeDeployments reads the recipe deployments a forced delete skipped from the final operation status.
// A response without them, or one that isn't an operation status, reports none.
func skippedRecipeDeployments(response *http.Response) []string {
	if response.StatusCode == http.StatusNoContent {
		return nil
	}
	body, err := runtime.Payload(response)
	if err != nil {
		return nil
	}
	var status struct {
		Properties struct {
			SkippedRecipeDeployments []string `json:"skippedRecipeDeployments"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return nil
	}
	return status.Properties.SkippedRecipeDeployments
}

// ListApplications lists all applications in the configured scope.
func (amc *UCPApplicationsManagementClient) ListApplications(ctx context.Context) ([]corerpv20231001.ApplicationResource, error) {
	client, err := amc.createApplicationClient(amc.RootScope)
	if err != nil {
		return nil, err
	}

	results := []corerpv20231001.ApplicationResource{}
	pager := client.NewListByScopePager(&corerpv20231001.ApplicationsClientListByScopeOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, application := range page.ApplicationResourceListResult.Value {
			results = append(results, *application)
		}
	}

	return results, nil
}

// ListApplicationsInEnvironment lists the applications that are part of the specified environment and in the configured scope.
func (amc *UCPApplicationsManagementClient) ListApplicationsInEnvironment(ctx context.Context, environmentNameOrID string) ([]corerpv20231001.ApplicationResource, error) {
	applications, err := amc.ListApplications(ctx)
	if err != nil {
		return nil, err
	}

	environmentID, err := amc.fullyQualifyID(environmentNameOrID, "Applications.Core/environments")
	if err != nil {
		return nil, err
	}

	results := []corerpv20231001.ApplicationResource{}
	for _, application := range applications {
		if strings.EqualFold(*application.Properties.Environment, environmentID) {
			results = append(results, application)
		}
	}
	return results, nil
}

// GetApplication retrieves an application by its name (or id).
func (amc *UCPApplicationsManagementClient) GetApplication(ctx context.Context, applicationNameOrID string) (corerpv20231001.ApplicationResource, error) {
	scope, name, err := amc.extractScopeAndName(applicationNameOrID)
	if err != nil {
		return corerpv20231001.ApplicationResource{}, err
	}

	client, err := amc.createApplicationClient(scope)
	if err != nil {
		return corerpv20231001.ApplicationResource{}, err
	}

	response, err := client.Get(ctx, name, &corerpv20231001.ApplicationsClientGetOptions{})
	if err != nil {
		return corerpv20231001.ApplicationResource{}, err
	}

	return response.ApplicationResource, nil
}

// CreateOrUpdateApplication creates or updates an application by its name (or id).
func (amc *UCPApplicationsManagementClient) CreateOrUpdateApplication(ctx context.Context, applicationNameOrID string, resource *corerpv20231001.ApplicationResource) error {
	scope, name, err := amc.extractScopeAndName(applicationNameOrID)
	if err != nil {
		return err
	}

	client, err := amc.createApplicationClient(scope)
	if err != nil {
		return err
	}

	// See: https://github.com/radius-project/radius/issues/7597
	//
	// This is a workaround because the server can return invalid system data, which
	// fails to roundtrip when the client does a "GET -> modify -> PUT".
	resource.SystemData = nil

	_, err = client.CreateOrUpdate(ctx, name, *resource, nil)
	if err != nil {
		return err
	}

	return nil
}

// CreateApplicationIfNotFound creates an application if it does not exist.
func (amc *UCPApplicationsManagementClient) CreateApplicationIfNotFound(ctx context.Context, applicationNameOrID string, resource *corerpv20231001.ApplicationResource) error {
	scope, name, err := amc.extractScopeAndName(applicationNameOrID)
	if err != nil {
		return err
	}

	client, err := amc.createApplicationClient(scope)
	if err != nil {
		return err
	}

	_, err = client.Get(ctx, name, nil)
	if Is404Error(err) {
		// continue
	} else if err != nil {
		return err
	} else {
		// Application already exists, nothing to do.
		return nil
	}

	// See: https://github.com/radius-project/radius/issues/7597
	//
	// This is a workaround because the server can return invalid system data, which
	// fails to roundtrip when the client does a "GET -> modify -> PUT".
	resource.SystemData = nil

	_, err = client.CreateOrUpdate(ctx, name, *resource, nil)
	if err != nil {
		return err
	}

	return nil
}

// DeleteApplication deletes an application and all of its resources by its name (or id).
func (amc *UCPApplicationsManagementClient) DeleteApplication(ctx context.Context, applicationNameOrID string, force bool) (bool, error) {
	scope, name, err := amc.extractScopeAndName(applicationNameOrID)
	if err != nil {
		return false, err
	}

	// This *also* handles the case where the resource group doesn't exist.
	resources, err := amc.ListResourcesInApplication(ctx, applicationNameOrID)
	if err != nil && !clientv2.Is404Error(err) {
		return false, err
	}

	// Delete resources in parallel
	g, groupCtx := errgroup.WithContext(ctx)
	for _, resource := range resources {
		g.Go(func() error {
			_, err := amc.DeleteResource(groupCtx, *resource.Type, *resource.ID, force)
			if err != nil && !clientv2.Is404Error(err) {
				return err
			}
			return nil
		})
	}

	// Wait for dependent resources to be deleted.
	err = g.Wait()
	if err != nil {
		return false, err
	}

	var client applicationResourceClient
	client, err = amc.createApplicationClient(scope, force)
	if err != nil {
		return false, err
	}

	var response *http.Response
	ctx = amc.captureResponse(ctx, &response)

	_, err = client.Delete(ctx, name, nil)
	if err != nil {
		return false, err
	}

	return response.StatusCode != 204, nil
}

// ListRecipePacksInResourceGroup lists all recipe packs in the configured scope (assumes configured scope is a resource group).
func (amc *UCPApplicationsManagementClient) ListRecipePacksInResourceGroup(ctx context.Context) ([]corerpv20250801.RecipePackResource, error) {
	client, err := amc.createRecipePackClient(amc.RootScope)
	if err != nil {
		return nil, err
	}

	result := []corerpv20250801.RecipePackResource{}
	pager := client.NewListByScopePager(&corerpv20250801.RecipePacksClientListByScopeOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, rp := range page.RecipePackResourceListResult.Value {
			result = append(result, *rp)
		}
	}

	return result, nil
}

// ListRecipePacks lists all recipe packs in all resource groups.
func (amc *UCPApplicationsManagementClient) ListRecipePacks(ctx context.Context) ([]corerpv20250801.RecipePackResource, error) {
	scope, err := resources.ParseScope(amc.RootScope)
	if err != nil {
		return []corerpv20250801.RecipePackResource{}, err
	}

	// Query at plane scope, not resource group scope. We don't enforce the exact structure of the scope, so handle both cases.
	//
	// - /planes/radius/local
	// - /planes/radius/local/resourceGroups/my-group
	if scope.FindScope(resources_radius.ScopeResourceGroups) != "" {
		scope = scope.Truncate()
	}

	client, err := amc.createRecipePackClient(scope.String())
	if err != nil {
		return nil, err
	}

	result := []corerpv20250801.RecipePackResource{}
	pager := client.NewListByScopePager(&corerpv20250801.RecipePacksClientListByScopeOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, rp := range page.RecipePackResourceListResult.Value {
			result = append(result, *rp)
		}
	}

	return result, nil
}

// ListEnvironments lists all environments in the configured scope (assumes configured scope is a resource group).
func (amc *UCPApplicationsManagementClient) ListEnvironments(ctx context.Context) ([]corerpv20231001.EnvironmentResource, error) {
	client, err := amc.createEnvironmentClient(amc.RootScope)
	if err != nil {
		return []corerpv20231001.EnvironmentResource{}, err
	}

	environments := []corerpv20231001.EnvironmentResource{}
	pager := client.NewListByScopePager(&corerpv20231001.EnvironmentsClientListByScopeOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return []corerpv20231001.EnvironmentResource{}, err
		}

		for _, environment := range page.EnvironmentResourceListResult.Value {
			environments = append(environments, *environment)
		}
	}

	return environments, nil
}

// ListEnvironmentsAll queries the scope for all environment resources and returns a slice of environment resources or an error if one occurs.
func (amc *UCPApplicationsManagementClient) ListEnvironmentsAll(ctx context.Context) ([]corerpv20231001.EnvironmentResource, error) {
	scope, err := resources.ParseScope(amc.RootScope)
	if err != nil {
		return []corerpv20231001.EnvironmentResource{}, err
	}

	// Query at plane scope, not resource group scope. We don't enforce the exact structure of the scope, so handle both cases.
	//
	// - /planes/radius/local
	// - /planes/radius/local/resourceGroups/my-group
	if scope.FindScope(resources_radius.ScopeResourceGroups) != "" {
		scope = scope.Truncate()
	}

	client, err := amc.createEnvironmentClient(scope.String())
	if err != nil {
		return []corerpv20231001.EnvironmentResource{}, err
	}

	environments := []corerpv20231001.EnvironmentResource{}
	pager := client.NewListByScopePager(&corerpv20231001.EnvironmentsClientListByScopeOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return []corerpv20231001.EnvironmentResource{}, err
		}

		for _, environment := range page.EnvironmentResourceListResult.Value {
			environments = append(environments, *environment)
		}
	}

	return environments, nil
}

// ListRadiusCoreEnvironmentsAll queries the plane scope for all Radius.Core environment resources
// across all resource groups and returns them as a slice. It mirrors ListEnvironmentsAll, but
// targets Radius.Core/environments (v20250801preview) instead of Applications.Core/environments
// (v20231001preview).
func (amc *UCPApplicationsManagementClient) ListRadiusCoreEnvironmentsAll(ctx context.Context) ([]corerpv20250801.EnvironmentResource, error) {
	scope, err := resources.ParseScope(amc.RootScope)
	if err != nil {
		return []corerpv20250801.EnvironmentResource{}, err
	}

	// Query at plane scope, not resource group scope. We don't enforce the exact structure of the scope, so handle both cases.
	//
	// - /planes/radius/local
	// - /planes/radius/local/resourceGroups/my-group
	if scope.FindScope(resources_radius.ScopeResourceGroups) != "" {
		scope = scope.Truncate()
	}

	// Generated client doesn't like the leading '/' in the scope.
	client, err := amc.createRadiusCoreEnvironmentClient(scope.String())
	if err != nil {
		return []corerpv20250801.EnvironmentResource{}, err
	}

	environments := []corerpv20250801.EnvironmentResource{}
	pager := client.NewListByScopePager(&corerpv20250801.EnvironmentsClientListByScopeOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return []corerpv20250801.EnvironmentResource{}, err
		}

		for _, environment := range page.EnvironmentResourceListResult.Value {
			environments = append(environments, *environment)
		}
	}

	return environments, nil
}

// GetEnvironment retrieves an environment by its name (in the configured scope) or resource ID.
func (amc *UCPApplicationsManagementClient) GetEnvironment(ctx context.Context, environmentNameOrID string) (corerpv20231001.EnvironmentResource, error) {
	scope, name, err := amc.extractScopeAndName(environmentNameOrID)
	if err != nil {
		return corerpv20231001.EnvironmentResource{}, err
	}

	client, err := amc.createEnvironmentClient(scope)
	if err != nil {
		return corerpv20231001.EnvironmentResource{}, err
	}

	response, err := client.Get(ctx, name, &corerpv20231001.EnvironmentsClientGetOptions{})
	if err != nil {
		return corerpv20231001.EnvironmentResource{}, err
	}

	return response.EnvironmentResource, nil
}

// GetRecipePack retrieves a recipe pack by name (in the configured scope) or full resource ID.
func (amc *UCPApplicationsManagementClient) GetRecipePack(ctx context.Context, recipePackNameOrID string) (corerpv20250801.RecipePackResource, error) {
	scope, name, err := amc.extractScopeAndName(recipePackNameOrID)
	if err != nil {
		return corerpv20250801.RecipePackResource{}, err
	}

	client, err := amc.createRecipePackClient(scope)
	if err != nil {
		return corerpv20250801.RecipePackResource{}, err
	}

	resp, err := client.Get(ctx, name, &corerpv20250801.RecipePacksClientGetOptions{})
	if err != nil {
		return corerpv20250801.RecipePackResource{}, err
	}

	return resp.RecipePackResource, nil
}

// DeleteRecipePack deletes a recipe pack by its name (in the configured scope) or resource ID.
func (amc *UCPApplicationsManagementClient) DeleteRecipePack(ctx context.Context, recipePackNameOrID string) (bool, error) {
	scope, name, err := amc.extractScopeAndName(recipePackNameOrID)
	if err != nil {
		return false, err
	}

	client, err := amc.createRecipePackClient(scope)
	if err != nil {
		return false, err
	}

	var response *http.Response
	ctx = amc.captureResponse(ctx, &response)

	_, err = client.Delete(ctx, name, nil)
	if err != nil {
		return false, err
	}

	return response.StatusCode != 204, nil
}

// CreateOrUpdateEnvironment creates an environment by its name (or id).
func (amc *UCPApplicationsManagementClient) CreateOrUpdateEnvironment(ctx context.Context, environmentNameOrID string, resource *corerpv20231001.EnvironmentResource) error {
	scope, name, err := amc.extractScopeAndName(environmentNameOrID)
	if err != nil {
		return err
	}

	client, err := amc.createEnvironmentClient(scope)
	if err != nil {
		return err
	}

	// See: https://github.com/radius-project/radius/issues/7597
	//
	// This is a workaround because the server can return invalid system data, which
	// fails to roundtrip when the client does a "GET -> modify -> PUT".
	resource.SystemData = nil

	_, err = client.CreateOrUpdate(ctx, name, *resource, &corerpv20231001.EnvironmentsClientCreateOrUpdateOptions{})
	if err != nil {
		return err
	}

	return nil

}

// DeleteEnvironment deletes an environment and all of its resources by its name (in the configured scope) or resource ID.
func (amc *UCPApplicationsManagementClient) DeleteEnvironment(ctx context.Context, environmentNameOrID string) (bool, error) {
	scope, name, err := amc.extractScopeAndName(environmentNameOrID)
	if err != nil {
		return false, err
	}

	applications, err := amc.ListApplicationsInEnvironment(ctx, name)
	if err != nil {
		return false, err
	}

	for _, application := range applications {
		_, err := amc.DeleteApplication(ctx, *application.ID, false)
		if err != nil {
			return false, err
		}
	}

	client, err := amc.createEnvironmentClient(scope)
	if err != nil {
		return false, err
	}

	// Capture the raw HTTP response so we can check the status code.
	var response *http.Response
	ctx = amc.captureResponse(ctx, &response)

	_, err = client.Delete(ctx, name, nil)
	if err != nil {
		return false, err
	}

	return response.StatusCode != 204, nil
}

// ListResourceGroups lists all resource groups in the configured scope.
func (amc *UCPApplicationsManagementClient) ListResourceGroups(ctx context.Context, planeName string) ([]ucpv20231001.ResourceGroupResource, error) {
	client, err := amc.createResourceGroupClient()
	if err != nil {
		return nil, err
	}

	results := []ucpv20231001.ResourceGroupResource{}
	pager := client.NewListPager(planeName, &ucpv20231001.ResourceGroupsClientListOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, resourceGroup := range page.Value {
			results = append(results, *resourceGroup)
		}
	}

	return results, nil
}

// GetResourceGroup retrieves a resource group by its name.
func (amc *UCPApplicationsManagementClient) GetResourceGroup(ctx context.Context, planeName string, resourceGroupName string) (ucpv20231001.ResourceGroupResource, error) {
	client, err := amc.createResourceGroupClient()
	if err != nil {
		return ucpv20231001.ResourceGroupResource{}, err
	}

	response, err := client.Get(ctx, planeName, resourceGroupName, &ucpv20231001.ResourceGroupsClientGetOptions{})
	if err != nil {
		return ucpv20231001.ResourceGroupResource{}, err
	}

	return response.ResourceGroupResource, nil
}

// CreateOrUpdateResourceGroup creates a resource group by its name.
func (amc *UCPApplicationsManagementClient) CreateOrUpdateResourceGroup(ctx context.Context, planeName string, resourceGroupName string, resourceGroup *ucpv20231001.ResourceGroupResource) error {
	client, err := amc.createResourceGroupClient()
	if err != nil {
		return err
	}

	// See: https://github.com/radius-project/radius/issues/7597
	//
	// This is a workaround because the server can return invalid system data, which
	// fails to roundtrip when the client does a "GET -> modify -> PUT".
	resourceGroup.SystemData = nil

	_, err = client.CreateOrUpdate(ctx, planeName, resourceGroupName, *resourceGroup, &ucpv20231001.ResourceGroupsClientCreateOrUpdateOptions{})
	if err != nil {
		return err
	}

	return nil
}

// DeleteResourceGroupRecord deletes the resource group record itself. It does not delete the
// resources in the group.
//
// The server does not reject this when the group still has contents: the UCP resource group route
// performs a plain synchronous delete with no child-resource guard. Deleting the record while its
// resources survive orphans them, and they stay unreachable until a group of the same name is
// recreated at that scope. Callers must therefore delete the contents first, must not call this if
// that failed, and must confirm the group is empty immediately beforehand -- the set they deleted
// was enumerated earlier and does not account for anything deployed into the group since.
//
// Deleting the contents is the caller's responsibility, because it has to happen in dependency
// order: a recipe-driven resource loads its environment, recipe pack and settings while it is being
// deleted, so those have to outlive it. The ordering lives in the `rad group delete` command, which
// enumerates the group once, uses that same set to prompt the user, deletes it in tiers, and
// re-enumerates the group before calling this method. See pkg/cli/cmd/deleteorder.go.
//
// Deleting a group that does not exist reports success without having deleted anything.
func (amc *UCPApplicationsManagementClient) DeleteResourceGroupRecord(ctx context.Context, planeName string, resourceGroupName string) (bool, error) {
	client, err := amc.createResourceGroupClient()
	if err != nil {
		return false, err
	}

	var response *http.Response
	ctx = amc.captureResponse(ctx, &response)

	_, err = client.Delete(ctx, planeName, resourceGroupName, &ucpv20231001.ResourceGroupsClientDeleteOptions{})
	if err != nil {
		return false, err
	}

	return response.StatusCode != 204, nil
}

// ListResourcesInResourceGroup lists all resources in a specific resource group.
//
// Unlike the inventory queries built on ListAllResourceTypesNames, this includes applications and
// environments, because they are records that live in the group.
//
// Errors are returned rather than skipped. This result drives `rad group delete`, where silently
// omitting a resource type means deleting the group while leaving its contents behind.
func (amc *UCPApplicationsManagementClient) ListResourcesInResourceGroup(ctx context.Context, planeName string, resourceGroupName string) ([]generated.GenericResource, error) {
	// First check if the resource group exists
	_, err := amc.GetResourceGroup(ctx, planeName, resourceGroupName)
	if err != nil {
		return nil, err
	}

	// Build the resource group scope
	groupScope := fmt.Sprintf("/planes/radius/%s/resourceGroups/%s", planeName, resourceGroupName)

	results := []generated.GenericResource{}
	resourceTypesList, err := amc.listResourceTypeNames(ctx, planeName, scopeExcludedResourceTypes)
	if err != nil {
		return nil, err
	}

	// Failures below are returned as ResourceEnumerationError rather than wrapped with %w. Callers
	// classify a 404 from this method as "the resource group does not exist", which only the
	// GetResourceGroup check above can establish. Letting a per-resource-type 404 reach the caller
	// as a 404 would turn an enumeration failure into a silent no-op that reports success while
	// the group and its contents survive. getAPIVersionForResourceType converts a provider 404
	// for the same reason.
	for _, resourceType := range resourceTypesList {
		// Create a client scoped to this resource group
		apiVersion, err := amc.getAPIVersionForResourceType(ctx, resourceType)
		if err != nil {
			return nil, NewResourceEnumerationError(resourceType, "failed to get API versions for resource type %q: %v", resourceType, err)
		}

		client, err := amc.getGenericClient(groupScope, resourceType, apiVersion, false)
		if err != nil {
			return nil, NewResourceEnumerationError(resourceType, "failed to create client for resource type %q: %v", resourceType, err)
		}

		pager := client.NewListByRootScopePager(&generated.GenericResourcesClientListByRootScopeOptions{})
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				return nil, NewResourceEnumerationError(resourceType, "failed to list resources of type %q: %v", resourceType, err)
			}

			for _, resource := range page.GenericResourcesList.Value {
				results = append(results, *resource)
			}
		}
	}

	return results, nil
}

// ListResourcesInResourceGroupFiltered lists resources in a resource group, optionally filtered by environment and/or application.
func (amc *UCPApplicationsManagementClient) ListResourcesInResourceGroupFiltered(ctx context.Context, planeName string, resourceGroupName string, environmentID string, applicationID string) ([]generated.GenericResource, error) {
	// First get all resources in the group
	resources, err := amc.ListResourcesInResourceGroup(ctx, planeName, resourceGroupName)
	if err != nil {
		return nil, err
	}

	// Apply filters if provided
	results := []generated.GenericResource{}
	for _, resource := range resources {
		// Check environment filter
		if environmentID != "" && !isResourceInEnvironment(resource, environmentID) {
			continue
		}

		// Check application filter
		if applicationID != "" && !isResourceInApplication(resource, applicationID) {
			continue
		}

		results = append(results, resource)
	}

	return results, nil
}

// ListResourcesOfTypeInResourceGroup lists resources of a specific type in a resource group.
func (amc *UCPApplicationsManagementClient) ListResourcesOfTypeInResourceGroup(ctx context.Context, planeName string, resourceGroupName string, resourceType string) ([]generated.GenericResource, error) {
	// Check if resource group exists first
	_, err := amc.GetResourceGroup(ctx, planeName, resourceGroupName)
	if err != nil {
		return nil, err
	}

	// Build the resource group scope
	groupScope := fmt.Sprintf("/planes/radius/%s/resourceGroups/%s", planeName, resourceGroupName)

	// Get API versions for the resource type
	apiVersion, err := amc.getAPIVersionForResourceType(ctx, resourceType)
	if err != nil {
		return nil, err
	}

	client, err := amc.getGenericClient(groupScope, resourceType, apiVersion, false)
	if err != nil {
		return nil, err
	}

	results := []generated.GenericResource{}
	pager := client.NewListByRootScopePager(&generated.GenericResourcesClientListByRootScopeOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, resource := range page.GenericResourcesList.Value {
			results = append(results, *resource)
		}
	}

	return results, nil
}

// ListResourcesOfTypeInResourceGroupFiltered lists resources of a specific type in a resource group, optionally filtered by environment and/or application.
func (amc *UCPApplicationsManagementClient) ListResourcesOfTypeInResourceGroupFiltered(ctx context.Context, planeName string, resourceGroupName string, resourceType string, environmentID string, applicationID string) ([]generated.GenericResource, error) {
	// First get all resources of the type in the group
	resources, err := amc.ListResourcesOfTypeInResourceGroup(ctx, planeName, resourceGroupName, resourceType)
	if err != nil {
		return nil, err
	}

	// Apply filters if provided
	results := []generated.GenericResource{}
	for _, resource := range resources {
		// Check environment filter
		if environmentID != "" && !isResourceInEnvironment(resource, environmentID) {
			continue
		}

		// Check application filter
		if applicationID != "" && !isResourceInApplication(resource, applicationID) {
			continue
		}

		results = append(results, resource)
	}

	return results, nil
}

// ListResourceProviders lists all resource providers in the configured plane.
func (amc *UCPApplicationsManagementClient) ListResourceProviders(ctx context.Context, planeName string) ([]ucpv20231001.ResourceProviderResource, error) {
	client, err := amc.createResourceProviderClient()
	if err != nil {
		return nil, err
	}

	results := []ucpv20231001.ResourceProviderResource{}
	pager := client.NewListPager(planeName, &ucpv20231001.ResourceProvidersClientListOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, resourceProvider := range page.Value {
			results = append(results, *resourceProvider)
		}
	}

	return results, nil
}

// GetResourceProvider gets the resource provider with the specified name in the configured scope.
func (amc *UCPApplicationsManagementClient) GetResourceProvider(ctx context.Context, planeName string, resourceProviderName string) (ucpv20231001.ResourceProviderResource, error) {
	client, err := amc.createResourceProviderClient()
	if err != nil {
		return ucpv20231001.ResourceProviderResource{}, err
	}

	response, err := client.Get(ctx, planeName, resourceProviderName, &ucpv20231001.ResourceProvidersClientGetOptions{})
	if err != nil {
		return ucpv20231001.ResourceProviderResource{}, err
	}

	return response.ResourceProviderResource, nil
}

// CreateOrUpdateResourceProvider creates or updates a resource provider in the configured scope.
func (amc *UCPApplicationsManagementClient) CreateOrUpdateResourceProvider(ctx context.Context, planeName string, resourceProviderName string, resource *ucpv20231001.ResourceProviderResource) (ucpv20231001.ResourceProviderResource, error) {
	client, err := amc.createResourceProviderClient()
	if err != nil {
		return ucpv20231001.ResourceProviderResource{}, err
	}

	poller, err := client.BeginCreateOrUpdate(ctx, planeName, resourceProviderName, *resource, &ucpv20231001.ResourceProvidersClientBeginCreateOrUpdateOptions{})
	if err != nil {
		return ucpv20231001.ResourceProviderResource{}, err
	}

	response, err := poller.PollUntilDone(ctx, nil)
	if err != nil {
		return ucpv20231001.ResourceProviderResource{}, err
	}

	return response.ResourceProviderResource, nil
}

// DeleteResourceProvider deletes a resource provider in the configured scope.
func (amc *UCPApplicationsManagementClient) DeleteResourceProvider(ctx context.Context, planeName string, resourceProviderName string) (bool, error) {
	client, err := amc.createResourceProviderClient()
	if err != nil {
		return false, err
	}

	var response *http.Response
	ctx = amc.captureResponse(ctx, &response)

	poller, err := client.BeginDelete(ctx, planeName, resourceProviderName, &ucpv20231001.ResourceProvidersClientBeginDeleteOptions{})
	if err != nil {
		return false, err
	}

	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil {
		return false, err
	}

	return response.StatusCode != 204, nil
}

// ListResourceProviderSummaries lists all resource provider summaries in the configured scope.
func (amc *UCPApplicationsManagementClient) ListResourceProviderSummaries(ctx context.Context, planeName string) ([]ucpv20231001.ResourceProviderSummary, error) {
	client, err := amc.createResourceProviderClient()
	if err != nil {
		return nil, err
	}

	results := []ucpv20231001.ResourceProviderSummary{}
	pager := client.NewListProviderSummariesPager(planeName, &ucpv20231001.ResourceProvidersClientListProviderSummariesOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, summary := range page.Value {
			results = append(results, *summary)
		}
	}

	return results, nil
}

// GetResourceProvider gets the resource provider summary with the specified name in the configured scope.
func (amc *UCPApplicationsManagementClient) GetResourceProviderSummary(ctx context.Context, planeName string, resourceProviderName string) (ucpv20231001.ResourceProviderSummary, error) {
	client, err := amc.createResourceProviderClient()
	if err != nil {
		return ucpv20231001.ResourceProviderSummary{}, err
	}

	response, err := client.GetProviderSummary(ctx, planeName, resourceProviderName, &ucpv20231001.ResourceProvidersClientGetProviderSummaryOptions{})
	if err != nil {
		return ucpv20231001.ResourceProviderSummary{}, err
	}

	return response.ResourceProviderSummary, nil
}

// inventoryExcludedResourceTypes are the types omitted from deployed-resource inventory and
// application-graph queries. In those queries applications and environments are the containers
// being described rather than members of the result, and deployment records are engine bookkeeping
// rather than user resources.
//
// This set is deliberately narrower than it looks: it must not be used for queries that ask which
// resource records exist in a scope. See scopeExcludedResourceTypes.
//
// Lowercase is used to avoid case sensitivity issues.
var inventoryExcludedResourceTypes = []string{
	"microsoft.resources/deployments", // Internal deployment metadata, not a user resource
	"radius.core/environments",
	"radius.core/applications",
}

// scopeExcludedResourceTypes are the types omitted when enumerating the resource records that live
// in a scope, such as a resource group. Applications and environments are records in their own
// right and must be included: a group containing only those is not empty, and deleting the group
// without deleting them orphans them.
//
// Lowercase is used to avoid case sensitivity issues.
var scopeExcludedResourceTypes = []string{
	"microsoft.resources/deployments", // Internal deployment metadata, not a user resource
}

// ListAllResourceTypesNames lists the names of all resource types in all resource providers in the configured plane.
//
// The result omits applications and environments, so it answers "what has been deployed" rather
// than "what records exist". Callers enumerating the contents of a scope want the latter and must
// not use this method.
func (amc *UCPApplicationsManagementClient) ListAllResourceTypesNames(ctx context.Context, planeName string) ([]string, error) {
	return amc.listResourceTypeNames(ctx, planeName, inventoryExcludedResourceTypes)
}

// ListAllResourceTypesAPIVersions returns the API version to use for each resource type that
// ListAllResourceTypesNames returns, keyed by type name. The version is empty if the type has none.
func (amc *UCPApplicationsManagementClient) ListAllResourceTypesAPIVersions(ctx context.Context, planeName string) (map[string]string, error) {
	return amc.listResourceTypeAPIVersions(ctx, planeName, inventoryExcludedResourceTypes)
}

// listResourceTypeNames lists the names of all resource types in all resource providers in the
// given plane, omitting the supplied types. Exclusions are compared case-insensitively and must be
// supplied in lowercase.
func (amc *UCPApplicationsManagementClient) listResourceTypeNames(ctx context.Context, planeName string, excludedResourceTypesList []string) ([]string, error) {
	apiVersions, err := amc.listResourceTypeAPIVersions(ctx, planeName, excludedResourceTypesList)
	if err != nil {
		return nil, err
	}

	return sortedResourceTypes(apiVersions), nil
}

// sortedResourceTypes returns the resource type names in apiVersions in sorted order, so that
// listings and the resources they return are in the same order on each call.
func sortedResourceTypes(apiVersions map[string]string) []string {
	resourceTypes := maps.Keys(apiVersions)
	slices.Sort(resourceTypes)
	return resourceTypes
}

// listResourceTypeAPIVersions maps the name of each resource type in the given plane to the API
// version to use for it, omitting the supplied types. Exclusions are compared case-insensitively
// and must be supplied in lowercase.
func (amc *UCPApplicationsManagementClient) listResourceTypeAPIVersions(ctx context.Context, planeName string, excludedResourceTypesList []string) (map[string]string, error) {
	resourceProviderSummaries, err := amc.ListResourceProviderSummaries(ctx, planeName)
	if err != nil {
		return nil, fmt.Errorf("failed to list resource provider summaries: %v", err)
	}

	apiVersions := map[string]string{}
	for _, resourceProvider := range resourceProviderSummaries {
		resourceProviderName := *resourceProvider.Name
		for typeName, summary := range resourceProvider.ResourceTypes {
			fullResourceName := resourceProviderName + "/" + typeName
			if !slices.Contains(excludedResourceTypesList, strings.ToLower(fullResourceName)) {
				apiVersions[fullResourceName] = apiVersionFromSummary(summary)
			}
		}
	}

	return apiVersions, nil
}

// ListResourcesInApplication lists all resources in a given application in the configured scope.
// Names are qualified as Applications.Core applications; pass a full resource ID for other application types.
func (amc *UCPApplicationsManagementClient) ListResourcesInApplication(ctx context.Context, applicationNameOrID string) ([]generated.GenericResource, error) {
	applicationID, err := amc.fullyQualifyID(applicationNameOrID, "Applications.Core/applications")
	if err != nil {
		return nil, err
	}

	return amc.listResourcesOfAllTypes(ctx, func(resource generated.GenericResource) bool {
		return isResourceInApplication(resource, applicationID)
	})
}

// ListResourcesInEnvironment lists all resources in a given environment in the configured scope.
// Names are qualified as Applications.Core environments; pass a full resource ID for other environment types.
func (amc *UCPApplicationsManagementClient) ListResourcesInEnvironment(ctx context.Context, environmentNameOrID string) ([]generated.GenericResource, error) {
	environmentID, err := amc.fullyQualifyID(environmentNameOrID, "Applications.Core/environments")
	if err != nil {
		return nil, err
	}

	return amc.listResourcesOfAllTypes(ctx, func(resource generated.GenericResource) bool {
		return isResourceInEnvironment(resource, environmentID)
	})
}

// listResourcesOfAllTypes lists all resources in the configured scope for which include returns true.
//
// A 404 before any other failure still ends the listing and is returned as is: callers read it as
// "the scope does not exist". Any other per-type failure does not stop the remaining types, and
// after one, a 404 is recorded as another failure so it cannot hide the earlier ones. The resources that were
// listed are returned together with a ResourceEnumerationError for each failed type, joined into
// one error. That error is never a 404, so callers that delete what they list still stop instead
// of acting on an incomplete listing, while callers that only display can show the partial result.
func (amc *UCPApplicationsManagementClient) listResourcesOfAllTypes(ctx context.Context, include func(generated.GenericResource) bool) ([]generated.GenericResource, error) {
	apiVersions, err := amc.ListAllResourceTypesAPIVersions(ctx, "local")
	if err != nil {
		return nil, err
	}

	results := []generated.GenericResource{}
	var failures []error
	for _, resourceType := range sortedResourceTypes(apiVersions) {
		resources, err := amc.listResourcesOfTypeAtAPIVersion(ctx, resourceType, apiVersions[resourceType])
		if Is404Error(err) && len(failures) == 0 {
			return nil, err
		} else if err != nil {
			failures = append(failures, NewResourceEnumerationError(resourceType, "failed to list resources of type %q: %v", resourceType, err))
			continue
		}

		for _, resource := range resources {
			if include(resource) {
				results = append(results, resource)
			}
		}
	}

	return results, errors.Join(failures...)
}

// ListResourcesInEnvironmentOrApplications lists the resources that belong to the given environment
// or to any of the given applications, without duplicates.
//
// This produces the same set as merging ListResourcesInEnvironment with ListResourcesInApplication
// for each application, but enumerates each resource type once rather than once per application.
// The per-type listing returns every resource of that type in the scope and both membership checks
// run client side, so repeating the listing per application re-fetches identical data.
func (amc *UCPApplicationsManagementClient) ListResourcesInEnvironmentOrApplications(ctx context.Context, environmentNameOrID string, applicationNameOrIDs []string) ([]generated.GenericResource, error) {
	environmentID, err := amc.fullyQualifyID(environmentNameOrID, "Applications.Core/environments")
	if err != nil {
		return nil, err
	}

	applicationIDs := make([]string, 0, len(applicationNameOrIDs))
	for _, applicationNameOrID := range applicationNameOrIDs {
		applicationID, err := amc.fullyQualifyID(applicationNameOrID, "Applications.Core/applications")
		if err != nil {
			return nil, err
		}

		applicationIDs = append(applicationIDs, applicationID)
	}

	return amc.listResourcesOfAllTypes(ctx, func(resource generated.GenericResource) bool {
		return isResourceInEnvironmentOrApplications(resource, environmentID, applicationIDs)
	})
}

// ListResourcesInPlane lists the resources in every resource group of the plane that contains the
// configured scope. It skips the same types as ListAllResourceTypesNames and makes one list call
// per resource type.
func (amc *UCPApplicationsManagementClient) ListResourcesInPlane(ctx context.Context) ([]generated.GenericResource, error) {
	scope, err := resources.ParseScope(amc.RootScope)
	if err != nil {
		return nil, err
	}

	// The configured scope is usually a resource group, but may already be a plane.
	if scope.FindScope(resources_radius.ScopeResourceGroups) != "" {
		scope = scope.Truncate()
	}

	resourceTypesList, err := amc.ListAllResourceTypesNames(ctx, "local")
	if err != nil {
		return nil, err
	}

	results := []generated.GenericResource{}
	for _, resourceType := range resourceTypesList {
		apiVersion, err := amc.getAPIVersionForResourceType(ctx, resourceType)
		if err != nil {
			return nil, fmt.Errorf("failed to get API versions for resource type %q: %w", resourceType, err)
		}

		client, err := amc.getGenericClient(scope.String(), resourceType, apiVersion, false)
		if err != nil {
			return nil, err
		}

		pager := client.NewListByRootScopePager(&generated.GenericResourcesClientListByRootScopeOptions{})
		for pager.More() {
			page, err := pager.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to list resources of type %q: %w", resourceType, err)
			}

			for _, resource := range page.Value {
				results = append(results, *resource)
			}
		}
	}

	return results, nil
}

// isResourceInEnvironmentOrApplications reports whether the resource belongs to the given
// environment or to any of the given applications. A resource is appended at most once by the
// caller, so the two directions cannot produce duplicates.
func isResourceInEnvironmentOrApplications(resource generated.GenericResource, environmentID string, applicationIDs []string) bool {
	if isResourceInEnvironment(resource, environmentID) {
		return true
	}

	for _, applicationID := range applicationIDs {
		if isResourceInApplication(resource, applicationID) {
			return true
		}
	}

	return false
}

// CreateOrUpdateResourceType creates or updates a resource type in the configured plane.
func (amc *UCPApplicationsManagementClient) CreateOrUpdateResourceType(ctx context.Context, planeName string, resourceProviderName string, resourceTypeName string, resource *ucpv20231001.ResourceTypeResource) (ucpv20231001.ResourceTypeResource, error) {
	client, err := amc.createResourceTypeClient()
	if err != nil {
		return ucpv20231001.ResourceTypeResource{}, err
	}

	poller, err := client.BeginCreateOrUpdate(ctx, planeName, resourceProviderName, resourceTypeName, *resource, &ucpv20231001.ResourceTypesClientBeginCreateOrUpdateOptions{})
	if err != nil {
		return ucpv20231001.ResourceTypeResource{}, err
	}

	response, err := poller.PollUntilDone(ctx, nil)
	if err != nil {
		return ucpv20231001.ResourceTypeResource{}, err
	}

	return response.ResourceTypeResource, nil
}

// DeleteResourceType deletes a resource type in the configured plane.
func (amc *UCPApplicationsManagementClient) DeleteResourceType(ctx context.Context, planeName string, resourceProviderName string, resourceTypeName string) (bool, error) {
	client, err := amc.createResourceTypeClient()
	if err != nil {
		return false, err
	}

	var response *http.Response
	ctx = amc.captureResponse(ctx, &response)

	poller, err := client.BeginDelete(ctx, planeName, resourceProviderName, resourceTypeName, &ucpv20231001.ResourceTypesClientBeginDeleteOptions{})
	if err != nil {
		return false, err
	}

	_, err = poller.PollUntilDone(ctx, nil)
	if err != nil {
		return false, err
	}

	return response.StatusCode != 204, nil
}

// CreateOrUpdateAPIVersion creates or updates an API version in the configured scope.
func (amc *UCPApplicationsManagementClient) CreateOrUpdateAPIVersion(ctx context.Context, planeName string, resourceProviderName string, resourceTypeName string, apiVersionName string, resource *ucpv20231001.APIVersionResource) (ucpv20231001.APIVersionResource, error) {
	client, err := amc.createAPIVersionClient()
	if err != nil {
		return ucpv20231001.APIVersionResource{}, err
	}

	poller, err := client.BeginCreateOrUpdate(ctx, planeName, resourceProviderName, resourceTypeName, apiVersionName, *resource, &ucpv20231001.APIVersionsClientBeginCreateOrUpdateOptions{})
	if err != nil {
		return ucpv20231001.APIVersionResource{}, err
	}

	response, err := poller.PollUntilDone(ctx, nil)
	if err != nil {
		return ucpv20231001.APIVersionResource{}, err
	}

	return response.APIVersionResource, nil
}

// CreateOrUpdateLocation creates or updates a resource provider location in the configured scope.
func (amc *UCPApplicationsManagementClient) CreateOrUpdateLocation(ctx context.Context, planeName string, resourceProviderName string, locationName string, resource *ucpv20231001.LocationResource) (ucpv20231001.LocationResource, error) {
	client, err := amc.createLocationClient()
	if err != nil {
		return ucpv20231001.LocationResource{}, err
	}

	poller, err := client.BeginCreateOrUpdate(ctx, planeName, resourceProviderName, locationName, *resource, &ucpv20231001.LocationsClientBeginCreateOrUpdateOptions{})
	if err != nil {
		return ucpv20231001.LocationResource{}, err
	}

	response, err := poller.PollUntilDone(ctx, nil)
	if err != nil {
		return ucpv20231001.LocationResource{}, err
	}

	return response.LocationResource, nil
}

// createApplicationClient creates an application resource client for the specified scope.
// When no applicationResourceClientFactory is configured and force is true, a per-call policy is added
// that appends force=true to the request URL query string.
func (amc *UCPApplicationsManagementClient) createApplicationClient(scope string, force ...bool) (applicationResourceClient, error) {
	if amc.applicationResourceClientFactory != nil {
		return amc.applicationResourceClientFactory(scope)
	}

	forceEnabled := len(force) > 0 && force[0]
	clientOptions := amc.ClientOptions
	if forceEnabled {
		opts := clientv2.WithForceDelete(*amc.ClientOptions)
		clientOptions = &opts
	}

	// Generated client doesn't like the leading '/' in the scope.
	scope = strings.TrimPrefix(scope, resources.SegmentSeparator)
	inner, err := corerpv20231001.NewApplicationsClient(&aztoken.AnonymousCredential{}, clientOptions)
	if err != nil {
		return nil, err
	}
	return &scopedApplicationsClient{inner: inner, scope: scope}, nil
}

func (amc *UCPApplicationsManagementClient) createRecipePackClient(scope string) (recipePackResourceClient, error) {
	if amc.recipePackResourceClientFactory != nil {
		return amc.recipePackResourceClientFactory(scope)
	}
	inner, err := corerpv20250801.NewRecipePacksClient(&aztoken.AnonymousCredential{}, amc.ClientOptions)
	if err != nil {
		return nil, err
	}
	return &scopedRecipePacksClient{inner: inner, scope: strings.TrimPrefix(scope, resources.SegmentSeparator)}, nil
}

func (amc *UCPApplicationsManagementClient) createEnvironmentClient(scope string) (environmentResourceClient, error) {
	if amc.environmentResourceClientFactory != nil {
		return amc.environmentResourceClientFactory(scope)
	}
	// Generated client doesn't like the leading '/' in the scope.
	inner, err := corerpv20231001.NewEnvironmentsClient(&aztoken.AnonymousCredential{}, amc.ClientOptions)
	if err != nil {
		return nil, err
	}
	return &scopedEnvironmentsClient{inner: inner, scope: strings.TrimPrefix(scope, resources.SegmentSeparator)}, nil
}

func (amc *UCPApplicationsManagementClient) createRadiusCoreEnvironmentClient(scope string) (radiusCoreEnvironmentResourceClient, error) {
	if amc.radiusCoreEnvironmentResourceClientFactory != nil {
		return amc.radiusCoreEnvironmentResourceClientFactory(scope)
	}
	// Generated client doesn't like the leading '/' in the scope.
	inner, err := corerpv20250801.NewEnvironmentsClient(&aztoken.AnonymousCredential{}, amc.ClientOptions)
	if err != nil {
		return nil, err
	}
	return &scopedRadiusCoreEnvironmentsClient{inner: inner, scope: strings.TrimPrefix(scope, resources.SegmentSeparator)}, nil
}

func (amc *UCPApplicationsManagementClient) createResourceGroupClient() (resourceGroupClient, error) {
	if amc.resourceGroupClientFactory == nil {
		return ucpv20231001.NewResourceGroupsClient(&aztoken.AnonymousCredential{}, amc.ClientOptions)
	}

	return amc.resourceGroupClientFactory()
}

func (amc *UCPApplicationsManagementClient) createResourceProviderClient() (resourceProviderClient, error) {
	if amc.resourceProviderClientFactory == nil {
		return ucpv20231001.NewResourceProvidersClient(&aztoken.AnonymousCredential{}, amc.ClientOptions)
	}

	return amc.resourceProviderClientFactory()
}

func (amc *UCPApplicationsManagementClient) createResourceTypeClient() (resourceTypeClient, error) {
	if amc.resourceTypeClientFactory == nil {
		return ucpv20231001.NewResourceTypesClient(&aztoken.AnonymousCredential{}, amc.ClientOptions)
	}

	return amc.resourceTypeClientFactory()
}

func (amc *UCPApplicationsManagementClient) createAPIVersionClient() (apiVersionClient, error) {
	if amc.apiVersionClientFactory == nil {
		return ucpv20231001.NewAPIVersionsClient(&aztoken.AnonymousCredential{}, amc.ClientOptions)
	}

	return amc.apiVersionClientFactory()
}

func (amc *UCPApplicationsManagementClient) createLocationClient() (locationClient, error) {
	if amc.locationClientFactory == nil {
		return ucpv20231001.NewLocationsClient(&aztoken.AnonymousCredential{}, amc.ClientOptions)
	}

	return amc.locationClientFactory()
}

func (amc *UCPApplicationsManagementClient) extractScopeAndName(nameOrID string) (string, string, error) {
	if strings.HasPrefix(nameOrID, resources.SegmentSeparator) {
		// Treat this as a resource id.
		id, err := resources.ParseResource(nameOrID)
		if err != nil {
			return "", "", err
		}

		return id.RootScope(), id.Name(), nil
	}

	// Treat this as a resource name
	return amc.RootScope, nameOrID, nil
}

func (amc *UCPApplicationsManagementClient) fullyQualifyID(nameOrID string, resourceType string) (string, error) {
	if strings.HasPrefix(nameOrID, resources.SegmentSeparator) {
		// Treat this as a resource id.
		id, err := resources.ParseResource(nameOrID)
		if err != nil {
			return "", err
		}

		return id.String(), nil
	}

	// Treat this as a resource name
	return amc.RootScope + "/providers/" + resourceType + "/" + nameOrID, nil
}

func isResourceInApplication(resource generated.GenericResource, applicationID string) bool {
	obj, found := resource.Properties["application"]
	// A resource may not have an application associated with it.
	if !found {
		return false
	}

	associatedAppId, ok := obj.(string)
	if !ok || associatedAppId == "" {
		return false
	}

	if strings.EqualFold(associatedAppId, applicationID) {
		return true
	}

	return false
}

func isResourceInEnvironment(resource generated.GenericResource, environmentID string) bool {
	obj, found := resource.Properties["environment"]
	// A resource may not have an environment associated with it.
	if !found {
		return false
	}

	associatedEnvId, ok := obj.(string)
	if !ok || associatedEnvId == "" {
		return false
	}

	if strings.EqualFold(associatedEnvId, environmentID) {
		return true
	}

	return false
}

func (amc *UCPApplicationsManagementClient) captureResponse(ctx context.Context, response **http.Response) context.Context {
	if amc.capture == nil {
		return policy.WithCaptureResponse(ctx, response)
	}

	return amc.capture(ctx, response)
}

// getAPIVersionForResourceType resolves the API version to use for a given resource type in the
// configured scope. It prefers the resource provider's declared default API version and falls back
// to the lowest advertised version when no default is set. It returns an empty version when the
// resource type advertises none, which leaves the caller on the generated client's default.
func (amc *UCPApplicationsManagementClient) getAPIVersionForResourceType(ctx context.Context, resourceType string) (string, error) {
	provider, _, _ := strings.Cut(resourceType, "/")
	summary, err := amc.GetResourceProviderSummary(ctx, "local", provider)
	if err != nil {
		if clientv2.Is404Error(err) {
			return "", fmt.Errorf("resource provider %q not found in the configured scope", provider)
		}
		return "", err
	}

	resType := strings.Split(resourceType, "/")[1]
	resourceTypeSummary, ok := summary.ResourceTypes[resType]
	if !ok {
		// Resource type names are case-insensitive, so fall back to a case-insensitive match.
		for name, rts := range summary.ResourceTypes {
			if strings.EqualFold(name, resType) {
				resourceTypeSummary, ok = rts, true
				break
			}
		}
	}
	if !ok {
		return "", fmt.Errorf("resource type %q not found in the resource provider %q", resType, provider)
	}

	return apiVersionFromSummary(resourceTypeSummary), nil
}

// apiVersionFromSummary picks the API version to use for a resource type from its summary.
func apiVersionFromSummary(resourceTypeSummary *ucpv20231001.ResourceProviderSummaryResourceType) string {
	if resourceTypeSummary == nil {
		return ""
	}

	// Prefer the API version the resource provider declares as its default. Resource types may
	// advertise several versions, and map iteration order is not stable, so falling straight
	// through to an arbitrary key would pick a different version from one call to the next.
	if resourceTypeSummary.DefaultAPIVersion != nil && *resourceTypeSummary.DefaultAPIVersion != "" {
		return *resourceTypeSummary.DefaultAPIVersion
	}

	apiVersions := maps.Keys(resourceTypeSummary.APIVersions)
	if len(apiVersions) == 0 {
		return ""
	}

	// No default is declared, so sort to keep the choice stable across invocations.
	slices.Sort(apiVersions)

	return apiVersions[0]
}

// getGenericClient returns a generic resource client for the specified scope and resource type
// using the supplied API version.
// When no genericResourceClientFactory is configured and force is true, a per-call policy is added
// that appends force=true to the request URL query string. This is used for force-deleting resources
// that are in a non-terminal provisioning state. Factory-based configurations (used in tests) bypass
// the force policy since mock clients do not exercise the HTTP pipeline.
func (amc *UCPApplicationsManagementClient) getGenericClient(scope, resourceType string, apiVersion string, force bool) (client genericResourceClient, err error) {
	// Radius.Core resources require a specific API version.
	// Eventually version 2023-10-01-preview will be removed along with Applications.Core resources.
	// Then we will not need this special case.
	if isRadiusCoreType(resourceType) {
		apiVersion = radiusCoreAPIVersion
	}

	if amc.genericResourceClientFactory != nil {
		return amc.genericResourceClientFactory(scope, resourceType)
	}

	clientOptions := *amc.ClientOptions

	if force {
		clientOptions = clientv2.WithForceDelete(clientOptions)
	}

	if apiVersion != "" {
		clientOptions.APIVersion = apiVersion
	}

	return generated.NewGenericResourcesClient(resourceType, strings.TrimPrefix(scope, resources.SegmentSeparator), &aztoken.AnonymousCredential{}, &clientOptions)
}

// radiusCoreAPIVersion is the only API version Radius.Core resource types are served at. Every
// client path that handles these types must pin it, because the generic client otherwise falls
// back to the default 2023-10-01-preview and the server rejects the request.
const radiusCoreAPIVersion = "2025-08-01-preview"

// isRadiusCoreType reports whether resourceType belongs to the Radius.Core namespace, ignoring case.
func isRadiusCoreType(resourceType string) bool {
	namespace, _, _ := strings.Cut(resourceType, "/")
	return strings.EqualFold(namespace, "Radius.Core")
}

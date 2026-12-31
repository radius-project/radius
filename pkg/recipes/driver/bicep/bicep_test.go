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

package bicep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments/v3"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/uuid"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	corerp_datamodel "github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/portableresources/processors"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/driver"
	"github.com/radius-project/radius/pkg/recipes/kubernetes/clusteraccess"
	"github.com/radius-project/radius/pkg/recipes/recipecontext"
	recipes_util "github.com/radius-project/radius/pkg/recipes/util"
	"github.com/radius-project/radius/pkg/rp/util"
	"github.com/radius-project/radius/pkg/rp/util/registrytest"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	clients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_kubernetes "github.com/radius-project/radius/pkg/ucp/resources/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"oras.land/oras-go/v2/registry/remote/auth"
)

type deploymentClientSpy struct {
	clients.ResourceDeploymentsClient
	createOrUpdateCalls int
	deployment          clients.Deployment
	response            *clients.ClientCreateOrUpdateResponse
	pollErr             error
	getResponse         clients.ClientCreateOrUpdateResponse
	getErr              error
	getCalls            int
	deploymentID        string
	createErr           error
	createCtx           context.Context
	// earlier holds the GET results of earlier deployments, keyed by deployment ID.
	earlier map[string]deploymentGet
}

type deploymentGet struct {
	properties *armdeployments.DeploymentPropertiesExtended
	err        error
}

type deploymentPollerStub struct {
	clients.Poller[clients.ClientCreateOrUpdateResponse]
	response clients.ClientCreateOrUpdateResponse
	err      error
}

func (p *deploymentPollerStub) PollUntilDone(context.Context, *clients.PollUntilDoneOptions) (clients.ClientCreateOrUpdateResponse, error) {
	return p.response, p.err
}

type clusterAccessResolverStub struct {
	config                *rest.Config
	err                   error
	receivedConfiguration *recipes.Configuration
	resolveCalls          int
}

func (s *clusterAccessResolverStub) Resolve(_ context.Context, configuration *recipes.Configuration) (*rest.Config, error) {
	s.resolveCalls++
	s.receivedConfiguration = configuration
	return s.config, s.err
}

func (s *clusterAccessResolverStub) ResolveKubeconfigSource(context.Context, *recipes.Configuration) (clusteraccess.KubeconfigSource, error) {
	return clusteraccess.KubeconfigSource{}, errors.New("unexpected ResolveKubeconfigSource call")
}

func (s *deploymentClientSpy) CreateOrUpdate(ctx context.Context, deployment clients.Deployment, deploymentID, _ string) (clients.Poller[clients.ClientCreateOrUpdateResponse], error) {
	s.createOrUpdateCalls++
	s.createCtx = ctx
	s.deployment = deployment
	s.deploymentID = deploymentID
	if s.createErr != nil {
		return nil, s.createErr
	}
	if s.response != nil {
		return &deploymentPollerStub{response: *s.response, err: s.pollErr}, nil
	}
	return nil, errors.New("unexpected deployment")
}

func (s *deploymentClientSpy) Get(_ context.Context, deploymentID, _ string) (clients.ClientCreateOrUpdateResponse, error) {
	if earlier, ok := s.earlier[deploymentID]; ok {
		return clients.ClientCreateOrUpdateResponse{Properties: earlier.properties}, earlier.err
	}
	s.getCalls++
	if deploymentID != s.deploymentID {
		return clients.ClientCreateOrUpdateResponse{}, fmt.Errorf("unexpected deployment ID %q", deploymentID)
	}
	return s.getResponse, s.getErr
}

func Test_Bicep_Execute_PartialDeploymentCleanup(t *testing.T) {
	const resourceID = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.ContainerInstance/ngroups/test-group"
	for _, tt := range []struct {
		name             string
		properties       *armdeployments.DeploymentPropertiesExtended
		getErr           error
		transportFailure bool
		pending          bool
		resources        []string
	}{
		{name: "failed PUT retains owned target", properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateFailed),
			OutputResources:   []*armdeployments.ResourceReference{{ID: new(resourceID)}},
			Outputs:           map[string]any{"password": "do-not-persist"},
		}, resources: []string{resourceID}},
		{name: "canceled deployment", properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateCanceled), OutputResources: []*armdeployments.ResourceReference{{ID: new(resourceID)}},
		}, resources: []string{resourceID}},
		{name: "polling transport failure after success", properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateSucceeded), OutputResources: []*armdeployments.ResourceReference{{ID: new(resourceID)}},
		}, transportFailure: true, resources: []string{resourceID}},
		{name: "explicit empty inventory", properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateFailed), OutputResources: []*armdeployments.ResourceReference{},
		}, resources: []string{}},
		{name: "GET fails", getErr: errors.New("inventory unavailable"), pending: true},
		{name: "missing properties", pending: true},
		{name: "missing inventory", properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateFailed),
		}, pending: true},
		{name: "missing state", properties: &armdeployments.DeploymentPropertiesExtended{
			OutputResources: []*armdeployments.ResourceReference{},
		}, pending: true},
		{name: "operation still active", properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateRunning), OutputResources: []*armdeployments.ResourceReference{{ID: new(resourceID)}},
		}, pending: true},
		{name: "invalid inventory entry", properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateFailed), OutputResources: []*armdeployments.ResourceReference{{ID: new(resourceID)}, {ID: new("invalid")}},
		}, pending: true},
		{name: "nil inventory entry", properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateFailed), OutputResources: []*armdeployments.ResourceReference{nil},
		}, pending: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := registrytest.NewFakeRegistryServer(t)
			t.Cleanup(ts.CloseServer)
			const failureMessage = "container group is transitioning"
			var pollErr error = &azcore.ResponseError{
				ErrorCode: "ContainerGroupTransitioning", StatusCode: http.StatusOK,
				RawResponse: &http.Response{Body: io.NopCloser(strings.NewReader(`{"error":{"code":"ContainerGroupTransitioning","message":"` + failureMessage + `"}}`))},
			}
			if tt.transportFailure {
				pollErr = errors.New(failureMessage)
			}
			deploymentClient := &deploymentClientSpy{
				response:    &clients.ClientCreateOrUpdateResponse{},
				pollErr:     pollErr,
				getResponse: clients.ClientCreateOrUpdateResponse{Properties: tt.properties},
				getErr:      tt.getErr,
			}
			d, resourceClient, _, _ := setupDeleteInputs(t)
			d.DeploymentClient = deploymentClient
			d.RegistryClient = ts.TestServer.Client()
			var diagnostic map[string]any
			logger := funcr.NewJSON(func(line string) {
				if strings.Contains(line, "Bicep recipe deployment failed") {
					require.NotContains(t, line, failureMessage)
					require.NoError(t, json.Unmarshal([]byte(line), &diagnostic))
				}
			}, funcr.Options{})
			output, err := d.Execute(logr.NewContext(t.Context(), logger), driver.ExecuteOptions{
				Recipe: recipes.ResourceMetadata{
					Name:          "test-resource",
					ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/test-resource",
					EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
				},
				Definition: recipes.EnvironmentDefinition{Name: "test-recipe", TemplatePath: ts.TestImageURL},
			})
			var recipeErr *recipes.RecipeError
			require.ErrorAs(t, err, &recipeErr)
			require.Equal(t, recipes.RecipeDeploymentFailed, recipeErr.ErrorDetails.Code)
			require.Equal(t, recipes_util.ExecutionError, recipeErr.DeploymentStatus)
			require.Equal(t, deploymentClient.deploymentID, diagnostic["deploymentId"])
			require.Equal(t, "poll", diagnostic["stage"])
			if tt.transportFailure {
				require.Empty(t, recipeErr.ErrorDetails.Details)
				require.EqualValues(t, 0, diagnostic["statusCode"])
				require.Equal(t, "", diagnostic["errorCode"])
			} else {
				require.Equal(t, "ContainerGroupTransitioning", recipeErr.ErrorDetails.Details[0].Code)
				require.EqualValues(t, http.StatusOK, diagnostic["statusCode"])
				require.Equal(t, "ContainerGroupTransitioning", diagnostic["errorCode"])
			}
			require.NotNil(t, output)
			require.Equal(t, tt.resources, output.Resources)
			require.Empty(t, output.Values)
			require.Empty(t, output.Secrets)
			require.Equal(t, 1, deploymentClient.getCalls)

			deleteOptions := driver.DeleteOptions{}
			if tt.pending {
				require.Equal(t, deploymentClient.deploymentID, output.PendingDeploymentID)
				deleteOptions.PendingDeployments = []string{output.PendingDeploymentID}
			} else {
				require.Empty(t, output.PendingDeploymentID)
				deleteOptions.OutputResources, err = processors.GetOutputResourcesFromRecipe(output)
				require.NoError(t, err)
				if len(tt.resources) > 0 {
					resourceClient.EXPECT().Delete(gomock.Any(), resourceID).Return(nil)
				}
			}
			err = d.Delete(t.Context(), deleteOptions)
			if tt.pending {
				require.Error(t, err)
				require.Equal(t, 2, deploymentClient.getCalls)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func Test_Bicep_Execute_UncertainSubmission(t *testing.T) {
	for _, tt := range []struct {
		name     string
		status   int
		rejected bool
		recover  bool
	}{
		{name: "lost response"},
		{name: "poller construction error with recoverable inventory", recover: true},
		{name: "server failure", status: http.StatusInternalServerError},
		{name: "request timeout", status: http.StatusRequestTimeout},
		{name: "throttling", status: http.StatusTooManyRequests},
		{name: "validation rejected", status: http.StatusBadRequest, rejected: true},
		{name: "authorization rejected", status: http.StatusForbidden, rejected: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := registrytest.NewFakeRegistryServer(t)
			t.Cleanup(ts.CloseServer)
			var submissionErr error = errors.New("submission outcome unknown")
			if tt.status != 0 {
				submissionErr = &azcore.ResponseError{StatusCode: tt.status, RawResponse: &http.Response{
					Body: io.NopCloser(strings.NewReader(`{"error":{"code":"SubmissionError","message":"submission failed"}}`)),
				}}
			}
			client := &deploymentClientSpy{createErr: submissionErr}
			if tt.recover {
				client.getResponse.Properties = &armdeployments.DeploymentPropertiesExtended{
					ProvisioningState: new(armdeployments.ProvisioningStateFailed),
					OutputResources:   []*armdeployments.ResourceReference{{ID: new("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet")}},
				}
			}
			d := &bicepDriver{DeploymentClient: client, RegistryClient: ts.TestServer.Client()}
			const recipeResourceID = "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/test-resource"
			var diagnostic map[string]any
			logger := funcr.NewJSON(func(line string) {
				if strings.Contains(line, "Bicep recipe deployment failed") {
					require.NotContains(t, line, "SubmissionError")
					require.Equal(t, 1, strings.Count(line, `"resourceId":`))
					require.NoError(t, json.Unmarshal([]byte(line), &diagnostic))
				}
			}, funcr.Options{}).WithValues("resourceId", recipeResourceID)
			ctx := logr.NewContext(t.Context(), logger)
			output, err := d.Execute(ctx, driver.ExecuteOptions{
				Recipe: recipes.ResourceMetadata{
					Name:          "test-resource",
					ResourceID:    recipeResourceID,
					EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
				},
				Definition: recipes.EnvironmentDefinition{Name: "test-recipe", TemplatePath: ts.TestImageURL},
			})
			var recipeErr *recipes.RecipeError
			require.ErrorAs(t, err, &recipeErr)
			require.Equal(t, recipes.RecipeDeploymentFailed, recipeErr.ErrorDetails.Code)
			require.Equal(t, client.deploymentID, diagnostic["deploymentId"])
			require.Equal(t, recipeResourceID, diagnostic["resourceId"])
			require.Equal(t, recipeResourceID, diagnostic["recipeResourceId"])
			require.Equal(t, "submit", diagnostic["stage"])
			require.EqualValues(t, tt.status, diagnostic["statusCode"])
			if tt.rejected {
				require.Nil(t, output)
				require.Zero(t, client.getCalls)
			} else if tt.recover {
				require.Len(t, output.Resources, 1)
				require.Empty(t, output.PendingDeploymentID)
			} else {
				require.Equal(t, client.deploymentID, output.PendingDeploymentID)
				require.Equal(t, 1, client.getCalls)
			}
		})
	}
}

func Test_Bicep_Execute_PostDeploymentFailureRetainsExplicitResources(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		finalPollInventory   bool
		inventoryUnavailable bool
	}{
		{name: "recover missing poll state"},
		{name: "retain pending when GET unavailable", inventoryUnavailable: true},
		{name: "reuse final poll inventory", finalPollInventory: true},
		{name: "reuse final poll inventory without GET", finalPollInventory: true, inventoryUnavailable: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := registrytest.NewFakeRegistryServer(t)
			t.Cleanup(ts.CloseServer)
			const explicitID = "/planes/kubernetes/local/namespaces/test/providers/core/Secret/explicit"
			const nativeID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet"
			client := &deploymentClientSpy{
				response: &clients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{
					OutputResources: []*armdeployments.ResourceReference{{ID: new(nativeID)}},
					Outputs: map[string]any{
						"result": map[string]any{"value": map[string]any{
							"resources": []string{explicitID},
							"values":    map[string]any{"host": "do-not-publish"},
							"secrets":   map[string]any{"password": "do-not-persist"},
						}},
						"imageBuild": "invalid",
					},
				}},
				getResponse: clients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{
					ProvisioningState: new(armdeployments.ProvisioningStateSucceeded),
					OutputResources:   []*armdeployments.ResourceReference{{ID: new(nativeID)}},
				}},
			}
			if tt.finalPollInventory {
				client.response.Properties.ProvisioningState = new(armdeployments.ProvisioningStateSucceeded)
			}
			if tt.inventoryUnavailable {
				client.getErr = errors.New("inventory unavailable")
			}
			d := &bicepDriver{DeploymentClient: client, RegistryClient: ts.TestServer.Client()}
			output, err := d.Execute(t.Context(), driver.ExecuteOptions{
				Recipe: recipes.ResourceMetadata{
					Name:          "test-resource",
					ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Compute/containerImages/test-resource",
					EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
				},
				Definition: recipes.EnvironmentDefinition{Name: "test-recipe", ResourceType: containerImagesResourceType, TemplatePath: ts.TestImageURL},
			})
			require.ErrorContains(t, err, "imageBuild")
			require.ElementsMatch(t, []string{explicitID, nativeID}, output.Resources)
			require.Empty(t, output.Values)
			require.Empty(t, output.Secrets)
			require.Equal(t, tt.inventoryUnavailable && !tt.finalPollInventory, output.PendingDeploymentID != "")
			if tt.finalPollInventory {
				require.Zero(t, client.getCalls)
			} else {
				require.Equal(t, 1, client.getCalls)
			}
		})
	}
}

func Test_Bicep_Execute_OutputParsingFailureRetainsPolledInventory(t *testing.T) {
	const resourceID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet"
	for _, refs := range [][]*armdeployments.ResourceReference{{}, {{ID: new(resourceID)}}} {
		t.Run(fmt.Sprintf("resource count=%d", len(refs)), func(t *testing.T) {
			t.Parallel()
			ts := registrytest.NewFakeRegistryServer(t)
			t.Cleanup(ts.CloseServer)
			client := &deploymentClientSpy{
				response: &clients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{
					ProvisioningState: new(armdeployments.ProvisioningStateSucceeded),
					OutputResources:   refs,
					Outputs: map[string]any{
						"result": map[string]any{"value": map[string]any{"resources": 123}},
					},
				}},
				getErr: errors.New("deployment state expired"),
			}
			d := &bicepDriver{DeploymentClient: client, RegistryClient: ts.TestServer.Client()}
			output, err := d.Execute(t.Context(), driver.ExecuteOptions{
				Recipe: recipes.ResourceMetadata{
					Name:          "test-resource",
					ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/test-resource",
					EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
				},
				Definition: recipes.EnvironmentDefinition{
					Name: "test-recipe", TemplatePath: ts.TestImageURL,
				},
			})
			var recipeErr *recipes.RecipeError
			require.ErrorAs(t, err, &recipeErr)
			require.Equal(t, recipes.InvalidRecipeOutputs, recipeErr.ErrorDetails.Code)
			require.NotNil(t, output)
			require.Len(t, output.Resources, len(refs))
			if len(refs) > 0 {
				require.Equal(t, resourceID, output.Resources[0])
			}
			require.Empty(t, output.PendingDeploymentID)
			require.Zero(t, client.getCalls)
		})
	}
}

func Test_Bicep_Delete_RecoveryPreservesAWSNameCase(t *testing.T) {
	const deploymentID = "/planes/radius/local/resourceGroups/test-rg/providers/Microsoft.Resources/deployments/recipe1"
	const prefix = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.SNS/Topic/"
	d, client, _, _ := setupDeleteInputs(t)
	d.DeploymentClient = &deploymentClientSpy{
		deploymentID: deploymentID,
		getResponse: clients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateFailed),
			OutputResources:   []*armdeployments.ResourceReference{{ID: new(prefix + "Orders")}},
		}},
	}
	client.EXPECT().Delete(gomock.Any(), prefix+"orders").Return(nil)
	client.EXPECT().Delete(gomock.Any(), prefix+"Orders").Return(nil)
	require.NoError(t, d.Delete(t.Context(), driver.DeleteOptions{
		PendingDeployments: []string{deploymentID},
		OutputResources:    []rpv1.OutputResource{{ID: resources.MustParse(prefix + "orders"), RadiusManaged: new(true)}},
		PersistCleanup: func(_ context.Context, outputs []rpv1.OutputResource, pending []string) error {
			require.Len(t, outputs, 2)
			require.Empty(t, pending)
			return nil
		},
	}))
}

func Test_Bicep_Delete_RecoversPendingDeploymentInventory(t *testing.T) {
	const deploymentID = "/planes/radius/local/resourceGroups/test-rg/providers/Microsoft.Resources/deployments/recipe1"
	const resourceID = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.ContainerInstance/ngroups/test-group"
	d, resourceClient, _, _ := setupDeleteInputs(t)
	d.DeploymentClient = &deploymentClientSpy{
		deploymentID: deploymentID,
		getResponse: clients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateFailed),
			OutputResources:   []*armdeployments.ResourceReference{{ID: new(resourceID)}},
		}},
	}
	persisted := false
	resourceClient.EXPECT().Delete(gomock.Any(), resourceID).DoAndReturn(func(context.Context, string) error {
		require.True(t, persisted)
		return nil
	}).Times(1)
	require.NoError(t, d.Delete(t.Context(), driver.DeleteOptions{
		PendingDeployments: []string{deploymentID},
		OutputResources: []rpv1.OutputResource{
			{ID: resources.MustParse(resourceID), RadiusManaged: new(true)},
		},
		PersistCleanup: func(_ context.Context, outputs []rpv1.OutputResource, pending []string) error {
			require.Len(t, outputs, 1)
			require.Empty(t, pending)
			persisted = true
			return nil
		},
	}))
}

func Test_Bicep_Delete_StopsBeforeDeletingWhenInventorySaveFails(t *testing.T) {
	const deploymentID = "/planes/radius/local/resourceGroups/test-rg/providers/Microsoft.Resources/deployments/recipe1"
	const resourceID = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.ContainerInstance/ngroups/test-group"
	d, _, _, _ := setupDeleteInputs(t)
	d.DeploymentClient = &deploymentClientSpy{
		deploymentID: deploymentID,
		getResponse: clients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateFailed),
			OutputResources:   []*armdeployments.ResourceReference{{ID: new(resourceID)}},
		}},
	}
	saveErr := errors.New("database unavailable")
	err := d.Delete(t.Context(), driver.DeleteOptions{
		PendingDeployments: []string{deploymentID},
		PersistCleanup: func(_ context.Context, outputs []rpv1.OutputResource, pending []string) error {
			require.Equal(t, resourceID, outputs[0].ID.String())
			require.Empty(t, pending)
			return saveErr
		},
	})
	require.ErrorIs(t, err, saveErr)
	require.ErrorContains(t, err, "persist recovered recipe cleanup inventory")
}

func Test_CreateRecipeParameters_NoContextParameter(t *testing.T) {
	devParams := map[string]any{}
	operatorParams := map[string]any{}
	expectedParams := map[string]any{}

	actualParams := createRecipeParameters(devParams, operatorParams, false, nil)
	require.Equal(t, expectedParams, actualParams)
}

func Test_CreateRecipeParameters_ParameterConflict(t *testing.T) {
	devParams := map[string]any{
		"throughput": 400,
		"port":       2030,
		"name":       "test-parameters",
	}
	operatorParams := map[string]any{
		"port":     2040,
		"name":     "test-parameters-conflict",
		"location": "us-east1",
	}
	expectedParams := map[string]any{
		"throughput": map[string]any{
			"value": 400,
		},
		"port": map[string]any{
			"value": 2030,
		},
		"name": map[string]any{
			"value": "test-parameters",
		},
		"location": map[string]any{
			"value": "us-east1",
		},
	}

	actualParams := createRecipeParameters(devParams, operatorParams, false, nil)
	require.Equal(t, expectedParams, actualParams)
}

func Test_CreateRecipeParameters_WithContextParameter(t *testing.T) {
	devParams := map[string]any{
		"throughput": 400,
		"port":       2030,
		"name":       "test-parameters",
	}
	recipeContext := recipecontext.Context{
		Resource: recipecontext.Resource{
			ResourceInfo: recipecontext.ResourceInfo{
				ID:   "/subscriptions/testSub/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
				Name: "mongo0",
			},
			Type: "Applications.Datastores/mongoDatabases",
		},
		Application: recipecontext.ResourceInfo{
			ID:   "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
			Name: "testApplication",
		},
		Environment: recipecontext.ResourceInfo{
			ID:   "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/environments/env0",
			Name: "env0",
		},
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{
				EnvironmentNamespace: "radius-test-env",
				Namespace:            "radius-test-app",
			},
		},
	}

	expectedParams := map[string]any{
		"throughput": map[string]any{
			"value": 400,
		},
		"port": map[string]any{
			"value": 2030,
		},
		"name": map[string]any{
			"value": "test-parameters",
		},
		"context": map[string]any{
			"value": recipeContext,
		},
	}
	actualParams := createRecipeParameters(devParams, nil, true, &recipeContext)
	require.Equal(t, expectedParams, actualParams)
}

func Test_CreateRecipeParameters_EmptyResourceParameters(t *testing.T) {
	operatorParams := map[string]any{
		"throughput": 400,
		"port":       2030,
		"name":       "test-parameters",
	}
	recipeContext := recipecontext.Context{
		Resource: recipecontext.Resource{
			ResourceInfo: recipecontext.ResourceInfo{
				ID:   "/subscriptions/testSub/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
				Name: "mongo0",
			},
			Type: "Applications.Datastores/mongoDatabases",
		},
		Application: recipecontext.ResourceInfo{
			ID:   "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
			Name: "testApplication",
		},
		Environment: recipecontext.ResourceInfo{
			ID:   "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/environments/env0",
			Name: "env0",
		},
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{
				EnvironmentNamespace: "radius-test-env",
				Namespace:            "radius-test-app",
			},
		},
	}

	expectedParams := map[string]any{
		"throughput": map[string]any{
			"value": 400,
		},
		"port": map[string]any{
			"value": 2030,
		},
		"name": map[string]any{
			"value": "test-parameters",
		},
		"context": map[string]any{
			"value": recipeContext,
		},
	}
	actualParams := createRecipeParameters(nil, operatorParams, true, &recipeContext)
	require.Equal(t, expectedParams, actualParams)
}

func Test_CreateRecipeParameters_ResourceAndEnvParameters(t *testing.T) {
	operatorParams := map[string]any{
		"throughput": 400,
		"port":       2030,
		"name":       "test-parameters",
	}
	devParams := map[string]any{
		"throughput": 800,
		"port":       2060,
	}
	recipeContext := recipecontext.Context{
		Resource: recipecontext.Resource{
			ResourceInfo: recipecontext.ResourceInfo{
				ID:   "/subscriptions/testSub/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
				Name: "mongo0",
			},
			Type: "Applications.Datastores/mongoDatabases",
		},
		Application: recipecontext.ResourceInfo{
			ID:   "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
			Name: "testApplication",
		},
		Environment: recipecontext.ResourceInfo{
			ID:   "/subscriptions/test-sub/resourceGroups/test-group/providers/Applications.Core/environments/env0",
			Name: "env0",
		},
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{
				EnvironmentNamespace: "radius-test-env",
				Namespace:            "radius-test-app",
			},
		},
	}

	expectedParams := map[string]any{
		"throughput": map[string]any{
			"value": 800,
		},
		"port": map[string]any{
			"value": 2060,
		},
		"name": map[string]any{
			"value": "test-parameters",
		},
		"context": map[string]any{
			"value": recipeContext,
		},
	}
	actualParams := createRecipeParameters(devParams, operatorParams, true, &recipeContext)
	require.Equal(t, expectedParams, actualParams)
}

func Test_createDeploymentID(t *testing.T) {
	expected, err := resources.ParseResource("/planes/radius/local/resourceGroups/cool-group/providers/Microsoft.Resources/deployments/test-deployment")
	require.NoError(t, err)

	actual, err := createDeploymentID("/planes/radius/local/resourceGroups/cool-group/providers/Applications.Datastores/mongoDatabases/test-db", "test-deployment")
	require.NoError(t, err)
	require.Equal(t, expected, actual)
}

func Test_createProviderConfig_defaults(t *testing.T) {
	expected := clients.NewDefaultProviderConfig("test-rg")
	actual := newProviderConfig("test-rg", corerp_datamodel.Providers{}, "owner")
	require.Equal(t, expected, actual)
}

func Test_createProviderConfig_hasProviders(t *testing.T) {
	aws := "/planes/aws/aws/accounts/000/regions/cool-region"
	azure := "/subscriptions/000/resourceGroups/cool-azure-group"
	providers := corerp_datamodel.Providers{
		Azure: corerp_datamodel.ProvidersAzure{Scope: azure},
		AWS:   corerp_datamodel.ProvidersAWS{Scope: aws},
	}

	expected := clients.NewDefaultProviderConfig("test-rg")
	expected.Az = &clients.Az{
		Type:  clients.ProviderTypeAzure,
		Value: clients.Value{Scope: azure},
	}
	expected.AWS = &clients.AWS{
		Type:  clients.ProviderTypeAWS,
		Value: clients.Value{Scope: aws, Owner: "owner"},
	}
	actual := newProviderConfig("test-rg", providers, "owner")
	require.Equal(t, expected, actual)
}

const (
	testAWSOwnerAppID      = "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/applications/app"
	testAWSOwnerEnvID      = "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/environments/env"
	testAWSOwnerResourceID = "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/extenders/e"
	testAWSOwner           = "recipe;" + testAWSOwnerAppID + ";" + testAWSOwnerEnvID + ";" + testAWSOwnerResourceID
)

func testAWSOwnerRecipe() recipes.ResourceMetadata {
	return recipes.ResourceMetadata{
		Name:          "test-resource",
		ApplicationID: testAWSOwnerAppID,
		EnvironmentID: testAWSOwnerEnvID,
		ResourceID:    testAWSOwnerResourceID,
	}
}

func Test_awsOwner(t *testing.T) {
	require.Equal(t, testAWSOwner, awsOwner(testAWSOwnerRecipe()))
}

// sentHeaders sends one request through an azcore pipeline with ctx and
// returns its headers and how many times the transport was called. Each
// attempt gets status, so a retryable status shows whether ctx retries.
// policyHeader returns the headers an SDK request sent with ctx carries.
func policyHeader(t *testing.T, ctx context.Context) http.Header {
	t.Helper()
	var header http.Header
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		header = req.Header.Clone()
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
	})
	pipeline := azruntime.NewPipeline("test", "v1", azruntime.PipelineOptions{}, &policy.ClientOptions{Transport: transport})
	req, err := azruntime.NewRequest(ctx, http.MethodPut, "http://ucp.invalid/deployments/recipe")
	require.NoError(t, err)
	_, err = pipeline.Do(req)
	require.NoError(t, err)
	return header
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

// Test_Bicep_Execute_ProviderRequestHeaders checks that the recipe deployment
// PUT carries the held operation's headers and the resolved recipe's
// declaration; dataaccess.ProviderRequestContext's own test covers the rest.
func Test_Bicep_Execute_ProviderRequestHeaders(t *testing.T) {
	op := dataaccess.Operation{
		Envelope: execution.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()},
		Attempt:  execution.Attempt{ID: uuid.NewString(), Generation: 2, Proof: strings.Repeat("A", 43)},
	}
	wantEnvelope, err := op.Envelope.MarshalHeader()
	require.NoError(t, err)

	for _, held := range []bool{true, false} {
		t.Run(fmt.Sprintf("held=%t", held), func(t *testing.T) {
			ts := registrytest.NewFakeRegistryServer(t)
			t.Cleanup(ts.CloseServer)
			definition := recipes.EnvironmentDefinition{
				Name:         "redis",
				Driver:       recipes.TemplateKindBicep,
				ResourceType: "Applications.Datastores/redisCaches",
				TemplatePath: ts.TestImageURL,
			}
			wantDigest, err := util.ReadFromRegistryWithDigest(t.Context(), definition, &map[string]any{}, ts.TestServer.Client())
			require.NoError(t, err)

			ctx := t.Context()
			if held {
				ctx = dataaccess.WithOperation(ctx, op)
			}
			deploymentClient := &deploymentClientSpy{}
			d := &bicepDriver{DeploymentClient: deploymentClient, RegistryClient: ts.TestServer.Client()}
			_, err = d.Execute(ctx, driver.ExecuteOptions{BaseOptions: driver.BaseOptions{Recipe: testAWSOwnerRecipe(), Definition: definition}})
			require.Error(t, err)
			require.Equal(t, 1, deploymentClient.createOrUpdateCalls)

			header := policyHeader(t, deploymentClient.createCtx)
			if !held {
				require.Empty(t, header.Get(execution.EnvelopeHeader))
				require.Empty(t, header.Get(execution.RecipeHeader))
				return
			}
			require.Equal(t, wantEnvelope, header.Get(execution.EnvelopeHeader))
			declaration, err := execution.ParseRecipeHeader(header.Get(execution.RecipeHeader))
			require.NoError(t, err)
			require.Equal(t, execution.RecipeDeclaration{
				Environment:  testAWSOwnerEnvID,
				ResourceType: definition.ResourceType,
				Name:         definition.Name,
				TemplatePath: definition.TemplatePath,
				Digest:       wantDigest,
			}, declaration)
		})
	}
}

func Test_Bicep_Execute_SetsAWSOwnerInProviderConfig(t *testing.T) {
	const awsScope = "/planes/aws/aws/accounts/123456789012/regions/us-west-2"
	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)

	deploymentClient := &deploymentClientSpy{}
	d := &bicepDriver{DeploymentClient: deploymentClient, RegistryClient: ts.TestServer.Client()}

	_, err := d.Execute(t.Context(), driver.ExecuteOptions{
		BaseOptions: driver.BaseOptions{
			Configuration: recipes.Configuration{
				Providers: corerp_datamodel.Providers{AWS: corerp_datamodel.ProvidersAWS{Scope: awsScope}},
			},
			Recipe: testAWSOwnerRecipe(),
			Definition: recipes.EnvironmentDefinition{
				Name:         "aws-recipe",
				Driver:       recipes.TemplateKindBicep,
				TemplatePath: ts.TestImageURL,
			},
		},
	})

	// Stop at the deployment boundary and inspect the serialized provider config.
	require.Error(t, err)
	require.Equal(t, 1, deploymentClient.createOrUpdateCalls)
	payload, err := json.Marshal(deploymentClient.deployment.Properties.ProviderConfig)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{
		"aws": {"type": "AWS", "value": {"scope": %q, "owner": %q}},
		"radius": {"type": "Radius", "value": {"scope": "/planes/radius/local/resourceGroups/test-rg"}},
		"deployments": {"type": "Microsoft.Resources", "value": {"scope": "/planes/radius/local/resourceGroups/test-rg"}}
	}`, awsScope, testAWSOwner), string(payload))
}

func Test_Bicep_PrepareRecipeResponse_Success(t *testing.T) {
	d := &bicepDriver{}

	resources := []*armdeployments.ResourceReference{
		{
			ID: new("outputResourceId"),
		},
	}

	response := map[string]any{}
	value := map[string]any{}
	value["resources"] = []any{"testId1", "testId2"}
	value["secrets"] = map[string]any{
		"username":         "testUser",
		"password":         "testPassword",
		"connectionString": "test-connection-string",
	}
	value["values"] = map[string]any{
		"host": "myrediscache.redis.cache.windows.net",
		"port": float64(6379), // This will be a float64 not an int in real scenarios, it's read from JSON.
	}
	response["result"] = map[string]any{
		"value": value,
	}
	expectedResponse := &recipes.RecipeOutput{
		Resources: []string{"testId1", "testId2", "outputResourceId"},
		Secrets: map[string]any{
			"username":         "testUser",
			"password":         "testPassword",
			"connectionString": "test-connection-string",
		},
		Values: map[string]any{
			"host": "myrediscache.redis.cache.windows.net",
			"port": float64(6379),
		},
		Status: &rpv1.RecipeStatus{
			TemplateKind: recipes.TemplateKindBicep,
			TemplatePath: "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
		},
	}

	opts := driver.ExecuteOptions{
		Definition: recipes.EnvironmentDefinition{
			Name:         "mongo-azure",
			Driver:       recipes.TemplateKindBicep,
			TemplatePath: "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
			ResourceType: "Applications.Datastores/mongoDatabases",
		},
		PrevState: []string{},
	}
	actualResponse, err := d.prepareRecipeResponse(opts.BaseOptions.Definition, response, resources)
	require.NoError(t, err)
	require.Equal(t, expectedResponse, actualResponse)
}

func Test_Bicep_PrepareRecipeResponse_EmptySecret(t *testing.T) {
	d := &bicepDriver{}

	resources := []*armdeployments.ResourceReference{
		{
			ID: new("outputResourceId"),
		},
	}

	response := map[string]any{}
	value := map[string]any{}
	value["resources"] = []any{"testId1", "testId2"}
	value["values"] = map[string]any{
		"host": "myrediscache.redis.cache.windows.net",
		"port": float64(6379), // This will be a float64 not an int in real scenarios, it's read from JSON.
	}
	response["result"] = map[string]any{
		"value": value,
	}
	expectedResponse := &recipes.RecipeOutput{
		Resources: []string{"testId1", "testId2", "outputResourceId"},
		Secrets:   map[string]any{},
		Values: map[string]any{
			"host": "myrediscache.redis.cache.windows.net",
			"port": float64(6379),
		},
		Status: &rpv1.RecipeStatus{
			TemplateKind: recipes.TemplateKindBicep,
			TemplatePath: "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
		},
	}

	actualResponse, err := d.prepareRecipeResponse(recipes.EnvironmentDefinition{TemplatePath: "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0"}, response, resources)
	require.NoError(t, err)
	require.Equal(t, expectedResponse, actualResponse)
}

func Test_Bicep_PrepareRecipeResponse_EmptyResult(t *testing.T) {
	d := &bicepDriver{}

	resources := []*armdeployments.ResourceReference{
		{
			ID: new("outputResourceId"),
		},
	}
	response := map[string]any{}
	expectedResponse := &recipes.RecipeOutput{
		Resources: []string{"outputResourceId"},
		Status: &rpv1.RecipeStatus{
			TemplateKind: recipes.TemplateKindBicep,
			TemplatePath: "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0",
		},
	}

	actualResponse, err := d.prepareRecipeResponse(recipes.EnvironmentDefinition{TemplatePath: "radiusdev.azurecr.io/recipes/functionaltest/parameters/mongodatabases/azure:1.0"}, response, resources)
	require.NoError(t, err)
	require.Equal(t, expectedResponse, actualResponse)
}

func setupDeleteInputs(t *testing.T) (bicepDriver, *processors.MockResourceClient, *clusterAccessResolverStub, *[]*rest.Config) {
	ctrl := gomock.NewController(t)
	client := processors.NewMockResourceClient(ctrl)
	resolver := &clusterAccessResolverStub{
		config: &rest.Config{Host: "https://target.example.com"},
	}
	factoryConfigs := &[]*rest.Config{}

	driver := bicepDriver{
		clusterAccessResolver: resolver,
		resourceClientFactory: func(config *rest.Config) processors.ResourceClient {
			*factoryConfigs = append(*factoryConfigs, config)
			return client
		},
		options: BicepOptions{
			DeleteRetryCount:        0,
			DeleteRetryDelaySeconds: 1,
		},
	}

	return driver, client, resolver, factoryConfigs
}

func Test_Bicep_Delete_Success(t *testing.T) {
	ctx := t.Context()
	driverBicep, client, resolver, factoryConfigs := setupDeleteInputs(t)
	azureResourceID := "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/test-account"
	outputResources := []rpv1.OutputResource{
		{
			LocalID: "RecipeResource0",
			ID: resources_kubernetes.IDFromParts(
				resources_kubernetes.PlaneNameTODO,
				"apps",
				"Deployment",
				"recipe-app",
				"redis"),
			RadiusManaged: new(true),
		},
		{
			LocalID: "RecipeResource1",
			ID: resources_kubernetes.IDFromParts(
				resources_kubernetes.PlaneNameTODO,
				"",
				"Service",
				"recipe-app",
				"redis"),
			// We don't expect a call to delete to be made when RadiusManaged is false.
			RadiusManaged: new(false),
		},
		{
			LocalID:       "RecipeResource2",
			ID:            resources.MustParse(azureResourceID),
			RadiusManaged: new(true),
		},
	}
	client.EXPECT().Delete(gomock.Any(), "/planes/kubernetes/local/namespaces/recipe-app/providers/apps/Deployment/redis").Times(1).Return(nil)
	client.EXPECT().Delete(gomock.Any(), azureResourceID).Times(1).DoAndReturn(func(ctx context.Context, _ string) error {
		require.True(t, processors.RecipeOutputDeleteFromContext(ctx), "an output's delete is marked as a recipe output delete")
		return nil
	})
	configuration := recipes.Configuration{
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{Namespace: "recipe-app"},
		},
	}

	err := driverBicep.Delete(ctx, driver.DeleteOptions{
		Configuration:   configuration,
		OutputResources: outputResources,
	})
	require.NoError(t, err)
	require.Equal(t, 1, resolver.resolveCalls)
	require.Equal(t, &configuration, resolver.receivedConfiguration)
	require.Equal(t, []*rest.Config{resolver.config}, *factoryConfigs)
}

func Test_Bicep_Delete_UnmanagedOutputsDoNotCreateResourceClient(t *testing.T) {
	outputResources := []rpv1.OutputResource{
		{
			ID: resources_kubernetes.IDFromParts(
				resources_kubernetes.PlaneNameTODO,
				"apps",
				"Deployment",
				"recipe-app",
				"redis"),
			RadiusManaged: new(false),
		},
	}

	err := (&bicepDriver{}).Delete(t.Context(), driver.DeleteOptions{
		OutputResources: outputResources,
	})
	require.NoError(t, err)
}

func Test_Bicep_Delete_Error(t *testing.T) {
	ctx := t.Context()
	driverBicep, client, _, _ := setupDeleteInputs(t)
	outputResources := []rpv1.OutputResource{
		{
			ID: resources_kubernetes.IDFromParts(
				resources_kubernetes.PlaneNameTODO,
				"core",
				"Deployment",
				"recipe-app",
				"redis"),
			RadiusManaged: new(true),
		},
	}
	recipeError := recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeDeletionFailed,
			Message: fmt.Sprintf("failed to delete resource %q after 1 attempt(s), last error: could not find API version for type %q, no supported API versions", outputResources[0].ID.String(), outputResources[0].GetResourceType().Type),
		},
	}
	client.EXPECT().
		Delete(gomock.Any(), "/planes/kubernetes/local/namespaces/recipe-app/providers/core/Deployment/redis").
		Return(fmt.Errorf("could not find API version for type %q, no supported API versions", outputResources[0].GetResourceType().Type)).
		Times(1)

	err := driverBicep.Delete(ctx, driver.DeleteOptions{
		OutputResources: outputResources,
	})
	require.Error(t, err)
	require.Equal(t, err, &recipeError)
}

func Test_Bicep_Delete_MultipleOutputResources(t *testing.T) {
	ids := []string{
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/a",
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/b",
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/c",
	}

	tests := []struct {
		name            string
		deleteErrors    map[string]error
		expectedMessage string
	}{
		{
			name: "every delete succeeds",
		},
		{
			name:         "one delete fails",
			deleteErrors: map[string]error{ids[1]: errors.New("b is locked")},
			expectedMessage: fmt.Sprintf("failed to delete resource %q after 1 attempt(s), last error: b is locked",
				ids[1]),
		},
		{
			name: "several deletes fail",
			deleteErrors: map[string]error{
				ids[2]: errors.New("c is locked"),
				ids[0]: errors.New("a is locked"),
			},
			expectedMessage: fmt.Sprintf("failed to delete resource %q after 1 attempt(s), last error: a is locked\n"+
				"failed to delete resource %q after 1 attempt(s), last error: c is locked",
				ids[0], ids[2]),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			driverBicep, client, _, _ := setupDeleteInputs(t)
			outputResources := []rpv1.OutputResource{}
			for _, id := range ids {
				outputResources = append(outputResources, rpv1.OutputResource{ID: resources.MustParse(id), RadiusManaged: new(true)})
				client.EXPECT().Delete(gomock.Any(), id).Return(tc.deleteErrors[id]).Times(1)
			}

			err := driverBicep.Delete(t.Context(), driver.DeleteOptions{OutputResources: outputResources})
			if tc.expectedMessage == "" {
				require.NoError(t, err)
				return
			}
			require.Equal(t, &recipes.RecipeError{
				ErrorDetails: v1.ErrorDetails{
					Code:    recipes.RecipeDeletionFailed,
					Message: tc.expectedMessage,
				},
			}, err)
		})
	}
}

// Test_Bicep_Delete_RetriesEachResource checks that each output resource gets its own retries.
func Test_Bicep_Delete_RetriesEachResource(t *testing.T) {
	driverBicep, client, _, _ := setupDeleteInputs(t)
	driverBicep.options.DeleteRetryCount = 2
	driverBicep.options.DeleteRetryDelaySeconds = 0

	alwaysFails := "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/always-fails"
	failsOnce := "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/fails-once"
	succeeds := "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/succeeds"
	outputResources := []rpv1.OutputResource{
		{ID: resources.MustParse(alwaysFails), RadiusManaged: new(true)},
		{ID: resources.MustParse(failsOnce), RadiusManaged: new(true)},
		{ID: resources.MustParse(succeeds), RadiusManaged: new(true)},
	}

	client.EXPECT().Delete(gomock.Any(), alwaysFails).Return(errors.New("always-fails is locked")).Times(3)
	gomock.InOrder(
		client.EXPECT().Delete(gomock.Any(), failsOnce).Return(errors.New("fails-once is busy")),
		client.EXPECT().Delete(gomock.Any(), failsOnce).Return(nil),
	)
	client.EXPECT().Delete(gomock.Any(), succeeds).Return(nil).Times(1)

	err := driverBicep.Delete(t.Context(), driver.DeleteOptions{OutputResources: outputResources})
	require.Equal(t, &recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeDeletionFailed,
			Message: fmt.Sprintf("failed to delete resource %q after 3 attempt(s), last error: always-fails is locked", alwaysFails),
		},
	}, err)
}

// Test_Bicep_Execute_GarbageCollectionDeletesEveryStaleResource checks that when a redeploy drops output resources,
// one failed delete does not stop the other stale resources from being deleted, and that the output of the successful
// deployment is still returned with the error.
func Test_Bicep_Execute_GarbageCollectionDeletesEveryStaleResource(t *testing.T) {
	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)

	driverBicep, client, _, _ := setupDeleteInputs(t)
	driverBicep.DeploymentClient = &deploymentClientSpy{
		response: &clients.ClientCreateOrUpdateResponse{
			Properties: &armdeployments.DeploymentPropertiesExtended{},
		},
	}
	driverBicep.RegistryClient = ts.TestServer.Client()

	failing := "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/failing"
	stale := "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/stale"
	client.EXPECT().Delete(gomock.Any(), failing).Return(errors.New("failing is locked")).Times(1)
	client.EXPECT().Delete(gomock.Any(), stale).Return(nil).Times(1)

	output, err := driverBicep.Execute(t.Context(), driver.ExecuteOptions{
		BaseOptions: driver.BaseOptions{
			Recipe: recipes.ResourceMetadata{
				Name:          "test-resource",
				ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/test-resource",
				EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
			},
			Definition: recipes.EnvironmentDefinition{
				Name:         "direct-module",
				Driver:       recipes.TemplateKindBicep,
				TemplatePath: ts.TestImageURL,
			},
		},
		PrevState: []string{failing, stale, failing, stale},
	})
	require.NotNil(t, output)
	require.Equal(t, ts.TestImageURL, output.Status.TemplatePath)
	// Only the resource that failed to delete is reported, so the caller doesn't keep tracking the deleted one.
	require.Equal(t, []string{failing}, output.UndeletedResources)
	recipeErr := &recipes.RecipeError{}
	require.ErrorAs(t, err, &recipeErr)
	require.Equal(t, recipes.RecipeGarbageCollectionFailed, recipeErr.ErrorDetails.Code)
	require.Equal(t, fmt.Sprintf("code RecipeDeletionFailed: err failed to delete resource %q after 1 attempt(s), last error: failing is locked", failing), recipeErr.ErrorDetails.Message)
}

// Test_Bicep_Execute_GarbageCollectionInvalidPreviousIDReturnsOutput checks that the output of a successful deployment
// is returned when a previous output resource ID cannot be parsed.
func Test_Bicep_Execute_GarbageCollectionInvalidPreviousIDReturnsOutput(t *testing.T) {
	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)

	driverBicep, _, _, _ := setupDeleteInputs(t)
	driverBicep.DeploymentClient = &deploymentClientSpy{
		response: &clients.ClientCreateOrUpdateResponse{
			Properties: &armdeployments.DeploymentPropertiesExtended{},
		},
	}
	driverBicep.RegistryClient = ts.TestServer.Client()

	output, err := driverBicep.Execute(t.Context(), driver.ExecuteOptions{
		BaseOptions: driver.BaseOptions{
			Recipe: recipes.ResourceMetadata{
				Name:          "test-resource",
				ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/test-resource",
				EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
			},
			Definition: recipes.EnvironmentDefinition{
				Name:         "direct-module",
				Driver:       recipes.TemplateKindBicep,
				TemplatePath: ts.TestImageURL,
			},
		},
		PrevState: []string{"not-a-resource-id"},
	})
	require.NotNil(t, output)
	require.Equal(t, []string{"not-a-resource-id"}, output.UndeletedResources)
	recipeErr := &recipes.RecipeError{}
	require.ErrorAs(t, err, &recipeErr)
	require.Equal(t, recipes.RecipeGarbageCollectionFailed, recipeErr.ErrorDetails.Code)
}

func Test_Bicep_DeleteOutputResources_UndeletedResources(t *testing.T) {
	const (
		vaultID  = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.KeyVault/vaults/vault"
		secretID = vaultID + "/secrets/password"
		otherID  = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/other"
		readOnly = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/readonly"
	)
	outputResources := []rpv1.OutputResource{
		{ID: resources.MustParse(vaultID), RadiusManaged: new(true)},
		{ID: resources.MustParse(secretID), RadiusManaged: new(true)},
		{ID: resources.MustParse(otherID), RadiusManaged: new(true)},
		{ID: resources.MustParse(readOnly), RadiusManaged: new(false)},
	}

	t.Run("failed vault keeps its secret", func(t *testing.T) {
		driverBicep, client, _, _ := setupDeleteInputs(t)
		client.EXPECT().Delete(gomock.Any(), vaultID).Return(errors.New("vault is locked"))
		client.EXPECT().Delete(gomock.Any(), otherID).Return(nil)

		undeleted, err := driverBicep.deleteOutputResources(t.Context(), driver.DeleteOptions{OutputResources: outputResources})
		require.Error(t, err)
		require.Equal(t, []string{vaultID, secretID}, undeleted)
	})

	t.Run("all deleted", func(t *testing.T) {
		driverBicep, client, _, _ := setupDeleteInputs(t)
		client.EXPECT().Delete(gomock.Any(), vaultID).Return(nil)
		client.EXPECT().Delete(gomock.Any(), otherID).Return(nil)

		undeleted, err := driverBicep.deleteOutputResources(t.Context(), driver.DeleteOptions{OutputResources: outputResources})
		require.NoError(t, err)
		require.Empty(t, undeleted)
	})

	t.Run("no resource client reports every managed resource", func(t *testing.T) {
		driverBicep, _, _, _ := setupDeleteInputs(t)
		driverBicep.resourceClientFactory = nil

		undeleted, err := driverBicep.deleteOutputResources(t.Context(), driver.DeleteOptions{OutputResources: outputResources})
		require.Error(t, err)
		require.Equal(t, []string{vaultID, secretID, otherID}, undeleted)
	})
}

// Test_Bicep_Delete_SendsAWSOwner checks that the recipe's owner reaches the resource client, which sends it to UCP
// on each AWS DELETE.
func Test_Bicep_Delete_SendsAWSOwner(t *testing.T) {
	driverBicep, client, _, _ := setupDeleteInputs(t)
	id := "/planes/aws/aws/accounts/1/regions/us-west-2/providers/AWS.S3/Bucket/b"
	client.EXPECT().Delete(gomock.Any(), id).DoAndReturn(func(ctx context.Context, _ string) error {
		require.Equal(t, testAWSOwner, processors.AWSOwnerFromContext(ctx))
		return nil
	})

	err := driverBicep.Delete(t.Context(), driver.DeleteOptions{
		BaseOptions:     driver.BaseOptions{Recipe: testAWSOwnerRecipe()},
		OutputResources: []rpv1.OutputResource{{ID: resources.MustParse(id), RadiusManaged: new(true)}},
	})
	require.NoError(t, err)
}

// Test_Bicep_Execute_GarbageCollectionSendsAWSOwner checks that deleting stale output resources after a deploy sends
// the same owner the deploy used.
func Test_Bicep_Execute_GarbageCollectionSendsAWSOwner(t *testing.T) {
	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)

	driverBicep, client, _, _ := setupDeleteInputs(t)
	driverBicep.DeploymentClient = &deploymentClientSpy{
		response: &clients.ClientCreateOrUpdateResponse{
			Properties: &armdeployments.DeploymentPropertiesExtended{},
		},
	}
	driverBicep.RegistryClient = ts.TestServer.Client()

	stale := "/planes/aws/aws/accounts/1/regions/us-west-2/providers/AWS.S3/Bucket/stale"
	client.EXPECT().Delete(gomock.Any(), stale).DoAndReturn(func(ctx context.Context, _ string) error {
		require.Equal(t, testAWSOwner, processors.AWSOwnerFromContext(ctx))
		return nil
	})

	_, err := driverBicep.Execute(t.Context(), driver.ExecuteOptions{
		BaseOptions: driver.BaseOptions{
			Recipe: testAWSOwnerRecipe(),
			Definition: recipes.EnvironmentDefinition{
				Name:         "aws-recipe",
				Driver:       recipes.TemplateKindBicep,
				TemplatePath: ts.TestImageURL,
			},
		},
		PrevState: []string{stale},
	})
	require.NoError(t, err)
}

// Test_Bicep_Delete_FailureDoesNotCancelOtherDeletes checks that a delete still running when another delete runs out
// of retries keeps a live context and finishes.
func Test_Bicep_Delete_FailureDoesNotCancelOtherDeletes(t *testing.T) {
	driverBicep, client, _, _ := setupDeleteInputs(t)
	driverBicep.options.DeleteRetryCount = 1
	driverBicep.options.DeleteRetryDelaySeconds = 0

	failing := "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/failing"
	slow := "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/slow"
	outputResources := []rpv1.OutputResource{
		{ID: resources.MustParse(failing), RadiusManaged: new(true)},
		{ID: resources.MustParse(slow), RadiusManaged: new(true)},
	}

	failingAttempts := atomic.Int32{}
	failingDone := make(chan struct{})
	client.EXPECT().Delete(gomock.Any(), failing).Times(2).DoAndReturn(func(context.Context, string) error {
		if failingAttempts.Add(1) == 2 {
			close(failingDone)
		}
		return errors.New("failing is locked")
	})

	slowDeleted := atomic.Bool{}
	client.EXPECT().Delete(gomock.Any(), slow).Times(1).DoAndReturn(func(ctx context.Context, _ string) error {
		<-failingDone
		// Give a canceled context time to show up before finishing the delete.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		slowDeleted.Store(true)
		return nil
	})

	err := driverBicep.Delete(t.Context(), driver.DeleteOptions{OutputResources: outputResources})
	require.Equal(t, &recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeDeletionFailed,
			Message: fmt.Sprintf("failed to delete resource %q after 2 attempt(s), last error: failing is locked", failing),
		},
	}, err)
	require.True(t, slowDeleted.Load())
}

func Test_Bicep_Delete_TargetClusterResolutionError(t *testing.T) {
	ctx := t.Context()
	driverBicep, _, resolver, factoryConfigs := setupDeleteInputs(t)
	resolver.err = errors.New("target kubeconfig is unavailable")
	outputResources := []rpv1.OutputResource{
		{
			ID: resources_kubernetes.IDFromParts(
				resources_kubernetes.PlaneNameTODO,
				"apps",
				"Deployment",
				"recipe-app",
				"redis"),
			RadiusManaged: new(true),
		},
	}

	err := driverBicep.Delete(ctx, driver.DeleteOptions{
		OutputResources: outputResources,
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to resolve target cluster for recipe output deletion")
	require.ErrorContains(t, err, "target kubeconfig is unavailable")
	require.Empty(t, *factoryConfigs)
}

func Test_Bicep_Delete_NilTargetClusterConfig(t *testing.T) {
	ctx := t.Context()
	driverBicep, _, resolver, factoryConfigs := setupDeleteInputs(t)
	resolver.config = nil
	outputResources := []rpv1.OutputResource{
		{
			ID: resources_kubernetes.IDFromParts(
				resources_kubernetes.PlaneNameTODO,
				"apps",
				"Deployment",
				"recipe-app",
				"redis"),
			RadiusManaged: new(true),
		},
	}

	err := driverBicep.Delete(ctx, driver.DeleteOptions{
		OutputResources: outputResources,
	})
	require.Error(t, err)
	require.ErrorContains(t, err, "cluster access resolver returned a nil Kubernetes configuration")
	require.Empty(t, *factoryConfigs)
}

func Test_Bicep_Delete_NonKubernetesOutputDoesNotResolveTargetCluster(t *testing.T) {
	ctx := t.Context()
	driverBicep, client, resolver, factoryConfigs := setupDeleteInputs(t)
	resolver.err = errors.New("target kubeconfig is unavailable")
	resourceID := "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/test-account"
	outputResources := []rpv1.OutputResource{
		{
			ID:            resources.MustParse(resourceID),
			RadiusManaged: new(true),
		},
	}
	client.EXPECT().Delete(gomock.Any(), resourceID).Times(1).Return(nil)

	err := driverBicep.Delete(ctx, driver.DeleteOptions{
		OutputResources: outputResources,
	})
	require.NoError(t, err)
	require.Zero(t, resolver.resolveCalls)
	require.Equal(t, []*rest.Config{nil}, *factoryConfigs)
}

func Test_Bicep_GetRecipeMetadata_Success(t *testing.T) {
	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)

	ctx := t.Context()
	driverBicep := &bicepDriver{RegistryClient: ts.TestServer.Client()}
	recipeDefinition := recipes.EnvironmentDefinition{
		Name:         "mongo-azure",
		Driver:       recipes.TemplateKindBicep,
		TemplatePath: ts.TestImageURL,
		ResourceType: "Applications.Datastores/mongoDatabases",
	}

	expectedOutput := map[string]any{
		"documentdbName": map[string]any{"type": "string"},
		"location":       map[string]any{"defaultValue": "[resourceGroup().location]", "type": "string"},
	}

	recipeData, err := driverBicep.GetRecipeMetadata(ctx, driver.BaseOptions{
		Recipe:     recipes.ResourceMetadata{},
		Definition: recipeDefinition,
	})

	require.NoError(t, err)
	require.Equal(t, expectedOutput, recipeData["parameters"])
}

func Test_Bicep_GetRecipeMetadata_Error(t *testing.T) {
	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)

	ctx := t.Context()
	driverBicep := &bicepDriver{RegistryClient: ts.TestServer.Client()}
	recipeDefinition := recipes.EnvironmentDefinition{
		Name:         "mongo-azure",
		Driver:       recipes.TemplateKindBicep,
		TemplatePath: ts.TestServer.URL + "/nonexisting:latest",
		ResourceType: "Applications.Datastores/mongoDatabases",
	}

	_, actualErr := driverBicep.GetRecipeMetadata(ctx, driver.BaseOptions{
		Recipe:     recipes.ResourceMetadata{},
		Definition: recipeDefinition,
	})
	expErr := recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeLanguageFailure,
			Message: "failed to fetch repository from the path \"https://<REPLACE_HOST>/nonexisting:latest\": <REPLACE_HOST>/nonexisting:latest: not found",
		},
		DeploymentStatus: "setupError",
	}
	expErr.ErrorDetails.Message = strings.Replace(expErr.ErrorDetails.Message, "<REPLACE_HOST>", ts.URL.Host, -1)
	require.Equal(t, actualErr, &expErr)
}

func Test_Bicep_Execute_InvalidOutputMappingDoesNotDeploy(t *testing.T) {
	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)

	deploymentClient := &deploymentClientSpy{}
	driverBicep := &bicepDriver{
		DeploymentClient: deploymentClient,
		RegistryClient:   ts.TestServer.Client(),
	}

	output, err := driverBicep.Execute(t.Context(), driver.ExecuteOptions{
		Recipe: recipes.ResourceMetadata{
			Name:          "mongo",
			ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Datastores/mongoDatabases/mongo",
			EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/environments/env",
		},
		Definition: recipes.EnvironmentDefinition{
			Name:          "mongo-azure",
			Driver:        recipes.TemplateKindBicep,
			TemplatePath:  ts.TestImageURL,
			ResourceType:  "Applications.Datastores/mongoDatabases",
			SecretOutputs: map[string]string{"connectionString": "primaryConnectionString"},
		},
	})

	require.Nil(t, output)
	require.Equal(t, &recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.InvalidRecipeOutputs,
			Message: `recipe "mongo-azure" for resource type "Applications.Datastores/mongoDatabases": invalid outputs mapping: no declared module output matches secrets["connectionString"] -> "primaryConnectionString"; available module outputs: none`,
		},
		DeploymentStatus: recipes_util.RecipeSetupError,
	}, err)
	require.Zero(t, deploymentClient.createOrUpdateCalls)
}

func Test_Bicep_Execute_DirectModuleParameters(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"None", "CanNotDelete"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			ts := registrytest.NewFakeRegistryServer(t)
			t.Cleanup(ts.CloseServer)

			deploymentClient := &deploymentClientSpy{}
			driverBicep := &bicepDriver{
				DeploymentClient: deploymentClient,
				RegistryClient:   ts.TestServer.Client(),
			}

			_, err := driverBicep.Execute(t.Context(), driver.ExecuteOptions{
				Recipe: recipes.ResourceMetadata{
					Name:          "direct-module",
					ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/direct-module",
					EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
				},
				Definition: recipes.EnvironmentDefinition{
					Name:         "direct-module",
					Driver:       recipes.TemplateKindBicep,
					TemplatePath: ts.TestImageURL,
					ResourceType: "Test.Resources/resources",
					Parameters: map[string]any{
						"name":  "{{context.resource.name}}",
						"lock":  map[string]any{"kind": kind},
						"kinds": []any{"None", "CanNotDelete"},
					},
				},
			})

			// Stop at the deployment boundary and inspect the serialized ARM payload.
			require.Error(t, err)
			require.Equal(t, 1, deploymentClient.createOrUpdateCalls)
			payload, err := json.Marshal(deploymentClient.deployment.Properties.Parameters)
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{
				"name": {"value": "direct-module"},
				"lock": {"value": {"kind": %q}},
				"kinds": {"value": ["None", "CanNotDelete"]}
			}`, kind), string(payload))
		})
	}
}

func Test_Bicep_Execute_LogsDeploymentOutputResourceIDs(t *testing.T) {
	t.Parallel()

	const lockID = "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Authorization/locks/test-lock"
	for _, ids := range [][]string{{}, {lockID}} {
		t.Run(fmt.Sprintf("%d outputs", len(ids)), func(t *testing.T) {
			t.Parallel()

			ts := registrytest.NewFakeRegistryServer(t)
			t.Cleanup(ts.CloseServer)
			outputs := make([]*armdeployments.ResourceReference, 0, len(ids))
			for _, id := range ids {
				outputs = append(outputs, &armdeployments.ResourceReference{ID: new(id)})
			}
			deploymentClient := &deploymentClientSpy{
				response: &clients.ClientCreateOrUpdateResponse{
					Properties: &armdeployments.DeploymentPropertiesExtended{
						OutputResources: outputs,
						Outputs: map[string]any{
							"password": map[string]any{"type": "securestring", "value": "sensitive-output-value"},
						},
					},
				},
			}
			d := &bicepDriver{DeploymentClient: deploymentClient, RegistryClient: ts.TestServer.Client()}
			var logs []string
			ctx := logr.NewContext(t.Context(), funcr.NewJSON(func(line string) {
				logs = append(logs, line)
			}, funcr.Options{}))

			result, err := d.Execute(ctx, driver.ExecuteOptions{
				Recipe: recipes.ResourceMetadata{
					Name:          "test-resource",
					ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/test-resource",
					EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
				},
				Definition: recipes.EnvironmentDefinition{
					Name:         "direct-module",
					Driver:       recipes.TemplateKindBicep,
					TemplatePath: ts.TestImageURL,
					Parameters:   map[string]any{"password": "sensitive-parameter-value"},
				},
			})
			require.NoError(t, err)
			require.ElementsMatch(t, ids, result.Resources)
			require.Equal(t, "sensitive-output-value", result.Secrets["password"])

			var diagnostic map[string]any
			for _, line := range logs {
				require.NotContains(t, line, "sensitive-output-value")
				require.NotContains(t, line, "sensitive-parameter-value")
				if strings.Contains(line, "Deployment engine returned recipe output resource IDs") {
					require.NoError(t, json.Unmarshal([]byte(line), &diagnostic))
				}
			}
			require.NotNil(t, diagnostic)
			require.Equal(t, "direct-module", diagnostic["recipeName"])
			require.Contains(t, diagnostic["deploymentID"], "/providers/Microsoft.Resources/deployments/recipe")
			require.Equal(t, float64(len(ids)), diagnostic["outputResourceCount"])
			expectedIDs := make([]any, 0, len(ids))
			for _, id := range ids {
				expectedIDs = append(expectedIDs, id)
			}
			require.Equal(t, expectedIDs, diagnostic["outputResourceIDs"])
		})
	}
}

func Test_Bicep_Execute_UnresolvedExpressionDoesNotDeploy(t *testing.T) {
	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)

	deploymentClient := &deploymentClientSpy{}
	driverBicep := &bicepDriver{
		DeploymentClient: deploymentClient,
		RegistryClient:   ts.TestServer.Client(),
	}

	output, err := driverBicep.Execute(t.Context(), driver.ExecuteOptions{
		Recipe: recipes.ResourceMetadata{
			Name:          "mongo",
			ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Datastores/mongoDatabases/mongo",
			EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Applications.Core/environments/env",
		},
		Definition: recipes.EnvironmentDefinition{
			Name:         "mongo-azure",
			Driver:       recipes.TemplateKindBicep,
			TemplatePath: ts.TestImageURL,
			ResourceType: "Applications.Datastores/mongoDatabases",
			Parameters: map[string]any{
				"documentdbName": "{{context.resource.unknown}}",
			},
		},
	})

	require.Nil(t, output)
	require.Equal(t, &recipes.RecipeError{
		ErrorDetails: v1.ErrorDetails{
			Code:    recipes.RecipeDeploymentFailed,
			Message: `failed to resolve recipe parameter expressions: parameter "documentdbName": unresolved expression {{context.resource.unknown}}: unknown context path "context.resource.unknown"`,
		},
		DeploymentStatus: recipes_util.ExecutionError,
	}, err)
	require.Zero(t, deploymentClient.createOrUpdateCalls)
}

func Test_ValidateOutputMappings(t *testing.T) {
	tests := []struct {
		name          string
		definition    recipes.EnvironmentDefinition
		recipeData    map[string]any
		expectedError string
	}{
		{
			name: "accepts declared outputs",
			definition: recipes.EnvironmentDefinition{
				Outputs: map[string]string{"endpoint": "endpoint", "password": "password"},
			},
			recipeData: map[string]any{
				recipeOutputs: map[string]any{
					"endpoint": map[string]any{"type": "string"},
					"password": map[string]any{"type": "securestring"},
				},
			},
		},
		{
			name: "rejects undeclared output",
			definition: recipes.EnvironmentDefinition{
				Name:          "test-recipe",
				ResourceType:  "Test.Resources/widgets",
				SecretOutputs: map[string]string{"connectionString": "missing"},
			},
			recipeData: map[string]any{
				recipeOutputs: map[string]any{
					"endpoint": map[string]any{"type": "string"},
				},
			},
			expectedError: `recipe "test-recipe" for resource type "Test.Resources/widgets": invalid outputs mapping: no declared module output matches secrets["connectionString"] -> "missing"; available module outputs: "endpoint"`,
		},
		{
			name: "rejects non-object outputs collection",
			definition: recipes.EnvironmentDefinition{
				Name:         "test-recipe",
				ResourceType: "Test.Resources/widgets",
				Outputs:      map[string]string{"host": "endpoint"},
			},
			recipeData:    map[string]any{recipeOutputs: "invalid"},
			expectedError: `recipe "test-recipe" for resource type "Test.Resources/widgets": recipe outputs must be an object`,
		},
		{
			name: "rejects mapping when template declares no outputs",
			definition: recipes.EnvironmentDefinition{
				Name:         "test-recipe",
				ResourceType: "Test.Resources/widgets",
				Outputs:      map[string]string{"host": "endpoint"},
			},
			recipeData:    map[string]any{},
			expectedError: `recipe "test-recipe" for resource type "Test.Resources/widgets": invalid outputs mapping: no declared module output matches outputs["host"] -> "endpoint"; available module outputs: none`,
		},
		{
			name:       "skips template output parsing when no mappings are configured",
			recipeData: map[string]any{recipeOutputs: "invalid"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateOutputMappings(tt.definition, tt.recipeData)
			if tt.expectedError != "" {
				require.EqualError(t, err, tt.expectedError)
				return
			}

			require.NoError(t, err)
		})
	}
}

func Test_GetGCOutputResources(t *testing.T) {
	d := &bicepDriver{}
	before := []string{
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/System.Test/testResources/resource1",
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/System.Test/testResources/resource2",
	}
	after := []string{
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/System.Test/testResources/resource1",
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/System.Test/testResources/resource3",
	}

	expId := "/subscriptions/test-sub/resourceGroups/test-rg/providers/System.Test/testResources/resource2"
	id, err := resources.Parse(expId)
	require.NoError(t, err)
	exp := []rpv1.OutputResource{
		{
			ID:            id,
			RadiusManaged: new(true),
		},
	}
	res, err := d.getGCOutputResources(after, before)
	require.NoError(t, err)
	require.Equal(t, exp, res)
}

func Test_GetGCOutputResources_CaseOnlyChange(t *testing.T) {
	tests := []struct {
		name       string
		previous   string
		current    string
		wantDelete bool
	}{
		{
			name:     "Azure ID with different casing is the same resource",
			previous: "/subscriptions/test-sub/resourceGroups/Test-RG/providers/Microsoft.Storage/storageAccounts/Account",
			current:  "/subscriptions/test-sub/resourcegroups/test-rg/providers/Microsoft.Storage/storageAccounts/account",
		},
		{
			name:     "Azure ID with and without the plane prefix is the same resource",
			previous: "/planes/azure/azure/subscriptions/test-sub/resourceGroups/Test-RG/providers/Microsoft.Storage/storageAccounts/Account",
			current:  "/subscriptions/test-sub/resourceGroups/test-rg/providers/Microsoft.Storage/storageAccounts/account",
		},
		{
			name:       "AWS ID with different casing is a different resource",
			previous:   "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/Bucket",
			current:    "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/bucket",
			wantDelete: true,
		},
		{
			name:       "Kubernetes ID with different casing is a different resource",
			previous:   "/planes/kubernetes/local/namespaces/app/providers/core/ConfigMap/Config",
			current:    "/planes/kubernetes/local/namespaces/app/providers/core/ConfigMap/config",
			wantDelete: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &bicepDriver{}
			res, err := d.getGCOutputResources([]string{tt.current}, []string{tt.previous})
			require.NoError(t, err)
			if !tt.wantDelete {
				require.Empty(t, res)
				return
			}
			require.Len(t, res, 1)
			require.Equal(t, tt.previous, res[0].ID.String())
		})
	}
}

func Test_GetGCOutputResources_AWSReadOnly(t *testing.T) {
	d := &bicepDriver{}
	image := "/planes/aws/aws/accounts/000000000000/regions/us-west-2/providers/AWS.EC2/Image/ami-0123456789abcdef0"
	bucket := "/planes/aws/aws/accounts/000000000000/regions/us-west-2/providers/AWS.S3/Bucket/my-bucket"
	exp := []rpv1.OutputResource{
		{ID: resources.MustParse(image), RadiusManaged: new(false)},
		{ID: resources.MustParse(bucket), RadiusManaged: new(true)},
	}
	res, err := d.getGCOutputResources(nil, []string{image, bucket})
	require.NoError(t, err)
	require.Equal(t, exp, res)
}

func Test_Bicep_Execute_GarbageCollectionSkipsAWSReadOnly(t *testing.T) {
	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)

	image := "/planes/aws/aws/accounts/000000000000/regions/us-west-2/providers/AWS.EC2/Image/ami-0123456789abcdef0"
	bucket := "/planes/aws/aws/accounts/000000000000/regions/us-west-2/providers/AWS.S3/Bucket/my-bucket"
	d, client, _, _ := setupDeleteInputs(t)
	d.DeploymentClient = &deploymentClientSpy{
		response: &clients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{}},
	}
	d.RegistryClient = ts.TestServer.Client()
	// Only the bucket is deleted. The mock fails the test on a Delete call for the image.
	client.EXPECT().Delete(gomock.Any(), bucket).Times(1).Return(nil)

	result, err := d.Execute(t.Context(), driver.ExecuteOptions{
		BaseOptions: driver.BaseOptions{
			Recipe: recipes.ResourceMetadata{
				Name:          "test-resource",
				ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/test-resource",
				EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
			},
			Definition: recipes.EnvironmentDefinition{
				Name:         "aws-recipe",
				Driver:       recipes.TemplateKindBicep,
				TemplatePath: ts.TestImageURL,
			},
		},
		PrevState: []string{image, bucket},
	})
	require.NoError(t, err)
	require.Empty(t, result.Resources)
}

func Test_GetGCOutputResources_NoDiff(t *testing.T) {
	d := &bicepDriver{}
	before := []string{
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/System.Test/testResources/resource1",
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/System.Test/testResources/resource2",
	}
	after := []string{
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/System.Test/testResources/resource1",
		"/subscriptions/test-sub/resourceGroups/test-rg/providers/System.Test/testResources/resource2",
	}
	exp := []rpv1.OutputResource{}
	res, err := d.getGCOutputResources(after, before)
	require.NoError(t, err)
	require.Equal(t, exp, res)
}

func Test_Bicep_Delete_Success_AfterRetry(t *testing.T) {
	ctx := t.Context()
	driverBicep, client, _, _ := setupDeleteInputs(t)
	driverBicep.options.DeleteRetryCount = 1

	outputResources := []rpv1.OutputResource{
		{
			ID: resources_kubernetes.IDFromParts(
				resources_kubernetes.PlaneNameTODO,
				"core",
				"Deployment",
				"recipe-app",
				"redis"),
			RadiusManaged: new(true),
		},
	}

	gomock.InOrder(
		client.EXPECT().
			Delete(gomock.Any(), "/planes/kubernetes/local/namespaces/recipe-app/providers/core/Deployment/redis").
			Return(fmt.Errorf("failed to delete resource after 1 attempt(s), last error: could not find API version for type %q, no supported API versions", outputResources[0].GetResourceType().Type)),
		client.EXPECT().
			Delete(gomock.Any(), "/planes/kubernetes/local/namespaces/recipe-app/providers/core/Deployment/redis").
			Return(nil),
	)

	err := driverBicep.Delete(ctx, driver.DeleteOptions{
		OutputResources: outputResources,
	})
	require.NoError(t, err)
}

func Test_Bicep_PrepareRecipeResponse_DirectModule(t *testing.T) {
	d := &bicepDriver{}

	tests := []struct {
		desc             string
		definition       recipes.EnvironmentDefinition
		outputs          any
		resources        []*armdeployments.ResourceReference
		expectedResponse *recipes.RecipeOutput
		expectedErr      error
	}{
		{
			desc: "direct module with outputs mapping",
			definition: recipes.EnvironmentDefinition{
				TemplatePath: "br:mcr.microsoft.com/bicep/avm/res/storage/storage-account:0.14.3",
				Outputs:      map[string]string{"endpoint": "storageEndpoint", "name": "storageName"},
			},
			outputs: map[string]any{
				"storageEndpoint": map[string]any{"type": "string", "value": "https://sa.blob.core.windows.net"},
				"storageName":     map[string]any{"type": "string", "value": "mystorageaccount"},
				"extra":           map[string]any{"type": "string", "value": "ignored"},
			},
			resources: []*armdeployments.ResourceReference{
				{ID: new("/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/sa")},
			},
			expectedResponse: &recipes.RecipeOutput{
				Values:    map[string]any{"endpoint": "https://sa.blob.core.windows.net", "name": "mystorageaccount"},
				Secrets:   map[string]any{},
				Resources: []string{"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/sa"},
				Status: &rpv1.RecipeStatus{
					TemplateKind: recipes.TemplateKindBicep,
					TemplatePath: "br:mcr.microsoft.com/bicep/avm/res/storage/storage-account:0.14.3",
				},
			},
		},
		{
			desc: "direct module without outputs mapping - pass through all",
			definition: recipes.EnvironmentDefinition{
				TemplatePath: "br:mcr.microsoft.com/bicep/avm/res/storage/storage-account:0.14.3",
			},
			outputs: map[string]any{
				"storageEndpoint": map[string]any{"type": "string", "value": "https://sa.blob.core.windows.net"},
				"storageName":     map[string]any{"type": "string", "value": "mystorageaccount"},
			},
			resources:   nil,
			expectedErr: nil,
			expectedResponse: &recipes.RecipeOutput{
				Values: map[string]any{
					"storageEndpoint": "https://sa.blob.core.windows.net",
					"storageName":     "mystorageaccount",
				},
				Secrets: map[string]any{},
				Status: &rpv1.RecipeStatus{
					TemplateKind: recipes.TemplateKindBicep,
					TemplatePath: "br:mcr.microsoft.com/bicep/avm/res/storage/storage-account:0.14.3",
				},
			},
		},
		{
			desc: "direct module without mapping - secure outputs routed to secrets",
			definition: recipes.EnvironmentDefinition{
				TemplatePath: "br:mcr.microsoft.com/bicep/avm/res/storage/storage-account:0.14.3",
			},
			outputs: map[string]any{
				"endpoint":  map[string]any{"type": "string", "value": "https://sa.blob.core.windows.net"},
				"accessKey": map[string]any{"type": "securestring", "value": "s3cr3t"},
				"config":    map[string]any{"type": "secureObject", "value": map[string]any{"token": "abc"}},
			},
			resources: nil,
			expectedResponse: &recipes.RecipeOutput{
				Values: map[string]any{"endpoint": "https://sa.blob.core.windows.net"},
				Secrets: map[string]any{
					"accessKey": "s3cr3t",
					"config":    map[string]any{"token": "abc"},
				},
				Status: &rpv1.RecipeStatus{
					TemplateKind: recipes.TemplateKindBicep,
					TemplatePath: "br:mcr.microsoft.com/bicep/avm/res/storage/storage-account:0.14.3",
				},
			},
		},
		{
			desc: "direct module with mapping - secure output mapped to secret property",
			definition: recipes.EnvironmentDefinition{
				TemplatePath: "br:mcr.microsoft.com/bicep/avm/res/storage/storage-account:0.14.3",
				Outputs:      map[string]string{"endpoint": "storageEndpoint", "password": "accessKey"},
			},
			outputs: map[string]any{
				"storageEndpoint": map[string]any{"type": "string", "value": "https://sa.blob.core.windows.net"},
				"accessKey":       map[string]any{"type": "securestring", "value": "s3cr3t"},
			},
			resources: nil,
			expectedResponse: &recipes.RecipeOutput{
				Values:  map[string]any{"endpoint": "https://sa.blob.core.windows.net"},
				Secrets: map[string]any{"password": "s3cr3t"},
				Status: &rpv1.RecipeStatus{
					TemplateKind: recipes.TemplateKindBicep,
					TemplatePath: "br:mcr.microsoft.com/bicep/avm/res/storage/storage-account:0.14.3",
				},
			},
		},
		{
			desc: "direct module with secretOutputs mapping - plain output forced to secret (AVM)",
			definition: recipes.EnvironmentDefinition{
				TemplatePath:  "br:mcr.microsoft.com/bicep/avm/res/event-hub/namespace:0.14.2",
				Outputs:       map[string]string{"host": "name"},
				SecretOutputs: map[string]string{"connectionString": "primaryConnectionString"},
			},
			outputs: map[string]any{
				// The AVM module declares primaryConnectionString as a plain string output, not securestring.
				"name":                    map[string]any{"type": "string", "value": "myhub"},
				"primaryConnectionString": map[string]any{"type": "string", "value": "Endpoint=sb://myhub/;SharedAccessKey=abc"},
			},
			resources: nil,
			expectedResponse: &recipes.RecipeOutput{
				Values:  map[string]any{"host": "myhub"},
				Secrets: map[string]any{"connectionString": "Endpoint=sb://myhub/;SharedAccessKey=abc"},
				Status: &rpv1.RecipeStatus{
					TemplateKind: recipes.TemplateKindBicep,
					TemplatePath: "br:mcr.microsoft.com/bicep/avm/res/event-hub/namespace:0.14.2",
				},
			},
		},
		{
			desc: "module with result and no outputs mapping - wrapped behavior",
			definition: recipes.EnvironmentDefinition{
				TemplatePath: "radiusdev.azurecr.io/recipes/mongo:1.0",
			},
			outputs: map[string]any{
				"result": map[string]any{
					"value": map[string]any{
						"values":    map[string]any{"host": "mongohost"},
						"secrets":   map[string]any{"connStr": "mongodb://..."},
						"resources": []any{"res1"},
					},
				},
			},
			resources: nil,
			expectedResponse: &recipes.RecipeOutput{
				Values:    map[string]any{"host": "mongohost"},
				Secrets:   map[string]any{"connStr": "mongodb://..."},
				Resources: []string{"res1"},
				Status: &rpv1.RecipeStatus{
					TemplateKind: recipes.TemplateKindBicep,
					TemplatePath: "radiusdev.azurecr.io/recipes/mongo:1.0",
				},
			},
		},
		{
			desc: "module with both result and outputs mapping - outputs wins",
			definition: recipes.EnvironmentDefinition{
				TemplatePath: "br:myregistry/module:1.0",
				Outputs:      map[string]string{"host": "hostname"},
			},
			outputs: map[string]any{
				"result": map[string]any{
					"value": map[string]any{"values": map[string]any{"host": "from-result"}},
				},
				"hostname": map[string]any{"type": "string", "value": "from-arm-output"},
			},
			resources: nil,
			expectedResponse: &recipes.RecipeOutput{
				Values:  map[string]any{"host": "from-arm-output"},
				Secrets: map[string]any{},
				Status: &rpv1.RecipeStatus{
					TemplateKind: recipes.TemplateKindBicep,
					TemplatePath: "br:myregistry/module:1.0",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			resp, err := d.prepareRecipeResponse(tt.definition, tt.outputs, tt.resources)
			require.Equal(t, tt.expectedErr, err)
			require.Equal(t, tt.expectedResponse, resp)
		})
	}
}

func Test_Bicep_PrepareRecipeResponse_MissingSecretOutput(t *testing.T) {
	d := &bicepDriver{}
	definition := recipes.EnvironmentDefinition{
		Name:          "eventhub",
		ResourceType:  "Demo.Messaging/kafka",
		SecretOutputs: map[string]string{"connectionString": "primaryConnectionString"},
	}
	outputs := map[string]any{
		"name":                    map[string]any{"type": "string", "value": "myhub"},
		"primaryConnectionString": map[string]any{"type": "string", "value": nil},
	}

	response, err := d.prepareRecipeResponse(definition, outputs, nil)
	require.Equal(t, &recipes.RecipeOutput{}, response)
	require.EqualError(t, err, `recipe "eventhub" for resource type "Demo.Messaging/kafka": invalid outputs mapping: missing deployment output values for secrets["connectionString"] -> "primaryConnectionString"; available deployment outputs: "name"`)

	var missingOutputErr *recipes_util.MissingOutputValuesError
	require.ErrorAs(t, err, &missingOutputErr)
}

func Test_WrapARMParameters(t *testing.T) {
	tests := []struct {
		name     string
		params   map[string]any
		expected map[string]any
	}{
		{
			name:     "nil params returns empty map",
			params:   nil,
			expected: map[string]any{},
		},
		{
			name:   "wraps values in ARM format",
			params: map[string]any{"name": "mysa", "sku": "Standard"},
			expected: map[string]any{
				"name": map[string]any{"value": "mysa"},
				"sku":  map[string]any{"value": "Standard"},
			},
		},
		{
			name:   "skips nil values",
			params: map[string]any{"name": "mysa", "optional": nil},
			expected: map[string]any{
				"name": map[string]any{"value": "mysa"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := wrapARMParameters(tt.params)
			require.Equal(t, tt.expected, result)
		})
	}
}

func Test_Bicep_Execute_AddsAWSProviderResourceIDs(t *testing.T) {
	const bucketID = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/my-bucket"
	const queueID = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.SQS/Queue/my-queue"

	ts := registrytest.NewFakeRegistryServer(t)
	t.Cleanup(ts.CloseServer)
	deploymentClient := &deploymentClientSpy{
		response: &clients.ClientCreateOrUpdateResponse{
			Properties: &armdeployments.DeploymentPropertiesExtended{
				// The recipe deploys the bucket and returns an existing queue in result.resources.
				OutputResources: []*armdeployments.ResourceReference{{ID: new(bucketID)}},
				Outputs: map[string]any{
					recipes.ResultPropertyName: map[string]any{
						"type":  "object",
						"value": map[string]any{"resources": []any{queueID}},
					},
				},
			},
		},
	}

	ctrl := gomock.NewController(t)
	client := processors.NewMockResourceClient(ctrl)
	client.EXPECT().GetProperties(gomock.Any(), bucketID).Return(map[string]any{"Arn": "arn:aws:s3:::my-bucket", "BucketName": "my-bucket"}, nil)
	client.EXPECT().GetProperties(gomock.Any(), queueID).Return(map[string]any{"Arn": "arn:aws:sqs:us-west-2:123456789012:my-queue"}, nil)

	d := &bicepDriver{
		DeploymentClient:      deploymentClient,
		RegistryClient:        ts.TestServer.Client(),
		resourceClientFactory: func(*rest.Config) processors.ResourceClient { return client },
	}

	result, err := d.Execute(t.Context(), driver.ExecuteOptions{
		Recipe: recipes.ResourceMetadata{
			Name:          "test-resource",
			ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/test-resource",
			EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
		},
		Definition: recipes.EnvironmentDefinition{
			Name:         "aws-recipe",
			Driver:       recipes.TemplateKindBicep,
			TemplatePath: ts.TestImageURL,
		},
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{bucketID, queueID}, result.Resources)
	require.Equal(t, "arn:aws:s3:::my-bucket", result.ProviderResourceID(bucketID))
	require.Equal(t, "arn:aws:sqs:us-west-2:123456789012:my-queue", result.ProviderResourceID(queueID))
}

func Test_Bicep_AddAWSProviderResourceIDs(t *testing.T) {
	const (
		prefix = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/"
		// AWS::S3::Bucket keeps its ARN in Arn.
		bucketID = prefix + "AWS.S3/Bucket/my-bucket"
		// AWS::SNS::Topic keeps its ARN in TopicArn, a <ResourceName>Arn property.
		topicID = prefix + "AWS.SNS/Topic/arn:aws:sns:us-west-2:123456789012:my-topic"
		// AWS::IAM::ManagedPolicy keeps its ARN in PolicyArn, its read-only primary identifier.
		policyID = prefix + "AWS.IAM/ManagedPolicy/my-policy"
		// AWS::GameLift::ContainerFleet keeps its ARN in FleetArn, a hand-reviewed decision. Its other *Arn
		// properties are container group definitions.
		fleetID = prefix + "AWS.GameLift/ContainerFleet/fleet-1"
		// AWS::EC2::VPC has no ARN property, so it isn't read.
		vpcID = prefix + "AWS.EC2/VPC/vpc-0123456789abcdef0"
		// AWS::Redshift::Cluster only has unrelated *Arn properties, so it isn't read.
		clusterID = prefix + "AWS.Redshift/Cluster/my-cluster"
		// AWS::SNS::TopicInlinePolicy is identified by its topic's ARN, which isn't its own ARN.
		topicPolicyID = prefix + "AWS.SNS/TopicInlinePolicy/arn:aws:sns:us-west-2:123456789012:my-topic"
		// AWS::Example::Thing isn't in the catalog, so the Arn, ARN, or arn property is used.
		unknownID = prefix + "AWS.Example/Thing/thing-1"
		// The mapped property isn't an ARN.
		invalidID = prefix + "AWS.S3/Bucket/invalid"
		// The read fails.
		failedID = prefix + "AWS.S3/Bucket/failed"
		azureID  = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/account"
		k8sID    = "/planes/kubernetes/local/namespaces/default/providers/core/Secret/my-secret"
	)

	ctrl := gomock.NewController(t)
	client := processors.NewMockResourceClient(ctrl)
	client.EXPECT().GetProperties(gomock.Any(), bucketID).Return(map[string]any{"Arn": "arn:aws:s3:::my-bucket"}, nil)
	client.EXPECT().GetProperties(gomock.Any(), topicID).Return(map[string]any{"TopicArn": "arn:aws:sns:us-west-2:123456789012:my-topic"}, nil)
	client.EXPECT().GetProperties(gomock.Any(), policyID).Return(map[string]any{"PolicyArn": "arn:aws:iam::123456789012:policy/my-policy"}, nil)
	client.EXPECT().GetProperties(gomock.Any(), fleetID).Return(map[string]any{
		"GameServerContainerGroupDefinitionArn": "arn:aws:gamelift:us-west-2:123456789012:containergroupdefinition/game:1",
		"FleetArn":                              "arn:aws:gamelift:us-west-2:123456789012:containerfleet/fleet-1",
		"Arn":                                   "arn:aws:gamelift:us-west-2:123456789012:not-the-mapped-property",
	}, nil)
	client.EXPECT().GetProperties(gomock.Any(), unknownID).Return(map[string]any{"ARN": "arn:aws:example:us-west-2:123456789012:thing/thing-1"}, nil)
	client.EXPECT().GetProperties(gomock.Any(), invalidID).Return(map[string]any{"Arn": "not-an-arn"}, nil)
	client.EXPECT().GetProperties(gomock.Any(), failedID).Return(nil, errors.New("access denied"))

	factoryCalls := 0
	d := &bicepDriver{resourceClientFactory: func(config *rest.Config) processors.ResourceClient {
		require.Nil(t, config)
		factoryCalls++
		return client
	}}

	output := &recipes.RecipeOutput{Resources: []string{
		bucketID, topicID, policyID, fleetID, vpcID, clusterID, topicPolicyID, unknownID, invalidID, failedID, azureID, k8sID, "not-a-resource-id",
	}}
	d.addAWSProviderResourceIDs(t.Context(), output)

	require.Equal(t, 1, factoryCalls)
	require.Equal(t, map[string]string{
		bucketID:  "arn:aws:s3:::my-bucket",
		topicID:   "arn:aws:sns:us-west-2:123456789012:my-topic",
		policyID:  "arn:aws:iam::123456789012:policy/my-policy",
		fleetID:   "arn:aws:gamelift:us-west-2:123456789012:containerfleet/fleet-1",
		unknownID: "arn:aws:example:us-west-2:123456789012:thing/thing-1",
	}, output.ProviderResourceIDs)
}

// A resource the recipe references with existing has no record in UCP, so GET returns 404 with the no-record code. The
// driver then reads it by the AWS identifier at the end of its ID. A 404 with any other code is for an alias whose
// resource is gone, and other read errors are not retried either.
func Test_Bicep_AddAWSProviderResourceIDs_NoRecord(t *testing.T) {
	const (
		prefix     = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.S3/Bucket/"
		existingID = prefix + "existing-bucket"
		missingID  = prefix + "missing-bucket"
		goneID     = prefix + "gone-bucket"
		deniedID   = prefix + "denied-bucket"
	)
	noRecord := &processors.ResourceError{ID: existingID, Inner: &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: clients.AWSResourceNoRecordCode}}
	notFound := &processors.ResourceError{ID: goneID, Inner: &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: v1.CodeNotFound}}

	ctrl := gomock.NewController(t)
	client := processors.NewMockResourceClient(ctrl)
	client.EXPECT().GetProperties(gomock.Any(), existingID).Return(nil, noRecord)
	client.EXPECT().GetAWSPropertiesByIdentifier(gomock.Any(), existingID).Return(map[string]any{"Arn": "arn:aws:s3:::existing-bucket"}, nil)
	client.EXPECT().GetProperties(gomock.Any(), missingID).Return(nil, noRecord)
	client.EXPECT().GetAWSPropertiesByIdentifier(gomock.Any(), missingID).Return(nil, notFound)
	// The mock fails the test if GetAWSPropertiesByIdentifier is called for goneID.
	client.EXPECT().GetProperties(gomock.Any(), goneID).Return(nil, notFound)
	client.EXPECT().GetProperties(gomock.Any(), deniedID).Return(nil, &azcore.ResponseError{StatusCode: http.StatusForbidden})

	d := &bicepDriver{resourceClientFactory: func(*rest.Config) processors.ResourceClient { return client }}
	output := &recipes.RecipeOutput{Resources: []string{existingID, missingID, goneID, deniedID}}
	d.addAWSProviderResourceIDs(t.Context(), output)

	require.Equal(t, map[string]string{existingID: "arn:aws:s3:::existing-bucket"}, output.ProviderResourceIDs)
}

func Test_Bicep_AddAWSProviderResourceIDs_NoResourceClient(t *testing.T) {
	const bucketID = "/planes/aws/aws/accounts/123456789012/regions/global/providers/AWS.S3/Bucket/my-bucket"

	d := &bicepDriver{}
	output := &recipes.RecipeOutput{Resources: []string{bucketID}}
	d.addAWSProviderResourceIDs(t.Context(), output)

	require.Empty(t, output.ProviderResourceIDs)
}

func Test_Bicep_AddAWSProviderResourceIDs_FactoryReturnsNil(t *testing.T) {
	const bucketID = "/planes/aws/aws/accounts/123456789012/regions/global/providers/AWS.S3/Bucket/my-bucket"

	d := &bicepDriver{resourceClientFactory: func(*rest.Config) processors.ResourceClient { return nil }}
	output := &recipes.RecipeOutput{Resources: []string{bucketID}}
	d.addAWSProviderResourceIDs(t.Context(), output)

	require.Empty(t, output.ProviderResourceIDs)
}

// Cloud Control returns a log group ARN with a trailing ":*". The driver stores it without the suffix, the same value
// the Terraform driver stores for the same log group.
func Test_Bicep_AddAWSProviderResourceIDs_LogGroup(t *testing.T) {
	const logGroupID = "/planes/aws/aws/accounts/179022619019/regions/us-east-2/providers/AWS.Logs/LogGroup/orders"

	ctrl := gomock.NewController(t)
	client := processors.NewMockResourceClient(ctrl)
	client.EXPECT().GetProperties(gomock.Any(), logGroupID).Return(map[string]any{"Arn": "arn:aws:logs:us-east-2:179022619019:log-group:orders:*"}, nil)

	d := &bicepDriver{resourceClientFactory: func(*rest.Config) processors.ResourceClient { return client }}
	output := &recipes.RecipeOutput{Resources: []string{logGroupID}}
	d.addAWSProviderResourceIDs(t.Context(), output)

	require.Equal(t, "arn:aws:logs:us-east-2:179022619019:log-group:orders", output.ProviderResourceID(logGroupID))
}

func Test_Bicep_AddAWSProviderResourceIDs_IDsDifferingByCase(t *testing.T) {
	const lowerID = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.SNS/Topic/arn:aws:sns:us-west-2:123456789012:orders"
	const upperID = "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.SNS/Topic/arn:aws:sns:us-west-2:123456789012:Orders"

	ctrl := gomock.NewController(t)
	client := processors.NewMockResourceClient(ctrl)
	client.EXPECT().GetProperties(gomock.Any(), lowerID).Return(map[string]any{"TopicArn": "arn:aws:sns:us-west-2:123456789012:orders"}, nil)
	client.EXPECT().GetProperties(gomock.Any(), upperID).Return(map[string]any{"TopicArn": "arn:aws:sns:us-west-2:123456789012:Orders"}, nil)

	d := &bicepDriver{resourceClientFactory: func(*rest.Config) processors.ResourceClient { return client }}
	output := &recipes.RecipeOutput{Resources: []string{lowerID, upperID}}
	d.addAWSProviderResourceIDs(t.Context(), output)

	require.Equal(t, "arn:aws:sns:us-west-2:123456789012:orders", output.ProviderResourceID(lowerID))
	require.Equal(t, "arn:aws:sns:us-west-2:123456789012:Orders", output.ProviderResourceID(upperID))
}

const (
	fakeRegistryUser     = "user"
	fakeRegistryPassword = "pass"
	publicRegistryHost   = "public.example.com"
	dockerHubHost        = "registry-1.docker.io"
	dockerHubAuthHost    = "auth.docker.io"
	bearerPrefix         = "Bearer "
)

// registryRequest records one request that fakeRegistries received.
type registryRequest struct{ scheme, host, authorization string }

func (r registryRequest) sentCredentials() bool {
	return r.authorization == "Basic" || r.authorization == bearerPrefix+"pull"
}

// fakeRegistries replaces http.DefaultTransport, which ORAS uses for every request the
// driver makes. Docker Hub issues a "pull" token for valid basic credentials and an
// "anonymous" token otherwise. Anonymous tokens can pull only library/ repositories.
// public.example.com needs no credentials. Every other host needs basic credentials.
type fakeRegistries struct {
	mu       sync.Mutex
	requests []registryRequest
	manifest []byte
	layer    []byte
}

func newFakeRegistries(t *testing.T) *fakeRegistries {
	t.Helper()
	layer := []byte(`{"parameters":{"name":{"type":"string"}}}`)
	f := &fakeRegistries{
		layer:    layer,
		manifest: []byte(`{"layers":[{"digest":"` + digest.FromBytes(layer).String() + `"}]}`),
	}
	original := http.DefaultTransport
	http.DefaultTransport = f
	t.Cleanup(func() { http.DefaultTransport = original })
	return f
}

func (f *fakeRegistries) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	f.serve(recorder, req)
	resp := recorder.Result()
	resp.Request = req
	return resp, nil
}

func (f *fakeRegistries) take() []registryRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	requests := f.requests
	f.requests = nil
	return requests
}

func (f *fakeRegistries) serve(w http.ResponseWriter, r *http.Request) {
	authorization := r.Header.Get("Authorization")
	if strings.HasPrefix(authorization, "Basic ") {
		authorization = "Basic"
	}
	f.mu.Lock()
	f.requests = append(f.requests, registryRequest{scheme: r.URL.Scheme, host: r.URL.Host, authorization: authorization})
	f.mu.Unlock()

	switch r.URL.Host {
	case dockerHubAuthHost:
		token := "anonymous"
		if user, password, ok := r.BasicAuth(); ok {
			if user != fakeRegistryUser || password != fakeRegistryPassword {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			token = "pull"
		}
		// A failed write means the client went away. The client then fails the test.
		_ = json.NewEncoder(w).Encode(map[string]string{"token": token})
		return
	case dockerHubHost:
		official := strings.HasPrefix(r.URL.Path, "/v2/library/")
		if authorization != bearerPrefix+"pull" && (!official || authorization != bearerPrefix+"anonymous") {
			w.Header().Set("WWW-Authenticate", bearerPrefix+`realm="https://auth.docker.io/token",service="registry.docker.io"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	case publicRegistryHost:
	default:
		if user, password, ok := r.BasicAuth(); !ok || user != fakeRegistryUser || password != fakeRegistryPassword {
			w.Header().Set("WWW-Authenticate", `Basic realm="private"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	var body []byte
	var contentType string
	switch {
	case strings.Contains(r.URL.Path, "/manifests/"):
		body, contentType = f.manifest, ocispec.MediaTypeImageManifest
	case strings.Contains(r.URL.Path, "/blobs/"):
		body, contentType = f.layer, ocispec.MediaTypeImageLayer
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Docker-Content-Digest", digest.FromBytes(body).String())
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodGet {
		// A failed write means the client went away. The client then fails the test.
		_, _ = w.Write(body)
	}
}

type registrySecret struct{ secretType, user, password string }

var (
	validRegistrySecret   = registrySecret{"basicAuthentication", fakeRegistryUser, fakeRegistryPassword}
	wrongPasswordSecret   = registrySecret{"basicAuthentication", fakeRegistryUser, "wrong"}
	unsupportedSecretType = registrySecret{"notAType", fakeRegistryUser, fakeRegistryPassword}
)

type registryAuthCase struct {
	name      string
	path      string
	plainHTTP bool
	// keys are the registry authentication keys that all point to the same secret.
	keys   []string
	secret *registrySecret
	// wantCode, when set, is the expected error code. wantErr, when set, is a substring of the error.
	// When both are empty, the call must succeed with the recipe parameters.
	wantCode string
	wantErr  string
	// wantCreds lists exactly the hosts that receive credentials.
	wantCreds []string
	// wantHosts, when set, lists exactly the registry hosts that are contacted.
	wantHosts  []string
	noRequests bool
}

func (tc registryAuthCase) options() driver.BaseOptions {
	secret := validRegistrySecret
	if tc.secret != nil {
		secret = *tc.secret
	}
	authentication := map[string]corerp_datamodel.RegistrySecretConfig{}
	for _, key := range tc.keys {
		authentication[key] = corerp_datamodel.RegistrySecretConfig{Secret: "creds"}
	}
	return driver.BaseOptions{
		Configuration: recipes.Configuration{RecipeConfig: corerp_datamodel.RecipeConfigProperties{
			Bicep: corerp_datamodel.BicepConfigProperties{Authentication: authentication},
		}},
		Secrets: map[string]recipes.SecretData{
			"creds": {Type: secret.secretType, Data: map[string]string{"username": secret.user, "password": secret.password}},
		},
		Definition: recipes.EnvironmentDefinition{
			Name:         "redis",
			Driver:       recipes.TemplateKindBicep,
			TemplatePath: tc.path,
			PlainHTTP:    tc.plainHTTP,
			ResourceType: "Applications.Datastores/redisCaches",
		},
	}
}

// errorCode returns the code of a recipe or client error, or "" for any other error.
func errorCode(err error) string {
	if recipeErr, ok := errors.AsType[*recipes.RecipeError](err); ok {
		return recipeErr.ErrorDetails.Code
	}
	if clientErr, ok := errors.AsType[*v1.ErrClientRP](err); ok {
		return clientErr.Code
	}
	return ""
}

// runRegistryAuthCase calls the driver and checks the result, which hosts received
// credentials, and that plainHttp, not the scheme in the path, selects the transport.
func runRegistryAuthCase(t *testing.T, f *fakeRegistries, tc registryAuthCase, call func(driver.BaseOptions) (map[string]any, error)) {
	t.Run(tc.name, func(t *testing.T) {
		// The anonymous client caches Docker Hub tokens across calls.
		cache := auth.DefaultClient.Cache
		auth.DefaultClient.Cache = auth.NewCache()
		t.Cleanup(func() { auth.DefaultClient.Cache = cache })
		f.take()

		data, err := call(tc.options())

		requests := f.take()
		wantScheme := "https"
		if tc.plainHTTP {
			wantScheme = "http"
		}
		creds, hosts := map[string]bool{}, map[string]bool{}
		for _, r := range requests {
			if r.host != dockerHubAuthHost {
				require.Equalf(t, wantScheme, r.scheme, "scheme for %s", r.host)
				hosts[r.host] = true
			}
			if r.sentCredentials() {
				creds[r.host] = true
			}
		}
		if tc.noRequests {
			require.Empty(t, requests, "no registry or token request is expected")
		} else {
			require.NotEmpty(t, requests)
		}
		require.ElementsMatch(t, tc.wantCreds, slices.Collect(maps.Keys(creds)), "hosts that received credentials")
		if tc.wantHosts != nil {
			require.ElementsMatch(t, tc.wantHosts, slices.Collect(maps.Keys(hosts)), "registry hosts contacted")
		}

		if tc.wantCode == "" && tc.wantErr == "" {
			require.NoError(t, err)
			require.Equal(t, map[string]any{"name": map[string]any{"type": "string"}}, data["parameters"])
			return
		}
		require.Error(t, err)
		require.Equal(t, tc.wantCode, errorCode(err), err.Error())
		require.ErrorContains(t, err, tc.wantErr)
	})
}

// offDriver is a bicep driver in authorization mode off.
var offDriver = &bicepDriver{options: BicepOptions{AuthorizationMode: authz.ModeOff}}

// Test_Bicep_GetRecipeMetadata_RegistryAuthentication replaces http.DefaultTransport,
// so it must not run in parallel.
func Test_Bicep_GetRecipeMetadata_RegistryAuthentication(t *testing.T) {
	f := newFakeRegistries(t)
	manifestDigest := digest.FromBytes(f.manifest).String()
	private := "registry.example.com:5000"
	acr := "myreg.azurecr.io"
	dockerHub := []string{dockerHubAuthHost, dockerHubHost}
	fetchFailed := recipes.RecipeLanguageFailure

	testset := []registryAuthCase{
		// Private registry with basic authentication.
		{name: "port and tag", path: private + "/recipes/redis:1.0", keys: []string{private}, wantCreds: []string{private}},
		{name: "port and digest", path: private + "/recipes/redis@" + manifestDigest, keys: []string{private}, wantCreds: []string{private}},
		{name: "tag and digest", path: acr + "/recipes/redis:1.0@" + manifestDigest, keys: []string{acr}, wantCreds: []string{acr}},
		{name: "IPv6 and port", path: "[::1]:5000/recipes/redis:1.0", keys: []string{"[::1]:5000"}, wantCreds: []string{"[::1]:5000"}},
		{name: "http scheme with plainHttp", path: "http://" + private + "/recipes/redis:1.0", plainHTTP: true, keys: []string{private}, wantCreds: []string{private}},
		{name: "https scheme", path: "https://" + acr + "/recipes/redis:1.0", keys: []string{acr}, wantCreds: []string{acr}},
		{name: "https scheme and digest", path: "https://" + acr + "/recipes/redis@" + manifestDigest, keys: []string{acr}, wantCreds: []string{acr}},
		{name: "https scheme, plainHttp true sends http", path: "https://" + private + "/recipes/redis:1.0", plainHTTP: true, keys: []string{private}, wantCreds: []string{private}},
		{name: "http scheme, plainHttp false sends https", path: "http://" + private + "/recipes/redis:1.0", keys: []string{private}, wantCreds: []string{private}},

		// Registry without credentials. plainHttp selects the scheme.
		{name: "public, https scheme, plainHttp true sends http", path: "https://" + publicRegistryHost + "/recipes/redis:1.0", plainHTTP: true},
		{name: "public, http scheme, plainHttp false sends https", path: "http://" + publicRegistryHost + "/recipes/redis:1.0"},

		// Credentials stay with their registry.
		{name: "key for another registry", path: "other.example.com/recipes/redis:1.0", keys: []string{acr}, wantCode: fetchFailed, wantHosts: []string{"other.example.com"}},
		{name: "public registry, key for another registry", path: publicRegistryHost + "/recipes/redis:1.0", keys: []string{acr}},

		// Docker Hub. The key is docker.io and requests go to registry-1.docker.io.
		{name: "Docker Hub docker.io namespace", path: "docker.io/myuser/redis:1.0", keys: []string{"docker.io"}, wantCreds: dockerHub},
		{name: "Docker Hub https scheme", path: "https://docker.io/myuser/redis:1.0", keys: []string{"docker.io"}, wantCreds: dockerHub},
		{name: "Docker Hub short name", path: "myuser/redis:1.0", keys: []string{"docker.io"}, wantCreds: dockerHub, wantHosts: []string{dockerHubHost}},
		{name: "Docker Hub short name and digest", path: "myuser/redis@" + manifestDigest, keys: []string{"docker.io"}, wantCreds: dockerHub},
		{name: "Docker Hub official image, no authentication", path: "redis:1.0", wantHosts: []string{dockerHubHost}},
		{name: "Docker Hub official image digest, no authentication", path: "redis@" + manifestDigest},
		{name: "Docker Hub official image with docker.io key sends credentials", path: "redis:1.0", keys: []string{"docker.io"}, wantCreds: dockerHub},
		{name: "Docker Hub index.docker.io path, docker.io key", path: "index.docker.io/myuser/redis:1.0", keys: []string{"docker.io"}, wantCreds: dockerHub},
		{name: "Docker Hub registry-1.docker.io path and key", path: "registry-1.docker.io/myuser/redis:1.0", keys: []string{"registry-1.docker.io"}, wantCreds: dockerHub},

		// Keys that do not match the normalized registry.
		{name: "Docker Hub namespace key", path: "myuser/redis:1.0", keys: []string{"myuser"}, wantCode: fetchFailed},
		{name: "Docker Hub index.docker.io key", path: "index.docker.io/myuser/redis:1.0", keys: []string{"index.docker.io"}, wantCode: fetchFailed},
		{name: "key case differs", path: "MyReg.example.com/recipes/redis:1.0", keys: []string{"myreg.example.com"}, wantCode: fetchFailed},
		{name: "explicit 443, key without port", path: acr + ":443/recipes/redis:1.0", keys: []string{acr}, wantCode: fetchFailed},
		{name: "key with scheme", path: acr + "/recipes/redis:1.0", keys: []string{"https://" + acr}, wantCode: fetchFailed},
		{name: "in-cluster name without dot or port goes to Docker Hub", path: "registry/recipes/redis:1.0", keys: []string{"registry"}, wantCode: fetchFailed, wantHosts: []string{dockerHubHost}},

		// Paths that are not valid send no registry or token request.
		{name: "uppercase scheme", path: "HTTPS://" + acr + "/recipes/redis:1.0", keys: []string{acr}, wantCode: v1.CodeInvalid, wantErr: "invalid path", noRequests: true},
		{name: "oci scheme", path: "oci://" + acr + "/recipes/redis:1.0", keys: []string{acr}, wantCode: v1.CodeInvalid, wantErr: "invalid path", noRequests: true},
		{name: "bicep br: syntax", path: "br:" + acr + "/recipes/redis:1.0", keys: []string{acr}, wantCode: v1.CodeInvalid, wantErr: "invalid path", noRequests: true},
		{name: "bicep br: syntax skips auth client setup", path: "br:" + acr + "/recipes/redis:1.0", keys: []string{acr}, secret: &unsupportedSecretType, wantCode: v1.CodeInvalid, wantErr: "invalid path", noRequests: true},
		{name: "uppercase repository", path: acr + "/Recipes/redis:1.0", keys: []string{acr}, wantCode: v1.CodeInvalid, wantErr: "invalid path", noRequests: true},
		{name: "bracketed host that is not an IP address", path: "[000]:0000/000000", wantCode: v1.CodeInvalid, wantErr: "invalid path", noRequests: true},

		// Authentication failures on valid paths still fail.
		{name: "unsupported secret type", path: acr + "/recipes/redis:1.0", keys: []string{acr}, secret: &unsupportedSecretType, wantErr: "invalid type", noRequests: true},
		{name: "wrong password", path: private + "/recipes/redis:1.0", keys: []string{private}, secret: &wrongPasswordSecret, wantCode: fetchFailed, wantCreds: []string{private}},
		{name: "https scheme, wrong password", path: "https://" + acr + "/recipes/redis:1.0", keys: []string{acr}, secret: &wrongPasswordSecret, wantCode: fetchFailed, wantCreds: []string{acr}},
	}
	for _, tc := range testset {
		runRegistryAuthCase(t, f, tc, func(opts driver.BaseOptions) (map[string]any, error) {
			return (offDriver).GetRecipeMetadata(t.Context(), opts)
		})
	}
}

// Test_Bicep_Execute_RegistryAuthenticationErrors checks that Execute wraps download
// failures as RecipeDownloadFailed and returns auth client errors unchanged. It replaces
// http.DefaultTransport, so it must not run in parallel.
func Test_Bicep_Execute_RegistryAuthenticationErrors(t *testing.T) {
	f := newFakeRegistries(t)
	acr := "myreg.azurecr.io"
	testset := []registryAuthCase{
		{name: "bicep br: syntax", path: "br:" + acr + "/recipes/redis:1.0", keys: []string{acr}, wantCode: recipes.RecipeDownloadFailed, wantErr: "invalid path", noRequests: true},
		{name: "uppercase repository", path: acr + "/Recipes/redis:1.0", keys: []string{acr}, wantCode: recipes.RecipeDownloadFailed, wantErr: "invalid path", noRequests: true},
		{name: "bracketed host that is not an IP address", path: "[000]:0000/000000", wantCode: recipes.RecipeDownloadFailed, wantErr: "invalid path", noRequests: true},
		{name: "https scheme, wrong password", path: "https://" + acr + "/recipes/redis:1.0", keys: []string{acr}, secret: &wrongPasswordSecret, wantCode: recipes.RecipeDownloadFailed, wantCreds: []string{acr}},
		{name: "unsupported secret type", path: acr + "/recipes/redis:1.0", keys: []string{acr}, secret: &unsupportedSecretType, wantErr: "invalid type", noRequests: true},
	}
	for _, tc := range testset {
		runRegistryAuthCase(t, f, tc, func(opts driver.BaseOptions) (map[string]any, error) {
			_, err := (offDriver).Execute(t.Context(), driver.ExecuteOptions{BaseOptions: opts})
			return nil, err
		})
	}
}

// Test_Bicep_RegistryAuthentication_Enforce checks that authorization mode enforce rejects
// pod-identity registry authentication before any registry request, and still accepts basic
// authentication. It replaces http.DefaultTransport, so it must not run in parallel.
func Test_Bicep_RegistryAuthentication_Enforce(t *testing.T) {
	f := newFakeRegistries(t)
	private := "registry.example.com:5000"
	enforce := &bicepDriver{options: BicepOptions{AuthorizationMode: authz.ModeEnforce}}
	calls := map[string]func(driver.BaseOptions) (map[string]any, error){
		"GetRecipeMetadata": func(opts driver.BaseOptions) (map[string]any, error) {
			return enforce.GetRecipeMetadata(t.Context(), opts)
		},
		"Execute": func(opts driver.BaseOptions) (map[string]any, error) {
			_, err := enforce.Execute(t.Context(), driver.ExecuteOptions{BaseOptions: opts})
			return nil, err
		},
	}
	for name, call := range calls {
		for _, secretType := range []string{"azureWorkloadIdentity", "awsIRSA"} {
			runRegistryAuthCase(t, f, registryAuthCase{
				name: name + " " + secretType, path: private + "/recipes/redis:1.0", keys: []string{private},
				secret:   &registrySecret{secretType, fakeRegistryUser, fakeRegistryPassword},
				wantCode: v1.CodeInvalid, wantErr: `registry authentication type "` + secretType + `" is not available in authorization mode "enforce"`, noRequests: true,
			}, call)
		}
	}
	runRegistryAuthCase(t, f, registryAuthCase{
		name: "GetRecipeMetadata basicAuthentication", path: private + "/recipes/redis:1.0", keys: []string{private}, wantCreds: []string{private},
	}, calls["GetRecipeMetadata"])
}

// Test_Bicep_RegistryAuthentication_ZeroMode checks that a driver without an authorization mode
// fails registry authentication closed, before any registry request. It replaces
// http.DefaultTransport, so it must not run in parallel.
func Test_Bicep_RegistryAuthentication_ZeroMode(t *testing.T) {
	f := newFakeRegistries(t)
	private := "registry.example.com:5000"
	for _, secretType := range []string{"azureWorkloadIdentity", "awsIRSA", "basicAuthentication"} {
		runRegistryAuthCase(t, f, registryAuthCase{
			name: secretType, path: private + "/recipes/redis:1.0", keys: []string{private},
			secret:  &registrySecret{secretType, fakeRegistryUser, fakeRegistryPassword},
			wantErr: `registry authentication requires an effective authorization mode, got ""`, noRequests: true,
		}, func(opts driver.BaseOptions) (map[string]any, error) {
			return (&bicepDriver{}).GetRecipeMetadata(t.Context(), opts)
		})
	}
}

// Pending deployments used by the cleanup inventory tests.
const (
	goneDeployment        = "/planes/radius/local/resourceGroups/test-rg/providers/Microsoft.Resources/deployments/recipe-gone"
	recoverableDeployment = "/planes/radius/local/resourceGroups/test-rg/providers/Microsoft.Resources/deployments/recipe-recoverable"
	busyDeployment        = "/planes/radius/local/resourceGroups/test-rg/providers/Microsoft.Resources/deployments/recipe-busy"
	recoveredResourceID   = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/recovered"
)

func responseError(status int, body string) error {
	return &azcore.ResponseError{StatusCode: status, RawResponse: &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}}
}

func pendingDeploymentGets() map[string]deploymentGet {
	return map[string]deploymentGet{
		goneDeployment: {err: responseError(http.StatusNoContent, "")},
		recoverableDeployment: {properties: &armdeployments.DeploymentPropertiesExtended{
			ProvisioningState: new(armdeployments.ProvisioningStateFailed),
			OutputResources:   []*armdeployments.ResourceReference{{ID: new(recoveredResourceID)}},
		}},
		busyDeployment: {err: responseError(http.StatusInternalServerError, `{"error":{"code":"InternalError","message":"boom"}}`)},
	}
}

// Test_Bicep_DeploymentOutputResources_ClassifiesRecovery sends each response through the real deployments client,
// so the errors are the ones production sees.
func Test_Bicep_DeploymentOutputResources_ClassifiesRecovery(t *testing.T) {
	const deploymentID = "/planes/radius/local/resourceGroups/test-rg/providers/Microsoft.Resources/deployments/recipe1"
	const resourceID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet"
	for _, tt := range []struct {
		name          string
		status        int
		body          string
		unrecoverable bool
		ids           []string
	}{
		// The deployment engine answers 204 for a deployment it no longer has.
		{name: "deployment engine lost the deployment", status: http.StatusNoContent, unrecoverable: true},
		{name: "deployment not found", status: http.StatusNotFound, body: `{"error":{"code":"NotFound","message":"not found"}}`, unrecoverable: true},
		{name: "finished without inventory", status: http.StatusOK, body: `{"properties":{"provisioningState":"Failed"}}`, unrecoverable: true},
		{name: "finished with an invalid inventory entry", status: http.StatusOK, body: `{"properties":{"provisioningState":"Failed","outputResources":[{"id":"invalid"}]}}`, unrecoverable: true},
		{name: "still running", status: http.StatusOK, body: `{"properties":{"provisioningState":"Running","outputResources":[]}}`},
		{name: "no provisioning state", status: http.StatusOK, body: `{}`},
		{name: "server error", status: http.StatusInternalServerError, body: `{"error":{"code":"InternalError","message":"boom"}}`},
		{name: "recovered", status: http.StatusOK, body: fmt.Sprintf(`{"properties":{"provisioningState":"Failed","outputResources":[{"id":%q}]}}`, resourceID), ids: []string{resourceID}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				require.Equal(t, http.MethodGet, req.Method)
				require.True(t, strings.EqualFold(deploymentID, req.URL.Path), req.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			t.Cleanup(ts.Close)
			client, err := clients.NewResourceDeploymentsClient(&clients.Options{
				BaseURI:          ts.URL,
				Cred:             &aztoken.AnonymousCredential{},
				ARMClientOptions: &arm.ClientOptions{ClientOptions: policy.ClientOptions{Transport: ts.Client(), Retry: policy.RetryOptions{MaxRetries: -1}}, DisableRPRegistration: true},
			})
			require.NoError(t, err)
			d := &bicepDriver{DeploymentClient: client}

			ids, err := d.deploymentOutputResources(t.Context(), deploymentID)
			if tt.ids != nil {
				require.NoError(t, err)
				require.Equal(t, tt.ids, ids)
				return
			}
			require.Error(t, err)
			require.Equal(t, tt.unrecoverable, errors.Is(err, errInventoryUnrecoverable), err.Error())
			want := recipes.RecipeDeletionFailed
			if tt.unrecoverable {
				want = recipes.RecipeCleanupInventoryUnavailable
			}
			var recipeErr *recipes.RecipeError
			require.ErrorAs(t, pendingInventoryError("my-recipe", deploymentID, err), &recipeErr)
			require.Equal(t, want, recipeErr.ErrorDetails.Code)
		})
	}
}

func Test_Bicep_Delete_PendingInventoryErrors(t *testing.T) {
	for _, tt := range []struct {
		name       string
		deployment string
		code       string
		message    string
	}{
		{name: "unrecoverable inventory blocks with a force hint", deployment: goneDeployment, code: recipes.RecipeCleanupInventoryUnavailable, message: "--force"},
		{name: "transient error asks to retry", deployment: busyDeployment, code: recipes.RecipeDeletionFailed, message: "Try the delete again"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The mock resource client fails the test if anything is deleted.
			d, _, _, _ := setupDeleteInputs(t)
			d.DeploymentClient = &deploymentClientSpy{earlier: pendingDeploymentGets()}
			err := d.Delete(t.Context(), driver.DeleteOptions{
				BaseOptions: driver.BaseOptions{Recipe: recipes.ResourceMetadata{Name: "my-recipe"}},
				OutputResources: []rpv1.OutputResource{
					{ID: resources.MustParse(recoveredResourceID), RadiusManaged: new(true)},
				},
				PendingDeployments: []string{tt.deployment},
				PersistCleanup: func(context.Context, []rpv1.OutputResource, []string) error {
					t.Fatal("nothing was recovered, so nothing should be saved")
					return nil
				},
			})
			var recipeErr *recipes.RecipeError
			require.ErrorAs(t, err, &recipeErr)
			require.Equal(t, tt.code, recipeErr.ErrorDetails.Code)
			require.Contains(t, recipeErr.ErrorDetails.Message, tt.deployment)
			require.Contains(t, recipeErr.ErrorDetails.Message, `"my-recipe"`)
			require.Contains(t, recipeErr.ErrorDetails.Message, tt.message)
		})
	}
}

func Test_Bicep_Delete_ForceSkipsUnrecoverablePendingDeployments(t *testing.T) {
	const knownResourceID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/known"
	d, resourceClient, _, _ := setupDeleteInputs(t)
	d.DeploymentClient = &deploymentClientSpy{earlier: pendingDeploymentGets()}

	var saved [][]string
	resourceClient.EXPECT().Delete(gomock.Any(), knownResourceID).Return(nil)
	resourceClient.EXPECT().Delete(gomock.Any(), recoveredResourceID).DoAndReturn(func(context.Context, string) error {
		require.NotEmpty(t, saved, "recovered inventory is saved before infrastructure is deleted")
		return nil
	})
	err := d.Delete(t.Context(), driver.DeleteOptions{
		OutputResources:    []rpv1.OutputResource{{ID: resources.MustParse(knownResourceID), RadiusManaged: new(true)}},
		PendingDeployments: []string{goneDeployment, recoverableDeployment, busyDeployment},
		Force:              true,
		PersistCleanup: func(_ context.Context, outputs []rpv1.OutputResource, pending []string) error {
			require.Len(t, outputs, 2)
			saved = append(saved, pending)
			return nil
		},
	})
	require.NoError(t, err)
	// The skipped deployment stays pending, so a later delete without force still reports it.
	require.Equal(t, [][]string{{goneDeployment, busyDeployment}}, saved)
}

func Test_Bicep_Execute_RecoversPendingDeployments(t *testing.T) {
	const previousID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/previous"
	const newID = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/new"
	for _, tt := range []struct {
		name      string
		succeeds  bool
		rejected  bool
		resolved  []string
		resources []string
	}{
		// A successful deployment resolves every pending deployment except the transient one, and garbage
		// collection deletes the recovered resource.
		{name: "successful deployment", succeeds: true, resolved: []string{recoverableDeployment, goneDeployment}, resources: []string{newID}},
		// A failed deployment keeps the recovered resource and only resolves the recovered deployment.
		{name: "failed deployment", resolved: []string{recoverableDeployment}, resources: []string{newID, recoveredResourceID}},
		// A rejected submission created nothing, but the recovered inventory is still kept.
		{name: "rejected submission", rejected: true, resolved: []string{recoverableDeployment}, resources: []string{recoveredResourceID}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts := registrytest.NewFakeRegistryServer(t)
			t.Cleanup(ts.CloseServer)
			client := &deploymentClientSpy{
				response: &clients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{
					ProvisioningState: new(armdeployments.ProvisioningStateSucceeded),
					OutputResources:   []*armdeployments.ResourceReference{{ID: new(newID)}},
				}},
				getResponse: clients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{
					ProvisioningState: new(armdeployments.ProvisioningStateFailed),
					OutputResources:   []*armdeployments.ResourceReference{{ID: new(newID)}},
				}},
				earlier: pendingDeploymentGets(),
			}
			if !tt.succeeds {
				client.pollErr = errors.New("deployment failed")
			}
			if tt.rejected {
				client.createErr = responseError(http.StatusBadRequest, `{"error":{"code":"InvalidTemplate","message":"invalid template"}}`)
			}
			d, resourceClient, _, _ := setupDeleteInputs(t)
			d.DeploymentClient = client
			d.RegistryClient = ts.TestServer.Client()
			if tt.succeeds {
				resourceClient.EXPECT().Delete(gomock.Any(), previousID).Return(nil)
				resourceClient.EXPECT().Delete(gomock.Any(), recoveredResourceID).Return(nil)
			}

			output, err := d.Execute(t.Context(), driver.ExecuteOptions{
				BaseOptions: driver.BaseOptions{
					Recipe: recipes.ResourceMetadata{
						Name:          "test-resource",
						ResourceID:    "/planes/radius/local/resourceGroups/test-rg/providers/Test.Resources/resources/test-resource",
						EnvironmentID: "/planes/radius/local/resourceGroups/test-rg/providers/Radius.Core/environments/env",
					},
					Definition: recipes.EnvironmentDefinition{Name: "test-recipe", TemplatePath: ts.TestImageURL},
				},
				PrevState:          []string{previousID},
				PendingDeployments: []string{goneDeployment, recoverableDeployment, busyDeployment},
			})
			if tt.succeeds {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.ElementsMatch(t, tt.resolved, output.ResolvedPendingDeployments)
			require.ElementsMatch(t, tt.resources, output.Resources)
		})
	}
}

func TestNewBicepDriverUsesConfiguredClusterAccessResolver(t *testing.T) {
	resolver := &clusterAccessResolverStub{}
	d := NewBicepDriver(nil, nil, nil, BicepOptions{ClusterAccessResolver: resolver}).(*bicepDriver)
	require.Same(t, resolver, d.clusterAccessResolver)

	d = NewBicepDriver(nil, nil, nil, BicepOptions{}).(*bicepDriver)
	require.NotNil(t, d.clusterAccessResolver)
}

func Test_Bicep_FindSecretIDs(t *testing.T) {
	t.Parallel()
	const (
		acrSecretID = "/planes/radius/local/resourcegroups/default/providers/Radius.Security/secrets/acr"
		ecrSecretID = "/planes/radius/local/resourcegroups/default/providers/Radius.Security/secrets/ecr"
	)
	authentication := func(entries map[string]corerp_datamodel.RegistrySecretConfig) recipes.Configuration {
		return recipes.Configuration{
			RecipeConfig: corerp_datamodel.RecipeConfigProperties{
				Bicep: corerp_datamodel.BicepConfigProperties{Authentication: entries},
			},
		}
	}

	testset := []struct {
		name         string
		envConfig    recipes.Configuration
		templatePath string
		expected     map[string][]string
	}{
		{
			name: "recipe from a registry with no entry reads no secret",
			envConfig: authentication(map[string]corerp_datamodel.RegistrySecretConfig{
				"test.azurecr.io": {Secret: acrSecretID, AuthenticationMethod: "BasicAuth"},
			}),
			templatePath: "ghcr.io/radius-project/recipes/local-dev/secrets:latest",
			expected:     map[string][]string{},
		},
		{
			name: "recipe from the configured registry reads its secret",
			envConfig: authentication(map[string]corerp_datamodel.RegistrySecretConfig{
				"test.azurecr.io": {Secret: acrSecretID, AuthenticationMethod: "BasicAuth"},
				"123456789012.dkr.ecr.us-west-2.amazonaws.com": {Secret: ecrSecretID},
			}),
			templatePath: "test.azurecr.io/recipes/redis:1.0",
			expected:     map[string][]string{acrSecretID: {}},
		},
		{
			name:         "no authentication configured",
			envConfig:    recipes.Configuration{},
			templatePath: "test.azurecr.io/recipes/redis:1.0",
			expected:     map[string][]string{},
		},
		{
			name: "entry without a secret reads no secret",
			envConfig: authentication(map[string]corerp_datamodel.RegistrySecretConfig{
				"test.azurecr.io": {AuthenticationMethod: "AzureWI"},
			}),
			templatePath: "test.azurecr.io/recipes/redis:1.0",
			expected:     map[string][]string{},
		},
		{
			name: "unparseable template path reads no secret",
			envConfig: authentication(map[string]corerp_datamodel.RegistrySecretConfig{
				"test.azurecr.io": {Secret: acrSecretID},
			}),
			templatePath: "test.azu recr.io/recipes/redis:1.0",
			expected:     map[string][]string{},
		},
	}

	for _, tc := range testset {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := &bicepDriver{}
			secretIDs, err := d.FindSecretIDs(t.Context(), tc.envConfig, recipes.EnvironmentDefinition{TemplatePath: tc.templatePath})
			require.NoError(t, err)
			require.Equal(t, tc.expected, secretIDs)
		})
	}
}

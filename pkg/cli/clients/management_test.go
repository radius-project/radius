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
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/azure/clientv2"
	"github.com/radius-project/radius/pkg/cli/clients_new/generated"
	corerp "github.com/radius-project/radius/pkg/corerp/api/v20231001preview"
	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/to"
	ucp "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const (
	testScope    = "/planes/radius/local/resourceGroups/my-default-rg"
	anotherScope = "/planes/radius/local/resourceGroups/my-other-rg"
	version      = "2025-01-01"

	// scopeResourceTypeCount is the number of resource types in resourceProviderSummaryPages that a
	// scope enumeration such as ListResourcesInResourceGroup visits. It covers every type in the
	// test data, because a scope enumeration excludes only microsoft.resources/deployments and the
	// test data declares none.
	//
	// It is deliberately one larger than inventoryResourceTypeCount: an inventory enumeration skips
	// Radius.Core/environments, and a scope enumeration must not. Deleting a group without
	// enumerating its environments orphans them.
	scopeResourceTypeCount = 5

	// inventoryResourceTypeCount is the number of resource types in resourceProviderSummaryPages
	// that an inventory enumeration such as ListAllResourceTypesNames visits. Radius.Core
	// environments and applications are containers rather than deployed resources and are excluded;
	// the test data declares the former.
	inventoryResourceTypeCount = 4
)

var (
	resourceProviderSummaryPages = []ucp.ResourceProvidersClientListProviderSummariesResponse{
		{
			Value: []*ucp.ResourceProviderSummary{
				{
					Name: new("Applications.Test1"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resourceType1": {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
							DefaultAPIVersion: new(version),
						},
					},
					Locations: map[string]*ucp.ResourceProviderSummaryLocation{
						"east": {},
					},
				},
				{
					Name: new("Applications.Test2"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resourceType2": {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
							DefaultAPIVersion: new(version),
						},
					},
					Locations: map[string]*ucp.ResourceProviderSummaryLocation{
						"east": {},
					},
				},
			},
			NextLink: new("0"),
		},
		{
			Value: []*ucp.ResourceProviderSummary{
				{
					Name: new("Applications.Test3"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resourceType3": {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
							DefaultAPIVersion: new(version),
						},
					},
					Locations: map[string]*ucp.ResourceProviderSummaryLocation{
						"east": {},
					},
				},
				{
					Name: new("Applications.Core"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"environments": {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
							DefaultAPIVersion: new(version),
						},
					},
					Locations: map[string]*ucp.ResourceProviderSummaryLocation{
						"east": {},
					},
				},
				{
					Name: new("Radius.Core"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"environments": {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								"2025-08-01-preview": {},
							},
							DefaultAPIVersion: new("2025-08-01-preview"),
						},
					},
					Locations: map[string]*ucp.ResourceProviderSummaryLocation{
						"east": {},
					},
				},
			},
			NextLink: new("1"),
		},
	}
)

// Test helper functions to reduce repetition

// mockResourceGroupExists sets up expectation for resource group existence check
func mockResourceGroupExists(mock *MockresourceGroupClient, planeName, rgName string, times int) {
	mock.EXPECT().
		Get(gomock.Any(), planeName, rgName, gomock.Any()).
		Return(ucp.ResourceGroupsClientGetResponse{
			Name: new(rgName),
		}, nil).Times(times)
}

// mockListProviders sets up standard provider listing expectation
func mockListProviders(mock *MockresourceProviderClient, planeName string) {
	mock.EXPECT().
		NewListProviderSummariesPager(planeName, gomock.Any()).
		Return(pager(resourceProviderSummaryPages))
}

// mockProviderSummaries sets up provider summary expectations with findProviderSummary logic
func mockProviderSummaries(mock *MockresourceProviderClient, planeName string, times int) {
	mock.EXPECT().
		GetProviderSummary(gomock.Any(), planeName, gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, plane string, providerName string, opts *ucp.ResourceProvidersClientGetProviderSummaryOptions) (ucp.ResourceProvidersClientGetProviderSummaryResponse, error) {
			summary := findProviderSummary(providerName)
			if summary != nil {
				return ucp.ResourceProvidersClientGetProviderSummaryResponse{
					ResourceProviderSummary: *summary,
				}, nil
			}
			return ucp.ResourceProvidersClientGetProviderSummaryResponse{}, nil
		}).Times(times)
}

// mockResourceGroupDeletion mocks successful resource group deletion
func mockResourceGroupDeletion(mock *MockresourceGroupClient, planeName, rgName string) {
	mock.EXPECT().
		Delete(gomock.Any(), planeName, rgName, gomock.Any()).
		DoAndReturn(func(ctx context.Context, s1, s2 string, opts *ucp.ResourceGroupsClientDeleteOptions) (ucp.ResourceGroupsClientDeleteResponse, error) {
			setCapture(ctx, &http.Response{StatusCode: 200})
			return ucp.ResourceGroupsClientDeleteResponse{}, nil
		})
}

// setupResourceGroupMocks creates a client and all necessary mocks for resource group operations
func setupResourceGroupMocks(t *testing.T) (*UCPApplicationsManagementClient, *MockresourceGroupClient, *MockgenericResourceClient, *MockresourceProviderClient) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	rgClient := NewMockresourceGroupClient(ctrl)
	genericClient := NewMockgenericResourceClient(ctrl)
	rpClient := NewMockresourceProviderClient(ctrl)

	client := &UCPApplicationsManagementClient{
		RootScope: testScope,
		resourceGroupClientFactory: func() (resourceGroupClient, error) {
			return rgClient, nil
		},
		genericResourceClientFactory: func(scope string, resourceType string) (genericResourceClient, error) {
			return genericClient, nil
		},
		resourceProviderClientFactory: func() (resourceProviderClient, error) {
			return rpClient, nil
		},
		capture: testCapture,
	}

	return client, rgClient, genericClient, rpClient
}

// createResource creates a test resource with the given name and type
func createResource(name, resourceType string) *generated.GenericResource {
	id := fmt.Sprintf("/planes/radius/local/resourceGroups/test-rg/providers/%s/%s", resourceType, name)
	return &generated.GenericResource{
		ID:       new(id),
		Type:     new(resourceType),
		Name:     new(name),
		Location: to.Ptr(v1.LocationGlobal),
	}
}

// createResourceList wraps resources in the response format expected by the pager
func createResourceList(resources ...*generated.GenericResource) []generated.GenericResourcesClientListByRootScopeResponse {
	return []generated.GenericResourcesClientListByRootScopeResponse{
		{
			Value:    resources,
			NextLink: new("0"),
		},
	}
}

// withProperties adds properties to a resource
func withProperties(resource *generated.GenericResource, props map[string]any) *generated.GenericResource {
	resource.Properties = props
	return resource
}

func Test_Resource(t *testing.T) {
	t.Parallel()
	createClient := func(wrapped genericResourceClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			genericResourceClientFactory: func(scope string, resourceType string) (genericResourceClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	createResourceAndResourceProviderClient := func(wrapped genericResourceClient, wrappedRP resourceProviderClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			genericResourceClientFactory: func(scope string, resourceType string) (genericResourceClient, error) {
				return wrapped, nil
			},
			resourceProviderClientFactory: func() (resourceProviderClient, error) {
				return wrappedRP, nil
			},
			capture: testCapture,
		}
	}

	createResourceProviderClient := func(wrapped resourceProviderClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			resourceProviderClientFactory: func() (resourceProviderClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	testResourceType := "Applications.Test/testResource"
	testResourceName := "test-resource-name"
	testResourceID := testScope + "/providers/" + testResourceType + "/" + testResourceName

	expectedResource := generated.GenericResource{
		ID:       &testResourceID,
		Name:     &testResourceName,
		Type:     &testResourceType,
		Location: to.Ptr(v1.LocationGlobal),
	}

	listPages := []generated.GenericResourcesClientListByRootScopeResponse{
		{
			Value: []*generated.GenericResource{
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test1"),
					Name:     new("test1"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
					Properties: map[string]any{
						"application": testScope + "/providers/Applications.Core/applications/test-application",
						"environment": testScope + "/providers/Applications.Core/environments/test-environment",
					},
				},
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test2"),
					Name:     new("test2"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
					Properties: map[string]any{
						"environment": testScope + "/providers/Applications.Core/environments/test-environment",
					},
				},
			},
			NextLink: new("0"),
		},
		{
			Value: []*generated.GenericResource{
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test3"),
					Name:     new("test3"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
					Properties: map[string]any{
						"application": anotherScope + "/providers/Applications.Core/applications/test-application",
						"environment": anotherScope + "/providers/Applications.Core/environments/test-environment",
					},
				},
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test4"),
					Name:     new("test4"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
					Properties: map[string]any{
						"environment": anotherScope + "/providers/Applications.Core/environments/test-environment",
					},
				},
			},
			NextLink: new("1"),
		},
	}

	t.Run("ListResourcesOfType", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return resourceProviderMock, nil
		}
		expectedResource := ucp.ResourceProviderSummary{
			Name: new("Applications.Test"),
			ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
				"testResource": {
					APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
						version: {},
					},
				},
			},
			Locations: map[string]*ucp.ResourceProviderSummaryLocation{
				"east": {},
			},
		}

		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{ResourceProviderSummary: expectedResource}, nil)

		mock.EXPECT().
			mock.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(listPages))

		expectedResourceList := []generated.GenericResource{*listPages[0].Value[0], *listPages[0].Value[1], *listPages[1].Value[0], *listPages[1].Value[1]}

		resources, err := client.ListResourcesOfType(t.Context(), testResourceType)
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("ListResourcesOfType - case insensitive resource type", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return resourceProviderMock, nil
		}
		summary := ucp.ResourceProviderSummary{
			Name: new("Applications.Test"),
			ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
				"testResource": {
					APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
						version: {},
					},
				},
			},
		}

		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "applications.test", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{ResourceProviderSummary: summary}, nil)

		mock.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(listPages))

		expectedResourceList := []generated.GenericResource{*listPages[0].Value[0], *listPages[0].Value[1], *listPages[1].Value[0], *listPages[1].Value[1]}

		resources, err := client.ListResourcesOfType(t.Context(), "applications.test/TESTRESOURCE")
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("ListResourcesOfType - resource type not found", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return resourceProviderMock, nil
		}
		summary := ucp.ResourceProviderSummary{
			Name: new("Applications.Test"),
			ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
				"testResource": {
					APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
						version: {},
					},
				},
			},
		}

		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{ResourceProviderSummary: summary}, nil)

		_, err := client.ListResourcesOfType(t.Context(), "Applications.Test/otherResource")
		require.Error(t, err)
		require.Contains(t, err.Error(), `resource type "otherResource" not found in the resource provider "Applications.Test"`)
	})

	t.Run("ListAllResourceTypesNames", func(t *testing.T) {
		mockResourceProviderClient := NewMockresourceProviderClient(gomock.NewController(t))

		mockResourceProviderClient.EXPECT().NewListProviderSummariesPager("local", gomock.Any()).Return(pager(resourceProviderSummaryPages)).AnyTimes()
		client := createResourceProviderClient(mockResourceProviderClient)

		resourceTypes, err := client.ListAllResourceTypesNames(t.Context(), "local")
		require.NoError(t, err)
		require.Equal(t, []string{
			"Applications.Core/environments",
			"Applications.Test1/resourceType1",
			"Applications.Test2/resourceType2",
			"Applications.Test3/resourceType3",
		}, resourceTypes)

		// Radius.Core/environments is excluded here on purpose: this is an inventory query. It must
		// still be reachable through a scope query, which the subtest below asserts.
		require.NotContains(t, resourceTypes, "Radius.Core/environments")
		require.Len(t, resourceTypes, inventoryResourceTypeCount)
	})

	// Regression test for group deletes silently skipping preview applications and environments.
	// A scope enumeration answers "what records live here", so unlike the inventory query above it
	// must include them, or `rad group delete` deletes the group and orphans its contents.
	t.Run("listResourceTypeNames includes applications and environments for a scope query", func(t *testing.T) {
		mockResourceProviderClient := NewMockresourceProviderClient(gomock.NewController(t))

		mockResourceProviderClient.EXPECT().NewListProviderSummariesPager("local", gomock.Any()).Return(pager(resourceProviderSummaryPages)).AnyTimes()
		client := createResourceProviderClient(mockResourceProviderClient)

		resourceTypes, err := client.listResourceTypeNames(t.Context(), "local", scopeExcludedResourceTypes)
		require.NoError(t, err)
		require.Contains(t, resourceTypes, "Radius.Core/environments")
		require.Contains(t, resourceTypes, "Applications.Core/environments")
		require.Len(t, resourceTypes, scopeResourceTypeCount)
	})

	// Deployment records are engine bookkeeping rather than user resources, so they are excluded
	// from both kinds of enumeration.
	t.Run("both enumerations exclude deployment records", func(t *testing.T) {
		require.Contains(t, inventoryExcludedResourceTypes, "microsoft.resources/deployments")
		require.Contains(t, scopeExcludedResourceTypes, "microsoft.resources/deployments")
	})

	t.Run("ListResourcesOfTypeInApplication", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return resourceProviderMock, nil
		}
		expectedResource := ucp.ResourceProviderSummary{
			Name: new("Applications.Test"),
			ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
				"testResource": {
					APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
						version: {},
					},
				},
			},
			Locations: map[string]*ucp.ResourceProviderSummaryLocation{
				"east": {},
			},
		}

		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{ResourceProviderSummary: expectedResource}, nil)

		mock.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(listPages))

		expectedResourceList := []generated.GenericResource{*listPages[0].Value[0]}

		resources, err := client.ListResourcesOfTypeInApplication(t.Context(), "test-application", testResourceType)
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("ListResourcesOfTypeInEnvironment", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return resourceProviderMock, nil
		}
		expectedResource := ucp.ResourceProviderSummary{
			Name: new("Applications.Test"),
			ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
				"testResource": {
					APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
						version: {},
					},
				},
			},
			Locations: map[string]*ucp.ResourceProviderSummaryLocation{
				"east": {},
			},
		}
		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{ResourceProviderSummary: expectedResource}, nil)

		mock.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(listPages))

		expectedResourceList := []generated.GenericResource{*listPages[0].Value[0], *listPages[0].Value[1]}

		resources, err := client.ListResourcesOfTypeInEnvironment(t.Context(), "test-environment", testResourceType)
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("ListResourcesInApplication", func(t *testing.T) {
		mockResourceClient := NewMockgenericResourceClient(gomock.NewController(t))
		mockResourceProviderClient := NewMockresourceProviderClient(gomock.NewController(t))
		client := createResourceAndResourceProviderClient(mockResourceClient, mockResourceProviderClient)
		mockResourceProviderClient.EXPECT().NewListProviderSummariesPager("local", gomock.Any()).Return(pager(resourceProviderSummaryPages))

		mockResourceClient.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(listPages)).AnyTimes()

		mockResourceProviderClient.EXPECT().
			GetProviderSummary(gomock.Any(), "local", gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, plane string, providerName string, opts *ucp.ResourceProvidersClientGetProviderSummaryOptions) (ucp.ResourceProvidersClientGetProviderSummaryResponse, error) {
				summary := findProviderSummary(providerName)
				if summary != nil {
					return ucp.ResourceProvidersClientGetProviderSummaryResponse{
						ResourceProviderSummary: *summary,
					}, nil
				}

				// Fallback for providers not in test data
				return ucp.ResourceProvidersClientGetProviderSummaryResponse{
					Name: &providerName,
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resourceType" + string(providerName[len(providerName)-1]): {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
						},
					},
				}, nil
			}).AnyTimes()

		expectedResourceList := []generated.GenericResource{*listPages[0].Value[0]}

		resources, err := client.ListResourcesInApplication(t.Context(), "test-application")
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("ListResourcesInEnvironment", func(t *testing.T) {
		mockResourceClient := NewMockgenericResourceClient(gomock.NewController(t))
		mockResourceProviderClient := NewMockresourceProviderClient(gomock.NewController(t))

		client := createResourceAndResourceProviderClient(mockResourceClient, mockResourceProviderClient)

		mockResourceProviderClient.EXPECT().NewListProviderSummariesPager("local", gomock.Any()).Return(pager(resourceProviderSummaryPages))
		mockResourceClient.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(listPages)).AnyTimes()
		mockResourceProviderClient.EXPECT().
			GetProviderSummary(gomock.Any(), "local", gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, plane string, providerName string, opts *ucp.ResourceProvidersClientGetProviderSummaryOptions) (ucp.ResourceProvidersClientGetProviderSummaryResponse, error) {
				summary := findProviderSummary(providerName)
				if summary != nil {
					return ucp.ResourceProvidersClientGetProviderSummaryResponse{
						ResourceProviderSummary: *summary,
					}, nil
				}

				// Fallback for providers not in test data
				return ucp.ResourceProvidersClientGetProviderSummaryResponse{
					Name: &providerName,
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resourceType" + string(providerName[len(providerName)-1]): {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
						},
					},
				}, nil
			}).AnyTimes()

		expectedResourceList := []generated.GenericResource{*listPages[0].Value[0], *listPages[0].Value[1]}

		resources, err := client.ListResourcesInEnvironment(t.Context(), "test-environment")
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	// ListResourcesInEnvironmentOrApplications replaces one ListResourcesInEnvironment call plus one
	// ListResourcesInApplication call per application with a single pass over the resource types.
	// These cases pin the two properties the cascade delete depends on: the result is the union of
	// both membership directions, and a resource matching both directions is returned only once.
	newListEnvironmentOrApplicationsClient := func(t *testing.T) *UCPApplicationsManagementClient {
		mockResourceClient := NewMockgenericResourceClient(gomock.NewController(t))
		mockResourceProviderClient := NewMockresourceProviderClient(gomock.NewController(t))

		client := createResourceAndResourceProviderClient(mockResourceClient, mockResourceProviderClient)

		mockResourceProviderClient.EXPECT().NewListProviderSummariesPager("local", gomock.Any()).Return(pager(resourceProviderSummaryPages))
		mockResourceClient.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(listPages)).AnyTimes()
		mockResourceProviderClient.EXPECT().
			GetProviderSummary(gomock.Any(), "local", gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, plane string, providerName string, opts *ucp.ResourceProvidersClientGetProviderSummaryOptions) (ucp.ResourceProvidersClientGetProviderSummaryResponse, error) {
				summary := findProviderSummary(providerName)
				if summary != nil {
					return ucp.ResourceProvidersClientGetProviderSummaryResponse{
						ResourceProviderSummary: *summary,
					}, nil
				}

				// Fallback for providers not in test data
				return ucp.ResourceProvidersClientGetProviderSummaryResponse{
					Name: &providerName,
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resourceType" + string(providerName[len(providerName)-1]): {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
						},
					},
				}, nil
			}).AnyTimes()

		return client
	}

	t.Run("ListResourcesInEnvironmentOrApplications", func(t *testing.T) {
		client := newListEnvironmentOrApplicationsClient(t)

		// test1 belongs to both the environment and the application, test2 only to the environment.
		// test1 must appear exactly once even though both membership checks match it.
		expectedResourceList := []generated.GenericResource{*listPages[0].Value[0], *listPages[0].Value[1]}

		resources, err := client.ListResourcesInEnvironmentOrApplications(t.Context(), "test-environment", []string{"test-application"})
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("ListResourcesInEnvironmentOrApplications with no applications", func(t *testing.T) {
		client := newListEnvironmentOrApplicationsClient(t)

		// An environment with no applications must still return its own resources.
		expectedResourceList := []generated.GenericResource{*listPages[0].Value[0], *listPages[0].Value[1]}

		resources, err := client.ListResourcesInEnvironmentOrApplications(t.Context(), "test-environment", []string{})
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("ListResourcesInEnvironmentOrApplications ignores other environments and applications", func(t *testing.T) {
		client := newListEnvironmentOrApplicationsClient(t)

		// test3 and test4 live in a different scope, so neither membership check matches them.
		resources, err := client.ListResourcesInEnvironmentOrApplications(t.Context(), "other-environment", []string{"other-application"})
		require.NoError(t, err)
		require.Empty(t, resources)
	})

	inventoryListTests := []struct {
		name          string
		list          func(context.Context, *UCPApplicationsManagementClient) ([]generated.GenericResource, error)
		wantResources int
		// wantTypeLists is the number of per-type list traversals; each type is listed once.
		wantTypeLists int
	}{
		{
			name: "ListResourcesInApplication",
			list: func(ctx context.Context, client *UCPApplicationsManagementClient) ([]generated.GenericResource, error) {
				return client.ListResourcesInApplication(ctx, "test-application")
			},
			wantResources: inventoryResourceTypeCount,
			wantTypeLists: inventoryResourceTypeCount,
		},
		{
			name: "ListResourcesInEnvironment",
			list: func(ctx context.Context, client *UCPApplicationsManagementClient) ([]generated.GenericResource, error) {
				return client.ListResourcesInEnvironment(ctx, "test-environment")
			},
			wantResources: 2 * inventoryResourceTypeCount,
			wantTypeLists: inventoryResourceTypeCount,
		},
		{
			name: "ListResourcesInEnvironmentOrApplications",
			list: func(ctx context.Context, client *UCPApplicationsManagementClient) ([]generated.GenericResource, error) {
				return client.ListResourcesInEnvironmentOrApplications(ctx, "test-environment", []string{"test-application"})
			},
			wantResources: 2 * inventoryResourceTypeCount,
			wantTypeLists: inventoryResourceTypeCount,
		},
	}
	for _, tt := range inventoryListTests {
		t.Run(tt.name+" lists each type without a provider summary request", func(t *testing.T) {
			t.Parallel()

			mockResourceClient := NewMockgenericResourceClient(gomock.NewController(t))
			mockResourceProviderClient := NewMockresourceProviderClient(gomock.NewController(t))
			client := createResourceAndResourceProviderClient(mockResourceClient, mockResourceProviderClient)

			mockResourceProviderClient.EXPECT().
				NewListProviderSummariesPager("local", gomock.Any()).
				Return(pager(resourceProviderSummaryPages)).
				Times(1)
			mockResourceProviderClient.EXPECT().GetProviderSummary(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			mockResourceClient.EXPECT().
				NewListByRootScopePager(gomock.Any()).
				DoAndReturn(func(*generated.GenericResourcesClientListByRootScopeOptions) *runtime.Pager[generated.GenericResourcesClientListByRootScopeResponse] {
					return pager(listPages)
				}).
				Times(tt.wantTypeLists)

			resources, err := tt.list(t.Context(), client)
			require.NoError(t, err)
			require.Len(t, resources, tt.wantResources)
		})
	}

	t.Run("GetResource", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return resourceProviderMock, nil
		}
		expectedResourceSummary := ucp.ResourceProviderSummary{
			Name: new("Applications.Test"),
			ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
				"testResource": {
					APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
						version: {},
					},
				},
			},
			Locations: map[string]*ucp.ResourceProviderSummaryLocation{
				"east": {},
			},
		}
		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{ResourceProviderSummary: expectedResourceSummary}, nil)

		mock.EXPECT().
			Get(gomock.Any(), testResourceName, gomock.Any()).
			Return(generated.GenericResourcesClientGetResponse{GenericResource: expectedResource}, nil)

		resource, err := client.GetResource(t.Context(), testResourceType, testResourceID)
		require.NoError(t, err)
		require.Equal(t, expectedResource, resource)
	})

	t.Run("CreateOrUpdateResource", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return resourceProviderMock, nil
		}
		expectedResourceSummary := ucp.ResourceProviderSummary{
			Name: new("Applications.Test"),
			ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
				"testResource": {
					APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
						version: {},
					},
				},
			},
			Locations: map[string]*ucp.ResourceProviderSummaryLocation{
				"east": {},
			},
		}
		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{ResourceProviderSummary: expectedResourceSummary}, nil)

		mock.EXPECT().
			BeginCreateOrUpdate(gomock.Any(), testResourceName, expectedResource, gomock.Any()).
			Return(poller(&generated.GenericResourcesClientCreateOrUpdateResponse{GenericResource: expectedResource}), nil)

		response, err := client.CreateOrUpdateResource(t.Context(), testResourceType, testResourceID, &expectedResource)
		require.NoError(t, err)
		require.Equal(t, expectedResource, response)
	})

	t.Run("DeleteResource", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return resourceProviderMock, nil
		}
		expectedResourceSummary := ucp.ResourceProviderSummary{
			Name: new("Applications.Test"),
			ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
				"testResource": {
					APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
						version: {},
					},
				},
			},
			Locations: map[string]*ucp.ResourceProviderSummaryLocation{
				"east": {},
			},
		}
		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{ResourceProviderSummary: expectedResourceSummary}, nil)

		mock.EXPECT().
			BeginDelete(gomock.Any(), testResourceName, gomock.Any()).
			Return(poller(&generated.GenericResourcesClientDeleteResponse{}), nil)

		deleted, err := client.DeleteResource(t.Context(), testResourceType, testResourceID, false)
		require.NoError(t, err)
		require.True(t, deleted.Deleted)
	})

	t.Run("Radius.Core resources use specific API version", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)

		client := &UCPApplicationsManagementClient{
			RootScope: testScope,
			genericResourceClientFactory: func(scope string, resourceType string) (genericResourceClient, error) {
				return mock, nil
			},
			resourceProviderClientFactory: func() (resourceProviderClient, error) {
				return resourceProviderMock, nil
			},
			capture: testCapture,
		}

		// Mock the resource provider summary for Radius.Core
		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Radius.Core", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
				Name: new("Radius.Core"),
				ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
					"environments": {
						APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
							"2025-08-01-preview": {},
							"other-version":      {},
						},
					},
				},
			}, nil)

		// Set up expectation for the resource call
		mock.EXPECT().
			Get(gomock.Any(), "test-env", gomock.Any()).
			Return(generated.GenericResourcesClientGetResponse{
				ID:   new("/test/id"),
				Name: new("test-env"),
				Type: new("Radius.Core/environments"),
			}, nil)

		// Test via GetResource which calls getGenericClient internally
		// This indirectly tests that getGenericClient handles Radius.Core resources correctly
		_, err := client.GetResource(t.Context(), "Radius.Core/environments", "test-env")
		require.NoError(t, err)
	})
}

func Test_CreateOrUpdateResource_APIVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		resourceType     string
		providerName     string
		resourceTypeName string
		// advertisedVersions are the API versions the resource type advertises. Defaults to a
		// single entry of `version` when nil.
		advertisedVersions []string
		// defaultAPIVersion is advertised as the resource type's declared default when non-empty.
		defaultAPIVersion  string
		expectedAPIVersion string
		lookupErr          error
	}{
		{
			name:             "uses the API version advertised by the resource provider",
			resourceType:     "Applications.Test/testResource",
			providerName:     "Applications.Test",
			resourceTypeName: "testResource",
			// Must come from the provider summary, not the 2023-10-01-preview client default.
			expectedAPIVersion: version,
		},
		{
			// Radius.Compute is outside the Radius.Core namespace, so it must resolve
			// dynamically rather than fall through to the Radius.Core pin below.
			name:               "resolves non-Core Radius types from the resource provider",
			resourceType:       "Radius.Compute/containers",
			providerName:       "Radius.Compute",
			resourceTypeName:   "containers",
			expectedAPIVersion: version,
		},
		{
			name:               "pins Radius.Core resources to their required API version",
			resourceType:       "Radius.Core/environments",
			providerName:       "Radius.Core",
			resourceTypeName:   "environments",
			expectedAPIVersion: "2025-08-01-preview",
		},
		{
			// Resource type names are case-insensitive, so the pin must survive a lowercase
			// namespace all the way through CreateOrUpdateResource, not just in isRadiusCoreType.
			name:               "pins Radius.Core resources matched case-insensitively",
			resourceType:       "radius.core/environments",
			providerName:       "radius.core",
			resourceTypeName:   "environments",
			expectedAPIVersion: "2025-08-01-preview",
		},
		{
			// Guards the default-preference branch: the declared default must win even though it
			// is neither the lowest nor the highest advertised version.
			name:               "prefers the declared default API version over the advertised versions",
			resourceType:       "Applications.Test/testResource",
			providerName:       "Applications.Test",
			resourceTypeName:   "testResource",
			advertisedVersions: []string{"2023-05-01", "2024-01-01", "2025-01-01"},
			defaultAPIVersion:  "2024-01-01",
			expectedAPIVersion: "2024-01-01",
		},
		{
			// Guards the deterministic-sort branch: with no declared default and several
			// advertised versions, the lowest must be chosen. Map iteration order is random, so an
			// unsorted implementation fails this case for most of the advertised versions.
			name:             "falls back to the lowest advertised version when no default is declared",
			resourceType:     "Applications.Test/testResource",
			providerName:     "Applications.Test",
			resourceTypeName: "testResource",
			advertisedVersions: []string{
				"2025-08-01-preview",
				"2023-10-01-preview",
				"2024-01-01",
				"2026-01-01",
				"2023-05-01",
			},
			expectedAPIVersion: "2023-05-01",
		},
		{
			name:             "does not send a request when the API version lookup fails",
			resourceType:     "Applications.Test/testResource",
			providerName:     "Applications.Test",
			resourceTypeName: "testResource",
			lookupErr:        errors.New("provider summary unavailable"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var putAPIVersions []string
			transport := &mockTransport{
				do: func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPut {
						putAPIVersions = append(putAPIVersions, req.URL.Query().Get("api-version"))
					}
					header := http.Header{}
					header.Set("Content-Type", "application/json")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     header,
						Body:       io.NopCloser(strings.NewReader(`{"status": "Succeeded"}`)),
						Request:    req,
					}, nil
				},
			}

			ctrl := gomock.NewController(t)
			rpClient := NewMockresourceProviderClient(ctrl)
			if tt.lookupErr != nil {
				rpClient.EXPECT().
					GetProviderSummary(gomock.Any(), "local", tt.providerName, gomock.Any()).
					Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{}, tt.lookupErr)
			} else {
				advertised := tt.advertisedVersions
				if advertised == nil {
					advertised = []string{version}
				}

				apiVersions := map[string]*ucp.ResourceTypeSummaryResultAPIVersion{}
				for _, advertisedVersion := range advertised {
					apiVersions[advertisedVersion] = &ucp.ResourceTypeSummaryResultAPIVersion{}
				}

				resourceTypeSummary := &ucp.ResourceProviderSummaryResourceType{
					APIVersions: apiVersions,
				}
				if tt.defaultAPIVersion != "" {
					resourceTypeSummary.DefaultAPIVersion = new(tt.defaultAPIVersion)
				}

				rpClient.EXPECT().
					GetProviderSummary(gomock.Any(), "local", tt.providerName, gomock.Any()).
					Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
						Name: new(tt.providerName),
						ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
							tt.resourceTypeName: resourceTypeSummary,
						},
					}, nil)
			}

			client := &UCPApplicationsManagementClient{
				RootScope: testScope,
				ClientOptions: &arm.ClientOptions{
					Transport: transport,
				},
				resourceProviderClientFactory: func() (resourceProviderClient, error) {
					return rpClient, nil
				},
			}

			resourceID := testScope + "/providers/" + tt.resourceType + "/myresource"
			_, err := client.CreateOrUpdateResource(t.Context(), tt.resourceType, resourceID, &generated.GenericResource{})

			if tt.lookupErr != nil {
				require.ErrorContains(t, err, "provider summary unavailable")
				require.Empty(t, putAPIVersions, "no PUT should be sent when the API version cannot be resolved")
				return
			}

			require.NoError(t, err)
			require.NotEmpty(t, putAPIVersions, "expected at least one PUT request")
			for _, actual := range putAPIVersions {
				require.Equal(t, tt.expectedAPIVersion, actual, "unexpected api-version on PUT request")
			}
		})
	}
}

func Test_ListResourcesInventory_APIVersion(t *testing.T) {
	t.Parallel()

	summaries := []ucp.ResourceProvidersClientListProviderSummariesResponse{
		{
			Value: []*ucp.ResourceProviderSummary{
				{
					Name: new("Applications.Test"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"withDefault": {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								"2023-05-01": {},
								"2024-01-01": {},
								"2025-01-01": {},
							},
							DefaultAPIVersion: new("2024-01-01"),
						},
						"withoutDefault": {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								"2025-08-01-preview": {},
								"2024-01-01":         {},
								"2023-05-01":         {},
							},
						},
						"withoutVersions": {},
						"withoutSummary":  nil,
					},
				},
			},
			NextLink: new("0"),
		},
	}

	// The generic client sends 2023-10-01-preview when no API version is resolved.
	expected := map[string]string{
		"Applications.Test/withDefault":     "2024-01-01",
		"Applications.Test/withoutDefault":  "2023-05-01",
		"Applications.Test/withoutVersions": "2023-10-01-preview",
		"Applications.Test/withoutSummary":  "2023-10-01-preview",
	}

	tests := []struct {
		name string
		list func(context.Context, *UCPApplicationsManagementClient) ([]generated.GenericResource, error)
	}{
		{
			name: "ListResourcesInApplication",
			list: func(ctx context.Context, client *UCPApplicationsManagementClient) ([]generated.GenericResource, error) {
				return client.ListResourcesInApplication(ctx, "test-application")
			},
		},
		{
			name: "ListResourcesInEnvironment",
			list: func(ctx context.Context, client *UCPApplicationsManagementClient) ([]generated.GenericResource, error) {
				return client.ListResourcesInEnvironment(ctx, "test-environment")
			},
		},
		{
			name: "ListResourcesInEnvironmentOrApplications",
			list: func(ctx context.Context, client *UCPApplicationsManagementClient) ([]generated.GenericResource, error) {
				return client.ListResourcesInEnvironmentOrApplications(ctx, "test-environment", []string{"test-application"})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			listAPIVersions := map[string]string{}
			transport := &mockTransport{
				do: func(req *http.Request) (*http.Response, error) {
					_, resourceType, _ := strings.Cut(req.URL.Path, "/providers/")
					listAPIVersions[resourceType] = req.URL.Query().Get("api-version")
					header := http.Header{}
					header.Set("Content-Type", "application/json")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     header,
						Body:       io.NopCloser(strings.NewReader(`{"value": []}`)),
						Request:    req,
					}, nil
				},
			}

			ctrl := gomock.NewController(t)
			rpClient := NewMockresourceProviderClient(ctrl)
			rpClient.EXPECT().
				NewListProviderSummariesPager(gomock.Any(), gomock.Any()).
				Return(pager(summaries))

			client := &UCPApplicationsManagementClient{
				RootScope: testScope,
				ClientOptions: &arm.ClientOptions{
					Transport: transport,
				},
				resourceProviderClientFactory: func() (resourceProviderClient, error) {
					return rpClient, nil
				},
			}

			_, err := tt.list(t.Context(), client)
			require.NoError(t, err)
			require.Equal(t, expected, listAPIVersions)
		})
	}
}

func Test_ListResourcesOfAllTypes_PerTypeFailure(t *testing.T) {
	t.Parallel()

	appID := testScope + "/providers/Applications.Core/applications/test-application"
	summaries := []ucp.ResourceProvidersClientListProviderSummariesResponse{
		{
			Value: []*ucp.ResourceProviderSummary{
				{
					Name: new("Applications.Test"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"aaa": {}, "denied": {}, "missing": {}, "zzz": {},
					},
				},
			},
			NextLink: new("0"),
		},
	}

	// failures maps a type name under Applications.Test to the status its listing returns.
	newClient := func(t *testing.T, failures map[string]int, deletes *int) *UCPApplicationsManagementClient {
		transport := &mockTransport{
			do: func(req *http.Request) (*http.Response, error) {
				header := http.Header{}
				header.Set("Content-Type", "application/json")
				if req.Method == http.MethodDelete {
					*deletes++
					return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
				}
				_, resourceType, _ := strings.Cut(req.URL.Path, "/providers/")
				name := strings.TrimPrefix(resourceType, "Applications.Test/")
				if status, ok := failures[name]; ok {
					code := "Forbidden"
					if status == http.StatusNotFound {
						code = v1.CodeNotFound
					}
					body := fmt.Sprintf(`{"error": {"code": %q, "message": "no owner"}}`, code)
					return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
				}
				body := fmt.Sprintf(`{"value": [{"id": "%s/providers/%s/%s", "name": "%s", "type": "%s", "properties": {"application": "%s"}}]}`,
					testScope, resourceType, name, name, resourceType, appID)
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			},
		}

		ctrl := gomock.NewController(t)
		rpClient := NewMockresourceProviderClient(ctrl)
		rpClient.EXPECT().
			NewListProviderSummariesPager(gomock.Any(), gomock.Any()).
			Return(pager(summaries))

		return &UCPApplicationsManagementClient{
			RootScope:     testScope,
			ClientOptions: &arm.ClientOptions{Transport: transport},
			resourceProviderClientFactory: func() (resourceProviderClient, error) {
				return rpClient, nil
			},
		}
	}

	t.Run("other types are still listed and the failed type is reported", func(t *testing.T) {
		t.Parallel()

		deletes := 0
		resources, err := newClient(t, map[string]int{"denied": http.StatusForbidden}, &deletes).ListResourcesInApplication(t.Context(), "test-application")
		require.Error(t, err)
		require.True(t, IsResourceEnumerationError(err))
		require.False(t, Is404Error(err))
		require.False(t, clientv2.Is404Error(err))
		require.Contains(t, err.Error(), "Applications.Test/denied")

		names := []string{}
		for _, resource := range resources {
			names = append(names, *resource.Name)
		}
		require.Equal(t, []string{"aaa", "missing", "zzz"}, names)
	})

	t.Run("application delete stops when a type cannot be listed", func(t *testing.T) {
		t.Parallel()

		deletes := 0
		_, err := newClient(t, map[string]int{"denied": http.StatusForbidden}, &deletes).DeleteApplication(t.Context(), "test-application", false)
		require.Error(t, err)
		require.Contains(t, err.Error(), "Applications.Test/denied")
		require.Zero(t, deletes)
	})

	t.Run("a 404 after another failure does not hide it", func(t *testing.T) {
		t.Parallel()

		failures := map[string]int{"denied": http.StatusForbidden, "missing": http.StatusNotFound}
		deletes := 0
		resources, err := newClient(t, failures, &deletes).ListResourcesInApplication(t.Context(), "test-application")
		require.True(t, IsResourceEnumerationError(err))
		require.False(t, Is404Error(err))
		require.Contains(t, err.Error(), "Applications.Test/denied")
		require.Contains(t, err.Error(), "Applications.Test/missing")
		require.Len(t, resources, 2)

		_, err = newClient(t, failures, &deletes).DeleteApplication(t.Context(), "test-application", false)
		require.Error(t, err)
		require.Zero(t, deletes)
	})

	t.Run("a 404 is still returned as a 404", func(t *testing.T) {
		t.Parallel()

		deletes := 0
		resources, err := newClient(t, map[string]int{"denied": http.StatusNotFound}, &deletes).ListResourcesInApplication(t.Context(), "test-application")
		require.True(t, Is404Error(err))
		require.Empty(t, resources)
	})
}

func Test_DeleteResource_ForceQueryParameter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		force    bool
		expectQP bool
	}{
		{
			name:     "force=true adds force query parameter",
			force:    true,
			expectQP: true,
		},
		{
			name:     "force=false does not add force query parameter",
			force:    false,
			expectQP: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var capturedURLs []string
			transport := &mockTransport{
				do: func(req *http.Request) (*http.Response, error) {
					capturedURLs = append(capturedURLs, req.URL.String())
					header := http.Header{}
					header.Set("Content-Type", "application/json")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     header,
						Body:       io.NopCloser(strings.NewReader(`{"status": "Succeeded"}`)),
						Request:    req,
					}, nil
				},
			}

			ctrl := gomock.NewController(t)
			rpClient := NewMockresourceProviderClient(ctrl)
			rpClient.EXPECT().
				GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
				Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
					Name: new("Applications.Test"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"testResource": {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
						},
					},
				}, nil)

			client := &UCPApplicationsManagementClient{
				RootScope: testScope,
				ClientOptions: &arm.ClientOptions{
					Transport: transport,
				},
				resourceProviderClientFactory: func() (resourceProviderClient, error) {
					return rpClient, nil
				},
			}

			// Assert the delete call succeeds so failures in later requests are not silently ignored.
			_, err := client.DeleteResource(t.Context(), "Applications.Test/testResource", testScope+"/providers/Applications.Test/testResource/myresource", tt.force)
			require.NoError(t, err)

			require.NotEmpty(t, capturedURLs, "expected at least one HTTP request")
			foundForce := false
			for _, u := range capturedURLs {
				if strings.Contains(u, "force=true") {
					foundForce = true
					break
				}
			}
			if tt.expectQP {
				require.True(t, foundForce, "expected force=true in request URL, got URLs: %v", capturedURLs)
			} else {
				require.False(t, foundForce, "did not expect force=true in request URL, got URLs: %v", capturedURLs)
			}
		})
	}
}

func Test_DeleteResource_ReportsSkippedRecipeDeployments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		finalStatus string
		deleted     bool
		skipped     []string
	}{
		{
			name:        "forced delete that skipped recipe deployments",
			finalStatus: `{"status":"Succeeded","properties":{"skippedRecipeDeployments":["deployment-1","deployment-2"]}}`,
			deleted:     true,
			skipped:     []string{"deployment-1", "deployment-2"},
		},
		{
			name:        "delete without skipped recipe deployments",
			finalStatus: `{"status":"Succeeded"}`,
			deleted:     true,
		},
		{
			name:    "resource not found",
			deleted: false,
		},
		{
			name:        "synchronous delete without a body",
			finalStatus: "sync",
			deleted:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			transport := &mockTransport{
				do: func(req *http.Request) (*http.Response, error) {
					header := http.Header{}
					header.Set("Content-Type", "application/json")
					if req.Method == http.MethodDelete {
						if !tt.deleted {
							return &http.Response{StatusCode: http.StatusNoContent, Header: header, Body: http.NoBody, Request: req}, nil
						}
						if tt.finalStatus == "sync" {
							return &http.Response{StatusCode: http.StatusOK, Header: header, Body: http.NoBody, Request: req}, nil
						}
						statusURL := *req.URL
						statusURL.Path = "/operationStatuses/operation"
						statusURL.RawQuery = ""
						header.Set("Azure-AsyncOperation", statusURL.String())
						return &http.Response{StatusCode: http.StatusAccepted, Header: header, Body: http.NoBody, Request: req}, nil
					}
					require.Equal(t, "/operationStatuses/operation", req.URL.Path)
					return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(tt.finalStatus)), Request: req}, nil
				},
			}

			ctrl := gomock.NewController(t)
			rpClient := NewMockresourceProviderClient(ctrl)
			rpClient.EXPECT().
				GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
				Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
					Name: new("Applications.Test"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"testResource": {APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{version: {}}},
					},
				}, nil)

			client := &UCPApplicationsManagementClient{
				RootScope:     testScope,
				ClientOptions: &arm.ClientOptions{ClientOptions: policy.ClientOptions{Transport: transport}},
				resourceProviderClientFactory: func() (resourceProviderClient, error) {
					return rpClient, nil
				},
			}

			result, err := client.DeleteResource(t.Context(), "Applications.Test/testResource", testScope+"/providers/Applications.Test/testResource/myresource", true)
			require.NoError(t, err)
			require.Equal(t, tt.deleted, result.Deleted)
			require.Equal(t, tt.skipped, result.SkippedRecipeDeployments)
		})
	}
}

func Test_DeleteApplication_ForceQueryParameter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		force    bool
		expectQP bool
	}{
		{
			name:     "force=true adds force query parameter to app delete",
			force:    true,
			expectQP: true,
		},
		{
			name:     "force=false does not add force query parameter to app delete",
			force:    false,
			expectQP: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var appDeleteURLs []string
			transport := &mockTransport{
				do: func(req *http.Request) (*http.Response, error) {
					// Capture URLs of DELETE requests to the applications endpoint
					if req.Method == http.MethodDelete && strings.Contains(req.URL.Path, "Applications.Core/applications") {
						appDeleteURLs = append(appDeleteURLs, req.URL.String())
					}
					header := http.Header{}
					header.Set("Content-Type", "application/json")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     header,
						Body:       io.NopCloser(strings.NewReader(`{"status": "Succeeded"}`)),
						Request:    req,
					}, nil
				},
			}

			ctrl := gomock.NewController(t)
			genericMock := NewMockgenericResourceClient(ctrl)
			rpClient := NewMockresourceProviderClient(ctrl)

			// Mock for ListResourcesInApplication: return empty list (no child resources)
			rpClient.EXPECT().
				NewListProviderSummariesPager("local", gomock.Any()).
				Return(pager([]ucp.ResourceProvidersClientListProviderSummariesResponse{
					{
						Value:    []*ucp.ResourceProviderSummary{},
						NextLink: new("0"),
					},
				}))

			// Use genericResourceClientFactory so listing doesn't go through transport
			// but leave applicationResourceClientFactory nil so app delete goes through transport
			client := &UCPApplicationsManagementClient{
				RootScope: testScope,
				ClientOptions: &arm.ClientOptions{
					Transport: transport,
				},
				genericResourceClientFactory: func(scope string, resourceType string) (genericResourceClient, error) {
					return genericMock, nil
				},
				resourceProviderClientFactory: func() (resourceProviderClient, error) {
					return rpClient, nil
				},
			}

			// Assert the delete call succeeds so failures in later requests are not silently ignored.
			_, err := client.DeleteApplication(t.Context(), testScope+"/providers/Applications.Core/applications/test-app", tt.force)
			require.NoError(t, err)

			require.NotEmpty(t, appDeleteURLs, "expected at least one DELETE request to applications endpoint")
			foundForce := false
			for _, u := range appDeleteURLs {
				if strings.Contains(u, "force=true") {
					foundForce = true
					break
				}
			}
			if tt.expectQP {
				require.True(t, foundForce, "expected force=true in app DELETE URL, got URLs: %v", appDeleteURLs)
			} else {
				require.False(t, foundForce, "did not expect force=true in app DELETE URL, got URLs: %v", appDeleteURLs)
			}
		})
	}
}

type mockTransport struct {
	do func(req *http.Request) (*http.Response, error)
}

func (m *mockTransport) Do(req *http.Request) (*http.Response, error) {
	return m.do(req)
}

func Test_Application(t *testing.T) {
	t.Parallel()
	createClient := func(wrapped applicationResourceClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			applicationResourceClientFactory: func(scope string) (applicationResourceClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	testResourceType := "Applications.Core/applications"
	testResourceName := "test-application"
	testResourceID := testScope + "/providers/" + testResourceType + "/" + testResourceName

	expectedResource := corerp.ApplicationResource{
		ID:       &testResourceID,
		Name:     &testResourceName,
		Type:     &testResourceType,
		Location: to.Ptr(v1.LocationGlobal),
	}

	listPages := []corerp.ApplicationsClientListByScopeResponse{
		{
			Value: []*corerp.ApplicationResource{
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test1"),
					Name:     new("test1"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
					Properties: &corerp.ApplicationProperties{
						Environment: new(testScope + "/providers/Applications.Core/environments/test-environment"),
					},
				},
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test2"),
					Name:     new("test2"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
					Properties: &corerp.ApplicationProperties{
						Environment: new(testScope + "/providers/Applications.Core/environments/test-environment"),
					},
				},
			},
			NextLink: new("0"),
		},
		{
			Value: []*corerp.ApplicationResource{
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test3"),
					Name:     new("test3"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
					Properties: &corerp.ApplicationProperties{
						Environment: new(anotherScope + "/providers/Applications.Core/environments/test-environment"),
					},
				},
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test4"),
					Name:     new("test4"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
					Properties: &corerp.ApplicationProperties{
						Environment: new(anotherScope + "/providers/Applications.Core/environments/test-environment"),
					},
				},
			},
			NextLink: new("1"),
		},
	}

	t.Run("ListApplications", func(t *testing.T) {
		mock := NewMockapplicationResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			NewListByScopePager(gomock.Any()).
			Return(pager(listPages))

		expectedResourceList := []corerp.ApplicationResource{*listPages[0].Value[0], *listPages[0].Value[1], *listPages[1].Value[0], *listPages[1].Value[1]}

		resources, err := client.ListApplications(t.Context())
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("ListApplicationsInEnvironment", func(t *testing.T) {
		mock := NewMockapplicationResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			NewListByScopePager(gomock.Any()).
			Return(pager(listPages))

		expectedResourceList := []corerp.ApplicationResource{*listPages[0].Value[0], *listPages[0].Value[1]}

		resources, err := client.ListApplicationsInEnvironment(t.Context(), "test-environment")
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("GetApplication", func(t *testing.T) {
		mock := NewMockapplicationResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			Get(gomock.Any(), testResourceName, gomock.Any()).
			Return(corerp.ApplicationsClientGetResponse{ApplicationResource: expectedResource}, nil)

		application, err := client.GetApplication(t.Context(), testResourceID)
		require.NoError(t, err)
		require.Equal(t, expectedResource, application)
	})

	t.Run("CreateOrUpdateApplication", func(t *testing.T) {
		mock := NewMockapplicationResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			CreateOrUpdate(gomock.Any(), testResourceName, expectedResource, gomock.Any()).
			Return(corerp.ApplicationsClientCreateOrUpdateResponse{}, nil)

		err := client.CreateOrUpdateApplication(t.Context(), testResourceID, &expectedResource)
		require.NoError(t, err)
	})

	t.Run("CreateApplicationIfNotFound", func(t *testing.T) {
		mock := NewMockapplicationResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			Get(gomock.Any(), testResourceName, gomock.Any()).
			Return(corerp.ApplicationsClientGetResponse{}, &azcore.ResponseError{StatusCode: http.StatusNotFound})

		mock.EXPECT().
			CreateOrUpdate(gomock.Any(), testResourceName, expectedResource, gomock.Any()).
			Return(corerp.ApplicationsClientCreateOrUpdateResponse{}, nil)

		err := client.CreateApplicationIfNotFound(t.Context(), testResourceID, &expectedResource)
		require.NoError(t, err)
	})

	t.Run("DeleteApplication", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockapplicationResourceClient(ctrl)
		mockResourceProviderClient := NewMockresourceProviderClient(ctrl)
		genericResourceMock := NewMockgenericResourceClient(ctrl)
		client := createClient(mock)
		client.genericResourceClientFactory = func(scope string, resourceType string) (genericResourceClient, error) {
			return genericResourceMock, nil
		}
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return mockResourceProviderClient, nil
		}
		resourceListPages := []generated.GenericResourcesClientListByRootScopeResponse{
			{
				Value: []*generated.GenericResource{
					{
						ID:       new(testScope + "/providers/Applications.Test/testResources/test1"),
						Name:     new("test1"),
						Type:     new("Applications.Test1/resourceType1"),
						Location: to.Ptr(v1.LocationGlobal),
						Properties: map[string]any{
							"application": testScope + "/providers/Applications.Core/applications/test-application",
							"environment": testScope + "/providers/Applications.Core/environments/test-environment",
						},
					},
					{
						ID:       new(testScope + "/providers/Applications.Test/testResources/test2"),
						Name:     new("test2"),
						Type:     new("Applications.Test1/resourceType1"),
						Location: to.Ptr(v1.LocationGlobal),
						Properties: map[string]any{
							"environment": testScope + "/providers/Applications.Core/environments/test-environment",
						},
					},
				},
				NextLink: new("0"),
			},
		}

		mockResourceProviderClient.EXPECT().
			GetProviderSummary(gomock.Any(), "local", gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, plane string, providerName string, opts *ucp.ResourceProvidersClientGetProviderSummaryOptions) (ucp.ResourceProvidersClientGetProviderSummaryResponse, error) {
				summary := findProviderSummary(providerName)
				if summary != nil {
					return ucp.ResourceProvidersClientGetProviderSummaryResponse{
						ResourceProviderSummary: *summary,
					}, nil
				}

				// Fallback for providers not in test data
				return ucp.ResourceProvidersClientGetProviderSummaryResponse{
					Name: &providerName,
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resourceType" + string(providerName[len(providerName)-1]): {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
						},
					},
				}, nil
			}).AnyTimes()

		mockResourceProviderClient.EXPECT().NewListProviderSummariesPager("local", gomock.Any()).Return(pager(resourceProviderSummaryPages))
		genericResourceMock.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(resourceListPages)).AnyTimes()

		genericResourceMock.EXPECT().
			BeginDelete(gomock.Any(), "test1", gomock.Any()).
			Return(poller(&generated.GenericResourcesClientDeleteResponse{}), nil)

		mock.EXPECT().
			Delete(gomock.Any(), testResourceName, gomock.Any()).
			DoAndReturn(func(ctx context.Context, s string, acdo *corerp.ApplicationsClientDeleteOptions) (corerp.ApplicationsClientDeleteResponse, error) {
				setCapture(ctx, &http.Response{StatusCode: 200})
				return corerp.ApplicationsClientDeleteResponse{}, nil
			})

		deleted, err := client.DeleteApplication(t.Context(), testResourceID, false)
		require.NoError(t, err)
		require.True(t, deleted)
	})

	t.Run("DeleteApplication_WithResourceGroupNotFound", func(t *testing.T) {
		// Test case where ListResourcesInApplication returns 404 error (resource group doesn't exist)
		// This should be ignored and deletion should continue
		ctrl := gomock.NewController(t)
		mock := NewMockapplicationResourceClient(ctrl)
		mockResourceProviderClient := NewMockresourceProviderClient(ctrl)
		genericResourceMock := NewMockgenericResourceClient(ctrl)
		client := createClient(mock)
		client.genericResourceClientFactory = func(scope string, resourceType string) (genericResourceClient, error) {
			return genericResourceMock, nil
		}
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return mockResourceProviderClient, nil
		}

		// Mock ListAllResourceTypesNames to return one provider with resource types
		mockResourceProviderClient.EXPECT().
			NewListProviderSummariesPager("local", gomock.Any()).
			Return(pager(resourceProviderSummaryPages))

		// Mock GetProviderSummary to return valid responses for listing resource types
		mockResourceProviderClient.EXPECT().
			GetProviderSummary(gomock.Any(), "local", gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, plane string, providerName string, opts *ucp.ResourceProvidersClientGetProviderSummaryOptions) (ucp.ResourceProvidersClientGetProviderSummaryResponse, error) {
				summary := findProviderSummary(providerName)
				if summary != nil {
					return ucp.ResourceProvidersClientGetProviderSummaryResponse{
						ResourceProviderSummary: *summary,
					}, nil
				}

				// Fallback for providers not in test data
				return ucp.ResourceProvidersClientGetProviderSummaryResponse{
					Name: &providerName,
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resourceType1": {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
						},
					},
				}, nil
			}).AnyTimes()

		// Mock genericResourceClient to return 404 when listing resources
		// This simulates the resource group not existing
		genericResourceMock.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			DoAndReturn(func(opts *generated.GenericResourcesClientListByRootScopeOptions) *runtime.Pager[generated.GenericResourcesClientListByRootScopeResponse] {
				// Create a handler that returns error immediately
				handler := runtime.PagingHandler[generated.GenericResourcesClientListByRootScopeResponse]{
					More: func(page generated.GenericResourcesClientListByRootScopeResponse) bool {
						return false
					},
					Fetcher: func(ctx context.Context, page *generated.GenericResourcesClientListByRootScopeResponse) (generated.GenericResourcesClientListByRootScopeResponse, error) {
						// Return 404 error immediately
						return generated.GenericResourcesClientListByRootScopeResponse{}, &azcore.ResponseError{
							StatusCode: http.StatusNotFound,
							ErrorCode:  v1.CodeNotFound,
						}
					},
				}
				return runtime.NewPager(handler)
			}).AnyTimes()

		// Even though ListResourcesInApplication fails with 404, Delete should still be called
		mock.EXPECT().
			Delete(gomock.Any(), testResourceName, gomock.Any()).
			DoAndReturn(func(ctx context.Context, s string, acdo *corerp.ApplicationsClientDeleteOptions) (corerp.ApplicationsClientDeleteResponse, error) {
				setCapture(ctx, &http.Response{StatusCode: 200})
				return corerp.ApplicationsClientDeleteResponse{}, nil
			})

		deleted, err := client.DeleteApplication(t.Context(), testResourceID, false)
		require.NoError(t, err)
		require.True(t, deleted)
	})

	t.Run("DeleteApplication_WithListResourcesError", func(t *testing.T) {
		// Test case where ListResourcesInApplication returns a non-404 error
		// This should cause DeleteApplication to fail and return the error
		ctrl := gomock.NewController(t)
		mock := NewMockapplicationResourceClient(ctrl)
		mockResourceProviderClient := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return mockResourceProviderClient, nil
		}

		// Mock ListProviderSummaries to return an error
		mockResourceProviderClient.EXPECT().
			NewListProviderSummariesPager("local", gomock.Any()).
			DoAndReturn(func(plane string, opts *ucp.ResourceProvidersClientListProviderSummariesOptions) *runtime.Pager[ucp.ResourceProvidersClientListProviderSummariesResponse] {
				// Create a handler that returns error immediately
				handler := runtime.PagingHandler[ucp.ResourceProvidersClientListProviderSummariesResponse]{
					More: func(page ucp.ResourceProvidersClientListProviderSummariesResponse) bool {
						return false
					},
					Fetcher: func(ctx context.Context, page *ucp.ResourceProvidersClientListProviderSummariesResponse) (ucp.ResourceProvidersClientListProviderSummariesResponse, error) {
						// Return internal server error immediately
						return ucp.ResourceProvidersClientListProviderSummariesResponse{}, &azcore.ResponseError{
							StatusCode: http.StatusInternalServerError,
							ErrorCode:  "InternalServerError",
						}
					},
				}
				return runtime.NewPager(handler)
			})

		// Delete should NOT be called when ListResourcesInApplication fails with non-404 error
		// No expectation set for mock.Delete()

		deleted, err := client.DeleteApplication(t.Context(), testResourceID, false)
		require.Error(t, err)
		require.False(t, deleted)
		// Verify the error is propagated correctly
		require.Contains(t, err.Error(), "failed to list resource provider summaries")
	})
}

func Test_Environment(t *testing.T) {
	t.Parallel()
	createClient := func(wrapped environmentResourceClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			environmentResourceClientFactory: func(scope string) (environmentResourceClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	testResourceType := "Applications.Core/environments"
	testResourceName := "test-environment"
	testResourceID := testScope + "/providers/" + testResourceType + "/" + testResourceName

	expectedResource := corerp.EnvironmentResource{
		ID:       &testResourceID,
		Name:     &testResourceName,
		Type:     &testResourceType,
		Location: to.Ptr(v1.LocationGlobal),
	}

	listPages := []corerp.EnvironmentsClientListByScopeResponse{
		{
			Value: []*corerp.EnvironmentResource{
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test1"),
					Name:     new("test1"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
				},
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test2"),
					Name:     new("test2"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
				},
			},
			NextLink: new("0"),
		},
		{
			Value: []*corerp.EnvironmentResource{
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test3"),
					Name:     new("test3"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
				},
				{
					ID:       new(testScope + "/providers/" + testResourceType + "/" + "test4"),
					Name:     new("test4"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
				},
			},
			NextLink: new("1"),
		},
	}

	t.Run("ListEnvironments", func(t *testing.T) {
		mock := NewMockenvironmentResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			NewListByScopePager(gomock.Any()).
			Return(pager(listPages))

		expectedResourceList := []corerp.EnvironmentResource{*listPages[0].Value[0], *listPages[0].Value[1], *listPages[1].Value[0], *listPages[1].Value[1]}

		resources, err := client.ListEnvironments(t.Context())
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("ListEnvironmentsAll", func(t *testing.T) {
		mock := NewMockenvironmentResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			NewListByScopePager(gomock.Any()).
			Return(pager(listPages))

		expectedResourceList := []corerp.EnvironmentResource{*listPages[0].Value[0], *listPages[0].Value[1], *listPages[1].Value[0], *listPages[1].Value[1]}

		resources, err := client.ListEnvironmentsAll(t.Context())
		require.NoError(t, err)
		require.Equal(t, expectedResourceList, resources)
	})

	t.Run("GetEnvironment", func(t *testing.T) {
		mock := NewMockenvironmentResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			Get(gomock.Any(), testResourceName, gomock.Any()).
			Return(corerp.EnvironmentsClientGetResponse{EnvironmentResource: expectedResource}, nil)

		environment, err := client.GetEnvironment(t.Context(), testResourceID)
		require.NoError(t, err)
		require.Equal(t, expectedResource, environment)
	})

	t.Run("CreateOrUpdateEnviroment", func(t *testing.T) {
		mock := NewMockenvironmentResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			CreateOrUpdate(gomock.Any(), testResourceName, expectedResource, gomock.Any()).
			Return(corerp.EnvironmentsClientCreateOrUpdateResponse{EnvironmentResource: expectedResource}, nil)

		err := client.CreateOrUpdateEnvironment(t.Context(), testResourceID, &expectedResource)
		require.NoError(t, err)
	})

	t.Run("DeleteEnvironment", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mock := NewMockenvironmentResourceClient(ctrl)
		applicationResourceMock := NewMockapplicationResourceClient(ctrl)
		genericResourceMock := NewMockgenericResourceClient(ctrl)
		resourceProviderMock := NewMockresourceProviderClient(ctrl)
		client := createClient(mock)
		client.applicationResourceClientFactory = func(scope string) (applicationResourceClient, error) {
			return applicationResourceMock, nil
		}
		client.resourceProviderClientFactory = func() (resourceProviderClient, error) {
			return resourceProviderMock, nil
		}
		client.genericResourceClientFactory = func(scope string, resourceType string) (genericResourceClient, error) {
			return genericResourceMock, nil
		}

		resourceListPages := []generated.GenericResourcesClientListByRootScopeResponse{
			{
				Value: []*generated.GenericResource{
					{
						ID:       new(testScope + "/providers/Applications.Test/testResources/test1"),
						Name:     new("test1"),
						Type:     new("Applications.Test1/resourceType1"),
						Location: to.Ptr(v1.LocationGlobal),
						Properties: map[string]any{
							"application": testScope + "/providers/Applications.Core/applications/test-application",
							"environment": testScope + "/providers/Applications.Core/environments/test-environment",
						},
					},
				},
				NextLink: new("0"),
			},
		}

		resourceProviderMock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, plane string, providerName string, opts *ucp.ResourceProvidersClientGetProviderSummaryOptions) (ucp.ResourceProvidersClientGetProviderSummaryResponse, error) {
				summary := findProviderSummary(providerName)
				if summary != nil {
					return ucp.ResourceProvidersClientGetProviderSummaryResponse{
						ResourceProviderSummary: *summary,
					}, nil
				}

				// Fallback for providers not in test data
				return ucp.ResourceProvidersClientGetProviderSummaryResponse{
					Name: &providerName,
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resourceType" + string(providerName[len(providerName)-1]): {
							APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
								version: {},
							},
						},
					},
				}, nil
			}).AnyTimes()

		// Handle deletion of resources in the application.
		genericResourceMock.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(resourceListPages)).AnyTimes()

		genericResourceMock.EXPECT().
			BeginDelete(gomock.Any(), "test1", gomock.Any()).
			Return(poller(&generated.GenericResourcesClientDeleteResponse{}), nil)

		// Setup deletion of applications in the environment.
		applicationListPages := []corerp.ApplicationsClientListByScopeResponse{
			{
				Value: []*corerp.ApplicationResource{
					{
						ID:       new(testScope + "/providers/Applications.Core/applications/test-application"),
						Name:     new("test-application"),
						Type:     new("Applications.Core/applications"),
						Location: to.Ptr(v1.LocationGlobal),
						Properties: &corerp.ApplicationProperties{
							Environment: new(testScope + "/providers/Applications.Core/environments/test-environment"),
						},
					},
				},
				NextLink: new("0"),
			},
		}
		resourceProviderMock.EXPECT().
			NewListProviderSummariesPager("local", gomock.Any()).
			Return(pager(resourceProviderSummaryPages))

		applicationResourceMock.EXPECT().
			NewListByScopePager(gomock.Any()).
			Return(pager(applicationListPages))

		applicationResourceMock.EXPECT().
			Delete(gomock.Any(), "test-application", gomock.Any()).
			DoAndReturn(func(ctx context.Context, s string, acdo *corerp.ApplicationsClientDeleteOptions) (corerp.ApplicationsClientDeleteResponse, error) {
				setCapture(ctx, &http.Response{StatusCode: 200})
				return corerp.ApplicationsClientDeleteResponse{}, nil
			})

		mock.EXPECT().
			Delete(gomock.Any(), testResourceName, gomock.Any()).
			DoAndReturn(func(ctx context.Context, s string, acdo *corerp.EnvironmentsClientDeleteOptions) (corerp.EnvironmentsClientDeleteResponse, error) {
				setCapture(ctx, &http.Response{StatusCode: 200})
				return corerp.EnvironmentsClientDeleteResponse{}, nil
			})

		deleted, err := client.DeleteEnvironment(t.Context(), testResourceID)
		require.NoError(t, err)
		require.True(t, deleted)
	})
}

func Test_RadiusCoreEnvironment(t *testing.T) {
	t.Parallel()
	createClient := func(wrapped radiusCoreEnvironmentResourceClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			radiusCoreEnvironmentResourceClientFactory: func(scope string) (radiusCoreEnvironmentResourceClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	testResourceType := "Radius.Core/environments"

	listPages := []corerpv20250801.EnvironmentsClientListByScopeResponse{
		{
			Value: []*corerpv20250801.EnvironmentResource{
				{
					ID:       to.Ptr(testScope + "/providers/" + testResourceType + "/" + "test1"),
					Name:     to.Ptr("test1"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
				},
				{
					ID:       to.Ptr(testScope + "/providers/" + testResourceType + "/" + "test2"),
					Name:     to.Ptr("test2"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
				},
			},
			NextLink: to.Ptr("0"),
		},
		{
			Value: []*corerpv20250801.EnvironmentResource{
				{
					ID:       to.Ptr(testScope + "/providers/" + testResourceType + "/" + "test3"),
					Name:     to.Ptr("test3"),
					Type:     &testResourceType,
					Location: to.Ptr(v1.LocationGlobal),
				},
			},
			NextLink: to.Ptr("1"),
		},
	}

	t.Run("ListRadiusCoreEnvironmentsAll", func(t *testing.T) {
		mock := NewMockradiusCoreEnvironmentResourceClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			NewListByScopePager(gomock.Any()).
			Return(pager(listPages))

		expected := []corerpv20250801.EnvironmentResource{
			*listPages[0].Value[0],
			*listPages[0].Value[1],
			*listPages[1].Value[0],
		}

		resources, err := client.ListRadiusCoreEnvironmentsAll(t.Context())
		require.NoError(t, err)
		require.Equal(t, expected, resources)
	})
}

func Test_ResourceGroup(t *testing.T) {
	t.Parallel()
	createClient := func(wrapped resourceGroupClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			resourceGroupClientFactory: func() (resourceGroupClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	testResourceName := "test-resource-group"

	expectedResource := ucp.ResourceGroupResource{
		ID:       new("/planes/radius/local/resourcegroups/" + testResourceName),
		Name:     &testResourceName,
		Type:     new("System.Resources/resourceGroups"),
		Location: to.Ptr(v1.LocationGlobal),
	}

	t.Run("ListResourceGroups", func(t *testing.T) {
		mock := NewMockresourceGroupClient(gomock.NewController(t))
		client := createClient(mock)

		resourceGroupPages := []ucp.ResourceGroupsClientListResponse{
			{
				Value: []*ucp.ResourceGroupResource{
					{
						ID:       new("/planes/radius/local/resourcegroups/test1"),
						Name:     new("test1"),
						Type:     new("System.Resources/resourceGroups"),
						Location: to.Ptr(v1.LocationGlobal),
					},
					{
						ID:       new("/planes/radius/local/resourcegroups/test2"),
						Name:     new("test2"),
						Type:     new("System.Resources/resourceGroups"),
						Location: to.Ptr(v1.LocationGlobal),
					},
				},
				NextLink: new("0"),
			},
			{
				Value: []*ucp.ResourceGroupResource{
					{
						ID:       new("/planes/radius/local/resourcegroups/test3"),
						Name:     new("test3"),
						Type:     new("System.Resources/resourceGroups"),
						Location: to.Ptr(v1.LocationGlobal),
					},
					{
						ID:       new("/planes/radius/local/resourcegroups/test4"),
						Name:     new("test4"),
						Type:     new("System.Resources/resourceGroups"),
						Location: to.Ptr(v1.LocationGlobal),
					},
				},
				NextLink: new("1"),
			},
		}

		mock.EXPECT().
			NewListPager(gomock.Any(), gomock.Any()).
			Return(pager(resourceGroupPages))

		expected := []ucp.ResourceGroupResource{*resourceGroupPages[0].Value[0], *resourceGroupPages[0].Value[1], *resourceGroupPages[1].Value[0], *resourceGroupPages[1].Value[1]}

		groups, err := client.ListResourceGroups(t.Context(), "local")
		require.NoError(t, err)
		require.Equal(t, expected, groups)
	})

	t.Run("GetResourceGroup", func(t *testing.T) {
		mock := NewMockresourceGroupClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			Get(gomock.Any(), "local", testResourceName, gomock.Any()).
			Return(ucp.ResourceGroupsClientGetResponse{ResourceGroupResource: expectedResource}, nil)

		group, err := client.GetResourceGroup(t.Context(), "local", testResourceName)
		require.NoError(t, err)
		require.Equal(t, expectedResource, group)
	})

	t.Run("CreateOrUpdateResourceGroup", func(t *testing.T) {
		mock := NewMockresourceGroupClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			CreateOrUpdate(gomock.Any(), "local", testResourceName, expectedResource, gomock.Any()).
			Return(ucp.ResourceGroupsClientCreateOrUpdateResponse{}, nil)

		err := client.CreateOrUpdateResourceGroup(t.Context(), "local", testResourceName, &expectedResource)
		require.NoError(t, err)
	})

	// DeleteResourceGroupRecord deletes only the group record. Enumerating and deleting the group's
	// contents is the caller's responsibility, so this asserts no listing happens here.
	t.Run("DeleteResourceGroupRecord", func(t *testing.T) {
		mockResourceGroupClient := NewMockresourceGroupClient(gomock.NewController(t))
		client := createClient(mockResourceGroupClient)

		mockResourceGroupClient.EXPECT().
			Delete(gomock.Any(), "local", testResourceName, gomock.Any()).
			DoAndReturn(func(ctx context.Context, s1, s2 string, rgcdo *ucp.ResourceGroupsClientDeleteOptions) (ucp.ResourceGroupsClientDeleteResponse, error) {
				setCapture(ctx, &http.Response{StatusCode: 200})
				return ucp.ResourceGroupsClientDeleteResponse{}, nil
			})

		deleted, err := client.DeleteResourceGroupRecord(t.Context(), "local", testResourceName)
		require.NoError(t, err)
		require.True(t, deleted)
	})

	// A 204 means the group was not there to begin with, which is reported as "not deleted" rather
	// than as an error so that repeating the command is harmless.
	t.Run("DeleteResourceGroupRecord reports a missing group", func(t *testing.T) {
		mockResourceGroupClient := NewMockresourceGroupClient(gomock.NewController(t))
		client := createClient(mockResourceGroupClient)

		mockResourceGroupClient.EXPECT().
			Delete(gomock.Any(), "local", testResourceName, gomock.Any()).
			DoAndReturn(func(ctx context.Context, s1, s2 string, rgcdo *ucp.ResourceGroupsClientDeleteOptions) (ucp.ResourceGroupsClientDeleteResponse, error) {
				setCapture(ctx, &http.Response{StatusCode: 204})
				return ucp.ResourceGroupsClientDeleteResponse{}, nil
			})

		deleted, err := client.DeleteResourceGroupRecord(t.Context(), "local", testResourceName)
		require.NoError(t, err)
		require.False(t, deleted)
	})
}

// Test_DeleteResourceGroupRecord covers the record delete in isolation. The group's contents are
// deleted by the `rad group delete` command before this is called, in dependency order, so this
// method neither enumerates nor deletes them. See pkg/cli/cmd/group/delete.
func Test_DeleteResourceGroupRecord(t *testing.T) {
	t.Parallel()

	t.Run("deletes the group record without listing its contents", func(t *testing.T) {
		client, rgClient, genericClient, rpClient := setupResourceGroupMocks(t)

		// No listing expectations are registered on these mocks on purpose: a call to either would
		// fail the test, which is what pins the enumeration to the caller.
		_ = genericClient
		_ = rpClient

		mockResourceGroupDeletion(rgClient, "local", "test-rg")

		deleted, err := client.DeleteResourceGroupRecord(t.Context(), "local", "test-rg")
		require.NoError(t, err)
		require.True(t, deleted)
	})

	t.Run("propagates a delete failure", func(t *testing.T) {
		client, rgClient, _, _ := setupResourceGroupMocks(t)

		rgClient.EXPECT().
			Delete(gomock.Any(), "local", "test-rg", gomock.Any()).
			Return(ucp.ResourceGroupsClientDeleteResponse{}, errors.New("deletion failed")).Times(1)

		deleted, err := client.DeleteResourceGroupRecord(t.Context(), "local", "test-rg")
		require.Error(t, err)
		require.Contains(t, err.Error(), "deletion failed")
		require.False(t, deleted)
	})
}

// runListTest is a helper for testing list operations with filters
func runListTest(t *testing.T, client *UCPApplicationsManagementClient, resourceGroupName, environmentID, applicationID string, expectedNames []string) {
	resources, err := client.ListResourcesInResourceGroupFiltered(
		t.Context(), "local", resourceGroupName, environmentID, applicationID)
	require.NoError(t, err)
	require.Len(t, resources, len(expectedNames))
	for i, expectedName := range expectedNames {
		require.Equal(t, expectedName, *resources[i].Name)
	}
}

func Test_ListResourcesInResourceGroup(t *testing.T) {
	t.Parallel()

	envID := "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/test-env"
	appID := "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/test-app"

	// Test data
	resource1 := withProperties(
		createResource("resource1", "Applications.Test1/resourceType1"),
		map[string]any{"environment": envID, "application": appID})
	resource2 := withProperties(
		createResource("resource2", "Applications.Core/environments"),
		map[string]any{"environment": envID})
	resource3 := withProperties(
		createResource("resource3", "Applications.Test1/resourceType1"),
		map[string]any{"application": appID})
	resource4 := createResource("resource4", "Applications.Test2/resourceType2")

	allResources := createResourceList(resource1, resource2, resource3, resource4)
	emptyResources := createResourceList()

	t.Run("list all resources", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockListProviders(mockRP, "local")
		mockProviderSummaries(mockRP, "local", scopeResourceTypeCount)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResources)).Times(scopeResourceTypeCount)

		resources, err := client.ListResourcesInResourceGroup(t.Context(), "local", "test-group")
		require.NoError(t, err)
		require.Len(t, resources, 4)
		require.Equal(t, "resource1", *resources[0].Name)
		require.Equal(t, "resource2", *resources[1].Name)
		require.Equal(t, "resource3", *resources[2].Name)
		require.Equal(t, "resource4", *resources[3].Name)
	})

	t.Run("empty resource group", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockListProviders(mockRP, "local")
		mockProviderSummaries(mockRP, "local", scopeResourceTypeCount)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(emptyResources)).Times(scopeResourceTypeCount)

		resources, err := client.ListResourcesInResourceGroup(t.Context(), "local", "test-group")
		require.NoError(t, err)
		require.Empty(t, resources)
	})

	t.Run("API version errors", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		// Provider summaries with partial API versions
		summariesWithErrors := []ucp.ResourceProvidersClientListProviderSummariesResponse{{
			Value: []*ucp.ResourceProviderSummary{
				{
					Name: new("Applications.Test"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resources": {APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{version: {}}},
					},
				},
				{
					Name: new("Applications.TestNoVersion"),
					ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
						"resources": {}, // Empty API versions
					},
				},
			},
			NextLink: new("0"),
		}}

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockRP.EXPECT().
			NewListProviderSummariesPager("local", gomock.Any()).
			Return(pager(summariesWithErrors))

		// First provider succeeds
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
				ResourceProviderSummary: *summariesWithErrors[0].Value[0],
			}, nil)

		// Second provider has empty API versions, so it falls back to the generated client's
		// default API version rather than failing the whole enumeration.
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.TestNoVersion", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
				ResourceProviderSummary: *summariesWithErrors[0].Value[1],
			}, nil)

		testResource := createResourceList(createResource("resource1", "Applications.Test/resources"))

		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(testResource)).Times(1)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(emptyResources)).Times(1)

		resources, err := client.ListResourcesInResourceGroup(t.Context(), "local", "test-group")
		require.NoError(t, err)
		require.Len(t, resources, 1)
		require.Equal(t, "resource1", *resources[0].Name)
	})

	// A 404 from an individual resource type's listing must not be reported as a 404 from this
	// method. Callers read a 404 here as "the resource group does not exist" and treat it as a
	// no-op, so letting a per-type 404 through would make an enumeration failure look like an
	// already-deleted group and leave the group and its contents in place while reporting success.
	t.Run("per-resource-type 404 is not reported as a missing group", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockListProviders(mockRP, "local")

		// Enumeration stops at the first failing type, so the number of provider summary lookups
		// is not fixed.
		mockProviderSummaries(mockRP, "local", 1)

		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			DoAndReturn(func(*generated.GenericResourcesClientListByRootScopeOptions) *runtime.Pager[generated.GenericResourcesClientListByRootScopeResponse] {
				return runtime.NewPager(runtime.PagingHandler[generated.GenericResourcesClientListByRootScopeResponse]{
					More: func(generated.GenericResourcesClientListByRootScopeResponse) bool { return true },
					Fetcher: func(context.Context, *generated.GenericResourcesClientListByRootScopeResponse) (generated.GenericResourcesClientListByRootScopeResponse, error) {
						return generated.GenericResourcesClientListByRootScopeResponse{}, &azcore.ResponseError{
							StatusCode: http.StatusNotFound,
							ErrorCode:  v1.CodeNotFound,
						}
					},
				})
			}).AnyTimes()

		resources, err := client.ListResourcesInResourceGroup(t.Context(), "local", "test-group")
		require.Error(t, err)
		require.Nil(t, resources)
		require.False(t, Is404Error(err), "a per-resource-type 404 must not be classified as a missing resource group")
	})

	t.Run("per-resource-type fake-server 404 is not reported as a missing group", func(t *testing.T) {
		// Is404Error matches a fake server's 404 on message text, and rendering the cause into the
		// message preserves that text. Returning a ResourceEnumerationError is what keeps this
		// case from being read as a missing group, which would make `rad group delete` report
		// success without deleting anything.
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockListProviders(mockRP, "local")
		mockProviderSummaries(mockRP, "local", 1)

		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			DoAndReturn(func(*generated.GenericResourcesClientListByRootScopeOptions) *runtime.Pager[generated.GenericResourcesClientListByRootScopeResponse] {
				return runtime.NewPager(runtime.PagingHandler[generated.GenericResourcesClientListByRootScopeResponse]{
					More: func(generated.GenericResourcesClientListByRootScopeResponse) bool { return true },
					Fetcher: func(context.Context, *generated.GenericResourcesClientListByRootScopeResponse) (generated.GenericResourcesClientListByRootScopeResponse, error) {
						return generated.GenericResourcesClientListByRootScopeResponse{}, errors.New(fakeServerNotFoundResponse)
					},
				})
			}).AnyTimes()

		resources, err := client.ListResourcesInResourceGroup(t.Context(), "local", "test-group")
		require.Error(t, err)
		require.Nil(t, resources)
		require.Contains(t, err.Error(), fakeServerNotFoundResponse, "the underlying cause must still be visible to a human")
		require.True(t, IsResourceEnumerationError(err))
		require.False(t, Is404Error(err), "a fake-server 404 for one resource type must not be classified as a missing resource group")
	})

	t.Run("filter by environment", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockListProviders(mockRP, "local")
		mockProviderSummaries(mockRP, "local", scopeResourceTypeCount)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResources)).Times(scopeResourceTypeCount)

		runListTest(t, client, "test-group", envID, "", []string{"resource1", "resource2"})
	})

	t.Run("filter by application", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockListProviders(mockRP, "local")
		mockProviderSummaries(mockRP, "local", scopeResourceTypeCount)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResources)).Times(scopeResourceTypeCount)

		runListTest(t, client, "test-group", "", appID, []string{"resource1", "resource3"})
	})

	t.Run("filter by both", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockListProviders(mockRP, "local")
		mockProviderSummaries(mockRP, "local", scopeResourceTypeCount)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResources)).Times(scopeResourceTypeCount)

		runListTest(t, client, "test-group", envID, appID, []string{"resource1"})
	})

	t.Run("no filters", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockListProviders(mockRP, "local")
		mockProviderSummaries(mockRP, "local", scopeResourceTypeCount)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResources)).Times(scopeResourceTypeCount)

		runListTest(t, client, "test-group", "", "", []string{"resource1", "resource2", "resource3", "resource4"})
	})
}

// runListResourcesOfTypeTest is a helper for testing list resources of type operations with filters
func runListResourcesOfTypeTest(t *testing.T, client *UCPApplicationsManagementClient, resourceGroupName, resourceType, environmentID, applicationID string, expectedNames []string) {
	resources, err := client.ListResourcesOfTypeInResourceGroupFiltered(
		t.Context(), "local", resourceGroupName, resourceType, environmentID, applicationID)
	require.NoError(t, err)
	require.Len(t, resources, len(expectedNames))
	for i, expectedName := range expectedNames {
		require.Equal(t, expectedName, *resources[i].Name)
	}
}

func Test_ListResourcesOfTypeInResourceGroup(t *testing.T) {
	t.Parallel()

	testResourceType := "Applications.Test1/resourceType1"
	envID := "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/test-env"
	appID := "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/test-app"

	// Test data
	resource1 := withProperties(
		createResource("resource1", testResourceType),
		map[string]any{"environment": envID, "application": appID})
	resource2 := withProperties(
		createResource("resource2", testResourceType),
		map[string]any{"environment": envID})
	resource3 := withProperties(
		createResource("resource3", testResourceType),
		map[string]any{"application": appID})

	allResourcesOfType := createResourceList(resource1, resource2, resource3)
	emptyResources := createResourceList()

	t.Run("list specific type", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test1", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
				ResourceProviderSummary: *resourceProviderSummaryPages[0].Value[0],
			}, nil)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResourcesOfType))

		resources, err := client.ListResourcesOfTypeInResourceGroup(
			t.Context(), "local", "test-group", testResourceType)
		require.NoError(t, err)
		require.Len(t, resources, 3)
		require.Equal(t, "resource1", *resources[0].Name)
		require.Equal(t, "resource2", *resources[1].Name)
		require.Equal(t, "resource3", *resources[2].Name)
	})

	t.Run("empty results", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test1", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
				ResourceProviderSummary: *resourceProviderSummaryPages[0].Value[0],
			}, nil)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(emptyResources))

		resources, err := client.ListResourcesOfTypeInResourceGroup(
			t.Context(), "local", "test-group", testResourceType)
		require.NoError(t, err)
		require.Empty(t, resources)
	})

	t.Run("API version error", func(t *testing.T) {
		client, mockRG, _, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Unknown.Provider", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{}, fmt.Errorf("provider not found"))

		_, err := client.ListResourcesOfTypeInResourceGroup(
			t.Context(), "local", "test-group", "Unknown.Provider/unknownType")
		require.Error(t, err)
		require.Contains(t, err.Error(), "provider not found")
	})

	t.Run("filter by environment", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test1", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
				ResourceProviderSummary: *resourceProviderSummaryPages[0].Value[0],
			}, nil)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResourcesOfType))

		runListResourcesOfTypeTest(t, client, "test-group", testResourceType, envID, "", []string{"resource1", "resource2"})
	})

	t.Run("filter by application", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test1", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
				ResourceProviderSummary: *resourceProviderSummaryPages[0].Value[0],
			}, nil)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResourcesOfType))

		runListResourcesOfTypeTest(t, client, "test-group", testResourceType, "", appID, []string{"resource1", "resource3"})
	})

	t.Run("filter by both", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test1", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
				ResourceProviderSummary: *resourceProviderSummaryPages[0].Value[0],
			}, nil)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResourcesOfType))

		runListResourcesOfTypeTest(t, client, "test-group", testResourceType, envID, appID, []string{"resource1"})
	})

	t.Run("no matches", func(t *testing.T) {
		client, mockRG, mockGeneric, mockRP := setupResourceGroupMocks(t)

		mockResourceGroupExists(mockRG, "local", "test-group", 1)
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", "Applications.Test1", gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{
				ResourceProviderSummary: *resourceProviderSummaryPages[0].Value[0],
			}, nil)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(pager(allResourcesOfType))

		otherEnvID := "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/other-env"
		runListResourcesOfTypeTest(t, client, "test-group", testResourceType, otherEnvID, "", []string{})
	})
}

func Test_ResourceProvider(t *testing.T) {
	t.Parallel()
	createClient := func(wrapped resourceProviderClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			resourceProviderClientFactory: func() (resourceProviderClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	testResourceProviderName := "Applications.Test"

	expectedResource := ucp.ResourceProviderResource{
		ID:       new("/planes/radius/local/providers/System.Resources/resourceProviders/" + testResourceProviderName),
		Name:     &testResourceProviderName,
		Type:     new("System.Resources/resourceProviders"),
		Location: to.Ptr(v1.LocationGlobal),
	}

	t.Run("ListResourceProviders", func(t *testing.T) {
		mock := NewMockresourceProviderClient(gomock.NewController(t))
		client := createClient(mock)

		resourceProviderPages := []ucp.ResourceProvidersClientListResponse{
			{
				Value: []*ucp.ResourceProviderResource{
					{
						ID:       new("/planes/radius/local/providers/System.Resources/resourceProviders/Applications.Test1"),
						Name:     new("Applications.Test1"),
						Type:     new("System.Resources/resourceProviders"),
						Location: to.Ptr(v1.LocationGlobal),
					},
					{
						ID:       new("/planes/radius/local/providers/System.Resources/resourceProviders/Applications.Test2"),
						Name:     new("Applications.Test2"),
						Type:     new("System.Resources/resourceProviders"),
						Location: to.Ptr(v1.LocationGlobal),
					},
				},
				NextLink: new("0"),
			},
			{
				Value: []*ucp.ResourceProviderResource{
					{
						ID:       new("/planes/radius/local/providers/System.Resources/resourceProviders/Applications.Test3"),
						Name:     new("Applications.Test3"),
						Type:     new("System.Resources/resourceProviders"),
						Location: to.Ptr(v1.LocationGlobal),
					},
					{
						ID:       new("/planes/radius/local/providers/System.Resources/resourceProviders/Applications.Test4"),
						Name:     new("Applications.Test4"),
						Type:     new("System.Resources/resourceProviders"),
						Location: to.Ptr(v1.LocationGlobal),
					},
				},
				NextLink: new("1"),
			},
		}

		mock.EXPECT().
			NewListPager(gomock.Any(), gomock.Any()).
			Return(pager(resourceProviderPages))

		expected := []ucp.ResourceProviderResource{*resourceProviderPages[0].Value[0], *resourceProviderPages[0].Value[1], *resourceProviderPages[1].Value[0], *resourceProviderPages[1].Value[1]}

		groups, err := client.ListResourceProviders(t.Context(), "local")
		require.NoError(t, err)
		require.Equal(t, expected, groups)
	})

	t.Run("GetResourceProvider", func(t *testing.T) {
		mock := NewMockresourceProviderClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			Get(gomock.Any(), "local", testResourceProviderName, gomock.Any()).
			Return(ucp.ResourceProvidersClientGetResponse{ResourceProviderResource: expectedResource}, nil)

		group, err := client.GetResourceProvider(t.Context(), "local", testResourceProviderName)
		require.NoError(t, err)
		require.Equal(t, expectedResource, group)
	})

	t.Run("CreateOrUpdateResourceProvider", func(t *testing.T) {
		mock := NewMockresourceProviderClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			BeginCreateOrUpdate(gomock.Any(), "local", testResourceProviderName, expectedResource, gomock.Any()).
			Return(poller(&ucp.ResourceProvidersClientCreateOrUpdateResponse{ResourceProviderResource: expectedResource}), nil)

		result, err := client.CreateOrUpdateResourceProvider(t.Context(), "local", testResourceProviderName, &expectedResource)
		require.NoError(t, err)
		require.Equal(t, result, expectedResource)
	})

	t.Run("DeleteResourceProvider", func(t *testing.T) {
		mock := NewMockresourceProviderClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			BeginDelete(gomock.Any(), "local", testResourceProviderName, gomock.Any()).
			DoAndReturn(func(ctx context.Context, s1, s2 string, rgcdo *ucp.ResourceProvidersClientBeginDeleteOptions) (*runtime.Poller[ucp.ResourceProvidersClientDeleteResponse], error) {
				setCapture(ctx, &http.Response{StatusCode: 200})
				return poller(&ucp.ResourceProvidersClientDeleteResponse{}), nil
			})

		deleted, err := client.DeleteResourceProvider(t.Context(), "local", testResourceProviderName)
		require.NoError(t, err)
		require.True(t, deleted)
	})

	t.Run("ListResourceProviderSummaries", func(t *testing.T) {
		mock := NewMockresourceProviderClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			NewListProviderSummariesPager(gomock.Any(), gomock.Any()).
			Return(pager(resourceProviderSummaryPages))
		expected := []ucp.ResourceProviderSummary{*resourceProviderSummaryPages[0].Value[0], *resourceProviderSummaryPages[0].Value[1], *resourceProviderSummaryPages[1].Value[0], *resourceProviderSummaryPages[1].Value[1], *resourceProviderSummaryPages[1].Value[2]}

		resourceProviderSummaries, err := client.ListResourceProviderSummaries(t.Context(), "local")
		require.NoError(t, err)
		require.Equal(t, expected, resourceProviderSummaries)
	})

	t.Run("GetResourceProviderSummary", func(t *testing.T) {
		mock := NewMockresourceProviderClient(gomock.NewController(t))
		client := createClient(mock)

		expectedResource := ucp.ResourceProviderSummary{
			Name: new("Applications.Test1"),
			ResourceTypes: map[string]*ucp.ResourceProviderSummaryResourceType{
				"resourceType1": {
					APIVersions: map[string]*ucp.ResourceTypeSummaryResultAPIVersion{
						version: {},
					},
					DefaultAPIVersion: new(version),
				},
			},
			Locations: map[string]*ucp.ResourceProviderSummaryLocation{
				"east": {},
			},
		}

		mock.EXPECT().
			GetProviderSummary(gomock.Any(), "local", testResourceProviderName, gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{ResourceProviderSummary: expectedResource}, nil)

		summary, err := client.GetResourceProviderSummary(t.Context(), "local", testResourceProviderName)
		require.NoError(t, err)
		require.Equal(t, expectedResource, summary)
	})
}

func Test_ResourceType(t *testing.T) {
	t.Parallel()
	createClient := func(wrapped resourceTypeClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			resourceTypeClientFactory: func() (resourceTypeClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	testResourceProviderName := "Applications.Test"
	testResourceTypeName := "testResources"

	expectedResource := ucp.ResourceTypeResource{
		ID:   new("/planes/radius/local/providers/System.Resources/resourceProviders/" + testResourceProviderName + "/resourceTypes/" + testResourceTypeName),
		Name: &testResourceTypeName,
		Type: new("System.Resources/resourceProviders/resourceTypes"),
	}

	t.Run("CreateOrUpdateResourceType", func(t *testing.T) {
		mock := NewMockresourceTypeClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			BeginCreateOrUpdate(gomock.Any(), "local", testResourceProviderName, testResourceTypeName, expectedResource, gomock.Any()).
			Return(poller(&ucp.ResourceTypesClientCreateOrUpdateResponse{ResourceTypeResource: expectedResource}), nil)

		result, err := client.CreateOrUpdateResourceType(t.Context(), "local", testResourceProviderName, testResourceTypeName, &expectedResource)
		require.NoError(t, err)
		require.Equal(t, expectedResource, result)
	})

	t.Run("DeleteResourceType", func(t *testing.T) {
		mock := NewMockresourceTypeClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			BeginDelete(gomock.Any(), "local", testResourceProviderName, testResourceTypeName, gomock.Any()).
			DoAndReturn(func(ctx context.Context, s1, s2, s3 string, options *ucp.ResourceTypesClientBeginDeleteOptions) (*runtime.Poller[ucp.ResourceTypesClientDeleteResponse], error) {
				setCapture(ctx, &http.Response{StatusCode: 200})
				return poller(&ucp.ResourceTypesClientDeleteResponse{}), nil
			})

		deleted, err := client.DeleteResourceType(t.Context(), "local", testResourceProviderName, testResourceTypeName)
		require.NoError(t, err)
		require.True(t, deleted)
	})
}

func Test_APIVersion(t *testing.T) {
	t.Parallel()
	createClient := func(wrapped apiVersionClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			apiVersionClientFactory: func() (apiVersionClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	testResourceProviderName := "Applications.Test"
	testResourceTypeName := "testResources"
	testAPIVersionResourceName := version

	expectedResource := ucp.APIVersionResource{
		ID:   new("/planes/radius/local/providers/System.Resources/resourceProviders/" + testResourceProviderName + "/resourceTypes/" + testResourceTypeName + "/apiVersions/" + testAPIVersionResourceName),
		Name: &testAPIVersionResourceName,
		Type: new("System.Resources/resourceProviders/resourceTypes/apiVersions"),
	}

	t.Run("CreateOrUpdateAPIVersion", func(t *testing.T) {
		mock := NewMockapiVersionClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			BeginCreateOrUpdate(gomock.Any(), "local", testResourceProviderName, testResourceTypeName, testAPIVersionResourceName, expectedResource, gomock.Any()).
			Return(poller(&ucp.APIVersionsClientCreateOrUpdateResponse{APIVersionResource: expectedResource}), nil)

		result, err := client.CreateOrUpdateAPIVersion(t.Context(), "local", testResourceProviderName, testResourceTypeName, testAPIVersionResourceName, &expectedResource)
		require.NoError(t, err)
		require.Equal(t, expectedResource, result)
	})
}

func Test_Location(t *testing.T) {
	t.Parallel()
	createClient := func(wrapped locationClient) *UCPApplicationsManagementClient {
		return &UCPApplicationsManagementClient{
			RootScope: testScope,
			locationClientFactory: func() (locationClient, error) {
				return wrapped, nil
			},
			capture: testCapture,
		}
	}

	testResourceProviderName := "Applications.Test"
	testLocationName := "east"

	expectedResource := ucp.LocationResource{
		ID:   new("/planes/radius/local/providers/System.Resources/resourceProviders/" + testResourceProviderName + "/locations/" + testLocationName),
		Name: &testLocationName,
		Type: new("System.Resources/resourceProviders/locations"),
	}

	t.Run("CreateOrUpdateLocation", func(t *testing.T) {
		mock := NewMocklocationClient(gomock.NewController(t))
		client := createClient(mock)

		mock.EXPECT().
			BeginCreateOrUpdate(gomock.Any(), "local", testResourceProviderName, testLocationName, expectedResource, gomock.Any()).
			Return(poller(&ucp.LocationsClientCreateOrUpdateResponse{LocationResource: expectedResource}), nil)

		result, err := client.CreateOrUpdateLocation(t.Context(), "local", testResourceProviderName, testLocationName, &expectedResource)
		require.NoError(t, err)
		require.Equal(t, expectedResource, result)
	})
}

func Test_isRadiusCoreType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		resourceType string
		want         bool
	}{
		{"Radius.Core/environments", true},
		{"radius.core/applications", true},
		{"RADIUS.CORE/recipePacks", true},
		{"Radius.Core", true},
		{"Radius.Compute/containers", false},
		{"Radius.CoreExtra/things", false},
		{"Applications.Core/containers", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.resourceType, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isRadiusCoreType(tt.resourceType))
		})
	}
}

func Test_extractScopeAndName(t *testing.T) {
	t.Parallel()
	client := UCPApplicationsManagementClient{
		RootScope: testScope,
	}

	t.Run("valid resource id", func(t *testing.T) {
		// Different from test scope
		scope, name, err := client.extractScopeAndName("/planes/radius/local/resourceGroups/my-rg/providers/Applications.Core/environments/my-env")
		require.NoError(t, err)
		require.Equal(t, "/planes/radius/local/resourceGroups/my-rg", scope)
		require.Equal(t, "my-env", name)
	})

	t.Run("valid name", func(t *testing.T) {
		scope, name, err := client.extractScopeAndName("my-env")
		require.NoError(t, err)
		require.Equal(t, testScope, scope)
		require.Equal(t, "my-env", name)
	})

	t.Run("invalid resource id", func(t *testing.T) {
		// Missing `/planes` makes it invalid.
		scope, name, err := client.extractScopeAndName("/local/resourceGroups/my-rg/providers/Applications.Core/environments/my-env")
		require.Error(t, err)
		require.Equal(t, "'/local/resourceGroups/my-rg/providers/Applications.Core/environments/my-env' is not a valid resource id", err.Error())
		require.Empty(t, scope)
		require.Empty(t, name)
	})
}

func Test_fullyQualifyID(t *testing.T) {
	t.Parallel()
	client := UCPApplicationsManagementClient{
		RootScope: testScope,
	}

	t.Run("valid resource id", func(t *testing.T) {
		// Different from test scope
		id, err := client.fullyQualifyID("/planes/radius/local/resourceGroups/my-rg/providers/Applications.Core/environments/my-env", "Applications.Core/environments")
		require.NoError(t, err)
		require.Equal(t, "/planes/radius/local/resourceGroups/my-rg/providers/Applications.Core/environments/my-env", id)
	})

	t.Run("preserves Radius.Core resource id", func(t *testing.T) {
		id, err := client.fullyQualifyID("/planes/radius/local/resourceGroups/my-rg/providers/Radius.Core/environments/my-env", "Applications.Core/environments")
		require.NoError(t, err)
		require.Equal(t, "/planes/radius/local/resourceGroups/my-rg/providers/Radius.Core/environments/my-env", id)
	})

	t.Run("valid name", func(t *testing.T) {
		id, err := client.fullyQualifyID("my-env", "Applications.Core/environments")
		require.NoError(t, err)
		require.Equal(t, "/planes/radius/local/resourceGroups/my-default-rg/providers/Applications.Core/environments/my-env", id)
	})

	t.Run("invalid resource id", func(t *testing.T) {
		// Missing `/planes` makes it invalid.
		id, err := client.fullyQualifyID("/local/resourceGroups/my-rg/providers/Applications.Core/environments/my-env", "Applications.Core/environments")
		require.Error(t, err)
		require.Equal(t, "'/local/resourceGroups/my-rg/providers/Applications.Core/environments/my-env' is not a valid resource id", err.Error())
		require.Empty(t, id)
	})
}

// findProviderSummary is a helper function to find a provider summary from test data
func findProviderSummary(providerName string) *ucp.ResourceProviderSummary {
	for _, page := range resourceProviderSummaryPages {
		for _, provider := range page.Value {
			if *provider.Name == providerName {
				return provider
			}
		}
	}

	return nil
}

func pager[S ~[]E, E any](pages S) *runtime.Pager[E] {
	// Generated autorest types don't implement comparable, so we use
	// the next link to encode the index of each page.
	if len(pages) == 0 {
		panic("At least one page is required (it can be empty)")
	}

	find := func(page E) int {
		v := reflect.ValueOf(page)
		next := v.FieldByName("NextLink").Elem()
		index, err := strconv.ParseInt(next.String(), 10, 64)
		if err != nil {
			panic(err)
		}

		return int(index)
	}

	handler := runtime.PagingHandler[E]{
		More: func(page E) bool {
			index := find(page)
			return index < len(pages)-1
		},
		Fetcher: func(ctx context.Context, page *E) (E, error) {
			if page == nil {
				return pages[0], nil
			}

			index := find(*page)
			return pages[index+1], nil
		},
	}

	return runtime.NewPager(handler)
}

func poller[T any](response *T) *runtime.Poller[T] {

	p, err := runtime.NewPoller(nil, runtime.Pipeline{}, &runtime.NewPollerOptions[T]{
		Response: response,
		Handler:  &pollingHandler[T]{Response: response},
	})
	if err != nil {
		panic(err)
	}

	return p
}

type pollingHandler[T any] struct {
	Response *T
}

func (ph *pollingHandler[T]) Done() bool {
	return true
}

func (ph *pollingHandler[T]) Poll(context.Context) (*http.Response, error) {
	panic("should not be called!")
}

func (ph *pollingHandler[T]) Result(ctx context.Context, out *T) error {
	*out = *ph.Response

	setCapture(ctx, &http.Response{StatusCode: 200})

	return nil
}

type holder struct {
	capture **http.Response
}

func setCapture(ctx context.Context, response *http.Response) {
	obj := ctx.Value(holder{})
	if obj != nil {
		holder := obj.(*holder)
		*holder.capture = response
	}
}

// Test_isResourceInApplication covers the ownership matching that rad app delete and
// rad env delete rely on to find the resources owned by an application. The match must be
// case-insensitive, because resource IDs are not case-normalized on the wire.
func Test_isResourceInApplication(t *testing.T) {
	applicationID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/applications/test-app"

	testcases := []struct {
		name       string
		properties map[string]any
		expected   bool
	}{
		{
			name:       "exact match",
			properties: map[string]any{"application": applicationID},
			expected:   true,
		},
		{
			name:       "case-insensitive match",
			properties: map[string]any{"application": strings.ToUpper(applicationID)},
			expected:   true,
		},
		{
			name:       "different application",
			properties: map[string]any{"application": applicationID + "-other"},
			expected:   false,
		},
		{
			name:       "no application property",
			properties: map[string]any{},
			expected:   false,
		},
		{
			name:       "empty application property",
			properties: map[string]any{"application": ""},
			expected:   false,
		},
		{
			name:       "non-string application property",
			properties: map[string]any{"application": 42},
			expected:   false,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resource := generated.GenericResource{Properties: tc.properties}
			require.Equal(t, tc.expected, isResourceInApplication(resource, applicationID))
		})
	}
}

// Test_isResourceInEnvironment covers the environment matching that rad env delete relies on
// to find the resources deployed into an environment.
func Test_isResourceInEnvironment(t *testing.T) {
	environmentID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/environments/test-env"

	testcases := []struct {
		name       string
		properties map[string]any
		expected   bool
	}{
		{
			name:       "exact match",
			properties: map[string]any{"environment": environmentID},
			expected:   true,
		},
		{
			name:       "case-insensitive match",
			properties: map[string]any{"environment": strings.ToUpper(environmentID)},
			expected:   true,
		},
		{
			name:       "different environment",
			properties: map[string]any{"environment": environmentID + "-other"},
			expected:   false,
		},
		{
			name:       "no environment property",
			properties: map[string]any{},
			expected:   false,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resource := generated.GenericResource{Properties: tc.properties}
			require.Equal(t, tc.expected, isResourceInEnvironment(resource, environmentID))
		})
	}
}

// Test_isResourceInEnvironmentOrApplications covers the combined membership check used by the
// single-pass listing behind rad env delete's cascade. A resource is in scope when it belongs to
// the environment or to any of the applications being deleted.
func Test_isResourceInEnvironmentOrApplications(t *testing.T) {
	environmentID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/environments/test-env"
	applicationID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/applications/test-app"
	otherApplicationID := "/planes/radius/local/resourceGroups/test-group/providers/Radius.Core/applications/other-app"

	testcases := []struct {
		name           string
		properties     map[string]any
		applicationIDs []string
		expected       bool
	}{
		{
			name:           "environment match only",
			properties:     map[string]any{"environment": environmentID},
			applicationIDs: []string{applicationID},
			expected:       true,
		},
		{
			name:           "application match only",
			properties:     map[string]any{"application": applicationID},
			applicationIDs: []string{applicationID},
			expected:       true,
		},
		{
			name:           "matches a later application in the list",
			properties:     map[string]any{"application": applicationID},
			applicationIDs: []string{otherApplicationID, applicationID},
			expected:       true,
		},
		{
			name:           "both directions match",
			properties:     map[string]any{"application": applicationID, "environment": environmentID},
			applicationIDs: []string{applicationID},
			expected:       true,
		},
		{
			name:           "case-insensitive application match",
			properties:     map[string]any{"application": strings.ToUpper(applicationID)},
			applicationIDs: []string{applicationID},
			expected:       true,
		},
		{
			name:           "environment match with no applications",
			properties:     map[string]any{"environment": environmentID},
			applicationIDs: []string{},
			expected:       true,
		},
		{
			name:           "application match ignored when the application is not being deleted",
			properties:     map[string]any{"application": otherApplicationID},
			applicationIDs: []string{applicationID},
			expected:       false,
		},
		{
			name:           "neither direction matches",
			properties:     map[string]any{"environment": environmentID + "-other"},
			applicationIDs: []string{applicationID},
			expected:       false,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resource := generated.GenericResource{Properties: tc.properties}
			require.Equal(t, tc.expected, isResourceInEnvironmentOrApplications(resource, environmentID, tc.applicationIDs))
		})
	}
}

func testCapture(ctx context.Context, capture **http.Response) context.Context {
	return context.WithValue(ctx, holder{}, &holder{capture})
}

func Test_ListResourcesInPlane(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, rootScope string) (*UCPApplicationsManagementClient, *MockgenericResourceClient, *MockresourceProviderClient, *[]string) {
		ctrl := gomock.NewController(t)
		genericClient := NewMockgenericResourceClient(ctrl)
		rpClient := NewMockresourceProviderClient(ctrl)
		listedTypes := &[]string{}

		client := &UCPApplicationsManagementClient{
			RootScope: rootScope,
			genericResourceClientFactory: func(scope string, resourceType string) (genericResourceClient, error) {
				require.Equal(t, "/planes/radius/local", scope)
				*listedTypes = append(*listedTypes, resourceType)
				return genericClient, nil
			},
			resourceProviderClientFactory: func() (resourceProviderClient, error) {
				return rpClient, nil
			},
			capture: testCapture,
		}

		return client, genericClient, rpClient, listedTypes
	}

	for _, rootScope := range []string{testScope, "/planes/radius/local"} {
		t.Run("lists every inventory type at plane scope from "+rootScope, func(t *testing.T) {
			t.Parallel()
			client, mockGeneric, mockRP, listedTypes := setup(t, rootScope)

			resource1 := createResource("resource1", "Applications.Test1/resourceType1")
			resource2 := createResource("resource2", "Applications.Test2/resourceType2")
			mockListProviders(mockRP, "local")
			mockProviderSummaries(mockRP, "local", inventoryResourceTypeCount)
			mockGeneric.EXPECT().
				NewListByRootScopePager(gomock.Any()).
				DoAndReturn(func(*generated.GenericResourcesClientListByRootScopeOptions) *runtime.Pager[generated.GenericResourcesClientListByRootScopeResponse] {
					return pager(createResourceList(resource1, resource2))
				}).Times(inventoryResourceTypeCount)

			resources, err := client.ListResourcesInPlane(t.Context())
			require.NoError(t, err)
			require.Len(t, resources, 2*inventoryResourceTypeCount)
			require.Len(t, *listedTypes, inventoryResourceTypeCount)
			require.NotContains(t, *listedTypes, "Radius.Core/environments")
		})
	}

	t.Run("returns list errors", func(t *testing.T) {
		t.Parallel()
		client, mockGeneric, mockRP, _ := setup(t, testScope)

		mockListProviders(mockRP, "local")
		mockProviderSummaries(mockRP, "local", 1)
		mockGeneric.EXPECT().
			NewListByRootScopePager(gomock.Any()).
			Return(runtime.NewPager(runtime.PagingHandler[generated.GenericResourcesClientListByRootScopeResponse]{
				More: func(generated.GenericResourcesClientListByRootScopeResponse) bool { return true },
				Fetcher: func(context.Context, *generated.GenericResourcesClientListByRootScopeResponse) (generated.GenericResourcesClientListByRootScopeResponse, error) {
					return generated.GenericResourcesClientListByRootScopeResponse{}, errors.New("list failed")
				},
			})).Times(1)

		_, err := client.ListResourcesInPlane(t.Context())
		require.ErrorContains(t, err, "list failed")
	})

	t.Run("rejects a configured scope that is not a scope", func(t *testing.T) {
		t.Parallel()
		// The mocks fail the test on any call, so this also checks that nothing is listed.
		client, _, _, _ := setup(t, testScope+"/providers/Applications.Test1/resourceType1/resource1")

		_, err := client.ListResourcesInPlane(t.Context())
		require.ErrorContains(t, err, "does not refer to a scope")
	})

	t.Run("returns resource type discovery errors", func(t *testing.T) {
		t.Parallel()
		client, _, mockRP, _ := setup(t, testScope)

		mockRP.EXPECT().
			NewListProviderSummariesPager("local", gomock.Any()).
			Return(runtime.NewPager(runtime.PagingHandler[ucp.ResourceProvidersClientListProviderSummariesResponse]{
				More: func(ucp.ResourceProvidersClientListProviderSummariesResponse) bool { return true },
				Fetcher: func(context.Context, *ucp.ResourceProvidersClientListProviderSummariesResponse) (ucp.ResourceProvidersClientListProviderSummariesResponse, error) {
					return ucp.ResourceProvidersClientListProviderSummariesResponse{}, errors.New("summaries failed")
				},
			}))

		_, err := client.ListResourcesInPlane(t.Context())
		require.ErrorContains(t, err, "summaries failed")
	})

	t.Run("returns API version lookup errors", func(t *testing.T) {
		t.Parallel()
		client, _, mockRP, _ := setup(t, testScope)

		mockListProviders(mockRP, "local")
		mockRP.EXPECT().
			GetProviderSummary(gomock.Any(), "local", gomock.Any(), gomock.Any()).
			Return(ucp.ResourceProvidersClientGetProviderSummaryResponse{}, errors.New("summary failed")).
			Times(1)

		_, err := client.ListResourcesInPlane(t.Context())
		require.ErrorContains(t, err, "failed to get API versions for resource type")
		require.ErrorContains(t, err, "summary failed")
	})

	t.Run("returns client creation errors", func(t *testing.T) {
		t.Parallel()
		client, _, mockRP, _ := setup(t, testScope)
		client.genericResourceClientFactory = func(scope string, resourceType string) (genericResourceClient, error) {
			return nil, errors.New("client failed")
		}

		mockListProviders(mockRP, "local")
		mockProviderSummaries(mockRP, "local", 1)

		_, err := client.ListResourcesInPlane(t.Context())
		require.ErrorContains(t, err, "client failed")
	})
}

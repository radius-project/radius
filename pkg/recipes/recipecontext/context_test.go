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

package recipecontext

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	coredm "github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/recipes"

	"github.com/stretchr/testify/require"
)

// The IDs the hash cases below are built from. Named so a call reads as the
// owner it describes rather than as four long strings.
const (
	testResourceID      = "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0"
	testEnvironmentID   = "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0"
	testApplicationID   = "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/testApplication"
	testResourceGroupID = "/subscriptions/testSub/resourceGroups/testGroup"
	testSubscriptionID  = "/subscriptions/testSub"
)

// expectedResourceNameHash computes the documented resourceNameHash rule: the
// first resourceNameHashLength hex characters of SHA-256 over the lowercased
// Azure scope, application, environment, and resource IDs, NUL-separated.
//
// This deliberately reimplements the rule rather than calling New or reusing
// hashutil. A helper that called the production seed would compare the
// implementation against itself, so every assertion would keep passing through
// any seed change and would assert nothing. Two independent expressions of the
// rule have to agree, which is what makes a seed change fail here.
//
// Pass the *effective* Azure scope, meaning the resource group ID when one is
// configured and the subscription ID otherwise. Choosing between those two is
// the production code's job and is asserted separately.
func expectedResourceNameHash(t *testing.T, azureScopeID, applicationID, environmentID, resourceID string) string {
	t.Helper()

	seed := strings.Join([]string{
		strings.ToLower(azureScopeID),
		strings.ToLower(applicationID),
		strings.ToLower(environmentID),
		strings.ToLower(resourceID),
	}, "\x00")

	sum := sha256.Sum256([]byte(seed))

	// 16 rather than resourceNameHashLength, for the same independence reason:
	// the truncation length is part of the rule, so reusing the production
	// constant would let a change to it pass unnoticed.
	return hex.EncodeToString(sum[:])[:16]
}

// expectedAWSResourceNameHash reimplements the AWS hash rule independently, like expectedResourceNameHash: the first
// 16 hex characters of SHA-256 over the lowercased account, region, application, environment, and resource IDs,
// NUL-separated.
func expectedAWSResourceNameHash(t *testing.T, account, region, applicationID, environmentID, resourceID string) string {
	t.Helper()

	seed := strings.Join([]string{
		strings.ToLower(account),
		strings.ToLower(region),
		strings.ToLower(applicationID),
		strings.ToLower(environmentID),
		strings.ToLower(resourceID),
	}, "\x00")
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])[:16]
}

func TestNewContext(t *testing.T) {
	testMetadata := &recipes.ResourceMetadata{
		ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
		EnvironmentID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0",
		ApplicationID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
		Properties: map[string]any{
			"throughput":               100,
			"isZoneRedundant":          false,
			"databaseAccountOfferType": "Standard",
		},
	}

	ctxTests := []struct {
		name      string
		metadata  *recipes.ResourceMetadata
		providers *recipes.Configuration
		out       *Context
	}{
		{
			name:     "all providers",
			metadata: testMetadata,
			providers: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "radius-test-app",
						EnvironmentNamespace: "radius-test-env",
					},
				},
				Providers: coredm.Providers{
					Azure: coredm.ProvidersAzure{
						Scope: "/subscriptions/testSub/resourceGroups/testGroup",
					},
					AWS: coredm.ProvidersAWS{
						Scope: "/planes/aws/aws/accounts/1234567890/regions/us-west-2",
					},
				},
			},
			out: &Context{
				Resource: Resource{
					ResourceInfo: ResourceInfo{
						Name: "mongo0",
						ID:   testMetadata.ResourceID,
					},
					Type:       "applications.datastores/mongodatabases",
					Properties: testMetadata.Properties,
				},
				Application: ResourceInfo{
					Name: "testApplication",
					ID:   testMetadata.ApplicationID,
				},
				Environment: ResourceInfo{
					Name: "env0",
					ID:   testMetadata.EnvironmentID,
				},
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "radius-test-app",
						EnvironmentNamespace: "radius-test-env",
					},
				},
				Azure: &ProviderAzure{
					ResourceGroup: AzureResourceGroup{
						Name: "testGroup",
						ID:   "/subscriptions/testSub/resourceGroups/testGroup",
					},
					Subscription: AzureSubscription{
						SubscriptionID: "testSub",
						ID:             "/subscriptions/testSub",
					},
					ResourceNameHash: expectedResourceNameHash(t, testResourceGroupID, testApplicationID, testEnvironmentID, testResourceID),
				},
				AWS: &ProviderAWS{
					Region:           "us-west-2",
					Account:          "1234567890",
					ResourceNameHash: expectedAWSResourceNameHash(t, "1234567890", "us-west-2", testMetadata.ApplicationID, testMetadata.EnvironmentID, testMetadata.ResourceID),
				},
			},
		},
		{
			name:     "without cloud providers",
			metadata: testMetadata,
			providers: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "radius-test-app",
						EnvironmentNamespace: "radius-test-env",
					},
				},
				Providers: coredm.Providers{},
			},
			out: &Context{
				Resource: Resource{
					ResourceInfo: ResourceInfo{
						Name: "mongo0",
						ID:   testMetadata.ResourceID,
					},
					Type:       "applications.datastores/mongodatabases",
					Properties: testMetadata.Properties,
				},
				Application: ResourceInfo{
					Name: "testApplication",
					ID:   testMetadata.ApplicationID,
				},
				Environment: ResourceInfo{
					Name: "env0",
					ID:   testMetadata.EnvironmentID,
				},
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "radius-test-app",
						EnvironmentNamespace: "radius-test-env",
					},
				},
			},
		},
		{
			name:     "only azure",
			metadata: testMetadata,
			providers: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "radius-test-app",
						EnvironmentNamespace: "radius-test-env",
					},
				},
				Providers: coredm.Providers{
					Azure: coredm.ProvidersAzure{
						Scope: "/subscriptions/testSub/resourceGroups/testGroup",
					},
				},
			},
			out: &Context{
				Resource: Resource{
					ResourceInfo: ResourceInfo{
						Name: "mongo0",
						ID:   testMetadata.ResourceID,
					},
					Type:       "applications.datastores/mongodatabases",
					Properties: testMetadata.Properties,
				},
				Application: ResourceInfo{
					Name: "testApplication",
					ID:   testMetadata.ApplicationID,
				},
				Environment: ResourceInfo{
					Name: "env0",
					ID:   testMetadata.EnvironmentID,
				},
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "radius-test-app",
						EnvironmentNamespace: "radius-test-env",
					},
				},
				Azure: &ProviderAzure{
					ResourceGroup: AzureResourceGroup{
						Name: "testGroup",
						ID:   "/subscriptions/testSub/resourceGroups/testGroup",
					},
					Subscription: AzureSubscription{
						SubscriptionID: "testSub",
						ID:             "/subscriptions/testSub",
					},
					ResourceNameHash: expectedResourceNameHash(t, testResourceGroupID, testApplicationID, testEnvironmentID, testResourceID),
				},
			},
		},
	}

	for _, tc := range ctxTests {
		t.Run(tc.name, func(t *testing.T) {
			recipeContext, err := New(tc.metadata, tc.providers)
			require.NoError(t, err)
			require.Equal(t, tc.out, recipeContext)
		})
	}
}

func TestNewContext_failures(t *testing.T) {
	testProviders := &recipes.Configuration{
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{
				Namespace:            "radius-test-app",
				EnvironmentNamespace: "radius-test-env",
			},
		},
	}
	tests := []struct {
		name      string
		metadata  *recipes.ResourceMetadata
		providers *recipes.Configuration
		err       string
	}{
		{
			name: "invalid resource id",
			metadata: &recipes.ResourceMetadata{
				ResourceID:    "invalid-env",
				EnvironmentID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0",
				ApplicationID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
			},
			providers: testProviders,
			err:       "failed to parse resourceID: \"invalid-env\" while building the recipe context parameter 'invalid-env' is not a valid resource id",
		},
		{
			name: "invalid env id",
			metadata: &recipes.ResourceMetadata{
				ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
				EnvironmentID: "invalid-env",
				ApplicationID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
			},
			providers: testProviders,
			err:       "failed to parse environmentID: \"invalid-env\" while building the recipe context parameter 'invalid-env' is not a valid resource id",
		},
		{
			name: "invalid app id",
			metadata: &recipes.ResourceMetadata{
				ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
				EnvironmentID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0",
				ApplicationID: "invalid-app",
			},
			providers: testProviders,
			err:       "failed to parse applicationID: \"invalid-app\" while building the recipe context parameter 'invalid-app' is not a valid resource id",
		},
		{
			name: "invalid azure scope",
			metadata: &recipes.ResourceMetadata{
				ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
				EnvironmentID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0",
				ApplicationID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
			},
			providers: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "radius-test-app",
						EnvironmentNamespace: "radius-test-env",
					},
				},
				Providers: coredm.Providers{
					Azure: coredm.ProvidersAzure{
						Scope: "invalid",
					},
					AWS: coredm.ProvidersAWS{
						Scope: "/planes/aws/aws/accounts/1234567890/regions/us-west-2",
					},
				},
			},
			err: "failed to parse Azure scope: \"invalid\" while building the recipe context parameter 'invalid' is not a valid resource id",
		},
		{
			name: "invalid aws scope",
			metadata: &recipes.ResourceMetadata{
				ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
				EnvironmentID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0",
				ApplicationID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
			},
			providers: &recipes.Configuration{
				Runtime: recipes.RuntimeConfiguration{
					Kubernetes: &recipes.KubernetesRuntime{
						Namespace:            "radius-test-app",
						EnvironmentNamespace: "radius-test-env",
					},
				},
				Providers: coredm.Providers{
					Azure: coredm.ProvidersAzure{
						Scope: "/planes/radius/local/resourceGroups/test-group",
					},
					AWS: coredm.ProvidersAWS{
						Scope: "invalid-aws",
					},
				},
			},
			err: "failed to parse AWS scope: \"invalid-aws\" while building the recipe context parameter 'invalid-aws' is not a valid resource id",
		},
		{
			name: "invalid cloud scope",
			metadata: &recipes.ResourceMetadata{
				ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
				EnvironmentID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0",
			},
			providers: &recipes.Configuration{
				Providers: coredm.Providers{
					Clouds: map[string]coredm.ProvidersCloud{
						"gcp": {Scope: "invalid-gcp"},
					},
				},
			},
			err: "failed to parse gcp scope: \"invalid-gcp\" while building the recipe context parameter 'invalid-gcp' is not a valid resource id",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.metadata, tc.providers)
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestNewContext_WithConnectedResources(t *testing.T) {
	testMetadata := &recipes.ResourceMetadata{
		ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
		ApplicationID: "/planes/radius/local/resourceGroups/testGroup/providers/applications.core/applications/testApplication",
		EnvironmentID: "/planes/radius/local/resourceGroups/testGroup/providers/applications.core/environments/testEnvironment",
		Name:          "recipe0",
		Properties: map[string]any{
			"property1": "value1",
		},
		ConnectedResourcesProperties: map[string]recipes.ConnectedResource{
			"database": {
				ID:   "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/sqldatabases/testdb",
				Name: "testdb",
				Type: "Applications.Datastores/sqlDatabases",
				Properties: map[string]any{
					"host":     "localhost",
					"port":     5432,
					"database": "testdb",
				},
			},
			"cache": {
				ID:   "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/redis/testcache",
				Name: "testcache",
				Type: "Applications.Datastores/redis",
				Properties: map[string]any{
					"host": "cache-host",
					"port": 6379,
				},
			},
		},
	}

	testConfig := &recipes.Configuration{
		Providers: coredm.Providers{
			Azure: coredm.ProvidersAzure{
				Scope: "/planes/radius/local/resourceGroups/testGroup",
			},
			AWS: coredm.ProvidersAWS{
				Scope: "/planes/aws/aws/accounts/1234567890/regions/us-west-2",
			},
		},
	}

	result, err := New(testMetadata, testConfig)
	require.NoError(t, err)
	require.NotNil(t, result)

	// Verify basic resource properties
	require.Equal(t, "mongo0", result.Resource.Name)
	require.Equal(t, testMetadata.ResourceID, result.Resource.ID)
	require.Equal(t, "applications.datastores/mongodatabases", result.Resource.Type)

	// Verify connected resources metadata is available (connections are set by recipe engines)
	require.NotNil(t, testMetadata.ConnectedResourcesProperties)
	require.Len(t, testMetadata.ConnectedResourcesProperties, 2)

	// Verify the metadata contains the expected connected resources
	dbConn, exists := testMetadata.ConnectedResourcesProperties["database"]
	require.True(t, exists)
	require.Equal(t, "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/sqldatabases/testdb", dbConn.ID)
	require.Equal(t, "testdb", dbConn.Name)
	require.Equal(t, "Applications.Datastores/sqlDatabases", dbConn.Type)
	require.Equal(t, map[string]any{
		"host":     "localhost",
		"port":     5432,
		"database": "testdb",
	}, dbConn.Properties)

	cacheConn, exists := testMetadata.ConnectedResourcesProperties["cache"]
	require.True(t, exists)
	require.Equal(t, "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/redis/testcache", cacheConn.ID)
	require.Equal(t, "testcache", cacheConn.Name)
	require.Equal(t, "Applications.Datastores/redis", cacheConn.Type)
	require.Equal(t, map[string]any{
		"host": "cache-host",
		"port": 6379,
	}, cacheConn.Properties)
}

func TestNewContext_AzureProviderWithResourceGroup(t *testing.T) {
	// This test verifies the fix for the issue where Azure provider config
	// with separate subscriptionId and resourceGroupName fields should construct
	// the full Azure resource ID path correctly
	testMetadata := &recipes.ResourceMetadata{
		ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
		EnvironmentID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0",
		ApplicationID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
		Properties: map[string]any{
			"throughput": 100,
		},
	}

	testConfig := &recipes.Configuration{
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{
				Namespace:            "radius-test-app",
				EnvironmentNamespace: "radius-test-env",
			},
		},
		Providers: coredm.Providers{
			Azure: coredm.ProvidersAzure{
				Scope: "/subscriptions/85716382-aaaa-aaaa-aaaa-2126e459a123/resourceGroups/my-resource-group",
			},
		},
	}

	recipeContext, err := New(testMetadata, testConfig)
	require.NoError(t, err)
	require.NotNil(t, recipeContext)
	require.NotNil(t, recipeContext.Azure)

	// Verify the Azure provider fields are correctly parsed
	require.Equal(t, "85716382-aaaa-aaaa-aaaa-2126e459a123", recipeContext.Azure.Subscription.SubscriptionID)
	require.Equal(t, "/subscriptions/85716382-aaaa-aaaa-aaaa-2126e459a123", recipeContext.Azure.Subscription.ID)
	require.Equal(t, "my-resource-group", recipeContext.Azure.ResourceGroup.Name)
	require.Equal(t, "/subscriptions/85716382-aaaa-aaaa-aaaa-2126e459a123/resourceGroups/my-resource-group", recipeContext.Azure.ResourceGroup.ID)
}

func TestNewContext_AzureProviderSubscriptionOnly(t *testing.T) {
	// Test that Azure provider with only subscription ID also works correctly
	testMetadata := &recipes.ResourceMetadata{
		ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
		EnvironmentID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0",
		ApplicationID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/testApplication",
	}

	testConfig := &recipes.Configuration{
		Runtime: recipes.RuntimeConfiguration{
			Kubernetes: &recipes.KubernetesRuntime{
				Namespace:            "radius-test-app",
				EnvironmentNamespace: "radius-test-env",
			},
		},
		Providers: coredm.Providers{
			Azure: coredm.ProvidersAzure{
				Scope: "/subscriptions/test-subscription-id",
			},
		},
	}

	recipeContext, err := New(testMetadata, testConfig)
	require.NoError(t, err)
	require.NotNil(t, recipeContext)
	require.NotNil(t, recipeContext.Azure)

	// Verify the Azure provider fields are correctly parsed (no resource group)
	require.Equal(t, "test-subscription-id", recipeContext.Azure.Subscription.SubscriptionID)
	require.Equal(t, "/subscriptions/test-subscription-id", recipeContext.Azure.Subscription.ID)
	require.Equal(t, "", recipeContext.Azure.ResourceGroup.Name)
	require.Equal(t, "/subscriptions/test-subscription-id/resourceGroups/", recipeContext.Azure.ResourceGroup.ID)

	// The effective scope is the subscription, because no resource group is configured.
	require.Equal(
		t,
		expectedResourceNameHash(t, "/subscriptions/test-subscription-id", testMetadata.ApplicationID, testMetadata.EnvironmentID, testMetadata.ResourceID),
		recipeContext.Azure.ResourceNameHash,
	)
}

func TestNewContext_ResourceNameHash(t *testing.T) {
	baseMetadata := &recipes.ResourceMetadata{
		ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo0",
		EnvironmentID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/env0",
	}
	azureConfig := func(scope string) *recipes.Configuration {
		return &recipes.Configuration{
			Providers: coredm.Providers{
				Azure: coredm.ProvidersAzure{Scope: scope},
			},
		}
	}

	t.Run("computes a stable 16-character hash", func(t *testing.T) {
		ctx, err := New(baseMetadata, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
		require.NoError(t, err)
		require.NotNil(t, ctx.Azure)
		require.Len(t, ctx.Azure.ResourceNameHash, resourceNameHashLength)
		// baseMetadata sets no application, so the application segment is empty.
		require.Equal(
			t,
			expectedResourceNameHash(t, testResourceGroupID, baseMetadata.ApplicationID, baseMetadata.EnvironmentID, baseMetadata.ResourceID),
			ctx.Azure.ResourceNameHash,
		)
	})

	t.Run("is case insensitive", func(t *testing.T) {
		lower, err := New(baseMetadata, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
		require.NoError(t, err)

		upper, err := New(&recipes.ResourceMetadata{
			ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/MONGO0",
			EnvironmentID: baseMetadata.EnvironmentID,
		}, azureConfig("/subscriptions/testSub/resourceGroups/TESTGROUP"))
		require.NoError(t, err)

		require.Equal(t, lower.Azure.ResourceNameHash, upper.Azure.ResourceNameHash)
	})

	t.Run("changes with the resource ID", func(t *testing.T) {
		base, err := New(baseMetadata, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
		require.NoError(t, err)

		other, err := New(&recipes.ResourceMetadata{
			ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo1",
			EnvironmentID: baseMetadata.EnvironmentID,
		}, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
		require.NoError(t, err)

		require.NotEqual(t, base.Azure.ResourceNameHash, other.Azure.ResourceNameHash)
	})

	t.Run("changes with the Azure scope", func(t *testing.T) {
		base, err := New(baseMetadata, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
		require.NoError(t, err)

		other, err := New(baseMetadata, azureConfig("/subscriptions/testSub/resourceGroups/otherGroup"))
		require.NoError(t, err)

		require.NotEqual(t, base.Azure.ResourceNameHash, other.Azure.ResourceNameHash)
	})

	t.Run("changes with the Azure subscription", func(t *testing.T) {
		base, err := New(baseMetadata, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
		require.NoError(t, err)

		other, err := New(baseMetadata, azureConfig("/subscriptions/otherSub/resourceGroups/testGroup"))
		require.NoError(t, err)

		require.NotEqual(t, base.Azure.ResourceNameHash, other.Azure.ResourceNameHash)
	})

	t.Run("uses the subscription scope when the resource group is absent", func(t *testing.T) {
		ctx, err := New(baseMetadata, azureConfig("/subscriptions/testSub"))
		require.NoError(t, err)
		require.NotNil(t, ctx.Azure)
		require.Equal(
			t,
			expectedResourceNameHash(t, testSubscriptionID, baseMetadata.ApplicationID, baseMetadata.EnvironmentID, baseMetadata.ResourceID),
			ctx.Azure.ResourceNameHash,
		)
	})

	// The resource ID is scoped to a UCP resource group and names the resource,
	// not its owner, so without these two inputs every application that reuses a
	// common resource name in one Azure scope resolves to the same cloud resource.
	t.Run("changes with the application", func(t *testing.T) {
		withApplication := func(applicationID string) string {
			ctx, err := New(&recipes.ResourceMetadata{
				ResourceID:    baseMetadata.ResourceID,
				EnvironmentID: baseMetadata.EnvironmentID,
				ApplicationID: applicationID,
			}, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
			require.NoError(t, err)
			return ctx.Azure.ResourceNameHash
		}

		const appPrefix = "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/"
		require.NotEqual(t, withApplication(appPrefix+"app0"), withApplication(appPrefix+"app1"))
		// An application-less resource keeps a hash of its own rather than
		// colliding with any named application.
		require.NotEqual(t, withApplication(""), withApplication(appPrefix+"app0"))
	})

	t.Run("changes with the environment", func(t *testing.T) {
		withEnvironment := func(environmentID string) string {
			ctx, err := New(&recipes.ResourceMetadata{
				ResourceID:    baseMetadata.ResourceID,
				EnvironmentID: environmentID,
				ApplicationID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/app0",
			}, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
			require.NoError(t, err)
			return ctx.Azure.ResourceNameHash
		}

		const envPrefix = "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/"
		require.NotEqual(t, withEnvironment(envPrefix+"dev"), withEnvironment(envPrefix+"prod"))
	})

	// The same resource, application, and environment must keep its name across
	// redeployments; otherwise every deploy would provision a replacement beside
	// the resource it already owns.
	t.Run("is stable for the same owner", func(t *testing.T) {
		metadata := &recipes.ResourceMetadata{
			ResourceID:    baseMetadata.ResourceID,
			EnvironmentID: baseMetadata.EnvironmentID,
			ApplicationID: "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/app0",
		}
		first, err := New(metadata, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
		require.NoError(t, err)
		second, err := New(metadata, azureConfig("/subscriptions/testSub/resourceGroups/testGroup"))
		require.NoError(t, err)

		require.Equal(t, first.Azure.ResourceNameHash, second.Azure.ResourceNameHash)
	})
}

func TestNewContext_Clouds(t *testing.T) {
	metadata := recipes.ResourceMetadata{
		ResourceID:    "/planes/radius/local/resourceGroups/testGroup/providers/Radius.Data/mySqlDatabases/db",
		EnvironmentID: "/planes/radius/local/resourceGroups/testGroup/providers/Radius.Core/environments/env",
	}
	config := &recipes.Configuration{
		Providers: coredm.Providers{
			Clouds: map[string]coredm.ProvidersCloud{
				"gcp":  {Scope: "/planes/gcp/gcp/projects/my-project/locations/us-central1"},
				"demo": {Scope: "/planes/demo/demo/registries/r1"},
			},
		},
	}

	ctx, err := New(&metadata, config)
	require.NoError(t, err)
	require.Nil(t, ctx.AWS)

	b, err := json.Marshal(ctx.Clouds)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"gcp": {"scope": "/planes/gcp/gcp/projects/my-project/locations/us-central1", "project": "my-project", "location": "us-central1"},
		"demo": {"scope": "/planes/demo/demo/registries/r1", "registry": "r1"}
	}`, string(b))
}

func TestNewContext_AWSResourceNameHash(t *testing.T) {
	const (
		awsScope  = "/planes/aws/aws/accounts/123456789012/regions/us-west-2"
		appPrefix = "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/"
		envPrefix = "/planes/radius/local/resourceGroups/test-group/providers/Applications.Core/environments/"
	)
	baseMetadata := recipes.ResourceMetadata{
		ResourceID:    testResourceID,
		EnvironmentID: testEnvironmentID,
		ApplicationID: testApplicationID,
	}
	awsConfig := func(scope string) *recipes.Configuration {
		return &recipes.Configuration{Providers: coredm.Providers{AWS: coredm.ProvidersAWS{Scope: scope}}}
	}
	hash := func(t *testing.T, metadata recipes.ResourceMetadata, scope string) string {
		t.Helper()
		ctx, err := New(&metadata, awsConfig(scope))
		require.NoError(t, err)
		require.NotNil(t, ctx.AWS)
		return ctx.AWS.ResourceNameHash
	}

	t.Run("matches the documented rule", func(t *testing.T) {
		require.Equal(
			t,
			expectedAWSResourceNameHash(t, "123456789012", "us-west-2", testApplicationID, testEnvironmentID, testResourceID),
			hash(t, baseMetadata, awsScope),
		)
	})

	t.Run("is stable for the same owner", func(t *testing.T) {
		require.Equal(t, hash(t, baseMetadata, awsScope), hash(t, baseMetadata, awsScope))
	})

	t.Run("is case insensitive", func(t *testing.T) {
		upper := baseMetadata
		upper.ResourceID = "/planes/radius/local/resourceGroups/TESTGROUP/providers/Applications.Datastores/mongoDatabases/MONGO0"
		upper.EnvironmentID = envPrefix + "ENV0"
		upper.ApplicationID = appPrefix + "TESTAPPLICATION"
		require.Equal(t, hash(t, baseMetadata, awsScope), hash(t, upper, "/planes/aws/aws/accounts/123456789012/regions/US-WEST-2"))
	})

	t.Run("changes when any input changes", func(t *testing.T) {
		base := hash(t, baseMetadata, awsScope)

		otherResource := baseMetadata
		otherResource.ResourceID = "/planes/radius/local/resourceGroups/testGroup/providers/applications.datastores/mongodatabases/mongo1"
		otherApp := baseMetadata
		otherApp.ApplicationID = appPrefix + "app1"
		noApp := baseMetadata
		noApp.ApplicationID = ""
		otherEnv := baseMetadata
		otherEnv.EnvironmentID = envPrefix + "env1"

		others := map[string]string{
			"account":        hash(t, baseMetadata, "/planes/aws/aws/accounts/210987654321/regions/us-west-2"),
			"region":         hash(t, baseMetadata, "/planes/aws/aws/accounts/123456789012/regions/us-east-1"),
			"resource":       hash(t, otherResource, awsScope),
			"application":    hash(t, otherApp, awsScope),
			"no application": hash(t, noApp, awsScope),
			"environment":    hash(t, otherEnv, awsScope),
		}
		for input, other := range others {
			require.NotEqual(t, base, other, "hash did not change with the %s", input)
		}
	})

	t.Run("is empty when the scope has no account", func(t *testing.T) {
		require.Empty(t, hash(t, baseMetadata, "/planes/aws/aws/regions/us-west-2"))
	})

	t.Run("is serialized as aws.resourceNameHash", func(t *testing.T) {
		ctx, err := New(&baseMetadata, awsConfig(awsScope))
		require.NoError(t, err)

		b, err := json.Marshal(ctx)
		require.NoError(t, err)
		var out struct {
			AWS map[string]string `json:"aws"`
		}
		require.NoError(t, json.Unmarshal(b, &out))
		require.Equal(t, ctx.AWS.ResourceNameHash, out.AWS["resourceNameHash"])
	})
}

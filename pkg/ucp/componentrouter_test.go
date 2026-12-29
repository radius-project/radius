/*
Copyright 2026 The Radius Authors.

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

package ucp

import (
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

// chartComponentOwners matches the table deploy/Chart/templates/ucp/configmaps.yaml
// renders for the radius-system namespace when authorization is not off.
const chartComponentOwners = `
authorization:
  mode: dryRun
  namespace: radius-system
routing:
  defaultDownstreamEndpoint: "http://dynamic-rp.radius-system:8082"
  componentOwners:
    - component: "applications-rp.radius-system.svc"
      namespaces:
        - Applications.Core
        - Radius.Core
        - Applications.Dapr
        - Applications.Datastores
        - Applications.Messaging
    - component: "bicep-de.radius-system.svc"
      namespaces:
        - Microsoft.Resources
    - component: "dynamic-rp.radius-system.svc"
      namespaces:
        - Radius.AI
        - Radius.Compute
        - Radius.Dapr
        - Radius.Data
        - Radius.Messaging
        - Radius.Security
        - Radius.Storage
`

func Test_LoadConfig_ComponentOwners(t *testing.T) {
	t.Parallel()

	config, err := LoadConfig([]byte(chartComponentOwners))
	require.NoError(t, err)
	require.Equal(t, []execution.ComponentOwnership{
		{
			Component: "applications-rp.radius-system.svc",
			Namespaces: []string{
				"Applications.Core", "Radius.Core", "Applications.Dapr", "Applications.Datastores", "Applications.Messaging",
			},
		},
		{Component: "bicep-de.radius-system.svc", Namespaces: []string{"Microsoft.Resources"}},
		{
			Component: "dynamic-rp.radius-system.svc",
			Namespaces: []string{
				"Radius.AI", "Radius.Compute", "Radius.Dapr", "Radius.Data", "Radius.Messaging", "Radius.Security", "Radius.Storage",
			},
		},
	}, config.Routing.ComponentOwners)

	config, err = LoadConfig([]byte("routing:\n  defaultDownstreamEndpoint: http://dynamic-rp:8082\n"))
	require.NoError(t, err)
	require.Empty(t, config.Routing.ComponentOwners)

	// A route URL is not ownership, so an entry cannot carry one.
	_, err = LoadConfig([]byte("routing:\n  componentOwners:\n    - component: applications-rp.radius-system.svc\n      url: http://applications-rp:5443\n"))
	require.Error(t, err)
}

func Test_NewComponentRouter_ChartDefaults(t *testing.T) {
	t.Parallel()

	config, err := LoadConfig([]byte(chartComponentOwners))
	require.NoError(t, err)
	router, err := NewComponentRouter(config)
	require.NoError(t, err)

	tests := map[string]string{
		"Applications.Core/containers":          "applications-rp.radius-system.svc",
		"radius.core/environments":              "applications-rp.radius-system.svc",
		"Applications.Dapr/stateStores":         "applications-rp.radius-system.svc",
		"Applications.Datastores/redisCaches":   "applications-rp.radius-system.svc",
		"Applications.Messaging/rabbitMQQueues": "applications-rp.radius-system.svc",
		"Microsoft.Resources/deployments":       "bicep-de.radius-system.svc",
		// Release dynamic types served by the default downstream endpoint belong to dynamic-rp.
		"Radius.Compute/containers":       "dynamic-rp.radius-system.svc",
		"Radius.Data/redisCaches":         "dynamic-rp.radius-system.svc",
		"Radius.Security/secrets":         "dynamic-rp.radius-system.svc",
		"System.Resources/resourceGroups": "",
		// A registered type that no entry covers stays unowned: registration is not ownership.
		"Contoso.Example/widgets": "",
	}
	for resourceType, want := range tests {
		owner, err := router.ComponentFor(t.Context(), resourceType)
		require.NoError(t, err, resourceType)
		require.Equal(t, want, owner, resourceType)
	}
}

func Test_NewComponentRouter_RejectsUnverifiableOwners(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		config string
	}{
		{
			name:   "no Radius namespace",
			config: "routing:\n  componentOwners:\n    - component: applications-rp.radius-system.svc\n      namespaces: [Applications.Core]\n",
		},
		{
			name: "owner in another namespace",
			config: "authorization:\n  namespace: radius-system\n" +
				"routing:\n  componentOwners:\n    - component: applications-rp.other.svc\n      namespaces: [Applications.Core]\n",
		},
		{
			name: "owner that is not a Radius component",
			config: "authorization:\n  namespace: radius-system\n" +
				"routing:\n  componentOwners:\n    - component: my-rp.radius-system.svc\n      namespaces: [Applications.Core]\n",
		},
		{
			name: "UCP as owner",
			config: "authorization:\n  namespace: radius-system\n" +
				"routing:\n  componentOwners:\n    - component: ucp.radius-system.svc\n      namespaces: [Applications.Core]\n",
		},
		{
			name: "ambiguous duplicate",
			config: "authorization:\n  namespace: radius-system\n" +
				"routing:\n  componentOwners:\n" +
				"    - component: applications-rp.radius-system.svc\n      namespaces: [Applications.Core]\n" +
				"    - component: dynamic-rp.radius-system.svc\n      namespaces: [applications.core]\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			config, err := LoadConfig([]byte(tt.config))
			require.NoError(t, err)
			router, err := NewComponentRouter(config)
			require.Error(t, err)
			require.Nil(t, router)
		})
	}

	router, err := NewComponentRouter(nil)
	require.Error(t, err)
	require.Nil(t, router)
}

func Test_NewComponentRouter_AcceptsExactlyVerifiedComponents(t *testing.T) {
	t.Parallel()

	ucpIdentity, verifiable := verifiableComponents("radius-test")
	require.Equal(t, "ucp.radius-test.svc", ucpIdentity)
	require.Len(t, verifiable, len(authz.Components))

	for _, component := range authz.Components {
		identity := component + ".radius-test.svc"
		require.Contains(t, verifiable, identity)

		config := &Config{}
		config.Authorization.Namespace = "radius-test"
		config.Routing.ComponentOwners = []execution.ComponentOwnership{
			{Component: identity, Namespaces: []string{"Contoso.Example"}},
		}
		router, err := NewComponentRouter(config)
		if component == "ucp" {
			require.Error(t, err, identity)
			require.Nil(t, router)
			continue
		}
		require.NoError(t, err, identity)
		owner, err := router.ComponentFor(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Equal(t, identity, owner)
	}
}

func Test_NewComponentCatalog(t *testing.T) {
	t.Parallel()

	config, err := LoadConfig([]byte(chartComponentOwners + `    - component: "dynamic-rp.radius-system.svc"
      resourceTypes:
        - Contoso.Example/widgets
      namespaces:
        - Contoso.Unlisted
`))
	require.NoError(t, err)
	catalog, err := NewComponentCatalog(config)
	require.NoError(t, err)
	for permission, valid := range map[string]bool{
		"Radius.Compute/containers/write": true, "Applications.Core/containers/delete": true,
		"Contoso.Example/widgets/write": true, "contoso.example/widgets/delete": true,
		// A namespace grants ownership but defines no type vocabulary, and nothing is a wildcard.
		"Contoso.Unlisted/widgets/write": false, "Contoso.Example/*/write": false, "Contoso.Example/gadgets/write": false,
	} {
		require.Equal(t, valid, catalog.ValidatePermissions([]string{permission}) == nil, permission)
	}

	// The catalog is built only from an ownership table that passes router validation.
	config.Routing.ComponentOwners = append(config.Routing.ComponentOwners, execution.ComponentOwnership{
		Component: "my-rp.radius-system.svc", ResourceTypes: []string{"Contoso.Rogue/widgets"},
	})
	for _, invalid := range []*Config{config, nil} {
		catalog, err = NewComponentCatalog(invalid)
		require.Error(t, err)
		require.Nil(t, catalog)
	}
}

func Test_ExecutionCatalog(t *testing.T) {
	t.Parallel()

	config, err := LoadConfig([]byte(chartComponentOwners + `    - component: "dynamic-rp.radius-system.svc"
      resourceTypes:
        - Contoso.Example/widgets
`))
	require.NoError(t, err)
	// The runtime and controller host approve a listed custom type, as the data-access service does.
	catalog, router, err := executionRouting(config, nil)
	require.NoError(t, err)
	require.NotNil(t, router)
	require.NoError(t, catalog.ValidatePermissions([]string{"Contoso.Example/widgets/write", "Contoso.Example/widgets/delete"}))

	// An invalid ownership table does not stop UCP: the release catalog still applies and the
	// listed type stays unapproved.
	config.Routing.ComponentOwners = append(config.Routing.ComponentOwners, execution.ComponentOwnership{
		Component: "my-rp.radius-system.svc", ResourceTypes: []string{"Contoso.Rogue/widgets"},
	})
	for _, invalid := range []*Config{config, nil} {
		catalog, router, err = executionRouting(invalid, nil)
		require.NoError(t, err)
		require.Nil(t, router)
		require.NoError(t, catalog.ValidatePermissions([]string{"Radius.Compute/containers/write"}))
		require.Error(t, catalog.ValidatePermissions([]string{"Contoso.Example/widgets/write"}))
	}
}

func Test_NewComponentRouting_RegisteredTypeOwner(t *testing.T) {
	t.Parallel()

	t.Run("a type registered after startup is owned and has permissions", func(t *testing.T) {
		t.Parallel()
		config, err := LoadConfig([]byte(chartComponentOwners + "  registeredTypeOwner: \"dynamic-rp.radius-system.svc\"\n"))
		require.NoError(t, err)
		db := inmemory.NewClient()
		router, catalog, err := NewComponentRouting(config, db)
		require.NoError(t, err)

		owner, err := router.ComponentFor(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Empty(t, owner)
		require.Error(t, catalog.ValidatePermissions([]string{"Contoso.Example/widgets/write"}))
		require.Error(t, catalog.ValidatePermissions([]string{"Radius.Compute/widgets/write"}))

		require.NoError(t, db.Save(t.Context(), &database.Object{
			Metadata: database.Metadata{ID: "/planes/radius/local"},
			Data:     &datamodel.RadiusPlane{BaseResource: v1.BaseResource{TrackedResource: v1.TrackedResource{ID: "/planes/radius/local"}}},
		}))
		// Radius.Compute is a namespace the chart gives the registered type owner.
		for _, namespace := range []string{"Contoso.Example", "Radius.Compute"} {
			provider := "/planes/radius/local/providers/System.Resources/resourceProviders/" + namespace
			for id, data := range map[string]any{
				provider + "/resourceTypes/widgets": &datamodel.ResourceType{BaseResource: v1.BaseResource{TrackedResource: v1.TrackedResource{ID: provider + "/resourceTypes/widgets"}}},
				provider + "/locations/global": &datamodel.Location{Properties: datamodel.LocationProperties{
					ResourceTypes: map[string]datamodel.LocationResourceTypeConfiguration{"widgets": {}},
				}},
			} {
				require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: id}, Data: data}))
			}
		}

		for _, typ := range []string{"Contoso.Example/widgets", "Radius.Compute/widgets"} {
			owner, err = router.ComponentFor(t.Context(), typ)
			require.NoError(t, err)
			require.Equal(t, "dynamic-rp.radius-system.svc", owner, typ)
			require.NoError(t, catalog.ValidatePermissions([]string{typ + "/write"}), typ)
		}
	})

	t.Run("the owner must be a verified component other than UCP", func(t *testing.T) {
		t.Parallel()
		for _, owner := range []string{"ucp.radius-system.svc", "dynamic-rp.other.svc", "my-rp.radius-system.svc", "dynamic-rp"} {
			config, err := LoadConfig([]byte(chartComponentOwners + "  registeredTypeOwner: \"" + owner + "\"\n"))
			if err != nil {
				continue
			}
			_, _, err = NewComponentRouting(config, inmemory.NewClient())
			require.Error(t, err, owner)
		}
	})
}

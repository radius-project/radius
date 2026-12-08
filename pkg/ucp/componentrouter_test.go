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

	"github.com/radius-project/radius/pkg/authz"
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
		// Types served by the default downstream endpoint are not owned until configured.
		"Radius.Compute/containers":       "",
		"System.Resources/resourceGroups": "",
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

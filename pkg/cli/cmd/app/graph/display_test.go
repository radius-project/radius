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

package graph

import (
	"testing"

	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/to"
	"github.com/stretchr/testify/require"
)

func TestDisplayProvisioningOwnerAndCurrentListener(t *testing.T) {
	t.Parallel()
	const root = "/planes/radius/local/resourceGroups/demo/providers/"
	route := &corerpv20250801.ApplicationGraphResource{
		ID: new(root + "Radius.Compute/routes/events"), Name: new("events"), Type: new("Radius.Compute/routes"),
		ProvisioningState: new("Succeeded"),
		Properties:        map[string]any{"listener": map[string]any{"hostname": "private.example", "port": float64(9000), "protocol": "TCP"}},
		Recipe:            &corerpv20250801.RecipeStatus{TemplateKind: new("bicep"), TemplatePath: new("registry.example/containers:v1")},
		Connections: []*corerpv20250801.ApplicationGraphConnection{{
			ID: new(root + "Radius.Compute/containers/server"), Direction: new(corerpv20250801.DirectionOutbound), Kind: new(corerpv20250801.ConnectionKindDelegation),
		}},
	}
	render := func() string { return display([]*corerpv20250801.ApplicationGraphResource{route}, "demo") }
	require.Contains(t, render(), "events is provisioned by server (Radius.Compute/containers)")
	require.Contains(t, render(), "Listener: TCP private.example:9000")
	require.Contains(t, render(), "Recipe: bicep registry.example/containers:v1")
	route.ProvisioningState, route.FailureReason = new("Failed"), new("TargetRecipeFailed")
	require.Contains(t, render(), "Provisioning failed: TargetRecipeFailed")
	require.NotContains(t, render(), "Listener:")
}

func Test_display(t *testing.T) {
	t.Run("empty graph", func(t *testing.T) {
		graph := []*corerpv20250801.ApplicationGraphResource{}
		expected := `Displaying application: cool-app

(empty)

`
		actual := display(graph, "cool-app")
		require.Equal(t, expected, actual)
	})

	t.Run("complex application", func(t *testing.T) {
		backendID := "/planes/radius/local/resourcegroups/default/providers/Applications.Core/containers/backend"
		backendType := "Applications.Core/containers"
		backendName := "backend"

		sqlAppCntrID := "/planes/radius/local/resourcegroups/default/providers/Applications.Core/containers/sql-app-ctnr"
		sqlAppCntrName := "sql-app-ctnr"
		sqlAppCntrType := "Applications.Core/containers"

		sqlCntrID := "/planes/radius/local/resourcegroups/default/providers/Applications.Core/containers/sql-ctnr"
		sqlCntrName := "sql-ctnr"
		sqlCntrType := "Applications.Core/containers"

		sqlDbID := "/planes/radius/local/resourcegroups/default/providers/Applications.Datastores/sqlDatabases/sql-db"
		sqlDbName := "sql-db"
		sqlDbType := "Applications.Datastores/sqlDatabases"

		azureRedisID := "/planes/azure/local/resourcegroups/default/providers/Applications.Datastores/Microsoft.Cache/Azure"
		azureRedisName := "redis"
		azureRedisType := "Applications.Datastores/redis"
		azureRedisPortalURL := "https://portal.azure.com/#@test-tenant/resource" + azureRedisID

		awsDatabaseID := "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/AWS.RDS/DBInstance/sql-db-instance"
		awsDatabaseName := "sql-db-instance"
		awsDatabaseType := "AWS.RDS/DBInstance"
		awsDatabasePortalURL := "https://us-west-2.console.aws.amazon.com/rds/home?region=us-west-2#databases:"

		provisioningStateSuccess := "Succeeded"
		dirInbound := corerpv20250801.DirectionInbound
		dirOutbound := corerpv20250801.DirectionOutbound

		graph := []*corerpv20250801.ApplicationGraphResource{
			{
				ID:                &backendID,
				Name:              &backendName,
				Type:              &backendType,
				ProvisioningState: &provisioningStateSuccess,
				OutputResources:   []*corerpv20250801.ApplicationGraphOutputResource{},
				Connections: []*corerpv20250801.ApplicationGraphConnection{
					{
						Direction: &dirInbound,
						ID:        &sqlCntrID,
					},
				},
			},
			{
				ID:                &sqlCntrID,
				Name:              &sqlCntrName,
				Type:              &sqlCntrType,
				ProvisioningState: &provisioningStateSuccess,
				OutputResources:   []*corerpv20250801.ApplicationGraphOutputResource{},
				Connections: []*corerpv20250801.ApplicationGraphConnection{
					{
						ID:        &backendID,
						Direction: &dirOutbound,
					},
				},
			},
			{
				ID:                &sqlDbID,
				Name:              &sqlDbName,
				Type:              &sqlDbType,
				ProvisioningState: &provisioningStateSuccess,
				OutputResources: []*corerpv20250801.ApplicationGraphOutputResource{
					{
						ID:        &awsDatabaseID,
						Name:      &awsDatabaseName,
						Type:      &awsDatabaseType,
						PortalURL: &awsDatabasePortalURL,
					},
				},
			},
			{
				ID:                &sqlAppCntrID,
				Name:              &sqlAppCntrName,
				Type:              &sqlAppCntrType,
				ProvisioningState: &provisioningStateSuccess,
				OutputResources:   []*corerpv20250801.ApplicationGraphOutputResource{},
				Connections: []*corerpv20250801.ApplicationGraphConnection{
					{
						Direction: &dirInbound,
						ID:        &sqlDbID,
					},
				},
			},
			{
				ID:                &azureRedisID,
				Name:              &azureRedisName,
				Type:              &azureRedisType,
				ProvisioningState: &provisioningStateSuccess,
				OutputResources: []*corerpv20250801.ApplicationGraphOutputResource{
					{
						ID:        &azureRedisID,
						Name:      &azureRedisName,
						Type:      &azureRedisType,
						PortalURL: &azureRedisPortalURL,
					},
				},
				Connections: []*corerpv20250801.ApplicationGraphConnection{
					{
						Direction: &dirInbound,
						ID:        &sqlDbID,
					},
				},
			},
		}

		expected := `Displaying application: test-app

Name: backend (Applications.Core/containers)
Connections:
  sql-ctnr (Applications.Core/containers) -> backend
Resources: (none)

Name: sql-app-ctnr (Applications.Core/containers)
Connections:
  sql-db (Applications.Datastores/sqlDatabases) -> sql-app-ctnr
Resources: (none)

Name: sql-ctnr (Applications.Core/containers)
Connections:
  sql-ctnr -> backend (Applications.Core/containers)
Resources: (none)

Name: redis (Applications.Datastores/redis)
Connections:
  sql-db (Applications.Datastores/sqlDatabases) -> redis
Resources:
  ` + "\x1b]8;;" + `https://portal.azure.com/#@test-tenant/resource/planes/azure/local/resourcegroups/default/providers/Applications.Datastores/Microsoft.Cache/Azure` + "\aredis\x1b]8;;\a" + ` (Applications.Datastores/redis)

Name: sql-db (Applications.Datastores/sqlDatabases)
Connections: (none)
Resources:
  ` + "\x1b]8;;" + `https://us-west-2.console.aws.amazon.com/rds/home?region=us-west-2#databases:` + "\asql-db-instance\x1b]8;;\a" + ` (AWS.RDS/DBInstance)

`

		actual := display(graph, "test-app")
		require.Equal(t, expected, actual)
	})

}

func Test_MakeResourceHyperlink(t *testing.T) {
	tests := []struct {
		name         string
		portalURL    *string
		resourceName string
		want         string
	}{
		{
			name:         "nil portal URL returns empty string",
			portalURL:    nil,
			resourceName: "myresource",
			want:         "",
		},
		{
			name:         "empty portal URL returns empty string",
			portalURL:    to.Ptr(""),
			resourceName: "myresource",
			want:         "",
		},
		{
			name:         "populated portal URL is wrapped in terminal hyperlink escape sequence",
			portalURL:    to.Ptr("https://portal.azure.com/#@tenant/resource/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/mystorage"),
			resourceName: "mystorage",
			want:         "\x1b]8;;https://portal.azure.com/#@tenant/resource/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/mystorage\x07mystorage\x1b]8;;\x07",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, MakeResourceHyperlink(tt.portalURL, tt.resourceName))
		})
	}
}

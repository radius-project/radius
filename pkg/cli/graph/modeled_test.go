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
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"testing"

	corerpv20250801preview "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/defaults"
	"github.com/stretchr/testify/require"
)

func TestBuildModeledGraph_EmptyTemplate(t *testing.T) {
	t.Parallel()

	graph, err := BuildModeledGraph(map[string]any{}, false)
	require.NoError(t, err)
	require.NotNil(t, graph)
	require.NotNil(t, graph.Resources)
	require.Empty(t, graph.Resources)
}

// TestBuildModeledGraph_IncludeIconsControlsIconsMap verifies that the
// includeIcons flag mirrors the runtime graph's --include-icons semantics:
// per-node iconHash values are always populated, but the deduped icons
// bytes map is only present when the caller opts in. This keeps the
// modeled and runtime graphs' default JSON shape identical.
//
// The test uses `Applications.Core/containers` — a type that ships no
// per-type SVG in the built-in-providers manifest — so its iconHash
// must be the product default (see defaults.LookupIcon vs
// defaults.DefaultIconHash in resolveIconHash). Asserting the exact
// default hash — rather than merely non-nil — locks in the fallback
// path and would catch a regression that quietly stops populating
// IconHash for types without their own SVG.
func TestBuildModeledGraph_IncludeIconsControlsIconsMap(t *testing.T) {
	t.Parallel()

	defaultHash := defaults.DefaultIconHash()
	require.NotNil(t, defaultHash, "product default icon must be embedded for this test to be meaningful")

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type":       "Applications.Core/containers",
				"name":       "frontend",
				"properties": map[string]any{"image": "nginx"},
			},
		},
	}

	off, err := BuildModeledGraph(template, false)
	require.NoError(t, err)
	require.Len(t, off.Resources, 1)
	require.NotNil(t, off.Resources[0].IconHash, "iconHash must be set on every node regardless of includeIcons")
	require.Equal(t, *defaultHash, *off.Resources[0].IconHash,
		"types with no per-type icon must resolve to the product default hash")
	require.Nil(t, off.Icons, "icons map must be nil when includeIcons=false")

	on, err := BuildModeledGraph(template, true)
	require.NoError(t, err)
	require.Len(t, on.Resources, 1)
	require.NotNil(t, on.Resources[0].IconHash)
	require.Equal(t, *defaultHash, *on.Resources[0].IconHash)
	require.NotEmpty(t, on.Icons, "icons map must carry at least one entry when includeIcons=true")
	require.Contains(t, on.Icons, *on.Resources[0].IconHash)
}

func TestBuildModeledGraph_SkipsContainersAndRecipePacks(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			// Legacy Applications.Core spellings.
			map[string]any{"type": "Applications.Core/applications", "name": "myapp"},
			map[string]any{"type": "Applications.Core/environments", "name": "myenv"},
			// New Radius.Core spellings — same containers, must also be excluded.
			map[string]any{"type": "Radius.Core/applications", "name": "myhotapp"},
			map[string]any{"type": "Radius.Core/environments", "name": "myradenv"},
			// Recipe catalog resource — never a graph member.
			map[string]any{"type": "Radius.Core/recipePacks", "name": "mypack"},
			// The one resource that should appear.
			map[string]any{"type": "Applications.Core/containers", "name": "frontend",
				"properties": map[string]any{"image": "nginx"}},
		},
	}

	graph, err := BuildModeledGraph(template, false)
	require.NoError(t, err)
	require.Len(t, graph.Resources, 1)
	require.Equal(t, "frontend", *graph.Resources[0].Name)
	require.Equal(t, "Applications.Core/containers", *graph.Resources[0].Type)
}

func TestBuildModeledGraph_BuildsResourceID(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type":       "Applications.Core/containers",
				"name":       "frontend",
				"properties": map[string]any{"image": "nginx"},
			},
		},
	}

	graph, err := BuildModeledGraph(template, false)
	require.NoError(t, err)
	require.Len(t, graph.Resources, 1)
	require.Equal(t,
		"/planes/radius/local/resourcegroups/default/providers/Applications.Core/containers/frontend",
		*graph.Resources[0].ID,
	)
	require.Equal(t, "NotSpecified", *graph.Resources[0].ProvisioningState)
	require.True(t, strings.HasPrefix(*graph.Resources[0].DiffHash, "sha256:"))
}

func TestBuildModeledGraph_OutboundConnectionsResolved(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type": "Applications.Core/containers",
				"name": "frontend",
				"properties": map[string]any{
					"image": "nginx",
					"connections": map[string]any{
						"cache": map[string]any{
							"source": "[resourceId('Applications.Datastores/redisCaches', 'cache')]",
						},
					},
				},
			},
			map[string]any{
				"type":       "Applications.Datastores/redisCaches",
				"name":       "cache",
				"properties": map[string]any{},
			},
		},
	}

	graph, err := BuildModeledGraph(template, false)
	require.NoError(t, err)
	require.Len(t, graph.Resources, 2)

	frontend := findResource(t, graph, "frontend")
	require.Len(t, frontend.Connections, 1)
	require.Equal(t, corerpv20250801preview.DirectionOutbound, *frontend.Connections[0].Direction)
	require.Equal(t,
		"/planes/radius/local/resourcegroups/default/providers/Applications.Datastores/redisCaches/cache",
		*frontend.Connections[0].ID,
	)
}

func TestBuildModeledGraph_InboundConnectionsAreReciprocal(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type": "Applications.Core/containers",
				"name": "frontend",
				"properties": map[string]any{
					"connections": map[string]any{
						"cache": map[string]any{
							"source": "[resourceId('Applications.Datastores/redisCaches', 'cache')]",
						},
					},
				},
			},
			map[string]any{
				"type":       "Applications.Datastores/redisCaches",
				"name":       "cache",
				"properties": map[string]any{},
			},
		},
	}

	graph, err := BuildModeledGraph(template, false)
	require.NoError(t, err)
	cache := findResource(t, graph, "cache")
	require.Len(t, cache.Connections, 1)
	require.Equal(t, corerpv20250801preview.DirectionInbound, *cache.Connections[0].Direction)
	require.Equal(t,
		"/planes/radius/local/resourcegroups/default/providers/Applications.Core/containers/frontend",
		*cache.Connections[0].ID,
	)
}

// TestBuildModeledGraph_ConnectionWinsOverDependencyOnRabbitMQShape locks
// in the connection precedence rule: when a resource
// has BOTH a properties.connections block targeting another resource AND
// a dependsOn entry naming the same target, the static graph emits
// exactly ONE edge tagged Kind: Connection. Connection wins.
func TestBuildModeledGraph_ConnectionWinsOverDependencyOnRabbitMQShape(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"languageVersion": "2.0",
		"resources": map[string]any{
			"rabbitmq": map[string]any{
				"type": "Radius.Messaging/rabbitMQ@2025-08-01-preview",
				"properties": map[string]any{
					"name": "rabbitmq",
					"properties": map[string]any{
						"queue": "jobs",
					},
				},
			},
			"consumer": map[string]any{
				"type": "Radius.Compute/containers@2025-08-01-preview",
				"properties": map[string]any{
					"name": "consumer",
					"properties": map[string]any{
						// Author-declared connection to rabbitmq.
						"connections": map[string]any{
							"rabbitmq": map[string]any{
								"source": "[reference('rabbitmq').id]",
							},
						},
					},
				},
				// dependsOn also names rabbitmq, so both edge sources
				// signal the same (consumer, rabbitmq) pair. Connection
				// wins.
				"dependsOn": []any{"rabbitmq"},
			},
		},
	}

	graph, err := BuildModeledGraph(template, false)
	require.NoError(t, err)
	require.Len(t, graph.Resources, 2)

	consumer := findResource(t, graph, "consumer")
	require.Len(t, consumer.Connections, 1, "consumer must have exactly one outbound edge (Connection wins over Dependency)")
	require.Equal(t, corerpv20250801preview.DirectionOutbound, *consumer.Connections[0].Direction)
	require.NotNil(t, consumer.Connections[0].Kind, "kind must be populated on every emitted edge")
	require.Equal(t, corerpv20250801preview.ConnectionKindConnection, *consumer.Connections[0].Kind,
		"same-pair Connection + Dependency must resolve to Connection")

	rabbitmq := findResource(t, graph, "rabbitmq")
	require.Len(t, rabbitmq.Connections, 1)
	require.Equal(t, corerpv20250801preview.DirectionInbound, *rabbitmq.Connections[0].Direction)
	require.NotNil(t, rabbitmq.Connections[0].Kind)
	require.Equal(t, corerpv20250801preview.ConnectionKindConnection, *rabbitmq.Connections[0].Kind,
		"mirrored inbound must preserve the winning Kind")
}

// TestBuildModeledGraph_DependencyEdgeSurfacesWithoutConnectionsBlock
// locks in SC-002: a resource that references another via dependsOn
// only (no properties.connections block) still surfaces an implicit
// edge, tagged Kind: Dependency.
func TestBuildModeledGraph_DependencyEdgeSurfacesWithoutConnectionsBlock(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"languageVersion": "2.0",
		"resources": map[string]any{
			"rabbitmq": map[string]any{
				"type": "Radius.Messaging/rabbitMQ@2025-08-01-preview",
				"properties": map[string]any{
					"name": "rabbitmq",
					"properties": map[string]any{
						"queue": "jobs",
					},
				},
			},
			"consumer": map[string]any{
				"type": "Radius.Compute/containers@2025-08-01-preview",
				"properties": map[string]any{
					"name": "consumer",
					// No connections block. dependsOn is the only edge
					// source; the extractor tags it Kind: Dependency.
					"properties": map[string]any{},
				},
				"dependsOn": []any{"rabbitmq"},
			},
		},
	}

	graph, err := BuildModeledGraph(template, false)
	require.NoError(t, err)
	require.Len(t, graph.Resources, 2)

	consumer := findResource(t, graph, "consumer")
	require.Len(t, consumer.Connections, 1)
	require.Equal(t, corerpv20250801preview.DirectionOutbound, *consumer.Connections[0].Direction)
	require.NotNil(t, consumer.Connections[0].Kind)
	require.Equal(t, corerpv20250801preview.ConnectionKindDependency, *consumer.Connections[0].Kind,
		"dependsOn-only edge must be tagged Dependency")

	rabbitmq := findResource(t, graph, "rabbitmq")
	require.Len(t, rabbitmq.Connections, 1, "mirrored inbound must be emitted on the target")
	require.Equal(t, corerpv20250801preview.DirectionInbound, *rabbitmq.Connections[0].Direction)
	require.NotNil(t, rabbitmq.Connections[0].Kind)
	require.Equal(t, corerpv20250801preview.ConnectionKindDependency, *rabbitmq.Connections[0].Kind,
		"mirrored inbound must preserve the source Kind")
}

// TestBuildModeledGraph_CloudResourcesNamedByAlias uses the shapes Bicep emits
// for AWS types, which have an alias in place of a name.
func TestBuildModeledGraph_CloudResourcesNamedByAlias(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"languageVersion": "2.0",
		"resources": map[string]any{
			"bucket": map[string]any{
				"import": "aws",
				"type":   "AWS.S3/Bucket@default",
				"properties": map[string]any{
					"alias":      "uploads",
					"properties": map[string]any{"BucketName": "photo-share-uploads"},
				},
			},
			// The name is the AWS identifier of a bucket to take over. The
			// resource ID still ends in the alias.
			"takenOver": map[string]any{
				"import": "aws",
				"type":   "AWS.S3/Bucket@default",
				"properties": map[string]any{
					"alias":      "archive",
					"name":       "photo-share-archive-2019",
					"properties": map[string]any{},
				},
			},
			"logs": map[string]any{
				"existing": true,
				"import":   "aws",
				"type":     "AWS.Logs/LogGroup@default",
				"properties": map[string]any{
					"alias":      "shared-logs",
					"properties": map[string]any{"LogGroupName": "shared-logs"},
				},
			},
			"module": map[string]any{
				"type": "Microsoft.Resources/deployments",
				"name": "nested",
				"properties": map[string]any{
					"template": map[string]any{
						"resources": map[string]any{
							"inner": map[string]any{
								"import":     "aws",
								"type":       "AWS.SQS/Queue@default",
								"properties": map[string]any{"alias": "in-module"},
							},
						},
					},
				},
			},
			"web": map[string]any{
				"import": "radius",
				"type":   "Radius.Compute/containers@2025-08-01-preview",
				"properties": map[string]any{
					"name":       "web",
					"properties": map[string]any{},
				},
				"dependsOn": []any{"bucket", "logs", "module"},
			},
		},
	}

	graph, err := BuildModeledGraph(template, false)
	require.NoError(t, err)

	const providers = "/planes/radius/local/resourcegroups/default/providers/"
	ids := []string{}
	for _, r := range graph.Resources {
		ids = append(ids, *r.ID)
	}
	require.ElementsMatch(t, []string{
		providers + "AWS.S3/Bucket/uploads",
		providers + "AWS.S3/Bucket/archive",
		providers + "AWS.Logs/LogGroup/shared-logs",
		providers + "Radius.Compute/containers/web",
	}, ids)

	targets := []string{}
	for _, c := range findResource(t, graph, "web").Connections {
		require.Equal(t, corerpv20250801preview.DirectionOutbound, *c.Direction)
		require.Equal(t, corerpv20250801preview.ConnectionKindDependency, *c.Kind)
		targets = append(targets, *c.ID)
	}
	require.ElementsMatch(t, []string{
		providers + "AWS.S3/Bucket/uploads",
		providers + "AWS.Logs/LogGroup/shared-logs",
	}, targets)

	uploads := findResource(t, graph, "uploads")
	require.Equal(t, "AWS.S3/Bucket", *uploads.Type)
	require.Len(t, uploads.Connections, 1)
	require.Equal(t, corerpv20250801preview.DirectionInbound, *uploads.Connections[0].Direction)
}

// TestBuildModeledGraph_TypesWithoutExtension uses the shape Bicep emits for
// types that no extension defines: the name and properties are on the entry
// itself.
func TestBuildModeledGraph_TypesWithoutExtension(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"languageVersion": "2.0",
		"resources": map[string]any{
			"storage": map[string]any{
				"type":       "Microsoft.Storage/storageAccounts",
				"apiVersion": "2023-01-01",
				"name":       "photos",
				"properties": map[string]any{"minimumTlsVersion": "TLS1_2"},
			},
			"vault": map[string]any{
				"existing":   true,
				"type":       "Microsoft.KeyVault/vaults",
				"apiVersion": "2023-07-01",
				"name":       "shared",
			},
			"custom": map[string]any{
				"type":       "Contoso.Data/ledgers",
				"apiVersion": "2025-01-01-preview",
				"name":       "ledger",
				"properties": map[string]any{"adminPassword": "p"},
			},
			"web": map[string]any{
				"import": "radius",
				"type":   "Radius.Compute/containers@2025-08-01-preview",
				"properties": map[string]any{
					"name": "web",
					"properties": map[string]any{
						"connections": map[string]any{
							"storage": map[string]any{"source": "[resourceId('Microsoft.Storage/storageAccounts', 'photos')]"},
						},
					},
				},
				"dependsOn": []any{"storage"},
			},
		},
	}

	graph, err := BuildModeledGraph(template, false)
	require.NoError(t, err)
	require.Len(t, graph.Resources, 4)
	require.Equal(t, "Microsoft.KeyVault/vaults", *findResource(t, graph, "shared").Type)

	// The type isn't known to be a Radius type, so none of its properties show.
	require.Nil(t, findResource(t, graph, "ledger").Properties)

	photos, web := findResource(t, graph, "photos"), findResource(t, graph, "web")
	require.Equal(t, "Microsoft.Storage/storageAccounts", *photos.Type)
	require.Nil(t, photos.Properties)
	require.Len(t, web.Connections, 1)
	require.Equal(t, *photos.ID, *web.Connections[0].ID)
	require.Equal(t, corerpv20250801preview.ConnectionKindConnection, *web.Connections[0].Kind)
	require.Len(t, photos.Connections, 1)
	require.Equal(t, *web.ID, *photos.Connections[0].ID)
}

// TestBuildModeledGraph_ArrayLayout checks the layout Bicep emits for a template
// with no extensions, and so with no Radius types.
func TestBuildModeledGraph_ArrayLayout(t *testing.T) {
	t.Parallel()

	graph, err := BuildModeledGraph(map[string]any{
		"resources": []any{
			map[string]any{
				"type":       "Microsoft.DBforPostgreSQL/flexibleServers",
				"name":       "db",
				"properties": map[string]any{"administratorLoginPassword": "p"},
			},
			map[string]any{
				"type":       "Microsoft.Resources/deployments",
				"name":       "nested",
				"properties": map[string]any{"parameters": map[string]any{"password": map[string]any{"value": "p"}}},
			},
		},
	}, false)
	require.NoError(t, err)
	require.Len(t, graph.Resources, 1)
	require.Equal(t, "db", *graph.Resources[0].Name)
	require.Nil(t, graph.Resources[0].Properties)
}

// TestBuildModeledGraph_CloudResourceHash checks that a cloud resource shows no
// properties, that its diff hash leaves out text that can be a secret, and that
// the hash still changes with the settings that are safe to cover.
func TestBuildModeledGraph_CloudResourceHash(t *testing.T) {
	t.Parallel()

	const awsEntry = `{"import": "aws", "type": "AWS.RDS/DBInstance@default", "properties": {
		"alias": "db", "name": "db-1", "properties": {"AllocatedStorage": 20, "MasterUserPassword": "first", "Users": [{"Password": "nested"}]}}}`
	const azureEntry = `{"type": "Microsoft.KeyVault/vaults/secrets", "apiVersion": "2023-07-01", "name": "db",
		"sku": {"name": "small"}, "properties": {"value": "first"}}`

	tests := []struct {
		name        string
		entry       string
		old, new    string
		wantChanged bool
	}{
		{"AWS secret", awsEntry, `"first"`, `"second"`, false},
		{"AWS secret, empty alias", strings.Replace(awsEntry, `"alias": "db", "name": "db-1"`, `"alias": "", "name": "db"`, 1), `"first"`, `"second"`, false},
		{"AWS nested secret", awsEntry, `"nested"`, `"other"`, false},
		{"AWS name", awsEntry, `"db-1"`, `"db-2"`, true},
		{"AWS number", awsEntry, `20`, `40`, true},
		{"AWS added property", awsEntry, `"AllocatedStorage"`, `"Iops": 1, "AllocatedStorage"`, true},
		{"AWS existing", awsEntry, `"import"`, `"existing": true, "import"`, true},
		{"Azure secret", azureEntry, `"first"`, `"second"`, false},
		{"Azure sku", azureEntry, `"small"`, `"large"`, true},
		{"Azure API version", azureEntry, `2023-07-01`, `2024-11-01`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			build := func(entry string) *corerpv20250801preview.ApplicationGraphResource {
				template := map[string]any{}
				require.NoError(t, json.Unmarshal([]byte(`{"languageVersion": "2.0", "resources": {"db": `+entry+`}}`), &template))
				graph, err := BuildModeledGraph(template, false)
				require.NoError(t, err)
				return findResource(t, graph, "db")
			}

			before, after := build(tc.entry), build(strings.Replace(tc.entry, tc.old, tc.new, 1))
			require.Nil(t, before.Properties)
			require.Equal(t, tc.wantChanged, *before.DiffHash != *after.DiffHash)
		})
	}
}

// TestBuildModeledGraph_EdgesToComputedNames uses the expressions Bicep emits
// for resources whose name isn't a plain string, and for items of a loop. An
// edge that can't be resolved for certain must be left out.
func TestBuildModeledGraph_EdgesToComputedNames(t *testing.T) {
	t.Parallel()

	const template = `{
		"languageVersion": "2.0",
		"resources": {
			"cache": {"import": "radius", "type": "Radius.Data/redisCaches@2025-08-01-preview",
				"properties": {"name": "[parameters('cacheName')]"}},
			"caches": {"import": "radius", "type": "Radius.Data/redisCaches@2025-08-01-preview",
				"properties": {"name": "[format('cache{0}', range(0, 2)[copyIndex()])]"}},
			"queue": {"import": "aws", "type": "AWS.SQS/Queue@default",
				"properties": {"alias": "[format('{0}-{1}', parameters('app'), 'jobs')]"}},
			"topics": {"import": "aws", "type": "AWS.SNS/Topic@default",
				"properties": {"alias": "[format('topic{0}', range(0, 2)[copyIndex()])]"}},
			"vault": {"existing": true, "type": "Microsoft.KeyVault/vaults", "name": "[parameters('vaultName')]"},
			"blobs": {"type": "Microsoft.Storage/storageAccounts/blobServices",
				"name": "[format('{0}/{1}', format('st{0}', parameters('app')), 'default')]"},
			"web": {
				"import": "radius",
				"type": "Radius.Compute/containers@2025-08-01-preview",
				"properties": {"name": "web", "properties": {"connections": {%s}}},
				"dependsOn": [%s]
			}
		}
	}`
	const providers = "/planes/radius/local/resourcegroups/default/providers/"

	tests := []struct {
		name       string
		connection string
		dependsOn  string
		want       string
	}{
		{name: "connection to a Radius resource", connection: "[reference('cache').id]", want: "Radius.Data/redisCaches/[parameters('cacheName')]"},
		{name: "connection to a loop item", connection: "[reference(format('caches[{0}]', 1)).id]", want: "Radius.Data/redisCaches/[format('cache{0}', range(0, 2)[copyIndex()])]"},
		{name: "connection to an Azure resource", connection: "[resourceId('Microsoft.KeyVault/vaults', parameters('vaultName'))]", want: "Microsoft.KeyVault/vaults/[parameters('vaultName')]"},
		{name: "connection to an Azure child", connection: "[resourceId('Microsoft.Storage/storageAccounts/blobServices', format('st{0}', parameters('app')), 'default')]", want: "Microsoft.Storage/storageAccounts/blobServices/[format('{0}/{1}', format('st{0}', parameters('app')), 'default')]"},
		{name: "dependency on an AWS resource", dependsOn: "queue", want: "AWS.SQS/Queue/[format('{0}-{1}', parameters('app'), 'jobs')]"},
		{name: "dependency on a loop item", dependsOn: "[format('topics[{0}]', 0)]", want: "AWS.SNS/Topic/[format('topic{0}', range(0, 2)[copyIndex()])]"},
		{name: "another property of an Azure resource", connection: "[reference('vault').privateEndpointId]"},
		{name: "another Azure name", connection: "[resourceId('Microsoft.KeyVault/vaults', parameters('otherName'))]"},
		{name: "another Azure child", connection: "[resourceId('Microsoft.Storage/storageAccounts/blobServices', 'other', 'default')]"},
		{name: "another resource group", connection: "[resourceId('shared', 'Microsoft.KeyVault/vaults', parameters('vaultName'))]"},
		{name: "unknown symbol", dependsOn: "[format('missing[{0}]', 0)]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			connections, dependsOn := "", ""
			wantKind := corerpv20250801preview.ConnectionKindDependency
			if tc.connection != "" {
				connections = fmt.Sprintf(`"c": {"source": %q}`, tc.connection)
				wantKind = corerpv20250801preview.ConnectionKindConnection
			} else {
				dependsOn = strconv.Quote(tc.dependsOn)
			}
			parsed := map[string]any{}
			require.NoError(t, json.Unmarshal(fmt.Appendf(nil, template, connections, dependsOn), &parsed))

			graph, err := BuildModeledGraph(parsed, false)
			require.NoError(t, err)
			require.Len(t, graph.Resources, 7)

			edges := findResource(t, graph, "web").Connections
			if tc.want == "" {
				require.Empty(t, edges)
				return
			}
			require.Len(t, edges, 1)
			require.Equal(t, providers+tc.want, *edges[0].ID)
			require.Equal(t, wantKind, *edges[0].Kind)
			target := findResource(t, graph, tc.want[strings.Index(tc.want, "["):])
			require.Len(t, target.Connections, 1)
		})
	}
}

// TestBuildModeledGraph_ResourceDeclaredTwice checks a resource that a template
// declares once for each side of a condition: it is one node with all the edges.
func TestBuildModeledGraph_ResourceDeclaredTwice(t *testing.T) {
	t.Parallel()

	resource := func(resourceType, name, sku string, dependsOn ...any) map[string]any {
		return map[string]any{"type": resourceType, "name": name, "sku": sku, "dependsOn": dependsOn}
	}
	vault := func(privateSKU, publicSKU string) *corerpv20250801preview.ApplicationGraphResource {
		graph, err := BuildModeledGraph(map[string]any{
			"languageVersion": "2.0",
			"resources": map[string]any{
				"privateVault": resource("Microsoft.KeyVault/vaults", "vault", privateSKU, "network"),
				"publicVault":  resource("Microsoft.KeyVault/vaults", "vault", publicSKU, "firewall"),
				"network":      resource("Microsoft.Network/virtualNetworks", "network", ""),
				"firewall":     resource("Microsoft.Network/azureFirewalls", "firewall", ""),
			},
		}, false)
		require.NoError(t, err)
		require.Len(t, graph.Resources, 3)
		return findResource(t, graph, "vault")
	}

	before := vault("standard", "standard")
	require.Len(t, before.Connections, 2)
	require.NotEqual(t, *before.DiffHash, *vault("premium", "standard").DiffHash)
	require.NotEqual(t, *before.DiffHash, *vault("standard", "premium").DiffHash)
}

// TestBuildModeledGraph_IDsIgnoreCase checks a cloud resource that the template
// writes in different casing: resource IDs are not case-sensitive.
func TestBuildModeledGraph_IDsIgnoreCase(t *testing.T) {
	t.Parallel()

	const template = `{
		"languageVersion": "2.0",
		"resources": {
			"created": {"type": "Microsoft.KeyVault/vaults", "name": "Shared", "dependsOn": ["network"]},
			"found": {"existing": true, "type": "microsoft.keyvault/vaults", "name": "SHARED", "dependsOn": ["firewall"]},
			"network": {"type": "Microsoft.Network/virtualNetworks", "name": "network"},
			"firewall": {"type": "Microsoft.Network/azureFirewalls", "name": "firewall"},
			"api": {"import": "radius", "type": "Radius.Compute/containers@2025-08-01-preview",
				"properties": {"name": "api", "properties": {"connections": {
					"a": {"source": "[resourceId('Microsoft.KeyVault/vaults', 'SHARED')]"},
					"b": {"source": "[resourceId('Microsoft.KeyVault/vaults', 'Shared')]"}}}}},
			"web": {"import": "radius", "type": "Radius.Compute/containers@2025-08-01-preview",
				"properties": {"name": "web", "properties": {}},
				"dependsOn": ["found"]}
		}
	}`
	parsed := map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(template), &parsed))
	graph, err := BuildModeledGraph(parsed, false)
	require.NoError(t, err)
	require.Len(t, graph.Resources, 5)

	vault := findResource(t, graph, "Shared")
	inbound, outbound := []string{}, []string{}
	for _, c := range vault.Connections {
		if *c.Direction == corerpv20250801preview.DirectionInbound {
			inbound = append(inbound, *c.ID)
		} else {
			outbound = append(outbound, *c.ID)
		}
	}
	api, web := findResource(t, graph, "api"), findResource(t, graph, "web")
	require.ElementsMatch(t, []string{*api.ID, *web.ID}, inbound)
	require.ElementsMatch(t, []string{*findResource(t, graph, "network").ID, *findResource(t, graph, "firewall").ID}, outbound)

	// Consumers find the target by its exact ID.
	for _, source := range []*corerpv20250801preview.ApplicationGraphResource{api, web} {
		require.Len(t, source.Connections, 1)
		require.Equal(t, *vault.ID, *source.Connections[0].ID)
	}
}

// TestBuildModeledGraph_SameNameInDifferentScopes checks Azure resources with
// one type and name that are different resources.
func TestBuildModeledGraph_SameNameInDifferentScopes(t *testing.T) {
	t.Parallel()

	const template = `{
		"languageVersion": "2.0",
		"resources": {
			"here": {"existing": true, "type": "Microsoft.OperationalInsights/workspaces", "name": "logs"},
			"east": {"existing": true, "type": "Microsoft.OperationalInsights/workspaces", "name": "logs", "resourceGroup": "east"},
			"namedDefault": {"existing": true, "type": "Microsoft.OperationalInsights/workspaces", "name": "logs", "resourceGroup": "default"},
			"west": {"existing": true, "type": "Microsoft.OperationalInsights/workspaces", "name": "logs",
				"subscriptionId": "0000", "resourceGroup": "[parameters('rg')]"},
			"api": {"import": "radius", "type": "Radius.Compute/containers@2025-08-01-preview",
				"properties": {"name": "api", "properties": {"connections": {
					"logs": {"source": "[resourceId('Microsoft.OperationalInsights/workspaces', 'logs')]"}}}},
				"dependsOn": ["east", "west"]}
		}
	}`
	parsed := map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(template), &parsed))
	graph, err := BuildModeledGraph(parsed, false)
	require.NoError(t, err)

	got := map[string]int{}
	for _, r := range graph.Resources {
		got[*r.ID] = len(r.Connections)
	}
	const suffix = "/providers/Microsoft.OperationalInsights/workspaces/logs"
	require.Equal(t, map[string]int{
		"/planes/radius/local/resourcegroups/:default" + suffix:                               0,
		"/planes/radius/local/resourcegroups/default" + suffix:                                1,
		"/planes/radius/local/resourcegroups/east" + suffix:                                   1,
		"/planes/radius/local/resourcegroups/0000:[parameters('rg')]" + suffix:                1,
		"/planes/radius/local/resourcegroups/default/providers/Radius.Compute/containers/api": 3,
	}, got)
}

// TestBuildModeledGraph_ConnectionOrder checks that connections come out in the
// same order every time when the template has no dependsOn, once per target.
func TestBuildModeledGraph_ConnectionOrder(t *testing.T) {
	t.Parallel()

	connections := map[string]any{}
	want := []string{}
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		source := map[string]any{"source": "[resourceId('Microsoft.KeyVault/vaults', '" + name + "')]"}
		connections[name] = source
		connections[name+"-again"] = map[string]any{"source": "[resourceId('microsoft.keyvault/vaults', '" + strings.ToUpper(name) + "')]"}
		want = append(want, buildResourceIDInScope("", "Microsoft.KeyVault/vaults", name))
	}
	graph, err := BuildModeledGraph(asRadiusTypes(map[string]any{
		"resources": []any{map[string]any{
			"type":       "Radius.Compute/containers",
			"name":       "web",
			"properties": map[string]any{"connections": connections},
		}},
	}), false)
	require.NoError(t, err)

	got := []string{}
	for _, c := range graph.Resources[0].Connections {
		got = append(got, *c.ID)
	}
	require.Equal(t, want, got)
}

// TestBuildModeledGraph_RedactsSecretsByType checks secrets written in the
// template where no list of secret names can find them.
func TestBuildModeledGraph_RedactsSecretsByType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		resourceType string
		properties   string
		want         string
	}{
		{
			name:         "secret data",
			resourceType: "Radius.Security/secrets",
			properties:   `{"kind": "generic", "data": {"DB_LOGIN": {"value": "p"}}}`,
			want:         `{"kind": "generic", "data": {"DB_LOGIN": null}}`,
		},
		{
			name:         "secret store data, other casing",
			resourceType: "applications.core/secretStores",
			properties:   `{"data": {"DB_LOGIN": {"value": "p"}}}`,
			want:         `{"data": {"DB_LOGIN": null}}`,
		},
		{
			name:         "secret data built by a function",
			resourceType: "Radius.Security/secrets",
			properties:   `{"data": "[union(createObject('DB_LOGIN', createObject('value', 'p')), parameters('more'))]"}`,
			want:         `{"data": null}`,
		},
		{
			name:         "secrets",
			resourceType: "Applications.Messaging/rabbitMQQueues",
			properties:   `{"queue": "jobs", "secrets": {"uri": "amqp://user:p@host"}}`,
			want:         `{"queue": "jobs", "secrets": null}`,
		},
		{
			name:         "initSql",
			resourceType: "Radius.Data/postgreSqlDatabases",
			properties:   `{"size": "S", "initSql": "CREATE USER app PASSWORD 'p'"}`,
			want:         `{"size": "S", "initSql": null}`,
		},
		{
			name:         "container environment",
			resourceType: "Applications.Core/containers",
			properties:   `{"container": {"image": "nginx", "env": {"DB_LOGIN": {"value": "p"}}}}`,
			want:         `{"container": {"image": "nginx"}}`,
		},
		{
			name:         "container built by a function",
			resourceType: "Applications.Core/containers",
			properties:   `{"container": "[union(parameters('base'), createObject('env', createObject('DB_LOGIN', createObject('value', 'p'))))]"}`,
			want:         `{"container": null}`,
		},
		{
			name:         "one of the containers built by a function",
			resourceType: "Radius.Compute/containers",
			properties:   `{"containers": {"web": {"image": "nginx"}, "job": "[union(parameters('base'), createObject('env', createObject('DB_LOGIN', createObject('value', 'p'))))]"}}`,
			want:         `{"containers": {"web": {"image": "nginx"}, "job": null}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var properties, want map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.properties), &properties))
			require.NoError(t, json.Unmarshal([]byte(tc.want), &want))
			graph, err := BuildModeledGraph(asRadiusTypes(map[string]any{
				"resources": []any{map[string]any{"type": tc.resourceType, "name": "x", "properties": properties}},
			}), false)
			require.NoError(t, err)
			require.Equal(t, want, graph.Resources[0].Properties)
		})
	}
}

// TestBuildModeledGraph_SecretDataHash checks that the diff hash of a secret
// leaves out its values and still covers the rest.
func TestBuildModeledGraph_SecretDataHash(t *testing.T) {
	t.Parallel()

	hash := func(name, value, kind string) string {
		graph, err := BuildModeledGraph(asRadiusTypes(map[string]any{
			"resources": []any{map[string]any{
				"type": "Radius.Security/secrets",
				"name": "creds",
				"properties": map[string]any{
					"kind": kind,
					"data": map[string]any{name: map[string]any{"value": value}},
				},
			}},
		}), false)
		require.NoError(t, err)
		return *graph.Resources[0].DiffHash
	}

	before := hash("DB_LOGIN", "first", "generic")
	require.Equal(t, before, hash("DB_LOGIN", "second", "generic"))
	require.NotEqual(t, before, hash("API_LOGIN", "first", "generic"))
	require.NotEqual(t, before, hash("DB_LOGIN", "first", "basicAuthentication"))
}

func TestBuildModeledGraph_DropsUnresolvableConnections(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type": "Applications.Core/containers",
				"name": "frontend",
				"properties": map[string]any{
					"connections": map[string]any{
						"dyn": map[string]any{"source": "[parameters('something')]"},
					},
				},
			},
		},
	}

	graph, err := BuildModeledGraph(template, false)
	require.NoError(t, err)
	require.Empty(t, graph.Resources[0].Connections)
}

func TestBuildModeledGraph_DependsOnAffectsDiffHash(t *testing.T) {
	t.Parallel()

	withDep := map[string]any{
		"resources": []any{
			map[string]any{
				"type":       "Applications.Core/containers",
				"name":       "frontend",
				"properties": map[string]any{"image": "nginx"},
				"dependsOn":  []any{"[resourceId('Applications.Datastores/redisCaches', 'cache')]"},
			},
		},
	}
	withoutDep := map[string]any{
		"resources": []any{
			map[string]any{
				"type":       "Applications.Core/containers",
				"name":       "frontend",
				"properties": map[string]any{"image": "nginx"},
			},
		},
	}

	g1, err := BuildModeledGraph(withDep, false)
	require.NoError(t, err)
	g2, err := BuildModeledGraph(withoutDep, false)
	require.NoError(t, err)

	require.NotEqual(t, *g1.Resources[0].DiffHash, *g2.Resources[0].DiffHash)
}

func TestResolveResourceIDExpression(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"valid", "[resourceId('Applications.Core/containers', 'web')]",
			"/planes/radius/local/resourcegroups/default/providers/Applications.Core/containers/web"},
		{"empty", "", ""},
		{"non-resourceid", "[parameters('foo')]", ""},
		{"missing args", "[resourceId('only-one')]", ""},
		{"empty name", "[resourceId('Applications.Core/containers', '')]", ""},
		{"computed name", "[resourceId('Applications.Core/containers', parameters('name'))]", ""},
		{"escaped quotes and parentheses", "[resourceId('Applications.Core/containers', '[parameters(''name'')]')]",
			"/planes/radius/local/resourcegroups/default/providers/Applications.Core/containers/[parameters('name')]"},
		{"more than one name", "[resourceId('Applications.Core/containers', 'web', 'child')]", ""},
	}
	for _, tc := range cases {
		got := resolveResourceIDExpression(tc.in, "")
		require.Equal(t, tc.want, got, tc.name)
	}
}

// asRadiusTypes returns template with its resources in the layout Bicep emits
// for Radius types, which come from a Bicep extension.
func asRadiusTypes(template map[string]any) map[string]any {
	resources := map[string]any{}
	for i, item := range template["resources"].([]any) {
		entry := item.(map[string]any)
		resources[fmt.Sprintf("resource%d", i)] = map[string]any{
			"import":     "radius",
			"type":       entry["type"],
			"properties": map[string]any{"name": entry["name"], "properties": entry["properties"]},
			"dependsOn":  entry["dependsOn"],
		}
	}
	out := maps.Clone(template)
	out["languageVersion"] = "2.0"
	out["resources"] = resources
	return out
}

func findResource(t *testing.T, g *corerpv20250801preview.ApplicationGraphResponse, name string) *corerpv20250801preview.ApplicationGraphResource {
	t.Helper()
	for _, r := range g.Resources {
		if r != nil && r.Name != nil && *r.Name == name {
			return r
		}
	}
	t.Fatalf("resource %q not found", name)
	return nil
}

// TestBuildModeledGraph_PopulatesPropertiesAndDropsRuntimeKeys covers the
// baseline population contract: authored properties flow into the
// emitted graph node minus the runtime keys (provisioningState,
// connections, status) that the graph surfaces first-class. Matches
// the runtime graph's getResourceTypeSpecificProperties behavior so the
// two graphs compare cleanly.
func TestBuildModeledGraph_PopulatesPropertiesAndDropsRuntimeKeys(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type": "Radius.Data/postgreSqlDatabases",
				"name": "db",
				"properties": map[string]any{
					"database":          "app",
					"username":          "admin",
					"provisioningState": "Succeeded",
					"status":            map[string]any{"foo": "bar"},
					"connections":       map[string]any{},
				},
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	require.Len(t, graph.Resources, 1)
	props := graph.Resources[0].Properties
	require.NotNil(t, props)
	require.Equal(t, "app", props["database"])
	require.Equal(t, "admin", props["username"])
	require.NotContains(t, props, "provisioningState")
	require.NotContains(t, props, "status")
	require.NotContains(t, props, "connections")
}

// TestBuildModeledGraph_NilPropertiesWhenAuthoredIsEmpty preserves the
// pre-population wire shape for resources that don't author anything:
// Properties stays nil rather than serializing as `{}`. Guards against
// noise in graph diffs when a resource genuinely has no inputs.
func TestBuildModeledGraph_NilPropertiesWhenAuthoredIsEmpty(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type":       "Applications.Core/containers",
				"name":       "empty",
				"properties": map[string]any{},
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	require.Nil(t, graph.Resources[0].Properties)
}

func TestBuildModeledGraph_OmitsContainerEnvironment(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		environment any
		credential  string
	}{
		{name: "plaintext", environment: map[string]any{"PASSWORD": "plaintext-credential"}, credential: "plaintext-credential"},
		{name: "secure derived", environment: map[string]any{"PASSWORD": "[parameters('password')]"}, credential: "[parameters('password')]"},
		{name: "null", environment: nil},
		{name: "empty", environment: map[string]any{}},
		{name: "unexpected shape", environment: "malformed-credential", credential: "malformed-credential"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			container := map[string]any{
				"image": "frontend:latest",
				"env":   tt.environment,
			}
			template := map[string]any{
				"parameters": map[string]any{
					"password": map[string]any{"type": "secureString"},
				},
				"resources": []any{
					map[string]any{
						"type": "Radius.Compute/containers",
						"name": "frontend",
						"properties": map[string]any{
							"application": "app-id",
							"containers":  map[string]any{"frontend": container},
						},
					},
				},
			}

			graph, err := BuildModeledGraph(asRadiusTypes(template), false)
			require.NoError(t, err)
			require.Len(t, graph.Resources, 1)
			payload, err := json.Marshal(graph)
			require.NoError(t, err)
			require.NotContains(t, string(payload), `"env"`)
			if tt.credential != "" {
				require.NotContains(t, string(payload), tt.credential)
			}
			require.Contains(t, container, "env")
		})
	}
}

// TestBuildModeledGraph_SecureStringDirectReference is the base case
// for rule A: a property value that is exactly `[parameters('name')]`
// where the referenced parameter is `secureString` gets nulled, while a
// sibling property that references a non-secure parameter is preserved.
func TestBuildModeledGraph_SecureStringDirectReference(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"parameters": map[string]any{
			"pw":     map[string]any{"type": "secureString"},
			"region": map[string]any{"type": "string"},
		},
		"resources": []any{
			map[string]any{
				"type": "Radius.Data/postgreSqlDatabases",
				"name": "db",
				"properties": map[string]any{
					"credentials": "[parameters('pw')]",
					"region":      "[parameters('region')]",
				},
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	props := graph.Resources[0].Properties
	require.Nil(t, props["credentials"], "secureString-derived value must be nulled")
	require.Equal(t, "[parameters('region')]", props["region"])
}

// TestBuildModeledGraph_SecureStringNestedInsideExpression covers the
// coarse-match half of rule A: even when the secure parameter is
// embedded inside a larger expression (format/concat/etc), the whole
// resulting value is nulled. Trying to redact a substring inside the
// expression would produce an interpretable but broken value; nil is
// the safer signal.
func TestBuildModeledGraph_SecureStringNestedInsideExpression(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"parameters": map[string]any{
			"dbPassword": map[string]any{"type": "secureString"},
		},
		"resources": []any{
			map[string]any{
				"type": "Radius.Data/postgreSqlDatabases",
				"name": "db",
				"properties": map[string]any{
					"connectionURL": "[format('postgres://admin:{0}@host/db', parameters('dbPassword'))]",
				},
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	require.Nil(t, graph.Resources[0].Properties["connectionURL"])
}

// TestBuildModeledGraph_SecureStringInNestedObjectAndArray verifies the
// walker descends into nested objects and array items when applying
// rule A. Common in real Bicep — credentials often nest inside
// `properties.auth.credentials.password` or similar.
func TestBuildModeledGraph_SecureStringInNestedObjectAndArray(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"parameters": map[string]any{
			"apiToken": map[string]any{"type": "secureString"},
		},
		"resources": []any{
			map[string]any{
				"type": "Custom.Provider/thing",
				"name": "x",
				"properties": map[string]any{
					"auth": map[string]any{
						"headers": []any{
							map[string]any{
								"name":  "Authorization",
								"value": "[format('Bearer {0}', parameters('apiToken'))]",
							},
						},
					},
				},
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	auth := graph.Resources[0].Properties["auth"].(map[string]any)
	headers := auth["headers"].([]any)
	header0 := headers[0].(map[string]any)
	require.Equal(t, "Authorization", header0["name"])
	require.Nil(t, header0["value"], "secureString-derived value in array item must be nulled")
}

// TestBuildModeledGraph_SecureObjectReferenceAndFieldAccess covers the
// secureObject half of rule A: a `@secure() param blob object` compiles
// to `type: "secureObject"` in the ARM template. Whether the whole
// object is passed through (`[parameters('blob')]`) or a specific field
// is projected (`[parameters('blob').clientId]`), both must be nulled
// because the resulting value derives from a secret source. Mirrors the
// recipe driver's treatment of securestring / secureobject as
// equivalent for output sensitivity — see
// pkg/recipes/driver/bicep/bicep.go:isSecureARMOutputType.
func TestBuildModeledGraph_SecureObjectReferenceAndFieldAccess(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"parameters": map[string]any{
			"credentialsBlob": map[string]any{"type": "secureObject"},
		},
		"resources": []any{
			map[string]any{
				"type": "Custom.Provider/thing",
				"name": "x",
				"properties": map[string]any{
					"credentials":  "[parameters('credentialsBlob')]",
					"clientId":     "[parameters('credentialsBlob').clientId]",
					"clientSecret": "[parameters('credentialsBlob').clientSecret]",
					"tenantId":     "static-value",
				},
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	props := graph.Resources[0].Properties
	require.Nil(t, props["credentials"], "whole secureObject reference must be nulled")
	require.Nil(t, props["clientId"], "field access on secureObject must be nulled")
	require.Nil(t, props["clientSecret"], "field access on secureObject must be nulled")
	require.Equal(t, "static-value", props["tenantId"], "non-secure values must pass through")
}

// TestBuildModeledGraph_NameBlocklistTopLevelAndNested covers rule B
// across every blocklisted key at both top level and one level deep.
// Case variants of the same name (Password / PASSWORD / password) all
// match — locking in the case-insensitivity contract.
func TestBuildModeledGraph_NameBlocklistTopLevelAndNested(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type": "Custom.Thing/instance",
				"name": "x",
				"properties": map[string]any{
					"password":         "hunter2",
					"Password":         "hunter2",
					"PASSWORD":         "hunter2",
					"connectionString": "server=x;pwd=y",
					"apiKey":           "k",
					"secret":           "s",
					"token":            "t",
					"privateKey":       "----BEGIN...",
					"sasToken":         "sv=2020",
					"database":         "app",
					"nested": map[string]any{
						"password": "still-secret",
						"public":   "ok",
					},
				},
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	props := graph.Resources[0].Properties
	require.Nil(t, props["password"])
	require.Nil(t, props["Password"])
	require.Nil(t, props["PASSWORD"])
	require.Nil(t, props["connectionString"])
	require.Nil(t, props["apiKey"])
	require.Nil(t, props["secret"])
	require.Nil(t, props["token"])
	require.Nil(t, props["privateKey"])
	require.Nil(t, props["sasToken"])
	require.Equal(t, "app", props["database"])

	nested := props["nested"].(map[string]any)
	require.Nil(t, nested["password"], "blocklist must apply at every nesting depth")
	require.Equal(t, "ok", nested["public"])
}

// TestBuildModeledGraph_NameBlocklistIsExactMatch guards against
// over-eager matching. `passwordHash`, `apiKeyPolicy`, and
// `connectionStringTemplate` are legitimate non-sensitive keys in real
// Radius resource types and must not be redacted.
func TestBuildModeledGraph_NameBlocklistIsExactMatch(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type": "Custom.Thing/instance",
				"name": "x",
				"properties": map[string]any{
					"passwordHash":             "argon2-hash",
					"apiKeyPolicy":             "rotate",
					"connectionStringTemplate": "server={0}",
				},
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	props := graph.Resources[0].Properties
	require.Equal(t, "argon2-hash", props["passwordHash"])
	require.Equal(t, "rotate", props["apiKeyPolicy"])
	require.Equal(t, "server={0}", props["connectionStringTemplate"])
}

// TestBuildModeledGraph_NameBlocklistNullsAnyValueType exercises the
// "regardless of value type" half of rule B. A blocklisted key holding
// an object or number gets nulled just as thoroughly as one holding a
// string, because the graph consumer must never see the concrete value.
func TestBuildModeledGraph_NameBlocklistNullsAnyValueType(t *testing.T) {
	t.Parallel()

	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type": "Custom.Thing/instance",
				"name": "x",
				"properties": map[string]any{
					"secret": map[string]any{"raw": []byte("bin")},
					"token":  1234,
				},
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	props := graph.Resources[0].Properties
	require.Nil(t, props["secret"])
	require.Nil(t, props["token"])
}

// TestBuildModeledGraph_DiffHashIndependentOfRedaction pins the design
// note's claim that DiffHash is computed over authored properties
// pre-redaction: two graphs of the same authored app, one with a
// secure-param declaration and one without, must share the same
// DiffHash. Otherwise diff tooling would flap every time the
// sensitivity marker changed without a real content change.
func TestBuildModeledGraph_DiffHashIndependentOfRedaction(t *testing.T) {
	t.Parallel()

	baseResource := map[string]any{
		"type": "Radius.Data/postgreSqlDatabases",
		"name": "db",
		"properties": map[string]any{
			"database": "app",
			"password": "[parameters('pw')]",
		},
	}

	withSecure := map[string]any{
		"parameters": map[string]any{"pw": map[string]any{"type": "secureString"}},
		"resources":  []any{baseResource},
	}
	withoutSecure := map[string]any{
		"parameters": map[string]any{"pw": map[string]any{"type": "string"}},
		"resources":  []any{baseResource},
	}

	g1, err := BuildModeledGraph(asRadiusTypes(withSecure), false)
	require.NoError(t, err)
	g2, err := BuildModeledGraph(asRadiusTypes(withoutSecure), false)
	require.NoError(t, err)

	require.Equal(t, *g1.Resources[0].DiffHash, *g2.Resources[0].DiffHash,
		"DiffHash must be computed pre-redaction so schema-only changes do not flap the hash")

	// And confirm the visible Properties actually differ (rule B still
	// nulls `password` in both, but the secure-param one would null a
	// hypothetical differently-named property).
	require.Nil(t, g1.Resources[0].Properties["password"], "rule B nulls password by name")
	require.Nil(t, g2.Resources[0].Properties["password"], "rule B nulls password by name even without secure param")
}

// TestBuildModeledGraph_AuthoredMapNotMutated confirms the internal
// clone contract: the caller's input template survives untouched even
// after redaction runs on the emitted Properties bag. Enforced because
// ComputeDiffHash reads the same authored map and must not see redacted
// values.
func TestBuildModeledGraph_AuthoredMapNotMutated(t *testing.T) {
	t.Parallel()

	authored := map[string]any{
		"database": "app",
		"password": "hunter2",
		"nested":   map[string]any{"secret": "kept"},
		"connections": map[string]any{
			"self": map[string]any{"source": "[reference('resource0').id]"},
		},
	}
	template := map[string]any{
		"resources": []any{
			map[string]any{
				"type":       "Custom.Thing/instance",
				"name":       "x",
				"properties": authored,
			},
		},
	}

	graph, err := BuildModeledGraph(asRadiusTypes(template), false)
	require.NoError(t, err)
	// Graph copy is redacted...
	require.Nil(t, graph.Resources[0].Properties["password"])
	require.Nil(t, graph.Resources[0].Properties["nested"].(map[string]any)["secret"])
	// ...but the caller's original map is intact.
	require.Equal(t, "hunter2", authored["password"])
	require.Equal(t, "kept", authored["nested"].(map[string]any)["secret"])
	require.Equal(t, "[reference('resource0').id]", authored["connections"].(map[string]any)["self"].(map[string]any)["source"])
}

// TestSensitiveParamNames covers the compiled-template scanner in
// isolation: only `secureString` and `secureObject` entries are surfaced
// (case-insensitively); malformed or missing parameter blocks return an
// empty set without error so downstream lookups (`_, ok := set[name]`)
// are safe.
func TestSensitiveParamNames(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		template map[string]any
		want     []string
	}{
		{
			name:     "no parameters block",
			template: map[string]any{},
			want:     nil,
		},
		{
			name: "mixed types",
			template: map[string]any{
				"parameters": map[string]any{
					"pw":     map[string]any{"type": "secureString"},
					"region": map[string]any{"type": "string"},
					"other":  map[string]any{"type": "int"},
					"caps":   map[string]any{"type": "SecureString"},
					"blob":   map[string]any{"type": "secureObject"},
					"blob2":  map[string]any{"type": "SECUREOBJECT"},
				},
			},
			want: []string{"blob", "blob2", "caps", "pw"},
		},
		{
			name: "malformed entries ignored",
			template: map[string]any{
				"parameters": map[string]any{
					"pw":  map[string]any{"type": "secureString"},
					"bad": "not-a-map",
				},
			},
			want: []string{"pw"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sensitiveParamNames(tc.template)
			gotKeys := make([]string, 0, len(got))
			for k := range got {
				gotKeys = append(gotKeys, k)
			}
			require.ElementsMatch(t, tc.want, gotKeys)
		})
	}
}

// TestContainsSecureParamReference exercises the substring matcher
// directly across the shapes real Bicep output can produce: direct
// references, format() wrappers, single vs double quotes, and
// non-expression strings that must never match.
func TestContainsSecureParamReference(t *testing.T) {
	t.Parallel()

	secureParams := map[string]struct{}{"pw": {}, "apiKey": {}}
	cases := []struct {
		name string
		s    string
		want bool
	}{
		{"direct single quote", "[parameters('pw')]", true},
		{"direct double quote", `[parameters("pw")]`, true},
		{"nested format", "[format('user:{0}', parameters('pw'))]", true},
		{"other secure param", "[parameters('apiKey')]", true},
		{"non-secure param name", "[parameters('region')]", false},
		{"plain string literal", "hunter2", false},
		{"non-expression that happens to contain the substring",
			"parameters('pw')", false},
		{"empty", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, containsSecureParamReference(tc.s, secureParams))
		})
	}
}

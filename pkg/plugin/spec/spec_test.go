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

package spec

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// A trimmed Cloud SQL Admin API Discovery document: instances return an operation with a status field, caches have
// no delete, and exports return a schema that is neither the resource nor an operation.
const discoveryDoc = `{
  "discoveryVersion": "v1", "title": "Cloud SQL Admin API", "rootUrl": "https://sqladmin.googleapis.com/", "servicePath": "",
  "resources": {
    "instances": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "v1/projects/{project}/instances/{instance}", "parameters": {"project": {"location": "path"}, "instance": {"location": "path"}}, "response": {"$ref": "DatabaseInstance"}},
      "insert": {"httpMethod": "POST",   "path": "v1/projects/{project}/instances", "parameters": {"project": {"location": "path"}}, "request": {"$ref": "DatabaseInstance"}, "response": {"$ref": "Operation"}},
      "patch":  {"httpMethod": "PATCH",  "path": "v1/projects/{project}/instances/{instance}", "parameters": {"project": {"location": "path"}, "instance": {"location": "path"}}, "request": {"$ref": "DatabaseInstance"}, "response": {"$ref": "Operation"}},
      "delete": {"httpMethod": "DELETE", "path": "v1/projects/{project}/instances/{instance}", "parameters": {"project": {"location": "path"}, "instance": {"location": "path"}}, "response": {"$ref": "Operation"}}
    }},
    "caches": {"methods": {
      "get":    {"httpMethod": "GET",  "path": "v1/projects/{project}/caches/{cache}", "parameters": {"project": {"location": "path"}, "cache": {"location": "path"}}, "response": {"$ref": "Cache"}},
      "insert": {"httpMethod": "POST", "path": "v1/projects/{project}/caches", "parameters": {"project": {"location": "path"}}, "request": {"$ref": "Cache"}, "response": {"$ref": "Cache"}}
    }},
    "exports": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "v1/projects/{project}/exports/{export}", "parameters": {"project": {"location": "path"}, "export": {"location": "path"}}, "response": {"$ref": "Export"}},
      "insert": {"httpMethod": "POST",   "path": "v1/projects/{project}/exports", "parameters": {"project": {"location": "path"}}, "request": {"$ref": "Export"}, "response": {"$ref": "Receipt"}},
      "delete": {"httpMethod": "DELETE", "path": "v1/projects/{project}/exports/{export}", "parameters": {"project": {"location": "path"}, "export": {"location": "path"}}, "response": {"$ref": "Receipt"}}
    }}
  },
  "schemas": {
    "DatabaseInstance": {"id": "DatabaseInstance", "type": "object", "properties": {
      "name": {"type": "string"}, "region": {"type": "string"},
      "createTime": {"type": "string", "description": "Output only. The time the instance was created."}
    }},
    "Operation": {"id": "Operation", "type": "object", "properties": {
      "name": {"type": "string"}, "selfLink": {"type": "string"},
      "status": {"type": "string", "enum": ["SQL_OPERATION_STATUS_UNSPECIFIED", "PENDING", "RUNNING", "DONE"]},
      "error": {"$ref": "OperationErrors"}
    }},
    "OperationErrors": {"id": "OperationErrors", "type": "object", "properties": {"errors": {"type": "array", "items": {"$ref": "OperationError"}}}},
    "OperationError": {"id": "OperationError", "type": "object", "properties": {"code": {"type": "string"}, "message": {"type": "string"}}},
    "Cache": {"id": "Cache", "type": "object", "properties": {"name": {"type": "string"}}},
    "Export": {"id": "Export", "type": "object", "properties": {"name": {"type": "string"}}},
    "Receipt": {"id": "Receipt", "type": "object", "properties": {"id": {"type": "string"}, "state": {"type": "string"}}}
  }
}`

func Test_Discovery_InfersCallsAndOperation(t *testing.T) {
	t.Parallel()
	doc, err := Read([]byte(discoveryDoc), "")
	require.NoError(t, err)
	require.Equal(t, "discovery", doc.Format)

	instance := doc.Find("instances")
	require.NotNil(t, instance)
	s, err := doc.Build("GCP", instance, []string{"projects"})
	require.NoError(t, err)
	require.Equal(t, "GCP.SQL/DatabaseInstance", s.TypeName)
	require.Equal(t, rest.API{
		Host:           "sqladmin.googleapis.com",
		BasePath:       "v1",
		ResourcePath:   "projects/{project}/instances/{name}",
		CollectionPath: "projects/{project}/instances",
		Create:         rest.CreateAPI{Method: "POST", Target: rest.CreateOnCollection},
		Update:         rest.UpdateAPI{Method: "PATCH", Mask: rest.MaskNone},
		Operation:      rest.OperationLongRunning,
		LongRunning:    &rest.LongRunningAPI{StatusField: "status", DoneValue: "DONE", LinkField: "selfLink", ErrorsField: "error.errors"},
	}, s.API)
	require.Contains(t, s.ReadOnlyProperties, "/properties/createTime")

	// The cloud keeps a resource it can't delete, so deleting it from Radius only forgets it.
	cache, err := doc.Build("GCP", doc.Find("caches"), []string{"projects"})
	require.NoError(t, err)
	require.Equal(t, cloudresource.OnDeleteNothing, cache.Metadata.OnDelete)
	_, err = doc.Build("GCP", doc.Find("exports"), []string{"projects"})
	require.ErrorContains(t, err, "reports progress in a way Radius doesn't support yet")
}

// A minimal OpenAPI 3 document: create on the collection, and read and delete by name.
const openAPIDoc = `
openapi: 3.0.3
info: {title: Object Storage API, version: "1"}
servers: [{url: "https://storage.example.com/v1"}]
paths:
  /projects/{projectId}/buckets:
    post:
      requestBody: {content: {application/json: {schema: {$ref: "#/components/schemas/bucket"}}}}
      responses: {"201": {description: created, content: {application/json: {schema: {$ref: "#/components/schemas/bucket"}}}}}
  /projects/{projectId}/buckets/{bucketName}:
    get:
      responses: {"200": {description: the bucket, content: {application/json: {schema: {$ref: "#/components/schemas/bucket"}}}}}
    delete:
      responses: {"204": {description: deleted}}
components:
  schemas:
    bucket:
      type: object
      properties:
        name: {type: string}
        createdAt: {type: string, readOnly: true}
`

func Test_OpenAPI_InfersCalls(t *testing.T) {
	t.Parallel()
	doc, err := Read([]byte(openAPIDoc), "Storage")
	require.NoError(t, err)
	require.Equal(t, "openapi", doc.Format)
	require.Len(t, doc.Candidates, 1)

	s, err := doc.Build("AWS", doc.Candidates[0], []string{"projects"})
	require.NoError(t, err)
	require.Equal(t, "AWS.Storage/Bucket", s.TypeName)
	require.Equal(t, "storage.example.com", s.API.Host)
	require.Equal(t, "projects/{project}/buckets/{name}", s.API.ResourcePath)
	require.Equal(t, "projects/{project}/buckets", s.API.CollectionPath)
	require.Contains(t, s.ReadOnlyProperties, "/properties/createdAt")
}

// Resources with the shapes Google's APIs have besides a plain collection.
const shapesDoc = `{
  "discoveryVersion": "v1", "title": "Compute Engine API", "rootUrl": "https://compute.googleapis.com/", "servicePath": "compute/v1/",
  "resources": {
    "disks": {"methods": {
      "get":       {"httpMethod": "GET",    "path": "projects/{project}/zones/{zone}/disks/{disk}", "response": {"$ref": "Disk"}},
      "insert":    {"httpMethod": "POST",   "path": "projects/{project}/zones/{zone}/disks", "request": {"$ref": "Disk"}, "response": {"$ref": "Operation"}},
      "delete":    {"httpMethod": "DELETE", "path": "projects/{project}/zones/{zone}/disks/{disk}", "response": {"$ref": "Operation"}},
      "setLabels": {"httpMethod": "POST",   "path": "projects/{project}/zones/{zone}/disks/{disk}/setLabels", "request": {"$ref": "SetLabels"}, "response": {"$ref": "Operation"}}
    }},
    "subnets": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "projects/{project}/regions/{region}/subnets/{subnet}", "response": {"$ref": "Subnet"}},
      "insert": {"httpMethod": "POST",   "path": "projects/{project}/regions/{region}/subnets", "request": {"$ref": "Subnet"}, "response": {"$ref": "Operation"}},
      "patch":  {"httpMethod": "PATCH",  "path": "projects/{project}/regions/{region}/subnets/{subnet}", "request": {"$ref": "Subnet"}, "response": {"$ref": "Operation"}},
      "update": {"httpMethod": "PUT",    "path": "projects/{project}/regions/{region}/subnets/{subnet}", "request": {"$ref": "Subnet"}, "response": {"$ref": "Operation"}},
      "delete": {"httpMethod": "DELETE", "path": "projects/{project}/regions/{region}/subnets/{subnet}", "response": {"$ref": "Operation"}}
    }},
    "clusters": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "projects/{project}/clusters/{clusterId}", "response": {"$ref": "Cluster"}},
      "create": {"httpMethod": "POST",   "path": "projects/{project}/clusters", "request": {"$ref": "CreateCluster"}, "response": {"$ref": "Operation"}},
      "delete": {"httpMethod": "DELETE", "path": "projects/{project}/clusters/{clusterId}", "response": {"$ref": "Operation"}}
    }},
    "tables": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "projects/{projectId}/datasets/{datasetId}/tables/{tableId}", "response": {"$ref": "Table"}},
      "insert": {"httpMethod": "POST",   "path": "projects/{projectId}/datasets/{datasetId}/tables", "request": {"$ref": "Table"}, "response": {"$ref": "Table"}},
      "delete": {"httpMethod": "DELETE", "path": "projects/{projectId}/datasets/{datasetId}/tables/{tableId}"}
    }},
    "projects": {"methods": {
      "getSettings":    {"httpMethod": "GET",   "path": "projects/{projectId}/settings", "response": {"$ref": "Settings"}},
      "updateSettings": {"httpMethod": "PATCH", "path": "projects/{projectId}/settings", "parameters": {"updateMask": {"location": "query"}}, "request": {"$ref": "Settings"}, "response": {"$ref": "Settings"}}
    }},
    "channels": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "{+name}", "flatPath": "projects/{projectsId}/channels/{channelsId}", "response": {"$ref": "Channel"}},
      "create": {"httpMethod": "POST",   "path": "{+parent}/channels", "flatPath": "projects/{projectsId}/channels", "parameters": {"channelId": {"location": "query"}}, "request": {"$ref": "Channel"}, "response": {"$ref": "Channel"}},
      "delete": {"httpMethod": "DELETE", "path": "{+name}", "flatPath": "projects/{projectsId}/channels/{channelsId}"}
    }},
    "dashboards": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "{+name}", "flatPath": "projects/{projectsId}/dashboards/{dashboardsId}", "response": {"$ref": "Dashboard"}},
      "create": {"httpMethod": "POST",   "path": "{+parent}/dashboards", "flatPath": "projects/{projectsId}/dashboards", "request": {"$ref": "Dashboard"}, "response": {"$ref": "Dashboard"}},
      "list":   {"httpMethod": "GET",    "path": "{+parent}/dashboards", "flatPath": "projects/{projectsId}/dashboards", "response": {"$ref": "Dashboards"}},
      "delete": {"httpMethod": "DELETE", "path": "{+name}", "flatPath": "projects/{projectsId}/dashboards/{dashboardsId}"}
    }},
    "groups": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "{+name}", "flatPath": "projects/{projectsId}/groups/{groupsId}", "parameters": {"view": {"location": "query", "description": "Optional. Defaults to BASIC.", "enum": ["VIEW_UNSPECIFIED", "GROUP_VIEW_BASIC", "GROUP_VIEW_FULL"]}}, "response": {"$ref": "Group"}},
      "create": {"httpMethod": "POST",   "path": "{+parent}/groups", "flatPath": "projects/{projectsId}/groups", "parameters": {"groupId": {"location": "query"}}, "request": {"$ref": "Group"}, "response": {"$ref": "Group"}},
      "delete": {"httpMethod": "DELETE", "path": "{+name}", "flatPath": "projects/{projectsId}/groups/{groupsId}"}
    }},
    "users": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "projects/{project}/users/{name}", "response": {"$ref": "User"}},
      "insert": {"httpMethod": "POST",   "path": "projects/{project}/users", "request": {"$ref": "User"}, "response": {"$ref": "Operation"}},
      "update": {"httpMethod": "PUT",    "path": "projects/{project}/users", "parameters": {"name": {"location": "query"}}, "request": {"$ref": "User"}, "response": {"$ref": "Operation"}},
      "delete": {"httpMethod": "DELETE", "path": "projects/{project}/users", "parameters": {"name": {"location": "query"}}, "response": {"$ref": "Operation"}}
    }},
    "contacts": {"methods": {
      "get":    {"httpMethod": "GET",    "path": "{+name}", "flatPath": "organizations/{organizationsId}/contacts/{contactsId}", "response": {"$ref": "Contact"}},
      "create": {"httpMethod": "POST",   "path": "{+parent}/contacts", "flatPath": "organizations/{organizationsId}/contacts", "request": {"$ref": "Contact"}, "response": {"$ref": "Contact"}},
      "list":   {"httpMethod": "GET",    "path": "{+parent}/contacts", "flatPath": "organizations/{organizationsId}/contacts", "response": {"$ref": "Contacts"}},
      "delete": {"httpMethod": "DELETE", "path": "{+name}", "flatPath": "organizations/{organizationsId}/contacts/{contactsId}"}
    }}
  },
  "schemas": {
    "Disk": {"type": "object", "properties": {
      "name": {"type": "string"}, "sizeGb": {"type": "string"}, "zone": {"type": "string", "description": "[Output Only] URL of the zone."},
      "labels": {"type": "object", "additionalProperties": {"type": "string"}}, "labelFingerprint": {"type": "string"}
    }},
    "SetLabels": {"type": "object", "properties": {"labels": {"type": "object", "additionalProperties": {"type": "string"}}, "labelFingerprint": {"type": "string"}}},
    "Subnet": {"type": "object", "properties": {"name": {"type": "string"}, "fingerprint": {"type": "string"}, "region": {"type": "string", "description": "URL of the region."}}},
    "Cluster": {"type": "object", "properties": {"state": {"type": "string"}}},
    "CreateCluster": {"type": "object", "properties": {"parent": {"type": "string"}, "clusterId": {"type": "string"}, "cluster": {"$ref": "Cluster"}, "nodes": {"type": "integer"}}},
    "Table": {"type": "object", "properties": {"tableReference": {"$ref": "TableReference"}, "location": {"type": "string"}}},
    "TableReference": {"type": "object", "properties": {"projectId": {"type": "string"}, "datasetId": {"type": "string"}, "tableId": {"type": "string"}}},
    "Settings": {"type": "object", "properties": {"mode": {"type": "string"}}},
    "Contact": {"type": "object", "properties": {"name": {"type": "string", "description": "Output only. The resource name, organizations/{organization}/contacts/{contact}."}, "displayName": {"type": "string"}, "createTime": {"type": "string"}}},
    "Channel": {"type": "object", "properties": {"name": {"type": "string", "description": "Required. The resource name, projects/{project}/channels/{channel}."}, "deleteTime": {"type": "string", "readOnly": true}}},
    "Dashboard": {"type": "object", "properties": {"name": {"type": "string", "description": "Identifier. The resource name of the dashboard."}, "displayName": {"type": "string"}}},
    "Dashboards": {"type": "object", "properties": {"dashboards": {"type": "array", "items": {"$ref": "Dashboard"}}}},
    "Group": {"type": "object", "properties": {"name": {"type": "string", "description": "Output only. The name of the group."}, "keyString": {"type": "string"}}},
    "User": {"type": "object", "properties": {"name": {"type": "string"}, "password": {"type": "string", "description": "The password for the user."}, "auth": {"$ref": "Auth"}}},
    "Auth": {"type": "object", "properties": {"sharedSecret": {"type": "string"}, "secretManagerStoredPassword": {"type": "string"}, "secret": {"type": "string", "description": "The name of the secret in Secret Manager."}}},
    "Contacts": {"type": "object", "properties": {"contacts": {"type": "array", "items": {"$ref": "Contact"}}}},
    "Operation": {"type": "object", "properties": {"name": {"type": "string"}, "selfLink": {"type": "string"}, "status": {"type": "string", "enum": ["PENDING", "DONE"]}}}
  }
}`

func Test_Discovery_Shapes(t *testing.T) {
	t.Parallel()
	doc, err := Read([]byte(shapesDoc), "")
	require.NoError(t, err)
	doc.PathDefaults = map[string]string{"region": "{location}"}
	build := func(resource string) *rest.Schema {
		s, err := doc.Build("GCP", doc.Find(resource), []string{"projects", "locations"})
		require.NoError(t, err, resource)
		require.NoError(t, s.Validate(), resource)
		return s
	}

	// A path parameter that isn't the scope is a property the template sets, even when the cloud shows it as a URL.
	disk := build("disks")
	require.Equal(t, "projects/{project}/zones/{zone}/disks/{name}", disk.API.ResourcePath)
	require.Equal(t, []string{"/properties/zone", "/properties/name"}, disk.PrimaryIdentifier)
	require.Equal(t, []string{"name", "zone"}, disk.Required)
	require.NotContains(t, disk.ReadOnlyProperties, "/properties/zone")
	require.Equal(t, cloudresource.IdentityScopeProject, disk.Metadata.IdentityScope)
	// With no patch, only a field with a call of its own can change.
	require.Equal(t, map[string]rest.FieldCallAPI{"labels": {Path: "projects/{project}/zones/{zone}/disks/{name}/setLabels", SendBack: []string{"labelFingerprint"}}}, disk.API.Update.Calls)
	require.Contains(t, disk.CreateOnlyProperties, "/properties/sizeGb")
	require.NotContains(t, disk.CreateOnlyProperties, "/properties/labels")

	// The region defaults to the environment's location, and an update repeats the fingerprint. It is a PUT, since the
	// PATCH has no mask to say what a template dropped.
	subnet := build("subnets")
	require.Equal(t, map[string]string{"/properties/region": "{location}"}, subnet.Defaults)
	require.Equal(t, []string{"name"}, subnet.Required)
	require.Equal(t, rest.UpdateAPI{Method: "PUT", Mask: rest.MaskWhole, SendBack: []string{"fingerprint"}}, subnet.API.Update)

	// The create wraps the resource, with its ID and other options next to it.
	cluster := build("clusters")
	require.Equal(t, rest.CreateAPI{Method: "POST", Target: rest.CreateOnCollection, BodyField: "cluster", IDField: "clusterId", Beside: []string{"nodes"}}, cluster.API.Create)
	require.Contains(t, cluster.WriteOnlyProperties, "/properties/nodes")

	// The ID is in a reference that repeats the path.
	table := build("tables")
	require.Equal(t, "tableReference.tableId", table.API.NameField)
	require.Equal(t, map[string]string{"tableReference.projectId": "{project}", "tableReference.datasetId": "{dataset}"}, table.API.Body)
	require.Contains(t, table.ReadOnlyProperties, "/properties/tableReference")

	// A setting always exists.
	settings := build("projects.settings")
	require.Equal(t, rest.CreateNever, settings.API.Create.Target)
	require.Equal(t, cloudresource.OnDeleteNothing, settings.Metadata.OnDelete)
	require.Equal(t, map[string]string{"/properties/name": "settings"}, settings.Defaults)
	require.Empty(t, settings.Required)

	// The create needs the full name in the body too, and a read shows a deleted channel by its deleteTime.
	channel := build("channels")
	require.Equal(t, "channelId", channel.API.Create.IDParam)
	require.Equal(t, map[string]string{"name": "projects/{project}/channels/{name}"}, channel.API.Body)
	require.Equal(t, &rest.GoneAPI{Field: "deleteTime"}, channel.API.Gone)

	// A template may set the ID, and the cloud picks one otherwise.
	dashboard := build("dashboards")
	require.True(t, dashboard.ServerAssignedName)
	require.Empty(t, dashboard.Required)
	require.NotContains(t, dashboard.ReadOnlyProperties, "/properties/name")

	// A secret is write-only though the spec doesn't say so, and the name of a stored secret isn't.
	user := build("users")
	require.Equal(t, []string{"/properties/auth/sharedSecret", "/properties/password"}, user.WriteOnlyProperties)
	// The update and the delete name the resource in the query.
	require.Equal(t, rest.UpdateAPI{Method: "PUT", Path: "projects/{project}/users", Query: map[string]string{"name": "{name}"}, Mask: rest.MaskWhole}, user.API.Update)
	require.Equal(t, &rest.CallAPI{Path: "projects/{project}/users", Query: map[string]string{"name": "{name}"}}, user.API.Delete)

	// A read-only name next to an ID the create takes is the full name, and a read asks for every field.
	group := build("groups")
	require.True(t, group.API.FullName)
	require.Equal(t, &rest.CallAPI{Query: map[string]string{"view": "GROUP_VIEW_FULL"}}, group.API.Read)
	require.Equal(t, []string{"/properties/keyString"}, group.WriteOnlyProperties)

	// The cloud picks the ID, outside any project.
	contact := build("contacts")
	require.True(t, contact.ServerAssignedName)
	require.Equal(t, &rest.FindAPI{Field: "displayName", CreatedField: "createTime"}, contact.API.Find)
	require.Equal(t, []string{"organization"}, contact.Required)
	require.Equal(t, cloudresource.IdentityScopePlane, contact.Metadata.IdentityScope)
}

// An OpenAPI 3.1 document where the cloud picks the identifier, as Scaleway's APIs do: create on the collection with
// name in the body, read by namespace_id, list by page, and an API key in a header.
const pickedIDDoc = `
openapi: 3.1.0
info: {title: Container Registry API, version: v1}
servers: [{url: "https://api.example.com"}]
components:
  securitySchemes:
    token: {type: apiKey, in: header, name: X-Auth-Token}
  schemas:
    example.registry.v1.Namespace:
      type: object
      properties:
        id: {type: string}
        name: {type: string}
        status: {type: string, enum: [unknown, ready, deleting, error, creating]}
        created_at: {type: [string, "null"], format: date-time}
    example.registry.v1.ListNamespacesResponse:
      type: object
      properties:
        namespaces: {type: array, items: {$ref: "#/components/schemas/example.registry.v1.Namespace"}}
paths:
  /registry/v1/regions/{region}/namespaces:
    get:
      parameters:
        - {name: region, in: path, required: true, schema: {type: string}}
        - {name: page, in: query, schema: {type: integer}}
        - {name: page_size, in: query, schema: {type: integer}}
      responses: {"200": {description: ok, content: {application/json: {schema: {$ref: "#/components/schemas/example.registry.v1.ListNamespacesResponse"}}}}}
    post:
      parameters: [{name: region, in: path, required: true, schema: {type: string}}]
      requestBody: {content: {application/json: {schema: {type: object, required: [name], properties: {name: {type: string}}}}}}
      responses: {"200": {description: ok, content: {application/json: {schema: {$ref: "#/components/schemas/example.registry.v1.Namespace"}}}}}
  /registry/v1/regions/{region}/namespaces/{namespace_id}:
    get:
      parameters:
        - {name: region, in: path, required: true, schema: {type: string}}
        - {name: namespace_id, in: path, required: true, schema: {type: string}}
      responses: {"200": {description: ok, content: {application/json: {schema: {$ref: "#/components/schemas/example.registry.v1.Namespace"}}}}}
    delete:
      parameters:
        - {name: region, in: path, required: true, schema: {type: string}}
        - {name: namespace_id, in: path, required: true, schema: {type: string}}
      responses: {"200": {description: ok, content: {application/json: {schema: {$ref: "#/components/schemas/example.registry.v1.Namespace"}}}}}
`

func Test_OpenAPI31_IdentifierTheCloudPicks(t *testing.T) {
	t.Parallel()
	doc, err := Read([]byte(pickedIDDoc), "")
	require.NoError(t, err)
	require.Len(t, doc.Credentials, 1)
	require.Equal(t, "X-Auth-Token", doc.Credentials[0].APIKey.Header)

	c := doc.Find("/registry/v1/regions/{region}/namespaces/{namespace_id}")
	require.NotNil(t, c)
	require.Equal(t, "Namespace", c.Kind)
	s, err := doc.Build("Example", c, []string{"regions"})
	require.NoError(t, err)
	require.True(t, s.ServerAssignedName)
	require.Equal(t, []string{"/properties/id"}, s.PrimaryIdentifier)
	require.Contains(t, s.ReadOnlyProperties, "/properties/id")
	require.Equal(t, &rest.FindAPI{Field: "name", CreatedField: "created_at"}, s.API.Find)
	require.Equal(t, &rest.PagingAPI{PageParam: "page", SizeParam: "page_size", Size: 100}, s.API.Paging)
	require.Equal(t, &rest.StatusAPI{Field: "status", Succeeded: []string{"ready"}, Failed: []string{"error"}}, s.API.Status)
}

// An OpenAPI PATCH is a JSON merge patch only when the spec says so. Otherwise init can't tell whether the API merges
// objects or replaces each field, so it sends each changed field whole, which can't drop a map's other keys.
func Test_OpenAPI_PatchIsAMergePatchOnlyWhenTheSpecSaysSo(t *testing.T) {
	t.Parallel()
	for contentType, want := range map[string]rest.MaskLocation{
		"application/json":             rest.MaskFields,
		"application/merge-patch+json": rest.MaskNone,
	} {
		t.Run(contentType, func(t *testing.T) {
			t.Parallel()
			doc := strings.Replace(openAPIDoc, `    delete:
      responses: {"204": {description: deleted}}`, `    patch:
      requestBody: {content: {`+contentType+`: {schema: {$ref: "#/components/schemas/bucket"}}}}
      responses: {"200": {description: updated, content: {application/json: {schema: {$ref: "#/components/schemas/bucket"}}}}}
    delete:
      responses: {"204": {description: deleted}}`, 1)
			parsed, err := Read([]byte(doc), "Storage")
			require.NoError(t, err)
			s, err := parsed.Build("AWS", parsed.Candidates[0], []string{"projects"})
			require.NoError(t, err)
			require.Equal(t, rest.UpdateAPI{Method: "PATCH", Mask: want}, s.API.Update)
			require.NotContains(t, s.CreateOnlyProperties, "/properties/createdAt")
		})
	}
}

// Scaleway's specs write a map as an object with additionalProperties: true and one placeholder field, <keyName>,
// which holds the values' schema. It is a map, not an object with a field named <keyName>.
func Test_OpenAPI_PlaceholderFieldIsAMap(t *testing.T) {
	t.Parallel()
	doc := strings.Replace(openAPIDoc, `        createdAt: {type: string, readOnly: true}`, `        createdAt: {type: string, readOnly: true}
        environment_variables:
          type: object
          properties:
            <environment_variableKey>: {type: string}
          additionalProperties: true
        tags: {type: object, additionalProperties: true}`, 1)
	parsed, err := Read([]byte(doc), "Storage")
	require.NoError(t, err)
	s, err := parsed.Build("AWS", parsed.Candidates[0], []string{"projects"})
	require.NoError(t, err)
	for _, field := range []string{"environment_variables", "tags"} {
		require.True(t, s.IsMap([]string{field}), field)
		require.False(t, s.HasFields([]string{field}), field)
	}
	require.Equal(t, "string", s.NodeAt([]string{"environment_variables"})["additionalProperties"].(map[string]any)["type"])
}

// secretsDoc has a secret the API creates under a region, and versions under each secret, and a server under a zone.
const secretsDoc = `openapi: 3.0.0
info: {title: Secret Manager API, version: v1}
servers: [{url: "https://api.example.com"}]
paths:
  /secret/v1/regions/{region}/secrets:
    post:
      requestBody: {content: {application/json: {schema: {$ref: "#/components/schemas/Secret"}}}}
      responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/Secret"}}}}}
  /secret/v1/regions/{region}/secrets/{secret_id}:
    get: {responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/Secret"}}}}}}
    delete: {responses: {"204": {description: ok}}}
  /secret/v1/regions/{region}/secrets/{secret_id}/versions:
    post:
      requestBody: {content: {application/json: {schema: {$ref: "#/components/schemas/Version"}}}}
      responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/Version"}}}}}
  /secret/v1/regions/{region}/secrets/{secret_id}/versions/{revision}:
    get: {responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/Version"}}}}}}
    delete: {responses: {"204": {description: ok}}}
  /secret/v1/regions/{region}/secrets/{secret_id}/tags/{tag}:
    get: {responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/Tag"}}}}}}
    put:
      requestBody: {content: {application/json: {schema: {$ref: "#/components/schemas/Tag"}}}}
      responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/Tag"}}}}}
    delete: {responses: {"204": {description: ok}}}
  /secret/v1/zones/{zone}/servers:
    post:
      requestBody: {content: {application/json: {schema: {$ref: "#/components/schemas/Server"}}}}
      responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/GetServerResponse"}}}}}
  /secret/v1/zones/{zone}/servers/{server_id}:
    get: {responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/GetServerResponse"}}}}}}
    delete: {responses: {"204": {description: ok}}}
components:
  schemas:
    Secret: {type: object, properties: {id: {type: string}, name: {type: string}}}
    Version: {type: object, properties: {revision: {type: string}}}
    Tag: {type: object, properties: {tag: {type: string}}}
    Server: {type: object, properties: {id: {type: string}, name: {type: string}}}
    GetServerResponse: {type: object, properties: {server: {$ref: "#/components/schemas/Server"}}}
`

// A segment the API creates resources in, such as secrets, isn't a scope segment, even when more of a spec's paths go
// through it than through anything else.
func Test_InferScope_SkipsResources(t *testing.T) {
	t.Parallel()
	doc, err := Read([]byte(secretsDoc), "")
	require.NoError(t, err)
	require.Equal(t, []string{"regions"}, InferScope([]*Document{doc}))

	// A segment nothing creates, such as locations, still is one.
	gcp, err := Read([]byte(discoveryDocWithLocations), "")
	require.NoError(t, err)
	require.Equal(t, []string{"projects", "locations"}, InferScope([]*Document{gcp}))
}

// A get that returns a wrapper of one field, such as GetServerResponse {server: Server}, is the resource in that field.
func Test_OpenAPI_UnwrapsAResponse(t *testing.T) {
	t.Parallel()
	doc, err := Read([]byte(secretsDoc), "")
	require.NoError(t, err)
	c := doc.Find("/secret/v1/zones/{zone}/servers/{server_id}")
	require.NotNil(t, c)
	require.Equal(t, "Server", c.Kind)
	s, err := doc.Build("Example", c, []string{"regions"})
	require.NoError(t, err)
	require.Equal(t, "server", s.API.ResponseField)
	require.Contains(t, s.Properties, "zone", "a zone outside the scope is a property the template sets")
}

const discoveryDocWithLocations = `{
  "discoveryVersion": "v1", "title": "Key API", "rootUrl": "https://keys.googleapis.com/", "servicePath": "",
  "resources": {"projects": {"resources": {
    "locations": {"methods": {
      "get": {"httpMethod": "GET", "path": "v1/projects/{project}/locations/{location}", "parameters": {"project": {"location": "path"}, "location": {"location": "path"}}, "response": {"$ref": "Location"}}
    }, "resources": {
      "keyRings": {"methods": {
        "get":    {"httpMethod": "GET",  "path": "v1/projects/{project}/locations/{location}/keyRings/{keyRing}", "parameters": {"project": {"location": "path"}, "location": {"location": "path"}, "keyRing": {"location": "path"}}, "response": {"$ref": "KeyRing"}},
        "create": {"httpMethod": "POST", "path": "v1/projects/{project}/locations/{location}/keyRings", "parameters": {"project": {"location": "path"}, "location": {"location": "path"}}, "request": {"$ref": "KeyRing"}, "response": {"$ref": "KeyRing"}},
        "delete": {"httpMethod": "DELETE", "path": "v1/projects/{project}/locations/{location}/keyRings/{keyRing}", "parameters": {"project": {"location": "path"}, "location": {"location": "path"}, "keyRing": {"location": "path"}}, "response": {"$ref": "Empty"}}
      }, "resources": {
        "keys": {"methods": {
          "get":    {"httpMethod": "GET",  "path": "v1/projects/{project}/locations/{location}/keyRings/{keyRing}/keys/{key}", "parameters": {"project": {"location": "path"}, "location": {"location": "path"}, "keyRing": {"location": "path"}, "key": {"location": "path"}}, "response": {"$ref": "Key"}},
          "create": {"httpMethod": "POST", "path": "v1/projects/{project}/locations/{location}/keyRings/{keyRing}/keys", "parameters": {"project": {"location": "path"}, "location": {"location": "path"}, "keyRing": {"location": "path"}}, "request": {"$ref": "Key"}, "response": {"$ref": "Key"}},
          "delete": {"httpMethod": "DELETE", "path": "v1/projects/{project}/locations/{location}/keyRings/{keyRing}/keys/{key}", "parameters": {"project": {"location": "path"}, "location": {"location": "path"}, "keyRing": {"location": "path"}, "key": {"location": "path"}}, "response": {"$ref": "Empty"}}
        }}
      }}
    }}
  }}},
  "schemas": {
    "Location": {"id": "Location", "type": "object", "properties": {"name": {"type": "string"}}},
    "KeyRing": {"id": "KeyRing", "type": "object", "properties": {"name": {"type": "string"}}},
    "Key": {"id": "Key", "type": "object", "properties": {"name": {"type": "string"}}},
    "Empty": {"id": "Empty", "type": "object", "properties": {}}
  }
}`

// twinDoc keeps documents under a twin, which nothing creates and no other spec uses.
const twinDoc = `openapi: 3.0.0
info: {title: Hub API, version: v1}
servers: [{url: "https://api.example.com"}]
paths:
  /hub/v1/regions/{region}/twins/{twin_id}/documents/{document_name}:
    get: {responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/Document"}}}}}}
    put:
      requestBody: {content: {application/json: {schema: {$ref: "#/components/schemas/Document"}}}}
      responses: {"200": {content: {application/json: {schema: {$ref: "#/components/schemas/Document"}}}}}
    delete: {responses: {"204": {description: ok}}}
components:
  schemas:
    Document: {type: object, properties: {document_name: {type: string}}}
`

// With several specs, a scope segment after the first must be one more than one spec uses, such as locations. A
// segment of one spec, such as twins, is that spec's own, so it isn't the cloud's scope.
func Test_InferScope_SharedSegments(t *testing.T) {
	t.Parallel()
	secrets, err := Read([]byte(secretsDoc), "")
	require.NoError(t, err)
	twins, err := Read([]byte(twinDoc), "")
	require.NoError(t, err)
	require.Equal(t, []string{"regions"}, InferScope([]*Document{secrets, twins}))
	require.Equal(t, []string{"regions", "twins"}, InferScope([]*Document{twins}), "one spec has nothing to share with")
}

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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/plugin/rest"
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

	_, err = doc.Build("GCP", doc.Find("caches"), []string{"projects"})
	require.ErrorContains(t, err, "the API has no delete")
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

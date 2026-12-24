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

// Package schema is the Radius schema of a GCP resource type, as the generator writes it: what UCP needs to create,
// read, update and delete the type through Google's REST APIs, and what the Bicep types are generated from.
//
// The JSON shape is the one UCP loads (pkg/cloudprovider/sdk/rest.Schema in Radius): CloudFormation-like fields, with
// createOnlyProperties, readOnlyProperties, writeOnlyProperties and primaryIdentifier as JSON Pointers rooted at
// /properties, with * for array items and map values, plus an "api" block. The types here mirror that shape field
// for field, so the generator doesn't import Radius and can move to its own repository.
package schema

// Schema is the Radius schema of one GCP resource type.
type Schema struct {
	// TypeName is the Radius type name, such as GCP.PubSub/Topic.
	TypeName string `json:"typeName"`

	// Description says what the resource is.
	Description string `json:"description,omitempty"`

	// Properties holds the resource's properties, in the REST API's JSON shape.
	Properties map[string]*Property `json:"properties"`

	// Definitions holds the object schemas that properties reference with $ref, such as #/definitions/PushConfig.
	Definitions map[string]*Property `json:"definitions,omitempty"`

	// Required lists the top-level properties a template must set.
	Required []string `json:"required,omitempty"`

	// PrimaryIdentifier lists the properties that name the resource in its scope. It is /properties/name.
	PrimaryIdentifier []string `json:"primaryIdentifier"`

	// ReadOnlyProperties are set by GCP. A template can read them but not set them.
	ReadOnlyProperties []string `json:"readOnlyProperties,omitempty"`

	// CreateOnlyProperties can only be set when the resource is created.
	CreateOnlyProperties []string `json:"createOnlyProperties,omitempty"`

	// WriteOnlyProperties are sent to GCP but not returned when the resource is read, such as input-only fields.
	WriteOnlyProperties []string `json:"writeOnlyProperties,omitempty"`

	// PropertyTransform maps a property's JSON Pointer to an expression that turns the template's value into the form
	// GCP returns, as in CloudFormation schemas, such as "$uppercase(location)".
	PropertyTransform map[string]string `json:"propertyTransform,omitempty"`

	// ServerAssignedName is true when GCP picks the resource's name on create.
	ServerAssignedName bool `json:"serverAssignedName,omitempty"`

	// Metadata holds how Radius treats the type.
	Metadata Metadata `json:"metadata,omitempty"`

	// API holds how to call the type's REST API.
	API API `json:"api"`
}

// Property is a JSON Schema for one property, with the keywords the generator emits.
type Property struct {
	Ref                  string               `json:"$ref,omitempty"`
	Type                 string               `json:"type,omitempty"`
	Format               string               `json:"format,omitempty"`
	Description          string               `json:"description,omitempty"`
	Enum                 []string             `json:"enum,omitempty"`
	Pattern              string               `json:"pattern,omitempty"`
	Minimum              string               `json:"minimum,omitempty"`
	Maximum              string               `json:"maximum,omitempty"`
	Properties           map[string]*Property `json:"properties,omitempty"`
	AdditionalProperties *Property            `json:"additionalProperties,omitempty"`
	Items                *Property            `json:"items,omitempty"`
	Required             []string             `json:"required,omitempty"`
	Deprecated           bool                 `json:"deprecated,omitempty"`

	// InsertionOrder false marks an array whose order GCP doesn't keep, so UCP compares it ignoring order.
	InsertionOrder *bool `json:"insertionOrder,omitempty"`
}

// IdentityScope is how far a resource name reaches in GCP.
type IdentityScope string

const (
	// IdentityScopeFull means a name is unique in the request's full scope, a project and location. It is the default.
	IdentityScopeFull IdentityScope = ""

	// IdentityScopeProject means a name is unique in a whole project, across locations, such as a Pub/Sub topic.
	IdentityScopeProject IdentityScope = "project"
)

// OnDelete is what deleting a resource of the type does. Empty means delete.
type OnDelete string

// Valid OnDelete values.
const (
	OnDeleteDelete  OnDelete = "delete"
	OnDeleteReset   OnDelete = "reset"
	OnDeleteNothing OnDelete = "nothing"
	OnDeleteReject  OnDelete = "reject"
	OnDeleteLeave   OnDelete = "leave"
)

// Metadata is what a type declares that the API's own schema has no field for.
type Metadata struct {
	IdentityScope IdentityScope `json:"identityScope,omitempty"`
	OnDelete      OnDelete      `json:"onDelete,omitempty"`
}

// API is how to call a type's REST API. Paths are templates with {project} and {location}, from the UCP scope, and
// {name}, the resource's ID in properties.name.
type API struct {
	// Host is the API's host, such as pubsub.googleapis.com. It may hold {location} for a regional host.
	Host string `json:"host"`

	// BasePath is the path prefix of every call, such as v1 or storage/v1.
	BasePath string `json:"basePath"`

	// ResourcePath is the path of one resource relative to BasePath, such as projects/{project}/topics/{name}. Read,
	// update and delete use it.
	ResourcePath string `json:"resourcePath"`

	// CollectionPath is the path of the type's collection relative to BasePath. A create on the collection and List
	// use it.
	CollectionPath string `json:"collectionPath,omitempty"`

	// FullName is true when the API's name field holds the full resource path, such as projects/p/topics/t. UCP then
	// keeps the ID in properties.name and the full path in the read-only properties.id.
	FullName bool `json:"fullName,omitempty"`

	Create CreateAPI `json:"create,omitempty"`
	Update UpdateAPI `json:"update,omitempty"`

	// Operation is how the API reports a call that takes time.
	Operation OperationStyle `json:"operation,omitempty"`

	// WaitAfterCreate is how long after a create a read may still miss the resource, as a Go duration such as 60s.
	WaitAfterCreate string `json:"waitAfterCreate,omitempty"`

	// ListField is the field of a list response that holds the resources, such as items or topics.
	ListField string `json:"listField,omitempty"`
}

// CreateTarget is where a create call goes.
type CreateTarget string

const (
	// CreateOnCollection sends the create to CollectionPath, as AIP-133 says.
	CreateOnCollection CreateTarget = "collection"

	// CreateOnResource sends the create to ResourcePath, such as Pub/Sub's PUT v1/projects/p/topics/t.
	CreateOnResource CreateTarget = "resource"
)

// CreateAPI says how a create is sent.
type CreateAPI struct {
	// Method is the HTTP method, POST or PUT.
	Method string `json:"method,omitempty"`

	// Target is where the create goes.
	Target CreateTarget `json:"target,omitempty"`

	// IDParam is the query parameter that carries the ID on a create on the collection, such as repositoryId. Empty
	// means the ID goes in the body's name field.
	IDParam string `json:"idParam,omitempty"`

	// Query are more query parameters of the create and of List, such as {"project": "{project}"}.
	Query map[string]string `json:"query,omitempty"`
}

// MaskLocation is where an update sends its field mask.
type MaskLocation string

const (
	// MaskInQuery sends the mask as the updateMask query parameter, as AIP-134 says.
	MaskInQuery MaskLocation = "query"

	// MaskInBody sends the mask in the request body next to the resource, such as Pub/Sub's {topic, updateMask}.
	MaskInBody MaskLocation = "body"

	// MaskNone sends no mask: the API patches the fields the body sets, such as Cloud Storage.
	MaskNone MaskLocation = "none"
)

// UpdateAPI says how an update is sent.
type UpdateAPI struct {
	// Method is the HTTP method, such as PATCH.
	Method string `json:"method,omitempty"`

	// Mask is where the update sends its field mask.
	Mask MaskLocation `json:"mask,omitempty"`

	// BodyField, when set, wraps the resource in the request body under this field, such as topic.
	BodyField string `json:"bodyField,omitempty"`
}

// OperationStyle is how an API reports a call that takes time.
type OperationStyle string

const (
	// OperationNone means every call finishes before it returns.
	OperationNone OperationStyle = "none"

	// OperationLongRunning means a call may return a google.longrunning.Operation to poll until done.
	OperationLongRunning OperationStyle = "longrunning"
)

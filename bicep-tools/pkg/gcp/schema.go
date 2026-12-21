// Package gcp generates Radius resource schemas and Bicep types for GCP resources
// from Magic Modules (MMv1) resource definitions.
package gcp

// Schema is the Radius resource schema of a GCP type. Its JSON form matches
// cloudresource.Schema in UCP, so a generated file can be loaded by UCP as is.
// Lifecycle lists use JSON Pointers rooted at /properties, where `*` steps into
// array items or map values.
type Schema struct {
	TypeName             string                 `json:"typeName"`
	APIVersion           string                 `json:"apiVersion"`
	Properties           map[string]*JSONSchema `json:"properties"`
	Required             []string               `json:"required,omitempty"`
	CreateOnlyProperties []string               `json:"createOnlyProperties,omitempty"`
	ReadOnlyProperties   []string               `json:"readOnlyProperties,omitempty"`
	WriteOnlyProperties  []string               `json:"writeOnlyProperties,omitempty"`
	PrimaryIdentifier    []string               `json:"primaryIdentifier"`
	ServerAssignedName   bool                   `json:"serverAssignedName,omitempty"`
	API                  *RESTAPI               `json:"api,omitempty"`
}

// RESTAPI describes how UCP calls the GCP REST API for a type. Paths are relative
// to BaseURL and use the variables {project}, {location} and {name}.
type RESTAPI struct {
	BaseURL          string `json:"baseUrl"`
	CreateMethod     string `json:"createMethod"`
	CreatePath       string `json:"createPath"`
	GetPath          string `json:"getPath"`
	PatchPath        string `json:"patchPath,omitempty"`
	DeletePath       string `json:"deletePath"`
	ListPath         string `json:"listPath,omitempty"`
	ListField        string `json:"listField,omitempty"`
	IDQueryParameter string `json:"idQueryParameter,omitempty"`
	ProjectQuery     string `json:"projectQueryParameter,omitempty"`
	UpdateMaskQuery  string `json:"updateMaskQueryParameter,omitempty"`
	LROStyle         string `json:"lroStyle,omitempty"`
}

// LROStyleLongRunning marks an API that returns a google.longrunning.Operation.
const LROStyleLongRunning = "google.longrunning"

// JSONSchema is the subset of JSON Schema that the generator emits.
type JSONSchema struct {
	Type                 string                 `json:"type,omitempty"`
	Description          string                 `json:"description,omitempty"`
	Format               string                 `json:"format,omitempty"`
	Enum                 []string               `json:"enum,omitempty"`
	Items                *JSONSchema            `json:"items,omitempty"`
	Properties           map[string]*JSONSchema `json:"properties,omitempty"`
	Required             []string               `json:"required,omitempty"`
	AdditionalProperties *JSONSchema            `json:"additionalProperties,omitempty"`
}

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

// Package protocol is version 1 of the Cloud Provider Protocol: how UCP calls a cloud provider plugin, a separate
// process that translates calls to one cloud's API. The protocol carries cloudresource.Handler: UCP keeps records,
// ownership, the async worker, recovery, and comparison, and the plugin only reads and changes the cloud.
//
// The wire format is gRPC with a JSON codec (content-subtype "json"), so a plugin in any language with a gRPC library
// can serve it without generated code. Every response carries its error in Error, so a plugin reports how much of a
// failed call the cloud applied (cloudresource.Failure) without losing detail in a gRPC status. A gRPC status error
// means the call didn't reach the plugin, or the plugin failed, and UCP treats it as an outcome it can't tell.
package protocol

import (
	"encoding/json"
	"time"
)

// Version is the protocol version this package speaks. A plugin returns the version it speaks in DescribeResponse,
// and UCP refuses a plugin whose version it doesn't speak.
const Version = "v1"

// ServiceName is the gRPC service name.
const ServiceName = "radius.cloudprovider.v1.CloudProvider"

// DescribeRequest asks a plugin what it serves.
type DescribeRequest struct {
	// ProtocolVersion is the version UCP speaks.
	ProtocolVersion string `json:"protocolVersion"`
}

// DescribeResponse is what a plugin serves: its plane and its types.
type DescribeResponse struct {
	ProtocolVersion string     `json:"protocolVersion"`
	Plane           Plane      `json:"plane"`
	Types           []TypeInfo `json:"types"`
}

// Plane describes the cloud's plane.
type Plane struct {
	// Type is the plane type, the segment after /planes, such as stackit.
	Type string `json:"type"`

	// DisplayName is how messages name the cloud, such as STACKIT.
	DisplayName string `json:"displayName"`

	// ScopeSegments are the scope segment types after the plane, in order, such as projects and regions.
	ScopeSegments []string `json:"scopeSegments"`

	// CredentialKinds are the kinds of credential the plugin accepts, such as serviceAccountKey. UCP stores a
	// credential of one of these kinds and sends it on every call.
	CredentialKinds []string `json:"credentialKinds,omitempty"`

	// ConsoleURL is a template of the link to a resource in the cloud's console, with {type}, {identifier}, and the
	// scope's values by singular segment type, such as {project}.
	ConsoleURL string `json:"consoleURL,omitempty"`

	// Terraform is how a Terraform Recipe configures the cloud's Terraform provider, or nil.
	Terraform *Terraform `json:"terraform,omitempty"`
}

// Terraform maps an environment's scope and the plane's credential to the cloud's Terraform provider block.
type Terraform struct {
	// Source is the provider's registry source, such as stackitcloud/stackit. Its last segment is the provider's
	// name in a Recipe's required_providers.
	Source string `json:"source"`

	// Version is the provider's version constraint.
	Version string `json:"version,omitempty"`

	// Config is the provider block, with values as templates of {scope.<segment>} and {credential.<field>}.
	Config map[string]string `json:"config"`
}

// TypeInfo is one resource type a plugin serves.
type TypeInfo struct {
	// Schema is the type's cloudresource.Schema in JSON.
	Schema json.RawMessage `json:"schema"`

	// Options are the handler's cloudresource.Options.
	Options Options `json:"options"`

	// Capabilities are the optional calls the type implements.
	Capabilities Capabilities `json:"capabilities,omitempty"`
}

// Options mirror cloudresource.Options. Durations are Go durations, such as 30m.
type Options struct {
	List             int    `json:"list,omitempty"`
	Recovery         int    `json:"recovery,omitempty"`
	CreateTimeout    string `json:"createTimeout,omitempty"`
	UpdateTimeout    string `json:"updateTimeout,omitempty"`
	DeleteTimeout    string `json:"deleteTimeout,omitempty"`
	CreateVisibility string `json:"createVisibility,omitempty"`
}

// Capabilities are the optional calls of a type: cloudresource.Validator, Resetter, and Finder.
type Capabilities struct {
	Validate bool `json:"validate,omitempty"`
	Reset    bool `json:"reset,omitempty"`
	Find     bool `json:"find,omitempty"`
}

// Segment is one scope segment, such as projects/p.
type Segment struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// Scope mirrors cloudresource.Scope.
type Scope struct {
	PlaneType string    `json:"planeType"`
	PlaneName string    `json:"planeName"`
	Segments  []Segment `json:"segments,omitempty"`
}

// Credential is the credential UCP stores for the plane, sent on every call so the plugin keeps no state. It is nil
// when no credential is registered, and the plugin then uses its own ambient identity, if it has one.
type Credential struct {
	Kind string            `json:"kind"`
	Data map[string]string `json:"data,omitempty"`
}

// Target is what every resource call names: the type, the scope, and the credential to call the cloud with.
type Target struct {
	TypeName   string      `json:"typeName"`
	Scope      Scope       `json:"scope"`
	Credential *Credential `json:"credential,omitempty"`
}

// GetTypeName returns the type the call names.
func (t Target) GetTypeName() string { return t.TypeName }

// ErrorKind is the kind of an Error.
type ErrorKind string

const (
	// ErrorNotFound is cloudresource.ErrNotFound.
	ErrorNotFound ErrorKind = "notFound"

	// ErrorNotReady is a *cloudresource.NotReady.
	ErrorNotReady ErrorKind = "notReady"

	// ErrorFailure is a *cloudresource.Failure.
	ErrorFailure ErrorKind = "failure"

	// ErrorOther is any other error, which UCP takes as an outcome it can't tell.
	ErrorOther ErrorKind = "other"
)

// Error is the error of a call.
type Error struct {
	Kind    ErrorKind `json:"kind"`
	Message string    `json:"message"`

	// ClientError, Conflict, Throttled, and Outcome are a Failure's fields.
	ClientError bool `json:"clientError,omitempty"`
	Conflict    bool `json:"conflict,omitempty"`
	Throttled   bool `json:"throttled,omitempty"`
	Outcome     int  `json:"outcome,omitempty"`
}

// ReadRequest is cloudresource.Handler.Read.
type ReadRequest struct {
	Target
	Identifier string `json:"identifier"`
}

// ReadResponse is what Read returns.
type ReadResponse struct {
	Properties map[string]any `json:"properties,omitempty"`
	Error      *Error         `json:"error,omitempty"`
}

// CreateRequest is cloudresource.Handler.Create.
type CreateRequest struct {
	Target
	Identifier  string         `json:"identifier,omitempty"`
	Properties  map[string]any `json:"properties"`
	ClientToken string         `json:"clientToken,omitempty"`
	FromRecord  bool           `json:"fromRecord,omitempty"`
}

// UpdateRequest is cloudresource.Handler.Update. Patch is a JSON Patch (RFC 6902).
type UpdateRequest struct {
	Target
	Identifier string          `json:"identifier"`
	Current    map[string]any  `json:"current"`
	Desired    map[string]any  `json:"desired"`
	Patch      json.RawMessage `json:"patch"`
	Token      string          `json:"token,omitempty"`
}

// IdentifierRequest is cloudresource.Handler.Delete and cloudresource.Resetter.Reset.
type IdentifierRequest struct {
	Target
	Identifier string `json:"identifier"`
}

// StartedResponse is what a start call returns.
type StartedResponse struct {
	Identifier string `json:"identifier,omitempty"`
	Token      string `json:"token,omitempty"`
	Error      *Error `json:"error,omitempty"`
}

// ListRequest is cloudresource.Handler.List.
type ListRequest struct {
	Target
}

// Resource is a resource List returns.
type Resource struct {
	Identifier string         `json:"identifier"`
	Properties map[string]any `json:"properties"`
}

// ListResponse is what List returns.
type ListResponse struct {
	Resources []Resource `json:"resources,omitempty"`
	Error     *Error     `json:"error,omitempty"`
}

// ProgressRequest is cloudresource.Handler.Progress.
type ProgressRequest struct {
	Target
	Identifier string    `json:"identifier,omitempty"`
	Operation  string    `json:"operation"`
	Token      string    `json:"token,omitempty"`
	Since      time.Time `json:"since"`
}

// ProgressResponse is what Progress returns. Failure is set when a finished operation failed.
type ProgressResponse struct {
	Done       bool   `json:"done,omitempty"`
	Failure    *Error `json:"failure,omitempty"`
	Identifier string `json:"identifier,omitempty"`
	State      string `json:"state,omitempty"`
	Waiting    string `json:"waiting,omitempty"`
	Error      *Error `json:"error,omitempty"`
}

// ValidateRequest is cloudresource.Validator.Validate.
type ValidateRequest struct {
	TypeName   string         `json:"typeName"`
	Properties map[string]any `json:"properties"`
}

// ErrorResponse is the response of a call that returns only an error.
type ErrorResponse struct {
	Error *Error `json:"error,omitempty"`
}

// FindResponse is what cloudresource.Finder.Find returns.
type FindResponse struct {
	Identifier string `json:"identifier,omitempty"`
	Error      *Error `json:"error,omitempty"`
}

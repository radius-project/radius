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

package cloudresource

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
)

// Schema is UCP's model of a cloud resource type: what UCP needs to compare a deploy with the cloud and with the last
// deploy, whatever the cloud's own schema format. Property paths are JSON Pointers into the resource, such as
// /properties/name or /properties/labels/team, as in CloudFormation schemas, so an AWS schema maps onto it unchanged.
//
// A plugin's schema file holds these fields plus a block of its own, such as the REST handler's "api" block (see
// pkg/plugin/rest.Schema).
type Schema struct {
	// TypeName is the Radius type, such as GCP.Storage/Bucket.
	TypeName string `json:"typeName"`

	// Description describes the type.
	Description string `json:"description,omitempty"`

	// Properties are the JSON Schemas of the top-level properties, by name.
	Properties map[string]any `json:"properties"`

	// Definitions are JSON Schemas that Properties reference with $ref.
	Definitions map[string]any `json:"definitions,omitempty"`

	// Required are the top-level properties a template must set.
	Required []string `json:"required,omitempty"`

	// PrimaryIdentifier are the properties whose values, joined with "|", name one resource in the cloud. For GCP it
	// is the resource's ID, /properties/name.
	PrimaryIdentifier []string `json:"primaryIdentifier"`

	// ReadOnlyProperties are set by the cloud only, such as a Pub/Sub topic's full name in /properties/id. UCP drops
	// them from a template and never sends them.
	ReadOnlyProperties []string `json:"readOnlyProperties,omitempty"`

	// CreateOnlyProperties can be set only when the resource is created. A deploy that changes one fails with 400.
	CreateOnlyProperties []string `json:"createOnlyProperties,omitempty"`

	// WriteOnlyProperties are never returned by the cloud, such as passwords. UCP never stores them, and compares them
	// by keyed fingerprints (see FingerprintKey).
	WriteOnlyProperties []string `json:"writeOnlyProperties,omitempty"`

	// RadiusOnlyProperties are settings that only Radius reads, such as allowStoppingForUpdate of a VM: the template's way
	// to ask for something risky. They are top-level. UCP keeps them on the record, never sends them to the cloud, and
	// never counts them as a change. Handlers read them with RadiusOnly.
	RadiusOnlyProperties []string `json:"radiusOnlyProperties,omitempty"`

	// ReferenceProperties name other resources, in a form the cloud may return longer than the template wrote it, such as
	// https://www.googleapis.com/compute/v1/projects/p/global/networks/n for projects/p/global/networks/n. Two forms of
	// the same reference aren't a change.
	ReferenceProperties []string `json:"referenceProperties,omitempty"`

	// PropertyTransform maps a property's JSON Pointer to an expression that turns the template's value into the form
	// the cloud returns, as in CloudFormation schemas, such as "$uppercase(location)" for a bucket location the cloud
	// returns in upper case. Only $lowercase, $uppercase, $join, and $string are supported (see pkg/ucp/cloudresource/propertypatch).
	PropertyTransform map[string]string `json:"propertyTransform,omitempty"`

	// AutoIncreasedProperties are numbers the cloud may raise by itself, such as a Cloud SQL disk that grows when it
	// fills up. A template value below the cloud's is then not a change, so UCP doesn't try to shrink it. A value above
	// it is.
	AutoIncreasedProperties []string `json:"autoIncreasedProperties,omitempty"`

	// ServerAssignedName is true when the cloud assigns the identifier on create, such as a Monitoring alert policy.
	// UCP saves the identifier on the record once the create returns it.
	ServerAssignedName bool `json:"serverAssignedName,omitempty"`

	// Defaults are values of properties a template may leave out, by JSON Pointer: a placeholder of the scope, such as
	// {location} for the environment's location, or a fixed value, such as global. UCP fills them in before it does
	// anything else with the template, so they can be part of the identifier.
	Defaults map[string]string `json:"defaults,omitempty"`

	// Metadata says what the cloud's schema has no field for.
	Metadata Metadata `json:"metadata,omitempty"`
}

// WithDefaults returns the properties with Defaults for the top-level ones that aren't set.
func (s *Schema) WithDefaults(properties map[string]any, scope Scope) map[string]any {
	if len(s.Defaults) == 0 {
		return properties
	}
	pairs := []string{}
	for _, segment := range scope.Segments {
		pairs = append(pairs, "{"+strings.TrimSuffix(segment.Type, "s")+"}", segment.Name)
	}
	fill := strings.NewReplacer(pairs...)
	out := map[string]any{}
	for k, v := range properties {
		out[k] = v
	}
	for pointer, value := range s.Defaults {
		name := strings.TrimPrefix(pointer, "/properties/")
		if v, ok := out[name]; !ok || v == nil {
			out[name] = fill.Replace(value)
		}
	}
	return out
}

// IdentityScope is how far a type's identity reaches: an identifier names one resource in the whole scope. Its value
// is a scope segment type in the singular, such as project or location for GCP, or account or region for AWS. UCP
// searches every record of the type under that segment for another alias that holds an identifier.
type IdentityScope string

const (
	// IdentityScopeFull means an identifier names one resource in the request's full scope, such as a GCP project and
	// location. It is the default.
	IdentityScopeFull IdentityScope = ""

	// IdentityScopeProject means an identifier names one resource in a GCP project, across locations, such as a Pub/Sub
	// topic or a bucket.
	IdentityScopeProject IdentityScope = "project"

	// IdentityScopePlane means an identifier names one resource in the whole plane, such as an organization's role or a
	// bucket, whose name is global.
	IdentityScopePlane IdentityScope = "plane"
)

// SegmentType returns the scope segment type the identity scope names, such as projects, or "" for the full scope.
func (s IdentityScope) SegmentType() string {
	if s == IdentityScopeFull || s == IdentityScopePlane {
		return ""
	}
	return string(s) + "s"
}

// OnDelete is what deleting a resource of a type does.
type OnDelete string

const (
	// OnDeleteDelete deletes the resource in the cloud and removes its record. It is the default.
	OnDeleteDelete OnDelete = "delete"

	// OnDeleteReset sets the resource, a setting, back to the cloud's default with the handler's Resetter, and removes
	// its record.
	OnDeleteReset OnDelete = "reset"

	// OnDeleteNothing calls nothing in the cloud and removes the record.
	OnDeleteNothing OnDelete = "nothing"

	// OnDeleteReject fails the delete with 400 and changes nothing while the resource exists.
	OnDeleteReject OnDelete = "reject"

	// OnDeleteLeave calls nothing in the cloud and keeps the record.
	OnDeleteLeave OnDelete = "leave"
)

// Metadata is what a type declares that the cloud's schema has no field for.
type Metadata struct {
	// IdentityScope is how far the type's identity reaches.
	IdentityScope IdentityScope `json:"identityScope,omitempty"`

	// OnDelete is what deleting a resource of the type does. Empty means OnDeleteDelete.
	OnDelete OnDelete `json:"onDelete,omitempty"`
}

// Validate checks that the schema is complete: a type name, a primary identifier, and paths that are JSON Pointers
// under /properties.
func (s *Schema) Validate() error {
	if s.TypeName == "" {
		return fmt.Errorf("the schema has no typeName")
	}
	if len(s.PrimaryIdentifier) == 0 {
		return fmt.Errorf("the schema of %s has no primaryIdentifier", s.TypeName)
	}
	for pointer := range s.Defaults {
		if name, ok := strings.CutPrefix(pointer, "/properties/"); !ok || name == "" || strings.Contains(name, "/") {
			return fmt.Errorf("the schema of %s has a default for %q, which is not a top-level property", s.TypeName, pointer)
		}
	}
	for _, pointer := range s.RadiusOnlyProperties {
		if name, ok := strings.CutPrefix(pointer, "/properties/"); !ok || s.Properties[name] == nil {
			return fmt.Errorf("the schema of %s has the Radius-only property %q, which is not a top-level property", s.TypeName, pointer)
		}
	}
	for _, list := range [][]string{s.PrimaryIdentifier, s.ReadOnlyProperties, s.CreateOnlyProperties, s.WriteOnlyProperties, s.ReferenceProperties} {
		for _, p := range list {
			if !strings.HasPrefix(p, "/properties/") {
				return fmt.Errorf("the schema of %s has the path %q, which is not under /properties/", s.TypeName, p)
			}
		}
	}
	switch s.Metadata.OnDelete {
	case "", OnDeleteDelete, OnDeleteReset, OnDeleteNothing, OnDeleteReject, OnDeleteLeave:
	default:
		return fmt.Errorf("the schema of %s has the unknown onDelete %q", s.TypeName, s.Metadata.OnDelete)
	}
	return nil
}

// OnDeleteAction returns what deleting a resource of the type does.
func (s *Schema) OnDeleteAction() OnDelete {
	if s.Metadata.OnDelete == "" {
		return OnDeleteDelete
	}
	return s.Metadata.OnDelete
}

// ReadOnlyPaths returns the read-only paths relative to the properties object, such as labels/team, as
// propertypatch.FlattenProperties keys them. CreateOnlyPaths and WriteOnlyPaths do the same for theirs.
func (s *Schema) ReadOnlyPaths() []string { return propertypatch.PropertyPaths(s.ReadOnlyProperties) }

// AutoIncreasedPaths returns the auto-increased paths relative to the properties object.
func (s *Schema) AutoIncreasedPaths() []string {
	return propertypatch.PropertyPaths(s.AutoIncreasedProperties)
}

// CreateOnlyPaths returns the create-only paths relative to the properties object.
func (s *Schema) CreateOnlyPaths() []string {
	return propertypatch.PropertyPaths(s.CreateOnlyProperties)
}

// ReferencePaths returns the reference paths relative to the properties object.
func (s *Schema) ReferencePaths() []string {
	return propertypatch.PropertyPaths(s.ReferenceProperties)
}

// WriteOnlyPaths returns the write-only paths relative to the properties object.
func (s *Schema) WriteOnlyPaths() []string { return propertypatch.PropertyPaths(s.WriteOnlyProperties) }

// radiusOnly returns the values of the Radius-only properties that are set.
func (s *Schema) radiusOnly(properties map[string]any) map[string]any {
	out := map[string]any{}
	for _, name := range s.RadiusOnlyPaths() {
		if value, ok := properties[name]; ok && value != nil {
			out[name] = value
		}
	}
	return out
}

// RadiusOnlyPaths returns the Radius-only paths relative to the properties object.
func (s *Schema) RadiusOnlyPaths() []string {
	return propertypatch.PropertyPaths(s.RadiusOnlyProperties)
}

// Identifier returns the primary identifier the properties give: the values of the primary identifier properties
// joined with "|". It returns "" when the properties don't set all of them, and an error when one is not a string or
// a number.
func (s *Schema) Identifier(properties map[string]any) (string, error) {
	values := []string{}
	for _, path := range propertypatch.PropertyPaths(s.PrimaryIdentifier) {
		value, ok := valueAt(properties, propertypatch.PathSegments(path))
		if !ok || value == nil {
			return "", nil
		}
		switch v := value.(type) {
		case string:
			if v == "" {
				return "", nil
			}
			values = append(values, v)
		case float64, int, int64, json.Number:
			values = append(values, fmt.Sprint(v))
		default:
			return "", fmt.Errorf("the identifier property %s of %s must be a string", path, s.TypeName)
		}
	}
	return strings.Join(values, "|"), nil
}

// patchSchema returns the schema in the JSON form awsoperations reads.
func (s *Schema) patchSchema() ([]byte, error) {
	return json.Marshal(s)
}

func valueAt(obj map[string]any, segments []string) (any, bool) {
	var current any = obj
	for _, segment := range segments {
		m, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = m[segment]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

// HasFields reports whether the property at segments is an object with fields of its own, and not a map such as labels.
func (s *Schema) HasFields(segments []string) bool {
	properties, _ := s.nodeAt(segments)["properties"].(map[string]any)
	return len(properties) > 0
}

// IsMap reports whether the property at segments is a map, such as labels.
func (s *Schema) IsMap(segments []string) bool {
	return s.nodeAt(segments)["additionalProperties"] != nil
}

// NodeAt returns the JSON Schema of the property at segments, with references resolved, or nil when there is none.
func (s *Schema) NodeAt(segments []string) map[string]any {
	return s.nodeAt(segments)
}

// nodeAt returns the schema of the property at segments, or nil when the schema has none there.
func (s *Schema) nodeAt(segments []string) map[string]any {
	node := map[string]any{"properties": s.Properties}
	for _, segment := range segments {
		properties, _ := s.resolve(node)["properties"].(map[string]any)
		node, _ = properties[segment].(map[string]any)
	}
	return s.resolve(node)
}

// resolve returns the definition a node references, or the node.
func (s *Schema) resolve(node map[string]any) map[string]any {
	for range 10 {
		ref, ok := node["$ref"].(string)
		if !ok {
			break
		}
		node, _ = s.Definitions[strings.TrimPrefix(ref, "#/definitions/")].(map[string]any)
	}
	return node
}

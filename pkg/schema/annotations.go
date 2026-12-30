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

package schema

import (
	"context"
	"strconv"
	"strings"

	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// GetSensitiveFieldPaths fetches the schema for a resource and returns paths to fields marked with x-radius-sensitive.
// Paths are in dot notation, e.g., "credentials.password" or "config.apiKey".
// Literal backslashes, dots, and brackets in property names are escaped with a backslash.
// Empty property names are encoded as `\0`.
//
// Parameters:
//   - ctx: The request context
//   - ucpClient: UCP client factory for fetching the schema
//   - resourceID: The full resource ID (e.g., "/planes/radius/local/resourceGroups/test/providers/Foo.Bar/myResources/test")
//   - resourceType: The resource type (e.g., "Foo.Bar/myResources")
//   - apiVersion: The API version to fetch the schema for
//
// Returns:
//   - []string: Paths to sensitive fields, or empty slice if none found
//   - error: Any error encountered while fetching the schema
func GetSensitiveFieldPaths(ctx context.Context, ucpClient *v20231001preview.ClientFactory, resourceID string, resourceType string, apiVersion string) ([]string, error) {
	schema, err := GetSchema(ctx, ucpClient, resourceID, resourceType, apiVersion)
	if err != nil {
		return nil, err
	}
	if schema == nil {
		return nil, nil
	}

	return ExtractSensitiveFieldPaths(schema, ""), nil
}

// GetSchema fetches the OpenAPI schema for a resource type and api version.
// Returns nil if the schema is not found or the client is nil.
func GetSchema(ctx context.Context, ucpClient *v20231001preview.ClientFactory, resourceID string, resourceType string, apiVersion string) (map[string]any, error) {
	if ucpClient == nil {
		return nil, nil
	}

	// Parse the resource ID to get plane information
	ID, err := resources.Parse(resourceID)
	if err != nil {
		return nil, err
	}

	plane := ID.PlaneNamespace()
	planeName := strings.Split(plane, "/")[1]
	resourceProvider, _, _ := strings.Cut(resourceType, "/")
	resourceTypeName := strings.Split(resourceType, "/")[1]

	// Fetch the API version resource which contains the schema
	apiVersionResource, err := ucpClient.NewAPIVersionsClient().Get(ctx, planeName, resourceProvider, resourceTypeName, apiVersion, nil)
	if err != nil {
		return nil, err
	}

	return apiVersionResource.APIVersionResource.Properties.Schema, nil
}

var fieldPathEscaper = strings.NewReplacer(`\`, `\\`, `.`, `\.`, `[`, `\[`, `]`, `\]`)

// ExtractSensitiveFieldPaths recursively walks the schema and returns paths to fields marked with x-radius-sensitive.
// Property names escape literal backslashes, dots, and brackets with a backslash.
// Empty property names are encoded as `\0`, distinct from the literal name `\0` encoded as `\\0`.
// The prefix parameter is an already-escaped path to the parent object.
// Supports object properties, array items, and additionalProperties (maps).
// If a field is marked sensitive, its nested properties are not checked since the entire field is considered sensitive.
func ExtractSensitiveFieldPaths(schema map[string]any, prefix string) []string {
	var paths []string

	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		return paths
	}

	for fieldName, fieldSchema := range properties {
		fieldSchemaMap, ok := fieldSchema.(map[string]any)
		if !ok {
			continue
		}

		// Build the full path for this field
		escapedName := fieldPathEscaper.Replace(fieldName)
		if fieldName == "" {
			escapedName = `\0`
		}
		var fullPath string
		if prefix == "" {
			fullPath = escapedName
		} else {
			fullPath = prefix + "." + escapedName
		}

		// Check if this field has the x-radius-sensitive annotation
		// If sensitive, treat the whole field as sensitive and skip nested properties.
		if isSensitive, ok := fieldSchemaMap[annotationRadiusSensitive].(bool); ok && isSensitive {
			paths = append(paths, fullPath)
			continue
		}

		// Recursively check nested objects
		if nestedProps, ok := fieldSchemaMap["properties"].(map[string]any); ok {
			nestedSchema := map[string]any{"properties": nestedProps}
			nestedPaths := ExtractSensitiveFieldPaths(nestedSchema, fullPath)
			paths = append(paths, nestedPaths...)
		}

		// Handle array types - check items schema
		// Path uses [*] to indicate all array elements, e.g., "secrets[*].value"
		if items, ok := fieldSchemaMap["items"].(map[string]any); ok {
			arrayItemPath := fullPath + "[*]"

			// Check if items themselves are marked sensitive
			// If sensitive, add the path and skip nested properties
			if isSensitive, ok := items[annotationRadiusSensitive].(bool); ok && isSensitive {
				paths = append(paths, arrayItemPath)
			} else {
				// Recursively check nested properties within array items
				if itemProps, ok := items["properties"].(map[string]any); ok {
					itemSchema := map[string]any{"properties": itemProps}
					nestedPaths := ExtractSensitiveFieldPaths(itemSchema, arrayItemPath)
					paths = append(paths, nestedPaths...)
				}
			}
		}

		// Handle additionalProperties (map/dictionary types)
		// Path uses [*] to indicate all map values, e.g., "secrets[*]" or "config[*].password"
		if additionalProps, ok := fieldSchemaMap["additionalProperties"].(map[string]any); ok {
			mapValuePath := fullPath + "[*]"

			// Check if additionalProperties values are marked sensitive
			// If sensitive, add the path and skip nested properties
			if isSensitive, ok := additionalProps[annotationRadiusSensitive].(bool); ok && isSensitive {
				paths = append(paths, mapValuePath)
			} else {
				// Recursively check nested properties within additionalProperties
				if addProps, ok := additionalProps["properties"].(map[string]any); ok {
					addPropsSchema := map[string]any{"properties": addProps}
					nestedPaths := ExtractSensitiveFieldPaths(addPropsSchema, mapValuePath)
					paths = append(paths, nestedPaths...)
				}
			}
		}
	}

	return paths
}

// FieldPathSegment represents a single segment in a field path.
// A field path can contain field names, wildcards, and array indices.
type FieldPathSegment struct {
	Type  SegmentType
	Value string // field name (possibly empty) or index value (empty for wildcards)
}

// SegmentType represents the type of a field path segment.
type SegmentType int

const (
	// SegmentTypeField represents a named field (e.g., "password" in "credentials.password")
	SegmentTypeField SegmentType = iota
	// SegmentTypeWildcard represents a wildcard segment (e.g., [*] in "secrets[*].value")
	SegmentTypeWildcard
	// SegmentTypeIndex represents an array index (e.g., [0] in "items[0].name")
	SegmentTypeIndex
)

// IsWildcard returns true if the segment is a wildcard.
func (s FieldPathSegment) IsWildcard() bool {
	return s.Type == SegmentTypeWildcard
}

// IsField returns true if the segment is a named field.
func (s FieldPathSegment) IsField() bool {
	return s.Type == SegmentTypeField
}

// IsIndex returns true if the segment is an array index.
func (s FieldPathSegment) IsIndex() bool {
	return s.Type == SegmentTypeIndex
}

// ParseFieldPath parses a field path string into segments.
// Supports dot notation, wildcards [*], and array indices [N].
// A backslash escapes the next character in a property name, except `\0` denotes an empty name.
//
// Examples:
//   - "credentials.password" -> [field:credentials, field:password]
//   - "secrets[*].value" -> [field:secrets, wildcard, field:value]
//   - "config[*]" -> [field:config, wildcard]
//   - "items[0].name" -> [field:items, index:0, field:name]
//   - `config.api\.key` -> [field:config, field:api.key]
//   - `config.\0.password` -> [field:config, field:"", field:password]
//
// Returns nil if the path has an unterminated bracket or a trailing escape.
func ParseFieldPath(path string) []FieldPathSegment {
	if path == "" {
		return nil
	}

	var segments []FieldPathSegment
	var current strings.Builder

	i := 0
	for i < len(path) {
		ch := path[i]

		switch ch {
		case '\\':
			if i+1 == len(path) {
				return nil
			}
			if path[i+1] == '0' {
				if current.Len() != 0 || (i > 0 && path[i-1] != '.') ||
					(i+2 < len(path) && path[i+2] != '.' && path[i+2] != '[') {
					return nil
				}
				segments = append(segments, FieldPathSegment{Type: SegmentTypeField, Value: ""})
				i += 2
				continue
			}
			current.WriteByte(path[i+1])
			i += 2

		case '.':
			if current.Len() > 0 {
				segments = append(segments, FieldPathSegment{Type: SegmentTypeField, Value: current.String()})
				current.Reset()
			}
			i++

		case '[':
			if current.Len() > 0 {
				segments = append(segments, FieldPathSegment{Type: SegmentTypeField, Value: current.String()})
				current.Reset()
			}

			// Find the closing bracket
			end := strings.Index(path[i:], "]")
			if end == -1 {
				// Invalid path - unterminated bracket
				return nil
			}

			bracketContent := path[i+1 : i+end]
			if bracketContent == "*" {
				segments = append(segments, FieldPathSegment{Type: SegmentTypeWildcard})
			} else {
				segments = append(segments, FieldPathSegment{Type: SegmentTypeIndex, Value: bracketContent})
			}
			i += end + 1

		default:
			current.WriteByte(ch)
			i++
		}
	}

	// Don't forget the last segment
	if current.Len() > 0 {
		segments = append(segments, FieldPathSegment{Type: SegmentTypeField, Value: current.String()})
	}

	return segments
}

// RedactFields sets the values at the given field paths to nil in the data map.
// Paths support dot notation, wildcards [*], and array indices [N].
// Missing fields and invalid paths are silently skipped.
func RedactFields(data map[string]any, paths []string) {
	replaceFields(data, paths, func(any) any { return nil })
}

// GetFieldValues returns the values at the given field paths in the data map, including nil values.
// Missing fields and invalid paths are silently skipped.
func GetFieldValues(data map[string]any, paths []string) []any {
	var values []any
	replaceFields(data, paths, func(value any) any {
		values = append(values, value)
		return value
	})
	return values
}

// replaceFields replaces each value at the given field paths with the result of calling replace on it.
func replaceFields(data map[string]any, paths []string, replace func(any) any) {
	if data == nil {
		return
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		segments := ParseFieldPath(path)
		if len(segments) == 0 {
			continue
		}
		replaceAtSegments(data, segments, replace)
	}
}

// replaceAtSegments traverses the data following the path segments and replaces the final value.
func replaceAtSegments(current any, segments []FieldPathSegment, replace func(any) any) {
	if len(segments) == 0 {
		return
	}

	segment := segments[0]
	remaining := segments[1:]

	// Handle wildcard [*] - iterate over array or map
	if segment.IsWildcard() {
		switch v := current.(type) {
		case []any:
			for i := range v {
				if len(remaining) == 0 {
					v[i] = replace(v[i])
				} else {
					replaceAtSegments(v[i], remaining, replace)
				}
			}
		case map[string]any:
			for key := range v {
				if len(remaining) == 0 {
					v[key] = replace(v[key])
				} else {
					replaceAtSegments(v[key], remaining, replace)
				}
			}
		}
		return
	}

	// Handle array index [N]
	if segment.IsIndex() {
		arr, ok := current.([]any)
		if !ok {
			return
		}

		idx, err := strconv.Atoi(segment.Value)
		if err != nil || idx < 0 || idx >= len(arr) {
			return
		}

		if len(remaining) == 0 {
			arr[idx] = replace(arr[idx])
		} else {
			replaceAtSegments(arr[idx], remaining, replace)
		}
		return
	}

	// Handle field name
	dataMap, ok := current.(map[string]any)
	if !ok {
		return
	}

	value, exists := dataMap[segment.Value]
	if !exists {
		return
	}

	if len(remaining) == 0 {
		dataMap[segment.Value] = replace(value)
		return
	}

	replaceAtSegments(value, remaining, replace)
}

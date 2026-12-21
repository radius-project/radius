// Package schemas contains the prototype GCP resource schemas. Property
// definitions use JSON Schema. Required fields are bare property names; the
// lifecycle and identifier arrays use JSON Pointers rooted at /properties.
// REST bindings use /-prefixed paths with {project}, {location}, and {name}.
// An empty lroStyle is synchronous; google.longrunning polls the operation name.
// Update follows AIP-134 by default: PATCH patchPath with the changed fields as
// the body and the comma-separated mask in updateMaskQueryParameter. Services
// that differ (Pub/Sub wraps the resource and mask in the body; Cloud Storage
// takes a partial body with no mask) use per-type overrides in pkg/ucp/gcp.
package schemas

import (
	"embed"
	"encoding/json"
	"fmt"

	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

//go:embed *.json
var files embed.FS

// All decodes the embedded, trusted provider bindings.
func All() ([]cloudresource.Schema, error) {
	entries, err := files.ReadDir(".")
	if err != nil {
		return nil, err
	}
	result := make([]cloudresource.Schema, 0, len(entries))
	for _, entry := range entries {
		content, err := files.ReadFile(entry.Name())
		if err != nil {
			return nil, err
		}
		var schema cloudresource.Schema
		if err := json.Unmarshal(content, &schema); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", entry.Name(), err)
		}
		result = append(result, schema)
	}
	return result, nil
}

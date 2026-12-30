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
	"slices"
	"strconv"
	"strings"

	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
)

// comparison is the result of comparing a deploy with the cloud and the last deploy.
type comparison struct {
	// patch updates the cloud's properties to the template's. It is empty when nothing changes.
	patch jsondiff.Patch

	// createOnly are create-only properties the deploy changes or removes, which the cloud can't change after create.
	createOnly []string
}

// compare computes the update from current, the resource's properties as the cloud reports them, to desired, the
// template's properties without read-only and Radius-only values. A property the cloud reports that the template doesn't set is
// kept, unless the last deploy set it (rec.LastApplied), and then the patch clears it. Values the schema's
// propertyTransform or insertionOrder rules count as the same are unchanged. Write-only values whose fingerprint
// shows the last deploy set the same value are left out, because the cloud never returns them.
//
// It uses the patch generator of pkg/ucp/cloudresource/propertypatch, which works on any schema with CloudFormation-style JSON
// Pointer paths.
func compare(rec *Record, scope Scope, schema *Schema, current map[string]any, desired map[string]any, fingerprints *Fingerprints) (comparison, error) {
	schemaJSON, err := schema.patchSchema()
	if err != nil {
		return comparison{}, err
	}
	if changed := changedAtCreate(schema, rec.Properties.Fingerprints, fingerprints); len(changed) > 0 {
		return comparison{createOnly: changed}, nil
	}
	desired = withoutPaths(desired, schema.setAtCreatePaths())
	last := rec.Properties.LastApplied
	if last != nil {
		last = withoutPaths(last, schema.RadiusOnlyPaths())
	}
	desired = withCurrentReferences(desired, current, schema.ReferencePaths(), scope)

	removed := []string{}
	if last != nil {
		removed = propertypatch.RemovedPaths(last, desired)
	}
	createOnly, err := propertypatch.RemovedCreateOnly(current, schemaJSON, removed)
	if err != nil {
		return comparison{}, err
	}
	for _, path := range propertypatch.RemovedEmpty(last, desired) {
		switch {
		case schema.IsMap(propertypatch.PathSegments(path)) || !propertypatch.SetsAt(current, propertypatch.PathSegments(path)):
		case underAny(path, schema.CreateOnlyPaths()):
			createOnly = append(createOnly, path)
		default:
			removed = append(removed, path)
		}
	}
	if len(createOnly) > 0 {
		return comparison{createOnly: createOnly}, nil
	}

	currentJSON, err := json.Marshal(current)
	if err != nil {
		return comparison{}, err
	}
	desiredJSON, err := json.Marshal(desired)
	if err != nil {
		return comparison{}, err
	}
	patch, err := propertypatch.GeneratePatchWithOptions(currentJSON, desiredJSON, schemaJSON, propertypatch.PatchOptions{
		Removed:        wholeObjects(schema, desired, removed),
		RemoveReadOnly: true,
		LastApplied:    last,
	})
	if err != nil {
		return comparison{}, err
	}

	unchanged := unchangedWriteOnly(rec.Properties.Fingerprints, fingerprints)
	increased := schema.AutoIncreasedPaths()
	kept := jsondiff.Patch{}
	for _, op := range patch {
		path := strings.TrimPrefix(op.Path, "/")
		if underAny(path, unchanged) {
			continue
		}
		if slices.Contains(increased, path) && op.Type == jsondiff.OperationReplace && below(op.Value, current, path) {
			// The cloud raised the value by itself, so the lower template value isn't a change.
			continue
		}
		kept = append(kept, op)
	}

	result := comparison{patch: kept}
	for _, op := range kept {
		path := strings.TrimPrefix(op.Path, "/")
		for _, p := range schema.CreateOnlyPaths() {
			inside, holds := strings.CutPrefix(p, path+"/")
			if holds {
				// The change holds a create-only property only when the object that goes or the one that comes has it.
				holds = propertypatch.SetsAt(current, propertypatch.PathSegments(p)) || propertypatch.SetsAt(op.Value, propertypatch.PathSegments(inside))
			}
			if (path == p || strings.HasPrefix(path, p+"/") || holds) && !slices.Contains(result.createOnly, p) {
				result.createOnly = append(result.createOnly, p)
			}
		}
	}
	slices.Sort(result.createOnly)
	return result, nil
}

// wholeObjects returns removed with an object's path in place of the paths in it, when the template sets nothing in the
// object any more, such as httpHealthCheck of a health check that now uses TCP. Without it, the values the last deploy set
// go one by one and the cloud gets an empty object, which often means something else. A map, such as labels, isn't
// removed as a whole, because others may have added keys to it.
func wholeObjects(schema *Schema, desired map[string]any, removed []string) []string {
	out := []string{}
	for _, path := range removed {
		segments := propertypatch.PathSegments(path)
		for i := 1; i < len(segments); i++ {
			if _, set := valueAt(desired, segments[:i]); !set && schema.HasFields(segments[:i]) {
				path = propertypatch.JoinPath(segments[:i])
				break
			}
		}
		if !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	return out
}

// below reports whether value is a number, or a string that holds one, below the current value at path.
func below(value any, current map[string]any, path string) bool {
	now, ok := valueAt(current, propertypatch.PathSegments(path))
	if !ok {
		return false
	}
	want, ok1 := number(value)
	have, ok2 := number(now)
	return ok1 && ok2 && want < have
}

// number returns a JSON number, or a string that holds one, such as Google's int64 values, as a float.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil
	}
	return 0, false
}

// underAny reports whether path is one of paths or under one.
func underAny(path string, paths []string) bool {
	for _, p := range paths {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// withoutPaths returns a deep copy of properties without the values at paths.
func withoutPaths(properties map[string]any, paths []string) map[string]any {
	out := map[string]any{}
	_ = convert(properties, &out)
	propertypatch.RemovePaths(out, paths)
	return out
}

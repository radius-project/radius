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
	"strings"

	"github.com/radius-project/radius/pkg/ucp/cloudresource/propertypatch"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// withCurrentReferences returns desired with each reference written as current has it, when both name the same resource,
// so the comparison doesn't take the form for a change. A value is a reference when the schema says so with paths, or
// when it is a full name that starts with the scope's first segment, such as projects/p/secrets/s.
func withCurrentReferences(desired map[string]any, current map[string]any, paths []string, scope Scope) map[string]any {
	out := map[string]any{}
	_ = convert(desired, &out)
	for _, path := range paths {
		alignReference(out, current, propertypatch.PathSegments(path))
	}
	if len(scope.Segments) > 0 {
		alignFullNames(out, current, scope.Segments[0])
	}
	return out
}

// alignFullNames returns desired with the full names under it, which start with the scope's first segment, aligned to
// current's. It changes objects and lists in place.
func alignFullNames(desired any, current any, first resources.ScopeSegment) any {
	prefix := first.Type + "/"
	switch d := desired.(type) {
	case string:
		c, ok := current.(string)
		if ok && ((d == prefix+first.Name && isNumber(strings.TrimPrefix(c, prefix))) || (d == first.Name && isNumber(c))) {
			// The scope itself, such as projects/my-project or my-project, by its number.
			return c
		}
		if ok && (strings.HasPrefix(d, prefix) || strings.HasPrefix(c, prefix)) && sameReference(d, c) {
			return c
		}
	case map[string]any:
		c, _ := current.(map[string]any)
		for key := range d {
			d[key] = alignFullNames(d[key], c[key], first)
		}
	case []any:
		c, _ := current.([]any)
		for i := range d {
			if i < len(c) {
				d[i] = alignFullNames(d[i], c[i], first)
			}
		}
	}
	return desired
}

// alignReference returns desired with the references at segments under it aligned to current's. It changes objects and
// lists in place.
func alignReference(desired any, current any, segments []string) any {
	if len(segments) == 0 {
		want, ok1 := desired.(string)
		have, ok2 := current.(string)
		if ok1 && ok2 && sameReference(want, have) {
			return have
		}
		return desired
	}
	switch d := desired.(type) {
	case map[string]any:
		c, _ := current.(map[string]any)
		for key := range d {
			if segments[0] == "*" || segments[0] == key {
				d[key] = alignReference(d[key], c[key], segments[1:])
			}
		}
	case []any:
		c, _ := current.([]any)
		if segments[0] != "*" {
			return desired
		}
		for i := range d {
			if i < len(c) {
				d[i] = alignReference(d[i], c[i], segments[1:])
			}
		}
	}
	return desired
}

// sameReference reports whether two strings name the same resource: they are equal, or one is the other's last
// segments, such as projects/p/global/networks/n and a URL that ends with it. A cloud may also name the first segment's
// value by its number, such as projects/123/secrets/s for projects/p/secrets/s.
func sameReference(a, b string) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	x, y := referenceSegments(a), referenceSegments(b)
	if len(x) > len(y) {
		x, y = y, x
	}
	tail := y[len(y)-len(x):]
	for i := range x {
		if x[i] == tail[i] {
			continue
		}
		if i > 0 && len(x) > i+1 && (i == 1 || x[i-1] == "projects") && isNumber(x[i]) != isNumber(tail[i]) {
			continue
		}
		return false
	}
	return true
}

// referenceSegments returns a reference's path segments, without a URL's scheme.
func referenceSegments(s string) []string {
	if _, rest, ok := strings.Cut(s, "://"); ok {
		s = rest
	}
	return strings.Split(strings.Trim(s, "/"), "/")
}

func isNumber(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

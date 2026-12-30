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
	"fmt"
	"strings"

	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Scope is where a cloud resource lives: its plane and the scope segments that follow it in a UCP ID. For GCP it is
// /planes/gcp/gcp/projects/{project}/locations/{location}, and for AWS /planes/aws/aws/accounts/{account}/regions/{region}.
// A handler reads the values it needs with Value, such as Value("projects").
type Scope struct {
	// PlaneType is the plane type, such as gcp, and PlaneName its name, such as gcp.
	PlaneType string
	PlaneName string

	// Segments are the scope segments after the plane, in order, such as projects/contoso-dev and
	// locations/us-central1.
	Segments []resources.ScopeSegment
}

// ScopeOf returns the scope of a UCP resource ID of plane, checking that the ID has exactly the segment types
// segmentTypes after the plane, in order and ignoring case.
func ScopeOf(id resources.ID, planeType string, segmentTypes []string) (Scope, error) {
	segments := id.ScopeSegments()
	if len(segments) == 0 || !strings.EqualFold(segments[0].Type, planeType) {
		return Scope{}, fmt.Errorf("%q is not a resource ID of the %s plane", id.String(), planeType)
	}
	scope := Scope{PlaneType: segments[0].Type, PlaneName: segments[0].Name, Segments: segments[1:]}
	if len(scope.Segments) != len(segmentTypes) {
		return Scope{}, fmt.Errorf("the scope of %q must be /planes/%s/{planeName}/%s", id.String(), planeType, scopePattern(segmentTypes))
	}
	for i, segment := range scope.Segments {
		if !strings.EqualFold(segment.Type, segmentTypes[i]) || segment.Name == "" {
			return Scope{}, fmt.Errorf("the scope of %q must be /planes/%s/{planeName}/%s", id.String(), planeType, scopePattern(segmentTypes))
		}
	}
	return scope, nil
}

func scopePattern(segmentTypes []string) string {
	parts := []string{}
	for _, t := range segmentTypes {
		parts = append(parts, t+"/{"+strings.TrimSuffix(t, "s")+"}")
	}
	return strings.Join(parts, "/")
}

// Value returns the name of the scope segment of type segmentType, such as the project of "projects", ignoring case,
// or "" when the scope has none.
func (s Scope) Value(segmentType string) string {
	for _, segment := range s.Segments {
		if strings.EqualFold(segment.Type, segmentType) {
			return segment.Name
		}
	}
	return ""
}

// String returns the scope as a UCP ID, such as /planes/gcp/gcp/projects/contoso-dev/locations/us-central1.
func (s Scope) String() string {
	return resources.MakeUCPID(s.all(), nil, nil)
}

// Through returns the scope as a UCP ID up to and including the segment of type segmentType, such as
// /planes/gcp/gcp/projects/contoso-dev for "projects". It returns the whole scope when there is no such segment.
func (s Scope) Through(segmentType string) string {
	all := s.all()
	for i, segment := range all[1:] {
		if strings.EqualFold(segment.Type, segmentType) {
			return resources.MakeUCPID(all[:i+2], nil, nil)
		}
	}
	return s.String()
}

// Plane returns the plane's UCP ID, such as /planes/gcp/gcp.
func (s Scope) Plane() string {
	return resources.MakeUCPID(s.all()[:1], nil, nil)
}

func (s Scope) all() []resources.ScopeSegment {
	return append([]resources.ScopeSegment{{Type: s.PlaneType, Name: s.PlaneName}}, s.Segments...)
}

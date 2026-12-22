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

package native

import (
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
)

// ScopeOf returns the scope of an AWS resource ID: its plane and the scope segments after it, such as
// accounts/{account} and regions/{region}. It doesn't check them, so the region it holds is the one
// id.FindScope(resources_aws.ScopeRegions) returns.
func ScopeOf(id resources.ID) cloudresource.Scope {
	segments := id.ScopeSegments()
	if len(segments) == 0 {
		return cloudresource.Scope{}
	}
	return cloudresource.Scope{PlaneType: segments[0].Type, PlaneName: segments[0].Name, Segments: segments[1:]}
}

// RegionScope returns a scope that holds only region, for a caller that has only a region, such as a test, or a
// handler helper that calls the handler's own Read. A handler reads only the region of its scope.
func RegionScope(region string) cloudresource.Scope {
	return cloudresource.Scope{
		PlaneType: resources_aws.PlaneTypeAWS,
		PlaneName: resources_aws.PlaneTypeAWS,
		Segments:  []resources.ScopeSegment{{Type: resources_aws.ScopeRegions, Name: region}},
	}
}

// Region returns the AWS region of scope, or "" when it has none.
func Region(scope cloudresource.Scope) string {
	return scope.Value(resources_aws.ScopeRegions)
}

// Region returns the AWS region of the request's scope.
func (r CreateRequest) Region() string {
	return Region(r.Scope)
}

// Region returns the AWS region of the request's scope.
func (r UpdateRequest) Region() string {
	return Region(r.Scope)
}

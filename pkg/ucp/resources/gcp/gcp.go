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

package gcp

const (
	// PlaneTypeGCP defines the type name of the Google Cloud plane.
	PlaneTypeGCP = "gcp"

	// PlaneNameGCP defines the name of the Google Cloud plane.
	PlaneNameGCP = "gcp"

	// ScopeProjects defines the project scope for Google Cloud resources.
	ScopeProjects = "projects"

	// ScopeLocations defines the location scope for Google Cloud resources.
	ScopeLocations = "locations"
)

// Scope returns the UCP scope of a Google Cloud project and location:
// "/planes/gcp/gcp/projects/{projectID}/locations/{location}".
func Scope(projectID string, location string) string {
	return "/planes/" + PlaneTypeGCP + "/" + PlaneNameGCP + "/" + ScopeProjects + "/" + projectID + "/" + ScopeLocations + "/" + location
}

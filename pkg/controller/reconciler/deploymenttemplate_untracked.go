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

package reconciler

import (
	"strings"

	"github.com/radius-project/radius/pkg/ucp/resources"
)

const untrackedNamespace = "Radius.Core"

// isCoreInfrastructureResource reports whether resourceID is a Radius.Core/* resource
// (applications, environments, recipePacks). Those resources remain in the template's
// coordinator inventory so they are cleaned up on removal or template deletion, but the
// controller omits child DeploymentResource tracker CRs for them so GitOps resource trees
// only display application-scoped resources.
func isCoreInfrastructureResource(resourceID string) bool {
	id, err := resources.ParseResource(resourceID)
	if err != nil {
		return false
	}
	namespace, _, _ := strings.Cut(id.Type(), "/")
	return strings.EqualFold(namespace, untrackedNamespace)
}

// isTrackedOutputResource reports whether a DeploymentTemplate output resource should get
// its own child DeploymentResource CR. Radius.Core/* resources (applications,
// environments, recipePacks) remain in DeploymentTemplate.status.coordinator.outputs for
// dependency-ordered cleanup without creating separate DeploymentResource CRs.
func isTrackedOutputResource(resourceID string) bool {
	return !isCoreInfrastructureResource(resourceID)
}

// outputDeletePriority returns the deletion ordering rank for an output resource:
//   - 0: tracked leaf resources (workloads, datastores, Kubernetes objects, etc.)
//   - 1: tracked Applications.Core/applications and Applications.Core/environments
//   - 2: untracked Radius.Core/applications
//   - 3: untracked Radius.Core/environments
//   - 4: untracked Radius.Core/recipePacks
//   - 5: any other untracked Radius.Core/* resource
func outputDeletePriority(outputID string) (int, error) {
	id, err := resources.ParseResource(outputID)
	if err != nil {
		return 0, err
	}
	if isCoreInfrastructureResource(outputID) {
		_, kind, _ := strings.Cut(strings.ToLower(id.Type()), "/")
		switch kind {
		case "applications":
			return 2, nil
		case "environments":
			return 3, nil
		case "recipepacks":
			return 4, nil
		default:
			return 5, nil
		}
	}
	if strings.EqualFold(id.Type(), "Applications.Core/applications") || strings.EqualFold(id.Type(), "Applications.Core/environments") {
		return 1, nil
	}
	return 0, nil
}

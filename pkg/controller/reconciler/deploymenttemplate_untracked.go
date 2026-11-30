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
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/radius-project/radius/pkg/cli/clients"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const untrackedNamespace = "Radius.Core"

// isCoreInfrastructureResource reports whether resourceID is a Radius.Core/* resource
// (applications, environments, recipePacks). Those resources are represented by the
// Argo CD Application and DeploymentTemplate tiles, so the controller leaves them
// untracked by DeploymentResource CRs and deletes them directly when the
// DeploymentTemplate is deleted.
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
// environments, recipePacks) are already represented by the Argo CD Application and
// DeploymentTemplate tiles; creating separate DeploymentResource CRs for them clutters
// the resource tree, so the controller leaves them untracked and deletes them directly
// when the DeploymentTemplate is deleted.
func isTrackedOutputResource(resourceID string) bool {
	return !isCoreInfrastructureResource(resourceID)
}

// untrackedDeleteOrder returns the untracked resources from outputResources in safe
// deletion order: applications first, then environments (which reject delete while an
// application references them), then recipe packs (which environments reference).
func untrackedDeleteOrder(outputResources []string) []string {
	var out []string
	for _, id := range outputResources {
		if isCoreInfrastructureResource(id) {
			out = append(out, id)
		}
	}
	rank := func(raw string) int {
		id, err := resources.ParseResource(raw)
		if err != nil {
			return 3
		}
		_, kind, _ := strings.Cut(strings.ToLower(id.Type()), "/")
		switch kind {
		case "applications":
			return 0
		case "environments":
			return 1
		case "recipepacks":
			return 2
		default:
			return 3
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return rank(out[i]) < rank(out[j])
	})
	return out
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

// deleteUntrackedResources deletes every untracked resource in outputResources via the
// deployments client, in untrackedDeleteOrder, resolving each resource's API version via
// r.Radius.ResolveAPIVersion. Tracked resources are skipped (their DeploymentResource CRs
// own their lifecycle). A 404 from UCP is treated as already gone.
func (r *DeploymentTemplateReconciler) deleteUntrackedResources(ctx context.Context, deploymentTemplate *radappiov1alpha3.DeploymentTemplate, outputResources []string) error {
	logger := ucplog.FromContextOrDiscard(ctx)
	for _, resourceID := range untrackedDeleteOrder(outputResources) {
		id, err := resources.ParseResource(resourceID)
		if err != nil {
			return fmt.Errorf("failed to parse untracked resource ID %s: %w", resourceID, err)
		}
		apiVersion, err := r.Radius.ResolveAPIVersion(ctx, id)
		if err != nil {
			return fmt.Errorf("failed to resolve API version for untracked resource %s: %w", resourceID, err)
		}
		logger.Info("Deleting untracked output resource.", "resourceId", resourceID, "apiVersion", apiVersion)
		poller, err := r.ResourceDeploymentsClient.Delete(ctx, resourceID, apiVersion)
		if err != nil {
			if clients.Is404Error(err) {
				continue
			}
			return fmt.Errorf("failed to delete untracked resource %s: %w", resourceID, err)
		}
		if poller != nil {
			if _, err := poller.Result(ctx); err != nil && !clients.Is404Error(err) {
				return fmt.Errorf("failed waiting for deletion of untracked resource %s: %w", resourceID, err)
			}
		}
	}
	return nil
}

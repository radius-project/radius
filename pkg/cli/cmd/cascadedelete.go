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

package cmd

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/cli/clients"
	generated "github.com/radius-project/radius/pkg/cli/clients_new/generated"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	schemautil "github.com/radius-project/radius/pkg/schema"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// MsgDeletingResource is logged for each resource before its deletion is started.
const MsgDeletingResource = "  Deleting %s..."

// MsgSkippedRecipeDeployments warns that a forced delete skipped recipe deployments whose resources Radius
// could not confirm.
const MsgSkippedRecipeDeployments = "  Warning: %s was deleted, but Radius could not confirm which resources its failed recipe deployments created, so the forced delete skipped them: %s. Check for leftover resources and remove them by hand."

// MsgManagedSecretSkippedRecipeDeployments warns that a forced delete of a managed secret may have skipped recipe
// deployments. rad sees the secret's pending deployments, not the exact list its forced delete skipped.
const MsgManagedSecretSkippedRecipeDeployments = "  Warning: managed secret %s was deleted with force while Radius could not confirm which resources some of its failed recipe deployments created, so these may have been skipped: %s. Check for leftover resources and remove them by hand."

// MsgMaySkipRecipeDeployments warns that a resource may have been deleted with force before rad could confirm the
// outcome, so its pending recipe deployments may have been skipped.
const MsgMaySkipRecipeDeployments = "  Warning: %s may have been deleted with force, and Radius could not confirm which resources some of its failed recipe deployments created, so these may have been skipped: %s. If it no longer exists, check for leftover resources and remove them by hand."

// MsgManagedSecretPendingUnreadable warns that rad couldn't list the pending recipe deployments of a resource's
// managed secret before a forced delete of the resource, which also deletes the secret with force.
const MsgManagedSecretPendingUnreadable = "  Warning: could not read the managed secret of %s before the forced delete, so Radius can't list recipe deployments whose resources it may have skipped: %v. If the secret no longer exists, check for leftover resources by hand."

// LogSkippedRecipeDeployments warns about the recipe deployments a forced delete of the resource skipped.
func LogSkippedRecipeDeployments(out output.Interface, resourceID string, result clients.DeleteResourceResult) {
	if len(result.SkippedRecipeDeployments) > 0 {
		out.LogInfo(MsgSkippedRecipeDeployments, resourceID, strings.Join(result.SkippedRecipeDeployments, ", "))
	}
}

// MsgSkippingResource is logged for each resource the cascade cannot delete, so the count shown in
// the confirmation prompt cannot quietly disagree with what was actually deleted.
const MsgSkippingResource = "  Warning: skipping %s because its resource ID or type is missing. It must be deleted manually."

// maxParallelDeletes bounds the number of deletions in flight. Each delete holds a long-running
// operation poller open against the RP, and an environment cascade can span every resource in
// every application, so the fan-out is capped to avoid overwhelming the server.
const maxParallelDeletes = 10

const (
	managedSecretResourceType  = "Radius.Security/secrets"
	managedSecretDeleteTimeout = 5 * time.Minute
	managedSecretPollInterval  = time.Second
)

// ResourceID builds a fully qualified resource ID from a workspace scope, resource type
// and resource name.
func ResourceID(scope string, resourceType string, name string) string {
	return scope + "/providers/" + resourceType + "/" + name
}

// ApplicationID builds a fully qualified Radius.Core application ID.
func ApplicationID(scope string, applicationName string) string {
	return ResourceID(scope, datamodel.ApplicationResourceType_v20250801preview, applicationName)
}

// EnvironmentID builds a fully qualified Radius.Core environment ID.
func EnvironmentID(scope string, environmentName string) string {
	return ResourceID(scope, datamodel.EnvironmentResourceType_v20250801preview, environmentName)
}

// DeleteResourcesInParallel deletes the given resources concurrently, tolerating resources that
// have already been deleted. The ID of each resource is logged before its deletion is started,
// because output.Interface implementations are not guaranteed to be thread-safe and logging up
// front keeps the output deterministic.
//
// A managed secret selected together with its producer is deleted by the server, not separately
// by the CLI. After deleting the producers, this helper verifies that those secrets disappear
// before returning, so callers can safely remove the application or environment.
// If a producer is already absent, an inactive remaining secret is deleted directly.
//
// A resource missing an ID or type cannot be addressed and is skipped with a warning rather than
// silently dropped, so the caller's reported count cannot disagree with what was deleted.
//
// Deletions are limited to maxParallelDeletes at a time. On the first failure errgroup cancels the
// shared context, which abandons every other delete. Those deletes are left in mixed states: some
// were already accepted by the server and are still running there, some were canceled before the
// request was sent, and some queued behind the concurrency limit may never have started. The
// command reports a single error, so the outcome of the rest is unknown. Re-running the command is
// the way to converge, which is safe because deleting an already-deleted resource is treated as
// success.
func DeleteResourcesInParallel(ctx context.Context, client clients.ApplicationsManagementClient, out output.Interface, selected []generated.GenericResource, force bool) error {
	managedSecrets, err := selectedManagedSecrets(selected)
	if err != nil {
		return err
	}
	selected, err = deleteDelegatesFirst(ctx, client, out, selected, force)
	if err != nil {
		return err
	}

	g, groupCtx := errgroup.WithContext(ctx)
	g.SetLimit(maxParallelDeletes)
	missing := make([]bool, len(selected))
	// started records the deletes that were sent, and failed the ones that then returned an error. The server can
	// still finish a forced delete whose poll failed. A forced producer delete also deletes its managed secret.
	started := make([]bool, len(selected))
	failed := make([]bool, len(selected))
	results := make([]clients.DeleteResourceResult, len(selected))

	for i, resource := range selected {
		if resource.ID == nil || resource.Type == nil {
			out.LogInfo(MsgSkippingResource, describeResource(resource))
			continue
		}

		if owner, managed := managedSecrets[deleteResourceKey(*resource.ID)]; managed {
			out.LogInfo("  Waiting for %s to delete its managed secret %s...", owner, *resource.ID)
			continue
		}

		out.LogInfo(MsgDeletingResource, *resource.ID)

		resourceType := *resource.Type
		resourceID := *resource.ID
		g.Go(func() error {
			if err := groupCtx.Err(); err != nil {
				return err
			}
			started[i] = true
			result, err := client.DeleteResource(groupCtx, resourceType, resourceID, force)
			if err != nil && !clients.Is404Error(err) {
				failed[i] = true
				return err
			}
			missing[i] = !result.Deleted || clients.Is404Error(err)
			results[i] = result
			return nil
		})
	}

	err = g.Wait()
	// Warn after the parallel deletes finish, because output isn't safe for concurrent use.
	for i, result := range results {
		if len(result.SkippedRecipeDeployments) > 0 {
			LogSkippedRecipeDeployments(out, *selected[i].ID, result)
		}
	}
	listed := map[string]generated.GenericResource{}
	for _, resource := range selected {
		if resource.ID != nil {
			listed[deleteResourceKey(*resource.ID)] = resource
		}
	}
	secretIDs := slices.Sorted(maps.Keys(managedSecrets))
	if err != nil {
		if force {
			// A sent delete may still finish on the server, and a sent producer delete may have deleted its managed
			// secret. A retry can't list their pending deployments once they are gone, so warn about them now.
			for i, resource := range selected {
				if failed[i] {
					LogMaySkipRecipeDeployments(out, *resource.ID, PendingRecipeDeployments(resource.Properties))
				}
			}
			ownerIndex := map[string]int{}
			for i, resource := range selected {
				if resource.ID != nil {
					ownerIndex[deleteResourceKey(*resource.ID)] = i
				}
			}
			for _, id := range secretIDs {
				i := ownerIndex[deleteResourceKey(managedSecrets[id])]
				if started[i] && !missing[i] {
					LogMaySkipRecipeDeployments(out, *listed[id].ID, PendingRecipeDeployments(listed[id].Properties))
				}
			}
		}
		return err
	}
	if len(managedSecrets) == 0 {
		return ctx.Err()
	}
	missingOwners := map[string]bool{}
	for i, resource := range selected {
		if missing[i] {
			missingOwners[deleteResourceKey(*resource.ID)] = true
		}
	}

	// Wait cancels the first group's context even on success. Start from the caller's context.
	waitCtx, cancel := context.WithTimeout(ctx, managedSecretDeleteTimeout)
	defer cancel()
	g, groupCtx = errgroup.WithContext(waitCtx)
	g.SetLimit(maxParallelDeletes)
	skipped := make([][]string, len(secretIDs))
	waitErrs := make([]error, len(secretIDs))
	for i, id := range secretIDs {
		owner := managedSecrets[id]
		deleteOrphan := missingOwners[deleteResourceKey(owner)]
		if deleteOrphan {
			out.LogInfo("  Resource %s is already absent; cleaning up its remaining managed secret %s...", owner, id)
		}
		pending := PendingRecipeDeployments(listed[id].Properties)
		g.Go(func() error {
			skipped[i], waitErrs[i] = waitForManagedSecretDeletion(groupCtx, client, id, owner, pending, deleteOrphan, force)
			return waitErrs[i]
		})
	}
	err = g.Wait()
	// Warn after the waits finish, because output isn't safe for concurrent use.
	for i, id := range secretIDs {
		switch {
		case len(skipped[i]) == 0:
		case waitErrs[i] == nil:
			out.LogInfo(MsgManagedSecretSkippedRecipeDeployments, *listed[id].ID, strings.Join(skipped[i], ", "))
		default:
			LogMaySkipRecipeDeployments(out, *listed[id].ID, skipped[i])
		}
	}
	return err
}

// deleteDelegatesFirst drains each binding before the parallel owner wave. The parent application
// is still live here, and concurrent delegate deletes would compete for the same owner claim.
// A binding can affect ordering but never expand the user's selection.
func deleteDelegatesFirst(ctx context.Context, client clients.ApplicationsManagementClient, out output.Interface, selected []generated.GenericResource, force bool) ([]generated.GenericResource, error) {
	rest := make([]generated.GenericResource, 0, len(selected))
	for _, resource := range selected {
		status, _ := resource.Properties["status"].(map[string]any)
		target, _ := status["delegationTarget"].(string)
		if target == "" || resource.ID == nil || resource.Type == nil {
			rest = append(rest, resource)
			continue
		}
		out.LogInfo(MsgDeletingResource, *resource.ID)
		result, err := client.DeleteResource(ctx, *resource.Type, *resource.ID, force)
		if err != nil && !clients.Is404Error(err) {
			return nil, fmt.Errorf("failed to remove delegate %s before owner cleanup: %w", *resource.ID, err)
		}
		LogSkippedRecipeDeployments(out, *resource.ID, result)
	}
	return rest, nil
}

// PendingRecipeDeployments reads status.pendingRecipeDeployments from a resource's properties.
func PendingRecipeDeployments(properties map[string]any) []string {
	status, _ := properties["status"].(map[string]any)
	raw, _ := status["pendingRecipeDeployments"].([]any)
	pending := []string{}
	for _, item := range raw {
		if id, ok := item.(string); ok {
			pending = append(pending, id)
		}
	}
	return pending
}

func deleteResourceKey(id string) string {
	return strings.ToLower(strings.TrimSuffix(id, "/"))
}

// ManagedSecretID returns the ID of the managed Radius.Security/secrets resource that a resource with an ID
// references through properties.secrets.name, or "" when it references none. The public name is resolved in the
// resource's root scope. The ID is lowercase, because resource IDs are parsed in lowercase.
func ManagedSecretID(resource generated.GenericResource) (string, error) {
	raw, exists := resource.Properties[schemautil.SecretsBlockPropertyName]
	if !exists || raw == nil {
		return "", nil
	}
	secrets, ok := raw.(map[string]any)
	if !ok {
		return "", fmt.Errorf("resource %q has invalid properties.secrets: expected an object", *resource.ID)
	}
	rawName, exists := secrets[schemautil.SecretNameReferenceKey]
	if !exists {
		return "", nil
	}
	name, ok := rawName.(string)
	if !ok || len(validation.IsDNS1123Label(strings.ToLower(name))) != 0 {
		return "", fmt.Errorf("resource %q has invalid properties.secrets.name: expected a secret resource name", *resource.ID)
	}
	ownerID, err := resources.ParseResource(deleteResourceKey(*resource.ID))
	if err != nil {
		return "", fmt.Errorf("cannot resolve managed secret for resource %q: %w", *resource.ID, err)
	}
	return deleteResourceKey(ownerID.RootScope() + "/providers/" + managedSecretResourceType + "/" + name), nil
}

// ManagedSecretPendingRecipeDeployments reads the pending recipe deployments of the managed secret that resource
// references, before a forced delete of resource deletes the secret with force. It returns the secret's ID as the
// server reports it, or "" when the resource has none or the secret is gone.
func ManagedSecretPendingRecipeDeployments(ctx context.Context, client clients.ApplicationsManagementClient, resource generated.GenericResource) (string, []string, error) {
	if resource.ID == nil {
		return "", nil, nil
	}
	secretID, err := ManagedSecretID(resource)
	if err != nil || secretID == "" {
		return "", nil, err
	}
	secret, err := client.GetResource(ctx, managedSecretResourceType, secretID)
	if clients.Is404Error(err) {
		return "", nil, nil
	}
	if err != nil {
		return secretID, nil, err
	}
	if secret.ID != nil {
		secretID = *secret.ID
	}
	return secretID, PendingRecipeDeployments(secret.Properties), nil
}

// LogMaySkipRecipeDeployments warns about the pending recipe deployments of a managed secret that may have been deleted
// with force.
func LogMaySkipRecipeDeployments(out output.Interface, secretID string, pending []string) {
	if len(pending) > 0 {
		out.LogInfo(MsgMaySkipRecipeDeployments, secretID, strings.Join(pending, ", "))
	}
}

// selectedManagedSecrets maps selected secret IDs to selected producer IDs. The public name is
// resolved in the producer's root scope, not the workspace scope or a guessed naming convention.
func selectedManagedSecrets(selected []generated.GenericResource) (map[string]string, error) {
	addressable := map[string]generated.GenericResource{}
	for _, resource := range selected {
		if resource.ID != nil && resource.Type != nil {
			addressable[deleteResourceKey(*resource.ID)] = resource
		}
	}

	owners := map[string]string{}
	for _, resource := range selected {
		if resource.ID == nil || resource.Type == nil {
			continue
		}
		secretID, err := ManagedSecretID(resource)
		if err != nil {
			return nil, err
		}
		if secretID == "" {
			continue
		}
		key := deleteResourceKey(secretID)
		child, selected := addressable[key]
		if !selected {
			continue
		}
		if !strings.EqualFold(*child.Type, managedSecretResourceType) {
			return nil, fmt.Errorf("managed secret %q has unexpected resource type %q", *child.ID, *child.Type)
		}
		if other, exists := owners[key]; exists && !strings.EqualFold(other, *resource.ID) {
			return nil, fmt.Errorf("managed secret %q is claimed by both %q and %q", *child.ID, other, *resource.ID)
		}
		owners[key] = *resource.ID
	}

	for child := range owners {
		seen := map[string]bool{}
		for id := child; owners[id] != ""; id = deleteResourceKey(owners[id]) {
			if seen[id] {
				return nil, fmt.Errorf("managed secret ownership cycle involving %q", child)
			}
			seen[id] = true
		}
	}
	return owners, nil
}

// waitForManagedSecretDeletion waits until the managed secret is gone. For a forced delete it returns the recipe
// deployments that may have been skipped, even when the wait fails: the exact list from a delete rad sent itself, or
// else the secret's last seen pending deployments, starting from pending.
func waitForManagedSecretDeletion(ctx context.Context, client clients.ApplicationsManagementClient, id, owner string, pending []string, deleteOrphan, force bool) ([]string, error) {
	lastState := "unknown"
	deletedByRad := false
	err := wait.PollUntilContextCancel(ctx, managedSecretPollInterval, true, func(ctx context.Context) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		secret, err := client.GetResource(ctx, managedSecretResourceType, id)
		if clients.Is404Error(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if !deletedByRad {
			pending = PendingRecipeDeployments(secret.Properties)
		}
		lastState = "unknown"
		if raw, exists := secret.Properties["provisioningState"]; exists && raw != nil {
			state, ok := raw.(string)
			if !ok {
				return false, fmt.Errorf("invalid properties.provisioningState: expected a string")
			}
			lastState = state
		}
		failed := strings.EqualFold(lastState, string(v1.ProvisioningStateFailed)) || strings.EqualFold(lastState, string(v1.ProvisioningStateCanceled))
		// A missing producer may still have an earlier cascade in flight. Only submit a new
		// DELETE once the secret is terminal, even when the caller requested force.
		if deleteOrphan && (lastState == "" || strings.EqualFold(lastState, string(v1.ProvisioningStateSucceeded)) || failed) {
			result, err := client.DeleteResource(ctx, managedSecretResourceType, id, force)
			if err != nil && !clients.Is404Error(err) {
				return false, err
			}
			if err == nil && result.Deleted {
				// rad's own delete reports exactly what it skipped.
				deletedByRad = true
				pending = result.SkippedRecipeDeployments
			}
			deleteOrphan = false
			return false, nil
		}
		if failed {
			return false, fmt.Errorf("managed secret cleanup reached state %q", lastState)
		}
		return false, nil
	})
	if err != nil {
		err = fmt.Errorf("managed secret %q for resource %q was not confirmed deleted (last state %q); application/environment deletion stopped, inspect the secret before retrying: %w", id, owner, lastState, err)
	}
	if !force {
		return nil, err
	}
	return pending, err
}

// describeResource returns the most identifying label available for a resource, for use in
// messages about resources that cannot be deleted.
func describeResource(resource generated.GenericResource) string {
	switch {
	case resource.ID != nil:
		return *resource.ID
	case resource.Name != nil:
		return *resource.Name
	default:
		return "an unnamed resource"
	}
}

// ListApplicationsInEnvironment lists the Radius.Core applications in the workspace scope
// whose properties.environment references the given environment ID.
func ListApplicationsInEnvironment(ctx context.Context, client *corerpv20250801.ApplicationsClient, workspace *workspaces.Workspace, environmentID string) ([]corerpv20250801.ApplicationResource, error) {
	results := []corerpv20250801.ApplicationResource{}

	pager := client.NewListByScopePager(workspace.Scope, &corerpv20250801.ApplicationsClientListByScopeOptions{})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}

		for _, application := range page.Value {
			if application == nil || application.Properties == nil || application.Properties.Environment == nil {
				continue
			}

			if strings.EqualFold(*application.Properties.Environment, environmentID) {
				results = append(results, *application)
			}
		}
	}

	return results, nil
}

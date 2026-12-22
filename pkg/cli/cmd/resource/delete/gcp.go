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

package delete

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"

	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd"
	"github.com/radius-project/radius/pkg/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_gcp "github.com/radius-project/radius/pkg/ucp/resources/gcp"
	resources_radius "github.com/radius-project/radius/pkg/ucp/resources/radius"
	"github.com/radius-project/radius/pkg/version"
)

// isGCPType reports whether a resource type is a GCP type, such as GCP.PubSub/Topic, which a template deploys by
// alias through UCP's GCP plane rather than as a Radius resource.
func isGCPType(resourceType string) bool {
	return strings.HasPrefix(strings.ToLower(resourceType), "gcp.")
}

// deleteGCPResource deletes the GCP resource a template deployed under the alias r.ResourceName, in the GCP scope of
// the environment, as the owner rad deploy used for it, and waits for UCP to finish.
func (r *Runner) deleteGCPResource(ctx context.Context) error {
	clientFactory, err := cmd.InitializeRadiusCoreClientFactory(ctx, r.Workspace)
	if err != nil {
		return err
	}
	envName, envScope := r.EnvironmentNameOrID, r.Workspace.Scope
	if id, err := resources.ParseResource(r.EnvironmentNameOrID); err == nil {
		envName, envScope = id.Name(), id.RootScope()
	}
	env, err := clientFactory.NewEnvironmentsClient().Get(ctx, envScope, envName, nil)
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the environment %q.", envName)
	}
	if env.Properties == nil || env.Properties.Providers == nil || env.Properties.Providers.Gcp == nil {
		return clierrors.Message("The environment %q has no GCP provider. Set one with rad env update --gcp-project and --gcp-region.", envName)
	}
	gcp := env.Properties.Providers.Gcp
	id := resources_gcp.Scope(to.String(gcp.ProjectID), to.String(gcp.Region)) + "/providers/" + r.FullyQualifiedResourceTypeName + "/" + url.PathEscape(r.ResourceName)

	applicationID := ""
	if r.ApplicationName != "" {
		applicationID = r.Workspace.Scope + "/providers/Radius.Core/applications/" + r.ApplicationName
	}
	parsedScope, err := resources.ParseScope(r.Workspace.Scope)
	if err != nil {
		return err
	}
	owner := sdkclients.AWSDeploymentOwner(parsedScope.FindScope(resources_radius.ScopeResourceGroups), applicationID, to.String(env.ID))

	if !r.Confirm {
		confirmed, err := r.confirm(fmt.Sprintf("Are you sure you want to delete the GCP resource %q of type %s from %s? This deletes it in GCP.", r.ResourceName, r.FullyQualifiedResourceTypeName, to.String(gcp.ProjectID)))
		if err != nil || !confirmed {
			return err
		}
	}

	connection, err := r.Workspace.Connect(ctx)
	if err != nil {
		return err
	}
	deleted, err := deleteWithOwner(ctx, connection, id, owner)
	if err != nil {
		return err
	}
	if deleted {
		r.Output.LogInfo("%s/%s deleted", r.FullyQualifiedResourceTypeName, r.ResourceName)
	} else {
		r.Output.LogInfo("%s/%s not found", r.FullyQualifiedResourceTypeName, r.ResourceName)
	}
	return nil
}

// deleteWithOwner sends DELETE id with the owner header and waits for the operation UCP returns. It returns false when
// UCP has no record of the alias (204).
func deleteWithOwner(ctx context.Context, connection sdk.Connection, id string, owner string) (bool, error) {
	options := sdk.NewClientOptions(connection)
	pipeline := runtime.NewPipeline("rad", version.Channel(), runtime.PipelineOptions{}, &options.ClientOptions)
	request, err := runtime.NewRequest(ctx, http.MethodDelete, strings.TrimSuffix(connection.Endpoint(), "/")+id+"?api-version=2025-08-01-preview")
	if err != nil {
		return false, err
	}
	request.Raw().Header.Set(sdkclients.AWSResourceOwnerHeader, owner)
	response, err := pipeline.Do(request)
	if err != nil {
		return false, err
	}
	switch response.StatusCode {
	case http.StatusNoContent:
		return false, nil
	case http.StatusOK:
		return true, nil
	case http.StatusAccepted:
		poller, err := runtime.NewPoller[struct{}](response, pipeline, nil)
		if err != nil {
			return false, err
		}
		if _, err := poller.PollUntilDone(ctx, nil); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, runtime.NewResponseError(response)
	}
}

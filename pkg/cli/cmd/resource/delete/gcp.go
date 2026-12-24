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
	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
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

// mayBeCloudType reports whether a resource type may be a type of a cloud a cloud provider plugin serves, such as
// STACKIT.ObjectStorage/Bucket: its namespace is not a Radius one. The environment's clouds decide.
func mayBeCloudType(resourceType string) bool {
	namespace := strings.ToLower(strings.SplitN(resourceType, ".", 2)[0])
	return namespace != "applications" && namespace != "radius" && namespace != "microsoft"
}

// cloudScope returns the scope of a cloud type in the environment, and the cloud's name, or "" when the environment
// has no scope for the type's cloud. The GCP provider's typed fields and the clouds map both give one.
func cloudScope(providers *corerpv20250801.Providers, resourceType string) (string, string) {
	if providers == nil {
		return "", ""
	}
	if isGCPType(resourceType) && providers.Gcp != nil {
		return resources_gcp.Scope(to.String(providers.Gcp.ProjectID), to.String(providers.Gcp.Region)), "GCP"
	}
	namespace := strings.ToLower(strings.SplitN(resourceType, ".", 2)[0])
	if cloud := providers.Clouds[namespace]; cloud != nil && to.String(cloud.Scope) != "" {
		return to.String(cloud.Scope), strings.SplitN(resourceType, ".", 2)[0]
	}
	return "", ""
}

// deleteCloudResource deletes the cloud resource a template deployed under the alias r.ResourceName, in the cloud's
// scope in the environment, as the owner rad deploy used for it, and waits for UCP to finish. handled is false when
// the environment has no scope for the type's cloud, so the type is not a cloud type.
func (r *Runner) deleteCloudResource(ctx context.Context) (handled bool, err error) {
	clientFactory, err := cmd.InitializeRadiusCoreClientFactory(ctx, r.Workspace)
	if err != nil {
		return true, err
	}
	envName, envScope := r.EnvironmentNameOrID, r.Workspace.Scope
	if id, err := resources.ParseResource(r.EnvironmentNameOrID); err == nil {
		envName, envScope = id.Name(), id.RootScope()
	}
	env, err := clientFactory.NewEnvironmentsClient().Get(ctx, envScope, envName, nil)
	if err != nil && !isGCPType(r.FullyQualifiedResourceTypeName) {
		// Not a Radius.Core environment, or none: the type is not a cloud's.
		return false, nil
	} else if err != nil {
		return true, clierrors.MessageWithCause(err, "Failed to read the environment %q.", envName)
	}
	if env.Properties == nil {
		return false, nil
	}
	scope, cloud := cloudScope(env.Properties.Providers, r.FullyQualifiedResourceTypeName)
	if scope == "" {
		if isGCPType(r.FullyQualifiedResourceTypeName) {
			return true, clierrors.Message("The environment %q has no GCP provider. Set one with rad env update --gcp-project and --gcp-region.", envName)
		}
		return false, nil
	}
	id := scope + "/providers/" + r.FullyQualifiedResourceTypeName + "/" + url.PathEscape(r.ResourceName)

	applicationID := ""
	if r.ApplicationName != "" {
		applicationID = r.Workspace.Scope + "/providers/Radius.Core/applications/" + r.ApplicationName
	}
	parsedScope, err := resources.ParseScope(r.Workspace.Scope)
	if err != nil {
		return true, err
	}
	owner := sdkclients.AWSDeploymentOwner(parsedScope.FindScope(resources_radius.ScopeResourceGroups), applicationID, to.String(env.ID))

	if !r.Confirm {
		confirmed, err := r.confirm(fmt.Sprintf("Are you sure you want to delete the %s resource %q of type %s from %s? This deletes it in %s.", cloud, r.ResourceName, r.FullyQualifiedResourceTypeName, scope, cloud))
		if err != nil || !confirmed {
			return true, err
		}
	}

	connection, err := r.Workspace.Connect(ctx)
	if err != nil {
		return true, err
	}
	deleted, err := deleteWithOwner(ctx, connection, id, owner)
	if err != nil {
		return true, err
	}
	if deleted {
		r.Output.LogInfo("%s/%s deleted", r.FullyQualifiedResourceTypeName, r.ResourceName)
	} else {
		r.Output.LogInfo("%s/%s not found", r.FullyQualifiedResourceTypeName, r.ResourceName)
	}
	return true, nil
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

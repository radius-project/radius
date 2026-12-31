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

package list

import (
	"context"
	"strings"

	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/clients"
	"github.com/radius-project/radius/pkg/cli/clients_new/generated"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/cmd/resource/cloud"
	"github.com/radius-project/radius/pkg/cli/cmd/resourcetype/common"
	"github.com/radius-project/radius/pkg/cli/connections"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/objectformats"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	corerpv20250801 "github.com/radius-project/radius/pkg/corerp/api/v20250801preview"
	"github.com/radius-project/radius/pkg/corerp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/spf13/cobra"
)

// NewCommand creates a new Cobra command and a Runner to list resources of a specified type, or all resources
// regardless of type, in a Radius.Core application or environment. It adds flags for application name,
// environment name, resource group, output and workspace.
func NewCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := NewRunner(factory)

	cmd := &cobra.Command{
		Use:   "list [resourceType]",
		Short: "Lists resources",
		Long: `List all resources of a specified type. If no resource type is given, lists all resources of any type in an environment or application.

Applications and environments given with '-a/--application' and '-e/--environment' are Radius.Core/applications and Radius.Core/environments resources.
A resource type with no application or environment lists every resource of that type in the resource group, including Applications.* resource types.`,
		Example: `
# list all resources of a specified type in the resource group
rad resource list Radius.Compute/containers
rad resource list Radius.Data/redisCaches

# list all resources of a specified type in an application
rad resource list Radius.Compute/containers --application icecream-store

# list all resources of a specified type in an application (shorthand flag)
rad resource list Radius.Compute/containers -a icecream-store

# list all resources of a specified type in a specified environment
rad resource list Radius.Compute/containers -e not-default-env

# list all resources of any type in the default environment
rad resource list

# list all resources of any type in a specified environment
rad resource list -e not-default-env

# list all resources of any type in an application
rad resource list -a icecream-store

# list the resources of a cloud type that templates deployed in the environment's scope for the cloud
rad resource list GCP.Storage/Bucket -e my-env
`,
		Args: cobra.MaximumNArgs(1),
		RunE: framework.RunCommand(runner),
	}

	commonflags.AddApplicationNameFlag(cmd)
	commonflags.AddEnvironmentNameFlag(cmd)
	commonflags.AddResourceGroupFlag(cmd)
	commonflags.AddOutputFlag(cmd)
	commonflags.AddWorkspaceFlag(cmd)

	return cmd, runner
}

// Runner is the runner implementation for the `rad resource list` command.
type Runner struct {
	ConfigHolder              *framework.ConfigHolder
	UCPClientFactory          *v20231001preview.ClientFactory
	RadiusCoreClientFactory   *corerpv20250801.ClientFactory
	ConnectionFactory         connections.Factory
	Output                    output.Interface
	Workspace                 *workspaces.Workspace
	ApplicationName           string
	ApplicationID             string
	EnvironmentNameOrID       string
	Format                    string
	ResourceType              string
	ResourceTypeSuffix        string
	ResourceProviderNamespace string

	// cloudEnvironment is the environment whose scope for a cloud holds a cloud type's resources, such as a
	// GCP.Storage/Bucket's. The environment's clouds decide whether the type is a cloud's.
	cloudEnvironment string
}

// NewRunner creates a new instance of the `rad resource list` runner.
func NewRunner(factory framework.Factory) *Runner {
	return &Runner{
		ConfigHolder:      factory.GetConfigHolder(),
		ConnectionFactory: factory.GetConnectionFactory(),
		Output:            factory.GetOutput(),
	}
}

// Validate runs validation for the `rad resource list` command.
//

// Validate checks the command line args, workspace, scope, application name, resource type and output format, and
// returns an error if any of these are invalid.
func (r *Runner) Validate(cmd *cobra.Command, args []string) error {
	workspace, err := cli.RequireWorkspace(cmd, r.ConfigHolder.Config)
	if err != nil {
		return err
	}
	r.Workspace = workspace

	scope, err := cli.RequireScope(cmd, *r.Workspace)
	if err != nil {
		return err
	}
	r.Workspace.Scope = scope

	applicationName, err := cli.ReadApplicationName(cmd, *workspace)
	if err != nil {
		return err
	}
	r.ApplicationName = applicationName

	environmentFlag, err := cmd.Flags().GetString("environment")
	if err != nil {
		return err
	}

	if r.ApplicationName != "" && environmentFlag != "" {
		return clierrors.Message("The '-e/--environment' flag cannot be combined with '-a/--application'. An application belongs to a single environment.")
	}

	if r.ApplicationName != "" {
		err = r.resolveApplication()
		if err != nil {
			return err
		}
	}

	if len(args) > 0 {
		r.ResourceProviderNamespace, r.ResourceTypeSuffix, err = cli.RequireFullyQualifiedResourceType(args)
		if err != nil {
			return err
		}
		r.ResourceType = r.ResourceProviderNamespace + "/" + r.ResourceTypeSuffix

		if environmentFlag != "" {
			// A resource type was given along with the environment flag, so scope the typed list to that environment.
			r.EnvironmentNameOrID, err = r.requireEnvironmentNameOrID(cmd, args)
			if err != nil {
				return err
			}
		}
		if cloud.MayBeType(r.ResourceType) && r.ApplicationName == "" {
			r.cloudEnvironment = r.EnvironmentNameOrID
			if r.cloudEnvironment == "" {
				r.cloudEnvironment, _ = cli.RequireEnvironmentNameOrID(cmd, args, *r.Workspace)
			}
		}
	} else if r.ApplicationName == "" {
		// No resource type or application was given, so list all resources (of any type) in an environment.
		r.EnvironmentNameOrID, err = r.requireEnvironmentNameOrID(cmd, args)
		if err != nil {
			return err
		}
	}

	format, err := cli.RequireOutput(cmd)
	if err != nil {
		return err
	}
	r.Format = format

	return nil
}

// Run runs the `rad resource list` command.
//

// Run checks if an application name is provided and if so, checks if the application exists in the workspace, then
// lists all resources of the specified type in the application, and finally writes the resources to the output in the
// specified format. If no application name is provided, it lists all resources of the specified type in the
// environment. If no resource type is given, all resources of any type are listed instead. An error is returned if
// the application does not exist in the workspace.
func (r *Runner) Run(ctx context.Context) error {
	env, err := cloud.Find(ctx, r.Workspace, r.cloudEnvironment, r.ResourceType)
	if err != nil {
		return err
	}
	if env != nil {
		connection, err := r.Workspace.Connect(ctx)
		if err != nil {
			return err
		}
		found, err := cloud.List(ctx, connection, env, r.ResourceType)
		if err != nil {
			return err
		}
		resourceList := []generated.GenericResource{}
		for _, resource := range found {
			resourceList = append(resourceList, *resource)
		}
		return r.Output.WriteFormatted(r.Format, resourceList, objectformats.GetGenericResourceTableFormat())
	}

	client, err := r.ConnectionFactory.CreateApplicationsManagementClient(ctx, *r.Workspace)
	if err != nil {
		return err
	}

	var resourceList []generated.GenericResource
	if r.ResourceType == "" {
		if r.ApplicationName == "" {
			resourceList, err = client.ListResourcesInEnvironment(ctx, r.EnvironmentNameOrID)
		} else {
			err = r.requireApplicationExists(ctx)
			if err == nil {
				resourceList, err = client.ListResourcesInApplication(ctx, r.ApplicationID)
			}
		}
	} else {
		// Initialize the client factory if it hasn't been set externally.
		// This allows for flexibility where a test UCPClientFactory can be set externally during testing.
		if r.UCPClientFactory == nil {
			clientFactory, err := cmd.InitializeClientFactory(ctx, r.Workspace)
			if err != nil {
				return err
			}
			r.UCPClientFactory = clientFactory
		}

		var resourceTypeDetails common.ResourceType
		resourceTypeDetails, err = common.GetResourceTypeDetails(ctx, r.ResourceProviderNamespace, r.ResourceTypeSuffix, r.UCPClientFactory)
		if err != nil {
			return err
		}

		// Use the server's casing for the resource type, since the user's input may differ in case.
		r.ResourceType = resourceTypeDetails.Name

		switch {
		case r.ApplicationName != "":
			err = r.requireApplicationExists(ctx)
			if err == nil {
				resourceList, err = client.ListResourcesOfTypeInApplication(ctx, r.ApplicationID, r.ResourceType)
			}
		case r.EnvironmentNameOrID != "":
			resourceList, err = client.ListResourcesOfTypeInEnvironment(ctx, r.EnvironmentNameOrID, r.ResourceType)
		default:
			resourceList, err = client.ListResourcesOfType(ctx, r.ResourceType)
		}
	}
	// When some resource types could not be listed, show the resources that were listed and then
	// report the failed types, rather than hiding the rest of the list behind one bad type.
	if err != nil && !clients.IsResourceEnumerationError(err) {
		return err
	}

	if writeErr := r.Output.WriteFormatted(r.Format, resourceList, objectformats.GetGenericResourceTableFormat()); writeErr != nil {
		return writeErr
	}

	if err != nil {
		return clierrors.Message("Some resource types could not be listed, so the list above may be incomplete: %v", err)
	}

	return nil
}

// requireApplicationExists returns a user-facing error if r.ApplicationName does not exist in the workspace.
func (r *Runner) requireApplicationExists(ctx context.Context) error {
	if r.RadiusCoreClientFactory == nil {
		clientFactory, err := cmd.InitializeRadiusCoreClientFactory(ctx, r.Workspace)
		if err != nil {
			return err
		}
		r.RadiusCoreClientFactory = clientFactory
	}

	_, err := r.RadiusCoreClientFactory.NewApplicationsClient().Get(ctx, r.Workspace.Scope, r.ApplicationName, nil)
	if clients.Is404Error(err) {
		return clierrors.Message("The application %q could not be found in workspace %q. Make sure you specify the correct application with '-a/--application'.", r.ApplicationName, r.Workspace.Name)
	}
	return err
}

func (r *Runner) requireEnvironmentNameOrID(command *cobra.Command, args []string) (string, error) {
	environmentNameOrID, err := cli.RequireEnvironmentNameOrID(command, args, *r.Workspace)
	if err != nil {
		return "", err
	}

	if !strings.HasPrefix(environmentNameOrID, resources.SegmentSeparator) {
		return cmd.EnvironmentID(r.Workspace.Scope, environmentNameOrID), nil
	}

	environmentID, err := resources.ParseResource(environmentNameOrID)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(environmentID.Type(), datamodel.EnvironmentResourceType_v20250801preview) {
		return "", clierrors.Message("The environment ID %q must reference a %s resource. Pass '-e/--environment' with a %s environment, or run 'rad env switch' to change the workspace default environment.", environmentNameOrID, datamodel.EnvironmentResourceType_v20250801preview, datamodel.EnvironmentResourceType_v20250801preview)
	}
	if err := r.requireWorkspaceScope(environmentID); err != nil {
		return "", err
	}

	return environmentID.String(), nil
}

func (r *Runner) resolveApplication() error {
	if !strings.HasPrefix(r.ApplicationName, resources.SegmentSeparator) {
		r.ApplicationID = cmd.ApplicationID(r.Workspace.Scope, r.ApplicationName)
		return nil
	}

	applicationID, err := resources.ParseResource(r.ApplicationName)
	if err != nil {
		return err
	}
	if !strings.EqualFold(applicationID.Type(), datamodel.ApplicationResourceType_v20250801preview) {
		return clierrors.Message("The application ID %q must reference a %s resource.", r.ApplicationName, datamodel.ApplicationResourceType_v20250801preview)
	}
	if err := r.requireWorkspaceScope(applicationID); err != nil {
		return err
	}

	r.ApplicationName = applicationID.Name()
	r.ApplicationID = applicationID.String()
	return nil
}

// requireWorkspaceScope rejects resource IDs outside the workspace scope. Listing only enumerates
// resources within the workspace scope, so an out-of-scope ID would silently filter everything out.
func (r *Runner) requireWorkspaceScope(id resources.ID) error {
	if strings.EqualFold(id.RootScope(), r.Workspace.Scope) {
		return nil
	}

	return clierrors.Message("The resource ID %q is in scope %q, but workspace %q is scoped to %q. Switch to a workspace with a matching scope to list its resources.", id.String(), id.RootScope(), r.Workspace.Name, r.Workspace.Scope)
}

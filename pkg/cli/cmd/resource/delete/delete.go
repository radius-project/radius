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

package delete

import (
	"context"
	"fmt"

	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/clients"
	generated "github.com/radius-project/radius/pkg/cli/clients_new/generated"
	"github.com/radius-project/radius/pkg/cli/cmd"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/connections"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/prompt"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/spf13/cobra"
)

const (
	deleteConfirmationWithoutApplicationOrEnvironment = "Are you sure you want to delete resource '%v' of type %v?"
	deleteConfirmationWithoutApplication              = "Are you sure you want to delete resource '%v' of type %v from environment '%v'?"
	deleteConfirmationWithApplication                 = "Are you sure you want to delete resource '%v' of type %v in application '%v' from environment '%v'?"
)

// NewCommand creates an instance of the command and runner for the `rad resource delete` command.
//

// NewCommand creates a new cobra command for deleting a Radius resource, with flags for output, workspace, resource group,
//
//	and confirmation. It returns the command and a Runner to execute the command.
func NewCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := NewRunner(factory)

	cmd := &cobra.Command{
		Use:   "delete [resourceType] [resourceName]",
		Short: "Delete a Radius resource",
		Long:  "Deletes a Radius resource with the given name",
		Example: `
# Delete a container named orders
rad resource delete Radius.Compute/containers orders

# Force delete a resource that is stuck in a non-terminal state
rad resource delete Radius.Compute/containers orders --force

# Delete the GCP resource a template deployed under the alias jobs, in the environment's GCP project
rad resource delete GCP.PubSub/Topic jobs --environment my-env`,
		Args: cobra.ExactArgs(2),
		RunE: framework.RunCommand(runner),
	}

	commonflags.AddOutputFlag(cmd)
	commonflags.AddWorkspaceFlag(cmd)
	commonflags.AddResourceGroupFlag(cmd)
	commonflags.AddConfirmationFlag(cmd)
	commonflags.AddForceFlag(cmd)
	commonflags.AddEnvironmentNameFlag(cmd)
	commonflags.AddApplicationNameFlag(cmd)

	return cmd, runner
}

// Runner is the runner implementation for the `rad resource delete` command.
type Runner struct {
	ConfigHolder                   *framework.ConfigHolder
	ConnectionFactory              connections.Factory
	Output                         output.Interface
	Workspace                      *workspaces.Workspace
	FullyQualifiedResourceTypeName string
	ResourceName                   string
	Format                         string

	InputPrompter prompt.Interface
	Confirm       bool
	Force         bool

	// EnvironmentNameOrID and ApplicationName are the environment and application a GCP resource was deployed with,
	// which give its GCP scope and its owner.
	EnvironmentNameOrID string
	ApplicationName     string
}

// NewRunner creates a new instance of the `rad resource delete` runner.
func NewRunner(factory framework.Factory) *Runner {
	return &Runner{
		ConfigHolder:      factory.GetConfigHolder(),
		ConnectionFactory: factory.GetConnectionFactory(),
		Output:            factory.GetOutput(),
		InputPrompter:     factory.GetPrompter(),
	}
}

// Validate runs validation for the `rad resource delete` command.
//

// Validate checks the workspace, scope, resource type and name, output format, and confirmation flag from the
// command line arguments and sets them in the Runner struct. It returns an error if any of these values are invalid.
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

	resourceProviderName, resourceTypeName, resourceName, err := cli.RequireFullyQualifiedResourceTypeAndName(args)
	if err != nil {
		return err
	}
	r.FullyQualifiedResourceTypeName = resourceProviderName + "/" + resourceTypeName
	r.ResourceName = resourceName

	if isGCPType(r.FullyQualifiedResourceTypeName) {
		if r.EnvironmentNameOrID, err = cli.RequireEnvironmentNameOrID(cmd, args, *r.Workspace); err != nil {
			return err
		}
		if r.ApplicationName, err = cmd.Flags().GetString("application"); err != nil {
			return err
		}
	} else if mayBeCloudType(r.FullyQualifiedResourceTypeName) {
		// The environment's clouds decide whether the type is a cloud's; without an environment it isn't.
		r.EnvironmentNameOrID, _ = cli.RequireEnvironmentNameOrID(cmd, args, *r.Workspace)
		if r.ApplicationName, err = cmd.Flags().GetString("application"); err != nil {
			return err
		}
	}

	format, err := cli.RequireOutput(cmd)
	if err != nil {
		return err
	}
	r.Format = format

	yes, err := cmd.Flags().GetBool("yes")
	if err != nil {
		return err
	}
	r.Confirm = yes

	force, err := cmd.Flags().GetBool("force")
	if err != nil {
		return err
	}
	r.Force = force

	return nil
}

// Run runs the `rad resource delete` command.
//

// Run checks if the user has confirmed the deletion of the resource, and if so, attempts to delete the resource and
// logs the result. If an error occurs, it is returned.
func (r *Runner) Run(ctx context.Context) error {
	if r.EnvironmentNameOrID != "" && (isGCPType(r.FullyQualifiedResourceTypeName) || mayBeCloudType(r.FullyQualifiedResourceTypeName)) {
		if handled, err := r.deleteCloudResource(ctx); handled || err != nil {
			return err
		}
	}

	client, err := r.ConnectionFactory.CreateApplicationsManagementClient(ctx, *r.Workspace)
	if err != nil {
		return err
	}

	resource, err := client.GetResource(ctx, r.FullyQualifiedResourceTypeName, r.ResourceName)
	if clients.Is404Error(err) {
		r.Output.LogInfo("%s/%s not found", r.FullyQualifiedResourceTypeName, r.ResourceName)
		return nil
	} else if err != nil {
		return err
	}

	environmentID, applicationID, err := r.extractEnvironmentAndApplicationIDs(ctx, client, resource)
	if err != nil {
		return err
	}

	if r.Force {
		r.Output.LogInfo("WARNING: Force deleting a resource in a non-terminal state may leave orphaned external resources that require manual cleanup.")
	}

	cmd.WarnSharedOutputResources(ctx, client, r.Output, r.FullyQualifiedResourceTypeName+"/"+r.ResourceName, []generated.GenericResource{resource})

	// Prompt user to confirm deletion
	if !r.Confirm {
		var promptMessage string
		if applicationID.IsEmpty() && environmentID.IsEmpty() {
			promptMessage = fmt.Sprintf(deleteConfirmationWithoutApplicationOrEnvironment, r.ResourceName, r.FullyQualifiedResourceTypeName)
		} else if applicationID.IsEmpty() {
			promptMessage = fmt.Sprintf(deleteConfirmationWithoutApplication, r.ResourceName, r.FullyQualifiedResourceTypeName, environmentID.Name())
		} else {
			promptMessage = fmt.Sprintf(deleteConfirmationWithApplication, r.ResourceName, r.FullyQualifiedResourceTypeName, applicationID.Name(), environmentID.Name())
		}

		confirmed, err := prompt.YesOrNoPrompt(promptMessage, prompt.ConfirmNo, r.InputPrompter)
		if err != nil {
			return err
		}
		if !confirmed {
			return nil
		}
	}

	// A forced delete also deletes the resource's managed secret with force. Read the secret's pending recipe
	// deployments first, because they can't be listed once the secret is gone.
	var secretID string
	var secretPending []string
	if r.Force {
		var readErr error
		secretID, secretPending, readErr = cmd.ManagedSecretPendingRecipeDeployments(ctx, client, resource)
		if readErr != nil {
			defer r.Output.LogInfo(cmd.MsgManagedSecretPendingUnreadable, *resource.ID, readErr)
		}
	}

	result, err := client.DeleteResource(ctx, r.FullyQualifiedResourceTypeName, r.ResourceName, r.Force)
	// A failed delete may still have deleted the secret, or finish deleting the resource on the server. An owner
	// that was already gone left its secret alone.
	if r.Force && !clients.Is404Error(err) && (err != nil || result.Deleted) {
		defer cmd.LogMaySkipRecipeDeployments(r.Output, secretID, secretPending)
		if err != nil && resource.ID != nil {
			defer cmd.LogMaySkipRecipeDeployments(r.Output, *resource.ID, cmd.PendingRecipeDeployments(resource.Properties))
		}
	}
	if err != nil {
		return err
	}

	if result.Deleted {
		r.Output.LogInfo("%s/%s deleted", r.FullyQualifiedResourceTypeName, r.ResourceName)
		cmd.LogSkippedRecipeDeployments(r.Output, r.FullyQualifiedResourceTypeName+"/"+r.ResourceName, result)
	} else {
		r.Output.LogInfo("%s/%s not found", r.FullyQualifiedResourceTypeName, r.ResourceName)
	}

	return nil
}

func (r *Runner) extractEnvironmentAndApplicationIDs(ctx context.Context, client clients.ApplicationsManagementClient, resource generated.GenericResource) (environmentID resources.ID, applicationID resources.ID, err error) {
	// Note: The following cases are all possible:
	//
	// 1. The resource has an environment and an application. (common case for a standard resource)
	// 2. The resource has an environment but no application. (possible case for a *shared* standard resource)
	// 3. The resource has an application but no environment. (common case for a *core* resource like a container)
	//		- In this case, the environment can be looked up through the application
	//		- See: https://github.com/radius-project/radius/issues/2928
	// 4. The resource has no environment or application. (eg: a Bicep deployment)
	if resource.Properties["environment"] != nil {
		environmentID, err = convertToResourceID(resource.Properties["environment"])
		if err != nil {
			return resources.ID{}, resources.ID{}, err
		}
	}

	if resource.Properties["application"] != nil {
		applicationID, err = convertToResourceID(resource.Properties["application"])
		if err != nil {
			return resources.ID{}, resources.ID{}, err
		}
	}

	// Detect case 4: (no environment or application)
	if environmentID.IsEmpty() && applicationID.IsEmpty() {
		return resources.ID{}, resources.ID{}, nil
	}

	// At this point we have the environment and application IDs **if** they were returned by
	// the API. That covers case 1 & 2. Now we need to handle case 3, by doing an additional
	// lookup.
	if !environmentID.IsEmpty() {
		return environmentID, applicationID, nil // Case 1 or Case 2
	}

	if applicationID.IsEmpty() {
		return resources.ID{}, resources.ID{}, nil
	}

	application, err := client.GetApplication(ctx, applicationID.String())
	if clients.Is404Error(err) {
		// Ignore 404s for this case, and just assume there is no application. The user is
		// likely just doing cleanup and we don't want to block them.
		return environmentID, resources.ID{}, nil
	} else if err != nil {
		return resources.ID{}, resources.ID{}, err
	}

	environmentID, err = resources.ParseResource(*application.Properties.Environment)
	if err != nil {
		return resources.ID{}, resources.ID{}, err
	}

	return environmentID, applicationID, nil
}

func convertToResourceID(value any) (resources.ID, error) {
	resourceIDRaw, ok := value.(string)
	if !ok {
		return resources.ID{}, fmt.Errorf("resource ID is not a string")
	}

	return resources.ParseResource(resourceIDRaw)
}

func (r *Runner) confirm(message string) (bool, error) {
	return prompt.YesOrNoPrompt(message, prompt.ConfirmNo, r.InputPrompter)
}

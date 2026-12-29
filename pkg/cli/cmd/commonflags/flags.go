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

package commonflags

import (
	"fmt"
	"strings"

	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/spf13/cobra"
)

const (
	// AzureSubscriptionIdFlag provides azure subscription Id.
	AzureSubscriptionIdFlag = "azure-subscription-id"
	// AzureResourceGroupFlag provides azure resource group.
	AzureResourceGroupFlag = "azure-resource-group"
	// AWSRegionFlag provides aws region.
	AWSRegionFlag = "aws-region"
	// AWSAccountIdFlag provides aws accound id.
	AWSAccountIdFlag = "aws-account-id"
	// ClearEnvAzureFlag tells the command to clear azure scope on the environment it is configured.
	ClearEnvAzureFlag = "clear-azure"
	// ClearEnvAWSFlag tells the command to clear aws scope on the environment it is configured.
	ClearEnvAWSFlag = "clear-aws"
	// KubernetesNamespaceFlag provides kubernetes namespace.
	KubernetesNamespaceFlag = "kubernetes-namespace"
	// NamespaceFlag is the legacy alias for KubernetesNamespaceFlag.
	NamespaceFlag = "namespace"
	// ClearEnvKubernetesFlag tells the command to clear kubernetes scope on the environment it is configured.
	ClearEnvKubernetesFlag = "clear-kubernetes"

	// AzureScopeTemplate is the scope format for an Azure subscription/resource group pair.
	AzureScopeTemplate = "/subscriptions/%s/resourceGroups/%s"
	// AwsScopeTemplate is the scope format for an AWS account/region pair.
	AwsScopeTemplate = "/planes/aws/aws/accounts/%s/regions/%s"
)

// AddOutputFlag adds a flag to the given command that allows the user to specify the output format of the command's output.
func AddOutputFlag(cmd *cobra.Command) {
	description := fmt.Sprintf("output format (supported formats are %s)", strings.Join(output.SupportedFormats(), ", "))
	cmd.Flags().StringP("output", "o", output.DefaultFormat, description)
}

// AddWorkspaceFlag adds a flag to the given command that allows the user to specify a workspace name.
func AddWorkspaceFlag(cmd *cobra.Command) {
	cmd.Flags().StringP("workspace", "w", "", "The workspace name")
}

// AddResourceGroupFlag adds a flag to the given command that allows the user to specify a Radius resource group name.
func AddResourceGroupFlag(cmd *cobra.Command) {
	cmd.Flags().StringP("group", "g", "", "The resource group name")
}

// AddApplicationNameFlag adds a flag to the given command that allows the user to specify an application name.
func AddApplicationNameFlag(cmd *cobra.Command) {
	cmd.Flags().StringP("application", "a", "", "The application name")
}

// AddConfirmationFlag adds a flag to the given command that allows the user to confirm an action with a boolean value.
func AddConfirmationFlag(cmd *cobra.Command) {
	cmd.Flags().BoolP("yes", "y", false, "The confirmation flag")
}

// AddForceFlag adds a flag to the given command that allows the user to force an operation even when the resource is in a
// non-terminal state or has recipe deployments whose resources Radius can't confirm.
func AddForceFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("force", false, "Force the operation even if the resource is in a non-terminal provisioning state or Radius can't confirm which resources a failed recipe deployment created")
}

// AddEnvironmentNameFlag adds a flag to the given command that allows the user to specify an environment name.
func AddEnvironmentNameFlag(cmd *cobra.Command) {
	cmd.Flags().StringP("environment", "e", "", "The environment name")
}

// AddNamespaceFlag adds a flag to the given command that allows the user to specify a Kubernetes namespace.
func AddNamespaceFlag(cmd *cobra.Command) {
	cmd.Flags().StringP(NamespaceFlag, "n", "", "The Kubernetes namespace")
}

// MarkNamespaceFlagDeprecated marks --namespace as a deprecated alias of --kubernetes-namespace.
// The flag continues to work but Cobra prints a deprecation warning when it is used.
func MarkNamespaceFlagDeprecated(cmd *cobra.Command) {
	_ = cmd.Flags().MarkDeprecated(NamespaceFlag, fmt.Sprintf("use --%s instead", KubernetesNamespaceFlag))
}

// ResolveKubernetesNamespaceFlag returns the namespace specified by either --kubernetes-namespace or
// the legacy --namespace alias. The two flags are expected to be marked mutually exclusive by the caller.
// The boolean return value indicates whether a namespace was explicitly provided.
func ResolveKubernetesNamespaceFlag(cmd *cobra.Command) (string, bool, error) {
	if cmd.Flags().Changed(KubernetesNamespaceFlag) {
		v, err := cmd.Flags().GetString(KubernetesNamespaceFlag)
		if err != nil {
			return "", false, err
		}
		return v, true, nil
	}
	if cmd.Flags().Changed(NamespaceFlag) {
		v, err := cmd.Flags().GetString(NamespaceFlag)
		if err != nil {
			return "", false, err
		}
		return v, true, nil
	}
	return "", false, nil
}

// AddParameterFlag adds a flag to the given command that allows the user to specify parameters for the deployment.
func AddParameterFlag(cmd *cobra.Command) {
	cmd.Flags().StringArrayP("parameters", "p", []string{}, "Specify parameters for the deployment")
}

// AddResourceTypeFlag adds a flag to the given command that allows the user to specify the type of the portable resource this recipe can be consumed by.
func AddResourceTypeFlag(cmd *cobra.Command) {
	cmd.Flags().String("resource-type", "", "Specify the type of the portable resource this recipe can be consumed by")
}

// AddAzureScopeFlags adds flags to a command to specify an Azure subscription and resource group, and marks them as
// required together, as well as mutually exclusive with a flag to clear environment variables.
func AddAzureScopeFlags(cmd *cobra.Command) {
	AddAzureSubscriptionFlag(cmd)
	AddAzureResourceGroupFlag(cmd)
	cmd.MarkFlagsRequiredTogether(AzureSubscriptionIdFlag, AzureResourceGroupFlag)
	cmd.MarkFlagsMutuallyExclusive(AzureSubscriptionIdFlag, ClearEnvAzureFlag)
	cmd.MarkFlagsMutuallyExclusive(AzureResourceGroupFlag, ClearEnvAzureFlag)
}

// AddAzureSubscriptionFlag adds a flag to the given command that allows the user to specify an Azure subscription ID.
func AddAzureSubscriptionFlag(cmd *cobra.Command) {
	cmd.Flags().String(AzureSubscriptionIdFlag, "", "The subscription ID where Azure resources will be deployed")
}

// AddAzureResourceGroupFlag adds a flag to the given command that allows the user to specify the resource group where
// Azure resources will be deployed.
func AddAzureResourceGroupFlag(cmd *cobra.Command) {
	cmd.Flags().String(AzureResourceGroupFlag, "", "The resource group where Azure resources will be deployed")
}

// "AddAWSScopeFlags" adds flags to a Cobra command to set the AWS region and account ID, and marks them as required
// together, as well as mutually exclusive with the ClearEnvAWSFlag.
func AddAWSScopeFlags(cmd *cobra.Command) {
	AddAWSRegionFlag(cmd)
	AddAWSAccountFlag(cmd)
	cmd.MarkFlagsRequiredTogether(AWSRegionFlag, AWSAccountIdFlag)
	cmd.MarkFlagsMutuallyExclusive(AWSRegionFlag, ClearEnvAWSFlag)
	cmd.MarkFlagsMutuallyExclusive(AWSAccountIdFlag, ClearEnvAWSFlag)
}

// AddAWSRegionFlag adds a flag to the given command that allows the user to specify the AWS region where resources will be deployed.
func AddAWSRegionFlag(cmd *cobra.Command) {
	cmd.Flags().String(AWSRegionFlag, "", "The region where AWS resources will be deployed")
}

// AddAWSAccountFlag adds a flag to the given command that allows the user to specify an AWS account ID.
func AddAWSAccountFlag(cmd *cobra.Command) {
	cmd.Flags().String(AWSAccountIdFlag, "", "The account ID where AWS resources will be deployed")
}

// AddKubernetesScopeFlags adds flags to a command to specify a Kubernetes namespace, and marks it as mutually
// exclusive with a flag to clear the Kubernetes configuration on the environment.
func AddKubernetesScopeFlags(cmd *cobra.Command) {
	AddKubernetesNamespaceFlag(cmd)
	cmd.MarkFlagsMutuallyExclusive(KubernetesNamespaceFlag, ClearEnvKubernetesFlag)
}

// AddNamespaceFlag adds a flag to the given command that allows the user to specify a Kubernetes namespace.
func AddKubernetesNamespaceFlag(cmd *cobra.Command) {
	cmd.Flags().String(KubernetesNamespaceFlag, "", "The namespace where Kubernetes resources will be deployed")
}

// AddKubeContextFlagVar adds a flag to the given command that allows the user to specify a Kubernetes context to use.
func AddKubeContextFlagVar(cmd *cobra.Command, ref *string) {
	cmd.Flags().StringVarP(ref, "context", "c", "", "The Kubernetes context to use, will use the default if unset")
	// Deprecated alias of --context, bound to the same variable.
	cmd.Flags().StringVar(ref, "kubecontext", "", "The Kubernetes context to use, will use the default if unset")
	_ = cmd.Flags().MarkDeprecated("kubecontext", "use --context instead")
}

// AddFromFileFlag adds a flag to the given command that allows the user to specify an input file.
func AddFromFileFlagVar(cmd *cobra.Command, ref *string) {
	cmd.Flags().StringVarP(ref, "from-file", "f", "", "The input file. May be an absolute path or a path relative to the current working directory")
}

const (
	// CloudScopeFlag sets the scope of a cloud installed from a cloud definition, as NAME=SCOPE.
	CloudScopeFlag = "cloud-scope"
	// ClearCloudFlag removes the scope of a cloud installed from a cloud definition.
	ClearCloudFlag = "clear-cloud"
)

// AddCloudScopeFlag adds the flag that sets the scopes of clouds installed from cloud definitions.
func AddCloudScopeFlag(cmd *cobra.Command) {
	cmd.Flags().StringArray(CloudScopeFlag, nil, "The scope of a cloud installed from a cloud definition, as NAME=SCOPE, such as gcp=projects/<project>/locations/<location>")
}

// AddCloudScopeFlags adds the flags that set and clear the scopes of clouds installed from cloud definitions.
func AddCloudScopeFlags(cmd *cobra.Command) {
	AddCloudScopeFlag(cmd)
	cmd.Flags().StringArray(ClearCloudFlag, nil, "The name of a cloud whose scope to remove, such as gcp")
}

// GetCloudScopes returns the cloud scopes set on the command as full UCP scopes by cloud name. A scope that doesn't
// start with /planes/ is under the cloud's default plane, /planes/<name>/<name>.
func GetCloudScopes(cmd *cobra.Command) (map[string]string, error) {
	scopes := map[string]string{}
	if cmd.Flags().Lookup(CloudScopeFlag) == nil {
		return scopes, nil
	}
	values, err := cmd.Flags().GetStringArray(CloudScopeFlag)
	if err != nil {
		return nil, err
	}
	for _, v := range values {
		name, scope, ok := strings.Cut(v, "=")
		if !ok || name == "" || scope == "" {
			return nil, fmt.Errorf("--%s takes NAME=SCOPE, not %q", CloudScopeFlag, v)
		}
		if !strings.HasPrefix(scope, "/planes/") {
			scope = "/planes/" + name + "/" + name + "/" + strings.TrimPrefix(scope, "/")
		}
		if !strings.HasPrefix(scope, "/planes/"+name+"/") {
			return nil, fmt.Errorf("the scope of %s must be under /planes/%s/, not %q", name, name, scope)
		}
		scopes[name] = scope
	}
	return scopes, nil
}

// GetClearClouds returns the clouds whose scopes to remove.
func GetClearClouds(cmd *cobra.Command) ([]string, error) {
	if cmd.Flags().Lookup(ClearCloudFlag) == nil {
		return nil, nil
	}
	return cmd.Flags().GetStringArray(ClearCloudFlag)
}

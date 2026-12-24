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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/charmbracelet/x/ansi"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/azure/clientv2"
	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/aws"
	"github.com/radius-project/radius/pkg/cli/azure"
	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	app_delete "github.com/radius-project/radius/pkg/cli/cmd/app/delete"
	app_graph "github.com/radius-project/radius/pkg/cli/cmd/app/graph"
	app_list "github.com/radius-project/radius/pkg/cli/cmd/app/list"
	app_show "github.com/radius-project/radius/pkg/cli/cmd/app/show"
	app_status "github.com/radius-project/radius/pkg/cli/cmd/app/status"
	"github.com/radius-project/radius/pkg/cli/cmd/auth"
	bicep_generate_kubernetes_manifest "github.com/radius-project/radius/pkg/cli/cmd/bicep/generatekubernetesmanifest"
	bicep_publish "github.com/radius-project/radius/pkg/cli/cmd/bicep/publish"
	bicep_publishextension "github.com/radius-project/radius/pkg/cli/cmd/bicep/publishextension"
	cloud_cmd "github.com/radius-project/radius/pkg/cli/cmd/cloud"
	credential "github.com/radius-project/radius/pkg/cli/cmd/credential"
	cmd_deploy "github.com/radius-project/radius/pkg/cli/cmd/deploy"
	env_create "github.com/radius-project/radius/pkg/cli/cmd/env/create"
	env_delete "github.com/radius-project/radius/pkg/cli/cmd/env/delete"
	env_switch "github.com/radius-project/radius/pkg/cli/cmd/env/envswitch"
	env_list "github.com/radius-project/radius/pkg/cli/cmd/env/list"
	"github.com/radius-project/radius/pkg/cli/cmd/env/namespace"
	env_show "github.com/radius-project/radius/pkg/cli/cmd/env/show"
	env_update "github.com/radius-project/radius/pkg/cli/cmd/env/update"
	group "github.com/radius-project/radius/pkg/cli/cmd/group"
	"github.com/radius-project/radius/pkg/cli/cmd/install"
	install_kubernetes "github.com/radius-project/radius/pkg/cli/cmd/install/kubernetes"
	"github.com/radius-project/radius/pkg/cli/cmd/radinit"
	recipe_pack_delete "github.com/radius-project/radius/pkg/cli/cmd/recipepack/delete"
	recipe_pack_list "github.com/radius-project/radius/pkg/cli/cmd/recipepack/list"
	recipe_pack_show "github.com/radius-project/radius/pkg/cli/cmd/recipepack/show"
	resource_create "github.com/radius-project/radius/pkg/cli/cmd/resource/create"
	resource_delete "github.com/radius-project/radius/pkg/cli/cmd/resource/delete"
	resource_list "github.com/radius-project/radius/pkg/cli/cmd/resource/list"
	resource_show "github.com/radius-project/radius/pkg/cli/cmd/resource/show"
	resourceprovider_create "github.com/radius-project/radius/pkg/cli/cmd/resourceprovider/create"
	resourceprovider_delete "github.com/radius-project/radius/pkg/cli/cmd/resourceprovider/delete"
	resourceprovider_list "github.com/radius-project/radius/pkg/cli/cmd/resourceprovider/list"
	resourceprovider_show "github.com/radius-project/radius/pkg/cli/cmd/resourceprovider/show"
	resourcetype_create "github.com/radius-project/radius/pkg/cli/cmd/resourcetype/create"
	resourcetype_delete "github.com/radius-project/radius/pkg/cli/cmd/resourcetype/delete"
	resourcetype_list "github.com/radius-project/radius/pkg/cli/cmd/resourcetype/list"
	resourcetype_show "github.com/radius-project/radius/pkg/cli/cmd/resourcetype/show"
	"github.com/radius-project/radius/pkg/cli/cmd/rollback"
	rollback_kubernetes "github.com/radius-project/radius/pkg/cli/cmd/rollback/kubernetes"
	"github.com/radius-project/radius/pkg/cli/cmd/run"
	cmd_shutdown "github.com/radius-project/radius/pkg/cli/cmd/shutdown"
	cmd_startup "github.com/radius-project/radius/pkg/cli/cmd/startup"
	"github.com/radius-project/radius/pkg/cli/cmd/uninstall"
	uninstall_kubernetes "github.com/radius-project/radius/pkg/cli/cmd/uninstall/kubernetes"
	"github.com/radius-project/radius/pkg/cli/cmd/upgrade"
	upgrade_kubernetes "github.com/radius-project/radius/pkg/cli/cmd/upgrade/kubernetes"
	version "github.com/radius-project/radius/pkg/cli/cmd/version"
	workspace_create "github.com/radius-project/radius/pkg/cli/cmd/workspace/create"
	workspace_delete "github.com/radius-project/radius/pkg/cli/cmd/workspace/delete"
	workspace_list "github.com/radius-project/radius/pkg/cli/cmd/workspace/list"
	workspace_show "github.com/radius-project/radius/pkg/cli/cmd/workspace/show"
	workspace_switch "github.com/radius-project/radius/pkg/cli/cmd/workspace/switch"
	"github.com/radius-project/radius/pkg/cli/connections"
	"github.com/radius-project/radius/pkg/cli/delete"
	"github.com/radius-project/radius/pkg/cli/deploy"
	"github.com/radius-project/radius/pkg/cli/filesystem"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/helm"
	"github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/kubernetes/logstream"
	"github.com/radius-project/radius/pkg/cli/kubernetes/portforward"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/prompt"
	"github.com/radius-project/radius/pkg/graph/persistence/archive"
	"github.com/radius-project/radius/pkg/statearchive/factory"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	runtimelog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// RootCmd is the root command of the rad CLI. This is exported so we can generate docs for it.
var RootCmd = &cobra.Command{
	Use:               "rad",
	Short:             "Radius CLI",
	Long:              `Radius CLI`,
	SilenceErrors:     true,
	SilenceUsage:      true,
	DisableAutoGenTag: true,
}

const (
	serviceName string = "cli"
	tracerName  string = "cli"
)

var applicationCmd = NewAppCommand()
var resourceCmd = NewResourceCommand()
var resourceProviderCmd = NewResourceProviderCommand()
var resourceTypeCmd = NewResourceTypeCommand()
var recipePackCmd = NewRecipePackCommand()
var envCmd = NewEnvironmentCommand()
var workspaceCmd = NewWorkspaceCommand()

var ConfigHolderKey = framework.NewContextKey("config")
var ConfigHolder = &framework.ConfigHolder{}

func prettyPrintRPError(err error) string {
	if new := clientv2.TryUnfoldResponseError(err); new != nil {
		m, err := prettyPrintJSON(new)
		if err == nil {
			return m
		}
	}

	return err.Error()
}

// authorizationUnavailableHint explains a 503 AuthorizationUnavailable, which
// UCP returns when it could not read the caller's permissions or the execution
// record and refused rather than guessed.
const authorizationUnavailableHint = "Hint: Radius could not confirm authorization for this request (HTTP 503 AuthorizationUnavailable) and refused it rather than guess. " +
	"This is usually temporary while UCP loads or refreshes authorization state; retry shortly. If it persists, check the UCP logs in the radius-system namespace of the workspace's Kubernetes context, for example " +
	"`kubectl --context <workspace context> logs -n radius-system -l app.kubernetes.io/name=ucp`."

// errorHint returns a troubleshooting hint for err, or "" when there is none.
// Only authorization errors get a hint; other 503s keep their own message.
func errorHint(err error) string {
	responseErr, ok := errors.AsType[*azcore.ResponseError](err)
	if !ok {
		return ""
	}
	if responseErr.StatusCode == http.StatusServiceUnavailable && responseErr.ErrorCode == v1.CodeAuthorizationUnavailable {
		return authorizationUnavailableHint
	}
	return ""
}

func prettyPrintJSON(o any) (string, error) {
	b, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// handlePanic is the global panic recovery handler that formats and displays panic information
func handlePanic() {
	if r := recover(); r != nil {
		fmt.Fprintf(RootCmd.ErrOrStderr(), "Error: An unexpected internal error occurred: %v\n\n", r)
		fmt.Fprintln(RootCmd.ErrOrStderr(), string(debug.Stack()))
		fmt.Fprintln(RootCmd.ErrOrStderr(), "\nPlease report this issue at https://github.com/radius-project/radius/issues")
		fmt.Fprintln(RootCmd.ErrOrStderr(), "") // Output an extra blank line for readability
	}
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
// It also initializes the tracerprovider for cli.
//
// Execute returns true
func Execute() error {
	ctx := context.WithValue(context.Background(), ConfigHolderKey, ConfigHolder)

	shutdown, err := initTracer()
	if err != nil {
		fmt.Fprintln(RootCmd.ErrOrStderr(), "Error:", err)
		return err
	}

	defer func() {
		_ = shutdown(ctx)
	}()

	// Panic recovery
	defer handlePanic()

	tr := otel.Tracer(tracerName)
	spanName := getRootSpanName()
	ctx, span := tr.Start(ctx, spanName)
	defer span.End()
	err = RootCmd.ExecuteContext(ctx)
	if clierrors.IsFriendlyError(err) {
		fmt.Fprintln(RootCmd.ErrOrStderr(), err.Error())
		if hint := errorHint(err); hint != "" {
			fmt.Fprintln(RootCmd.ErrOrStderr(), "\n"+hint)
		}
		fmt.Fprintln(RootCmd.ErrOrStderr(), "") // Output an extra blank line for readability
		return err
	} else if err != nil {
		errText := prettyPrintRPError(err)

		// Remove any ANSI escape sequences from the error text. We may be displaying untrusted
		// data in an error message for an "unhandled" error. This will prevent the error text
		// from potentially corrupting the terminal.
		errText = ansi.Strip(errText)

		fmt.Fprintln(RootCmd.ErrOrStderr(), "Error:", errText)
		if hint := errorHint(err); hint != "" {
			fmt.Fprintln(RootCmd.ErrOrStderr(), "\n"+hint)
		}
		fmt.Fprintln(RootCmd.ErrOrStderr(), "\nTraceId: ", span.SpanContext().TraceID().String())
		fmt.Fprintln(RootCmd.ErrOrStderr(), "") // Output an extra blank line for readability
		return err
	}

	return nil
}

func initTracer() (func(context.Context) error, error) {
	// Intialize the tracer provider
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithResource(resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceNameKey.String(serviceName),
		)),
	)

	// Set the tracer provider as "global" for the CLI process.
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}))

	return tp.Shutdown, nil
}

func init() {
	cobra.OnInitialize(initConfig)

	// Must set the default logger to use controller-runtime.
	runtimelog.SetLogger(zap.New())

	RootCmd.PersistentFlags().StringVar(&ConfigHolder.ConfigFilePath, "config", "", "config file (default \"$HOME/.rad/config.yaml\")")

	outputDescription := fmt.Sprintf("output format (supported formats are %s)", strings.Join(output.SupportedFormats(), ", "))
	RootCmd.PersistentFlags().StringP("output", "o", output.DefaultFormat, outputDescription)
	initSubCommands()
}

func initSubCommands() {
	outputWriter := &output.OutputWriter{Writer: RootCmd.OutOrStdout()}
	RootCmd.PersistentPreRun = func(cmd *cobra.Command, args []string) {
		configureOutput(cmd, outputWriter)
	}

	graphStore, err := archive.NewStore(archive.Options{
		Archive: factory.NewGraphArchive(os.Getenv(factory.GraphRegistryEnvVar)),
	})
	if err != nil {
		// These fixed options must be valid. Environment errors are deferred
		// until Archive.Open, not handled by dropping graph persistence.
		panic(fmt.Errorf("failed to initialize graph store: %w", err))
	}
	framework := &framework.Impl{
		Bicep: &bicep.Impl{
			FileSystem: filesystem.OSFileSystem{},
			Output:     outputWriter,
		},
		ConnectionFactory:   connections.DefaultFactory,
		ConfigHolder:        ConfigHolder,
		Deploy:              &deploy.Impl{},
		Delete:              &delete.Impl{},
		Logstream:           &logstream.Impl{},
		Output:              outputWriter,
		Portforward:         &portforward.Impl{},
		Prompter:            &prompt.Impl{},
		ConfigFileInterface: &framework.ConfigFileInterfaceImpl{},
		KubernetesInterface: &kubernetes.Impl{},
		HelmInterface: &helm.Impl{
			Helm: helm.NewHelmClient(),
		},
		NamespaceInterface: &namespace.Impl{},
		AWSClient:          aws.NewClient(),
		AzureClient:        azure.NewClient(),
		GraphStore:         graphStore,
	}

	deployCmd, _ := cmd_deploy.NewCommand(framework)
	RootCmd.AddCommand(deployCmd)

	RootCmd.AddCommand(cloud_cmd.NewCommand(framework))

	runCmd, _ := run.NewCommand(framework)
	RootCmd.AddCommand(runCmd)

	resourceShowCmd, _ := resource_show.NewCommand(framework)
	resourceCmd.AddCommand(resourceShowCmd)

	resourceListCmd, _ := resource_list.NewCommand(framework)
	resourceCmd.AddCommand(resourceListCmd)

	resourceCreateCmd, _ := resource_create.NewCommand(framework)
	resourceCmd.AddCommand(resourceCreateCmd)

	resourceDeleteCmd, _ := resource_delete.NewCommand(framework)
	resourceCmd.AddCommand(resourceDeleteCmd)

	resourceProviderShowCmd, _ := resourceprovider_show.NewCommand(framework)
	resourceProviderCmd.AddCommand(resourceProviderShowCmd)

	resourceProviderListCmd, _ := resourceprovider_list.NewCommand(framework)
	resourceProviderCmd.AddCommand(resourceProviderListCmd)

	resourceProviderCreateCmd, _ := resourceprovider_create.NewCommand(framework)
	resourceProviderCmd.AddCommand(resourceProviderCreateCmd)

	resourceProviderDeleteCmd, _ := resourceprovider_delete.NewCommand(framework)
	resourceProviderCmd.AddCommand(resourceProviderDeleteCmd)

	resourceTypeShowCmd, _ := resourcetype_show.NewCommand(framework)
	resourceTypeCmd.AddCommand(resourceTypeShowCmd)

	resourceTypeListCmd, _ := resourcetype_list.NewCommand(framework)
	resourceTypeCmd.AddCommand(resourceTypeListCmd)

	resourceTypeDeleteCmd, _ := resourcetype_delete.NewCommand(framework)
	resourceTypeCmd.AddCommand(resourceTypeDeleteCmd)

	resourceTypeCreateCmd, _ := resourcetype_create.NewCommand(framework)
	resourceTypeCmd.AddCommand(resourceTypeCreateCmd)

	listRecipePackCmd, _ := recipe_pack_list.NewCommand(framework)
	recipePackCmd.AddCommand(listRecipePackCmd)

	deleteRecipePackCmd, _ := recipe_pack_delete.NewCommand(framework)
	recipePackCmd.AddCommand(deleteRecipePackCmd)

	showRecipePackCmd, _ := recipe_pack_show.NewCommand(framework)
	recipePackCmd.AddCommand(showRecipePackCmd)

	providerCmd := credential.NewCommand(framework)
	RootCmd.AddCommand(providerCmd)

	groupCmd := group.NewCommand(framework)
	RootCmd.AddCommand(groupCmd)

	initCmd, _ := radinit.NewCommand(framework)
	RootCmd.AddCommand(initCmd)

	startupCmd, _ := cmd_startup.NewCommand(framework)
	RootCmd.AddCommand(startupCmd)

	shutdownCmd, _ := cmd_shutdown.NewCommand(framework)
	RootCmd.AddCommand(shutdownCmd)

	envCreateCmd, _ := env_create.NewCommand(framework)
	envCmd.AddCommand(envCreateCmd)

	envDeleteCmd, _ := env_delete.NewCommand(framework)
	envCmd.AddCommand(envDeleteCmd)

	envListCmd, _ := env_list.NewCommand(framework)
	envCmd.AddCommand(envListCmd)

	envShowCmd, _ := env_show.NewCommand(framework)
	envCmd.AddCommand(envShowCmd)

	envUpdateCmd, _ := env_update.NewCommand(framework)
	envCmd.AddCommand(envUpdateCmd)

	workspaceCreateCmd, _ := workspace_create.NewCommand(framework)
	workspaceCmd.AddCommand(workspaceCreateCmd)

	workspaceDeleteCmd, _ := workspace_delete.NewCommand(framework)
	workspaceCmd.AddCommand(workspaceDeleteCmd)

	workspaceListCmd, _ := workspace_list.NewCommand(framework)
	workspaceCmd.AddCommand(workspaceListCmd)

	workspaceShowCmd, _ := workspace_show.NewCommand(framework)
	workspaceCmd.AddCommand(workspaceShowCmd)

	workspaceSwitchCmd, _ := workspace_switch.NewCommand(framework)
	workspaceCmd.AddCommand(workspaceSwitchCmd)

	appDeleteCmd, _ := app_delete.NewCommand(framework)
	applicationCmd.AddCommand(appDeleteCmd)

	appListCmd, _ := app_list.NewCommand(framework)
	applicationCmd.AddCommand(appListCmd)

	appShowCmd, _ := app_show.NewCommand(framework)
	applicationCmd.AddCommand(appShowCmd)

	appStatusCmd, _ := app_status.NewCommand(framework)
	applicationCmd.AddCommand(appStatusCmd)

	appGraphCmd, _ := app_graph.NewCommand(framework)
	applicationCmd.AddCommand(appGraphCmd)

	envSwitchCmd, _ := env_switch.NewCommand(framework)
	envCmd.AddCommand(envSwitchCmd)

	bicepPublishCmd, _ := bicep_publish.NewCommand(framework)
	bicepCmd.AddCommand(bicepPublishCmd)

	bicepGenerateKubernetesManifestCmd, _ := bicep_generate_kubernetes_manifest.NewCommand(framework)
	bicepCmd.AddCommand(bicepGenerateKubernetesManifestCmd)

	bicepPublishExtensionCmd, _ := bicep_publishextension.NewCommand(framework)
	bicepCmd.AddCommand(bicepPublishExtensionCmd)

	installCmd := install.NewCommand()
	RootCmd.AddCommand(installCmd)

	installKubernetesCmd, _ := install_kubernetes.NewCommand(framework)
	installCmd.AddCommand(installKubernetesCmd)

	uninstallCmd := uninstall.NewCommand()
	RootCmd.AddCommand(uninstallCmd)

	uninstallKubernetesCmd, _ := uninstall_kubernetes.NewCommand(framework)
	uninstallCmd.AddCommand(uninstallKubernetesCmd)

	upgradeCmd := upgrade.NewCommand()
	RootCmd.AddCommand(upgradeCmd)

	upgradeKubernetesCmd, _ := upgrade_kubernetes.NewCommand(framework)
	upgradeCmd.AddCommand(upgradeKubernetesCmd)

	rollbackCmd := rollback.NewCommand()
	RootCmd.AddCommand(rollbackCmd)

	rollbackKubernetesCmd, _ := rollback_kubernetes.NewCommand(framework)
	rollbackCmd.AddCommand(rollbackKubernetesCmd)

	versionCmd, _ := version.NewCommand(framework)
	RootCmd.AddCommand(versionCmd)
	RootCmd.AddCommand(auth.NewCommand(framework))
}

func configureOutput(cmd *cobra.Command, writer *output.OutputWriter) {
	writer.Writer = cmd.OutOrStdout()
	writer.LogWriter = nil
	if flag := cmd.Flag("output"); cmd.Name() != "initialize" && flag != nil && strings.EqualFold(strings.TrimSpace(flag.Value.String()), output.FormatJson) {
		writer.LogWriter = cmd.ErrOrStderr()
	}
	output.SetLogWriter(writer.LogWriter)
}

// The dance we do with config is kinda complex. We want commands to be able to retrieve a config (*viper.Viper)
// from context. However we need to initialize the context before we can read the config (before argument parsing).
//
// The solution is a double-indirection. We add a "ConfigHolder" to the context, and then initialize it later. This
// way the context is still immutable, but we can add the config when we're ready to (before any command runs).

func initConfig() {
	v, err := cli.LoadConfig(ConfigHolder.ConfigFilePath)
	if err != nil {
		fmt.Fprintf(RootCmd.ErrOrStderr(), "Error: failed to load config: %v\n", err)
		os.Exit(1) //nolint:forbidigo // this is OK inside the CLI startup.
	}

	ConfigHolder.Config = v
}

// TODO: Deprecate once all the commands are moved to new framework
func ConfigFromContext(ctx context.Context) *viper.Viper {
	holder := ctx.Value(framework.NewContextKey("config")).(*framework.ConfigHolder)
	if holder == nil {
		return nil
	}

	return holder.Config
}

func getRootSpanName() string {
	args := os.Args
	if len(args) > 1 {
		return args[0] + " " + args[1]
	} else {
		return args[0]
	}
}

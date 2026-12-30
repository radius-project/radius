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

package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8s "k8s.io/client-go/kubernetes"

	"github.com/radius-project/radius/pkg/cli"
	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/image"
	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/plugin/server"
	"github.com/radius-project/radius/pkg/process"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/frontend/cloudplane"
)

const radiusNamespace = "radius-system"

// NewInstallCommand creates rad cloud install.
func NewInstallCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &InstallRunner{Output: factory.GetOutput(), ConfigHolder: factory.GetConfigHolder()}
	cmd := &cobra.Command{
		Use:   "install <image>",
		Short: "Run a plugin, and add its types to Radius and Bicep",
		Long: `Run a plugin, and add its types to Radius and Bicep.

rad cloud install runs the plugin's image in its own pod in radius-system, asks Radius to add the types the plugin
serves, and writes the Bicep extension for them. Radius stores the types, so a plugin that is down fails only its own
cloud's deploys. The plugin leaves out a type with no test. Radius refuses a plugin that asks for something it doesn't
support, a name or namespace already in use, and an image that drops a type, or changes how a type's resources are
identified, while that type has resources. New types, rules, and calls are allowed. If Radius refuses the new image,
the plugin goes back to the one before.

Radius signs in to the cloud and sends the plugin a short-lived token for each call, never the stored credential.`,
		Example: `
# Add GCP to the Radius installation of the current workspace
rad cloud install ghcr.io/contoso/plugin-gcp:0.1.0

# Send the plugin's calls to a fake, for a demo or a test. Never do this for a real cloud.
rad cloud install localhost:5000/plugin-gcp:dev --plain-http --env RADIUS_PLUGIN_CLOUD_ENDPOINT=http://gcp-fake.radius-system:8080`,
		Args: cobra.ExactArgs(1),
		RunE: framework.RunCommand(runner),
	}
	commonflags.AddWorkspaceFlag(cmd)
	cmd.Flags().StringVar(&runner.Extension, "extension", "", "Where to write the Bicep extension, a file or br:<registry>/<path>:<tag>. Default ./<name>.tgz.")
	cmd.Flags().StringArrayVar(&runner.Env, "env", nil, "An environment variable of the plugin's pod, NAME=VALUE. Repeat it for more.")
	cmd.Flags().BoolVar(&runner.PlainHTTP, "plain-http", false, "Read the image over plain HTTP, for a local registry.")
	return cmd, runner
}

// InstallRunner runs rad cloud install.
type InstallRunner struct {
	Output       output.Interface
	ConfigHolder *framework.ConfigHolder
	Workspace    *workspaces.Workspace

	Extension string
	Env       []string
	PlainHTTP bool

	image string
}

// Validate reads the arguments and the workspace.
func (r *InstallRunner) Validate(cmd *cobra.Command, args []string) error {
	r.image = args[0]
	for _, e := range r.Env {
		if !strings.Contains(e, "=") {
			return clierrors.Message("--env takes NAME=VALUE, not %q", e)
		}
	}
	var err error
	r.Workspace, err = cli.RequireWorkspace(cmd, r.ConfigHolder.Config)
	return err
}

// Run runs the plugin, installs it in Radius, and writes the Bicep extension.
func (r *InstallRunner) Run(ctx context.Context) error {
	def, err := r.install(ctx)
	if err != nil {
		return err
	}
	if r.Extension == "" {
		r.Extension = def.Name + ".tgz"
	}
	if err := writeExtension(ctx, def, r.Extension); err != nil {
		return err
	}
	types := []string{}
	for _, t := range def.Types {
		types = append(types, t.TypeName)
	}
	sort.Strings(types)
	r.Output.LogInfo(`Installed the %[1]s plugin with %[5]d types: %[6]s.

Add its Bicep extension to bicepconfig.json:

  "extensions": { "%[2]s": "%[3]s" }

then give an environment a scope, and register a credential:

  rad env update <env> --cloud-scope %[2]s=%[4]s
%[7]s`, def.DisplayName, def.Name, r.Extension, scopePattern(def.Scope), len(types), strings.Join(types, ", "), registerHint(def))
	return nil
}

// install runs the plugin's pod and installs it in Radius, and returns what Radius installed.
func (r *InstallRunner) install(ctx context.Context) (*folder.Plugin, error) {
	name, byDigest, err := image.Inspect(ctx, r.image, r.PlainHTTP)
	if err != nil {
		return nil, clierrors.MessageWithCause(err, "Failed to read the plugin's image")
	}
	kubeContext, _ := r.Workspace.KubernetesContext()
	client, _, err := kubernetes.NewClientset(kubeContext)
	if err != nil {
		return nil, err
	}
	deploymentName := "plugin-" + name
	previous := ""
	if d, err := client.AppsV1().Deployments(radiusNamespace).Get(ctx, deploymentName, metav1.GetOptions{}); err == nil && len(d.Spec.Template.Spec.Containers) > 0 {
		previous = d.Spec.Template.Spec.Containers[0].Image
	}

	r.Output.LogInfo("Running the %s plugin (%s) in %s...", name, byDigest, radiusNamespace)
	if err := r.deploy(ctx, client, name, byDigest); err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s.%s:%d", deploymentName, radiusNamespace, server.DefaultPort)

	r.Output.LogInfo("Adding the %s plugin's types to Radius...", name)
	installed, err := r.register(ctx, name, byDigest, endpoint)
	if err != nil {
		if previous != "" && previous != byDigest {
			r.Output.LogInfo("Going back to the plugin's previous image, %s.", previous)
			if rollbackErr := r.deploy(ctx, client, name, previous); rollbackErr != nil {
				r.Output.LogInfo("Failed to go back to the previous image: %v", rollbackErr)
			}
		}
		return nil, err
	}
	def := installed.Plugin
	types := []string{}
	for typeName := range installed.Types {
		types = append(types, typeName)
	}
	sort.Strings(types)
	if def.Types, err = r.fetchTypes(ctx, name, types); err != nil {
		return nil, err
	}
	return def, nil
}

// registerHint returns the command that registers each kind of credential the plugin takes, with its fields.
func registerHint(def *folder.Plugin) string {
	lines := []string{}
	for _, kind := range def.Credentials {
		files := ""
		for _, field := range kind.Fields {
			files += fmt.Sprintf(" --file %s=<file>", field)
		}
		if files == "" {
			files = " --file <field>=<file>"
		}
		lines = append(lines, fmt.Sprintf("  rad credential register cloud %s --kind %s%s", def.Name, kind.Kind, files))
	}
	if len(lines) == 0 {
		lines = append(lines, fmt.Sprintf("  rad credential register cloud %s --kind <kind> --file <field>=<file>", def.Name))
	}
	return strings.Join(lines, "\n")
}

// deploy runs image as the plugin's Deployment and Service, and waits until it is ready.
func (r *InstallRunner) deploy(ctx context.Context, client k8s.Interface, name string, img string) error {
	deploymentName := "plugin-" + name
	labels := map[string]string{"app.kubernetes.io/name": deploymentName, "app.kubernetes.io/part-of": "radius", "radapp.io/plugin": name}
	env := []corev1.EnvVar{}
	for _, e := range r.Env {
		k, v, _ := strings.Cut(e, "=")
		env = append(env, corev1.EnvVar{Name: k, Value: v})
	}
	port := int32(server.DefaultPort)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: deploymentName, Namespace: radiusNamespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: to.Ptr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": deploymentName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: to.Ptr(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   to.Ptr(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  "plugin",
						Image: img,
						Ports: []corev1.ContainerPort{{Name: "grpc", ContainerPort: port}},
						Env:   env,
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: port}},
						},
						Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi"),
						}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: to.Ptr(false),
							ReadOnlyRootFilesystem:   to.Ptr(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
				},
			},
		},
	}
	deployments := client.AppsV1().Deployments(radiusNamespace)
	existing, err := deployments.Get(ctx, deploymentName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = deployments.Create(ctx, deployment, metav1.CreateOptions{})
	case err == nil:
		deployment.ResourceVersion = existing.ResourceVersion
		_, err = deployments.Update(ctx, deployment, metav1.UpdateOptions{})
	}
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to run the plugin")
	}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: deploymentName, Namespace: radiusNamespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app.kubernetes.io/name": deploymentName},
			Ports:    []corev1.ServicePort{{Name: "grpc", Port: port, TargetPort: intstr.FromInt32(port)}},
		},
	}
	services := client.CoreV1().Services(radiusNamespace)
	if existingService, err := services.Get(ctx, deploymentName, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		_, err = services.Create(ctx, service, metav1.CreateOptions{})
		if err != nil {
			return clierrors.MessageWithCause(err, "Failed to run the plugin")
		}
	} else if err == nil {
		service.ResourceVersion = existingService.ResourceVersion
		service.Spec.ClusterIP = existingService.Spec.ClusterIP
		if _, err := services.Update(ctx, service, metav1.UpdateOptions{}); err != nil {
			return clierrors.MessageWithCause(err, "Failed to run the plugin")
		}
	} else {
		return err
	}
	return waitReady(ctx, client, deploymentName)
}

// waitReady waits until a Deployment in radius-system has rolled out.
func waitReady(ctx context.Context, client k8s.Interface, name string) error {
	deadline := time.Now().Add(5 * time.Minute)
	for {
		d, err := client.AppsV1().Deployments(radiusNamespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil && d.Status.ObservedGeneration >= d.Generation && d.Status.UpdatedReplicas == *d.Spec.Replicas &&
			d.Status.ReadyReplicas == *d.Spec.Replicas && d.Status.Replicas == *d.Spec.Replicas {
			return nil
		}
		if time.Now().After(deadline) {
			return clierrors.Message("The plugin's pod %s didn't become ready in 5 minutes. Check it with kubectl describe pods -n %s -l app.kubernetes.io/name=%s", name, radiusNamespace, name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// register asks Radius to install the plugin at endpoint.
func (r *InstallRunner) register(ctx context.Context, name string, img string, endpoint string) (*cloudplane.Installed, error) {
	connection, err := r.Workspace.Connect(ctx)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(cloudplane.PluginResource{Properties: cloudplane.PluginProperties{Image: img, Endpoint: endpoint}})
	if err != nil {
		return nil, err
	}
	url := strings.TrimSuffix(connection.Endpoint(), "/") + cloudplane.PluginID(name) + "?api-version=2023-10-01-preview"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := connection.Client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, clierrors.Message("Radius refused the %s plugin: %s", name, errorMessage(answer))
	}
	installed := cloudplane.PluginResource{}
	if err := json.Unmarshal(answer, &installed); err != nil || installed.Properties.Installed == nil {
		return nil, clierrors.Message("Radius installed the %s plugin, but its answer has no types: %s", name, strings.TrimSpace(string(answer)))
	}
	return installed.Properties.Installed, nil
}

// fetchTypes reads the plugin's types from Radius, a few at a time.
func (r *InstallRunner) fetchTypes(ctx context.Context, plugin string, names []string) ([]*rest.Schema, error) {
	connection, err := r.Workspace.Connect(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*rest.Schema, len(names))
	errs := make([]error, len(names))
	work := make(chan int)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				url := strings.TrimSuffix(connection.Endpoint(), "/") + cloudplane.TypeID(plugin, names[i]) + "?api-version=2023-10-01-preview"
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
				if err != nil {
					errs[i] = err
					continue
				}
				resp, err := connection.Client().Do(req)
				if err != nil {
					errs[i] = err
					continue
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				record := cloudplane.TypeResource{}
				if resp.StatusCode >= 300 || json.Unmarshal(body, &record) != nil || record.Properties.Schema == nil {
					errs[i] = fmt.Errorf("failed to read the type %s from Radius: %s", names[i], errorMessage(body))
					continue
				}
				out[i] = record.Properties.Schema
			}
		}()
	}
	for i := range names {
		work <- i
	}
	close(work)
	wg.Wait()
	return out, errors.Join(errs...)
}

func errorMessage(body []byte) string {
	parsed := struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}{}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		return parsed.Error.Message
	}
	return strings.TrimSpace(string(body))
}

// writeExtension publishes the Bicep extension of the plugin's types to target.
func writeExtension(ctx context.Context, def *folder.Plugin, target string) error {
	files, err := def.BicepFiles()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "rad-cloud-extension-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for path, data := range files {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			return err
		}
	}
	bicepPath, err := bicep.GetBicepFilePath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := process.CommandContext(ctx, bicepPath, "publish-extension", filepath.Join(dir, "index.json"), "--target", target, "--force")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return clierrors.MessageWithCause(err, "Failed to create the Bicep extension: %s", strings.TrimSpace(stderr.String()))
	}
	return nil
}

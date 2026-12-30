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
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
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
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/cmd/commonflags"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cli/workspaces"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/image"
	"github.com/radius-project/radius/pkg/plugin/server"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/frontend/cloudplane"
)

const radiusNamespace = "radius-system"

// NewInstallCommand creates rad cloud install.
func NewInstallCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &InstallRunner{Output: factory.GetOutput(), ConfigHolder: factory.GetConfigHolder()}
	cmd := &cobra.Command{
		Use:   "install <image>",
		Short: "Run a plugin in its own pod, and add its types to Radius",
		Long: `Run a plugin in its own pod, and add its types to Radius.

rad cloud install runs the plugin's image in its own pod in radius-system, and asks Radius to add the types the plugin
serves. It prints the Bicep extension that rad cloud publish pushed next to the image, which apps name in
bicepconfig.json to use the cloud's types directly. Radius stores the types, so a plugin that is down fails only its own
cloud's deploys. The plugin leaves out a type with no test. Radius refuses a plugin that asks for something it doesn't
support, a name or namespace already in use, and an image that drops a type, or changes how a type's resources are
identified, while that type has resources. New types, rules, and calls are allowed. If Radius refuses the new image,
the plugin goes back to the one before.

Radius signs in to the cloud and sends the plugin a short-lived token for each call, never the stored credential.`,
		Example: `
# Add GCP to the Radius installation of the current workspace
rad cloud install ghcr.io/contoso/plugin-gcp:0.1.0

# Install from a private package, with a pull secret in radius-system
rad cloud install ghcr.io/contoso/plugin-gcp@sha256:<digest> --image-pull-secret ghcr

# Send the plugin's calls to a fake, for a demo or a test. Never do this for a real cloud.
rad cloud install localhost:5000/plugin-gcp:dev --plain-http --env RADIUS_PLUGIN_CLOUD_ENDPOINT=http://gcp-fake.radius-system:8080`,
		Args: cobra.ExactArgs(1),
		RunE: framework.RunCommand(runner),
	}
	commonflags.AddWorkspaceFlag(cmd)
	cmd.Flags().StringArrayVar(&runner.Env, "env", nil, "An environment variable of the plugin's pod, NAME=VALUE. Repeat it for more.")
	cmd.Flags().BoolVar(&runner.PlainHTTP, "plain-http", false, "Read the image over plain HTTP, for a local registry.")
	cmd.Flags().StringVar(&runner.ImagePullSecret, "image-pull-secret", "", "A Secret in radius-system that the plugin's pod pulls a private image with, such as one kubectl create secret docker-registry made.")
	return cmd, runner
}

// InstallRunner runs rad cloud install.
type InstallRunner struct {
	Output       output.Interface
	ConfigHolder *framework.ConfigHolder
	Workspace    *workspaces.Workspace

	Env       []string
	PlainHTTP bool

	// ImagePullSecret names a Secret in radius-system for pulling a private image.
	ImagePullSecret string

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

// Run runs the plugin and installs it in Radius.
func (r *InstallRunner) Run(ctx context.Context) error {
	def, types, bicepExtension, err := r.install(ctx)
	if err != nil {
		return err
	}
	extension := fmt.Sprintf("Its Bicep extension, for apps that use the cloud's types directly, goes in bicepconfig.json:\n\n  \"extensions\": { \"%s\": \"%s\" }", def.Name, bicepExtension)
	if bicepExtension == "" {
		extension = "The image doesn't say where its Bicep extension is: publish it again with this rad's rad cloud publish, which pushes the extension next to the image."
	}
	r.Output.LogInfo(`Installed the %[1]s plugin with %[4]d types: %[5]s. It runs in its own pod in %[7]s.

%[8]s

Give an environment a scope, and register a credential:

  rad env update <env> --cloud-scope %[2]s=%[3]s
%[6]s`, def.DisplayName, def.Name, scopePattern(def.Scope), len(types), strings.Join(types, ", "), registerHint(def), radiusNamespace, extension)
	return nil
}

// install runs the plugin's pod and installs it in Radius, and returns what Radius installed, the names of its types,
// and where the plugin's Bicep extension is.
func (r *InstallRunner) install(ctx context.Context) (*folder.Plugin, []string, string, error) {
	name, byDigest, labels, err := image.Inspect(ctx, r.image, r.PlainHTTP)
	if err != nil {
		return nil, nil, "", clierrors.MessageWithCause(err, "Failed to read the plugin's image")
	}
	kubeContext, _ := r.Workspace.KubernetesContext()
	client, _, err := kubernetes.NewClientset(kubeContext)
	if err != nil {
		return nil, nil, "", err
	}
	deploymentName := "plugin-" + name
	previous := ""
	if d, err := client.AppsV1().Deployments(radiusNamespace).Get(ctx, deploymentName, metav1.GetOptions{}); err == nil && len(d.Spec.Template.Spec.Containers) > 0 {
		previous = d.Spec.Template.Spec.Containers[0].Image
	}

	r.Output.LogInfo("Running the %s plugin (%s) in %s...", name, byDigest, radiusNamespace)
	if err := r.deploy(ctx, client, name, byDigest); err != nil {
		return nil, nil, "", err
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
		return nil, nil, "", err
	}
	def := installed.Plugin
	types := []string{}
	for typeName := range installed.Types {
		types = append(types, typeName)
	}
	sort.Strings(types)
	return def, types, labels[image.LabelBicep], nil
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
	deployment := r.pluginDeployment(name, img)
	port := int32(server.DefaultPort)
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

// pluginDeployment returns the Deployment that runs the plugin's image.
func (r *InstallRunner) pluginDeployment(name string, img string) *appsv1.Deployment {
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
	if r.ImagePullSecret != "" {
		deployment.Spec.Template.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: r.ImagePullSecret}}
	}
	return deployment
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

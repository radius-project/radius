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

Radius signs in to the cloud and sends the plugin a short-lived token for each call, never the stored credential.

Inside a git repo, install also adds the cloud to the repo, in the nearest .radius folder on the way up to the repo's
root (or the root's, which it creates):

  .radius/<name>.tgz            the Bicep extension, unless --extension names another place
  .radius/bicepconfig.json      the extension under "extensions", keeping every other setting and comment
  .radius/clouds/<name>.yaml    the cloud's settings from cloud.yaml, the image by digest, and the installed types,
                                so tools such as the Radius Canvas can offer the cloud. It never holds a credential.

Running install again updates only that cloud's entries. A file install can't change safely is left alone, and
install prints what to add. Outside a git repo, it writes the extension to ./<name>.tgz and prints what to add.

With --repo-only, install doesn't need Radius or a cluster: it reads the plugin's files from the image, builds its
types as the plugin does, and only adds the cloud to the repo.`,
		Example: `
# Add GCP to the Radius installation of the current workspace
rad cloud install ghcr.io/contoso/plugin-gcp:0.1.0

# Add GCP to the current repo only, for a repo whose deploys start their own Radius
rad cloud install ghcr.io/contoso/plugin-gcp:0.1.0 --repo-only

# Send the plugin's calls to a fake, for a demo or a test. Never do this for a real cloud.
rad cloud install localhost:5000/plugin-gcp:dev --plain-http --env RADIUS_PLUGIN_CLOUD_ENDPOINT=http://gcp-fake.radius-system:8080`,
		Args: cobra.ExactArgs(1),
		RunE: framework.RunCommand(runner),
	}
	commonflags.AddWorkspaceFlag(cmd)
	cmd.Flags().StringVar(&runner.Extension, "extension", "", "Where to write the Bicep extension, a file or br:<registry>/<path>:<tag>. Default .radius/<name>.tgz in a git repo, and ./<name>.tgz outside one.")
	cmd.Flags().BoolVar(&runner.RepoOnly, "repo-only", false, "Only add the cloud to the current git repo, from the image. Needs no Radius or cluster.")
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
	RepoOnly  bool

	image string
	// radiusDir is the repo's .radius folder, and inRepo whether install runs in a git repo.
	radiusDir string
	inRepo    bool
}

// Validate reads the arguments and the workspace.
func (r *InstallRunner) Validate(cmd *cobra.Command, args []string) error {
	r.image = args[0]
	for _, e := range r.Env {
		if !strings.Contains(e, "=") {
			return clierrors.Message("--env takes NAME=VALUE, not %q", e)
		}
	}
	r.radiusDir, r.inRepo = findRadiusDir(".")
	if r.RepoOnly {
		if len(r.Env) > 0 {
			return clierrors.Message("--env sets the plugin pod's environment, and --repo-only runs no pod.")
		}
		if !r.inRepo {
			return clierrors.Message("--repo-only adds the cloud to a git repo, and the current folder isn't in one.")
		}
		return nil
	}
	var err error
	r.Workspace, err = cli.RequireWorkspace(cmd, r.ConfigHolder.Config)
	return err
}

// Run runs the plugin, installs it in Radius, writes the Bicep extension, and adds the cloud to the repo.
func (r *InstallRunner) Run(ctx context.Context) error {
	var def *folder.Plugin
	var byDigest string
	var err error
	if r.RepoOnly {
		def, byDigest, err = r.readImage(ctx)
	} else {
		def, byDigest, err = r.install(ctx)
	}
	if err != nil {
		return err
	}
	if r.Extension == "" {
		r.Extension = def.Name + ".tgz"
		if r.inRepo {
			r.Extension = filepath.Join(r.radiusDir, def.Name+".tgz")
			if err := os.MkdirAll(r.radiusDir, 0o755); err != nil {
				return err
			}
		}
	}
	if err := writeExtension(ctx, def, r.Extension); err != nil {
		return err
	}
	types := []string{}
	for _, t := range def.Types {
		types = append(types, t.TypeName)
	}
	sort.Strings(types)

	if r.RepoOnly {
		r.Output.LogInfo("Added the %s cloud to this repo, with %d types: %s. Radius isn't changed: run rad cloud install without --repo-only to run the plugin.", def.DisplayName, len(types), strings.Join(types, ", "))
	} else {
		r.Output.LogInfo("Installed the %s plugin with %d types: %s.", def.DisplayName, len(types), strings.Join(types, ", "))
	}
	written := []string{shown(r.Extension) + " (the Bicep extension)"}
	manual := fmt.Sprintf("Add its Bicep extension to bicepconfig.json:\n\n  \"extensions\": { \"%s\": \"%s\" }\n", def.Name, r.Extension)
	if r.inRepo {
		files, why := r.addToRepo(def, byDigest)
		written = append(written, files...)
		manual = ""
		if why != "" {
			ref := extensionReference(r.radiusDir, r.Extension)
			if ref == "" {
				ref = r.Extension
			}
			manual = fmt.Sprintf("%s Add the extension by hand:\n\n  \"extensions\": { \"%s\": \"%s\" }\n", why, def.Name, ref)
		}
	}
	r.Output.LogInfo("\nWrote:\n  %s", strings.Join(written, "\n  "))
	if manual != "" {
		r.Output.LogInfo("\n%s", manual)
	}
	r.Output.LogInfo(`
Then give an environment a scope, and register a credential:

  rad env update <env> --cloud-scope %s=%s
%s`, def.Name, scopePattern(def.Scope), registerHint(def))
	return nil
}

// addToRepo writes .radius/clouds/<name>.yaml and adds the extension to .radius/bicepconfig.json. It returns the
// files it wrote, and why it left bicepconfig.json alone, if it did. A file it can't write doesn't fail the install,
// which already happened.
func (r *InstallRunner) addToRepo(def *folder.Plugin, byDigest string) ([]string, string) {
	written := []string{}
	if path, err := writeCloudFile(r.radiusDir, def, byDigest, r.image); err != nil {
		r.Output.LogInfo("Warning: didn't write %s: %v", shown(filepath.Join(r.radiusDir, cloudsDirName, def.Name+".yaml")), err)
	} else {
		written = append(written, shown(path))
	}
	config := filepath.Join(r.radiusDir, bicepConfigName)
	ref := extensionReference(r.radiusDir, r.Extension)
	if ref == "" {
		return written, fmt.Sprintf("Didn't change %s, because the extension is outside %s.", shown(config), shown(r.radiusDir))
	}
	if err := addExtension(config, def.Name, ref); err != nil {
		return written, fmt.Sprintf("Didn't change %s, because %v.", shown(config), err)
	}
	return append(written, shown(config)+" (extensions."+def.Name+")"), ""
}

// shown returns path relative to the current folder when that is shorter, for the output.
func shown(path string) string {
	if strings.Contains(path, ":") && !filepath.IsAbs(path) {
		return path
	}
	wd, err := os.Getwd()
	if err != nil {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	if rel, err := filepath.Rel(wd, abs); err == nil && len(rel) < len(abs) {
		return rel
	}
	return abs
}

// readImage builds the plugin from the files in its image, as the plugin does when it starts, leaving out the types
// with no test, so the repo describes what an install would serve.
func (r *InstallRunner) readImage(ctx context.Context) (*folder.Plugin, string, error) {
	dir, err := os.MkdirTemp("", "rad-cloud-install-*")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)
	_, byDigest, err := image.ReadFiles(ctx, r.image, r.PlainHTTP, dir)
	if err != nil {
		return nil, "", clierrors.MessageWithCause(err, "Failed to read the plugin's image")
	}
	repo, err := folder.Load(dir)
	if err != nil {
		return nil, "", clierrors.MessageWithCause(err, "Failed to read the plugin's files from its image")
	}
	built, err := repo.Build()
	if err != nil {
		return nil, "", clierrors.MessageWithCause(err, "Failed to build the plugin's types")
	}
	tests, err := repo.Tests()
	if err != nil {
		return nil, "", err
	}
	def, _ := built.WithoutUntested(tests)
	if err := def.Validate(); err != nil {
		return nil, "", clierrors.MessageWithCause(err, "The plugin isn't valid")
	}
	return def, byDigest, nil
}

// install runs the plugin's pod and installs it in Radius, and returns what Radius installed.
func (r *InstallRunner) install(ctx context.Context) (*folder.Plugin, string, error) {
	name, byDigest, err := image.Inspect(ctx, r.image, r.PlainHTTP)
	if err != nil {
		return nil, "", clierrors.MessageWithCause(err, "Failed to read the plugin's image")
	}
	kubeContext, _ := r.Workspace.KubernetesContext()
	client, _, err := kubernetes.NewClientset(kubeContext)
	if err != nil {
		return nil, "", err
	}
	deploymentName := "plugin-" + name
	previous := ""
	if d, err := client.AppsV1().Deployments(radiusNamespace).Get(ctx, deploymentName, metav1.GetOptions{}); err == nil && len(d.Spec.Template.Spec.Containers) > 0 {
		previous = d.Spec.Template.Spec.Containers[0].Image
	}

	r.Output.LogInfo("Running the %s plugin (%s) in %s...", name, byDigest, radiusNamespace)
	if err := r.deploy(ctx, client, name, byDigest); err != nil {
		return nil, "", err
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
		return nil, "", err
	}
	def := installed.Plugin
	types := []string{}
	for typeName := range installed.Types {
		types = append(types, typeName)
	}
	sort.Strings(types)
	if def.Types, err = r.fetchTypes(ctx, name, types); err != nil {
		return nil, "", err
	}
	return def, byDigest, nil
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

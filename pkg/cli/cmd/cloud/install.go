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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8s "k8s.io/client-go/kubernetes"

	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/clierrors"
	"github.com/radius-project/radius/pkg/cli/framework"
	"github.com/radius-project/radius/pkg/cli/kubernetes"
	"github.com/radius-project/radius/pkg/cli/output"
	"github.com/radius-project/radius/pkg/cloudprovider/manifest"
	"github.com/radius-project/radius/pkg/process"
	"github.com/radius-project/radius/pkg/to"
)

const (
	radiusNamespace = "radius-system"

	// ProvidersConfigMap is the ConfigMap UCP mounts, which holds one key per installed provider.
	ProvidersConfigMap = "ucp-cloud-providers"
)

// NewInstallCommand creates rad cloud install.
func NewInstallCommand(factory framework.Factory) (*cobra.Command, framework.Runner) {
	runner := &InstallRunner{Output: factory.GetOutput(), ConfigHolder: factory.GetConfigHolder()}
	cmd := &cobra.Command{
		Use:   "install <dir>",
		Short: "Install a cloud provider into a Radius installation",
		Long: `Install a cloud provider into a Radius installation: run the provider as a Deployment in radius-system,
register its plane with UCP, restart UCP so it connects, and package the provider's Bicep extension.`,
		Example: `
# Install the STACKIT provider against its fake
rad cloud install ./radius-cloud-stackit --image localhost:5012/stackit-provider:dev \
  --env RADIUS_CLOUD_ENDPOINT=http://stackit-fake.radius-system:8080`,
		Args: cobra.ExactArgs(1),
		RunE: framework.RunCommand(runner),
	}
	cmd.Flags().String("context", "", "The Kubernetes context to use. Default the current context.")
	cmd.Flags().StringVar(&runner.Image, "image", "", "The provider's image. Default the manifest's provider.image.")
	cmd.Flags().StringArrayVar(&runner.Env, "env", nil, "An environment variable of the provider, NAME=VALUE, such as an endpoint override for a fake.")
	cmd.Flags().StringVar(&runner.Extension, "extension", "", "Where to write the Bicep extension. Default <dir>/<name>.tgz.")
	return cmd, runner
}

// InstallRunner runs rad cloud install.
type InstallRunner struct {
	Output       output.Interface
	ConfigHolder *framework.ConfigHolder

	KubeContext string
	Image       string
	Env         []string
	Extension   string
	manifest    *manifest.Manifest
}

// Validate reads the manifest and the context.
func (r *InstallRunner) Validate(cmd *cobra.Command, args []string) error {
	m, err := manifest.Load(args[0])
	if err != nil {
		return clierrors.MessageWithCause(err, "Failed to read the cloud provider's manifest")
	}
	r.manifest = m
	if r.Image == "" {
		r.Image = m.Provider.Image
	}
	if r.Image == "" {
		return clierrors.Message("Set --image or provider.image in cloud.yaml.")
	}
	for _, e := range r.Env {
		if !strings.Contains(e, "=") {
			return clierrors.Message("--env takes NAME=VALUE, not %q", e)
		}
	}
	if r.Extension == "" {
		r.Extension = filepath.Join(m.Dir(), m.Name+".tgz")
	}
	// An empty context is the kubeconfig's current context.
	r.KubeContext, err = cmd.Flags().GetString("context")
	return err
}

// Run installs the provider.
func (r *InstallRunner) Run(ctx context.Context) error {
	client, _, err := kubernetes.NewClientset(r.KubeContext)
	if err != nil {
		return err
	}
	name := r.manifest.Name + "-provider"
	port := int32(r.manifest.Provider.Port)
	labels := map[string]string{"app.kubernetes.io/name": name, "app.kubernetes.io/part-of": "radius", "radapp.io/cloud-provider": r.manifest.Name}

	r.Output.LogInfo("Deploying the %s provider (%s) to %s in the Kubernetes context %q...", r.manifest.DisplayName, r.Image, radiusNamespace, r.KubeContext)
	env := []corev1.EnvVar{}
	for _, e := range r.Env {
		k, v, _ := strings.Cut(e, "=")
		env = append(env, corev1.EnvVar{Name: k, Value: v})
	}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: radiusNamespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: to.Ptr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:            "provider",
						Image:           r.Image,
						ImagePullPolicy: corev1.PullAlways,
						Ports:           []corev1.ContainerPort{{Name: "grpc", ContainerPort: port}},
						Env:             env,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: to.Ptr(false),
							RunAsNonRoot:             to.Ptr(true),
							ReadOnlyRootFilesystem:   to.Ptr(true),
						},
					}},
				},
			},
		},
	}
	if err := apply(ctx, client, deployment); err != nil {
		return err
	}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: radiusNamespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app.kubernetes.io/name": name},
			Ports:    []corev1.ServicePort{{Name: "grpc", Port: port, TargetPort: intstr.FromInt32(port)}},
		},
	}
	if err := apply(ctx, client, service); err != nil {
		return err
	}
	if err := waitReady(ctx, client, name); err != nil {
		return err
	}

	r.Output.LogInfo("Registering the %s plane with UCP...", r.manifest.Name)
	entry := fmt.Sprintf("name: %s\nendpoint: %s.%s:%d\n", r.manifest.Name, name, radiusNamespace, port)
	configMaps := client.CoreV1().ConfigMaps(radiusNamespace)
	existing, err := configMaps.Get(ctx, ProvidersConfigMap, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = configMaps.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: ProvidersConfigMap, Namespace: radiusNamespace},
			Data:       map[string]string{r.manifest.Name + ".yaml": entry},
		}, metav1.CreateOptions{})
	case err == nil:
		if existing.Data == nil {
			existing.Data = map[string]string{}
		}
		existing.Data[r.manifest.Name+".yaml"] = entry
		_, err = configMaps.Update(ctx, existing, metav1.UpdateOptions{})
	}
	if err != nil {
		return err
	}

	// UCP connects to the providers it lists only when it starts.
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"radapp.io/cloud-providers-changed":%q}}}}}`, time.Now().UTC().Format(time.RFC3339))
	if _, err := client.AppsV1().Deployments(radiusNamespace).Patch(ctx, "ucp", types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		return clierrors.MessageWithCause(err, "Failed to restart UCP")
	}
	if err := waitReady(ctx, client, "ucp"); err != nil {
		return err
	}

	if err := r.packageExtension(ctx); err != nil {
		return err
	}
	r.Output.LogInfo(`Installed the %[1]s provider. Add the extension to bicepconfig.json:

  "extensions": { "%[2]s": "%[3]s" }

then point an environment at a scope, such as:

  rad env update <env> --cloud-scope %[2]s=%[4]s`, r.manifest.DisplayName, r.manifest.Name, r.Extension, scopeExample(r.manifest))
	return nil
}

func (r *InstallRunner) packageExtension(ctx context.Context) error {
	index := filepath.Join(r.manifest.Path(r.manifest.Bicep), "index.json")
	if _, err := os.Stat(index); err != nil {
		return clierrors.Message("%s doesn't exist: run rad cloud generate first", index)
	}
	bicepPath, err := bicep.GetBicepFilePath()
	if err != nil {
		return err
	}
	cmd := process.CommandContext(ctx, bicepPath, "publish-extension", index, "--target", r.Extension, "--force")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return clierrors.MessageWithCause(err, "Failed to package the Bicep extension")
	}
	return nil
}

func scopeExample(m *manifest.Manifest) string {
	parts := []string{}
	for _, segment := range m.Scope {
		parts = append(parts, segment+"/<"+manifest.Singular(segment)+">")
	}
	return strings.Join(parts, "/")
}

// apply creates or replaces a Deployment or a Service.
func apply(ctx context.Context, client k8s.Interface, object any) error {
	switch o := object.(type) {
	case *appsv1.Deployment:
		deployments := client.AppsV1().Deployments(o.Namespace)
		existing, err := deployments.Get(ctx, o.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			_, err = deployments.Create(ctx, o, metav1.CreateOptions{})
			return err
		} else if err != nil {
			return err
		}
		o.ResourceVersion = existing.ResourceVersion
		// A new pod pulls the image again, so the same tag picks up a new build.
		o.Spec.Template.Annotations = map[string]string{"radapp.io/installed": time.Now().UTC().Format(time.RFC3339)}
		_, err = deployments.Update(ctx, o, metav1.UpdateOptions{})
		return err
	case *corev1.Service:
		services := client.CoreV1().Services(o.Namespace)
		existing, err := services.Get(ctx, o.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			_, err = services.Create(ctx, o, metav1.CreateOptions{})
			return err
		} else if err != nil {
			return err
		}
		o.ResourceVersion = existing.ResourceVersion
		o.Spec.ClusterIP = existing.Spec.ClusterIP
		_, err = services.Update(ctx, o, metav1.UpdateOptions{})
		return err
	}
	return fmt.Errorf("unsupported object %T", object)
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
			return clierrors.Message("%s didn't become ready in 5 minutes", name)
		}
		time.Sleep(2 * time.Second)
	}
}

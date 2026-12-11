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

package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	helm "helm.sh/helm/v4/pkg/action"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	kubefake "helm.sh/helm/v4/pkg/kube/fake"
	"helm.sh/helm/v4/pkg/storage/driver"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	typedapps "k8s.io/client-go/kubernetes/typed/apps/v1"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// MigrateControllerStrategy prepares the controller strategy and legacy dynamic-rp port for upgrade.
// Only the Radius entry points call this; generic Helm operations (including Contour and rollback) are unchanged.
func (client *HelmClientImpl) MigrateControllerStrategy(ctx context.Context, configuration *helm.Configuration, helmChart *chart.Chart, values map[string]any, releaseName, namespace string, reuseValues bool) error {
	history, err := client.RunHelmHistory(configuration, releaseName)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read Radius release history: %w", err)
	}

	// Match Helm's baseline selection, value merging, capabilities and lookups without writing release history
	// or applying resources. In particular, a failed last revision need not be the values baseline.
	renderConfig := &helm.Configuration{
		RESTClientGetter:    configuration.RESTClientGetter,
		RegistryClient:      configuration.RegistryClient,
		Capabilities:        configuration.Capabilities,
		CustomTemplateFuncs: configuration.CustomTemplateFuncs,
		KubeClient:          &kubefake.PrintingKubeClient{Out: io.Discard},
	}
	renderConfig.Releases, err = releaseHistoryStorage(history)
	if err != nil {
		return fmt.Errorf("failed to copy Radius release history: %w", err)
	}
	ssa := usesServerSideApply(configuration, releaseName)
	upgrade := newUpgradeClient(renderConfig, namespace, false, reuseValues, 0, ssa)
	upgrade.DryRunStrategy = helm.DryRunServer
	rendered, err := upgrade.RunWithContext(ctx, releaseName, cloneChart(helmChart), copyValues(values))
	if err != nil {
		return fmt.Errorf("failed to render Radius controller upgrade: %w", err)
	}
	revision, err := asRelease(rendered)
	if err != nil {
		return err
	}
	objects, err := renderedObjects(revision.Manifest, namespace)
	if err != nil {
		return fmt.Errorf("failed to read rendered Radius deployments: %w", err)
	}
	var recreate, migratePort bool
	for _, name := range []string{"controller", "dynamic-rp"} {
		object := objects[manifestObjectKey("apps", "Deployment", name)]
		if object == nil || object.GetAPIVersion() != "apps/v1" {
			continue
		}
		var deployment appsv1.Deployment
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &deployment); err != nil {
			return fmt.Errorf("failed to read rendered %s Deployment: %w", name, err)
		}
		if name == "controller" {
			recreate = deployment.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType
		} else {
			migratePort = ssa && hasDynamicRPPort(&deployment, 8082)
		}
	}
	if !recreate && !migratePort {
		return nil
	}

	config, err := configuration.RESTClientGetter.ToRESTConfig()
	if err != nil {
		return fmt.Errorf("failed to get Radius Kubernetes configuration: %w", err)
	}
	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to create Radius Kubernetes client: %w", err)
	}
	deployments := kubeClient.AppsV1().Deployments(namespace)
	if migratePort {
		if err := migrateDynamicRPPort(ctx, deployments, releaseName, namespace); err != nil {
			return err
		}
	}
	if recreate {
		return migrateControllerDeployment(ctx, deployments, releaseName, namespace)
	}
	return nil
}

func hasDynamicRPPort(deployment *appsv1.Deployment, number int32) bool {
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name != "dynamic-rp" {
			continue
		}
		for _, port := range container.Ports {
			if port.Name == "dynamic-rp" && port.ContainerPort == number && (port.Protocol == corev1.ProtocolTCP || port.Protocol == "") {
				return true
			}
		}
	}
	return false
}

// Hand only the v0.62 TCP/5443 list entry to Helm. Its next apply then prunes the
// omitted entry and adds TCP/8082 in one pod-template update. Other fields and
// other managers keep their ownership, even if the upgrade itself fails.
func migrateDynamicRPPort(ctx context.Context, deployments typedapps.DeploymentInterface, releaseName, namespace string) error {
	d, err := deployments.Get(ctx, "dynamic-rp", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read dynamic-rp Deployment: %w", err)
	}
	if !hasDynamicRPPort(d, 5443) {
		return nil
	}
	if !helmOwned(d, namespace, releaseName) {
		return fmt.Errorf("dynamic-rp Deployment in %q is not owned by Helm release %q", namespace, releaseName)
	}
	legacy, helmIndex := -1, -1
	for i, entry := range d.ManagedFields {
		if entry.Operation != metav1.ManagedFieldsOperationApply || entry.Subresource != "" {
			continue
		}
		switch entry.Manager {
		case FieldManager:
			legacy = i
		case "helm":
			helmIndex = i
		default:
			continue
		}
		if entry.APIVersion != "apps/v1" || entry.FieldsType != "FieldsV1" || entry.FieldsV1 == nil {
			return fmt.Errorf("unrecognized %s ownership on dynamic-rp Deployment", entry.Manager)
		}
	}
	if legacy == -1 {
		return nil
	}
	fields := d.ManagedFields
	old := fieldpath.NewSet()
	if err := old.FromJSON(fields[legacy].FieldsV1.GetRawReader()); err != nil {
		return fmt.Errorf("read rad ownership on dynamic-rp Deployment: %w", err)
	}
	port := fieldpath.MakePathOrDie("spec", "template", "spec", "containers", fieldpath.KeyByFields("name", "dynamic-rp"),
		"ports", fieldpath.KeyByFields("containerPort", 5443, "protocol", "TCP"))
	remaining := old.RecursiveDifference(fieldpath.NewSet(port))
	moved := old.Difference(remaining)
	if moved.Empty() {
		return nil
	}
	if helmIndex == -1 {
		entry := fields[legacy]
		entry.Manager = "helm"
		helmIndex = len(fields)
		fields = append(fields, entry)
	} else {
		current := fieldpath.NewSet()
		if err := current.FromJSON(fields[helmIndex].FieldsV1.GetRawReader()); err != nil {
			return fmt.Errorf("read Helm ownership on dynamic-rp Deployment: %w", err)
		}
		moved = current.Union(moved)
	}
	for i, set := range map[int]*fieldpath.Set{legacy: remaining, helmIndex: moved} {
		data, err := set.ToJSON()
		if err != nil {
			return fmt.Errorf("encode dynamic-rp Deployment ownership: %w", err)
		}
		fields[i].FieldsV1 = metav1.NewFieldsV1(string(data))
	}
	if remaining.Empty() {
		fields = append(fields[:legacy], fields[legacy+1:]...)
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": d.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": d.ResourceVersion},
		{"op": "replace", "path": "/metadata/managedFields", "value": fields},
	})
	if err != nil {
		return err
	}
	if err := checkCertificateOffOperation(ctx); err != nil {
		return err
	}
	if _, err := deployments.Patch(ctx, d.Name, types.JSONPatchType, patch, metav1.PatchOptions{FieldManager: FieldManager}); err != nil {
		return fmt.Errorf("hand off legacy dynamic-rp port to Helm: %w", err)
	}
	return nil
}

func migrateControllerDeployment(ctx context.Context, deployments typedapps.DeploymentInterface, releaseName, namespace string) error {
	deployment, err := deployments.Get(ctx, "controller", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read controller Deployment in namespace %q: %w", namespace, err)
	}
	if deployment.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType && deployment.Spec.Strategy.RollingUpdate == nil {
		return nil
	}
	if deployment.Labels["app.kubernetes.io/managed-by"] != "Helm" ||
		deployment.Annotations["meta.helm.sh/release-name"] != releaseName ||
		deployment.Annotations["meta.helm.sh/release-namespace"] != namespace {
		return fmt.Errorf("controller Deployment in namespace %q is not owned by Helm release %q; refusing to change its strategy", namespace, releaseName)
	}

	// Changing strategy alone leaves the running pod and replica count untouched. UID and resourceVersion tests
	// prevent overwriting a concurrently edited or replaced Deployment; the user can retry after a conflict.
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": deployment.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": deployment.ResourceVersion},
		{"op": "add", "path": "/spec/strategy", "value": appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}},
	})
	if err != nil {
		return fmt.Errorf("failed to encode controller strategy migration: %w", err)
	}
	if err := checkCertificateOffOperation(ctx); err != nil {
		return err
	}
	if _, err := deployments.Patch(ctx, deployment.Name, types.JSONPatchType, patch, metav1.PatchOptions{FieldManager: FieldManager}); err != nil {
		return fmt.Errorf("failed to migrate controller Deployment in namespace %q to Recreate; retry after resolving the error: %w", namespace, err)
	}
	return nil
}

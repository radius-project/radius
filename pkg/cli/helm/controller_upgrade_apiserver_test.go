//go:build !windows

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
	"bytes"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	helm "helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/kube"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	appsapply "k8s.io/client-go/applyconfigurations/apps/v1"
	coreapply "k8s.io/client-go/applyconfigurations/core/v1"
	runtimelog "sigs.k8s.io/controller-runtime/pkg/log"
)

func TestLegacyDynamicRPPortUpgrade(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	kubeconfig, client := startTestAPIServer(t)
	shipping, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	path, desired := shippingTemplatesChart(t, "_helpers.tpl", "_workload-values.tpl", "_provider-transition.tpl", "dynamic-rp/deployment.yaml")
	desired.Metadata, desired.Values = shipping.Metadata, shipping.Values
	previous, err := loader.Load(path)
	require.NoError(t, err)
	previous.Metadata, previous.Values = shipping.Metadata, shipping.Values
	for _, file := range previous.Templates {
		if file.Name == "templates/deployment.yaml" {
			// The v0.62.0 chart declared this same port name on TCP/5443.
			file.Data = bytes.Replace(file.Data, []byte("containerPort: 8082"), []byte("containerPort: 5443"), 1)
		}
	}
	vals := map[string]any{"dynamicrp": map[string]any{"buildkit": map[string]any{"enabled": false}}}
	for _, ns := range []string{"legacy", "co-owned"} {
		t.Run(ns, func(t *testing.T) {
			flags := genericclioptions.NewConfigFlags(false)
			flags.KubeConfig, flags.Namespace = &kubeconfig, &ns
			cfg := &helm.Configuration{}
			require.NoError(t, cfg.Init(flags, ns, helmDriverSecret))
			manager := kube.ManagedFieldsManager
			t.Cleanup(func() { kube.ManagedFieldsManager = manager })
			kube.ManagedFieldsManager = "rad"
			rad := NewHelmClient()
			_, err := rad.RunHelmInstall(cfg, cloneChart(previous), vals, "radius", ns, false, time.Minute, nil)
			require.NoError(t, err)
			kube.ManagedFieldsManager = "helm"
			deployments := client.AppsV1().Deployments(ns)
			if ns == "co-owned" {
				// Standalone Helm has already shared ownership of unchanged legacy values.
				_, err := rad.RunHelmUpgrade(cfg, cloneChart(previous), nil, "radius", ns, false, true, time.Minute)
				require.NoError(t, err)
			}
			upgrade := func() error {
				_, err := rad.RunHelmUpgrade(cfg, cloneChart(desired), nil, "radius", ns, false, true, time.Minute)
				return err
			}
			require.ErrorContains(t, upgrade(), `Duplicate value: "dynamic-rp"`)
			operator := appsapply.Deployment("dynamic-rp", ns).WithAnnotations(map[string]string{"operator": "keep"})
			if ns == "co-owned" {
				port := coreapply.ContainerPort().WithContainerPort(5443).WithProtocol(corev1.ProtocolTCP).WithName("dynamic-rp")
				operator.WithSpec(appsapply.DeploymentSpec().WithTemplate(coreapply.PodTemplateSpec().WithSpec(coreapply.PodSpec().
					WithContainers(coreapply.Container().WithName("dynamic-rp").WithPorts(port)))))
			}
			before, err := deployments.Apply(t.Context(), operator, metav1.ApplyOptions{FieldManager: "operator"})
			require.NoError(t, err)
			require.NoError(t, rad.MigrateControllerStrategy(t.Context(), cfg, desired, nil, "radius", ns, true))
			after, err := deployments.Get(t.Context(), "dynamic-rp", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, before.Generation, after.Generation, "ownership handoff must not roll pods")
			if ns == "co-owned" {
				require.ErrorContains(t, upgrade(), `Duplicate value: "dynamic-rp"`)
				return
			}
			require.NoError(t, upgrade())
			after, err = deployments.Get(t.Context(), "dynamic-rp", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, before.UID, after.UID)
			require.True(t, hasDynamicRPPort(after, 8082))
			require.False(t, hasDynamicRPPort(after, 5443))
			require.Equal(t, "keep", after.Annotations["operator"])
		})
	}
}

func TestControllerStrategyMigration(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Run make test or set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	runtimelog.SetLogger(logr.Discard())
	kubeconfig, client := startTestAPIServer(t)
	shipping, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	path, desired := shippingTemplatesChart(t, "_helpers.tpl", "_provider-transition.tpl", "controller/deployment.yaml")
	desired.Values, desired.Metadata = shipping.Values, shipping.Metadata
	previous, err := loader.Load(path)
	require.NoError(t, err)
	previous.Values, previous.Metadata = shipping.Values, shipping.Metadata
	for _, file := range previous.Templates {
		if file.Name == "templates/deployment.yaml" {
			start := bytes.Index(file.Data, []byte("  strategy:\n"))
			end := bytes.Index(file.Data, []byte("  selector:\n"))
			require.GreaterOrEqual(t, start, 0)
			require.Greater(t, end, start)
			file.Data = append(bytes.Clone(file.Data[:start]), file.Data[end:]...)
		}
	}

	for index, tt := range []struct {
		name        string
		ssa         bool
		failedFirst bool
		fresh       bool
	}{
		{name: "SSA", ssa: true},
		{name: "CSA"},
		{name: "retry failed SSA upgrade", ssa: true, failedFirst: true},
		{name: "fresh SSA installation", ssa: true, fresh: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			namespace := fmt.Sprintf("controller-migration-%d", index)
			flags := genericclioptions.NewConfigFlags(false)
			flags.KubeConfig, flags.Namespace = &kubeconfig, &namespace
			configuration := &helm.Configuration{}
			require.NoError(t, configuration.Init(flags, namespace, helmDriverSecret))
			helmClient := NewHelmClient()
			if tt.fresh {
				require.NoError(t, helmClient.MigrateControllerStrategy(t.Context(), configuration, desired, nil, "radius", namespace, true))
			}
			install := newInstallClient(configuration, "radius", namespace, false, time.Minute)
			install.ServerSideApply = tt.ssa
			initialChart := previous
			if tt.fresh {
				initialChart = desired
			}
			_, err := install.Run(cloneChart(initialChart), nil)
			require.NoError(t, err)
			deployments := client.AppsV1().Deployments(namespace)
			before, err := deployments.Get(t.Context(), "controller", metav1.GetOptions{})
			require.NoError(t, err)
			if !tt.fresh {
				require.Equal(t, appsv1.RollingUpdateDeploymentStrategyType, before.Spec.Strategy.Type)
				require.NotNil(t, before.Spec.Strategy.RollingUpdate)
			}
			if tt.failedFirst {
				_, err = helmClient.RunHelmUpgrade(configuration, cloneChart(desired), nil, "radius", namespace, false, true, time.Minute)
				require.ErrorContains(t, err, "may not be specified when strategy `type` is 'Recreate'")
			}
			history, err := helmClient.RunHelmHistory(configuration, "radius")
			require.NoError(t, err)
			require.NoError(t, helmClient.MigrateControllerStrategy(t.Context(), configuration, desired, nil, "radius", namespace, true))
			migrated, err := deployments.Get(t.Context(), "controller", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, before.UID, migrated.UID)
			require.Equal(t, before.Spec.Template, migrated.Spec.Template)
			require.Equal(t, before.Spec.Replicas, migrated.Spec.Replicas)
			require.Equal(t, appsv1.RecreateDeploymentStrategyType, migrated.Spec.Strategy.Type)
			require.Nil(t, migrated.Spec.Strategy.RollingUpdate)
			require.NoError(t, helmClient.MigrateControllerStrategy(t.Context(), configuration, desired, nil, "radius", namespace, true))
			again, err := deployments.Get(t.Context(), "controller", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, migrated.ResourceVersion, again.ResourceVersion, "migration must be idempotent")
			afterHistory, err := helmClient.RunHelmHistory(configuration, "radius")
			require.NoError(t, err)
			require.Equal(t, history, afterHistory, "rendering and migration must not change Helm history")
			upgraded, err := helmClient.RunHelmUpgrade(configuration, cloneChart(desired), nil, "radius", namespace, false, true, time.Minute)
			require.NoError(t, err)
			require.Equal(t, releasecommon.StatusDeployed, upgraded.Info.Status)
			after, err := deployments.Get(t.Context(), "controller", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, before.UID, after.UID)
			require.Equal(t, appsv1.RecreateDeploymentStrategyType, after.Spec.Strategy.Type)
			require.Nil(t, after.Spec.Strategy.RollingUpdate)
		})
	}
}

func TestControllerStrategyMigrationUsesRenderedUpgrade(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Run make test or set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	runtimelog.SetLogger(logr.Discard())
	kubeconfig, client := startTestAPIServer(t)
	previous := &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: "v2", Name: "radius", Version: "0.1.0"},
		Templates: []*common.File{{Name: "templates/controller.yaml", Data: []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: controller
spec:
  selector:
    matchLabels: {app: controller}
  template:
    metadata:
      labels: {app: controller}
    spec:
      containers:
        - name: controller
          image: example.invalid/controller:test
`)}},
	}
	desired := cloneChart(previous)
	template := *previous.Templates[0]
	desired.Templates = []*common.File{&template}
	desired.Templates[0].Data = bytes.Replace(desired.Templates[0].Data, []byte("spec:\n"), []byte(`spec:
  {{- if .Values.reject }}{{ fail "render rejected" }}{{ end }}
  {{- if and .Release.IsUpgrade (gt .Release.Revision 1) .Values.recreate (lookup "apps/v1" "Deployment" .Release.Namespace "controller") }}
  strategy:
    type: Recreate
    rollingUpdate: null
  {{- end }}
`), 1)
	for index, tt := range []struct {
		name      string
		reuse     bool
		values    map[string]any
		failed    bool
		wantError string
		want      appsv1.DeploymentStrategyType
	}{
		{name: "stored value and lookup", reuse: true, want: appsv1.RecreateDeploymentStrategyType},
		{name: "override", reuse: true, values: map[string]any{"recreate": false}, want: appsv1.RollingUpdateDeploymentStrategyType},
		{name: "reset values", want: appsv1.RollingUpdateDeploymentStrategyType},
		{name: "failed revision uses deployed values", reuse: true, failed: true, want: appsv1.RecreateDeploymentStrategyType},
		{name: "render error leaves controller unchanged", reuse: true, values: map[string]any{"reject": true}, wantError: "render rejected", want: appsv1.RollingUpdateDeploymentStrategyType},
	} {
		t.Run(tt.name, func(t *testing.T) {
			namespace := fmt.Sprintf("rendered-migration-%d", index)
			flags := genericclioptions.NewConfigFlags(false)
			flags.KubeConfig, flags.Namespace = &kubeconfig, &namespace
			configuration := &helm.Configuration{}
			require.NoError(t, configuration.Init(flags, namespace, helmDriverSecret))
			helmClient := NewHelmClient()
			installed, err := helmClient.RunHelmInstall(configuration, cloneChart(previous), map[string]any{"recreate": true}, "radius", namespace, false, time.Minute, nil)
			require.NoError(t, err)
			if tt.failed {
				failed := *installed
				failed.Version = 2
				failed.Info = &releasev1.Info{Status: releasecommon.StatusFailed}
				failed.Config = map[string]any{"recreate": false}
				require.NoError(t, configuration.Releases.Create(&failed))
			}
			err = helmClient.MigrateControllerStrategy(t.Context(), configuration, desired, tt.values, "radius", namespace, tt.reuse)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
			} else {
				require.NoError(t, err)
			}
			deployment, err := client.AppsV1().Deployments(namespace).Get(t.Context(), "controller", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, tt.want, deployment.Spec.Strategy.Type)
		})
	}
}

// A standalone helm upgrade, as release verification runs, must not conflict with the fields rad installed.
func TestControllerStrategyStandaloneHelmUpgrade(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Run make test or set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	runtimelog.SetLogger(logr.Discard())
	kubeconfig, client := startTestAPIServer(t)
	shipping, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	_, desired := shippingTemplatesChart(t, "_helpers.tpl", "_provider-transition.tpl", "controller/deployment.yaml")
	desired.Values, desired.Metadata = shipping.Values, shipping.Metadata

	namespace := "controller-standalone-upgrade"
	flags := genericclioptions.NewConfigFlags(false)
	flags.KubeConfig, flags.Namespace = &kubeconfig, &namespace
	configuration := &helm.Configuration{}
	require.NoError(t, configuration.Init(flags, namespace, helmDriverSecret))
	manager := kube.ManagedFieldsManager
	t.Cleanup(func() { kube.ManagedFieldsManager = manager })

	kube.ManagedFieldsManager = "rad"
	_, err = NewHelmClient().RunHelmInstall(configuration, cloneChart(desired), nil, "radius", namespace, false, time.Minute, nil)
	require.NoError(t, err)

	kube.ManagedFieldsManager = "helm"
	upgrade := helm.NewUpgrade(configuration)
	upgrade.Namespace = namespace
	upgrade.ReuseValues = true
	upgrade.WaitStrategy = kube.HookOnlyStrategy
	_, err = upgrade.Run("radius", cloneChart(desired), map[string]any{})
	require.NoError(t, err)

	deployment, err := client.AppsV1().Deployments(namespace).Get(t.Context(), "controller", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, appsv1.RecreateDeploymentStrategyType, deployment.Spec.Strategy.Type)
	require.Nil(t, deployment.Spec.Strategy.RollingUpdate)
}

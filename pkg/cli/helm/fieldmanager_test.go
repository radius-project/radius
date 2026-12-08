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
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/stretchr/testify/require"
	helm "helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	runtimelog "sigs.k8s.io/controller-runtime/pkg/log"
)

// TestUpgradeTakesOverFields upgrades a value that another manager also owns. Radius must apply as Helm and take
// the field over, as client-side apply did with Helm 3, instead of failing with a server-side apply conflict.
func TestUpgradeTakesOverFields(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Run make test or set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	runtimelog.SetLogger(logr.Discard())
	kubeconfig, client := startTestAPIServer(t)

	chartPath := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(chartPath, "templates"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(chartPath, "Chart.yaml"),
		[]byte("apiVersion: v2\nname: radius\nversion: 0.1.0\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(chartPath, "values.yaml"), []byte("image: \"0.61\"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(chartPath, "templates", "configmap.yaml"), []byte(
		"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: field-manager\ndata:\n  image: {{ .Values.image | quote }}\n"), 0600))
	chart, err := loader.Load(chartPath)
	require.NoError(t, err)

	tests := []struct {
		name            string
		serverSideApply bool
		otherManager    string
		otherOperation  metav1.ManagedFieldsOperationType
	}{
		{name: "release asset name", serverSideApply: true, otherManager: "rad_linux_amd64", otherOperation: metav1.ManagedFieldsOperationApply},
		{name: "kubectl edit", serverSideApply: true, otherManager: "kubectl-edit", otherOperation: metav1.ManagedFieldsOperationUpdate},
		{name: "client-side apply release", serverSideApply: false, otherManager: "kubectl-edit", otherOperation: metav1.ManagedFieldsOperationUpdate},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			namespace := fmt.Sprintf("field-manager-%d", i)
			flags := genericclioptions.NewConfigFlags(false)
			flags.KubeConfig = &kubeconfig
			flags.Namespace = &namespace
			configuration := &helm.Configuration{}
			require.NoError(t, configuration.Init(flags, namespace, helmDriverSecret))

			installClient := newInstallClient(configuration, "radius", namespace, false, time.Minute)
			installClient.ServerSideApply = tt.serverSideApply
			_, err := installClient.Run(chart, map[string]any{})
			require.NoError(t, err)
			require.Equal(t, tt.serverSideApply, usesServerSideApply(configuration, "radius"))

			configMaps := client.CoreV1().ConfigMaps(namespace)
			if tt.otherOperation == metav1.ManagedFieldsOperationApply {
				_, err = configMaps.Apply(t.Context(),
					corev1ac.ConfigMap("field-manager", namespace).WithData(map[string]string{"image": "0.61"}),
					metav1.ApplyOptions{FieldManager: tt.otherManager})
			} else {
				_, err = configMaps.Patch(t.Context(), "field-manager", types.MergePatchType,
					[]byte(`{"data":{"image":"0.61-custom"}}`), metav1.PatchOptions{FieldManager: tt.otherManager})
			}
			require.NoError(t, err)
			configMap, err := configMaps.Get(t.Context(), "field-manager", metav1.GetOptions{})
			require.NoError(t, err)
			require.Contains(t, imageOwners(t, configMap), tt.otherManager)

			_, err = NewHelmClient().RunHelmUpgrade(configuration, chart, map[string]any{"image": "0.62.0"}, "radius", namespace, false, true, time.Minute)
			require.NoError(t, err)

			configMap, err = configMaps.Get(t.Context(), "field-manager", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, "0.62.0", configMap.Data["image"])
			require.NotContains(t, imageOwners(t, configMap), tt.otherManager)
			if tt.serverSideApply {
				require.Equal(t, []string{kube.ManagedFieldsManager}, imageOwners(t, configMap))
			}
		})
	}
}

func TestMigrateHelmFieldManagerRejectsEmptyContext(t *testing.T) {
	dir := t.TempDir()
	called := filepath.Join(dir, "called")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\n: > \"$CALLED\"\nexit 1\n"), 0700))
	t.Setenv("CALLED", called)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd := exec.CommandContext(t.Context(), "bash", "../../../deploy/migrate-helm-field-manager.sh", "", "radius-system", "radius", "configmap/test")
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "Usage:")
	require.NoFileExists(t, called)
}

func TestStandaloneHelmChangedValue(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Run make test or set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	kubeconfig, client := startTestAPIServer(t)
	shipping, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	_, chart := shippingTemplatesChart(t, "_helpers.tpl", "rp/configmaps.yaml")
	chart.Values, chart.Metadata = shipping.Values, shipping.Metadata
	for _, ns := range []string{"fresh", "legacy", "legacy-shared", "legacy-forced"} {
		t.Run(ns, func(t *testing.T) {
			flags := genericclioptions.NewConfigFlags(false)
			flags.KubeConfig, flags.Namespace = &kubeconfig, &ns
			cfg := &helm.Configuration{}
			require.NoError(t, cfg.Init(flags, ns, helmDriverSecret))
			manager := kube.ManagedFieldsManager
			t.Cleanup(func() { kube.ManagedFieldsManager = manager })
			if ns != "fresh" {
				kube.ManagedFieldsManager = "rad"
			}
			_, err := NewHelmClient().RunHelmInstall(cfg, cloneChart(chart), nil, "radius", ns, false, time.Minute, nil)
			require.NoError(t, err)
			kube.ManagedFieldsManager = "helm"
			upgrade := func(interval string) error {
				up := helm.NewUpgrade(cfg)
				up.Namespace, up.ReuseValues, up.WaitStrategy = ns, true, kube.HookOnlyStrategy
				vals := map[string]any{}
				if interval != "" {
					vals["rp"] = map[string]any{"workerServer": map[string]any{"dequeueInterval": interval}}
				}
				_, err := up.Run("radius", cloneChart(chart), vals)
				return err
			}
			const name = "applications-rp-config"
			const key = "radius-self-host.yaml"
			configMaps := client.CoreV1().ConfigMaps(ns)
			if ns != "fresh" {
				t.Setenv("KUBECONFIG", kubeconfig)
				t.Setenv("PATH", os.Getenv("KUBEBUILDER_ASSETS")+string(os.PathListSeparator)+os.Getenv("PATH"))
				migrate := func(release string) ([]byte, error) {
					return exec.CommandContext(t.Context(), "bash", "../../../deploy/migrate-helm-field-manager.sh", "test", ns, release, "configmap/"+name).CombinedOutput()
				}
				if ns == "legacy-shared" {
					_, err := configMaps.Apply(t.Context(), corev1ac.ConfigMap(name, ns).WithLabels(map[string]string{"app.kubernetes.io/part-of": "radius"}),
						metav1.ApplyOptions{FieldManager: "helm"})
					require.NoError(t, err)
					output, err := migrate("radius")
					require.Error(t, err)
					require.Contains(t, string(output), "cannot confirm helm owns every rad apply field")
					require.NoError(t, upgrade(""))
				}
				if ns == "legacy-forced" {
					vals := map[string]any{"rp": map[string]any{"workerServer": map[string]any{"dequeueInterval": "1s"}}}
					_, err := NewHelmClient().RunHelmUpgrade(cfg, cloneChart(chart), vals, "radius", ns, false, true, time.Minute)
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, upgrade("2s"), `conflict with "rad": .data.radius-self-host.yaml`)
				}
				cm, err := configMaps.Get(t.Context(), name, metav1.GetOptions{})
				require.NoError(t, err)
				other := metav1.ApplyOptions{FieldManager: "operator"}
				_, err = configMaps.Apply(t.Context(), corev1ac.ConfigMap(name, ns).WithData(map[string]string{key: cm.Data[key]}), other)
				require.NoError(t, err)
				output, err := migrate("unrelated")
				require.Error(t, err)
				require.Contains(t, string(output), "not owned by the specified Helm release")
				output, err = migrate("radius")
				require.NoError(t, err, "%s", output)
				cm, err = configMaps.Get(t.Context(), name, metav1.GetOptions{})
				require.NoError(t, err)
				for _, entry := range cm.ManagedFields {
					require.False(t, entry.Operation == metav1.ManagedFieldsOperationApply && entry.Manager == "rad")
				}
				require.ErrorContains(t, upgrade("2s"), `conflict with "operator": .data.radius-self-host.yaml`)
				_, err = configMaps.Apply(t.Context(), corev1ac.ConfigMap(name, ns), other)
				require.NoError(t, err)
			}
			require.NoError(t, upgrade("2s"))
			cm, err := configMaps.Get(t.Context(), name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Contains(t, cm.Data[key], `dequeueInterval: "2s"`)
		})
	}
}

// imageOwners returns the managers that own data.image on the ConfigMap.
func imageOwners(t *testing.T, configMap *corev1.ConfigMap) []string {
	t.Helper()
	var owners []string
	for _, fields := range configMap.ManagedFields {
		if fields.FieldsV1 == nil {
			continue
		}
		var owned struct {
			Data map[string]json.RawMessage `json:"f:data"`
		}
		require.NoError(t, json.Unmarshal(fields.FieldsV1.GetRawBytes(), &owned))
		if _, ok := owned.Data["f:image"]; ok {
			owners = append(owners, fields.Manager)
		}
	}
	return owners
}

// newTestRESTConfig loads the kubeconfig of a test API server with the client rate limits that rad uses. The
// client-go defaults (5 QPS, burst 10) are 10 times lower, so tests that pass these clients to rad code spent most
// of their time waiting in the rate limiter.
func newTestRESTConfig(t *testing.T, kubeconfig string) *rest.Config {
	t.Helper()
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err)
	kubeutil.ApplyQPSAndBurst(config, kubeutil.DefaultCLIQPS, kubeutil.DefaultCLIBurst)
	return config
}

// startTestAPIServer starts a private API server and returns a kubeconfig path and a client for it.
func startTestAPIServer(t *testing.T) (string, kubernetes.Interface) {
	t.Helper()

	// A regression must fail on this unusable config, never reach a user's cluster.
	unusedKubeconfig := filepath.Join(t.TempDir(), "unused-kubeconfig")
	require.NoError(t, os.WriteFile(unusedKubeconfig, []byte("invalid kubeconfig"), 0600))
	t.Setenv("KUBECONFIG", unusedKubeconfig)
	t.Setenv("USE_EXISTING_CLUSTER", "true")
	server := takeAPIServer()
	require.NoError(t, server.err)
	environment, config := server.environment, server.config
	t.Cleanup(func() {
		require.NoError(t, environment.Stop())
	})
	client, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{
			"test": {Server: config.Host, CertificateAuthorityData: config.CAData},
		},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{
			"test": {ClientCertificateData: config.CertData, ClientKeyData: config.KeyData},
		},
		Contexts: map[string]*clientcmdapi.Context{
			"test": {Cluster: "test", AuthInfo: "test"},
		},
		CurrentContext: "test",
	}, kubeconfig))

	return kubeconfig, client
}

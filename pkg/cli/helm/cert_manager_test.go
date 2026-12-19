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
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	helm "helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	helmcli "helm.sh/helm/v4/pkg/cli"
	kubefake "helm.sh/helm/v4/pkg/kube/fake"
	"helm.sh/helm/v4/pkg/release"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apiextfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/test/k8sutil"
)

func certManagerCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: certManagerCRDName}}
}

func certManagerController(namespace, versionLabel, image string) *appsv1.Deployment {
	labels := map[string]string{
		"app.kubernetes.io/name":      "cert-manager",
		"app.kubernetes.io/component": "controller",
	}
	if versionLabel != "" {
		labels["app.kubernetes.io/version"] = versionLabel
	}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-manager", Namespace: namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "cert-manager-controller", Image: image}},
		}}},
		Status: appsv1.DeploymentStatus{UpdatedReplicas: 1, AvailableReplicas: 1},
	}
}

// withSidecar puts an istio-proxy container running image before the containers of deployment.
func withSidecar(deployment *appsv1.Deployment, image string) *appsv1.Deployment {
	containers := deployment.Spec.Template.Spec.Containers
	deployment.Spec.Template.Spec.Containers = append([]corev1.Container{{Name: "istio-proxy", Image: image}}, containers...)
	return deployment
}

type fakeCertManagerCluster struct {
	crd        bool
	controller *appsv1.Deployment
	// injectorArgs are the arguments of the cainjector container.
	injectorArgs []string
}

func (c fakeCertManagerCluster) clients() (kubernetes.Interface, apiextclient.Interface) {
	kubeObjects := []runtime.Object{}
	if c.controller != nil {
		kubeObjects = append(kubeObjects, c.controller)
		webhook := certManagerController(c.controller.Namespace, "", "")
		webhook.Name = "cert-manager-webhook"
		webhook.Labels["app.kubernetes.io/name"] = "webhook"
		webhook.Labels["app.kubernetes.io/component"] = "webhook"
		cainjector := certManagerController(c.controller.Namespace, "", "")
		cainjector.Name = "cert-manager-cainjector"
		cainjector.Labels["app.kubernetes.io/name"] = "cainjector"
		cainjector.Labels["app.kubernetes.io/component"] = "cainjector"
		// The cert-manager chart's container name and image.
		cainjector.Spec.Template.Spec.Containers = []corev1.Container{{Name: "cert-manager-cainjector", Image: "quay.io/jetstack/cert-manager-cainjector:v1.21.2", Args: c.injectorArgs}}
		kubeObjects = append(kubeObjects, webhook, cainjector)
	}
	apiextObjects := []runtime.Object{}
	if c.crd {
		apiextObjects = append(apiextObjects, certManagerCRD())
	}

	return k8sfake.NewClientset(kubeObjects...), apiextfake.NewClientset(apiextObjects...)
}

func TestCertManagerClientsKubeconfigLoading(t *testing.T) {
	tests := []struct {
		name        string
		kubeconfig  []string
		contextName string
		wantServer  string
		wantErr     string
	}{
		{name: "default kubeconfig", wantServer: "home"},
		{name: "KUBECONFIG current context", kubeconfig: []string{"env"}, wantServer: "env"},
		{name: "KUBECONFIG replaces matching home context", kubeconfig: []string{"env"}, contextName: "shared", wantServer: "env"},
		{name: "explicit context in later merged file", kubeconfig: []string{"env", "extra"}, contextName: "extra-context", wantServer: "extra"},
		{name: "unknown context", kubeconfig: []string{"env"}, contextName: "missing-context", wantErr: "missing-context"},
		{name: "missing KUBECONFIG does not fall back home", kubeconfig: []string{"missing"}, wantErr: "no usable kubeconfig found"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			servers := map[string]*k8sutil.ForbiddenAPIServer{
				"home":  k8sutil.NewForbiddenAPIServer(t),
				"env":   k8sutil.NewForbiddenAPIServer(t),
				"extra": k8sutil.NewForbiddenAPIServer(t),
			}
			paths := map[string]string{
				"home":    k8sutil.IsolateKubeconfig(t),
				"env":     filepath.Join(t.TempDir(), "env"),
				"extra":   filepath.Join(t.TempDir(), "extra"),
				"missing": filepath.Join(t.TempDir(), "missing"),
			}
			k8sutil.WriteKubeconfig(t, paths["home"], "home-context", map[string]string{
				"home-context": servers["home"].URL,
				"shared":       servers["home"].URL,
			})
			k8sutil.WriteKubeconfig(t, paths["env"], "env-context", map[string]string{
				"env-context": servers["env"].URL,
				"shared":      servers["env"].URL,
			})
			k8sutil.WriteKubeconfig(t, paths["extra"], "extra-context", map[string]string{
				"extra-context": servers["extra"].URL,
			})
			if tt.kubeconfig != nil {
				var files []string
				for _, name := range tt.kubeconfig {
					files = append(files, paths[name])
				}
				t.Setenv("KUBECONFIG", strings.Join(files, string(os.PathListSeparator)))
			}

			kubeClient, apiextClient, err := newCertManagerClients(tt.contextName)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, kubeClient)
				require.Nil(t, apiextClient)
			} else {
				require.NoError(t, err)
				_, err = kubeClient.CoreV1().Namespaces().List(t.Context(), metav1.ListOptions{})
				require.True(t, apierrors.IsForbidden(err), "expected fixture rejection, got %v", err)
				_, err = apiextClient.ApiextensionsV1().CustomResourceDefinitions().List(t.Context(), metav1.ListOptions{})
				require.True(t, apierrors.IsForbidden(err), "expected fixture rejection, got %v", err)
			}

			dynamicClient, err := newCertManagerDynamicClient(tt.contextName)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, dynamicClient)
			} else {
				require.NoError(t, err)
				_, err = dynamicClient.Resource(certManagerResources[0]).List(t.Context(), metav1.ListOptions{})
				require.True(t, apierrors.IsForbidden(err), "expected fixture rejection, got %v", err)
			}
			for name, server := range servers {
				if name == tt.wantServer {
					require.Equal(t, []string{
						"GET /api/v1/namespaces",
						"GET /apis/apiextensions.k8s.io/v1/customresourcedefinitions",
						"GET /apis/cert-manager.io/v1/certificates",
					}, server.Requests())
				} else {
					require.Empty(t, server.Requests(), "must not contact the %s cluster", name)
				}
			}
		})
	}
}

func Test_resolveAuthzMode(t *testing.T) {
	t.Parallel()

	rbac := func(values map[string]any) map[string]any {
		return map[string]any{"global": map[string]any{"rbac": values}}
	}

	tests := []struct {
		name     string
		defaults map[string]any
		stored   map[string]any
		current  map[string]any
		want     authz.Mode
		wantErr  string
	}{
		{name: "defaults", want: authz.ModeOff},
		{name: "chart that enables authorization by default", defaults: rbac(map[string]any{"enabled": true, "dryRun": false}), want: authz.ModeEnforce},
		{name: "stored values override chart defaults", defaults: rbac(map[string]any{"enabled": true}), stored: rbac(map[string]any{"enabled": false}), want: authz.ModeOff},
		{name: "null --set clears chart default", defaults: rbac(map[string]any{"enabled": true}), current: rbac(map[string]any{"enabled": nil}), want: authz.ModeOff},
		{name: "dry run with chart that enforces by default", defaults: rbac(map[string]any{"enabled": true}), current: rbac(map[string]any{"dryRun": true}), wantErr: "cannot be combined"},
		{name: "unrelated values", current: map[string]any{"global": map[string]any{"zipkin": "x"}}, want: authz.ModeOff},
		{name: "dry run from --set", current: rbac(map[string]any{"dryRun": true}), want: authz.ModeDryRun},
		{name: "enforce from --set", current: rbac(map[string]any{"enabled": true}), want: authz.ModeEnforce},
		{name: "dry run from stored release values", stored: rbac(map[string]any{"dryRun": true}), want: authz.ModeDryRun},
		{name: "--set overrides stored", stored: rbac(map[string]any{"dryRun": true}), current: rbac(map[string]any{"dryRun": false}), want: authz.ModeOff},
		{name: "--set enforce with stored dry run disabled", stored: rbac(map[string]any{"dryRun": false}), current: rbac(map[string]any{"enabled": true}), want: authz.ModeEnforce},
		{name: "both enabled", current: rbac(map[string]any{"enabled": true, "dryRun": true}), wantErr: "cannot be combined"},
		{name: "both enabled across stored and --set", stored: rbac(map[string]any{"dryRun": true}), current: rbac(map[string]any{"enabled": true}), wantErr: "To enforce, also set global.rbac.dryRun=false"},
		{name: "string values from --set-string", current: rbac(map[string]any{"dryRun": "true"}), want: authz.ModeDryRun},
		{name: "numeric value is truthy like the chart", current: rbac(map[string]any{"enabled": int64(1)}), want: authz.ModeEnforce},
		{name: "zero is falsy like the chart", stored: rbac(map[string]any{"enabled": true}), current: rbac(map[string]any{"enabled": int64(0)}), want: authz.ModeOff},
		{name: "newline-terminated file value is truthy", current: rbac(map[string]any{"enabled": "true\n"}), want: authz.ModeEnforce},
		{name: "null leaf clears stored value", stored: rbac(map[string]any{"dryRun": true}), current: rbac(map[string]any{"dryRun": nil}), want: authz.ModeOff},
		{name: "null rbac clears stored values", stored: rbac(map[string]any{"dryRun": true}), current: map[string]any{"global": map[string]any{"rbac": nil}}, want: authz.ModeOff},
		{name: "null global clears stored values", stored: rbac(map[string]any{"enabled": true}), current: map[string]any{"global": nil}, want: authz.ModeOff},
		{name: "false rbac clears stored values", stored: rbac(map[string]any{"dryRun": true}), current: map[string]any{"global": map[string]any{"rbac": false}}, want: authz.ModeOff},
		{name: "empty rbac map keeps stored values", stored: rbac(map[string]any{"dryRun": true}), current: rbac(map[string]any{}), want: authz.ModeDryRun},
		{name: "empty global map keeps stored values", stored: rbac(map[string]any{"enabled": true}), current: map[string]any{"global": map[string]any{}}, want: authz.ModeEnforce},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			defaults, stored, current := copyValues(tt.defaults), copyValues(tt.stored), copyValues(tt.current)
			got, err := resolveAuthzMode(tt.defaults, tt.stored, tt.current)
			require.Equal(t, defaults, copyValues(tt.defaults), "chart defaults must not be mutated")
			require.Equal(t, stored, copyValues(tt.stored), "stored values must not be mutated")
			require.Equal(t, current, copyValues(tt.current), "current values must not be mutated")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func Test_resolveAuthzMode_FromCLIArgs(t *testing.T) {
	t.Parallel()

	storedDryRun := map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": true}}}
	trueFile := filepath.Join(t.TempDir(), "enabled")
	require.NoError(t, os.WriteFile(trueFile, []byte("true\n"), 0600))

	tests := []struct {
		name    string
		stored  map[string]any
		options RadiusChartOptions
		want    authz.Mode
	}{
		{name: "--set global.rbac=null clears stored dry run", stored: storedDryRun, options: RadiusChartOptions{ChartOptions: ChartOptions{SetArgs: []string{"global.rbac=null"}}}, want: authz.ModeOff},
		{name: "--set global=null clears stored dry run", stored: storedDryRun, options: RadiusChartOptions{ChartOptions: ChartOptions{SetArgs: []string{"global=null"}}}, want: authz.ModeOff},
		{name: "--set global.rbac=false clears stored dry run", stored: storedDryRun, options: RadiusChartOptions{ChartOptions: ChartOptions{SetArgs: []string{"global.rbac=false"}}}, want: authz.ModeOff},
		{name: "--set global.rbac=0 clears stored dry run", stored: storedDryRun, options: RadiusChartOptions{ChartOptions: ChartOptions{SetArgs: []string{"global.rbac=0"}}}, want: authz.ModeOff},
		{name: "--set global.rbac= clears stored dry run", stored: storedDryRun, options: RadiusChartOptions{ChartOptions: ChartOptions{SetArgs: []string{"global.rbac="}}}, want: authz.ModeOff},
		{name: "--set enabled=1 enforces", options: RadiusChartOptions{ChartOptions: ChartOptions{SetArgs: []string{"global.rbac.enabled=1"}}}, want: authz.ModeEnforce},
		{name: "--set-file with trailing newline enforces", options: RadiusChartOptions{ChartOptions: ChartOptions{SetFileArgs: []string{"global.rbac.enabled=" + trueFile}}}, want: authz.ModeEnforce},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			current, err := parseUserValuesFromCLI(&tt.options)
			require.NoError(t, err)
			got, err := resolveAuthzMode(nil, tt.stored, current)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func Test_detectCertManager(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		cluster       fakeCertManagerCluster
		wantInstalled bool
		wantVersion   string
		wantNamespace string
		wantErr       string
	}{
		{name: "not installed"},
		{
			name:          "version from label",
			cluster:       fakeCertManagerCluster{crd: true, controller: certManagerController("cert-manager", "v1.21.2", "quay.io/jetstack/cert-manager-controller:v1.20.0")},
			wantInstalled: true, wantVersion: "1.21.2", wantNamespace: "cert-manager",
		},
		{
			name:          "version from image tag",
			cluster:       fakeCertManagerCluster{crd: true, controller: certManagerController("security", "", "quay.io/jetstack/cert-manager-controller:v1.20.1")},
			wantInstalled: true, wantVersion: "1.20.1", wantNamespace: "security",
		},
		{
			name:          "version from image tag with digest",
			cluster:       fakeCertManagerCluster{crd: true, controller: certManagerController("cert-manager", "", "registry:5000/cert-manager-controller:v1.21.0@sha256:abc")},
			wantInstalled: true, wantVersion: "1.21.0", wantNamespace: "cert-manager",
		},
		{
			name:          "version from controller image after a sidecar",
			cluster:       fakeCertManagerCluster{crd: true, controller: withSidecar(certManagerController("cert-manager", "", "quay.io/jetstack/cert-manager-controller:v1.21.2"), "docker.io/istio/proxyv2:1.19.0")},
			wantInstalled: true, wantVersion: "1.21.2", wantNamespace: "cert-manager",
		},
		{
			name:          "old controller image after a newer sidecar",
			cluster:       fakeCertManagerCluster{crd: true, controller: withSidecar(certManagerController("cert-manager", "", "quay.io/jetstack/cert-manager-controller:v1.19.0"), "docker.io/istio/proxyv2:1.21.2")},
			wantInstalled: true, wantVersion: "1.19.0", wantNamespace: "cert-manager",
		},
		{
			name: "controller container not identified",
			cluster: fakeCertManagerCluster{crd: true, controller: func() *appsv1.Deployment {
				d := withSidecar(certManagerController("cert-manager", "", "registry.example.com/controller:v1.21.2"), "docker.io/istio/proxyv2:1.21.2")
				d.Spec.Template.Spec.Containers[1].Name = "manager"
				return d
			}()},
			wantErr: "could not determine the cert-manager version",
		},
		{
			name: "renamed mirrored controller identified by its command beside a sidecar",
			cluster: fakeCertManagerCluster{crd: true, controller: func() *appsv1.Deployment {
				d := certManagerController("cert-manager", "", "registry.example.com/platform/cm:v1.21.2")
				d.Spec.Template.Spec.Containers[0].Name = "manager"
				d.Spec.Template.Spec.Containers[0].Command = []string{"/usr/local/bin/cert-manager-controller"}
				d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "istio-proxy", Image: "docker.io/istio/proxyv2:1.19.0"})
				return d
			}()},
			wantInstalled: true, wantVersion: "1.21.2", wantNamespace: "cert-manager",
		},
		{
			name:    "CRD without controller",
			cluster: fakeCertManagerCluster{crd: true},
			wantErr: "no cert-manager controller",
		},
		{
			name:    "controller without CRD",
			cluster: fakeCertManagerCluster{controller: certManagerController("cert-manager", "v1.21.2", "")},
			wantErr: certManagerCRDName,
		},
		{
			name:    "unknown version",
			cluster: fakeCertManagerCluster{crd: true, controller: certManagerController("cert-manager", "", "cert-manager-controller")},
			wantErr: "could not determine the cert-manager version",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			kubeClient, apiextClient := tt.cluster.clients()
			got, err := detectCertManager(t.Context(), kubeClient, apiextClient)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantInstalled, got.Installed)
			require.Equal(t, tt.wantVersion, got.Version)
			require.Equal(t, tt.wantNamespace, got.Namespace)
		})
	}
}

func Test_ensureCertManager(t *testing.T) {
	t.Parallel()

	dryRun := []string{"global.rbac.dryRun=true"}
	storedDryRun := map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": true}}}
	radOwned := &releasev1.Release{Name: certManagerReleaseName, Labels: radManagedByLabels(), Info: &releasev1.Info{Status: releasecommon.StatusDeployed}, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: CertManagerChartDefaultVersion}}}
	radOwnedFailed := &releasev1.Release{Name: certManagerReleaseName, Labels: radManagedByLabels(), Info: &releasev1.Info{Status: releasecommon.StatusFailed}, Chart: radOwned.Chart}
	healthy := fakeCertManagerCluster{crd: true, controller: certManagerController(CertManagerNamespace, CertManagerChartDefaultVersion, "")}
	userOwned := &releasev1.Release{Name: certManagerReleaseName}

	expectGet := func(rel *releasev1.Release) func(*MockHelmClient) {
		return func(m *MockHelmClient) {
			if rel == nil {
				m.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound)
				return
			}
			m.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(rel, nil)
		}
	}
	expectPull := func(t *testing.T, m *MockHelmClient) {
		m.EXPECT().RunHelmPull(gomock.Any(), certManagerReleaseName).
			DoAndReturn(func(pullopts []helm.PullOpt, chartRef string) (string, error) {
				pull := helm.NewPull(pullopts...)
				require.Equal(t, certManagerHelmRepo, pull.RepoURL)
				require.Equal(t, CertManagerChartDefaultVersion, pull.Version)
				require.NoError(t, os.WriteFile(filepath.Join(pull.DestDir, "Chart.yaml"), []byte("name: cert-manager\nversion: "+CertManagerChartDefaultVersion), 0644))
				return "Pulled", nil
			})
		m.EXPECT().LoadChart(gomock.Any()).Return(&chart.Chart{}, nil)
	}
	wantValues := map[string]any{"crds": map[string]any{"enabled": true, "keep": false}}

	tests := []struct {
		name    string
		setArgs []string
		// defaults is the values.yaml of the Radius chart.
		defaults map[string]any
		stored   map[string]any
		upgrade  bool
		cluster  fakeCertManagerCluster
		// upgraded, when set, is the cluster after rad upgrades its cert-manager release.
		upgraded   *fakeCertManagerCluster
		expect     func(*testing.T, *MockHelmClient)
		wantDetect bool
		// wantDetects, when set, is how many times rad detects cert-manager, instead of the once of wantDetect.
		wantDetects  int
		wantErr      string
		wantErrParts []string
	}{
		{
			name:   "mode off makes no cert-manager calls",
			expect: func(*testing.T, *MockHelmClient) {},
		},
		{
			name:    "no cert-manager installs pinned version",
			setArgs: dryRun,
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(nil)(m)
				expectPull(t, m)
				m.EXPECT().RunHelmInstall(gomock.Any(), gomock.Any(), wantValues, certManagerReleaseName, CertManagerNamespace, true, DefaultInstallTimeout, radManagedByLabels()).
					Return(&releasev1.Release{}, nil)
			},
			wantDetect: true,
		},
		{
			// A chart that enables authorization by default needs cert-manager while the user values say nothing.
			name:     "chart that enables authorization by default installs pinned version",
			defaults: map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true}}},
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(nil)(m)
				expectPull(t, m)
				m.EXPECT().RunHelmInstall(gomock.Any(), gomock.Any(), wantValues, certManagerReleaseName, CertManagerNamespace, true, DefaultInstallTimeout, radManagedByLabels()).
					Return(&releasev1.Release{}, nil)
			},
			wantDetect: true,
		},
		{
			name:    "supported user-installed cert-manager is reused",
			setArgs: []string{"global.rbac.enabled=true"},
			cluster: fakeCertManagerCluster{crd: true, controller: certManagerController("security", "v1.20.0", "")},
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(nil)(m)
			},
			wantDetect: true,
		},
		{
			name:    "user-owned Helm release is not upgraded",
			setArgs: dryRun,
			upgrade: true,
			cluster: fakeCertManagerCluster{crd: true, controller: certManagerController(CertManagerNamespace, "v1.21.0", "")},
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(userOwned)(m)
			},
			wantDetect: true,
		},
		{
			name:    "older than minimum fails",
			setArgs: dryRun,
			cluster: fakeCertManagerCluster{crd: true, controller: certManagerController("cert-manager", "v1.19.6", "")},
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(nil)(m)
			},
			wantDetect:   true,
			wantErrParts: []string{"v1.19.6", "v" + CertManagerMinimumVersion},
		},
		{
			name:    "CRD without controller fails",
			setArgs: dryRun,
			cluster: fakeCertManagerCluster{crd: true},
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(nil)(m)
			},
			wantDetect: true,
			wantErr:    "no cert-manager controller",
		},
		{
			name:     "rad-owned release is upgraded",
			stored:   storedDryRun,
			upgrade:  true,
			upgraded: &healthy,
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(radOwned)(m)
				expectPull(t, m)
				m.EXPECT().RunHelmUpgrade(gomock.Any(), gomock.Any(), wantValues, certManagerReleaseName, CertManagerNamespace, true, true, DefaultInstallTimeout).
					Return(&releasev1.Release{}, nil)
			},
			wantDetect: true,
		},
		{
			// The upgrade reuses the release's values, which can stop cainjector from injecting Radius's CA.
			name:     "rad-owned release upgraded with a restricted cainjector fails",
			stored:   storedDryRun,
			upgrade:  true,
			upgraded: &fakeCertManagerCluster{crd: true, controller: healthy.controller, injectorArgs: []string{"--namespace=security"}},
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(radOwned)(m)
				expectPull(t, m)
				m.EXPECT().RunHelmUpgrade(gomock.Any(), gomock.Any(), wantValues, certManagerReleaseName, CertManagerNamespace, true, true, DefaultInstallTimeout).
					Return(&releasev1.Release{}, nil)
			},
			wantDetect: true,
			wantErr:    `is limited to namespace "security" by --namespace`,
		},
		{
			name:    "rad-owned release is reused on install",
			setArgs: dryRun,
			cluster: healthy,
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(radOwned)(m)
			},
			wantDetect: true,
		},
		{
			name:     "rad-owned release missing its controller is repaired on install",
			setArgs:  dryRun,
			cluster:  fakeCertManagerCluster{crd: true},
			upgraded: &healthy,
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(radOwned)(m)
				expectPull(t, m)
				m.EXPECT().RunHelmUpgrade(gomock.Any(), gomock.Any(), wantValues, certManagerReleaseName, CertManagerNamespace, true, true, DefaultInstallTimeout).
					Return(&releasev1.Release{}, nil)
			},
			wantDetects: 2,
		},
		{
			name:     "failed rad-owned release is repaired on install",
			setArgs:  dryRun,
			cluster:  healthy,
			upgraded: &healthy,
			expect: func(t *testing.T, m *MockHelmClient) {
				expectGet(radOwnedFailed)(m)
				expectPull(t, m)
				m.EXPECT().RunHelmUpgrade(gomock.Any(), gomock.Any(), wantValues, certManagerReleaseName, CertManagerNamespace, true, true, DefaultInstallTimeout).
					Return(&releasev1.Release{}, nil)
			},
			wantDetect: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			mockHelmClient := NewMockHelmClient(ctrl)
			tt.expect(t, mockHelmClient)

			// Record whether rad upgraded the cert-manager release, to serve the cluster after the upgrade.
			upgraded := false
			detectCalls := 0
			impl := &Impl{
				Helm: helmUpgradeObserver{HelmClient: mockHelmClient, upgraded: &upgraded},
				newCertManagerClients: func(kubeContext string) (kubernetes.Interface, apiextclient.Interface, error) {
					detectCalls++
					cluster := tt.cluster
					if upgraded && tt.upgraded != nil {
						cluster = *tt.upgraded
					}
					kubeClient, apiextClient := cluster.clients()
					return kubeClient, apiextClient, nil
				},
			}

			options := NewDefaultClusterOptions()
			options.Radius.SetArgs = tt.setArgs
			err := impl.ensureCertManager(t.Context(), options, "test-context", tt.defaults, tt.stored, cliUserValues(t, options), tt.upgrade)
			switch {
			case tt.wantErr != "":
				require.ErrorContains(t, err, tt.wantErr)
			case len(tt.wantErrParts) > 0:
				require.Error(t, err)
				for _, part := range tt.wantErrParts {
					require.ErrorContains(t, err, part)
				}
			default:
				require.NoError(t, err)
			}

			switch {
			case tt.wantDetects > 0:
				require.Equal(t, tt.wantDetects, detectCalls)
			case tt.wantDetect:
				require.Equal(t, 1, detectCalls)
			default:
				require.Zero(t, detectCalls)
			}
		})
	}
}

// helmUpgradeObserver records in upgraded that rad ran a Helm upgrade.
type helmUpgradeObserver struct {
	HelmClient
	upgraded *bool
}

func (o helmUpgradeObserver) RunHelmUpgrade(helmConf *helm.Configuration, helmChart *chart.Chart, vals map[string]any, releaseName, namespace string, wait bool, reuseValues bool, timeout time.Duration) (*releasev1.Release, error) {
	*o.upgraded = true
	return o.HelmClient.RunHelmUpgrade(helmConf, helmChart, vals, releaseName, namespace, wait, reuseValues, timeout)
}

func Test_ensureCertManager_RBACGating_NoWarning(t *testing.T) {
	t.Parallel()

	storedDryRun := map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": true}}}
	enabledFile := filepath.Join(t.TempDir(), "enabled")
	require.NoError(t, os.WriteFile(enabledFile, []byte("true\n"), 0o600))

	for _, tt := range []struct {
		name        string
		setArgs     []string
		setFileArgs []string
		stored      map[string]any
		upgrade     bool
		wantManage  bool
	}{
		{name: "off by default"},
		{name: "explicitly off", setArgs: []string{"global.rbac.enabled=false,global.rbac.dryRun=false"}},
		{name: "unrelated setting", setArgs: []string{"global.imageTag=edge"}},
		{name: "dry run", setArgs: []string{"global.rbac.dryRun=true"}, wantManage: true},
		{name: "enforce", setArgs: []string{"global.rbac.enabled=true"}, wantManage: true},
		{name: "file override", setFileArgs: []string{"global.rbac.enabled=" + enabledFile}, wantManage: true},
		{name: "stored on reinstall", stored: storedDryRun, wantManage: true},
		{name: "stored on upgrade", stored: storedDryRun, upgrade: true, wantManage: true},
		{name: "disable stored dry run", stored: storedDryRun, setArgs: []string{"global.rbac.dryRun=false"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := NewMockHelmClient(gomock.NewController(t))
			stop := errors.New("stop before managing cert-manager")
			var logs []string
			if tt.wantManage {
				client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).
					DoAndReturn(func(*helm.Configuration, string) (*releasev1.Release, error) {
						require.Empty(t, logs, "no RBAC warning before contacting cert-manager")
						return nil, stop
					})
			}
			impl := &Impl{
				Helm: client,
				logger: func(format string, args ...any) {
					logs = append(logs, fmt.Sprintf(format, args...))
				},
			}
			options := NewDefaultClusterOptions()
			options.Radius.SetArgs = tt.setArgs
			options.Radius.SetFileArgs = tt.setFileArgs
			err := impl.ensureCertManager(t.Context(), options, "test-context", nil, tt.stored, cliUserValues(t, options), tt.upgrade)
			if tt.wantManage {
				require.ErrorIs(t, err, stop)
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, logs)
		})
	}
}

func Test_Helm_InstallRadius_CertManagerTooOld_StopsBeforeRadius(t *testing.T) {
	t.Parallel()

	ctrl := gomock.NewController(t)
	mockHelmClient := NewMockHelmClient(ctrl)
	mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound)
	mockHelmClient.EXPECT().LoadChart("radius-chart").Return(certificateTestChart(t), nil)

	impl := &Impl{
		Helm: mockHelmClient, newRotationStore: emptyRotationTestStore,
		newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
			kubeClient, apiextClient := fakeCertManagerCluster{crd: true, controller: certManagerController("cert-manager", "v1.18.0", "")}.clients()
			return kubeClient, apiextClient, nil
		},
	}

	options := NewDefaultClusterOptions()
	options.Radius.ChartPath = "radius-chart"
	options.Contour.Disabled = true
	options.Radius.SetArgs = []string{"global.rbac.dryRun=true"}
	err := impl.InstallRadius(t.Context(), options, "test-context")
	require.ErrorContains(t, err, "v"+CertManagerMinimumVersion)
}

func Test_CertManagerPendingRelease_StopsBeforeChanges(t *testing.T) {
	k8sutil.WriteKubeconfig(t, k8sutil.IsolateKubeconfig(t), "prod west", map[string]string{
		"prod west": "https://prod.example.test",
	})

	for _, status := range []releasecommon.Status{
		releasecommon.StatusPendingInstall, releasecommon.StatusPendingUpgrade, releasecommon.StatusPendingRollback,
	} {
		for _, owned := range []bool{false, true} {
			for _, command := range []string{"install", "install --reinstall", "upgrade"} {
				for _, kubeContext := range []string{"prod west", ""} {
					t.Run(fmt.Sprintf("%s/owned=%t/%s/context=%s", status, owned, command, kubeContext), func(t *testing.T) {
						t.Parallel()
						options := NewDefaultClusterOptions()
						options.Radius.ChartPath = "radius-chart"
						options.Contour.Disabled = true
						options.CertManager.ReleaseName = "shared-cert-manager"
						options.CertManager.Namespace = "security"
						if command == "install" {
							options.Radius.SetArgs = []string{"global.rbac.enabled=true"}
						} else {
							options.RadiusReleaseValues = map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": true}}}
							options.Radius.Reinstall = command == "install --reinstall"
						}
						release := &releasev1.Release{
							Name: options.CertManager.ReleaseName, Namespace: options.CertManager.Namespace,
							Version: 3, Info: &releasev1.Info{Status: status},
							Chart: &chart.Chart{Metadata: &chart.Metadata{Version: CertManagerChartDefaultVersion}},
						}
						if owned {
							release.Labels = radManagedByLabels()
						}
						client := NewMockHelmClient(gomock.NewController(t))
						client.EXPECT().RunHelmGet(gomock.Any(), options.CertManager.ReleaseName).Return(release, nil)
						impl := &Impl{
							Helm: client,
							newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
								t.Error("pending release must stop before Kubernetes detection or readiness checks")
								return nil, nil, errors.New("unexpected Kubernetes detection")
							},
						}
						// Check dependency gating independently of the earlier lifecycle barrier.
						prepared, parseErr := parseUserValuesFromCLI(&options.Radius)
						require.NoError(t, parseErr)

						err := impl.ensureCertManager(t.Context(), options, kubeContext, nil, options.RadiusReleaseValues, prepared, command != "install")
						require.Error(t, err)
						for _, part := range []string{
							`"shared-cert-manager"`, `"security"`, "revision 3", string(status),
							"may still be running", "confirm that no Helm operation is active",
							"Do not uninstall cert-manager or delete its CRDs or Helm release Secrets",
							"other workloads", "certificates",
						} {
							require.ErrorContains(t, err, part)
						}
						helmPrefix := `helm --kube-context "prod west"`
						kubectlPrefix := `kubectl --context "prod west"`
						require.ErrorContains(t, err, `context "prod west"`)
						require.ErrorContains(t, err, "HELM_DRIVER=secret "+helmPrefix+" -n security status shared-cert-manager")
						require.ErrorContains(t, err, "run the helm commands with HELM_DRIVER=secret")
						require.ErrorContains(t, err, `retry the same rad command with --kubecontext "prod west"`)
						require.ErrorContains(t, err, helmPrefix+" -n security history shared-cert-manager")
						require.ErrorContains(t, err, kubectlPrefix+" -n security get deployments,jobs,pods")
						require.ErrorContains(t, err, kubectlPrefix+" get certificates,certificaterequests,issuers,clusterissuers,orders.acme.cert-manager.io,challenges.acme.cert-manager.io -A")
						if status == releasecommon.StatusPendingInstall {
							require.ErrorContains(t, err, "no successful revision to roll back to")
							require.NotContains(t, err.Error(), "rollback shared-cert-manager")
						} else {
							require.ErrorContains(t, err, helmPrefix+" -n security rollback shared-cert-manager REVISION --wait")
							require.ErrorContains(t, err, "replace REVISION with a known-good revision from the history")
						}
						if !owned {
							require.ErrorContains(t, err, "not owned by rad")
							require.ErrorContains(t, err, "installation's operator")
						}
						require.Equal(t, status, release.Info.Status)
						require.Equal(t, 3, release.Version)
					})
				}
			}
		}
	}
}

func Test_CertManagerPendingRelease_PinsImplicitContext(t *testing.T) {
	configPath := k8sutil.IsolateKubeconfig(t)
	servers := map[string]string{
		"prod west": "https://prod.example.test",
		"decoy":     "https://decoy.example.test",
	}
	k8sutil.WriteKubeconfig(t, configPath, "prod west", servers)
	client := NewMockHelmClient(gomock.NewController(t))
	client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).
		DoAndReturn(func(config *helm.Configuration, _ string) (*releasev1.Release, error) {
			checked, err := config.RESTClientGetter.ToRESTConfig()
			require.NoError(t, err)
			require.Equal(t, servers["prod west"], checked.Host)
			k8sutil.WriteKubeconfig(t, configPath, "decoy", servers)
			return &releasev1.Release{Version: 2, Info: &releasev1.Info{Status: releasecommon.StatusPendingUpgrade}}, nil
		})
	// rad reads release history with the secret driver, so the suggested commands must not follow the operator's driver.
	t.Setenv("HELM_DRIVER", "configmap")
	// The helm CLI applies HELM_KUBEAPISERVER over the context's API server; rad's own Helm reads must not.
	t.Setenv("HELM_KUBEAPISERVER", servers["decoy"])
	options := NewDefaultClusterOptions()
	options.Radius.SetArgs = []string{"global.rbac.enabled=true"}
	err := (&Impl{Helm: client}).ensureCertManager(t.Context(), options, "", nil, nil, cliUserValues(t, options), true)
	require.ErrorContains(t, err, `HELM_KUBEAPISERVER= HELM_DRIVER=secret helm --kube-context "prod west" -n cert-manager rollback cert-manager REVISION --wait`)
	require.ErrorContains(t, err, `retry the same rad command with --kubecontext "prod west" (for rad init, rerun rad init --full and select context "prod west")`)
	require.ErrorContains(t, err, `In PowerShell, first run $env:HELM_DRIVER="secret" and Remove-Item Env:HELM_KUBEAPISERVER -ErrorAction SilentlyContinue; in cmd.exe, first run set HELM_DRIVER=secret and set HELM_KUBEAPISERVER=.`)
	require.ErrorContains(t, err, `kubectl --context "prod west"`)
	require.NotContains(t, err.Error(), "decoy")
	require.Equal(t, servers["decoy"], helmRESTConfig(t, "").Host, "ambient context really changed")
	require.Equal(t, servers["prod west"], helmRESTConfig(t, "prod west").Host, "suggested context still selects the inspected cluster")
}

// The helm CLI applies HELM_KUBEAPISERVER over the API server of the --kube-context it is given. The suggested commands
// clear it, so they reach the cluster that rad inspected.
func Test_CertManagerPendingRelease_HelmCommandIgnoresKubeAPIServer(t *testing.T) {
	servers := map[string]string{"prod west": "https://prod.example.test", "decoy": "https://decoy.example.test"}
	k8sutil.WriteKubeconfig(t, k8sutil.IsolateKubeconfig(t), "decoy", servers)
	t.Setenv("HELM_KUBEAPISERVER", servers["decoy"])
	helmHost := func() string {
		settings := helmcli.New()
		settings.KubeContext = "prod west" // the --kube-context flag of the suggested command
		config, err := settings.RESTClientGetter().ToRESTConfig()
		require.NoError(t, err)
		return config.Host
	}
	require.Equal(t, servers["decoy"], helmHost(), "HELM_KUBEAPISERVER overrides --kube-context")

	command := secretDriverHelmCommand("prod west", CertManagerNamespace, "status "+certManagerReleaseName)
	prefix, _, found := strings.Cut(command, " helm ")
	require.True(t, found)
	for assignment := range strings.FieldsSeq(prefix) {
		name, value, ok := strings.Cut(assignment, "=")
		require.True(t, ok, assignment)
		t.Setenv(name, value)
	}
	require.Equal(t, helmDriverSecret, os.Getenv("HELM_DRIVER"))
	require.Equal(t, servers["prod west"], helmHost())
}

// The suggested commands use POSIX quoting, which other shells read differently, and rad init selects the context with
// a prompt rather than --kubecontext.
func Test_CertManagerPendingRelease_ShellAndRetryGuidance(t *testing.T) {
	t.Parallel()
	rel := &releasev1.Release{Version: 2, Info: &releasev1.Info{Status: releasecommon.StatusPendingUpgrade}}
	options := NewDefaultClusterOptions().CertManager.ChartOptions
	for _, kubeContext := range []string{"prod$west", "prod%west%", ""} {
		t.Run(kubeContext, func(t *testing.T) {
			t.Parallel()
			err := pendingCertManagerReleaseError(rel, options, kubeContext)
			require.ErrorContains(t, err, "The suggested commands use POSIX shell syntax and quoting.")
			require.ErrorContains(t, err, "quote the context name for that shell")
			if kubeContext == "" {
				require.NotContains(t, err.Error(), "rad init")
				return
			}
			require.ErrorContains(t, err, "helm --kube-context "+QuoteFlagValue(kubeContext))
			require.ErrorContains(t, err, fmt.Sprintf("for rad init, rerun rad init --full and select context %q", kubeContext))
		})
	}
}

func Test_CertManagerPendingRelease_ContextResolution(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid=%t", invalid), func(t *testing.T) {
			configPath := k8sutil.IsolateKubeconfig(t)
			client := NewMockHelmClient(gomock.NewController(t))
			if invalid {
				require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0700))
				require.NoError(t, os.WriteFile(configPath, []byte("invalid: ["), 0600))
			} else {
				client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).
					Return(&releasev1.Release{Info: &releasev1.Info{Status: releasecommon.StatusPendingUpgrade}}, nil)
			}
			options := NewDefaultClusterOptions()
			options.Radius.SetArgs = []string{"global.rbac.enabled=true"}
			err := (&Impl{Helm: client}).ensureCertManager(t.Context(), options, "", nil, nil, cliUserValues(t, options), true)
			if invalid {
				require.ErrorContains(t, err, "failed to resolve kubeconfig context")
			} else {
				require.ErrorContains(t, err, "No named kubeconfig context was selected")
				require.ErrorContains(t, err, "retry the same rad command.")
				require.NotContains(t, err.Error(), "--kubecontext")
				require.ErrorContains(t, err, "explicitly select and verify the cluster that rad inspected")
			}
		})
	}
}

func Test_CertManagerPreflight_PinsContextThroughSuccessfulCommand(t *testing.T) {
	for _, command := range []string{"install", "reinstall", "upgrade"} {
		t.Run(command, func(t *testing.T) {
			configPath := k8sutil.IsolateKubeconfig(t)
			servers := map[string]string{"original": "https://original.example.test", "decoy": "https://decoy.example.test"}
			k8sutil.WriteKubeconfig(t, configPath, "original", servers)
			checkConfig := func(config *helm.Configuration) {
				actual, err := config.RESTClientGetter.ToRESTConfig()
				require.NoError(t, err)
				require.Equal(t, servers["original"], actual.Host)
			}
			checkContext := func(name string) {
				require.Equal(t, "original", name)
			}
			options := NewDefaultClusterOptions()
			options.Contour.Disabled = true
			options.Radius.ChartPath = "chart"
			options.Radius.Reinstall = command == "reinstall"
			client := NewMockHelmClient(gomock.NewController(t))
			ca := newTestCA(t, ucpAPIServerCASecretName)
			rendered := fmt.Sprintf("apiVersion: apiregistration.k8s.io/v1\nkind: APIService\nmetadata:\n  name: %s\n  annotations:\n    %s: %s/%s\nspec:\n  caBundle: %s\n", ucpAPIServiceName, injectCAFromSecretAnnotation, RadiusSystemNamespace, ucpAPIServerCASecretName, base64.StdEncoding.EncodeToString(ca.pem))
			selected := manifestTestChart(t, rendered)
			client.EXPECT().LoadChart("chart").Return(selected, nil)
			if command != "install" {
				options.RadiusInstalled = true
				options.RadiusReleaseValues = map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": true}}}
				options.RadiusReleaseChart = selected
				options.Radius.SetArgs = []string{"global.rbac.dryRun=true"}
				expectRadiusBaseline(t, client, options)
				client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).DoAndReturn(func(config *helm.Configuration, _ string) (*releasev1.Release, error) {
					checkConfig(config)
					k8sutil.WriteKubeconfig(t, configPath, "decoy", servers)
					return nil, driver.ErrReleaseNotFound
				})
			}
			applied := &releasev1.Release{Version: 1, Manifest: "apiVersion: v1\nkind: Secret\nmetadata:\n  name: ucp-cert\n"}
			if command != "install" {
				client.EXPECT().MigrateControllerStrategy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "radius", RadiusSystemNamespace, true).
					DoAndReturn(func(_ context.Context, config *helm.Configuration, _ *chart.Chart, _ map[string]any, _, _ string, _ bool) error {
						checkConfig(config)
						return nil
					})
			}
			if command != "install" {
				if command == "reinstall" {
					client.EXPECT().RunHelmGet(gomock.Any(), "radius").Return(&releasev1.Release{Name: "radius", Version: 1, Chart: selected, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}, nil).Times(2)
				}
				client.EXPECT().RunHelmUpgrade(gomock.Any(), gomock.Any(), gomock.Any(), "radius", RadiusSystemNamespace, true, true, gomock.Any()).
					DoAndReturn(func(config *helm.Configuration, _ *chart.Chart, _ map[string]any, _, _ string, _, _ bool, _ time.Duration) (*releasev1.Release, error) {
						checkConfig(config)
						return applied, nil
					})
			} else {
				client.EXPECT().RunHelmGet(gomock.Any(), "radius").
					DoAndReturn(func(config *helm.Configuration, _ string) (*releasev1.Release, error) {
						checkConfig(config)
						return nil, driver.ErrReleaseNotFound
					})
				client.EXPECT().RunHelmInstall(gomock.Any(), gomock.Any(), gomock.Any(), "radius", RadiusSystemNamespace, true, gomock.Any(), gomock.Nil()).
					DoAndReturn(func(config *helm.Configuration, _ *chart.Chart, _ map[string]any, _, _ string, _ bool, _ time.Duration, _ map[string]string) (*releasev1.Release, error) {
						checkConfig(config)
						return applied, nil
					})
			}
			impl := &Impl{
				Helm:           client,
				contourCluster: &fakeContourCluster{},
				newRotationStore: func(name, namespace string) (*rotationStore, error) {
					checkContext(name)
					if command == "install" {
						k8sutil.WriteKubeconfig(t, configPath, "decoy", servers)
					}
					return emptyRotationTestStore(name, namespace)
				},
				newCertManagerClients: func(name string) (kubernetes.Interface, apiextclient.Interface, error) {
					checkContext(name)
					kube, api := (fakeCertManagerCluster{crd: true, controller: certManagerController("cert-manager", CertManagerMinimumVersion, "")}).clients()
					return kube, api, nil
				},
				newCertManagerDynamicClient: func(name string) (dynamic.Interface, error) {
					checkContext(name)
					return ucpAPIServiceDynamicClient(), nil
				},
				newUCPAPIServerTrustClient: func(name string) (kubernetes.Interface, error) {
					checkContext(name)
					return k8sfake.NewClientset(apiServerCASecret(ca)), nil
				},
			}
			var err error
			if command == "upgrade" {
				err = impl.UpgradeRadius(t.Context(), options, "")
			} else {
				err = impl.InstallRadius(t.Context(), options, "")
			}
			require.NoError(t, err)
			require.Equal(t, servers["decoy"], helmRESTConfig(t, "").Host)
		})
	}
}

func Test_ensureCertManager_ReleaseLookupErrorDoesNotRepair(t *testing.T) {
	t.Parallel()
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%t", upgrade), func(t *testing.T) {
			t.Parallel()
			failure := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", errors.New("denied"))
			client := NewMockHelmClient(gomock.NewController(t))
			client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, failure)
			impl := &Impl{Helm: client}
			options := NewDefaultClusterOptions()
			options.Radius.SetArgs = []string{"global.rbac.dryRun=true"}
			err := impl.ensureCertManager(t.Context(), options, "test-context", nil, nil, cliUserValues(t, options), upgrade)
			require.ErrorIs(t, err, failure)
			require.ErrorContains(t, err, "failed to run helm get")
			require.NotContains(t, err.Error(), "rollback")
		})
	}
}

func Test_ensureCertManager_NewerOwnedRelease(t *testing.T) {
	t.Parallel()
	for _, upgrade := range []bool{false, true} {
		for _, healthy := range []bool{false, true} {
			t.Run(fmt.Sprintf("upgrade=%t/healthy=%t", upgrade, healthy), func(t *testing.T) {
				t.Parallel()
				client := NewMockHelmClient(gomock.NewController(t))
				status := releasecommon.StatusFailed
				if healthy {
					status = releasecommon.StatusDeployed
				}
				client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(&releasev1.Release{
					Name: certManagerReleaseName, Labels: radManagedByLabels(),
					Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "v1.22.1"}},
					Info:  &releasev1.Info{Status: status},
				}, nil)
				impl := &Impl{Helm: client, newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
					k, a := (fakeCertManagerCluster{crd: true, controller: certManagerController(CertManagerNamespace, "v1.22.1", "")}).clients()
					return k, a, nil
				}}
				options := NewDefaultClusterOptions()
				options.Radius.SetArgs = []string{"global.rbac.dryRun=true"}
				err := impl.ensureCertManager(t.Context(), options, "test-context", nil, nil, cliUserValues(t, options), upgrade)
				if healthy {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "rad will not downgrade")
				}
			})
		}
	}
}

// Turning authorization on again after Off reuses the cert-manager that Off kept: the strict mock fails on any chart
// pull or Helm upgrade.
func Test_ensureCertManager_ReenableFromOffReusesRetainedRelease(t *testing.T) {
	t.Parallel()
	client := NewMockHelmClient(gomock.NewController(t))
	client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(&releasev1.Release{
		Name: certManagerReleaseName, Labels: radManagedByLabels(),
		Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "v1.20.0"}},
		Info:  &releasev1.Info{Status: releasecommon.StatusDeployed},
	}, nil)
	impl := &Impl{Helm: client, newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
		k, a := (fakeCertManagerCluster{crd: true, controller: certManagerController(CertManagerNamespace, "v1.20.0", "")}).clients()
		return k, a, nil
	}}
	options := NewDefaultClusterOptions()
	options.Radius.SetArgs = []string{"global.rbac.dryRun=true"}
	ctx := context.WithValue(t.Context(), reenableFromOffOperationKey{}, &reenableFromOffOperation{})
	require.NoError(t, impl.ensureCertManager(ctx, options, "test-context", nil, nil, cliUserValues(t, options), true))
}

func Test_ensureCertManager_DetectionFailureDoesNotRepair(t *testing.T) {
	t.Parallel()
	for _, failure := range []error{
		apierrors.NewForbidden(schema.GroupResource{Resource: "deployments"}, "", errors.New("denied")),
		apierrors.NewServiceUnavailable("temporarily unavailable"),
	} {
		t.Run(failure.Error(), func(t *testing.T) {
			t.Parallel()
			client := NewMockHelmClient(gomock.NewController(t))
			client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(&releasev1.Release{
				Name: certManagerReleaseName, Labels: radManagedByLabels(),
				Chart: &chart.Chart{Metadata: &chart.Metadata{Version: CertManagerChartDefaultVersion}},
				Info:  &releasev1.Info{Status: releasecommon.StatusDeployed},
			}, nil)
			impl := &Impl{Helm: client, newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
				k, a := (fakeCertManagerCluster{crd: true, controller: certManagerController(CertManagerNamespace, CertManagerChartDefaultVersion, "")}).clients()
				k.(*k8sfake.Clientset).PrependReactor("list", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, failure
				})
				return k, a, nil
			}}
			options := NewDefaultClusterOptions()
			options.Radius.SetArgs = []string{"global.rbac.dryRun=true"}
			err := impl.ensureCertManager(t.Context(), options, "test-context", nil, nil, cliUserValues(t, options), false)
			require.ErrorIs(t, err, failure)
		})
	}
}

func Test_checkCertManagerReady(t *testing.T) {
	t.Parallel()
	for _, component := range []string{"controller", "webhook", "cainjector"} {
		for _, failure := range []string{"missing", "scaled down", "unavailable", "stale rollout", "old replicas", "forbidden"} {
			t.Run(component+"/"+failure, func(t *testing.T) {
				t.Parallel()
				k, _ := (fakeCertManagerCluster{controller: certManagerController("security", "v1.21.2", "")}).clients()
				name := "cert-manager"
				if component != "controller" {
					name += "-" + component
				}
				deployments := k.AppsV1().Deployments("security")
				deployment, err := deployments.Get(t.Context(), name, metav1.GetOptions{})
				require.NoError(t, err)
				switch failure {
				case "missing":
					require.NoError(t, deployments.Delete(t.Context(), name, metav1.DeleteOptions{}))
				case "scaled down":
					deployment.Spec.Replicas = new(int32(0))
				case "unavailable":
					deployment.Status.AvailableReplicas = 0
				case "stale rollout":
					deployment.Generation = 2
					deployment.Status.ObservedGeneration = 1
				case "old replicas":
					deployment.Status.UpdatedReplicas = 0
				case "forbidden":
					k.(*k8sfake.Clientset).PrependReactor("list", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "deployments"}, "", errors.New("denied"))
					})
				}
				if failure != "missing" {
					_, err = deployments.Update(t.Context(), deployment, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
				require.Error(t, checkCertManagerReady(t.Context(), k, "security", RadiusSystemNamespace, t.Logf))
			})
		}
	}
}

func Test_checkCertManagerReady_CAInjector(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		sidecar []string
		// mirrored renames the cainjector container and mirrors its image, so only its command identifies it.
		mirrored bool
		// command adds flags after the cainjector executable in the command of the mirrored container.
		command []string
		// unidentified renames the cainjector container and mirrors its image without a command that identifies it.
		unidentified bool
		// env is the environment of the cainjector container, which Kubernetes expands in $(NAME) references of its
		// args.
		env         []corev1.EnvVar
		wantErr     string
		wantWarning bool
		// wantNamespaceWarning is set when rad cannot resolve the namespace flag and warns instead of checking it.
		wantNamespaceWarning bool
		// wantFlagWarning is the warning for another flag whose value rad cannot resolve.
		wantFlagWarning string
	}{
		{name: "chart defaults", args: []string{"--v=2", "--leader-election-namespace=kube-system"}},
		{name: "injection explicitly enabled", args: []string{"--enable-apiservices-injectable=true", "--enable-certificates-data-source"}},
		{name: "limited to the Radius namespace", args: []string{"--namespace", RadiusSystemNamespace}},
		{name: "APIService injection disabled", args: []string{"--enable-apiservices-injectable=false"}, wantErr: "sets --enable-apiservices-injectable=false"},
		// Radius injects from a Secret, not a Certificate.
		{name: "Certificate data source disabled", args: []string{"--enable-certificates-data-source=false"}},
		{name: "ignores other namespaces", args: []string{"--ignore-namespaces=kube-system,security"}},
		{name: "ignores the Radius namespace", args: []string{"--ignore-namespaces", "kube-system," + RadiusSystemNamespace}, wantErr: `ignores namespace "radius-system" by --ignore-namespaces`},
		{name: "limited to another namespace", args: []string{"--namespace=security"}, wantErr: `is limited to namespace "security" by --namespace`},
		{name: "limited to another namespace with a separate value", args: []string{"--namespace", "security"}, wantErr: `is limited to namespace "security" by --namespace`},
		// Only the cainjector container's flags configure injection; a sidecar's flags of the same name do not.
		{name: "sidecar limited to another namespace", sidecar: []string{"--namespace=security", "--enable-apiservices-injectable=false"}},
		{name: "restricted injector beside a sidecar", args: []string{"--namespace=security"}, sidecar: []string{"--v=2"}, wantErr: `is limited to namespace "security" by --namespace`},
		{name: "renamed mirrored injector beside a restricted sidecar", mirrored: true, sidecar: []string{"--namespace=security"}},
		// With nothing to identify cainjector among several containers, rad reads no container's flags and warns.
		{name: "unidentified injector beside a restricted sidecar", unidentified: true, sidecar: []string{"--namespace=security"}, wantWarning: true},
		{name: "unidentified restricted injector beside a sidecar", unidentified: true, args: []string{"--namespace=security"}, sidecar: []string{"--v=2"}, wantWarning: true},
		// A Deployment with one container runs cainjector in it.
		{name: "unidentified lone restricted injector", unidentified: true, args: []string{"--namespace=security"}, wantErr: `is limited to namespace "security" by --namespace`},
		{name: "renamed mirrored injector with APIService injection disabled in its command", mirrored: true, command: []string{"--enable-apiservices-injectable=false"},
			sidecar: []string{"--v=2"}, wantErr: "sets --enable-apiservices-injectable=false"},
		{name: "renamed mirrored injector restricted by its command and args", mirrored: true, command: []string{"--namespace"}, args: []string{"security"},
			wantErr: `is limited to namespace "security" by --namespace`},
		{name: "renamed mirrored restricted injector beside a sidecar", mirrored: true, args: []string{"--namespace=security"}, sidecar: []string{"--v=2"}, wantErr: `is limited to namespace "security" by --namespace`},
		// Kubernetes expands $(NAME) references to the container's environment in its args.
		{name: "namespace from the environment is the Radius namespace", args: []string{"--namespace=$(WATCH_NAMESPACE)"},
			env: []corev1.EnvVar{{Name: "WATCH_NAMESPACE", Value: RadiusSystemNamespace}}},
		{name: "namespace from the environment is another namespace", args: []string{"--namespace", "$(WATCH_NAMESPACE)"},
			env: []corev1.EnvVar{{Name: "WATCH_NAMESPACE", Value: "security"}}, wantErr: `is limited to namespace "security" by --namespace`},
		{name: "namespace from the pod namespace", args: []string{"--namespace=$(POD_NAMESPACE)"},
			env:     []corev1.EnvVar{{Name: "POD_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}}},
			wantErr: `is limited to namespace "security" by --namespace`},
		{name: "namespace from an environment variable that refers to another", args: []string{"--namespace=$(WATCH_NAMESPACE)"},
			env: []corev1.EnvVar{{Name: "BASE", Value: "secur"}, {Name: "WATCH_NAMESPACE", Value: "$(BASE)ity"}}, wantErr: `is limited to namespace "security" by --namespace`},
		{name: "escaped reference is literal", args: []string{"--namespace=$$(WATCH_NAMESPACE)"},
			env: []corev1.EnvVar{{Name: "WATCH_NAMESPACE", Value: RadiusSystemNamespace}}, wantErr: `is limited to namespace "$(WATCH_NAMESPACE)" by --namespace`},
		{name: "ignored namespaces from the environment", args: []string{"--ignore-namespaces=$(IGNORED)"},
			env: []corev1.EnvVar{{Name: "IGNORED", Value: "kube-system," + RadiusSystemNamespace}}, wantErr: `ignores namespace "radius-system" by --ignore-namespaces`},
		{name: "APIService injection disabled by a flag from the environment", args: []string{"$(INJECTABLE)"},
			env: []corev1.EnvVar{{Name: "INJECTABLE", Value: "--enable-apiservices-injectable=false"}}, wantErr: "sets --enable-apiservices-injectable=false"},
		// A value that only the kubelet can resolve leaves the namespace unknown, so rad warns rather than refusing.
		{name: "namespace from a Secret", args: []string{"--namespace=$(WATCH_NAMESPACE)"},
			env:                  []corev1.EnvVar{{Name: "WATCH_NAMESPACE", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "namespace"}}}},
			wantNamespaceWarning: true},
		{name: "namespace from an undefined variable", args: []string{"--namespace=$(WATCH_NAMESPACE)"}, wantNamespaceWarning: true},
		{name: "ignored namespaces from a ConfigMap", args: []string{"--ignore-namespaces=$(IGNORED)"},
			env: []corev1.EnvVar{{Name: "IGNORED", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{Key: "ignored"}}}},
			wantFlagWarning: `Warning: rad could not resolve the --ignore-namespaces value "$(IGNORED)" of cert-manager cainjector container "cert-manager-cainjector", ` +
				`so it did not check that cainjector watches namespace "radius-system"`},
		{name: "APIService injection from a Secret", args: []string{"--enable-apiservices-injectable=$(APISERVICES)"},
			env: []corev1.EnvVar{{Name: "APISERVICES", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "enabled"}}}},
			wantFlagWarning: `Warning: rad could not resolve the --enable-apiservices-injectable value "$(APISERVICES)" of cert-manager cainjector container "cert-manager-cainjector", ` +
				`so it did not check that cainjector injects CA certificates into APIServices`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			k, _ := (fakeCertManagerCluster{controller: certManagerController("security", "v1.21.2", "")}).clients()
			deployments := k.AppsV1().Deployments("security")
			deployment, err := deployments.Get(t.Context(), "cert-manager-cainjector", metav1.GetOptions{})
			require.NoError(t, err)
			deployment.Spec.Template.Spec.Containers[0].Args = tt.args
			deployment.Spec.Template.Spec.Containers[0].Env = tt.env
			if tt.mirrored {
				injector := &deployment.Spec.Template.Spec.Containers[0]
				injector.Name = "injector"
				injector.Image = "registry.example.com/platform/injector:v1"
				injector.Command = append([]string{"/usr/local/bin/cainjector"}, tt.command...)
			}
			if tt.unidentified {
				injector := &deployment.Spec.Template.Spec.Containers[0]
				injector.Name = "injector"
				injector.Image = "registry.example.com/platform/injector:v1"
				injector.Command = []string{"/usr/local/bin/injector"}
			}
			if tt.sidecar != nil {
				// A sidecar listed first, like the injected proxies of some service meshes.
				deployment.Spec.Template.Spec.Containers = append([]corev1.Container{{Name: "proxy", Image: "example.com/mesh/proxy:v1", Args: tt.sidecar}}, deployment.Spec.Template.Spec.Containers...)
			}
			_, err = deployments.Update(t.Context(), deployment, metav1.UpdateOptions{})
			require.NoError(t, err)

			var warnings []string
			err = checkCertManagerReady(t.Context(), k, "security", RadiusSystemNamespace, func(format string, v ...any) {
				warnings = append(warnings, fmt.Sprintf(format, v...))
			})
			if tt.wantWarning {
				require.Equal(t, []string{`Warning: rad could not tell which container of cert-manager cainjector Deployment security/cert-manager-cainjector ("proxy", "injector") runs cainjector, ` +
					`so it did not check that cainjector can inject the CA certificate in Secret radius-system/radius-apiserver-ca into the Radius APIService`}, warnings)
			} else if tt.wantFlagWarning != "" {
				require.Equal(t, []string{tt.wantFlagWarning}, warnings)
			} else if tt.wantNamespaceWarning {
				require.Equal(t, []string{`Warning: rad could not resolve the --namespace value "$(WATCH_NAMESPACE)" of cert-manager cainjector container "cert-manager-cainjector", ` +
					`so it did not check that cainjector watches namespace "radius-system"`}, warnings)
			} else {
				require.Empty(t, warnings)
			}
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "cert-manager cainjector Deployment security/cert-manager-cainjector "+tt.wantErr)
			require.ErrorContains(t, err, "inject the CA certificate in Secret radius-system/radius-apiserver-ca into the Radius APIService")
		})
	}
}

func Test_ensureCertManager_UnreadyWebhookIsNotReused(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"external", CertManagerChartDefaultVersion, "v1.22.1"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			client := NewMockHelmClient(gomock.NewController(t))
			var rel *releasev1.Release
			if version != "external" {
				rel = &releasev1.Release{
					Name: certManagerReleaseName, Labels: radManagedByLabels(),
					Chart: &chart.Chart{Metadata: &chart.Metadata{Version: version}},
					Info:  &releasev1.Info{Status: releasecommon.StatusDeployed},
				}
			}
			client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(rel, nil)
			k, a := (fakeCertManagerCluster{crd: true, controller: certManagerController(CertManagerNamespace, "v1.22.1", "")}).clients()
			webhooks := k.AppsV1().Deployments(CertManagerNamespace)
			webhook, err := webhooks.Get(t.Context(), "cert-manager-webhook", metav1.GetOptions{})
			require.NoError(t, err)
			webhook.Status.AvailableReplicas = 0
			_, err = webhooks.Update(t.Context(), webhook, metav1.UpdateOptions{})
			require.NoError(t, err)
			impl := &Impl{Helm: client, newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
				return k, a, nil
			}}
			options := NewDefaultClusterOptions()
			options.Radius.SetArgs = []string{"global.rbac.dryRun=true"}
			err = impl.ensureCertManager(t.Context(), options, "test-context", nil, nil, cliUserValues(t, options), version == "v1.22.1")
			require.ErrorContains(t, err, "cert-manager webhook Deployment")
			require.ErrorContains(t, err, "is not ready")
		})
	}
}

func certManagerResource(kind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("cert-manager.io/v1")
	if kind == "Order" || kind == "Challenge" {
		u.SetAPIVersion("acme.cert-manager.io/v1")
	}
	u.SetKind(kind)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

func radiusReleaseOwned(u *unstructured.Unstructured) *unstructured.Unstructured {
	u.SetAnnotations(map[string]string{helmReleaseNameAnnotation: radiusReleaseName, helmReleaseNamespaceAnnotation: u.GetNamespace()})
	u.SetLabels(map[string]string{helmManagedByLabel: helmManagedByValue})
	return u
}

func withUID(u *unstructured.Unstructured, uid types.UID) *unstructured.Unstructured {
	u.SetUID(uid)
	return u
}

func controlledBy(u *unstructured.Unstructured, apiVersion, kind string, uid types.UID) *unstructured.Unstructured {
	controller := true
	u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: apiVersion, Kind: kind, Name: "owner", UID: uid, Controller: &controller}})
	return u
}

func fakeCertManagerDynamicClient(listErr error, objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	listKinds := map[schema.GroupVersionResource]string{}
	for _, r := range certManagerResources {
		listKinds[r] = r.Resource + "List"
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, objects...)
	if listErr != nil {
		client.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, listErr
		})
	}
	return client
}

func Test_UninstallCertManager(t *testing.T) {
	t.Parallel()

	radOwned := &releasev1.Release{Name: certManagerReleaseName, Labels: radManagedByLabels(), Version: 1}

	tests := []struct {
		name          string
		release       *releasev1.Release
		getErr        error
		objects       []runtime.Object
		listErr       error
		wantUninstall bool
		wantLog       string
		wantErr       bool
	}{
		{name: "not installed", getErr: driver.ErrReleaseNotFound},
		{name: "user-owned is kept", release: &releasev1.Release{Name: certManagerReleaseName}},
		{name: "get error keeps cert-manager without blocking purge", getErr: errors.New("boom"), wantLog: "Keeping cert-manager: could not check whether rad installed it:"},
		{name: "missing resource types permit removal", release: radOwned, listErr: apierrors.NewNotFound(schema.GroupResource{Group: "cert-manager.io", Resource: "certificates"}, ""), wantUninstall: true},
		{name: "unmapped resource types permit removal", release: radOwned, listErr: &meta.NoResourceMatchError{PartialResource: certManagerResources[0]}, wantUninstall: true},
		{
			name:          "rad-owned without foreign resources is removed",
			release:       radOwned,
			objects:       []runtime.Object{radiusReleaseOwned(certManagerResource("Certificate", RadiusSystemNamespace, "radius-cert"))},
			wantUninstall: true,
		},
		{
			name:    "rad-owned with an operator Certificate in the Radius namespace is kept",
			release: radOwned,
			objects: []runtime.Object{
				radiusReleaseOwned(certManagerResource("Certificate", RadiusSystemNamespace, "radius-cert")),
				certManagerResource("Certificate", RadiusSystemNamespace, "operator-ca"),
			},
			wantLog: "Keeping cert-manager: other workloads use it (1 resources, e.g. " + RadiusSystemNamespace + "/Certificate/operator-ca)",
		},
		{
			name:    "rad-owned with an unowned CertificateRequest in the Radius namespace is kept",
			release: radOwned,
			objects: []runtime.Object{certManagerResource("CertificateRequest", RadiusSystemNamespace, "operator-request")},
			wantLog: "Keeping cert-manager: other workloads use it (1 resources, e.g. " + RadiusSystemNamespace + "/CertificateRequest/operator-request)",
		},
		{
			name:    "rad-owned with the ACME descendants of a Radius Certificate is removed",
			release: radOwned,
			objects: []runtime.Object{
				withUID(radiusReleaseOwned(certManagerResource("Certificate", RadiusSystemNamespace, "radius-cert")), "cert-uid"),
				withUID(controlledBy(certManagerResource("CertificateRequest", RadiusSystemNamespace, "radius-cert-1"), "cert-manager.io/v1", "Certificate", "cert-uid"), "request-uid"),
				withUID(controlledBy(certManagerResource("Order", RadiusSystemNamespace, "radius-cert-1-order"), "cert-manager.io/v1", "CertificateRequest", "request-uid"), "order-uid"),
				controlledBy(certManagerResource("Challenge", RadiusSystemNamespace, "radius-cert-1-challenge"), "acme.cert-manager.io/v1", "Order", "order-uid"),
			},
			wantUninstall: true,
		},
		{
			name:    "rad-owned with a CertificateRequest of another controller in the Radius namespace is kept",
			release: radOwned,
			objects: []runtime.Object{
				withUID(radiusReleaseOwned(certManagerResource("Certificate", RadiusSystemNamespace, "radius-cert")), "cert-uid"),
				controlledBy(certManagerResource("CertificateRequest", RadiusSystemNamespace, "operator-request"), "example.com/v1", "Signer", "signer-uid"),
			},
			wantLog: "Keeping cert-manager: other workloads use it (1 resources, e.g. " + RadiusSystemNamespace + "/CertificateRequest/operator-request)",
		},
		{
			name:    "rad-owned with a CertificateRequest of a missing Certificate in the Radius namespace is kept",
			release: radOwned,
			objects: []runtime.Object{
				withUID(radiusReleaseOwned(certManagerResource("Certificate", RadiusSystemNamespace, "radius-cert")), "cert-uid"),
				controlledBy(certManagerResource("CertificateRequest", RadiusSystemNamespace, "radius-cert-1"), "cert-manager.io/v1", "Certificate", "other-uid"),
			},
			wantLog: "Keeping cert-manager: other workloads use it (1 resources, e.g. " + RadiusSystemNamespace + "/CertificateRequest/radius-cert-1)",
		},
		{
			name:    "rad-owned with a foreign Certificate is kept",
			release: radOwned,
			objects: []runtime.Object{
				radiusReleaseOwned(certManagerResource("Certificate", RadiusSystemNamespace, "radius-cert")),
				certManagerResource("Certificate", "app", "web-tls"),
			},
			wantLog: "Keeping cert-manager: other workloads use it (1 resources, e.g. app/Certificate/web-tls)",
		},
		{
			name:    "rad-owned with an operator Issuer in the Radius namespace is kept",
			release: radOwned,
			objects: []runtime.Object{
				radiusReleaseOwned(certManagerResource("Issuer", RadiusSystemNamespace, "radius-ca-issuer")),
				certManagerResource("Issuer", RadiusSystemNamespace, "operator-issuer"),
			},
			wantLog: "Keeping cert-manager: other workloads use it (1 resources, e.g. " + RadiusSystemNamespace + "/Issuer/operator-issuer)",
		},
		{
			name:    "rad-owned with an Issuer that has release annotations but is not managed by Helm is kept",
			release: radOwned,
			objects: []runtime.Object{
				func() runtime.Object {
					u := radiusReleaseOwned(certManagerResource("Issuer", RadiusSystemNamespace, "operator-issuer"))
					u.SetLabels(map[string]string{helmManagedByLabel: "operator"})
					return u
				}(),
			},
			wantLog: "Keeping cert-manager: other workloads use it (1 resources, e.g. " + RadiusSystemNamespace + "/Issuer/operator-issuer)",
		},
		{
			name:          "rad-owned with only Radius release Issuers is removed",
			release:       radOwned,
			objects:       []runtime.Object{radiusReleaseOwned(certManagerResource("Issuer", RadiusSystemNamespace, "radius-ca-issuer"))},
			wantUninstall: true,
		},
		{
			name:    "rad-owned with a Radius release Issuer that Helm keeps is kept",
			release: radOwned,
			objects: []runtime.Object{helmKeptObject(radiusReleaseOwned(certManagerResource("Issuer", RadiusSystemNamespace, "radius-ca-issuer")), "keep")},
			wantLog: "Keeping cert-manager: other workloads use it (1 resources, e.g. " + RadiusSystemNamespace + "/Issuer/radius-ca-issuer)",
		},
		{
			name:    "rad-owned with a Radius release Certificate that Helm keeps is kept",
			release: radOwned,
			objects: []runtime.Object{
				withUID(helmKeptObject(radiusReleaseOwned(certManagerResource("Certificate", RadiusSystemNamespace, "radius-cert")), " Keep "), "cert-uid"),
				controlledBy(certManagerResource("CertificateRequest", RadiusSystemNamespace, "radius-cert-1"), "cert-manager.io/v1", "Certificate", "cert-uid"),
			},
			wantLog: "Keeping cert-manager: other workloads use it (2 resources, e.g. " + RadiusSystemNamespace + "/Certificate/radius-cert)",
		},
		{
			name:    "rad-owned with a ClusterIssuer is kept",
			release: radOwned,
			objects: []runtime.Object{certManagerResource("ClusterIssuer", "", "letsencrypt")},
			wantLog: "Keeping cert-manager: other workloads use it (1 resources, e.g. ClusterIssuer/letsencrypt)",
		},
		{
			name:    "foreign ACME resources keep cert-manager",
			release: radOwned,
			objects: []runtime.Object{certManagerResource("Order", "app", "renewal"), certManagerResource("Challenge", "app", "challenge")},
			wantLog: "Keeping cert-manager: other workloads use it (2 resources",
		},
		{
			name:    "list error keeps cert-manager",
			release: radOwned,
			listErr: errors.New("forbidden"),
			wantLog: "Keeping cert-manager: could not check whether other workloads use it:",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			mockHelmClient := NewMockHelmClient(ctrl)
			gets := 1
			if tt.wantUninstall {
				gets = 2 // rad checks the release again right before removing it
			}
			mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(tt.release, tt.getErr).Times(gets)
			if tt.wantUninstall {
				mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), certManagerReleaseName, CertManagerNamespace, true).
					Return(&release.UninstallReleaseResponse{}, nil)
			}

			var logs []string
			impl := &Impl{
				Helm: mockHelmClient,
				newCertManagerDynamicClient: func(string) (dynamic.Interface, error) {
					return fakeCertManagerDynamicClient(tt.listErr, tt.objects...), nil
				},
				newCertManagerStorageClient: fakeCertManagerStorage(ownedCertManager(1)),
				logger:                      func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) },
			}
			err := impl.UninstallCertManager(t.Context(), NewDefaultClusterOptions(), "test-context", ownedCertManager(1))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tt.wantLog == "" {
				require.Empty(t, logs)
				return
			}
			require.Len(t, logs, 1)
			require.True(t, strings.HasPrefix(logs[0], tt.wantLog), logs[0])
		})
	}
}

// helmKeptObject sets the helm.sh/resource-policy annotation of object to policy.
func helmKeptObject(object *unstructured.Unstructured, policy string) *unstructured.Unstructured {
	annotations := object.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[helmResourcePolicyAnnotation] = policy
	object.SetAnnotations(annotations)
	return object
}

func Test_UninstallCertManager_OwnedReleaseStatus(t *testing.T) {
	for _, status := range []releasecommon.Status{
		releasecommon.StatusPendingInstall, releasecommon.StatusPendingUpgrade, releasecommon.StatusPendingRollback,
		releasecommon.StatusDeployed, releasecommon.StatusFailed,
	} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			secrets := k8sfake.NewSimpleClientset().CoreV1().Secrets(CertManagerNamespace)
			config := &helm.Configuration{
				Releases:     storage.Init(driver.NewSecrets(secrets)),
				KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
				Capabilities: common.DefaultCapabilities,
			}
			rel := &releasev1.Release{
				Name: certManagerReleaseName, Namespace: CertManagerNamespace, Version: 1,
				Labels: radManagedByLabels(), Info: &releasev1.Info{Status: releasecommon.StatusDeployed},
				Chart: &chart.Chart{Metadata: &chart.Metadata{Name: certManagerReleaseName, Version: "1.0.0"}},
			}
			if status == releasecommon.StatusPendingUpgrade || status == releasecommon.StatusPendingRollback {
				require.NoError(t, config.Releases.Create(rel))
				rel.Version++
			}
			rel.Info.Status = status
			require.NoError(t, config.Releases.Create(rel))
			client := NewHelmClient()
			before, err := client.RunHelmHistory(config, rel.Name)
			require.NoError(t, err)
			mock := NewMockHelmClient(gomock.NewController(t))
			gets := 1
			if !status.IsPending() {
				gets = 2 // rad checks the release again right before removing it
			}
			mock.EXPECT().RunHelmGet(gomock.Any(), rel.Name).
				DoAndReturn(func(*helm.Configuration, string) (*releasev1.Release, error) {
					return client.RunHelmGet(config, rel.Name)
				}).
				Times(gets)
			if !status.IsPending() {
				mock.EXPECT().RunHelmUninstall(gomock.Any(), rel.Name, rel.Namespace, true).
					DoAndReturn(func(_ *helm.Configuration, name, namespace string, wait bool) (*release.UninstallReleaseResponse, error) {
						return client.RunHelmUninstall(config, name, namespace, wait)
					})
			}
			impl := &Impl{Helm: mock, newCertManagerDynamicClient: func(string) (dynamic.Interface, error) {
				return fakeCertManagerDynamicClient(nil), nil
			}, newCertManagerStorageClient: fakeCertManagerStorage(ownedCertManager(rel.Version))}
			err = impl.UninstallCertManager(t.Context(), NewDefaultClusterOptions(), "test-context", ownedCertManager(rel.Version))
			if status.IsPending() {
				require.ErrorContains(t, err, fmt.Sprintf("revision %d is %s", rel.Version, status))
				require.ErrorContains(t, err, "wait for it to finish and retry")
				after, err := client.RunHelmHistory(config, rel.Name)
				require.NoError(t, err)
				require.Equal(t, before, after)
				return
			}
			require.NoError(t, err)
			_, err = client.RunHelmHistory(config, rel.Name)
			require.ErrorIs(t, err, driver.ErrReleaseNotFound)
		})
	}
}

// Another Helm operation can start on cert-manager while rad lists cert-manager resources. rad must check the release
// again right before removing it.
func Test_UninstallCertManager_RechecksBeforeHelmUninstall(t *testing.T) {
	owned := func(version int, status releasecommon.Status) *releasev1.Release {
		return &releasev1.Release{Name: certManagerReleaseName, Namespace: CertManagerNamespace, Labels: radManagedByLabels(),
			Version: version, Info: &releasev1.Info{Status: status}}
	}
	tests := []struct {
		name    string
		current *releasev1.Release
		wantErr string
		wantLog string
	}{
		{name: "became pending", current: owned(2, releasecommon.StatusPendingUpgrade), wantErr: "revision 2 is pending-upgrade"},
		{name: "revision changed", current: owned(2, releasecommon.StatusDeployed), wantErr: "changed from revision 1 to 2 while rad checked it"},
		{name: "ownership lost", current: &releasev1.Release{Name: certManagerReleaseName, Version: 2, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}},
		{name: "removed", current: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := NewMockHelmClient(gomock.NewController(t))
			current := owned(1, releasecommon.StatusDeployed)
			// The list reactor models a Helm operation that starts while rad lists cert-manager resources. Strict mocks
			// fail the test on any RunHelmUninstall call.
			client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).
				DoAndReturn(func(*helm.Configuration, string) (*releasev1.Release, error) {
					if current == nil {
						return nil, driver.ErrReleaseNotFound
					}
					return current, nil
				}).Times(2)
			impl := &Impl{Helm: client, newCertManagerDynamicClient: func(string) (dynamic.Interface, error) {
				dynamicClient := fakeCertManagerDynamicClient(nil)
				dynamicClient.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
					current = tt.current
					return false, nil, nil
				})
				return dynamicClient, nil
			}, newCertManagerStorageClient: fakeCertManagerStorage(ownedCertManager(1), ownedCertManager(2))}
			err := impl.UninstallCertManager(t.Context(), NewDefaultClusterOptions(), "test-context", ownedCertManager(1))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// Exported entry points resolve an empty context once, so every later call targets the cluster rad checked first even
// if the current kubeconfig context changes.
func Test_UninstallEntryPoints_PinImplicitContext(t *testing.T) {
	servers := map[string]string{"prod west": "https://prod.example.test", "decoy": "https://decoy.example.test"}
	setup := func(t *testing.T) (*MockHelmClient, func(*helm.Configuration)) {
		configPath := k8sutil.IsolateKubeconfig(t)
		k8sutil.WriteKubeconfig(t, configPath, "prod west", servers)
		requireProd := func(config *helm.Configuration) {
			checked, err := config.RESTClientGetter.ToRESTConfig()
			require.NoError(t, err)
			require.Equal(t, servers["prod west"], checked.Host)
		}
		switchContext := func() { k8sutil.WriteKubeconfig(t, configPath, "decoy", servers) }
		client := NewMockHelmClient(gomock.NewController(t))
		client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).
			DoAndReturn(func(config *helm.Configuration, _ string) (*releasev1.Release, error) {
				requireProd(config)
				switchContext()
				return &releasev1.Release{Name: certManagerReleaseName, Namespace: CertManagerNamespace, Labels: radManagedByLabels(),
					Version: 1, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}, nil
			}).AnyTimes()
		return client, requireProd
	}
	pinnedDynamic := func(t *testing.T) func(string) (dynamic.Interface, error) {
		return func(kubeContext string) (dynamic.Interface, error) {
			require.Equal(t, "prod west", kubeContext)
			return fakeCertManagerDynamicClient(nil), nil
		}
	}
	pinnedStorage := func(t *testing.T) func(string) (kubernetes.Interface, error) {
		storage := fakeCertManagerStorage(ownedCertManager(1))
		return func(kubeContext string) (kubernetes.Interface, error) {
			require.Equal(t, "prod west", kubeContext)
			return storage(kubeContext)
		}
	}

	t.Run("CertManagerInstalledByRad", func(t *testing.T) {
		client, _ := setup(t)
		owned, err := (&Impl{Helm: client, newCertManagerStorageClient: pinnedStorage(t)}).CertManagerInstalledByRad("")
		require.NoError(t, err)
		require.Equal(t, ownedCertManager(1), owned)
	})
	t.Run("CertManagerInstalledByRad pending", func(t *testing.T) {
		configPath := k8sutil.IsolateKubeconfig(t)
		k8sutil.WriteKubeconfig(t, configPath, "prod west", servers)
		client := NewMockHelmClient(gomock.NewController(t))
		client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).
			DoAndReturn(func(*helm.Configuration, string) (*releasev1.Release, error) {
				k8sutil.WriteKubeconfig(t, configPath, "decoy", servers)
				return &releasev1.Release{Name: certManagerReleaseName, Namespace: CertManagerNamespace, Labels: radManagedByLabels(),
					Version: 2, Info: &releasev1.Info{Status: releasecommon.StatusPendingUpgrade}}, nil
			})
		_, err := (&Impl{Helm: client}).CertManagerInstalledByRad("")
		require.ErrorAs(t, err, new(*PendingCertManagerReleaseError))
		require.ErrorContains(t, err, `retry the same rad command with --kubecontext "prod west"`)
		require.NotContains(t, err.Error(), "decoy")
	})
	t.Run("UninstallCertManager", func(t *testing.T) {
		client, requireProd := setup(t)
		client.EXPECT().RunHelmUninstall(gomock.Any(), certManagerReleaseName, CertManagerNamespace, true).
			DoAndReturn(func(config *helm.Configuration, _, _ string, _ bool) (*release.UninstallReleaseResponse, error) {
				requireProd(config)
				return &release.UninstallReleaseResponse{}, nil
			})
		impl := &Impl{Helm: client, newCertManagerDynamicClient: pinnedDynamic(t), newCertManagerStorageClient: pinnedStorage(t)}
		require.NoError(t, impl.UninstallCertManager(t.Context(), NewDefaultClusterOptions(), "", ownedCertManager(1)))
	})
	t.Run("UninstallRadius", func(t *testing.T) {
		client, requireProd := setup(t)
		for _, name := range []string{radiusReleaseName, contourReleaseName} {
			client.EXPECT().RunHelmUninstall(gomock.Any(), name, RadiusSystemNamespace, true).
				DoAndReturn(func(config *helm.Configuration, _, _ string, _ bool) (*release.UninstallReleaseResponse, error) {
					requireProd(config)
					return &release.UninstallReleaseResponse{}, nil
				})
		}
		client.EXPECT().RunHelmUninstall(gomock.Any(), certManagerReleaseName, CertManagerNamespace, true).
			DoAndReturn(func(config *helm.Configuration, _, _ string, _ bool) (*release.UninstallReleaseResponse, error) {
				requireProd(config)
				return &release.UninstallReleaseResponse{}, nil
			})
		impl := &Impl{
			Helm:                        client,
			removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
			newUCPAPIServerTrustClient: func(kubeContext string) (kubernetes.Interface, error) {
				require.Equal(t, "prod west", kubeContext)
				return uninstallTrustClient(kubeContext)
			},
			newCertManagerDynamicClient: pinnedDynamic(t),
			newCertManagerStorageClient: pinnedStorage(t),
			newRotationStore: func(kubeContext, namespace string) (*rotationStore, error) {
				require.Equal(t, "prod west", kubeContext)
				// The release is namespaced, so uninstall reaches Helm only when the namespace exists.
				store := bootstrapStoreFixture(t)
				_, err := store.kube.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
				return store, err
			},
		}
		require.NoError(t, impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "", ownedCertManager(1)))
	})
}

func Test_UninstallRadius_PendingCertManagerStopsBeforeHelmUninstall(t *testing.T) {
	t.Parallel()
	client := NewMockHelmClient(gomock.NewController(t))
	client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(&releasev1.Release{
		Labels: radManagedByLabels(), Version: 2, Info: &releasev1.Info{Status: releasecommon.StatusPendingUpgrade},
	}, nil)
	impl := &Impl{Helm: client, newUCPAPIServerTrustClient: uninstallTrustClient, newCertManagerDynamicClient: uninstallStageClient}
	err := impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "test-context", ownedCertManager(1))
	require.ErrorContains(t, err, "revision 2 is pending-upgrade")
}

// The purge recheck must not let a pending cert-manager hide an unfinished bootstrap, and must not refuse on cert-manager
// alone because the purge never touches it.
func Test_CheckRadiusLifecycle_IgnoresPendingCertManager(t *testing.T) {
	t.Parallel()
	for _, intent := range []bool{true, false} {
		t.Run(fmt.Sprintf("unfinished bootstrap %t", intent), func(t *testing.T) {
			t.Parallel()
			client := NewMockHelmClient(gomock.NewController(t))
			client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(&releasev1.Release{
				Labels: radManagedByLabels(), Version: 2, Info: &releasev1.Info{Status: releasecommon.StatusPendingUpgrade},
			}, nil).AnyTimes()
			store := bootstrapStoreFixture(t)
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: RadiusSystemNamespace}}
			if intent {
				namespace.Annotations = map[string]string{initialCertificateIntent: "intent"}
			}
			_, err := store.kube.CoreV1().Namespaces().Create(t.Context(), namespace, metav1.CreateOptions{})
			require.NoError(t, err)
			impl := &Impl{Helm: client, newRotationStore: func(string, string) (*rotationStore, error) { return store, nil }}
			options := NewDefaultClusterOptions()
			options.Purge = true

			require.ErrorAs(t, impl.CheckRadiusUninstall(t.Context(), options, "test-context", CertManagerRelease{}),
				new(*PendingCertManagerReleaseError))
			err = impl.CheckRadiusLifecycle(t.Context(), options, "test-context")
			if intent {
				require.ErrorContains(t, err, "recover the namespace's initial certificate intent")
				return
			}
			require.NoError(t, err)
		})
	}
}

func Test_UninstallRadius_CertManagerOwnershipErrorDoesNotBlockCleanup(t *testing.T) {
	t.Parallel()
	client := NewMockHelmClient(gomock.NewController(t))
	for _, name := range []string{radiusReleaseName, contourReleaseName} {
		client.EXPECT().RunHelmUninstall(gomock.Any(), name, RadiusSystemNamespace, true).Return(&release.UninstallReleaseResponse{}, nil)
	}
	client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, errors.New("release storage unavailable"))
	var logs []string
	impl := &Impl{
		Helm:                        client,
		removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
		newUCPAPIServerTrustClient:  uninstallTrustClient,
		newCertManagerDynamicClient: uninstallStageClient,
		logger:                      func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) },
	}
	setupUninstallStore(t, impl)
	require.NoError(t, impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "test-context", ownedCertManager(1)))
	require.Len(t, logs, 1)
	require.Contains(t, logs[0], "Keeping cert-manager: could not check whether rad installed it")
}

func Test_UninstallRadius_CanceledCertManagerRecheckStopsBeforeHelmUninstall(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := NewMockHelmClient(gomock.NewController(t))
	client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).
		Return(&releasev1.Release{Labels: radManagedByLabels(), Version: 1, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}, nil)
	storage := k8sfake.NewSimpleClientset()
	storage.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		cancel()
		return true, nil, context.Canceled
	})
	impl := &Impl{
		Helm:                        client,
		newUCPAPIServerTrustClient:  uninstallTrustClient,
		newCertManagerDynamicClient: uninstallStageClient,
		newCertManagerStorageClient: func(string) (kubernetes.Interface, error) { return storage, nil },
	}
	err := impl.UninstallRadius(ctx, NewDefaultClusterOptions(), "test-context", ownedCertManager(1))
	require.ErrorIs(t, err, context.Canceled)
}

// Helm's uninstall does not take ctx, so a caller that cancels while rad checks cert-manager for the last time, or
// while it lists the resources of other workloads, must stop rad before Helm removes cert-manager.
func Test_UninstallCertManager_CanceledBeforeHelmUninstall(t *testing.T) {
	for _, tt := range []struct {
		name         string
		cancelOnList bool
	}{
		{name: "canceled during the final release check"},
		{name: "canceled while listing other workloads", cancelOnList: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// Strict mocks fail the test on any RunHelmUninstall call.
			client := NewMockHelmClient(gomock.NewController(t))
			gets := 0
			client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).
				DoAndReturn(func(*helm.Configuration, string) (*releasev1.Release, error) {
					gets++
					if gets == 2 {
						cancel()
					}
					return &releasev1.Release{Name: certManagerReleaseName, Namespace: CertManagerNamespace, Labels: radManagedByLabels(),
						Version: 1, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}, nil
				}).MinTimes(1).MaxTimes(2)
			impl := &Impl{Helm: client, newCertManagerDynamicClient: func(string) (dynamic.Interface, error) {
				dynamicClient := fakeCertManagerDynamicClient(nil)
				if tt.cancelOnList {
					dynamicClient.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
						cancel()
						return true, nil, context.Canceled
					})
				}
				return dynamicClient, nil
			}, newCertManagerStorageClient: fakeCertManagerStorage(ownedCertManager(1))}

			err := impl.UninstallCertManager(ctx, NewDefaultClusterOptions(), "test-context", ownedCertManager(1))

			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func Test_UninstallRadius_CertManagerBecamePending(t *testing.T) {
	t.Parallel()
	client := NewMockHelmClient(gomock.NewController(t))
	owned := &releasev1.Release{Labels: radManagedByLabels(), Version: 1, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}
	pending := &releasev1.Release{Labels: radManagedByLabels(), Version: 2, Info: &releasev1.Info{Status: releasecommon.StatusPendingUpgrade}}
	gomock.InOrder(
		client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(owned, nil),
		client.EXPECT().RunHelmUninstall(gomock.Any(), radiusReleaseName, RadiusSystemNamespace, true).Return(nil, nil),
		client.EXPECT().RunHelmUninstall(gomock.Any(), contourReleaseName, RadiusSystemNamespace, true).Return(nil, nil),
		client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(pending, nil),
	)
	impl := newStageCluster(t, nil, false).impl(client)
	impl.removeDefaultContourGateway = (&defaultContourGatewayCalls{}).remove
	impl.newCertManagerStorageClient = fakeCertManagerStorage(ownedCertManager(1), ownedCertManager(2))
	err := impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "test-context", ownedCertManager(1))
	var removed *RadiusRemovedError
	require.ErrorAs(t, err, &removed)
	require.ErrorContains(t, err, "revision 2 is pending-upgrade")
}

// A cert-manager revision can settle while Radius and Contour are removed. rad must not remove a release revision it
// did not check before uninstalling Radius.
func Test_UninstallRadius_CertManagerRevisionChanged(t *testing.T) {
	t.Parallel()
	client := NewMockHelmClient(gomock.NewController(t))
	checked := &releasev1.Release{Labels: radManagedByLabels(), Version: 1, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}
	upgraded := &releasev1.Release{Labels: radManagedByLabels(), Version: 2, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}
	gomock.InOrder(
		client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(checked, nil),
		client.EXPECT().RunHelmUninstall(gomock.Any(), radiusReleaseName, RadiusSystemNamespace, true).Return(nil, nil),
		client.EXPECT().RunHelmUninstall(gomock.Any(), contourReleaseName, RadiusSystemNamespace, true).Return(nil, nil),
		client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(upgraded, nil).MinTimes(1),
	)
	impl := newStageCluster(t, nil, false).impl(client)
	impl.removeDefaultContourGateway = (&defaultContourGatewayCalls{}).remove
	impl.newCertManagerStorageClient = fakeCertManagerStorage(ownedCertManager(1), ownedCertManager(2))
	err := impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "test-context", ownedCertManager(1))
	var removed *RadiusRemovedError
	require.ErrorAs(t, err, &removed)
	require.ErrorContains(t, err, "changed from revision 1 to 2 while rad checked it")
	require.ErrorContains(t, err, `retry the same rad command with --kubecontext "test-context"`)
}

// The user confirms the cert-manager revision that the uninstall plan reported. A revision that settles, or an owned
// release that the plan omitted, while the user answers the prompt must not be removed.
func Test_UninstallRadius_CertManagerChangedSincePlan(t *testing.T) {
	owned := func(version int) *releasev1.Release {
		return &releasev1.Release{Name: certManagerReleaseName, Namespace: CertManagerNamespace, Labels: radManagedByLabels(),
			Version: version, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}
	}
	tests := []struct {
		name string
		// unnamed selects a kubeconfig with no current context.
		unnamed bool
		planned *releasev1.Release
		current *releasev1.Release
		wantErr string
		wantLog string
	}{
		{name: "revision settled during the prompt", planned: owned(1), current: owned(2), wantErr: "changed from revision 1 to 2 while rad checked it"},
		{name: "owned release omitted from the plan", current: owned(1), wantLog: `Keeping cert-manager: it was not in the confirmed uninstall plan; to remove it, retry the same rad command with --kubecontext "test-context".`},
		{name: "owned release omitted from the plan, unnamed context", unnamed: true, current: owned(1),
			wantLog: "to remove it, retry the same rad command. " + unnamedContextWarning},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeContext := "test-context"
			if tt.unnamed {
				k8sutil.IsolateKubeconfig(t)
				kubeContext = ""
			} else {
				t.Parallel()
			}
			client := NewMockHelmClient(gomock.NewController(t))
			current := tt.planned
			client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).
				DoAndReturn(func(*helm.Configuration, string) (*releasev1.Release, error) {
					if current == nil {
						return nil, driver.ErrReleaseNotFound
					}
					return current, nil
				}).AnyTimes()
			if tt.wantErr == "" {
				// Strict mocks fail the test on a cert-manager uninstall.
				for _, name := range []string{radiusReleaseName, contourReleaseName} {
					client.EXPECT().RunHelmUninstall(gomock.Any(), name, RadiusSystemNamespace, true).Return(&release.UninstallReleaseResponse{}, nil)
				}
			}
			var logs []string
			impl := &Impl{Helm: client, newUCPAPIServerTrustClient: uninstallTrustClient, newCertManagerDynamicClient: uninstallStageClient,
				newCertManagerStorageClient: fakeCertManagerStorage(ownedCertManager(1), ownedCertManager(2)),
				removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
				logger:                      func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) }}
			setupUninstallStore(t, impl)

			planned, err := impl.CertManagerInstalledByRad(kubeContext)
			require.NoError(t, err)
			current = tt.current
			err = impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), kubeContext, planned)
			if tt.wantErr != "" {
				// rad refuses before it uninstalls anything, so strict mocks fail the test on any Helm uninstall.
				require.ErrorContains(t, err, tt.wantErr)
				require.NotErrorAs(t, err, new(*RadiusRemovedError))
				return
			}
			require.NoError(t, err)
			require.Len(t, logs, 1)
			require.Contains(t, logs[0], tt.wantLog)
		})
	}
}

// Helm numbers revisions from 1 again after an uninstall and a fresh install. rad must not remove a replacement release
// that reuses the revision number the user confirmed.
func Test_UninstallCertManager_ReplacedSincePlan(t *testing.T) {
	t.Parallel()
	confirmed := CertManagerRelease{Revision: 1, StorageUID: "confirmed-installation"}
	owned := &releasev1.Release{Name: certManagerReleaseName, Labels: radManagedByLabels(), Version: 1,
		Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}
	for _, entryPoint := range []string{"UninstallCertManager", "UninstallRadius"} {
		t.Run(entryPoint, func(t *testing.T) {
			t.Parallel()
			client := NewMockHelmClient(gomock.NewController(t))
			// Strict mocks fail the test on any RunHelmUninstall.
			client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(owned, nil)
			impl := &Impl{Helm: client, newCertManagerDynamicClient: uninstallStageClient, newUCPAPIServerTrustClient: uninstallTrustClient,
				newCertManagerStorageClient: fakeCertManagerStorage(ownedCertManager(1))}
			var err error
			if entryPoint == "UninstallCertManager" {
				err = impl.UninstallCertManager(t.Context(), NewDefaultClusterOptions(), "test-context", confirmed)
			} else {
				err = impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "test-context", confirmed)
			}
			require.ErrorContains(t, err, "was replaced by another installation at revision 1")
			require.NotErrorAs(t, err, new(*RadiusRemovedError))
		})
	}
}

func Test_UninstallCertManager_RevisionChangedSincePlan(t *testing.T) {
	t.Parallel()
	client := NewMockHelmClient(gomock.NewController(t))
	// Strict mocks fail the test on RunHelmUninstall.
	client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(&releasev1.Release{Name: certManagerReleaseName,
		Labels: radManagedByLabels(), Version: 2, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}, nil)
	impl := &Impl{Helm: client, newCertManagerDynamicClient: uninstallStageClient,
		newCertManagerStorageClient: fakeCertManagerStorage(ownedCertManager(1), ownedCertManager(2))}
	err := impl.UninstallCertManager(t.Context(), NewDefaultClusterOptions(), "test-context", ownedCertManager(1))
	require.ErrorContains(t, err, "changed from revision 1 to 2 while rad checked it")
}

func Test_foreignCertManagerResources_MissingTypeDoesNotHideOtherTypes(t *testing.T) {
	t.Parallel()
	client := fakeCertManagerDynamicClient(nil, certManagerResource("Issuer", "app", "issuer"))
	client.PrependReactor("list", "certificates", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "cert-manager.io", Resource: "certificates"}, "")
	})
	foreign, err := foreignCertManagerResources(t.Context(), client, RadiusSystemNamespace, radiusReleaseName)
	require.NoError(t, err)
	require.Equal(t, []string{"app/Issuer/issuer"}, foreign)
}

// cliUserValues returns the values that prepareRadiusChart reads from the command line options.
func cliUserValues(t *testing.T, options ClusterOptions) map[string]any {
	t.Helper()
	values, err := parseUserValuesFromCLI(&options.Radius)
	require.NoError(t, err)
	return values
}

// ownedCertManager returns the cert-manager release that fakeCertManagerStorage stores at revision.
func ownedCertManager(revision int) CertManagerRelease {
	return CertManagerRelease{Revision: revision, StorageUID: types.UID(fmt.Sprintf("cert-manager-v%d", revision))}
}

// fakeCertManagerStorage returns a client with the Helm release Secrets of releases in the default cert-manager
// namespace.
func fakeCertManagerStorage(releases ...CertManagerRelease) func(string) (kubernetes.Interface, error) {
	var secrets []runtime.Object
	for _, rel := range releases {
		secrets = append(secrets, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace: CertManagerNamespace,
			Name:      fmt.Sprintf("sh.helm.release.v1.%s.v%d", certManagerReleaseName, rel.Revision),
			UID:       rel.StorageUID,
		}})
	}
	client := k8sfake.NewSimpleClientset(secrets...)
	return func(string) (kubernetes.Interface, error) { return client, nil }
}

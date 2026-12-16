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
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func nativeImportedBootstrapFixture(t *testing.T) (*Impl, ClusterOptions, *rotationStore, *corev1.Secret, string) {
	t.Helper()
	shortenUCPAPIServiceWait(t)
	s, config, _, _ := newRotationTestStore(t)
	ctx := t.Context()
	require.NoError(t, s.dynamic.Resource(apiServiceResource).Delete(ctx, radiusAPIService, metav1.DeleteOptions{}))
	installRotationTestCRDs(t, s)
	ca, private, _ := testSigningCA(t, nil, nil, nil, nil)
	operator, err := s.kube.CoreV1().Secrets(s.namespace).Create(ctx, caTLSSecret("operator-ca", ca, private), metav1.CreateOptions{})
	require.NoError(t, err)
	selected, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	selected.Templates = slices.DeleteFunc(selected.Templates, func(file *common.File) bool {
		return strings.HasPrefix(file.Name, "templates/control-plane-readiness/") ||
			strings.HasPrefix(file.Name, "templates/pre-upgrade/")
	})
	selected.Files = slices.DeleteFunc(selected.Files, func(file *common.File) bool { return strings.HasPrefix(file.Name, "crds/") })
	archive, err := chartutil.Save(selected, t.TempDir())
	require.NoError(t, err)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:  map[string]*clientcmdapi.Cluster{"test": {Server: config.Host, CertificateAuthorityData: config.CAData}},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{"test": {ClientCertificateData: config.CertData, ClientKeyData: config.KeyData}},
		Contexts:  map[string]*clientcmdapi.Context{"test": {Cluster: "test", AuthInfo: "test"}}, CurrentContext: "test",
	}, kubeconfig))
	t.Setenv("KUBECONFIG", kubeconfig)
	options := NewDefaultClusterOptions()
	options.Radius.Reinstall = true // Still a fresh installation on the first attempt.
	options.Radius.Wait, options.Radius.Timeout = false, time.Minute
	options.Radius.ChartPath, options.Contour.Disabled, options.Certificates.CASecret = archive, true, "operator-ca"
	options.Radius.SetArgs = []string{
		"global.rbac.enabled=true", "global.rbac.tls.provider=external",
		"global.prometheus.enabled=true", "global.prometheus.port=9090",
	}
	impl := &Impl{
		Helm: NewHelmClient(),
		newRotationStore: func(string, string) (*rotationStore, error) {
			return s, nil
		},
		newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
			kube, extensions := (fakeCertManagerCluster{crd: true,
				controller: certManagerController(CertManagerNamespace, CertManagerChartDefaultVersion, "")}).clients()
			require.NoError(t, kube.AppsV1().Deployments(CertManagerNamespace).Delete(ctx, "cert-manager-cainjector", metav1.DeleteOptions{}))
			deployment, replicaSet, pod := injectorFixture("cert-manager-cainjector")
			deployment.Namespace, replicaSet.Namespace, pod.Namespace = CertManagerNamespace, CertManagerNamespace, CertManagerNamespace
			deployment.Labels = map[string]string{"app.kubernetes.io/name": "cainjector", "app.kubernetes.io/component": "cainjector"}
			_, err := kube.AppsV1().Deployments(deployment.Namespace).Create(ctx, deployment, metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = kube.AppsV1().ReplicaSets(replicaSet.Namespace).Create(ctx, replicaSet, metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = kube.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
			require.NoError(t, err)
			return kube, extensions, nil
		},
	}
	return impl, options, s, operator, kubeconfig
}

func TestBootstrapMetricsPortBeforeWrites(t *testing.T) {
	impl, options, s, _, kubeconfig := nativeImportedBootstrapFixture(t)
	ctx := t.Context()
	conf := newTestHelmConfiguration(t, kubeconfig, s.namespace)
	for _, tc := range []struct{ port, diagnostic string }{
		{"90900", "global.prometheus.port must be an integer between 1 and 65535"},
		{"9443", "global.prometheus.port 9443 conflicts with another Radius listener"},
	} {
		options.Radius.SetArgs[3] = "global.prometheus.port=" + tc.port
		err := impl.InstallRadius(ctx, options, "test")
		require.ErrorContains(t, err, tc.diagnostic)
		ns, err := s.kube.CoreV1().Namespaces().Get(ctx, s.namespace, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotContains(t, ns.Annotations, initialCertificateIntent)
		_, _, err = readInitialCertificateJournal(ctx, s)
		require.True(t, apierrors.IsNotFound(err), "journal: %v", err)
		_, err = s.kube.CoordinationV1().Leases(s.namespace).Get(ctx, identityOperationLeaseName, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "lease: %v", err)
		_, err = s.kube.CoreV1().Secrets(s.namespace).Get(ctx, ucpAPIServerTrustSecretName, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "public source: %v", err)
		certs, err := s.dynamic.Resource(rotationCertificateResource).Namespace(s.namespace).List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		require.Empty(t, certs.Items)
		_, err = conf.Releases.Last(s.release)
		require.ErrorIs(t, err, driver.ErrReleaseNotFound)
	}
	// Envtest has neither serving Pods nor an aggregation backend. Supply their
	// observation and availability, not a fake Helm action or bootstrap journal.
	impl.observeUCPServing = func(ctx context.Context, kubeContext, namespace string, _ kubernetes.Interface) error {
		require.Equal(t, "test", kubeContext)
		require.Equal(t, s.namespace, namespace)
		apis := s.dynamic.Resource(apiServiceResource)
		api, err := apis.Get(ctx, radiusAPIService, metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, unstructured.SetNestedSlice(api.Object, []any{map[string]any{
			"type": "Available", "status": "True", "reason": "Fixture",
		}}, "status", "conditions"))
		// The aggregation controller would immediately overwrite a synthetic
		// Available status on the real APIService because it has no endpoints.
		ready := ucpAPIServiceDynamicClient(api)
		impl.newCertManagerDynamicClient = func(string) (dynamic.Interface, error) { return ready, nil }
		return nil
	}
	options.Radius.SetArgs[3] = "global.prometheus.port=9090"
	require.NoError(t, impl.InstallRadius(ctx, options, "test"))
	_, state, err := readInitialCertificateJournal(ctx, s)
	require.NoError(t, err)
	require.Equal(t, "complete", state.Phase)
	recorded, err := impl.Helm.RunHelmGet(conf, s.release)
	require.NoError(t, err)
	require.Equal(t, 1, recorded.Version)
	require.Equal(t, state.ID, recorded.Labels[initialCertificateIntent])
	controller, err := s.kube.AppsV1().Deployments(s.namespace).Get(ctx, "controller", metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(controller.Spec.Template.Spec.Containers[0].Ports, func(p corev1.ContainerPort) bool {
		return p.Name == "metrics" && p.ContainerPort == 9090
	}))
}

func TestBootstrapNativeInstallPublishesBeforeServingVerification(t *testing.T) {
	impl, options, s, operator, kubeconfig := nativeImportedBootstrapFixture(t)
	ctx := t.Context()
	err := impl.InstallRadius(ctx, options, "test")
	require.Error(t, err, "this isolated API server has no running UCP serving Pods or cainjector")
	require.NotErrorIs(t, err, errCertificateObserverUnavailable)
	require.ErrorContains(t, err, "aggregation deployment has not converged")
	t.Logf("installed-product serving verification remains unfulfilled: %v", err)
	liveOperator, err := s.kube.CoreV1().Secrets(s.namespace).Get(ctx, operator.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, operator, liveOperator)
	source, err := s.kube.CoreV1().Secrets(s.namespace).Get(ctx, ucpAPIServerTrustSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, operator.Data[corev1.TLSCertKey], source.Data[caCertificateKey])
	require.Len(t, source.Data, 1)
	_, state, err := readInitialCertificateJournal(ctx, s)
	require.NoError(t, err)
	require.Equal(t, "published", state.Phase)
	leases, err := s.kube.CoordinationV1().Leases(s.namespace).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, leases.Items)
	api, err := s.dynamic.Resource(apiServiceResource).Get(ctx, radiusAPIService, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, s.namespace+"/"+ucpAPIServerTrustSecretName, api.GetAnnotations()[injectCAFromSecretAnnotation])
	flags := genericclioptions.NewConfigFlags(false)
	flags.KubeConfig, flags.Namespace = &kubeconfig, &s.namespace
	configuration, err := initHelmConfig(flags)
	require.NoError(t, err)
	recorded, err := impl.Helm.RunHelmGet(configuration, s.release)
	require.NoError(t, err)
	installed, err := impl.CheckRadiusInstall("test")
	require.NoError(t, err)
	require.True(t, installed.RadiusBootstrapPending)
	// The uninstall preflight refuses an unfinished bootstrap without writing, so rad uninstall --purge stops before it
	// deletes environments.
	pendingJournal, _, err := readInitialCertificateJournal(ctx, s)
	require.NoError(t, err)
	require.ErrorContains(t, impl.CheckRadiusUninstall(ctx, options, "test", CertManagerRelease{}), "finish the initial certificate installation")
	checkedJournal, _, err := readInitialCertificateJournal(ctx, s)
	require.NoError(t, err)
	require.Equal(t, pendingJournal.ResourceVersion, checkedJournal.ResourceVersion)
	options.RadiusInstalled, options.Radius.Reinstall, options.RadiusReleaseValues = true, false, recorded.Config
	require.ErrorContains(t, impl.InstallRadius(ctx, options, "test"), "--reinstall")
	options.Radius.Reinstall = true
	require.ErrorContains(t, impl.InstallRadius(ctx, options, "test"), "aggregation deployment has not converged")
	retriedSource, err := s.kube.CoreV1().Secrets(s.namespace).Get(ctx, source.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, source.UID, retriedSource.UID)
	require.Equal(t, source.Data, retriedSource.Data)
}

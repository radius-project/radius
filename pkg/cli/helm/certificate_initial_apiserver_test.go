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
	"crypto/x509"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/yaml"
)

func TestInitialCertificateNativeControllerFixtures(t *testing.T) {
	for _, name := range []string{"radius", "external", "external-workload", "radius-historical"} {
		t.Run(name, func(t *testing.T) { runInitialCertificateNativeFixture(t, name) })
	}
}

func runInitialCertificateNativeFixture(t *testing.T, name string) {
	t.Helper()
	store, config, _, _ := newRotationTestStore(t)
	require.NoError(t, store.dynamic.Resource(apiServiceResource).Delete(t.Context(), radiusAPIService, metav1.DeleteOptions{}))
	installRotationTestCRDs(t, store)
	crds := store.dynamic.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"})
	crd, err := crds.Get(t.Context(), "certificates.cert-manager.io", metav1.GetOptions{})
	require.NoError(t, err)
	versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	require.NoError(t, err)
	version := versions[0].(map[string]any)
	require.NoError(t, unstructured.SetNestedMap(version, map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true},
		"schema", "openAPIV3Schema", "properties", "status"))
	require.NoError(t, unstructured.SetNestedMap(version, map[string]any{}, "subresources", "status"))
	require.NoError(t, unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"))
	_, err = crds.Update(t.Context(), crd, metav1.UpdateOptions{})
	require.NoError(t, err)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:  map[string]*clientcmdapi.Cluster{"fixture": {Server: config.Host, CertificateAuthorityData: config.CAData}},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{"fixture": {ClientCertificateData: config.CertData, ClientKeyData: config.KeyData}},
		Contexts:  map[string]*clientcmdapi.Context{"fixture": {Cluster: "fixture", AuthInfo: "fixture"}}, CurrentContext: "fixture",
	}, kubeconfig))
	t.Setenv("KUBECONFIG", kubeconfig)
	selected, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	provider, _, _ := strings.Cut(name, "-")
	local := *store
	local.namespace = "initial-" + name
	options := NewDefaultClusterOptions()
	options.Radius.Namespace, options.Radius.Timeout = local.namespace, time.Minute
	values := map[string]any{"global": map[string]any{
		"rbac":       map[string]any{"enabled": true, "tls": map[string]any{"provider": provider}},
		"prometheus": map[string]any{"enabled": true, "port": 9090},
	}}
	impl := &Impl{newRotationStore: func(string, string) (*rotationStore, error) { return &local, nil }}
	target, plan, err := impl.prepareCertificateTarget(t.Context(), options, selected, values, "fixture")
	require.NoError(t, err)
	b, err := impl.prepareAggregationBootstrap(t.Context(), options, selected, nil, values, "fixture", plan, target)
	require.NoError(t, err)
	fixtures := map[string]*corev1.Secret{}
	for _, plane := range b.planeNames() {
		name := "radius-apiserver-ca"
		if plane == "internal" {
			name = "radius-ca"
		}
		ca, key, _ := testSigningCA(t, nil, func(c *x509.Certificate) { c.Subject.CommonName = name }, nil, nil)
		secret := caTLSSecret(name, ca, key)
		secret.Namespace, secret.Data[caCertificateKey] = local.namespace, ca
		secret.Annotations = map[string]string{"cert-manager.io/certificate-name": name,
			"cert-manager.io/issuer-name": "radius-selfsigned-bootstrap", "cert-manager.io/issuer-kind": "Issuer",
			"cert-manager.io/issuer-group": "cert-manager.io"}
		fixtures[name] = secret
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	issued := make(chan error, 1)
	// This is an explicit controller fixture using the isolated API server,
	// not evidence of cert-manager issuance, CSI, or workload acceptance.
	go func() {
		issued <- wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(ctx context.Context) (bool, error) {
			for name, secret := range fixtures {
				client := local.dynamic.Resource(rotationCertificateResource).Namespace(local.namespace)
				certificate, err := client.Get(ctx, name, metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					continue
				}
				if err != nil {
					return false, err
				}
				annotations, _, err := unstructured.NestedStringMap(certificate.Object, "spec", "secretTemplate", "annotations")
				if err != nil {
					return false, err
				}
				for key, value := range annotations {
					secret.Annotations[key] = value
				}
				_, err = local.kube.CoreV1().Secrets(local.namespace).Create(ctx, secret, metav1.CreateOptions{})
				if err != nil {
					return false, err
				}
				certificate.Object["status"] = map[string]any{"conditions": []any{map[string]any{
					"type": "Ready", "status": "True", "observedGeneration": certificate.GetGeneration(),
				}}}
				if _, err := client.UpdateStatus(ctx, certificate, metav1.UpdateOptions{}); err != nil {
					return false, err
				}
				delete(fixtures, name)
			}
			return len(fixtures) == 0, nil
		})
	}()
	if name == "radius-historical" {
		checkHistoricalBootstrapRetry(t, &local, kubeconfig)
		require.NoError(t, <-issued)
		return
	}
	if name == "external-workload" {
		checkExternalBootstrapRetry(t, &local, kubeconfig)
		require.NoError(t, <-issued)
		return
	}
	b.applyFixture = func(ctx context.Context) error {
		manifest, err := impl.renderBootstrapChart(ctx, selected, options, b.values, "fixture")
		if err != nil {
			return err
		}
		bundle, err := renderedAggregationTrust(manifest, local.namespace)
		require.Equal(t, b.state.Anchors["aggregation"].CA, bundle)
		require.NoError(t, err)
		changed := copyValues(b.values)
		changed["fixture-change"] = true
		_, err = impl.renderBootstrapChart(ctx, selected, options, changed, "fixture")
		require.ErrorContains(t, err, "recorded values")
		b.state.Phase = "preparing"
		require.NoError(t, b.save(ctx))
		_, err = impl.renderBootstrapChart(ctx, selected, options, b.values, "fixture")
		require.ErrorContains(t, err, "Finish initial certificate public-source publication")
		b.state.Phase = "published"
		err = b.save(ctx)
		return err
	}
	b.verifyFixture = func(ctx context.Context) error { return b.checkMaterial(ctx) }
	runErr := b.run(ctx)
	cancel()
	controllerErr := <-issued
	require.NoError(t, controllerErr)
	require.NoError(t, runErr)
	require.Equal(t, "complete", b.state.Phase)
	source, err := local.kube.CoreV1().Secrets(local.namespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, source.Data, 1)
	for _, changed := range []string{"resourceVersion", "UID"} {
		t.Run("cleanup rejects stale "+changed, func(t *testing.T) {
			stale := source.DeepCopy()
			if changed == "resourceVersion" {
				stale.ResourceVersion = "1"
			} else {
				stale.UID = "another-object"
			}
			require.NoError(t, withIdentityOperation(t.Context(), local.kube, local.namespace, func(operation *identityOperation) error {
				b.operation = operation
				err := b.deleteBootstrapObject(t.Context(), stale, func(options metav1.DeleteOptions) error {
					return local.kube.CoreV1().Secrets(local.namespace).Delete(t.Context(), source.Name, options)
				})
				require.True(t, apierrors.IsConflict(err), "%v", err)
				return nil
			}))
			live, err := local.kube.CoreV1().Secrets(local.namespace).Get(t.Context(), source.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, source, live)
		})
	}
	initialUninstallFixture(t, b, nil)
	uninstall := NewDefaultClusterOptions()
	uninstall.Radius.Namespace, uninstall.Contour.Namespace = local.namespace, local.namespace
	require.NoError(t, impl.UninstallRadius(t.Context(), uninstall, "fixture", CertManagerRelease{}))
	namespace, err := local.kube.CoreV1().Namespaces().Get(t.Context(), local.namespace, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotContains(t, namespace.Annotations, initialCertificateIntent)
	target, plan, err = impl.prepareCertificateTarget(t.Context(), options, selected, values, "fixture")
	require.NoError(t, err)
	fresh, err := impl.prepareAggregationBootstrap(t.Context(), options, selected, nil, values, "fixture", plan, target)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.NoError(t, fresh.checkFresh(t.Context()))
}

// Exercise the command boundary with live lookups, release storage and CRDs. Only
// issuance and dependency discovery are fixtures; no controller runs workloads.
func checkExternalBootstrapRetry(t *testing.T, store *rotationStore, kubeconfig string) {
	t.Helper()
	ctx := t.Context()
	selected := certificateTestChart(t)
	// No worker nodes are present to run readiness hooks.
	selected.Templates = slices.DeleteFunc(selected.Templates, func(f *common.File) bool {
		return strings.HasPrefix(f.Name, "templates/control-plane-readiness/") || strings.HasPrefix(f.Name, "templates/pre-upgrade/")
	})
	selected.Templates = append(selected.Templates, &common.File{Name: "templates/injected-workload.yaml", Data: []byte(`{{ if lookup "v1" "ConfigMap" "default" "inject-volume" }}
apiVersion: v1
kind: Pod
metadata: {name: injected-workload}
spec:
  containers: [{name: app, image: example.invalid/app}]
  volumes: [{name: serving, secret: {secretName: ucp-spiffe}}]
{{ end }}`)})
	archive, err := chartutil.Save(selected, t.TempDir())
	require.NoError(t, err)
	requests := store.kube.CoreV1().ConfigMaps("default")
	inject := func() {
		_, err := requests.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "inject-volume"}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	inject()
	options := NewDefaultClusterOptions()
	options.Contour.Disabled = true
	options.Radius.Namespace = store.namespace
	options.Radius.ChartPath = archive
	options.Radius.Wait = false
	options.Radius.Timeout = time.Minute
	options.Radius.SetArgs = []string{"global.rbac.enabled=true", "global.rbac.tls.provider=external"}
	controller := certManagerController(CertManagerNamespace, CertManagerChartDefaultVersion, "")
	impl := &Impl{Helm: NewHelmClient(), newRotationStore: func(string, string) (*rotationStore, error) { return store, nil }, newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
		k, e := (fakeCertManagerCluster{crd: true, controller: controller}).clients()
		return k, e, nil
	}}
	configuration := newTestHelmConfiguration(t, kubeconfig, store.namespace)
	reject := func() {
		err := impl.InstallRadius(ctx, options, "fixture")
		require.ErrorContains(t, err, "external TLS provider")
		require.ErrorContains(t, err, "dependencies may remain installed")
		require.ErrorContains(t, err, "retry identical install settings")
	}
	reject()
	journal, state, err := readInitialCertificateJournal(ctx, store)
	require.NoError(t, err)
	require.Equal(t, "published", state.Phase)
	require.NotEmpty(t, state.Roots)
	_, err = configuration.Releases.Last(store.release)
	require.ErrorIs(t, err, driver.ErrReleaseNotFound)
	crds := store.dynamic.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"})
	for _, file := range selected.CRDObjects() {
		var crd unstructured.Unstructured
		require.NoError(t, yaml.Unmarshal(file.File.Data, &crd))
		_, err = crds.Get(ctx, crd.GetName(), metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "%s: %v", crd.GetName(), err)
	}
	require.NoError(t, requests.Delete(ctx, "inject-volume", metav1.DeleteOptions{}))
	// The first serving-inventory read reports the missing Deployment rollout, so no wait has to expire. A timeout
	// short enough to expire would also cut off the API reads before that check.
	shortenUCPAPIServiceWait(t)
	require.ErrorContains(t, impl.InstallRadius(ctx, options, "fixture"), "aggregation deployment has not converged")
	recorded, err := impl.Helm.RunHelmGet(configuration, store.release)
	require.NoError(t, err)
	require.Equal(t, 1, recorded.Version)
	// A failed first Helm action has no deployed baseline, but its published
	// bootstrap and transaction-labelled release still authorize an identical retry.
	recorded.Info.Status = releasecommon.StatusFailed
	require.NoError(t, configuration.Releases.Update(recorded))
	recorded, err = impl.Helm.RunHelmGet(configuration, store.release)
	require.NoError(t, err)
	options.RadiusInstalled, options.Radius.Reinstall, options.RadiusReleaseValues = true, true, recorded.Config
	// Reinstall keeps the saved provider when the retry omits it.
	options.Radius.SetArgs = []string{"global.rbac.enabled=true"}
	inject()
	reject()
	after, err := impl.Helm.RunHelmGet(configuration, store.release)
	require.NoError(t, err)
	require.Equal(t, recorded, after)
	resumed, again, err := readInitialCertificateJournal(ctx, store)
	require.NoError(t, err)
	require.Equal(t, journal.UID, resumed.UID)
	require.Equal(t, state.ID, again.ID)
	require.Equal(t, "published", again.Phase)
	require.NoError(t, requests.Delete(ctx, "inject-volume", metav1.DeleteOptions{}))
	require.ErrorContains(t, impl.InstallRadius(ctx, options, "fixture"), "aggregation deployment has not converged")
	retried, err := impl.Helm.RunHelmGet(configuration, store.release)
	require.NoError(t, err)
	require.Equal(t, 2, retried.Version)
	require.Equal(t, releasecommon.StatusDeployed, retried.Info.Status)
	require.Equal(t, state.ID, retried.Labels[initialCertificateIntent])
	provider, _, err := unstructured.NestedString(retried.Config, "global", "rbac", "tls", "provider")
	require.NoError(t, err)
	require.Equal(t, "external", provider)
}

func checkHistoricalBootstrapRetry(t *testing.T, store *rotationStore, kubeconfig string) {
	t.Helper()
	ctx := t.Context()
	selected := certificateTestChart(t)
	// No worker nodes are present to run readiness hooks.
	selected.Templates = slices.DeleteFunc(selected.Templates, func(f *common.File) bool {
		return strings.HasPrefix(f.Name, "templates/control-plane-readiness/") || strings.HasPrefix(f.Name, "templates/pre-upgrade/")
	})
	archive, err := chartutil.Save(selected, t.TempDir())
	require.NoError(t, err)
	options := NewDefaultClusterOptions()
	options.Contour.Disabled = true
	options.Radius.Namespace = store.namespace
	options.Radius.ChartPath = archive
	options.Radius.Wait = false
	options.Radius.Timeout = time.Minute
	options.Radius.SetArgs = []string{"global.rbac.enabled=true", "global.rbac.tls.provider=radius"}
	controller := certManagerController(CertManagerNamespace, CertManagerChartDefaultVersion, "")
	impl := &Impl{Helm: NewHelmClient(), newRotationStore: func(string, string) (*rotationStore, error) { return store, nil }, newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
		k, e := (fakeCertManagerCluster{crd: true, controller: controller}).clients()
		return k, e, nil
	}}
	configuration := newTestHelmConfiguration(t, kubeconfig, store.namespace)
	// As in checkExternalBootstrapRetry, the first serving-inventory read reports that the Deployment has not converged.
	shortenUCPAPIServiceWait(t)
	err = impl.InstallRadius(ctx, options, "fixture")
	require.ErrorContains(t, err, "aggregation deployment has not converged")
	journal, state, err := readInitialCertificateJournal(ctx, store)
	require.NoError(t, err)
	require.Equal(t, "published", state.Phase)
	require.Equal(t, 1, state.Version)
	require.Equal(t, "selfSigned", state.Mode)
	// Seed the publication witness recorded by historical schema-1 installers.
	pin := state.Sources["internal"]
	require.Equal(t, "Secret", pin.Kind)
	cm, err := store.kube.CoreV1().ConfigMaps(store.namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "radius-mtls-ca", Namespace: store.namespace, Labels: map[string]string{helmManagedByLabel: helmManagedByValue}, Annotations: map[string]string{helmReleaseNameAnnotation: store.release, helmReleaseNamespaceAnnotation: store.namespace, initialCertificateIntent: string(journal.UID), "radius.io/certificate-mode": "selfSigned", "helm.sh/resource-policy": "keep"}}, Data: map[string]string{caCertificateKey: string(pin.Bundle)}}, metav1.CreateOptions{})
	require.NoError(t, err)
	pin.Kind, pin.Name, pin.UID, pin.ResourceVersion = "ConfigMap", cm.Name, cm.UID, cm.ResourceVersion
	state.Sources["internal"] = pin
	payload, err := json.Marshal(state)
	require.NoError(t, err)
	journal.Data[rotationJournalKey] = string(payload)
	journal, err = store.kube.CoreV1().ConfigMaps(store.namespace).Update(ctx, journal, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Equal(t, "radius-mtls-ca", state.Sources["internal"].Name)
	recorded, err := impl.Helm.RunHelmGet(configuration, store.release)
	require.NoError(t, err)
	require.Equal(t, 1, recorded.Version)
	require.Equal(t, state.ID, recorded.Labels[initialCertificateIntent])
	actual, err := bootstrapDigest(recorded.Chart)
	require.NoError(t, err)
	require.Equal(t, state.ChartSHA256, actual)
	options.RadiusInstalled, options.RadiusReleaseValues = true, recorded.Config
	require.ErrorContains(t, impl.InstallRadius(ctx, options, "fixture"), "--reinstall")
	options.Radius.Reinstall = true
	err = impl.InstallRadius(ctx, options, "fixture")
	require.ErrorContains(t, err, "aggregation deployment has not converged")
	after, err := impl.Helm.RunHelmGet(configuration, store.release)
	require.NoError(t, err)
	require.Equal(t, 2, after.Version)
	resumed, again, err := readInitialCertificateJournal(ctx, store)
	require.NoError(t, err)
	require.Equal(t, journal.UID, resumed.UID)
	require.Equal(t, state.Sources["internal"], again.Sources["internal"])
	objects, err := parsePendingProbeManifest(after.Manifest)
	require.NoError(t, err)
	found := false
	for _, object := range objects {
		if object.GetKind() != "Deployment" || object.GetName() != "ucp" {
			continue
		}
		volumes, _, err := unstructured.NestedSlice(object.Object, "spec", "template", "spec", "volumes")
		require.NoError(t, err)
		for _, item := range volumes {
			v := item.(map[string]any)
			name, _, err := unstructured.NestedString(v, "secret", "secretName")
			require.NoError(t, err)
			if name == "radius-ca" {
				found = true
			}
		}
	}
	require.True(t, found, "baseline control: committed revision 2 UCP Deployment uses the signer Secret (journal witness is distinct)")
	t.Log("selfSigned/radius, initial journal v1 published, internal ConfigMap/radius-mtls-ca; labeled Helm revision 1; ordinary retry refused; identical --reinstall applied revision 2; journal and source identity unchanged; no serving convergence")
}

func parsePendingProbeManifest(manifest string) ([]unstructured.Unstructured, error) {
	var result []unstructured.Unstructured
	for _, doc := range strings.Split(manifest, "\n---\n") {
		var obj unstructured.Unstructured
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			return nil, err
		}
		result = append(result, obj)
	}
	return result, nil
}

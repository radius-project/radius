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
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	helm "helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	kubefakehelm "helm.sh/helm/v4/pkg/kube/fake"
	"helm.sh/helm/v4/pkg/release"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/cli/output"
)

var (
	stagedCertificatesResource = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}
	stagedIssuersResource      = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "issuers"}
)

// stageCluster is a cluster where UCP serves a certificate from the Helm-generated ucp-ca, and where cert-manager
// issues radius-apiserver-ca when its Certificate is created, if issueCA is set.
type stageCluster struct {
	kube        *kubefake.Clientset
	dynamic     *dynamicfake.FakeDynamicClient
	ucpCA       testCA
	apiServerCA testCA
	issueCA     bool
	prepare     func()
}

func newStageCluster(t *testing.T, apiService *unstructured.Unstructured, issueCA bool) *stageCluster {
	t.Helper()
	c := &stageCluster{
		kube:        kubefake.NewSimpleClientset(),
		ucpCA:       newTestCA(t, "ucp-ca"),
		apiServerCA: newTestCA(t, "radius-apiserver-ca"),
		issueCA:     issueCA,
	}
	var revision atomic.Uint64
	stamp := func(object runtime.Object, resource string) {
		metadata, err := meta.Accessor(object)
		require.NoError(t, err)
		version := fmt.Sprint(revision.Add(1))
		if metadata.GetUID() == "" {
			metadata.SetUID(types.UID("fixture-" + resource + "-" + metadata.GetName() + "-" + version))
		}
		metadata.SetResourceVersion(version)
		if resource == "apiservices" || resource == "deployments" {
			labels := metadata.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels[helmManagedByLabel] = helmManagedByValue
			metadata.SetLabels(labels)
			annotations := metadata.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			// Keep an ownership annotation that a test set, such as a foreign release namespace.
			if _, ok := annotations[helmReleaseNameAnnotation]; !ok {
				annotations[helmReleaseNameAnnotation] = radiusReleaseName
			}
			if _, ok := annotations[helmReleaseNamespaceAnnotation]; !ok {
				annotations[helmReleaseNamespaceAnnotation] = RadiusSystemNamespace
			}
			metadata.SetAnnotations(annotations)
		}
	}
	require.NoError(t, c.kube.Tracker().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: RadiusSystemNamespace, UID: "fixture-namespace", ResourceVersion: "1",
	}}))
	// The provider record of the installed release, which an upgrade's chart requires.
	require.NoError(t, c.kube.Tracker().Add(stageProviderRecord("radius")))
	objects := []runtime.Object{}
	if apiService != nil {
		stamp(apiService, "apiservices")
		objects = append(objects, apiService)
	}
	c.dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		apiServicesResource:               "APIServiceList",
		stagedCertificatesResource:        "CertificateList",
		stagedIssuersResource:             "IssuerList",
		certManagerClusterIssuersResource: "ClusterIssuerList",
	}, objects...)
	c.prepare = func() {
		object, err := c.dynamic.Tracker().Get(apiServicesResource, "", ucpAPIServiceName)
		if apierrors.IsNotFound(err) {
			return
		}
		require.NoError(t, err)
		metadata, err := meta.Accessor(object)
		require.NoError(t, err)
		if metadata.GetUID() == "" {
			stamp(object, "apiservices")
			require.NoError(t, c.dynamic.Tracker().Update(apiServicesResource, object, ""))
		}
	}
	stampMutation := func(action clienttesting.Action) (bool, runtime.Object, error) {
		if write, ok := action.(interface{ GetObject() runtime.Object }); ok {
			stamp(write.GetObject(), action.GetResource().Resource)
		}
		return false, nil, nil
	}
	c.kube.PrependReactor("*", "*", stampMutation)
	c.dynamic.PrependReactor("*", "*", stampMutation)
	issue := func(action clienttesting.Action) (bool, runtime.Object, error) {
		// UpdateAction has the same method set as CreateAction, so this matches both verbs.
		name := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).GetName()
		if name == ucpAPIServerCASecretName && c.issueCA {
			c.issueAPIServerCA(t)
		}
		return false, nil, nil
	}
	c.dynamic.PrependReactor("create", "certificates", issue)
	c.dynamic.PrependReactor("update", "certificates", issue)
	return c
}

func stageProviderRecord(provider string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "ucp-config", Namespace: RadiusSystemNamespace, UID: "fixture-ucp-config", ResourceVersion: "1",
		Labels: map[string]string{helmManagedByLabel: helmManagedByValue},
		Annotations: map[string]string{helmReleaseNameAnnotation: radiusReleaseName,
			helmReleaseNamespaceAnnotation: RadiusSystemNamespace, "radius.io/tls-provider": provider},
	}}
}

// offAPIService is the UCP APIService that a chart with authorization off renders: its caBundle holds ucp-ca, and
// the ca.crt of ucp-cert also holds the leaf, which rad must not trust.
func (c *stageCluster) offAPIService(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	bundle := append(append([]byte{}, c.ucpCA.pem...), issueUCPCertificate(t, c.ucpCA)...)
	return ucpAPIService(base64.StdEncoding.EncodeToString(bundle), "True", "Passed")
}

func (c *stageCluster) issueAPIServerCA(t *testing.T) {
	t.Helper()
	_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), apiServerCASecret(c.apiServerCA), metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}
}

// offAPIServiceVariants are the APIServices an upgrade or rollback to authorization on can find while UCP serves a
// certificate from ucp-ca. After an earlier on→off cycle that stopped before ReconcileUCPOffAPIServerTrust, or that an
// older rad ran, Helm's off release keeps the inject-ca-from-secret annotation rad set, and cainjector may already have
// merged the leftover radius-apiserver-ca into the bundle.
var offAPIServiceVariants = []string{"off", "stale annotation, ucp-ca only", "stale annotation, leftover CA merged"}

func (c *stageCluster) addOffAPIService(t *testing.T, variant string) {
	t.Helper()
	apiService := c.offAPIService(t)
	switch variant {
	case "stale annotation, ucp-ca only":
		setAnnotation(apiService, injectCAFromSecretAnnotation, ucpAPIServerCASource(RadiusSystemNamespace))
	case "stale annotation, leftover CA merged":
		setAnnotation(apiService, injectCAFromSecretAnnotation, ucpAPIServerCASource(RadiusSystemNamespace))
		bundle := append(append([]byte{}, c.ucpCA.pem...), c.apiServerCA.pem...)
		require.NoError(t, unstructured.SetNestedField(apiService.Object, base64.StdEncoding.EncodeToString(bundle), "spec", "caBundle"))
		// cert-manager keeps the Secret after the off release removes its Certificate.
		c.issueAPIServerCA(t)
	}
	require.NoError(t, c.dynamic.Tracker().Add(apiService))
}

// cainjectorCASource makes the APIService look like one cert-manager already maintains from radius-apiserver-ca.
func (c *stageCluster) cainjectorAPIService() *unstructured.Unstructured {
	apiService := ucpAPIService(base64.StdEncoding.EncodeToString(c.apiServerCA.pem), "True", "Passed")
	setAnnotation(apiService, injectCAFromSecretAnnotation, RadiusSystemNamespace+"/"+ucpAPIServerCASecretName)
	return apiService
}

func (c *stageCluster) impl(client HelmClient) *Impl {
	c.prepare()
	return &Impl{
		Helm:           client,
		logger:         func(string, ...any) {},
		contourCluster: &fakeContourCluster{capabilities: capabilitiesWith()},
		newRotationStore: func(string, string) (*rotationStore, error) {
			return &rotationStore{kube: c.kube, dynamic: c.dynamic, namespace: RadiusSystemNamespace, release: radiusReleaseName, now: time.Now}, nil
		},
		newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
			kubeClient, apiextClient := fakeCertManagerCluster{crd: true, controller: certManagerController(CertManagerNamespace, CertManagerChartDefaultVersion, "")}.clients()
			return kubeClient, apiextClient, nil
		},
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return c.dynamic, nil },
		newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return c.kube, nil },
		// Serving here is simulated by the fixture's rollout and certificate
		// checks. Exact-Pod TLS observation has separate tests.
		observeUCPOffServing: func(ctx context.Context, _, namespace string, kube kubernetes.Interface) error {
			secret, err := kube.CoreV1().Secrets(namespace).Get(ctx, ucpOffCertificateSecretName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			cas, err := caCertificates(secret.Data[caCertificateKey])
			if err != nil || len(cas) == 0 {
				return fmt.Errorf("fixture Off CA missing: %v", err)
			}
			leaf, problem, err := ucpServingCertificate(ctx, kube, namespace, ucpOffCertificateSecretName, "fixture Off CA", cas[0])
			if err != nil {
				return err
			}
			if leaf == nil {
				return errors.New(problem)
			}
			return nil
		},
	}
}

// certManagerWrites returns the create, update and patch requests rad sent for cert-manager objects.
func (c *stageCluster) certManagerWrites() []string {
	writes := []string{}
	for _, action := range c.dynamic.Actions() {
		if action.GetResource().Group != "cert-manager.io" || action.GetVerb() == "get" || action.GetVerb() == "list" || action.GetVerb() == "watch" {
			continue
		}
		writes = append(writes, action.GetVerb()+" "+action.GetResource().Resource)
	}
	return writes
}

func (c *stageCluster) requireNotStaged(t *testing.T) {
	t.Helper()
	require.Empty(t, c.certManagerWrites(), "rad must not stage cert-manager objects")
	requireNoTrustSecret(t, c.kube)
}

func loadStageTestChart(t *testing.T) *chart.Chart {
	t.Helper()
	c, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	c.Files = slices.DeleteFunc(c.Files, func(file *common.File) bool {
		return strings.HasPrefix(file.Name, "crds/")
	})
	return c
}

// renderStageTestManifest renders the Radius chart with values as a fresh install does.
func renderStageTestManifest(t *testing.T, values map[string]any) string {
	t.Helper()
	install := helm.NewInstall(newTestRenderConfiguration(capabilitiesWith()))
	install.DryRunStrategy = helm.DryRunServer
	install.ReleaseName = "radius"
	install.Namespace = RadiusSystemNamespace
	rendered, err := install.RunWithContext(t.Context(), loadStageTestChart(t), values)
	require.NoError(t, err)
	accessor, err := release.NewAccessor(rendered)
	require.NoError(t, err)
	return accessor.Manifest()
}

var authzOnValues = map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true}}}

var authzDryRunValues = map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": true}}}

// onUCP makes the cluster look like Radius with authorization on: cert-manager issued radius-apiserver-ca and
// ucp-cert into ucp-apiserver-tls, which the ucp Deployment mounts, and cainjector maintains the APIService.
func (c *stageCluster) onUCP(t *testing.T) {
	t.Helper()
	c.issueAPIServerCA(t)
	secrets := c.kube.CoreV1().Secrets(RadiusSystemNamespace)
	_, err := secrets.Create(t.Context(), apiServerTLSSecret(t, c.apiServerCA), metav1.CreateOptions{})
	require.NoError(t, err)
	deployment := ucpDeployment(true)
	deployment.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: ucpCertificateVolumeName,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: ucpAPIServerTLSSecretName}}}}
	_, err = c.kube.AppsV1().Deployments(RadiusSystemNamespace).Create(t.Context(), deployment, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.dynamic.Tracker().Add(c.cainjectorAPIService()))
}

// servedLeaf returns the certificate UCP serves from the Secret that the ucp Deployment mounts.
func (c *stageCluster) servedLeaf(t *testing.T) *x509.Certificate {
	t.Helper()
	deployment, err := c.kube.AppsV1().Deployments(RadiusSystemNamespace).Get(t.Context(), "ucp", metav1.GetOptions{})
	require.NoError(t, err)
	name := ""
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.Name == ucpCertificateVolumeName && volume.Secret != nil {
			name = volume.Secret.SecretName
		}
	}
	secret, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err, "the ucp Deployment mounts Secret %q", name)
	leaf, err := firstCertificate(secret.Data[corev1.TLSCertKey])
	require.NoError(t, err)
	return leaf
}

// requireTrusts checks that the APIService caBundle verifies leaf as UCP's serving certificate.
func (c *stageCluster) requireTrusts(t *testing.T, leaf *x509.Certificate, who string) {
	t.Helper()
	apiService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	encoded, _, _ := unstructured.NestedString(apiService.Object, "spec", "caBundle")
	bundle, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	for _, ca := range testCACertificates(t, bundle) {
		roots.AddCert(ca)
	}
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "ucp." + RadiusSystemNamespace + ".svc", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	require.NoError(t, err, "the API server must trust the certificate %s serve (issuer %s), but its caBundle holds %v",
		who, leaf.Issuer.CommonName, apiServiceCABundle(t, c.dynamic))
}

// helmAppliesOff does what Helm does when it applies a release with authorization off: it writes Secret ucp-cert and
// sets the APIService caBundle to the CA of that Secret, and then the ucp Deployment rolls out with ucp-cert mounted.
// As live, Helm cannot remove the inject-ca-from-secret annotation that rad set, so cainjector keeps merging the CA of
// the annotated Secret, while it exists, into the caBundle. target is the ucp-cert Secret and caBundle that a rollback
// applies from the target revision; for an upgrade it is nil and, as the chart does, Helm keeps a live ucp-cert or generates ucp-ca. It checks
// that the API server trusts the certificate UCP serves before and after the rollout.
func (c *stageCluster) helmAppliesOff(t *testing.T, target *corev1.Secret, caBundle []byte) {
	t.Helper()
	before := c.servedLeaf(t)
	secrets := c.kube.CoreV1().Secrets(RadiusSystemNamespace)
	switch existing, err := secrets.Get(t.Context(), ucpOffCertificateSecretName, metav1.GetOptions{}); {
	case target != nil && err == nil:
		existing.Data = target.Data
		_, err = secrets.Update(t.Context(), existing, metav1.UpdateOptions{})
		require.NoError(t, err)
	case target != nil:
		created := target.DeepCopy()
		setHelmOwnership(&created.ObjectMeta, "radius", RadiusSystemNamespace)
		_, err = secrets.Create(t.Context(), created, metav1.CreateOptions{})
		require.NoError(t, err)
	case err == nil:
		caBundle = existing.Data[caCertificateKey]
	default:
		require.True(t, apierrors.IsNotFound(err))
		_, err = secrets.Create(t.Context(), helmUCPOffCertificateSecret(issueUCPCertificate(t, c.ucpCA), c.ucpCA.pem), metav1.CreateOptions{})
		require.NoError(t, err)
		caBundle = c.ucpCA.pem
	}
	apiService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(apiService.Object, base64.StdEncoding.EncodeToString(c.cainjectorMerges(t, apiService, caBundle)), "spec", "caBundle"))
	_, err = c.dynamic.Resource(apiServicesResource).Update(t.Context(), apiService, metav1.UpdateOptions{})
	require.NoError(t, err)
	c.requireTrusts(t, before, "the running UCP pods")

	deployments := c.kube.AppsV1().Deployments(RadiusSystemNamespace)
	deployment, err := deployments.Get(t.Context(), "ucp", metav1.GetOptions{})
	require.NoError(t, err)
	deployment.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: ucpCertificateVolumeName,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: ucpOffCertificateSecretName}}}}
	_, err = deployments.Update(t.Context(), deployment, metav1.UpdateOptions{})
	require.NoError(t, err)
	c.requireTrusts(t, c.servedLeaf(t), "the UCP pods Helm rolls out")
}

// cainjectorMerges returns bundle with the ca.crt of the Secret that the inject-ca-from-secret annotation of
// apiService names, as cainjector leaves the caBundle after Helm applies bundle, when that Secret exists.
func (c *stageCluster) cainjectorMerges(t *testing.T, apiService *unstructured.Unstructured, bundle []byte) []byte {
	t.Helper()
	source := apiService.GetAnnotations()[injectCAFromSecretAnnotation]
	if source == "" {
		return bundle
	}
	namespace, name, _ := strings.Cut(source, "/")
	secret, err := c.kube.CoreV1().Secrets(namespace).Get(t.Context(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return bundle
	}
	require.NoError(t, err)
	return encodeCertificates(unionCertificates(testCACertificates(t, bundle), testCACertificates(t, secret.Data[caCertificateKey])))
}

// requireOffTrust checks the state rad leaves after authorization turns off: the APIService has none of the
// cert-manager inject annotations and its caBundle holds only the CA in Secret ucp-cert, which UCP serves, and the
// Secrets of the radius-apiserver-ca chain that only authorization on uses are gone.
func (c *stageCluster) requireOffTrust(t *testing.T) {
	t.Helper()
	apiService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	for _, annotation := range []string{"cert-manager.io/inject-ca-from", injectCAFromSecretAnnotation, "cert-manager.io/inject-apiserver-ca"} {
		require.NotContains(t, apiService.GetAnnotations(), annotation, "rad must remove %s once authorization is off", annotation)
	}
	offCertificate, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpOffCertificateSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, pemSubjects(t, encodeCertificates(testCACertificates(t, offCertificate.Data[caCertificateKey]))), apiServiceCABundle(t, c.dynamic),
		"the caBundle must hold only the CA of Secret %s", ucpOffCertificateSecretName)
	c.requireTrusts(t, c.servedLeaf(t), "UCP")
	for _, name := range []string{ucpAPIServerCASecretName, ucpAPIServerTLSSecretName, ucpAPIServerTrustSecretName} {
		_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), name, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "Secret %s must be removed once authorization is off, got %v", name, err)
	}
}

// stagedOffCertificate returns Secret ucp-cert as rad left it before Helm, or nil.
func (c *stageCluster) stagedOffCertificate(t *testing.T) *corev1.Secret {
	t.Helper()
	secret, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpOffCertificateSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return secret
}

// requireStagedOffCertificate checks that rad applied Secret ucp-cert before Helm, owned by the Radius release so Helm
// adopts it, and that its certificate is valid for UCP.
func requireStagedOffCertificate(t *testing.T, secret *corev1.Secret) {
	t.Helper()
	require.NotNil(t, secret, "rad must apply Secret %s before Helm turns authorization off", ucpOffCertificateSecretName)
	require.Equal(t, "Helm", secret.Labels["app.kubernetes.io/managed-by"])
	require.Equal(t, "radius", secret.Annotations["meta.helm.sh/release-name"])
	require.Equal(t, RadiusSystemNamespace, secret.Annotations["meta.helm.sh/release-namespace"])
	leaf, err := firstCertificate(secret.Data[corev1.TLSCertKey])
	require.NoError(t, err)
	cas := testCACertificates(t, secret.Data[caCertificateKey])
	require.Len(t, cas, 1)
	require.True(t, verifiesUCPCertificate(leaf, nil, cas[0], RadiusSystemNamespace))
}

// renderedOffCertificate returns Secret ucp-cert and the APIService caBundle in a manifest with authorization off.
func renderedOffCertificate(t *testing.T, manifest string) (*corev1.Secret, []byte) {
	t.Helper()
	var secret *corev1.Secret
	var caBundle []byte
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		object := &unstructured.Unstructured{}
		err := decoder.Decode(&object.Object)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		switch {
		case object.GetKind() == "Secret" && object.GetName() == ucpOffCertificateSecretName:
			secret = &corev1.Secret{}
			require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, secret))
		case object.GetKind() == "APIService":
			encoded, _, _ := unstructured.NestedString(object.Object, "spec", "caBundle")
			var err error
			caBundle, err = base64.StdEncoding.DecodeString(encoded)
			require.NoError(t, err)
		}
	}
	require.NotNil(t, secret)
	require.NotEmpty(t, caBundle)
	return secret, caBundle
}

// stageUpgrade is rad upgrade kubernetes, or rad install kubernetes --reinstall, from a deployed release with values
// deployed, with Helm storage in memory.
type stageUpgrade struct {
	defaultEnabled bool
	configuration  *helm.Configuration
	helmClient     HelmClient
	command        string
}

func newStageUpgrade(t *testing.T, deployed map[string]any, command string) *stageUpgrade {
	t.Helper()
	u := &stageUpgrade{
		configuration: &helm.Configuration{
			Releases:     storage.Init(driver.NewMemory()),
			KubeClient:   &kubefakehelm.PrintingKubeClient{Out: io.Discard},
			Capabilities: capabilitiesWith(),
		},
		helmClient: NewHelmClient(),
		command:    command,
	}
	if deployed != nil {
		_, err := u.helmClient.RunHelmInstall(u.configuration, loadStageTestChart(t), deployed, "radius", RadiusSystemNamespace, false, DefaultInstallTimeout, nil)
		require.NoError(t, err)
	}
	return u
}

// mock returns a Helm client that reads Radius from the in-memory storage and installs csi-driver-spiffe. It
// expects upgrades times Radius upgrades (installs for a fresh install) and calls beforeHelm before each.
func (u *stageUpgrade) mock(t *testing.T, upgrades int, beforeHelm func()) *MockHelmClient {
	t.Helper()
	client := NewMockHelmClient(gomock.NewController(t))
	client.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().
		DoAndReturn(func(_ *helm.Configuration, name string) (*releasev1.Release, error) {
			return u.helmClient.RunHelmGet(u.configuration, name)
		})
	client.EXPECT().RunHelmHistory(gomock.Any(), gomock.Any()).AnyTimes().
		DoAndReturn(func(_ *helm.Configuration, name string) ([]*releasev1.Release, error) {
			return u.helmClient.RunHelmHistory(u.configuration, name)
		})
	client.EXPECT().LoadChart(gomock.Any()).AnyTimes().
		DoAndReturn(func(string) (*chart.Chart, error) {
			chart := loadStageTestChart(t)
			if u.defaultEnabled {
				setValue(chart.Values, true, "global", "rbac", "enabled")
			}
			return chart, nil
		})
	if u.command == "install" {
		client.EXPECT().RunHelmInstall(gomock.Any(), gomock.Any(), gomock.Any(), "radius", RadiusSystemNamespace, gomock.Any(), gomock.Any(), gomock.Any()).Times(upgrades).
			DoAndReturn(func(_ *helm.Configuration, c *chart.Chart, vals map[string]any, name, namespace string, _ bool, timeout time.Duration, labels map[string]string) (*releasev1.Release, error) {
				beforeHelm()
				return u.helmClient.RunHelmInstall(u.configuration, c, vals, name, namespace, false, timeout, labels)
			})
		return client
	}
	client.EXPECT().MigrateControllerStrategy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "radius", RadiusSystemNamespace, gomock.Any()).AnyTimes().Return(nil)
	client.EXPECT().RunHelmUpgrade(gomock.Any(), gomock.Any(), gomock.Any(), "radius", gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(upgrades).
		DoAndReturn(func(_ *helm.Configuration, c *chart.Chart, vals map[string]any, name, namespace string, _ bool, reuse bool, timeout time.Duration) (*releasev1.Release, error) {
			beforeHelm()
			return u.helmClient.RunHelmUpgrade(u.configuration, c, vals, name, namespace, false, reuse, timeout)
		})
	return client
}

func (u *stageUpgrade) run(t *testing.T, impl *Impl, setArgs []string) error {
	t.Helper()
	state, err := impl.CheckRadiusInstall("test-context")
	require.NoError(t, err)
	options := NewDefaultClusterOptions()
	options.Radius.ChartPath = "chart"
	options.Radius.SetArgs = setArgs
	options.Contour.Disabled = true
	options.RadiusReleaseValues = state.RadiusValues
	options.RadiusReleaseChart = state.RadiusChart
	options.RadiusInstalled = state.RadiusInstalled
	switch u.command {
	case "upgrade":
		return impl.UpgradeRadius(t.Context(), options, "test-context")
	case "upgrade --reset-values":
		options.ResetValues = true
		return impl.UpgradeRadius(t.Context(), options, "test-context")
	case "install --reinstall":
		options.Radius.Reinstall = true
		return impl.InstallRadius(t.Context(), options, "test-context")
	default:
		return impl.InstallRadius(t.Context(), options, "test-context")
	}
}

func Test_ControllerMigrationFailurePreventsUCPTrustStaging(t *testing.T) {
	for _, command := range []string{"upgrade", "upgrade --reset-values", "install --reinstall"} {
		t.Run(command, func(t *testing.T) {
			client := NewMockHelmClient(gomock.NewController(t))
			client.EXPECT().LoadChart("chart").Return(loadStageTestChart(t), nil)
			client.EXPECT().RunHelmGet(gomock.Any(), NewDefaultClusterOptions().CertManager.ReleaseName).Return(nil, driver.ErrReleaseNotFound)
			failure := errors.New("controller migration denied")
			client.EXPECT().MigrateControllerStrategy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
				"radius", RadiusSystemNamespace, command != "upgrade --reset-values").Return(failure)

			c := newStageCluster(t, nil, true)
			impl := c.impl(client)
			options := NewDefaultClusterOptions()
			options.Contour.Disabled = true
			options.Radius.ChartPath = "chart"
			options.Radius.SetArgs = []string{"global.rbac.enabled=true"}
			options.ResetValues = command == "upgrade --reset-values"
			options.RadiusInstalled = true
			options.RadiusReleaseValues = authzOnValues
			expectRadiusBaseline(t, client, options)
			var err error
			if command == "install --reinstall" {
				options.Radius.Reinstall = true
				err = impl.InstallRadius(t.Context(), options, "test-context")
			} else {
				err = impl.UpgradeRadius(t.Context(), options, "test-context")
			}
			require.ErrorIs(t, err, failure)
			requireOnlyCertificateGuardReads(t, c)
		})
	}
}

func Test_UpgradeRadius_BlocksLegacyAggregationMigrationBeforeWrites(t *testing.T) {
	for _, command := range []string{"upgrade", "install --reinstall"} {
		for _, variant := range offAPIServiceVariants {
			t.Run(command+"/"+variant, func(t *testing.T) {
				shortenUCPAPIServiceWait(t)
				u := newStageUpgrade(t, map[string]any{}, command)
				c := newStageCluster(t, nil, true)
				c.addOffAPIService(t, variant)

				helmCalls := 0
				client := u.mock(t, 0, func() {
					helmCalls++
				})

				impl := c.impl(client)
				before, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
				require.NoError(t, err)
				requireEnableFromOffRefused(t, u.run(t, impl, []string{"global.rbac.enabled=true"}))
				require.Zero(t, helmCalls)
				c.requireNotStaged(t)
				after, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, before, after)
				requireNoTrustSecret(t, c.kube)
			})
		}
	}

	// When an upgrade turns authorization off, rad stages Secret ucp-cert and moves UCP onto it while the API server
	// trusts both radius-apiserver-ca and ucp-ca, so the ucp-ca caBundle that Helm then applies matches what UCP serves.
	// With --reset-values rad drops the stored values, but the deployed release still has authorization on.
	for _, command := range []string{"upgrade", "upgrade --reset-values", "install --reinstall"} {
		for name, deployed := range map[string]map[string]any{"enforce": authzOnValues, "dryRun": authzDryRunValues} {
			t.Run(command+"/"+name+" to off", func(t *testing.T) {
				shortenUCPAPIServiceWait(t)
				u := newStageUpgrade(t, deployed, command)
				c := newStageCluster(t, nil, true)
				c.onUCP(t)

				helmCalls := 0
				client := u.mock(t, 1, func() {
					helmCalls++
					staged := c.stagedOffCertificate(t)
					c.helmAppliesOff(t, nil, nil)
					requireStagedOffCertificate(t, staged)
				})

				require.NoError(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=false", "global.rbac.dryRun=false"}))
				require.Equal(t, 1, helmCalls)
				require.Equal(t, []string{"ucp-ca"}, apiServiceCABundle(t, c.dynamic))
				c.requireOffTrust(t)
			})
		}
	}
}

func Test_UpgradeRadius_RequiresIndependentPublicSource(t *testing.T) {
	t.Run("on to on", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		u := newStageUpgrade(t, authzOnValues, "upgrade")
		c := newStageCluster(t, nil, true)
		c.issueAPIServerCA(t)
		require.NoError(t, c.dynamic.Tracker().Add(c.cainjectorAPIService()))
		client := u.mock(t, 0, func() { t.Fatal("missing public source must stop Helm") })

		require.ErrorIs(t, u.run(t, c.impl(client), nil), errCertificateObserverUnavailable)
		c.requireNotStaged(t)
	})

	t.Run("retry before first injection", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		u := newStageUpgrade(t, authzOnValues, "install --reinstall")
		c := newStageCluster(t, ucpAPIService("", "", ""), true)
		client := u.mock(t, 0, func() { t.Fatal("missing observation must stop Helm") })
		require.ErrorIs(t, u.run(t, c.impl(client), nil), errCertificateObserverUnavailable)
		c.requireNotStaged(t)
	})
}

// Without --reinstall, rad install leaves an installed release unchanged, so the authorization mode in the values it
// was given does not take effect: rad must not stage, wait for, or reconcile a CA the release does not use.
func Test_InstallRadius_InstalledReleaseKeepsAuthzMode(t *testing.T) {
	t.Run("off release with authorization on values", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		u := newStageUpgrade(t, map[string]any{}, "install")
		c := newStageCluster(t, nil, true)
		apiService := c.offAPIService(t)
		require.NoError(t, c.dynamic.Tracker().Add(apiService))

		impl := c.impl(u.mock(t, 0, func() {}))
		apiService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, u.run(t, impl, []string{"global.rbac.enabled=true"}))
		require.Empty(t, c.clusterWrites())
		live, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, apiService.Object, live.Object)
	})

	t.Run("on release with authorization off values", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		u := newStageUpgrade(t, authzOnValues, "install")
		c := newStageCluster(t, nil, true)
		c.onUCP(t)
		// A ucp-cert Secret left from an earlier release with authorization off.
		_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(),
			tlsSecret(ucpOffCertificateSecretName, issueUCPCertificate(t, c.ucpCA), c.ucpCA.pem), metav1.CreateOptions{})
		require.NoError(t, err)
		writes := len(c.clusterWrites())

		require.NoError(t, u.run(t, c.impl(u.mock(t, 0, func() {})), []string{"global.rbac.enabled=false", "global.rbac.dryRun=false"}))
		require.Empty(t, c.clusterWrites()[writes:])
		require.Equal(t, RadiusSystemNamespace+"/"+ucpAPIServerCASecretName, apiServiceCASource(t, c.dynamic))
		require.Equal(t, []string{"radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
	})
}

// (e): when cert-manager does not issue radius-apiserver-ca in time, rad stops before Helm, so UCP keeps serving
// ucp-cert from ucp-ca, which the API server still trusts. Running the command again after cert-manager issues the CA
// finishes the stage and the upgrade.
func Test_UpgradeRadius_LateIssuanceDoesNotAuthorizeMigration(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	u := newStageUpgrade(t, map[string]any{}, "upgrade")
	c := newStageCluster(t, nil, false)
	offAPIService := c.offAPIService(t)
	require.NoError(t, c.dynamic.Tracker().Add(offAPIService))

	err := u.run(t, c.impl(u.mock(t, 0, func() {})), []string{"global.rbac.enabled=true"})
	require.ErrorIs(t, err, errCertificateObserverUnavailable)
	apiService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, offAPIService.Object["spec"], apiService.Object["spec"], "the API server must keep trusting the CA UCP serves")
	deployed, err := u.helmClient.RunHelmGet(u.configuration, "radius")
	require.NoError(t, err)
	require.Equal(t, 1, deployed.Version, "rad must not call Helm")

	// Issuance alone is not public-source staging or process acknowledgment.
	c.issueCA = true
	c.issueAPIServerCA(t)
	helmCalls := 0
	client := u.mock(t, 0, func() {
		helmCalls++
	})
	require.ErrorIs(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=true"}), errCertificateObserverUnavailable)
	require.Zero(t, helmCalls)
	c.requireNotStaged(t)
}

// Even Off-to-Off must exclude retained lifecycle intent before Helm, but it does
// not need to render a certificate transition.
func Test_StageUCPAPIServerCA_OffToOffChecksLifecycle(t *testing.T) {
	impl := &Impl{newUCPAPIServerTrustClient: func(string) (kubernetes.Interface, error) { return nil, errors.New("no cluster") }}
	render := func(context.Context) (string, bool, error) {
		t.Fatal("rad must not render the chart")
		return "", false, nil
	}
	require.ErrorContains(t, impl.stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, "radius", authz.ModeOff, authz.ModeOff, render), "no cluster")
	for _, deployed := range []authz.Mode{authz.ModeEnforce, authz.ModeDryRun} {
		require.ErrorContains(t, impl.stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, "radius", deployed, authz.ModeOff, render), "no cluster")
	}
}

// An earlier switch to authorization off that stopped after Helm, or ran an older rad, leaves the inject annotation and
// the radius-apiserver-ca chain behind. Running the command again with authorization off removes them.
func Test_UpgradeRadius_OffToOffRemovesLeftoverTrust(t *testing.T) {
	for _, command := range []string{"upgrade", "install --reinstall"} {
		t.Run(command, func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			u := newStageUpgrade(t, map[string]any{}, command)
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			c.helmAppliesOff(t, nil, nil)
			require.Equal(t, []string{"ucp-ca", "radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))

			client := u.mock(t, 1, func() { c.helmAppliesOff(t, nil, nil) })
			require.NoError(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=false"}))
			c.requireOffTrust(t)
		})
	}
}

// setUCPRolledOut sets the status of the ucp Deployment to one that has, or has not, finished rolling out.
func (c *stageCluster) setUCPRolledOut(t *testing.T, rolledOut bool) {
	t.Helper()
	deployments := c.kube.AppsV1().Deployments(RadiusSystemNamespace)
	deployment, err := deployments.Get(t.Context(), "ucp", metav1.GetOptions{})
	require.NoError(t, err)
	deployment.Status = ucpDeployment(rolledOut).Status
	_, err = deployments.UpdateStatus(t.Context(), deployment, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func Test_UpgradeRadius_StageUCPOffCertificateTimeout(t *testing.T) {
	expireUCPAPIServiceWait(t)
	u := newStageUpgrade(t, authzOnValues, "upgrade")
	c := newStageCluster(t, nil, true)
	c.onUCP(t)
	c.setUCPRolledOut(t, false)
	off := []string{"global.rbac.enabled=false", "global.rbac.dryRun=false"}

	err := u.run(t, c.impl(u.mock(t, 0, func() {})), off)
	require.ErrorContains(t, err, "UCP does not serve the certificate in Secret ucp-cert")
	require.ErrorContains(t, err, `kubectl --context "test-context" -n radius-system rollout status deployment/ucp`)
	require.Equal(t, []string{"radius-apiserver-ca", "ucp-ca"}, apiServiceCABundle(t, c.dynamic), "the API server must trust both CAs while pods move")
	// A non-merging cainjector reconciles again after the installer stops.
	api, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	if ref := api.GetAnnotations()[injectCAFromSecretAnnotation]; ref != "" {
		ns, name, _ := strings.Cut(ref, "/")
		source, err := c.kube.CoreV1().Secrets(ns).Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, unstructured.SetNestedField(api.Object, base64.StdEncoding.EncodeToString(source.Data[caCertificateKey]), "spec", "caBundle"))
		_, err = c.dynamic.Resource(apiServicesResource).Update(t.Context(), api, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	c.requireTrusts(t, c.servedLeaf(t), "the Off leaf after a replacing injector reconciles")
	deployed, err := u.helmClient.RunHelmGet(u.configuration, "radius")
	require.NoError(t, err)
	require.Equal(t, 1, deployed.Version, "rad must not call Helm")

	// The ucp Deployment template already mounts ucp-cert, but its pods have not rolled out, so some still serve the
	// radius-apiserver-ca certificate. A retry must wait for them again rather than let Helm drop radius-apiserver-ca.
	// The test render cannot look up the live ucp-cert, as rad's server-side render does, so the retry renders a new
	// ucp-ca; the rollback test checks that a retry with the same rendered Secret writes nothing.
	onSecret, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTLSSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	onLeaf, err := firstCertificate(onSecret.Data[corev1.TLSCertKey])
	require.NoError(t, err)
	err = u.run(t, c.impl(u.mock(t, 0, func() {})), off)
	require.ErrorContains(t, err, "UCP does not serve the certificate in Secret ucp-cert")
	c.requireTrusts(t, onLeaf, "the UCP pods that have not rolled out")
	c.requireTrusts(t, c.servedLeaf(t), "the UCP pods that rolled out")

	c.setUCPRolledOut(t, true)
	helmCalls := 0
	client := u.mock(t, 1, func() {
		helmCalls++
		c.helmAppliesOff(t, nil, nil)
	})
	require.NoError(t, u.run(t, c.impl(client), off))
	require.Equal(t, 1, helmCalls)
	require.Equal(t, []string{"ucp-ca"}, apiServiceCABundle(t, c.dynamic))
	c.requireOffTrust(t)
}

// (b): a rollback from a revision with authorization off to one with it on stages radius-apiserver-ca from the
// target revision's manifest before Helm rolls back, after the rollback issuer guard and the dependency reconcile.
func Test_RollbackRadius_RejectsLegacyTrustBeforeDependencyChanges(t *testing.T) {
	manifest := renderStageTestManifest(t, authzOnValues)
	history := func(targetManifest string) []*releasev1.Release {
		targetChart := loadStageTestChart(t)
		targetChart.Metadata.Version = "0.45.0"
		return []*releasev1.Release{
			{Name: radiusReleaseName, Namespace: RadiusSystemNamespace, Version: 1, Config: authzOnValues, Manifest: targetManifest, Chart: targetChart, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
			{Name: radiusReleaseName, Namespace: RadiusSystemNamespace, Version: 2, Config: map[string]any{}, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
		}
	}
	impl := func(c *stageCluster, m *MockHelmClient) *Impl {
		return c.impl(m)
	}

	for _, toRevision := range []bool{false, true} {
		name := "RollbackRadius"
		if toRevision {
			name = "RollbackRadiusToRevision"
		}
		for _, variant := range offAPIServiceVariants {
			t.Run(name+"/"+variant, func(t *testing.T) {
				shortenUCPAPIServiceWait(t)
				c := newStageCluster(t, nil, true)
				c.addOffAPIService(t, variant)
				m := NewMockHelmClient(gomock.NewController(t))
				m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history(manifest), nil)

				var err error
				if toRevision {
					err = impl(c, m).RollbackRadiusToRevision(t.Context(), "test-context", 1)
				} else {
					err = impl(c, m).RollbackRadius(t.Context(), "test-context")
				}
				require.ErrorIs(t, err, errCertificateObserverUnavailable)
				c.requireNotStaged(t)
				requireNoTrustSecret(t, c.kube)
			})
		}
	}

	// A rollback from a revision with authorization on to one with it off stages the target revision's Secret
	// ucp-cert and moves UCP onto it before Helm applies that revision's ucp-ca caBundle.
	offManifest := renderStageTestManifest(t, map[string]any{})
	offSecret, offCABundle := renderedOffCertificate(t, offManifest)
	for _, toRevision := range []bool{false, true} {
		name := "RollbackRadius"
		if toRevision {
			name = "RollbackRadiusToRevision"
		}
		for current, values := range map[string]map[string]any{"enforce": authzOnValues, "dryRun": authzDryRunValues} {
			t.Run(name+"/"+current+" to off", func(t *testing.T) {
				shortenUCPAPIServiceWait(t)
				c := newStageCluster(t, nil, true)
				c.onUCP(t)
				m := NewMockHelmClient(gomock.NewController(t))
				m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return([]*releasev1.Release{
					{Version: 1, Config: map[string]any{}, Manifest: offManifest, Chart: manifestTestChart(t, offManifest), Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
					{Version: 2, Config: values, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
				}, nil).Times(2)
				m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
				rollbacks := 0
				m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true).DoAndReturn(func(*helm.Configuration, string, int, bool) (*releasev1.Release, error) {
					rollbacks++
					staged := c.stagedOffCertificate(t)
					c.helmAppliesOff(t, offSecret, offCABundle)
					requireStagedOffCertificate(t, staged)
					require.Equal(t, offSecret.Data, staged.Data, "rad must stage the target revision's Secret %s", ucpOffCertificateSecretName)
					return appliedRollback(offManifest), nil
				})

				var err error
				if toRevision {
					err = impl(c, m).RollbackRadiusToRevision(t.Context(), "test-context", 1)
				} else {
					err = impl(c, m).RollbackRadius(t.Context(), "test-context")
				}
				require.NoError(t, err)
				require.Equal(t, 1, rollbacks)
				c.requireOffTrust(t)
			})
		}
	}

	// A rollback retried after UCP did not finish moving to the staged ucp-cert waits for the rollout again, though the
	// ucp Deployment template already mounts ucp-cert, and rolls back only once every pod serves it.
	t.Run("retry with an incomplete rollout", func(t *testing.T) {
		expireUCPAPIServiceWait(t)
		c := newStageCluster(t, nil, true)
		c.onUCP(t)
		c.setUCPRolledOut(t, false)
		releases := []*releasev1.Release{
			{Version: 1, Config: map[string]any{}, Manifest: offManifest, Chart: manifestTestChart(t, offManifest), Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
			{Version: 2, Config: authzOnValues, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
		}
		mock := func(rollbacks int, beforeHelm func()) *MockHelmClient {
			m := NewMockHelmClient(gomock.NewController(t))
			m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(releases, nil).Times(1 + rollbacks)
			m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
			m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true).Times(rollbacks).DoAndReturn(func(*helm.Configuration, string, int, bool) (*releasev1.Release, error) {
				beforeHelm()
				return appliedRollback(offManifest), nil
			})
			return m
		}

		for range 2 {
			err := impl(c, mock(0, func() {})).RollbackRadius(t.Context(), "test-context")
			require.ErrorContains(t, err, "UCP does not serve the certificate in Secret ucp-cert")
			require.Equal(t, []string{"radius-apiserver-ca", "ucp-ca"}, apiServiceCABundle(t, c.dynamic), "the API server must trust both CAs while pods move")
		}

		c.setUCPRolledOut(t, true)
		rollbacks := 0
		writes := len(c.clusterWrites())
		require.NoError(t, impl(c, mock(1, func() {
			rollbacks++
			require.Len(t, c.clusterWrites(), writes+1, "a completed-stage retry only acquires its operation Lease before Helm")
			c.helmAppliesOff(t, offSecret, offCABundle)
		})).RollbackRadius(t.Context(), "test-context"))
		require.Equal(t, 1, rollbacks)
		c.requireOffTrust(t)
	})

	// The issuer guard refuses the target before rad stages anything.
	t.Run("refused target stages nothing", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		c := newStageCluster(t, nil, true)
		require.NoError(t, c.dynamic.Tracker().Add(c.offAPIService(t)))
		legacy := manifest + "\n---\n" + `apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: ucp-mtls
  namespace: radius-system
spec:
  secretName: ucp-mtls
  issuerRef:
    name: radius-mtls-issuer
    kind: Issuer
`
		m := NewMockHelmClient(gomock.NewController(t))
		m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history(legacy), nil)

		err := impl(c, m).RollbackRadiusToRevision(t.Context(), "test-context", 1)
		require.ErrorIs(t, err, errCertificateObserverUnavailable)
		for _, action := range c.dynamic.Actions() {
			require.Equal(t, "get", action.GetVerb(), "a refused rollback must not mutate the cluster")
		}
		requireNoTrustSecret(t, c.kube)
	})

	// Such a chart also stores values that a chart implementing authorization rejects, such as global.rbac.enabled and
	// global.rbac.dryRun both true. Its Secret ucp-cert still decides that it serves authorization off, so Helm runs.
	t.Run("revision whose chart ignores conflicting authorization values", func(t *testing.T) {
		expireUCPAPIServiceWait(t)
		c := newStageCluster(t, nil, true)
		c.onUCP(t)
		c.helmAppliesOff(t, nil, nil)
		require.NoError(t, c.impl(&MockHelmClient{}).reconcileUCPOffAPIServerTrust(t.Context(), "test-context", RadiusSystemNamespace, nil))
		writes := len(c.clusterWrites())
		conflicting := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true, "dryRun": true}}}

		m := NewMockHelmClient(gomock.NewController(t))
		m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return([]*releasev1.Release{
			{Version: 1, Config: conflicting, Manifest: offManifest, Chart: manifestTestChart(t, offManifest), Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
			{Version: 2, Config: conflicting, Manifest: offManifest, Chart: manifestTestChart(t, offManifest), Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
		}, nil).Times(2)
		m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
		m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true).Return(appliedRollback(offManifest), nil)

		require.NoError(t, c.impl(m).RollbackRadiusToRevision(t.Context(), "test-context", 1))
		for _, write := range c.clusterWrites()[writes:] {
			require.Contains(t, []string{"update apiservices", "patch apiservices"}, write, "only post-Helm trust reconciliation may write")
		}
		c.requireOffTrust(t)
	})
}

// appliedRollback returns the release RunHelmRollback applies when the rollback renders manifest.
func appliedRollback(manifest string) *releasev1.Release {
	return &releasev1.Release{Version: 3, Manifest: manifest, Info: &releasev1.Info{Status: releasecommon.StatusDeployed, Description: "Rollback to 1"}}
}

// RunHelmRollback takes no context, so a caller that gives up during the last history recheck must stop before it
// dispatches a rollback, even when nothing else rad rechecks reads the context.
func Test_RollbackRadius_CanceledBeforeDispatch(t *testing.T) {
	offManifest := renderStageTestManifest(t, map[string]any{})
	offChart := manifestTestChart(t, offManifest)
	for _, toRevision := range []bool{false, true} {
		t.Run(fmt.Sprintf("toRevision=%t", toRevision), func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			c.helmAppliesOff(t, nil, nil)
			require.NoError(t, c.impl(&MockHelmClient{}).reconcileUCPOffAPIServerTrust(t.Context(), "test-context", RadiusSystemNamespace, nil))
			history := []*releasev1.Release{
				{Version: 1, Config: map[string]any{}, Manifest: offManifest, Chart: offChart, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
				{Version: 2, Config: map[string]any{}, Manifest: offManifest, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m := NewMockHelmClient(gomock.NewController(t))
			first := m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history, nil)
			m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).After(first.Call).DoAndReturn(func(*helm.Configuration, string) ([]*releasev1.Release, error) {
				cancel()
				return history, nil
			})
			m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
			m.EXPECT().RunHelmRollback(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

			var err error
			if toRevision {
				err = c.impl(m).RollbackRadiusToRevision(ctx, "test-context", 1)
			} else {
				err = c.impl(m).RollbackRadius(ctx, "test-context")
			}
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

// A rollback renders the target chart again as an upgrade, so its manifest can declare other objects than the target
// revision stored, such as from a template that depends on .Release.IsUpgrade. Cleanup after authorization off keeps
// what the applied release declares, not what the stored revision declared.
func Test_RollbackRadius_OffCleanupUsesAppliedRelease(t *testing.T) {
	offManifest := renderStageTestManifest(t, map[string]any{})
	offSecret, offCABundle := renderedOffCertificate(t, offManifest)
	declaresTLS := offManifest + "\n---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: " + ucpAPIServerTLSSecretName + "\n  namespace: " + RadiusSystemNamespace + "\n"
	for _, tt := range []struct {
		name              string
		stored, applied   string
		wantKeptTLSSecret bool
	}{
		{name: "applied release declares the Secret", stored: offManifest, applied: declaresTLS, wantKeptTLSSecret: true},
		{name: "only the stored revision declared the Secret", stored: declaresTLS, applied: offManifest, wantKeptTLSSecret: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			m := NewMockHelmClient(gomock.NewController(t))
			m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return([]*releasev1.Release{
				{Version: 1, Config: map[string]any{}, Manifest: tt.stored, Chart: manifestTestChart(t, offManifest), Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
				{Version: 2, Config: authzOnValues, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
			}, nil).Times(2)
			m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
			m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true).DoAndReturn(func(*helm.Configuration, string, int, bool) (*releasev1.Release, error) {
				c.helmAppliesOff(t, offSecret, offCABundle)
				return appliedRollback(tt.applied), nil
			})

			require.NoError(t, c.impl(m).RollbackRadiusToRevision(t.Context(), "test-context", 1))
			_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTLSSecretName, metav1.GetOptions{})
			if tt.wantKeptTLSSecret {
				require.NoError(t, err, "rad must keep Secret %s that the applied release declares", ucpAPIServerTLSSecretName)
			} else {
				require.True(t, apierrors.IsNotFound(err), "rad must delete Secret %s that the applied release no longer declares, got %v", ucpAPIServerTLSSecretName, err)
			}
		})
	}
}

func manifestTestChart(t *testing.T, manifest string) *chart.Chart {
	t.Helper()
	require.NotContains(t, manifest, "{{")
	return &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "radius", Version: "0.45.0",
			Annotations: map[string]string{internalAuthProtocolAnnotation: internalAuthProtocolVersion}},
		Templates: []*common.File{{Name: "templates/manifest.yaml", Data: []byte(manifest)}},
	}
}

func dryRunAction(action clienttesting.Action) bool {
	create, ok := action.(interface{ GetCreateOptions() metav1.CreateOptions })
	return ok && slices.Equal(create.GetCreateOptions().DryRun, []string{metav1.DryRunAll})
}

// Rolling back to a revision with authorization on needs cert-manager to issue its certificates, so rad checks it
// before Helm, as install and upgrade do.
func Test_RollbackRadius_ChecksCertManager(t *testing.T) {
	manifest := renderStageTestManifest(t, authzOnValues)
	history := []*releasev1.Release{
		{Version: 1, Config: authzOnValues, Manifest: manifest, Chart: manifestTestChart(t, manifest), Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
		{Version: 2, Config: authzOnValues, Manifest: manifest, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
	}
	tests := []struct {
		name    string
		cluster fakeCertManagerCluster
		wantErr string
	}{
		{name: "not installed", wantErr: "cert-manager is not installed"},
		{name: "older than the minimum version", cluster: fakeCertManagerCluster{crd: true, controller: certManagerController("cert-manager", "v1.19.0", "")},
			wantErr: `cert-manager v1.19.0 in namespace "cert-manager" is older than the minimum supported version v` + CertManagerMinimumVersion},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newStageCluster(t, nil, true)
			c.addOffAPIService(t, offAPIServiceVariants[0])
			writes := len(c.clusterWrites())
			m := NewMockHelmClient(gomock.NewController(t))
			m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history, nil).Times(2)
			impl := c.impl(m)
			impl.newCertManagerClients = func(string) (kubernetes.Interface, apiextclient.Interface, error) {
				kubeClient, apiextClient := tt.cluster.clients()
				return kubeClient, apiextClient, nil
			}
			require.ErrorContains(t, impl.RollbackRadiusToRevision(t.Context(), "test-context", 1), tt.wantErr)
			require.ErrorContains(t, impl.RollbackRadius(t.Context(), "test-context"), tt.wantErr)
			require.Empty(t, c.clusterWrites()[writes:], "rad must not write to the cluster before it checks cert-manager")
			c.requireNotStaged(t)
		})
	}
}

// trustUCPAPIServerCAs stops without patching when the APIService it checked was replaced.
func Test_trustUCPAPIServerCAs_ReplacedAPIService(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	ca := newTestCA(t, "ucp-ca")
	replacement := ucpAPIService("", "", "")
	replacement.SetUID("replacement")
	dynamicClient := ucpAPIServiceDynamicClient(replacement).(*dynamicfake.FakeDynamicClient)

	err := trustUCPAPIServerCAs(t.Context(), "test-context", dynamicClient, "checked", RadiusSystemNamespace, "radius", []*x509.Certificate{ca.cert}, "ucp-ca")
	require.ErrorContains(t, err, "was replaced")
	for _, action := range dynamicClient.Actions() {
		require.Equal(t, "get", action.GetVerb())
	}
}

func TestOffStagingRejectsRedirectDuringPoll(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	ca := newTestCA(t, "ucp-ca")
	for _, overlap := range []bool{false, true} {
		api := permanentTrustAPIService(ca.pem)
		client := ucpAPIServiceDynamicClient(api).(*dynamicfake.FakeDynamicClient)
		reads := 0
		client.PrependReactor("get", "apiservices", func(clienttesting.Action) (bool, runtime.Object, error) {
			reads++
			if reads == 2 {
				require.NoError(t, unstructured.SetNestedField(api.Object, "other", "spec", "service", "namespace"))
				if !overlap {
					unstructured.RemoveNestedField(api.Object, "spec", "caBundle")
				}
			}
			return true, api.DeepCopy(), nil
		})
		err := trustUCPAPIServerCAs(t.Context(), "", client, api.GetUID(), RadiusSystemNamespace, radiusReleaseName, []*x509.Certificate{ca.cert}, "overlap")
		require.ErrorContains(t, err, "routes to Service")
		require.Len(t, client.Actions(), 2)
		for _, action := range client.Actions() {
			require.Equal(t, "get", action.GetVerb())
		}
	}
}

func Test_UpgradeRadius_ReadsSetFileOnce(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	file := filepath.Join(t.TempDir(), "trust-domain")
	require.NoError(t, os.WriteFile(file, []byte("cluster.local"), 0600))
	u := newStageUpgrade(t, map[string]any{}, "upgrade")
	c := newStageCluster(t, nil, false)
	c.addOffAPIService(t, offAPIServiceVariants[0])
	client := u.mock(t, 1, func() { require.NoError(t, os.Remove(file)) })
	impl := c.impl(client)
	state, err := impl.CheckRadiusInstall("test-context")
	require.NoError(t, err)
	options := NewDefaultClusterOptions()
	options.Radius.ChartPath = "chart"
	options.Contour.Disabled = true
	options.Radius.SetFileArgs = []string{"global.rbac.spiffe.trustDomain=" + file}
	options.RadiusInstalled = state.RadiusInstalled
	options.RadiusReleaseValues = state.RadiusValues
	options.RadiusReleaseChart = state.RadiusChart
	require.NoError(t, impl.UpgradeRadius(t.Context(), options, "test-context"))
}

func Test_UpgradeRadius_RefusesForeignUCPAPIService(t *testing.T) {
	for name, change := range map[string]func(*unstructured.Unstructured){
		"release":    func(o *unstructured.Unstructured) { setAnnotation(o, helmReleaseNameAnnotation, "other") },
		"namespace":  func(o *unstructured.Unstructured) { setAnnotation(o, helmReleaseNamespaceAnnotation, "other") },
		"managed by": func(o *unstructured.Unstructured) { o.SetLabels(nil) },
		"service": func(o *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(o.Object, "other", "spec", "service", "namespace"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			u := newStageUpgrade(t, authzOnValues, "upgrade")
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			impl := c.impl(u.mock(t, 0, func() {}))
			api, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
			require.NoError(t, err)
			change(api)
			err = c.dynamic.Tracker().Update(apiServicesResource, api, "")
			require.NoError(t, err)
			err = u.run(t, impl, []string{"global.rbac.enabled=false"})
			require.ErrorContains(t, err, "will not change it or apply the Radius Helm release")
			c.requireNotStaged(t)
		})
	}
}

// A command canceled after controller migration stops before Helm, even when keeping authorization off leaves nothing
// to stage that would observe the canceled context.
func Test_UpgradeRadius_OffToOffCanceledBeforeDispatch(t *testing.T) {
	for _, command := range []string{"upgrade", "install --reinstall"} {
		t.Run(command, func(t *testing.T) {
			u := newStageUpgrade(t, map[string]any{}, command)
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			c.helmAppliesOff(t, nil, nil)
			impl := c.impl(u.mock(t, 0, func() {}))
			state, err := impl.CheckRadiusInstall("test-context")
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := NewMockHelmClient(gomock.NewController(t))
			client.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().
				DoAndReturn(func(_ *helm.Configuration, name string) (*releasev1.Release, error) {
					return u.helmClient.RunHelmGet(u.configuration, name)
				})
			client.EXPECT().RunHelmHistory(gomock.Any(), gomock.Any()).AnyTimes().
				DoAndReturn(func(_ *helm.Configuration, name string) ([]*releasev1.Release, error) {
					return u.helmClient.RunHelmHistory(u.configuration, name)
				})
			client.EXPECT().LoadChart(gomock.Any()).AnyTimes().
				DoAndReturn(func(string) (*chart.Chart, error) { return loadStageTestChart(t), nil })
			client.EXPECT().MigrateControllerStrategy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "radius", RadiusSystemNamespace, gomock.Any()).
				DoAndReturn(func(context.Context, *helm.Configuration, *chart.Chart, map[string]any, string, string, bool) error {
					cancel()
					return nil
				})
			client.EXPECT().RunHelmUpgrade(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

			options := NewDefaultClusterOptions()
			options.Radius.ChartPath = "chart"
			options.Radius.SetArgs = []string{"global.rbac.enabled=false"}
			options.Contour.Disabled = true
			options.RadiusReleaseValues = state.RadiusValues
			impl = c.impl(client)
			if command == "upgrade" {
				err = impl.UpgradeRadius(ctx, options, "test-context")
			} else {
				options.Radius.Reinstall = true
				err = impl.InstallRadius(ctx, options, "test-context")
			}
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func Test_UpgradeRadius_OffToOffWithoutCertManagerAccess(t *testing.T) {
	unmarked := func(t *testing.T) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerCASecretName, Namespace: RadiusSystemNamespace}}
	}
	owned := func(t *testing.T) *corev1.Secret {
		return apiServerTLSSecret(t, newTestCA(t, "retained radius-apiserver-ca"))
	}
	tests := []struct {
		name        string
		secret      func(t *testing.T) *corev1.Secret
		wantWarning string
	}{
		{name: "no leftover Secret"},
		// rad does not own an unmarked Secret, so it needs no Certificate read to keep it.
		{name: "unmarked Secret", secret: unmarked,
			wantWarning: "Warning: rad did not delete Secret radius-system/radius-apiserver-ca, which cert-manager did not issue for Certificate radius-apiserver-ca"},
		// An owned Secret may still belong to a Certificate rad cannot read, so the upgrade keeps it and warns.
		{name: "owned Secret", secret: owned,
			wantWarning: `Warning: rad did not delete Secret radius-system/ucp-apiserver-tls because it cannot read Certificate radius-system/ucp-cert`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			u := newStageUpgrade(t, map[string]any{}, "upgrade")
			c := newOffAfterOnCluster(t)
			require.NoError(t, c.impl(nil).reconcileUCPOffAPIServerTrust(t.Context(), "test-context", RadiusSystemNamespace, nil))
			c.requireOffTrust(t)
			var secret *corev1.Secret
			if tt.secret != nil {
				var err error
				secret, err = c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), tt.secret(t), metav1.CreateOptions{})
				require.NoError(t, err)
			}
			c.dynamic.PrependReactor("*", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if action.GetResource().Group == "cert-manager.io" {
					return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "", errors.New("denied"))
				}
				return false, nil, nil
			})
			var out bytes.Buffer
			previous := output.LogWriter()
			output.SetLogWriter(&out)
			t.Cleanup(func() { output.SetLogWriter(previous) })

			var logs []string
			impl := c.impl(u.mock(t, 1, func() { c.helmAppliesOff(t, nil, nil) }))
			impl.logger = func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) }
			require.NoError(t, u.run(t, impl, []string{"global.rbac.enabled=false"}))
			require.Contains(t, out.String(), "Contour is not installed or is disabled, skipping Contour upgrade")
			if secret == nil {
				c.requireOffTrust(t)
				return
			}
			require.Equal(t, secret.ResourceVersion, c.secret(t, secret.Name).ResourceVersion, "rad must keep Secret %s", secret.Name)
			require.Contains(t, strings.Join(logs, "\n"), tt.wantWarning)
		})
	}
}

func Test_deleteUCPOffLeftovers_UninstallFailsWhenCertificateForbidden(t *testing.T) {
	c := newOffAfterOnCluster(t)
	before := c.secret(t, ucpAPIServerTLSSecretName)
	require.NotNil(t, before)
	require.True(t, ownsUCPOffSecret(before, ucpOffLeftoverSecret{secret: ucpAPIServerTLSSecretName, certificate: ucpAPIServerCertificateName}))
	// Deny only ucp-cert, so rad reaches the Certificate of ucp-apiserver-tls after the radius-apiserver-ca checks.
	c.dynamic.PrependReactor("get", "certificates", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.GetAction).GetName() != ucpAPIServerCertificateName {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "", errors.New("denied"))
	})
	err := c.impl(nil).deleteUCPOffLeftovers(t.Context(), "test-context", c.kube, c.dynamic, RadiusSystemNamespace, ucpOffLeftoverSecrets, true)
	require.ErrorContains(t, err, "failed to read Certificate radius-system/"+ucpAPIServerCertificateName)
	after := c.secret(t, ucpAPIServerTLSSecretName)
	require.NotNil(t, after, "uninstall must keep Secret %s when it cannot read its Certificate", ucpAPIServerTLSSecretName)
	require.Equal(t, before.Data, after.Data)
}

func issueIntermediateCA(t *testing.T, root testCA, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, root.cert, &key.PublicKey, root.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func ucpKeyPair(t *testing.T, ca testCA) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "ucp"},
		DNSNames:     []string{"ucp." + RadiusSystemNamespace + ".svc"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func Test_StageUCPOffCertificate_VerifiesRenderedKeyPair(t *testing.T) {
	tests := []struct {
		name    string
		secret  func(c *stageCluster, unrelated testCA) map[string][]byte
		wantErr string
	}{
		{
			name: "issuer after an unrelated CA",
			secret: func(c *stageCluster, unrelated testCA) map[string][]byte {
				crt, key := ucpKeyPair(t, c.ucpCA)
				return map[string][]byte{corev1.TLSCertKey: crt, corev1.TLSPrivateKeyKey: key, caCertificateKey: append(append([]byte{}, unrelated.pem...), c.ucpCA.pem...)}
			},
		},
		{
			name: "certificate issued by an intermediate in tls.crt",
			secret: func(c *stageCluster, unrelated testCA) map[string][]byte {
				intermediate := issueIntermediateCA(t, c.ucpCA, "ucp-intermediate")
				crt, key := ucpKeyPair(t, intermediate)
				return map[string][]byte{corev1.TLSCertKey: append(crt, intermediate.pem...), corev1.TLSPrivateKeyKey: key, caCertificateKey: c.ucpCA.pem}
			},
		},
		{
			name: "ca.crt did not issue the certificate",
			secret: func(c *stageCluster, unrelated testCA) map[string][]byte {
				crt, key := ucpKeyPair(t, c.ucpCA)
				return map[string][]byte{corev1.TLSCertKey: crt, corev1.TLSPrivateKeyKey: key, caCertificateKey: unrelated.pem}
			},
			wantErr: "no CA in ca.crt of the rendered Secret ucp-cert issued its certificate for ucp.radius-system.svc",
		},
		{
			name: "tls.key does not match the certificate",
			secret: func(c *stageCluster, unrelated testCA) map[string][]byte {
				crt, _ := ucpKeyPair(t, c.ucpCA)
				_, key := ucpKeyPair(t, c.ucpCA)
				return map[string][]byte{corev1.TLSCertKey: crt, corev1.TLSPrivateKeyKey: key, caCertificateKey: c.ucpCA.pem}
			},
			wantErr: "the rendered Secret ucp-cert does not hold a valid key pair",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			rendered := &corev1.Secret{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
				ObjectMeta: metav1.ObjectMeta{Name: ucpOffCertificateSecretName, Namespace: RadiusSystemNamespace},
				Type:       corev1.SecretTypeTLS,
				Data:       tt.secret(c, newTestCA(t, "unrelated")),
			}
			manifest, err := json.Marshal(rendered)
			require.NoError(t, err)
			c.prepare()
			beforeAPIService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
			require.NoError(t, err)
			beforeDeployment, err := c.kube.AppsV1().Deployments(RadiusSystemNamespace).Get(t.Context(), "ucp", metav1.GetOptions{})
			require.NoError(t, err)

			err = c.impl(nil).stageUCPOffCertificate(t.Context(), "test-context", RadiusSystemNamespace, "radius",
				func(context.Context) (string, bool, error) { return string(manifest), true, nil })
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, ucpOffCertificateSecretName, ucpCertificateSecret(c.deployment(t)))
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			afterAPIService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, beforeAPIService, afterAPIService, "rad must not change the APIService")
			require.Equal(t, beforeDeployment, c.deployment(t), "rad must not change the Deployment")
			require.Nil(t, c.stagedOffCertificate(t), "rad must not apply Secret %s", ucpOffCertificateSecretName)
			_, err = c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "rad must not write Secret %s", ucpAPIServerTrustSecretName)
		})
	}
}

func Test_StageUCPOffCertificate_RefusesForeignLiveCertificate(t *testing.T) {
	for _, duringRender := range []bool{false, true} {
		t.Run(fmt.Sprintf("created during render %t", duringRender), func(t *testing.T) {
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			foreignCA := newTestCA(t, "foreign")
			crt, key := ucpKeyPair(t, foreignCA)
			foreign := &corev1.Secret{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
				ObjectMeta: metav1.ObjectMeta{Name: ucpOffCertificateSecretName, Namespace: RadiusSystemNamespace},
				Type:       corev1.SecretTypeTLS,
				Data:       map[string][]byte{corev1.TLSCertKey: crt, corev1.TLSPrivateKeyKey: key, caCertificateKey: foreignCA.pem},
			}
			secrets := c.kube.CoreV1().Secrets(RadiusSystemNamespace)
			if !duringRender {
				_, err := secrets.Create(t.Context(), foreign.DeepCopy(), metav1.CreateOptions{})
				require.NoError(t, err)
			}
			manifest, err := json.Marshal(foreign)
			require.NoError(t, err)
			c.prepare()
			beforeAPIService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
			require.NoError(t, err)
			beforeDeployment := c.deployment(t)

			stageErr := c.impl(nil).stageUCPOffCertificate(t.Context(), "test-context", RadiusSystemNamespace, "radius",
				func(ctx context.Context) (string, bool, error) {
					if duringRender {
						if _, err := secrets.Create(ctx, foreign.DeepCopy(), metav1.CreateOptions{}); err != nil {
							return "", false, err
						}
					}
					return string(manifest), true, nil
				})
			require.Error(t, stageErr)
			afterAPIService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, beforeAPIService, afterAPIService, "rad must not change the APIService")
			require.Equal(t, beforeDeployment, c.deployment(t), "rad must not change the Deployment")
			_, err = secrets.Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "rad must not write Secret %s", ucpAPIServerTrustSecretName)
			live, err := secrets.Get(t.Context(), ucpOffCertificateSecretName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, foreign.Data, live.Data, "rad must not change the foreign Secret")
			require.NotContains(t, live.Labels, helmManagedByLabel)
			require.ErrorContains(t, stageErr, "Secret radius-system/ucp-cert exists but is not part of Helm release radius-system/radius, so rad will not trust its CA")
			require.ErrorContains(t, stageErr, `kubectl --context "test-context" -n radius-system delete secret ucp-cert`)
		})
	}
}

// An Off→Off upgrade after a re-enable that mounted the retained CA's certificate but failed before Helm applied moves
// UCP back to ucp-cert, which the Off chart's caBundle trusts. An Off release that already serves ucp-cert is left alone.
func Test_StageUCPAPIServerCA_OffToOffAfterInterruptedReenable(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	render := func(manifest string) renderRadiusManifest {
		return func(context.Context) (string, bool, error) { return manifest, true, nil }
	}
	t.Run("interrupted", func(t *testing.T) {
		c := newStageCluster(t, nil, true)
		c.onUCP(t)
		require.NoError(t, c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, "radius",
			authz.ModeOff, authz.ModeOff, render(renderStageTestManifest(t, map[string]any{}))))
		require.Equal(t, ucpOffCertificateSecretName, ucpCertificateSecret(c.deployment(t)))
		c.requireTrusts(t, c.servedLeaf(t), "the Off chart")
	})
	t.Run("settled", func(t *testing.T) {
		c := newStageCluster(t, nil, true)
		deployment := ucpDeployment(true)
		deployment.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: ucpCertificateVolumeName,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: ucpOffCertificateSecretName}}}}
		_, err := c.kube.AppsV1().Deployments(RadiusSystemNamespace).Create(t.Context(), deployment, metav1.CreateOptions{})
		require.NoError(t, err)
		before := c.deployment(t)
		c.kube.ClearActions()
		require.NoError(t, c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, "radius",
			authz.ModeOff, authz.ModeOff, func(context.Context) (string, bool, error) {
				t.Fatal("an Off release that serves ucp-cert must not render")
				return "", false, nil
			}))
		require.Equal(t, before, c.deployment(t))
		for _, action := range c.kube.Actions() {
			require.Contains(t, []string{"get", "list", "watch"}, action.GetVerb(), "rad must not write: %v", action)
		}
	})
}

func Test_StageUCPOffCertificate_RollsOutAChangedCertificate(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	c := newStageCluster(t, nil, true)
	c.onUCP(t)
	first := renderStageTestManifest(t, map[string]any{})
	require.NoError(t, c.impl(nil).stageUCPOffCertificate(t.Context(), "test-context", RadiusSystemNamespace, "radius",
		func(context.Context) (string, bool, error) { return first, true, nil }))
	servedCA := testCACertificates(t, c.stagedOffCertificate(t).Data[caCertificateKey])
	require.Len(t, servedCA, 1)
	require.Equal(t, ucpOffCertificateSecretName, ucpCertificateSecret(c.deployment(t)))

	// The Deployment controller raises the generation for each template change and reports the new generation only
	// after its pods roll out; this one never does.
	tracker := c.kube.Tracker()
	c.kube.PrependReactor("patch", "deployments", func(action clienttesting.Action) (bool, runtime.Object, error) {
		handled, object, err := clienttesting.ObjectReaction(tracker)(action)
		if !handled || err != nil {
			return handled, object, err
		}
		deployment := object.(*appsv1.Deployment)
		deployment.Generation++
		return true, deployment, tracker.Update(appsv1.SchemeGroupVersion.WithResource("deployments"), deployment, RadiusSystemNamespace)
	})
	expireUCPAPIServiceWait(t)
	second := renderStageTestManifest(t, map[string]any{})
	restored, _ := renderedOffCertificate(t, second)
	require.NotEqual(t, first, second)

	stageErr := c.impl(nil).stageUCPOffCertificate(t.Context(), "test-context", RadiusSystemNamespace, "radius",
		func(context.Context) (string, bool, error) { return second, true, nil })
	require.ErrorContains(t, stageErr, "UCP does not serve the certificate in Secret ucp-cert")
	require.Equal(t, ucpCertificateHash(restored), c.deployment(t).Spec.Template.Annotations[ucpCertificateHashAnnotation])
	require.Contains(t, apiServiceCACertificatesOf(t, c), servedCA[0].Subject.CommonName+"/"+string(servedCA[0].SubjectKeyId),
		"the API server must keep trusting the CA of the certificate that UCP still serves")
}

func Test_StageUCPOffCertificate_KeepsANewerCertificate(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	c := newStageCluster(t, nil, true)
	c.onUCP(t)
	first := renderStageTestManifest(t, map[string]any{})
	require.NoError(t, c.impl(nil).stageUCPOffCertificate(t.Context(), "test-context", RadiusSystemNamespace, "radius",
		func(context.Context) (string, bool, error) { return first, true, nil }))
	secrets := c.kube.CoreV1().Secrets(RadiusSystemNamespace)
	staged := c.stagedOffCertificate(t)
	staged.ResourceVersion = "1"
	_, err := secrets.Update(t.Context(), staged, metav1.UpdateOptions{})
	require.NoError(t, err)

	// The API server rejects an update whose resourceVersion is not the current one; the fake clientset does not.
	tracker := c.kube.Tracker()
	secretsResource := corev1.SchemeGroupVersion.WithResource("secrets")
	c.kube.PrependReactor("update", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		update := action.(clienttesting.UpdateAction).GetObject().(*corev1.Secret)
		current, err := tracker.Get(secretsResource, update.Namespace, update.Name)
		if err == nil && update.ResourceVersion != current.(*corev1.Secret).ResourceVersion {
			return true, nil, apierrors.NewConflict(secretsResource.GroupResource(), update.Name, errors.New("the object has been modified"))
		}
		return false, nil, nil
	})
	// cert-manager or another rad run replaces ucp-cert with a newer pair of the same release after rad rendered the
	// chart, while rad moves the API server's trust.
	newer, _ := renderedOffCertificate(t, renderStageTestManifest(t, map[string]any{}))
	newer.Namespace, newer.ResourceVersion = RadiusSystemNamespace, "2"
	setHelmOwnership(&newer.ObjectMeta, "radius", RadiusSystemNamespace)
	rendered, replaced := false, false
	c.dynamic.PrependReactor("get", "apiservices", func(clienttesting.Action) (bool, runtime.Object, error) {
		if rendered && !replaced {
			replaced = true
			require.NoError(t, tracker.Update(secretsResource, newer.DeepCopy(), RadiusSystemNamespace))
		}
		return false, nil, nil
	})
	expireUCPAPIServiceWait(t)
	second := renderStageTestManifest(t, map[string]any{})

	stageErr := c.impl(nil).stageUCPOffCertificate(t.Context(), "test-context", RadiusSystemNamespace, "radius",
		func(context.Context) (string, bool, error) { rendered = true; return second, true, nil })
	require.True(t, replaced)
	require.ErrorContains(t, stageErr, "Secret radius-system/ucp-cert changed after rad rendered the Radius chart")
	require.Equal(t, newer.Data, c.stagedOffCertificate(t).Data, "rad must not overwrite a newer ucp-cert")
}

func apiServiceCACertificatesOf(t *testing.T, c *stageCluster) []string {
	t.Helper()
	apiService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	cas, err := apiServiceCACertificates(apiService)
	require.NoError(t, err)
	var ids []string
	for _, ca := range cas {
		ids = append(ids, ca.Subject.CommonName+"/"+string(ca.SubjectKeyId))
	}
	return ids
}

func (c *stageCluster) deployment(t *testing.T) *appsv1.Deployment {
	t.Helper()
	deployment, err := c.kube.AppsV1().Deployments(RadiusSystemNamespace).Get(t.Context(), "ucp", metav1.GetOptions{})
	require.NoError(t, err)
	return deployment
}

func Test_trustUCPAPIServerCAs_ChangedAPIService(t *testing.T) {
	tests := []struct {
		name   string
		change func(*unstructured.Unstructured)
		want   string
	}{
		{
			name: "ownership",
			change: func(a *unstructured.Unstructured) {
				a.SetAnnotations(map[string]string{helmReleaseNameAnnotation: "other", helmReleaseNamespaceAnnotation: "other-namespace"})
			},
			want: `is not part of Helm release radius-system/radius (it names release "other" in namespace "other-namespace")`,
		},
		{
			name: "service namespace",
			change: func(a *unstructured.Unstructured) {
				require.NoError(t, unstructured.SetNestedField(a.Object, "other-namespace", "spec", "service", "namespace"))
			},
			want: "routes to Service other-namespace/ucp rather than radius-system/ucp",
		},
		{
			name: "service name",
			change: func(a *unstructured.Unstructured) {
				require.NoError(t, unstructured.SetNestedField(a.Object, "other", "spec", "service", "name"))
			},
			want: "routes to Service radius-system/other rather than radius-system/ucp",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			ca := newTestCA(t, "ucp-ca")
			apiService := ucpAPIService("", "", "")
			apiService.SetUID("checked")
			tt.change(apiService)
			dynamicClient := ucpAPIServiceDynamicClient(apiService).(*dynamicfake.FakeDynamicClient)

			err := trustUCPAPIServerCAs(t.Context(), "test-context", dynamicClient, "checked", RadiusSystemNamespace, "radius", []*x509.Certificate{ca.cert}, "ucp-ca")
			require.ErrorContains(t, err, tt.want)
			for _, action := range dynamicClient.Actions() {
				require.Equal(t, "get", action.GetVerb())
			}
		})
	}
}

func Test_trustUCPAPIServerCAs_PatchCarriesResourceVersion(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	ca := newTestCA(t, "ucp-ca")
	apiService := ucpAPIService("", "", "")
	apiService.SetUID("checked")
	apiService.SetResourceVersion("1")
	dynamicClient := ucpAPIServiceDynamicClient(apiService).(*dynamicfake.FakeDynamicClient)
	// Another writer repoints the APIService after rad's first read; the fake client does not enforce resourceVersion,
	// so emulate the API server.
	patches := 0
	dynamicClient.PrependReactor("patch", "apiservices", func(action clienttesting.Action) (bool, runtime.Object, error) {
		patches++
		var patch struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		}
		require.NoError(t, json.Unmarshal(action.(clienttesting.PatchAction).GetPatch(), &patch))
		live, err := dynamicClient.Tracker().Get(apiServicesResource, "", ucpAPIServiceName)
		require.NoError(t, err)
		if rv := patch.Metadata.ResourceVersion; rv != "" && rv != live.(*unstructured.Unstructured).GetResourceVersion() {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apiregistration.k8s.io", Resource: "apiservices"}, ucpAPIServiceName, errors.New("changed"))
		}
		return false, nil, nil
	})
	reads := 0
	dynamicClient.PrependReactor("get", "apiservices", func(clienttesting.Action) (bool, runtime.Object, error) {
		if reads++; reads == 1 {
			moved := apiService.DeepCopy()
			moved.SetResourceVersion("2")
			require.NoError(t, unstructured.SetNestedField(moved.Object, "other-namespace", "spec", "service", "namespace"))
			require.NoError(t, dynamicClient.Tracker().Update(apiServicesResource, moved, ""))
			return true, apiService.DeepCopy(), nil
		}
		return false, nil, nil
	})

	err := trustUCPAPIServerCAs(t.Context(), "test-context", dynamicClient, "checked", RadiusSystemNamespace, "radius", []*x509.Certificate{ca.cert}, "ucp-ca")
	require.ErrorContains(t, err, "routes to Service other-namespace/ucp rather than radius-system/ucp")
	require.Equal(t, 1, patches, "the API server must reject the one patch rad sent with the old resourceVersion")
	live, err := dynamicClient.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	_, found, _ := unstructured.NestedString(live.Object, "spec", "caBundle")
	require.False(t, found, "rad must not overwrite the changed APIService")
}

func Test_UpgradeRadius_StageUCPOffCertificateRefusesForeignDeployment(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%t", replaced), func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			u := newStageUpgrade(t, authzOnValues, "upgrade")
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			deployments := c.kube.AppsV1().Deployments(RadiusSystemNamespace)
			deployment, err := deployments.Get(t.Context(), "ucp", metav1.GetOptions{})
			require.NoError(t, err)
			if replaced {
				gets := 0
				c.kube.PrependReactor("get", "deployments", func(clienttesting.Action) (bool, runtime.Object, error) {
					if gets++; gets == 2 {
						replacement := deployment.DeepCopy()
						replacement.UID = "ucp-uid-2"
						require.NoError(t, c.kube.Tracker().Delete(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, RadiusSystemNamespace, "ucp"))
						require.NoError(t, c.kube.Tracker().Add(replacement))
					}
					return false, nil, nil
				})
			} else {
				deployment.Annotations[helmReleaseNameAnnotation] = "other"
				err = c.kube.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("deployments"), deployment, RadiusSystemNamespace)
				require.NoError(t, err)
			}

			err = u.run(t, c.impl(u.mock(t, 0, func() {})), []string{"global.rbac.enabled=false", "global.rbac.dryRun=false"})
			require.ErrorContains(t, err, `Deployment radius-system/ucp does not belong to Helm release "radius", or was replaced after rad read it`)
			live, err := deployments.Get(t.Context(), "ucp", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, ucpAPIServerTLSSecretName, ucpCertificateSecret(live), "rad must not change the Deployment")
			if !replaced {
				require.Nil(t, c.stagedOffCertificate(t), "rad must refuse before it writes anything")
			}
		})
	}
}

func Test_UpgradeRadius_OffAfterFailedOnRevisionStagesUCPOffCertificate(t *testing.T) {
	for _, command := range []string{"upgrade", "install --reinstall"} {
		t.Run(command, func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			u := newStageUpgrade(t, map[string]any{}, command)
			require.NoError(t, u.configuration.Releases.Create(&releasev1.Release{
				Name: "radius", Namespace: RadiusSystemNamespace, Version: 2,
				Config: authzOnValues, Chart: loadStageTestChart(t), Manifest: renderStageTestManifest(t, authzOnValues),
				Info: &releasev1.Info{Status: releasecommon.StatusFailed},
			}))
			c := newStageCluster(t, nil, true)
			c.onUCP(t)

			helmCalls := 0
			client := u.mock(t, 1, func() {
				helmCalls++
				staged := c.stagedOffCertificate(t)
				require.NotNil(t, staged, "Helm ran before rad staged Secret ucp-cert")
				c.requireTrusts(t, c.servedLeaf(t), "UCP before Helm")
				c.helmAppliesOff(t, nil, nil)
				requireStagedOffCertificate(t, staged)
			})

			require.NoError(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=false", "global.rbac.dryRun=false"}))
			require.Equal(t, 1, helmCalls)
			require.Equal(t, []string{"ucp-ca"}, apiServiceCABundle(t, c.dynamic))
			c.requireOffTrust(t)
		})
	}
}

func TestHistoricalRollbackCleanupChecksLiveUCPReferences(t *testing.T) {
	manifest := renderStageTestManifest(t, authzOnValues)
	require.Contains(t, manifest, "secretName: "+ucpAPIServerTLSSecretName)
	parentManifest := strings.ReplaceAll(manifest, "secretName: "+ucpAPIServerTLSSecretName, "secretName: ucp-mtls")
	tests := []struct {
		name string
		// moveUCP makes the mock rollback also roll the ucp Deployment out with Secret ucp-mtls mounted.
		moveUCP bool
		// otherVolume, when set, is another ucp pod volume that still uses ucp-apiserver-tls after the rollout.
		otherVolume *corev1.Volume
		// editPod, when set, changes the rolled-out ucp pod template, such as to add a container env reference.
		editPod func(*corev1.PodSpec)
		// unmarked removes the Radius release annotations from ucp-apiserver-tls, as on a Secret another release or an
		// operator wrote.
		unmarked   bool
		wantDelete bool
	}{
		{name: "UCP still mounts the Secret", moveUCP: false, wantDelete: false},
		{name: "UCP rolled out with another Secret", moveUCP: true, wantDelete: true},
		{name: "the Secret lacks the Radius release annotations", moveUCP: true, unmarked: true, wantDelete: false},
		{name: "another UCP Secret volume still uses the Secret", moveUCP: true, wantDelete: false, otherVolume: &corev1.Volume{
			Name: "sidecar-tls", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: ucpAPIServerTLSSecretName}}}},
		{name: "a projected UCP volume still uses the Secret", moveUCP: true, wantDelete: false, otherVolume: &corev1.Volume{
			Name: "sidecar-tls", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
				{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: ucpAPIServerTLSSecretName}}}}}}}},
		{name: "a UCP container env still uses the Secret", moveUCP: true, wantDelete: false, editPod: func(spec *corev1.PodSpec) {
			spec.Containers = append(spec.Containers, corev1.Container{Name: "sidecar", Env: []corev1.EnvVar{{Name: "TLS_KEY", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: ucpAPIServerTLSSecretName}, Key: "tls.key"}}}}})
		}},
		{name: "a UCP init container envFrom still uses the Secret", moveUCP: true, wantDelete: false, editPod: func(spec *corev1.PodSpec) {
			spec.InitContainers = append(spec.InitContainers, corev1.Container{Name: "init", EnvFrom: []corev1.EnvFromSource{
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: ucpAPIServerTLSSecretName}}}}})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			if tt.unmarked {
				secret, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTLSSecretName, metav1.GetOptions{})
				require.NoError(t, err)
				delete(secret.Annotations, releaseNameAnnotation)
				delete(secret.Annotations, releaseNamespaceAnnotation)
				_, err = c.kube.CoreV1().Secrets(RadiusSystemNamespace).Update(t.Context(), secret, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			certificate := stagedUCPAPIServerObject("Certificate", ucpAPIServerCertificateName, radiusReleaseName, nil)
			require.NoError(t, unstructured.SetNestedField(certificate.Object, "ucp-mtls", "spec", "secretName"))
			if tt.moveUCP {
				deployment, err := c.kube.AppsV1().Deployments(RadiusSystemNamespace).Get(t.Context(), "ucp", metav1.GetOptions{})
				require.NoError(t, err)
				deployment.Spec.Template.Spec.Volumes[0].Secret.SecretName = "ucp-mtls"
				if tt.otherVolume != nil {
					deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, *tt.otherVolume)
				}
				if tt.editPod != nil {
					tt.editPod(&deployment.Spec.Template.Spec)
				}
				_, err = c.kube.AppsV1().Deployments(RadiusSystemNamespace).Update(t.Context(), deployment, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			require.NoError(t, c.dynamic.Tracker().Add(certificate))
			target := &releasev1.Release{Version: 1, Manifest: parentManifest, Config: authzOnValues, Chart: manifestTestChart(t, parentManifest)}
			impl := c.impl(nil)
			err := impl.withRollbackCertificateOperation(t.Context(), "test-context", RadiusSystemNamespace, target, func(ctx context.Context) error {
				return impl.cleanupHistoricalOnCertificates(ctx, "test-context", RadiusSystemNamespace, target)
			})
			require.NoError(t, err)
			_, err = c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTLSSecretName, metav1.GetOptions{})
			if tt.wantDelete {
				require.True(t, apierrors.IsNotFound(err), "rollback must delete Secret %s, which neither a Certificate nor UCP uses, got %v", ucpAPIServerTLSSecretName, err)
			} else {
				require.NoError(t, err, "rollback must keep Secret %s while the ucp pod template uses it or the Radius release did not issue it", ucpAPIServerTLSSecretName)
			}
			_, err = c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerCASecretName, metav1.GetOptions{})
			require.NoError(t, err)
		})
	}
}

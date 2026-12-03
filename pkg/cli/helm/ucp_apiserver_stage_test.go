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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

// stagedCAObject is an object of the radius-apiserver-ca chain that rad must apply before Helm reissues ucp-cert.
type stagedCAObject struct {
	resource schema.GroupVersionResource
	kind     string
	name     string
}

var stagedCAObjects = []stagedCAObject{
	{resource: stagedIssuersResource, kind: "Issuer", name: radiusBootstrapIssuerName},
	{resource: stagedCertificatesResource, kind: "Certificate", name: ucpAPIServerCASecretName},
	{resource: stagedIssuersResource, kind: "Issuer", name: radiusAPIServerIssuerName},
}

// stageCluster is a cluster where UCP serves a certificate from the Helm-generated ucp-ca, and where cert-manager
// issues radius-apiserver-ca when its Certificate is created, if issueCA is set.
type stageCluster struct {
	kube        *kubefake.Clientset
	dynamic     *dynamicfake.FakeDynamicClient
	ucpCA       testCA
	apiServerCA testCA
	issueCA     bool
}

func newStageCluster(t *testing.T, apiService *unstructured.Unstructured, issueCA bool) *stageCluster {
	t.Helper()
	c := &stageCluster{
		kube:        kubefake.NewSimpleClientset(),
		ucpCA:       newTestCA(t, "ucp-ca"),
		apiServerCA: newTestCA(t, "radius-apiserver-ca"),
		issueCA:     issueCA,
	}
	objects := []runtime.Object{}
	if apiService != nil {
		objects = append(objects, apiService)
	}
	c.dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		apiServicesResource:        "APIServiceList",
		stagedCertificatesResource: "CertificateList",
		stagedIssuersResource:      "IssuerList",
	}, objects...)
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

// helmReissuesUCPCertificate does what Helm and cert-manager do once Helm applies the chart with authorization on:
// cert-manager issues radius-apiserver-ca, reissues ucp-cert from radius-apiserver-issuer, and UCP rolls out.
func (c *stageCluster) helmReissuesUCPCertificate(t *testing.T) {
	t.Helper()
	c.issueAPIServerCA(t)
	secrets := c.kube.CoreV1().Secrets(RadiusSystemNamespace)
	_, err := secrets.Create(t.Context(), apiServerTLSSecret(t, c.apiServerCA), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = c.kube.AppsV1().Deployments(RadiusSystemNamespace).Create(t.Context(), ucpDeployment(true), metav1.CreateOptions{})
	require.NoError(t, err)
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
	setAnnotation(apiService, injectCAFromSecretAnnotation, ucpAPIServerCASource(RadiusSystemNamespace))
	return apiService
}

func (c *stageCluster) impl(client HelmClient) *Impl {
	return &Impl{
		Helm:           client,
		logger:         func(string, ...any) {},
		contourCluster: &fakeContourCluster{capabilities: common.DefaultCapabilities.Copy()},
		newCertManagerClients: func(string) (kubernetes.Interface, apiextclient.Interface, error) {
			kubeClient, apiextClient := fakeCertManagerCluster{crd: true, controller: certManagerController(CertManagerNamespace, CertManagerChartDefaultVersion, "")}.clients()
			return kubeClient, apiextClient, nil
		},
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return c.dynamic, nil },
		newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return c.kube, nil },
	}
}

// dryRunAction reports whether action is a dry-run create, which the API server admits but never stores.
func dryRunAction(action clienttesting.Action) bool {
	create, ok := action.(interface{ GetCreateOptions() metav1.CreateOptions })
	return ok && slices.Equal(create.GetCreateOptions().DryRun, []string{metav1.DryRunAll})
}

// certManagerWrites returns the create, update and patch requests rad sent for cert-manager objects.
func (c *stageCluster) certManagerWrites() []string {
	writes := []string{}
	for _, action := range c.dynamic.Actions() {
		if action.GetResource().Group != "cert-manager.io" || action.GetVerb() == "get" || action.GetVerb() == "list" || action.GetVerb() == "watch" || dryRunAction(action) {
			continue
		}
		writes = append(writes, action.GetVerb()+" "+action.GetResource().Resource)
	}
	return writes
}

// requireStagedCA checks, before Helm changes the release, that rad applied the radius-apiserver-ca chain as the
// chart renders it, owned by the Radius release so Helm adopts it, and that the API server trusts both ucp-ca, which
// the running UCP pods serve, and radius-apiserver-ca, which UCP serves once Helm reissues ucp-cert.
func (c *stageCluster) requireStagedCA(t *testing.T, rendered map[string]map[string]any) {
	t.Helper()
	for _, object := range stagedCAObjects {
		staged, err := c.dynamic.Resource(object.resource).Namespace(RadiusSystemNamespace).Get(t.Context(), object.name, metav1.GetOptions{})
		require.NoError(t, err, "rad must apply %s %s before Helm reissues ucp-cert", object.kind, object.name)
		require.Equal(t, "Helm", staged.GetLabels()["app.kubernetes.io/managed-by"], "%s %s", object.kind, object.name)
		require.Equal(t, "radius", staged.GetAnnotations()["meta.helm.sh/release-name"], "%s %s", object.kind, object.name)
		require.Equal(t, RadiusSystemNamespace, staged.GetAnnotations()["meta.helm.sh/release-namespace"], "%s %s", object.kind, object.name)
		require.Equal(t, rendered[object.kind+"/"+object.name], staged.Object["spec"], "%s %s must match the rendered chart", object.kind, object.name)
		for key, value := range rendered[object.kind+"/"+object.name+"#labels"] {
			require.Equal(t, value, staged.GetLabels()[key], "%s %s label %s", object.kind, object.name, key)
		}
	}
	require.Equal(t, []string{"ucp-ca", "radius-apiserver-ca"}, trustedSubjects(t, c.kube))
	require.Equal(t, []string{"ucp-ca", "radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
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

// manifestTestChart is a chart whose only template is manifest, so a rollback to a revision with it renders manifest
// on every run, as the Radius chart does with live lookups.
func manifestTestChart(t *testing.T, manifest string) *chart.Chart {
	t.Helper()
	require.NotContains(t, manifest, "{{")
	return &chart.Chart{
		Metadata:  &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "radius", Version: "0.45.0"},
		Templates: []*common.File{{Name: "templates/manifest.yaml", Data: []byte(manifest)}},
	}
}

// renderStageTestManifest renders the Radius chart with values as a fresh install does.
func renderStageTestManifest(t *testing.T, values map[string]any) string {
	t.Helper()
	install := helm.NewInstall(newTestRenderConfiguration(common.DefaultCapabilities.Copy()))
	install.DryRunStrategy = helm.DryRunServer
	install.ReleaseName = "radius"
	install.Namespace = RadiusSystemNamespace
	rendered, err := install.RunWithContext(t.Context(), loadStageTestChart(t), values)
	require.NoError(t, err)
	accessor, err := release.NewAccessor(rendered)
	require.NoError(t, err)
	return accessor.Manifest()
}

// renderedStagedCA returns the spec, by kind/name, and the labels, by kind/name#labels, of each object of the
// radius-apiserver-ca chain in manifest.
func renderedStagedCA(t *testing.T, manifest string) map[string]map[string]any {
	t.Helper()
	result := map[string]map[string]any{}
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		object := &unstructured.Unstructured{}
		err := decoder.Decode(&object.Object)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		for _, staged := range stagedCAObjects {
			if object.GetKind() == staged.kind && object.GetName() == staged.name {
				result[staged.kind+"/"+staged.name] = object.Object["spec"].(map[string]any)
				labels := map[string]any{}
				for key, value := range object.GetLabels() {
					labels[key] = value
				}
				result[staged.kind+"/"+staged.name+"#labels"] = labels
			}
		}
	}
	for _, staged := range stagedCAObjects {
		require.Contains(t, result, staged.kind+"/"+staged.name)
	}
	return result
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

// injectByReplacing makes the fake API server behave like a cainjector that, before every read of the UCP APIService,
// replaces its caBundle with the ca.crt of the Secret that its inject-ca-from-secret annotation names. Unlike
// cainjectorMerges, a caBundle that rad patches without changing that Secret does not survive.
func (c *stageCluster) injectByReplacing(t *testing.T) {
	t.Helper()
	c.dynamic.PrependReactor("get", "apiservices", func(clienttesting.Action) (bool, runtime.Object, error) {
		object, err := c.dynamic.Tracker().Get(apiServicesResource, "", ucpAPIServiceName)
		if err != nil {
			return false, nil, nil
		}
		apiService := object.(*unstructured.Unstructured).DeepCopy()
		source := apiService.GetAnnotations()[injectCAFromSecretAnnotation]
		if source == "" {
			return false, nil, nil
		}
		namespace, name, _ := strings.Cut(source, "/")
		secret, err := c.kube.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), namespace, name)
		if err != nil {
			return false, nil, nil
		}
		bundle := base64.StdEncoding.EncodeToString(secret.(*corev1.Secret).Data[caCertificateKey])
		if current, _, _ := unstructured.NestedString(apiService.Object, "spec", "caBundle"); current == bundle {
			return false, nil, nil
		}
		if err := unstructured.SetNestedField(apiService.Object, bundle, "spec", "caBundle"); err != nil {
			return true, nil, err
		}
		return false, nil, c.dynamic.Tracker().Update(apiServicesResource, apiService, "")
	})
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
	configuration *helm.Configuration
	helmClient    HelmClient
	command       string
}

func newStageUpgrade(t *testing.T, deployed map[string]any, command string) *stageUpgrade {
	t.Helper()
	u := &stageUpgrade{
		configuration: &helm.Configuration{
			Releases:     storage.Init(driver.NewMemory()),
			KubeClient:   &kubefakehelm.PrintingKubeClient{Out: io.Discard},
			Capabilities: common.DefaultCapabilities.Copy(),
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

// mock returns a Helm client that reads Radius from the in-memory storage. It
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
		DoAndReturn(func(string) (*chart.Chart, error) { return loadStageTestChart(t), nil })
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
			expectRadiusBaseline(t, client, options)
			var err error
			if command == "install --reinstall" {
				options.Radius.Reinstall = true
				err = impl.InstallRadius(t.Context(), options, "test-context")
			} else {
				err = impl.UpgradeRadius(t.Context(), options, "test-context")
			}
			require.ErrorIs(t, err, failure)
			require.Empty(t, c.kube.Actions(), "migration failure must precede trust Secret access")
			require.Empty(t, c.dynamic.Actions(), "migration failure must precede APIService and issuer access")
		})
	}
}

// rad reads --set-file inputs once, when it prepares the chart, so a file that changes or disappears while Helm runs
// does not change the mode in which rad stages trust before Helm and waits for the APIService after it.
func Test_UpgradeRadius_ReadsSetFileOnce(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	enabledFile := filepath.Join(t.TempDir(), "enabled")
	require.NoError(t, os.WriteFile(enabledFile, []byte("true"), 0o600))
	u := newStageUpgrade(t, map[string]any{}, "upgrade")
	c := newStageCluster(t, nil, true)
	c.addOffAPIService(t, offAPIServiceVariants[0])
	rendered := renderedStagedCA(t, renderStageTestManifest(t, authzOnValues))

	client := u.mock(t, 1, func() {
		c.requireStagedCA(t, rendered)
		c.helmReissuesUCPCertificate(t)
		require.NoError(t, os.Remove(enabledFile))
	})
	impl := c.impl(client)
	state, err := impl.CheckRadiusInstall("test-context")
	require.NoError(t, err)
	options := NewDefaultClusterOptions()
	options.Radius.ChartPath = "chart"
	options.Radius.SetFileArgs = []string{"global.rbac.enabled=" + enabledFile}
	options.Contour.Disabled = true
	options.RadiusReleaseValues = state.RadiusValues

	require.NoError(t, impl.UpgradeRadius(t.Context(), options, "test-context"))
	require.Equal(t, []string{"radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
}

// (a) and (c): when an upgrade turns authorization on, rad stages radius-apiserver-ca, as the chart renders it and
// owned by the Radius release, and makes the API server trust it together with ucp-ca before Helm reissues ucp-cert.
func Test_UpgradeRadius_StagesUCPAPIServerCABeforeHelm(t *testing.T) {
	rendered := renderedStagedCA(t, renderStageTestManifest(t, authzOnValues))
	for _, command := range []string{"upgrade", "install --reinstall"} {
		for _, variant := range offAPIServiceVariants {
			t.Run(command+"/"+variant, func(t *testing.T) {
				shortenUCPAPIServiceWait(t)
				u := newStageUpgrade(t, map[string]any{}, command)
				c := newStageCluster(t, nil, true)
				c.addOffAPIService(t, variant)

				helmCalls := 0
				client := u.mock(t, 1, func() {
					helmCalls++
					c.requireStagedCA(t, rendered)
					c.helmReissuesUCPCertificate(t)
				})

				require.NoError(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=true"}))
				require.Equal(t, 1, helmCalls)
				// After Helm, rad removes ucp-ca once UCP serves the new certificate.
				require.Equal(t, ucpAPIServerCASource(RadiusSystemNamespace), apiServiceCASource(t, c.dynamic))
				require.Equal(t, []string{"radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
				requireNoTrustSecret(t, c.kube)
			})
		}
	}

	// A cainjector that replaces the caBundle copies only radius-apiserver-ca once cert-manager issues it, while an
	// annotation left by an earlier switch to authorization off still names that Secret. rad points the annotation at
	// the trust Secret before it creates the issuers, so the API server keeps trusting ucp-ca until Helm moves UCP.
	for _, command := range []string{"upgrade", "install --reinstall"} {
		t.Run(command+"/stale annotation, replacing cainjector", func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			u := newStageUpgrade(t, map[string]any{}, command)
			c := newStageCluster(t, nil, true)
			c.addOffAPIService(t, "stale annotation, ucp-ca only")
			c.injectByReplacing(t)

			helmCalls := 0
			client := u.mock(t, 1, func() {
				helmCalls++
				require.Equal(t, ucpAPIServerTrustSource(RadiusSystemNamespace), apiServiceCASource(t, c.dynamic))
				require.ElementsMatch(t, []string{"ucp-ca", "radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
				c.requireStagedCA(t, rendered)
				c.helmReissuesUCPCertificate(t)
			})

			require.NoError(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=true"}))
			require.Equal(t, 1, helmCalls)
			require.Equal(t, []string{"radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
		})
	}

	// When an upgrade turns authorization off, rad stages Secret ucp-cert and moves UCP onto it while the API server
	// trusts both radius-apiserver-ca and ucp-ca, so the ucp-ca caBundle that Helm then applies matches what UCP serves.
	// With --reset-values rad drops the stored values, but the deployed release still has authorization on.
	for _, command := range []string{"upgrade", "upgrade --reset-values", "install --reinstall"} {
		for name, deployed := range map[string]map[string]any{"enforce": authzOnValues, "dryRun": authzDryRunValues} {
			for _, injector := range []string{"merging", "replacing"} {
				t.Run(command+"/"+name+" to off/"+injector+" cainjector", func(t *testing.T) {
					shortenUCPAPIServiceWait(t)
					u := newStageUpgrade(t, deployed, command)
					c := newStageCluster(t, nil, true)
					c.onUCP(t)
					if injector == "replacing" {
						c.injectByReplacing(t)
					}

					helmCalls := 0
					client := u.mock(t, 1, func() {
						helmCalls++
						staged := c.stagedOffCertificate(t)
						// What the API server trusts while UCP moves must come from the Secret cainjector copies,
						// not only from the caBundle rad patched.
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
	}
}

// The APIService is cluster-scoped, so another Radius installation may own it. rad refuses to change it, or anything
// else, before Helm in either direction unless the Radius release owns it and it routes to UCP in the Radius namespace.
func Test_UpgradeRadius_RefusesForeignUCPAPIService(t *testing.T) {
	foreign := map[string]func(*unstructured.Unstructured){
		"other release namespace": func(o *unstructured.Unstructured) {
			setAnnotation(o, helmReleaseNamespaceAnnotation, "other-radius")
		},
		"other release name": func(o *unstructured.Unstructured) { setAnnotation(o, helmReleaseNameAnnotation, "other") },
		"not Helm managed":   func(o *unstructured.Unstructured) { o.SetLabels(nil) },
		"other Service namespace": func(o *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(o.Object, "other-radius", "spec", "service", "namespace"))
		},
	}
	for name, mutate := range foreign {
		for _, direction := range []string{"off to on", "on to off"} {
			t.Run(direction+"/"+name, func(t *testing.T) {
				shortenUCPAPIServiceWait(t)
				deployed, setArgs := map[string]any{}, []string{"global.rbac.enabled=true"}
				if direction == "on to off" {
					deployed, setArgs = authzOnValues, []string{"global.rbac.enabled=false"}
				}
				u := newStageUpgrade(t, deployed, "upgrade")
				c := newStageCluster(t, nil, true)
				if direction == "on to off" {
					c.onUCP(t)
				} else {
					c.addOffAPIService(t, offAPIServiceVariants[0])
				}
				apiService, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
				require.NoError(t, err)
				mutate(apiService)
				before, err := c.dynamic.Resource(apiServicesResource).Update(t.Context(), apiService, metav1.UpdateOptions{})
				require.NoError(t, err)
				deployment, _ := c.kube.AppsV1().Deployments(RadiusSystemNamespace).Get(t.Context(), "ucp", metav1.GetOptions{})

				err = u.run(t, c.impl(u.mock(t, 0, func() {})), setArgs)
				require.ErrorContains(t, err, "APIService "+ucpAPIServiceName)
				require.ErrorContains(t, err, "will not change it or apply the Radius Helm release")
				after, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, before, after)
				requireNoTrustSecret(t, c.kube)
				require.Empty(t, c.certManagerWrites())
				unchanged, _ := c.kube.AppsV1().Deployments(RadiusSystemNamespace).Get(t.Context(), "ucp", metav1.GetOptions{})
				require.Equal(t, deployment, unchanged)
			})
		}
	}
}

// (d): an upgrade that keeps authorization on, and a fresh install, have no earlier CA to overlap with, so rad stages
// nothing before Helm.
func Test_UpgradeRadius_DoesNotStageUCPAPIServerCA(t *testing.T) {
	t.Run("on to on", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		u := newStageUpgrade(t, authzOnValues, "upgrade")
		c := newStageCluster(t, nil, true)
		c.issueAPIServerCA(t)
		require.NoError(t, c.dynamic.Tracker().Add(c.cainjectorAPIService()))
		writesBefore := 0
		client := u.mock(t, 1, func() {
			writesBefore = len(c.certManagerWrites())
			requireNoTrustSecret(t, c.kube)
			c.helmReissuesUCPCertificate(t)
		})

		require.NoError(t, u.run(t, c.impl(client), nil))
		require.Zero(t, writesBefore)
		c.requireNotStaged(t)
	})

	// With no API server CA to move from, rad stages nothing and leaves the chain to Helm.
	for name, apiService := range map[string]func(*stageCluster) *unstructured.Unstructured{
		"fresh install":                 func(*stageCluster) *unstructured.Unstructured { return nil },
		"APIService without a caBundle": func(*stageCluster) *unstructured.Unstructured { return ucpAPIService("", "False", "MissingEndpoints") },
	} {
		t.Run(name, func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			u := newStageUpgrade(t, nil, "install")
			c := newStageCluster(t, apiService(nil), true)
			client := u.mock(t, 1, func() {
				c.requireNotStaged(t)
				// The chart creates the APIService, which cainjector fills from radius-apiserver-ca.
				_ = c.dynamic.Tracker().Delete(apiServicesResource, "", ucpAPIServiceName)
				require.NoError(t, c.dynamic.Tracker().Add(c.cainjectorAPIService()))
				c.helmReissuesUCPCertificate(t)
			})

			require.NoError(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=true"}))
			c.requireNotStaged(t)
		})
	}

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

		require.NoError(t, u.run(t, c.impl(u.mock(t, 0, func() {})), []string{"global.rbac.enabled=true"}))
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
		require.Equal(t, ucpAPIServerCASource(RadiusSystemNamespace), apiServiceCASource(t, c.dynamic))
		require.Equal(t, []string{"radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
	})
}

// (e): when cert-manager does not issue radius-apiserver-ca in time, rad stops before Helm, so UCP keeps serving
// ucp-cert from ucp-ca, which the API server still trusts. Running the command again after cert-manager issues the CA
// finishes the stage and the upgrade.
func Test_UpgradeRadius_StageUCPAPIServerCATimeout(t *testing.T) {
	expireUCPAPIServiceWait(t)
	rendered := renderedStagedCA(t, renderStageTestManifest(t, authzOnValues))
	u := newStageUpgrade(t, map[string]any{}, "upgrade")
	c := newStageCluster(t, nil, false)
	require.NoError(t, c.dynamic.Tracker().Add(c.offAPIService(t)))

	err := u.run(t, c.impl(u.mock(t, 0, func() {})), []string{"global.rbac.enabled=true"})
	require.ErrorContains(t, err, "Secret radius-system/radius-apiserver-ca is not usable")
	require.ErrorContains(t, err, `kubectl --context "test-context" -n radius-system describe certificate radius-apiserver-ca`)
	require.Equal(t, []string{"ucp-ca"}, apiServiceCABundle(t, c.dynamic), "the API server must keep trusting the CA UCP serves")
	require.Equal(t, ucpAPIServerTrustSource(RadiusSystemNamespace), apiServiceCASource(t, c.dynamic))
	deployed, err := u.helmClient.RunHelmGet(u.configuration, "radius")
	require.NoError(t, err)
	require.Equal(t, 1, deployed.Version, "rad must not call Helm")

	// cert-manager issues the CA after rad gave up; the rerun adopts the partial stage.
	c.issueCA = true
	c.issueAPIServerCA(t)
	helmCalls := 0
	client := u.mock(t, 1, func() {
		helmCalls++
		c.requireStagedCA(t, rendered)
		c.helmReissuesUCPCertificate(t)
	})
	require.NoError(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=true"}))
	require.Equal(t, 1, helmCalls)
	require.Equal(t, []string{"radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
}

// Plain Helm can leave radius-apiserver-ca behind when authorization turns off. When it turns on again, rad must wait
// for cert-manager to renew an expired CA rather than make the API server trust it.
func Test_UpgradeRadius_StageUCPAPIServerCAWaitsForAValidCA(t *testing.T) {
	expireUCPAPIServiceWait(t)
	u := newStageUpgrade(t, map[string]any{}, "upgrade")
	c := newStageCluster(t, nil, false)
	require.NoError(t, c.dynamic.Tracker().Add(c.offAPIService(t)))
	expired := apiServerCASecret(reissueTestCA(t, c.apiServerCA, time.Now().Add(-time.Hour)))
	_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), expired, metav1.CreateOptions{})
	require.NoError(t, err)

	err = u.run(t, c.impl(u.mock(t, 0, func() {})), []string{"global.rbac.enabled=true"})
	require.ErrorContains(t, err, "Secret radius-system/radius-apiserver-ca is not usable")
	require.ErrorContains(t, err, "its tls.crt CA is expired or not yet valid")
	require.Equal(t, []string{"ucp-ca"}, apiServiceCABundle(t, c.dynamic), "the API server must not trust an expired CA")
	require.Equal(t, []string{"ucp-ca"}, trustedSubjects(t, c.kube), "the overlap must not hold an expired CA")
}

// When the wait ends during a read of radius-apiserver-ca, that read fails with the deadline, and the error still names
// the problem that the read before it found.
func Test_UpgradeRadius_StageUCPAPIServerCATimeoutNamesTheProblem(t *testing.T) {
	expireUCPAPIServiceWait(t)
	u := newStageUpgrade(t, map[string]any{}, "upgrade")
	c := newStageCluster(t, nil, false)
	require.NoError(t, c.dynamic.Tracker().Add(c.offAPIService(t)))
	expired := apiServerCASecret(reissueTestCA(t, c.apiServerCA, time.Now().Add(-time.Hour)))
	_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), expired, metav1.CreateOptions{})
	require.NoError(t, err)
	// rad applies the Certificate radius-apiserver-ca just before it waits for its Secret. The first read in the wait
	// finds the expired CA; the next one ends with the deadline.
	applied, reads := false, 0
	c.dynamic.PrependReactor("create", "certificates", func(clienttesting.Action) (bool, runtime.Object, error) {
		applied = true
		return false, nil, nil
	})
	c.kube.PrependReactor("get", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if !applied || action.(clienttesting.GetAction).GetName() != ucpAPIServerCASecretName {
			return false, nil, nil
		}
		if reads++; reads == 1 {
			return false, nil, nil
		}
		return true, nil, context.DeadlineExceeded
	})

	err = u.run(t, c.impl(u.mock(t, 0, func() {})), []string{"global.rbac.enabled=true"})
	require.ErrorContains(t, err, "Secret radius-system/radius-apiserver-ca is not usable after 50ms: its tls.crt CA is expired or not yet valid. ")
	require.Equal(t, 2, reads)
}

// cert-manager keeps a ucp-apiserver-tls whose leaf matches Certificate ucp-cert without checking its CA, so UCP would
// serve a Secret that an uninstall kept, or another owner wrote, once Helm applies ucp-cert. rad refuses one without the
// markers of the release before any write, and deletes one of the release whose leaf radius-apiserver-ca did not
// issue, so cert-manager issues it again.
func Test_UpgradeRadius_StageUCPAPIServerCAChecksUCPAPIServerTLS(t *testing.T) {
	t.Run("unmarked", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		u := newStageUpgrade(t, map[string]any{}, "upgrade")
		c := newStageCluster(t, nil, true)
		apiService := c.offAPIService(t)
		require.NoError(t, c.dynamic.Tracker().Add(apiService))
		stale := newTestCA(t, "deleted-ca")
		_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), tlsSecret(ucpAPIServerTLSSecretName, issueUCPCertificate(t, stale), stale.pem), metav1.CreateOptions{})
		require.NoError(t, err)
		c.kube.ClearActions()

		err = u.run(t, c.impl(u.mock(t, 0, func() {})), []string{"global.rbac.enabled=true"})
		require.ErrorContains(t, err, "Secret radius-system/ucp-apiserver-tls is not marked for Certificate ucp-cert of Helm release radius-system/radius")
		require.ErrorContains(t, err, `kubectl --context "test-context" -n radius-system delete secret ucp-apiserver-tls`)
		require.Empty(t, c.clusterWrites(), "rad must refuse before any write")
		live, err := c.dynamic.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, apiService.Object, live.Object, "rad must not change the APIService")
		require.NotNil(t, c.secret(t, ucpAPIServerTLSSecretName), "rad must not delete a Secret the release does not own")
	})
	t.Run("stale", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		u := newStageUpgrade(t, map[string]any{}, "upgrade")
		c := newStageCluster(t, nil, true)
		require.NoError(t, c.dynamic.Tracker().Add(c.offAPIService(t)))
		_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), apiServerTLSSecret(t, newTestCA(t, "deleted-ca")), metav1.CreateOptions{})
		require.NoError(t, err)

		client := u.mock(t, 1, func() {
			_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTLSSecretName, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "rad must delete the stale Secret before Helm applies ucp-cert")
			c.helmReissuesUCPCertificate(t)
		})
		require.NoError(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=true"}))
		require.Equal(t, []string{"radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
	})
	t.Run("issued by radius-apiserver-ca", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		u := newStageUpgrade(t, map[string]any{}, "upgrade")
		c := newStageCluster(t, nil, true)
		require.NoError(t, c.dynamic.Tracker().Add(c.offAPIService(t)))
		kept, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), apiServerTLSSecret(t, c.apiServerCA), metav1.CreateOptions{})
		require.NoError(t, err)

		client := u.mock(t, 1, func() {
			require.Equal(t, kept.Data, c.secret(t, ucpAPIServerTLSSecretName).Data, "rad must keep a Secret that radius-apiserver-ca issued")
			_, err := c.kube.AppsV1().Deployments(RadiusSystemNamespace).Create(t.Context(), ucpDeployment(true), metav1.CreateOptions{})
			require.NoError(t, err)
		})
		require.NoError(t, u.run(t, c.impl(client), []string{"global.rbac.enabled=true"}))
		require.Equal(t, []string{"radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
	})
}

// A fresh install with authorization on has no UCP APIService to stage trust for, but an interrupted uninstall can
// leave ucp-apiserver-tls behind, which cert-manager keeps for Certificate ucp-cert without checking its CA.
func Test_stageUCPAPIServerCA_FreshInstallChecksRetainedUCPAPIServerTLS(t *testing.T) {
	render := func(t *testing.T) renderRadiusManifest {
		manifest := renderStageTestManifest(t, authzOnValues)
		return func(context.Context) (string, bool, error) { return manifest, true, nil }
	}
	stage := func(t *testing.T, c *stageCluster) error {
		return c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, radiusReleaseName, deployedMode(authz.ModeOff), authz.ModeEnforce, render(t))
	}
	create := func(t *testing.T, c *stageCluster, secret *corev1.Secret) {
		_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), secret, metav1.CreateOptions{})
		require.NoError(t, err)
		c.kube.ClearActions()
	}

	t.Run("owned leaf without radius-apiserver-ca", func(t *testing.T) {
		c := newStageCluster(t, nil, false)
		create(t, c, apiServerTLSSecret(t, newTestCA(t, "deleted-ca")))
		require.NoError(t, stage(t, c))
		require.Nil(t, c.secret(t, ucpAPIServerTLSSecretName), "Helm issues a new radius-apiserver-ca, so rad must delete the retained leaf")
	})
	t.Run("owned leaf from another CA", func(t *testing.T) {
		c := newStageCluster(t, nil, false)
		c.issueAPIServerCA(t)
		create(t, c, apiServerTLSSecret(t, newTestCA(t, "deleted-ca")))
		require.NoError(t, stage(t, c))
		require.Nil(t, c.secret(t, ucpAPIServerTLSSecretName), "rad must delete a leaf that radius-apiserver-ca did not issue")
	})
	t.Run("unmarked leaf", func(t *testing.T) {
		c := newStageCluster(t, nil, false)
		stale := newTestCA(t, "deleted-ca")
		create(t, c, tlsSecret(ucpAPIServerTLSSecretName, issueUCPCertificate(t, stale), stale.pem))
		err := stage(t, c)
		require.ErrorContains(t, err, "Secret radius-system/ucp-apiserver-tls is not marked for Certificate ucp-cert of Helm release radius-system/radius")
		require.ErrorContains(t, err, `kubectl --context "test-context" -n radius-system delete secret ucp-apiserver-tls`)
		require.Empty(t, c.clusterWrites(), "rad must refuse before any write")
		require.NotNil(t, c.secret(t, ucpAPIServerTLSSecretName), "rad must not delete a Secret the release does not own")
	})
	t.Run("leaf from the retained radius-apiserver-ca", func(t *testing.T) {
		c := newStageCluster(t, nil, false)
		c.issueAPIServerCA(t)
		kept := apiServerTLSSecret(t, c.apiServerCA)
		create(t, c, kept)
		require.NoError(t, stage(t, c))
		require.Empty(t, c.clusterWrites())
		require.Equal(t, kept.Data, c.secret(t, ucpAPIServerTLSSecretName).Data)
	})
}

// When the APIService already trusts only radius-apiserver-ca, rad stages nothing, but still deletes a release-owned
// ucp-apiserver-tls that the CA did not issue, so cert-manager issues it again.
func Test_stageUCPAPIServerCA_TrustedCADeletesStaleUCPAPIServerTLS(t *testing.T) {
	c := newStageCluster(t, nil, false)
	c.onUCP(t)
	secrets := c.kube.CoreV1().Secrets(RadiusSystemNamespace)
	_, err := secrets.Update(t.Context(), apiServerTLSSecret(t, newTestCA(t, "deleted-ca")), metav1.UpdateOptions{})
	require.NoError(t, err)
	manifest := renderStageTestManifest(t, authzOnValues)
	render := func(context.Context) (string, bool, error) { return manifest, true, nil }
	require.NoError(t, c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, radiusReleaseName, deployedMode(authz.ModeEnforce), authz.ModeEnforce, render))
	require.Nil(t, c.secret(t, ucpAPIServerTLSSecretName))
}

// An interrupted uninstall, or a fresh install that failed before its post-Helm reconcile, can leave an active trust
// Secret behind while the APIService trusts only radius-apiserver-ca. The chart renders the APIService from that
// Secret, so rad deletes it, pinned to what it read, before Helm renders only its earlier CAs. It keeps one it does
// not own.
func Test_stageUCPAPIServerCA_TrustedCADeletesLeftoverTrust(t *testing.T) {
	manifest := renderStageTestManifest(t, authzOnValues)
	render := func(context.Context) (string, bool, error) { return manifest, true, nil }
	t.Run("owned", func(t *testing.T) {
		c := newStageCluster(t, nil, false)
		c.onUCP(t)
		c.putTrustSecret(t, false)
		stampTrustSecret(t, c.kube)
		deleted := c.enforceDeletePreconditions(t, nil)
		require.NoError(t, c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, radiusReleaseName, deployedMode(authz.ModeEnforce), authz.ModeEnforce, render))
		requireNoTrustSecret(t, c.kube)
		require.Equal(t, []string{ucpAPIServerTrustSecretName}, *deleted)
		require.NotNil(t, c.secret(t, ucpAPIServerTLSSecretName), "rad must keep a ucp-apiserver-tls that radius-apiserver-ca issued")
	})
	t.Run("foreign", func(t *testing.T) {
		c := newStageCluster(t, nil, false)
		c.onUCP(t)
		_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), foreignTrustSecret(), metav1.CreateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, radiusReleaseName, deployedMode(authz.ModeEnforce), authz.ModeEnforce, render))
		requireForeignTrustSecretKept(t, c.kube)
	})
	// A delete that conflicts, or that a finalizer holds, leaves the active Secret, from which the chart would render
	// the APIService with only the earlier CAs, so staging must stop before Helm.
	t.Run("delete leaves it active", func(t *testing.T) {
		c := newStageCluster(t, nil, false)
		c.onUCP(t)
		c.putTrustSecret(t, false)
		stampTrustSecret(t, c.kube)
		c.kube.PrependReactor("delete", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
			if action.(clienttesting.DeleteAction).GetName() != ucpAPIServerTrustSecretName {
				return false, nil, nil
			}
			return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), ucpAPIServerTrustSecretName, errors.New("changed"))
		})
		err := c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, radiusReleaseName, deployedMode(authz.ModeEnforce), authz.ModeEnforce, render)
		require.ErrorContains(t, err, "Secret radius-system/radius-apiserver-trust still exists")
		require.ErrorContains(t, err, "Helm has not changed Radius")
	})
}

// cert-manager reissues a deleted ucp-apiserver-tls from radius-apiserver-ca at once while Certificate ucp-cert exists.
// rad deletes a stale one only once the APIService trusts radius-apiserver-ca, so if that last trust patch fails, UCP
// still serves a certificate the API server trusts.
func Test_stageUCPAPIServerCA_KeepsStaleUCPAPIServerTLSUntilTrusted(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	c := newStageCluster(t, nil, true)
	previous := newTestCA(t, "previous radius-apiserver-ca")
	require.NoError(t, c.dynamic.Tracker().Add(ucpAPIService(base64.StdEncoding.EncodeToString(previous.pem), "True", "Passed")))
	_, err := c.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), apiServerTLSSecret(t, previous), metav1.CreateOptions{})
	require.NoError(t, err)
	deployment := ucpDeployment(true)
	deployment.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: ucpCertificateVolumeName,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: ucpAPIServerTLSSecretName}}}}
	_, err = c.kube.AppsV1().Deployments(RadiusSystemNamespace).Create(t.Context(), deployment, metav1.CreateOptions{})
	require.NoError(t, err)
	c.requireTrusts(t, c.servedLeaf(t), "UCP")

	secrets := corev1.SchemeGroupVersion.WithResource("secrets")
	c.kube.PrependReactor("delete", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.DeleteAction).GetName() != ucpAPIServerTLSSecretName {
			return false, nil, nil
		}
		require.NoError(t, c.kube.Tracker().Delete(secrets, RadiusSystemNamespace, ucpAPIServerTLSSecretName))
		return true, nil, c.kube.Tracker().Add(apiServerTLSSecret(t, c.apiServerCA))
	})
	c.dynamic.PrependReactor("patch", "apiservices", func(action clienttesting.Action) (bool, runtime.Object, error) {
		var patch struct {
			Spec struct {
				CABundle []byte `json:"caBundle"`
			} `json:"spec"`
		}
		require.NoError(t, json.Unmarshal(action.(clienttesting.PatchAction).GetPatch(), &patch))
		cas, err := caCertificates(patch.Spec.CABundle)
		require.NoError(t, err)
		for _, ca := range cas {
			if ca.Subject.CommonName == "radius-apiserver-ca" {
				return true, nil, errors.New("connection reset")
			}
		}
		return false, nil, nil
	})

	manifest := renderStageTestManifest(t, authzOnValues)
	render := func(context.Context) (string, bool, error) { return manifest, true, nil }
	err = c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, radiusReleaseName, deployedMode(authz.ModeEnforce), authz.ModeEnforce, render)
	require.ErrorContains(t, err, "connection reset")
	c.requireTrusts(t, c.servedLeaf(t), "UCP")
}

// deployedMode returns a function that returns mode, as stageUCPAPIServerCA reads the deployed mode.
func deployedMode(mode authz.Mode) func() (authz.Mode, error) {
	return func() (authz.Mode, error) { return mode, nil }
}

// When UCP does not move to the staged ucp-cert in time before authorization turns off, rad stops before Helm with
// both CAs trusted. Running the command again once UCP has rolled out finishes the upgrade.
// With authorization off before and after, UCP already serves the certificate of the off chart, so rad does not read
// the cluster or render the chart.
func Test_StageUCPAPIServerCA_OffToOffSkipsCluster(t *testing.T) {
	impl := &Impl{newUCPAPIServerTrustClient: func(string) (kubernetes.Interface, error) { return nil, errors.New("no cluster") }}
	render := func(context.Context) (string, bool, error) {
		t.Fatal("rad must not render the chart")
		return "", false, nil
	}
	require.NoError(t, impl.stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, "radius", deployedMode(authz.ModeOff), authz.ModeOff, render))
	for _, deployed := range []authz.Mode{authz.ModeEnforce, authz.ModeDryRun} {
		require.ErrorContains(t, impl.stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, "radius", deployedMode(deployed), authz.ModeOff, render), "no cluster")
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

// An upgrade that keeps authorization off finishes, and goes on to Contour, when the caller may not read cert-manager
// objects: with nothing staged that rad could delete, it has nothing to clean up.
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
			wantWarning: `Warning: rad did not delete Secret radius-system/ucp-apiserver-tls because it cannot read Certificate radius-system/ucp-cert. If kubectl --context "test-context" -n radius-system get certificate ucp-cert finds no Certificate`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shortenUCPAPIServiceWait(t)
			u := newStageUpgrade(t, map[string]any{}, "upgrade")
			c := newOffAfterOnCluster(t)
			require.NoError(t, c.impl(nil).ReconcileUCPOffAPIServerTrust(t.Context(), "test-context", RadiusSystemNamespace, nil))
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

// Uninstall removes cert-manager only once no leftover remains, so it fails rather than keep an owned Secret whose
// Certificate rad may not read.
func Test_deleteUCPOffLeftovers_UninstallFailsWhenCertificateForbidden(t *testing.T) {
	c := newOffAfterOnCluster(t)
	before := c.secret(t, ucpAPIServerTLSSecretName)
	require.NotNil(t, before)
	require.True(t, ownsUCPOffSecret(before, ucpUninstallLeftoverSecrets[1]))
	// Deny only ucp-cert, so rad reaches the Certificate of ucp-apiserver-tls after the radius-apiserver-ca checks.
	c.dynamic.PrependReactor("get", "certificates", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.GetAction).GetName() != ucpAPIServerCertificateName {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "", errors.New("denied"))
	})
	err := c.impl(nil).deleteUCPOffLeftovers(t.Context(), "test-context", c.kube, c.dynamic, RadiusSystemNamespace, ucpUninstallLeftoverSecrets, true)
	require.ErrorContains(t, err, "failed to read Certificate radius-system/"+ucpAPIServerCertificateName)
	after := c.secret(t, ucpAPIServerTLSSecretName)
	require.NotNil(t, after, "uninstall must keep Secret %s when it cannot read its Certificate", ucpAPIServerTLSSecretName)
	require.Equal(t, before.Data, after.Data)
}

// A failed upgrade that turned authorization on can leave UCP serving the radius-apiserver-ca certificate while the
// deployed revision, whose values the next command reuses, still turns it off. Turning authorization off then stages
// Secret ucp-cert before Helm, as from a deployed release with authorization on, rather than trusting those values.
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

// Turning authorization off mounts Secret ucp-cert in the ucp Deployment only when the Radius release owns it, and
// only in the Deployment rad inspected: a foreign Deployment, or one replaced while rad waited, keeps its Secret.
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
				_, err = deployments.Update(t.Context(), deployment, metav1.UpdateOptions{})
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

// issueIntermediateCA returns a CA that root issued, whose PEM holds only its own certificate.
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

// ucpKeyPair returns a PEM serving certificate for UCP's Service name issued by ca and its PEM private key.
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

// Helm looks up each key of a live ucp-cert separately, so the Secret it applies when authorization turns off can
// pair a certificate with a ca.crt that did not issue it, or with another key. rad verifies the pair against ca.crt
// before it writes anything, and waits for the CA in ca.crt that issued the certificate, wherever it is in the bundle.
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

// The chart copies a live ucp-cert into the Secret it renders when authorization turns off. A valid key pair in a
// ucp-cert that the release does not own must not get its CA into the trust Secret or the caBundle, whether it existed
// before rad rendered the chart or appeared while it did.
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

// An interrupted switch to authorization off can leave ucp-cert mounted and the rollout complete. When the next attempt
// restores a ucp-cert from another CA, the Deployment template would not change, so its rollout counters would still
// say complete while every pod serves the earlier certificate, and Helm would then drop the CA those pods need. rad
// changes a pod-template annotation with the certificate's hash, so the stage waits for a new rollout.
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

// A newer ucp-cert of the same release that appears after rad rendered the chart must survive: rad applies the
// rendered pair only over the version it rendered from.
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

// apiServiceCACertificatesOf returns the CommonName and key ID of each CA in the caBundle of the UCP APIService.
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

// appliedRollback returns the release RunHelmRollback applies when the rollback renders manifest.
func appliedRollback(manifest string) *releasev1.Release {
	return &releasev1.Release{Version: 3, Manifest: manifest, Info: &releasev1.Info{Status: releasecommon.StatusDeployed, Description: "Rollback to 1"}}
}

// (b): a rollback from a revision with authorization off to one with it on stages radius-apiserver-ca from the
// target revision's manifest before Helm rolls back, after the rollback issuer guard and the dependency reconcile.
func Test_RollbackRadius_StagesUCPAPIServerCABeforeHelm(t *testing.T) {
	manifest := renderStageTestManifest(t, authzOnValues)
	rendered := renderedStagedCA(t, manifest)
	history := func(targetManifest string) []*releasev1.Release {
		return []*releasev1.Release{
			{Version: 1, Config: authzOnValues, Manifest: targetManifest, Chart: manifestTestChart(t, targetManifest), Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
			{Version: 2, Config: map[string]any{}, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
		}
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
				m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history(manifest), nil).Times(2)
				rollbacks := 0
				m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true).DoAndReturn(func(*helm.Configuration, string, int, bool) (*releasev1.Release, error) {
					rollbacks++
					c.requireStagedCA(t, rendered)
					c.helmReissuesUCPCertificate(t)
					return appliedRollback(manifest), nil
				})

				var err error
				if toRevision {
					err = c.impl(m).RollbackRadiusToRevision(t.Context(), "test-context", 1)
				} else {
					err = c.impl(m).RollbackRadius(t.Context(), "test-context")
				}
				require.NoError(t, err)
				require.Equal(t, 1, rollbacks)
				require.Equal(t, []string{"radius-apiserver-ca"}, apiServiceCABundle(t, c.dynamic))
				requireNoTrustSecret(t, c.kube)
			})
		}
	}

	// A rollback from a revision with authorization on to one with it off stages the Secret ucp-cert that the rollback
	// renders and moves UCP onto it before Helm applies its ucp-ca caBundle. The rollback renders the target chart, whose
	// lookups keep a live ucp-cert, so rad must not stage the Secret that the target revision stored.
	offManifest := renderStageTestManifest(t, map[string]any{})
	offSecret, offCABundle := renderedOffCertificate(t, offManifest)
	storedOffManifest := renderStageTestManifest(t, map[string]any{})
	storedOffSecret, _ := renderedOffCertificate(t, storedOffManifest)
	require.NotEqual(t, offSecret.Data, storedOffSecret.Data)
	offChart := manifestTestChart(t, offManifest)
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
					{Version: 1, Config: map[string]any{}, Manifest: storedOffManifest, Chart: offChart, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
					{Version: 2, Config: values, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
				}, nil).Times(2)
				m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
				rollbacks := 0
				m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true).DoAndReturn(func(*helm.Configuration, string, int, bool) (*releasev1.Release, error) {
					rollbacks++
					staged := c.stagedOffCertificate(t)
					c.helmAppliesOff(t, offSecret, offCABundle)
					requireStagedOffCertificate(t, staged)
					require.Equal(t, offSecret.Data, staged.Data, "rad must stage the Secret %s that the rollback renders, not the one the target revision stored", ucpOffCertificateSecretName)
					return appliedRollback(offManifest), nil
				})

				var err error
				if toRevision {
					err = c.impl(m).RollbackRadiusToRevision(t.Context(), "test-context", 1)
				} else {
					err = c.impl(m).RollbackRadius(t.Context(), "test-context")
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
			{Version: 1, Config: map[string]any{}, Manifest: offManifest, Chart: offChart, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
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
			err := c.impl(mock(0, func() {})).RollbackRadius(t.Context(), "test-context")
			require.ErrorContains(t, err, "UCP does not serve the certificate in Secret ucp-cert")
			require.Equal(t, []string{"radius-apiserver-ca", "ucp-ca"}, apiServiceCABundle(t, c.dynamic), "the API server must trust both CAs while pods move")
		}

		c.setUCPRolledOut(t, true)
		rollbacks := 0
		writes := len(c.clusterWrites())
		require.NoError(t, c.impl(mock(1, func() {
			rollbacks++
			require.Empty(t, c.clusterWrites()[writes:], "a retry after the stage finished must not write before Helm")
			c.helmAppliesOff(t, offSecret, offCABundle)
		})).RollbackRadius(t.Context(), "test-context"))
		require.Equal(t, 1, rollbacks)
		c.requireOffTrust(t)
	})

	// A failed upgrade to authorization off can stop while UCP still serves the radius-apiserver-ca certificate. Its
	// revision is the newest, so history alone says authorization is already off; rad checks the cluster instead and
	// stages ucp-cert before Helm rolls back to an earlier revision with authorization off. Once UCP serves it, the
	// same rollback writes nothing before Helm.
	t.Run("failed off revision above a deployed on revision", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		c := newStageCluster(t, nil, true)
		c.onUCP(t)
		releases := []*releasev1.Release{
			{Version: 1, Config: map[string]any{}, Manifest: offManifest, Chart: offChart, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
			{Version: 2, Config: authzOnValues, Manifest: manifest, Chart: manifestTestChart(t, manifest), Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
			{Version: 3, Config: map[string]any{}, Manifest: offManifest, Chart: offChart, Info: &releasev1.Info{Status: releasecommon.StatusFailed}},
		}
		mock := func(beforeHelm func()) *MockHelmClient {
			m := NewMockHelmClient(gomock.NewController(t))
			m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(releases, nil).Times(2)
			m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
			m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true).DoAndReturn(func(*helm.Configuration, string, int, bool) (*releasev1.Release, error) {
				beforeHelm()
				return appliedRollback(offManifest), nil
			})
			return m
		}

		require.NoError(t, c.impl(mock(func() {
			staged := c.stagedOffCertificate(t)
			requireStagedOffCertificate(t, staged)
			c.helmAppliesOff(t, offSecret, offCABundle)
		})).RollbackRadiusToRevision(t.Context(), "test-context", 1))
		c.requireOffTrust(t)

		writes := len(c.clusterWrites())
		require.NoError(t, c.impl(mock(func() {
			require.Empty(t, c.clusterWrites()[writes:], "rad must not write before Helm once UCP serves ucp-cert")
		})).RollbackRadiusToRevision(t.Context(), "test-context", 1))
	})

	// v0.62.0 accepts global.rbac.enabled without implementing it: its chart renders the Helm-generated Secret ucp-cert
	// and no radius-apiserver-ca. A rollback to such a revision serves UCP with authorization off, so rad neither
	// stages radius-apiserver-ca trust nor waits for that CA after Helm.
	t.Run("revision whose chart ignores its authorization values", func(t *testing.T) {
		expireUCPAPIServiceWait(t)
		c := newStageCluster(t, nil, true)
		c.onUCP(t)
		c.helmAppliesOff(t, nil, nil)
		require.NoError(t, c.impl(&MockHelmClient{}).ReconcileUCPOffAPIServerTrust(t.Context(), "test-context", RadiusSystemNamespace, nil))
		writes := len(c.clusterWrites())

		m := NewMockHelmClient(gomock.NewController(t))
		m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return([]*releasev1.Release{
			{Version: 1, Config: authzOnValues, Manifest: offManifest, Chart: offChart, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
			{Version: 2, Config: map[string]any{}, Manifest: offManifest, Chart: offChart, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
		}, nil).Times(2)
		m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
		m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true).Return(appliedRollback(offManifest), nil)

		require.NoError(t, c.impl(m).RollbackRadiusToRevision(t.Context(), "test-context", 1))
		require.Empty(t, c.clusterWrites()[writes:], "rad must not stage or wait for radius-apiserver-ca for a chart that does not implement authorization")
		c.requireOffTrust(t)
	})

	// Such a chart also stores values that a chart implementing authorization rejects, such as global.rbac.enabled and
	// global.rbac.dryRun both true. Its Secret ucp-cert still decides that it serves authorization off, so Helm runs.
	t.Run("revision whose chart ignores conflicting authorization values", func(t *testing.T) {
		expireUCPAPIServiceWait(t)
		c := newStageCluster(t, nil, true)
		c.onUCP(t)
		c.helmAppliesOff(t, nil, nil)
		require.NoError(t, c.impl(&MockHelmClient{}).ReconcileUCPOffAPIServerTrust(t.Context(), "test-context", RadiusSystemNamespace, nil))
		writes := len(c.clusterWrites())
		conflicting := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true, "dryRun": true}}}

		m := NewMockHelmClient(gomock.NewController(t))
		m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return([]*releasev1.Release{
			{Version: 1, Config: conflicting, Manifest: offManifest, Chart: offChart, Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
			{Version: 2, Config: conflicting, Manifest: offManifest, Chart: offChart, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
		}, nil).Times(2)
		m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
		m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true).Return(appliedRollback(offManifest), nil)

		require.NoError(t, c.impl(m).RollbackRadiusToRevision(t.Context(), "test-context", 1))
		require.Empty(t, c.clusterWrites()[writes:])
		c.requireOffTrust(t)
	})
}

// RunHelmRollback takes no context, so a caller that gives up during the last history recheck must stop before it
// dispatches a rollback, even when nothing else rad rechecks reads the context.
func Test_RollbackRadius_CanceledBeforeDispatch(t *testing.T) {
	offManifest := renderStageTestManifest(t, map[string]any{})
	offChart := manifestTestChart(t, offManifest)
	for _, toRevision := range []bool{false, true} {
		t.Run(fmt.Sprintf("toRevision=%t", toRevision), func(t *testing.T) {
			c := newStageCluster(t, nil, true)
			c.onUCP(t)
			c.helmAppliesOff(t, nil, nil)
			require.NoError(t, c.impl(&MockHelmClient{}).ReconcileUCPOffAPIServerTrust(t.Context(), "test-context", RadiusSystemNamespace, nil))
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

// A rollback to a chart with authorization on whose Radius Certificate ucp-cert writes Secret ucp-mtls leaves Secret
// ucp-apiserver-tls, which holds a private key, unused, so rad deletes it after Helm rolls back.
func Test_RollbackRadiusToRevision_DeletesRetiredUCPAPIServerTLSSecret(t *testing.T) {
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
		// editStatus, when set, changes the ucp Deployment status after the rollout, such as to leave it unfinished.
		editStatus func(*appsv1.Deployment)
		// unmarked removes the Radius release annotations from ucp-apiserver-tls, as on a Secret another release or an
		// operator wrote. rad refuses the rollback before Helm runs, so the Secret stays.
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
		{name: "UCP still pulls images with the Secret", moveUCP: true, wantDelete: false, editPod: func(spec *corev1.PodSpec) {
			spec.ImagePullSecrets = append(spec.ImagePullSecrets, corev1.LocalObjectReference{Name: ucpAPIServerTLSSecretName})
		}},
		{name: "the controller has not observed the new template", moveUCP: true, wantDelete: false, editStatus: func(deployment *appsv1.Deployment) {
			deployment.Generation++
		}},
		{name: "an old UCP replica still runs", moveUCP: true, wantDelete: false, editStatus: func(deployment *appsv1.Deployment) {
			deployment.Status.Replicas++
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
			m := NewMockHelmClient(gomock.NewController(t))
			historyReads := 2
			if tt.unmarked {
				historyReads = 1 // Staging refuses the foreign Secret before the pre-dispatch recheck.
			}
			m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return([]*releasev1.Release{
				{Version: 1, Config: authzOnValues, Manifest: parentManifest, Chart: manifestTestChart(t, parentManifest), Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
				{Version: 2, Config: authzOnValues, Manifest: manifest, Chart: manifestTestChart(t, manifest), Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
			}, nil).Times(historyReads)
			m.EXPECT().RunHelmGet(gomock.Any(), gomock.Any()).AnyTimes().Return(nil, driver.ErrReleaseNotFound)
			rollback := m.EXPECT().RunHelmRollback(gomock.Any(), radiusReleaseName, 1, true)
			if tt.unmarked {
				rollback.Times(0)
			}
			rollback.DoAndReturn(func(*helm.Configuration, string, int, bool) (*releasev1.Release, error) {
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
					if tt.editStatus != nil {
						tt.editStatus(deployment)
					}
					_, err = c.kube.AppsV1().Deployments(RadiusSystemNamespace).Update(t.Context(), deployment, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
				return appliedRollback(parentManifest), c.dynamic.Tracker().Add(certificate)
			})

			err := c.impl(m).RollbackRadiusToRevision(t.Context(), "test-context", 1)
			if tt.unmarked {
				require.ErrorContains(t, err, "is not marked for Certificate "+ucpAPIServerCertificateName)
			} else {
				require.NoError(t, err)
			}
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

// A chart before radius-apiserver-ca, such as v0.62.0, accepts the values of authorization on but serves UCP from the
// Secret ucp-cert of authorization off. Moving to it from a release with authorization on stages that Secret before
// Helm, as turning authorization off does; from a release with authorization off, UCP already serves it.
func Test_StageUCPAPIServerCA_ChartWithoutAPIServerCA(t *testing.T) {
	oldChart := renderStageTestManifest(t, map[string]any{})
	render := func(context.Context) (string, bool, error) { return oldChart, true, nil }

	t.Run("from authorization on", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		c := newStageCluster(t, nil, true)
		c.onUCP(t)
		require.NoError(t, c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, radiusReleaseName, deployedMode(authz.ModeEnforce), authz.ModeEnforce, render))
		requireStagedOffCertificate(t, c.stagedOffCertificate(t))
		c.requireTrusts(t, c.servedLeaf(t), "UCP before Helm")
	})
	t.Run("from authorization off", func(t *testing.T) {
		c := newStageCluster(t, nil, true)
		c.addOffAPIService(t, offAPIServiceVariants[0])
		require.NoError(t, c.impl(nil).stageUCPAPIServerCA(t.Context(), "test-context", RadiusSystemNamespace, radiusReleaseName, deployedMode(authz.ModeOff), authz.ModeEnforce, render))
		require.Nil(t, c.stagedOffCertificate(t))
		c.requireNotStaged(t)
	})
}

// Rolling back to a revision with authorization on needs cert-manager to issue its certificates, so rad checks it
// before Helm, as install and upgrade do.
func Test_RollbackRadius_ChecksCertManager(t *testing.T) {
	manifest := renderStageTestManifest(t, authzOnValues)
	history := []*releasev1.Release{
		{Version: 1, Config: authzOnValues, Manifest: manifest, Chart: manifestTestChart(t, manifest), Info: &releasev1.Info{Status: releasecommon.StatusSuperseded}},
		{Version: 2, Config: map[string]any{}, Chart: &chart.Chart{Metadata: &chart.Metadata{Version: "0.46.0"}}, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}},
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
			m.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history, nil)
			impl := c.impl(m)
			impl.newCertManagerClients = func(string) (kubernetes.Interface, apiextclient.Interface, error) {
				kubeClient, apiextClient := tt.cluster.clients()
				return kubeClient, apiextClient, nil
			}
			require.ErrorContains(t, impl.RollbackRadiusToRevision(t.Context(), "test-context", 1), tt.wantErr)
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

// trustUCPAPIServerCAs checks the APIService again on every read: it stops without patching when another release took
// it over or it routes to another Service, even with the UID rad checked.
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

// Each patch of trustUCPAPIServerCAs carries the resourceVersion rad read. When the APIService changed in between, the
// API server rejects the patch, and rad reads the APIService again and checks it before it patches again.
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

// A stale ucp-apiserver-tls that changes before rad deletes it is kept, and the hint must not print its private key.
func Test_deleteStaleUCPAPIServerTLS_ConflictHintHidesKey(t *testing.T) {
	secret := apiServerTLSSecret(t, newTestCA(t, "deleted radius-apiserver-ca"))
	kubeClient := kubefake.NewSimpleClientset(secret)
	kubeClient.PrependReactor("delete", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), ucpAPIServerTLSSecretName, errors.New("precondition failed"))
	})

	err := deleteStaleUCPAPIServerTLS(t.Context(), "test-context", kubeClient, RadiusSystemNamespace, secret, newTestCA(t, "radius-apiserver-ca").cert)
	require.ErrorContains(t, err, `Check it with kubectl --context "test-context" -n radius-system describe certificate ucp-cert and kubectl --context "test-context" -n radius-system describe secret ucp-apiserver-tls, then`)
	require.NotContains(t, err.Error(), "-o yaml")
	require.NotContains(t, err.Error(), "get secret")
}

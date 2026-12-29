/*
Copyright 2023 The Radius Authors.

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
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/radius-project/radius/pkg/authz"
)

// completedBootstrapChartFixture completes a selfSigned bootstrap in the fake store and returns a chart fixture whose
// server serves that store, as an upgrade of the installed release.
func completedBootstrapChartFixture(t *testing.T) (*initialCertificateInstaller, *certificateChartFixture) {
	t.Helper()
	b, _ := initialControllerFixture(t, "selfSigned", "radius")
	require.NoError(t, b.run(t.Context()))
	require.Equal(t, "complete", b.state.Phase)
	f := newCertificateChartFixture(t)
	f.upgrade = true
	f.values = copyValues(b.values)
	f.objects[0].SetUID(b.state.NamespaceUID)
	f.objects = append(f.objects[:1], installedUCPConfig())
	add := func(apiVersion, kind string, object runtime.Object) {
		data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(object)
		require.NoError(t, err)
		data["apiVersion"], data["kind"] = apiVersion, kind
		f.objects = append(f.objects, &unstructured.Unstructured{Object: data})
	}
	configMaps, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	for i := range configMaps.Items {
		add("v1", "ConfigMap", &configMaps.Items[i])
	}
	secrets, err := b.store.kube.CoreV1().Secrets(b.store.namespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	for i := range secrets.Items {
		secret := secrets.Items[i].DeepCopy()
		if _, root := b.state.Roots["cert-manager.io/certificates/"+secret.Name]; root {
			// cert-manager copies the root Certificate's secretTemplate onto the issued signer.
			annotations := secret.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations["radapp.io/release-name"], annotations["radapp.io/release-namespace"] = radiusReleaseName, RadiusSystemNamespace
			secret.SetAnnotations(annotations)
		}
		add("v1", "Secret", secret)
	}
	for kind, resource := range map[string]schema.GroupVersionResource{"Certificate": rotationCertificateResource, "Issuer": rotationIssuerResource} {
		list, err := b.store.dynamic.Resource(resource).Namespace(b.store.namespace).List(t.Context(), metav1.ListOptions{})
		require.NoError(t, err)
		for i := range list.Items {
			object := list.Items[i].DeepCopy()
			object.SetAPIVersion("cert-manager.io/v1")
			object.SetKind(kind)
			f.objects = append(f.objects, object)
		}
	}
	return b, f
}

func renderedKeys(t *testing.T, rendered map[string]string) map[string]*unstructured.Unstructured {
	t.Helper()
	keys := map[string]*unstructured.Unstructured{}
	for _, object := range chartObjects(t, rendered) {
		keys[object.GetKind()+"/"+object.GetName()] = object
	}
	return keys
}

func TestOffChartRetainsCompletedBootstrapRoots(t *testing.T) {
	b, f := completedBootstrapChartFixture(t)
	setValue(f.values, false, "global", "rbac", "enabled")
	rendered, err := f.renderChart(t)
	require.NoError(t, err)
	keys := renderedKeys(t, rendered)
	for key := range b.state.Roots {
		resource, name, err := initialRootResource(key)
		require.NoError(t, err)
		kind := map[string]string{"certificates": "Certificate", "issuers": "Issuer"}[resource.Resource]
		object := keys[kind+"/"+name]
		require.NotNil(t, object, "Off must keep declaring %s", key)
		live, err := b.store.dynamic.Resource(resource).Namespace(b.store.namespace).Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, live.Object["spec"], object.Object["spec"], "Off must not change %s", key)
		require.Equal(t, string(b.journal.UID), object.GetAnnotations()[initialCertificateIntent])
	}
	for _, removed := range []string{"Certificate/ucp-cert", "Issuer/radius-apiserver-issuer", "Issuer/radius-ca-issuer", "Secret/" + ucpAPIServerTrustSecretName} {
		require.Nil(t, keys[removed], "Off must not render %s", removed)
	}
	require.NotNil(t, keys["Secret/"+ucpOffCertificateSecretName])

	// The same retained state renders again with authorization on, which re-enabling applies.
	for _, mode := range []string{"enforce", "dryRun"} {
		t.Run(mode, func(t *testing.T) {
			setValue(f.values, mode == "enforce", "global", "rbac", "enabled")
			setValue(f.values, mode == "dryRun", "global", "rbac", "dryRun")
			rendered, err := f.renderChart(t)
			require.NoError(t, err)
			keys := renderedKeys(t, rendered)
			require.NotNil(t, keys["Certificate/ucp-cert"])
			service := keys["APIService/"+ucpAPIServiceName]
			require.NotNil(t, service)
			bundle, _, _ := unstructured.NestedString(service.Object, "spec", "caBundle")
			require.Equal(t, base64.StdEncoding.EncodeToString(b.state.Anchors["aggregation"].CA), bundle,
				"re-enabling must trust the retained aggregation CA")
		})
	}
}

func TestOffChartWithoutCompletedBootstrapRendersNoRoots(t *testing.T) {
	f := newCertificateChartFixture(t)
	f.upgrade = true
	f.objects = append(f.objects, installedUCPConfig())
	setValue(f.values, false, "global", "rbac", "enabled")
	rendered, err := f.renderChart(t)
	require.NoError(t, err)
	keys := renderedKeys(t, rendered)
	for _, root := range []string{"Certificate/radius-ca", "Certificate/radius-apiserver-ca", "Issuer/radius-selfsigned-bootstrap"} {
		require.Nil(t, keys[root])
	}
}

// Switching an enabled installation, in Enforce or DryRun, to Off keeps the completed bootstrap, and switching back
// reuses it. The store does not depend on the enabled mode, so both round trips share these checks; the chart tests
// above cover the mode-specific renders.
func TestCertificateOffRoundTripReusesRetainedBootstrap(t *testing.T) {
	for _, mode := range []string{"enforce", "dryRun"} {
		t.Run(mode+"->Off->"+mode, func(t *testing.T) {
			b, _ := completedBootstrapChartFixture(t)
			require.NoError(t, b.store.excludeCertificateOffTransition(t.Context()), "Off must be allowed after a completed bootstrap")
			bootstrap, err := b.store.retainedOffBootstrap(t.Context())
			require.NoError(t, err)
			require.Equal(t, b.journal.UID, bootstrap.journal.UID)
			require.Equal(t, b.state.Anchors["aggregation"].CA, bootstrap.state.Anchors["aggregation"].CA,
				"turning authorization on again must reuse the retained aggregation CA")
		})
	}
}

func requireReenableRefused(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, errAuthorizationOnFromOff)
	require.ErrorContains(t, err, "rad uninstall kubernetes --purge")
}

func TestCertificateOffRoundTripRefusesRotationInFlight(t *testing.T) {
	b, _ := completedBootstrapChartFixture(t)
	_, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Create(t.Context(),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: rotationJournalName, Namespace: b.store.namespace}}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, b.store.excludeCertificateOffTransition(t.Context()),
		"authorization Off is not supported while "+rotationJournalName+" records lifecycle intent")
	_, err = b.store.retainedOffBootstrap(t.Context())
	requireReenableRefused(t, err)
}

func TestCertificateOffRoundTripRefusesTamperedMaterial(t *testing.T) {
	t.Run("root Certificate", func(t *testing.T) {
		b, _ := completedBootstrapChartFixture(t)
		certificates := b.store.dynamic.Resource(rotationCertificateResource).Namespace(b.store.namespace)
		root, err := certificates.Get(t.Context(), ucpAPIServerCASecretName, metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, unstructured.SetNestedField(root.Object, "720h", "spec", "duration"))
		_, err = certificates.Update(t.Context(), root, metav1.UpdateOptions{})
		require.NoError(t, err)
		_, err = b.store.retainedOffBootstrap(t.Context())
		requireReenableRefused(t, err)
		require.ErrorContains(t, err, "the retained certificate material changed")
	})
	t.Run("signer Secret", func(t *testing.T) {
		b, _ := completedBootstrapChartFixture(t)
		signer := b.state.Anchors["aggregation"].Signer.Name
		secrets := b.store.kube.CoreV1().Secrets(b.store.namespace)
		secret, err := secrets.Get(t.Context(), signer, metav1.GetOptions{})
		require.NoError(t, err)
		secret.Data[corev1.TLSCertKey] = newTestCA(t, "replacement").pem
		_, err = secrets.Update(t.Context(), secret, metav1.UpdateOptions{})
		require.NoError(t, err)
		_, err = b.store.retainedOffBootstrap(t.Context())
		requireReenableRefused(t, err)
	})
	t.Run("missing journal", func(t *testing.T) {
		b, _ := completedBootstrapChartFixture(t)
		require.NoError(t, b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Delete(t.Context(), initialCertificateJournal, metav1.DeleteOptions{}))
		_, err := b.store.retainedOffBootstrap(t.Context())
		requireReenableRefused(t, err)
	})
}

// Turning authorization on from Off holds the identity-operation Lease across the run, so a rotation or provider
// transition cannot start between the check and Helm, and the pre-Helm check refuses material changed mid-run.
func TestWithReenableFromOffOperationHoldsLease(t *testing.T) {
	b, _ := completedBootstrapChartFixture(t)
	if _, err := b.store.kube.CoreV1().Namespaces().Get(t.Context(), b.store.namespace, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		_, err = b.store.kube.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: b.store.namespace, UID: "ns-uid"}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	impl := trustImpl(b.store.kube, b.store.dynamic)
	ran := false
	err := impl.withReenableFromOffOperation(t.Context(), "test", b.store.namespace, func(ctx context.Context) error {
		ran = true
		require.NoError(t, checkCertificateOffOperation(ctx))
		require.ErrorContains(t, withIdentityOperation(ctx, b.store.kube, b.store.namespace, func(*identityOperation) error { return nil }),
			"cannot acquire identity operation lock")

		certificates := b.store.dynamic.Resource(rotationCertificateResource).Namespace(b.store.namespace)
		root, err := certificates.Get(ctx, ucpAPIServerCASecretName, metav1.GetOptions{})
		require.NoError(t, err)
		original := root.DeepCopy()
		require.NoError(t, unstructured.SetNestedField(root.Object, "720h", "spec", "duration"))
		root, err = certificates.Update(ctx, root, metav1.UpdateOptions{})
		require.NoError(t, err)
		requireReenableRefused(t, checkCertificateOffOperation(ctx))
		original.SetResourceVersion(root.GetResourceVersion())
		_, err = certificates.Update(ctx, original, metav1.UpdateOptions{})
		return err
	})
	require.NoError(t, err)
	require.True(t, ran)
	require.NoError(t, withIdentityOperation(t.Context(), b.store.kube, b.store.namespace, func(*identityOperation) error { return nil }),
		"the Lease is released after the run")

	t.Run("refuses tampered material before running", func(t *testing.T) {
		require.NoError(t, b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Delete(t.Context(), initialCertificateJournal, metav1.DeleteOptions{}))
		err := impl.withReenableFromOffOperation(t.Context(), "test", b.store.namespace, func(context.Context) error {
			t.Fatal("run must not start")
			return nil
		})
		requireReenableRefused(t, err)
	})
}

// renderedManifest joins the rendered objects as Helm stores a release manifest.
func renderedManifest(t *testing.T, rendered map[string]string) string {
	t.Helper()
	var manifest strings.Builder
	for _, object := range chartObjects(t, rendered) {
		data, err := sigsyaml.Marshal(object.Object)
		require.NoError(t, err)
		manifest.WriteString("---\n" + string(data))
	}
	return manifest.String()
}

// Re-enabling issues UCP's serving certificate from what the enabled chart renders against the retained state.
func TestRenderedReenableServing(t *testing.T) {
	_, f := completedBootstrapChartFixture(t)
	rendered, err := f.renderChart(t)
	require.NoError(t, err)
	manifest := renderedManifest(t, rendered)
	issuer, certificate, secretName, err := renderedReenableServing(manifest, RadiusSystemNamespace)
	require.NoError(t, err)
	require.Equal(t, radiusAPIServerIssuerName, issuer.GetName())
	require.Equal(t, ucpAPIServerCertificateName, certificate.GetName())
	require.Equal(t, ucpAPIServerTLSSecretName, secretName)

	setValue(f.values, false, "global", "rbac", "enabled")
	rendered, err = f.renderChart(t)
	require.NoError(t, err)
	_, _, _, err = renderedReenableServing(renderedManifest(t, rendered), RadiusSystemNamespace)
	require.ErrorContains(t, err, "has no Issuer")
}

// A retained, pinned radius-apiserver-trust is never rewritten during an overlap; rad stages the overlap in its own
// transition Secret instead, and refuses a transition Secret it does not own.
func TestUCPOverlapTrustSecretUsesTransitionForRetainedTrust(t *testing.T) {
	b, _ := completedBootstrapChartFixture(t)
	trust, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, isRetainedAggregationTrust(trust))
	name, err := ucpOverlapTrustSecret(t.Context(), b.store.kube, "test", b.store.namespace, ucpAPIServerTLSSecretName)
	require.NoError(t, err)
	require.Equal(t, ucpAPIServerTransitionSecretName, name)

	_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Create(t.Context(),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerTransitionSecretName, Namespace: b.store.namespace}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = ucpOverlapTrustSecret(t.Context(), b.store.kube, "test", b.store.namespace, ucpAPIServerTLSSecretName)
	require.Error(t, err)
}

func TestDeleteUCPAPIServerTransition(t *testing.T) {
	ca := newTestCA(t, ucpAPIServerCASecretName)
	for _, tc := range []struct {
		name     string
		injected string
		owned    bool
		deleted  bool
		err      string
	}{
		{name: "settled", injected: RadiusSystemNamespace + "/" + ucpAPIServerTrustSecretName, owned: true, deleted: true},
		{name: "still injected", injected: RadiusSystemNamespace + "/" + ucpAPIServerTransitionSecretName, owned: true, err: "still injects"},
		{name: "foreign", injected: RadiusSystemNamespace + "/" + ucpAPIServerTrustSecretName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube := kubefake.NewSimpleClientset()
			if tc.owned {
				_, err := writeUCPAPIServerTrustNamed(t.Context(), kube, RadiusSystemNamespace, ucpAPIServerTransitionSecretName, []*x509.Certificate{ca.cert})
				require.NoError(t, err)
			} else {
				_, err := kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(),
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerTransitionSecretName, Namespace: RadiusSystemNamespace}}, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			api := ucpAPIService(base64.StdEncoding.EncodeToString(ca.pem), "True", "Passed")
			api.SetAnnotations(map[string]string{injectCAFromSecretAnnotation: tc.injected})
			err := trustImpl(kube, ucpAPIServiceDynamicClient(api)).deleteUCPAPIServerTransition(t.Context(), "test", RadiusSystemNamespace)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
			_, err = kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTransitionSecretName, metav1.GetOptions{})
			require.Equal(t, tc.deleted, apierrors.IsNotFound(err))
		})
	}
}

// retainedAggregationSigner returns the radius-apiserver-ca that the completed bootstrap retained, as a test CA that
// can issue UCP certificates the way cert-manager does from Issuer radius-apiserver-issuer.
func retainedAggregationSigner(t *testing.T, b *initialCertificateInstaller) testCA {
	t.Helper()
	secret, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), ucpAPIServerCASecretName, metav1.GetOptions{})
	require.NoError(t, err)
	pair, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	require.NoError(t, err)
	key, ok := pair.PrivateKey.(*ecdsa.PrivateKey)
	require.True(t, ok, "the fixture signer must use an ECDSA key")
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	require.NoError(t, err)
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]})}
}

// renewRetainedAggregationSigner renews radius-apiserver-ca in place with the same key and subject, as cert-manager does,
// and returns the renewed CA.
func renewRetainedAggregationSigner(t *testing.T, b *initialCertificateInstaller, signer testCA) testCA {
	t.Helper()
	template := *signer.cert
	template.SerialNumber = big.NewInt(time.Now().UnixNano())
	template.NotBefore = time.Now().Add(-time.Minute).Truncate(time.Second)
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, signer.key.Public(), signer.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	require.False(t, cert.Equal(signer.cert))
	renewed := testCA{cert: cert, key: signer.key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
	secrets := b.store.kube.CoreV1().Secrets(b.store.namespace)
	secret, err := secrets.Get(t.Context(), ucpAPIServerCASecretName, metav1.GetOptions{})
	require.NoError(t, err)
	secret.Data[corev1.TLSCertKey] = renewed.pem
	secret.Data[caCertificateKey] = renewed.pem
	_, err = secrets.Update(t.Context(), secret, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = b.store.retainedOffBootstrap(t.Context())
	require.NoError(t, err, "a same-key renewal keeps the retained bootstrap valid")
	return renewed
}

// An Off release that kept a completed bootstrap moves UCP to a certificate from the retained radius-apiserver-ca
// before Helm turns authorization on, without creating CAs, and without rewriting the retained public trust Secret.
func TestStageUCPReenableFromOffUsesRetainedCA(t *testing.T) {
	shortenUCPAPIServiceWait(t)
	for _, tc := range []struct {
		mode    authz.Mode
		renewed bool
	}{{authz.ModeEnforce, false}, {authz.ModeDryRun, false}, {authz.ModeEnforce, true}} {
		mode := tc.mode
		t.Run(fmt.Sprintf("%s/renewed=%t", mode, tc.renewed), func(t *testing.T) {
			b, f := completedBootstrapChartFixture(t)
			kube := b.store.kube.(*kubefake.Clientset)
			dyn := b.store.dynamic.(*dynamicfake.FakeDynamicClient)
			signer := retainedAggregationSigner(t, b)
			if tc.renewed {
				signer = renewRetainedAggregationSigner(t, b, signer)
			}
			ucpCA := newTestCA(t, "ucp-ca")

			deployment := ucpDeployment(true)
			deployment.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: ucpCertificateVolumeName,
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: ucpOffCertificateSecretName}}}}
			_, err := kube.AppsV1().Deployments(RadiusSystemNamespace).Create(t.Context(), deployment, metav1.CreateOptions{})
			require.NoError(t, err)
			api := ucpAPIService(base64.StdEncoding.EncodeToString(ucpCA.pem), "True", "Passed")
			api.SetUID("apiservice-uid")
			api.SetResourceVersion("1")
			api.SetAnnotations(map[string]string{helmReleaseNameAnnotation: radiusReleaseName, helmReleaseNamespaceAnnotation: RadiusSystemNamespace})
			require.NoError(t, dyn.Tracker().Add(api))
			issue := func(action clienttesting.Action) (bool, runtime.Object, error) {
				if action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).GetName() == ucpAPIServerCertificateName {
					_, err := kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), apiServerTLSSecret(t, signer), metav1.CreateOptions{})
					if err != nil && !apierrors.IsAlreadyExists(err) {
						return true, nil, err
					}
				}
				return false, nil, nil
			}
			dyn.PrependReactor("create", "certificates", issue)
			dyn.PrependReactor("update", "certificates", issue)

			trustBefore, err := kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
			require.NoError(t, err)
			journalBefore, err := kube.CoreV1().ConfigMaps(RadiusSystemNamespace).Get(t.Context(), initialCertificateJournal, metav1.GetOptions{})
			require.NoError(t, err)

			setValue(f.values, mode == authz.ModeEnforce, "global", "rbac", "enabled")
			setValue(f.values, mode == authz.ModeDryRun, "global", "rbac", "dryRun")
			rendered, err := f.renderChart(t)
			require.NoError(t, err)
			manifest := renderedManifest(t, rendered)
			impl := trustImpl(kube, dyn)
			dyn.ClearActions()
			require.NoError(t, impl.checkReenableFromOff(t.Context(), "test", RadiusSystemNamespace))
			err = impl.stageUCPAPIServerCA(t.Context(), "test", RadiusSystemNamespace, radiusReleaseName, authz.ModeOff, mode,
				func(context.Context) (string, bool, error) { return manifest, true, nil })
			require.NoError(t, err)

			// UCP serves a certificate from the retained CA, which the APIService trusts alongside the Off CA.
			mounted, err := kube.AppsV1().Deployments(RadiusSystemNamespace).Get(t.Context(), "ucp", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, ucpAPIServerTLSSecretName, ucpCertificateSecret(mounted))
			live, err := dyn.Resource(apiServicesResource).Get(t.Context(), ucpAPIServiceName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, RadiusSystemNamespace+"/"+ucpAPIServerTransitionSecretName, live.GetAnnotations()[injectCAFromSecretAnnotation])
			cas, err := apiServiceCACertificates(live)
			require.NoError(t, err)
			require.True(t, containsCertificates(cas, []*x509.Certificate{ucpCA.cert, signer.cert}))

			// The retained material is reused unchanged.
			trustAfter, err := kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, trustBefore.Data, trustAfter.Data)
			journalAfter, err := kube.CoreV1().ConfigMaps(RadiusSystemNamespace).Get(t.Context(), initialCertificateJournal, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, journalBefore.Data, journalAfter.Data)
			for _, action := range dyn.Actions() {
				if action.GetVerb() == "create" && action.GetResource() == rotationCertificateResource {
					name := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured).GetName()
					require.Equal(t, ucpAPIServerCertificateName, name, "re-enabling must not create CA Certificates")
				}
			}
			_, err = b.store.retainedOffBootstrap(t.Context())
			require.NoError(t, err, "staging must leave the retained bootstrap intact")

			// Once Helm applies the APIService the chart rendered, which injects from the selfSigned source rather than
			// the transition Secret, rad deletes its transition Secret.
			renderedAPIService := renderedKeys(t, rendered)["APIService/"+ucpAPIServiceName]
			require.NotNil(t, renderedAPIService)
			source := renderedAPIService.GetAnnotations()[injectCAFromSecretAnnotation]
			require.Equal(t, RadiusSystemNamespace+"/"+ucpAPIServerCASecretName, source, "the chart's selfSigned source is the retained signer")
			live.SetAnnotations(map[string]string{helmReleaseNameAnnotation: radiusReleaseName, helmReleaseNamespaceAnnotation: RadiusSystemNamespace,
				injectCAFromSecretAnnotation: source})
			_, err = dyn.Resource(apiServicesResource).Update(t.Context(), live, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.NoError(t, impl.deleteUCPAPIServerTransition(t.Context(), "test", RadiusSystemNamespace))
			_, err = kube.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTransitionSecretName, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err))
		})
	}
}

// Staging refuses tampered retained material before it renders or writes anything.
func TestStageUCPReenableFromOffRefusesTamperedMaterial(t *testing.T) {
	b, _ := completedBootstrapChartFixture(t)
	certificates := b.store.dynamic.Resource(rotationCertificateResource).Namespace(b.store.namespace)
	root, err := certificates.Get(t.Context(), ucpAPIServerCASecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(root.Object, "720h", "spec", "duration"))
	_, err = certificates.Update(t.Context(), root, metav1.UpdateOptions{})
	require.NoError(t, err)
	kube := b.store.kube.(*kubefake.Clientset)
	dyn := b.store.dynamic.(*dynamicfake.FakeDynamicClient)
	kube.ClearActions()
	dyn.ClearActions()
	rendered := false
	impl := trustImpl(kube, dyn)
	requireReenableRefused(t, impl.checkReenableFromOff(t.Context(), "test", RadiusSystemNamespace))
	err = impl.stageUCPAPIServerCA(t.Context(), "test", RadiusSystemNamespace, radiusReleaseName, authz.ModeOff, authz.ModeEnforce,
		func(context.Context) (string, bool, error) { rendered = true; return "", false, nil })
	requireReenableRefused(t, err)
	require.False(t, rendered)
	for _, action := range append(kube.Actions(), dyn.Actions()...) {
		require.Contains(t, []string{"get", "list"}, action.GetVerb())
	}
}

// A failed Off upgrade leaves the newest revision undeployed, so deployedAuthzMode returns "" although that upgrade
// may already have moved UCP onto its Off certificate. Turning authorization on again must still take the guarded
// re-enable path, under the Lease and behind the retained-material check, as it does from a deployed Off revision.
func TestFailedOffUpgradeReenablesThroughGuardedPath(t *testing.T) {
	b, f := completedBootstrapChartFixture(t)
	revision := func(version int, status releasecommon.Status, mode authz.Mode, change func(map[string]any)) *releasev1.Release {
		values := copyValues(f.values)
		setValue(values, mode == authz.ModeEnforce, "global", "rbac", "enabled")
		setValue(values, mode == authz.ModeDryRun, "global", "rbac", "dryRun")
		if change != nil {
			change(values)
		}
		saved := f.values
		f.values = values
		rendered, err := f.renderChart(t)
		f.values = saved
		require.NoError(t, err)
		return &releasev1.Release{Name: radiusReleaseName, Namespace: RadiusSystemNamespace, Version: version, Config: values,
			Manifest: renderedManifest(t, rendered), Info: &releasev1.Info{Status: status}}
	}
	enforce := revision(1, releasecommon.StatusDeployed, authz.ModeEnforce, nil)
	dryRun := revision(1, releasecommon.StatusDeployed, authz.ModeDryRun, nil)
	failedOff := revision(2, releasecommon.StatusFailed, authz.ModeOff, nil)
	for _, tc := range []struct {
		name    string
		history []*releasev1.Release
		want    bool
	}{
		{name: "enforce then failed Off", history: []*releasev1.Release{enforce, failedOff}, want: true},
		{name: "dryRun then failed Off", history: []*releasev1.Release{dryRun, failedOff}, want: true},
		{name: "deployed Off then failed enforce", history: []*releasev1.Release{revision(1, releasecommon.StatusDeployed, authz.ModeOff, nil),
			revision(2, releasecommon.StatusFailed, authz.ModeEnforce, nil)}, want: true},
		{name: "enforce then failed dryRun", history: []*releasev1.Release{enforce, revision(2, releasecommon.StatusFailed, authz.ModeDryRun, nil)}},
		{name: "deployed enforce", history: []*releasev1.Release{enforce}},
		{name: "never deployed", history: []*releasev1.Release{failedOff}},
		{name: "BYO enforce then failed Off", history: []*releasev1.Release{{Name: radiusReleaseName, Namespace: RadiusSystemNamespace, Version: 1,
			Config:   map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true, "certificates": map[string]any{"mode": "caSecret"}}}},
			Manifest: enforce.Manifest, Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}, failedOff}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := reenablesFromOff(tc.history)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	if _, err := b.store.kube.CoreV1().Namespaces().Get(t.Context(), b.store.namespace, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		_, err = b.store.kube.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: b.store.namespace, UID: "ns-uid"}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	impl := trustImpl(b.store.kube, b.store.dynamic)
	history := []*releasev1.Release{enforce, failedOff}
	options := NewDefaultClusterOptions()
	options.Radius.Namespace = b.store.namespace
	target := &certificateTarget{Mode: "selfSigned"}
	require.NoError(t, impl.checkCertificateTransition(t.Context(), options, "test", history, target))
	ran := false
	require.NoError(t, impl.withCertificateTransition(t.Context(), "test", b.store.namespace, authz.ModeEnforce, history, func(ctx context.Context) error {
		ran = true
		_, guarded := ctx.Value(reenableFromOffOperationKey{}).(*reenableFromOffOperation)
		require.True(t, guarded, "the run must hold the re-enable operation")
		require.ErrorContains(t, withIdentityOperation(ctx, b.store.kube, b.store.namespace, func(*identityOperation) error { return nil }),
			"cannot acquire identity operation lock")
		return nil
	}))
	require.True(t, ran)

	// The guarded path refuses changed retained material in both the preflight and the run.
	certificates := b.store.dynamic.Resource(rotationCertificateResource).Namespace(b.store.namespace)
	root, err := certificates.Get(t.Context(), ucpAPIServerCASecretName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(root.Object, "720h", "spec", "duration"))
	_, err = certificates.Update(t.Context(), root, metav1.UpdateOptions{})
	require.NoError(t, err)
	requireReenableRefused(t, impl.checkCertificateTransition(t.Context(), options, "test", history, target))
	requireReenableRefused(t, impl.withCertificateTransition(t.Context(), "test", b.store.namespace, authz.ModeEnforce, history, func(context.Context) error {
		t.Fatal("run must not start")
		return nil
	}))
}

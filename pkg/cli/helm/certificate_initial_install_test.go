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
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	helm "helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/release"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestFailedOffInstallRetry(t *testing.T) {
	for _, scenario := range []string{"plain retry", "unfinished journal", "enable authorization", "changed release", "provider change"} {
		t.Run(scenario, func(t *testing.T) {
			store := bootstrapStoreFixture(t)
			if scenario == "unfinished journal" {
				b, _ := initialControllerFixture(t, "selfSigned", "radius")
				b.applyFixture = func(context.Context) error { return errors.New("first install failed") }
				require.ErrorContains(t, b.run(t.Context()), "first install failed")
				store = b.store
			}
			selected := certificateTestChart(t)
			previous := &releasev1.Release{
				Name: store.release, Namespace: store.namespace, Version: 1,
				Chart: selected, Config: map[string]any{},
				Info: &releasev1.Info{Status: releasecommon.StatusFailed},
			}
			options := NewDefaultClusterOptions()
			options.RadiusInstalled, options.Radius.Reinstall = true, true
			options.RadiusReleaseChart, options.RadiusReleaseValues = selected, previous.Config
			current := map[string]any{}
			if scenario == "enable authorization" || scenario == "provider change" {
				setValue(current, true, "global", "rbac", "enabled")
			}
			if scenario == "provider change" {
				setValue(current, "external", "global", "rbac", "tls", "provider")
			}
			h := NewMockHelmClient(gomock.NewController(t))
			h.EXPECT().RunHelmHistory(gomock.Any(), store.release).Return([]*releasev1.Release{previous}, nil)
			impl := &Impl{Helm: h, newRotationStore: func(string, string) (*rotationStore, error) { return store, nil }}
			kube := store.kube.(*kubefake.Clientset)
			kube.ClearActions()
			defer func() {
				for _, action := range kube.Actions() {
					require.Contains(t, []string{"get", "list"}, action.GetVerb(), "retry preflight must not mutate the cluster")
				}
			}()
			target, plan, _, err := impl.selectActionCertificates(t.Context(), &options, selected, nil, current, "", true)
			switch scenario {
			case "enable authorization":
				require.ErrorContains(t, err, "requires its published journal")
				return
			case "provider change":
				require.ErrorIs(t, err, errProviderOutageConsent)
				return
			}
			require.NoError(t, err)
			installer, err := impl.prepareAggregationBootstrap(t.Context(), options, selected, nil, target.Values, "", plan, target)
			if scenario == "unfinished journal" {
				require.ErrorContains(t, err, "unfinished bootstrap cannot be bypassed")
				return
			}
			require.NoError(t, err)
			require.Nil(t, installer, "Off retry must not require an active bootstrap")
			changed := *previous
			if scenario == "changed release" {
				changed.Labels = map[string]string{"changed": "after-preflight"}
			}
			h.EXPECT().RunHelmHistory(gomock.Any(), store.release).Return([]*releasev1.Release{&changed}, nil)
			require.NotNil(t, plan.recheck)
			err = plan.recheck()
			if scenario == "changed release" {
				require.ErrorContains(t, err, "changed since certificate preflight")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestFailedBootstrapRetryRejectsChangedTransaction(t *testing.T) {
	for _, change := range []string{"label", "values", "provider", "chart", "complete", "namespace", "upgrade", "preflight"} {
		t.Run(change, func(t *testing.T) {
			b, _ := initialControllerFixture(t, "selfSigned", "external")
			b.applyFixture = func(context.Context) error { return errors.New("fixture install failed") }
			require.ErrorContains(t, b.run(t.Context()), "fixture install failed")
			previous := &releasev1.Release{Name: b.store.release, Namespace: b.store.namespace, Version: 1,
				Chart: cloneChart(b.selected), Config: copyValues(b.values),
				Labels: map[string]string{initialCertificateIntent: b.state.ID},
				Info:   &releasev1.Info{Status: releasecommon.StatusFailed}}
			selected := cloneChart(b.selected)
			switch change {
			case "label":
				previous.Labels[initialCertificateIntent] = "unrelated"
			case "values":
				previous.Config["unrelated"] = true
			case "provider":
				setValue(previous.Config, "radius", "global", "rbac", "tls", "provider")
			case "chart":
				selected.Metadata.Version = "99.0.0"
			case "complete":
				b.state.Phase = "complete"
				data, err := json.Marshal(b.state)
				require.NoError(t, err)
				journal := b.journal.DeepCopy()
				journal.Data[rotationJournalKey] = string(data)
				_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Update(t.Context(), journal, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "namespace":
				ns, err := b.store.kube.CoreV1().Namespaces().Get(t.Context(), b.store.namespace, metav1.GetOptions{})
				require.NoError(t, err)
				ns.UID = "replaced"
				_, err = b.store.kube.CoreV1().Namespaces().Update(t.Context(), ns, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			options := b.options
			options.Radius.Reinstall, options.RadiusInstalled = true, true
			options.Radius.ChartPath = "chart"
			options.Contour.Disabled = true
			options.RadiusReleaseValues, options.RadiusReleaseChart = previous.Config, previous.Chart
			h := NewMockHelmClient(gomock.NewController(t))
			h.EXPECT().LoadChart("chart").Return(selected, nil).MaxTimes(1)
			h.EXPECT().RunHelmHistory(gomock.Any(), b.store.release).Return([]*releasev1.Release{previous}, nil).MaxTimes(1)
			b.impl.Helm = h
			run := b.impl.InstallRadius
			if change == "upgrade" {
				run = b.impl.UpgradeRadius
			} else if change == "preflight" {
				run = b.impl.CheckRadiusCertificates
			}
			kube := b.store.kube.(*kubefake.Clientset)
			kube.ClearActions()
			require.Error(t, run(t.Context(), options, ""))
			for _, action := range kube.Actions() {
				require.Contains(t, []string{"get", "list"}, action.GetVerb(), "%s mutated %s", change, action.GetResource())
			}
		})
	}
}

func TestFailedBootstrapRetryRechecksJournal(t *testing.T) {
	for _, change := range []string{"journal", "release"} {
		t.Run(change, func(t *testing.T) {
			b, _ := initialControllerFixture(t, "selfSigned", "external")
			b.applyFixture = func(context.Context) error { return errors.New("fixture install failed") }
			require.ErrorContains(t, b.run(t.Context()), "fixture install failed")
			previous := &releasev1.Release{Name: b.store.release, Namespace: b.store.namespace, Version: 1,
				Chart: cloneChart(b.selected), Config: copyValues(b.values),
				Labels: map[string]string{initialCertificateIntent: b.state.ID},
				Info:   &releasev1.Info{Status: releasecommon.StatusFailed}}
			options := b.options
			options.Radius.Reinstall, options.RadiusInstalled = true, true
			options.RadiusReleaseChart, options.RadiusReleaseValues = previous.Chart, previous.Config
			h := NewMockHelmClient(gomock.NewController(t))
			h.EXPECT().RunHelmHistory(gomock.Any(), b.store.release).Return([]*releasev1.Release{previous}, nil)
			b.impl.Helm = h
			_, plan, _, err := b.impl.selectActionCertificates(t.Context(), &options, b.selected, nil, copyValues(b.values), "", true)
			require.NoError(t, err)
			changed := *previous
			if change == "release" {
				changed.Labels = map[string]string{initialCertificateIntent: "another-transaction"}
			} else {
				journal := b.journal.DeepCopy()
				journal.Annotations = map[string]string{"changed": "true"}
				_, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Update(t.Context(), journal, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			h.EXPECT().RunHelmHistory(gomock.Any(), b.store.release).Return([]*releasev1.Release{&changed}, nil)
			kube := b.store.kube.(*kubefake.Clientset)
			kube.ClearActions()
			require.ErrorContains(t, plan.recheck(), "changed since")
			for _, action := range kube.Actions() {
				require.Contains(t, []string{"get", "list"}, action.GetVerb())
			}
		})
	}
}

// initialControllerFixture simulates issuance only. It never runs cert-manager,
// CSI, cainjector, a workload, or an authenticated observer.
func initialControllerFixture(t *testing.T, mode, provider string) (*initialCertificateInstaller, func() *initialCertificateInstaller) {
	t.Helper()
	store := bootstrapStoreFixture(t)
	kube := store.kube.(*kubefake.Clientset)
	selected, err := loader.Load("../../../deploy/Chart")
	require.NoError(t, err)
	values := map[string]any{"global": map[string]any{"rbac": map[string]any{
		"enabled": true, "tls": map[string]any{"provider": provider},
		"certificates": map[string]any{"mode": mode},
	}}}
	options := NewDefaultClusterOptions()
	options.Radius.Timeout = 2 * time.Second
	impl := &Impl{contourCluster: &fakeContourCluster{},
		newRotationStore:     func(string, string) (*rotationStore, error) { return store, nil },
		newCertificateClient: func(string) (kubernetes.Interface, error) { return kube, nil }}
	if mode != "selfSigned" {
		ca, key, _ := testSigningCA(t, nil, nil, nil, nil)
		settings := certificateValues(values)
		settings["caBundle"] = string(ca)
		if mode == "caSecret" {
			settings["caSecret"] = "operator-ca"
			_, err := kube.CoreV1().Secrets(store.namespace).Create(t.Context(), caTLSSecret("operator-ca", ca, key), metav1.CreateOptions{})
			require.NoError(t, err)
		} else {
			settings["issuerRef"] = map[string]any{"group": "cert-manager.io", "kind": "Issuer", "name": "operator-issuer"}
			_, err := store.dynamic.Resource(rotationIssuerResource).Namespace(store.namespace).Create(t.Context(), &unstructured.Unstructured{
				Object: map[string]any{"apiVersion": "cert-manager.io/v1", "kind": "Issuer",
					"metadata": map[string]any{"name": "operator-issuer", "namespace": store.namespace, "generation": int64(1)},
					"spec":     map[string]any{"ca": map[string]any{"secretName": "unread-external-key"}}},
			}, metav1.CreateOptions{})
			require.NoError(t, err)
		}
	}
	kube.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		name := action.(k8stesting.GetAction).GetName()
		if mode != "selfSigned" || name != "radius-ca" && name != "radius-apiserver-ca" {
			return false, nil, nil
		}
		if _, err := kube.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), store.namespace, name); err == nil {
			return false, nil, nil
		}
		certificate, err := store.dynamic.Resource(rotationCertificateResource).Namespace(store.namespace).Get(t.Context(), name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil, nil
		}
		require.NoError(t, err)
		// Reactors cannot recursively acquire the fake client's lock.
		secret := issuedTestCASecret(t, store, name, "fixture-"+certificate.GetUID())
		require.NoError(t, kube.Tracker().Create(corev1.SchemeGroupVersion.WithResource("secrets"), secret, store.namespace))
		certificate.Object["status"] = map[string]any{"conditions": []any{map[string]any{
			"type": "Ready", "status": "True", "observedGeneration": certificate.GetGeneration(),
		}}}
		_, err = store.dynamic.Resource(rotationCertificateResource).Namespace(store.namespace).Update(t.Context(), certificate, metav1.UpdateOptions{})
		require.NoError(t, err)
		return true, secret.DeepCopy(), nil
	})
	prepare := func() *initialCertificateInstaller {
		current := copyValues(values)
		target, plan, err := impl.prepareCertificateTarget(t.Context(), options, selected, current, "")
		require.NoError(t, err)
		installer, err := impl.prepareAggregationBootstrap(t.Context(), options, selected, nil, current, "", plan, target)
		require.NoError(t, err)
		require.NotNil(t, installer)
		installer.applyFixture = func(ctx context.Context) error {
			require.Equal(t, "published", installer.state.Phase)
			return installer.checkMaterial(ctx)
		}
		installer.verifyFixture = func(ctx context.Context) error {
			// This callback verifies orchestration, not installed-product serving.
			return installer.checkMaterial(ctx)
		}
		return installer
	}
	return prepare(), prepare
}

func TestBootstrapRootIssuerReference(t *testing.T) {
	for _, ref := range []string{"", "    group: external.example\n", "    kind: ClusterIssuer\n"} {
		b, _ := initialControllerFixture(t, "selfSigned", "radius")
		for _, file := range b.selected.Templates {
			if file.Name == "templates/_certificate-roots.tpl" {
				file.Data = []byte(strings.Replace(string(file.Data), "    group: cert-manager.io\n    kind: Issuer\n", ref, 1))
			}
		}
		if ref == "" {
			// Omitted fields default to cert-manager.io/Issuer; use the render
			// boundary directly because this fixture has no acquired Lease.
			_, err := b.initialRoots(t.Context())
			require.NoError(t, err)
			continue
		}
		err := b.prepareAnchors(t.Context())
		require.ErrorContains(t, err, "expected namespace-local CA")
		for _, action := range b.store.dynamic.(*dynamicfake.FakeDynamicClient).Actions() {
			require.NotEqual(t, "create", action.GetVerb())
		}
	}
}

func TestFreshBootstrapPreservesRetainedServingSecret(t *testing.T) {
	for _, mode := range []string{"selfSigned", "issuerRef"} {
		b, _ := initialControllerFixture(t, mode, "radius")
		secret := apiServerTLSSecret(t, newTestCA(t, "previous installation"))
		_, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Create(t.Context(), secret, metav1.CreateOptions{})
		require.NoError(t, err)
		require.ErrorContains(t, b.checkFresh(t.Context()), "cannot adopt existing Secret")
		got, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), secret.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, secret.Data, got.Data)
	}
}

func TestFreshBootstrapChecksLiveProviderRecordBeforeWrites(t *testing.T) {
	const a6Authorization = "authorization:\n  mode: enforce\n  certificateDirectory: /var/run/radius/spiffe\n" +
		"  caDirectory: /var/run/radius/ca\n  tokenDirectory: /var/run/radius/tokens\n  trustDomain: cluster.local\n" +
		"  namespace: radius-system\n"
	for _, tc := range []struct {
		name, provider, record, data, want string
		releaseNamespace                   string
		foreign, ownerReference            bool
	}{
		{name: "radius conflict", provider: "radius", record: "external", want: "records TLS provider"},
		{name: "external conflict", provider: "external", record: "radius", want: "records TLS provider"},
		{name: "foreign", provider: "radius", record: "radius", foreign: true, want: "foreign ownership"},
		{name: "foreign owner reference", provider: "radius", record: "radius", ownerReference: true, want: "foreign ownership"},
		{name: "foreign release namespace", provider: "radius", record: "radius", releaseNamespace: "platform", want: "foreign ownership"},
		{name: "invalid release namespace", provider: "radius", record: "radius", releaseNamespace: "bad ns; true", want: "foreign ownership"},
		{name: "legacy missing mode", provider: "radius", data: "authorization:\n  tlsProvider: radius\n", want: "mode dryRun or enforce"},
		{name: "legacy off mode", provider: "radius", data: "authorization:\n  mode: off\n  tlsProvider: radius\n", want: "mode dryRun or enforce"},
		{name: "legacy non-map", provider: "radius", data: "authorization: radius\n", want: "mode dryRun or enforce"},
		{name: "legacy dryRun", provider: "radius", data: "authorization:\n  mode: dryRun\n  tlsProvider: radius\n"},
		{name: "legacy enforce", provider: "external", data: "authorization:\n  mode: enforce\n  tlsProvider: external\n"},
		{name: "unestablished", provider: "radius", data: "authorization:\n  mode: enforce\n", want: "records TLS provider"},
		{name: "same provider", provider: "external", record: "external"},
		{name: "legacy off", provider: "radius", data: "storageProvider: {}\n"},
		{name: "A6 shape", provider: "radius", data: a6Authorization},
		{name: "A6 shape external", provider: "external", data: a6Authorization, want: `records TLS provider "radius"`},
		{name: "A6 shape extra field", provider: "radius", data: a6Authorization + "  extra: true\n", want: `records TLS provider ""`},
		{name: "A6 shape other namespace", provider: "radius", data: strings.Replace(a6Authorization, "namespace: radius-system", "namespace: other", 1), want: `records TLS provider ""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := initialControllerFixture(t, "issuerRef", tc.provider)
			b.kubeContext = "test-context"
			// A leftover ucp-config implies a namespace that predates this bootstrap.
			_, err := b.store.kube.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: b.store.namespace}}, metav1.CreateOptions{})
			require.NoError(t, err)
			config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "ucp-config", Namespace: b.store.namespace,
				UID: "leftover", ResourceVersion: "1", Labels: map[string]string{helmManagedByLabel: helmManagedByValue},
				Annotations: map[string]string{helmReleaseNameAnnotation: b.store.release,
					helmReleaseNamespaceAnnotation: b.store.namespace}},
				Data: map[string]string{"ucp-config.yaml": tc.data}}
			if tc.record != "" {
				config.Annotations["radius.io/tls-provider"] = tc.record
			}
			if tc.foreign {
				config.Annotations[helmReleaseNameAnnotation] = "another"
			}
			if tc.ownerReference {
				config.OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Widget", Name: "owner", UID: "owner-uid"}}
			}
			if tc.releaseNamespace != "" {
				config.Annotations[helmReleaseNamespaceAnnotation] = tc.releaseNamespace
			}
			_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Create(t.Context(), config, metav1.CreateOptions{})
			require.NoError(t, err)
			err = b.run(t.Context())
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "kubectl --context \"test-context\" -n "+b.store.namespace+" get configmap ucp-config -o yaml")
			switch {
			case tc.ownerReference:
				require.ErrorContains(t, err, `owned by Widget "owner"`)
				require.ErrorContains(t, err, "coordinate with that owner")
				require.NotContains(t, err.Error(), "delete configmap")
			case tc.releaseNamespace == "bad ns; true":
				require.ErrorContains(t, err, `invalid namespace "bad ns; true"`)
				require.NotContains(t, err.Error(), "delete configmap")
				require.NotContains(t, err.Error(), " list ")
			default:
				releaseNamespace := b.store.namespace
				if tc.releaseNamespace != "" {
					releaseNamespace = tc.releaseNamespace
				}
				require.ErrorContains(t, err, "kubectl --context \"test-context\" -n "+b.store.namespace+" delete configmap ucp-config")
				require.ErrorContains(t, err, "HELM_DRIVER=secret helm --kube-context \"test-context\" -n "+releaseNamespace+
					" list --deployed --failed --pending --superseded --uninstalled --uninstalling")
				require.NotContains(t, err.Error(), "--all")
			}
			if tc.record != "" && !tc.foreign && !tc.ownerReference && tc.releaseNamespace == "" {
				require.ErrorContains(t, err, "retry with the TLS provider set to "+tc.record)
				require.ErrorContains(t, err, "--tls-provider "+tc.record+", or --set global.rbac.tls.provider="+tc.record)
				require.NotContains(t, err.Error(), "retry the same rad command with --tls-provider")
			}
			_, _, err = readInitialCertificateJournal(t.Context(), b.store)
			require.True(t, apierrors.IsNotFound(err), "fresh bootstrap wrote its journal: %v", err)
			_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "fresh bootstrap published trust: %v", err)
		})
	}
}

func TestResumedBootstrapChecksLiveProviderRecordBeforePublication(t *testing.T) {
	for _, foreign := range []bool{true, false} {
		t.Run(fmt.Sprintf("foreign=%t", foreign), func(t *testing.T) {
			b, retry := initialControllerFixture(t, "selfSigned", "radius")
			injected := false
			kube := b.store.kube.(*kubefake.Clientset)
			kube.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
				object := action.(k8stesting.UpdateAction).GetObject().(*corev1.ConfigMap)
				if injected || object.Name != initialCertificateJournal {
					return false, nil, nil
				}
				injected = true
				return true, nil, apierrors.NewConflict(corev1.Resource("configmaps"), object.Name, errors.New("fixture interruption"))
			})
			require.ErrorContains(t, b.run(t.Context()), "fixture interruption")
			_, before, err := readInitialCertificateJournal(t.Context(), b.store)
			require.NoError(t, err)
			require.Equal(t, "preparing", before.Phase)
			_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "interruption published trust: %v", err)

			release := b.store.release
			if foreign {
				release = "another"
			}
			_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: "ucp-config", Namespace: b.store.namespace, UID: "added", ResourceVersion: "1",
				Labels: map[string]string{helmManagedByLabel: helmManagedByValue},
				Annotations: map[string]string{helmReleaseNameAnnotation: release, helmReleaseNamespaceAnnotation: b.store.namespace,
					"radius.io/tls-provider": "radius"},
			}}, metav1.CreateOptions{})
			require.NoError(t, err)

			err = retry().run(t.Context())
			if !foreign {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "foreign ownership")
			_, after, err := readInitialCertificateJournal(t.Context(), b.store)
			require.NoError(t, err)
			require.Equal(t, "preparing", after.Phase)
			_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "retry published trust: %v", err)
			_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), "radius-mtls-ca", metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "retry published internal trust: %v", err)
		})
	}
}

func TestBootstrapRechecksProviderRecordAfterIssuance(t *testing.T) {
	for _, tc := range []struct{ name, provider, want string }{
		{name: "restored conflict radius", provider: "radius", want: `records TLS provider "external"`},
		{name: "restored conflict external", provider: "external", want: `records TLS provider "radius"`},
		{name: "read failure", provider: "radius", want: "fixture ucp-config read failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := initialControllerFixture(t, "selfSigned", tc.provider)
			kube := b.store.kube.(*kubefake.Clientset)
			issuing := false
			b.store.dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("create", "certificates", func(k8stesting.Action) (bool, runtime.Object, error) {
				if issuing {
					return false, nil, nil
				}
				// The record changes after the entry check, while issuance is pending.
				issuing = true
				if tc.name == "read failure" {
					return false, nil, nil
				}
				recorded := "external"
				if tc.provider == "external" {
					recorded = "radius"
				}
				require.NoError(t, kube.Tracker().Create(corev1.SchemeGroupVersion.WithResource("configmaps"), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
					Name: "ucp-config", Namespace: b.store.namespace, UID: "restored", ResourceVersion: "1",
					Labels: map[string]string{helmManagedByLabel: helmManagedByValue},
					Annotations: map[string]string{helmReleaseNameAnnotation: b.store.release, helmReleaseNamespaceAnnotation: b.store.namespace,
						"radius.io/tls-provider": recorded},
				}}, b.store.namespace))
				return false, nil, nil
			})
			kube.PrependReactor("get", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if tc.name != "read failure" || !issuing || action.(k8stesting.GetAction).GetName() != "ucp-config" {
					return false, nil, nil
				}
				return true, nil, errors.New("fixture ucp-config read failure")
			})
			require.ErrorContains(t, b.run(t.Context()), tc.want)
			require.True(t, issuing)
			_, state, err := readInitialCertificateJournal(t.Context(), b.store)
			require.NoError(t, err)
			require.Equal(t, "preparing", state.Phase)
			_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "bootstrap published aggregation trust: %v", err)
			_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), "radius-mtls-ca", metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "bootstrap published internal trust: %v", err)
		})
	}
}

func TestBootstrapWithRetainedIntentDoesNotSuggestOtherProvider(t *testing.T) {
	b, _ := initialControllerFixture(t, "issuerRef", "radius")
	_, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "ucp-config", Namespace: b.store.namespace, UID: "leftover", ResourceVersion: "1",
		Labels: map[string]string{helmManagedByLabel: helmManagedByValue},
		Annotations: map[string]string{helmReleaseNameAnnotation: b.store.release, helmReleaseNamespaceAnnotation: b.store.namespace,
			"radius.io/tls-provider": "external"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	// run creates the namespace with this bootstrap's intent, which pins the
	// provider for every retry.
	err = b.run(t.Context())
	require.ErrorContains(t, err, `records TLS provider "external"`)
	require.ErrorContains(t, err, "already recorded TLS provider radius")
	require.ErrorContains(t, err, "retry with identical install settings")
	require.NotContains(t, err.Error(), "--tls-provider")
	namespace, err := b.store.kube.CoreV1().Namespaces().Get(t.Context(), b.store.namespace, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, namespace.Annotations[initialCertificateIntent])
}

func TestPreparedBootstrapWithRetainedIntentDoesNotSuggestOtherProvider(t *testing.T) {
	for _, retained := range []bool{true, false} {
		t.Run(fmt.Sprintf("retained=%t", retained), func(t *testing.T) {
			b, retry := initialControllerFixture(t, "issuerRef", "radius")
			if retained {
				// Stop after the namespace intent exists but before the journal does.
				b.store.kube.(*kubefake.Clientset).PrependReactor("create", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if action.(k8stesting.CreateAction).GetObject().(*corev1.ConfigMap).Name != initialCertificateJournal {
						return false, nil, nil
					}
					return true, nil, errors.New("fixture interruption")
				})
				require.ErrorContains(t, b.run(t.Context()), "fixture interruption")
			}
			_, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: "ucp-config", Namespace: b.store.namespace, UID: "restored", ResourceVersion: "1",
				Labels: map[string]string{helmManagedByLabel: helmManagedByValue},
				Annotations: map[string]string{helmReleaseNameAnnotation: b.store.release, helmReleaseNamespaceAnnotation: b.store.namespace,
					"radius.io/tls-provider": "external"},
			}}, metav1.CreateOptions{})
			require.NoError(t, err)
			err = retry().checkFresh(t.Context())
			require.ErrorContains(t, err, `records TLS provider "external"`)
			if retained {
				require.ErrorContains(t, err, "already recorded TLS provider radius")
				require.NotContains(t, err.Error(), "--tls-provider")
			} else {
				require.ErrorContains(t, err, "--tls-provider external")
			}
		})
	}
}

func TestBootstrapRefusesProviderJournalBeforeTrustPublication(t *testing.T) {
	b, _ := initialControllerFixture(t, "selfSigned", "radius")
	journal := providerJournalFixture(t)
	// A valid completed journal passes the general compatibility check.
	require.NoError(t, b.impl.completedProviderJournalValidator(b.store.namespace, b.store.release)(journal))
	kube := b.store.kube.(*kubefake.Clientset)
	issuing := false
	b.store.dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("create", "certificates", func(k8stesting.Action) (bool, runtime.Object, error) {
		if !issuing {
			issuing = true
			require.NoError(t, kube.Tracker().Create(corev1.SchemeGroupVersion.WithResource("configmaps"), journal, b.store.namespace))
		}
		return false, nil, nil
	})
	require.ErrorContains(t, b.run(t.Context()), "provider transition")
	require.True(t, issuing)
	_, err := kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "bootstrap published aggregation trust: %v", err)
	_, err = kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), "radius-mtls-ca", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "bootstrap published internal trust: %v", err)
	got, err := kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), identityProviderJournal, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, journal.Data, got.Data)
}

func TestInitialCertificateControllerFixtureExecution(t *testing.T) {
	for _, mode := range []string{"selfSigned", "caSecret", "issuerRef"} {
		for _, provider := range []string{"radius", "external"} {
			t.Run(mode+"/"+provider, func(t *testing.T) {
				b, _ := initialControllerFixture(t, mode, provider)
				require.NoError(t, b.run(t.Context()))
				journal, state, err := readInitialCertificateJournal(t.Context(), b.store)
				require.NoError(t, err)
				require.Equal(t, "complete", state.Phase)
				require.Len(t, state.Sources, len(b.planeNames()))
				require.NotContains(t, journal.Data[rotationJournalKey], "PRIVATE KEY")
				require.NotContains(t, journal.Data[rotationJournalKey], "tls.key")
				if mode == "selfSigned" && provider == "radius" {
					require.Equal(t, "Secret", state.Sources["internal"].Kind)
					require.Equal(t, state.Anchors["internal"].Signer.UID, state.Sources["internal"].UID)
					require.NotEqual(t, state.Anchors["internal"].CA, state.Anchors["aggregation"].CA)
				} else if provider == "radius" {
					require.Equal(t, "ConfigMap", state.Sources["internal"].Kind)
					require.Equal(t, "radius-mtls-ca", state.Sources["internal"].Name)
				}
				source, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
				require.NoError(t, err)
				require.Len(t, source.Data, 1)
				require.Equal(t, "true", source.Annotations[allowDirectInjectionAnnotation])
				for _, action := range b.store.kube.(*kubefake.Clientset).Actions() {
					require.NotEqual(t, "token", action.GetSubresource())
					if mode == "issuerRef" {
						if get, ok := action.(k8stesting.GetAction); ok && action.GetResource().Resource == "secrets" {
							require.NotEqual(t, "unread-external-key", get.GetName())
						}
					}
				}
			})
		}
	}
}

func renewBootstrapFixture(t *testing.T, b *initialCertificateInstaller, change func(*x509.Certificate, *corev1.Secret)) {
	t.Helper()
	future := b.store.now()
	for _, plane := range b.planeNames() {
		anchor := b.state.Anchors[plane]
		secret, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), anchor.Signer.Name, metav1.GetOptions{})
		require.NoError(t, err)
		old := mustParseCertificate(t, anchor.CA)
		if old.NotAfter.After(future) {
			future = old.NotAfter.Add(time.Minute)
		}
		block, _ := pem.Decode(secret.Data[corev1.TLSPrivateKeyKey])
		require.NotNil(t, block)
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		require.NoError(t, err)
		signer, ok := key.(crypto.Signer)
		require.True(t, ok)
		next := *old
		next.SerialNumber = big.NewInt(2)
		next.NotBefore, next.NotAfter = old.NotAfter.Add(-time.Hour), old.NotAfter.Add(24*time.Hour)
		if change != nil {
			change(&next, secret)
		}
		der, err := x509.CreateCertificate(rand.Reader, &next, &next, signer.Public(), signer)
		require.NoError(t, err)
		bundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		secret.Data[corev1.TLSCertKey], secret.Data[caCertificateKey] = bundle, bundle
		_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Update(t.Context(), secret, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	b.store.now = func() time.Time { return future }
}

// expireBootstrapFixture advances the clock past every bootstrap signer without renewal,
// as when cert-manager is unavailable for longer than the CA validity.
func expireBootstrapFixture(t *testing.T, b *initialCertificateInstaller) {
	t.Helper()
	future := b.store.now()
	for _, plane := range b.planeNames() {
		secret, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), b.state.Anchors[plane].Signer.Name, metav1.GetOptions{})
		require.NoError(t, err)
		if notAfter := mustParseCertificate(t, secret.Data[corev1.TLSCertKey]).NotAfter; !future.After(notAfter) {
			future = notAfter.Add(time.Minute)
		}
	}
	b.store.now = func() time.Time { return future }
}

func TestInitialCertificateRenewalAndUninstall(t *testing.T) {
	for _, provider := range []string{"radius", "external"} {
		for _, version := range []int{1, 2} {
			for _, variant := range []string{"renewed", "expired", "expired retry"} {
				t.Run(fmt.Sprintf("%s/schema%d/%s", provider, version, variant), func(t *testing.T) {
					b, prepare := initialControllerFixture(t, "selfSigned", provider)
					require.NoError(t, b.run(t.Context()))
					require.Equal(t, 2, b.state.Version)
					if version == 1 {
						b.state.Version = 1
						for plane, anchor := range b.state.Anchors {
							anchor.PublicKey, anchor.Subject = nil, nil
							b.state.Anchors[plane] = anchor
						}
						data, err := json.Marshal(b.state)
						require.NoError(t, err)
						b.journal.Data[rotationJournalKey] = string(data)
						b.journal, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Update(t.Context(), b.journal, metav1.UpdateOptions{})
						require.NoError(t, err)
					}
					if variant == "renewed" {
						renewBootstrapFixture(t, b, nil)
						require.NoError(t, b.checkObservedMaterial(t.Context()))
						for _, anchor := range b.state.Anchors {
							require.Error(t, b.store.checkCertificateSignerSnapshot(t.Context(), anchor.Signer, rotationPublish),
								"an active lifecycle must still reject the changed revision and certificate")
						}
					} else {
						expireBootstrapFixture(t, b)
						require.ErrorContains(t, b.checkObservedMaterial(t.Context()), "not currently valid",
							"install and upgrade must still reject an expired signer")
					}
					for _, anchor := range b.state.Anchors {
						_, err := validatePublicCA(anchor.CA, b.store.now())
						require.Error(t, err, "the historical anchor has expired")
						live, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), anchor.Signer.Name, metav1.GetOptions{})
						require.NoError(t, err)
						require.Equal(t, variant == "renewed", anchor.Signer.ResourceVersion != live.ResourceVersion)
					}
					_, _, err := readInitialCertificateJournal(t.Context(), b.store)
					require.NoError(t, err)
					interrupted := false
					if variant == "expired retry" {
						// Fail the final journal deletion once, after Helm has removed Radius.
						b.store.kube.(*kubefake.Clientset).PrependReactor("delete", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
							if action.(k8stesting.DeleteAction).GetName() != initialCertificateJournal || interrupted {
								return false, nil, nil
							}
							interrupted = true
							return true, nil, errors.New("cleanup interruption")
						})
					}
					initialUninstallFixture(t, b, nil)
					err = b.impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "", CertManagerRelease{})
					if variant == "expired retry" {
						require.ErrorContains(t, err, "cleanup interruption")
						// Helm already removed Radius. Retry only the inventory that the CLI confirmed.
						confirmed, err := b.impl.RadiusUninstallLeftovers(t.Context(), NewDefaultClusterOptions(), "")
						require.NoError(t, err)
						require.Contains(t, leftoverNames(confirmed), "ConfigMap "+b.store.namespace+"/"+initialCertificateJournal)
						client := NewMockHelmClient(gomock.NewController(t))
						client.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound)
						b.impl.Helm = client
						require.NoError(t, b.impl.DeleteRadiusUninstallLeftovers(t.Context(), "", confirmed))
					} else {
						require.NoError(t, err)
					}
					_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), initialCertificateJournal, metav1.GetOptions{})
					require.True(t, apierrors.IsNotFound(err), "%v", err)
					for _, anchor := range b.state.Anchors {
						_, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), anchor.Signer.Name, metav1.GetOptions{})
						require.True(t, apierrors.IsNotFound(err), "%v", err)
					}
					fresh := prepare()
					require.NoError(t, fresh.run(t.Context()))
					require.NotEqual(t, b.state.ID, fresh.state.ID)
				})
			}
		}
	}
}

func TestInitialCertificateRenewalRejectsChangedIdentity(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*x509.Certificate, *corev1.Secret)
	}{
		{"key", nil},
		{"subject", func(c *x509.Certificate, _ *corev1.Secret) {
			c.RawSubject = nil
			c.Subject.Organization = []string{"foreign"}
		}},
		{"constraints", func(c *x509.Certificate, _ *corev1.Secret) { c.MaxPathLen = 0; c.MaxPathLenZero = true }},
		{"UID", func(_ *x509.Certificate, s *corev1.Secret) { s.UID = "replacement" }},
		{"type", func(_ *x509.Certificate, s *corev1.Secret) { s.Type = corev1.SecretTypeOpaque }},
		{"owner", func(_ *x509.Certificate, s *corev1.Secret) { s.Annotations[certificateNameAnnotation] = "foreign" }},
	} {
		for _, expired := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/expired=%t", tt.name, expired), func(t *testing.T) {
				b, _ := initialControllerFixture(t, "selfSigned", "radius")
				require.NoError(t, b.run(t.Context()))
				signer := b.state.Anchors["internal"].Signer.Name
				if tt.edit != nil {
					renewBootstrapFixture(t, b, tt.edit)
				} else {
					secret, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), signer, metav1.GetOptions{})
					require.NoError(t, err)
					now := b.store.now()
					ca, key, _ := testSigningCA(t, nil, func(c *x509.Certificate) {
						c.Subject.CommonName = signer
						c.NotBefore, c.NotAfter = now.Add(-time.Hour), now.Add(time.Hour)
					}, nil, nil)
					secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey], secret.Data[caCertificateKey] = ca, key, ca
					_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Update(t.Context(), secret, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
				if expired {
					expireBootstrapFixture(t, b)
				}
				require.Error(t, b.checkObservedMaterial(t.Context()))
				initialUninstallFixture(t, b, nil)
				err := b.impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "", CertManagerRelease{})
				require.ErrorContains(t, err, "preserving changed or foreign bootstrap signing Secret")
				if expired {
					require.NotContains(t, err.Error(), "not currently valid", "identity, not expiry, must decide deletion")
				}
				_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), initialCertificateJournal, metav1.GetOptions{})
				require.NoError(t, err, "failed cleanup must retain recovery state")
				_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), signer, metav1.GetOptions{})
				require.NoError(t, err, "a changed signer must be preserved")
			})
		}
	}
}

func TestInitialCertificateRenewalRejectsNewKey(t *testing.T) {
	b, _ := initialControllerFixture(t, "selfSigned", "radius")
	require.NoError(t, b.run(t.Context()))
	anchor := b.state.Anchors["internal"]
	secret, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), anchor.Signer.Name, metav1.GetOptions{})
	require.NoError(t, err)
	ca, key, _ := testSigningCA(t, nil, func(c *x509.Certificate) {
		c.Subject.CommonName = anchor.Signer.Name
	}, nil, nil)
	secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey], secret.Data[caCertificateKey] = ca, key, ca
	_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Update(t.Context(), secret, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, b.checkObservedMaterial(t.Context()), "key or subject changed")
}

// Helm removal and certificate issuance are fixtures; the uninstall entrypoint,
// bootstrap execution, ownership checks and cleanup use their production paths.
func initialUninstallFixture(t *testing.T, b *initialCertificateInstaller, afterHelm func()) {
	t.Helper()
	client := NewMockHelmClient(gomock.NewController(t))
	b.impl.Helm = client
	b.impl.removeDefaultContourGateway = (&defaultContourGatewayCalls{}).remove
	client.EXPECT().RunHelmUninstall(gomock.Any(), radiusReleaseName, b.store.namespace, true).
		DoAndReturn(func(*helm.Configuration, string, string, bool) (*release.UninstallReleaseResponse, error) {
			for key := range b.state.Roots {
				resource, name, err := initialRootResource(key)
				require.NoError(t, err)
				err = b.store.dynamic.Resource(resource).Namespace(b.store.namespace).Delete(t.Context(), name, metav1.DeleteOptions{})
				require.True(t, err == nil || apierrors.IsNotFound(err), "%v", err)
			}
			if afterHelm != nil {
				afterHelm()
			}
			return &release.UninstallReleaseResponse{}, nil
		})
	client.EXPECT().RunHelmUninstall(gomock.Any(), contourReleaseName, b.store.namespace, true).
		Return(&release.UninstallReleaseResponse{}, nil).AnyTimes()
	for _, name := range []string{certManagerReleaseName} {
		client.EXPECT().RunHelmGet(gomock.Any(), name).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
	}
}

func TestBootstrapPurgeRetriesPinnedDelete(t *testing.T) {
	for _, drift := range []bool{false, true} {
		b, _ := initialControllerFixture(t, "caSecret", "radius")
		require.NoError(t, b.run(t.Context()))
		kube := b.store.kube.(*kubefake.Clientset)
		deletes := 0
		initialUninstallFixture(t, b, func() {
			kube.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.(k8stesting.DeleteAction).GetName() != ucpAPIServerTrustSecretName {
					return false, nil, nil
				}
				deletes++
				if deletes != 1 {
					return false, nil, nil
				}
				if drift {
					obj, err := kube.Tracker().Get(secretsResource, b.store.namespace, ucpAPIServerTrustSecretName)
					require.NoError(t, err)
					s := obj.(*corev1.Secret).DeepCopy()
					s.ResourceVersion += "1"
					require.NoError(t, kube.Tracker().Update(secretsResource, s, b.store.namespace))
				}
				return true, nil, apierrors.NewServiceUnavailable("transient delete")
			})
		})
		options := NewDefaultClusterOptions()
		options.Purge = true
		err := b.impl.UninstallRadius(t.Context(), options, "", CertManagerRelease{})
		if drift {
			require.ErrorContains(t, err, "changed or unconfirmed")
			var removed *RadiusRemovedError
			require.False(t, errors.As(err, &removed))
			var refused *PurgeRefusedAfterRemovalError
			require.ErrorAs(t, err, &refused)
			require.Equal(t, 1, deletes)
		} else {
			require.NoError(t, err)
			require.Equal(t, 2, deletes)
		}
	}
}

func TestInitialCertificateUninstallAndFreshEnforce(t *testing.T) {
	for _, mode := range []string{"selfSigned", "caSecret"} {
		t.Run(mode, func(t *testing.T) {
			b, fresh := initialControllerFixture(t, mode, "radius")
			require.NoError(t, b.run(t.Context()))
			var operator *corev1.Secret
			if mode == "caSecret" {
				var err error
				operator, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), "operator-ca", metav1.GetOptions{})
				require.NoError(t, err)
			}
			initialUninstallFixture(t, b, nil)
			require.NoError(t, b.impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "test-context", CertManagerRelease{}))
			_, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), initialCertificateJournal, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err))
			namespace, err := b.store.kube.CoreV1().Namespaces().Get(t.Context(), b.store.namespace, metav1.GetOptions{})
			require.NoError(t, err)
			require.NotContains(t, namespace.Annotations, initialCertificateIntent)
			if operator != nil {
				current, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), operator.Name, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, operator, current)
			}
			next := fresh()
			require.NoError(t, next.run(t.Context()))
			require.Equal(t, "complete", next.state.Phase)
			require.NotEqual(t, b.state.ID, next.state.ID)
		})
	}
}

func TestInitialCertificateUninstallPreservesForeignState(t *testing.T) {
	for _, change := range []string{"journal", "namespace intent", "public source", "signer"} {
		t.Run(change, func(t *testing.T) {
			mode := "selfSigned"
			if change == "public source" {
				mode = "caSecret"
			}
			b, _ := initialControllerFixture(t, mode, "radius")
			require.NoError(t, b.run(t.Context()))
			ctx := t.Context()
			var preserved metav1.Object
			switch change {
			case "journal", "public source":
				name := initialCertificateJournal
				if change == "public source" {
					name = "radius-mtls-ca"
				}
				client := b.store.kube.CoreV1().ConfigMaps(b.store.namespace)
				cm, err := client.Get(ctx, name, metav1.GetOptions{})
				require.NoError(t, err)
				if change == "journal" {
					cm.Labels[rotationOwner] = "foreign"
				} else {
					cm.Annotations[initialCertificateIntent] = "foreign"
				}
				preserved, err = client.Update(ctx, cm, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "namespace intent":
				client := b.store.kube.CoreV1().Namespaces()
				ns, err := client.Get(ctx, b.store.namespace, metav1.GetOptions{})
				require.NoError(t, err)
				ns.Annotations[initialCertificateIntent] = "foreign"
				preserved, err = client.Update(ctx, ns, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "signer":
				client := b.store.kube.CoreV1().Secrets(b.store.namespace)
				secret, err := client.Get(ctx, "radius-ca", metav1.GetOptions{})
				require.NoError(t, err)
				secret.Annotations["cert-manager.io/certificate-name"] = "foreign"
				preserved, err = client.Update(ctx, secret, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			if change == "journal" {
				client := NewMockHelmClient(gomock.NewController(t))
				client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
				b.impl.Helm = client
			} else {
				initialUninstallFixture(t, b, nil)
			}
			require.Error(t, b.impl.UninstallRadius(ctx, NewDefaultClusterOptions(), "test-context", CertManagerRelease{}))
			var current metav1.Object
			var err error
			switch change {
			case "journal", "public source":
				current, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(ctx, preserved.GetName(), metav1.GetOptions{})
			case "namespace intent":
				current, err = b.store.kube.CoreV1().Namespaces().Get(ctx, preserved.GetName(), metav1.GetOptions{})
			case "signer":
				current, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Get(ctx, preserved.GetName(), metav1.GetOptions{})
			}
			require.NoError(t, err)
			require.Equal(t, preserved, current)
			_, err = b.impl.prepareAggregationBootstrap(ctx, b.options, b.selected, nil, b.values, "", b.importPlan, b.target)
			require.Error(t, err, "fresh enforce must not adopt unknown remaining state")
		})
	}
}

// cert-manager resolves a ClusterIssuer's CA Secret in its cluster resource namespace, which can be the Radius
// namespace. rad cannot always tell which namespace that is, so a live ClusterIssuer naming the generated signer keeps
// the signer and the recovery journal.
func TestInitialCertificateUninstallPreservesClusterIssuerSigner(t *testing.T) {
	b, _ := initialControllerFixture(t, "selfSigned", "radius")
	require.NoError(t, b.run(t.Context()))
	ctx := t.Context()
	issuer := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "ClusterIssuer",
		"metadata": map[string]any{"name": "shared-ca"},
		"spec":     map[string]any{"ca": map[string]any{"secretName": "radius-ca"}},
	}}
	_, err := b.store.dynamic.Resource(certManagerClusterIssuersResource).Create(ctx, issuer, metav1.CreateOptions{})
	require.NoError(t, err)
	signer, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(ctx, "radius-ca", metav1.GetOptions{})
	require.NoError(t, err)
	initialUninstallFixture(t, b, nil)

	require.ErrorContains(t, b.impl.UninstallRadius(ctx, NewDefaultClusterOptions(), "test-context", CertManagerRelease{}), "a live ClusterIssuer still uses it")
	current, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(ctx, signer.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, signer, current)
	_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(ctx, initialCertificateJournal, metav1.GetOptions{})
	require.NoError(t, err)
}

// A Certificate can start targeting the bootstrap public aggregation source without changing it yet. Uninstall keeps
// that Secret and the recovery journal.
func TestInitialCertificateUninstallPreservesTargetedPublicSource(t *testing.T) {
	b, _ := initialControllerFixture(t, "selfSigned", "radius")
	require.NoError(t, b.run(t.Context()))
	ctx := t.Context()
	name := b.state.Sources["aggregation"].Name
	require.NotEmpty(t, name)
	source, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	certificate := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": map[string]any{"name": "other-cert", "namespace": b.store.namespace},
		"spec":     map[string]any{"secretName": name},
	}}
	_, err = b.store.dynamic.Resource(certManagerCertificatesResource).Namespace(b.store.namespace).Create(ctx, certificate, metav1.CreateOptions{})
	require.NoError(t, err)
	initialUninstallFixture(t, b, nil)

	require.ErrorContains(t, b.impl.UninstallRadius(ctx, NewDefaultClusterOptions(), "test-context", CertManagerRelease{}), "a live Certificate still targets it")
	current, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, source, current)
	_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(ctx, initialCertificateJournal, metav1.GetOptions{})
	require.NoError(t, err)
}

// A surviving workload can mount the bootstrap public CA ConfigMap. Uninstall keeps it and the recovery journal until
// nothing references it.
func TestInitialCertificateUninstallPreservesMountedPublicConfigMap(t *testing.T) {
	b, _ := initialControllerFixture(t, "caSecret", "radius")
	require.NoError(t, b.run(t.Context()))
	ctx := t.Context()
	pin := b.state.Sources["internal"]
	require.Equal(t, "ConfigMap", pin.Kind)
	workload := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "user-app", Namespace: b.store.namespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "ca", VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: pin.Name}},
		}}}}}},
	}
	_, err := b.store.kube.AppsV1().Deployments(b.store.namespace).Create(ctx, workload, metav1.CreateOptions{})
	require.NoError(t, err)
	initialUninstallFixture(t, b, nil)

	require.ErrorContains(t, b.impl.UninstallRadius(ctx, NewDefaultClusterOptions(), "test-context", CertManagerRelease{}), "preserving referenced bootstrap ConfigMap "+pin.Name)
	_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(ctx, pin.Name, metav1.GetOptions{})
	require.NoError(t, err)
	_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(ctx, initialCertificateJournal, metav1.GetOptions{})
	require.NoError(t, err)
	confirmed, err := b.impl.RadiusUninstallLeftovers(ctx, NewDefaultClusterOptions(), "test-context")
	require.NoError(t, err)
	require.False(t, slices.ContainsFunc(confirmed, func(l UninstallLeftover) bool { return l.Kind == "ConfigMap" && l.Name == pin.Name }))

	require.NoError(t, b.store.kube.AppsV1().Deployments(b.store.namespace).Delete(ctx, workload.Name, metav1.DeleteOptions{}))
	confirmed, err = b.impl.RadiusUninstallLeftovers(ctx, NewDefaultClusterOptions(), "test-context")
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(confirmed, func(l UninstallLeftover) bool { return l.Kind == "ConfigMap" && l.Name == pin.Name }))
	client := NewMockHelmClient(gomock.NewController(t))
	client.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound)
	b.impl.Helm = client
	require.NoError(t, b.impl.DeleteRadiusUninstallLeftovers(ctx, "test-context", confirmed))
	_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(ctx, pin.Name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "got %v", err)
	_, err = b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(ctx, initialCertificateJournal, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "got %v", err)
}

func TestInitialCertificateUninstallInterruptedCleanup(t *testing.T) {
	for _, point := range []string{"radius-ca", "radius-apiserver-ca", "radius-mtls-ca", "ucp-spiffe", ucpAPIServerTrustSecretName, "namespace", initialCertificateJournal} {
		t.Run(point, func(t *testing.T) {
			mode := "selfSigned"
			if point == "radius-mtls-ca" {
				mode = "caSecret"
			}
			b, fresh := initialControllerFixture(t, mode, "radius")
			require.NoError(t, b.run(t.Context()))
			kube := b.store.kube.(*kubefake.Clientset)
			_, seedErr := kube.CoreV1().Secrets(b.store.namespace).Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ucp-spiffe", Namespace: b.store.namespace, Annotations: issuedSecretAnnotations("ucp-spiffe")}}, metav1.CreateOptions{})
			require.NoError(t, seedErr)
			injected := false
			kube.PrependReactor("*", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
				match := false
				switch action := action.(type) {
				case k8stesting.DeleteAction:
					if action.GetResource().Resource != "leases" {
						options := action.GetDeleteOptions()
						require.NotNil(t, options.Preconditions)
						require.NotEmpty(t, *options.Preconditions.UID)
						require.NotEmpty(t, *options.Preconditions.ResourceVersion)
					}
					match = action.GetName() == point
				case k8stesting.PatchAction:
					match = point == "namespace" && action.GetResource().Resource == "namespaces"
				}
				if match && !injected {
					injected = true
					return true, nil, errors.New("cleanup interruption")
				}
				return false, nil, nil
			})
			initialUninstallFixture(t, b, nil)
			require.ErrorContains(t, b.impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "test-context", CertManagerRelease{}), "cleanup interruption")
			require.True(t, injected)
			_, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), initialCertificateJournal, metav1.GetOptions{})
			require.NoError(t, err)
			// Helm already removed Radius. Retry only the inventory that the CLI confirmed.
			options := NewDefaultClusterOptions()
			confirmed, err := b.impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
			require.NoError(t, err)
			client := NewMockHelmClient(gomock.NewController(t))
			client.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound)
			b.impl.Helm = client
			require.NoError(t, b.impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", confirmed))
			require.NoError(t, fresh().run(t.Context()))
		})
	}
}

func TestInitialCertificateUninstallCancellation(t *testing.T) {
	b, _ := initialControllerFixture(t, "selfSigned", "radius")
	require.NoError(t, b.run(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	initialUninstallFixture(t, b, cancel)
	require.ErrorIs(t, b.impl.UninstallRadius(ctx, NewDefaultClusterOptions(), "test-context", CertManagerRelease{}), context.Canceled)
	_, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), initialCertificateJournal, metav1.GetOptions{})
	require.NoError(t, err)
	_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), "radius-ca", metav1.GetOptions{})
	require.NoError(t, err)
}

func TestInitialCertificateControllerFixtureRecovery(t *testing.T) {
	for _, point := range []string{"namespace intent", "root journal conflict", "source journal conflict", "chart interruption"} {
		t.Run(point, func(t *testing.T) {
			b, retry := initialControllerFixture(t, "selfSigned", "radius")
			injected := false
			kube := b.store.kube.(*kubefake.Clientset)
			kube.PrependReactor("create", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
				object := action.(k8stesting.CreateAction).GetObject().(*corev1.ConfigMap)
				if point == "namespace intent" && !injected && object.Name == initialCertificateJournal {
					injected = true
					return true, nil, errors.New("fixture interruption")
				}
				return false, nil, nil
			})
			kube.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
				object := action.(k8stesting.UpdateAction).GetObject().(*corev1.ConfigMap)
				if injected || object.Name != initialCertificateJournal {
					return false, nil, nil
				}
				var proposed initialCertificateState
				require.NoError(t, json.Unmarshal([]byte(object.Data[rotationJournalKey]), &proposed))
				if point == "root journal conflict" && len(proposed.Roots) == 1 ||
					point == "source journal conflict" && len(proposed.Sources) == 1 {
					injected = true
					return true, nil, apierrors.NewConflict(corev1.Resource("configmaps"), object.Name, errors.New("fixture interruption"))
				}
				return false, nil, nil
			})
			if point == "chart interruption" {
				b.applyFixture = func(context.Context) error { injected = true; return errors.New("fixture interruption") }
			}
			require.ErrorContains(t, b.run(t.Context()), "fixture interruption")
			require.True(t, injected)
			if point == "namespace intent" {
				off := copyValues(b.values)
				require.NoError(t, unstructured.SetNestedField(off, false, "global", "rbac", "enabled"))
				target, plan, err := b.impl.prepareCertificateTarget(t.Context(), b.options, b.selected, off, "")
				require.NoError(t, err)
				_, err = b.impl.prepareAggregationBootstrap(t.Context(), b.options, b.selected, nil, off, "", plan, target)
				require.ErrorContains(t, err, "cannot be bypassed")
			}
			before, err := b.store.kube.CoreV1().Secrets(b.store.namespace).List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			resumed := retry()
			require.NoError(t, resumed.run(t.Context()))
			require.Equal(t, b.state.ID, resumed.state.ID)
			for _, secret := range before.Items {
				live, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(t.Context(), secret.Name, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, secret.UID, live.UID)
				require.Equal(t, secret.Data, live.Data)
			}
		})
	}
}

func TestCompletedOperatorCertificateMetadataUpdate(t *testing.T) {
	for _, mode := range []string{"caSecret", "issuerRef"} {
		t.Run(mode, func(t *testing.T) {
			b, _ := initialControllerFixture(t, mode, "external")
			ctx := t.Context()
			require.NoError(t, b.run(ctx))
			if mode == "caSecret" {
				secrets := b.store.kube.CoreV1().Secrets(b.store.namespace)
				obj, err := secrets.Get(ctx, "operator-ca", metav1.GetOptions{})
				require.NoError(t, err)
				obj.Labels = map[string]string{"operator": "updated"}
				_, err = secrets.Update(ctx, obj, metav1.UpdateOptions{})
				require.NoError(t, err)
			} else {
				issuers := b.store.dynamic.Resource(rotationIssuerResource).Namespace(b.store.namespace)
				obj, err := issuers.Get(ctx, "operator-issuer", metav1.GetOptions{})
				require.NoError(t, err)
				obj.SetResourceVersion("2")
				obj.SetLabels(map[string]string{"operator": "updated"})
				_, err = issuers.Update(ctx, obj, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			require.NoError(t, b.checkObservedMaterial(ctx))
		})
	}
}

// A cert-manager status write between durable publication and completion
// changes only the issuer's resourceVersion. It must not strand the bootstrap,
// while replacement, configuration and readiness loss still stop it.
func TestUnfinishedIssuerRefBootstrapIssuerStatusUpdate(t *testing.T) {
	for _, change := range []string{"status before retry", "status during run", "not ready", "changed spec", "replacement"} {
		t.Run(change, func(t *testing.T) {
			b, retry := initialControllerFixture(t, "issuerRef", "external")
			ctx := t.Context()
			issuers := b.store.dynamic.Resource(rotationIssuerResource).Namespace(b.store.namespace)
			changeIssuer := func() {
				issuer, err := issuers.Get(ctx, "operator-issuer", metav1.GetOptions{})
				require.NoError(t, err)
				status := "True"
				switch change {
				case "not ready":
					status = "False"
				case "changed spec":
					issuer.Object["spec"] = map[string]any{"ca": map[string]any{"secretName": "another-external-key"}}
				case "replacement":
					issuer.SetUID("replacement")
				}
				issuer.Object["status"] = map[string]any{"conditions": []any{map[string]any{
					"type": "Ready", "status": status, "observedGeneration": issuer.GetGeneration(),
				}}}
				issuer.SetResourceVersion(issuer.GetResourceVersion() + "-status")
				_, err = issuers.Update(ctx, issuer, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			if change == "status during run" {
				b.applyFixture = func(ctx context.Context) error {
					changeIssuer()
					return b.checkMaterial(ctx)
				}
				require.NoError(t, b.run(ctx))
			} else {
				b.applyFixture = func(context.Context) error { return errors.New("fixture pause") }
				require.ErrorContains(t, b.run(ctx), "fixture pause")
				changeIssuer()
				resumed := retry()
				kube := b.store.kube.(*kubefake.Clientset)
				kube.ClearActions()
				preflight := resumed.checkPrepared(ctx)
				for _, action := range kube.Actions() {
					require.Contains(t, []string{"get", "list"}, action.GetVerb(), "preflight must not refresh the pin without the Lease")
				}
				err := resumed.run(ctx)
				switch change {
				case "not ready":
					require.ErrorContains(t, preflight, "is not Ready")
					require.ErrorContains(t, err, "is not Ready")
					return
				case "changed spec", "replacement":
					require.ErrorContains(t, preflight, "pinned issuer identity or configuration changed")
					require.ErrorContains(t, err, "pinned issuer identity or configuration changed")
					return
				}
				require.NoError(t, preflight)
				require.NoError(t, err)
			}
			_, state, err := readInitialCertificateJournal(ctx, b.store)
			require.NoError(t, err)
			require.Equal(t, "complete", state.Phase)
			live, err := issuers.Get(ctx, "operator-issuer", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, live.GetResourceVersion(), state.Issuers["aggregation"].ResourceVersion)
		})
	}
}

func TestInitialCertificateRecoveryRejectsChangedMaterial(t *testing.T) {
	for _, change := range []string{"source bytes", "source mode", "signer revision", "namespace UID", "journal unknown field"} {
		t.Run(change, func(t *testing.T) {
			b, retry := initialControllerFixture(t, "caSecret", "external")
			b.applyFixture = func(context.Context) error { return errors.New("fixture pause") }
			require.ErrorContains(t, b.run(t.Context()), "fixture pause")
			ctx := t.Context()
			switch change {
			case "source bytes", "source mode", "signer revision":
				name := ucpAPIServerTrustSecretName
				if change == "signer revision" {
					name = "operator-ca"
				}
				object, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(ctx, name, metav1.GetOptions{})
				require.NoError(t, err)
				if change == "source bytes" {
					object.Data[caCertificateKey] = append(object.Data[caCertificateKey], '\n')
				} else {
					if object.Annotations == nil {
						object.Annotations = map[string]string{}
					}
					object.Annotations["radius.io/certificate-mode"] = "changed"
				}
				_, err = b.store.kube.CoreV1().Secrets(b.store.namespace).Update(ctx, object, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "namespace UID":
				object, err := b.store.kube.CoreV1().Namespaces().Get(ctx, b.store.namespace, metav1.GetOptions{})
				require.NoError(t, err)
				object.UID = "replacement"
				_, err = b.store.kube.CoreV1().Namespaces().Update(ctx, object, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "journal unknown field":
				object := b.journal.DeepCopy()
				object.Data[rotationJournalKey] = strings.Replace(object.Data[rotationJournalKey], `"version":1`, `"version":1,"unknown":true`, 1)
				_, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Update(ctx, object, metav1.UpdateOptions{})
				require.NoError(t, err)
				_, _, err = readInitialCertificateJournal(ctx, b.store)
				require.ErrorContains(t, err, "unknown field")
				return
			}
			resumed := retry()
			require.Error(t, resumed.checkPrepared(ctx), "recovery must reject changed material before dependency writes")
			resumed.applyFixture = func(context.Context) error { t.Fatal("changed material must stop before Helm"); return nil }
			require.Error(t, resumed.run(ctx))
		})
	}
}

func TestInitialCertificateCancellationAndLease(t *testing.T) {
	for _, loseLease := range []bool{false, true} {
		t.Run(fmt.Sprint(loseLease), func(t *testing.T) {
			b, _ := initialControllerFixture(t, "caSecret", "external")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b.applyFixture = func(context.Context) error {
				if loseLease {
					lease, err := b.store.kube.CoordinationV1().Leases(b.store.namespace).Get(ctx, identityOperationLeaseName, metav1.GetOptions{})
					require.NoError(t, err)
					lease.Spec.HolderIdentity = ptr.To("another-operation")
					_, err = b.store.kube.CoordinationV1().Leases(b.store.namespace).Update(ctx, lease, metav1.UpdateOptions{})
					require.NoError(t, err)
				} else {
					cancel()
				}

				return nil
			}
			b.verifyFixture = func(ctx context.Context) error { return b.checkMaterial(ctx) }
			require.Error(t, b.run(ctx))
			_, state, err := readInitialCertificateJournal(t.Context(), b.store)
			require.NoError(t, err)
			require.Equal(t, "published", state.Phase)
		})
	}
}

type countedRequestBody struct {
	io.Reader
	closes int
}

func (b *countedRequestBody) Close() error {
	b.closes++
	return nil
}

type bootstrapRoundTripFunc func(*http.Request) (*http.Response, error)

func (f bootstrapRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestInitialCertificateTransportRequestBody(t *testing.T) {
	guardErr := errors.New("mutation rejected")
	for _, scenario := range []string{"request canceled before guard", "operation canceled before guard", "guard error",
		"operation canceled in guard", "request canceled in guard", "delegated"} {
		t.Run(scenario, func(t *testing.T) {
			operation, cancelOperation := context.WithCancel(t.Context())
			defer cancelOperation()
			ctx, cancelRequest := context.WithCancel(t.Context())
			defer cancelRequest()
			switch scenario {
			case "request canceled before guard":
				cancelRequest()
			case "operation canceled before guard":
				cancelOperation()
			}
			body := &countedRequestBody{Reader: strings.NewReader("payload")}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://kubernetes/", body)
			require.NoError(t, err)
			transport := initialCertificateTransport{ctx: operation, check: func(context.Context) error {
				switch scenario {
				case "guard error":
					return guardErr
				case "operation canceled in guard":
					cancelOperation()
				case "request canceled in guard":
					cancelRequest()
				}
				return nil
			}, next: bootstrapRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, "delegated", scenario)
				require.Zero(t, body.closes)
				require.NoError(t, r.Body.Close())
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})}
			resp, err := transport.RoundTrip(req)
			switch scenario {
			case "delegated":
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
			case "guard error":
				require.ErrorIs(t, err, guardErr)
			default:
				require.ErrorIs(t, err, context.Canceled)
			}
			require.Equal(t, 1, body.closes)
		})
	}
}

func TestInitialCertificateTransportCancellation(t *testing.T) {
	t.Run("cancel during write guard", func(t *testing.T) {
		var writes atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { writes.Add(1) }))
		defer server.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		transport := initialCertificateTransport{next: http.DefaultTransport, ctx: ctx,
			check: func(context.Context) error { cancel(); return nil }}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, nil)
		require.NoError(t, err)
		_, err = transport.RoundTrip(request)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, writes.Load())
	})
	for _, owner := range []string{"operation", "request"} {
		t.Run(owner, func(t *testing.T) {
			operation, cancelOperation := context.WithCancel(t.Context())
			requestContext, cancelRequest := context.WithCancel(t.Context())
			defer cancelOperation()
			defer cancelRequest()
			started := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				close(started)
				<-request.Context().Done()
			}))
			defer server.Close()
			transport := initialCertificateTransport{next: http.DefaultTransport, ctx: operation,
				check: func(context.Context) error { t.Error("read must not invoke write guard"); return nil }}
			request, err := http.NewRequestWithContext(requestContext, http.MethodGet, server.URL, nil)
			require.NoError(t, err)
			finished := make(chan error, 1)
			go func() { _, err := transport.RoundTrip(request); finished <- err }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				cancelOperation()
				cancelRequest()
				t.Fatal("fixture transport did not start")
			}
			if owner == "operation" {
				cancelOperation()
			} else {
				cancelRequest()
			}
			require.ErrorIs(t, <-finished, context.Canceled)
		})
	}
}

func uninstallTestStore(t *testing.T) func(string, string) (*rotationStore, error) {
	t.Helper()
	store := bootstrapStoreFixture(t)
	_, err := store.kube.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: store.namespace}}, metav1.CreateOptions{})
	require.NoError(t, err)
	return func(_ string, namespace string) (*rotationStore, error) {
		require.Equal(t, store.namespace, namespace)
		return store, nil
	}
}

func TestUninstallExclusionBeforeHelm(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("provider-after-lease=%t", late), func(t *testing.T) {
			b, _ := initialControllerFixture(t, "selfSigned", "radius")
			kube := b.store.kube.(*kubefake.Clientset)
			namespace := b.store.namespace
			_, err := kube.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
			require.NoError(t, err)
			journal := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: identityProviderJournal, Namespace: namespace}}
			if late {
				kube.PrependReactor("create", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
					return false, nil, kube.Tracker().Add(journal)
				})
			} else {
				require.NoError(t, kube.Tracker().Add(journal))
			}
			client := NewMockHelmClient(gomock.NewController(t))
			b.impl.Helm = client
			stop := errors.New("Helm reached before provider journal rejection")
			client.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
			client.EXPECT().RunHelmUninstall(gomock.Any(), radiusReleaseName, namespace, true).Return(nil, stop).AnyTimes()
			err = b.impl.UninstallRadius(t.Context(), NewDefaultClusterOptions(), "test-context", CertManagerRelease{})
			require.NotErrorIs(t, err, stop)
			require.ErrorContains(t, err, identityProviderJournal)
		})
	}
}

// Helm returns from the uninstall before the garbage collector deletes the Pods of the Deployments it removed, and a
// UCP Pod that has no deletionTimestamp yet still mounts the bootstrap CA. A purge waits for it to go instead of
// failing with "cannot purge namespace containing referenced Secret", and still refuses a Pod that stays.
func TestBootstrapPurgeWaitsForRemovedPods(t *testing.T) {
	for _, tc := range []struct {
		name      string
		listsLeft int
	}{{"goes", 3}, {"remains", -1}} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := initialControllerFixture(t, "caSecret", "radius")
			require.NoError(t, b.run(t.Context()))
			b.impl.logger = func(string, ...any) {}
			b.impl.purgeReferenceTimeout, b.impl.purgeReferencePoll = 200*time.Millisecond, time.Millisecond
			kube := b.store.kube.(*kubefake.Clientset)
			lists := 0
			initialUninstallFixture(t, b, func() {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ucp-old", Namespace: b.store.namespace}}
				for _, pin := range b.state.Sources {
					volume := corev1.Volume{Name: pin.Name}
					if pin.Kind == "ConfigMap" {
						volume.ConfigMap = &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: pin.Name}}
					} else {
						volume.Secret = &corev1.SecretVolumeSource{SecretName: pin.Name}
					}
					pod.Spec.Volumes = append(pod.Spec.Volumes, volume)
				}
				_, err := kube.CoreV1().Pods(b.store.namespace).Create(t.Context(), pod, metav1.CreateOptions{})
				require.NoError(t, err)
				kube.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					lists++
					if tc.listsLeft >= 0 && lists > tc.listsLeft {
						return true, &corev1.PodList{}, nil
					}
					return false, nil, nil
				})
			})
			options := NewDefaultClusterOptions()
			options.Purge = true
			err := b.impl.UninstallRadius(t.Context(), options, "", CertManagerRelease{})
			if tc.listsLeft < 0 {
				require.ErrorContains(t, err, "Pod ucp-old still uses it")
				return
			}
			require.NoError(t, err)
			require.Greater(t, lists, tc.listsLeft, "the purge must recheck the reference until it goes")
			_, err = kube.CoreV1().ConfigMaps(b.store.namespace).Get(t.Context(), initialCertificateJournal, metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "got %v", err)
		})
	}
}

// issuedTestCASecret is the CA Secret the bootstrap issuer gives Certificate name.
func issuedTestCASecret(t *testing.T, store *rotationStore, name string, uid types.UID) *corev1.Secret {
	t.Helper()
	ca, key, _ := testSigningCA(t, nil, func(c *x509.Certificate) {
		c.Subject.CommonName = name
		c.NotBefore, c.NotAfter = store.now().Add(-time.Hour), store.now().Add(365*24*time.Hour)
	}, nil, nil)
	secret := caTLSSecret(name, ca, key)
	secret.Data[caCertificateKey] = ca
	secret.Annotations = map[string]string{"cert-manager.io/certificate-name": name,
		"cert-manager.io/issuer-name": radiusBootstrapIssuerName, "cert-manager.io/issuer-kind": "Issuer",
		"cert-manager.io/issuer-group": "cert-manager.io"}
	secret.Namespace, secret.UID, secret.ResourceVersion = store.namespace, uid, "1"
	return secret
}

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
	"errors"
	"fmt"
	"maps"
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
	"helm.sh/helm/v4/pkg/release"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

// stagedUCPAPIServerObject returns object name of kind as rad stages it for the Radius release, or, when release is
// empty, without Helm ownership metadata.
func stagedUCPAPIServerObject(kind, name, release string, annotations map[string]string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetAPIVersion("cert-manager.io/v1")
	object.SetKind(kind)
	object.SetNamespace(RadiusSystemNamespace)
	object.SetName(name)
	object.SetResourceVersion("1")
	object.SetUID(types.UID("uid-" + name))
	if release != "" {
		object.SetLabels(map[string]string{helmManagedByLabel: helmManagedByValue})
		annotations = mergeAnnotations(annotations, map[string]string{
			helmReleaseNameAnnotation:      release,
			helmReleaseNamespaceAnnotation: RadiusSystemNamespace,
		})
	}
	object.SetAnnotations(annotations)
	return object
}

func mergeAnnotations(a, b map[string]string) map[string]string {
	out := maps.Clone(a)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, b)
	return out
}

func stageObjectExists(t *testing.T, client dynamic.Interface, resource schema.GroupVersionResource, name string) bool {
	t.Helper()
	_, err := client.Resource(resource).Namespace(RadiusSystemNamespace).Get(t.Context(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

func setupUninstallStore(t *testing.T, impl *Impl) {
	t.Helper()
	kube, dyn, err := impl.ucpAPIServerTrustClients("")
	require.NoError(t, err)
	_, err = kube.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: RadiusSystemNamespace, UID: "namespace", ResourceVersion: "1"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	store := bootstrapStoreFixture(t)
	kube.(*kubefake.Clientset).PrependReactor("create", "leases", store.kube.(*kubefake.Clientset).ReactionChain[0].React)
	store.kube, store.dynamic = kube, dyn
	impl.newRotationStore = func(string, string) (*rotationStore, error) { return store, nil }
}

func countDeletes(client *dynamicfake.FakeDynamicClient) int {
	deletes := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "delete" {
			deletes++
		}
	}
	return deletes
}

// An upgrade that turns authorization on stages the radius-apiserver-ca chain before Helm adopts it. If it stops
// before Helm runs, the chain is outside the release, so Helm's uninstall leaves it; rad deletes it afterwards.
func Test_UninstallRadius_DeletesUnadoptedUCPAPIServerStage(t *testing.T) {
	var objects []runtime.Object
	for _, staged := range ucpAPIServerCAStageObjects {
		objects = append(objects, stagedUCPAPIServerObject(staged.kind, staged.name, radiusReleaseName, nil))
	}
	dynamicClient := fakeCertManagerDynamicClient(nil, objects...)

	mockHelmClient := NewMockHelmClient(gomock.NewController(t))
	options := NewDefaultClusterOptions()
	for _, c := range []struct{ releaseName, ns string }{
		{options.Radius.ReleaseName, options.Radius.Namespace},
		{options.Contour.ReleaseName, options.Contour.Namespace},
	} {
		mockHelmClient.EXPECT().RunHelmUninstall(gomock.AssignableToTypeOf(&helm.Configuration{}), c.releaseName, c.ns, true).Return(&release.UninstallReleaseResponse{}, nil)
	}
	for _, name := range []string{certManagerReleaseName} {
		mockHelmClient.EXPECT().RunHelmGet(gomock.AssignableToTypeOf(&helm.Configuration{}), name).Return(nil, driver.ErrReleaseNotFound)
	}
	impl := &Impl{
		Helm:                        mockHelmClient,
		removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
		newUCPAPIServerTrustClient:  uninstallTrustClient,
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
	}
	setupUninstallStore(t, impl)
	require.NoError(t, impl.UninstallRadius(t.Context(), options, "test-context", CertManagerRelease{}))
	for _, staged := range ucpAPIServerCAStageObjects {
		require.False(t, stageObjectExists(t, dynamicClient, staged.resource, staged.name), "uninstall must delete the staged %s %s", staged.kind, staged.name)
	}
}

func Test_deleteUnadoptedUCPAPIServerStage(t *testing.T) {
	certificate := ucpAPIServerCAStageObjects[1]
	require.Equal(t, "Certificate", certificate.kind)

	tests := []struct {
		name string
		// object replaces the staged Certificate; nil leaves it as rad stages it.
		object func() *unstructured.Unstructured
		// changeOnDelete makes the Certificate change between rad's read and its delete.
		changeOnDelete func(*unstructured.Unstructured)
		wantKept       bool
		wantWarning    string
		// wantRerunDeletes is true when a rerun reads the changed Certificate again, still finds it staged, and
		// deletes it.
		wantRerunDeletes bool
	}{
		{name: "staged for the release"},
		{
			name: "without Helm ownership",
			object: func() *unstructured.Unstructured {
				return stagedUCPAPIServerObject("Certificate", certificate.name, "", nil)
			},
			wantKept:    true,
			wantWarning: `which is not an object rad staged for the Radius release. If nothing else uses it, delete it with kubectl --context "test-context" -n radius-system delete certificate radius-apiserver-ca`,
		},
		{
			name: "of another Helm release",
			object: func() *unstructured.Unstructured {
				return stagedUCPAPIServerObject("Certificate", certificate.name, "other", nil)
			},
			wantKept:    true,
			wantWarning: "which is not an object rad staged for the Radius release",
		},
		{
			name: "kept by helm.sh/resource-policy",
			object: func() *unstructured.Unstructured {
				return stagedUCPAPIServerObject("Certificate", certificate.name, radiusReleaseName, map[string]string{helmResourcePolicyAnnotation: "keep"})
			},
			wantKept:    true,
			wantWarning: "which is not an object rad staged for the Radius release",
		},
		{
			name:             "changed after rad read it",
			changeOnDelete:   func(object *unstructured.Unstructured) { object.SetResourceVersion("2") },
			wantKept:         true,
			wantWarning:      "which changed after rad read it. Run the command again to delete it",
			wantRerunDeletes: true,
		},
		{
			name: "recreated by another owner after rad read it",
			changeOnDelete: func(object *unstructured.Unstructured) {
				object.SetUID("recreated")
				object.SetResourceVersion("2")
				object.SetLabels(nil)
				object.SetAnnotations(nil)
			},
			wantKept:    true,
			wantWarning: "which is not an object rad staged for the Radius release",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []runtime.Object
			for _, staged := range ucpAPIServerCAStageObjects {
				object := stagedUCPAPIServerObject(staged.kind, staged.name, radiusReleaseName, nil)
				if staged.name == certificate.name && staged.kind == certificate.kind && tt.object != nil {
					object = tt.object()
				}
				objects = append(objects, object)
			}
			dynamicClient := fakeCertManagerDynamicClient(nil, objects...)
			if tt.changeOnDelete != nil {
				changed := false
				dynamicClient.PrependReactor("delete", certificate.resource.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					if changed || action.(k8stesting.DeleteAction).GetName() != certificate.name {
						return false, nil, nil
					}
					changed = true
					live, err := dynamicClient.Tracker().Get(certificate.resource, RadiusSystemNamespace, certificate.name)
					require.NoError(t, err)
					object := live.(*unstructured.Unstructured).DeepCopy()
					tt.changeOnDelete(object)
					require.NoError(t, dynamicClient.Tracker().Update(certificate.resource, object, RadiusSystemNamespace))
					return true, nil, apierrors.NewConflict(certificate.resource.GroupResource(), certificate.name, fmt.Errorf("precondition failed"))
				})
			}
			var logs []string
			impl := &Impl{logger: func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) }}

			require.NoError(t, impl.deleteUnadoptedUCPAPIServerStage(t.Context(), "test-context", dynamicClient, RadiusSystemNamespace, radiusReleaseName, nil, false))
			for _, staged := range ucpAPIServerCAStageObjects {
				want := tt.wantKept && staged.name == certificate.name && staged.kind == certificate.kind
				require.Equal(t, want, stageObjectExists(t, dynamicClient, staged.resource, staged.name), "%s %s", staged.kind, staged.name)
			}
			if tt.wantWarning == "" {
				require.Empty(t, logs)
			} else {
				require.Len(t, logs, 1)
				require.Contains(t, logs[0], "Warning: rad did not delete Certificate radius-system/radius-apiserver-ca")
				require.Contains(t, logs[0], tt.wantWarning)
			}

			deletes := countDeletes(dynamicClient)
			require.NoError(t, impl.deleteUnadoptedUCPAPIServerStage(t.Context(), "test-context", dynamicClient, RadiusSystemNamespace, radiusReleaseName, nil, false))
			if tt.wantRerunDeletes {
				require.Equal(t, deletes+1, countDeletes(dynamicClient), "a rerun deletes the Certificate it read again")
				require.False(t, stageObjectExists(t, dynamicClient, certificate.resource, certificate.name))
				return
			}
			require.Equal(t, deletes, countDeletes(dynamicClient), "a rerun must not delete anything")
		})
	}

	// After an upgrade, a caller who may not read one kind of staged object still deletes the staged objects it can
	// read, and warns about the rest. Uninstall stops, because it removes cert-manager only once nothing is left.
	t.Run("forbidden to read the Certificate", func(t *testing.T) {
		for _, incompleteErr := range []bool{false, true} {
			t.Run(fmt.Sprintf("incompleteErr %t", incompleteErr), func(t *testing.T) {
				var objects []runtime.Object
				for _, staged := range ucpAPIServerCAStageObjects {
					objects = append(objects, stagedUCPAPIServerObject(staged.kind, staged.name, radiusReleaseName, nil))
				}
				dynamicClient := fakeCertManagerDynamicClient(nil, objects...)
				dynamicClient.PrependReactor("get", certificate.resource.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(certificate.resource.GroupResource(), certificate.name, errors.New("denied"))
				})
				var logs []string
				impl := &Impl{logger: func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) }}

				err := impl.deleteUnadoptedUCPAPIServerStage(t.Context(), "test-context", dynamicClient, RadiusSystemNamespace, radiusReleaseName, nil, incompleteErr)
				if incompleteErr {
					require.ErrorContains(t, err, "failed to read Certificate radius-system/radius-apiserver-ca")
					return
				}
				require.NoError(t, err)
				for _, staged := range ucpAPIServerCAStageObjects {
					_, err := dynamicClient.Tracker().Get(staged.resource, RadiusSystemNamespace, staged.name)
					require.Equal(t, staged == certificate, err == nil, "%s %s", staged.kind, staged.name)
				}
				require.Len(t, logs, 1)
				require.Contains(t, logs[0], `Warning: rad could not check for Certificate radius-system/radius-apiserver-ca, which an earlier upgrade may have staged`)
				require.Contains(t, logs[0], `delete it with kubectl --context "test-context" -n radius-system delete certificate radius-apiserver-ca`)
			})
		}
	})

	t.Run("cert-manager CRDs already removed", func(t *testing.T) {
		dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		require.NoError(t, (&Impl{}).deleteUnadoptedUCPAPIServerStage(t.Context(), "test-context", dynamicClient, RadiusSystemNamespace, radiusReleaseName, nil, false))
	})
}

// cert-manager updates the staged Certificate, or Secret radius-apiserver-ca it issued, while rad deletes it. rad reports
// the uninstall incomplete, so it keeps cert-manager, which a retry needs to delete what is left.
func Test_UninstallRadius_ChangedLeftoverKeepsCertManager(t *testing.T) {
	certificate := ucpAPIServerCAStageObjects[1]
	require.Equal(t, "Certificate", certificate.kind)
	conflict := func(resource schema.GroupResource, name string) error {
		return apierrors.NewConflict(resource, name, fmt.Errorf("precondition failed"))
	}
	tests := []struct {
		name    string
		setup   func(t *testing.T, kubeClient *kubefake.Clientset, dynamicClient *dynamicfake.FakeDynamicClient)
		wantErr string
	}{
		{
			name: "Certificate",
			setup: func(t *testing.T, _ *kubefake.Clientset, dynamicClient *dynamicfake.FakeDynamicClient) {
				var objects []runtime.Object
				for _, staged := range ucpAPIServerCAStageObjects {
					objects = append(objects, stagedUCPAPIServerObject(staged.kind, staged.name, radiusReleaseName, nil))
				}
				for _, object := range objects {
					require.NoError(t, dynamicClient.Tracker().Add(object))
				}
				changed := false
				dynamicClient.PrependReactor("delete", certificate.resource.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					if changed || action.(k8stesting.DeleteAction).GetName() != certificate.name {
						return false, nil, nil
					}
					changed = true
					live, err := dynamicClient.Tracker().Get(certificate.resource, RadiusSystemNamespace, certificate.name)
					require.NoError(t, err)
					object := live.(*unstructured.Unstructured).DeepCopy()
					require.NoError(t, unstructured.SetNestedField(object.Object, "Issuing", "status", "phase"))
					object.SetResourceVersion("2")
					require.NoError(t, dynamicClient.Tracker().Update(certificate.resource, object, RadiusSystemNamespace))
					return true, nil, conflict(certificate.resource.GroupResource(), certificate.name)
				})
			},
			wantErr: "rad did not delete Certificate radius-system/radius-apiserver-ca, which changed after rad read it",
		},
		{
			name: "Secret",
			setup: func(t *testing.T, kubeClient *kubefake.Clientset, _ *dynamicfake.FakeDynamicClient) {
				require.NoError(t, kubeClient.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerCASecretName,
					Namespace: RadiusSystemNamespace, UID: "uid-ca", ResourceVersion: "1",
					Annotations: issuedSecretAnnotations(ucpAPIServerCASecretName)}}))
				changed := false
				kubeClient.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if changed || action.(k8stesting.DeleteAction).GetName() != ucpAPIServerCASecretName {
						return false, nil, nil
					}
					changed = true
					live, err := kubeClient.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), RadiusSystemNamespace, ucpAPIServerCASecretName)
					require.NoError(t, err)
					secret := live.(*corev1.Secret).DeepCopy()
					secret.ResourceVersion = "2"
					require.NoError(t, kubeClient.Tracker().Update(corev1.SchemeGroupVersion.WithResource("secrets"), secret, RadiusSystemNamespace))
					return true, nil, conflict(corev1.Resource("secrets"), ucpAPIServerCASecretName)
				})
			},
			wantErr: "rad did not delete Secret radius-system/radius-apiserver-ca, which changed after rad read it",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			dynamicClient := fakeCertManagerDynamicClient(nil)
			tt.setup(t, kubeClient, dynamicClient)
			mockHelmClient := NewMockHelmClient(gomock.NewController(t))
			mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(&releasev1.Release{Labels: radManagedByLabels(), Version: 1}, nil)
			options := NewDefaultClusterOptions()
			mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Radius.ReleaseName, options.Radius.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
			mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Contour.ReleaseName, options.Contour.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
			impl := &Impl{
				Helm:                        mockHelmClient,
				logger:                      func(string, ...any) {},
				removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
				newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
				newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
				newCertManagerStorageClient: fakeCertManagerStorage(ownedCertManager(1)),
			}
			setupUninstallStore(t, impl)
			err := impl.UninstallRadius(t.Context(), options, "test-context", ownedCertManager(1))
			require.ErrorContains(t, err, tt.wantErr)
			var removed *RadiusRemovedError
			require.False(t, errors.As(err, &removed))
		})
	}
}

// Helm uninstall leaves the Secrets that cert-manager issued for the Certificates of the release, since they have no
// owner reference, and Secret ucp-cert when an interrupted switch to authorization off staged it before Helm adopted
// it. rad deletes those it or cert-manager wrote for the release, and warns about any other Secret with their names.
func Test_UninstallRadius_DeletesUCPAPIServerSecrets(t *testing.T) {
	issued := func(name, certificate string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: RadiusSystemNamespace, UID: types.UID("uid-" + name), ResourceVersion: "1",
			Annotations: issuedSecretAnnotations(certificate)}}
	}
	stagedOffCertificate := func(release string) *unstructured.Unstructured {
		object := stagedUCPAPIServerObject("Secret", ucpOffCertificateSecretName, release, nil)
		object.SetAPIVersion("v1")
		return object
	}
	tests := []struct {
		name       string
		secrets    []runtime.Object
		staged     *unstructured.Unstructured
		wantKept   []string
		wantLogged []string
	}{
		{
			name:    "issued for the release",
			secrets: []runtime.Object{issued(ucpAPIServerCASecretName, ucpAPIServerCASecretName), issued(ucpAPIServerTLSSecretName, ucpAPIServerCertificateName)},
			staged:  stagedOffCertificate(radiusReleaseName),
		},
		{
			name:     "with other owners",
			secrets:  []runtime.Object{issued(ucpAPIServerCASecretName, "other"), issued(ucpAPIServerTLSSecretName, "other")},
			staged:   stagedOffCertificate(""),
			wantKept: []string{ucpAPIServerCASecretName, ucpAPIServerTLSSecretName, ucpOffCertificateSecretName},
			wantLogged: []string{
				"Secret radius-system/ucp-cert, which is not an object rad staged for the Radius release",
				"radius-system/radius-apiserver-ca", "radius-system/ucp-apiserver-tls",
			},
		},
		{
			// cert-manager sets certificate-name on every Secret it issues, so a Secret that another release or an
			// operator issued for a Certificate of that name has it too; only the chart's release annotations make it
			// this release's.
			name:     "issued for a Certificate of that name without the release annotations",
			secrets:  []runtime.Object{foreignIssuedSecret(ucpAPIServerCASecretName, ucpAPIServerCASecretName, nil), foreignIssuedSecret(ucpAPIServerTLSSecretName, ucpAPIServerCertificateName, nil)},
			wantKept: []string{ucpAPIServerCASecretName, ucpAPIServerTLSSecretName},
			wantLogged: []string{
				`Secret radius-system/radius-apiserver-ca, which cert-manager did not issue for Certificate radius-apiserver-ca of Helm release "radius"`,
				`Secret radius-system/ucp-apiserver-tls, which cert-manager did not issue for Certificate ucp-cert of Helm release "radius"`,
			},
		},
		{
			name: "issued for another release",
			secrets: []runtime.Object{
				foreignIssuedSecret(ucpAPIServerCASecretName, ucpAPIServerCASecretName, map[string]string{releaseNameAnnotation: "other", releaseNamespaceAnnotation: RadiusSystemNamespace}),
				foreignIssuedSecret(ucpAPIServerTLSSecretName, ucpAPIServerCertificateName, map[string]string{releaseNameAnnotation: radiusReleaseName, releaseNamespaceAnnotation: "other"}),
			},
			wantKept:   []string{ucpAPIServerCASecretName, ucpAPIServerTLSSecretName},
			wantLogged: []string{"radius-system/radius-apiserver-ca", "radius-system/ucp-apiserver-tls"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset(tt.secrets...)
			var staged []runtime.Object
			if tt.staged != nil {
				staged = append(staged, tt.staged)
			}
			dynamicClient := fakeCertManagerDynamicClient(nil, staged...)
			mockHelmClient := NewMockHelmClient(gomock.NewController(t))
			options := NewDefaultClusterOptions()
			for _, c := range []struct{ releaseName, ns string }{
				{options.Radius.ReleaseName, options.Radius.Namespace},
				{options.Contour.ReleaseName, options.Contour.Namespace},
			} {
				mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), c.releaseName, c.ns, true).Return(&release.UninstallReleaseResponse{}, nil)
			}
			mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound)
			var logs []string
			impl := &Impl{
				Helm:                        mockHelmClient,
				logger:                      func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) },
				removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
				newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
				newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
			}
			setupUninstallStore(t, impl)
			require.NoError(t, impl.UninstallRadius(t.Context(), options, "test-context", CertManagerRelease{}))

			for _, name := range []string{ucpAPIServerCASecretName, ucpAPIServerTLSSecretName} {
				_, err := kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), name, metav1.GetOptions{})
				if slices.Contains(tt.wantKept, name) {
					require.NoError(t, err, "uninstall must keep Secret %s", name)
				} else {
					require.True(t, apierrors.IsNotFound(err), "uninstall must delete Secret %s, got %v", name, err)
				}
			}
			require.Equal(t, slices.Contains(tt.wantKept, ucpOffCertificateSecretName),
				stageObjectExists(t, dynamicClient, corev1.SchemeGroupVersion.WithResource("secrets"), ucpOffCertificateSecretName))
			joined := strings.Join(logs, "\n")
			for _, want := range tt.wantLogged {
				require.Contains(t, joined, want)
			}
			if len(tt.wantLogged) == 0 {
				require.Empty(t, logs)
			}
		})
	}
}

// rad lists workloads only for a Secret it could delete, so an uninstaller who may not list CronJobs can remove a
// release that left no Secret, while a staged Secret is kept when rad cannot check its consumers.
func Test_UninstallRadius_ListsWorkloadsOnlyForCandidates(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprintf("staged=%t", staged), func(t *testing.T) {
			kubeClient := kubefake.NewSimpleClientset()
			listedCronJobs := false
			kubeClient.PrependReactor("list", "cronjobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				listedCronJobs = true
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "cronjobs"}, "", errors.New("denied"))
			})
			var objects []runtime.Object
			if staged {
				object := stagedUCPAPIServerObject("Secret", ucpOffCertificateSecretName, radiusReleaseName, nil)
				object.SetAPIVersion("v1")
				objects = append(objects, object)
			}
			dynamicClient := fakeCertManagerDynamicClient(nil, objects...)
			mockHelmClient := NewMockHelmClient(gomock.NewController(t))
			options := NewDefaultClusterOptions()
			mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Radius.ReleaseName, options.Radius.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
			mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Contour.ReleaseName, options.Contour.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil).AnyTimes()
			mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
			impl := &Impl{
				Helm:                        mockHelmClient,
				logger:                      func(string, ...any) {},
				removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
				newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
				newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
			}
			setupUninstallStore(t, impl)

			err := impl.UninstallRadius(t.Context(), options, "test-context", CertManagerRelease{})
			if !staged {
				require.NoError(t, err)
				require.False(t, listedCronJobs, "rad must not list workloads when no Secret is left to delete")
				return
			}
			require.ErrorContains(t, err, "cronjobs")
			require.True(t, stageObjectExists(t, dynamicClient, secretsResource, ucpOffCertificateSecretName))
		})
	}
}

// foreignIssuedSecret is a Secret that cert-manager issued for a Certificate named certificate, with release
// annotations release, but that the Radius release did not declare.
func foreignIssuedSecret(name, certificate string, release map[string]string) *corev1.Secret {
	annotations := map[string]string{certificateNameAnnotation: certificate}
	maps.Copy(annotations, release)
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: RadiusSystemNamespace, UID: types.UID("uid-" + name), ResourceVersion: "1",
		Annotations: annotations}}
}

// cert-manager's certificate-name annotation names a producer, not an owner. A normal uninstall deletes a legacy
// Secret only with this release's markers, keeps an unmarked one with a diagnostic, and deletes it only once the
// operator confirms it as a leftover.
func Test_UninstallRadius_KeepsUnmarkedLegacySecret(t *testing.T) {
	leaf := func(name, certificate string, annotations map[string]string, labels map[string]string) *corev1.Secret {
		secret := tlsSecret(name, issueUCPCertificate(t, newTestCA(t, "legacy")), nil)
		secret.Namespace, secret.UID, secret.ResourceVersion = RadiusSystemNamespace, types.UID("uid-"+name), "1"
		secret.Annotations = map[string]string{certificateNameAnnotation: certificate}
		maps.Copy(secret.Annotations, annotations)
		secret.Labels = labels
		return secret
	}
	kubeClient := kubefake.NewSimpleClientset(
		leaf("controller-mtls", "controller-cert", nil, nil),
		leaf("applications-rp-mtls", "applications-rp-cert", issuedSecretAnnotations("applications-rp-cert"), nil),
		leaf("dynamic-rp-mtls", "dynamic-rp-cert", map[string]string{helmReleaseNameAnnotation: radiusReleaseName, helmReleaseNamespaceAnnotation: RadiusSystemNamespace},
			map[string]string{helmManagedByLabel: helmManagedByValue}),
		leaf("bicep-de-mtls", "bicep-de-cert", map[string]string{releaseNameAnnotation: "other", releaseNamespaceAnnotation: RadiusSystemNamespace}, nil),
		leaf("ucp-mtls", "ucp-cert", map[string]string{helmReleaseNameAnnotation: "other", helmReleaseNamespaceAnnotation: RadiusSystemNamespace},
			map[string]string{helmManagedByLabel: helmManagedByValue}),
	)
	dynamicClient := fakeCertManagerDynamicClient(nil)
	mockHelmClient := NewMockHelmClient(gomock.NewController(t))
	options := NewDefaultClusterOptions()
	for _, c := range []struct{ releaseName, ns string }{
		{options.Radius.ReleaseName, options.Radius.Namespace},
		{options.Contour.ReleaseName, options.Contour.Namespace},
	} {
		mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), c.releaseName, c.ns, true).Return(&release.UninstallReleaseResponse{}, nil)
	}
	mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound)
	var logs []string
	impl := &Impl{
		Helm:                        mockHelmClient,
		logger:                      func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) },
		removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
		newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
	}
	setupUninstallStore(t, impl)
	require.NoError(t, impl.UninstallRadius(t.Context(), options, "test-context", CertManagerRelease{}))

	exists := func(name string) bool {
		_, err := kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			require.True(t, apierrors.IsNotFound(err), "%s: %v", name, err)
		}
		return err == nil
	}
	require.True(t, exists("controller-mtls"), "an unmarked legacy Secret must survive a normal uninstall")
	require.True(t, exists("bicep-de-mtls"), "a Secret marked for another release must survive")
	require.True(t, exists("ucp-mtls"), "a Secret with another release's Helm metadata must survive")
	require.False(t, exists("applications-rp-mtls"), "a Secret with this release's markers is deleted")
	require.False(t, exists("dynamic-rp-mtls"), "a Secret with this release's Helm metadata is deleted")
	joined := strings.Join(logs, "\n")
	require.Contains(t, joined, "Secret radius-system/controller-mtls")
	require.Contains(t, joined, kubectlCommand("test-context", RadiusSystemNamespace, "delete secret controller-mtls"))

	leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Equal(t, []string{"Secret radius-system/controller-mtls"}, leftoverNames(leftovers))
	mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound)
	require.NoError(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", leftovers))
	require.False(t, exists("controller-mtls"), "a confirmed unmarked leftover is deleted")
	require.True(t, exists("bicep-de-mtls"))
	require.True(t, exists("ucp-mtls"))
}

// A Certificate can start targeting the staged Secret ucp-cert after the operator confirms it, without changing the
// Secret. Cleanup keeps the Secret while the Certificate targets it and deletes it on a retry once the Certificate is gone.
func Test_DeleteRadiusUninstallLeftovers_KeepsStagedSecretTargetedByCertificate(t *testing.T) {
	staged := stagedUCPAPIServerObject("Secret", ucpOffCertificateSecretName, radiusReleaseName, nil)
	staged.SetAPIVersion("v1")
	kubeClient := kubefake.NewSimpleClientset()
	dynamicClient := fakeCertManagerDynamicClient(nil, staged)
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")
	targeted := true
	dynamicClient.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if targeted && action.(k8stesting.DeleteAction).GetName() == ucpOffCertificateSecretName {
			t.Error("rad must not delete a Secret that a live Certificate targets")
		}
		return false, nil, nil
	})
	failGet := false
	dynamicClient.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if failGet && action.(k8stesting.GetAction).GetName() == ucpOffCertificateSecretName {
			failGet = false
			return true, nil, apierrors.NewServiceUnavailable("transient")
		}
		return false, nil, nil
	})
	mockHelmClient := NewMockHelmClient(gomock.NewController(t))
	mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
	impl := &Impl{
		Helm:                        mockHelmClient,
		logger:                      func(string, ...any) {},
		newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
	}
	setupUninstallStore(t, impl)
	options := NewDefaultClusterOptions()

	leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Contains(t, leftoverNames(leftovers), "Secret radius-system/"+ucpOffCertificateSecretName)

	certificate := stagedUCPAPIServerObject("Certificate", "other-cert", "", nil)
	require.NoError(t, unstructured.SetNestedField(certificate.Object, ucpOffCertificateSecretName, "spec", "secretName"))
	_, err = dynamicClient.Resource(certManagerCertificatesResource).Namespace(RadiusSystemNamespace).Create(t.Context(), certificate, metav1.CreateOptions{})
	require.NoError(t, err)
	// A failed read of the Secret must not skip the Certificate check.
	failGet = true
	require.ErrorContains(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", leftovers), "transient")
	require.False(t, failGet)
	require.True(t, stageObjectExists(t, dynamicClient, secrets, ucpOffCertificateSecretName))
	_ = impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", leftovers)
	require.True(t, stageObjectExists(t, dynamicClient, secrets, ucpOffCertificateSecretName))
	leftovers, err = impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.NotContains(t, leftoverNames(leftovers), "Secret radius-system/"+ucpOffCertificateSecretName)

	targeted = false
	require.NoError(t, dynamicClient.Resource(certManagerCertificatesResource).Namespace(RadiusSystemNamespace).Delete(t.Context(), "other-cert", metav1.DeleteOptions{}))
	leftovers, err = impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Contains(t, leftoverNames(leftovers), "Secret radius-system/"+ucpOffCertificateSecretName)
	require.NoError(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", leftovers))
	require.False(t, stageObjectExists(t, dynamicClient, secrets, ucpOffCertificateSecretName))
}

// A rollback, or an upgrade, to a chart that still declares part of the radius-apiserver-ca chain, such as the
// radius-selfsigned-bootstrap Issuer of the parent chart, must not delete that part after Helm applies it.
func Test_deleteUnadoptedUCPAPIServerStage_KeepsDeclaredObjects(t *testing.T) {
	var objects []runtime.Object
	for _, staged := range ucpAPIServerCAStageObjects {
		objects = append(objects, stagedUCPAPIServerObject(staged.kind, staged.name, radiusReleaseName, nil))
	}
	dynamicClient := fakeCertManagerDynamicClient(nil, objects...)
	declared, err := manifestObjects("apiVersion: cert-manager.io/v1\nkind: Issuer\nmetadata:\n  name: " + radiusBootstrapIssuerName + "\n---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: ucp-cert\n")
	require.NoError(t, err)

	require.NoError(t, (&Impl{}).deleteUnadoptedUCPAPIServerStage(t.Context(), "test-context", dynamicClient, RadiusSystemNamespace, radiusReleaseName, declared, false))
	for _, staged := range ucpAPIServerCAStageObjects {
		require.Equal(t, staged.name == radiusBootstrapIssuerName, stageObjectExists(t, dynamicClient, staged.resource, staged.name), "%s %s", staged.kind, staged.name)
	}
}

// Helm removes the Radius release before rad deletes these objects, so a failed delete leaves them with no release. The
// failed uninstall still removes Contour, which a retry would skip. A retried uninstall lists the objects and resumes the
// cleanup; it never lists objects that other owners wrote.
func Test_RadiusUninstallLeftovers_ResumesFailedCleanup(t *testing.T) {
	issued := func(name, certificate string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: RadiusSystemNamespace, UID: types.UID("uid-" + name), ResourceVersion: "1",
			Annotations: issuedSecretAnnotations(certificate)}}
	}
	trust := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerTrustSecretName, Namespace: RadiusSystemNamespace, UID: "uid-trust", ResourceVersion: "1",
			Annotations: trustSecretAnnotations()},
		Data: map[string][]byte{caCertificateKey: []byte("ca")},
	}
	kubeClient := kubefake.NewSimpleClientset(issued(ucpAPIServerCASecretName, ucpAPIServerCASecretName), issued(ucpAPIServerTLSSecretName, ucpAPIServerCertificateName),
		issued("other-secret", "other"), trust)
	failDelete := true
	kubeClient.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if failDelete && action.(k8stesting.DeleteAction).GetName() == ucpAPIServerTLSSecretName {
			return true, nil, apierrors.NewServiceUnavailable("unavailable")
		}
		return false, nil, nil
	})
	staged := stagedUCPAPIServerObject("Issuer", radiusAPIServerIssuerName, radiusReleaseName, nil)
	foreign := stagedUCPAPIServerObject("Certificate", ucpAPIServerCASecretName, "", nil)
	require.NoError(t, unstructured.SetNestedField(foreign.Object, ucpAPIServerCASecretName, "spec", "secretName"))
	dynamicClient := fakeCertManagerDynamicClient(nil, staged, foreign)
	mockHelmClient := NewMockHelmClient(gomock.NewController(t))
	mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(&releasev1.Release{Labels: radManagedByLabels(), Version: 1}, nil)
	options := NewDefaultClusterOptions()
	mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Radius.ReleaseName, options.Radius.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
	mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Contour.ReleaseName, options.Contour.Namespace, true).Return(nil, errors.New("contour unavailable"))
	gateway := &defaultContourGatewayCalls{}
	impl := &Impl{
		Helm:                        mockHelmClient,
		logger:                      func(string, ...any) {},
		removeDefaultContourGateway: gateway.remove,
		newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
		newCertManagerStorageClient: fakeCertManagerStorage(ownedCertManager(1)),
	}
	setupUninstallStore(t, impl)
	uninstallErr := impl.UninstallRadius(t.Context(), options, "test-context", ownedCertManager(1))
	require.ErrorContains(t, uninstallErr, ucpAPIServerTLSSecretName)
	require.ErrorContains(t, uninstallErr, "contour unavailable")
	require.Equal(t, 1, gateway.removeCalls)

	leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Equal(t, []string{"Secret radius-system/" + ucpAPIServerTLSSecretName}, leftoverNames(leftovers))

	mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound)
	failDelete = false
	require.NoError(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", leftovers))
	leftovers, err = impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Empty(t, leftovers)
	_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), "other-secret", metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, stageObjectExists(t, dynamicClient, certManagerCertificatesResource, ucpAPIServerCASecretName))
}

// When the radius-apiserver-ca Certificate is gone but a staged radius-apiserver-issuer that signs from the CA Secret
// remains, one resumed uninstall deletes the Issuer and then the CA Secret, which holds a private key. An Issuer with
// helm.sh/resource-policy: keep is not listed, so the CA Secret it signs from stays, even when the list deletes the CA
// Certificate that writes it. An Issuer recreated after rad deleted the listed one stops the cleanup before the Secret.
func Test_RadiusUninstallLeftovers_ListsCASecretOfListedIssuer(t *testing.T) {
	tests := []struct {
		name          string
		annotations   map[string]string
		certificate   bool
		recreate      bool
		wantLeftovers []string
		wantErr       string
		wantCAKept    bool
		wantIssuer    bool
	}{
		{
			name:          "staged Issuer",
			wantLeftovers: []string{"Issuer radius-system/" + radiusAPIServerIssuerName, "Secret radius-system/" + ucpAPIServerCASecretName},
		},
		{
			name:          "Issuer kept by resource policy",
			annotations:   map[string]string{helmResourcePolicyAnnotation: "keep"},
			wantLeftovers: []string{},
			wantCAKept:    true,
			wantIssuer:    true,
		},
		{
			name:          "Issuer kept by resource policy, staged Certificate",
			annotations:   map[string]string{helmResourcePolicyAnnotation: "keep"},
			certificate:   true,
			wantLeftovers: []string{"Certificate radius-system/" + ucpAPIServerCASecretName},
			wantCAKept:    true,
			wantIssuer:    true,
		},
		{
			name:          "Issuer recreated after its delete",
			recreate:      true,
			wantLeftovers: []string{"Issuer radius-system/" + radiusAPIServerIssuerName, "Secret radius-system/" + ucpAPIServerCASecretName},
			wantErr:       "signs from Secret radius-system/" + ucpAPIServerCASecretName + " again",
			wantCAKept:    true,
			wantIssuer:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ca := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerCASecretName, Namespace: RadiusSystemNamespace, UID: "uid-ca", ResourceVersion: "1",
				Annotations: issuedSecretAnnotations(ucpAPIServerCASecretName)}}
			kubeClient := kubefake.NewSimpleClientset(ca)
			issuer := stagedUCPAPIServerObject("Issuer", radiusAPIServerIssuerName, radiusReleaseName, tt.annotations)
			require.NoError(t, unstructured.SetNestedField(issuer.Object, ucpAPIServerCASecretName, "spec", "ca", "secretName"))
			objects := []runtime.Object{issuer}
			if tt.certificate {
				certificate := stagedUCPAPIServerObject("Certificate", ucpAPIServerCASecretName, radiusReleaseName, nil)
				require.NoError(t, unstructured.SetNestedField(certificate.Object, ucpAPIServerCASecretName, "spec", "secretName"))
				objects = append(objects, certificate)
			}
			dynamicClient := fakeCertManagerDynamicClient(nil, objects...)
			if tt.recreate {
				dynamicClient.PrependReactor("delete", "issuers", func(action k8stesting.Action) (bool, runtime.Object, error) {
					recreated := issuer.DeepCopy()
					recreated.SetUID("uid-recreated")
					require.NoError(t, dynamicClient.Tracker().Delete(certManagerIssuersResource, RadiusSystemNamespace, radiusAPIServerIssuerName))
					return true, nil, dynamicClient.Tracker().Add(recreated)
				})
			}
			impl := &Impl{
				logger:                      func(string, ...any) {},
				newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
				newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
			}
			setupUninstallStore(t, impl)
			client := NewMockHelmClient(gomock.NewController(t))
			client.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
			impl.Helm = client
			options := NewDefaultClusterOptions()

			leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
			require.NoError(t, err)
			require.Equal(t, tt.wantLeftovers, leftoverNames(leftovers))
			// An empty list has nothing to confirm, and DeleteRadiusUninstallLeftovers rejects it.
			if len(leftovers) > 0 {
				err = impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", leftovers)
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
				} else {
					require.NoError(t, err)
				}
			}

			_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerCASecretName, metav1.GetOptions{})
			require.Equal(t, tt.wantCAKept, err == nil, "CA Secret: %v", err)
			require.Equal(t, tt.wantIssuer, stageObjectExists(t, dynamicClient, certManagerIssuersResource, radiusAPIServerIssuerName))
			if tt.recreate {
				return
			}
			leftovers, err = impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
			require.NoError(t, err)
			require.Empty(t, leftovers)
		})
	}
}

func TestUninstallPurgeAfterDeleteFailure(t *testing.T) {
	for _, scenario := range []string{"unchanged", "replaced", "foreign", "journal"} {
		t.Run(scenario, func(t *testing.T) {
			c := newStageCluster(t, nil, false)
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerTLSSecretName,
				Namespace: RadiusSystemNamespace, UID: "original", ResourceVersion: "1",
				Annotations: issuedSecretAnnotations(ucpAPIServerCertificateName)}}
			require.NoError(t, c.kube.Tracker().Add(secret))
			options := NewDefaultClusterOptions()
			options.Purge = true
			mock := NewMockHelmClient(gomock.NewController(t))
			mock.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
			mock.EXPECT().RunHelmUninstall(gomock.Any(), options.Radius.ReleaseName, options.Radius.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
			mock.EXPECT().RunHelmUninstall(gomock.Any(), options.Contour.ReleaseName, options.Contour.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
			impl := c.impl(mock)
			impl.removeDefaultContourGateway = (&defaultContourGatewayCalls{}).remove
			c.kube.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				require.Equal(t, secret.Name, action.(k8stesting.DeleteAction).GetName())
				switch scenario {
				case "replaced", "foreign":
					next := secret.DeepCopy()
					next.ResourceVersion = "2"
					if scenario == "replaced" {
						next.UID = "replacement"
					} else {
						next.Annotations = nil
					}
					require.NoError(t, c.kube.Tracker().Update(secretsResource, next, secret.Namespace))
				case "journal":
					require.NoError(t, c.kube.Tracker().Add(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: identityProviderJournal, Namespace: secret.Namespace}}))
				}
				return true, nil, apierrors.NewServiceUnavailable("retry")
			})
			err := impl.UninstallRadius(t.Context(), options, "test-context", CertManagerRelease{})
			require.Error(t, err)
			var removed *RadiusRemovedError
			require.Equal(t, scenario == "unchanged", errors.As(err, &removed), "%v", err)
			// Helm already removed the release, so a rerun finds none and cannot purge: the caller needs to know.
			var refused *PurgeRefusedAfterRemovalError
			require.Equal(t, scenario != "unchanged", errors.As(err, &refused), "%v", err)
		})
	}
}

func Test_RadiusUninstallLeftovers_ProviderGuard(t *testing.T) {
	c := newStageCluster(t, nil, false)
	helmClient := NewMockHelmClient(gomock.NewController(t))
	helmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
	impl := c.impl(helmClient)
	options := NewDefaultClusterOptions()
	confirmed := []UninstallLeftover{{Namespace: RadiusSystemNamespace, Kind: "Secret", Name: "test", uid: "old", resourceVersion: "1"}}
	_, err := c.kube.CoreV1().ConfigMaps(RadiusSystemNamespace).Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: identityProviderJournal}}, metav1.CreateOptions{})
	require.NoError(t, err)
	c.kube.ClearActions()
	c.dynamic.ClearActions()
	_, err = impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.ErrorContains(t, err, identityProviderJournal)
	require.ErrorContains(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", confirmed), identityProviderJournal)
	require.ErrorContains(t, impl.UninstallRadius(t.Context(), options, "test-context", CertManagerRelease{}), identityProviderJournal)
	requireOnlyCertificateGuardReads(t, c)
}

// A retried uninstall lists the Secret of a staged radius-apiserver-ca Certificate with it, because deleting the
// Certificate leaves the Secret unused, and deletes only what it listed: a Secret replaced while the user confirms
// survives. A Certificate that Helm keeps still writes the Secret, so neither is listed.
func Test_RadiusUninstallLeftovers_ListsCertificateSecret(t *testing.T) {
	t.Run("Certificate kept", func(t *testing.T) {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerCASecretName, Namespace: RadiusSystemNamespace, UID: "uid-1",
			ResourceVersion: "1", Annotations: issuedSecretAnnotations(ucpAPIServerCASecretName)}}
		kubeClient := kubefake.NewSimpleClientset(secret)
		certificate := stagedUCPAPIServerObject("Certificate", ucpAPIServerCASecretName, radiusReleaseName, map[string]string{helmResourcePolicyAnnotation: "keep"})
		require.NoError(t, unstructured.SetNestedField(certificate.Object, ucpAPIServerCASecretName, "spec", "secretName"))
		dynamicClient := fakeCertManagerDynamicClient(nil, certificate)
		impl := &Impl{
			logger:                      func(string, ...any) {},
			newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
			newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
		}

		setupUninstallStore(t, impl)
		leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), NewDefaultClusterOptions(), "test-context")
		require.NoError(t, err)
		require.Empty(t, leftovers)
	})
	for _, changed := range []string{"", "Secret", "Certificate"} {
		t.Run("changed="+changed, func(t *testing.T) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerCASecretName, Namespace: RadiusSystemNamespace, UID: "uid-1",
				ResourceVersion: "1", Annotations: issuedSecretAnnotations(ucpAPIServerCASecretName)}}
			kubeClient := kubefake.NewSimpleClientset(secret)
			kubeClient.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				live, err := kubeClient.Tracker().Get(secretsResource, RadiusSystemNamespace, ucpAPIServerCASecretName)
				if err != nil {
					return false, nil, nil
				}
				preconditions := action.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
				if preconditions != nil && (preconditions.UID == nil || *preconditions.UID != live.(*corev1.Secret).UID) {
					return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), ucpAPIServerCASecretName, errors.New("uid precondition failed"))
				}
				return false, nil, nil
			})
			cert := stagedUCPAPIServerObject("Certificate", ucpAPIServerCASecretName, radiusReleaseName, nil)
			require.NoError(t, unstructured.SetNestedField(cert.Object, ucpAPIServerCASecretName, "spec", "secretName"))
			dynamicClient := fakeCertManagerDynamicClient(nil, cert)
			impl := &Impl{
				logger:                      func(string, ...any) {},
				newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
				newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
			}

			setupUninstallStore(t, impl)
			client := NewMockHelmClient(gomock.NewController(t))
			client.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound)
			impl.Helm = client
			leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), NewDefaultClusterOptions(), "test-context")
			require.NoError(t, err)
			require.Equal(t, []string{"Certificate radius-system/" + ucpAPIServerCASecretName, "Secret radius-system/" + ucpAPIServerCASecretName}, leftoverNames(leftovers))

			late := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ucp-spiffe", Namespace: RadiusSystemNamespace, UID: "late", ResourceVersion: "2", Annotations: map[string]string{certificateNameAnnotation: "ucp-spiffe"}}}
			_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), late, metav1.CreateOptions{})
			require.NoError(t, err)
			switch changed {
			case "Secret":
				require.NoError(t, kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Delete(t.Context(), ucpAPIServerCASecretName, metav1.DeleteOptions{}))
				secret.UID = "uid-2"
				_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(), secret, metav1.CreateOptions{})
				require.NoError(t, err)
			case "Certificate":
				certificate := cert.DeepCopy()
				certificate.SetResourceVersion("2")
				require.NoError(t, unstructured.SetNestedField(certificate.Object, int64(2), "status", "revision"))
				require.NoError(t, dynamicClient.Tracker().Update(certManagerCertificatesResource, certificate, RadiusSystemNamespace))
			}
			require.NoError(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", leftovers))
			_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), late.Name, metav1.GetOptions{})
			require.NoError(t, err, "a newly eligible object was not confirmed")
			require.Equal(t, changed == "Certificate", stageObjectExists(t, dynamicClient, certManagerCertificatesResource, ucpAPIServerCASecretName))
			_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerCASecretName, metav1.GetOptions{})
			require.Equal(t, changed != "", err == nil, "changed Secret or Secret behind a changed Certificate kept: %v", err)
		})
	}
}

func leftoverNames(leftovers []UninstallLeftover) []string {
	names := []string{}
	for _, leftover := range leftovers {
		names = append(names, leftover.String())
	}
	return names
}

func Test_RadiusUninstallLeftovers_KeepsReferencedTrustSecret(t *testing.T) {
	trust := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerTrustSecretName, Namespace: RadiusSystemNamespace, UID: "uid-trust", ResourceVersion: "1",
			Annotations: trustSecretAnnotations()},
		Data: map[string][]byte{caCertificateKey: newTestCA(t, "ucp-ca").pem},
	}
	kubeClient := kubefake.NewSimpleClientset(trust)
	impl := trustImpl(kubeClient, fakeCertManagerDynamicClient(nil))
	options := NewDefaultClusterOptions()
	trustLeftover := []string{"Secret radius-system/" + ucpAPIServerTrustSecretName}

	setupUninstallStore(t, impl)
	mock := NewMockHelmClient(gomock.NewController(t))
	impl.Helm = mock
	mock.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
	listed, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Equal(t, trustLeftover, leftoverNames(listed))

	deployment := ucpDeployment(true)
	deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: "ucp", Env: []corev1.EnvVar{{Name: "TRUST", ValueFrom: &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: ucpAPIServerTrustSecretName}, Key: caCertificateKey},
	}}}}}
	_, err = kubeClient.AppsV1().Deployments(RadiusSystemNamespace).Create(t.Context(), deployment, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", listed))
	_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
	require.NoError(t, err, "a resumed uninstall must keep a trust Secret the ucp pod template references")
	leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Empty(t, leftovers, "a resumed uninstall must not list a trust Secret the ucp pod template references")

	require.NoError(t, kubeClient.AppsV1().Deployments(RadiusSystemNamespace).Delete(t.Context(), "ucp", metav1.DeleteOptions{}))
	leftovers, err = impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Equal(t, trustLeftover, leftoverNames(leftovers))
	require.NoError(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", leftovers))
	_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "got %v", err)
}

// A Certificate can start targeting radius-apiserver-trust after the operator confirms it, without changing the Secret.
// Cleanup keeps the Secret while the Certificate targets it and deletes it on a retry once the Certificate is gone.
func Test_DeleteRadiusUninstallLeftovers_KeepsTrustSecretTargetedByCertificate(t *testing.T) {
	trust := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerTrustSecretName, Namespace: RadiusSystemNamespace, UID: "uid-trust", ResourceVersion: "1",
			Annotations: trustSecretAnnotations()},
		Data: map[string][]byte{caCertificateKey: newTestCA(t, "ucp-ca").pem},
	}
	kubeClient := kubefake.NewSimpleClientset(trust)
	dynamicClient := fakeCertManagerDynamicClient(nil)
	impl := trustImpl(kubeClient, dynamicClient)
	options := NewDefaultClusterOptions()
	trustLeftover := []string{"Secret radius-system/" + ucpAPIServerTrustSecretName}
	setupUninstallStore(t, impl)
	mock := NewMockHelmClient(gomock.NewController(t))
	impl.Helm = mock
	mock.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
	listed, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Equal(t, trustLeftover, leftoverNames(listed))

	certificate := stagedUCPAPIServerObject("Certificate", "other-cert", "", nil)
	require.NoError(t, unstructured.SetNestedField(certificate.Object, ucpAPIServerTrustSecretName, "spec", "secretName"))
	certificates := dynamicClient.Resource(certManagerCertificatesResource).Namespace(RadiusSystemNamespace)
	_, err = certificates.Create(t.Context(), certificate, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", listed))
	current, err := kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
	require.NoError(t, err, "rad must keep a trust Secret that a live Certificate targets")
	require.Equal(t, trust, current)
	leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Empty(t, leftovers, "a resumed uninstall must not list a trust Secret that a live Certificate targets")

	require.NoError(t, certificates.Delete(t.Context(), "other-cert", metav1.DeleteOptions{}))
	leftovers, err = impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
	require.NoError(t, err)
	require.Equal(t, trustLeftover, leftoverNames(leftovers))
	require.NoError(t, impl.DeleteRadiusUninstallLeftovers(t.Context(), "test-context", leftovers))
	_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerTrustSecretName, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "got %v", err)
}

func Test_UninstallRadius_KeepsCASecretOfKeptIssuer(t *testing.T) {
	for _, tc := range []struct{ ca, issuer, certificate string }{
		{ucpAPIServerCASecretName, radiusAPIServerIssuerName, "kept"},
		{ucpAPIServerCASecretName, radiusAPIServerIssuerName, ""},
		{ucpAPIServerCASecretName, "operator", "staged"},
		{"radius-ca", "radius-ca-issuer", "kept"},
		{"radius-ca", "radius-ca-issuer", ""},
		{"radius-ca", "operator", ""},
		{"radius-ca", "", ""},
	} {
		t.Run(tc.ca+"/"+tc.issuer+"/"+tc.certificate, func(t *testing.T) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tc.ca, Namespace: RadiusSystemNamespace, UID: "uid-1",
				ResourceVersion: "1", Annotations: issuedSecretAnnotations(tc.ca)}}
			kubeClient := kubefake.NewSimpleClientset(secret)
			keep := map[string]string{helmResourcePolicyAnnotation: "keep"}
			var objects []runtime.Object
			if tc.issuer != "" {
				issuer := stagedUCPAPIServerObject("Issuer", tc.issuer, radiusReleaseName, keep)
				require.NoError(t, unstructured.SetNestedField(issuer.Object, tc.ca, "spec", "ca", "secretName"))
				objects = append(objects, issuer)
			}
			if tc.certificate != "" {
				annotations := keep
				if tc.certificate == "staged" {
					annotations = nil
				}
				certificate := stagedUCPAPIServerObject("Certificate", tc.ca, radiusReleaseName, annotations)
				require.NoError(t, unstructured.SetNestedField(certificate.Object, "other-ca", "spec", "secretName"))
				objects = append(objects, certificate)
			}
			dynamicClient := fakeCertManagerDynamicClient(nil, objects...)
			mockHelmClient := NewMockHelmClient(gomock.NewController(t))
			options := NewDefaultClusterOptions()
			mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Radius.ReleaseName, options.Radius.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
			mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Contour.ReleaseName, options.Contour.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
			mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
			impl := &Impl{
				Helm:                        mockHelmClient,
				logger:                      func(string, ...any) {},
				removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
				newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
				newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
			}

			setupUninstallStore(t, impl)
			leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
			require.NoError(t, err)
			listed := slices.Contains(leftoverNames(leftovers), "Secret "+RadiusSystemNamespace+"/"+tc.ca)
			require.Equal(t, tc.issuer == "", listed)
			if tc.issuer != "" {
				store, err := impl.rotationStoreForContext("test-context", RadiusSystemNamespace)
				require.NoError(t, err)
				_, err = impl.uninstallLeftovers(t.Context(), "test-context", store, true)
				require.ErrorContains(t, err, "cannot purge namespace")
			}

			require.NoError(t, impl.UninstallRadius(t.Context(), options, "test-context", CertManagerRelease{}))
			_, err = kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), tc.ca, metav1.GetOptions{})
			if tc.issuer == "" {
				require.True(t, apierrors.IsNotFound(err), "unreferenced signer should be deleted: %v", err)
			} else {
				require.NoError(t, err, "uninstall must keep the CA Secret that a kept Issuer signs from")
			}
		})
	}
}

func TestPurgeRechecksIssuerAfterInventory(t *testing.T) {
	for _, ca := range []string{"radius-ca", ucpAPIServerCASecretName} {
		t.Run(ca, func(t *testing.T) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ca, Namespace: RadiusSystemNamespace,
				UID: "uid", ResourceVersion: "1", Annotations: issuedSecretAnnotations(ca)}}
			kube := kubefake.NewSimpleClientset(secret)
			client := fakeCertManagerDynamicClient(nil)
			impl := trustImpl(kube, client)
			setupUninstallStore(t, impl)
			store, err := impl.rotationStoreForContext("test-context", RadiusSystemNamespace)
			require.NoError(t, err)
			confirmed, err := impl.uninstallLeftovers(t.Context(), "test-context", store, true)
			require.NoError(t, err)
			require.Len(t, confirmed, 1)

			// A new Issuer appears after the fresh purge inventory, before
			// the fallback for a transient failure of the confirmed delete.
			issuer := stagedUCPAPIServerObject("Issuer", "operator", "", nil)
			require.NoError(t, unstructured.SetNestedField(issuer.Object, ca, "spec", "ca", "secretName"))
			reads := 0
			client.PrependReactor("list", "issuers", func(k8stesting.Action) (bool, runtime.Object, error) {
				reads++
				if reads == 1 {
					return false, nil, nil
				}
				return true, &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*issuer}}, nil
			})
			err = impl.checkPurgeInventory(t.Context(), "test-context", store, "namespace", confirmed, true)
			require.ErrorContains(t, err, "a live Issuer still signs from "+ca)
		})
	}
}

func TestIssuerListForbiddenRetainsCA(t *testing.T) {
	const ca = "radius-ca"
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ca, Namespace: RadiusSystemNamespace,
		UID: "uid", ResourceVersion: "1", Annotations: issuedSecretAnnotations(ca)}}
	kube := kubefake.NewSimpleClientset(secret)
	client := fakeCertManagerDynamicClient(nil)
	client.PrependReactor("list", "issuers", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(certManagerIssuersResource.GroupResource(), "", errors.New("list denied"))
	})
	entry := ucpOffLeftoverSecret{secret: ca, certificate: ca}
	found, err := ucpOffLeftover(t.Context(), kube, client, RadiusSystemNamespace, entry, true)
	require.NoError(t, err)
	require.Equal(t, ucpOffSecretUnchecked, found.state)
	_, err = ucpOffLeftover(t.Context(), kube, client, RadiusSystemNamespace, entry, false)
	require.True(t, apierrors.IsForbidden(err), "uninstall: %v", err)
}

func Test_RadiusUninstallLeftovers_WarnsAboutReferencedSecret(t *testing.T) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerTLSSecretName, Namespace: RadiusSystemNamespace, UID: "uid-1",
		ResourceVersion: "1", Annotations: issuedSecretAnnotations(ucpAPIServerCertificateName)}}
	deployment := ucpDeployment(true)
	deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: "ucp", EnvFrom: []corev1.EnvFromSource{{
		SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: ucpAPIServerTLSSecretName}}}}}}
	kubeClient := kubefake.NewSimpleClientset(secret, deployment)
	impl := trustImpl(kubeClient, fakeCertManagerDynamicClient(nil))
	warnings := []string{}
	impl.logger = func(format string, args ...any) {
		if message := fmt.Sprintf(format, args...); strings.HasPrefix(message, "Warning:") {
			warnings = append(warnings, message)
		}
	}

	setupUninstallStore(t, impl)
	leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), NewDefaultClusterOptions(), "test-context")
	require.NoError(t, err)
	require.Empty(t, leftovers)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "Secret radius-system/"+ucpAPIServerTLSSecretName+", which Deployment ucp still uses. Once nothing uses it, delete it with kubectl --context \"test-context\" -n radius-system delete secret ")
}

func Test_UninstallRadius_KeepsSecretOfForeignCertificate(t *testing.T) {
	for _, secretName := range []string{"", "other-ca"} {
		t.Run("secretName="+secretName, func(t *testing.T) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ucpAPIServerCASecretName, Namespace: RadiusSystemNamespace, UID: "uid-1",
				ResourceVersion: "1", Annotations: issuedSecretAnnotations(ucpAPIServerCASecretName)}}
			kubeClient := kubefake.NewSimpleClientset(secret)
			foreign := stagedUCPAPIServerObject("Certificate", ucpAPIServerCASecretName, "", nil)
			if secretName != "" {
				require.NoError(t, unstructured.SetNestedField(foreign.Object, secretName, "spec", "secretName"))
			}
			dynamicClient := fakeCertManagerDynamicClient(nil, foreign)
			mockHelmClient := NewMockHelmClient(gomock.NewController(t))
			options := NewDefaultClusterOptions()
			mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Radius.ReleaseName, options.Radius.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
			mockHelmClient.EXPECT().RunHelmUninstall(gomock.Any(), options.Contour.ReleaseName, options.Contour.Namespace, true).Return(&release.UninstallReleaseResponse{}, nil)
			mockHelmClient.EXPECT().RunHelmGet(gomock.Any(), certManagerReleaseName).Return(nil, driver.ErrReleaseNotFound).AnyTimes()
			impl := &Impl{
				Helm:                        mockHelmClient,
				logger:                      func(string, ...any) {},
				removeDefaultContourGateway: (&defaultContourGatewayCalls{}).remove,
				newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubeClient, nil },
				newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return dynamicClient, nil },
			}

			setupUninstallStore(t, impl)
			require.NoError(t, impl.UninstallRadius(t.Context(), options, "test-context", CertManagerRelease{}))
			_, err := kubeClient.CoreV1().Secrets(RadiusSystemNamespace).Get(t.Context(), ucpAPIServerCASecretName, metav1.GetOptions{})
			require.NoError(t, err, "uninstall must keep the Secret of a Certificate it does not own")

			leftovers, err := impl.RadiusUninstallLeftovers(t.Context(), options, "test-context")
			require.NoError(t, err)
			require.Empty(t, leftovers)
		})
	}
}

// Helm returns from the uninstall before the garbage collector removes the ReplicaSets and Pods of the Deployments it
// deleted, so a purge right after a rollout can still see a Radius Pod that mounts radius-ca. The purge waits, with a
// bound, for such a reference to go instead of failing, and still refuses a reference that remains.
func TestPurgeWaitsForReferencesToGo(t *testing.T) {
	ca := ucpAPIServerTrustSecretName
	for _, tc := range []struct {
		name      string
		listsLeft int
		wantErr   []string
	}{
		{name: "goes", listsLeft: 3},
		{name: "remains", listsLeft: -1, wantErr: []string{
			"cannot purge namespace containing referenced Secret " + ca,
			"Pod old-ucp still uses it",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ca, Namespace: RadiusSystemNamespace,
				UID: "uid", ResourceVersion: "1", Annotations: trustSecretAnnotations()},
				Data: map[string][]byte{caCertificateKey: newTestCA(t, "ucp-ca").pem}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old-ucp", Namespace: RadiusSystemNamespace},
				Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "ca",
					VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: ca}}}}}}
			kube := kubefake.NewSimpleClientset(secret, pod)
			lists := 0
			kube.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				lists++
				if tc.listsLeft >= 0 && lists > tc.listsLeft {
					return true, &corev1.PodList{}, nil
				}
				return false, nil, nil
			})
			impl := trustImpl(kube, fakeCertManagerDynamicClient(nil))
			impl.logger = func(string, ...any) {}
			impl.purgeReferenceTimeout, impl.purgeReferencePoll = 200*time.Millisecond, time.Millisecond
			setupUninstallStore(t, impl)
			store, err := impl.rotationStoreForContext("test-context", RadiusSystemNamespace)
			require.NoError(t, err)

			confirmed, err := impl.uninstallLeftovers(t.Context(), "test-context", store, true)
			if tc.wantErr == nil {
				require.NoError(t, err)
				require.Equal(t, []string{"Secret " + RadiusSystemNamespace + "/" + ca}, leftoverNames(confirmed))
				require.Greater(t, lists, tc.listsLeft, "the purge must recheck the reference until it goes")
				return
			}
			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

// The wait for references to go bounds each Kubernetes request too, so a stalled request cannot block the uninstall,
// and a request that stalls after rad found a user still reports that user.
func TestAwaitUnreferencedBoundsStalledRequests(t *testing.T) {
	ca := ucpAPIServerTrustSecretName
	pods := &corev1.PodList{TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"}, Items: []corev1.Pod{{
		ObjectMeta: metav1.ObjectMeta{Name: "old-ucp", Namespace: RadiusSystemNamespace},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "ca",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: ca}}}}}}}}
	for _, tc := range []struct {
		name      string
		answered  int
		wantUser  objectUser
		wantError string
	}{
		{name: "first lookup stalls", wantError: "did not finish within"},
		{name: "recheck stalls", answered: 1, wantUser: objectUser{kind: "Pod", name: "old-ucp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if int(requests.Add(1)) > tc.answered {
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(pods)
			}))
			t.Cleanup(server.Close)
			kube, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			require.NoError(t, err)
			impl := trustImpl(kube, nil)
			impl.logger = func(string, ...any) {}
			impl.purgeReferenceTimeout, impl.purgeReferencePoll = 200*time.Millisecond, time.Millisecond

			done := make(chan struct{})
			var user objectUser
			go func() {
				defer close(done)
				user, err = impl.awaitUnreferencedUCPObject(t.Context(), "test-context", kube, nil, RadiusSystemNamespace, "Secret", ca)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("a stalled Kubernetes request blocked the wait beyond its timeout")
			}
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantUser, user)
		})
	}
}

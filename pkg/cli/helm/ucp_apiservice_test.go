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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/radius-project/radius/pkg/authz"
)

// ucpAPIService returns the UCP APIService with caBundle and, if available is not empty, an Available condition.
func ucpAPIService(caBundle string, available string, reason string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiregistration.k8s.io/v1",
		"kind":       "APIService",
		"metadata": map[string]any{
			"name":   ucpAPIServiceName,
			"labels": map[string]any{helmManagedByLabel: helmManagedByValue},
			"annotations": map[string]any{
				helmReleaseNameAnnotation:      "radius",
				helmReleaseNamespaceAnnotation: RadiusSystemNamespace,
			},
		},
		"spec": map[string]any{
			"group":   "api.ucp.dev",
			"version": "v1alpha3",
			"service": map[string]any{"name": "ucp", "namespace": RadiusSystemNamespace},
		},
	}}
	if caBundle != "" {
		object.Object["spec"].(map[string]any)["caBundle"] = caBundle
	}
	if available != "" {
		object.Object["status"] = map[string]any{"conditions": []any{
			map[string]any{"type": "Available", "status": available, "reason": reason, "message": "test message"},
		}}
	}
	return object
}

// setAnnotation sets annotation key of object to value, keeping its other annotations.
func setAnnotation(object *unstructured.Unstructured, key, value string) {
	annotations := object.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[key] = value
	object.SetAnnotations(annotations)
}

func ucpAPIServiceDynamicClient(objects ...runtime.Object) dynamic.Interface {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		apiServicesResource: "APIServiceList",
	}, objects...)
}

// readyUCPAPIServiceClient returns a client for a cluster whose UCP APIService has a CA bundle and is Available.
func readyUCPAPIServiceClient(string) (dynamic.Interface, error) {
	return ucpAPIServiceDynamicClient(ucpAPIService(base64.StdEncoding.EncodeToString(issuedUCPAPIServerCA()), "True", "Passed")), nil
}

// withoutUCPAPIService makes impl see a cluster without the UCP APIService, so the step that removes trust left by
// authorization on, after Helm switches it off, finds nothing to do.
func withoutUCPAPIService(impl *Impl) *Impl {
	if impl.newRotationStore == nil {
		impl.newRotationStore = emptyRotationTestStore
	}
	impl.newCertManagerDynamicClient = func(string) (dynamic.Interface, error) { return ucpAPIServiceDynamicClient(), nil }
	impl.newUCPAPIServerTrustClient = func(string) (kubernetes.Interface, error) { return kubefake.NewSimpleClientset(), nil }
	return impl
}

func TestBYOFailedUpgradeRecovery(t *testing.T) {
	for _, mode := range []string{"caSecret", "issuerRef"} {
		for _, state := range []string{"unchanged", "different-bundle", "different-issuer", "different-rendered-trust", "different-leaf-issuer", "pending", "earlier-changed-attempt", "foreign-apiservice", "rerouted-apiservice", "explicit-release-namespace", "moved-leaf-namespace", "moved-trust-namespace", "foreign-trust-copy", "foreign-ucp-cert-secret"} {
			for _, action := range []string{"retry", "rollback"} {
				t.Run(mode+"/"+state+"/"+action, func(t *testing.T) {
					bundle, key, _ := testSigningCA(t, nil, nil, nil, nil)
					certificates := map[string]any{"mode": mode, "caBundle": string(bundle)}
					if mode == "caSecret" {
						certificates["caSecret"] = "operator-ca"
					} else {
						certificates["issuerRef"] = map[string]any{"name": "operator", "kind": "ClusterIssuer", "group": "cert-manager.io"}
					}
					values := map[string]any{"global": map[string]any{"rbac": map[string]any{
						"enabled": true, "mode": "enforce", "tls": map[string]any{"provider": "external"}, "certificates": certificates,
					}}}
					manifest := "apiVersion: cert-manager.io/v1\nkind: Certificate\nmetadata:\n  name: ucp-cert\nspec:\n  issuerRef:\n    name: operator\n---\n" +
						"apiVersion: v1\nkind: Secret\nmetadata:\n  name: radius-apiserver-trust\ndata:\n  ca.crt: " + base64.StdEncoding.EncodeToString(bundle) + "\n"
					deployed := &releasev1.Release{Version: 1, Config: values, Manifest: manifest,
						Chart: loadStageTestChart(t), Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}
					// The target's live render is distinguishable from its saved manifest.
					helpers := []*common.File{}
					for _, file := range deployed.Chart.Templates {
						if strings.HasSuffix(file.Name, ".tpl") {
							helpers = append(helpers, file)
						}
					}
					deployed.Chart.Templates = append(helpers, &common.File{Name: "templates/recovery.yaml", Data: []byte(`{{ fail "recovery render reached" }}`)})
					failed := &releasev1.Release{Version: 2, Config: copyValues(values), Manifest: manifest,
						Chart: deployed.Chart, Info: &releasev1.Info{Status: releasecommon.StatusFailed}}
					failedCerts := nestedValue(failed.Config, "global", "rbac", "certificates").(map[string]any)
					switch state {
					case "different-bundle":
						failedCerts["caBundle"] = "another-public-ca"
					case "different-issuer":
						if mode == "caSecret" {
							failedCerts["caSecret"] = "another-operator"
						} else {
							failedCerts["issuerRef"].(map[string]any)["name"] = "another-operator"
						}
					case "different-rendered-trust", "earlier-changed-attempt":
						failed.Manifest = strings.ReplaceAll(manifest, base64.StdEncoding.EncodeToString(bundle),
							base64.StdEncoding.EncodeToString(newTestCA(t, "changed").pem))
					case "different-leaf-issuer":
						// Values and public trust match, but the failed render moved UCP's leaf to another issuer.
						failed.Manifest = strings.Replace(manifest, "name: operator", "name: another-operator", 1)
					case "pending":
						failed.Info.Status = releasecommon.StatusPendingUpgrade
					case "explicit-release-namespace":
						// Helm applies objects without a namespace in the release namespace.
						failed.Manifest = strings.ReplaceAll(manifest, "\nspec:", "\n  namespace: "+RadiusSystemNamespace+"\nspec:")
						failed.Manifest = strings.ReplaceAll(failed.Manifest, "\ndata:", "\n  namespace: "+RadiusSystemNamespace+"\ndata:")
					case "moved-leaf-namespace":
						failed.Manifest = strings.Replace(manifest, "\nspec:", "\n  namespace: other\nspec:", 1)
					case "moved-trust-namespace":
						failed.Manifest = strings.Replace(manifest, "\ndata:", "\n  namespace: other\ndata:", 1)
					}
					if state == "foreign-trust-copy" {
						// A copy of the public trust Secret in another namespace precedes the release-namespace Secret.
						foreign := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: radius-apiserver-trust\n  namespace: other\ndata:\n  ca.crt: " +
							base64.StdEncoding.EncodeToString(newTestCA(t, "foreign").pem) + "\n---\n"
						deployed.Manifest = foreign + manifest
						failed.Manifest = foreign + manifest
					}
					if state == "foreign-ucp-cert-secret" {
						// Another namespace's legacy Secret ucp-cert precedes the release-namespace Certificate.
						foreign := "apiVersion: v1\nkind: Secret\nmetadata:\n  name: ucp-cert\n  namespace: other\ntype: kubernetes.io/tls\n---\n"
						deployed.Manifest = foreign + manifest
						failed.Manifest = foreign + manifest
					}
					history := []*releasev1.Release{failed, deployed}
					if state == "earlier-changed-attempt" {
						history = append(history, &releasev1.Release{Version: 3, Config: copyValues(values), Manifest: manifest,
							Chart: deployed.Chart, Info: &releasev1.Info{Status: releasecommon.StatusFailed}})
					}
					var apiService *unstructured.Unstructured
					switch state {
					case "foreign-apiservice":
						apiService = ucpAPIService(base64.StdEncoding.EncodeToString(bundle), "True", "Passed")
						setAnnotation(apiService, helmReleaseNamespaceAnnotation, "other")
					case "rerouted-apiservice":
						apiService = ucpAPIService(base64.StdEncoding.EncodeToString(bundle), "True", "Passed")
						require.NoError(t, unstructured.SetNestedField(apiService.Object, "other", "spec", "service", "namespace"))
					}
					client := NewMockHelmClient(gomock.NewController(t))
					cluster := newStageCluster(t, apiService, true)
					if state == "foreign-apiservice" {
						// newStageCluster marks fixture APIServices as release-owned, so reassign this one afterwards.
						object, err := cluster.dynamic.Tracker().Get(apiServicesResource, "", ucpAPIServiceName)
						require.NoError(t, err)
						setAnnotation(object.(*unstructured.Unstructured), helmReleaseNamespaceAnnotation, "other")
						require.NoError(t, cluster.dynamic.Tracker().Update(apiServicesResource, object, ""))
					}
					impl := cluster.impl(client)
					impl.newCertificateClient = func(string) (kubernetes.Interface, error) {
						return kubefake.NewClientset(caTLSSecret("operator-ca", bundle, key)), nil
					}
					var err error
					if action == "retry" {
						client.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history, nil)
						err = impl.stageInstalledUCPAPIServerCA(t.Context(), NewDefaultClusterOptions(), "test", nil,
							deployed.Chart.Values, values, nil, true, func(context.Context) (string, bool, error) {
								return "", false, errors.New("recovery render reached")
							})
					} else {
						err = impl.stageRolledBackUCPAPIServerCA(t.Context(), "test", RadiusSystemNamespace, nil, history, 1)
					}
					switch state {
					case "unchanged", "explicit-release-namespace", "foreign-trust-copy", "foreign-ucp-cert-secret":
						require.ErrorContains(t, err, "recovery render reached")
					case "foreign-apiservice", "rerouted-apiservice":
						// Helm force-applies objects already in the release, so ownership is checked before rendering.
						require.ErrorContains(t, err, "so rad will not change it")
						require.NotContains(t, err.Error(), "recovery render reached")
					default:
						require.ErrorContains(t, err, "requires the certificate lifecycle")
						require.NotContains(t, err.Error(), "recovery render reached")
					}
				})
			}
		}
	}
}

func TestBYORetainedPEMRecovery(t *testing.T) {
	for _, mode := range []string{"caSecret", "issuerRef"} {
		for _, representation := range []string{"normal", "no-final-newline", "crlf-final", "different-ca"} {
			t.Run(mode+"/"+representation, func(t *testing.T) {
				f := newCertificateChartFixture(t)
				f.upgrade = true
				f.objects = append(f.objects, installedUCPConfig())
				bundle, key, _ := testSigningCA(t, nil, nil, nil, nil)
				certificates := nestedValue(f.values, "global", "rbac", "certificates").(map[string]any)
				certificates["mode"], certificates["caBundle"] = mode, string(bundle)
				if mode == "caSecret" {
					delete(certificates, "issuerRef")
					certificates["caSecret"] = "operator-ca"
				}
				stored := bundle
				switch representation {
				case "no-final-newline":
					stored = []byte(strings.TrimRight(string(stored), "\n"))
				case "crlf-final":
					stored = []byte(strings.TrimRight(string(stored), "\n") + "\r\n")
				case "different-ca":
					stored = newTestCA(t, "different").pem
				}
				f.objects = append(f.objects, &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1", "kind": "Secret",
					"metadata": map[string]any{"name": ucpAPIServerTrustSecretName, "namespace": RadiusSystemNamespace,
						"annotations": map[string]any{"radius.io/certificate-mode": mode}},
					"data": map[string]any{caCertificateKey: base64.StdEncoding.EncodeToString(stored)},
				}})
				files, err := f.renderChart(t)
				if representation == "different-ca" {
					require.ErrorContains(t, err, "differs from the selected CA")
					return
				}
				require.NoError(t, err)
				var documents []string
				for name, content := range files {
					if strings.HasSuffix(name, ".yaml") {
						documents = append(documents, content)
					}
				}
				manifest := strings.Join(documents, "\n---\n")
				source, err := renderedSecret(manifest, ucpAPIServerTrustSecretName)
				require.NoError(t, err)
				require.NotNil(t, source)
				require.Equal(t, stored, source.Data[caCertificateKey])
				deployed := &releasev1.Release{Version: 1, Config: copyValues(f.values), Manifest: manifest,
					Chart: loadStageTestChart(t), Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}
				var helpers []*common.File
				for _, file := range deployed.Chart.Templates {
					if strings.HasSuffix(file.Name, ".tpl") {
						helpers = append(helpers, file)
					}
				}
				deployed.Chart.Templates = append(helpers, &common.File{Name: "templates/recovery.yaml", Data: []byte(`{{ fail "recovery render reached" }}`)})
				failed := &releasev1.Release{Version: 2, Config: copyValues(f.values), Manifest: manifest,
					Chart: deployed.Chart, Info: &releasev1.Info{Status: releasecommon.StatusFailed}}
				history := []*releasev1.Release{failed, deployed}
				for _, action := range []string{"upgrade", "reinstall", "rollback"} {
					t.Run(action, func(t *testing.T) {
						client := NewMockHelmClient(gomock.NewController(t))
						impl := newStageCluster(t, nil, true).impl(client)
						var err error
						if action == "rollback" {
							impl.newCertificateClient = func(string) (kubernetes.Interface, error) {
								return kubefake.NewClientset(caTLSSecret("operator-ca", bundle, key)), nil
							}
							err = impl.stageRolledBackUCPAPIServerCA(t.Context(), "test", RadiusSystemNamespace, nil, history, 1)
						} else {
							client.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history, nil)
							err = impl.stageInstalledUCPAPIServerCA(t.Context(), NewDefaultClusterOptions(), "test", nil,
								deployed.Chart.Values, f.values, nil, true, func(context.Context) (string, bool, error) {
									return "", false, errors.New("recovery render reached")
								})
						}
						require.ErrorContains(t, err, "recovery render reached")
					})
				}
				target := resolveEffectiveChartValues(deployed.Chart.Values, nil, f.values)
				steady, err := checkSteadyBYOCertificates([]*releasev1.Release{deployed}, target, RadiusSystemNamespace)
				require.NoError(t, err)
				require.Same(t, deployed, steady)
				changed := *deployed
				changed.Manifest = strings.ReplaceAll(manifest, base64.StdEncoding.EncodeToString(stored),
					base64.StdEncoding.EncodeToString(newTestCA(t, "different").pem))
				_, err = checkSteadyBYOCertificates([]*releasev1.Release{&changed}, target, RadiusSystemNamespace)
				require.ErrorContains(t, err, "requires the certificate lifecycle")
			})
		}
	}
}

// A steady BYO retry must apply the public trust and issuer that the history check validated, whatever chart renders it.
func TestBYOTargetRenderMatchesDeployedTrust(t *testing.T) {
	for _, mode := range []string{"caSecret", "issuerRef"} {
		for _, variant := range []string{"same", "equivalent-pem", "different-ca", "different-apiservice-ca", "different-issuer", "different-issuer-spec", "new-certificate", "engine-enabled", "engine-enabled-different-issuer", "apiservice-port-443", "apiservice-port-6443", "omitted-leaf-namespace", "changed-leaf-namespace", "changed-trust-namespace", "omitted-component-ca", "changed-component-ca-namespace", "external-provider", "foreign-ucp-cert-secret", "foreign-signer-certificate", "omitted-receiver-certificate", "external-provider-omitted-receiver-certificate", "engine-disabled", "engine-enabled-omitted-certificate", "omitted-managed-issuer"} {
			t.Run(mode+"/"+variant, func(t *testing.T) {
				t.Parallel()
				f := newCertificateChartFixture(t)
				f.upgrade = true
				f.objects = append(f.objects, installedUCPConfig())
				ca := newTestCA(t, "operator")
				certificates := nestedValue(f.values, "global", "rbac", "certificates").(map[string]any)
				certificates["mode"], certificates["caBundle"] = mode, string(ca.pem)
				if mode == "caSecret" {
					delete(certificates, "issuerRef")
					certificates["caSecret"] = "operator-ca"
				}
				if strings.HasPrefix(variant, "external-provider") {
					nestedValue(f.values, "global", "rbac").(map[string]any)["tls"] = map[string]any{"provider": "external"}
					// The deployed release selected external TLS, so its ucp-config records that provider; the chart
					// refuses a provider transition.
					config := f.objects[len(f.objects)-1]
					annotations := config.GetAnnotations()
					annotations["radius.io/tls-provider"] = "external"
					config.SetAnnotations(annotations)
				}
				if variant == "engine-disabled" {
					f.values["de"] = map[string]any{"tag": "test-compatible", "internalAuth": map[string]any{"enabled": true}}
				}
				files, err := f.renderChart(t)
				require.NoError(t, err)
				var documents []string
				for name, content := range files {
					if strings.HasSuffix(name, ".yaml") {
						documents = append(documents, content)
					}
				}
				manifest := strings.Join(documents, "\n---\n")
				switch variant {
				case "foreign-ucp-cert-secret":
					// Another namespace's legacy Secret ucp-cert precedes the local Certificate in both revisions.
					manifest = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: ucp-cert\n  namespace: other\ntype: kubernetes.io/tls\n---\n" + manifest
				case "foreign-signer-certificate":
					manifest = "apiVersion: cert-manager.io/v1\nkind: Certificate\nmetadata:\n  name: " + ucpAPIServerCASecretName + "\n  namespace: other\n" +
						"spec:\n  secretName: " + ucpAPIServerCASecretName + "\n  issuerRef:\n    name: other-issuer\n    kind: Issuer\n---\n" + manifest
				}
				deployed := &releasev1.Release{Version: 1, Config: copyValues(f.values), Manifest: manifest,
					Chart: loadStageTestChart(t), Info: &releasev1.Info{Status: releasecommon.StatusDeployed}}
				encoded := base64.StdEncoding.EncodeToString(ca.pem)
				target := manifest
				switch variant {
				case "equivalent-pem":
					target = strings.ReplaceAll(manifest, encoded,
						base64.StdEncoding.EncodeToString([]byte(strings.TrimRight(string(ca.pem), "\n")+"\r\n")))
				case "different-ca":
					target = strings.ReplaceAll(manifest, encoded, base64.StdEncoding.EncodeToString(newTestCA(t, "other").pem))
				case "different-apiservice-ca":
					target = mutateRenderedObject(t, manifest, "APIService", ucpAPIServiceName, func(object map[string]any) {
						object["spec"].(map[string]any)["caBundle"] = base64.StdEncoding.EncodeToString(newTestCA(t, "other").pem)
					})
				case "different-issuer":
					target = mutateRenderedObject(t, manifest, "Certificate", ucpAPIServerCertificateName, func(object map[string]any) {
						object["spec"].(map[string]any)["issuerRef"].(map[string]any)["name"] = "another-issuer"
					})
				case "different-issuer-spec":
					if mode == "issuerRef" {
						target = mutateRenderedObject(t, manifest, "Certificate", ucpAPIServerCertificateName, func(object map[string]any) {
							object["spec"].(map[string]any)["issuerRef"].(map[string]any)["kind"] = "ClusterIssuer"
						})
					} else {
						target = mutateRenderedObject(t, manifest, "Issuer", "radius-apiserver-issuer", func(object map[string]any) {
							object["spec"] = map[string]any{"ca": map[string]any{"secretName": "another-ca"}}
						})
					}
				case "engine-enabled", "engine-enabled-different-issuer", "engine-enabled-omitted-certificate":
					// The stock chart adds the bicep-de receiver leaf when the engine gate is turned on.
					f.values["de"] = map[string]any{"tag": "test-compatible", "internalAuth": map[string]any{"enabled": true}}
					files, err := f.renderChart(t)
					require.NoError(t, err)
					documents = nil
					for name, content := range files {
						if strings.HasSuffix(name, ".yaml") {
							documents = append(documents, content)
						}
					}
					target = strings.Join(documents, "\n---\n")
					require.NotContains(t, manifest, "bicep-de-spiffe")
					if variant == "engine-enabled-omitted-certificate" {
						// The target mounts Secret bicep-de-spiffe in the new engine Deployment but never declares its Certificate.
						enabled := target
						target = removeRenderedObject(target, "Certificate", "bicep-de-spiffe")
						require.NotEqual(t, enabled, target)
						require.Contains(t, target, "secretName: bicep-de-spiffe")
					}
					if variant == "engine-enabled-different-issuer" {
						target = mutateRenderedObject(t, target, "Certificate", "bicep-de-spiffe", func(object map[string]any) {
							object["spec"].(map[string]any)["issuerRef"].(map[string]any)["name"] = "another-issuer"
						})
					}
				case "apiservice-port-443", "apiservice-port-6443":
					port := 443
					if variant == "apiservice-port-6443" {
						port = 6443
					}
					target = mutateRenderedObject(t, manifest, "APIService", ucpAPIServiceName, func(object map[string]any) {
						object["spec"].(map[string]any)["service"].(map[string]any)["port"] = port
					})
				case "omitted-leaf-namespace", "changed-leaf-namespace":
					target = mutateRenderedObject(t, manifest, "Certificate", ucpAPIServerCertificateName, func(object map[string]any) {
						metadata := object["metadata"].(map[string]any)
						require.Equal(t, RadiusSystemNamespace, metadata["namespace"])
						if variant == "omitted-leaf-namespace" {
							delete(metadata, "namespace")
						} else {
							metadata["namespace"] = "other"
						}
					})
				case "changed-trust-namespace":
					target = mutateRenderedObject(t, manifest, "Secret", ucpAPIServerTrustSecretName, func(object map[string]any) {
						object["metadata"].(map[string]any)["namespace"] = "other"
					})
				case "omitted-component-ca":
					// Renaming the ConfigMap leaves the target without the component CA source the workloads mount.
					target = mutateRenderedObject(t, manifest, "ConfigMap", "radius-mtls-ca", func(object map[string]any) {
						object["metadata"].(map[string]any)["name"] = "radius-mtls-ca-unused"
					})
				case "changed-component-ca-namespace":
					target = mutateRenderedObject(t, manifest, "ConfigMap", "radius-mtls-ca", func(object map[string]any) {
						object["metadata"].(map[string]any)["namespace"] = "other"
					})
				case "external-provider":
					require.NotContains(t, manifest, "name: radius-mtls-ca")
				case "omitted-receiver-certificate", "external-provider-omitted-receiver-certificate":
					// The target still mounts Secret applications-rp-spiffe, if the provider is radius, but drops the
					// Certificate that renews it.
					target = removeRenderedObject(manifest, "Certificate", "applications-rp-spiffe")
					require.Equal(t, variant == "omitted-receiver-certificate", target != manifest)
				case "engine-disabled":
					// Turning the engine off removes both the bicep-de leaf and the workload that mounts it.
					delete(f.values, "de")
					files, err := f.renderChart(t)
					require.NoError(t, err)
					documents = nil
					for name, content := range files {
						if strings.HasSuffix(name, ".yaml") {
							documents = append(documents, content)
						}
					}
					target = strings.Join(documents, "\n---\n")
					require.Contains(t, manifest, "bicep-de-spiffe")
					require.NotContains(t, target, "bicep-de-spiffe")
				case "omitted-managed-issuer":
					// The target keeps UCP's Certificate and its reference to the chart's aggregation Issuer, which
					// Helm would delete. issuerRef renders no managed Issuer, so its target is unchanged.
					target = removeRenderedObject(manifest, "Issuer", "radius-apiserver-issuer")
					require.Equal(t, mode == "caSecret", target != manifest)
				case "new-certificate":
					// A cert-manager object new in the target has no deployed issuer to compare against.
					target = manifest + "\n---\napiVersion: cert-manager.io/v1\nkind: Certificate\nmetadata:\n  name: radius-new\n  namespace: radius-system\n" +
						"spec:\n  secretName: radius-new\n  issuerRef:\n    name: another-issuer\n    kind: ClusterIssuer\n"
				}
				client := NewMockHelmClient(gomock.NewController(t))
				client.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return([]*releasev1.Release{deployed}, nil)
				impl := newStageCluster(t, nil, true).impl(client)
				err = impl.stageInstalledUCPAPIServerCA(t.Context(), NewDefaultClusterOptions(), "test", nil,
					deployed.Chart.Values, f.values, nil, true, func(context.Context) (string, bool, error) {
						return target, true, nil
					})
				if variant == "same" || variant == "equivalent-pem" || variant == "engine-enabled" || variant == "apiservice-port-443" || variant == "omitted-leaf-namespace" || variant == "external-provider" ||
					variant == "foreign-ucp-cert-secret" || variant == "foreign-signer-certificate" || variant == "external-provider-omitted-receiver-certificate" || variant == "engine-disabled" ||
					(variant == "omitted-managed-issuer" && mode == "issuerRef") {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, "use the certificate lifecycle")
			})
		}
	}
}

// removeRenderedObject returns manifest without the documents of kind and name.
func removeRenderedObject(manifest, kind, name string) string {
	var documents []string
	for _, document := range strings.Split(manifest, "\n---\n") {
		if strings.Contains(document, "kind: "+kind+"\n") && strings.Contains(document, "name: "+name+"\n") {
			continue
		}
		documents = append(documents, document)
	}
	return strings.Join(documents, "\n---\n")
}

// mutateRenderedObject returns manifest with change applied to the object of kind and name.
func mutateRenderedObject(t *testing.T, manifest, kind, name string, change func(map[string]any)) string {
	t.Helper()
	var documents []string
	found := false
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var object map[string]any
		err := decoder.Decode(&object)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if object == nil {
			continue
		}
		if object["kind"] == kind && nestedValue(object, "metadata", "name") == name {
			change(object)
			found = true
		}
		data, err := sigsyaml.Marshal(object)
		require.NoError(t, err)
		documents = append(documents, string(data))
	}
	require.True(t, found, "%s %s is not rendered", kind, name)
	return strings.Join(documents, "\n---\n")
}

func Test_waitForUCPAPIService(t *testing.T) {
	timeout, interval := ucpAPIServiceTimeout, ucpAPIServicePollInterval
	ucpAPIServiceTimeout, ucpAPIServicePollInterval = 50*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { ucpAPIServiceTimeout, ucpAPIServicePollInterval = timeout, interval })

	// With authorization off the chart sets the CA bundle; rad only removes trust that authorization on left, which
	// Test_ReconcileUCPOffAPIServerTrust covers, and fails if it cannot read the cluster.
	off := &Impl{
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return ucpAPIServiceDynamicClient(), nil },
		newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubefake.NewSimpleClientset(), nil },
	}
	require.NoError(t, off.waitForUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, authz.ModeOff, nil, false))
	unreachable := &Impl{
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) { return nil, errors.New("no cluster") },
		newUCPAPIServerTrustClient:  func(string) (kubernetes.Interface, error) { return kubefake.NewSimpleClientset(), nil },
	}
	require.ErrorContains(t, unreachable.waitForUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, authz.ModeOff, nil, false), "no cluster")

	tests := []struct {
		name    string
		objects []runtime.Object
		wantErr []string
	}{
		{name: "ready", objects: []runtime.Object{ucpAPIService("Y2E=", "True", "Passed")}},
		{
			name:    "missing",
			wantErr: []string{"it does not exist", "kubectl --context \"test-context\" get apiservice v1alpha3.api.ucp.dev -o yaml"},
		},
		{
			// The controller and webhook are healthy, but nothing injects the CA, for example because the cainjector
			// is down.
			name:    "no CA injected",
			objects: []runtime.Object{ucpAPIService("", "False", "FailedDiscoveryCheck")},
			wantErr: []string{
				"it has no CA bundle",
				"ca.crt of Secret radius-system/radius-apiserver-ca",
				"kubectl --context \"test-context\" -n radius-system get secret radius-apiserver-ca -o jsonpath='{.data.ca\\.crt}'",
				"kubectl --context \"test-context\" get pods -A -l app.kubernetes.io/component=cainjector",
			},
		},
		{
			name:    "not available",
			objects: []runtime.Object{ucpAPIService("Y2E=", "False", "FailedDiscoveryCheck")},
			wantErr: []string{"it is not Available (FailedDiscoveryCheck: test message)", "ucp pods are ready"},
		},
		{
			name:    "no conditions",
			objects: []runtime.Object{ucpAPIService("Y2E=", "", "")},
			wantErr: []string{"has not reported whether it is Available"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			impl := &Impl{newCertManagerDynamicClient: func(string) (dynamic.Interface, error) {
				return ucpAPIServiceDynamicClient(tt.objects...), nil
			}}

			err := impl.waitForAvailableUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, nil)
			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			// The Secret holds the CA's private key; diagnostics must never print the whole Secret.
			require.NotContains(t, err.Error(), "-o yaml\n")
			require.NotContains(t, err.Error(), "get secret "+ucpAPIServerCASecretName+" -o yaml")
			for _, want := range tt.wantErr {
				require.Contains(t, err.Error(), want)
			}
		})
	}
}

func Test_waitForRolledBackUCPAPIService(t *testing.T) {
	timeout, interval := ucpAPIServiceTimeout, ucpAPIServicePollInterval
	ucpAPIServiceTimeout, ucpAPIServicePollInterval = 50*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { ucpAPIServiceTimeout, ucpAPIServicePollInterval = timeout, interval })

	history := []*releasev1.Release{
		{Version: 1, Chart: certificateTestChart(t), Manifest: "apiVersion: v1\nkind: Secret\nmetadata: {name: ucp-cert}\n"},
		{Version: 2, Chart: certificateTestChart(t)},
	}
	setValue(history[1].Chart.Values, true, "global", "rbac", "enabled")
	cluster := newStageCluster(t, nil, false)
	require.NoError(t, cluster.dynamic.Tracker().Add(ucpAPIService("", "", "")))
	impl := cluster.impl(nil)

	// A rollback that applied no release does not wait.
	require.NoError(t, impl.waitForRolledBackUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, nil))
	// With no Off serving Secret there is no leftover trust to reconcile.
	require.NoError(t, impl.waitForRolledBackUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, history[0]))
	// Authorization-on rollback still requires its selected signer source.
	err := impl.waitForRolledBackUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, history[1])
	require.ErrorContains(t, err, `secrets "radius-apiserver-ca" not found`)
}

// A chart before radius-apiserver-ca accepts the values of authorization on but serves UCP from the Secret ucp-cert of
// authorization off, so rad waits as for authorization off rather than for radius-apiserver-ca.
func Test_waitForInstalledUCPAPIService_ChartWithoutAPIServerCA(t *testing.T) {
	timeout, interval := ucpAPIServiceTimeout, ucpAPIServicePollInterval
	ucpAPIServiceTimeout, ucpAPIServicePollInterval = 50*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { ucpAPIServiceTimeout, ucpAPIServicePollInterval = timeout, interval })
	impl := &Impl{
		newUCPAPIServerTrustClient: uninstallTrustClient,
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) {
			return ucpAPIServiceDynamicClient(ucpAPIService("", "", "")), nil
		},
	}
	enabled := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true}}}
	served := func(kind string) *releasev1.Release {
		apiVersion := "v1"
		if kind == "Certificate" {
			apiVersion = "cert-manager.io/v1"
		}
		return &releasev1.Release{Version: 1, Manifest: "apiVersion: " + apiVersion + "\nkind: " + kind + "\nmetadata:\n  name: ucp-cert\n"}
	}

	setupUninstallStore(t, impl)
	require.NoError(t, impl.waitForInstalledUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, served("Secret"), nil, nil, enabled))
	require.ErrorContains(t, impl.waitForInstalledUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, served("Certificate"), nil, nil, enabled), `secrets "radius-apiserver-ca" not found`)

	// A chart that enables authorization by default serves UCP from the Certificate ucp-cert while the user values say
	// nothing, so rad waits for radius-apiserver-ca rather than reporting success without it.

	defaults := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true}}}
	require.ErrorContains(t, impl.waitForInstalledUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, served("Certificate"), defaults, nil, nil), `secrets "radius-apiserver-ca" not found`)
	require.ErrorContains(t, impl.waitForInstalledUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, served("Certificate"), nil, nil, nil), `secrets "radius-apiserver-ca" not found`)
}

// A fresh install with authorization off has no staged radius-apiserver-ca chain to remove, so a user who cannot read
// cert-manager Issuers and Certificates can install it. After an upgrade, rad still looks for them and warns.
func Test_waitForInstalledUCPAPIService_FreshOffSkipsStageCleanup(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("revision=%d", version), func(t *testing.T) {
			cluster := newStageCluster(t, nil, false)
			_, err := cluster.kube.CoreV1().Secrets(RadiusSystemNamespace).Create(t.Context(),
				helmUCPOffCertificateSecret(issueUCPCertificate(t, cluster.ucpCA), cluster.ucpCA.pem), metav1.CreateOptions{})
			require.NoError(t, err)
			client := cluster.dynamic
			for _, resource := range []string{"issuers", "certificates"} {
				client.PrependReactor("*", resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "", errors.New("not allowed"))
				})
			}
			impl := cluster.impl(nil)
			var logs []string
			impl.logger = func(format string, v ...any) { logs = append(logs, fmt.Sprintf(format, v...)) }
			applied := &releasev1.Release{Version: version, Manifest: "apiVersion: v1\nkind: Secret\nmetadata:\n  name: ucp-cert\n"}

			legacyValues := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true, "dryRun": true}}}
			err = impl.waitForInstalledUCPAPIService(t.Context(), "test-context", RadiusSystemNamespace, applied, nil, legacyValues, nil)
			require.NoError(t, err)
			if version == 1 {
				require.Empty(t, logs, "a fresh install must not look for staged objects")
			} else {
				// An upgrade looks for them, and warns about each it may not read rather than failing.
				require.Len(t, logs, len(ucpAPIServerCAStageObjects))
				require.Contains(t, logs[0], "Warning: rad could not check for")
			}
		})
	}
}

// With a chart that enables authorization by default, rad stages radius-apiserver-ca from the rendered chart before
// Helm, although the user values say nothing about authorization.
func Test_stageInstalledUCPAPIServerCA_ChartDefaults(t *testing.T) {
	impl := &Impl{
		newUCPAPIServerTrustClient: uninstallTrustClient,
		newCertManagerDynamicClient: func(string) (dynamic.Interface, error) {
			return ucpAPIServiceDynamicClient(ucpAPIService("", "", "")), nil
		},
	}
	errRendered := errors.New("rendered")
	render := func(context.Context) (string, bool, error) { return "", false, errRendered }
	options := NewDefaultClusterOptions()

	require.NoError(t, impl.stageInstalledUCPAPIServerCA(t.Context(), options, "test-context", nil, nil, nil, nil, false, render))
	defaults := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true}}}
	require.ErrorIs(t, impl.stageInstalledUCPAPIServerCA(t.Context(), options, "test-context", nil, defaults, nil, nil, false, render), errCertificateObserverUnavailable)
}

func Test_deployedAuthzMode(t *testing.T) {
	const certificate = "apiVersion: cert-manager.io/v1\nkind: Certificate\nmetadata:\n  name: ucp-cert\n"
	const secret = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: ucp-cert\n"
	enforce := map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true, "mode": "enforce"}}}
	revision := func(version int, status releasecommon.Status, config map[string]any, manifest string) *releasev1.Release {
		return &releasev1.Release{Version: version, Config: config, Manifest: manifest, Info: &releasev1.Info{Status: status}}
	}

	tests := []struct {
		name    string
		history []*releasev1.Release
		want    authz.Mode
		wantErr string
	}{
		{name: "no history", want: authz.ModeOff},
		{name: "deployed on", history: []*releasev1.Release{revision(1, releasecommon.StatusDeployed, enforce, certificate)}, want: authz.ModeEnforce},
		{name: "deployed off", history: []*releasev1.Release{revision(1, releasecommon.StatusDeployed, map[string]any{}, secret)}, want: authz.ModeOff},
		{
			name:    "failed revision above a deployed one is unknown",
			history: []*releasev1.Release{revision(2, releasecommon.StatusFailed, map[string]any{}, secret), revision(1, releasecommon.StatusDeployed, enforce, certificate)},
			want:    "",
		},
		{name: "chart that ignores its authorization values", history: []*releasev1.Release{revision(1, releasecommon.StatusDeployed, enforce, secret)}, want: authz.ModeOff},
		{
			name:    "chart that ignores conflicting authorization values",
			history: []*releasev1.Release{revision(1, releasecommon.StatusDeployed, map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true, "dryRun": true}}}, secret)},
			want:    authz.ModeOff,
		},
		// The manifest decides between on and off; a chart that renders the Certificate serves authorization on.
		{name: "Certificate with authorization off in values", history: []*releasev1.Release{revision(1, releasecommon.StatusDeployed, map[string]any{}, certificate)}, want: authz.ModeEnforce},
		{
			name: "chart that enables authorization by default",
			history: []*releasev1.Release{{
				Version: 1, Config: map[string]any{}, Manifest: certificate, Info: &releasev1.Info{Status: releasecommon.StatusDeployed},
				Chart: &chart.Chart{Values: map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": false, "dryRun": true}}}},
			}},
			want: authz.ModeDryRun,
		},
		{
			name: "invalid values",
			history: []*releasev1.Release{{
				Version: 1, Config: map[string]any{"global": map[string]any{"rbac": map[string]any{"dryRun": true}}}, Manifest: certificate, Info: &releasev1.Info{Status: releasecommon.StatusDeployed},
				Chart: &chart.Chart{Values: map[string]any{"global": map[string]any{"rbac": map[string]any{"enabled": true}}}},
			}},
			wantErr: "cannot be combined",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := deployedAuthzMode(tt.history)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func Test_pollUCPAPIServer_KeepsTheLastProblem(t *testing.T) {
	t.Run("a check cut short by the deadline", func(t *testing.T) {
		expireUCPAPIServiceWait(t)
		checks := 0
		problem, err := pollUCPAPIServer(t.Context(), func(ctx context.Context) (string, error) {
			if checks++; checks == 1 {
				return "its CA is expired", nil
			}
			<-ctx.Done()
			return "", fmt.Errorf("failed to read Secret: %w", ctx.Err())
		})
		require.True(t, wait.Interrupted(err), err)
		require.Equal(t, "its CA is expired", problem)
	})
	t.Run("no check finishes", func(t *testing.T) {
		expireUCPAPIServiceWait(t)
		problem, err := pollUCPAPIServer(t.Context(), func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", fmt.Errorf("failed to read Secret: %w", ctx.Err())
		})
		require.True(t, wait.Interrupted(err), err)
		require.Equal(t, ucpAPIServerUnchecked, problem)
	})
	t.Run("another error", func(t *testing.T) {
		shortenUCPAPIServiceWait(t)
		_, err := pollUCPAPIServer(t.Context(), func(context.Context) (string, error) { return "", errors.New("forbidden") })
		require.EqualError(t, err, "forbidden")
	})
}

func Test_UCPAPIServerWaits_ReportCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	impl := &Impl{newCertManagerDynamicClient: func(string) (dynamic.Interface, error) {
		return ucpAPIServiceDynamicClient(), nil
	}}
	err := impl.waitForAvailableUCPAPIService(ctx, "test-context", RadiusSystemNamespace, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "is not usable after")

	err = trustImpl(kubefake.NewSimpleClientset(), ucpAPIServiceDynamicClient()).reconcileUCPAPIServerTrust(ctx, "test-context", RadiusSystemNamespace)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "is not usable after")
}

func TestAppliedBYOTrust(t *testing.T) {
	expireUCPAPIServiceWait(t)
	ca := newTestCA(t, "selected")
	encoded := base64.StdEncoding.EncodeToString(ca.pem)
	rel := &releasev1.Release{Version: 2, Chart: &chart.Chart{}, Manifest: `
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: ucp-cert
---
apiVersion: v1
kind: Secret
metadata:
  name: radius-apiserver-trust
  namespace: radius-system
data:
  ca.crt: ` + encoded}
	for _, tt := range []struct {
		name   string
		change func(*unstructured.Unstructured)
		want   string
	}{
		{"selected", nil, ""},
		{"extra", func(api *unstructured.Unstructured) {
			api.Object["spec"].(map[string]any)["caBundle"] = base64.StdEncoding.EncodeToString(append(newTestCA(t, "other").pem, ca.pem...))
		}, "selected CA"},
		{"malformed suffix", func(api *unstructured.Unstructured) {
			api.Object["spec"].(map[string]any)["caBundle"] = base64.StdEncoding.EncodeToString([]byte(string(ca.pem) + "invalid"))
		}, "selected CA"},
		{"source", func(api *unstructured.Unstructured) { setAnnotation(api, injectCAFromSecretAnnotation, "elsewhere") }, "injection source"},
		{"route", func(api *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(api.Object, "other", "spec", "service", "name"))
		}, "Service"},
		{"ownership", func(api *unstructured.Unstructured) { api.SetLabels(nil) }, "Helm release"},
		{"other port", func(api *unstructured.Unstructured) {
			require.NoError(t, unstructured.SetNestedField(api.Object, int64(9444), "spec", "service", "port"))
		}, "Service"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := ucpAPIService(encoded, "True", "Passed")
			setAnnotation(api, injectCAFromSecretAnnotation, ucpAPIServerTrustSource(RadiusSystemNamespace))
			if tt.change != nil {
				tt.change(api)
			}
			client := ucpAPIServiceDynamicClient(api).(*dynamicfake.FakeDynamicClient)
			impl := trustImpl(kubefake.NewSimpleClientset(), client)
			err := impl.waitForAppliedBYOTrust(t.Context(), "test", RadiusSystemNamespace, rel)
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
			for _, a := range client.Actions() {
				require.Equal(t, "get", a.GetVerb())
			}
		})
	}
	foreign := "\n---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: radius-apiserver-trust\n  namespace: other\ndata:\n  ca.crt: " +
		base64.StdEncoding.EncodeToString(newTestCA(t, "foreign").pem) + "\n---\n"
	for _, tt := range []struct {
		name, manifest, want string
	}{
		{"foreign copy first", foreign + rel.Manifest, ""},
		{"foreign copy last", rel.Manifest + foreign, ""},
		{"foreign only", strings.Replace(rel.Manifest, "namespace: radius-system", "namespace: other", 1), "missing applied BYO trust source"},
		// A signer Certificate of another namespace does not make the applied chart self-signed.
		{"foreign signer", "apiVersion: cert-manager.io/v1\nkind: Certificate\nmetadata:\n  name: " + ucpAPIServerCASecretName + "\n  namespace: other\n---\n" + rel.Manifest, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := ucpAPIService(encoded, "True", "Passed")
			setAnnotation(api, injectCAFromSecretAnnotation, ucpAPIServerTrustSource(RadiusSystemNamespace))
			impl := trustImpl(kubefake.NewSimpleClientset(), ucpAPIServiceDynamicClient(api))
			applied := *rel
			applied.Manifest = tt.manifest
			err := impl.waitForAppliedBYOTrust(t.Context(), "test", RadiusSystemNamespace, &applied)
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
		})
	}
}

// Preflight and the action run the same read-only APIService ownership and rendered-trust checks before the action
// changes cert-manager, Contour or the controller, so --preflight-only refuses whatever the action would refuse.
func TestBYOLiveChecksPrecedeDependencies(t *testing.T) {
	ca, key, _ := testSigningCA(t, nil, nil, nil, nil)
	other, _, _ := testSigningCA(t, nil, nil, nil, nil)
	for _, state := range []string{"foreign-apiservice", "rerouted-apiservice", "different-rendered-trust"} {
		for _, action := range []string{"preflight", "upgrade", "reinstall"} {
			t.Run(state+"/"+action, func(t *testing.T) {
				values := issuerReleaseValues(ca)
				history := byoHistory(t, values)
				c := history[0].Chart
				want := "so rad will not change it"
				apiService := ucpAPIService(base64.StdEncoding.EncodeToString(ca), "True", "Passed")
				switch state {
				case "foreign-apiservice":
					setAnnotation(apiService, helmReleaseNamespaceAnnotation, "other")
				case "rerouted-apiservice":
					require.NoError(t, unstructured.SetNestedField(apiService.Object, "other", "spec", "service", "namespace"))
				case "different-rendered-trust":
					template := c.Templates[len(c.Templates)-1]
					from := `ca.crt: "` + base64.StdEncoding.EncodeToString(ca)
					to := `ca.crt: "` + base64.StdEncoding.EncodeToString(other)
					require.Contains(t, string(template.Data), from)
					template.Data = []byte(strings.Replace(string(template.Data), from, `{{ if .Release.IsUpgrade }}`+to+`{{ else }}`+from+`{{ end }}`, 1))
					want = "trust"
				}
				// No MigrateControllerStrategy, RunHelmUpgrade or dependency write is expected.
				client := NewMockHelmClient(gomock.NewController(t))
				client.EXPECT().RunHelmHistory(gomock.Any(), radiusReleaseName).Return(history, nil).MinTimes(1)
				client.EXPECT().LoadChart("chart").Return(c, nil)
				cluster := newStageCluster(t, apiService, false)
				impl := cluster.impl(client)
				impl.newCertificateClient = func(string) (kubernetes.Interface, error) {
					return kubefake.NewClientset(caTLSSecret("operator-ca", ca, key)), nil
				}
				opts := NewDefaultClusterOptions()
				opts.Radius.ChartPath, opts.RadiusReleaseValues, opts.Contour.Disabled, opts.RadiusInstalled = "chart", values, true, true
				run := impl.CheckRadiusCertificates
				switch action {
				case "upgrade":
					run = impl.UpgradeRadius
				case "reinstall":
					opts.Radius.Reinstall = true
					client.EXPECT().RunHelmGet(gomock.Any(), radiusReleaseName).Return(history[1], nil).AnyTimes()
					run = impl.InstallRadius
				}
				err := run(t.Context(), opts, "selected")
				require.ErrorContains(t, err, want)
				if state != "different-rendered-trust" {
					// The message must not imply that nothing changed when a late recheck follows dependency changes.
					require.ErrorContains(t, err, "will not change it or apply the Radius Helm release")
					require.NotContains(t, err.Error(), "Helm has not changed Radius")
				}
				require.Empty(t, cluster.clusterWrites())
			})
		}
	}
}

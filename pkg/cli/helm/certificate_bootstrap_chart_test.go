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
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	valuesutil "helm.sh/helm/v4/pkg/chart/common/util"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
)

func TestPublishedIssuerJournalConnectedRender(t *testing.T) {
	checkPublishedIssuerJournalConnectedRender(t, "external", "", false)
}

func TestFailedOffRetryWithoutConfigConnectedRender(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		revision   int
	}{
		{name: "first retry", revision: 2},
		{name: "repeated retry", revision: 3},
		{name: "deployed", revision: 2, want: "ucp-config is missing"},
		{name: "superseded", revision: 3, want: "ucp-config is missing"},
		{name: "pruned", revision: 3, want: "ucp-config is missing"},
		{name: "foreign name", revision: 2, want: "ucp-config is missing"},
		{name: "foreign owner", revision: 2, want: "ucp-config is missing"},
		{name: "wrong type", revision: 2, want: "ucp-config is missing"},
		{name: "terminating record", revision: 2, want: "ucp-config is missing"},
		{name: "configmap driver", revision: 2, want: "ucp-config is missing"},
		{name: "no history", revision: 1, want: "ucp-config is missing"},
		{name: "no revision", want: "ucp-config is missing"},
		{name: "enforce", revision: 2, want: "ucp-config is missing"},
		{name: "dryRun", revision: 2, want: "ucp-config is missing"},
		{name: "intent", revision: 2, want: "bootstrap intent without its journal"},
		{name: "journal", revision: 2, want: "journal has invalid ownership"},
		{name: "provider journal", revision: 2, want: "Provider transition finalization is unavailable"},
		{name: "foreign config", revision: 2, want: "foreign ownership"},
		{name: "provider change", revision: 2, want: "TLS provider transition blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCertificateChartFixture(t)
			f.upgrade, f.revision = true, tc.revision
			f.values = map[string]any{}
			for version := 1; version < tc.revision; version++ {
				record := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1", "kind": "Secret", "type": "helm.sh/release.v1",
					"metadata": map[string]any{"name": fmt.Sprintf("sh.helm.release.v1.radius.v%d", version),
						"namespace": RadiusSystemNamespace, "uid": fmt.Sprintf("record-%d", version), "resourceVersion": "1",
						"labels": map[string]any{"owner": "helm", "name": radiusReleaseName, "status": "failed"}},
				}}
				if version == 1 {
					labels := record.GetLabels()
					switch tc.name {
					case "deployed", "superseded":
						labels["status"] = tc.name
					case "foreign name":
						labels["name"] = "another"
					case "foreign owner":
						labels["owner"] = "another"
					case "wrong type":
						record.Object["type"] = "Opaque"
					case "terminating record":
						require.NoError(t, unstructured.SetNestedField(record.Object, "2026-11-30T00:00:00Z", "metadata", "deletionTimestamp"))
					case "configmap driver":
						record.SetKind("ConfigMap")
						delete(record.Object, "type")
					case "pruned":
						continue
					}
					record.SetLabels(labels)
				}
				f.objects = append(f.objects, record)
			}
			switch tc.name {
			case "enforce":
				setValue(f.values, true, "global", "rbac", "enabled")
			case "dryRun":
				setValue(f.values, true, "global", "rbac", "dryRun")
			case "intent":
				f.objects[0].SetAnnotations(map[string]string{initialCertificateIntent: ""})
			case "journal", "provider journal", "foreign config", "provider change":
				name := "radius-certificate-bootstrap"
				if tc.name == "provider journal" {
					name = "radius-provider-transition"
				} else if tc.name == "foreign config" || tc.name == "provider change" {
					name = "ucp-config"
				}
				obj := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1", "kind": "ConfigMap",
					"metadata": map[string]any{"name": name, "namespace": RadiusSystemNamespace},
					"data":     map[string]any{"state.json": `{"version":2}`},
				}}
				if tc.name == "provider change" {
					obj.SetUID("config")
					obj.SetResourceVersion("1")
					obj.SetLabels(map[string]string{helmManagedByLabel: helmManagedByValue})
					obj.SetAnnotations(map[string]string{helmReleaseNameAnnotation: radiusReleaseName,
						helmReleaseNamespaceAnnotation: RadiusSystemNamespace, "radius.io/tls-provider": "external"})
				}
				f.objects = append(f.objects, obj)
			}
			rendered, err := f.renderChart(t)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.Empty(t, rendered)
			} else {
				require.NoError(t, err)
				require.Contains(t, rendered["radius/templates/ucp/configmaps.yaml"], "radius.io/tls-provider")
			}
		})
	}
}

func TestPublishedBootstrapRetryConnectedRender(t *testing.T) {
	for _, provider := range []string{"radius", "external"} {
		for _, change := range []string{"", "provider", "values", "complete", "foreign journal", "foreign config", "namespace", "source"} {
			t.Run(provider+"/"+change, func(t *testing.T) {
				checkPublishedIssuerJournalConnectedRender(t, provider, change, true)
			})
		}
	}
}

func checkPublishedIssuerJournalConnectedRender(t *testing.T, provider, change string, upgrade bool) {
	t.Helper()
	b, _ := initialControllerFixture(t, "issuerRef", provider)
	b.applyFixture = func(ctx context.Context) error {
		fixture := newCertificateChartFixture(t)
		// The failed first Helm action did not create ucp-config. Retry still
		// renders as an upgrade against the published bootstrap transaction.
		fixture.upgrade = upgrade
		fixture.values = b.values
		fixture.objects[0].SetUID(b.state.NamespaceUID)
		issuer, err := b.store.dynamic.Resource(rotationIssuerResource).Namespace(b.store.namespace).Get(ctx, "operator-issuer", metav1.GetOptions{})
		require.NoError(t, err)
		issuer.SetGeneration(1)
		issuer.Object["status"] = fixture.objects[1].Object["status"]
		fixture.objects[1] = issuer
		src, err := b.store.kube.CoreV1().Secrets(b.store.namespace).Get(ctx, ucpAPIServerTrustSecretName, metav1.GetOptions{})
		require.NoError(t, err)
		journal := b.journal.DeepCopy()
		state := b.state
		switch change {
		case "provider":
			state.Provider = "external"
			if provider == "external" {
				state.Provider = "radius"
			}
		case "values":
			state.ValuesSHA256 = "changed"
		case "complete":
			state.Phase = "complete"
		case "foreign journal":
			journal.Labels["radius.io/trust-owner"] = "another-release"
		case "foreign config":
			fixture.objects = append(fixture.objects, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]any{"name": "ucp-config", "namespace": b.store.namespace,
					"uid": "foreign", "resourceVersion": "1"},
			}})
		case "namespace":
			fixture.objects[0].SetUID("replaced")
		case "source":
			src.Data["ca.crt"] = []byte("changed")
		}
		data, err := json.Marshal(state)
		require.NoError(t, err)
		journal.Data[rotationJournalKey] = string(data)
		objects := []runtime.Object{src, journal}
		if provider == "radius" {
			internal, err := b.store.kube.CoreV1().ConfigMaps(b.store.namespace).Get(ctx, "radius-mtls-ca", metav1.GetOptions{})
			require.NoError(t, err)
			objects = append(objects, internal)
		}
		for _, object := range objects {
			data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(object)
			require.NoError(t, err)
			kind := "ConfigMap"
			if object == src {
				kind = "Secret"
			}
			data["apiVersion"], data["kind"] = "v1", kind
			fixture.objects = append(fixture.objects, &unstructured.Unstructured{Object: data})
		}
		_, err = fixture.renderChart(t)
		return err
	}
	err := b.run(t.Context())
	if change == "" {
		require.NoError(t, err)
	} else {
		want := map[string]string{
			"provider": "retry changed", "values": "retry changed", "complete": "ucp-config is missing",
			"foreign journal": "invalid ownership", "namespace": "namespace identity changed",
			"foreign config": "foreign ownership", "source": "public Secret radius-apiserver-trust",
		}
		require.ErrorContains(t, err, want[change])
	}
}

func TestBootstrapNamespaceIntentBlocksDirectHelm(t *testing.T) {
	t.Parallel()
	for _, intent := range []struct{ key, value string }{
		{bootstrapNamespaceIntent, ""}, {bootstrapNamespaceIntent, "unresolved-intent"},
		{initialCertificateIntent, "unresolved-intent"},
	} {
		t.Run(intent.key+"/"+intent.value, func(t *testing.T) {
			t.Parallel()
			fixture := newCertificateChartFixture(t)
			fixture.objects[0].SetAnnotations(map[string]string{intent.key: intent.value})
			selected, err := loader.Load("../../../deploy/Chart")
			require.NoError(t, err)
			server := fixture.server(t)
			renderer := engine.New(&rest.Config{Host: server.URL})
			_, err = renderer.RenderWithContext(t.Context(), selected, common.Values{"Values": selected.Values, "Chart": selected.Metadata,
				"Capabilities": common.DefaultCapabilities,
				"Release":      map[string]any{"Name": radiusReleaseName, "Namespace": RadiusSystemNamespace, "Service": "Helm", "IsInstall": true}})
			require.ErrorContains(t, err, "bootstrap intent without its journal")
		})
	}
}

func TestProviderContinuityConnectedUpgrade(t *testing.T) {
	for _, old := range []string{"radius", "external"} {
		for _, next := range []string{"radius", "external"} {
			for _, mode := range []string{"enforce", "dryRun", "off"} {
				t.Run(old+"/"+next+"/"+mode, func(t *testing.T) {
					fixture := newCertificateChartFixture(t)
					selected, err := loader.Load("../../../deploy/Chart")
					require.NoError(t, err)
					values := copyValues(fixture.values)
					setValue(values, mode == "enforce", "global", "rbac", "enabled")
					setValue(values, mode == "dryRun", "global", "rbac", "dryRun")
					setValue(values, next, "global", "rbac", "tls", "provider")
					values, err = valuesutil.CoalesceValues(selected, values)
					require.NoError(t, err)
					fixture.objects = append(fixture.objects, &unstructured.Unstructured{Object: map[string]any{
						"apiVersion": "v1", "kind": "ConfigMap",
						"metadata": map[string]any{"name": "ucp-config", "namespace": RadiusSystemNamespace,
							"uid": "config-uid", "resourceVersion": "1",
							"labels": map[string]any{"app.kubernetes.io/managed-by": "Helm"},
							"annotations": map[string]any{"meta.helm.sh/release-name": radiusReleaseName,
								"meta.helm.sh/release-namespace": RadiusSystemNamespace, "radius.io/tls-provider": old}},
						"data": map[string]any{"ucp-config.yaml": "authorization:\n  mode: enforce\n  tlsProvider: " + old + "\n"},
					}})
					server := fixture.server(t)
					renderer := engine.New(&rest.Config{Host: server.URL})
					rendered, err := renderer.RenderWithContext(t.Context(), selected, common.Values{
						"Values": values, "Chart": selected.Metadata, "Capabilities": common.DefaultCapabilities,
						"Release": map[string]any{"Name": radiusReleaseName, "Namespace": RadiusSystemNamespace, "Service": "Helm", "IsUpgrade": true},
					})
					if old != next {
						require.ErrorContains(t, err, "TLS provider transition")
						require.Empty(t, rendered)
					} else {
						require.NoError(t, err)
					}
				})
			}
		}
	}
}

func TestProviderContinuityLegacyAndOwnership(t *testing.T) {
	// This is the active pre-selector A6 identityConfig, not a configuration
	// with an explicit tlsProvider added by later charts.
	const historical = "authorization:\n  mode: enforce\n  certificateDirectory: /var/run/radius/spiffe\n  caDirectory: /var/run/radius/ca\n  tokenDirectory: /var/run/radius/tokens\n  trustDomain: radius.internal\n  namespace: radius-system\n"
	for _, tc := range []struct {
		name, raw, record, target, want string
	}{
		{name: "legacy radius", raw: "authorization:\n  mode: enforce\n  tlsProvider: radius\n"},
		{name: "historical tokens enforce", raw: historical},
		{name: "historical tokens dryRun", raw: strings.Replace(historical, "enforce", "dryRun", 1)},
		{name: "historical tokens to external", raw: historical, target: "external", want: "TLS provider transition"},
		{name: "pre-token", raw: strings.Replace(historical, "  tokenDirectory: /var/run/radius/tokens\n", "", 1), want: "invalid provider record"},
		{name: "historical wrong token path", raw: strings.Replace(historical, "/var/run/radius/tokens", "/other", 1), want: "invalid provider record"},
		{name: "historical missing CA", raw: strings.Replace(historical, "  caDirectory: /var/run/radius/ca\n", "", 1), want: "invalid provider record"},
		{name: "historical wrong certificate path", raw: strings.Replace(historical, "/var/run/radius/spiffe", "/other", 1), want: "invalid provider record"},
		{name: "historical wrong namespace", raw: strings.Replace(historical, "namespace: radius-system", "namespace: other", 1), want: "invalid provider record"},
		{name: "historical invalid trust domain", raw: strings.Replace(historical, "radius.internal", "false", 1), want: "invalid provider record"},
		{name: "historical missing trust domain", raw: strings.Replace(historical, "  trustDomain: radius.internal\n", "", 1), want: "invalid provider record"},
		{name: "historical extra field", raw: historical + "  unknown: true\n", want: "invalid provider record"},
		{name: "historical explicit empty provider", raw: historical + "  tlsProvider: ''\n", want: "invalid provider record"},
		{name: "legacy external", raw: "authorization:\n  mode: dryRun\n  tlsProvider: external\n", want: "TLS provider transition"},
		{name: "legacy Off", raw: "server:\n  port: 9443\n"},
		{name: "legacy Off to external", raw: "server:\n  port: 9443\n"},
		{name: "legacy null", raw: "authorization: null\n", want: "legacy ucp-config"},
		{name: "legacy invalid", raw: "authorization: [", want: "legacy ucp-config"},
		{name: "legacy absent", want: "legacy ucp-config"},
		{name: "invalid record", record: "unknown", want: "invalid provider record"},
		{name: "foreign release", record: "radius", want: "foreign ownership"},
		{name: "foreign namespace", record: "radius", want: "foreign ownership"},
		{name: "terminating", record: "radius", want: "foreign ownership"},
		{name: "missing identity", record: "radius", want: "incomplete identity"},
		{name: "missing config", want: "ucp-config is missing"},
		{name: "forbidden lookup", record: "radius", want: "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCertificateChartFixture(t)
			f.upgrade = true
			if tc.target != "" {
				setValue(f.values, tc.target, "global", "rbac", "tls", "provider")
			}
			config := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]any{"name": "ucp-config", "namespace": RadiusSystemNamespace,
					"uid": "config-uid", "resourceVersion": "1",
					"labels":      map[string]any{"app.kubernetes.io/managed-by": "Helm"},
					"annotations": map[string]any{"meta.helm.sh/release-name": radiusReleaseName, "meta.helm.sh/release-namespace": RadiusSystemNamespace}},
				"data": map[string]any{"ucp-config.yaml": tc.raw},
			}}
			annotations := config.GetAnnotations()
			if tc.record != "" {
				annotations["radius.io/tls-provider"] = tc.record
			}
			switch tc.name {
			case "legacy Off to external":
				setValue(f.values, "external", "global", "rbac", "tls", "provider")
			case "foreign release":
				annotations["meta.helm.sh/release-name"] = "another"
			case "foreign namespace":
				annotations["meta.helm.sh/release-namespace"] = "another"
			case "terminating":
				require.NoError(t, unstructured.SetNestedField(config.Object, "2026-11-23T00:00:00Z", "metadata", "deletionTimestamp"))
			case "missing identity":
				config.SetUID("")
			case "missing config":
				config.SetName("unrelated")
			case "forbidden lookup":
				f.forbiddenPath = "/api/v1/namespaces/radius-system/configmaps/ucp-config"
			}
			config.SetAnnotations(annotations)
			f.objects = append(f.objects, config)
			rendered, err := f.renderChart(t)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.Empty(t, rendered)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestLegacyBootstrapJournalRejectedBySelectedChart(t *testing.T) {
	const bootstrapInvocationValue = "aggregationBootstrapInvocation"
	for _, mode := range []string{"selfSigned", "caSecret", "issuerRef"} {
		for _, external := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/external=%t", mode, external), func(t *testing.T) {
				s := bootstrapStoreFixture(t)
				fixture := newCertificateChartFixture(t)
				selected, err := loader.Load("../../../deploy/Chart")
				require.NoError(t, err)
				ca, _, _ := testSigningCA(t, nil, nil, nil, nil)
				values := copyValues(fixture.values)
				provider := "radius"
				if external {
					provider = "external"
				}
				require.NoError(t, unstructured.SetNestedField(values, provider, "global", "rbac", "tls", "provider"))
				settings := map[string]any{"mode": mode}
				if mode == "caSecret" {
					settings["caSecret"], settings["caBundle"] = "operator-ca", string(ca)
				} else if mode == "issuerRef" {
					settings = certificateValues(values)
					settings["caBundle"] = string(ca)
				}
				setCertificateValues(values, settings)
				values, err = valuesutil.CoalesceValues(selected, values)
				require.NoError(t, err)
				require.NoError(t, unstructured.SetNestedField(values, "lease-uid", "global", "rbac", bootstrapInvocationValue))
				journal := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1", "kind": "ConfigMap",
					"metadata": map[string]any{"name": aggregationBootstrapName, "namespace": s.namespace,
						"uid": "bootstrap-uid", "resourceVersion": "1", "labels": map[string]any{aggregationBootstrapOwner: s.release}},
					"data": map[string]any{rotationJournalKey: `{"version":1,"phase":"complete"}`},
				}}
				fixture.objects = append(fixture.objects, journal, &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
					"metadata": map[string]any{"name": identityOperationLeaseName, "namespace": s.namespace, "uid": "lease-uid", "resourceVersion": "1"},
				}})
				server := fixture.server(t)
				renderer := engine.New(&rest.Config{Host: server.URL})
				render := func() (map[string]string, error) {
					return renderer.RenderWithContext(t.Context(), selected, common.Values{"Values": values, "Chart": selected.Metadata,
						"Capabilities": common.DefaultCapabilities,
						"Release":      map[string]any{"Name": s.release, "Namespace": s.namespace, "Service": "Helm", "IsInstall": true}})
				}
				_, err = render()
				require.ErrorContains(t, err, "Legacy aggregation bootstrap journal")
				unstructured.RemoveNestedField(values, "global", "rbac", bootstrapInvocationValue)
				_, err = render()
				require.ErrorContains(t, err, "Legacy aggregation bootstrap journal")
				require.NoError(t, unstructured.SetNestedField(values, "lease-uid", "global", "rbac", bootstrapInvocationValue))
				require.NoError(t, unstructured.SetNestedField(values, "different-tag", "global", "imageTag"))
				_, err = render()
				require.ErrorContains(t, err, "Legacy aggregation bootstrap journal")
			})
		}
	}
}

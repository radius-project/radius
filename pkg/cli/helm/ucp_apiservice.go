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
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"

	helm "helm.sh/helm/v4/pkg/action"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/cli/output"
)

const (
	// ucpAPIServiceName is the APIService through which the Kubernetes API server reaches UCP.
	ucpAPIServiceName = "v1alpha3.api.ucp.dev"

	// ucpAPIServerCertificateName is the cert-manager Certificate of UCP's API server when Radius authorization is
	// on.
	ucpAPIServerCertificateName = "ucp-cert"
)

var (
	apiServicesResource = schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"}

	// ucpAPIServiceTimeout and ucpAPIServicePollInterval bound the wait for the UCP APIService. Tests shorten them.
	ucpAPIServiceTimeout      = 5 * time.Minute
	ucpAPIServicePollInterval = 2 * time.Second
)

// waitForUCPAPIService, when Radius authorization is on, reconciles the CAs the Kubernetes API server trusts for UCP
// and waits until the UCP APIService has a CA bundle and the API server reports it Available. Helm waits only for
// workloads, and with authorization on the APIService trusts UCP only after cert-manager issues
// radius-apiserver-ca and its cainjector copies the CA into the APIService. With authorization off, the chart sets
// the CA bundle itself, and this only removes the trust that authorization on left, as
// ReconcileUCPOffAPIServerTrust describes. The applied manifest identifies declared objects
// for cleanup and supplies the intended BYO trust. fresh reports a first install.
func (i *Impl) waitForUCPAPIService(ctx context.Context, kubeContext, radiusNamespace string, mode authz.Mode, applied *releasev1.Release, fresh bool) error {
	var declared manifestObjectSet
	if applied != nil {
		var err error
		declared, err = manifestObjects(applied.Manifest)
		if err != nil {
			return fmt.Errorf("failed to read the manifest of revision %d: %w", applied.Version, err)
		}
	}
	if mode == authz.ModeOff {
		return i.withCertificateOffOperation(ctx, kubeContext, radiusNamespace, mode, func(ctx context.Context) error {
			operation, ok := ctx.Value(certificateOffOperationKey{}).(*certificateOffOperation)
			if !ok {
				// No namespace or APIService exists, so there is no trust to clean.
				return ctx.Err()
			}
			if len(declared) == 0 {
				return errors.New("Off cleanup requires the applied release manifest; retaining certificate resources")
			}
			operation.postHelm, operation.fresh = true, fresh
			return i.ReconcileUCPOffAPIServerTrust(ctx, kubeContext, radiusNamespace, declared)
		})
	}
	// A BYO chart owns its public injection source. Do not reconcile it to a self-signed signer. Only a signer in
	// radiusNamespace makes the chart self-signed; a trust Secret only in another namespace fails below.
	var local map[string]*unstructured.Unstructured
	if applied != nil {
		var err error
		local, err = renderedObjects(applied.Manifest, radiusNamespace)
		if err != nil {
			return fmt.Errorf("failed to read the manifest of revision %d: %w", applied.Version, err)
		}
	}
	if declared[manifestObjectKey("", "Secret", ucpAPIServerTrustSecretName)] && local[manifestObjectKey("cert-manager.io", "Certificate", ucpAPIServerCASecretName)] == nil {
		if err := i.reconcileUCPAPIServerTrust(ctx, kubeContext, radiusNamespace); err != nil {
			return err
		}
		return i.waitForAppliedBYOTrust(ctx, kubeContext, radiusNamespace, applied)
	}
	if err := i.reconcileUCPAPIServerTrust(ctx, kubeContext, radiusNamespace); err != nil {
		return err
	}
	if err := i.waitForAvailableUCPAPIService(ctx, kubeContext, radiusNamespace, nil); err != nil {
		return err
	}
	return i.deleteUCPAPIServerTransition(ctx, kubeContext, radiusNamespace)
}

func (i *Impl) waitForAppliedBYOTrust(ctx context.Context, kubeContext, namespace string, applied *releasev1.Release) error {
	source, err := releaseNamespaceSecret(applied.Manifest, ucpAPIServerTrustSecretName, namespace)
	if err != nil {
		return fmt.Errorf("read applied BYO trust source: %w", err)
	}
	if source == nil {
		return fmt.Errorf("missing applied BYO trust source in %s", namespace)
	}
	selected, err := parseCertificateBundlePEM(source.Data[caCertificateKey])
	if err != nil {
		return fmt.Errorf("invalid applied BYO trust source: %w", err)
	}
	return i.waitForAvailableUCPAPIService(ctx, kubeContext, namespace, selected)
}

// waitForAppliedUCPAPIService waits for the UCP APIService after Helm applied rel, in the mode in which rel serves UCP's
// API server, as servedAuthzMode decides from its manifest rather than from its values: a chart that accepts the
// values of authorization without implementing them serves the certificate of authorization off.
func (i *Impl) waitForAppliedUCPAPIService(ctx context.Context, kubeContext, radiusNamespace string, rel *releasev1.Release) error {
	mode, err := releaseServedAuthzMode(rel, radiusNamespace)
	if err != nil {
		return err
	}
	return i.waitForUCPAPIService(ctx, kubeContext, radiusNamespace, mode, rel, false)
}

// waitForAvailableUCPAPIService waits until the UCP APIService has a CA bundle and the API server reports it
// Available.
func (i *Impl) waitForAvailableUCPAPIService(ctx context.Context, kubeContext, radiusNamespace string, selected []*x509.Certificate) error {
	client, err := i.certManagerDynamicClient(kubeContext)
	if err != nil {
		return err
	}

	output.LogInfo("Waiting for the Kubernetes API server to trust and reach UCP...")
	problem, err := pollUCPAPIServer(ctx, func(ctx context.Context) (string, error) {
		return ucpAPIServiceProblem(ctx, client, radiusNamespace, selected)
	})
	if err == nil {
		return nil
	}
	if !ucpWaitTimedOut(ctx, err) {
		return fmt.Errorf("failed to check APIService %s: %w", ucpAPIServiceName, err)
	}

	return fmt.Errorf("APIService %s is not usable after %s: %s. %s", ucpAPIServiceName, ucpAPIServiceTimeout, problem,
		ucpAPIServiceDiagnostics(kubeContext, radiusNamespace, problem == ucpAPIServiceNoCABundle))
}

// waitForInstalledUCPAPIService waits for the UCP APIService in radiusNamespace after rad installs or upgrades Radius to
// applied, the release Helm returned, in the mode in which applied serves UCP's API server. userValues, the values that
// prepareRadiusChart read from the command line and Helm applied, merged over storedValues and chartDefaults, the
// values.yaml of the chart rad applied, select that mode, but the manifest of applied
// decides between on and off: a chart that accepts those values without implementing authorization, such as v0.62.0,
// serves UCP from the Secret ucp-cert of authorization off whatever they say, and a manifest with the cert-manager
// Certificate ucp-cert serves the certificate of authorization on.
func (i *Impl) waitForInstalledUCPAPIService(ctx context.Context, kubeContext, radiusNamespace string, applied *releasev1.Release, chartDefaults, storedValues, userValues map[string]any) error {
	var kind string
	if applied != nil {
		objects, err := renderedObjects(applied.Manifest, radiusNamespace)
		if err != nil {
			return fmt.Errorf("failed to read the manifest of revision %d: %w", applied.Version, err)
		}
		kind = releaseUCPServingCertificateKind(objects)
		if kind == "Secret" {
			return i.waitForUCPAPIService(ctx, kubeContext, radiusNamespace, authz.ModeOff, applied, applied.Version == 1)
		}
	}
	mode, err := resolveAuthzMode(chartDefaults, storedValues, userValues)
	if err != nil {
		return err
	}
	return i.waitForUCPAPIService(ctx, kubeContext, radiusNamespace, servingAuthzMode(kind, mode), applied, applied != nil && applied.Version == 1)
}

// servingAuthzMode returns the mode in which a manifest whose ucp-cert has kind, as ucpServingCertificateKind returns
// it, serves UCP's API server, given mode, the mode its values select. The kind decides between on and off; the trust
// rad reconciles depends only on that. A Certificate whose values select off serves as authorization on in
// authz.ModeEnforce, and a manifest without ucp-cert keeps mode.
func servingAuthzMode(kind string, mode authz.Mode) authz.Mode {
	switch {
	case kind == "Secret":
		return authz.ModeOff
	case kind == "Certificate" && mode == authz.ModeOff:
		return authz.ModeEnforce
	}
	return mode
}

// stageInstalledUCPAPIServerCA stages radius-apiserver-ca before rad installs or upgrades Radius with userValues, the
// values prepareRadiusChart read from the command line, merged over storedValues and chartDefaults. render returns the manifest that Helm applies. upgrade is true when Helm upgrades
// an installed release, as rad upgrade and rad install --reinstall do; otherwise the install is fresh or leaves the
// installed release unchanged.
func (i *Impl) stageInstalledUCPAPIServerCA(ctx context.Context, options ClusterOptions, kubeContext string, helmConf *helm.Configuration, chartDefaults, storedValues, userValues map[string]any, upgrade bool, render renderRadiusManifest) error {
	mode, err := resolveAuthzMode(chartDefaults, storedValues, userValues)
	if err != nil {
		return err
	}
	values := resolveEffectiveChartValues(chartDefaults, storedValues, userValues)
	return i.stageCertificateTarget(ctx, options, kubeContext, helmConf, values, mode, upgrade, render)
}

func (i *Impl) stageCertificateTarget(ctx context.Context, options ClusterOptions, kubeContext string, helmConf *helm.Configuration, values map[string]any, mode authz.Mode, upgrade bool, render renderRadiusManifest) error {
	deployed := func() (authz.Mode, error) {
		if !upgrade {
			return authz.ModeOff, nil
		}
		// Decide from the newest revision, not from the stored values of the deployed one: a newer failed or
		// interrupted upgrade may have moved UCP to the certificate of authorization on while those values still turn
		// it off. deployedAuthzMode then returns "", so the stage checks which certificate UCP serves.
		history, err := i.radiusReleaseHistory(helmConf, options.Radius.ReleaseName)
		if err != nil {
			return "", err
		}
		if mode != authz.ModeOff {
			// withCertificateTransition holds the re-enable Lease for exactly these histories.
			if off, err := reenablesFromOff(history); err != nil || off {
				return authz.ModeOff, err
			}
		}
		return deployedAuthzMode(history)
	}
	if mode != authz.ModeOff && byoCertificateMode(values) != "" {
		var history []*releasev1.Release
		if upgrade {
			var err error
			history, err = i.radiusReleaseHistory(helmConf, options.Radius.ReleaseName)
			if err != nil {
				return err
			}
		}
		steady, err := checkSteadyBYOCertificates(history, values, options.Radius.Namespace)
		if err != nil {
			return err
		}
		if err := i.checkBYOUCPAPIService(ctx, kubeContext, options.Radius.Namespace, options.Radius.ReleaseName); err != nil {
			return err
		}
		return checkRenderedBYO(ctx, render, steady, values, options.Radius.Namespace)
	}
	previous, err := deployed()
	if err != nil {
		return err
	}
	return i.stageUCPAPIServerCA(ctx, kubeContext, options.Radius.Namespace, options.Radius.ReleaseName, previous, mode, render)
}

func byoCertificateMode(values map[string]any) string {
	m, _ := nestedValue(values, "global", "rbac", "certificates", "mode").(string)
	if m == "caSecret" || m == "issuerRef" {
		return m
	}
	return ""
}

// checkBYOUCPAPIService refuses a BYO action before Helm writes when the release does not own the UCP APIService or
// it does not route to UCP in radiusNamespace. Helm checks ownership only for objects absent from the previous
// release and rad applies with force-conflicts, so a reassigned APIService would otherwise be taken over.
func (i *Impl) checkBYOUCPAPIService(ctx context.Context, kubeContext, radiusNamespace, releaseName string) error {
	client, err := i.certManagerDynamicClient(kubeContext)
	if err != nil {
		return err
	}
	_, err = releaseUCPAPIService(ctx, kubeContext, client, radiusNamespace, releaseName)
	return err
}

// checkRenderedBYO checks the action-specific server render, not an offline install of the chart, against steady,
// the deployed revision whose public trust checkSteadyBYOCertificates validated. A local or different chart version
// must not change the CA that the trust Secret, ConfigMap radius-mtls-ca and APIService publish, nor the issuer of any
// Certificate or Issuer the deployed revision rendered, nor add a cert-manager object the deployed revision lacks other
// than a chart receiver leaf issued like the receiver leaves it has, as newReceiverLeaf describes.
// Equivalent PEM encodings of the same certificates are allowed. When values select the radius TLS provider, the
// Radius workloads mount ConfigMap radius-mtls-ca from radiusNamespace, so the render must declare it there.
func checkRenderedBYO(ctx context.Context, render renderRadiusManifest, steady *releasev1.Release, values map[string]any, radiusNamespace string) error {
	manifest, ok, err := render(ctx)
	if err != nil || !ok {
		return err
	}
	target, err := renderedObjects(manifest, radiusNamespace)
	if err != nil {
		return err
	}
	if releaseUCPServingCertificateKind(target) != "Certificate" || target[manifestObjectKey("", "Secret", ucpAPIServerTrustSecretName)] == nil ||
		target[manifestObjectKey("cert-manager.io", "Certificate", ucpAPIServerCASecretName)] != nil {
		return fmt.Errorf("selected chart does not render BYO UCP serving and public aggregation trust; use the certificate lifecycle")
	}
	previous, err := renderedObjects(steady.Manifest, radiusNamespace)
	if err != nil {
		return fmt.Errorf("failed to read the manifest of revision %d: %w", steady.Version, err)
	}
	changed := fmt.Errorf("selected chart renders BYO public trust or issuers that differ from deployed revision %d; use the certificate lifecycle. Helm has not changed Radius", steady.Version)
	trustKey := manifestObjectKey("", "Secret", ucpAPIServerTrustSecretName)
	trusted, ok := renderedCertificates(previous[trustKey], true, "data", caCertificateKey)
	if !ok {
		return changed
	}
	sameCAs := func(object *unstructured.Unstructured, encoded bool, fields ...string) bool {
		certs, ok := renderedCertificates(object, encoded, fields...)
		return ok && containsCertificates(certs, trusted) && containsCertificates(trusted, certs)
	}
	if !sameCAs(target[trustKey], true, "data", caCertificateKey) {
		return changed
	}
	configMap := target[manifestObjectKey("", "ConfigMap", "radius-mtls-ca")]
	if configMap == nil && radiusTLSProvider(values) {
		return changed
	}
	if configMap != nil && !sameCAs(configMap, false, "data", caCertificateKey) {
		return changed
	}
	apiService := target[manifestObjectKey("apiregistration.k8s.io", "APIService", ucpAPIServiceName)]
	if apiService == nil || !sameCAs(apiService, true, "spec", "caBundle") || ucpAPIServiceContractProblem(apiService, radiusNamespace) != "" {
		return changed
	}
	ucpCert := manifestObjectKey("cert-manager.io", "Certificate", ucpAPIServerCertificateName)
	if previous[ucpCert] == nil || !sameCertManagerIssuers(previous, target) || !keepsMountedCertificates(previous, target, radiusNamespace) ||
		!keepsReferencedIssuers(previous, target, radiusNamespace) {
		return changed
	}
	return nil
}

// keepsMountedCertificates reports whether target declares, in releaseNamespace, a Certificate for each Secret that a
// workload of target in releaseNamespace mounts and that either a Certificate of previous renews or is the
// <receiver>-spiffe Secret of a chart receiver. Without it, Helm deletes the Certificate, or never creates that of a
// receiver target enables, and nothing issues or renews the mounted Secret. A Secret that target no longer mounts, such
// as that of a receiver target disables, needs none.
func keepsMountedCertificates(previous, target map[string]*unstructured.Unstructured, releaseNamespace string) bool {
	renewed := func(objects map[string]*unstructured.Unstructured) map[string]bool {
		secrets := map[string]bool{}
		for _, object := range objects {
			if object.GroupVersionKind().GroupKind() != (schema.GroupKind{Group: "cert-manager.io", Kind: "Certificate"}) || object.GetNamespace() != releaseNamespace {
				continue
			}
			if name, _, _ := unstructured.NestedString(object.Object, "spec", "secretName"); name != "" {
				secrets[name] = true
			}
		}
		return secrets
	}
	before, after := renewed(previous), renewed(target)
	for _, object := range target {
		if object.GetNamespace() != releaseNamespace {
			continue
		}
		volumes, _, _ := unstructured.NestedSlice(object.Object, "spec", "template", "spec", "volumes")
		for _, volume := range volumes {
			for _, name := range renderedVolumeSecretNames(volume) {
				receiver, _ := strings.CutSuffix(name, "-spiffe")
				if (before[name] || (receiver != name && slices.Contains(chartReceivers, receiver))) && !after[name] {
					return false
				}
			}
		}
	}
	return true
}

// renderedVolumeSecretNames returns the Secrets that a rendered Pod volume mounts directly or through a projected volume.
func renderedVolumeSecretNames(volume any) []string {
	v, _ := volume.(map[string]any)
	var names []string
	if name, _, _ := unstructured.NestedString(v, "secret", "secretName"); name != "" {
		names = append(names, name)
	}
	sources, _, _ := unstructured.NestedSlice(v, "projected", "sources")
	for _, source := range sources {
		s, _ := source.(map[string]any)
		if name, _, _ := unstructured.NestedString(s, "secret", "name"); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// keepsReferencedIssuers reports whether target still declares each namespaced Issuer of previous that a Certificate of
// target references. Helm deletes an Issuer that target omits, and cert-manager then cannot renew the Certificate. An
// Issuer that previous does not declare, such as an operator's external issuer, need not be declared by target.
func keepsReferencedIssuers(previous, target map[string]*unstructured.Unstructured, releaseNamespace string) bool {
	for _, object := range target {
		if object.GroupVersionKind().GroupKind() != (schema.GroupKind{Group: "cert-manager.io", Kind: "Certificate"}) {
			continue
		}
		ref, _, _ := unstructured.NestedStringMap(object.Object, "spec", "issuerRef")
		if (ref["kind"] != "" && ref["kind"] != "Issuer") || (ref["group"] != "" && ref["group"] != "cert-manager.io") || ref["name"] == "" {
			continue
		}
		name := ref["name"]
		if namespace := object.GetNamespace(); namespace != releaseNamespace {
			name = namespace + "/" + name
		}
		key := manifestObjectKey("cert-manager.io", "Issuer", name)
		if previous[key] != nil && target[key] == nil {
			return false
		}
	}
	return true
}

// chartReceivers are the chart components that serve internal calls with a <receiver>-spiffe certificate.
var chartReceivers = []string{"ucp", "applications-rp", "dynamic-rp", "bicep-de"}

// sameCertManagerIssuers reports whether every cert-manager object of target keeps the issuer it has in previous. A
// cert-manager object that previous lacks has no validated issuer to compare against, so it is allowed only when it is
// a chart receiver leaf that newReceiverLeaf accepts.
func sameCertManagerIssuers(previous, target map[string]*unstructured.Unstructured) bool {
	for key, object := range target {
		if object.GroupVersionKind().Group != "cert-manager.io" {
			continue
		}
		before := previous[key]
		if before == nil {
			if !newReceiverLeaf(previous, object) {
				return false
			}
			continue
		}
		field := "issuerRef"
		if object.GetKind() != "Certificate" {
			field = ""
		}
		if !reflect.DeepEqual(issuerFields(before, field), issuerFields(object, field)) {
			return false
		}
	}
	return true
}

// newReceiverLeaf reports whether object is the Certificate <receiver>-spiffe of a chart receiver, such as bicep-de when
// de.internalAuth.enabled turns it on, that previous lacks but renders exactly as the receiver leaves previous already
// has: in their namespace, from their issuer and with their spec, apart from its own Secret and SPIFFE ID. It reports
// false when previous has no receiver leaf to compare against.
func newReceiverLeaf(previous map[string]*unstructured.Unstructured, object *unstructured.Unstructured) bool {
	receiver, ok := strings.CutSuffix(object.GetName(), "-spiffe")
	if object.GetKind() != "Certificate" || !ok || !slices.Contains(chartReceivers, receiver) {
		return false
	}
	matched := false
	for _, existing := range chartReceivers {
		reference := previous[manifestObjectKey("cert-manager.io", "Certificate", existing+"-spiffe")]
		if existing == receiver || reference == nil {
			continue
		}
		spec, ok := reference.Object["spec"].(map[string]any)
		if !ok || spec["secretName"] != existing+"-spiffe" || reference.GetNamespace() != object.GetNamespace() {
			return false
		}
		uris, _ := spec["uris"].([]any)
		if len(uris) != 1 {
			return false
		}
		uri, _ := uris[0].(string)
		prefix, ok := strings.CutSuffix(uri, "/sa/"+existing)
		if !ok {
			return false
		}
		expected := runtime.DeepCopyJSON(spec)
		expected["secretName"] = receiver + "-spiffe"
		expected["uris"] = []any{prefix + "/sa/" + receiver}
		if !reflect.DeepEqual(object.Object["spec"], expected) {
			return false
		}
		matched = true
	}
	return matched
}

// sameAPIServiceTrust reports whether the UCP APIService of previous and attempted, if any, publishes the same CA
// bundle, injection source and route.
func sameAPIServiceTrust(previous, attempted map[string]*unstructured.Unstructured) bool {
	key := manifestObjectKey("apiregistration.k8s.io", "APIService", ucpAPIServiceName)
	before, after := previous[key], attempted[key]
	if before == nil || after == nil {
		return before == nil && after == nil
	}
	projection := func(object *unstructured.Unstructured) []any {
		caBundle, _, _ := unstructured.NestedFieldNoCopy(object.Object, "spec", "caBundle")
		service, _, _ := unstructured.NestedFieldNoCopy(object.Object, "spec", "service")
		return []any{caBundle, service, object.GetAnnotations()[injectCAFromSecretAnnotation]}
	}
	return reflect.DeepEqual(projection(before), projection(after))
}

// clusterScopedRenderedKinds are the cluster-scoped kinds that the BYO checks look up in a rendered manifest.
var clusterScopedRenderedKinds = map[schema.GroupKind]bool{
	{Group: "apiregistration.k8s.io", Kind: "APIService"}: true,
	{Group: "cert-manager.io", Kind: "ClusterIssuer"}:     true,
}

// renderedObjects returns the objects of manifest, which Helm applies in releaseNamespace. It sets releaseNamespace on
// each namespaced object that omits its namespace, as Helm does. It keys cluster-scoped objects and objects in
// releaseNamespace by manifestObjectKey, and objects in any other namespace by manifestObjectKey with the name
// <namespace>/<name>, so a lookup by manifestObjectKey finds only an object in releaseNamespace and objects of the same
// name in different namespaces stay distinct.
func renderedObjects(manifest, releaseNamespace string) (map[string]*unstructured.Unstructured, error) {
	objects := map[string]*unstructured.Unstructured{}
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var document map[string]any
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			return objects, nil
		}
		if err != nil {
			return nil, err
		}
		if document == nil {
			continue
		}
		object := &unstructured.Unstructured{Object: document}
		kind := object.GroupVersionKind().GroupKind()
		name := object.GetName()
		if !clusterScopedRenderedKinds[kind] {
			if object.GetNamespace() == "" {
				object.SetNamespace(releaseNamespace)
			}
			if namespace := object.GetNamespace(); namespace != releaseNamespace {
				name = namespace + "/" + name
			}
		}
		objects[manifestObjectKey(kind.Group, kind.Kind, name)] = object
	}
}

// releaseNamespaceSecret returns Secret name of manifest in releaseNamespace, as renderedObjects selects it, or nil when
// manifest declares it only in other namespaces or not at all.
func releaseNamespaceSecret(manifest, name, releaseNamespace string) (*corev1.Secret, error) {
	objects, err := renderedObjects(manifest, releaseNamespace)
	if err != nil {
		return nil, err
	}
	object := objects[manifestObjectKey("", "Secret", name)]
	if object == nil {
		return nil, nil
	}
	secret := &corev1.Secret{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, secret); err != nil {
		return nil, err
	}
	return secret, nil
}

// radiusTLSProvider reports whether values select the radius TLS provider, the chart default.
func radiusTLSProvider(values map[string]any) bool {
	provider := nestedValue(values, "global", "rbac", "tls", "provider")
	return provider == nil || provider == "radius"
}

// renderedCertificates parses the PEM certificates at fields of object, base64-decoding them first when encoded. It
// reports false when the field is missing, empty or malformed.
func renderedCertificates(object *unstructured.Unstructured, encoded bool, fields ...string) ([]*x509.Certificate, bool) {
	if object == nil {
		return nil, false
	}
	value, _, _ := unstructured.NestedString(object.Object, fields...)
	data := []byte(value)
	if encoded {
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, false
		}
		data = decoded
	}
	certs, err := parseCertificateBundlePEM(data)
	return certs, err == nil && len(certs) > 0
}

// issuerFields returns spec.<field> of a cert-manager object, or its whole spec when field is "".
func issuerFields(object *unstructured.Unstructured, field string) any {
	if field == "" {
		return object.Object["spec"]
	}
	value, _, _ := unstructured.NestedFieldNoCopy(object.Object, "spec", field)
	return value
}

// ucpAPIServiceContractProblem describes how apiService, rendered or live, departs from the static BYO registration that
// the post-apply check requires, or returns "": it routes to port 443 of Service ucp in radiusNamespace, the default
// when the port is omitted; it takes its CA only from the BYO trust Secret; and it verifies UCP.
func ucpAPIServiceContractProblem(apiService *unstructured.Unstructured, radiusNamespace string) string {
	namespace, _, _ := unstructured.NestedString(apiService.Object, "spec", "service", "namespace")
	name, _, _ := unstructured.NestedString(apiService.Object, "spec", "service", "name")
	port, found, err := unstructured.NestedFieldNoCopy(apiService.Object, "spec", "service", "port")
	if namespace != radiusNamespace || name != "ucp" || err != nil || (found && !aggregationPort(port)) {
		return "it does not route to the UCP Service on its aggregation port"
	}
	a := apiService.GetAnnotations()
	if a[injectCAFromSecretAnnotation] != ucpAPIServerTrustSource(radiusNamespace) || a["cert-manager.io/inject-ca-from"] != "" || a["cert-manager.io/inject-apiserver-ca"] == "true" {
		return "its injection source is not exclusively the selected BYO trust Secret"
	}
	skip, _, err := unstructured.NestedBool(apiService.Object, "spec", "insecureSkipTLSVerify")
	if skip || err != nil {
		return "it does not verify UCP against the selected CA"
	}
	return ""
}

// aggregationPort reports whether port, an int64 as read from the cluster or a float64 as decoded from a rendered
// manifest, is 443.
func aggregationPort(port any) bool {
	switch p := port.(type) {
	case int64:
		return p == 443
	case float64:
		return p == 443
	}
	return false
}

// Self-signed staging cannot prepare a BYO signer or replace its public trust pin.
// It returns the deployed revision whose public trust and issuer the action must keep. The public trust Secret of
// each revision it checks must be in releaseNamespace, where the APIService injects it from.
func checkSteadyBYOCertificates(history []*releasev1.Release, target map[string]any, releaseNamespace string) (*releasev1.Release, error) {
	refuse := fmt.Errorf("selecting global.rbac.certificates.mode=%s requires the certificate lifecycle to stage the selected issuer and public trust; Helm has not changed Radius", byoCertificateMode(target))
	latest := latestRevision(history)
	if latest == nil || latest.Info == nil || latest.Info.Status.IsPending() {
		return nil, refuse
	}
	deployed := lastDeployedRevision(history)
	if deployed == nil || deployed.Chart == nil {
		return nil, refuse
	}
	mode, err := releaseServedAuthzMode(deployed, releaseNamespace)
	if err != nil {
		return nil, err
	}
	previous := resolveEffectiveChartValues(deployed.Chart.Values, nil, deployed.Config)
	// set-file can store a trailing newline; compare settings as the chart pins them.
	normalized := func(values map[string]any) map[string]any {
		settings := copyValues(certificateValues(values))
		if text, ok := settings["caBundle"].(string); ok {
			settings["caBundle"] = strings.TrimSpace(text)
		}
		return settings
	}
	certificates := normalized(previous)
	if mode == authz.ModeOff || !reflect.DeepEqual(certificates, normalized(target)) {
		return nil, refuse
	}
	source, err := releaseNamespaceSecret(deployed.Manifest, ucpAPIServerTrustSecretName, releaseNamespace)
	if err != nil {
		return nil, err
	}
	bundle, _ := nestedValue(target, "global", "rbac", "certificates", "caBundle").(string)
	if source == nil || strings.TrimSpace(bundle) == "" || strings.TrimSpace(string(source.Data[caCertificateKey])) != strings.TrimSpace(bundle) {
		return nil, refuse
	}
	// A non-atomic workload failure may leave newer revisions. Recover only if
	// none could have changed the deployed issuer or public trust: each must
	// have stored the same certificate values and rendered the same trust
	// Secret, APIService trust and cert-manager issuers.
	var deployedObjects map[string]*unstructured.Unstructured
	for _, revision := range history {
		if revision == nil || revision.Version <= deployed.Version {
			continue
		}
		if revision.Chart == nil || revision.Info == nil ||
			(revision.Info.Status != releasecommon.StatusFailed && revision.Info.Status != releasecommon.StatusSuperseded) {
			return nil, refuse
		}
		values := resolveEffectiveChartValues(revision.Chart.Values, nil, revision.Config)
		if !reflect.DeepEqual(certificates, normalized(values)) {
			return nil, refuse
		}
		attempted, err := releaseNamespaceSecret(revision.Manifest, ucpAPIServerTrustSecretName, releaseNamespace)
		if err != nil {
			return nil, err
		}
		if attempted == nil || !reflect.DeepEqual(source.Data, attempted.Data) {
			return nil, refuse
		}
		if deployedObjects == nil {
			if deployedObjects, err = renderedObjects(deployed.Manifest, releaseNamespace); err != nil {
				return nil, fmt.Errorf("failed to read the manifest of revision %d: %w", deployed.Version, err)
			}
		}
		attemptedObjects, err := renderedObjects(revision.Manifest, releaseNamespace)
		if err != nil {
			return nil, fmt.Errorf("failed to read the manifest of revision %d: %w", revision.Version, err)
		}
		if !sameAPIServiceTrust(deployedObjects, attemptedObjects) || !sameCertManagerIssuers(deployedObjects, attemptedObjects) {
			return nil, refuse
		}
	}
	return deployed, nil
}

// checkAttemptedCertificateSelections refuses target, of authorization mode mode, unless it keeps the BYO certificate
// selection of deployed and of every newer revision. A failed or superseded attempt newer than deployed, such as a
// failed first BYO transition, may already have changed the issuer or public trust, so returning to the settings of
// deployed requires the certificate lifecycle as much as leaving deployed BYO settings does.
func checkAttemptedCertificateSelections(history []*releasev1.Release, deployed *releasev1.Release, target map[string]any, mode authz.Mode) error {
	after := 0
	if deployed != nil {
		after = deployed.Version
	}
	for _, observed := range history {
		if observed == nil || (observed != deployed && observed.Version <= after) {
			continue
		}
		var defaults map[string]any
		if observed.Chart != nil {
			defaults = observed.Chart.Values
		}
		previous := resolveEffectiveChartValues(defaults, nil, observed.Config)
		if byoCertificateMode(previous) == "" {
			continue
		}
		if err := unchangedCertificateSelection(previous, target); err != nil {
			return fmt.Errorf("revision %d selected BYO certificates: %w", observed.Version, err)
		}
		if mode == authz.ModeOff {
			return fmt.Errorf("turning off established BYO certificates requires the certificate lifecycle")
		}
	}
	return nil
}

// radiusReleaseHistory returns the history of release releaseName, or none when the release does not exist.
func (i *Impl) radiusReleaseHistory(helmConf *helm.Configuration, releaseName string) ([]*releasev1.Release, error) {
	history, err := i.Helm.RunHelmHistory(helmConf, releaseName)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get the history of release %s: %w", releaseName, err)
	}
	return history, nil
}

// latestRevision returns the newest revision of history.
func latestRevision(history []*releasev1.Release) *releasev1.Release {
	var latest *releasev1.Release
	for _, rel := range history {
		if rel != nil && (latest == nil || rel.Version > latest.Version) {
			latest = rel
		}
	}
	return latest
}

func lastDeployedRevision(history []*releasev1.Release) *releasev1.Release {
	var deployed *releasev1.Release
	for _, rel := range history {
		if rel != nil && rel.Info != nil && rel.Info.Status == releasecommon.StatusDeployed && (deployed == nil || rel.Version > deployed.Version) {
			deployed = rel
		}
	}
	return deployed
}

// certManagerDynamicClient returns the dynamic client for kubeContext.
func (i *Impl) certManagerDynamicClient(kubeContext string) (dynamic.Interface, error) {
	newClient := i.newCertManagerDynamicClient
	if newClient == nil {
		newClient = newCertManagerDynamicClient
	}
	client, err := newClient(kubeContext)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}
	return client, nil
}

// waitForRolledBackUCPAPIService waits for the UCP APIService after rad rolls Radius back, in the mode in which applied,
// the release RunHelmRollback returned, serves UCP's API server. The rollback renders the target chart again as an
// upgrade against the live cluster, so applied, not the target revision's stored manifest, declares what Helm now owns.
func (i *Impl) waitForRolledBackUCPAPIService(ctx context.Context, kubeContext, radiusNamespace string, applied *releasev1.Release) error {
	if applied == nil {
		return nil
	}
	if err := i.waitForAppliedUCPAPIService(ctx, kubeContext, radiusNamespace, applied); err != nil {
		return err
	}
	return i.cleanupHistoricalOnCertificates(ctx, kubeContext, radiusNamespace, applied)
}

// cleanupHistoricalOnCertificates reclaims the issued Secrets of a historical authorization-on chart that applied, the
// release the rollback applied, no longer declares.
func (i *Impl) cleanupHistoricalOnCertificates(ctx context.Context, kubeContext, radiusNamespace string, target *releasev1.Release) error {
	mode, err := releaseServedAuthzMode(target, radiusNamespace)
	if err != nil || mode == authz.ModeOff {
		return err // Off reconciliation already inspected the applied revision.
	}
	declared, err := manifestObjects(target.Manifest)
	if err != nil {
		return err
	}
	// Historical authorization-on charts issued ucp-mtls instead of the
	// separate aggregation leaf. Use their actual release declarations.
	if !declared.legacyUCPCertificate() {
		return nil
	}
	op, ok := ctx.Value(certificateOffOperationKey{}).(*certificateOffOperation)
	if !ok || op.store.namespace != radiusNamespace || op.kubeContext != kubeContext {
		return fmt.Errorf("historical certificate cleanup requires the rollback operation Lease")
	}
	if err := op.check(ctx); err != nil {
		return err
	}
	var issued []ucpOffLeftoverSecret
	for _, entry := range undeclaredLeftovers(ucpOffLeftoverSecrets, declared, radiusNamespace) {
		if entry.certificate != "" {
			issued = append(issued, entry)
		}
	}
	return i.deleteUCPOffLeftovers(ctx, kubeContext, op.store.kube, op.store.dynamic, radiusNamespace, issued, false)
}

// stageRolledBackUCPAPIServerCA stages UCP's API server certificate for revision of history before rad rolls Radius
// back to it, from what that rollback renders. When that revision serves UCP with authorization on, it first checks
// that cert-manager can issue and inject radius-apiserver-ca, as an install or upgrade does.
func (i *Impl) stageRolledBackUCPAPIServerCA(ctx context.Context, kubeContext, radiusNamespace string, conf *helm.Configuration, history []*releasev1.Release, revision int) error {
	target := releaseRevision(history, revision)
	if target == nil {
		return nil
	}
	if target.Chart == nil {
		return fmt.Errorf("revision %d of release %s has no stored chart; it cannot be rolled back to", target.Version, radiusReleaseName)
	}
	// A chart that renders the Helm-generated Secret ucp-cert ignores the authorization values, so the target serves
	// with authorization off whatever they say. Classify it before validating values it may have stored.
	// Read only the ucp-cert in radiusNamespace, so a same-name object of another namespace does not decide the mode.
	objects, err := renderedObjects(target.Manifest, radiusNamespace)
	if err != nil {
		return fmt.Errorf("failed to read the manifest of revision %d: %w", target.Version, err)
	}
	kind := releaseUCPServingCertificateKind(objects)
	mode := authz.ModeOff
	if kind != "Secret" {
		// Rollback is an upgrade to the target chart with its stored overrides, never the current
		// release's values. Reject unsupported provider/engine settings before touching trust.
		options := ChartOptions{Namespace: radiusNamespace, ReleaseName: radiusReleaseName}
		mode, err = radiusActionMode(target.Chart, target.Config, nil, options, true)
		if err != nil {
			return err
		}
		mode = servingAuthzMode(kind, mode)
	}
	values := resolveEffectiveChartValues(target.Chart.Values, nil, target.Config)
	latest := latestRevision(history)
	deployed := lastDeployedRevision(history)
	byo := mode != authz.ModeOff && byoCertificateMode(values) != ""
	var steady *releasev1.Release
	if byo {
		if steady, err = checkSteadyBYOCertificates(history, values, radiusNamespace); err != nil {
			return err
		}
	}
	if err := checkAttemptedCertificateSelections(history, deployed, values, mode); err != nil {
		return err
	}
	previous, err := releaseDeployedAuthzMode(history, radiusNamespace)
	if err != nil {
		return err
	}
	if previous == authz.ModeOff && mode != authz.ModeOff {
		return errAuthorizationOnFromOff
	}
	if mode != authz.ModeOff {
		if err := i.checkInstalledCertManagerReady(ctx, kubeContext, radiusNamespace); err != nil {
			return err
		}
	}
	if err := i.checkRotationGuard(ctx, kubeContext, radiusNamespace, "rollback", nil, true); err != nil {
		return err
	}
	render := i.renderRadiusRollback(kubeContext, radiusNamespace, history, revision)
	var plan *certificatePlan
	if byo {
		if err := i.checkBYOUCPAPIService(ctx, kubeContext, radiusNamespace, radiusReleaseName); err != nil {
			return err
		}
		opts := NewDefaultClusterOptions()
		opts.Radius.Namespace, opts.RadiusInstalled = radiusNamespace, true
		var selected *certificateTarget
		selected, plan, err = i.prepareCertificateTargetForBaseline(ctx, opts, target.Chart, copyValues(target.Config), kubeContext, values)
		if err != nil {
			return err
		}
		render = renderOnce(render)
		if err := checkRenderedBYO(ctx, render, steady, values, radiusNamespace); err != nil {
			return err
		}
		if err := selected.checkActionRender(ctx, render); err != nil {
			return err
		}
	} else {
		render = renderOnce(render)
		selected := &certificateTarget{Provider: stringValue(nestedValue(values, "global", "rbac", "tls", "provider")), mode: mode, namespace: radiusNamespace}
		if err := selected.resolveReservedReceivers(target.Chart, values); err != nil {
			return err
		}
		if err := selected.checkProviderRender(ctx, render); err != nil {
			return err
		}
		if err := i.stageUCPAPIServerCA(withRenderCheck(ctx, selected.checkProviderRender), kubeContext, radiusNamespace, radiusReleaseName, previous, mode, render); err != nil {
			return err
		}
	}
	current, err := i.Helm.RunHelmHistory(conf, radiusReleaseName)
	if err != nil {
		return fmt.Errorf("recheck Radius rollback history: %w", err)
	}
	if !reflect.DeepEqual(latest, latestRevision(current)) || !reflect.DeepEqual(deployed, lastDeployedRevision(current)) || !reflect.DeepEqual(target, releaseRevision(current, revision)) {
		return errors.New("Radius history changed since rollback preflight; retry the operation")
	}
	if err := plan.recheckSigningSecret(ctx); err != nil {
		return err
	}
	// RunHelmRollback takes no context, so a caller that gave up during the rechecks must stop before it.
	return ctx.Err()
}

// Historical On releases need the same exclusion as Off while reclaiming the
// token chart's Secrets. Modern On rollbacks do not perform that cleanup.
func (i *Impl) withRollbackCertificateOperation(ctx context.Context, kubeContext, namespace string, target *releasev1.Release, run func(context.Context) error) error {
	mode, err := servedAuthzMode(target)
	if err != nil {
		return err
	}
	if mode != authz.ModeOff {
		objects, err := manifestObjects(target.Manifest)
		if err != nil {
			return err
		}
		if objects.legacyUCPCertificate() {
			return i.withCertificateOffOperation(ctx, kubeContext, namespace, authz.ModeOff, func(ctx context.Context) error {
				if _, ok := ctx.Value(certificateOffOperationKey{}).(*certificateOffOperation); !ok {
					return errors.New("historical rollback requires an existing namespace and operation Lease")
				}
				return run(ctx)
			})
		}
	}
	return i.withCertificateOffOperation(ctx, kubeContext, namespace, mode, run)
}

// deployedAuthzMode returns the mode in which the newest revision of history serves UCP's API server, which is the
// release Helm rolls back from, or authz.ModeOff when history is empty. It returns "" when that revision is not
// deployed: a failed or interrupted upgrade may have changed UCP only partly, so the cluster, not history, shows which
// certificate UCP serves.
func deployedAuthzMode(history []*releasev1.Release) (authz.Mode, error) {
	latest := latestRevision(history)
	if latest == nil {
		return authz.ModeOff, nil
	}
	if latest.Info == nil || latest.Info.Status != releasecommon.StatusDeployed {
		return "", nil
	}
	return servedAuthzMode(latest)
}

// releaseDeployedAuthzMode is deployedAuthzMode reading only the ucp-cert of the newest revision in releaseNamespace,
// as releaseServedAuthzMode does, so a same-name object of another namespace does not decide the mode rad rolls back
// from.
func releaseDeployedAuthzMode(history []*releasev1.Release, releaseNamespace string) (authz.Mode, error) {
	latest := latestRevision(history)
	if latest == nil || latest.Info == nil || latest.Info.Status != releasecommon.StatusDeployed {
		return deployedAuthzMode(history)
	}
	return releaseServedAuthzMode(latest, releaseNamespace)
}

// servedAuthzMode returns the mode in which rel serves UCP's API server. Its values, merged over the values.yaml of its
// chart, select the mode only in a chart that implements authorization, whose manifest has the cert-manager Certificate
// ucp-cert with authorization on. A chart that accepts the values without implementing them, such as v0.62.0, renders
// the Helm-generated Secret ucp-cert of authorization off whatever they say. A manifest has the same kind of ucp-cert
// as a rollback to rel renders, because the chart selects it from values alone, so the kind decides between on and
// off, as servingAuthzMode describes.
//
// It reads the kind before the values: a chart that ignores the values may have stored a combination that a chart
// implementing them rejects, such as global.rbac.enabled and global.rbac.dryRun both true, and its Secret ucp-cert
// still decides that it serves with authorization off.
func servedAuthzMode(rel *releasev1.Release) (authz.Mode, error) {
	kind, err := ucpServingCertificateKind(rel.Manifest)
	if err != nil {
		return "", fmt.Errorf("failed to read the manifest of revision %d: %w", rel.Version, err)
	}
	return servedAuthzModeOfKind(rel, kind)
}

// releaseServedAuthzMode is servedAuthzMode reading only the ucp-cert of rel in releaseNamespace, as
// releaseUCPServingCertificateKind does, so a same-name object of another namespace in rel does not decide the mode.
func releaseServedAuthzMode(rel *releasev1.Release, releaseNamespace string) (authz.Mode, error) {
	objects, err := renderedObjects(rel.Manifest, releaseNamespace)
	if err != nil {
		return "", fmt.Errorf("failed to read the manifest of revision %d: %w", rel.Version, err)
	}
	return servedAuthzModeOfKind(rel, releaseUCPServingCertificateKind(objects))
}

// servedAuthzModeOfKind returns the mode in which rel, whose ucp-cert has kind, serves UCP's API server.
func servedAuthzModeOfKind(rel *releasev1.Release, kind string) (authz.Mode, error) {
	if kind == "Secret" {
		return authz.ModeOff, nil
	}
	var chartDefaults map[string]any
	if rel.Chart != nil {
		chartDefaults = rel.Chart.Values
	}
	mode, err := resolveAuthzMode(chartDefaults, rel.Config, nil)
	if err != nil {
		return "", err
	}
	return servingAuthzMode(kind, mode), nil
}

// manifestObjectSet holds the objects of a manifest by API group, kind and name.
type manifestObjectSet map[string]bool

func (s manifestObjectSet) legacyUCPCertificate() bool {
	return s[manifestObjectKey("cert-manager.io", "CertificateTarget/"+ucpAPIServerCertificateName, "ucp-mtls")]
}

func manifestObjectKey(group, kind, name string) string {
	return group + "/" + kind + "/" + name
}

// namespacedSecretKey keys a Secret the manifest declares, directly or as the secretName of a Certificate, by the
// namespace of the declaring object, which is "" when the manifest omits it.
func namespacedSecretKey(kind, namespace, name string) string {
	return manifestObjectKey("", kind, namespace+"/"+name)
}

// declaresSecret reports whether the set declares Secret name in namespace, the release namespace, either directly or
// through a Certificate that writes it. An object without a namespace is applied in the release namespace.
func (s manifestObjectSet) declaresSecret(namespace, name string) bool {
	for _, ns := range []string{"", namespace} {
		if s[namespacedSecretKey("Secret", ns, name)] || s[namespacedSecretKey("IssuedSecret", ns, name)] {
			return true
		}
	}
	return false
}

// has reports whether the set holds object, the object of ucpAPIServerCAStageObjects with that name.
func (s manifestObjectSet) has(object stageInventoryObject) bool {
	return s[manifestObjectKey(object.resource.Group, object.kind, object.name)]
}

// manifestObjects returns the objects of manifest.
func manifestObjects(manifest string) (manifestObjectSet, error) {
	objects := manifestObjectSet{}
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var document map[string]any
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			return objects, nil
		}
		if err != nil {
			return nil, err
		}
		if document == nil {
			continue
		}
		object := &unstructured.Unstructured{Object: document}
		objects[manifestObjectKey(object.GroupVersionKind().Group, object.GetKind(), object.GetName())] = true
		if object.GroupVersionKind().Group == "" && object.GetKind() == "Secret" {
			objects[namespacedSecretKey("Secret", object.GetNamespace(), object.GetName())] = true
		}
		if object.GroupVersionKind().Group == "cert-manager.io" && object.GetKind() == "Certificate" {
			name, _, err := unstructured.NestedString(document, "spec", "secretName")
			if err != nil {
				return nil, err
			}
			if name != "" {
				objects[namespacedSecretKey("IssuedSecret", object.GetNamespace(), name)] = true
				objects[manifestObjectKey("cert-manager.io", "CertificateTarget/"+object.GetName(), name)] = true
			}
		}
	}
}

// ucpServingCertificateKind returns the kind of the ucp-cert object in manifest: Certificate with authorization on,
// Secret with it off, or "" when manifest has neither.
func ucpServingCertificateKind(manifest string) (string, error) {
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var document map[string]any
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		object := &unstructured.Unstructured{Object: document}
		if document == nil || object.GetName() != ucpAPIServerCertificateName {
			continue
		}
		switch {
		case object.GetAPIVersion() == "cert-manager.io/v1" && object.GetKind() == "Certificate":
			return "Certificate", nil
		case object.GetAPIVersion() == "v1" && object.GetKind() == "Secret":
			return "Secret", nil
		}
	}
}

// releaseUCPServingCertificateKind returns the kind of the ucp-cert object that objects, as renderedObjects returns them,
// declare in the release namespace, as ucpServingCertificateKind returns it.
func releaseUCPServingCertificateKind(objects map[string]*unstructured.Unstructured) string {
	if object := objects[manifestObjectKey("cert-manager.io", "Certificate", ucpAPIServerCertificateName)]; object != nil && object.GetAPIVersion() == "cert-manager.io/v1" {
		return "Certificate"
	}
	if object := objects[manifestObjectKey("", "Secret", ucpAPIServerCertificateName)]; object != nil && object.GetAPIVersion() == "v1" {
		return "Secret"
	}
	return ""
}

const ucpAPIServiceNoCABundle = "it has no CA bundle"

// ucpAPIServiceProblem describes why the UCP APIService is not usable yet, or returns "" when it has a CA bundle and
// is Available.
func ucpAPIServiceProblem(ctx context.Context, client dynamic.Interface, namespace string, selected []*x509.Certificate) (string, error) {
	apiService, err := client.Resource(apiServicesResource).Get(ctx, ucpAPIServiceName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "it does not exist", nil
	}
	if err != nil {
		return "", err
	}
	caBundle, _, _ := unstructured.NestedString(apiService.Object, "spec", "caBundle")
	if selected != nil {
		if problem := foreignUCPAPIServiceProblem(apiService, namespace, radiusReleaseName); problem != "" {
			return problem, nil
		}
		if problem := ucpAPIServiceContractProblem(apiService, namespace); problem != "" {
			return problem, nil
		}
		data, err := base64.StdEncoding.DecodeString(caBundle)
		if err != nil {
			return "its CA bundle is not valid base64", nil
		}
		live, err := parseCertificateBundlePEM(data)
		if err != nil || !containsCertificates(live, selected) || !containsCertificates(selected, live) {
			return "its CA bundle does not match the selected CA", nil
		}
	} else if caBundle == "" {
		return ucpAPIServiceNoCABundle, nil
	}

	available, found := condition(apiService, "Available")
	if !found {
		return "the Kubernetes API server has not reported whether it is Available", nil
	}
	if available.status != "True" {
		return fmt.Sprintf("it is not Available (%s: %s)", available.reason, available.message), nil
	}
	return "", nil
}

// ucpAPIServiceDiagnostics tells the user where to look when the UCP APIService does not become usable.
func ucpAPIServiceDiagnostics(kubeContext, radiusNamespace string, noCABundle bool) string {
	if !noCABundle {
		return fmt.Sprintf("Check that the ucp pods are ready and that the API server can reach Service ucp in namespace %s, for example with %s",
			radiusNamespace, kubectlCommand(kubeContext, "", "get apiservice "+ucpAPIServiceName+" -o yaml"))
	}

	// The Secret also holds the CA's private key, so the suggested commands read only the Certificate's status and
	// the public ca.crt.
	return fmt.Sprintf("cert-manager's cainjector copies ca.crt of Secret %s/%s into the APIService. Check that cert-manager issued the CA with %s and that the Secret has a ca.crt with %s, and find the cainjector to check its logs with %s",
		radiusNamespace, ucpAPIServerCASecretName,
		kubectlCommand(kubeContext, radiusNamespace, "describe certificate "+ucpAPIServerCASecretName),
		kubectlCommand(kubeContext, radiusNamespace, "get secret "+ucpAPIServerCASecretName+` -o jsonpath='{.data.ca\.crt}'`),
		kubectlCommand(kubeContext, "", "get pods -A -l app.kubernetes.io/component=cainjector"))
}

type objectCondition struct {
	status, reason, message string
}

// condition returns the status condition of conditionType of object.
func condition(object *unstructured.Unstructured, conditionType string) (objectCondition, bool) {
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
	for _, item := range conditions {
		c, ok := item.(map[string]any)
		if !ok || c["type"] != conditionType {
			continue
		}
		status, _ := c["status"].(string)
		reason, _ := c["reason"].(string)
		message, _ := c["message"].(string)
		return objectCondition{status: status, reason: reason, message: message}, true
	}
	return objectCondition{}, false
}

// ucpAPIServerUnchecked is the problem pollUCPAPIServer reports when no check finished before the wait ended.
const ucpAPIServerUnchecked = "rad could not finish a check before the wait ended"

// ucpWaitTimedOut reports whether err, the error of a wait for UCP's API server under ctx, means that the wait ran out of
// time. wait.Interrupted is also true for context.Canceled, so a command that was cancelled or whose own deadline passed
// returns that error rather than one that blames UCP.
func ucpWaitTimedOut(ctx context.Context, err error) bool {
	return ctx.Err() == nil && wait.Interrupted(err)
}

// pollUCPAPIServer calls check every ucpAPIServicePollInterval until it reports no problem, an error, or
// ucpAPIServiceTimeout passes. It returns the problem of the last check that finished, or ucpAPIServerUnchecked if
// none did, with the error of the wait, which ucpWaitTimedOut reports for the timeout. A check that fails because the
// wait ended reports nothing about Radius, so it does not replace the problem of the check before it.
func pollUCPAPIServer(ctx context.Context, check func(context.Context) (string, error)) (string, error) {
	problem := ucpAPIServerUnchecked
	err := wait.PollUntilContextTimeout(ctx, ucpAPIServicePollInterval, ucpAPIServiceTimeout, true, func(ctx context.Context) (bool, error) {
		p, err := check(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, err
		}
		problem = p
		return p == "", nil
	})
	return problem, err
}

func (i *Impl) checkBeforeCertificateDependencies(ctx context.Context, options ClusterOptions, kubeContext string, history []*releasev1.Release, target *certificateTarget) error {
	if target.mode == authz.ModeOff {
		return i.clearAggregationInjection(ctx, kubeContext, options.Radius.Namespace, options.Radius.ReleaseName)
	}
	return i.checkCertificateTransition(ctx, options, kubeContext, history, target)
}

// checkCertificateTransition is the read-only certificate transition policy for a target with authorization on, which
// both the upgrade and its standalone preflight apply to the same history.
func (i *Impl) checkCertificateTransition(ctx context.Context, options ClusterOptions, kubeContext string, history []*releasev1.Release, target *certificateTarget) error {
	if target.Mode != "selfSigned" {
		// checkSteadyBYOTarget checks the live APIService and rendered trust against the steady revision.
		steady, err := checkSteadyBYOCertificates(history, target.Values, options.Radius.Namespace)
		if err != nil {
			return err
		}
		target.steady = steady
		return nil
	}
	off, err := reenablesFromOff(history)
	if err != nil {
		return err
	}
	if off {
		// The APIService may still trust the Off CA, so the steady aggregation source check does not apply. Staging
		// moves UCP to the retained CA before Helm applies.
		return i.checkReenableFromOff(ctx, kubeContext, options.Radius.Namespace)
	}
	kube, dynamicClient, err := i.ucpAPIServerTrustClients(kubeContext)
	if err != nil {
		return fmt.Errorf("%w: %w", errCertificateObserverUnavailable, err)
	}
	// An expired signer that staging may renew with its key is not valid trust;
	// staging still requires a currently valid CA before Helm applies.
	renewal, err := expiredUCPAPIServerSignerRenewal(ctx, kubeContext, kube, dynamicClient, options.Radius.Namespace, options.Radius.ReleaseName)
	if err == nil && renewal != nil {
		return nil
	}
	return checkCurrentAggregationSource(ctx, kube, dynamicClient, options.Radius.Namespace, options.Radius.ReleaseName)
}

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
		return i.reconcileUCPOffAPIServerTrust(ctx, kubeContext, radiusNamespace, declared, fresh)
	}
	// A BYO chart owns its public injection source. Do not reconcile it to a self-signed signer.
	if declared[manifestObjectKey("", "Secret", ucpAPIServerTrustSecretName)] && !declared[manifestObjectKey("cert-manager.io", "Certificate", ucpAPIServerCASecretName)] {
		source, err := renderedSecret(applied.Manifest, ucpAPIServerTrustSecretName)
		if err != nil {
			return fmt.Errorf("read applied BYO trust source: %w", err)
		}
		if source == nil || (source.Namespace != "" && source.Namespace != radiusNamespace) {
			return fmt.Errorf("missing applied BYO trust source in %s", radiusNamespace)
		}
		selected, err := parseCertificateBundlePEM(source.Data[caCertificateKey])
		if err != nil {
			return fmt.Errorf("invalid applied BYO trust source: %w", err)
		}
		return i.waitForAvailableUCPAPIService(ctx, kubeContext, radiusNamespace, selected)
	}
	if err := i.reconcileUCPAPIServerTrust(ctx, kubeContext, radiusNamespace, fresh); err != nil {
		return err
	}
	return i.waitForAvailableUCPAPIService(ctx, kubeContext, radiusNamespace, nil)
}

// waitForAppliedUCPAPIService waits for the UCP APIService after Helm applied rel, in the mode in which rel serves UCP's
// API server, as servedAuthzMode decides from its manifest rather than from its values: a chart that accepts the
// values of authorization without implementing them serves the certificate of authorization off.
func (i *Impl) waitForAppliedUCPAPIService(ctx context.Context, kubeContext, radiusNamespace string, rel *releasev1.Release) error {
	mode, err := servedAuthzMode(rel)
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
	mode, err := resolveAuthzMode(chartDefaults, storedValues, userValues)
	if err != nil {
		return err
	}
	if applied != nil {
		kind, err := ucpServingCertificateKind(applied.Manifest)
		if err != nil {
			return fmt.Errorf("failed to read the manifest of revision %d: %w", applied.Version, err)
		}
		mode = servingAuthzMode(kind, mode)
	}
	return i.waitForUCPAPIService(ctx, kubeContext, radiusNamespace, mode, applied, applied != nil && applied.Version == 1)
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
		return deployedAuthzMode(history)
	}
	values := resolveEffectiveChartValues(chartDefaults, storedValues, userValues)
	if mode != authz.ModeOff && byoCertificateMode(values) != "" {
		var history []*releasev1.Release
		if upgrade {
			history, err = i.radiusReleaseHistory(helmConf, options.Radius.ReleaseName)
			if err != nil {
				return err
			}
		}
		steady, err := checkSteadyBYOCertificates(history, values)
		if err != nil {
			return err
		}
		if err := i.checkBYOUCPAPIService(ctx, kubeContext, options.Radius.Namespace, options.Radius.ReleaseName); err != nil {
			return err
		}
		return checkRenderedBYO(ctx, render, steady, options.Radius.Namespace)
	}
	return i.stageUCPAPIServerCA(ctx, kubeContext, options.Radius.Namespace, options.Radius.ReleaseName, deployed, mode, render)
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
// Equivalent PEM encodings of the same certificates are allowed.
func checkRenderedBYO(ctx context.Context, render renderRadiusManifest, steady *releasev1.Release, radiusNamespace string) error {
	manifest, ok, err := render(ctx)
	if err != nil || !ok {
		return err
	}
	kind, err := ucpServingCertificateKind(manifest)
	if err != nil {
		return err
	}
	objects, err := manifestObjects(manifest)
	if err != nil {
		return err
	}
	if kind != "Certificate" || !objects[manifestObjectKey("", "Secret", ucpAPIServerTrustSecretName)] || objects[manifestObjectKey("cert-manager.io", "Certificate", ucpAPIServerCASecretName)] {
		return fmt.Errorf("selected chart does not render BYO UCP serving and public aggregation trust; use the certificate lifecycle")
	}
	target, err := renderedObjects(manifest)
	if err != nil {
		return err
	}
	previous, err := renderedObjects(steady.Manifest)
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
	if configMap := target[manifestObjectKey("", "ConfigMap", "radius-mtls-ca")]; configMap != nil && !sameCAs(configMap, false, "data", caCertificateKey) {
		return changed
	}
	apiService := target[manifestObjectKey("apiregistration.k8s.io", "APIService", ucpAPIServiceName)]
	if apiService == nil || !sameCAs(apiService, true, "spec", "caBundle") ||
		apiService.GetAnnotations()[injectCAFromSecretAnnotation] != ucpAPIServerTrustSource(radiusNamespace) ||
		foreignUCPAPIServiceRoute(apiService, radiusNamespace) {
		return changed
	}
	ucpCert := manifestObjectKey("cert-manager.io", "Certificate", ucpAPIServerCertificateName)
	if previous[ucpCert] == nil || !sameCertManagerIssuers(previous, target) {
		return changed
	}
	return nil
}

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
	receivers := []string{"ucp", "applications-rp", "dynamic-rp", "bicep-de"}
	receiver, ok := strings.CutSuffix(object.GetName(), "-spiffe")
	if object.GetKind() != "Certificate" || !ok || !slices.Contains(receivers, receiver) {
		return false
	}
	matched := false
	for _, existing := range receivers {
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

// renderedObjects returns the objects of manifest by manifestObjectKey.
func renderedObjects(manifest string) (map[string]*unstructured.Unstructured, error) {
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
		objects[manifestObjectKey(object.GroupVersionKind().Group, object.GetKind(), object.GetName())] = object
	}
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

// foreignUCPAPIServiceRoute reports whether apiService routes anywhere but Service ucp in radiusNamespace.
func foreignUCPAPIServiceRoute(apiService *unstructured.Unstructured, radiusNamespace string) bool {
	namespace, _, _ := unstructured.NestedString(apiService.Object, "spec", "service", "namespace")
	name, _, _ := unstructured.NestedString(apiService.Object, "spec", "service", "name")
	return namespace != radiusNamespace || name != "ucp"
}

// Self-signed staging cannot prepare a BYO signer or replace its public trust pin.
// It returns the deployed revision whose public trust and issuer the action must keep.
func checkSteadyBYOCertificates(history []*releasev1.Release, target map[string]any) (*releasev1.Release, error) {
	refuse := fmt.Errorf("selecting global.rbac.certificates.mode=%s requires the certificate lifecycle to stage the selected issuer and public trust; Helm has not changed Radius", byoCertificateMode(target))
	latest := latestRevision(history)
	if latest == nil || latest.Info == nil || latest.Info.Status.IsPending() {
		return nil, refuse
	}
	deployed := lastDeployedRevision(history)
	if deployed == nil || deployed.Chart == nil {
		return nil, refuse
	}
	mode, err := servedAuthzMode(deployed)
	if err != nil {
		return nil, err
	}
	previous := resolveEffectiveChartValues(deployed.Chart.Values, nil, deployed.Config)
	certificates := nestedValue(previous, "global", "rbac", "certificates")
	if mode == authz.ModeOff || !reflect.DeepEqual(certificates, nestedValue(target, "global", "rbac", "certificates")) {
		return nil, refuse
	}
	source, err := renderedSecret(deployed.Manifest, ucpAPIServerTrustSecretName)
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
		if !reflect.DeepEqual(certificates, nestedValue(values, "global", "rbac", "certificates")) {
			return nil, refuse
		}
		attempted, err := renderedSecret(revision.Manifest, ucpAPIServerTrustSecretName)
		if err != nil {
			return nil, err
		}
		if attempted == nil || !reflect.DeepEqual(source.Data, attempted.Data) {
			return nil, refuse
		}
		if deployedObjects == nil {
			if deployedObjects, err = renderedObjects(deployed.Manifest); err != nil {
				return nil, fmt.Errorf("failed to read the manifest of revision %d: %w", deployed.Version, err)
			}
		}
		attemptedObjects, err := renderedObjects(revision.Manifest)
		if err != nil {
			return nil, fmt.Errorf("failed to read the manifest of revision %d: %w", revision.Version, err)
		}
		if !sameAPIServiceTrust(deployedObjects, attemptedObjects) || !sameCertManagerIssuers(deployedObjects, attemptedObjects) {
			return nil, refuse
		}
	}
	return deployed, nil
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

// waitForRolledBackUCPAPIService waits for the UCP APIService after rad rolls Radius back to revision of history, in the
// mode in which that revision serves UCP's API server.
func (i *Impl) waitForRolledBackUCPAPIService(ctx context.Context, kubeContext, radiusNamespace string, history []*releasev1.Release, revision int) error {
	target := releaseRevision(history, revision)
	if target == nil {
		return nil
	}
	return i.waitForAppliedUCPAPIService(ctx, kubeContext, radiusNamespace, target)
}

// stageRolledBackUCPAPIServerCA stages UCP's API server certificate for revision of history before rad rolls Radius
// back to it, from what that rollback renders. When that revision serves UCP with authorization on, it first checks
// that cert-manager can issue and inject radius-apiserver-ca, as an install or upgrade does.
func (i *Impl) stageRolledBackUCPAPIServerCA(ctx context.Context, kubeContext, radiusNamespace string, history []*releasev1.Release, revision int) error {
	target := releaseRevision(history, revision)
	if target == nil {
		return nil
	}
	// A chart that renders the Helm-generated Secret ucp-cert ignores the authorization values, so the target serves
	// with authorization off whatever they say. Classify it before validating values it may have stored.
	kind, err := ucpServingCertificateKind(target.Manifest)
	if err != nil {
		return fmt.Errorf("failed to read the manifest of revision %d: %w", target.Version, err)
	}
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
	if mode != authz.ModeOff {
		values := resolveEffectiveChartValues(target.Chart.Values, nil, target.Config)
		byo := byoCertificateMode(values) != ""
		var steady *releasev1.Release
		if byo {
			if steady, err = checkSteadyBYOCertificates(history, values); err != nil {
				return err
			}
		}
		if err := i.checkInstalledCertManagerReady(ctx, kubeContext, radiusNamespace); err != nil {
			return err
		}
		if byo {
			if err := i.checkBYOUCPAPIService(ctx, kubeContext, radiusNamespace, radiusReleaseName); err != nil {
				return err
			}
			return checkRenderedBYO(ctx, i.renderRadiusRollback(kubeContext, radiusNamespace, history, revision), steady, radiusNamespace)
		}
	}
	deployed := func() (authz.Mode, error) { return deployedAuthzMode(history) }
	return i.stageUCPAPIServerCA(ctx, kubeContext, radiusNamespace, radiusReleaseName, deployed, mode, i.renderRadiusRollback(kubeContext, radiusNamespace, history, revision))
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

func manifestObjectKey(group, kind, name string) string {
	return group + "/" + kind + "/" + name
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
		name, _, _ := unstructured.NestedString(apiService.Object, "spec", "service", "name")
		port, found, err := unstructured.NestedInt64(apiService.Object, "spec", "service", "port")
		if name != "ucp" || err != nil || (found && port != 443) {
			return "it does not route to the UCP Service on its aggregation port", nil
		}
		a := apiService.GetAnnotations()
		if a[injectCAFromSecretAnnotation] != ucpAPIServerTrustSource(namespace) || a["cert-manager.io/inject-ca-from"] != "" || a["cert-manager.io/inject-apiserver-ca"] == "true" {
			return "its injection source is not exclusively the selected BYO trust Secret", nil
		}
		skip, _, err := unstructured.NestedBool(apiService.Object, "spec", "insecureSkipTLSVerify")
		if skip || err != nil {
			return "it does not verify UCP against the selected CA", nil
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

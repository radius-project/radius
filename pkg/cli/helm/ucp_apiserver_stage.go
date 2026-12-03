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
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	helm "helm.sh/helm/v4/pkg/action"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/cli/output"
)

var (
	certManagerCertificatesResource = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}
	certManagerIssuersResource      = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "issuers"}
)

const (
	// radiusBootstrapIssuerName is the chart's self-signed Issuer, which signs the Radius CAs.
	radiusBootstrapIssuerName = "radius-selfsigned-bootstrap"
	// radiusAPIServerIssuerName is the chart's Issuer that signs UCP's aggregated API server certificate from
	// radius-apiserver-ca.
	radiusAPIServerIssuerName = "radius-apiserver-issuer"
)

// ucpAPIServerCAStageObjects are the objects of the chart that cert-manager needs to issue radius-apiserver-ca, in
// the order rad applies them: the self-signed Issuer, the CA Certificate, and the Issuer that signs ucp-cert from it.
var ucpAPIServerCAStageObjects = []stageInventoryObject{
	{kind: "Issuer", name: radiusBootstrapIssuerName, resource: certManagerIssuersResource},
	{kind: "Certificate", name: ucpAPIServerCASecretName, resource: certManagerCertificatesResource},
	{kind: "Issuer", name: radiusAPIServerIssuerName, resource: certManagerIssuersResource},
}

// stageInventoryObject is an object that rad may stage before Helm adopts it into the Radius release.
type stageInventoryObject struct {
	kind     string
	name     string
	resource schema.GroupVersionResource
}

// renderRadiusManifest returns the manifest of the Radius release that the next Helm call applies. ok is false when
// that call does not change the release, so there is nothing to stage.
type renderRadiusManifest func(ctx context.Context) (manifest string, ok bool, err error)

// renderedHooks receives the manifests of the Helm hooks that the rendered action runs. Helm keeps hooks out of the
// release manifest, so trust checks never see them; only callers that inspect workloads ask for them.
type renderedHooks struct{ manifest string }

type renderedHooksKey struct{}

// withRenderedHooks returns a context whose renders record the hooks of the action they render in the returned value.
func withRenderedHooks(ctx context.Context) (context.Context, *renderedHooks) {
	hooks := &renderedHooks{}
	return context.WithValue(ctx, renderedHooksKey{}, hooks), hooks
}

func recordRenderedHooks(ctx context.Context, manifest string) {
	if hooks, ok := ctx.Value(renderedHooksKey{}).(*renderedHooks); ok {
		hooks.manifest = manifest
	}
}

// actionHookManifests joins the manifests of the hooks of rel that Helm runs for event, unless hooks are disabled.
func actionHookManifests(rel *releasev1.Release, disableHooks bool, events ...releasev1.HookEvent) string {
	if rel == nil || disableHooks {
		return ""
	}
	var manifests []string
	for _, hook := range rel.Hooks {
		if hook != nil && slices.ContainsFunc(hook.Events, func(event releasev1.HookEvent) bool { return slices.Contains(events, event) }) {
			manifests = append(manifests, hook.Manifest)
		}
	}
	return strings.Join(manifests, "\n---\n")
}

// renderOnce returns a renderRadiusManifest that calls render at most once and then returns its first result.
func renderOnce(render renderRadiusManifest) renderRadiusManifest {
	var done bool
	var manifest, hooks string
	var ok bool
	var err error
	return func(ctx context.Context) (string, bool, error) {
		if !done {
			renderCtx, recorded := withRenderedHooks(ctx)
			manifest, ok, err = render(renderCtx)
			hooks = recorded.manifest
			done = true
		}
		recordRenderedHooks(ctx, hooks)
		return manifest, ok, err
	}
}

// stageUCPAPIServerCA makes the Kubernetes API server trust both the CA that the running UCP pods serve, such as the
// Helm-generated ucp-ca, and radius-apiserver-ca before Helm reissues ucp-cert from radius-apiserver-issuer.
//
// Helm creates radius-apiserver-ca and reissues ucp-cert in the same call, and UCP reloads its certificate within
// seconds, so the API server would reject UCP until rad trusted the new CA after Helm returned. Instead, rad writes
// the earlier CAs to the trust Secret and points the inject-ca-from-secret annotation of the APIService at it together with the caBundle, so a
// cainjector that replaces the caBundle keeps the earlier CAs, applies the radius-apiserver-ca chain with the metadata Helm needs to adopt it into the
// release, waits for cert-manager to issue the CA, and writes the earlier CAs and the new one to the trust Secret and the APIService
// caBundle. The chart then renders the APIService from the trust Secret, and reconcileUCPAPIServerTrust removes the
// earlier CAs after Helm once UCP serves the new certificate.
//
// The APIService is cluster-scoped, so before it writes anything rad requires that the Radius release owns it and that
// it routes to UCP in radiusNamespace (see releaseUCPAPIService).
//
// When the APIService does not exist, as on a fresh install, it only checks a retained ucp-apiserver-tls, as
// checkRetainedUCPAPIServerTLS describes. When the APIService caBundle already holds only the key of
// radius-apiserver-ca, it only deletes an active trust Secret that rad owns, refuses a ucp-apiserver-tls the release
// does not own and deletes one that CA did not issue. When manifest has no radius-apiserver-ca Certificate, as in charts before it, it
// only records the CAs of the live caBundle in the trust Secret. If cert-manager does not issue the CA in time, it
// returns an error before Helm changes anything; running the command again resumes. When authorization will be off,
// or the rendered chart serves UCP from the Secret ucp-cert of authorization off whatever its values say, as charts
// before radius-apiserver-ca do, and the deployed release, in the mode deployed returns, has it on, or deployed returns
// "" because history does not show which certificate UCP serves, it stages the certificate of that release instead,
// as stageUCPOffCertificate describes; when UCP already serves that certificate, that stage writes nothing.
func (i *Impl) stageUCPAPIServerCA(ctx context.Context, kubeContext, radiusNamespace, releaseName string, deployed func() (authz.Mode, error), mode authz.Mode, render renderRadiusManifest) error {
	render = renderOnce(render)
	stageOff := func() error {
		current, err := deployed()
		if err != nil {
			return err
		}
		// With authorization off in the deployed release too, UCP already serves the certificate of the off chart.
		if current == authz.ModeOff {
			return nil
		}
		return i.stageUCPOffCertificate(ctx, kubeContext, radiusNamespace, releaseName, render)
	}
	if mode == authz.ModeOff {
		return stageOff()
	}
	kubeClient, dynamicClient, err := i.ucpAPIServerTrustClients(kubeContext)
	if err != nil {
		return err
	}
	current, _, _, err := readUCPAPIServerCA(ctx, kubeClient, radiusNamespace, releaseName)
	if err != nil {
		return err
	}
	// An expired signer can prove continuity, but cannot be used as a current CA.
	identity := current
	var identityProblem string
	if current == nil {
		signer, _, problem, err := readUCPAPIServerSigner(ctx, kubeClient, radiusNamespace, releaseName)
		if err != nil {
			return err
		}
		identity = signer
		identityProblem = problem
		retained, err := retainedUCPAPIServerTrust(ctx, kubeClient, radiusNamespace, releaseName)
		if err != nil {
			return err
		}
		if retained != nil {
			if signer == nil {
				return fmt.Errorf("retained selfSigned aggregation trust Secret %s/%s exists without a usable %s signer: %s. Restore the original signer from its backup with %s. For an intentional fresh install, first verify the previous release is removed and explicitly discard its historical pin with %s as certificate lifecycle cleanup. Helm has not changed Radius",
					radiusNamespace, ucpAPIServerTrustSecretName, ucpAPIServerCASecretName, problem,
					kubectlCommand(kubeContext, radiusNamespace, "apply -f radius-apiserver-ca-backup.yaml"),
					kubectlCommand(kubeContext, radiusNamespace, "delete secret "+ucpAPIServerTrustSecretName))
			}
		}
	}

	apiService, err := releaseUCPAPIService(ctx, kubeContext, dynamicClient, radiusNamespace, releaseName)
	if err != nil {
		return err
	}
	if apiService == nil {
		// Nothing to stage trust for, but an uninstall can leave ucp-apiserver-tls behind, which cert-manager would
		// keep for the new Certificate ucp-cert.
		return checkRetainedUCPAPIServerTLS(ctx, kubeContext, kubeClient, radiusNamespace, render)
	}

	if err := validateUCPAPIServerAPIAnchors(identity, apiService); err != nil {
		if identity == nil && identityProblem != "" {
			return fmt.Errorf("%w: %s", err, identityProblem)
		}
		return err
	}
	manifest, ok, err := render(ctx)
	if err != nil {
		return fmt.Errorf("failed to render the Radius chart to stage %s: %w", ucpAPIServerCASecretName, err)
	}
	if !ok {
		return nil
	}
	kind, err := ucpServingCertificateKind(manifest)
	if err != nil {
		return fmt.Errorf("failed to read the rendered Radius chart: %w", err)
	}
	if kind == "Secret" {
		return stageOff()
	}
	live, err := apiServiceCACertificates(apiService)
	if err != nil {
		return err
	}
	if len(live) == 0 {
		return nil
	}
	// cert-manager would issue the staged Certificate into a Secret of that name that another owner created, and the
	// chart refuses to trust one that the release does not own, so stop before writing anything.
	if err := refuseForeignUCPAPIServerCA(ctx, kubeContext, kubeClient, radiusNamespace); err != nil {
		return err
	}
	// Decide from what the API server trusts, not from the inject-ca-from-secret annotation: Helm's switch to
	// authorization off keeps the annotation rad set, and a run that stopped before ReconcileUCPOffAPIServerTrust, or an
	// older rad, leaves it while UCP serves a ucp-ca certificate again.
	if current != nil && onlyKey(live, current) {
		// The chart renders the APIService from an active trust Secret rather than from radius-apiserver-ca, so one
		// that an interrupted uninstall or a failed install left behind would make Helm trust only its earlier CAs.
		_, trust, err := readUCPAPIServerTrust(ctx, kubeClient, radiusNamespace)
		if err != nil {
			return err
		}
		if trust != nil && activeUCPAPIServerTrust(trust, radiusNamespace) {
			if err := i.deleteOwnedUCPAPIServerTrust(ctx, kubeContext, kubeClient, radiusNamespace); err != nil {
				return err
			}
			// deleteOwnedUCPAPIServerTrust only warns when the Secret changed under it, and a delete that a finalizer
			// holds leaves it in place, so check that the chart can no longer render the APIService from it.
			_, trust, err = readUCPAPIServerTrust(ctx, kubeClient, radiusNamespace)
			if err != nil {
				return err
			}
			if trust != nil && activeUCPAPIServerTrust(trust, radiusNamespace) {
				return fmt.Errorf("Secret %s/%s still exists with annotation %s=true, so the chart would make the API server trust only its earlier CAs instead of the CA UCP serves. "+
					"Helm has not changed Radius. Run the command again once %s shows the Secret is gone",
					radiusNamespace, ucpAPIServerTrustSecretName, allowDirectInjectionAnnotation,
					kubectlCommand(kubeContext, radiusNamespace, "get secret "+ucpAPIServerTrustSecretName))
			}
		}
		servingTLS, err := releaseUCPAPIServerTLS(ctx, kubeContext, kubeClient, radiusNamespace)
		if err != nil {
			return err
		}
		return deleteStaleUCPAPIServerTLS(ctx, kubeContext, kubeClient, radiusNamespace, servingTLS, current)
	}
	// cert-manager keeps a ucp-apiserver-tls whose leaf still matches Certificate ucp-cert, without checking which CA
	// signed it, so UCP would serve it once Helm applies ucp-cert.
	servingTLS, err := releaseUCPAPIServerTLS(ctx, kubeContext, kubeClient, radiusNamespace)
	if err != nil {
		return err
	}

	objects, err := ucpAPIServerCAStage(manifest)
	if err != nil {
		return fmt.Errorf("failed to read the rendered Radius chart: %w", err)
	}

	// Same-key renewal needs no overlap or trust writes. Preserve a permanent pin
	// and the APIService's existing anchors until the normal post-Helm reconciliation.
	renewal := current == nil && identity != nil && onlyKey(live, identity)
	var trusted []*x509.Certificate
	if !renewal {
		var trust *corev1.Secret
		trusted, trust, err = readUCPAPIServerTrust(ctx, kubeClient, radiusNamespace)
		if err != nil {
			return err
		}
		if trust != nil && !ownsUCPAPIServerTrust(trust, radiusNamespace) {
			return overlapTrustError(trust, kubeContext, radiusNamespace, ucpAPIServerCASecretName)
		}
		trusted = unionCertificates(trusted, live)
		if _, err := writeUCPAPIServerTrust(ctx, kubeClient, radiusNamespace, trusted); err != nil {
			return err
		}
	}
	if len(objects) == 0 {
		return nil
	}
	output.LogInfo("Creating %s before UCP moves to it...", ucpAPIServerCASecretName)
	// An inject-ca-from-secret annotation left on radius-apiserver-ca, by an earlier switch to authorization off, makes
	// a cainjector that replaces the caBundle drop the current CA of UCP as soon as cert-manager issues
	// radius-apiserver-ca. Point the annotation at the trust Secret before the issuers exist.
	if !renewal {
		if err := trustUCPAPIServerCAs(ctx, kubeContext, dynamicClient, apiService.GetUID(), radiusNamespace, releaseName, trusted, "the current CA of UCP"); err != nil {
			return err
		}
	}

	for _, object := range objects {
		if err := applyHelmOwnedObject(ctx, kubeContext, dynamicClient, object.resource, object.object, releaseName, radiusNamespace); err != nil {
			return err
		}
	}

	var ca *x509.Certificate
	problem, err := pollUCPAPIServer(ctx, func(ctx context.Context) (string, error) {
		var problem string
		var err error
		ca, _, problem, err = readUCPAPIServerCA(ctx, kubeClient, radiusNamespace, releaseName)
		return problem, err
	})
	if err != nil {
		if ucpWaitTimedOut(ctx, err) {
			return fmt.Errorf("Secret %s/%s is not usable after %s: %s. Helm has not changed Radius and UCP still serves its current certificate. "+
				"Check the CA certificate with %s, then run the command again",
				radiusNamespace, ucpAPIServerCASecretName, ucpAPIServiceTimeout, problem,
				kubectlCommand(kubeContext, radiusNamespace, "describe certificate "+ucpAPIServerCASecretName))
		}
		return err
	}

	if err := validateUCPAPIServerAPIAnchors(ca, apiService); err != nil {
		return err
	}
	if renewal {
		// The API server already trusts the key of radius-apiserver-ca, so the stale serving Secret can go now.
		return deleteStaleUCPAPIServerTLS(ctx, kubeContext, kubeClient, radiusNamespace, servingTLS, ca)
	}

	trusted = unionCertificates(trusted, []*x509.Certificate{ca})
	if _, err := writeUCPAPIServerTrust(ctx, kubeClient, radiusNamespace, trusted); err != nil {
		return err
	}
	if err := trustUCPAPIServerCAs(ctx, kubeContext, dynamicClient, apiService.GetUID(), radiusNamespace, releaseName, trusted, "both the current CA of UCP and "+ucpAPIServerCASecretName); err != nil {
		return err
	}
	// cert-manager reissues a deleted ucp-apiserver-tls from radius-apiserver-ca at once while Certificate ucp-cert
	// exists, so delete it only once the API server trusts that CA.
	return deleteStaleUCPAPIServerTLS(ctx, kubeContext, kubeClient, radiusNamespace, servingTLS, ca)
}

// releaseUCPAPIServerTLS returns Secret ucp-apiserver-tls, or nil when it does not exist. It returns an error when the
// Secret exists without the markers that Certificate ucp-cert of the Radius release sets, as ownsUCPOffSecret
// describes, because rad must neither let UCP serve that key pair nor delete it.
func releaseUCPAPIServerTLS(ctx context.Context, kubeContext string, client kubernetes.Interface, radiusNamespace string) (*corev1.Secret, error) {
	secret, err := client.CoreV1().Secrets(radiusNamespace).Get(ctx, ucpAPIServerTLSSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, ucpAPIServerTLSSecretName, err)
	}
	if ownsUCPOffSecret(secret, ucpOffLeftoverSecret{secret: ucpAPIServerTLSSecretName, certificate: ucpAPIServerCertificateName}) {
		return secret, nil
	}
	return nil, fmt.Errorf("Secret %s/%s is not marked for Certificate %s of Helm release %s/%s (it needs annotations %s: %q, %s: %q and %s: %q), "+
		"so rad will not let UCP serve it. Helm has not changed Radius. "+
		"If nothing else uses the Secret, delete it with %s, then run the command again",
		radiusNamespace, ucpAPIServerTLSSecretName, ucpAPIServerCertificateName, radiusNamespace, radiusReleaseName,
		certificateNameAnnotation, ucpAPIServerCertificateName, releaseNameAnnotation, radiusReleaseName, releaseNamespaceAnnotation, radiusNamespace,
		kubectlCommand(kubeContext, radiusNamespace, "delete secret "+ucpAPIServerTLSSecretName))
}

// checkRetainedUCPAPIServerTLS handles a ucp-apiserver-tls Secret that exists before a release with no UCP APIService,
// such as a fresh install after an interrupted uninstall, serves UCP from Certificate ucp-cert. cert-manager keeps a
// Secret whose leaf still matches the Certificate without checking which CA signed it. Like the upgrade that turns
// authorization on, rad refuses a Secret that the release does not own and deletes an owned one whose leaf does not
// verify against a usable radius-apiserver-ca of the release. Without one, Helm's radius-apiserver-ca Certificate
// issues a CA with a new key, so no retained leaf can verify against it and rad deletes it too. It reads nothing more,
// and does not render the chart, when the Secret does not exist.
func checkRetainedUCPAPIServerTLS(ctx context.Context, kubeContext string, client kubernetes.Interface, radiusNamespace string, render renderRadiusManifest) error {
	_, err := client.CoreV1().Secrets(radiusNamespace).Get(ctx, ucpAPIServerTLSSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, ucpAPIServerTLSSecretName, err)
	}
	manifest, ok, err := render(ctx)
	if err != nil {
		return fmt.Errorf("failed to render the Radius chart to check %s: %w", ucpAPIServerTLSSecretName, err)
	}
	if !ok {
		return nil
	}
	kind, err := ucpServingCertificateKind(manifest)
	if err != nil {
		return fmt.Errorf("failed to read the rendered Radius chart: %w", err)
	}
	// A chart that serves UCP from Secret ucp-cert does not use ucp-apiserver-tls.
	if kind != "Certificate" {
		return nil
	}
	servingTLS, err := releaseUCPAPIServerTLS(ctx, kubeContext, client, radiusNamespace)
	if err != nil || servingTLS == nil {
		return err
	}
	if err := refuseForeignUCPAPIServerCA(ctx, kubeContext, client, radiusNamespace); err != nil {
		return err
	}
	ca, _, _, err := readUCPAPIServerCA(ctx, client, radiusNamespace, radiusReleaseName)
	if err != nil {
		return err
	}
	return deleteStaleUCPAPIServerTLS(ctx, kubeContext, client, radiusNamespace, servingTLS, ca)
}

// deleteStaleUCPAPIServerTLS deletes secret, the release's ucp-apiserver-tls that releaseUCPAPIServerTLS returned,
// when ca is nil or its leaf does not verify for UCP against ca, so cert-manager issues a new one once Helm applies
// Certificate ucp-cert. The delete is pinned to the uid and resourceVersion rad read; it keeps a Secret that verifies.
func deleteStaleUCPAPIServerTLS(ctx context.Context, kubeContext string, client kubernetes.Interface, radiusNamespace string, secret *corev1.Secret, ca *x509.Certificate) error {
	if secret == nil {
		return nil
	}
	if chain, err := certificateChain(secret.Data[corev1.TLSCertKey]); err == nil && ca != nil && verifiesUCPCertificate(chain[0], chain[1:], ca, radiusNamespace) {
		return nil
	}
	output.LogInfo("Deleting Secret %s/%s, which %s did not issue, so cert-manager issues it again...", radiusNamespace, ucpAPIServerTLSSecretName, ucpAPIServerCASecretName)
	err := client.CoreV1().Secrets(radiusNamespace).Delete(ctx, ucpAPIServerTLSSecretName, metav1.DeleteOptions{Preconditions: secretPreconditions(secret)})
	if err == nil || apierrors.IsNotFound(err) {
		return nil
	}
	if apierrors.IsConflict(err) {
		// describe prints the size of each key, never tls.key itself.
		return fmt.Errorf("Secret %s/%s changed after rad read it, so rad did not delete it. Helm has not changed Radius. "+
			"Check it with %s and %s, then run the command again",
			radiusNamespace, ucpAPIServerTLSSecretName,
			kubectlCommand(kubeContext, radiusNamespace, "describe certificate "+ucpAPIServerCertificateName),
			kubectlCommand(kubeContext, radiusNamespace, "describe secret "+ucpAPIServerTLSSecretName))
	}
	return fmt.Errorf("failed to delete Secret %s/%s: %w", radiusNamespace, ucpAPIServerTLSSecretName, err)
}

// refuseForeignUCPAPIServerCA returns an error when Secret radius-apiserver-ca exists without the markers of the Radius
// release, as ownsUCPAPIServerCA describes.
func refuseForeignUCPAPIServerCA(ctx context.Context, kubeContext string, client kubernetes.Interface, radiusNamespace string) error {
	secret, err := client.CoreV1().Secrets(radiusNamespace).Get(ctx, ucpAPIServerCASecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, ucpAPIServerCASecretName, err)
	}
	if ownsUCPAPIServerCA(secret, radiusNamespace) {
		return nil
	}
	return fmt.Errorf("Secret %s/%s is not marked for Helm release %s/%s (%s), so rad will not trust its CA. Helm has not changed Radius. "+
		"If nothing else uses the Secret, delete it with %s, then run the command again",
		radiusNamespace, ucpAPIServerCASecretName, radiusNamespace, radiusReleaseName, foreignUCPAPIServerCAProblem(radiusNamespace),
		kubectlCommand(kubeContext, radiusNamespace, "delete secret "+ucpAPIServerCASecretName))
}

// stageUCPOffCertificate moves UCP to the certificate that Helm applies when authorization turns off, before Helm
// applies it, while the Kubernetes API server trusts both the CA UCP serves now and the CA of that certificate.
//
// With authorization off, the chart serves UCP from Secret ucp-cert, signed by the Helm-generated ucp-ca, and sets the
// APIService caBundle to only ucp-ca. Helm applies that caBundle at once, but UCP serves a radius-apiserver-ca
// certificate until its pods roll out, so the API server would reject UCP in between. A rollback renders the chart of
// the target revision, which may predate this release, so the chart cannot avoid this by rendering both CAs. Instead,
// rad renders what Helm applies (see renderRadiusRollback), applies the rendered ucp-cert with the metadata Helm needs
// to adopt it, adds its CA to the caBundle, and mounts it in the ucp Deployment, then waits until every UCP pod serves
// it. Helm then keeps that Secret, because the chart it renders, for an upgrade or a rollback, reuses a live ucp-cert
// and its ucp-ca, so the caBundle Helm applies trusts what UCP serves.
//
// Like stageUCPAPIServerCA, it refuses an APIService that the Radius release does not own before it writes anything.
//
// It does nothing when the ucp Deployment or the APIService does not exist, the Deployment mounts no named certificate
// volume, or manifest has no ucp-cert Secret. If UCP does not serve the certificate in time, it returns an error before
// Helm changes anything, with both CAs trusted; running the command again checks the same stage and waits again, and
// writes nothing that already holds.
func (i *Impl) stageUCPOffCertificate(ctx context.Context, kubeContext, radiusNamespace, releaseName string, render renderRadiusManifest) error {
	kubeClient, dynamicClient, err := i.ucpAPIServerTrustClients(kubeContext)
	if err != nil {
		return err
	}
	deployments := kubeClient.AppsV1().Deployments(radiusNamespace)
	deployment, err := deployments.Get(ctx, "ucp", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read Deployment %s/ucp: %w", radiusNamespace, err)
	}
	// When an earlier run already mounted ucp-cert, its pods may still be rolling out with the radius-apiserver-ca
	// certificate, so rad checks the stage and waits for them again before Helm drops that CA.
	mounted := ucpCertificateSecret(deployment)
	if mounted == "" {
		return nil
	}
	if !helmOwned(deployment, radiusNamespace, releaseName) {
		return foreignUCPDeploymentError(radiusNamespace, releaseName)
	}
	apiService, err := releaseUCPAPIService(ctx, kubeContext, dynamicClient, radiusNamespace, releaseName)
	if err != nil || apiService == nil {
		return err
	}
	live, err := apiServiceCACertificates(apiService)
	if err != nil || len(live) == 0 {
		return err
	}

	// The chart copies a live ucp-cert into the Secret it renders, so its CA would go into the caBundle below. rad
	// uses only one the release owns, and checks it again after rendering so the chart did not read another.
	before, err := releaseUCPOffCertificate(ctx, kubeContext, kubeClient, radiusNamespace, releaseName)
	if err != nil {
		return err
	}
	manifest, ok, err := render(ctx)
	if err != nil {
		return fmt.Errorf("failed to render the Radius chart to stage Secret %s: %w", ucpOffCertificateSecretName, err)
	}
	if !ok {
		return nil
	}
	after, err := releaseUCPOffCertificate(ctx, kubeContext, kubeClient, radiusNamespace, releaseName)
	if err != nil {
		return err
	}
	if (before == nil) != (after == nil) || before != nil && (before.UID != after.UID || before.ResourceVersion != after.ResourceVersion) {
		return fmt.Errorf("Secret %s/%s changed while rad rendered the Radius chart. Helm has not changed Radius; run the command again",
			radiusNamespace, ucpOffCertificateSecretName)
	}
	rendered, err := renderedSecret(manifest, ucpOffCertificateSecretName)
	if err != nil {
		return fmt.Errorf("failed to read the rendered Radius chart: %w", err)
	}
	if rendered == nil {
		return nil
	}
	target, err := caCertificates(rendered.Data[caCertificateKey])
	if err != nil {
		return fmt.Errorf("invalid rendered Secret %s ca.crt: %w", ucpOffCertificateSecretName, err)
	}
	if len(target) == 0 {
		return fmt.Errorf("the rendered Secret %s has no CA certificate in %s", ucpOffCertificateSecretName, caCertificateKey)
	}
	// Helm looks up each key of a live ucp-cert separately, so ca.crt may not be the CA that issued tls.crt. rad
	// checks the pair and finds its issuer in ca.crt before it writes anything.
	issuer, err := ucpOffCertificateIssuer(rendered, target, radiusNamespace)
	if err != nil {
		return fmt.Errorf("%w. Helm has not changed Radius; fix or delete Secret %s, then run the command again", err, ucpOffCertificateSecretName)
	}

	// cainjector may replace the caBundle with ca.crt of the Secret the APIService names rather than merge into it, so
	// both CAs go into the owned trust Secret and the APIService names it, before UCP moves. A trust Secret that rad
	// does not own is refused here, before anything changes.
	_, trust, err := readUCPAPIServerTrust(ctx, kubeClient, radiusNamespace)
	if err != nil {
		return err
	}
	if trust != nil && !ownsUCPAPIServerTrust(trust, radiusNamespace) {
		return overlapTrustError(trust, kubeContext, radiusNamespace, ucpOffCertificateSecretName)
	}
	overlap := unionCertificates(live, target)
	injected := false
	for _, annotation := range ucpInjectAnnotations {
		if _, ok := apiService.GetAnnotations()[annotation]; ok {
			injected = true
		}
	}

	output.LogInfo("Moving UCP to the certificate in Secret %s before authorization turns off...", ucpOffCertificateSecretName)
	// Without an inject annotation cainjector leaves the caBundle alone, so one that already trusts the CA of ucp-cert
	// needs no change; this is the state once authorization is off.
	if injected || !containsCertificates(live, target) {
		if _, err := writeUCPAPIServerTrust(ctx, kubeClient, radiusNamespace, overlap); err != nil {
			return err
		}
		if err := trustUCPAPIServerCAs(ctx, kubeContext, dynamicClient, apiService.GetUID(), radiusNamespace, releaseName, overlap,
			"both the current CA of UCP and the CA in Secret "+ucpOffCertificateSecretName); err != nil {
			return err
		}
	}
	if err := applyHelmOwnedSecret(ctx, kubeContext, kubeClient, rendered, after, releaseName, radiusNamespace); err != nil {
		return err
	}
	// UCP reads its certificate only when it starts, and the rollout counters of a Deployment whose template already
	// mounts ucp-cert say nothing about which ucp-cert its pods read. A pod-template annotation with the hash of the
	// certificate rad applied makes the Deployment roll out again whenever that certificate changes, so the wait below
	// passes only once every pod started with it.
	certificateHash := ucpCertificateHash(rendered)
	if mounted != ucpOffCertificateSecretName || deployment.Spec.Template.Annotations[ucpCertificateHashAnnotation] != certificateHash {
		// The waits above let the Deployment's status change, so rad reads it again and patches only the Deployment it
		// inspected, at the resourceVersion it checked.
		current, err := deployments.Get(ctx, "ucp", metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to read Deployment %s/ucp: %w", radiusNamespace, err)
		}
		if current.UID != deployment.UID || !helmOwned(current, radiusNamespace, releaseName) {
			return foreignUCPDeploymentError(radiusNamespace, releaseName)
		}
		patch, err := json.Marshal(map[string]any{
			"metadata": map[string]any{"uid": current.UID, "resourceVersion": current.ResourceVersion},
			"spec": map[string]any{"template": map[string]any{
				"metadata": map[string]any{"annotations": map[string]any{ucpCertificateHashAnnotation: certificateHash}},
				"spec": map[string]any{
					"volumes": []any{map[string]any{"name": ucpCertificateVolumeName, "secret": map[string]any{"secretName": ucpOffCertificateSecretName}}},
				},
			}},
		})
		if err != nil {
			return err
		}
		if _, err := deployments.Patch(ctx, "ucp", types.StrategicMergePatchType, patch, metav1.PatchOptions{FieldManager: FieldManager}); err != nil {
			return fmt.Errorf("failed to mount Secret %s in Deployment %s/ucp: %w", ucpOffCertificateSecretName, radiusNamespace, err)
		}
	}

	problem, err := pollUCPAPIServer(ctx, func(ctx context.Context) (string, error) {
		_, problem, err := ucpServingCertificate(ctx, kubeClient, radiusNamespace, ucpOffCertificateSecretName, "the CA in its "+caCertificateKey, issuer)
		return problem, err
	})
	if err != nil {
		if ucpWaitTimedOut(ctx, err) {
			return fmt.Errorf("UCP does not serve the certificate in Secret %s after %s: %s. Helm has not changed the Radius release and the API server trusts both CAs; "+
				"run the command again once %s succeeds",
				ucpOffCertificateSecretName, ucpAPIServiceTimeout, problem, kubectlCommand(kubeContext, radiusNamespace, "rollout status deployment/ucp"))
		}
		return err
	}
	return nil
}

// ucpCertificateHash returns the SHA-256 of the certificate chain in secret, which rad sets as annotation
// ucpCertificateHashAnnotation on the pod template of the ucp Deployment.
func ucpCertificateHash(secret *corev1.Secret) string {
	sum := sha256.Sum256(secret.Data[corev1.TLSCertKey])
	return hex.EncodeToString(sum[:])
}

// releaseUCPOffCertificate returns the live Secret ucp-cert, or nil if it does not exist, or an error if it does not
// belong to Helm release releaseName, as applyHelmOwnedSecret requires, so rad never trusts the CA of another owner.
func releaseUCPOffCertificate(ctx context.Context, kubeContext string, client kubernetes.Interface, radiusNamespace, releaseName string) (*corev1.Secret, error) {
	secret, err := client.CoreV1().Secrets(radiusNamespace).Get(ctx, ucpOffCertificateSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, ucpOffCertificateSecretName, err)
	}
	if !helmOwned(secret, radiusNamespace, releaseName) {
		return nil, foreignUCPOffCertificateError(kubeContext, radiusNamespace, releaseName)
	}
	return secret, nil
}

// foreignUCPOffCertificateError reports that Secret ucp-cert is not part of Helm release releaseName, so rad does not
// trust its CA.
func foreignUCPOffCertificateError(kubeContext, radiusNamespace, releaseName string) error {
	return fmt.Errorf("Secret %s/%s exists but is not part of Helm release %s/%s, so rad will not trust its CA. Helm has not changed Radius. "+
		"Delete it with %s if Radius should manage it, then run the command again",
		radiusNamespace, ucpOffCertificateSecretName, radiusNamespace, releaseName,
		kubectlCommand(kubeContext, radiusNamespace, "delete secret "+ucpOffCertificateSecretName))
}

// ucpOffCertificateIssuer returns the CA of cas that the certificate in rendered, the Secret ucp-cert that Helm applies,
// chains to for UCP's Service name, through the intermediates after it in tls.crt, or an error if its tls.key does not match it or no CA of cas issued it.
func ucpOffCertificateIssuer(rendered *corev1.Secret, cas []*x509.Certificate, radiusNamespace string) (*x509.Certificate, error) {
	pair, err := tls.X509KeyPair(rendered.Data[corev1.TLSCertKey], rendered.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, fmt.Errorf("the rendered Secret %s does not hold a valid key pair: %w", ucpOffCertificateSecretName, err)
	}
	chain := make([]*x509.Certificate, 0, len(pair.Certificate))
	for _, der := range pair.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("the rendered Secret %s does not hold a valid certificate: %w", ucpOffCertificateSecretName, err)
		}
		chain = append(chain, cert)
	}
	for _, ca := range cas {
		if verifiesUCPCertificate(chain[0], chain[1:], ca, radiusNamespace) {
			return ca, nil
		}
	}
	return nil, fmt.Errorf("no CA in %s of the rendered Secret %s issued its certificate for ucp.%s.svc", caCertificateKey, ucpOffCertificateSecretName, radiusNamespace)
}

// foreignUCPDeploymentError reports that the ucp Deployment is not the one the Radius release owns, so rad refuses to
// mount a Secret in it.
func foreignUCPDeploymentError(radiusNamespace, releaseName string) error {
	return fmt.Errorf("Deployment %s/ucp does not belong to Helm release %q, or was replaced after rad read it, so rad did not mount Secret %s in it. "+
		"Helm has not changed Radius; check the Deployment, then run the command again", radiusNamespace, releaseName, ucpOffCertificateSecretName)
}

// apiServiceCACertificates returns the CA certificates in the caBundle of apiService.
func apiServiceCACertificates(apiService *unstructured.Unstructured) ([]*x509.Certificate, error) {
	encoded, _, err := unstructured.NestedString(apiService.Object, "spec", "caBundle")
	if err != nil {
		return nil, fmt.Errorf("invalid APIService caBundle: %w", err)
	}
	bundle, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("failed to decode the caBundle of APIService %s: %w", ucpAPIServiceName, err)
	}
	cas, err := caCertificates(bundle)
	if err != nil {
		return nil, fmt.Errorf("invalid APIService trust bundle: %w", err)
	}
	return cas, nil
}

// releaseUCPAPIService returns the UCP APIService when the Radius release releaseName in radiusNamespace owns it and it
// routes to Service ucp in radiusNamespace, or nil when it does not exist. The APIService is cluster-scoped, so another
// Radius release, in another namespace, may own it; rad refuses to change it before Helm in that case rather than
// redirect the trust of another installation.
func releaseUCPAPIService(ctx context.Context, kubeContext string, dynamicClient dynamic.Interface, radiusNamespace, releaseName string) (*unstructured.Unstructured, error) {
	apiService, err := dynamicClient.Resource(apiServicesResource).Get(ctx, ucpAPIServiceName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read APIService %s: %w", ucpAPIServiceName, err)
	}
	if problem := foreignUCPAPIServiceProblem(apiService, radiusNamespace, releaseName); problem != "" {
		return nil, fmt.Errorf("APIService %s %s, so rad will not change it or apply the Radius Helm release. "+
			"Any cert-manager, Contour or controller strategy change this command already made is safe to keep for a retry. "+
			"Check which installation owns it with %s",
			ucpAPIServiceName, problem, kubectlCommand(kubeContext, "", "get apiservice "+ucpAPIServiceName+" -o yaml"))
	}
	return apiService, nil
}

// foreignUCPAPIServiceProblem describes why apiService does not belong to the Radius release releaseName in
// radiusNamespace, or returns "" when it does.
func foreignUCPAPIServiceProblem(apiService *unstructured.Unstructured, radiusNamespace, releaseName string) string {
	if !helmOwned(apiService, radiusNamespace, releaseName) {
		annotations := apiService.GetAnnotations()
		return fmt.Sprintf("is not part of Helm release %s/%s (it names release %q in namespace %q)",
			radiusNamespace, releaseName, annotations[helmReleaseNameAnnotation], annotations[helmReleaseNamespaceAnnotation])
	}
	namespace, _, _ := unstructured.NestedString(apiService.Object, "spec", "service", "namespace")
	name, _, _ := unstructured.NestedString(apiService.Object, "spec", "service", "name")
	if namespace != radiusNamespace || name != "ucp" {
		return fmt.Sprintf("routes to Service %s/%s rather than %s/%s", namespace, name, radiusNamespace, "ucp")
	}
	return ""
}

// trustUCPAPIServerCAs points the inject-ca-from-secret annotation of the UCP APIService at the radius-apiserver-trust
// Secret in radiusNamespace and sets its caBundle to cas in one patch, then waits until both have held for
// ucpAPIServerCASettleChecks polls in a row, patching again if cainjector writes back a caBundle it read earlier. trusts
// describes cas in the timeout error. uid is the UID of the APIService that releaseUCPAPIService checked. On every
// read, rad stops if the APIService was replaced, no longer belongs to Helm release releaseName in radiusNamespace, or
// no longer routes to Service ucp in radiusNamespace. Each patch carries the uid and resourceVersion rad read, so the
// API server rejects it if the APIService changed in between, and rad reads it again.
func trustUCPAPIServerCAs(ctx context.Context, kubeContext string, dynamicClient dynamic.Interface, uid types.UID, radiusNamespace, releaseName string, cas []*x509.Certificate, trusts string) error {
	source := ucpAPIServerTrustSource(radiusNamespace)
	caBundle := base64.StdEncoding.EncodeToString(encodeCertificates(cas))
	check := kubectlCommand(kubeContext, "", "get apiservice "+ucpAPIServiceName+" -o yaml")
	held := 0
	err := wait.PollUntilContextTimeout(ctx, ucpAPIServicePollInterval, ucpAPIServiceTimeout, true, func(ctx context.Context) (bool, error) {
		apiService, err := dynamicClient.Resource(apiServicesResource).Get(ctx, ucpAPIServiceName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to read APIService %s: %w", ucpAPIServiceName, err)
		}
		if apiService.GetUID() != uid {
			return false, fmt.Errorf("APIService %s was replaced while rad updated its caBundle. Helm has not changed the Radius release; check it with %s, then run the command again",
				ucpAPIServiceName, check)
		}
		if problem := foreignUCPAPIServiceProblem(apiService, radiusNamespace, releaseName); problem != "" {
			return false, fmt.Errorf("APIService %s %s, so rad stopped updating its caBundle. Helm has not changed the Radius release; "+
				"check which installation owns it with %s, then run the command again", ucpAPIServiceName, problem, check)
		}
		live, err := apiServiceCACertificates(apiService)
		if err != nil {
			return false, err
		}
		if apiService.GetAnnotations()[injectCAFromSecretAnnotation] == source && containsCertificates(live, cas) {
			held++
			return held >= ucpAPIServerCASettleChecks, nil
		}
		held = 0
		patch, err := json.Marshal(map[string]any{
			"metadata": map[string]any{
				"uid":             uid,
				"resourceVersion": apiService.GetResourceVersion(),
				"annotations":     map[string]any{injectCAFromSecretAnnotation: source},
			},
			"spec": map[string]any{"caBundle": caBundle},
		})
		if err != nil {
			return false, err
		}
		_, err = dynamicClient.Resource(apiServicesResource).Patch(ctx, ucpAPIServiceName, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: FieldManager})
		// The APIService changed since rad read it: read and check it again rather than overwrite that change.
		if apierrors.IsConflict(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("failed to update the caBundle of APIService %s: %w", ucpAPIServiceName, err)
		}
		return false, nil
	})
	if ucpWaitTimedOut(ctx, err) {
		return fmt.Errorf("the caBundle of APIService %s does not trust %s through Secret %s after %s. Helm has not changed the Radius release; check it with %s, then run the command again",
			ucpAPIServiceName, trusts, source, ucpAPIServiceTimeout, kubectlCommand(kubeContext, "", "get apiservice "+ucpAPIServiceName+" -o yaml"))
	}
	return err
}

// renderedSecret returns the named Secret in manifest, or nil when absent.
func renderedSecret(manifest, name string) (*corev1.Secret, error) {
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var document map[string]any
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		object := &unstructured.Unstructured{Object: document}
		if document == nil || object.GetAPIVersion() != "v1" || object.GetKind() != "Secret" || object.GetName() != name {
			continue
		}
		secret := &corev1.Secret{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(document, secret); err != nil {
			return nil, err
		}
		return secret, nil
	}
}

// applyHelmOwnedSecret is applyHelmOwnedObject for a Secret, whose content is in data rather than spec. It writes over
// existing, the Secret as rad read it before rendering, or creates the Secret when existing is nil, so it fails rather
// than replace a Secret that changed since, such as a newer key pair of the same release.
func applyHelmOwnedSecret(ctx context.Context, kubeContext string, client kubernetes.Interface, rendered, existing *corev1.Secret, releaseName, releaseNamespace string) error {
	secrets := client.CoreV1().Secrets(releaseNamespace)
	changed := func() error {
		return fmt.Errorf("Secret %s/%s changed after rad rendered the Radius chart. Helm has not changed Radius; run the command again",
			releaseNamespace, rendered.Name)
	}
	if existing == nil {
		desired := rendered.DeepCopy()
		desired.Namespace = releaseNamespace
		desired.ResourceVersion = ""
		setHelmOwnership(&desired.ObjectMeta, releaseName, releaseNamespace)
		_, err := secrets.Create(ctx, desired, metav1.CreateOptions{FieldManager: FieldManager})
		if apierrors.IsAlreadyExists(err) {
			return changed()
		}
		if err != nil {
			return fmt.Errorf("failed to create Secret %s/%s: %w", releaseNamespace, rendered.Name, err)
		}
		return nil
	}
	if existing.Labels[helmManagedByLabel] != helmManagedByValue || existing.Annotations[helmReleaseNameAnnotation] != releaseName ||
		existing.Annotations[helmReleaseNamespaceAnnotation] != releaseNamespace {
		return fmt.Errorf("Secret %s/%s exists but is not part of Helm release %s/%s, so Helm cannot adopt it. Delete it with %s if Radius should manage it, then run the command again",
			releaseNamespace, rendered.Name, releaseNamespace, releaseName,
			kubectlCommand(kubeContext, releaseNamespace, "delete secret "+rendered.Name))
	}
	updated := existing.DeepCopy()
	updated.Data = rendered.Data
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	maps.Copy(updated.Labels, rendered.Labels)
	setHelmOwnership(&updated.ObjectMeta, releaseName, releaseNamespace)
	if equality.Semantic.DeepEqual(existing, updated) {
		// The pair is unchanged since rad read it; a later change would have failed the update below, so check it now.
		current, err := secrets.Get(ctx, rendered.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to read Secret %s/%s: %w", releaseNamespace, rendered.Name, err)
		}
		if current.UID != existing.UID || current.ResourceVersion != existing.ResourceVersion {
			return changed()
		}
		return nil
	}
	_, err := secrets.Update(ctx, updated, metav1.UpdateOptions{FieldManager: FieldManager})
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return changed()
	}
	if err != nil {
		return fmt.Errorf("failed to update Secret %s/%s: %w", releaseNamespace, rendered.Name, err)
	}
	return nil
}

// setHelmOwnership sets the metadata Helm checks before it adopts an existing object into release releaseName.
func setHelmOwnership(meta *metav1.ObjectMeta, releaseName, releaseNamespace string) {
	if meta.Labels == nil {
		meta.Labels = map[string]string{}
	}
	meta.Labels[helmManagedByLabel] = helmManagedByValue
	if meta.Annotations == nil {
		meta.Annotations = map[string]string{}
	}
	meta.Annotations[helmReleaseNameAnnotation] = releaseName
	meta.Annotations[helmReleaseNamespaceAnnotation] = releaseNamespace
}

// onlyKey reports whether every CA in certs uses the key of ca, as when the caBundle holds only radius-apiserver-ca,
// including copies that cert-manager reissued with the same key.
func onlyKey(certs []*x509.Certificate, ca *x509.Certificate) bool {
	for _, cert := range certs {
		if !bytes.Equal(cert.RawSubjectPublicKeyInfo, ca.RawSubjectPublicKeyInfo) {
			return false
		}
	}
	return true
}

type stagedObject struct {
	resource schema.GroupVersionResource
	object   *unstructured.Unstructured
}

// ucpAPIServerCAStage returns the objects of ucpAPIServerCAStageObjects in manifest, in order, or none when manifest
// has no radius-apiserver-ca Certificate.
func ucpAPIServerCAStage(manifest string) ([]stagedObject, error) {
	found := map[string]*unstructured.Unstructured{}
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(manifest), 4096)
	for {
		var document map[string]any
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if document == nil {
			continue
		}
		object := &unstructured.Unstructured{Object: document}
		if object.GroupVersionKind().Group != "cert-manager.io" {
			continue
		}
		found[object.GetKind()+"/"+object.GetName()] = object
	}
	if found["Certificate/"+ucpAPIServerCASecretName] == nil {
		return nil, nil
	}

	objects := []stagedObject{}
	for _, staged := range ucpAPIServerCAStageObjects {
		if object := found[staged.kind+"/"+staged.name]; object != nil {
			objects = append(objects, stagedObject{resource: staged.resource, object: object})
		}
	}
	return objects, nil
}

// applyHelmOwnedObject creates rendered in releaseNamespace, or updates the object that an earlier stage created, with
// the metadata Helm checks before it adopts an existing object into release releaseName. It refuses an object that
// another owner manages, because Helm would refuse to adopt it too.
func applyHelmOwnedObject(ctx context.Context, kubeContext string, client dynamic.Interface, resource schema.GroupVersionResource, rendered *unstructured.Unstructured, releaseName, releaseNamespace string) error {
	desired := rendered.DeepCopy()
	desired.SetNamespace(releaseNamespace)
	labels := maps.Clone(desired.GetLabels())
	if labels == nil {
		labels = map[string]string{}
	}
	labels[helmManagedByLabel] = helmManagedByValue
	desired.SetLabels(labels)
	annotations := maps.Clone(desired.GetAnnotations())
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[helmReleaseNameAnnotation] = releaseName
	annotations[helmReleaseNamespaceAnnotation] = releaseNamespace
	desired.SetAnnotations(annotations)

	objects := client.Resource(resource).Namespace(releaseNamespace)
	existing, err := objects.Get(ctx, desired.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := objects.Create(ctx, desired, metav1.CreateOptions{FieldManager: FieldManager}); err != nil {
			return fmt.Errorf("failed to create %s %s/%s: %w", desired.GetKind(), releaseNamespace, desired.GetName(), err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read %s %s/%s: %w", desired.GetKind(), releaseNamespace, desired.GetName(), err)
	}

	if existing.GetLabels()[helmManagedByLabel] != helmManagedByValue || existing.GetAnnotations()[helmReleaseNameAnnotation] != releaseName ||
		existing.GetAnnotations()[helmReleaseNamespaceAnnotation] != releaseNamespace {
		return fmt.Errorf("%s %s/%s exists but is not part of Helm release %s/%s, so Helm cannot adopt it. Delete it with %s if Radius should manage it, then run the command again",
			desired.GetKind(), releaseNamespace, desired.GetName(), releaseNamespace, releaseName,
			kubectlCommand(kubeContext, releaseNamespace, "delete "+strings.ToLower(desired.GetKind())+" "+desired.GetName()))
	}
	updated := existing.DeepCopy()
	updated.Object["spec"] = desired.Object["spec"]
	mergedLabels := updated.GetLabels()
	maps.Copy(mergedLabels, desired.GetLabels())
	updated.SetLabels(mergedLabels)
	mergedAnnotations := updated.GetAnnotations()
	maps.Copy(mergedAnnotations, desired.GetAnnotations())
	updated.SetAnnotations(mergedAnnotations)
	if _, err := objects.Update(ctx, updated, metav1.UpdateOptions{FieldManager: FieldManager}); err != nil {
		return fmt.Errorf("failed to update %s %s/%s: %w", desired.GetKind(), releaseNamespace, desired.GetName(), err)
	}
	return nil
}

// containsCertificates reports whether certs holds every certificate in want.
func containsCertificates(certs, want []*x509.Certificate) bool {
	for _, w := range want {
		found := false
		for _, c := range certs {
			if c.Equal(w) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// renderRadiusUpgrade renders the Radius upgrade that RunHelmUpgrade applies with values and reuseValues, as a
// server-side dry run against a copy of the release history, so lookups and capabilities match the real upgrade.
func (i *Impl) renderRadiusUpgrade(kubeContext string, helmConf *helm.Configuration, helmChart *chart.Chart, values map[string]any, releaseName, namespace string, reuseValues bool) renderRadiusManifest {
	return func(ctx context.Context) (string, bool, error) {
		history, err := i.Helm.RunHelmHistory(helmConf, releaseName)
		if err != nil {
			return "", false, err
		}
		manifest, err := i.dryRunRadiusUpgrade(ctx, kubeContext, history, helmChart, values, releaseName, namespace, reuseValues, false)
		return manifest, err == nil, err
	}
}

// dryRunRadiusUpgrade returns the manifest of an upgrade of releaseName, with history, to helmChart and values, as a
// server-side dry run with the configuration that RenderConfiguration returns: it reads the capabilities of the
// cluster, its lookups read the live objects, and it changes neither the cluster nor history.
func (i *Impl) dryRunRadiusUpgrade(ctx context.Context, kubeContext string, history []*releasev1.Release, helmChart *chart.Chart, values map[string]any, releaseName, namespace string, reuseValues, disableHooks bool) (string, error) {
	configuration, err := i.cluster().RenderConfiguration(kubeContext, namespace)
	if err != nil {
		return "", err
	}
	named := make([]*releasev1.Release, 0, len(history))
	for _, revision := range history {
		if revision == nil {
			continue
		}
		copied := *revision
		if copied.Name == "" {
			copied.Name = releaseName
		}
		if copied.Namespace == "" {
			copied.Namespace = namespace
		}
		named = append(named, &copied)
	}
	releases, err := releaseHistoryStorage(named)
	if err != nil {
		return "", err
	}
	configuration.Releases = releases
	client := newUpgradeClient(configuration, namespace, false, reuseValues, 0, usesServerSideApply(configuration, releaseName))
	client.DisableHooks = disableHooks
	client.DryRunStrategy = helm.DryRunServer
	upgraded, err := client.RunWithContext(ctx, releaseName, cloneChart(helmChart), copyValues(values))
	if err != nil {
		return "", err
	}
	rendered, err := asRelease(upgraded)
	if err != nil {
		return "", err
	}
	recordRenderedHooks(ctx, actionHookManifests(rendered, disableHooks, releasev1.HookPreUpgrade, releasev1.HookPostUpgrade))
	return rendered.Manifest, nil
}

// renderRadiusInstall renders what ApplyHelmChart applies: a fresh install, or with Reinstall an upgrade that reuses
// the stored values. An installed release without Reinstall is left unchanged, so nothing is rendered.
func (i *Impl) renderRadiusInstall(kubeContext string, helmAction HelmAction, helmConf *helm.Configuration, helmChart *chart.Chart, values map[string]any, options ChartOptions) renderRadiusManifest {
	return func(ctx context.Context) (string, bool, error) {
		installed, _, err := helmAction.QueryRelease(kubeContext, options.ReleaseName, options.Namespace)
		if err != nil {
			return "", false, err
		}
		if installed {
			if !options.Reinstall {
				return "", false, nil
			}
			return i.renderRadiusUpgrade(kubeContext, helmConf, helmChart, values, options.ReleaseName, options.Namespace, true)(ctx)
		}
		configuration, err := i.cluster().RenderConfiguration(kubeContext, options.Namespace)
		if err != nil {
			return "", false, err
		}
		install := helm.NewInstall(configuration)
		install.DryRunStrategy = helm.DryRunServer
		install.ReleaseName = options.ReleaseName
		install.Namespace = options.Namespace
		installedRelease, err := install.RunWithContext(ctx, cloneChart(helmChart), copyValues(values))
		if err != nil {
			return "", false, err
		}
		rendered, err := asRelease(installedRelease)
		if err != nil {
			return "", false, err
		}
		recordRenderedHooks(ctx, actionHookManifests(rendered, false, releasev1.HookPreInstall, releasev1.HookPostInstall))
		return rendered.Manifest, true, nil
	}
}

// renderRadiusRollback renders what RunHelmRollback applies to roll Radius back to revision of history: not the
// stored manifest of revision, but an upgrade to its chart and stored values, without hooks, whose lookups read the
// live cluster. A chart that keeps a live Secret, such as the ucp-cert of authorization off, renders the live key
// rather than the one revision stored.
func (i *Impl) renderRadiusRollback(kubeContext, namespace string, history []*releasev1.Release, revision int) renderRadiusManifest {
	return func(ctx context.Context) (string, bool, error) {
		target := releaseRevision(history, revision)
		if target == nil || target.Chart == nil {
			return "", false, nil
		}
		values := target.Config
		if values == nil {
			values = map[string]any{}
		}
		manifest, err := i.dryRunRadiusUpgrade(ctx, kubeContext, history, target.Chart, values, radiusReleaseName, namespace, false, true)
		return manifest, err == nil, err
	}
}

// releaseRevision returns revision of history, or nil when history does not have it.
func releaseRevision(history []*releasev1.Release, revision int) *releasev1.Release {
	for _, rel := range history {
		if rel != nil && rel.Version == revision {
			return rel
		}
	}
	return nil
}

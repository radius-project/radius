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
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/radius-project/radius/pkg/cli/output"
)

// ucpInjectAnnotations are the cert-manager annotations that make cainjector write the caBundle of the UCP APIService.
// The chart renders none of them with authorization off.
var ucpInjectAnnotations = []string{
	"cert-manager.io/inject-ca-from",
	injectCAFromSecretAnnotation,
	"cert-manager.io/inject-apiserver-ca",
}

// certificateNameAnnotation is the annotation cert-manager sets on each Secret it issues, naming its Certificate.
const certificateNameAnnotation = "cert-manager.io/certificate-name"

// The chart's CA, SPIFFE and UCP API server Certificates set these annotations through secretTemplate, so each Secret
// cert-manager issues for them names the Helm release that declared the Certificate.
const (
	releaseNameAnnotation      = "radapp.io/release-name"
	releaseNamespaceAnnotation = "radapp.io/release-namespace"
)

// ucpOffLeftoverSecret is a Secret that only authorization on uses. certificate names the cert-manager Certificate
// that issues it, or is empty for radius-apiserver-trust and radius-apiserver-transition, which rad writes. With authorization off, Helm removes
// those Certificates, but cert-manager keeps their Secrets.
type ucpOffLeftoverSecret struct {
	secret, certificate string
	// confirmed is set when the operator confirmed this Secret's exact identity as a leftover, which authorizes
	// deleting it without this release's markers.
	confirmed bool
}

var ucpOffLeftoverSecrets = []ucpOffLeftoverSecret{
	{secret: ucpAPIServerTrustSecretName},
	{secret: ucpAPIServerTransitionSecretName},
	{secret: ucpAPIServerCASecretName, certificate: ucpAPIServerCASecretName},
	{secret: ucpAPIServerTLSSecretName, certificate: ucpAPIServerCertificateName},
	{secret: "radius-ca", certificate: "radius-ca"},
	{secret: "ucp-spiffe", certificate: "ucp-spiffe"},
	{secret: "applications-rp-spiffe", certificate: "applications-rp-spiffe"},
	{secret: "dynamic-rp-spiffe", certificate: "dynamic-rp-spiffe"},
	{secret: "bicep-de-spiffe", certificate: "bicep-de-spiffe"},
	{secret: "ucp-mtls", certificate: "ucp-cert"},
	{secret: "applications-rp-mtls", certificate: "applications-rp-cert"},
	{secret: "dynamic-rp-mtls", certificate: "dynamic-rp-cert"},
	{secret: "controller-mtls", certificate: "controller-cert"},
	{secret: "bicep-de-mtls", certificate: "bicep-de-cert"},
}

// ucpOffSecretState is what ReconcileUCPOffAPIServerTrust does with a ucpOffLeftoverSecret.
type ucpOffSecretState int

const (
	// ucpOffSecretKeep: the Secret does not exist, or its Certificate still writes it, so authorization on uses it.
	ucpOffSecretKeep ucpOffSecretState = iota
	// A staged Certificate can be retired with its Secret, but not while an Issuer or ClusterIssuer still uses the key.
	ucpOffSecretIssuerReferenced
	// ucpOffSecretForeign: the Secret exists, but neither cert-manager for the expected Certificate nor rad wrote it.
	ucpOffSecretForeign
	// ucpOffSecretLeftover: rad or cert-manager wrote the Secret for authorization on, and nothing uses it now.
	ucpOffSecretLeftover
	// ucpOffSecretUnchecked: cert-manager issued the Secret for the release, but rad may not read the cert-manager
	// Issuers or Certificates, or the workloads, that would show whether anything still uses it, so it keeps it.
	ucpOffSecretUnchecked
	// ucpOffSecretReferenced: the Secret would be a leftover, but a live workload or Pod references it, so rad keeps
	// it and warns.
	ucpOffSecretReferenced
	// ucpOffSecretUnmarked: the Secret would be a leftover, but cert-manager's certificate-name annotation names only
	// its producer, and neither this release's markers nor its Helm metadata show that the release owns it. rad keeps it
	// and warns unless the operator confirmed it as a leftover.
	ucpOffSecretUnmarked
)

// ucpOffLeftoverFound is the state of a ucpOffLeftoverSecret, with the Secret rad read when it exists.
type ucpOffLeftoverFound struct {
	ucpOffLeftoverSecret
	state  ucpOffSecretState
	object *corev1.Secret
	// unreadable names the objects rad may not read when state is ucpOffSecretUnchecked.
	unreadable string
	// user is what keeps a ucpOffSecretReferenced Secret.
	user objectUser
}

// reconcileUCPOffAPIServerTrust makes the Kubernetes API server trust UCP only through the CA of Secret ucp-cert once
// Radius runs with authorization off. rad calls it after Helm installs, upgrades or rolls back to a release with
// authorization off; it changes nothing when the cluster already has that state, so it also finishes an earlier run
// that stopped after Helm.
//
// Helm cannot remove the inject-ca-from-secret annotation that rad set while authorization was on, because rad's
// field manager owns it, and cert-manager keeps Secret radius-apiserver-ca after Helm removes its Certificate. So
// cainjector would keep adding radius-apiserver-ca to the caBundle, although UCP no longer serves a certificate from
// it. Once every UCP pod serves the certificate in ucp-cert, this removes the cert-manager inject annotations and sets
// the caBundle to the CA certificates of ucp-cert in one JSON patch, guarded by the APIService's uid and
// resourceVersion so it never overwrites a write it has not read. It sets them again if cainjector writes back a
// caBundle it read earlier, until they hold for ucpAPIServerCASettleChecks polls in a row. Only then does it delete
// radius-apiserver-trust, and radius-apiserver-ca and ucp-apiserver-tls when their Certificates no longer exist: the
// cainjector source and the private keys that nothing uses with authorization off. Turning authorization on again
// issues a new radius-apiserver-ca and stages it before Helm.
//
// It deletes only Secrets it owns: radius-apiserver-ca and ucp-apiserver-tls when cert-manager issued them for the
// expected Certificate, and radius-apiserver-trust when it has the shape rad and the chart README's plain-Helm steps
// write. Each delete carries the uid and resourceVersion that rad read, so a Secret that changed or was recreated
// since survives. rad leaves any other Secret with those names and warns how to delete it.
//
// It does nothing when the APIService or Secret ucp-cert does not exist. If UCP does not serve the certificate in
// ucp-cert in time, it returns an error and leaves the caBundle trusting both CAs; running the command again resumes.
//
// declared holds the objects of the release Helm applied. An object of the radius-apiserver-ca chain with the release's
// Helm metadata that the release does not declare was staged by an upgrade to authorization on that stopped before
// Helm, and this deletes it. It keeps a declared object, such as the radius-selfsigned-bootstrap Issuer that charts
// which serve UCP from ucp-cert also use to issue radius-ca.
func (i *Impl) reconcileUCPOffAPIServerTrust(ctx context.Context, kubeContext, radiusNamespace string, declared manifestObjectSet) error {
	ctx = withUCPMutationGuard(ctx, i.ucpMutationGuard)
	kubeClient, dynamicClient, err := i.ucpAPIServerTrustClients(kubeContext)
	if err != nil {
		return err
	}
	operation, _ := ctx.Value(certificateOffOperationKey{}).(*certificateOffOperation)
	if operation == nil || !operation.fresh {
		if err := i.deleteUnadoptedUCPAPIServerStage(ctx, kubeContext, dynamicClient, radiusNamespace, radiusReleaseName, declared, false); err != nil {
			return err
		}
	}
	apiService, err := appliedUCPAPIService(ctx, kubeContext, dynamicClient, radiusNamespace, "")
	if err != nil || apiService == nil {
		return err
	}
	offSecret, err := kubeClient.CoreV1().Secrets(radiusNamespace).Get(ctx, ucpOffCertificateSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, ucpOffCertificateSecretName, err)
	}
	// Helm applied ucp-cert with the release, so one without the release's metadata was replaced since; rad does not
	// make the API server trust its CA.
	if !helmOwned(offSecret, radiusNamespace, radiusReleaseName) {
		return fmt.Errorf("Secret %s/%s is not part of Helm release %s/%s, so rad did not make APIService %s trust its CA. "+
			"Check the Secret, then run the command again", radiusNamespace, ucpOffCertificateSecretName, radiusNamespace, radiusReleaseName, ucpAPIServiceName)
	}
	offCAs, err := caCertificates(offSecret.Data[caCertificateKey])
	if err != nil {
		return fmt.Errorf("invalid Secret %s/%s ca.crt: %w", radiusNamespace, ucpOffCertificateSecretName, err)
	}
	if len(offCAs) == 0 {
		return fmt.Errorf("Secret %s/%s has no CA certificate in %s", radiusNamespace, ucpOffCertificateSecretName, caCertificateKey)
	}
	leftovers := undeclaredLeftovers(ucpOffLeftoverSecrets, declared, radiusNamespace)
	found, err := ucpOffLeftovers(ctx, kubeClient, dynamicClient, radiusNamespace, leftovers, true)
	if err != nil {
		return err
	}
	clean, err := ucpOffTrustClean(apiService, offCAs)
	if err != nil {
		return err
	}
	if clean && !hasUCPOffLeftover(found) {
		i.warnForeignUCPOffSecrets(kubeContext, radiusNamespace, found)
		return ctx.Err()
	}

	output.LogInfo("Removing the trust in %s from APIService %s now that authorization is off...", ucpAPIServerCASecretName, ucpAPIServiceName)
	if err := waitForUCPOffCertificate(ctx, kubeContext, kubeClient, radiusNamespace, offCAs); err != nil {
		return err
	}
	// cainjector may have rewritten the caBundle while rad waited, so settle even when the first read was clean.
	if err := settleUCPOffTrust(ctx, kubeContext, dynamicClient, radiusNamespace, apiService.GetUID(), offCAs); err != nil {
		return err
	}

	return i.deleteUCPOffLeftovers(ctx, kubeContext, kubeClient, dynamicClient, radiusNamespace, leftovers, false)
}

// deleteUCPOffLeftovers deletes each Secret of leftovers that is a leftover, as ucpOffLeftover decides, pinned to the
// uid and resourceVersion rad read, and warns about each that rad does not own.
func (i *Impl) deleteUCPOffLeftovers(ctx context.Context, kubeContext string, kubeClient kubernetes.Interface, dynamicClient dynamic.Interface, radiusNamespace string, leftovers []ucpOffLeftoverSecret, incompleteErr bool) error {
	for _, entry := range leftovers {
		f, err := ucpOffLeftover(ctx, kubeClient, dynamicClient, radiusNamespace, entry, !incompleteErr)
		if err != nil {
			return err
		}
		if incompleteErr && f.confirmed && f.state == ucpOffSecretIssuerReferenced {
			// The confirmed list held this CA Secret because it deleted the Issuer that signed from it first. An Issuer
			// or ClusterIssuer created since signs from it again.
			return fmt.Errorf("an Issuer or ClusterIssuer signs from Secret %s/%s again, so rad stopped before deleting the remaining objects. Run the command again to review them",
				radiusNamespace, f.secret)
		}
		if f.state != ucpOffSecretLeftover {
			if !incompleteErr && f.state == ucpOffSecretReferenced && f.certificate == "" {
				if err := i.retireUCPAPIServerTrust(ctx, kubeClient, f.object); err != nil {
					return err
				}
			}
			i.warnForeignUCPOffSecrets(kubeContext, radiusNamespace, []ucpOffLeftoverFound{f})
			continue
		}
		retain, err := checkUCPMutation(ctx, "delete", "Secret", f.object)
		if err != nil {
			return err
		}
		if retain {
			continue
		}
		err = kubeClient.CoreV1().Secrets(radiusNamespace).Delete(ctx, f.secret, metav1.DeleteOptions{Preconditions: secretPreconditions(f.object)})
		if err == nil {
			continue
		}
		if !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete Secret %s/%s: %w", radiusNamespace, f.secret, classifyCleanupDelete(err))
		}
		// The Secret changed or was deleted since rad read it: decide again from what exists now, but never delete
		// an object rad has not inspected.
		again, err := ucpOffLeftover(ctx, kubeClient, dynamicClient, radiusNamespace, f.ucpOffLeftoverSecret, !incompleteErr)
		if err != nil {
			return err
		}
		if again.state == ucpOffSecretLeftover {
			if incompleteErr {
				return fmt.Errorf("rad did not delete Secret %s/%s, which changed after rad read it. Run the command again to delete it", radiusNamespace, f.secret)
			}
			i.logInfo("Warning: Secret %s/%s changed after rad read it, so rad left it. Run the command again to remove it.", radiusNamespace, f.secret)
		} else {
			i.warnForeignUCPOffSecrets(kubeContext, radiusNamespace, []ucpOffLeftoverFound{again})
		}
	}
	return nil
}

// secretPreconditions returns delete preconditions that match only secret as rad read it.
func secretPreconditions(secret *corev1.Secret) *metav1.Preconditions {
	preconditions := &metav1.Preconditions{}
	if secret.UID != "" {
		preconditions.UID = &secret.UID
	}
	if secret.ResourceVersion != "" {
		preconditions.ResourceVersion = &secret.ResourceVersion
	}
	return preconditions
}

// hasUCPOffLeftover reports whether found has a Secret to delete, or a kept trust Secret to retire.
func hasUCPOffLeftover(found []ucpOffLeftoverFound) bool {
	for _, f := range found {
		if f.state == ucpOffSecretLeftover {
			return true
		}
		if f.state == ucpOffSecretReferenced && f.certificate == "" && f.object.Annotations[allowDirectInjectionAnnotation] == "true" {
			return true
		}
	}
	return false
}

// warnForeignUCPOffSecrets warns about each Secret of found that rad does not delete because it does not own it, or
// because it cannot read the Issuers, Certificates or workloads that would show whether anything still uses it, or
// because a live workload or Certificate references it.
func (i *Impl) warnForeignUCPOffSecrets(kubeContext, radiusNamespace string, found []ucpOffLeftoverFound) {
	for _, f := range found {
		if f.state == ucpOffSecretUnchecked {
			i.logInfo("Warning: rad did not delete Secret %s/%s because it cannot read %s. Check Issuer, Certificate and workload references before retrying",
				radiusNamespace, f.secret, f.unreadable)
			continue
		}
		if f.state == ucpOffSecretReferenced {
			i.warnReferencedUCPObject(kubeContext, radiusNamespace, "Secret", f.secret, f.user)
			continue
		}
		if f.state == ucpOffSecretUnmarked {
			i.logInfo("Warning: rad did not delete Secret %s/%s. cert-manager issued it for a Certificate named %s, but it has neither annotations %s=%s and %s=%s nor Helm metadata of release %q, so rad cannot tell whether Radius owns it. "+
				"Check whether any workload still uses it; only if unused, delete it with %s",
				radiusNamespace, f.secret, f.certificate, releaseNameAnnotation, radiusReleaseName, releaseNamespaceAnnotation, radiusNamespace, radiusReleaseName,
				kubectlCommand(kubeContext, radiusNamespace, "delete secret "+f.secret))
			continue
		}
		if f.state != ucpOffSecretForeign {
			continue
		}
		owner := fmt.Sprintf("cert-manager did not issue for Certificate %s of Helm release %q, as its annotations %s and %s show",
			f.certificate, radiusReleaseName, releaseNameAnnotation, releaseNamespaceAnnotation)
		if f.certificate == "" {
			owner = fmt.Sprintf("does not hold only a non-empty %s with annotations %s=true, %s=%s and %s=%s as rad writes it", caCertificateKey,
				allowDirectInjectionAnnotation, releaseNameAnnotation, radiusReleaseName, releaseNamespaceAnnotation, radiusNamespace)
		}
		i.logInfo("Warning: rad did not delete Secret %s/%s, which %s. Inspect its ownership, Certificate target and retention annotations; only if unused, delete it with %s",
			radiusNamespace, f.secret, owner, kubectlCommand(kubeContext, radiusNamespace, "delete secret "+f.secret))
	}
}

// ucpOffTrustClean reports whether apiService has none of the cert-manager inject annotations and its caBundle holds
// exactly the CA certificates offCAs and nothing else: a leaf certificate or any other PEM block makes it unclean.
func ucpOffTrustClean(apiService *unstructured.Unstructured, offCAs []*x509.Certificate) (bool, error) {
	for _, annotation := range ucpInjectAnnotations {
		if _, ok := apiService.GetAnnotations()[annotation]; ok {
			return false, nil
		}
	}
	encoded, _, err := unstructured.NestedString(apiService.Object, "spec", "caBundle")
	if err != nil {
		return false, err
	}
	bundle, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false, err
	}
	if len(bundle) == 0 {
		return false, nil
	}
	live, err := parseCertificateBundlePEM(bundle)
	if err != nil {
		// Treat malformed content as unclean. The caller replaces it with the
		// validated Off CA; it must never incorporate bytes from this bundle.
		return false, nil
	}
	return containsCertificates(live, offCAs) && containsCertificates(offCAs, live), nil
}

// ucpOffLeftovers returns the state of each Secret of leftovers, as ucpOffLeftover decides.
func ucpOffLeftovers(ctx context.Context, kubeClient kubernetes.Interface, dynamicClient dynamic.Interface, radiusNamespace string, leftovers []ucpOffLeftoverSecret, keepUnreadable bool) ([]ucpOffLeftoverFound, error) {
	found := []ucpOffLeftoverFound{}
	for _, leftover := range leftovers {
		f, err := ucpOffLeftover(ctx, kubeClient, dynamicClient, radiusNamespace, leftover, keepUnreadable)
		if err != nil {
			return nil, err
		}
		found = append(found, f)
	}
	return found, nil
}

// ucpOffLeftover reads the Secret of leftover and returns its state. A Secret is a leftover when no live Certificate
// targets it and rad owns it: cert-manager issued it for the recorded Certificate with this release's markers, or the
// operator confirmed that exact Secret, or, for radius-apiserver-trust, it holds
// only ca.crt and the allow-direct-injection annotation, which is what rad and the chart README's plain-Helm steps
// write. When keepUnreadable is set, an owned Secret whose Issuers or Certificates rad is Forbidden to read is
// unchecked and kept, so an upgrade by a user without cert-manager access still succeeds.
func ucpOffLeftover(ctx context.Context, kubeClient kubernetes.Interface, dynamicClient dynamic.Interface, radiusNamespace string, leftover ucpOffLeftoverSecret, keepUnreadable bool) (ucpOffLeftoverFound, error) {
	return ucpOffLeftoverAfter(ctx, kubeClient, dynamicClient, radiusNamespace, leftover, keepUnreadable, false)
}

// ucpOffLeftoverAfter is ucpOffLeftover, except that when issuerDeleted is set it decides as if Issuer
// radius-apiserver-issuer were already gone, for a caller that deletes that Issuer before the Secret.
func ucpOffLeftoverAfter(ctx context.Context, kubeClient kubernetes.Interface, dynamicClient dynamic.Interface, radiusNamespace string, leftover ucpOffLeftoverSecret, keepUnreadable, issuerDeleted bool) (ucpOffLeftoverFound, error) {
	found := ucpOffLeftoverFound{ucpOffLeftoverSecret: leftover}
	secret, err := kubeClient.CoreV1().Secrets(radiusNamespace).Get(ctx, leftover.secret, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return found, nil
	}
	if err != nil {
		return found, fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, leftover.secret, err)
	}
	found.object = secret
	if leftover.certificate == "" && isRetainedAggregationTrust(secret) {
		return found, nil
	}
	if !ownsUCPOffSecret(secret, leftover) {
		// rad keeps a Secret it does not own either way, and warns only when no workload uses it.
		user, err := objectUserOf(ctx, kubeClient, nil, radiusNamespace, "Secret", leftover.secret)
		if err == nil && user.kind == "" {
			found.state = ucpOffSecretForeign
		}
		return found, err
	}
	// unchecked keeps a Secret whose cert-manager objects rad may not read. The warning for it names what rad could
	// not read, so a Secret that the live UCP pod template references is ucpOffSecretReferenced instead.
	unchecked := func(unreadable string) (ucpOffLeftoverFound, error) {
		user, err := objectUserOf(ctx, kubeClient, nil, radiusNamespace, "Secret", leftover.secret)
		if apierrors.IsForbidden(err) {
			unreadable += fmt.Sprintf(" or the workloads in %s that could use it", radiusNamespace)
		} else if err != nil {
			return found, err
		}
		found.state = ucpOffSecretUnchecked
		if user.kind != "" {
			found.state = ucpOffSecretReferenced
			found.user = user
		}
		found.unreadable = unreadable
		return found, nil
	}
	if isRadiusCASecret(leftover.secret) {
		except := ""
		if issuerDeleted {
			except = radiusAPIServerIssuerName
		}
		signer, err := liveIssuerSignsFromExcept(ctx, dynamicClient, radiusNamespace, leftover.secret, except)
		if keepUnreadable && apierrors.IsForbidden(err) {
			return unchecked(fmt.Sprintf("the Issuers in %s or the ClusterIssuers whose spec.ca.secretName could name it", radiusNamespace))
		}
		if signer != "" {
			found.state = ucpOffSecretIssuerReferenced
		}
		if err != nil || signer != "" {
			return found, err
		}
	}
	if leftover.certificate != "" {
		// NotFound also covers a cluster without the cert-manager CRDs.
		certificate, err := dynamicClient.Resource(certManagerCertificatesResource).Namespace(radiusNamespace).Get(ctx, leftover.certificate, metav1.GetOptions{})
		if keepUnreadable && apierrors.IsForbidden(err) {
			return unchecked(fmt.Sprintf("Certificate %s/%s", radiusNamespace, leftover.certificate))
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return found, fmt.Errorf("failed to read Certificate %s/%s: %w", radiusNamespace, leftover.certificate, err)
		}
		// Only the ucp-cert Certificate of the Radius release that names another Secret, as in a chart before
		// radius-apiserver-ca, which writes ucp-mtls, no longer uses this serving Secret. Any other Certificate of the
		// same name may still use it, and a CA Secret can back an Issuer, such as radius-apiserver-issuer, whatever its
		// Certificate writes, so rad keeps the Secret, which can hold a private key.
		if err == nil {
			secretName, _, _ := unstructured.NestedString(certificate.Object, "spec", "secretName")
			if leftover.secret != ucpAPIServerTLSSecretName || secretName == "" || secretName == leftover.secret ||
				!helmOwned(certificate, radiusNamespace, radiusReleaseName) {
				return found, nil
			}
		}
	}
	// A live Certificate that targets the Secret, including radius-apiserver-trust, which no Certificate originally
	// issues, may still use it, and need not have changed it yet. A replacement pod could not start without a Secret
	// that a live workload still references.
	user, err := objectUserOf(ctx, kubeClient, dynamicClient, radiusNamespace, "Secret", leftover.secret)
	if keepUnreadable && apierrors.IsForbidden(err) {
		found.state = ucpOffSecretUnchecked
		found.unreadable = fmt.Sprintf("the Certificates and workloads in %s that could use it", radiusNamespace)
		return found, nil
	}
	if err != nil || user.kind == "Certificate" {
		return found, err
	}
	found.user = user
	switch {
	case user.kind != "":
		found.state = ucpOffSecretReferenced
	case leftover.certificate != "" && !leftover.confirmed && !markedForRelease(secret, radiusNamespace):
		found.state = ucpOffSecretUnmarked
	default:
		found.state = ucpOffSecretLeftover
	}
	return found, nil
}

// markedForRelease reports whether secret carries positive provenance for the Radius release in radiusNamespace: the
// release annotations the chart's secretTemplate sets, or the release's Helm metadata.
func markedForRelease(secret *corev1.Secret, radiusNamespace string) bool {
	return secret.Annotations[releaseNameAnnotation] == radiusReleaseName && secret.Annotations[releaseNamespaceAnnotation] == radiusNamespace ||
		helmOwned(secret, radiusNamespace, radiusReleaseName)
}

func isRadiusCASecret(name string) bool {
	return name == ucpAPIServerCASecretName || name == "radius-ca"
}

// liveIssuerSignsFrom returns the kind, Issuer or ClusterIssuer, of a live issuer whose CA is secretName in namespace,
// or "" if none is. cert-manager resolves a ClusterIssuer's CA Secret in its cluster resource namespace, a controller
// flag rad cannot read reliably, so any live ClusterIssuer naming secretName counts.
func liveIssuerSignsFrom(ctx context.Context, dynamicClient dynamic.Interface, namespace, secretName string) (string, error) {
	return liveIssuerSignsFromExcept(ctx, dynamicClient, namespace, secretName, "")
}

// liveIssuerSignsFromExcept is liveIssuerSignsFrom, except that it ignores Issuer except in namespace, for a caller
// that deletes that Issuer before the Secret.
func liveIssuerSignsFromExcept(ctx context.Context, dynamicClient dynamic.Interface, namespace, secretName, except string) (string, error) {
	for _, issuers := range []struct {
		kind, namespace, scope, except string
		resource                       schema.GroupVersionResource
	}{
		{kind: "Issuer", namespace: namespace, scope: " in " + namespace, except: except, resource: certManagerIssuersResource},
		{kind: "ClusterIssuer", resource: certManagerClusterIssuersResource},
	} {
		list, err := dynamicClient.Resource(issuers.resource).Namespace(issuers.namespace).List(ctx, metav1.ListOptions{})
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("failed to list %ss%s: %w", issuers.kind, issuers.scope, err)
		}
		for _, issuer := range list.Items {
			if issuer.GetDeletionTimestamp() != nil || (issuers.except != "" && issuer.GetName() == issuers.except) {
				continue
			}
			target, _, err := unstructured.NestedString(issuer.Object, "spec", "ca", "secretName")
			if err != nil {
				return "", fmt.Errorf("cannot determine signer of %s %s%s: %w", issuers.kind, issuer.GetName(), issuers.scope, err)
			}
			if target == secretName {
				return issuers.kind, nil
			}
		}
	}
	return "", nil
}

// liveCertificateTarget returns the name of a Certificate in namespace that targets Secret name, or "" if none does. A
// Certificate need not share its target's name. Listing can veto a confirmed delete, but cannot nominate any other
// object for deletion.
func liveCertificateTarget(ctx context.Context, client dynamic.Interface, namespace, name string) (string, error) {
	objects, err := client.Resource(certManagerCertificatesResource).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) { // cert-manager CRD not installed
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot check Certificate targets in %s: %w", namespace, err)
	}
	for _, item := range objects.Items {
		target, _, err := unstructured.NestedString(item.Object, "spec", "secretName")
		if err != nil || target == "" {
			return "", fmt.Errorf("cannot determine target of Certificate %s/%s", namespace, item.GetName())
		}
		if target == name {
			return item.GetName(), nil
		}
	}
	return "", nil
}

// ownsUCPOffSecret reports whether rad's contract owns secret, the Secret of leftover.
func ownsUCPOffSecret(secret *corev1.Secret, leftover ucpOffLeftoverSecret) bool {
	if secret.UID == "" || secret.ResourceVersion == "" || secret.DeletionTimestamp != nil ||
		secret.Annotations[helmResourcePolicyAnnotation] == "keep" || secret.Annotations["radius.io/certificate-mode"] != "" {
		return false
	}
	if leftover.certificate != "" {
		// Legacy leaf names are also legal operator CA names on token
		// charts. An old Certificate annotation is not authority to delete
		// a Secret that now holds signing material.
		if strings.HasSuffix(leftover.secret, "-mtls") && len(secret.Data[corev1.TLSCertKey]) != 0 {
			chain, err := parseCertificateBundlePEM(secret.Data[corev1.TLSCertKey])
			if err != nil || len(chain) == 0 || chain[0].IsCA {
				return false
			}
		}
		_, named := secret.Annotations[releaseNameAnnotation]
		_, namespaced := secret.Annotations[releaseNamespaceAnnotation]
		// Release markers for another release are a positive foreign claim, which even confirmation cannot override.
		if named || namespaced || leftover.secret == ucpAPIServerCASecretName || leftover.secret == ucpAPIServerTLSSecretName {
			if secret.Annotations[releaseNameAnnotation] != radiusReleaseName || secret.Annotations[releaseNamespaceAnnotation] != secret.Namespace {
				return false
			}
		}
		// Helm release metadata naming another release is a foreign claim in the same way.
		helmName, helmNamed := secret.Annotations[helmReleaseNameAnnotation]
		helmNamespace, helmNamespaced := secret.Annotations[helmReleaseNamespaceAnnotation]
		if (helmNamed || helmNamespaced) && (helmName != radiusReleaseName || helmNamespace != secret.Namespace) {
			return false
		}
		return secret.Annotations[certificateNameAnnotation] == leftover.certificate
	}
	return ownsUCPAPIServerTrust(secret, secret.Namespace)
}

// waitForUCPOffCertificate waits until every UCP pod serves the certificate in Secret ucp-cert, issued by one of
// offCAs, so removing the other CAs from the caBundle cannot make the API server reject UCP.
func waitForUCPOffCertificate(ctx context.Context, kubeContext string, kubeClient kubernetes.Interface, radiusNamespace string, offCAs []*x509.Certificate) error {
	problem, err := pollUCPAPIServer(ctx, func(ctx context.Context) (string, error) {
		problem := "no CA is given"
		for _, ca := range offCAs {
			_, p, err := ucpServingCertificate(ctx, kubeClient, radiusNamespace, ucpOffCertificateSecretName, "the CA in its "+caCertificateKey, ca)
			if err != nil || p == "" {
				return p, err
			}
			problem = p
		}
		return problem, nil
	})
	if ucpWaitTimedOut(ctx, err) {
		return fmt.Errorf("UCP does not serve the certificate in Secret %s after %s: %s. The API server still trusts %s; run the command again once %s succeeds",
			ucpOffCertificateSecretName, ucpAPIServiceTimeout, problem, ucpAPIServerCASecretName,
			kubectlCommand(kubeContext, radiusNamespace, "rollout status deployment/ucp"))
	}
	return err
}

// settleUCPOffTrust removes the cert-manager inject annotations from the UCP APIService and sets its caBundle to
// offCAs, until both hold for ucpAPIServerCASettleChecks polls in a row. It refuses an APIService that no longer has
// uid or that the Radius release in radiusNamespace no longer owns, as appliedUCPAPIService describes.
func settleUCPOffTrust(ctx context.Context, kubeContext string, dynamicClient dynamic.Interface, radiusNamespace string, uid types.UID, offCAs []*x509.Certificate) error {
	held := 0
	err := wait.PollUntilContextTimeout(ctx, ucpAPIServicePollInterval, ucpAPIServiceTimeout, true, func(ctx context.Context) (bool, error) {
		apiService, err := appliedUCPAPIService(ctx, kubeContext, dynamicClient, radiusNamespace, uid)
		if err != nil {
			return false, err
		}
		if apiService == nil {
			return true, nil
		}
		clean, err := ucpOffTrustClean(apiService, offCAs)
		if err != nil {
			return false, err
		}
		if clean {
			held++
			return held >= ucpAPIServerCASettleChecks, nil
		}
		held = 0
		patch, err := ucpOffTrustPatch(apiService, offCAs)
		if err != nil {
			return false, err
		}
		if _, err := checkUCPMutation(ctx, "patch", "APIService", apiService); err != nil {
			return false, err
		}
		_, err = dynamicClient.Resource(apiServicesResource).Patch(ctx, ucpAPIServiceName, types.JSONPatchType, patch, metav1.PatchOptions{FieldManager: FieldManager})
		// A failed uid or resourceVersion test, or a concurrent write, means the APIService changed since rad read it.
		if apierrors.IsInvalid(err) || apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("failed to update APIService %s: %w", ucpAPIServiceName, err)
		}
		return false, nil
	})
	if ucpWaitTimedOut(ctx, err) {
		return fmt.Errorf("APIService %s still has a cert-manager inject annotation or trusts a CA other than the one in Secret %s after %s; check it with %s, then run the command again",
			ucpAPIServiceName, ucpOffCertificateSecretName, ucpAPIServiceTimeout, kubectlCommand(kubeContext, "", "get apiservice "+ucpAPIServiceName+" -o yaml"))
	}
	return err
}

// ucpOffTrustPatch returns a JSON patch that removes the cert-manager inject annotations of apiService and sets its
// caBundle to offCAs, and applies only while apiService has the uid and resourceVersion that rad read.
func ucpOffTrustPatch(apiService *unstructured.Unstructured, offCAs []*x509.Certificate) ([]byte, error) {
	return ucpTrustPatch(apiService, offCAs, true)
}

func ucpTrustPatch(apiService *unstructured.Unstructured, cas []*x509.Certificate, removeInjection bool) ([]byte, error) {
	operations := []map[string]any{}
	if uid := string(apiService.GetUID()); uid != "" {
		operations = append(operations, map[string]any{"op": "test", "path": "/metadata/uid", "value": uid})
	}
	if resourceVersion := apiService.GetResourceVersion(); resourceVersion != "" {
		operations = append(operations, map[string]any{"op": "test", "path": "/metadata/resourceVersion", "value": resourceVersion})
	}
	if removeInjection {
		for _, annotation := range ucpInjectAnnotations {
			if _, ok := apiService.GetAnnotations()[annotation]; ok {
				operations = append(operations, map[string]any{"op": "remove", "path": "/metadata/annotations/" + jsonPointerEscape(annotation)})
			}
		}
	}
	operations = append(operations, map[string]any{"op": "add", "path": "/spec/caBundle", "value": base64.StdEncoding.EncodeToString(encodeCertificates(cas))})
	return json.Marshal(operations)
}

// jsonPointerEscape escapes token for use in a JSON pointer (RFC 6901).
func jsonPointerEscape(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~", "~0"), "/", "~1")
}

func undeclaredLeftovers(inventory []ucpOffLeftoverSecret, declared manifestObjectSet, namespace string) []ucpOffLeftoverSecret {
	var leftovers []ucpOffLeftoverSecret
	for _, entry := range inventory {
		if !declared.declaresSecret(namespace, entry.secret) {
			leftovers = append(leftovers, entry)
		}
	}
	return leftovers
}

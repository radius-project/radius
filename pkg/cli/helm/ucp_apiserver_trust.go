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
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"
)

const (
	// ucpAPIServerTrustSecretName is the permanent public-only injection source.
	// Ordinary reconciliation must not delete it or discover trust from a signer.
	ucpAPIServerTrustSecretName = "radius-apiserver-trust"

	// ucpAPIServerTransitionSecretName is the rad-owned injection source that holds old and new CAs while authorization
	// switches between Off and on and radius-apiserver-trust is a retained bootstrap source that rad must not rewrite.
	// rad deletes it once the switch completes.
	ucpAPIServerTransitionSecretName = "radius-apiserver-transition"

	// ucpAPIServerCASecretName is the signing Secret, not an APIService injection source.
	ucpAPIServerCASecretName = "radius-apiserver-ca"

	// injectCAFromSecretAnnotation names the Secret whose ca.crt cert-manager's cainjector copies into the APIService.
	injectCAFromSecretAnnotation = "cert-manager.io/inject-ca-from-secret"

	// ucpAPIServerTLSSecretName is the Secret of UCP's aggregated API certificate when authorization is on.
	ucpAPIServerTLSSecretName = "ucp-apiserver-tls"

	// ucpOffCertificateSecretName is the Secret of UCP's aggregated API certificate that the chart generates from
	// ucp-ca when authorization is off.
	ucpOffCertificateSecretName = "ucp-cert"

	// ucpCertificateVolumeName is the volume of the ucp Deployment that mounts UCP's aggregated API certificate.
	ucpCertificateVolumeName = "cert"

	// ucpCertificateHashAnnotation on the pod template of the ucp Deployment holds the hash of the ucp-cert certificate
	// that rad applied before authorization turns off, so the Deployment rolls out again when that certificate changes.
	ucpCertificateHashAnnotation = "radapp.io/ucp-cert-sha256"

	// allowDirectInjectionAnnotation lets cert-manager's cainjector copy ca.crt of a Secret into an APIService.
	allowDirectInjectionAnnotation = "cert-manager.io/allow-direct-injection"

	caCertificateKey = "ca.crt"

	// ucpAPIServerCASettleChecks is how many polls in a row must find the APIService caBundle holding only
	// radius-apiserver-ca before rad stops correcting a stale write from cainjector.
	ucpAPIServerCASettleChecks = 3
)

// ucpAPIServerCASource is the inject-ca-from-secret value that makes cainjector copy radius-apiserver-ca.
func ucpAPIServerCASource(radiusNamespace string) string {
	return radiusNamespace + "/" + ucpAPIServerTrustSecretName
}

// injectUCPAPIServerCA makes cainjector copy ca.crt of radius-apiserver-ca into the UCP APIService with uid, and sets
// the caBundle to it now so the API server does not wait for cainjector.
func injectUCPAPIServerCA(ctx context.Context, kubeContext string, dynamicClient dynamic.Interface, radiusNamespace string, uid types.UID, caBundle []byte) error {
	err := patchAppliedUCPAPIService(ctx, kubeContext, dynamicClient, radiusNamespace, uid,
		map[string]any{injectCAFromSecretAnnotation: ucpAPIServerCASource(radiusNamespace)}, caBundle)
	if err != nil {
		return fmt.Errorf("failed to point APIService %s at Secret %s: %w", ucpAPIServiceName, ucpAPIServerCASource(radiusNamespace), err)
	}
	return nil
}

// appliedUCPAPIService reads the UCP APIService after Helm applied the Radius release and checks, as
// releaseUCPAPIService does before Helm, that the release in radiusNamespace still owns it and that it routes to a
// Service in radiusNamespace. When uid is not empty it also refuses an APIService with another uid, which replaced
// the one rad checked earlier, even if it has the same Helm metadata. It returns nil when the APIService does not
// exist.
func appliedUCPAPIService(ctx context.Context, kubeContext string, dynamicClient dynamic.Interface, radiusNamespace string, uid types.UID) (*unstructured.Unstructured, error) {
	apiService, err := dynamicClient.Resource(apiServicesResource).Get(ctx, ucpAPIServiceName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read APIService %s: %w", ucpAPIServiceName, err)
	}
	check := kubectlCommand(kubeContext, "", "get apiservice "+ucpAPIServiceName+" -o yaml")
	if uid != "" && apiService.GetUID() != uid {
		return nil, fmt.Errorf("APIService %s was replaced after Helm applied the Radius release, so rad will not change it. "+
			"Check which installation owns it with %s, then run the command again", ucpAPIServiceName, check)
	}
	if problem := foreignUCPAPIServiceProblem(apiService, radiusNamespace, radiusReleaseName); problem != "" {
		return nil, fmt.Errorf("APIService %s %s, so rad will not change it. Helm has applied the Radius release; "+
			"check which installation owns the APIService with %s, then run the command again", ucpAPIServiceName, problem, check)
	}
	return apiService, nil
}

// patchAppliedUCPAPIService sets the caBundle of the UCP APIService with uid to caBundle, and sets annotations when not
// nil. It reads the APIService with appliedUCPAPIService first and sends the uid and resourceVersion it read with the
// patch, so the API server rejects the patch if the APIService changed in between; it retries such a conflict with a
// fresh read. It does nothing when the APIService does not exist; the wait that follows reports that.
func patchAppliedUCPAPIService(ctx context.Context, kubeContext string, dynamicClient dynamic.Interface, radiusNamespace string, uid types.UID, annotations map[string]any, caBundle []byte) error {
	var guardErr error
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		apiService, err := appliedUCPAPIService(ctx, kubeContext, dynamicClient, radiusNamespace, uid)
		if err != nil || apiService == nil {
			return err
		}
		metadata := map[string]any{"uid": apiService.GetUID(), "resourceVersion": apiService.GetResourceVersion()}
		if annotations != nil {
			metadata["annotations"] = annotations
		}
		patch, err := json.Marshal(map[string]any{
			"metadata": metadata,
			"spec":     map[string]any{"caBundle": base64.StdEncoding.EncodeToString(caBundle)},
		})
		if err != nil {
			return err
		}
		if _, guardErr = checkUCPMutation(ctx, "patch", "APIService", apiService); guardErr != nil {
			return nil
		}
		_, err = dynamicClient.Resource(apiServicesResource).Patch(ctx, ucpAPIServiceName, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: FieldManager})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
	if guardErr != nil {
		return guardErr
	}
	return err
}

// settleUCPAPIServerCA waits until the APIService caBundle holds ca.crt of radius-apiserver-ca and no other
// certificate, other than expired ones, for ucpAPIServerCASettleChecks polls in a row. cainjector merges
// ca.crt into the caBundle it reads from its cache and only drops expired certificates, so a reconcile that read the
// APIService before rad switched it can write an earlier CA, such as ucp-ca, back and keep it trusted. rad sets the
// caBundle to ca.crt again whenever that happens.

// extraCertificates counts the unexpired certificates in bundle that allowed does not hold.
func extraCertificates(bundle, allowed []byte) (int, error) {
	anchors, err := parseCertificateBundlePEM(allowed)
	if err != nil {
		return 0, fmt.Errorf("invalid allowed bundle: %w", err)
	}
	if len(bundle) == 0 {
		return 0, nil
	}
	certs, err := parseCertificateBundlePEM(bundle)
	if err != nil {
		return 0, err
	}
	known := map[string]bool{}
	for _, cert := range anchors {
		known[string(cert.Raw)] = true
	}
	now := time.Now()
	extra := 0
	for _, cert := range certs {
		if !known[string(cert.Raw)] && !now.After(cert.NotAfter) {
			extra++
		}
	}
	return extra, nil
}

// deleteUCPAPIServerTrust deletes a trust Secret left by an interrupted upgrade, after Helm uninstalls Radius.
func (i *Impl) deleteUCPAPIServerTrust(ctx context.Context, kubeContext, radiusNamespace string) error {
	kubeClient, err := i.ucpAPIServerTrustKubeClient(kubeContext)
	if err != nil {
		return err
	}
	return i.deleteOwnedUCPAPIServerTrust(ctx, kubeContext, kubeClient, radiusNamespace)
}

// keepReferencedUCPObject reports whether rad must keep the Secret or ConfigMap, as kind names, because an object
// still uses it, as objectUserOf decides, and then warns how to delete it once nothing does. A running or replacement
// pod could fail without it, so every path that deletes an object rad owns checks it first.
func (i *Impl) keepReferencedUCPObject(ctx context.Context, kubeContext string, kubeClient kubernetes.Interface, certificates dynamic.Interface, radiusNamespace, kind, name string) (bool, error) {
	user, err := objectUserOf(ctx, kubeClient, certificates, radiusNamespace, kind, name)
	if err != nil || user.kind == "" {
		return false, err
	}
	i.warnReferencedUCPObject(kubeContext, radiusNamespace, kind, name, user)
	return true, nil
}

const (
	defaultPurgeReferenceTimeout = 2 * time.Minute
	defaultPurgeReferencePoll    = 2 * time.Second
)

// awaitUnreferencedUCPObject returns the object that still uses the Secret or ConfigMap, as kind names, as
// objectUserOf decides, after waiting a bounded time for it to go, and warns about it; it returns the zero objectUser
// once nothing uses it. Helm returns from an uninstall before the garbage collector deletes the ReplicaSets and Pods
// of the Deployments it removed, and those still count as users until then, so a caller that would fail on a user
// waits for them instead.
func (i *Impl) awaitUnreferencedUCPObject(ctx context.Context, kubeContext string, kubeClient kubernetes.Interface, certificates dynamic.Interface, radiusNamespace, kind, name string) (objectUser, error) {
	timeout, poll := i.purgeReferenceTimeout, i.purgeReferencePoll
	if timeout <= 0 {
		timeout = defaultPurgeReferenceTimeout
	}
	if poll <= 0 {
		poll = defaultPurgeReferencePoll
	}
	// The timeout bounds the Kubernetes requests as well as the polling, so a stalled request cannot block the caller.
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	user, err := objectUserOf(waitCtx, kubeClient, certificates, radiusNamespace, kind, name)
	for waited := false; err == nil && user.kind != ""; waited = true {
		if !waited {
			i.logInfo("Waiting up to %s for %s to stop using %s %s/%s...", timeout, user, kind, radiusNamespace, name)
		}
		select {
		case <-waitCtx.Done():
		case <-time.After(poll):
		}
		if waitCtx.Err() != nil {
			break
		}
		next, nextErr := objectUserOf(waitCtx, kubeClient, certificates, radiusNamespace, kind, name)
		if nextErr != nil && waitCtx.Err() != nil {
			// The timeout interrupted the lookup, so the last user found still stands.
			break
		}
		user, err = next, nextErr
	}
	if ctx.Err() != nil {
		return objectUser{}, ctx.Err()
	}
	if err != nil {
		if waitCtx.Err() != nil {
			return objectUser{}, fmt.Errorf("checking whether anything uses %s %s/%s did not finish within %s: %w", kind, radiusNamespace, name, timeout, err)
		}
		return objectUser{}, err
	}
	if user.kind == "" {
		return objectUser{}, nil
	}
	i.warnReferencedUCPObject(kubeContext, radiusNamespace, kind, name, user)
	return user, nil
}

func (i *Impl) warnReferencedUCPObject(kubeContext, radiusNamespace, kind, name string, user objectUser) {
	i.logInfo("Warning: rad did not delete %s %s/%s, which %s still uses. Once nothing uses it, delete it with %s",
		kind, radiusNamespace, name, user, kubectlCommand(kubeContext, radiusNamespace, "delete "+strings.ToLower(kind)+" "+name))
}

// deleteOwnedUCPAPIServerTrust deletes the trust Secret if rad owns it, as ownsUCPAPIServerTrust decides, pinned to
// the uid and resourceVersion rad read. It keeps a Secret that rad does not own, that a live workload or Pod
// references, as objectUserOf decides, or that changed or was recreated after rad read it, and warns about it.
func (i *Impl) deleteOwnedUCPAPIServerTrust(ctx context.Context, kubeContext string, kubeClient kubernetes.Interface, radiusNamespace string) error {
	ctx = withUCPMutationGuard(ctx, i.ucpMutationGuard)
	secrets := kubeClient.CoreV1().Secrets(radiusNamespace)
	read := func() (*corev1.Secret, error) {
		secret, err := secrets.Get(ctx, ucpAPIServerTrustSecretName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, ucpAPIServerTrustSecretName, err)
		}
		return secret, nil
	}
	secret, err := read()
	if err != nil || secret == nil {
		return err
	}
	if isRetainedAggregationTrust(secret) {
		i.logInfo("Keeping certificate lifecycle public trust Secret %s/%s after uninstall or reconciliation; its Helm keep policy requires explicit lifecycle cleanup",
			radiusNamespace, ucpAPIServerTrustSecretName)
		return nil
	}
	if !ownsUCPAPIServerTrust(secret, radiusNamespace) {
		i.warnForeignUCPAPIServerTrust(kubeContext, radiusNamespace)
		return nil
	}
	// cert-manager never writes a Secret that holds only ca.crt, as rad owns it, so no Certificate is checked.
	keep, err := i.keepReferencedUCPObject(ctx, kubeContext, kubeClient, nil, radiusNamespace, "Secret", ucpAPIServerTrustSecretName)
	if err != nil {
		return err
	}
	if keep {
		return i.retireUCPAPIServerTrust(ctx, kubeClient, secret)
	}
	retain, err := checkUCPMutation(ctx, "delete", "Secret", secret)
	if err != nil || retain {
		return err
	}
	err = secrets.Delete(ctx, ucpAPIServerTrustSecretName, metav1.DeleteOptions{Preconditions: secretPreconditions(secret)})
	if err == nil {
		return nil
	}
	if !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete Secret %s/%s: %w", radiusNamespace, ucpAPIServerTrustSecretName, err)
	}
	// The Secret changed between the read and the delete. Decide again from what is there now.
	secret, err = read()
	if err != nil || secret == nil {
		return err
	}
	if isRetainedAggregationTrust(secret) {
		i.logInfo("Keeping certificate lifecycle public trust Secret %s/%s, which changed after rad read it",
			radiusNamespace, ucpAPIServerTrustSecretName)
		return nil
	}
	if !ownsUCPAPIServerTrust(secret, radiusNamespace) {
		i.warnForeignUCPAPIServerTrust(kubeContext, radiusNamespace)
		return nil
	}
	i.logInfo("Warning: rad did not delete Secret %s/%s, which changed after rad read it. Run the command again to delete it",
		radiusNamespace, ucpAPIServerTrustSecretName)
	return nil
}

// ownsUCPAPIServerTrust accepts active and retired transient trust. Only the active form authorizes injection.
func ownsUCPAPIServerTrust(secret *corev1.Secret, radiusNamespace string) bool {
	injection, ok := secret.Annotations[allowDirectInjectionAnnotation]
	return !isRetainedAggregationTrust(secret) && len(secret.Data[caCertificateKey]) > 0 && len(secret.Data) == 1 && (!ok || injection == "true") &&
		secret.Annotations[releaseNameAnnotation] == radiusReleaseName && secret.Annotations[releaseNamespaceAnnotation] == radiusNamespace
}

func activeUCPAPIServerTrust(secret *corev1.Secret, namespace string) bool {
	return ownsUCPAPIServerTrust(secret, namespace) && secret.Annotations[allowDirectInjectionAnnotation] == "true"
}

func (i *Impl) retireUCPAPIServerTrust(ctx context.Context, kube kubernetes.Interface, secret *corev1.Secret) error {
	if !activeUCPAPIServerTrust(secret, secret.Namespace) {
		return nil
	}
	if _, err := checkUCPMutation(ctx, "update", "Secret", secret); err != nil {
		return err
	}
	retired := secret.DeepCopy()
	delete(retired.Annotations, allowDirectInjectionAnnotation)
	_, err := kube.CoreV1().Secrets(secret.Namespace).Update(ctx, retired, metav1.UpdateOptions{})
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		i.logInfo("Warning: rad did not retire Secret %s/%s, which changed after rad read it. Run the command again so the API server cannot trust its earlier CAs again", secret.Namespace, secret.Name)
		return nil
	}
	return err
}

func isRetainedAggregationTrust(secret *corev1.Secret) bool {
	_, pinned := secret.Annotations["radius.io/certificate-mode"]
	return pinned
}

// foreignUCPAPIServerTrustProblem describes a trust Secret that rad does not own.
func foreignUCPAPIServerTrustProblem(radiusNamespace string) string {
	return foreignUCPAPIServerTrustProblemNamed(radiusNamespace, ucpAPIServerTrustSecretName)
}

func foreignUCPAPIServerTrustProblemNamed(radiusNamespace, name string) string {
	return fmt.Sprintf("Secret %s/%s does not hold only a non-empty %s with annotations %s=true, %s=%s and %s=%s as rad writes it",
		radiusNamespace, name, caCertificateKey, allowDirectInjectionAnnotation,
		releaseNameAnnotation, radiusReleaseName, releaseNamespaceAnnotation, radiusNamespace)
}

func overlapTrustError(trust *corev1.Secret, kubeContext, namespace, target string) error {
	if isRetainedAggregationTrust(trust) {
		return fmt.Errorf("preserve retained aggregation trust Secret %s/%s; use the certificate lifecycle before staging overlap", namespace, trust.Name)
	}
	return fmt.Errorf("%s, so rad cannot use it to keep the API server trusting UCP while UCP moves to %s. Helm has not changed Radius. "+
		"If nothing else uses the Secret, delete it with %s, then run the command again",
		foreignUCPAPIServerTrustProblem(namespace), target, kubectlCommand(kubeContext, namespace, "delete secret "+trust.Name))
}

// warnForeignUCPAPIServerTrust warns that rad left a trust Secret it does not own unchanged.
func (i *Impl) warnForeignUCPAPIServerTrust(kubeContext, radiusNamespace string) {
	i.logInfo("Warning: %s, so rad did not use, change or delete it. If nothing else uses it, delete it with %s",
		foreignUCPAPIServerTrustProblem(radiusNamespace), kubectlCommand(kubeContext, radiusNamespace, "delete secret "+ucpAPIServerTrustSecretName))
}

func (i *Impl) ucpAPIServerTrustKubeClient(kubeContext string) (kubernetes.Interface, error) {
	newClient := i.newUCPAPIServerTrustClient
	if newClient == nil {
		newClient = func(kubeContext string) (kubernetes.Interface, error) {
			kubeClient, _, err := newCertManagerClients(kubeContext)
			return kubeClient, err
		}
	}
	kubeClient, err := newClient(kubeContext)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}
	return kubeClient, nil
}

func (i *Impl) ucpAPIServerTrustClients(kubeContext string) (kubernetes.Interface, dynamic.Interface, error) {
	kubeClient, err := i.ucpAPIServerTrustKubeClient(kubeContext)
	if err != nil {
		return nil, nil, err
	}
	newDynamicClient := i.newCertManagerDynamicClient
	if newDynamicClient == nil {
		newDynamicClient = newCertManagerDynamicClient
	}
	dynamicClient, err := newDynamicClient(kubeContext)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}
	return kubeClient, dynamicClient, nil
}

// readUCPAPIServerCA returns the CA certificate in tls.crt of radius-apiserver-ca and the ca.crt cainjector copies
// into the APIService, or describes why they are not usable. ca.crt must hold only CA certificates, including the
// one in tls.crt, and the Secret must allow cainjector to copy it.
func readLegacyUCPAPIServerCA(ctx context.Context, client kubernetes.Interface, radiusNamespace, releaseName string) (*x509.Certificate, []byte, string, error) {
	cert, bundle, problem, err := readUCPAPIServerSigner(ctx, client, radiusNamespace, releaseName)
	if err != nil || cert == nil {
		return nil, nil, problem, err
	}
	// Retained signers may need renewal, but an expired CA must never enter live trust.
	if now := time.Now(); now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, nil, "its tls.crt CA is expired or not yet valid", nil
	}
	return cert, bundle, "", nil
}

// readUCPAPIServerSigner checks the retained signing identity independently of
// validity, so Helm can recreate its Certificate and cert-manager can renew it.
func readUCPAPIServerSigner(ctx context.Context, client kubernetes.Interface, radiusNamespace, releaseName string) (*x509.Certificate, []byte, string, error) {
	secret, err := client.CoreV1().Secrets(radiusNamespace).Get(ctx, ucpAPIServerCASecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil, "it does not exist", nil
	}
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, ucpAPIServerCASecretName, err)
	}
	if err := validateUCPAPIServerCAOwnership(secret, radiusNamespace, releaseName); err != nil {
		return nil, nil, "", err
	}
	cert, err := firstCertificate(secret.Data[corev1.TLSCertKey])
	if err != nil {
		return nil, nil, "its tls.crt has no certificate: " + err.Error(), nil
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return nil, nil, "its tls.crt is not a CA certificate", nil
	}
	if _, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey]); err != nil {
		return nil, nil, "its tls.crt and tls.key are not a matching signing pair: " + err.Error(), nil
	}
	bundle := secret.Data[caCertificateKey]
	cas, err := parseCertificateBundlePEM(bundle)
	if err != nil {
		return nil, nil, "", fmt.Errorf("invalid Secret %s/%s: its ca.crt does not hold only CA certificates: %w", radiusNamespace, ucpAPIServerCASecretName, err)
	}
	for _, ca := range cas {
		if !ca.BasicConstraintsValid || !ca.IsCA {
			return nil, nil, "its ca.crt does not hold only CA certificates", nil
		}
	}
	if len(unionCertificates(cas, []*x509.Certificate{cert})) != len(cas) {
		return nil, nil, "its ca.crt does not hold the CA certificate in tls.crt", nil
	}
	if err := validateUCPAPIServerRenewal(cert, cas); err != nil {
		return nil, nil, "", err
	}
	retained, err := retainedUCPAPIServerTrust(ctx, client, radiusNamespace, releaseName)
	if err != nil {
		return nil, nil, "", err
	}
	if retained != nil {
		pins, err := parseCertificateBundlePEM(retained.Data[caCertificateKey])
		if err != nil {
			return nil, nil, "", fmt.Errorf("invalid retained aggregation trust: %w", err)
		}
		if err := validateUCPAPIServerRenewal(cert, pins); err != nil {
			return nil, nil, "", err
		}
	}
	if secret.Annotations[allowDirectInjectionAnnotation] != "true" {
		return nil, nil, fmt.Sprintf("it does not have annotation %s: \"true\", which the Certificate's secretTemplate sets", allowDirectInjectionAnnotation), nil
	}
	// cainjector copies ca.crt as it is, so it was checked above to hold nothing else; rad writes only the certificates.
	return cert, encodeCertificates(cas), "", nil
}

// ucpServingCertificate returns UCP's API server certificate in Secret secretName once the ucp Deployment has rolled
// out with that Secret mounted and caName's certificate ca issued it, or describes why it is not yet.
func ucpServingCertificate(ctx context.Context, client kubernetes.Interface, radiusNamespace, secretName, caName string, ca *x509.Certificate) (*x509.Certificate, string, error) {
	deployment, err := client.AppsV1().Deployments(radiusNamespace).Get(ctx, "ucp", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, "Deployment ucp does not exist", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("failed to read Deployment %s/ucp: %w", radiusNamespace, err)
	}
	if !ucpRolledOut(deployment) {
		return nil, "Deployment ucp has not finished rolling out", nil
	}
	if mounted := ucpCertificateSecret(deployment); mounted != "" && mounted != secretName {
		return nil, fmt.Sprintf("Deployment ucp mounts Secret %q instead of %s", mounted, secretName), nil
	}

	secret, err := client.CoreV1().Secrets(radiusNamespace).Get(ctx, secretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, "Secret " + secretName + " does not exist", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, secretName, err)
	}
	chain, err := certificateChain(secret.Data[corev1.TLSCertKey])
	if err != nil {
		return nil, "Secret " + secretName + " has no certificate", nil
	}
	leaf := chain[0]
	if !verifiesUCPCertificate(leaf, chain[1:], ca, radiusNamespace) {
		return nil, "the certificate in Secret " + secretName + " is not issued by " + caName, nil
	}
	return leaf, "", nil
}

// ucpCertificateSecret returns the Secret that deployment mounts as UCP's API server certificate, or "" if it mounts
// none, as before the chart named the volume.
func ucpCertificateSecret(deployment *appsv1.Deployment) string {
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.Name == ucpCertificateVolumeName && volume.Secret != nil {
			return volume.Secret.SecretName
		}
	}
	return ""
}

// verifiesUCPCertificate reports whether leaf chains to ca, through intermediates if any, for UCP's Service name and is
// valid now. intermediates are the certificates after the leaf in tls.crt, which UCP serves with it; only ca is trusted.
func verifiesUCPCertificate(leaf *x509.Certificate, intermediates []*x509.Certificate, ca *x509.Certificate, radiusNamespace string) bool {
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	pool := x509.NewCertPool()
	for _, cert := range intermediates {
		pool.AddCert(cert)
	}
	_, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: pool,
		DNSName:       "ucp." + radiusNamespace + ".svc",
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err == nil
}

// readUCPAPIServerTrust returns the trust Secret, or nil if it does not exist, and, if rad owns it, the CA
// certificates in it.
func readUCPAPIServerTrust(ctx context.Context, client kubernetes.Interface, radiusNamespace string) ([]*x509.Certificate, *corev1.Secret, error) {
	return readUCPAPIServerTrustNamed(ctx, client, radiusNamespace, ucpAPIServerTrustSecretName)
}

// readUCPAPIServerTrustNamed is readUCPAPIServerTrust for the injection source called name.
func readUCPAPIServerTrustNamed(ctx context.Context, client kubernetes.Interface, radiusNamespace, name string) ([]*x509.Certificate, *corev1.Secret, error) {
	secret, err := client.CoreV1().Secrets(radiusNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read Secret %s/%s: %w", radiusNamespace, name, err)
	}
	if !activeUCPAPIServerTrust(secret, radiusNamespace) {
		return nil, secret, nil
	}
	cas, err := caCertificates(secret.Data[caCertificateKey])
	if err != nil {
		return nil, secret, fmt.Errorf("invalid Secret %s/%s ca.crt: %w", radiusNamespace, name, err)
	}
	return cas, secret, nil
}

// writeUCPAPIServerTrust stores the CA certificates in ca.crt of the trust Secret, which holds no other data. It
// returns the PEM bundle. It returns an error, and changes nothing, if a trust Secret that rad does not own exists.
func writeUCPAPIServerTrust(ctx context.Context, client kubernetes.Interface, radiusNamespace string, cas []*x509.Certificate) ([]byte, error) {
	return writeUCPAPIServerTrustNamed(ctx, client, radiusNamespace, ucpAPIServerTrustSecretName, cas)
}

// writeUCPAPIServerTrustNamed is writeUCPAPIServerTrust for the injection source called name.
func writeUCPAPIServerTrustNamed(ctx context.Context, client kubernetes.Interface, radiusNamespace, name string, cas []*x509.Certificate) ([]byte, error) {
	bundle := encodeCertificates(cas)
	secrets := client.CoreV1().Secrets(radiusNamespace)
	var foreign bool
	err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		var rejected *ucpMutationGuardError
		if errors.As(err, &rejected) {
			return false
		}
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		var err error
		foreign, err = writeUCPAPIServerTrustOnce(ctx, secrets, radiusNamespace, name, bundle)
		return err
	})
	if foreign {
		return nil, fmt.Errorf("%s, so rad does not change it", foreignUCPAPIServerTrustProblemNamed(radiusNamespace, name))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to write Secret %s/%s: %w", radiusNamespace, name, err)
	}
	return bundle, nil
}

// writeUCPAPIServerTrustOnce writes bundle to the trust Secret, or reports that rad does not own the Secret there. An
// update carries the resourceVersion rad read, so it fails rather than overwrite a Secret that changed since.
func writeUCPAPIServerTrustOnce(ctx context.Context, secrets typedcorev1.SecretInterface, radiusNamespace, name string, bundle []byte) (bool, error) {
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		created := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: radiusNamespace,
				Labels:    map[string]string{"app.kubernetes.io/name": "ucp", "app.kubernetes.io/part-of": "radius"},
				Annotations: map[string]string{
					allowDirectInjectionAnnotation: "true",
					releaseNameAnnotation:          radiusReleaseName,
					releaseNamespaceAnnotation:     radiusNamespace,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{caCertificateKey: bundle},
		}
		if _, err := checkUCPMutation(ctx, "create", "Secret", created); err != nil {
			return false, err
		}
		_, err = secrets.Create(ctx, created, metav1.CreateOptions{})
		return false, err
	}
	if err != nil {
		return false, err
	}
	if isRetainedAggregationTrust(secret) {
		return false, fmt.Errorf("preserve retained aggregation trust Secret %s/%s; use the certificate lifecycle instead of overwriting its public CA", radiusNamespace, name)
	}
	if !ownsUCPAPIServerTrust(secret, radiusNamespace) {
		return true, nil
	}
	if bytes.Equal(secret.Data[caCertificateKey], bundle) && activeUCPAPIServerTrust(secret, radiusNamespace) {
		return false, nil
	}
	secret.Data = map[string][]byte{caCertificateKey: bundle}
	secret.Annotations[allowDirectInjectionAnnotation] = "true"
	if _, err := checkUCPMutation(ctx, "update", "Secret", secret); err != nil {
		return false, err
	}
	_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
	return false, err
}

// caCertificates returns the CA certificates in a PEM bundle and drops anything else, such as leaf certificates.
func caCertificates(bundle []byte) ([]*x509.Certificate, error) {
	if len(bundle) == 0 {
		return nil, nil // An APIService may still be waiting for its first injection.
	}
	certs, err := parseCertificateBundlePEM(bundle)
	if err != nil {
		return nil, err
	}
	var cas []*x509.Certificate
	for _, cert := range certs {
		if !cert.BasicConstraintsValid || !cert.IsCA {
			continue
		}
		cas = unionCertificates(cas, []*x509.Certificate{cert})
	}
	return cas, nil
}

// certificateChain returns every certificate in bundle, the leaf first, or an error if it has none or one that does
// not parse.
func certificateChain(bundle []byte) ([]*x509.Certificate, error) {
	var chain []*x509.Certificate
	for {
		var block *pem.Block
		block, bundle = pem.Decode(bundle)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		chain = append(chain, cert)
	}
	if len(chain) == 0 {
		return nil, fmt.Errorf("no PEM certificate")
	}
	return chain, nil
}

func firstCertificate(bundle []byte) (*x509.Certificate, error) {
	certs, err := parseCertificateBundlePEM(bundle)
	if err != nil {
		return nil, err
	}
	return certs[0], nil
}

// unionCertificates returns certs followed by the certificates of more that are not in certs.
func unionCertificates(certs, more []*x509.Certificate) []*x509.Certificate {
	result := append([]*x509.Certificate{}, certs...)
	for _, cert := range more {
		found := false
		for _, existing := range result {
			if existing.Equal(cert) {
				found = true
				break
			}
		}
		if !found {
			result = append(result, cert)
		}
	}
	return result
}

func encodeCertificates(certs []*x509.Certificate) []byte {
	var buf bytes.Buffer
	for _, cert := range certs {
		_ = pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	}
	return buf.Bytes()
}

func ucpAPIServerTrustSource(radiusNamespace string) string {
	return radiusNamespace + "/" + ucpAPIServerTrustSecretName
}

// objectUser is an object that may still use a Secret or ConfigMap.
type objectUser struct{ kind, name string }

func (u objectUser) String() string { return u.kind + " " + u.name }

// objectUserOf returns an object in namespace that may still use the Secret or ConfigMap, as kind names, called name,
// or the zero objectUser if none does. A pod can only use a Secret or ConfigMap of its own namespace. rad counts a live
// Certificate that targets the Secret, when certificates is not nil, and any nonterminal Pod, unfinished Job, or live
// Deployment, StatefulSet, DaemonSet, CronJob or ReplicaSet whose pod spec references the object, whoever owns them.
// A Deployment keeps its earlier ReplicaSets scaled to zero, which create no Pods, so a controlled ReplicaSet counts
// only while it wants replicas. If rad cannot list any of these, it returns the error, so the caller keeps the object.
func objectUserOf(ctx context.Context, kube kubernetes.Interface, certificates dynamic.Interface, namespace, kind, name string) (objectUser, error) {
	if kind == "Secret" && certificates != nil {
		certificate, err := liveCertificateTarget(ctx, certificates, namespace, name)
		if err != nil {
			return objectUser{}, err
		}
		if certificate != "" {
			return objectUser{kind: "Certificate", name: certificate}, nil
		}
	}
	var user objectUser
	uses := func(userKind string, object metav1.Object, spec *corev1.PodSpec, active bool) bool {
		if active && object.GetDeletionTimestamp() == nil && podSpecReferences(spec, kind, name) {
			user = objectUser{kind: userKind, name: object.GetName()}
		}
		return user.kind != ""
	}
	listErr := func(kinds string, err error) error {
		return fmt.Errorf("failed to list %s in %s: %w", kinds, namespace, err)
	}
	pods, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return objectUser{}, listErr("Pods", err)
	}
	for i := range pods.Items {
		phase := pods.Items[i].Status.Phase
		if uses("Pod", &pods.Items[i], &pods.Items[i].Spec, phase != corev1.PodSucceeded && phase != corev1.PodFailed) {
			return user, nil
		}
	}
	replicaSets, err := kube.AppsV1().ReplicaSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return objectUser{}, listErr("ReplicaSets", err)
	}
	for i := range replicaSets.Items {
		replicaSet := &replicaSets.Items[i]
		active := metav1.GetControllerOf(replicaSet) == nil || replicaSet.Spec.Replicas == nil || *replicaSet.Spec.Replicas > 0
		if uses("ReplicaSet", replicaSet, &replicaSet.Spec.Template.Spec, active) {
			return user, nil
		}
	}
	jobs, err := kube.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return objectUser{}, listErr("Jobs", err)
	}
	for i := range jobs.Items {
		if uses("Job", &jobs.Items[i], &jobs.Items[i].Spec.Template.Spec, !jobFinished(&jobs.Items[i])) {
			return user, nil
		}
	}
	deployments, err := kube.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return objectUser{}, listErr("Deployments", err)
	}
	for i := range deployments.Items {
		if uses("Deployment", &deployments.Items[i], &deployments.Items[i].Spec.Template.Spec, true) {
			return user, nil
		}
	}
	statefulSets, err := kube.AppsV1().StatefulSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return objectUser{}, listErr("StatefulSets", err)
	}
	for i := range statefulSets.Items {
		if uses("StatefulSet", &statefulSets.Items[i], &statefulSets.Items[i].Spec.Template.Spec, true) {
			return user, nil
		}
	}
	daemonSets, err := kube.AppsV1().DaemonSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return objectUser{}, listErr("DaemonSets", err)
	}
	for i := range daemonSets.Items {
		if uses("DaemonSet", &daemonSets.Items[i], &daemonSets.Items[i].Spec.Template.Spec, true) {
			return user, nil
		}
	}
	cronJobs, err := kube.BatchV1().CronJobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return objectUser{}, listErr("CronJobs", err)
	}
	for i := range cronJobs.Items {
		if uses("CronJob", &cronJobs.Items[i], &cronJobs.Items[i].Spec.JobTemplate.Spec.Template.Spec, true) {
			return user, nil
		}
	}
	return objectUser{}, nil
}

// jobFinished reports whether job completed or failed, so it creates no more pods.
func jobFinished(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// podSpecReferences reports whether spec references the Secret or ConfigMap, as kind names, called name: in a volume,
// an image pull Secret, or the environment of an init, regular or ephemeral container.
func podSpecReferences(spec *corev1.PodSpec, kind, name string) bool {
	secret := kind == "Secret"
	if secret && slices.ContainsFunc(spec.ImagePullSecrets, func(ref corev1.LocalObjectReference) bool { return ref.Name == name }) {
		return true
	}
	for _, volume := range spec.Volumes {
		if slices.Contains(volumeReferences(volume.VolumeSource, kind), name) {
			return true
		}
	}
	envReferences := func(envs []corev1.EnvVar, envFroms []corev1.EnvFromSource) bool {
		for _, env := range envs {
			if from := env.ValueFrom; from != nil && (secret && from.SecretKeyRef != nil && from.SecretKeyRef.Name == name ||
				!secret && from.ConfigMapKeyRef != nil && from.ConfigMapKeyRef.Name == name) {
				return true
			}
		}
		for _, from := range envFroms {
			if secret && from.SecretRef != nil && from.SecretRef.Name == name || !secret && from.ConfigMapRef != nil && from.ConfigMapRef.Name == name {
				return true
			}
		}
		return false
	}
	for _, container := range slices.Concat(spec.InitContainers, spec.Containers) {
		if envReferences(container.Env, container.EnvFrom) {
			return true
		}
	}
	for _, container := range spec.EphemeralContainers {
		if envReferences(container.Env, container.EnvFrom) {
			return true
		}
	}
	return false
}

// volumeReferences returns the Secrets or ConfigMaps, as kind names, that source names, including the credentials that
// kubelet passes to a volume plugin, as Kubernetes' own Pod Secret traversal does.
func volumeReferences(source corev1.VolumeSource, kind string) []string {
	var names []string
	ref := func(ref *corev1.LocalObjectReference) {
		if ref != nil {
			names = append(names, ref.Name)
		}
	}
	if source.Projected != nil {
		for _, projection := range source.Projected.Sources {
			if kind == "Secret" && projection.Secret != nil {
				names = append(names, projection.Secret.Name)
			}
			if kind == "ConfigMap" && projection.ConfigMap != nil {
				names = append(names, projection.ConfigMap.Name)
			}
		}
	}
	if kind == "ConfigMap" {
		if source.ConfigMap != nil {
			names = append(names, source.ConfigMap.Name)
		}
		return names
	}
	switch {
	case source.Secret != nil:
		names = append(names, source.Secret.SecretName)
	case source.CSI != nil:
		ref(source.CSI.NodePublishSecretRef)
	case source.AzureFile != nil:
		names = append(names, source.AzureFile.SecretName)
	case source.CephFS != nil:
		ref(source.CephFS.SecretRef)
	case source.Cinder != nil:
		ref(source.Cinder.SecretRef)
	case source.FlexVolume != nil:
		ref(source.FlexVolume.SecretRef)
	case source.ISCSI != nil:
		ref(source.ISCSI.SecretRef)
	case source.RBD != nil:
		ref(source.RBD.SecretRef)
	case source.ScaleIO != nil:
		ref(source.ScaleIO.SecretRef)
	case source.StorageOS != nil:
		ref(source.StorageOS.SecretRef)
	}
	return names
}

func ucpRolledOut(deployment *appsv1.Deployment) bool {
	replicas := deploymentReplicas(deployment)
	// Replicas counts old and new pods, so equal counts mean no pod with the earlier template is left.
	return deployment.Status.ObservedGeneration >= deployment.Generation && deployment.Status.Replicas == replicas &&
		deployment.Status.UpdatedReplicas == replicas && deployment.Status.AvailableReplicas == replicas
}

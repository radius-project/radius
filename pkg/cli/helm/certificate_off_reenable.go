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
	"crypto/x509"
	"errors"
	"fmt"

	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/cli/output"
)

// retainedOffBootstrap returns the completed selfSigned bootstrap that a release serving with authorization Off kept,
// once its journal and every root, signer and public trust source it pins still match. Turning authorization on again
// reuses that material rather than issuing new CAs. It changes nothing, and refuses with errAuthorizationOnFromOff,
// whose guidance names a purged reinstall, when there is no such bootstrap or the material changed.
func (s *rotationStore) retainedOffBootstrap(ctx context.Context) (*completedInitialBootstrap, error) {
	refuse := func(reason string, err error) error {
		if err != nil {
			reason = fmt.Sprintf("%s: %v", reason, err)
		}
		return fmt.Errorf("authorization cannot be turned on from Off with the retained certificates (%s): %w", reason, errAuthorizationOnFromOff)
	}
	journal, state, err := readInitialCertificateJournal(ctx, s)
	if apierrors.IsNotFound(err) {
		return nil, refuse("no completed certificate bootstrap was retained in ConfigMap "+initialCertificateJournal, nil)
	}
	if err != nil {
		return nil, refuse("ConfigMap "+initialCertificateJournal+" is not usable", err)
	}
	if state.Phase != "complete" || state.Mode != "selfSigned" {
		return nil, refuse(fmt.Sprintf("ConfigMap %s records a %s bootstrap in phase %s, not a completed selfSigned bootstrap", initialCertificateJournal, state.Mode, state.Phase), nil)
	}
	if err := s.excludeCertificateOffTransition(ctx); err != nil {
		return nil, refuse("another certificate operation is in progress", err)
	}
	installer := &initialCertificateInstaller{store: s, state: state, journal: journal}
	if err := installer.checkObservedMaterial(ctx); err != nil {
		return nil, refuse("the retained certificate material changed", err)
	}
	return &completedInitialBootstrap{journal: journal, state: state}, nil
}

// checkReenableFromOff is the read-only preflight of turning authorization on, in DryRun or Enforce, for a release that
// serves with authorization Off.
func (i *Impl) checkReenableFromOff(ctx context.Context, kubeContext, namespace string) error {
	store, err := i.certificateOffStore(kubeContext, namespace)
	if err != nil {
		return fmt.Errorf("%w: %w", errAuthorizationOnFromOff, err)
	}
	_, err = store.retainedOffBootstrap(ctx)
	return err
}

type reenableFromOffOperationKey struct{}

// reenableFromOffOperation holds the identity-operation Lease while rad turns authorization on for a release that
// serves with authorization Off, so a rotation, provider transition or Off upgrade cannot change the retained material
// between the check and the writes that rely on it.
type reenableFromOffOperation struct {
	store     *rotationStore
	operation *identityOperation
	namespace types.UID
}

// check confirms that rad still holds the Lease, that the namespace is the one it locked, and that the retained
// bootstrap is still intact.
func (o *reenableFromOffOperation) check(ctx context.Context) error {
	if err := o.checkLease(ctx); err != nil {
		return err
	}
	_, err := o.store.retainedOffBootstrap(ctx)
	return err
}

func (o *reenableFromOffOperation) checkLease(ctx context.Context) error {
	if err := o.operation.check(ctx); err != nil {
		return err
	}
	ns, err := o.store.kube.CoreV1().Namespaces().Get(ctx, o.store.namespace, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if ns.UID != o.namespace || ns.DeletionTimestamp != nil {
		return errors.New("turning authorization on belongs to another namespace instance")
	}
	return ctx.Err()
}

// withCertificateTransition runs an install or upgrade to mode. Turning authorization on for a release that serves, or
// may have been left serving, with authorization Off holds the identity-operation Lease for the whole run, as turning
// it off does in withCertificateOffOperation.
func (i *Impl) withCertificateTransition(ctx context.Context, kubeContext, namespace string, mode authz.Mode, history []*releasev1.Release, run func(context.Context) error) error {
	if mode != authz.ModeOff && latestRevision(history) != nil {
		off, err := reenablesFromOff(history)
		if err != nil {
			return err
		}
		if off {
			return i.withReenableFromOffOperation(ctx, kubeContext, namespace, run)
		}
	}
	return i.withCertificateOffOperation(ctx, kubeContext, namespace, mode, run)
}

// reenablesFromOff reports whether turning authorization on for history starts from authorization Off. That is the
// case when the newest revision serves with authorization Off, or when it is a failed or interrupted revision on top of
// a deployed Off revision (a failed re-enable). It is also the case when that revision attempted Off on top of a
// deployed selfSigned revision with authorization on (a failed Off upgrade).
//
// deployedAuthzMode returns "" for the last two because neither revision deployed. Even so, an Off upgrade stages UCP
// on its Off certificate before Helm runs, and a failed re-enable leaves the release Off. Either may therefore have
// left UCP serving outside the steady aggregation trust. Both need the guarded re-enable path, which checks the
// retained bootstrap under the Lease and stages UCP back onto the retained CA, rather than the unguarded steady path.
// A BYO release keeps no selfSigned bootstrap, and its live APIService checks already cover a failed Off upgrade.
func reenablesFromOff(history []*releasev1.Release) (bool, error) {
	deployed, err := deployedAuthzMode(history)
	if err != nil || deployed != "" {
		return deployed == authz.ModeOff, err
	}
	last := lastDeployedRevision(history)
	if last == nil {
		return false, nil
	}
	served, err := servedAuthzMode(last)
	if err != nil || served == authz.ModeOff {
		return served == authz.ModeOff, err
	}
	if byoCertificateMode(last.Config) != "" {
		return false, nil
	}
	attempted, err := servedAuthzMode(latestRevision(history))
	return attempted == authz.ModeOff, err
}

func (i *Impl) withReenableFromOffOperation(ctx context.Context, kubeContext, namespace string, run func(context.Context) error) error {
	store, err := i.certificateOffStore(kubeContext, namespace)
	if err != nil {
		return fmt.Errorf("%w: %w", errAuthorizationOnFromOff, err)
	}
	if _, err := store.retainedOffBootstrap(ctx); err != nil {
		return err
	}
	ns, err := store.kube.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if ns.UID == "" || ns.DeletionTimestamp != nil {
		return errors.New("turning authorization on requires a live namespace identity")
	}
	return withIdentityOperation(ctx, store.kube, namespace, func(lease *identityOperation) error {
		operation := &reenableFromOffOperation{store: store, operation: lease, namespace: ns.UID}
		if err := operation.check(ctx); err != nil {
			return err
		}
		ctx := context.WithValue(ctx, reenableFromOffOperationKey{}, operation)
		ctx = withUCPMutationGuard(ctx, func(ctx context.Context, _ string, _ metav1.PartialObjectMetadata) (bool, error) {
			return false, operation.checkLease(ctx)
		})
		if err := run(ctx); err != nil {
			return err
		}
		return operation.checkLease(ctx)
	})
}

// retainedAggregationSigner returns the certificate that the retained radius-apiserver-ca Secret holds now, from which
// cert-manager issues UCP's certificate. It checks the Secret against the bootstrap's aggregation anchor again, so a
// same-key renewal is accepted and any other change refuses.
func (s *rotationStore) retainedAggregationSigner(ctx context.Context, bootstrap *completedInitialBootstrap) (*x509.Certificate, error) {
	refuse := func(reason string, err error) error {
		if err != nil {
			reason = fmt.Sprintf("%s: %v", reason, err)
		}
		return fmt.Errorf("authorization cannot be turned on from Off with the retained certificates (%s): %w", reason, errAuthorizationOnFromOff)
	}
	anchor, ok := bootstrap.state.Anchors["aggregation"]
	if !ok || anchor.Signer == nil || anchor.Signer.Name != ucpAPIServerCASecretName {
		return nil, refuse("the retained bootstrap has no aggregation signer "+ucpAPIServerCASecretName, nil)
	}
	secret, err := s.kube.CoreV1().Secrets(s.namespace).Get(ctx, anchor.Signer.Name, metav1.GetOptions{})
	if err != nil {
		return nil, refuse("Secret "+anchor.Signer.Name+" is not readable", err)
	}
	if err := validateBootstrapRenewal(secret, anchor, s.now()); err != nil {
		return nil, refuse("Secret "+anchor.Signer.Name+" changed", err)
	}
	chain, err := certificateChain(secret.Data[corev1.TLSCertKey])
	if err != nil {
		return nil, refuse("Secret "+anchor.Signer.Name+" has no certificate", err)
	}
	return chain[0], nil
}

// stageUCPReenableFromOff moves UCP from its Off certificate to one that the retained radius-apiserver-ca issues before
// Helm turns authorization on, so the API server trusts UCP throughout. It is stageUCPOffCertificate in reverse:
//
//  1. It checks the retained bootstrap with retainedOffBootstrap, and changes nothing if that fails.
//  2. It writes the CA the APIService trusts now and the retained aggregation CA to the rad-owned Secret
//     radius-apiserver-transition, because the retained radius-apiserver-trust is pinned and rad must not rewrite it,
//     and points the APIService's cainjector at it until both CAs hold.
//  3. It applies the rendered radius-apiserver-issuer Issuer and ucp-cert Certificate with the release's Helm
//     metadata, so Helm adopts them, and waits until cert-manager issues the serving certificate from the retained CA.
//  4. It mounts that certificate in the ucp Deployment and waits until every UCP pod serves it.
//
// After Helm applies, reconcileUCPAPIServerTrust settles the APIService on radius-apiserver-trust and
// deleteUCPAPIServerTransition deletes the transition Secret. Running the command again after a failure resumes.
func (i *Impl) stageUCPReenableFromOff(ctx context.Context, kubeContext, namespace, release string, render renderRadiusManifest) error {
	ctx = withUCPMutationGuard(ctx, i.ucpMutationGuard)
	store, err := i.certificateOffStore(kubeContext, namespace)
	if err != nil {
		return fmt.Errorf("%w: %w", errAuthorizationOnFromOff, err)
	}
	bootstrap, err := store.retainedOffBootstrap(ctx)
	if err != nil {
		return err
	}
	if render == nil {
		return fmt.Errorf("turning authorization on from Off requires the selected release render: %w", errAuthorizationOnFromOff)
	}
	kubeClient, dynamicClient := store.kube, store.dynamic
	ca, err := store.retainedAggregationSigner(ctx, bootstrap)
	if err != nil {
		return err
	}
	historical, err := caCertificates(bootstrap.state.Anchors["aggregation"].CA)
	if err != nil || len(historical) != 1 {
		return fmt.Errorf("authorization cannot be turned on from Off: the retained aggregation CA is not a single CA certificate: %w", errAuthorizationOnFromOff)
	}
	// cert-manager issues from the signer as it is now, which a same-key renewal may have replaced since the journal
	// recorded it, so the overlap trusts both.
	retained := unionCertificates(historical, []*x509.Certificate{ca})

	deployments := kubeClient.AppsV1().Deployments(namespace)
	deployment, err := deployments.Get(ctx, "ucp", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read Deployment %s/ucp: %w", namespace, err)
	}
	if !helmOwned(deployment, namespace, release) {
		return foreignUCPDeploymentError(namespace, release)
	}
	apiService, err := releaseUCPAPIService(ctx, kubeContext, dynamicClient, namespace, release)
	if err != nil || apiService == nil {
		return err
	}
	live, err := apiServiceCACertificates(apiService)
	if err != nil {
		return err
	}

	manifest, ok, err := render(ctx)
	if err != nil {
		return fmt.Errorf("failed to render the Radius chart to turn authorization on: %w", err)
	}
	if !ok {
		return nil
	}
	issuer, certificate, secretName, err := renderedReenableServing(manifest, namespace)
	if err != nil {
		return fmt.Errorf("%w. Helm has not changed Radius", err)
	}

	trustName, err := ucpOverlapTrustSecret(ctx, kubeClient, kubeContext, namespace, secretName)
	if err != nil {
		return err
	}
	overlap := unionCertificates(live, retained)
	output.LogInfo("Moving UCP to a certificate from the retained CA in Secret %s before authorization turns on...", ucpAPIServerCASecretName)
	if _, err := writeUCPAPIServerTrustNamed(ctx, kubeClient, namespace, trustName, overlap); err != nil {
		return err
	}
	if err := settleStagedUCPTrustFrom(ctx, kubeContext, dynamicClient, apiService.GetUID(), namespace, release, namespace+"/"+trustName, overlap,
		"both the Off CA of UCP and the retained CA in Secret "+ucpAPIServerCASecretName, true); err != nil {
		return err
	}
	if err := applyHelmOwnedObject(ctx, kubeContext, dynamicClient, certManagerIssuersResource, issuer, release, namespace); err != nil {
		return err
	}
	if err := applyHelmOwnedObject(ctx, kubeContext, dynamicClient, certManagerCertificatesResource, certificate, release, namespace); err != nil {
		return err
	}
	var issued *corev1.Secret
	problem, err := pollUCPAPIServer(ctx, func(ctx context.Context) (string, error) {
		var problem string
		var err error
		issued, problem, err = issuedUCPCertificate(ctx, kubeClient, namespace, secretName, ca)
		return problem, err
	})
	if err != nil {
		if ucpWaitTimedOut(ctx, err) {
			return fmt.Errorf("cert-manager did not issue Secret %s/%s from the retained CA after %s: %s. Helm has not changed the Radius release and the API server trusts both CAs; "+
				"check it with %s, then run the command again", namespace, secretName, ucpAPIServiceTimeout, problem,
				kubectlCommand(kubeContext, namespace, "describe certificate "+certificate.GetName()))
		}
		return err
	}
	if err := mountUCPCertificate(ctx, deployments, deployment, namespace, release, secretName, ucpCertificateHash(issued)); err != nil {
		return err
	}
	problem, err = pollUCPAPIServer(ctx, func(ctx context.Context) (string, error) {
		_, problem, err := ucpServingCertificate(ctx, kubeClient, namespace, secretName, "the retained CA in Secret "+ucpAPIServerCASecretName, ca)
		return problem, err
	})
	if err != nil {
		if ucpWaitTimedOut(ctx, err) {
			return fmt.Errorf("UCP does not serve the certificate in Secret %s after %s: %s. Helm has not changed the Radius release and the API server trusts both CAs; "+
				"run the command again once %s succeeds", secretName, ucpAPIServiceTimeout, problem, kubectlCommand(kubeContext, namespace, "rollout status deployment/ucp"))
		}
		return err
	}
	return nil
}

// renderedReenableServing returns the rendered Issuer radius-apiserver-issuer and the Certificate ucp-cert that
// issues UCP's API server certificate from it, with that certificate's Secret, once both name the retained signer.
func renderedReenableServing(manifest, namespace string) (issuer, certificate *unstructured.Unstructured, secretName string, err error) {
	objects, err := renderedObjects(manifest, namespace)
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed to read the rendered Radius chart: %w", err)
	}
	issuer = objects[manifestObjectKey("cert-manager.io", "Issuer", radiusAPIServerIssuerName)]
	certificate = objects[manifestObjectKey("cert-manager.io", "Certificate", ucpAPIServerCertificateName)]
	if issuer == nil || certificate == nil {
		return nil, nil, "", fmt.Errorf("the rendered Radius chart has no Issuer %s or Certificate %s", radiusAPIServerIssuerName, ucpAPIServerCertificateName)
	}
	if signer, _, _ := unstructured.NestedString(issuer.Object, "spec", "ca", "secretName"); signer != ucpAPIServerCASecretName {
		return nil, nil, "", fmt.Errorf("the rendered Issuer %s signs from %q, not the retained %s", radiusAPIServerIssuerName, signer, ucpAPIServerCASecretName)
	}
	if name, _, _ := unstructured.NestedString(certificate.Object, "spec", "issuerRef", "name"); name != radiusAPIServerIssuerName {
		return nil, nil, "", fmt.Errorf("the rendered Certificate %s is issued by %q, not %s", ucpAPIServerCertificateName, name, radiusAPIServerIssuerName)
	}
	secretName, _, _ = unstructured.NestedString(certificate.Object, "spec", "secretName")
	if secretName == "" || secretName == ucpOffCertificateSecretName {
		return nil, nil, "", fmt.Errorf("the rendered Certificate %s writes Secret %q", ucpAPIServerCertificateName, secretName)
	}
	return issuer, certificate, secretName, nil
}

// issuedUCPCertificate returns Secret secretName once it holds a certificate for UCP that ca issued, or describes why
// it does not yet.
func issuedUCPCertificate(ctx context.Context, client kubernetes.Interface, namespace, secretName string, ca *x509.Certificate) (*corev1.Secret, string, error) {
	secret, err := client.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, "Secret " + secretName + " does not exist", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("failed to read Secret %s/%s: %w", namespace, secretName, err)
	}
	chain, err := certificateChain(secret.Data[corev1.TLSCertKey])
	if err != nil {
		return nil, "Secret " + secretName + " has no certificate", nil
	}
	if !verifiesUCPCertificate(chain[0], chain[1:], ca, namespace) {
		return nil, "the certificate in Secret " + secretName + " is not issued by the retained CA", nil
	}
	return secret, "", nil
}

// deleteUCPAPIServerTransition deletes the rad-owned Secret radius-apiserver-transition once the APIService no longer
// injects from it. It keeps a Secret that rad does not own, or one that changed after rad read it, and warns.
func (i *Impl) deleteUCPAPIServerTransition(ctx context.Context, kubeContext, namespace string) error {
	kube, dynamicClient, err := i.ucpAPIServerTrustClients(kubeContext)
	if err != nil {
		return err
	}
	secret, err := kube.CoreV1().Secrets(namespace).Get(ctx, ucpAPIServerTransitionSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read Secret %s/%s: %w", namespace, ucpAPIServerTransitionSecretName, err)
	}
	if !ownsUCPAPIServerTrust(secret, namespace) {
		i.logInfo("Warning: rad did not delete Secret %s/%s, which %s", namespace, ucpAPIServerTransitionSecretName,
			foreignUCPAPIServerTrustProblemNamed(namespace, ucpAPIServerTransitionSecretName))
		return nil
	}
	apiService, err := dynamicClient.Resource(apiServicesResource).Get(ctx, ucpAPIServiceName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to read APIService %s: %w", ucpAPIServiceName, err)
	}
	if err == nil && apiService.GetAnnotations()[injectCAFromSecretAnnotation] == namespace+"/"+ucpAPIServerTransitionSecretName {
		return errors.New("APIService " + ucpAPIServiceName + " still injects its caBundle from Secret " + ucpAPIServerTransitionSecretName + "; run the command again")
	}
	retain, err := checkUCPMutation(ctx, "delete", "Secret", secret)
	if err != nil || retain {
		return err
	}
	err = kube.CoreV1().Secrets(namespace).Delete(ctx, ucpAPIServerTransitionSecretName, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion},
	})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		i.logInfo("Warning: rad did not delete Secret %s/%s, which changed after rad read it. Run the command again to delete it",
			namespace, ucpAPIServerTransitionSecretName)
		return nil
	}
	return err
}

// ucpServesReenableCertificate reports whether the ucp Deployment of a release that serves with authorization Off mounts
// a certificate other than the Off chart's ucp-cert, as an interrupted stageUCPReenableFromOff leaves it.
func (i *Impl) ucpServesReenableCertificate(ctx context.Context, kubeContext, namespace string) (bool, error) {
	kube, _, err := i.ucpAPIServerTrustClients(kubeContext)
	if err != nil {
		return false, err
	}
	deployment, err := kube.AppsV1().Deployments(namespace).Get(ctx, "ucp", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read Deployment %s/ucp: %w", namespace, err)
	}
	mounted := ucpCertificateSecret(deployment)
	return mounted != "" && mounted != ucpOffCertificateSecretName, nil
}

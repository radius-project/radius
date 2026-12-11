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
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// helmResourcePolicyAnnotation set to keep makes Helm leave an object when it uninstalls the release.
const helmResourcePolicyAnnotation = "helm.sh/resource-policy"

// ucpOffCertificateStageObject is Secret ucp-cert, which stageUCPOffCertificate applies with the release's Helm metadata
// before the Helm upgrade to authorization off adopts it. A release with authorization on renders a Certificate of
// that name instead, so Helm does not delete the Secret when it uninstalls that release.
var ucpOffCertificateStageObject = stageInventoryObject{kind: "Secret", name: ucpOffCertificateSecretName, resource: secretsResource}

var secretsResource = corev1.SchemeGroupVersion.WithResource("secrets")

// deleteUCPAPIServerLeftovers deletes, after Helm uninstalls Radius, the objects of UCP's API server that Helm leaves:
// the radius-apiserver-ca chain and Secret ucp-cert that an interrupted command staged but Helm never adopted, Secret
// radius-apiserver-trust, and the Secrets radius-apiserver-ca and ucp-apiserver-tls, which hold private keys, once
// their Certificates are gone. It deletes only what rad or cert-manager wrote for the release, each pinned to the uid
// and resourceVersion rad read, and warns about anything else with those names.
func (i *Impl) deleteUCPAPIServerLeftovers(ctx context.Context, kubeContext string, store *rotationStore) error {
	radiusNamespace, dynamicClient := store.namespace, store.dynamic
	if err := i.deleteUnadoptedUCPAPIServerStage(ctx, kubeContext, dynamicClient, radiusNamespace, radiusReleaseName, nil, true); err != nil {
		return err
	}
	if err := i.deleteUnreferencedStage(ctx, kubeContext, store, ucpOffCertificateStageObject); err != nil {
		return err
	}
	return i.deleteUCPOffLeftovers(ctx, kubeContext, store.kube, dynamicClient, radiusNamespace, ucpOffLeftoverSecrets, true)
}

func (i *Impl) deleteUnreferencedStage(ctx context.Context, kubeContext string, store *rotationStore, stage stageInventoryObject) error {
	if stage.kind == "Secret" {
		keep, err := i.keepUsedStagedSecret(ctx, kubeContext, store, stage.name)
		if err != nil || keep {
			return err
		}
	}
	return i.deleteUnadoptedStagedObject(ctx, kubeContext, store.dynamic, stage, store.namespace, radiusReleaseName, true)
}

// keepUsedStagedSecret reports whether rad must keep staged Secret name because an object still uses it, as
// keepReferencedUCPObject decides. A new Certificate need not change the Secret it targets, so the uid and
// resourceVersion that the operator confirmed do not show it. It also reports true, without a warning, when the Secret
// is missing or being deleted, so rad deletes no Secret that it did not check. It reads the Secret first, so a clean
// uninstall needs no permission to list workloads.
func (i *Impl) keepUsedStagedSecret(ctx context.Context, kubeContext string, store *rotationStore, name string) (bool, error) {
	object, err := store.dynamic.Resource(secretsResource).Namespace(store.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read Secret %s/%s: %w", store.namespace, name, err)
	}
	if object.GetDeletionTimestamp() != nil {
		return true, nil
	}
	return i.keepReferencedUCPObject(ctx, kubeContext, store.kube, store.dynamic, store.namespace, "Secret", name)
}

// UninstallLeftover is an object that a previous Radius uninstall left after Helm removed the release, as rad read it.
type UninstallLeftover struct {
	Kind, Namespace, Name string
	resource              schema.GroupVersionResource
	uid                   types.UID
	resourceVersion       string
}

func (l UninstallLeftover) String() string {
	return fmt.Sprintf("%s %s/%s", l.Kind, l.Namespace, l.Name)
}

func uninstallObject(kind string, resource schema.GroupVersionResource, object metav1.Object) UninstallLeftover {
	return UninstallLeftover{Kind: kind, Namespace: object.GetNamespace(), Name: object.GetName(), resource: resource, uid: object.GetUID(), resourceVersion: object.GetResourceVersion()}
}

func matchesConfirmed(list []UninstallLeftover, kind string, obj metav1.Object) bool {
	return slices.ContainsFunc(list, func(l UninstallLeftover) bool {
		return l.Kind == kind && l.Namespace == obj.GetNamespace() && l.Name == obj.GetName() && l.uid != "" && l.uid == obj.GetUID() && l.resourceVersion != "" && l.resourceVersion == obj.GetResourceVersion()
	})
}

// RadiusUninstallLeftovers returns the exact identities eligible for confirmed cleanup.
func (i *Impl) RadiusUninstallLeftovers(ctx context.Context, options ClusterOptions, kubeContext string) ([]UninstallLeftover, error) {
	ns := options.Radius.Namespace
	if err := i.guardCertificateRotation(ctx, kubeContext, ns, "uninstall", nil); err != nil {
		return nil, err
	}
	store, err := i.rotationStoreForContext(kubeContext, ns)
	if err != nil {
		return nil, err
	}
	return i.uninstallLeftovers(ctx, kubeContext, store, false)
}

func (i *Impl) uninstallLeftovers(ctx context.Context, kubeContext string, store *rotationStore, purge bool) ([]UninstallLeftover, error) {
	ns := store.namespace
	list := []UninstallLeftover{} // A confirmed empty inventory must not select the unbounded cleanup path.
	// addChecked adds obj, unless checkReferences is set and a live workload references obj. Callers check Certificate
	// targets first, because a Certificate that uninstall deletes with its Secret must not keep the Secret.
	addChecked := func(kind string, resource schema.GroupVersionResource, obj metav1.Object, checkReferences bool) error {
		if checkReferences && purge {
			user, err := i.awaitUnreferencedUCPObject(ctx, kubeContext, store.kube, nil, ns, kind, obj.GetName())
			if err != nil {
				return err
			}
			if user.kind != "" {
				return fmt.Errorf("cannot purge namespace containing referenced %s %s: %s still uses it", kind, obj.GetName(), user)
			}
		} else if checkReferences {
			keep, err := i.keepReferencedUCPObject(ctx, kubeContext, store.kube, nil, ns, kind, obj.GetName())
			if err != nil || keep {
				return err
			}
		}
		if obj.GetUID() == "" || obj.GetResourceVersion() == "" || obj.GetDeletionTimestamp() != nil {
			return fmt.Errorf("cannot confirm %s %s without a live UID and resourceVersion", kind, obj.GetName())
		}
		list = append(list, uninstallObject(kind, resource, obj))
		return nil
	}
	add := func(kind string, resource schema.GroupVersionResource, obj metav1.Object) error {
		return addChecked(kind, resource, obj, kind == "Secret")
	}
	entries := ucpOffLeftoverSecrets
	journal, state, err := readInitialCertificateJournal(ctx, store)
	switch {
	case err == nil:
		b := &initialCertificateInstaller{impl: i, store: store, state: state, journal: journal}
		if state.Phase != "complete" {
			return nil, fmt.Errorf("finish the initial certificate installation before uninstalling")
		}
		if err := b.checkJournal(ctx); err != nil {
			return nil, err
		}
		if err := b.visitBootstrapPins(ctx, func(kind string, obj metav1.Object, _ func(metav1.DeleteOptions) error) error {
			resource := secretsResource
			if kind == "ConfigMap" {
				resource = corev1.SchemeGroupVersion.WithResource("configmaps")
			}
			// Workloads can mount the public CA ConfigMap as well as Secrets.
			return addChecked(kind, resource, obj, true)
		}); err != nil {
			return nil, err
		}
		entries = b.bootstrapOrphans()
	case apierrors.IsNotFound(err):
		if err := store.excludeCertificateOffTransition(ctx); err != nil {
			return nil, err
		}
		for _, stage := range uninstallStages() {
			obj, err := store.dynamic.Resource(stage.resource).Namespace(ns).Get(ctx, stage.name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if obj.GetDeletionTimestamp() == nil && stagedForRelease(obj, ns, radiusReleaseName) {
				if stage.kind == "Secret" {
					certificate, err := liveCertificateTarget(ctx, store.dynamic, ns, stage.name)
					if err != nil {
						return nil, err
					}
					if certificate != "" {
						if purge {
							return nil, fmt.Errorf("cannot purge namespace: a live Certificate still targets Secret %s", stage.name)
						}
						continue
					}
				}
				if err := add(stage.kind, stage.resource, obj); err != nil {
					return nil, err
				}
			} else if purge {
				return nil, fmt.Errorf("cannot purge namespace containing protected %s %s", stage.kind, stage.name)
			}
		}
	default:
		return nil, err
	}
	issuerPlanned := slices.ContainsFunc(list, func(l UninstallLeftover) bool { return l.Kind == "Issuer" && l.Name == radiusAPIServerIssuerName })
	found := []ucpOffLeftoverFound{}
	for _, entry := range entries {
		// The list deletes the staged Issuer radius-apiserver-issuer before the Secrets, so the CA Secret it signs from
		// is then unused. An Issuer with helm.sh/resource-policy: keep is never listed and keeps the Secret.
		issuerDeleted := entry.secret == ucpAPIServerCASecretName && issuerPlanned
		f, err := ucpOffLeftoverAfter(ctx, store.kube, store.dynamic, ns, entry, false, issuerDeleted)
		if err != nil {
			return nil, err
		}
		if purge && f.state == ucpOffSecretReferenced {
			// A purge fails on a referenced Secret, so it first waits for a Pod of a removed Deployment to go.
			user, err := i.awaitUnreferencedUCPObject(ctx, kubeContext, store.kube, nil, ns, "Secret", entry.secret)
			if err != nil {
				return nil, err
			}
			if user.kind != "" {
				return nil, fmt.Errorf("cannot purge namespace containing referenced Secret %s: %s still uses it", entry.secret, user)
			}
			if f, err = ucpOffLeftoverAfter(ctx, store.kube, store.dynamic, ns, entry, false, issuerDeleted); err != nil {
				return nil, err
			}
		}
		found = append(found, f)
	}
	i.warnForeignUCPOffSecrets(kubeContext, ns, found)
	for _, f := range found {
		planned := slices.ContainsFunc(list, func(l UninstallLeftover) bool { return l.Kind == "Certificate" && l.Name == f.certificate })
		if f.state == ucpOffSecretLeftover || f.state == ucpOffSecretUnmarked || (planned && f.state == ucpOffSecretKeep && f.object != nil && ownsUCPOffSecret(f.object, f.ucpOffLeftoverSecret)) {
			if err := add("Secret", secretsResource, f.object); err != nil {
				return nil, err
			}
		} else if purge && f.object != nil {
			return nil, fmt.Errorf("cannot purge namespace containing protected Secret %s", f.secret)
		}
	}
	if journal != nil {
		if err := add("ConfigMap", corev1.SchemeGroupVersion.WithResource("configmaps"), journal); err != nil {
			return nil, err
		}
	}
	return list, nil
}

func uninstallStages() []stageInventoryObject {
	stages := slices.Clone(ucpAPIServerCAStageObjects)
	slices.Reverse(stages)
	return append(stages, ucpOffCertificateStageObject)
}

// DeleteRadiusUninstallLeftovers resumes cleanup of only the identities the caller confirmed.
func (i *Impl) DeleteRadiusUninstallLeftovers(ctx context.Context, kubeContext string, leftovers []UninstallLeftover) error {
	if len(leftovers) == 0 {
		return fmt.Errorf("uninstall cleanup requires confirmed inventory")
	}
	ns := leftovers[0].Namespace
	for _, l := range leftovers {
		if ns == "" || l.Namespace != ns || l.uid == "" || l.resourceVersion == "" {
			return fmt.Errorf("invalid uninstall confirmation")
		}
	}
	if err := i.guardCertificateRotation(ctx, kubeContext, ns, "uninstall", nil); err != nil {
		return err
	}
	var removed bool
	return i.uninstallRadiusRelease(ctx, ns, kubeContext, leftovers, false, &removed)
}

func (i *Impl) deleteConfirmedLeftovers(ctx context.Context, kubeContext string, store *rotationStore, confirmed []UninstallLeftover) error {
	for _, l := range confirmed {
		for _, stage := range uninstallStages() {
			if l.Kind == stage.kind && l.Name == stage.name && l.resource == stage.resource {
				if err := i.deleteUnreferencedStage(ctx, kubeContext, store, stage); err != nil {
					return err
				}
			}
		}
	}
	return i.deleteUCPOffLeftovers(ctx, kubeContext, store.kube, store.dynamic, store.namespace, confirmedIssued(ucpOffLeftoverSecrets, confirmed), true)
}

// confirmedIssued returns the entries the operator confirmed, marked confirmed, or every entry, unconfirmed, when
// confirmed is nil. The UCP mutation guard still pins each delete to the confirmed uid and resourceVersion.
func confirmedIssued(entries []ucpOffLeftoverSecret, confirmed []UninstallLeftover) []ucpOffLeftoverSecret {
	if confirmed == nil {
		return entries
	}
	var selected []ucpOffLeftoverSecret
	for _, entry := range entries {
		if slices.ContainsFunc(confirmed, func(l UninstallLeftover) bool {
			return l.resource == secretsResource && l.Kind == "Secret" && l.Name == entry.secret
		}) {
			entry.confirmed = true
			selected = append(selected, entry)
		}
	}
	return selected
}

// deleteUnadoptedUCPAPIServerStage deletes, after Helm uninstalls Radius or applies a release, each object of ucpAPIServerCAStageObjects
// that rad staged for release releaseName but Helm never adopted, because the command stopped before the Helm upgrade.
// Helm deletes the objects it adopted itself, so any that remain with the release's Helm ownership metadata were
// staged. Each delete carries the uid and resourceVersion rad read, so an object that changed or was recreated since
// survives. rad leaves an object with other ownership, or with helm.sh/resource-policy: keep, and warns how to delete it.
// It keeps each object that declared, the objects of the release Helm applied, holds; declared is empty after Helm
// uninstalls the release. When an object changed before rad deleted it, it warns, or, when incompleteErr is set, stops
// with an error, so that uninstall keeps cert-manager for a retry. Without incompleteErr, it also only warns about an
// object it is forbidden to read.
func (i *Impl) deleteUnadoptedUCPAPIServerStage(ctx context.Context, kubeContext string, dynamicClient dynamic.Interface, radiusNamespace, releaseName string, declared manifestObjectSet, incompleteErr bool) error {
	for index := len(ucpAPIServerCAStageObjects) - 1; index >= 0; index-- {
		staged := ucpAPIServerCAStageObjects[index]
		if declared.has(staged) {
			continue
		}
		if err := i.deleteUnadoptedStagedObject(ctx, kubeContext, dynamicClient, staged, radiusNamespace, releaseName, incompleteErr); err != nil {
			return err
		}
	}
	return nil
}

func (i *Impl) deleteUnadoptedStagedObject(ctx context.Context, kubeContext string, dynamicClient dynamic.Interface, staged stageInventoryObject, radiusNamespace, releaseName string, incompleteErr bool) error {
	namespace, path := radiusNamespace, radiusNamespace+"/"+staged.name
	objects := dynamicClient.Resource(staged.resource).Namespace(namespace)
	read := func() (*unstructured.Unstructured, error) {
		object, err := objects.Get(ctx, staged.name, metav1.GetOptions{})
		// cert-manager's CRDs may already be gone.
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read %s %s: %w", staged.kind, path, err)
		}
		if object.GetDeletionTimestamp() != nil {
			return nil, nil
		}
		return object, nil
	}
	warnForeign := func() {
		i.logInfo("Warning: rad did not delete %s %s, which is not an object rad staged for the Radius release. If nothing else uses it, delete it with %s",
			staged.kind, path, kubectlCommand(kubeContext, namespace, "delete "+strings.ToLower(staged.kind)+" "+staged.name))
	}
	object, err := read()
	// After an upgrade, a caller who cannot read cert-manager objects can neither have staged this one nor delete it, so
	// rad warns rather than failing the upgrade before its remaining steps. Uninstall keeps the error, because it
	// decides from this whether cert-manager may be removed.
	if apierrors.IsForbidden(err) && !incompleteErr {
		i.logInfo("Warning: rad could not check for %s %s, which an earlier upgrade may have staged: %v. If it exists and nothing else uses it, delete it with %s",
			staged.kind, path, err, kubectlCommand(kubeContext, namespace, "delete "+strings.ToLower(staged.kind)+" "+staged.name))
		return nil
	}
	if err != nil || object == nil {
		return err
	}
	if !stagedForRelease(object, radiusNamespace, releaseName) {
		warnForeign()
		return nil
	}
	uid, resourceVersion := object.GetUID(), object.GetResourceVersion()
	if uid == "" || resourceVersion == "" {
		i.logInfo("Warning: retaining %s %s without a UID and resourceVersion; check its ownership before retrying.", staged.kind, path)
		return nil
	}
	retain, err := checkUCPMutation(ctx, "delete", staged.kind, object)
	if err != nil || retain {
		return err
	}
	err = objects.Delete(ctx, staged.name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}})
	if err == nil {
		return nil
	}
	if !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete %s %s: %w", staged.kind, path, classifyCleanupDelete(err))
	}
	// The object changed or was deleted since rad read it. Decide again from what exists now, but never delete an
	// object rad has not inspected.
	object, err = read()
	if err != nil || object == nil {
		return err
	}
	if !stagedForRelease(object, radiusNamespace, releaseName) {
		warnForeign()
		return nil
	}
	if incompleteErr {
		return fmt.Errorf("rad did not delete %s %s, which changed after rad read it. Run the command again to delete it", staged.kind, path)
	}
	i.logInfo("Warning: rad did not delete %s %s, which changed after rad read it. Run the command again to delete it", staged.kind, path)
	return nil
}

// stagedForRelease reports whether object has the Helm ownership metadata rad sets when it stages an object for
// release releaseName in releaseNamespace, and Helm would delete it with the release.
func stagedForRelease(object *unstructured.Unstructured, releaseNamespace, releaseName string) bool {
	return helmOwned(object, releaseNamespace, releaseName) && !helmKept(object)
}

// helmKept reports whether object has the helm.sh/resource-policy annotation that makes Helm leave it when it uninstalls
// the release. Like Helm, it ignores case and surrounding space in the value.
func helmKept(object metav1.Object) bool {
	return strings.ToLower(strings.TrimSpace(object.GetAnnotations()[helmResourcePolicyAnnotation])) == "keep"
}

// helmOwned reports whether object has the Helm ownership metadata of release releaseName in releaseNamespace, which
// Helm uninstall requires before it deletes an object of the release.
func helmOwned(object metav1.Object, releaseNamespace, releaseName string) bool {
	annotations := object.GetAnnotations()
	return object.GetLabels()[helmManagedByLabel] == helmManagedByValue &&
		annotations[helmReleaseNameAnnotation] == releaseName &&
		annotations[helmReleaseNamespaceAnnotation] == releaseNamespace
}

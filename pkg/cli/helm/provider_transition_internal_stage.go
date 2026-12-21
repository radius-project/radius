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
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
)

const (
	// providerTransitionIntent marks objects an external->radius transition created,
	// so recovery can remove them even when a crash lost their pins.
	providerTransitionIntent = "radius.io/provider-transition"
	providerInternalRoot     = "radius-ca"
	providerInternalIssuer   = "radius-ca-issuer"
)

// providerLeftovers are the exact objects an earlier radius provider leaves behind
// (helm.sh/resource-policy keep, or cert-manager Secrets that outlive their
// Certificates). The radius chart would read them as the internal CA, so a transition
// back pins and deletes them before staging a fresh CA. It never reuses them.
var providerLeftovers = map[string][]string{
	"ConfigMap": {"radius-mtls-ca"},
	"Secret":    {providerInternalRoot, "ucp-spiffe", "applications-rp-spiffe", "dynamic-rp-spiffe", "bicep-de-spiffe"},
}

// providerObjectPin is the identity of one object a transition deletes or creates.
type providerObjectPin struct {
	Kind string    `json:"kind"`
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
}

// providerInternalStage records the internal CA an external->radius transition stages
// while it is still recoverable, before the Helm apply that consumes it.
type providerInternalStage struct {
	// Leftovers are pinned in begin and deleted in stopping. Recovery never recreates
	// them, because the external provider never reads them.
	Leftovers []providerObjectPin `json:"leftovers,omitempty"`
	// LeftoversDeleted is recorded before the root is created, so a retry never
	// mistakes the radius-ca Secret issued for the new root for a replaced leftover.
	LeftoversDeleted bool               `json:"leftoversDeleted,omitempty"`
	Root             *providerObjectPin `json:"root,omitempty"`
	// RootCreated is the root's creation time in Unix seconds. Recovery deletes a
	// radius-ca Secret only when it was issued for this root.
	RootCreated int64              `json:"rootCreated,omitempty"`
	Secret      *providerObjectPin `json:"secret,omitempty"`
	CASHA256    string             `json:"caSHA256,omitempty"`
	// Issuer is staged only when a CA journal exists, because the journal's internal
	// plane must pin a live issuer before the chart reads it.
	Issuer *providerObjectPin `json:"issuer,omitempty"`
	// PriorHistory keeps the CA journal's radius->external audit record, which the
	// journal itself drops when it returns to the radius provider.
	PriorHistory *certificateProviderHistory `json:"priorHistory,omitempty"`
}

func (p providerObjectPin) is(kind, name string) bool {
	return p.Kind == kind && p.Name == name && p.UID != ""
}

func (s *providerInternalStage) validate(plan providerTransitionPlan, phase providerTransitionPhase) error {
	if (plan.Target == "radius") != (s != nil) {
		return errors.New("only an external-to-radius provider transition stages an internal CA")
	}
	if s == nil {
		return nil
	}
	seen := map[types.UID]bool{}
	for _, pin := range s.Leftovers {
		if !slices.Contains(providerLeftovers[pin.Kind], pin.Name) || pin.UID == "" || seen[pin.UID] {
			return errors.New("invalid or duplicate provider transition leftover")
		}
		seen[pin.UID] = true
	}
	if s.Root != nil && (!s.Root.is("Certificate", providerInternalRoot) || !s.LeftoversDeleted) || (s.Root != nil) != (s.RootCreated > 0) {
		return errors.New("staged internal root must pin Certificate radius-ca and its creation time")
	}
	if s.Secret != nil && (!s.Secret.is("Secret", providerInternalRoot) || s.Root == nil) {
		return errors.New("staged internal CA Secret must be issued by the pinned root")
	}
	if (s.CASHA256 != "") != (s.Secret != nil) || s.CASHA256 != "" && !validCertificateHash(s.CASHA256) {
		return errors.New("staged internal CA requires its Secret and certificate digest")
	}
	journal := plan.Aggregation.Complete
	if s.Issuer != nil && (!s.Issuer.is("Issuer", providerInternalIssuer) || !journal || s.Secret == nil) {
		return errors.New("staged internal issuer requires a CA journal and the issued CA")
	}
	if s.PriorHistory != nil && !journal {
		return errors.New("prior provider history requires a CA journal")
	}
	switch phase {
	case providerStopping, providerRecovering, providerReverted:
	default:
		if s.Secret == nil || journal && s.Issuer == nil {
			return errors.New("applying an external-to-radius transition requires its staged internal CA")
		}
	}
	return nil
}

// beginInternal checks, before anything changes, that the radius chart can stage a
// fresh internal CA, and pins every leftover the stopping phase will delete.
func (e *providerTransitionExecutor) beginInternal(ctx context.Context, plan *providerTransitionPlan) error {
	stage := &providerInternalStage{}
	if plan.Aggregation.Complete {
		journal, err := e.store.pinnedCAJournal(ctx, plan.Aggregation.JournalUID, "before the TLS provider transition")
		if err != nil {
			return err
		}
		state, err := decodeCertificateLifecycle(journal, e.store.namespace, e.store.release, e.store.now())
		if err != nil {
			return err
		}
		if state.Provider != "external" || state.Mode != "selfSigned" {
			return errors.New("the CA lifecycle journal must record the external provider in selfSigned mode")
		}
		// The rewritten journal needs a rotated plane once its history is dropped.
		if !state.Planes["aggregation"].Affected {
			return errors.New("an external-to-radius transition after an internal-only CA rotation is not yet supported (radius-project/radius#14047)")
		}
		stage.PriorHistory = state.ProviderHistory
	} else {
		_, initial, err := readInitialCertificateJournal(ctx, e.store)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		// The chart's initial guard pins this ConfigMap, which the transition must delete.
		if err == nil && initial.Phase == "complete" && initial.Mode == "selfSigned" && initial.Sources["internal"].Kind == "ConfigMap" {
			return errors.New("the initial certificate journal pins ConfigMap radius-mtls-ca from an earlier radius install; " +
				"an external-to-radius transition cannot replace it yet (radius-project/radius#14047)")
		}
	}
	for _, staged := range [][2]string{{"Certificate", providerInternalRoot}, {"Issuer", providerInternalIssuer}} {
		get, _ := e.pinnedAccessor(staged[0])
		if object, err := get(ctx, staged[1]); err != nil {
			return err
		} else if object != nil {
			return fmt.Errorf("%s %s already exists; the external provider does not use it, so remove it before changing the TLS provider", staged[0], staged[1])
		}
	}
	for _, kind := range []string{"ConfigMap", "Secret"} {
		for _, name := range providerLeftovers[kind] {
			pin, err := e.leftover(ctx, kind, name)
			if err != nil {
				return err
			}
			if pin != nil {
				stage.Leftovers = append(stage.Leftovers, *pin)
			}
		}
	}
	plan.Internal = stage
	return nil
}

// leftover returns the pin of an object an earlier radius provider left behind, or
// refuses when the object exists but is not exactly that.
func (e *providerTransitionExecutor) leftover(ctx context.Context, kind, name string) (*providerObjectPin, error) {
	get, _ := e.pinnedAccessor(kind)
	object, err := get(ctx, name)
	if err != nil || object == nil {
		return nil, err
	}
	if object.GetUID() == "" || !e.isLeftover(object) {
		return nil, fmt.Errorf("%s %s/%s exists but is not a leftover of this release's radius provider; "+
			"preserve or remove it before changing the TLS provider", kind, e.store.namespace, name)
	}
	return &providerObjectPin{Kind: kind, Name: name, UID: object.GetUID()}, nil
}

// isLeftover holds for an unowned, live object this release's radius provider left behind.
func (e *providerTransitionExecutor) isLeftover(object metav1.Object) bool {
	owned := helmOwned(object, e.store.namespace, e.store.release)
	if secret, ok := object.(*corev1.Secret); ok {
		owned = e.releaseIssued(secret, secret.Name)
	}
	return owned && object.GetDeletionTimestamp() == nil && len(object.GetOwnerReferences()) == 0
}

// stageInternal deletes the pinned leftovers, issues a fresh internal CA from the
// selected chart's root, and records each step so a rerun or recovery resumes it.
// Nothing it creates is trusted until the Helm apply, which is past this phase.
//
// Leftovers are deleted here, in the recoverable stopping phase, because the fresh
// root must be issued before the point of no return (the CA journal pins it before
// Helm runs, and a failed issuance must still revert) and the root's Secret has the
// leftover radius-ca name, which cert-manager would otherwise adopt with its old key.
// The deletion cannot be undone, so it is guarded instead: it runs only after every
// workload has drained, deletes only the exact chart names begin pinned by UID with
// UID and resourceVersion preconditions, and begin refused unless every consumer
// reported external trust without the leftover CA. The external source never mounts
// or reads these objects, so a revert restores a working external install without them.
func (e *providerTransitionExecutor) stageInternal(ctx context.Context) error {
	plan := e.state.Plan
	stage := *plan.Internal
	if !stage.LeftoversDeleted {
		for _, pin := range stage.Leftovers {
			if err := e.deletePinned(ctx, pin, e.isLeftover); err != nil {
				return err
			}
		}
		stage.LeftoversDeleted = true
		if err := e.saveStage(ctx, &stage); err != nil {
			return err
		}
	}
	if e.selected == nil {
		return errors.New("an external-to-radius TLS provider transition requires the selected chart")
	}
	if stage.Root == nil {
		root, err := e.ensureStaged(ctx, rotationCertificateResource,
			fmt.Sprintf(`{{ include "radius.authz.certificates.root" (dict "root" . "name" %q) }}`, providerInternalRoot))
		if err != nil {
			return err
		}
		created := root.GetCreationTimestamp().Unix()
		if created <= 0 {
			return errors.New("staged internal root has no creation time")
		}
		stage.Root, stage.RootCreated = &providerObjectPin{Kind: "Certificate", Name: providerInternalRoot, UID: root.GetUID()}, created
		if err := e.saveStage(ctx, &stage); err != nil {
			return err
		}
	}
	if stage.Secret == nil {
		var secret *corev1.Secret
		if err := pollUntil(ctx, "internal CA issued", e.operation.check, func(ctx context.Context) error {
			var err error
			secret, err = e.issuedInternalCA(ctx, stage)
			return err
		}); err != nil {
			return err
		}
		digest, err := stagedCADigest(secret)
		if err != nil {
			return err
		}
		stage.Secret, stage.CASHA256 = &providerObjectPin{Kind: "Secret", Name: providerInternalRoot, UID: secret.UID}, digest
		if err := e.saveStage(ctx, &stage); err != nil {
			return err
		}
	}
	if plan.Aggregation.Complete && stage.Issuer == nil {
		issuer, err := e.ensureStaged(ctx, rotationIssuerResource, fmt.Sprintf(
			`{{ include "radius.authz.certificates.signingIssuer" (dict "root" . "name" %q "secretName" %q) }}`,
			providerInternalIssuer, providerInternalRoot))
		if err != nil {
			return err
		}
		stage.Issuer = &providerObjectPin{Kind: "Issuer", Name: providerInternalIssuer, UID: issuer.GetUID()}
		if err := e.saveStage(ctx, &stage); err != nil {
			return err
		}
	}
	return nil
}

func (e *providerTransitionExecutor) saveStage(ctx context.Context, stage *providerInternalStage) error {
	plan := e.state.Plan
	plan.Internal = stage
	return e.advance(ctx, e.state.Phase, &plan)
}

// ensureStaged creates the rendered object with Helm ownership and this transition's
// intent, so the radius chart adopts it and recovery can find it. An existing object
// is reused only when this transition created it with the same specification.
func (e *providerTransitionExecutor) ensureStaged(ctx context.Context, resource schema.GroupVersionResource, template string) (*unstructured.Unstructured, error) {
	desired, err := e.renderStaged(template)
	if err != nil {
		return nil, err
	}
	labels, annotations := desired.GetLabels(), desired.GetAnnotations()
	if labels == nil {
		labels = map[string]string{}
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	labels[helmManagedByLabel] = helmManagedByValue
	annotations[helmReleaseNameAnnotation], annotations[helmReleaseNamespaceAnnotation] = e.store.release, e.store.namespace
	annotations[providerTransitionIntent] = e.state.Plan.ID
	desired.SetLabels(labels)
	desired.SetAnnotations(annotations)
	client := e.store.dynamic.Resource(resource).Namespace(e.store.namespace)
	object, err := client.Get(ctx, desired.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if err := e.operation.check(ctx); err != nil {
			return nil, err
		}
		object, err = client.Create(ctx, desired, metav1.CreateOptions{FieldManager: FieldManager})
	}
	if err != nil {
		return nil, err
	}
	if object.GetUID() == "" || object.GetDeletionTimestamp() != nil || len(object.GetOwnerReferences()) != 0 ||
		object.GetAnnotations()[providerTransitionIntent] != e.state.Plan.ID ||
		!rotationOwned(object, e.store.namespace, e.store.release) ||
		!apiequality.Semantic.DeepDerivative(desired.Object["spec"], object.Object["spec"]) {
		return nil, fmt.Errorf("%s %s exists but was not staged by this TLS provider transition", desired.GetKind(), desired.GetName())
	}
	return object, nil
}

func (e *providerTransitionExecutor) renderStaged(template string) (*unstructured.Unstructured, error) {
	return renderHelperResource(e.selected, e.values, e.store.release, e.store.namespace, "templates/provider-transition-resource.yaml", template,
		errors.New("selected chart must render exactly one staged resource"),
		errors.New("selected chart changed the staged resource's API or namespace"))
}

// issuedInternalCA returns the radius-ca Secret only once cert-manager has issued it
// for the pinned root and reports the root Ready at its current generation.
func (e *providerTransitionExecutor) issuedInternalCA(ctx context.Context, stage providerInternalStage) (*corev1.Secret, error) {
	secret, err := e.store.kube.CoreV1().Secrets(e.store.namespace).Get(ctx, providerInternalRoot, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if !e.issuedForStagedRoot(secret, stage.Root.UID, stage.RootCreated) {
		return nil, errors.New("Secret radius-ca is not yet issued for the staged root")
	}
	ready, err := certificateRootIssued(ctx, e.store, providerInternalRoot, aggregationBootstrapPin{UID: stage.Root.UID}, secret)
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, errors.New("staged internal root is not Ready")
	}
	return secret, nil
}

// checkStagedCA requires the pinned radius-ca Secret to still hold the staged CA,
// because the radius chart consumes it at the apply.
func (e *providerTransitionExecutor) checkStagedCA(ctx context.Context, stage providerInternalStage) error {
	secret, err := e.store.kube.CoreV1().Secrets(e.store.namespace).Get(ctx, providerInternalRoot, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if secret.UID != stage.Secret.UID {
		return errors.New("Secret radius-ca was replaced")
	}
	digest, err := stagedCADigest(secret)
	if err != nil {
		return err
	}
	if digest != stage.CASHA256 {
		return errors.New("Secret radius-ca no longer holds the staged internal CA")
	}
	return nil
}

// releaseIssued holds for a TLS Secret cert-manager issued for this release's chart
// Certificate name, whose secretTemplate copies the release markers.
func (e *providerTransitionExecutor) releaseIssued(secret *corev1.Secret, name string) bool {
	return secret.Type == corev1.SecretTypeTLS &&
		secret.Annotations["cert-manager.io/certificate-name"] == name &&
		secret.Annotations["radapp.io/release-name"] == e.store.release &&
		secret.Annotations["radapp.io/release-namespace"] == e.store.namespace
}

// issuedForStagedRoot holds for the radius-ca Secret cert-manager issued from the
// staged root after it was created, owned by nothing but that root.
func (e *providerTransitionExecutor) issuedForStagedRoot(secret *corev1.Secret, rootUID types.UID, rootCreated int64) bool {
	if secret.UID == "" || secret.DeletionTimestamp != nil || !e.releaseIssued(secret, providerInternalRoot) ||
		secret.Annotations["cert-manager.io/issuer-name"] != radiusBootstrapIssuerName ||
		secret.CreationTimestamp.Unix() < rootCreated {
		return false
	}
	for _, owner := range secret.OwnerReferences {
		if owner.UID != rootUID {
			return false
		}
	}
	return true
}

// stagedCADigest requires one self-signed CA whose key the Secret holds, and returns
// the SHA-256 of its DER, which the barrier compares with each loaded report.
func stagedCADigest(secret *corev1.Secret) (string, error) {
	certificates, err := parseCertificateBundlePEM(secret.Data[caCertificateKey])
	if err != nil || len(certificates) != 1 {
		return "", errors.New("staged internal CA must hold exactly one CA certificate")
	}
	chain, err := parseCertificateBundlePEM(secret.Data[corev1.TLSCertKey])
	if err != nil || len(chain) != 1 || !bytes.Equal(chain[0].Raw, certificates[0].Raw) ||
		len(secret.Data[corev1.TLSPrivateKeyKey]) == 0 || !certificates[0].IsCA {
		return "", errors.New("staged internal CA must be a self-signed CA with its key")
	}
	if _, err := validateSigningCAAt(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey], nil); err != nil ||
		certificates[0].CheckSignatureFrom(certificates[0]) != nil {
		return "", errors.New("staged internal CA must be signed by the key its Secret holds")
	}
	return fmt.Sprintf("%x", sha256.Sum256(certificates[0].Raw)), nil
}

// pinnedAccessor reads and deletes, by name, the namespaced kind a transition pins.
// The reader returns a nil object, without error, when the object is absent.
func (e *providerTransitionExecutor) pinnedAccessor(kind string) (func(context.Context, string) (metav1.Object, error), func(context.Context, string, metav1.DeleteOptions) error) {
	var read func(context.Context, string) (metav1.Object, error)
	var del func(context.Context, string, metav1.DeleteOptions) error
	switch kind {
	case "ConfigMap":
		client := e.store.kube.CoreV1().ConfigMaps(e.store.namespace)
		read = func(ctx context.Context, name string) (metav1.Object, error) {
			return client.Get(ctx, name, metav1.GetOptions{})
		}
		del = client.Delete
	case "Secret":
		client := e.store.kube.CoreV1().Secrets(e.store.namespace)
		read = func(ctx context.Context, name string) (metav1.Object, error) {
			return client.Get(ctx, name, metav1.GetOptions{})
		}
		del = client.Delete
	case "Certificate", "Issuer":
		resource := rotationIssuerResource
		if kind == "Certificate" {
			resource = rotationCertificateResource
		}
		client := e.store.dynamic.Resource(resource).Namespace(e.store.namespace)
		read = func(ctx context.Context, name string) (metav1.Object, error) {
			return client.Get(ctx, name, metav1.GetOptions{})
		}
		del = func(ctx context.Context, name string, options metav1.DeleteOptions) error {
			return client.Delete(ctx, name, options)
		}
	default:
		err := fmt.Errorf("unsupported pinned kind %s", kind)
		return func(context.Context, string) (metav1.Object, error) { return nil, err },
			func(context.Context, string, metav1.DeleteOptions) error { return err }
	}
	return func(ctx context.Context, name string) (metav1.Object, error) {
		object, err := read(ctx, name)
		if apierrors.IsNotFound(err) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		return object, nil
	}, del
}

// deletePinned deletes the object only while it still has the pinned UID and owned
// still holds for the version it deletes; a concurrent write re-evaluates owned.
func (e *providerTransitionExecutor) deletePinned(ctx context.Context, pin providerObjectPin, owned func(metav1.Object) bool) error {
	get, del := e.pinnedAccessor(pin.Kind)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := e.operation.check(ctx); err != nil {
			return err
		}
		object, err := get(ctx, pin.Name)
		if err != nil || object == nil {
			return err
		}
		if object.GetUID() != pin.UID {
			return fmt.Errorf("%s %s was replaced during the TLS provider transition; recover with --%s and inspect it",
				pin.Kind, pin.Name, recoverProviderTransitionFlag)
		}
		if object.GetDeletionTimestamp() != nil {
			return nil
		}
		if !owned(object) {
			return fmt.Errorf("%s %s changed ownership during the TLS provider transition; inspect it before recovering", pin.Kind, pin.Name)
		}
		version := object.GetResourceVersion()
		err = del(ctx, pin.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pin.UID, ResourceVersion: &version}})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
}

// cleanupInternal removes what stageInternal created, including a root that
// cert-manager issued only partly. The root goes first so cert-manager cannot
// reissue its Secret. Leftovers are not recreated; the external provider never
// reads them.
func (e *providerTransitionExecutor) cleanupInternal(ctx context.Context) error {
	stage := e.state.Plan.Internal
	if stage == nil {
		return nil
	}
	intent := e.state.Plan.ID
	stagedOwned := func(object metav1.Object) bool {
		return len(object.GetOwnerReferences()) == 0 && object.GetAnnotations()[providerTransitionIntent] == intent &&
			rotationOwned(object, e.store.namespace, e.store.release)
	}
	staged := func(kind, name string, pin *providerObjectPin) (metav1.Object, error) {
		get, _ := e.pinnedAccessor(kind)
		object, err := get(ctx, name)
		if err != nil || object == nil {
			return nil, err
		}
		if pin != nil && object.GetUID() == pin.UID || pin == nil && object.GetAnnotations()[providerTransitionIntent] == intent {
			return object, nil
		}
		if pin != nil {
			return nil, fmt.Errorf("%s %s was replaced during the TLS provider transition; inspect it before recovering", kind, name)
		}
		return nil, nil
	}
	root, err := staged("Certificate", providerInternalRoot, stage.Root)
	if err != nil {
		return err
	}
	var rootUID types.UID
	if root != nil && stage.Root == nil {
		// Checkpoint a root found by intent before deleting it, so a later recovery
		// still finds and removes what it issued.
		pinned := *stage
		pinned.Root = &providerObjectPin{Kind: "Certificate", Name: providerInternalRoot, UID: root.GetUID()}
		pinned.RootCreated = root.GetCreationTimestamp().Unix()
		if err := e.saveStage(ctx, &pinned); err != nil {
			return err
		}
		stage = e.state.Plan.Internal
	}
	rootCreated := stage.RootCreated
	if root != nil {
		rootUID = root.GetUID()
		if err := e.deletePinned(ctx, providerObjectPin{Kind: "Certificate", Name: providerInternalRoot, UID: rootUID}, stagedOwned); err != nil {
			return err
		}
	} else if stage.Root != nil {
		rootUID = stage.Root.UID
	}
	if rootUID != "" {
		ownedByRoot := func(object metav1.Object) bool {
			owners := object.GetOwnerReferences()
			return len(owners) == 1 && owners[0].UID == rootUID && owners[0].Kind == "Certificate"
		}
		// cert-manager keeps a partly issued key in a temporary Secret the root owns.
		secrets, err := e.store.kube.CoreV1().Secrets(e.store.namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		for _, secret := range secrets.Items {
			for _, owner := range secret.OwnerReferences {
				if owner.UID == rootUID && owner.Kind == "Certificate" {
					if err := e.deletePinned(ctx, providerObjectPin{Kind: "Secret", Name: secret.Name, UID: secret.UID}, ownedByRoot); err != nil {
						return err
					}
					break
				}
			}
		}
		signer, err := e.store.kube.CoreV1().Secrets(e.store.namespace).Get(ctx, providerInternalRoot, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return err
		case stage.Secret != nil && signer.UID == stage.Secret.UID ||
			stage.Secret == nil && rootCreated > 0 && e.issuedForStagedRoot(signer, rootUID, rootCreated):
			if err := e.deletePinned(ctx, providerObjectPin{Kind: "Secret", Name: providerInternalRoot, UID: signer.UID}, func(object metav1.Object) bool {
				return e.issuedForStagedRoot(object.(*corev1.Secret), rootUID, rootCreated)
			}); err != nil {
				return err
			}
		}
	}
	issuer, err := staged("Issuer", providerInternalIssuer, stage.Issuer)
	if err != nil {
		return err
	}
	if issuer != nil {
		return e.deletePinned(ctx, providerObjectPin{Kind: "Issuer", Name: providerInternalIssuer, UID: issuer.GetUID()}, stagedOwned)
	}
	return nil
}

// rewriteForRadiusProvider adds an unaffected internal plane that pins the staged
// CA and issuer, and drops the radius->external history, which the transition
// journal keeps. The aggregation plane and its execution receipt stay verbatim.
func (state certificateLifecycle) rewriteForRadiusProvider(internal certificatePlaneSnapshot, now time.Time) (certificateLifecycle, error) {
	if state.Phase != rotationComplete || state.Provider != "external" || state.Mode != "selfSigned" ||
		internal.Mode != "selfSigned" || internal.Signer == nil || internal.Source.Kind != "Secret" ||
		internal.Source.UID != internal.Signer.UID {
		return certificateLifecycle{}, errors.New("only a completed selfSigned external CA lifecycle can be rewritten for the radius provider")
	}
	next, err := cloneCertificateLifecycle(state)
	if err != nil {
		return next, err
	}
	previous := internal
	next.Planes["internal"] = certificateLifecyclePlane{
		OldCA: bytes.Clone(internal.Source.Bundle), NewCA: bytes.Clone(internal.Source.Bundle),
		Issuer: internal.Issuer.Reference, Signer: internal.Signer, Source: internal.Source,
		Previous: &previous, TargetIssuer: internal.Issuer,
	}
	next.Provider, next.Consumers, next.ProviderHistory = "radius", nil, nil
	if err := next.validate(now); err != nil {
		return certificateLifecycle{}, fmt.Errorf("rewritten CA lifecycle is invalid: %w", err)
	}
	return next, nil
}

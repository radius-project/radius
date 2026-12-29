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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/radius-project/radius/pkg/authz/mtls"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// certificateProviderHistory is the audit record of a radius->external rewrite.
// It keeps both prior planes so a later external->radius layer can restore them.
type certificateProviderHistory struct {
	TransitionID   string                               `json:"transitionID"`
	PriorProvider  string                               `json:"priorProvider"`
	PriorPlanes    map[string]certificateLifecyclePlane `json:"priorPlanes"`
	PriorConsumers []certificateConsumerPin             `json:"priorConsumers,omitempty"`
	PriorResources []certificateResourceIntent          `json:"priorResources,omitempty"`
	PriorMutations []certificateMutationIntent          `json:"priorMutations,omitempty"`
}

func (state certificateLifecycle) validateProviderHistory(now time.Time) error {
	h := state.ProviderHistory
	if !mtls.ValidUUID(h.TransitionID) ||
		state.Phase != rotationComplete || state.Provider != "external" || h.PriorProvider != "radius" ||
		len(state.Consumers) != 0 || len(h.PriorPlanes) != 2 {
		return errors.New("CA lifecycle provider history must record a completed radius-to-external rewrite")
	}
	internal, found := h.PriorPlanes["internal"]
	if !found || !reflect.DeepEqual(h.PriorPlanes["aggregation"], state.Planes["aggregation"]) {
		return errors.New("CA lifecycle provider history must retain the unchanged aggregation plane")
	}
	// The retired internal CA is history, not trust, so it may expire unused. Check its
	// structure and pins as of a time its target CA was still valid.
	validAt := now
	if certs, err := parseCertificateBundlePEM(internal.NewCA); err == nil && len(certs) == 1 && !certs[0].NotAfter.After(now) {
		validAt = certs[0].NotAfter.Add(-time.Second)
	}
	if err := internal.validate("internal", rotationComplete, validAt); err != nil {
		return fmt.Errorf("CA lifecycle provider history: %w", err)
	}
	if state.Execution == nil && (len(h.PriorResources) != 0 || len(h.PriorMutations) != 0) {
		return errors.New("CA lifecycle provider history cannot record execution it never had")
	}
	return nil
}

// rewriteForExternalProvider moves the internal plane and everything that
// depends on it into history. The aggregation plane, its pins and the final
// release receipt are kept verbatim, so the chart keeps the same serving Secret.
func (state certificateLifecycle) rewriteForExternalProvider(transitionID string, now time.Time) (certificateLifecycle, error) {
	if state.Phase != rotationComplete || state.Provider != "radius" || state.ProviderHistory != nil ||
		state.Execution != nil && state.Execution.FinalReleaseVersion == 0 {
		return certificateLifecycle{}, errors.New("only a completed radius CA lifecycle can be rewritten for the external provider")
	}
	if err := state.validate(now); err != nil {
		return certificateLifecycle{}, err
	}
	next, err := cloneCertificateLifecycle(state)
	if err != nil {
		return certificateLifecycle{}, err
	}
	history := &certificateProviderHistory{TransitionID: transitionID, PriorProvider: state.Provider,
		PriorPlanes: map[string]certificateLifecyclePlane{}, PriorConsumers: next.Consumers}
	for name, plane := range next.Planes {
		history.PriorPlanes[name] = plane
	}
	aggregationAffected := next.Planes["aggregation"].Affected
	delete(next.Planes, "internal")
	next.Provider, next.Consumers = "external", nil
	if plan := next.Execution; plan != nil {
		kept := []certificateResourceIntent{}
		for _, resource := range plan.Resources {
			// The self-signed seed also issues the aggregation root when that plane rotated.
			if resource.Plane == "internal" && resource.Kind == "Issuer" && resource.Name == radiusBootstrapIssuerName && aggregationAffected {
				history.PriorResources = append(history.PriorResources, resource)
				resource.Plane = "aggregation"
			}
			if resource.Plane == "internal" {
				history.PriorResources = append(history.PriorResources, resource)
				continue
			}
			kept = append(kept, resource)
		}
		plan.Resources = kept
		var mutations []certificateMutationIntent
		for _, mutation := range plan.Mutations {
			if mutation.Kind == "Certificate" || mutation.Name == "ucp" && aggregationAffected {
				mutations = append(mutations, mutation)
				continue
			}
			history.PriorMutations = append(history.PriorMutations, mutation)
		}
		plan.Mutations = mutations
	}
	next.ProviderHistory = history
	if err := next.validate(now); err != nil {
		return certificateLifecycle{}, fmt.Errorf("rewritten CA lifecycle is invalid: %w", err)
	}
	return next, nil
}

func certificateJournalSHA256(data string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

// pinnedCAJournal reads the CA journal and refuses one whose UID is not uid.
func (s *rotationStore) pinnedCAJournal(ctx context.Context, uid types.UID, when string) (*corev1.ConfigMap, error) {
	journal, err := s.kube.CoreV1().ConfigMaps(s.namespace).Get(ctx, rotationJournalName, metav1.GetOptions{})
	if err == nil && journal.UID != uid {
		return nil, errors.New("CA lifecycle journal identity changed " + when)
	}
	return journal, err
}

// rewriteCAJournal updates the completed CA journal in place, keeping its UID so every
// radius.io/trust-journal-uid annotation still matches. Without stage it moves the
// internal plane to ProviderHistory; with stage it pins the staged internal CA for the
// radius chart. It is idempotent for the same transition and refuses any other
// concurrent change.
func (s *rotationStore) rewriteCAJournal(ctx context.Context, transitionID string, pin providerCARewrite, stage *providerInternalStage) error {
	if stage != nil && (stage.Secret == nil || stage.Issuer == nil) {
		return errors.New("CA journal rewrite requires the staged internal CA and issuer")
	}
	journal, err := s.pinnedCAJournal(ctx, pin.JournalUID, "during the provider transition")
	if err != nil {
		return err
	}
	state, err := decodeCertificateLifecycle(journal, s.namespace, s.release, s.now())
	if err != nil {
		return err
	}
	if h := state.ProviderHistory; stage == nil && h != nil {
		if h.TransitionID != transitionID {
			return errors.New("CA lifecycle journal was rewritten by another provider transition")
		}
		return nil
	}
	if stage != nil && state.Provider == "radius" {
		if signer := state.Planes["internal"].Signer; signer == nil || signer.UID != stage.Secret.UID {
			return errors.New("CA lifecycle journal was rewritten by another provider transition")
		}
		return nil
	}
	if journal.ResourceVersion != pin.PriorResourceVersion || certificateJournalSHA256(journal.Data[rotationJournalKey]) != pin.PriorSHA256 {
		return errors.New("CA lifecycle journal changed after the provider transition pinned it")
	}
	var next certificateLifecycle
	if stage == nil {
		next, err = state.rewriteForExternalProvider(transitionID, s.now())
	} else {
		var snapshot certificatePlaneSnapshot
		snapshot, err = s.snapshotCertificatePlane(ctx, "internal", "selfSigned",
			certificateIssuerReference{Group: "cert-manager.io", Kind: "Issuer", Name: providerInternalIssuer})
		if err != nil {
			return err
		}
		if snapshot.Issuer.UID != stage.Issuer.UID || snapshot.Signer == nil || snapshot.Signer.UID != stage.Secret.UID ||
			snapshot.Signer.SHA256 != stage.CASHA256 {
			return errors.New("staged internal CA or issuer changed before the CA journal rewrite")
		}
		next, err = state.rewriteForRadiusProvider(snapshot, s.now())
	}
	if err != nil {
		return err
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if len(data) > maxRotationBytes {
		return errors.New("rewritten CA lifecycle journal exceeds the size limit")
	}
	updated := journal.DeepCopy()
	updated.Data = map[string]string{rotationJournalKey: string(data)}
	_, err = s.kube.CoreV1().ConfigMaps(s.namespace).Update(ctx, updated, metav1.UpdateOptions{})
	if apierrors.IsConflict(err) {
		return errors.New("CA lifecycle journal changed while the provider transition rewrote it")
	}
	return err
}

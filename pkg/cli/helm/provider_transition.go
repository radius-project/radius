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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/google/uuid"
	clikubernetes "github.com/radius-project/radius/pkg/cli/kubernetes"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	providerTransitionJournal = identityProviderJournal
	providerTransitionKey     = identityProviderStateKey
	providerTransitionMarker  = identityProviderMarker
)

type providerTransitionPhase string

// Stopping drains every workload and is the only recoverable phase. Applying is
// the point of no return: it rewrites the CA journal and the Helm release.
const (
	providerStopping   providerTransitionPhase = "stopping"
	providerApplying   providerTransitionPhase = "applying"
	providerVerifying  providerTransitionPhase = "verifying"
	providerComplete   providerTransitionPhase = "complete"
	providerRecovering providerTransitionPhase = "recovering"
	providerReverted   providerTransitionPhase = "reverted"
)

var providerTransitionWorkloads = []string{"ucp", "applications-rp", "dynamic-rp", "controller", "bicep-de"}

type providerAggregationSnapshot = aggregationTransitionSnapshot

// providerTransitionWorkload records the source replica count that recovery and
// the post-apply restore use instead of the chart default.
type providerTransitionWorkload struct {
	Name     string    `json:"name"`
	UID      types.UID `json:"uid"`
	Replicas int32     `json:"replicas"`
}

// providerCARewrite pins the completed CA journal that applying rewrites in place.
type providerCARewrite struct {
	JournalUID           types.UID `json:"journalUID"`
	PriorResourceVersion string    `json:"priorResourceVersion"`
	PriorSHA256          string    `json:"priorSHA256"`
}

type providerTransitionPlan struct {
	ID                     string                       `json:"id"`
	Namespace              string                       `json:"namespace"`
	Release                string                       `json:"release"`
	Source                 string                       `json:"source"`
	Target                 string                       `json:"target"`
	Mode                   string                       `json:"mode"`
	PreviousJournalUID     types.UID                    `json:"previousJournalUID,omitempty"`
	PreviousJournalVersion string                       `json:"previousJournalVersion,omitempty"`
	BaselineRevision       int                          `json:"baselineRevision"`
	Aggregation            providerAggregationSnapshot  `json:"aggregation"`
	Workloads              []providerTransitionWorkload `json:"workloads"`
	CARewrite              *providerCARewrite           `json:"caRewrite,omitempty"`
	Internal               *providerInternalStage       `json:"internal,omitempty"`
}

type providerTransitionState struct {
	Version         int                     `json:"version"`
	Plan            providerTransitionPlan  `json:"plan"`
	Phase           providerTransitionPhase `json:"phase"`
	AppliedRevision int                     `json:"appliedRevision,omitempty"`
}

func (s providerTransitionState) terminal() bool {
	return s.Phase == providerComplete || s.Phase == providerReverted
}

func (s providerTransitionState) validate() error {
	p := s.Plan
	id, err := uuid.Parse(p.ID)
	if err != nil || id == uuid.Nil || id.String() != p.ID || s.Version != 2 ||
		len(validation.IsDNS1123Label(p.Namespace)) != 0 || p.Release != radiusReleaseName ||
		!slices.Contains([]string{"radius", "external"}, p.Source) ||
		!slices.Contains([]string{"radius", "external"}, p.Target) || p.Source == p.Target ||
		!slices.Contains([]string{"dryRun", "enforce"}, p.Mode) ||
		!slices.Contains([]providerTransitionPhase{providerStopping, providerApplying, providerVerifying, providerComplete, providerRecovering, providerReverted}, s.Phase) {
		return errors.New("invalid provider transition identity, mode or phase")
	}
	if (p.PreviousJournalUID == "") != (p.PreviousJournalVersion == "") {
		return errors.New("provider transition predecessor requires both UID and resourceVersion")
	}
	if p.BaselineRevision < 1 {
		return errors.New("provider transition requires its baseline Helm revision")
	}
	a := p.Aggregation
	if a.APIServiceUID == "" || !validCertificateHash(a.TrustSHA256) {
		return errors.New("provider transition requires pinned aggregation trust")
	}
	if a.Complete {
		transaction, phase, found := strings.Cut(a.Revision, "/")
		aggregateID, aggregateErr := uuid.Parse(transaction)
		if a.JournalUID == "" || !found || phase != "complete" || aggregateErr != nil || aggregateID == uuid.Nil ||
			aggregateID.String() != transaction || !validCertificateHash(a.SignerSHA256) ||
			!slices.Contains([]rotationScope{rotationComponentsAndAggregation, rotationAggregationOnly}, a.Scope) {
			return errors.New("provider transition requires pinned managed aggregation identity")
		}
	} else if a.JournalUID != "" || a.Revision != "" || a.SignerSHA256 != "" || a.Scope != "" {
		return errors.New("provider transition without a CA journal cannot pin lifecycle identity")
	}
	if len(p.Workloads) != len(providerTransitionWorkloads) {
		return errors.New("provider transition requires all five workloads")
	}
	seen := map[string]bool{}
	for _, w := range p.Workloads {
		if !slices.Contains(providerTransitionWorkloads, w.Name) || seen[w.Name] || w.UID == "" || w.Replicas < 1 {
			return errors.New("invalid provider transition workload")
		}
		seen[w.Name] = true
	}
	rewrites := a.Complete
	if r := p.CARewrite; r != nil {
		if !rewrites || r.JournalUID != a.JournalUID || r.PriorResourceVersion == "" || !validCertificateHash(r.PriorSHA256) {
			return errors.New("CA journal rewrite must pin the completed lifecycle journal")
		}
	}
	if err := p.Internal.validate(p, s.Phase); err != nil {
		return err
	}
	switch s.Phase {
	case providerStopping, providerRecovering, providerReverted:
		if p.CARewrite != nil || s.AppliedRevision != 0 {
			return errors.New("a recoverable provider transition cannot record applied state")
		}
	case providerApplying:
		if rewrites != (p.CARewrite != nil) || s.AppliedRevision != 0 {
			return errors.New("applying provider transition requires exactly its CA journal rewrite intent")
		}
	default:
		if rewrites != (p.CARewrite != nil) || s.AppliedRevision <= p.BaselineRevision {
			return errors.New("applied provider transition requires a newer Helm revision")
		}
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if len(data) > 64*1024 {
		return errors.New("provider transition journal exceeds the size limit")
	}
	return nil
}

// encoding/json's struct decoder accepts duplicate keys and null scalar fields.
// Reject both before decoding a journal that authorizes mutations.
func checkProviderTransitionJSON(raw string) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return errors.New("provider transition journal must contain one object")
	}
	if err := checkRotationJSON(decoder, first, 0); err != nil {
		return fmt.Errorf("invalid provider transition journal JSON: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("trailing provider transition journal content")
	}
	return nil
}

func decodeProviderTransitionJournal(cm *corev1.ConfigMap, namespace, release string) (providerTransitionState, error) {
	var state providerTransitionState
	if cm == nil || cm.Name != providerTransitionJournal || cm.Namespace != namespace {
		return state, errors.New("provider transition journal identity changed")
	}
	raw := cm.Data[providerTransitionKey]
	if cm.UID == "" || cm.ResourceVersion == "" || cm.DeletionTimestamp != nil ||
		cm.Labels[providerTransitionMarker] != release || len(cm.OwnerReferences) != 0 ||
		cm.Annotations["meta.helm.sh/release-name"] != "" || len(cm.Data) != 1 ||
		len(cm.BinaryData) != 0 || len(raw) > 64*1024 {
		return state, fmt.Errorf("invalid provider transition journal %s ownership or content", providerTransitionJournal)
	}
	if err := checkProviderTransitionJSON(raw); err != nil {
		return state, err
	}
	var envelope struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil || envelope.Version != 2 {
		return state, errors.New("legacy or unsupported provider journal: token-authenticated transitions require protocol v2; preserve historical v1 state and use the matching pre-token release for investigation; no automatic recovery or completed-state migration exists")
	}
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return state, fmt.Errorf("invalid provider transition journal: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return state, errors.New("trailing provider transition journal content")
	}
	if err := state.validate(); err != nil {
		return state, err
	}
	if state.Plan.Namespace != namespace || state.Plan.Release != release {
		return state, errors.New("provider transition namespace or release changed")
	}
	return state, nil
}

// validateCompletedProviderTransitionJournal validates the exact object observed
// by the shared operation guard, not a second GET that could race its snapshot.
// The guard must hold the operation lease and recheck this object's UID/version.
// Complete and reverted journals are terminal; any other phase blocks.
func validateCompletedProviderTransitionJournal(cm *corev1.ConfigMap, namespace, release string) error {
	state, err := decodeProviderTransitionJournal(cm, namespace, release)
	if err != nil {
		return err
	}
	if !state.terminal() {
		return errUnfinishedProviderTransition(state, nil)
	}
	return nil
}

// errUnfinishedProviderTransition names the commands the phase accepts. A nil
// kubeContext means the caller does not know the context it used.
func errUnfinishedProviderTransition(state providerTransitionState, kubeContext *string) error {
	forward := fmt.Sprintf("finish it with %s and the same chart and settings (mode %s)",
		radUpgradeCommand(kubeContext, fmt.Sprintf("--tls-provider %s --%s", state.Plan.Target, confirmProviderOutageFlag)), state.Plan.Mode)
	recover := radUpgradeCommand(kubeContext, "--"+recoverProviderTransitionFlag)
	var next string
	switch state.Phase {
	case providerRecovering:
		next = "finish recovery with " + recover
	case providerStopping:
		next = forward + ", or restore the source provider with " + recover
	default:
		next = forward
	}
	guidance := ""
	if kubeContext != nil {
		guidance = UnnamedContextGuidance(*kubeContext)
	}
	return fmt.Errorf("TLS provider transition to %s is unfinished in %s; %s.%s", state.Plan.Target, state.Phase, next, guidance)
}

// radUpgradeCommand returns a rad upgrade command for the cluster kubeContext selects.
func radUpgradeCommand(kubeContext *string, arguments string) string {
	command := "rad upgrade kubernetes " + arguments
	switch {
	case kubeContext == nil:
		command += " and the --kubecontext this command used"
	case !clikubernetes.IsUnnamedKubeContext(*kubeContext):
		command += " --kubecontext " + QuoteFlagValue(*kubeContext)
	}
	return command
}

func (i *Impl) completedProviderJournalValidator(namespace, release string) func(*corev1.ConfigMap) error {
	return func(cm *corev1.ConfigMap) error {
		if err := validateCompletedProviderTransitionJournal(cm, namespace, release); err != nil {
			return err
		}
		if i.validateCompletedProviderJournal != nil {
			return i.validateCompletedProviderJournal(cm)
		}
		return nil
	}
}

const providerTransitionTemplate = "templates/global/provider-transition.yaml"

// checkProviderBeforeChange applies the chart's provider guard
// (templates/global/provider-transition.yaml) once, before install, upgrade,
// reinstall or a bootstrap retry changes dependencies, Secrets or the release.
// The chart admits terminal provider transition journals and, only while applying,
// the transition's own provider change; this refuses the rest earlier with guidance. A bootstrap applies its
// own record check. Otherwise a missing record is refused only for a release
// that has deployed: the chart also admits a published initial bootstrap, and it
// decides the retries of releases that never deployed.
func (i *Impl) checkProviderBeforeChange(ctx context.Context, kubeContext string, options ClusterOptions, operation string, selected *chart.Chart, history []*releasev1.Release, values map[string]any, bootstrap *initialCertificateInstaller) error {
	namespace, release := options.Radius.Namespace, options.Radius.ReleaseName
	store, err := i.rotationStoreForContext(kubeContext, namespace)
	if err != nil {
		return fmt.Errorf("cannot check the installed TLS provider before %s: %w", operation, err)
	}
	transition := providerTransitionConsented(ctx)
	journal, err := store.kube.CoreV1().ConfigMaps(namespace).Get(ctx, providerTransitionJournal, metav1.GetOptions{})
	if err == nil {
		state, err := decodeProviderTransitionJournal(journal, namespace, release)
		if err != nil {
			return fmt.Errorf("cannot %s Radius: %w; preserve the provider transition journal for investigation", operation, err)
		}
		if !state.terminal() && !transition {
			return fmt.Errorf("cannot %s Radius: %w", operation, errUnfinishedProviderTransition(state, &kubeContext))
		}
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("cannot inspect provider transition journal: %w", err)
	}
	if bootstrap != nil {
		return bootstrap.checkFreshProviderRecord(ctx)
	}
	if selected == nil || !slices.ContainsFunc(selected.Templates, func(file *common.File) bool { return file.Name == providerTransitionTemplate }) {
		return nil
	}
	config, err := store.kube.CoreV1().ConfigMaps(namespace).Get(ctx, "ucp-config", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if !slices.ContainsFunc(history, func(rel *releasev1.Release) bool {
			return rel != nil && rel.Info != nil && (rel.Info.Status == releasecommon.StatusDeployed || rel.Info.Status == releasecommon.StatusSuperseded)
		}) {
			return nil
		}
		journal, err := store.kube.CoreV1().ConfigMaps(namespace).Get(ctx, initialCertificateJournal, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("cannot inspect initial certificate journal: %w", err)
		}
		if err == nil {
			var state struct{ Phase string }
			if json.Unmarshal([]byte(journal.Data[rotationJournalKey]), &state) == nil && state.Phase == "published" {
				return nil
			}
		}
		return fmt.Errorf("cannot %s Radius: ConfigMap %s/ucp-config, which records the installed TLS provider, is missing, so the chart rejects the deployed release; restore it from the release's configuration before retrying. rad has not changed cert-manager or Radius", operation, namespace)
	}
	if err != nil {
		return fmt.Errorf("cannot inspect ucp-config: %w", err)
	}
	provider, legacyOff, err := parseProviderRecord(config, namespace, release)
	if err != nil {
		return fmt.Errorf("cannot %s Radius: %w; preserve the release for a supported migration", operation, err)
	}
	if legacyOff {
		return nil
	}
	if provider != "radius" && provider != "external" {
		return fmt.Errorf("cannot %s Radius: ucp-config has an invalid TLS provider record %q; preserve the release for a supported migration", operation, provider)
	}
	target := "radius"
	if selectedProvider, found, _ := unstructured.NestedString(values, "global", "rbac", "tls", "provider"); found {
		target = selectedProvider
	}
	// A consented transition revalidates the installed provider under the operation Lease.
	if provider != target && !transition {
		return fmt.Errorf("cannot %s Radius: ucp-config records TLS provider %q but %q is selected; change the provider only with rad upgrade kubernetes --%s", operation, provider, target, confirmProviderOutageFlag)
	}
	return nil
}

type providerTransitionConsentKey struct{}

// withProviderTransitionConsent lets the preflight guards admit an unfinished
// provider transition journal and a provider change. The executor revalidates
// both under the operation Lease before it mutates anything.
func withProviderTransitionConsent(ctx context.Context) context.Context {
	return context.WithValue(ctx, providerTransitionConsentKey{}, true)
}

func providerTransitionConsented(ctx context.Context) bool {
	consented, _ := ctx.Value(providerTransitionConsentKey{}).(bool)
	return consented
}

func (i *Impl) checkCompletedProviderJournal(ctx context.Context, store *rotationStore) error {
	journal, err := store.kube.CoreV1().ConfigMaps(store.namespace).Get(ctx, providerTransitionJournal, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot inspect provider transition journal: %w", err)
	}
	if providerTransitionConsented(ctx) {
		_, err := decodeProviderTransitionJournal(journal, store.namespace, store.release)
		return err
	}
	return i.completedProviderJournalValidator(store.namespace, store.release)(journal)
}

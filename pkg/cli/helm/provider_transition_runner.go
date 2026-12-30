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
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
)

var (
	errProviderOutageConsent = fmt.Errorf("changing the TLS provider stops every Radius workload until the new provider is verified; "+
		"rerun with --%s to consent to the outage (--yes does not imply it)", confirmProviderOutageFlag)
	errExternalToRadiusMode = errors.New("TLS provider transition from external to radius supports only the selfSigned certificate mode; " +
		"caSecret and issuerRef are not yet supported (radius-project/radius#14047)")
)

// providerTransitionExecutor runs a stop-the-world TLS provider transition under the
// shared identity operation Lease. Stopping is the only recoverable phase. Applying is
// the point of no return: it rewrites the CA journal and the Helm release, so a later
// interruption is finished by rerunning the same selection.
type providerTransitionExecutor struct {
	impl        *Impl
	store       *rotationStore
	kubeContext string
	timeout     time.Duration
	// apply upgrades the Helm release to the journal's target and returns its revision.
	// It calls scaleUp after the release is upgraded and before it waits for UCP, so
	// the restart never depends on how Helm merges the drained replica counts.
	apply func(ctx context.Context, scaleUp func(context.Context) error) (int, error)
	// observeLoadedTrust replaces only the transport; the barrier predicate is never replaced.
	observeLoadedTrust loadedTrustObserveFunc
	// selected and values render the internal CA an external->radius transition stages.
	selected *chart.Chart
	values   map[string]any

	operation *identityOperation
	// readOnly marks the copy preflight admits with, which holds no operation Lease.
	readOnly bool
	journal  *corev1.ConfigMap
	state    providerTransitionState
}

// providerTransitionRequest is the selection a forward run must finish.
type providerTransitionRequest struct {
	Source, Target   authz.TLSProvider
	Mode             authz.Mode
	BaselineRevision int
	ConfirmOutage    bool
	// CertificateMode is the selected global.rbac.certificates.mode.
	CertificateMode string
}

func checkProviderTransitionRequest(request providerTransitionRequest) error {
	if request.Source == authz.TLSProviderExternal && request.Target == authz.TLSProviderRadius && request.CertificateMode != "selfSigned" {
		return errExternalToRadiusMode
	}
	if request.Mode == authz.ModeOff {
		return errors.New("a TLS provider transition requires active authorization; Off is not a transition bridge")
	}
	if !request.ConfirmOutage {
		return errProviderOutageConsent
	}
	return nil
}

// run starts a transition, or resumes an unfinished one with the same target and mode.
func (e *providerTransitionExecutor) run(ctx context.Context, request providerTransitionRequest) error {
	if err := checkProviderTransitionRequest(request); err != nil {
		return err
	}
	if e.apply == nil {
		return errors.New("TLS provider transition requires its Helm apply")
	}
	return e.withOperation(ctx, func(ctx context.Context) error {
		plan, err := e.admit(ctx, request)
		if err != nil {
			return err
		}
		if plan == nil {
			e.impl.logInfo("Resuming the TLS provider transition to %s from %s", e.state.Plan.Target, e.state.Phase)
		} else {
			e.impl.logInfo("Stopping every Radius workload to change the TLS provider from %s to %s; Radius is unavailable until the transition completes", plan.Source, plan.Target)
			if err := e.save(ctx, providerTransitionState{Version: 2, Plan: *plan, Phase: providerStopping}); err != nil {
				return err
			}
		}
		for {
			switch e.state.Phase {
			case providerStopping:
				if err := e.stop(ctx); err != nil {
					return err
				}
			case providerApplying:
				if err := e.applyTarget(ctx); err != nil {
					return err
				}
			case providerVerifying:
				if err := e.verify(ctx); err != nil {
					return err
				}
			case providerComplete:
				e.impl.logInfo("TLS provider transition to %s complete", e.state.Plan.Target)
				return nil
			default:
				return fmt.Errorf("TLS provider transition cannot continue from %s", e.state.Phase)
			}
		}
	})
}

// preflight runs run's admission without the operation Lease, so --preflight-only
// refuses exactly what run would refuse before its first write and writes nothing.
func (e *providerTransitionExecutor) preflight(ctx context.Context, request providerTransitionRequest) error {
	if err := checkProviderTransitionRequest(request); err != nil {
		return err
	}
	if e.store == nil || e.impl == nil {
		return errors.New("TLS provider transition requires its store")
	}
	ctx, cancel := context.WithTimeout(ctx, effectiveTimeout(e.timeout))
	defer cancel()
	readOnly := *e
	readOnly.readOnly, readOnly.operation = true, nil
	if err := readOnly.loadJournal(ctx); err != nil {
		return err
	}
	_, err := readOnly.admit(ctx, request)
	return err
}

// admit refuses a request run must not start or resume. It returns the plan begin
// records for a new transition, or nil to resume the unfinished journal.
func (e *providerTransitionExecutor) admit(ctx context.Context, request providerTransitionRequest) (*providerTransitionPlan, error) {
	if e.journal != nil && !e.state.terminal() {
		plan := e.state.Plan
		if e.state.Phase == providerRecovering {
			return nil, fmt.Errorf("TLS provider transition recovery is unfinished; rerun with --%s", recoverProviderTransitionFlag)
		}
		if plan.Target != string(request.Target) || plan.Mode != string(request.Mode) {
			return nil, fmt.Errorf("an unfinished TLS provider transition targets %s in %s mode; rerun that selection with --%s, or --%s while it is still stopping",
				plan.Target, plan.Mode, confirmProviderOutageFlag, recoverProviderTransitionFlag)
		}
		return nil, nil
	}
	if request.Source == request.Target {
		return nil, errors.New("the selected TLS provider is already installed")
	}
	return e.begin(ctx, request)
}

// recover restores the source provider of a transition that is still stopping.
// The journal is marked reverted only after every component has loaded the source
// provider again; until then it stays resumable in recovering.
func (e *providerTransitionExecutor) recover(ctx context.Context) error {
	return e.withOperation(ctx, func(ctx context.Context) error {
		if e.journal == nil || e.state.Phase == providerComplete {
			return errors.New("there is no unfinished TLS provider transition to recover")
		}
		switch e.state.Phase {
		case providerReverted:
			return nil
		case providerStopping:
			if err := e.advance(ctx, providerRecovering, nil); err != nil {
				return err
			}
		case providerRecovering:
		default:
			return e.errPastPointOfNoReturn(fmt.Errorf("--%s cannot revert a transition in %s", recoverProviderTransitionFlag, e.state.Phase))
		}
		plan := e.state.Plan
		if err := e.cleanupInternal(ctx); err != nil {
			return fmt.Errorf("cannot remove the staged internal CA: %w", err)
		}
		if err := e.restoreWorkloads(ctx); err != nil {
			return err
		}
		if err := pollUntil(ctx, "source provider loaded by every component", e.operation.check, func(ctx context.Context) error {
			return e.checkLoaded(ctx, authz.TLSProvider(plan.Source), authz.Mode(plan.Mode), false)
		}); err != nil {
			return err
		}
		if err := e.advance(ctx, providerReverted, nil); err != nil {
			return err
		}
		e.impl.logInfo("TLS provider transition recovered; Radius runs the %s provider again", plan.Source)
		return nil
	})
}

func (e *providerTransitionExecutor) withOperation(ctx context.Context, run func(context.Context) error) error {
	if e.store == nil || e.impl == nil {
		return errors.New("TLS provider transition requires its store")
	}
	ctx, cancel := context.WithTimeout(ctx, effectiveTimeout(e.timeout))
	defer cancel()
	return withIdentityOperation(ctx, e.store.kube, e.store.namespace, func(operation *identityOperation) error {
		e.operation = operation
		if err := e.loadJournal(ctx); err != nil {
			return err
		}
		return run(ctx)
	})
}

func (e *providerTransitionExecutor) loadJournal(ctx context.Context) error {
	journal, err := e.store.kube.CoreV1().ConfigMaps(e.store.namespace).Get(ctx, providerTransitionJournal, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		e.journal = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot inspect provider transition journal: %w", err)
	}
	state, err := decodeProviderTransitionJournal(journal, e.store.namespace, e.store.release)
	if err != nil {
		return err
	}
	e.journal, e.state = journal, state
	return nil
}

// begin observes the source provider and pins aggregation trust and every workload's
// replica count in the plan run records as stopping. It writes nothing.
func (e *providerTransitionExecutor) begin(ctx context.Context, request providerTransitionRequest) (*providerTransitionPlan, error) {
	if request.BaselineRevision < 1 {
		return nil, errors.New("a TLS provider transition requires the deployed Helm revision")
	}
	if request.Target == authz.TLSProviderExternal {
		if err := e.checkInitialInternalRoot(ctx); err != nil {
			return nil, fmt.Errorf("TLS provider transition blocked before mutation: %w", err)
		}
	}
	aggregation, err := e.store.aggregationTransitionSnapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot pin aggregation trust before the TLS provider transition: %w", err)
	}
	if err := e.checkLoaded(ctx, request.Source, request.Mode, false); err != nil {
		return nil, fmt.Errorf("TLS provider transition blocked before mutation: %w", err)
	}
	plan := providerTransitionPlan{
		ID: uuid.NewString(), Namespace: e.store.namespace, Release: e.store.release,
		Source: string(request.Source), Target: string(request.Target), Mode: string(request.Mode),
		BaselineRevision: request.BaselineRevision, Aggregation: aggregation,
	}
	if e.journal != nil {
		plan.PreviousJournalUID, plan.PreviousJournalVersion = e.journal.UID, e.journal.ResourceVersion
	}
	for _, name := range providerTransitionWorkloads {
		deployment, err := e.workload(ctx, name, "")
		if err != nil {
			return nil, err
		}
		replicas := deploymentReplicas(deployment)
		if replicas < 1 {
			return nil, fmt.Errorf("%s Deployment is scaled to zero; restore it before changing the TLS provider", name)
		}
		plan.Workloads = append(plan.Workloads, providerTransitionWorkload{Name: name, UID: deployment.UID, Replicas: replicas})
	}
	if request.Target == authz.TLSProviderRadius {
		if err := e.beginInternal(ctx, &plan); err != nil {
			return nil, fmt.Errorf("TLS provider transition blocked before mutation: %w", err)
		}
	}
	return &plan, nil
}

// stop drains every workload, re-checks the pinned aggregation trust and records the
// CA journal it will rewrite. Applying is recorded only after every pod is gone.
func (e *providerTransitionExecutor) stop(ctx context.Context) error {
	for _, workload := range e.state.Plan.Workloads {
		if err := e.scale(ctx, workload, 0); err != nil {
			return err
		}
	}
	if err := pollUntil(ctx, "every Radius pod stopped", e.operation.check, e.checkDrained); err != nil {
		return err
	}
	if err := e.checkStopped(ctx); err != nil {
		return err
	}
	plan := e.state.Plan
	if plan.Internal != nil {
		if err := e.stageInternal(ctx); err != nil {
			return fmt.Errorf("cannot stage the internal CA; recover with --%s: %w", recoverProviderTransitionFlag, err)
		}
		// Issuance can take a while; nothing may have restarted or re-pointed meanwhile.
		if err := e.checkStopped(ctx); err != nil {
			return err
		}
		plan = e.state.Plan
	}
	if plan.Aggregation.Complete {
		journal, err := e.store.pinnedCAJournal(ctx, plan.Aggregation.JournalUID, "during the TLS provider transition")
		if err != nil {
			return err
		}
		plan.CARewrite = &providerCARewrite{JournalUID: journal.UID, PriorResourceVersion: journal.ResourceVersion,
			PriorSHA256: certificateJournalSHA256(journal.Data[rotationJournalKey])}
	}
	return e.advance(ctx, providerApplying, &plan)
}

// checkStopped requires every workload still drained and the pinned aggregation trust
// unchanged, so applying is recorded only while both still hold.
func (e *providerTransitionExecutor) checkStopped(ctx context.Context) error {
	if err := e.checkDrained(ctx); err != nil {
		return fmt.Errorf("%w; recover with --%s", err, recoverProviderTransitionFlag)
	}
	current, err := e.store.aggregationTransitionSnapshot(ctx)
	if err != nil {
		return err
	}
	if current != e.state.Plan.Aggregation {
		return fmt.Errorf("aggregation trust changed while the TLS provider transition was stopping; recover with --%s", recoverProviderTransitionFlag)
	}
	return nil
}

// applyTarget rewrites the CA journal and upgrades the release. Both are idempotent
// for this transition, so an interrupted apply is finished by rerunning it.
func (e *providerTransitionExecutor) applyTarget(ctx context.Context) error {
	if stage := e.state.Plan.Internal; stage != nil {
		if err := e.checkStagedCA(ctx, *stage); err != nil {
			return e.errPastPointOfNoReturn(fmt.Errorf("its staged internal CA changed; inspect it before rerunning: %w", err))
		}
	}
	if rewrite := e.state.Plan.CARewrite; rewrite != nil {
		if err := e.operation.check(ctx); err != nil {
			return err
		}
		if err := e.store.rewriteCAJournal(ctx, e.state.Plan.ID, *rewrite, e.state.Plan.Internal); err != nil {
			return err
		}
	}
	if err := e.operation.check(ctx); err != nil {
		return err
	}
	revision, err := e.apply(ctx, e.scaleUp)
	if err != nil {
		return e.errPastPointOfNoReturn(err)
	}
	if revision <= e.state.Plan.BaselineRevision {
		return errors.New("TLS provider transition apply did not create a newer Helm revision")
	}
	next := e.state
	next.Phase, next.AppliedRevision = providerVerifying, revision
	return e.save(ctx, next)
}

// errPastPointOfNoReturn spells out the manual recovery for a transition that is
// applying or verifying: its workloads stay at zero replicas until a rerun finishes it.
func (e *providerTransitionExecutor) errPastPointOfNoReturn(cause error) error {
	plan := e.state.Plan
	return fmt.Errorf("TLS provider transition to %s is past its point of no return (applying started), so its Radius workloads stay "+
		"scaled to zero until it finishes and --%s cannot revert it. To recover: "+
		"(1) resolve the cause below; "+
		"(2) if a killed rad left Lease %s/%s or a pending Helm revision, confirm no rad or Helm process still writes to the cluster before removing it, "+
		"and never roll the release back to the other provider, because native Helm rollback skips the chart's provider guards; "+
		"(3) run %s with the same chart and settings (mode %s), which resumes from ConfigMap %s/%s, applies the target and restores the recorded replica counts. "+
		"Do not scale the workloads up by hand: %w",
		plan.Target, recoverProviderTransitionFlag, e.store.namespace, identityOperationLeaseName,
		radUpgradeCommand(&e.kubeContext, fmt.Sprintf("--tls-provider %s --%s", plan.Target, confirmProviderOutageFlag)),
		plan.Mode, e.store.namespace, providerTransitionJournal, cause)
}

// verify restores the recorded replica counts, which the chart's defaults overwrite,
// and completes only after every component reports the target provider.
func (e *providerTransitionExecutor) verify(ctx context.Context) error {
	plan := e.state.Plan
	if err := e.restoreWorkloads(ctx); err != nil {
		return err
	}
	if err := pollUntil(ctx, "target provider loaded by every component", e.operation.check, func(ctx context.Context) error {
		if stage := plan.Internal; stage != nil {
			current, err := e.store.currentInternalCA(ctx)
			if err != nil {
				return err
			}
			if current != stage.CASHA256 {
				return errors.New("the radius chart did not publish the staged internal CA")
			}
		}
		return e.checkLoaded(ctx, authz.TLSProvider(plan.Target), authz.Mode(plan.Mode), true)
	}); err != nil {
		return err
	}
	return e.advance(ctx, providerComplete, nil)
}

func (e *providerTransitionExecutor) scaleUp(ctx context.Context) error {
	for _, workload := range e.state.Plan.Workloads {
		if err := e.scale(ctx, workload, workload.Replicas); err != nil {
			return err
		}
	}
	return nil
}

func (e *providerTransitionExecutor) restoreWorkloads(ctx context.Context) error {
	if err := e.scaleUp(ctx); err != nil {
		return err
	}
	return pollUntil(ctx, "every Radius workload ready at its recorded replica count", e.operation.check, e.checkReady)
}

// checkLoaded is the loaded-trust barrier. A missing, stale or ambiguous report never
// counts, and a missing engine report fails closed (radius-project/radius#14047).
func (e *providerTransitionExecutor) checkLoaded(ctx context.Context, provider authz.TLSProvider, mode authz.Mode, aggregation bool) error {
	if err := e.checkOperation(ctx); err != nil {
		return err
	}
	api, err := e.store.dynamic.Resource(apiServiceResource).Get(ctx, radiusAPIService, metav1.GetOptions{})
	if err != nil {
		return err
	}
	anchors, err := apiServiceBundle(api)
	if err != nil {
		return err
	}
	if e.journal != nil && !e.state.terminal() {
		digest, _, err := mtls.TrustBundleDigest(anchors, e.store.now())
		if err != nil || digest != e.state.Plan.Aggregation.TrustSHA256 || api.GetUID() != e.state.Plan.Aggregation.APIServiceUID ||
			e.store.checkLifecycleAPIService(api) != nil {
			return errors.New("aggregation trust changed during the TLS provider transition")
		}
	}
	internalCA := ""
	if provider == authz.TLSProviderRadius {
		if internalCA, err = e.store.currentInternalCA(ctx); err != nil {
			return err
		}
	}
	observation, err := loadedTrustObserverFor(e.observeLoadedTrust, e.kubeContext)(ctx, LoadedTrustTarget{Namespace: e.store.namespace, Release: e.store.release, AggregationCA: anchors})
	if err != nil {
		return fmt.Errorf("cannot observe loaded trust: %w", err)
	}
	if err := checkProviderLoadedTrust(provider, mode, internalCA, observation); err != nil {
		return err
	}
	// The receipt must describe the APIService that existed throughout the observation.
	after, err := e.store.dynamic.Resource(apiServiceResource).Get(ctx, radiusAPIService, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if after.GetUID() != api.GetUID() || !apiequality.Semantic.DeepEqual(after.Object["spec"], api.Object["spec"]) {
		return errors.New("the Radius APIService changed while loaded trust was observed")
	}
	if aggregation {
		if err := checkAggregationEvidence(observation); err != nil {
			return err
		}
	}
	return e.checkOperation(ctx)
}

// checkOperation requires the pinned operation Lease, except in a read-only preflight.
func (e *providerTransitionExecutor) checkOperation(ctx context.Context) error {
	if e.readOnly {
		return ctx.Err()
	}
	return e.operation.check(ctx)
}

// workload returns a Helm-owned Deployment of this release, pinned to uid when set.
func (e *providerTransitionExecutor) workload(ctx context.Context, name string, uid string) (*appsv1.Deployment, error) {
	deployment, err := e.store.kube.AppsV1().Deployments(e.store.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("cannot read %s Deployment: %w", name, err)
	}
	if deployment.UID == "" || deployment.DeletionTimestamp != nil || !helmOwned(deployment, e.store.namespace, e.store.release) {
		return nil, fmt.Errorf("%s Deployment is not owned by Helm release %q", name, e.store.release)
	}
	if uid != "" && string(deployment.UID) != uid {
		return nil, fmt.Errorf("%s Deployment was replaced during the TLS provider transition", name)
	}
	return deployment, nil
}

func deploymentReplicas(deployment *appsv1.Deployment) int32 {
	if deployment.Spec.Replicas == nil {
		return 1
	}
	return *deployment.Spec.Replicas
}

func (e *providerTransitionExecutor) scale(ctx context.Context, workload providerTransitionWorkload, replicas int32) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := e.operation.check(ctx); err != nil {
			return err
		}
		deployment, err := e.workload(ctx, workload.Name, string(workload.UID))
		if err != nil {
			return err
		}
		if deploymentReplicas(deployment) == replicas {
			return nil
		}
		deployment.Spec.Replicas = &replicas
		_, err = e.store.kube.AppsV1().Deployments(e.store.namespace).Update(ctx, deployment, metav1.UpdateOptions{FieldManager: FieldManager})
		return err
	})
}

// checkDrained holds when no workload is scaled up and no pod, including a
// terminating one, matches any workload's selector.
func (e *providerTransitionExecutor) checkDrained(ctx context.Context) error {
	for _, workload := range e.state.Plan.Workloads {
		deployment, err := e.workload(ctx, workload.Name, string(workload.UID))
		if err != nil {
			return err
		}
		if deploymentReplicas(deployment) != 0 {
			return fmt.Errorf("%s Deployment was scaled up during the TLS provider transition", workload.Name)
		}
		selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
		if err != nil || selector.Empty() {
			return fmt.Errorf("%s Deployment has no usable selector", workload.Name)
		}
		pods, err := e.store.kube.CoreV1().Pods(e.store.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return err
		}
		if len(pods.Items) != 0 {
			return fmt.Errorf("%s still has %d pods", workload.Name, len(pods.Items))
		}
	}
	return nil
}

func (e *providerTransitionExecutor) checkReady(ctx context.Context) error {
	for _, workload := range e.state.Plan.Workloads {
		deployment, err := e.workload(ctx, workload.Name, string(workload.UID))
		if err != nil {
			return err
		}
		if deploymentReplicas(deployment) != workload.Replicas || !ucpRolledOut(deployment) || deployment.Status.ReadyReplicas != workload.Replicas {
			return fmt.Errorf("%s Deployment is not ready at %d replicas", workload.Name, workload.Replicas)
		}
	}
	return nil
}

func (e *providerTransitionExecutor) advance(ctx context.Context, phase providerTransitionPhase, plan *providerTransitionPlan) error {
	next := e.state
	if plan != nil {
		next.Plan = *plan
	}
	next.Phase = phase
	return e.save(ctx, next)
}

// save writes the journal with the observed resourceVersion as a precondition, so a
// concurrent writer fails the transition instead of being overwritten.
func (e *providerTransitionExecutor) save(ctx context.Context, next providerTransitionState) error {
	if err := next.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := e.operation.check(ctx); err != nil {
		return err
	}
	client := e.store.kube.CoreV1().ConfigMaps(e.store.namespace)
	var saved *corev1.ConfigMap
	if e.journal == nil {
		saved, err = client.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: providerTransitionJournal, Namespace: e.store.namespace,
				Labels: map[string]string{providerTransitionMarker: e.store.release}},
			Data: map[string]string{providerTransitionKey: string(data)},
		}, metav1.CreateOptions{FieldManager: FieldManager})
	} else {
		updated := e.journal.DeepCopy()
		updated.Data = map[string]string{providerTransitionKey: string(data)}
		saved, err = client.Update(ctx, updated, metav1.UpdateOptions{FieldManager: FieldManager})
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		return errors.New("provider transition journal changed concurrently; stop and investigate before retrying")
	}
	if err != nil {
		return err
	}
	e.journal, e.state = saved, next
	return nil
}

// checkInitialInternalRoot refuses a source whose completed initial journal still
// governs later upgrades: they recheck its pinned Certificate radius-ca, which the
// external chart deletes. A CA rotation journal supersedes those pins.
func (e *providerTransitionExecutor) checkInitialInternalRoot(ctx context.Context) error {
	_, initial, err := readInitialCertificateJournal(ctx, e.store)
	if apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := e.store.kube.CoreV1().ConfigMaps(e.store.namespace).Get(ctx, rotationJournalName, metav1.GetOptions{}); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	for key := range initial.Roots {
		if _, name, err := initialRootResource(key); err == nil && name == "radius-ca" {
			return errors.New("the initial certificate journal pins Certificate radius-ca, which the external provider's chart removes; " +
				"a radius-to-external transition before the first CA rotation is not yet supported (radius-project/radius#14047)")
		}
	}
	return nil
}

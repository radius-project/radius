// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NamespaceMappingChange names only removed authority, not deletion targets.
type NamespaceMappingChange struct {
	Namespace      string
	Removed        bool
	ResourceGroups []string
	Environments   []string
}

// MappingRevocationPlan is an isolated advisory diff and validated replacement.
// The executor uses its own last published snapshot, not the supplied before
// snapshot, and revalidates persisted records even when the diff is empty.
type MappingRevocationPlan struct {
	changes  []NamespaceMappingChange
	policy   *authz.NamespacePolicy
	mappings authz.NamespaceMappings
}

// PlanMappingRevocation validates both C1 snapshots using the installation's
// trusted source options and computes lost authority.
// Additions, target reordering and case-only changes require no revocation.
func PlanMappingRevocation(options authz.Options, before, after authz.NamespaceMappings) (*MappingRevocationPlan, error) {
	options.NamespaceMappings = before
	if _, err := options.NewNamespacePolicy(); err != nil {
		return nil, fmt.Errorf("previous namespace mapping: %w", err)
	}
	options.NamespaceMappings = after
	policy, err := options.NewNamespacePolicy()
	if err != nil {
		return nil, fmt.Errorf("replacement namespace mapping: %w", err)
	}
	plan := &MappingRevocationPlan{policy: policy, mappings: make(authz.NamespaceMappings, len(after))}
	for namespace, mapping := range after {
		plan.mappings[namespace] = authz.NamespaceMapping{
			Revision:       mapping.Revision,
			ResourceGroups: slices.Clone(mapping.ResourceGroups),
			Environments:   slices.Clone(mapping.Environments),
		}
	}
	for namespace, previous := range before {
		current, exists := after[namespace]
		change := NamespaceMappingChange{
			Namespace: namespace, Removed: !exists,
			ResourceGroups: removedMappingTargets(previous.ResourceGroups, current.ResourceGroups),
			Environments:   removedMappingTargets(previous.Environments, current.Environments),
		}
		if change.Removed || len(change.ResourceGroups)+len(change.Environments) != 0 {
			plan.changes = append(plan.changes, change)
		}
	}
	slices.SortFunc(plan.changes, func(a, b NamespaceMappingChange) int { return strings.Compare(a.Namespace, b.Namespace) })
	return plan, nil
}

func removedMappingTargets(before, after []string) []string {
	retained := canonicalMappingTargets(after)
	var removed []string
	for _, target := range canonicalMappingTargets(before) {
		if _, exists := slices.BinarySearch(retained, target); !exists {
			removed = append(removed, target)
		}
	}
	return removed
}

// Changes returns a copy so callers cannot change the planned namespace set.
func (p *MappingRevocationPlan) Changes() []NamespaceMappingChange {
	changes := slices.Clone(p.changes)
	for i := range changes {
		changes[i].ResourceGroups = slices.Clone(changes[i].ResourceGroups)
		changes[i].Environments = slices.Clone(changes[i].Environments)
	}
	return changes
}

// MappingRevocationStore matches B's canonical revocation, including retries of
// interrupted cascades for matching terminal records.
// The protected host must inject the same store used by this authority.
type MappingRevocationStore interface {
	controllerMappingStateStore
	checkControllerMappingBootstrap(context.Context, uint64) error
	PolicyGeneration(context.Context) (uint64, error)
	AdvancePolicyGenerationFrom(context.Context, uint64, uint64) (uint64, error)
	RevokeControllerMappingBefore(context.Context, string, model.NamespaceKey, uint64, func(model.Approval) bool, func(context.Context, model.NamespaceKey) error) ([]string, error)
	recoverControllerMappingBefore(context.Context, string, model.NamespaceKey, uint64) ([]string, error)
}

const mappingAdvanceAttempts = 4

// mappingNamespaces reads B's canonical records, including terminal roots whose
// interrupted cascades must be retried. Stored identities select namespaces to
// inspect; only the host's independently verified identities authorize the scan.
func (s *Store) mappingNamespaces(ctx context.Context, clusterID string) ([]string, error) {
	names := make(map[string]bool)
	var failures []error
	err := s.each(ctx, model.RecordType, func(obj database.Object) error {
		var record model.Record
		if err := obj.As(&record); err != nil {
			failures = append(failures, fmt.Errorf("decode execution record %s: %w", obj.ID, err))
			return nil
		}
		if p := record.Approval.Provenance; p != nil && p.ClusterID == clusterID {
			names[p.Namespace.Name] = true
		}
		return nil
	})
	failures = append(failures, err)
	var namespaces []string
	for name := range names {
		namespaces = append(namespaces, name)
	}
	slices.Sort(namespaces)
	return namespaces, errors.Join(failures...)
}

// RevokeMappingChanges publishes a replacement before revalidating stored work.
// Off and DryRun diagnose without writes. Errors require retry with current policy.
// Canonical revocation repairs interrupted cascades on retry; the executor does
// not duplicate recovery or run unrelated retention cleanup. No resources are
// deleted. C's state CAS commits revisions before B's generation advance; stale
// publishers cannot reverse committed administrator intent.
// The local fence also serializes this adapter's issuance and callback calls.
func (a *ControllerAuthority) RevokeMappingChanges(ctx context.Context, plan *MappingRevocationPlan, namespaces map[string]model.NamespaceKey, store MappingRevocationStore, publish func(context.Context, NamespacePolicySnapshot) error) (ended []string, resultErr error) {
	mode, err := authz.ParseMode(string(a.authority.options.ComponentMode))
	if err != nil {
		return nil, err
	}
	if mode == authz.ModeOff {
		if plan != nil {
			a.mappingPublicationDiagnostic(ctx, mode, plan.mappings)
		}
		return nil, nil
	}
	a.mappingFence.Lock()
	defer a.mappingFence.Unlock()
	if mode == authz.ModeEnforce {
		defer func() { a.mappingPublicationErr = resultErr }()
	}
	if plan == nil || plan.policy == nil {
		return nil, fmt.Errorf("validated mapping revocation plan is required")
	}
	currentPlan, err := PlanMappingRevocation(a.sourceAdmission, a.publishedMappings, plan.mappings)
	if err != nil {
		return nil, err
	}
	if mode == authz.ModeDryRun {
		a.mappingPublicationDiagnostic(ctx, mode, currentPlan.mappings)
		ucplog.FromContextOrDiscard(ctx).Info("DryRun: would revoke stored work no longer admitted by the current namespace mapping")
		changes := currentPlan.changes
		if a.publishedMappings == nil {
			// This is an advisory log only; never use caller history to limit
			// the Enforce scan after startup.
			changes = plan.changes
		}
		for _, change := range changes {
			ucplog.FromContextOrDiscard(ctx).Info("DryRun: would revoke narrowed namespace mapping", "namespace", change.Namespace,
				"removed", change.Removed, "resourceGroups", change.ResourceGroups, "environments", change.Environments)
		}
		return nil, nil
	}
	if err := a.authority.enabled(); err != nil {
		return nil, err
	}
	// Any failed publication/recovery leaves this adapter unavailable until
	// a complete retry succeeds. It cannot gate another replica on read failure.
	if store == nil || publish == nil || a.authority.options.Controller == nil {
		return nil, fmt.Errorf("mapping revocation requires the B store and protected policy publisher")
	}
	clusterID := a.authority.options.Controller.ClusterID
	state, err := a.commitMappingRevision(ctx, store, currentPlan.mappings, namespaces)
	if err != nil {
		return nil, err
	}
	generation := state.TargetGeneration
	replacement := NamespacePolicySnapshot{Policy: currentPlan.policy, PolicyGeneration: generation}
	if err := publish(ctx, replacement); err != nil {
		return nil, fmt.Errorf("publish replacement namespace mapping: %w", err)
	}
	current, err := a.mappings(ctx)
	if err != nil || current != replacement {
		return nil, fmt.Errorf("replacement policy is not the authority's published snapshot: %w", errors.Join(err, errors.New("publication must be retried")))
	}
	a.publishedMappings = currentPlan.mappings
	a.publishedPolicy = currentPlan.policy
	var failures []error
	reader, ok := a.authority.options.Store.(interface {
		mappingNamespaces(context.Context, string) ([]string, error)
	})
	if !ok {
		return nil, fmt.Errorf("mapping published; canonical record namespace scan unavailable; revocation must be retried")
	}
	stored, err := reader.mappingNamespaces(ctx, clusterID)
	if err != nil {
		failures = append(failures, err)
	}
	for _, change := range currentPlan.changes {
		stored = append(stored, change.Namespace)
	}
	for name := range namespaces {
		stored = append(stored, name)
	}
	slices.Sort(stored)
	for _, name := range slices.Compact(stored) {
		namespace, err := mappingNamespaceIdentity(namespaces, name)
		if err == nil {
			if identityErr := model.ValidateNamespace(clusterID, namespace); identityErr != nil {
				err = fmt.Errorf("namespace %s: %w", name, identityErr)
			}
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		ids, err := store.RevokeControllerMappingBefore(ctx, clusterID, namespace, generation, func(approval model.Approval) bool {
			checkErr := a.checkNamespace(ctx, approval, &replacement)
			var denied *authz.DeniedError
			if errors.As(checkErr, &denied) && denied.Code == v1.CodeAuthorizationUnavailable {
				failures = append(failures, checkErr)
			}
			return checkErr == nil
		}, a.VerifyNamespace)
		ended = append(ended, ids...)
		if err != nil {
			failures = append(failures, fmt.Errorf("revoke namespace %s: %w", name, err))
		}
	}
	if err := errors.Join(failures...); err != nil {
		return ended, fmt.Errorf("mapping published; revocation recovery must be retried: %w", err)
	}
	return ended, nil
}

func (a *ControllerAuthority) commitMappingRevision(ctx context.Context, store MappingRevocationStore, mappings authz.NamespaceMappings, namespaces map[string]model.NamespaceKey) (ControllerMappingState, error) {
	local := mappingDigests(mappings)
	for range mappingAdvanceAttempts {
		generation, err := store.PolicyGeneration(ctx)
		if err != nil {
			return ControllerMappingState{}, err
		}
		state, etag, err := store.ReadControllerMappingState(ctx)
		missing := errors.Is(err, &database.ErrNotFound{})
		if err != nil && !missing {
			return ControllerMappingState{}, err
		}
		if missing {
			if err := store.checkControllerMappingBootstrap(ctx, generation); err != nil {
				return ControllerMappingState{}, err
			}
			state = ControllerMappingState{ID: controllerMappingStateID, Namespaces: make(map[string]PublishedNamespaceMapping)}
		} else {
			if state.TargetGeneration < generation || state.TargetGeneration > generation+1 {
				return ControllerMappingState{}, fmt.Errorf("%w: state target %d, B generation %d", ErrMappingStateUnavailable, state.TargetGeneration, generation)
			}
			if state.TargetGeneration == generation+1 {
				if _, err := store.AdvancePolicyGenerationFrom(ctx, generation, state.TargetGeneration); err != nil {
					if errors.Is(err, ErrStalePolicyGeneration) {
						continue
					}
					return ControllerMappingState{}, err
				}
				generation = state.TargetGeneration
				// Digest-only persisted intent cannot supply stale replicas
				// with scopes. Clean up only already-fenced older records.
				if err := a.recoverMappingIntent(ctx, store, state, namespaces); err != nil {
					return ControllerMappingState{}, err
				}
			}
		}
		changed, err := compareMappingRevisions(state.Namespaces, local)
		if err != nil {
			// A crash can also occur after the B advance. Always retry old
			// generation cleanup before returning the stale-config denial.
			recoveryErr := a.recoverMappingIntent(ctx, store, state, namespaces)
			return ControllerMappingState{}, errors.Join(err, recoveryErr)
		}
		if !missing && !changed {
			return state, nil
		}
		if generation >= model.MaxPolicyGeneration {
			return ControllerMappingState{}, fmt.Errorf("%w: generation exhausted", ErrMappingStateUnavailable)
		}
		next := ControllerMappingState{ID: controllerMappingStateID, TargetGeneration: generation + 1, Namespaces: local}
		if err := store.CompareAndSwapControllerMappingState(ctx, etag, next); err != nil {
			if errors.Is(err, &database.ErrConcurrency{}) || errors.Is(err, &database.ErrNotFound{}) {
				continue
			}
			return ControllerMappingState{}, err
		}
		if _, err := store.AdvancePolicyGenerationFrom(ctx, generation, next.TargetGeneration); err != nil {
			if errors.Is(err, ErrStalePolicyGeneration) {
				continue
			}
			return ControllerMappingState{}, err
		}
		return next, nil
	}
	return ControllerMappingState{}, fmt.Errorf("%w: mapping publication CAS retry limit", ErrMappingStateUnavailable)
}

func (a *ControllerAuthority) mappingPublicationDiagnostic(ctx context.Context, mode authz.Mode, mappings authz.NamespaceMappings) {
	reader, ok := a.authority.options.Store.(interface {
		CheckControllerMappingPublication(context.Context, authz.NamespaceMappings) error
	})
	err := error(ErrMappingStateUnavailable)
	if ok {
		err = reader.CheckControllerMappingPublication(ctx, mappings)
	}
	if err != nil {
		message := "Mapping publication state is unavailable"
		if mode == authz.ModeDryRun && (errors.Is(err, ErrMappingRevisionStale) || errors.Is(err, ErrMappingRevisionConflict)) {
			message = "DryRun: would deny mapping publication"
		}
		ucplog.FromContextOrDiscard(ctx).Info(message, authz.LogFieldMode, mode, "error", err)
	}
}

func (a *ControllerAuthority) recoverMappingIntent(ctx context.Context, store MappingRevocationStore, state ControllerMappingState, namespaces map[string]model.NamespaceKey) error {
	if state.TargetGeneration == 0 {
		return nil
	}
	reader, ok := a.authority.options.Store.(interface {
		mappingNamespaces(context.Context, string) ([]string, error)
	})
	if !ok {
		return fmt.Errorf("%w: canonical record scan unavailable", ErrMappingStateUnavailable)
	}
	names, err := reader.mappingNamespaces(ctx, a.authority.options.Controller.ClusterID)
	var failures []error
	failures = append(failures, err)
	for _, name := range names {
		namespace, err := mappingNamespaceIdentity(namespaces, name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		_, err = store.recoverControllerMappingBefore(ctx, a.authority.options.Controller.ClusterID, namespace, state.TargetGeneration)
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func mappingNamespaceIdentity(namespaces map[string]model.NamespaceKey, name string) (model.NamespaceKey, error) {
	namespace, ok := namespaces[name]
	if !ok || namespace.Name != name {
		return model.NamespaceKey{}, fmt.Errorf("verified namespace identity required for %q", name)
	}
	return namespace, nil
}

// SetMappingRevocationCondition changes only a caller-owned condition slice.
// It never writes Kubernetes status or treats DryRun's nil error as revocation.
func SetMappingRevocationCondition(conditions *[]metav1.Condition, generation int64, mode authz.Mode, revocationErr error) error {
	parsed, err := authz.ParseMode(string(mode))
	if err != nil {
		return err
	}
	mode = parsed
	if mode == authz.ModeOff {
		return nil
	}
	condition := metav1.Condition{
		Type: "ExecutionRevocation", Status: metav1.ConditionTrue, Reason: "MappingRevoked",
		Message:            "Mapping revocation and B cascade recovery completed; deployed resources were not deleted.",
		ObservedGeneration: generation,
	}
	if mode == authz.ModeDryRun {
		condition.Status, condition.Reason = metav1.ConditionFalse, "WouldRevoke"
		condition.Message = "DryRun would revoke affected active work; no revocation or resource deletion was performed."
	} else if revocationErr != nil {
		condition.Status, condition.Reason = metav1.ConditionFalse, "RevocationPending"
		condition.Message = "Mapping revocation is incomplete and must be retried: " + revocationErr.Error()
	}
	meta.SetStatusCondition(conditions, condition)
	return nil
}

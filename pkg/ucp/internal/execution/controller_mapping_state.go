// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"k8s.io/apimachinery/pkg/util/validation"
)

const controllerMappingStateID = "controller-mapping-state"
const controllerMappingStateKey = model.RootScope + "/providers/UCP.Internal/controllerMappingStates/" + controllerMappingStateID

var (
	ErrMappingRevisionStale    = errors.New("controller mapping revision is stale or absent")
	ErrMappingRevisionConflict = errors.New("controller mapping content conflicts at the same revision")
	ErrMappingStateUnavailable = errors.New("controller mapping state is unavailable or inconsistent")
)

// PublishedNamespaceMapping pins administrator intent, not execution authority.
type PublishedNamespaceMapping struct {
	Revision int64  `json:"revision,string"`
	Digest   string `json:"digest"`
}

// ControllerMappingState is C-owned publication metadata. Its conditional write
// commits administrator revisions before B's generation is rolled forward.
type ControllerMappingState struct {
	ID               string                               `json:"id"`
	TargetGeneration uint64                               `json:"targetGeneration"`
	Namespaces       map[string]PublishedNamespaceMapping `json:"namespaces"`
}

type controllerMappingStateStore interface {
	ReadControllerMappingState(context.Context) (ControllerMappingState, string, error)
	CompareAndSwapControllerMappingState(context.Context, string, ControllerMappingState) error
}

// ReadControllerMappingState reads publication metadata without granting work.
// Absence returns database.ErrNotFound; malformed state is never an empty policy.
func (s *Store) ReadControllerMappingState(ctx context.Context) (ControllerMappingState, string, error) {
	obj, err := s.db.Get(ctx, controllerMappingStateKey)
	if err != nil {
		return ControllerMappingState{}, "", err
	}
	data, err := json.Marshal(obj.Data)
	if err != nil {
		return ControllerMappingState{}, "", fmt.Errorf("%w: %w", ErrMappingStateUnavailable, err)
	}
	var state ControllerMappingState
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return ControllerMappingState{}, "", fmt.Errorf("%w: %w", ErrMappingStateUnavailable, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return ControllerMappingState{}, "", fmt.Errorf("%w: trailing mapping state", ErrMappingStateUnavailable)
	}
	if obj.ETag == "" {
		return ControllerMappingState{}, "", fmt.Errorf("%w: missing state ETag", ErrMappingStateUnavailable)
	}
	if err := validateControllerMappingState(state); err != nil {
		return ControllerMappingState{}, "", err
	}
	return state, obj.ETag, nil
}

func validateControllerMappingState(state ControllerMappingState) error {
	if state.ID != controllerMappingStateID || !model.ValidPolicyGeneration(state.TargetGeneration) || state.Namespaces == nil {
		return fmt.Errorf("%w: malformed publication metadata", ErrMappingStateUnavailable)
	}
	for namespace, mapping := range state.Namespaces {
		digest, err := hex.DecodeString(mapping.Digest)
		if len(validation.IsDNS1123Label(namespace)) != 0 || mapping.Revision <= 0 ||
			err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != mapping.Digest {
			return fmt.Errorf("%w: malformed namespace mapping %q", ErrMappingStateUnavailable, namespace)
		}
	}
	return nil
}

// CompareAndSwapControllerMappingState commits C's publication intent with the
// host backend's ETag, or create-only for first publication. It grants no record.
func (s *Store) CompareAndSwapControllerMappingState(ctx context.Context, etag string, state ControllerMappingState) error {
	if err := validateControllerMappingState(state); err != nil {
		return err
	}
	var option database.SaveOptions = database.WithETag(etag)
	if etag == "" {
		option = database.WithCreateOnly()
	}
	_, err := s.save(ctx, controllerMappingStateKey, state, option)
	return err
}

func mappingDigests(mappings authz.NamespaceMappings) map[string]PublishedNamespaceMapping {
	result := make(map[string]PublishedNamespaceMapping, len(mappings))
	for namespace, mapping := range mappings {
		// Revision is compared independently; arrays represent sets of
		// canonical, case-insensitive Radius IDs.
		content, _ := json.Marshal(struct {
			Groups       []string
			Environments []string
		}{canonicalMappingTargets(mapping.ResourceGroups), canonicalMappingTargets(mapping.Environments)})
		digest := sha256.Sum256(content)
		result[namespace] = PublishedNamespaceMapping{Revision: mapping.Revision, Digest: hex.EncodeToString(digest[:])}
	}
	return result
}

func canonicalMappingTargets(targets []string) []string {
	result := make([]string, len(targets))
	for i, target := range targets {
		result[i] = strings.ToLower(target)
	}
	slices.Sort(result)
	return slices.Compact(result)
}

func compareMappingRevisions(stored, local map[string]PublishedNamespaceMapping) (bool, error) {
	changed := false
	for namespace, previous := range stored {
		next, ok := local[namespace]
		if !ok || next.Revision < previous.Revision {
			return false, fmt.Errorf("%w: namespace %s", ErrMappingRevisionStale, namespace)
		}
		if next.Revision == previous.Revision && next.Digest != previous.Digest {
			return false, fmt.Errorf("%w: namespace %s", ErrMappingRevisionConflict, namespace)
		}
		changed = changed || next.Revision > previous.Revision
	}
	for namespace := range local {
		if _, ok := stored[namespace]; !ok {
			changed = true
		}
	}
	return changed, nil
}

// ReadPublishedControllerMappings is a read-only host readiness/adoption helper.
// A committed intent awaiting its B advance is unavailable, never adopted.
func (s *Store) ReadPublishedControllerMappings(ctx context.Context) (ControllerMappingState, error) {
	state, _, err := s.ReadControllerMappingState(ctx)
	if err != nil {
		return ControllerMappingState{}, fmt.Errorf("%w: %w", ErrMappingStateUnavailable, err)
	}
	generation, err := s.PolicyGeneration(ctx)
	if err != nil {
		return ControllerMappingState{}, err
	}
	if state.TargetGeneration != generation {
		return ControllerMappingState{}, fmt.Errorf("%w: state target %d, B generation %d",
			ErrMappingStateUnavailable, state.TargetGeneration, generation)
	}
	return state, nil
}

// CheckControllerMappingPublication inspects publication eligibility without
// writes. Missing metadata is publication eligible only at B generation 0; see
// checkMappingBootstrap.
func (s *Store) CheckControllerMappingPublication(ctx context.Context, mappings authz.NamespaceMappings) error {
	state, err := s.ReadPublishedControllerMappings(ctx)
	if errors.Is(err, &database.ErrNotFound{}) {
		generation, err := s.PolicyGeneration(ctx)
		if err != nil {
			return err
		}
		return checkMappingBootstrap(generation)
	}
	if err != nil {
		return err
	}
	_, err = compareMappingRevisions(state.Namespaces, mappingDigests(mappings))
	return err
}

// checkMappingBootstrap permits UCP to create missing mapping state from its
// own configuration only at B generation 0. Only mapping publication advances
// B, and it commits the state first, so generation 0 proves no state was ever
// published: execution records, operations or inventory written before the
// first publication cannot hold mapping authority, and the bootstrap's advance
// to generation 1 fences them anyway. A missing row at a later generation was
// lost, and recreating it could replay stale configuration, so it fails closed.
func checkMappingBootstrap(generation uint64) error {
	if generation != 0 {
		return fmt.Errorf("%w: missing mapping state at B generation %d; published state was lost", ErrMappingStateUnavailable, generation)
	}
	return nil
}

// checkSourcePublication requires C3's mapping publication to be complete at
// a policy-bound source record's generation. C3 commits a mapping change
// before B's generation advances; in between, source records must not act.
func checkSourcePublication(ctx context.Context, store interface {
	ReadPublishedControllerMappings(context.Context) (ControllerMappingState, error)
}, r *model.Record) error {
	if r.Approval.Provenance == nil || !model.PolicyBound(r.Approval) {
		return nil
	}
	state, err := store.ReadPublishedControllerMappings(ctx)
	if err == nil && state.TargetGeneration != r.PolicyGeneration {
		err = fmt.Errorf("%w: mapping target %d, record %d", ErrMappingStateUnavailable, state.TargetGeneration, r.PolicyGeneration)
	}
	return err
}

// CheckControllerMappingRevision is read-only. C5 must call it when adopting a
// trusted local configuration; it never advances or repairs publication state.
func (s *Store) CheckControllerMappingRevision(ctx context.Context, mappings authz.NamespaceMappings) (ControllerMappingState, error) {
	state, err := s.ReadPublishedControllerMappings(ctx)
	if err != nil {
		return ControllerMappingState{}, err
	}
	local := mappingDigests(mappings)
	if _, err := compareMappingRevisions(state.Namespaces, local); err != nil {
		return ControllerMappingState{}, err
	}
	if !maps.Equal(state.Namespaces, local) {
		return ControllerMappingState{}, fmt.Errorf("%w: unpublished local revision", ErrMappingStateUnavailable)
	}
	return state, nil
}

// AdoptControllerMappings validates trusted local config and completes canonical
// recovery before installing the committed snapshot. It never advances intent.
// publish must install the supplied compiled snapshot atomically.
func (a *ControllerAuthority) AdoptControllerMappings(ctx context.Context, mappings authz.NamespaceMappings, namespaces map[string]model.NamespaceKey, publish func(context.Context, NamespacePolicySnapshot) error) (resultErr error) {
	mode, err := authz.ParseMode(string(a.authority.options.ComponentMode))
	if err != nil {
		return err
	}
	if mode == authz.ModeOff {
		return nil
	}
	if mode == authz.ModeDryRun {
		ucplog.FromContextOrDiscard(ctx).Info("DryRun: would require matching persisted namespace mapping revisions before adoption")
		return nil
	}
	a.mappingFence.Lock()
	defer a.mappingFence.Unlock()
	defer func() { a.mappingPublicationErr = resultErr }()
	plan, err := PlanMappingRevocation(a.sourceAdmission, nil, mappings)
	if err != nil {
		return err
	}
	reader, ok := a.authority.options.Store.(interface {
		CheckControllerMappingRevision(context.Context, authz.NamespaceMappings) (ControllerMappingState, error)
		RecoverControllerMappings(context.Context, string, uint64, map[string]model.NamespaceKey, func(context.Context, model.NamespaceKey) error) ([]string, error)
	})
	if !ok || publish == nil || a.authority.options.Controller == nil {
		return fmt.Errorf("%w: protected mapping adoption requires the canonical store and publisher", ErrMappingStateUnavailable)
	}
	state, err := reader.CheckControllerMappingRevision(ctx, plan.mappings)
	if err != nil {
		return err
	}
	if _, err := reader.RecoverControllerMappings(ctx, a.authority.options.Controller.ClusterID, state.TargetGeneration, namespaces, a.VerifyNamespace); err != nil {
		return fmt.Errorf("recover committed namespace mapping before adoption: %w", err)
	}
	latest, err := reader.CheckControllerMappingRevision(ctx, plan.mappings)
	if err != nil {
		return err
	}
	if latest.TargetGeneration != state.TargetGeneration {
		return fmt.Errorf("%w: mapping generation changed during adoption", ErrMappingStateUnavailable)
	}
	snapshot := NamespacePolicySnapshot{Policy: plan.policy, PolicyGeneration: state.TargetGeneration}
	if err := publish(ctx, snapshot); err != nil {
		return err
	}
	current, err := a.mappings(ctx)
	if err != nil || current != snapshot {
		return fmt.Errorf("%w: adopted snapshot is not the authority's policy: %v", ErrMappingStateUnavailable, err)
	}
	a.publishedMappings, a.publishedPolicy = plan.mappings, plan.policy
	return nil
}

// RecoverControllerMappings retries canonical revocation and cancellation below
// a committed generation without publishing policy or touching resources.
// The cap may be stale but cannot exceed the current committed generation.
// Current-UID current-generation and delete-only work are preserved. Retired
// UIDs require a fresh live replacement proof, even for terminal cascades.
func (s *Store) RecoverControllerMappings(ctx context.Context, clusterID string, generation uint64, namespaces map[string]model.NamespaceKey, verify func(context.Context, model.NamespaceKey) error) ([]string, error) {
	if err := model.ValidateNamespace(clusterID, model.NamespaceKey{Name: "default", UID: "00000000-0000-4000-8000-000000000000"}); err != nil {
		return nil, err
	}
	state, err := s.ReadPublishedControllerMappings(ctx)
	if err != nil {
		return nil, err
	}
	if !model.ValidPolicyGeneration(generation) || generation > state.TargetGeneration {
		return nil, fmt.Errorf("%w: invalid mapping recovery generation", ErrMappingStateUnavailable)
	}
	names, err := s.mappingNamespaces(ctx, clusterID)
	var ended []string
	failures := []error{err}
	for _, name := range names {
		namespace, err := mappingNamespaceIdentity(namespaces, name)
		if err == nil {
			if verify == nil {
				err = fmt.Errorf("%w: live namespace verifier required", ErrMappingStateUnavailable)
			} else {
				err = verify(ctx, namespace)
			}
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		ids, err := s.RevokeControllerMappingBefore(ctx, clusterID, namespace, generation,
			func(model.Approval) bool { return false }, verify)
		ended = append(ended, ids...)
		failures = append(failures, err)
	}
	return ended, errors.Join(failures...)
}

func (a *ControllerAuthority) checkPublishedMapping(ctx context.Context, namespace string, snapshot NamespacePolicySnapshot) error {
	state, err := a.authority.options.Store.ReadPublishedControllerMappings(ctx)
	if err != nil {
		return err
	}
	local, exists := mappingDigests(a.publishedMappings)[namespace]
	stored, configured := state.Namespaces[namespace]
	if configured && (!exists || local.Revision < stored.Revision) {
		return fmt.Errorf("%w: namespace %s", ErrMappingRevisionStale, namespace)
	}
	if !exists || !configured || local != stored || a.publishedPolicy != snapshot.Policy ||
		snapshot.PolicyGeneration != state.TargetGeneration {
		return fmt.Errorf("%w: namespace %s has no matching local publication", ErrMappingStateUnavailable, namespace)
	}
	return nil
}

// RevokeControllerMappingBefore revalidates older work under a verified current
// mapping. A live namespace replacement also revokes delete-only/current work
// belonging to the replaced namespace; mapping narrowing never does.
func (s *Store) RevokeControllerMappingBefore(ctx context.Context, clusterID string, namespace model.NamespaceKey, generation uint64, allowed func(model.Approval) bool, verify func(context.Context, model.NamespaceKey) error) ([]string, error) {
	if err := model.ValidateNamespace(clusterID, namespace); err != nil {
		return nil, err
	}
	if !model.ValidPolicyGeneration(generation) || allowed == nil {
		return nil, fmt.Errorf("%w: invalid mapping recovery predicate", ErrMappingStateUnavailable)
	}
	var failures []error
	ended, err := s.revokeMatching(ctx, func(record *model.Record) bool {
		p := record.Approval.Provenance
		if record.PolicyGeneration > generation || p.ClusterID != clusterID ||
			(p.Namespace.Name != namespace.Name && p.Namespace.UID != namespace.UID) {
			return false
		}
		if record.Status != model.RecordActive {
			return true
		}
		if p.Namespace != namespace {
			// The candidate already exists. Verify the proposed replacement
			// now, then revoke only this candidate's immutable record ID.
			if verify == nil {
				failures = append(failures, fmt.Errorf("%w: live namespace verifier required", ErrMappingStateUnavailable))
				return false
			}
			if err := verify(ctx, namespace); err != nil {
				failures = append(failures, err)
				return false
			}
			return true
		}
		return !record.Approval.DeleteOnly && record.PolicyGeneration < generation && !allowed(cloneApproval(record.Approval))
	})
	return ended, errors.Join(append(failures, err)...)
}

// Digest-only recovery has no current local mapping proof. It must never
// revoke current-generation or inventory-only records, even on UID replacement.
func (s *Store) recoverControllerMappingBefore(ctx context.Context, clusterID string, namespace model.NamespaceKey, generation uint64) ([]string, error) {
	if err := model.ValidateNamespace(clusterID, namespace); err != nil {
		return nil, err
	}
	if !model.ValidPolicyGeneration(generation) {
		return nil, fmt.Errorf("%w: invalid mapping recovery generation", ErrMappingStateUnavailable)
	}
	return s.revokeMatching(ctx, func(record *model.Record) bool {
		p := record.Approval.Provenance
		return !record.Approval.DeleteOnly && record.PolicyGeneration < generation && p.ClusterID == clusterID &&
			(p.Namespace.Name == namespace.Name || p.Namespace.UID == namespace.UID)
	})
}

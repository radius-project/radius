// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// SourceDeletionPhase is a UCP-owned durable deletion checkpoint.
type SourceDeletionPhase string

const (
	SourceDeletionRevoking       SourceDeletionPhase = "Revoking"
	SourceDeletionCleanup        SourceDeletionPhase = "Cleanup"
	SourceDeletionFinalizerReady SourceDeletionPhase = "FinalizerReady"
)

// SourceInventorySettlement records the trusted inventory freeze.
// The zero value never permits completion or finalizer release.
type SourceInventorySettlement string

const (
	// SourceInventoryUnsettled means no settled inventory has been recorded.
	SourceInventoryUnsettled SourceInventorySettlement = ""
	// SourceInventoryFrozen is complete, non-empty inventory frozen under the
	// fence after revocation and creation settlement.
	SourceInventoryFrozen SourceInventorySettlement = "Frozen"
	// SourceInventoryVerifiedEmpty proves the fenced source has no owned,
	// pending, ambiguous or in-flight creation after revocation and settlement.
	// An empty ListOwnedOutputs read omits pending entries and proves nothing.
	SourceInventoryVerifiedEmpty SourceInventorySettlement = "VerifiedEmpty"
)

// SourceDeletionState comes from trusted UCP storage, never editable status or
// JSON. Outputs is settled inventory frozen after revocation; Completed holds
// IDs backed by exact-source operation receipts, not provider-reported success.
type SourceDeletionState struct {
	Source           model.SourceRef
	Owners           []model.ObjectKey
	Revision         string
	Phase            SourceDeletionPhase
	Settlement       SourceInventorySettlement
	Outputs          []model.OwnedOutput
	Completed        []string
	PendingInventory bool
}

// DeletingSourceReader must read the exact source UID and live namespace UID,
// uncached in UCP's configured cluster, and confirm the source is terminating.
// It omits owners, so an unreadable or deleted owner never blocks deletion;
// its result only names the incarnation whose stored inventory must be empty.
// kubeauthz's SourceVerifier implements it.
type DeletingSourceReader interface {
	CaptureDeletingSource(context.Context, model.ObjectKey) (model.SourceRef, error)
}

// VanishedSourceReader optionally releases trackers whose controlling template
// is gone. CaptureVanishedSource returns key's reference in the live namespace
// incarnation only when the uncached API server reports no object with that
// name and UID; any read failure is an error, never absence.
type VanishedSourceReader interface {
	CaptureVanishedSource(context.Context, model.ObjectKey) (model.SourceRef, error)
}

// SourceDeletionLifecycle is UCP's UID-checked store/finalizer contract,
// implemented by ControllerSourceDeletions. Mutations must serialize by exact
// SourceRef and Revision, return ambiguous failures, and advance only with
// durable evidence. Revocation retries must finish their sealed work set, never
// revoke fresh Cleanup-phase delete-only authority.
type SourceDeletionLifecycle interface {
	// BeginSourceDeletion installs Revoking and a permanent creation fence,
	// pinning the verified owner chain and covering admission before and after
	// writes. Repeats load the same marker without rebinding its owners.
	BeginSourceDeletion(context.Context, model.Provenance) (SourceDeletionState, error)
	// LoadSourceDeletion only reads an exact-source marker (found=false if absent).
	// Only BeginSourceDeletion creates it, for the live terminating incarnation.
	LoadSourceDeletion(context.Context, model.SourceRef) (state SourceDeletionState, found bool, err error)
	// CheckSourceCreation must join B admission: reject creation for a fenced
	// source or verified owner in this namespace incarnation; Revoking also
	// rejects new delete-only records for the source. No fence is installed here.
	CheckSourceCreation(context.Context, model.Approval) error
	// RevokeSourceWork restart-idempotently finishes canonical B revocation
	// and cascades for the marker's sealed source/owner work set.
	RevokeSourceWork(context.Context, SourceDeletionState) error
	// AdvanceSourceCleanup freezes exact inventory after revocation/settlement.
	// Pending/ambiguous creates block; VerifiedEmpty needs a fenced zero-work
	// proof. Owner revocation never transfers descendant inventory.
	AdvanceSourceCleanup(context.Context, SourceDeletionState) error
	// DeleteSourceOutput uses B inventory-derived issuance and exact-source
	// callbacks for this owned incarnation and partition; never merge bounds.
	// Markers grant no authority. Persist its operation-bound receipt before
	// success, preserving prior receipts. Lost responses require trusted result
	// recovery, not an unknown/unauthorized 404 or a fresh unauthorized DELETE.
	// recoveryOnly forbids fresh issuance after owner loss or chain changes.
	// Otherwise, fresh issuance must reverify the marker's pinned owner chain.
	DeleteSourceOutput(ctx context.Context, state SourceDeletionState, output model.OwnedOutput, recoveryOnly bool) error
	// CompleteSourceCleanup persists FinalizerReady after rechecking every
	// receipt, the fence and absence of pending source work.
	CompleteSourceCleanup(context.Context, SourceDeletionState) error
	// ReleaseSourceFinalizer idempotently removes only this namespace/source
	// UID's finalizer after checking the durable ready marker.
	ReleaseSourceFinalizer(context.Context, SourceDeletionState) error
}

// ReconcileSourceDeletion advances one step; retry false results. Only successful
// exact-source finalizer release returns true; errors never permit removal.
// Deletion begins from the live terminating source read by DeletingSourceReader,
// not an owner-chain read UCP may lack permission for. Revocation and cleanup
// use stored records and inventory whose owners UCP verified at issuance.
func (a *ControllerAuthority) ReconcileSourceDeletion(ctx context.Context, req *http.Request, source model.ObjectKey, lifecycle SourceDeletionLifecycle) (released bool, err error) {
	if err := a.authenticateDeletion(ctx, req); err != nil {
		return false, err
	}
	ref, err := a.readDeletingSource(ctx, req, source)
	if err != nil {
		return false, err
	}
	return a.advanceSourceDeletion(ctx, req, ref, false, lifecycle)
}

// advanceSourceDeletion advances ref's durable lifecycle by one step. ref must
// come from a trusted read of the exact incarnation.
func (a *ControllerAuthority) advanceSourceDeletion(ctx context.Context, req *http.Request, ref model.SourceRef, vanished bool, lifecycle SourceDeletionLifecycle) (bool, error) {
	if lifecycle == nil {
		return false, denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("source deletion lifecycle is unavailable"))
	}
	// An unverifiable chain still lets deletion begin and recover finished
	// work, pinning no owners; it never permits a fresh delete.
	prov, chainErr := a.deletionChain(ctx, req, ref, vanished)
	if chainErr != nil {
		if !errors.Is(chainErr, errUnverifiedChain) {
			return false, chainErr
		}
		prov = refProvenance(ref)
	}
	state, err := lifecycle.BeginSourceDeletion(ctx, prov)
	if err != nil {
		return false, denial(sourceErrorCode(err), req, err)
	}
	if state.Source != ref {
		return false, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("deletion checkpoint belongs to another source"))
	}
	if state.Revision == "" {
		return false, denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("deletion checkpoint has no revision"))
	}
	switch state.Phase {
	case SourceDeletionRevoking:
		if err := lifecycle.RevokeSourceWork(ctx, state); err != nil {
			return false, denial(sourceErrorCode(err), req, err)
		}
		// Work that has not settled yet is progress, not a refusal: the
		// caller retries without backoff and the finalizer stays.
		if err := lifecycle.AdvanceSourceCleanup(ctx, state); errors.Is(err, errSourceDeletionPending) {
			ucplog.FromContextOrDiscard(ctx).Info("Source deletion is waiting for work to settle", "reason", err.Error())
			return false, nil
		} else if err != nil {
			return false, denial(sourceErrorCode(err), req, err)
		}
		return false, nil
	case SourceDeletionCleanup, SourceDeletionFinalizerReady:
		remaining, err := sourceDeletionRemaining(state)
		if err != nil {
			return false, denial(v1.CodeGrantScopeExceeded, req, err)
		}
		if state.Phase == SourceDeletionCleanup {
			if len(remaining) != 0 {
				recoveryOnly := chainErr != nil || !slices.Equal(state.Owners, prov.Owners) || a.liveChainChanged(ctx, req, ref, state.Owners)
				err := lifecycle.DeleteSourceOutput(ctx, state, remaining[0], recoveryOnly)
				// A delete started or still running is progress, not a
				// refusal: the caller retries and the finalizer stays.
				if errors.Is(err, errSourceDeletionPending) {
					return false, nil
				}
				if err != nil {
					var denied *authz.DeniedError
					if errors.As(err, &denied) {
						return false, err
					}
					if _, ok := errors.AsType[*RecipeCleanupBlockedError](err); ok {
						return false, err
					}
					return false, denial(sourceErrorCode(err), req, err)
				}
			} else if err := lifecycle.CompleteSourceCleanup(ctx, state); err != nil {
				return false, denial(sourceErrorCode(err), req, err)
			}
			return false, nil
		}
		if len(remaining) != 0 {
			return false, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("finalizer checkpoint has incomplete owned outputs"))
		}
		if err := lifecycle.ReleaseSourceFinalizer(ctx, state); err != nil {
			return false, denial(sourceErrorCode(err), req, err)
		}
		return true, nil
	default:
		return false, denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("unknown source deletion phase %q", state.Phase))
	}
}

// refProvenance is ref with no owner chain.
func refProvenance(ref model.SourceRef) model.Provenance {
	return model.Provenance{ClusterID: ref.ClusterID, Namespace: ref.Namespace, Source: ref.Source}
}

// readDeletingSource reads the exact live, terminating source incarnation
// without reading owners. It checks neither mode nor caller.
func (a *ControllerAuthority) readDeletingSource(ctx context.Context, req *http.Request, source model.ObjectKey) (model.SourceRef, error) {
	if err := checkDeletionSourceType(source); err != nil {
		return model.SourceRef{}, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if err := a.admitDeletionSource(req, source); err != nil {
		return model.SourceRef{}, err
	}
	reader, ok := a.sources.(DeletingSourceReader)
	if !ok {
		return model.SourceRef{}, denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("trusted terminating-source reader is unavailable"))
	}
	ref, err := reader.CaptureDeletingSource(ctx, source)
	return a.checkReadRef(req, "deleting-source", source, ref, err)
}

// checkReadRef denies a trusted reader's result unless it is a valid reference
// to source in this controller's cluster.
func (a *ControllerAuthority) checkReadRef(req *http.Request, reader string, source model.ObjectKey, ref model.SourceRef, err error) (model.SourceRef, error) {
	if err != nil {
		return model.SourceRef{}, denial(sourceErrorCode(err), req, err)
	}
	if err := ref.Validate(); err != nil {
		return model.SourceRef{}, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if ref.Source != source || ref.ClusterID != a.authority.options.Controller.ClusterID {
		return model.SourceRef{}, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("%s reader returned another source or cluster", reader))
	}
	return ref, nil
}

// vanishedSourceConfirmer is the durable lifecycle behind orphan tracker
// release.
type vanishedSourceConfirmer interface {
	SourceDeletionLifecycle
	ConfirmVanishedSource(context.Context, model.SourceRef) error
	storedSource(ctx context.Context, ref model.SourceRef, component string) (*model.Record, bool, error)
}

// vanishedDeletionSteps bounds the lifecycle steps one release request runs.
// Revoking, Cleanup and FinalizerReady each take one step when nothing waits.
const vanishedDeletionSteps = 4

// ConfirmVanishedSource lets the controller remove the finalizer of an
// inventory tracker whose controlling template, source, no longer exists. UCP
// reads that absence itself. Without a deletion marker, UCP's stored state for
// that exact source must already be settled with no recorded outputs. If it is
// not, and UCP holds records or recorded outputs for that exact source, UCP
// begins and advances the source's durable deletion lifecycle, as for a
// terminating source, and authorizes release only at FinalizerReady. A
// reference that names no stored source writes no marker, so an editable
// owner reference cannot fence a source. Every error keeps the finalizer;
// recorded outputs keep it until a delete executor removes them.
func (a *ControllerAuthority) ConfirmVanishedSource(ctx context.Context, req *http.Request, source model.ObjectKey, confirmer vanishedSourceConfirmer) error {
	if err := a.authenticateDeletion(ctx, req); err != nil {
		return err
	}
	ref, err := a.readVanishedSource(ctx, req, source)
	if err != nil {
		return err
	}
	if confirmer == nil {
		return denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("source deletion lifecycle is unavailable"))
	}
	_, found, err := confirmer.LoadSourceDeletion(ctx, ref)
	if err != nil {
		return denial(sourceErrorCode(err), req, err)
	}
	if !found {
		err := confirmer.ConfirmVanishedSource(ctx, ref)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errSourceDeletionPending) {
			return denial(sourceErrorCode(err), req, err)
		}
		_, stored, serr := confirmer.storedSource(ctx, ref, a.component)
		if serr != nil {
			return denial(deletionErrorCode(serr), req, serr)
		}
		if !stored {
			return denial(v1.CodeAuthorizationUnavailable, req, err)
		}
	}
	for range vanishedDeletionSteps {
		released, err := a.advanceSourceDeletion(ctx, req, ref, true, confirmer)
		if err != nil {
			return err
		}
		if released {
			return nil
		}
	}
	return denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("%w: the vanished source's deletion is still advancing", errSourceDeletionPending))
}

// readVanishedSource checks neither mode nor caller. Only a DeploymentTemplate
// controls inventory trackers.
func (a *ControllerAuthority) readVanishedSource(ctx context.Context, req *http.Request, source model.ObjectKey) (model.SourceRef, error) {
	if source.Group != "radapp.io" || source.Kind != "DeploymentTemplate" {
		return model.SourceRef{}, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("unsupported controller source type"))
	}
	if err := a.admitDeletionSource(req, source); err != nil {
		return model.SourceRef{}, err
	}
	reader, ok := a.sources.(VanishedSourceReader)
	if !ok {
		return model.SourceRef{}, denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("trusted vanished-source reader is unavailable"))
	}
	ref, err := reader.CaptureVanishedSource(ctx, source)
	return a.checkReadRef(req, "vanished-source", source, ref, err)
}

func sourceDeletionRemaining(state SourceDeletionState) ([]model.OwnedOutput, error) {
	if state.PendingInventory {
		return nil, fmt.Errorf("source deletion inventory has pending or ambiguous creation")
	}
	switch state.Settlement {
	case SourceInventoryVerifiedEmpty:
		if len(state.Outputs) != 0 || len(state.Completed) != 0 {
			return nil, fmt.Errorf("verified-empty inventory has outputs or receipts")
		}
		return nil, nil
	case SourceInventoryFrozen:
		if len(state.Outputs) == 0 {
			return nil, ErrNoOwnedOutputs
		}
	default:
		return nil, fmt.Errorf("source deletion inventory is not settled")
	}
	completed := make(map[string]bool, len(state.Outputs))
	for _, output := range state.Outputs {
		if err := output.Validate(); err != nil {
			return nil, err
		}
		if output.Origin != state.Source {
			return nil, fmt.Errorf("cleanup output belongs to another source")
		}
		id := strings.ToLower(output.ID)
		if _, exists := completed[id]; exists {
			return nil, fmt.Errorf("duplicate cleanup output")
		}
		completed[id] = false
	}
	for _, id := range state.Completed {
		id = strings.ToLower(id)
		if done, exists := completed[id]; !exists || done {
			return nil, fmt.Errorf("cleanup receipt does not match the frozen inventory")
		}
		completed[id] = true
	}
	var remaining []model.OwnedOutput
	priorities := map[string]int{}
	for _, output := range state.Outputs {
		if !completed[strings.ToLower(output.ID)] {
			id, err := resources.ParseResource(output.ResourceID)
			if err != nil {
				return nil, err
			}
			// Match the template coordinator's leaf-first cleanup order.
			kind := strings.ToLower(id.Type())
			priority := 0
			switch kind {
			case "applications.core/applications", "applications.core/environments":
				priority = 1
			case "radius.core/applications":
				priority = 2
			case "radius.core/environments":
				priority = 3
			case "radius.core/recipepacks":
				priority = 4
			default:
				if strings.HasPrefix(kind, "radius.core/") {
					priority = 5
				}
			}
			priorities[output.ID] = priority
			remaining = append(remaining, output)
		}
	}
	slices.SortStableFunc(remaining, func(a, b model.OwnedOutput) int { return priorities[a.ID] - priorities[b.ID] })
	return remaining, nil
}

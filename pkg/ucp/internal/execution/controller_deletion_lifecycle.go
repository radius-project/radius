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
// It omits owners: initial deletion also needs full provenance verification;
// after owner loss this read can only load an existing marker, not authorize
// fresh deletion or replace callback provenance. No production reader exists.
type DeletingSourceReader interface {
	CaptureDeletingSource(context.Context, model.ObjectKey) (model.SourceRef, error)
}

// SourceDeletionLifecycle is an unwired UCP-store/finalizer contract. Mutations
// must serialize by exact SourceRef and Revision, return ambiguous failures,
// and advance only with durable evidence. Revocation retries must finish their
// sealed work set, never revoke fresh Cleanup-phase delete-only authority.
type SourceDeletionLifecycle interface {
	// BeginSourceDeletion installs Revoking and a permanent creation fence,
	// pinning the verified owner chain and covering admission before and after
	// writes. Repeats load the same marker without rebinding its owners.
	BeginSourceDeletion(context.Context, model.Provenance) (SourceDeletionState, error)
	// LoadSourceDeletion only reads an exact-source marker (found=false if absent).
	// Only BeginSourceDeletion may create it, after full owner verification.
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
// Owner loss permits resuming an existing marker via DeletingSourceReader, not
// beginning one or authorizing fresh deletion. No production caller is wired.
func (a *ControllerAuthority) ReconcileSourceDeletion(ctx context.Context, req *http.Request, source model.ObjectKey, lifecycle SourceDeletionLifecycle) (released bool, err error) {
	prov, captureErr := a.captureDeletionSource(ctx, req, source)
	if captureErr != nil && !errors.Is(captureErr, model.ErrSourceChanged) {
		return false, captureErr
	}
	if lifecycle == nil {
		if captureErr != nil {
			return false, captureErr
		}
		return false, denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("source deletion lifecycle is unavailable"))
	}
	ref := prov.Ref()
	var state SourceDeletionState
	if captureErr != nil {
		ref, state, err = a.resumeSourceDeletion(ctx, req, source, lifecycle, captureErr)
		if err != nil {
			return false, err
		}
	} else if state, err = lifecycle.BeginSourceDeletion(ctx, prov); err != nil {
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
		if err := lifecycle.AdvanceSourceCleanup(ctx, state); err != nil {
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
				recoveryOnly := captureErr != nil || !slices.Equal(state.Owners, prov.Owners)
				if err := lifecycle.DeleteSourceOutput(ctx, state, remaining[0], recoveryOnly); err != nil {
					var denied *authz.DeniedError
					if errors.As(err, &denied) {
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

// resumeSourceDeletion loads, but never begins, the marker for a source whose
// owner chain no longer verifies. cause is returned when no trusted reader or
// marker exists, so a missing owner alone never advances deletion.
func (a *ControllerAuthority) resumeSourceDeletion(ctx context.Context, req *http.Request, source model.ObjectKey, lifecycle SourceDeletionLifecycle, cause error) (model.SourceRef, SourceDeletionState, error) {
	reader, ok := a.sources.(DeletingSourceReader)
	if !ok {
		return model.SourceRef{}, SourceDeletionState{}, cause
	}
	ref, err := reader.CaptureDeletingSource(ctx, source)
	if err != nil {
		return model.SourceRef{}, SourceDeletionState{}, denial(sourceErrorCode(err), req, err)
	}
	if err := ref.Validate(); err != nil {
		return model.SourceRef{}, SourceDeletionState{}, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if ref.Source != source || ref.ClusterID != a.authority.options.Controller.ClusterID {
		return model.SourceRef{}, SourceDeletionState{}, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("deleting-source reader returned another source or cluster"))
	}
	state, found, err := lifecycle.LoadSourceDeletion(ctx, ref)
	if err != nil {
		return model.SourceRef{}, SourceDeletionState{}, denial(sourceErrorCode(err), req, err)
	}
	if !found {
		return model.SourceRef{}, SourceDeletionState{}, cause
	}
	return ref, state, nil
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

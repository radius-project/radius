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

package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

const controllerSourceDeletionType = "UCP.Internal/controllerSourceDeletions"

// controllerSourceDeletionNamespace derives marker IDs from cluster, namespace
// UID and object UID, so a recreated namespace or object has its own marker.
var controllerSourceDeletionNamespace = uuid.MustParse("5b0f4b8e-6f3a-4c55-9d0e-2b7d8d5f3a61")

var (
	// ErrSourceDeleting rejects source record creation for a source, or a
	// source with a verified owner, whose deletion has begun.
	ErrSourceDeleting = errors.New("source or a verified owner is being deleted")

	// errSourceDeletionPending means deletion cannot advance yet. It is never
	// evidence of cleanup; the caller retries and keeps the finalizer.
	errSourceDeletionPending = errors.New("source deletion is waiting for settled work")
)

// SourceOutputExecutor starts the inventory-derived delete of one owned
// output. It returns before the delete is known to have succeeded: only a
// stored delete receipt proves deletion. Production installs
// controllerOutputDeleter (InstallOutputDeletes); without an executor a source
// with owned outputs keeps its finalizer.
type SourceOutputExecutor interface {
	StartOutputDelete(ctx context.Context, source model.SourceRef, output model.OwnedOutput) error
}

// ControllerSourceDeletions is the UCP-owned SourceDeletionLifecycle. Each
// exact SourceRef has one permanent marker, written with optimistic
// concurrency; its ETag is the state Revision. The marker is also the source
// creation fence that CheckSourceCreation reads.
type ControllerSourceDeletions struct {
	store   *Store
	outputs SourceOutputExecutor

	gcMu sync.Mutex
	// gcCursor is the last marker CollectSourceDeletionMarkers read; the next
	// pass resumes after it.
	gcCursor sourceDeletionMarker
}

var _ SourceDeletionLifecycle = (*ControllerSourceDeletions)(nil)

// NewControllerSourceDeletions stores deletion markers beside the execution
// records in store.
func NewControllerSourceDeletions(store *Store) *ControllerSourceDeletions {
	return &ControllerSourceDeletions{store: store}
}

// sourceDeletionMarker is the durable deletion checkpoint. SealedRecords is the
// revocation work set captured after the marker was written; a retry finishes
// it rather than rescanning delete-only records issued during cleanup. Owners
// is the owner chain pinned when deletion began; retries never rebind it.
type sourceDeletionMarker struct {
	ID            string                    `json:"id"`
	Source        model.SourceRef           `json:"source"`
	Owners        []model.ObjectKey         `json:"owners,omitempty"`
	Phase         SourceDeletionPhase       `json:"phase"`
	Sealed        bool                      `json:"sealed,omitempty"`
	SealedRecords []string                  `json:"sealedRecords,omitempty"`
	Settlement    SourceInventorySettlement `json:"settlement,omitempty"`
	Outputs       []model.OwnedOutput       `json:"outputs,omitempty"`
	FrozenAt      *time.Time                `json:"frozenAt,omitempty"`
	Receipts      []sourceDeletionReceipt   `json:"receipts,omitempty"`
	// Provenance is the stored provenance selected once the work set is
	// sealed. Cleanup reuses it, so retention of the selected record cannot
	// switch owner chains.
	Provenance *model.Provenance `json:"provenance,omitempty"`
	CreatedAt  time.Time         `json:"createdAt"`
}

// sourceDeletionReceipt binds a frozen output to the delete operation, under
// a delete-only record for the exact source, on which B recorded the
// holder's finished delete. A receipt with only OutputID records an output
// the source no longer owned, such as one the user deleted directly.
type sourceDeletionReceipt struct {
	OutputID    string `json:"outputId"`
	RecordID    string `json:"recordId"`
	OperationID string `json:"operationId"`
	DeleteToken string `json:"deleteToken"`
}

func sourceDeletionID(clusterID string, namespace model.NamespaceKey, uid string) string {
	return uuid.NewSHA1(controllerSourceDeletionNamespace, []byte(clusterID+"\x00"+namespace.UID+"\x00"+uid)).String()
}

func sourceDeletionKey(id string) string {
	return model.RootScope + "/providers/" + controllerSourceDeletionType + "/" + id
}

// read returns the marker for an object UID in a namespace incarnation, or nil
// when there is none. A malformed marker is an error, so it fails closed and
// is never overwritten.
func (d *ControllerSourceDeletions) read(ctx context.Context, clusterID string, namespace model.NamespaceKey, uid string) (*sourceDeletionMarker, string, error) {
	id := sourceDeletionID(clusterID, namespace, uid)
	obj, err := d.store.db.Get(ctx, sourceDeletionKey(id))
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read source deletion marker: %w", err)
	}
	var m sourceDeletionMarker
	if err := obj.As(&m); err != nil {
		return nil, "", fmt.Errorf("decode source deletion marker: %w", err)
	}
	switch {
	case obj.ETag == "":
		return nil, "", invalid("source deletion marker has no ETag")
	case m.ID != id || m.Source.Validate() != nil || m.Source.ClusterID != clusterID ||
		m.Source.Namespace != namespace || m.Source.Source.UID != uid:
		return nil, "", invalid("source deletion marker does not match its key")
	case m.Phase != SourceDeletionRevoking && m.Phase != SourceDeletionCleanup && m.Phase != SourceDeletionFinalizerReady:
		return nil, "", invalid("source deletion marker has an unknown phase")
	}
	return &m, obj.ETag, nil
}

func (d *ControllerSourceDeletions) load(ctx context.Context, ref model.SourceRef) (*sourceDeletionMarker, string, error) {
	if err := ref.Validate(); err != nil {
		return nil, "", err
	}
	m, etag, err := d.read(ctx, ref.ClusterID, ref.Namespace, ref.Source.UID)
	if err != nil || m == nil {
		return nil, "", err
	}
	if m.Source != ref {
		return nil, "", invalid("source deletion marker belongs to another source")
	}
	return m, etag, nil
}

// current loads the marker st names and requires it to be unchanged and in
// phase. Every mutation starts here, so a stale caller changes nothing.
func (d *ControllerSourceDeletions) current(ctx context.Context, st SourceDeletionState, phase SourceDeletionPhase) (*sourceDeletionMarker, string, error) {
	m, etag, err := d.load(ctx, st.Source)
	if err != nil {
		return nil, "", err
	}
	switch {
	case m == nil:
		return nil, "", fmt.Errorf("%w: source deletion has not begun", errSourceDeletionPending)
	case st.Revision == "" || etag != st.Revision:
		return nil, "", fmt.Errorf("source deletion checkpoint changed: %w", &database.ErrConcurrency{})
	case !m.Sealed:
		return nil, "", fmt.Errorf("%w: revocation set is not sealed", errSourceDeletionPending)
	case m.Phase != phase:
		return nil, "", fmt.Errorf("source deletion is %s, not %s: %w", m.Phase, phase, &database.ErrConcurrency{})
	}
	return m, etag, nil
}

func (d *ControllerSourceDeletions) save(ctx context.Context, m *sourceDeletionMarker, etag string) (string, error) {
	option := database.WithCreateOnly()
	if etag != "" {
		option = database.WithETag(etag)
	}
	return d.store.save(ctx, sourceDeletionKey(m.ID), m, option)
}

func (m *sourceDeletionMarker) state(etag string) SourceDeletionState {
	st := SourceDeletionState{
		Source: m.Source, Owners: slices.Clone(m.Owners), Revision: etag, Phase: m.Phase,
		Settlement: m.Settlement, Outputs: slices.Clone(m.Outputs),
	}
	for _, r := range m.Receipts {
		st.Completed = append(st.Completed, r.OutputID)
	}
	return st
}

// BeginSourceDeletion writes the marker, which closes creation admission for
// the source and its descendants, then seals the revocation work set from a
// scan that starts after the marker is durable. A record whose admission ran
// before the marker was written was stored before it, so the scan sees it; a
// record stored later fails B's post-write admission and is revoked by B.
// The first write pins prov's owner chain; a retry keeps it.
func (d *ControllerSourceDeletions) BeginSourceDeletion(ctx context.Context, prov model.Provenance) (SourceDeletionState, error) {
	if err := prov.Validate(); err != nil {
		return SourceDeletionState{}, err
	}
	ref := prov.Ref()
	for range mappingAdvanceAttempts {
		m, etag, err := d.load(ctx, ref)
		if err != nil {
			return SourceDeletionState{}, err
		}
		if m == nil {
			m = &sourceDeletionMarker{
				ID: sourceDeletionID(ref.ClusterID, ref.Namespace, ref.Source.UID), Source: ref, Owners: slices.Clone(prov.Owners),
				Phase: SourceDeletionRevoking, CreatedAt: d.store.now().UTC(),
			}
			if etag, err = d.save(ctx, m, ""); retryable(err) {
				continue
			} else if err != nil {
				return SourceDeletionState{}, err
			}
		}
		if m.Sealed {
			return m.state(etag), nil
		}
		records, err := d.records(ctx, func(r *model.Record) bool { return sealable(r, ref) || otherIncarnation(r, ref) })
		if err != nil {
			return SourceDeletionState{}, err
		}
		if slices.ContainsFunc(records, func(r *model.Record) bool { return otherIncarnation(r, ref) }) {
			return SourceDeletionState{}, invalid("source UID has execution records in another namespace incarnation")
		}
		next := *m
		next.Sealed = true
		next.SealedRecords = recordIDs(records)
		etag, err = d.save(ctx, &next, etag)
		if retryable(err) {
			continue
		}
		if err != nil {
			return SourceDeletionState{}, err
		}
		return next.state(etag), nil
	}
	return SourceDeletionState{}, fmt.Errorf("begin source deletion: %w", &database.ErrConcurrency{})
}

// LoadSourceDeletion returns the existing marker without changing it.
func (d *ControllerSourceDeletions) LoadSourceDeletion(ctx context.Context, ref model.SourceRef) (SourceDeletionState, bool, error) {
	m, etag, err := d.load(ctx, ref)
	if err != nil || m == nil {
		return SourceDeletionState{}, false, err
	}
	return m.state(etag), true, nil
}

// CheckSourceCreation is the creation fence. It must run inside B's source
// record admission, before and after the record write. A marker for the source
// or any verified owner rejects every record except a delete-only one; the
// source's own Revoking marker also rejects delete-only records, so the sealed
// set cannot miss one. A marker that cannot be read fails closed.
func (d *ControllerSourceDeletions) CheckSourceCreation(ctx context.Context, approval model.Approval) error {
	p := approval.Provenance
	if p == nil {
		return nil
	}
	uids := []string{p.Source.UID}
	for _, owner := range p.Owners {
		uids = append(uids, owner.UID)
	}
	for _, uid := range uids {
		m, _, err := d.read(ctx, p.ClusterID, p.Namespace, uid)
		if err != nil {
			return err
		}
		if m == nil {
			continue
		}
		if !approval.DeleteOnly || (uid == p.Source.UID && m.Phase == SourceDeletionRevoking) {
			return fmt.Errorf("%w: %s/%s", ErrSourceDeleting, m.Source.Source.Kind, m.Source.Source.Name)
		}
	}
	return nil
}

// RevokeSourceWork revokes the sealed set, plus any active non-delete-only
// record bound to the source or naming it as an owner, through B's canonical
// revoke, which also completes interrupted cascades. Delete-only records
// issued after the seal are never revoked.
func (d *ControllerSourceDeletions) RevokeSourceWork(ctx context.Context, st SourceDeletionState) error {
	m, _, err := d.current(ctx, st, SourceDeletionRevoking)
	if err != nil {
		return err
	}
	extra, err := d.records(ctx, func(r *model.Record) bool {
		return bound(r, m.Source) && !r.Approval.DeleteOnly && r.Status == model.RecordActive
	})
	if err != nil {
		return err
	}
	ids := slices.Clone(m.SealedRecords)
	for _, id := range recordIDs(extra) {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	var errs []error
	for _, id := range ids {
		if _, err := d.store.revoke(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// AdvanceSourceCleanup freezes the exact source's owned inventory once its
// revoked work has settled. Any pending, ambiguous or fenced inventory for the
// source blocks; an empty inventory is VerifiedEmpty only after that scan.
func (d *ControllerSourceDeletions) AdvanceSourceCleanup(ctx context.Context, st SourceDeletionState) error {
	m, etag, err := d.current(ctx, st, SourceDeletionRevoking)
	if err != nil {
		return err
	}
	if err := d.settled(ctx, m); err != nil {
		return err
	}
	outputs, err := d.store.ListOwnedOutputs(ctx, m.Source)
	if err != nil {
		return err
	}
	if err := d.inventorySettled(ctx, m, outputs); err != nil {
		return err
	}
	slices.SortFunc(outputs, func(x, y model.OwnedOutput) int { return strings.Compare(x.ResourceID, y.ResourceID) })
	now := d.store.now().UTC()
	next := *m
	next.Phase, next.Outputs, next.FrozenAt = SourceDeletionCleanup, outputs, &now
	next.Settlement = SourceInventoryFrozen
	if len(outputs) == 0 {
		next.Settlement = SourceInventoryVerifiedEmpty
	}
	_, err = d.save(ctx, &next, etag)
	return err
}

// DeleteSourceOutput records a receipt for one frozen output. It first
// recovers a delete B already finished under a delete-only record for the
// exact source; otherwise it starts one and reports that it is pending. A
// missing executor, an open delete or an unsettled inventory entry is never
// success. recoveryOnly refuses to start a delete, but still recovers one B
// finished. A started delete is issued under the marker's pinned owner chain,
// which DeriveSourceDeletion compares and B reverifies.
func (d *ControllerSourceDeletions) DeleteSourceOutput(ctx context.Context, st SourceDeletionState, output model.OwnedOutput, recoveryOnly bool) error {
	m, etag, err := d.current(ctx, st, SourceDeletionCleanup)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(m.Outputs, func(o model.OwnedOutput) bool { return o.ID == output.ID })
	if index < 0 || !sameOutput(m.Outputs[index], output) {
		return invalid("output is not in the frozen cleanup inventory")
	}
	if slices.ContainsFunc(m.Receipts, func(r sourceDeletionReceipt) bool { return r.OutputID == output.ID }) {
		return nil
	}
	receipt, open, err := d.receipt(ctx, m, output)
	if err != nil {
		return err
	}
	if receipt != nil {
		next := *m
		next.Receipts = append(slices.Clone(m.Receipts), *receipt)
		_, err = d.save(ctx, &next, etag)
		return err
	}
	if open {
		return fmt.Errorf("%w: delete of %s is in progress", errSourceDeletionPending, output.ResourceID)
	}
	if recoveryOnly {
		return fmt.Errorf("%w: the owner chain no longer matches the pinned chain, so %s needs a fresh delete UCP cannot issue", model.ErrSourceChanged, output.ResourceID)
	}
	if d.outputs == nil {
		return fmt.Errorf("%w: no owned-output delete executor is installed for %s", ErrAdapterUnavailable, output.ResourceID)
	}
	if err := d.outputs.StartOutputDelete(ctx, m.Source, output); err != nil {
		return err
	}
	return fmt.Errorf("%w: awaiting the delete receipt for %s", errSourceDeletionPending, output.ResourceID)
}

// CompleteSourceCleanup requires a receipt for every frozen output, then
// rechecks the settled revocation set and the source's whole inventory before
// it records FinalizerReady. Receipts were verified when saved under the
// marker's ETag; their operations and records may since have been retained
// away, so they are not re-derived.
func (d *ControllerSourceDeletions) CompleteSourceCleanup(ctx context.Context, st SourceDeletionState) error {
	m, etag, err := d.current(ctx, st, SourceDeletionCleanup)
	if err != nil {
		return err
	}
	if _, err := sourceDeletionRemaining(m.state(etag)); err != nil {
		return err
	}
	for _, output := range m.Outputs {
		if !slices.ContainsFunc(m.Receipts, func(r sourceDeletionReceipt) bool { return r.OutputID == output.ID }) {
			return fmt.Errorf("%w: cleanup receipts are incomplete", errSourceDeletionPending)
		}
	}
	if err := d.settled(ctx, m); err != nil {
		return err
	}
	outputs, err := d.store.ListOwnedOutputs(ctx, m.Source)
	if err != nil {
		return err
	}
	if len(outputs) != 0 {
		return fmt.Errorf("%w: the source still owns outputs", errSourceDeletionPending)
	}
	if err := d.inventorySettled(ctx, m, nil); err != nil {
		return err
	}
	next := *m
	next.Phase = SourceDeletionFinalizerReady
	_, err = d.save(ctx, &next, etag)
	return err
}

// ReleaseSourceFinalizer authorizes release only from the current
// FinalizerReady marker. UCP cannot write the source; the controller removes
// its own finalizer with an update conditioned on the same object.
func (d *ControllerSourceDeletions) ReleaseSourceFinalizer(ctx context.Context, st SourceDeletionState) error {
	_, _, err := d.current(ctx, st, SourceDeletionFinalizerReady)
	return err
}

// ConfirmVanishedSource reports whether UCP holds no unsettled work and no
// recorded outputs for ref, a source that no longer exists. A marker for ref
// must have reached FinalizerReady. Without one, every record bound to ref
// must have ended with its own operations final, and no inventory entry may
// be owned by ref or pending under its work. The reference may come from an
// editable owner reference, so this writes no marker and revokes nothing; it
// only settles operations of ended records that no holder can still act on.
func (d *ControllerSourceDeletions) ConfirmVanishedSource(ctx context.Context, ref model.SourceRef) error {
	m, _, err := d.load(ctx, ref)
	if err != nil {
		return err
	}
	if m != nil {
		if m.Phase != SourceDeletionFinalizerReady {
			return fmt.Errorf("%w: the source's deletion has not finished", errSourceDeletionPending)
		}
		return nil
	}
	m = &sourceDeletionMarker{Source: ref}
	if err := d.settled(ctx, m); err != nil {
		return err
	}
	return d.inventorySettled(ctx, m, nil)
}

// settled requires every sealed record and every non-delete-only record bound
// to the source to have ended, and every operation of the source's own records
// to be final with no live lease: B's cancel keeps the lease, and its holder
// may act until the lease is reclaimable. settleOperation settles an open
// operation of an ended record once no holder can still act on it.
func (d *ControllerSourceDeletions) settled(ctx context.Context, m *sourceDeletionMarker) error {
	ref := m.Source
	records, err := d.records(ctx, func(r *model.Record) bool {
		return slices.Contains(m.SealedRecords, r.ID) || (bound(r, ref) && !r.Approval.DeleteOnly) || otherIncarnation(r, ref)
	})
	if err != nil {
		return err
	}
	own := map[string]bool{}
	for _, r := range records {
		if otherIncarnation(r, ref) {
			return invalid("source UID has execution records in another namespace incarnation")
		}
		if r.Status == model.RecordActive {
			return fmt.Errorf("%w: record %s is still active", errSourceDeletionPending, r.ID)
		}
		if r.Approval.Provenance.Source.UID == ref.Source.UID {
			own[r.ID] = true
		}
	}
	var open []model.Operation
	if err := eachOperation(ctx, d.store, func(op model.Operation) error {
		switch {
		case !own[op.RecordID]:
		case !op.Final():
			open = append(open, op)
		default:
			return d.cancelledHeld(op)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, op := range open {
		if err := d.settleOperation(ctx, op.RecordID, op.ID); err != nil {
			return err
		}
	}
	return nil
}

// settleOperation cancels an open operation of an ended record, as B's
// record-end cascade does, when that cascade failed or never ran. An ended
// record denies every claim, extension, completion and inventory write, so
// its lease cannot be renewed. A running lease is still honored until
// expiresAt plus LeaseReclaimMargin, the earliest point at which B lets
// another attempt reclaim it, so an operation whose holder may be live is
// never finalized. A legacy operation without an origin cannot be read or
// claimed through B and is already settled. The write is conditional on the
// operation's ETag.
func (d *ControllerSourceDeletions) settleOperation(ctx context.Context, recordID, operationID string) error {
	for range cancelAttempts {
		read, err := d.store.GetOperation(ctx, recordID, operationID)
		if errors.Is(err, &database.ErrInvalid{}) {
			if legacy, lerr := d.store.originless(ctx, recordID, operationID); lerr != nil || legacy {
				return lerr
			}
		}
		if err != nil {
			return err
		}
		op := read.Operation
		if op.Final() {
			// B's cascade may have cancelled it since settled's scan.
			return d.cancelledHeld(*op)
		}
		if _, err := d.store.checkEffective(ctx, read.Record); err == nil {
			return fmt.Errorf("%w: operation %s belongs to an effective record", errSourceDeletionPending, op.ID)
		} else if !errors.Is(err, ErrNotActive) && !errors.Is(err, &database.ErrInvalid{}) {
			return err
		}
		// B's read rejects a running operation without a lease.
		if op.Status == model.OperationRunning && d.leaseHeld(*op) {
			return fmt.Errorf("%w: operation %s may still be held until its lease expires", errSourceDeletionPending, op.ID)
		}
		op.Status = model.OperationCancelled
		_, err = d.store.saveOperation(ctx, read)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return err
		}
	}
	return fmt.Errorf("%w: operation %s is changing", errSourceDeletionPending, operationID)
}

// cancelledHeld keeps a cancelled operation pending while its retained lease
// holder may still act.
func (d *ControllerSourceDeletions) cancelledHeld(op model.Operation) error {
	if op.Status == model.OperationCancelled && d.leaseHeld(op) {
		return fmt.Errorf("%w: cancelled operation %s may still be held until its lease expires", errSourceDeletionPending, op.ID)
	}
	return nil
}

// leaseHeld reports whether op's lease holder may still act. B lets another
// attempt reclaim a lease only after expiresAt plus LeaseReclaimMargin.
func (d *ControllerSourceDeletions) leaseHeld(op model.Operation) bool {
	return op.Lease != nil && d.store.now().Before(op.Lease.ExpiresAt.Add(LeaseReclaimMargin))
}

// inventorySettled scans the whole inventory. Every owner with the source's
// UID must be the exact source, deletable and in listed; no create or delete
// may be pending under a holder record bound to the source. B records no
// source on a holder, so a pending mutation whose holder record is unreadable
// (including one retention removed), or an unrecorded delete that replaced a
// pending create's holder, cannot be attributed. Either may belong to this
// source, so it keeps every source pending rather than proving absence.
func (d *ControllerSourceDeletions) inventorySettled(ctx context.Context, m *sourceDeletionMarker, listed []model.OwnedOutput) error {
	ref := m.Source
	return eachStored(ctx, d.store, model.InventoryType, func(entry *model.InventoryEntry) error {
		if err := entry.Validate(); err != nil {
			return err
		}
		o, err := ownedBy(entry, ref)
		if err != nil {
			return err
		}
		if o != nil {
			switch {
			case !entry.Deletable():
				return fmt.Errorf("%w: owned output %s has a pending mutation", errSourceDeletionPending, entry.ResourceID)
			case !slices.ContainsFunc(listed, func(l model.OwnedOutput) bool { return sameOutput(l, *o) }):
				return fmt.Errorf("%w: owned output %s is outside the active enforce epoch", errSourceDeletionPending, entry.ResourceID)
			}
		}
		if entry.Owned == nil && entry.PendingDelete != nil && entry.PendingDelete.Holder == nil {
			return fmt.Errorf("%w: unrecorded delete of %s cannot be attributed", errSourceDeletionPending, entry.ResourceID)
		}
		for _, holder := range entryHolders(entry) {
			r, _, err := d.store.GetRecord(ctx, holder)
			if err != nil {
				return fmt.Errorf("%w: holder of %s is unreadable and cannot be attributed: %w", errSourceDeletionPending, entry.ResourceID, err)
			}
			if p := r.Approval.Provenance; p != nil && p.ClusterID == ref.ClusterID && p.Source.UID == ref.Source.UID {
				return fmt.Errorf("%w: %s has a pending mutation by the source", errSourceDeletionPending, entry.ResourceID)
			}
		}
		return nil
	})
}

// receipt finds the delete B finished for output under a delete-only record
// for the exact source issued after the inventory was frozen. Creation is
// fenced from Begin, so such a delete removed the frozen incarnation. An
// output the inventory no longer attributes to the source, with no pending
// mutation, needs no delete and gets a receipt without one. open reports a
// matching delete that is not yet finished or whose inventory entry still
// holds the frozen owner, or any pending mutation of the entry.
func (d *ControllerSourceDeletions) receipt(ctx context.Context, m *sourceDeletionMarker, output model.OwnedOutput) (*sourceDeletionReceipt, bool, error) {
	entry, _, err := d.store.readEntry(ctx, output.ResourceID)
	if err != nil {
		return nil, false, err
	}
	held := entry != nil && entry.Owned != nil && sameOutput(*entry.Owned, output)
	var candidates []model.Operation
	if err := eachOperation(ctx, d.store, func(op model.Operation) error {
		if strings.EqualFold(op.Approval.ResourceID, output.ResourceID) && model.IsDeleteAction(op.Approval.Action) {
			candidates = append(candidates, op)
		}
		return nil
	}); err != nil {
		return nil, false, err
	}
	slices.SortFunc(candidates, func(x, y model.Operation) int { return strings.Compare(x.ID, y.ID) })
	open := false
	for _, op := range candidates {
		r, _, err := d.store.GetRecord(ctx, op.RecordID)
		if errors.Is(err, &database.ErrNotFound{}) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		a := r.Approval
		if !a.DeleteOnly || a.Provenance == nil || a.Provenance.Ref() != m.Source ||
			m.FrozenAt == nil || r.CreatedAt.Before(*m.FrozenAt) {
			continue
		}
		switch {
		case op.FinishedDelete != nil && !held:
			return &sourceDeletionReceipt{
				OutputID: output.ID, RecordID: r.ID, OperationID: op.ID, DeleteToken: op.FinishedDelete.ID,
			}, false, nil
		case op.FinishedDelete != nil, !op.Final():
			open = true
		}
	}
	// A pending create or delete by anyone, such as the user's own delete,
	// is not raced. Once the source no longer owns the output, because its
	// entry is gone or names another owner, cleanup has nothing left to
	// delete; CompleteSourceCleanup still requires the source to own no
	// outputs.
	if entry != nil && len(entryHolders(entry)) != 0 {
		open = true
	}
	if !open && !held {
		return &sourceDeletionReceipt{OutputID: output.ID}, false, nil
	}
	return nil, open, nil
}

func (d *ControllerSourceDeletions) records(ctx context.Context, match func(*model.Record) bool) ([]*model.Record, error) {
	var records []*model.Record
	err := eachStored(ctx, d.store, model.RecordType, func(r *model.Record) error {
		if match(r) {
			records = append(records, r)
		}
		return nil
	})
	return records, err
}

// storedKinds names each stored kind in decode errors.
var storedKinds = map[string]string{
	model.RecordType: "execution record", model.OperationType: "execution operation", model.InventoryType: "owned output",
}

// eachStored decodes every stored object of kind as T and visits it.
func eachStored[T any](ctx context.Context, s *Store, kind string, visit func(*T) error) error {
	return s.each(ctx, kind, func(obj database.Object) error {
		v := new(T)
		if err := obj.As(v); err != nil {
			return fmt.Errorf("decode %s %s: %w", storedKinds[kind], obj.ID, err)
		}
		return visit(v)
	})
}

// eachOperation visits every stored execution operation. Operations decode only
// through model.DecodeStoredOperation; eachStored's Object.As would fail on
// any operation that recorded a result.
func eachOperation(ctx context.Context, s *Store, visit func(model.Operation) error) error {
	return s.each(ctx, model.OperationType, func(obj database.Object) error {
		op, err := model.DecodeStoredOperation(obj.Data)
		if err != nil {
			return fmt.Errorf("read %s: %w", obj.ID, err)
		}
		return visit(op)
	})
}

// ownedBy returns entry's owner when it records an output of ref's source UID
// in ref's cluster. An owner binding that UID to another reference fails
// closed.
func ownedBy(entry *model.InventoryEntry, ref model.SourceRef) (*model.OwnedOutput, error) {
	o := entry.Owned
	if o == nil || o.Origin.ClusterID != ref.ClusterID || o.Origin.Source.UID != ref.Source.UID {
		return nil, nil
	}
	if o.Origin != ref {
		return nil, invalid("owned output binds the source UID to another reference")
	}
	return o, nil
}

// entryHolders returns the records holding entry's pending create or delete.
func entryHolders(entry *model.InventoryEntry) []string {
	var ids []string
	if entry.Pending != nil {
		ids = append(ids, entry.Pending.RecordID)
	}
	if entry.PendingDelete != nil && entry.PendingDelete.Holder != nil {
		ids = append(ids, entry.PendingDelete.Holder.RecordID)
	}
	return ids
}

// names reports whether r names ref's source UID, as its source or a verified
// owner, in ref's cluster.
func names(r *model.Record, ref model.SourceRef) bool {
	p := r.Approval.Provenance
	return p != nil && p.ClusterID == ref.ClusterID && (p.Source.UID == ref.Source.UID ||
		slices.ContainsFunc(p.Owners, func(o model.ObjectKey) bool { return o.UID == ref.Source.UID }))
}

// bound reports whether r names ref's source UID in ref's namespace incarnation.
func bound(r *model.Record, ref model.SourceRef) bool {
	return names(r, ref) && r.Approval.Provenance.Namespace == ref.Namespace
}

// otherIncarnation reports a record naming the source UID under another
// namespace UID. Kubernetes UIDs are unique, so the trusted reader and issued
// provenance disagree, and deletion fails closed.
func otherIncarnation(r *model.Record, ref model.SourceRef) bool {
	return names(r, ref) && r.Approval.Provenance.Namespace != ref.Namespace
}

// sealable excludes descendants' delete-only records, which clean up their own
// sources' inventory and are never this source's work.
func sealable(r *model.Record, ref model.SourceRef) bool {
	return bound(r, ref) && (!r.Approval.DeleteOnly || r.Approval.Provenance.Source.UID == ref.Source.UID)
}

func recordIDs(records []*model.Record) []string {
	ids := make([]string, 0, len(records))
	for _, r := range records {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	return ids
}

// sameOutput compares owners exactly, with times compared as instants.
func sameOutput(x, y model.OwnedOutput) bool {
	x.Evidence.CreatedAt, y.Evidence.CreatedAt = x.Evidence.CreatedAt.UTC(), y.Evidence.CreatedAt.UTC()
	return x == y
}

// fencedStore is the controller authority's record store. Every source record
// it creates passes the deletion fence before and after the record is
// persisted, so a record that races Begin is revoked by B's admission
// revalidation or captured by the seal.
type fencedStore struct {
	*Store
	deletions *ControllerSourceDeletions
}

func (s fencedStore) CreateSourceRecord(ctx context.Context, approval model.Approval, generation uint64, expiresAt time.Time, admit Admission) (*model.Record, string, error) {
	if admit == nil {
		return s.Store.CreateSourceRecord(ctx, approval, generation, expiresAt, nil)
	}
	return s.Store.CreateSourceRecord(ctx, approval, generation, expiresAt, func(ctx context.Context, approval model.Approval) error {
		if err := s.deletions.CheckSourceCreation(ctx, approval); err != nil {
			return err
		}
		return admit(ctx, approval)
	})
}

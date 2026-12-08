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

	model "github.com/radius-project/radius/pkg/authz/execution"
)

// errNoStoredProvenance means UCP holds no source record for the exact source,
// so it cannot derive delete-only authority from issued provenance.
var errNoStoredProvenance = errors.New("UCP holds no stored provenance for the source")

// storedSource scans UCP's records and inventory for ref's source UID in ref's
// cluster. own is the record whose issued provenance is the source's stored
// provenance; found reports any record that names the source or the exact
// source as an owner, or any exact-source inventory entry.
// Any record or entry that binds the UID differently fails closed: another
// namespace incarnation or source key, an owner binding under another key, or
// provenance on a record no controller issued.
//
// own is the latest non-delete-only record, whose provenance UCP verified
// against the live source and owner chain at issuance. Creation is fenced once
// deletion begins, so that choice is stable through cleanup. Only when every
// such record is gone is it the earliest delete-only record, which later
// derivations cannot displace.
func (d *ControllerSourceDeletions) storedSource(ctx context.Context, ref model.SourceRef, component string) (own *model.Record, found bool, err error) {
	if err := ref.Validate(); err != nil {
		return nil, false, err
	}
	uid := ref.Source.UID
	records, err := d.records(ctx, func(r *model.Record) bool { return names(r, ref) })
	if err != nil {
		return nil, false, err
	}
	for _, r := range records {
		p := r.Approval.Provenance
		switch {
		case model.CheckSourceBinding(r.Approval, component, ref.ClusterID) != nil:
			return nil, false, invalid("a record binding the source UID was not issued to the controller")
		case p.Namespace != ref.Namespace:
			return nil, false, invalid("source UID has execution records in another namespace incarnation")
		case p.Source.UID == uid && p.Source != ref.Source:
			return nil, false, invalid("a record binds the source UID to another source")
		case p.Source.UID != uid && !slices.Contains(p.Owners, ref.Source):
			return nil, false, invalid("a record binds the source UID to another owner")
		case p.Source.UID == uid && (own == nil || storedBefore(own, r)):
			own = r
		}
	}
	found = len(records) > 0
	err = eachStored(ctx, d.store, model.InventoryType, func(entry *model.InventoryEntry) error {
		o, err := ownedBy(entry, ref)
		found = found || o != nil
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return own, found, nil
}

// storedBefore orders candidate provenance records: any non-delete-only record
// beats a delete-only one, later non-delete-only records win and earlier
// delete-only records win.
func storedBefore(current, next *model.Record) bool {
	if current.Approval.DeleteOnly != next.Approval.DeleteOnly {
		return current.Approval.DeleteOnly
	}
	order := current.CreatedAt.Compare(next.CreatedAt)
	if order == 0 {
		order = strings.Compare(current.ID, next.ID)
	}
	if current.Approval.DeleteOnly {
		return order > 0
	}
	return order < 0
}

// StoredSourceProvenance returns the provenance UCP verified and stored when it
// issued ref's records: cluster, namespace incarnation, source and owner
// bindings. It has no snapshot or audit, which also distinguishes it from a
// live capture. It is identity only and grants nothing by itself.
//
// Once the source's deletion marker is sealed, the first read persists the
// selection in the marker and later reads reuse it, so retention of the
// selected record cannot switch owner chains during cleanup. The stored
// records are still scanned, so an inconsistent binding fails closed.
func (d *ControllerSourceDeletions) StoredSourceProvenance(ctx context.Context, ref model.SourceRef, component string) (model.Provenance, error) {
	own, _, err := d.storedSource(ctx, ref, component)
	if err != nil {
		return model.Provenance{}, err
	}
	m, etag, err := d.load(ctx, ref)
	if err != nil {
		return model.Provenance{}, err
	}
	var p *model.Provenance
	switch {
	case m != nil && m.Provenance != nil:
		p = m.Provenance
	case own != nil:
		p = own.Approval.Provenance
	default:
		return model.Provenance{}, errNoStoredProvenance
	}
	prov := model.Provenance{ClusterID: p.ClusterID, Namespace: p.Namespace, Source: p.Source, Owners: slices.Clone(p.Owners)}
	if err := prov.Validate(); err != nil {
		return model.Provenance{}, err
	}
	if prov.Ref() != ref {
		return model.Provenance{}, invalid("stored provenance belongs to another source")
	}
	if m != nil && m.Sealed && m.Provenance == nil {
		next := *m
		next.Provenance = &prov
		if _, err := d.save(ctx, &next, etag); err != nil {
			return model.Provenance{}, err
		}
	}
	return prov, nil
}

// readTrustedDeletionRef reads, through the trusted reader, the exact source
// incarnation whose deletion UCP may advance: the live, terminating source, or
// for a DeploymentTemplate one the API server no longer has. vanished reports
// the second case. The result names an incarnation; it grants nothing.
func readTrustedDeletionRef(ctx context.Context, sources any, source model.ObjectKey) (ref model.SourceRef, vanished bool, err error) {
	deleting, ok := sources.(DeletingSourceReader)
	if !ok {
		return model.SourceRef{}, false, fmt.Errorf("%w: trusted terminating-source reader is unavailable", ErrAdapterUnavailable)
	}
	ref, err = deleting.CaptureDeletingSource(ctx, source)
	if errors.Is(err, model.ErrSourceChanged) && source.Group == "radapp.io" && source.Kind == "DeploymentTemplate" {
		if gone, ok := sources.(VanishedSourceReader); ok {
			ref, err = gone.CaptureVanishedSource(ctx, source)
			vanished = true
		}
	}
	if err != nil {
		return model.SourceRef{}, false, err
	}
	if err := ref.Validate(); err != nil {
		return model.SourceRef{}, false, err
	}
	if ref.Source != source {
		return model.SourceRef{}, false, invalid("trusted source reader returned another source")
	}
	return ref, vanished, nil
}

// deletionVerifier is the controller source verifier. It first runs the live
// verifier. Only if that fails does it accept stored provenance, so a deleting
// source whose owner UCP cannot read, or a vanished template, can still have
// its recorded outputs cleaned up. That fallback requires all of:
//   - provenance with no snapshot, as StoredSourceProvenance returns, never a
//     live capture whose verification failed;
//   - a deletion marker for the exact source in Cleanup or FinalizerReady, so
//     creation is fenced and its work revoked and settled;
//   - provenance equal to the provenance stored for that source;
//   - a trusted read of the same incarnation as terminating or vanished.
//
// Otherwise it returns the live verifier's error. Creation checks have no
// stored fallback.
type deletionVerifier struct {
	sources interface {
		model.SourceVerifier
		creationVerifier
	}
	deletions *ControllerSourceDeletions
	component string
}

func (v deletionVerifier) VerifyCreationSource(ctx context.Context, prov model.Provenance) error {
	return v.sources.VerifyCreationSource(ctx, prov)
}

func (v deletionVerifier) VerifySource(ctx context.Context, prov model.Provenance) error {
	err := v.sources.VerifySource(ctx, prov)
	if err == nil || prov.Snapshot != nil || v.deletions == nil {
		return err
	}
	if v.verifyStored(ctx, prov) != nil {
		return err
	}
	return nil
}

func (v deletionVerifier) verifyStored(ctx context.Context, prov model.Provenance) error {
	if err := prov.Validate(); err != nil {
		return err
	}
	ref := prov.Ref()
	m, _, err := v.deletions.load(ctx, ref)
	if err != nil {
		return err
	}
	if m == nil || (m.Phase != SourceDeletionCleanup && m.Phase != SourceDeletionFinalizerReady) {
		return fmt.Errorf("%w: the source's deletion has not reached cleanup", errSourceDeletionPending)
	}
	stored, err := v.deletions.StoredSourceProvenance(ctx, ref, v.component)
	if err != nil {
		return err
	}
	if !sameStoredProvenance(stored, prov) {
		return invalid("provenance differs from the stored source provenance")
	}
	live, _, err := readTrustedDeletionRef(ctx, v.sources, prov.Source)
	if err != nil {
		return err
	}
	if live != ref {
		return invalid("trusted read names another source incarnation")
	}
	return nil
}

// sameStoredProvenance compares identity fields exactly. Stored provenance has
// no snapshot or audit, and an empty owner chain may decode as nil.
func sameStoredProvenance(stored, prov model.Provenance) bool {
	return prov.Snapshot == nil && prov.Audit == nil && stored.Ref() == prov.Ref() &&
		slices.Equal(stored.Owners, prov.Owners)
}

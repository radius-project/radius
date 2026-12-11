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
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
)

// sourceDeletionMarkerRef is a FinalizerReady marker and the ETag it was read
// at.
type sourceDeletionMarkerRef struct {
	key    string
	etag   string
	marker sourceDeletionMarker
}

// CollectSourceDeletionMarkers removes FinalizerReady markers of
// DeploymentTemplates that UCP's trusted reader confirms are gone, once no
// execution record names the source UID as its source or an owner, no
// operation or pending inventory mutation remains under the marker's sealed
// or receipt records, and no inventory entry records an output of the source
// UID. A source that still exists keeps its marker silently; any other read
// failure keeps it and is reported once with a count. It makes at most limit
// trusted reads, in marker age order resuming after the last marker the
// previous pass read and wrapping around, so markers whose source cannot be
// read do not starve later ones. It deletes each marker only at the ETag
// it was read at, so a marker that changed is kept until the next run. It is
// idempotent. Removing a marker is safe because a vanished source with no
// stored records can get none: live issuance needs the live source and
// stored-provenance issuance needs a stored own record. A recreated template
// has a new UID and therefore its own marker.
func (d *ControllerSourceDeletions) CollectSourceDeletionMarkers(ctx context.Context, reader VanishedSourceReader, limit int) (int, error) {
	if reader == nil || limit <= 0 {
		return 0, nil
	}
	d.gcMu.Lock()
	defer d.gcMu.Unlock()
	candidates, err := d.collectableMarkers(ctx)
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	next, _ := slices.BinarySearchFunc(candidates, d.gcCursor, func(c sourceDeletionMarkerRef, cursor sourceDeletionMarker) int {
		if markerAge(c.marker, cursor) <= 0 {
			return -1
		}
		return 1
	})
	window := slices.Concat(candidates[next:], candidates[:next])[:min(limit, len(candidates))]
	d.gcCursor = window[len(window)-1].marker
	removed, unread := 0, 0
	var errs []error
	for _, c := range window {
		ref, err := reader.CaptureVanishedSource(ctx, c.marker.Source.Source)
		if errors.Is(err, model.ErrSourceChanged) {
			continue
		} else if err != nil {
			if unread++; unread == 1 {
				errs = append(errs, fmt.Errorf("read source of deletion marker %s: %w", c.marker.ID, err))
			}
			continue
		}
		// A recreated namespace has a new UID; the source UID still names the
		// same, now vanished, object.
		if ref.ClusterID != c.marker.Source.ClusterID || ref.Source != c.marker.Source.Source {
			continue
		}
		err = d.store.db.Delete(ctx, c.key, database.WithETag(c.etag))
		switch {
		case err == nil:
			removed++
		case errors.Is(err, &database.ErrNotFound{}), errors.Is(err, &database.ErrConcurrency{}):
		default:
			errs = append(errs, fmt.Errorf("remove source deletion marker %s: %w", c.marker.ID, err))
		}
	}
	if unread > 1 {
		errs = append(errs, fmt.Errorf("%d deletion marker source reads failed", unread))
	}
	return removed, errors.Join(errs...)
}

// collectableMarkers returns FinalizerReady DeploymentTemplate markers with no
// remaining stored state for their source UID, oldest first. A store read
// error returns no candidates.
func (d *ControllerSourceDeletions) collectableMarkers(ctx context.Context) ([]sourceDeletionMarkerRef, error) {
	var markers []sourceDeletionMarkerRef
	if err := d.store.each(ctx, controllerSourceDeletionType, func(obj database.Object) error {
		var m sourceDeletionMarker
		if obj.As(&m) != nil || obj.ETag == "" || m.Phase != SourceDeletionFinalizerReady || m.Source.Validate() != nil ||
			m.Source.Source.Group != "radapp.io" || m.Source.Source.Kind != "DeploymentTemplate" ||
			m.ID != sourceDeletionID(m.Source.ClusterID, m.Source.Namespace, m.Source.Source.UID) ||
			obj.ID != sourceDeletionKey(m.ID) {
			return nil
		}
		markers = append(markers, sourceDeletionMarkerRef{key: obj.ID, etag: obj.ETag, marker: m})
		return nil
	}); err != nil || len(markers) == 0 {
		return nil, err
	}

	type uidKey struct{ cluster, uid string }
	named := map[uidKey]bool{}
	held := map[string]bool{}
	if err := eachStored(ctx, d.store, model.RecordType, func(r *model.Record) error {
		held[r.ID] = true
		if p := r.Approval.Provenance; p != nil {
			named[uidKey{p.ClusterID, p.Source.UID}] = true
			for _, owner := range p.Owners {
				named[uidKey{p.ClusterID, owner.UID}] = true
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := eachStored(ctx, d.store, model.OperationType, func(op *struct {
		RecordID string `json:"recordId"`
	}) error {
		held[op.RecordID] = true
		return nil
	}); err != nil {
		return nil, err
	}
	if err := eachStored(ctx, d.store, model.InventoryType, func(entry *model.InventoryEntry) error {
		if o := entry.Owned; o != nil {
			named[uidKey{o.Origin.ClusterID, o.Origin.Source.UID}] = true
		}
		for _, id := range entryHolders(entry) {
			held[id] = true
		}
		return nil
	}); err != nil {
		return nil, err
	}

	markers = slices.DeleteFunc(markers, func(c sourceDeletionMarkerRef) bool {
		m := c.marker
		if named[uidKey{m.Source.ClusterID, m.Source.Source.UID}] || slices.ContainsFunc(m.SealedRecords, func(id string) bool { return held[id] }) {
			return true
		}
		return slices.ContainsFunc(m.Receipts, func(r sourceDeletionReceipt) bool { return held[r.RecordID] })
	})
	slices.SortFunc(markers, func(a, b sourceDeletionMarkerRef) int { return markerAge(a.marker, b.marker) })
	return markers, nil
}

// markerAge orders markers oldest first.
func markerAge(a, b sourceDeletionMarker) int {
	return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
}

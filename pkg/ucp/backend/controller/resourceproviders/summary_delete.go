/*
Copyright 2023 The Radius Authors.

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

package resourceproviders

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// maxSummaryAttempts bounds the optimistic retries of a summary write. Each
// retry follows a write by another operation or UCP startup, so the bound is
// only reached under sustained contention.
const maxSummaryAttempts = 16

// summaryEntry describes the summary entry a child delete removes.
type summaryEntry struct {
	// find returns the entry, if present.
	find func(*datamodel.ResourceProviderSummary) (any, bool)
	// remove deletes the entry.
	remove func(*datamodel.ResourceProviderSummary)
	// retained reports whether current is still the entry first read,
	// allowing only removals of its own nested entries.
	retained func(first, current any) bool
}

func locationSummaryEntry(id resources.ID) summaryEntry {
	return summaryEntry{
		find: func(s *datamodel.ResourceProviderSummary) (any, bool) {
			entry, ok := s.Properties.Locations[id.Name()]
			return entry, ok
		},
		remove: func(s *datamodel.ResourceProviderSummary) { delete(s.Properties.Locations, id.Name()) },
		// A location entry has no content to tell a replacement apart.
		retained: func(first, current any) bool { return true },
	}
}

func resourceTypeSummaryEntry(id resources.ID) summaryEntry {
	return summaryEntry{
		find: func(s *datamodel.ResourceProviderSummary) (any, bool) {
			entry, ok := s.Properties.ResourceTypes[resolveResourceTypeKey(s.Properties.ResourceTypes, id.Name())]
			return entry, ok
		},
		remove: func(s *datamodel.ResourceProviderSummary) {
			delete(s.Properties.ResourceTypes, resolveResourceTypeKey(s.Properties.ResourceTypes, id.Name()))
		},
		// The type's own cascaded API version deletes may remove nested entries.
		retained: func(first, current any) bool {
			return resourceTypeShrunk(first.(datamodel.ResourceProviderSummaryPropertiesResourceType), current.(datamodel.ResourceProviderSummaryPropertiesResourceType))
		},
	}
}

func apiVersionSummaryEntry(id resources.ID) summaryEntry {
	resourceType := func(s *datamodel.ResourceProviderSummary) (string, datamodel.ResourceProviderSummaryPropertiesResourceType, bool) {
		key := resolveResourceTypeKey(s.Properties.ResourceTypes, id.Truncate().Name())
		entry, ok := s.Properties.ResourceTypes[key]
		return key, entry, ok
	}
	return summaryEntry{
		find: func(s *datamodel.ResourceProviderSummary) (any, bool) {
			_, typeEntry, ok := resourceType(s)
			if !ok {
				return nil, false
			}
			entry, ok := typeEntry.APIVersions[id.Name()]
			return entry, ok
		},
		remove: func(s *datamodel.ResourceProviderSummary) {
			key, typeEntry, ok := resourceType(s)
			if !ok {
				return
			}
			delete(typeEntry.APIVersions, id.Name())
			s.Properties.ResourceTypes[key] = typeEntry
		},
		retained: reflect.DeepEqual,
	}
}

// conflictResult fails the operation as a conflict without requeueing, because
// a retry could delete what another writer added since the first read.
func conflictResult(id string, message string) ctrl.Result {
	return ctrl.NewFailedResult(v1.ErrorDetails{Code: v1.CodeConflict, Message: message, Target: id})
}

// deleteSummaryChild deletes a location, resource type or API version. It reads
// the record's ETag before any side effect, runs cascade when set, removes the
// child's summary entry while the record is unchanged and then conditionally
// deletes the record.
func deleteSummaryChild(ctx context.Context, client database.Client, owners *deleteOwnership, request *ctrl.Request, entry func(resources.ID) summaryEntry, cascade func(context.Context, *ctrl.Request) error) (ctrl.Result, error) {
	etag, err := readDeleteETag(ctx, client, request.ResourceID)
	if err != nil {
		return ctrl.Result{}, err
	}
	if cascade != nil {
		if err := cascade(ctx, request); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to delete child resources: %w", err)
		}
	}
	id, summaryID, err := resourceProviderSummaryIDFromRequest(request)
	if err != nil {
		return ctrl.Result{}, err
	}
	unchanged := func(ctx context.Context) (ctrl.Result, error) {
		return requireRecordUnchanged(ctx, client, owners, request, etag)
	}
	result, err := removeSummaryEntry(ctx, client, summaryID, request.ResourceID, entry(id), unchanged)
	if err != nil || result.Error != nil {
		return result, err
	}
	return deleteRecordWithETag(ctx, client, owners, request, etag)
}

// removeSummaryEntry removes a child's entry from the summary with an ETag
// save. A save that loses a race re-reads the summary and retries, because
// sibling and nested deletes edit the same record. It succeeds once the entry
// is gone, including when the provider delete removed the whole summary, and
// fails as a conflict if the entry was replaced since the first read.
//
// unchanged checks that the child's record is the one the delete started with.
// It runs after each read of the summary and before the save, so a PUT that
// replaces the record later writes the summary after that read: the save then
// fails on the summary's ETag, or the PUT's own summary write follows it.
func removeSummaryEntry(ctx context.Context, client database.Client, summaryID resources.ID, childID string, entry summaryEntry, unchanged func(context.Context) (ctrl.Result, error)) (ctrl.Result, error) {
	var first any
	for attempt := 0; attempt < maxSummaryAttempts; attempt++ {
		summary, etag, err := loadSummary(ctx, client, summaryID)
		if err != nil || summary == nil {
			return ctrl.Result{}, err
		}

		current, ok := entry.find(summary)
		if !ok {
			return ctrl.Result{}, nil
		}
		if attempt == 0 {
			first = current
		} else if !entry.retained(first, current) {
			return conflictResult(childID, fmt.Sprintf("the summary entry for %s was replaced during delete; nothing was deleted", childID)), nil
		}

		if result, err := unchanged(ctx); err != nil || result.Error != nil {
			return result, err
		}

		entry.remove(summary)
		obj := &database.Object{Metadata: database.Metadata{ID: summaryID.String()}, Data: summary}
		err = client.Save(ctx, obj, database.WithETag(etag))
		if errors.Is(err, &database.ErrConcurrency{}) || errors.Is(err, &database.ErrNotFound{}) {
			continue
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, fmt.Errorf("summary %s kept changing while removing %s", summaryID, childID)
}

// deleteSummaryWithETag deletes the summary conditionally. A delete that
// loses a race retries with the new ETag only when the summary shrank, which
// is what in-flight child deletes do; an addition, replacement or rewrite
// keeps the summary and fails the operation as a conflict. Each delete runs
// only after unchanged confirms that the provider's record is the one the
// delete started with (see removeSummaryEntry).
func deleteSummaryWithETag(ctx context.Context, client database.Client, summaryID resources.ID, unchanged func(context.Context) (ctrl.Result, error)) (ctrl.Result, error) {
	previous, etag, err := loadSummary(ctx, client, summaryID)
	if err != nil || previous == nil {
		return ctrl.Result{}, err
	}
	for attempt := 0; attempt < maxSummaryAttempts; attempt++ {
		if result, err := unchanged(ctx); err != nil || result.Error != nil {
			return result, err
		}

		err := client.Delete(ctx, summaryID.String(), database.WithETag(etag))
		if err == nil || errors.Is(err, &database.ErrNotFound{}) {
			return ctrl.Result{}, nil
		} else if !errors.Is(err, &database.ErrConcurrency{}) {
			return ctrl.Result{}, err
		}

		current, currentETag, err := loadSummary(ctx, client, summaryID)
		if err != nil || current == nil {
			return ctrl.Result{}, err
		}
		if !summaryShrunk(previous, current) {
			return conflictResult(summaryID.String(), fmt.Sprintf("%s changed during delete; nothing was deleted", summaryID)), nil
		}
		previous, etag = current, currentETag
	}
	return ctrl.Result{}, fmt.Errorf("summary %s kept changing during delete", summaryID)
}

// loadSummary returns the summary and its ETag, or nil if it does not exist.
func loadSummary(ctx context.Context, client database.Client, summaryID resources.ID) (*datamodel.ResourceProviderSummary, string, error) {
	obj, err := client.Get(ctx, summaryID.String())
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, "", nil
	} else if err != nil {
		return nil, "", err
	}
	summary := &datamodel.ResourceProviderSummary{}
	if err := obj.As(summary); err != nil {
		return nil, "", err
	}
	return summary, obj.ETag, nil
}

// summaryShrunk reports whether current differs from previous only by
// removed entries, with at least one removed.
func summaryShrunk(previous, current *datamodel.ResourceProviderSummary) bool {
	if !reflect.DeepEqual(previous.BaseResource, current.BaseResource) {
		return false
	}
	removed := len(current.Properties.Locations) < len(previous.Properties.Locations)
	for name := range current.Properties.Locations {
		if _, ok := previous.Properties.Locations[name]; !ok {
			return false
		}
	}
	if len(current.Properties.ResourceTypes) < len(previous.Properties.ResourceTypes) {
		removed = true
	}
	for name, entry := range current.Properties.ResourceTypes {
		before, ok := previous.Properties.ResourceTypes[name]
		if !ok || !resourceTypeShrunk(before, entry) {
			return false
		}
		if len(entry.APIVersions) < len(before.APIVersions) {
			removed = true
		}
	}
	return removed
}

// resourceTypeShrunk reports whether current equals previous except for
// removed API versions.
func resourceTypeShrunk(previous, current datamodel.ResourceProviderSummaryPropertiesResourceType) bool {
	previousVersions, currentVersions := previous.APIVersions, current.APIVersions
	previous.APIVersions, current.APIVersions = nil, nil
	if !reflect.DeepEqual(previous, current) {
		return false
	}
	for name, version := range currentVersions {
		before, ok := previousVersions[name]
		if !ok || !reflect.DeepEqual(before, version) {
			return false
		}
	}
	return true
}

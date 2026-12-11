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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"

	"uuid"

	"github.com/stretchr/testify/require"
)

const (
	testProviderID     = "/planes/radius/local/providers/System.Resources/resourceProviders/Applications.Test"
	testLocationID     = testProviderID + "/locations/east"
	testResourceTypeID = testProviderID + "/resourceTypes/testResources"
	testAPIVersionID   = testResourceTypeID + "/apiVersions/2025-01-01"
	testSummaryID      = "/planes/radius/local/providers/System.Resources/resourceProviderSummaries/Applications.Test"
)

type summary = datamodel.ResourceProviderSummary

// deleteHookClient runs beforeDelete ahead of each delete, beforeSave ahead
// of each save and afterGet after each read so a test can make a concurrent
// change after the controller read the ETag, and records the ETag each delete
// carried.
type deleteHookClient struct {
	database.Client
	afterGet     func(ctx context.Context, id string)
	beforeDelete func(ctx context.Context, id string)
	beforeSave   func(ctx context.Context, id string)
	deleteETags  map[string][]string
}

func (c *deleteHookClient) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	obj, err := c.Client.Get(ctx, id, options...)
	if c.afterGet != nil {
		c.afterGet(ctx, id)
	}
	return obj, err
}

func (c *deleteHookClient) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if c.beforeSave != nil {
		c.beforeSave(ctx, obj.ID)
	}
	return c.Client.Save(ctx, obj, options...)
}

func (c *deleteHookClient) Delete(ctx context.Context, id string, options ...database.DeleteOptions) error {
	if c.beforeDelete != nil {
		c.beforeDelete(ctx, id)
	}
	c.deleteETags[id] = append(c.deleteETags[id], database.NewDeleteConfig(options...).ETag)
	return c.Client.Delete(ctx, id, options...)
}

// once returns a hook that runs change the first time it sees target.
func once(target string, change func(ctx context.Context)) func(context.Context, string) {
	done := false
	return func(ctx context.Context, id string) {
		if !done && strings.EqualFold(id, target) {
			done = true
			change(ctx)
		}
	}
}

// emptyUCP answers every cascade list with no children.
func emptyUCP(t *testing.T) sdk.Connection {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected cascade %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	t.Cleanup(server.Close)
	connection, err := sdk.NewDirectConnection(server.URL)
	require.NoError(t, err)
	return connection
}

func saveRecord(t *testing.T, db database.Client, id string, data any) string {
	t.Helper()
	obj := &database.Object{Metadata: database.Metadata{ID: id}, Data: data}
	require.NoError(t, db.Save(t.Context(), obj))
	return obj.ETag
}

// summaryOf builds a summary; a nil argument leaves the map nil, as does a nil
// API version list.
func summaryOf(locations []string, types map[string][]string) *summary {
	s := &summary{}
	if locations != nil {
		s.Properties.Locations = map[string]datamodel.ResourceProviderSummaryPropertiesLocation{}
		for _, name := range locations {
			s.Properties.Locations[name] = datamodel.ResourceProviderSummaryPropertiesLocation{}
		}
	}
	if types != nil {
		s.Properties.ResourceTypes = map[string]datamodel.ResourceProviderSummaryPropertiesResourceType{}
		for name, versions := range types {
			entry := datamodel.ResourceProviderSummaryPropertiesResourceType{}
			if versions != nil {
				entry.APIVersions = map[string]datamodel.ResourceProviderSummaryPropertiesAPIVersion{}
				for _, version := range versions {
					entry.APIVersions[version] = datamodel.ResourceProviderSummaryPropertiesAPIVersion{}
				}
			}
			s.Properties.ResourceTypes[name] = entry
		}
	}
	return s
}

func testSummary() *summary {
	return summaryOf([]string{"east"}, map[string][]string{"testResources": {"2025-01-01"}})
}

type deleteControllerCase struct {
	name string
	id   string
	new  func(base ctrl.BaseController, connection sdk.Connection) ctrl.Controller
}

func deleteControllerCases() []deleteControllerCase {
	return []deleteControllerCase{
		{name: "resource provider", id: testProviderID, new: func(base ctrl.BaseController, connection sdk.Connection) ctrl.Controller {
			return &ResourceProviderDeleteController{BaseController: base, Connection: connection}
		}},
		{name: "location", id: testLocationID, new: func(base ctrl.BaseController, _ sdk.Connection) ctrl.Controller {
			return &LocationDeleteController{BaseController: base}
		}},
		{name: "resource type", id: testResourceTypeID, new: func(base ctrl.BaseController, connection sdk.Connection) ctrl.Controller {
			return &ResourceTypeDeleteController{BaseController: base, Connection: connection}
		}},
		{name: "api version", id: testAPIVersionID, new: func(base ctrl.BaseController, _ sdk.Connection) ctrl.Controller {
			return &APIVersionDeleteController{BaseController: base}
		}},
	}
}

type deleteHarness struct {
	t           *testing.T
	db          *deleteHookClient
	controller  ctrl.Controller
	request     *ctrl.Request
	recordETag  string
	summaryETag string
}

// newDeleteHarness stores the test summary and, when seedRecord is set, the record to delete.
func newDeleteHarness(t *testing.T, tc deleteControllerCase, seedRecord bool) *deleteHarness {
	db := &deleteHookClient{Client: inmemory.NewClient(), deleteETags: map[string][]string{}}
	base := ctrl.NewBaseAsyncController(ctrl.Options{DatabaseClient: db})
	h := &deleteHarness{t: t, db: db, controller: tc.new(base, emptyUCP(t)), request: &ctrl.Request{OperationID: uuid.New(), ResourceID: tc.id}}
	if seedRecord {
		h.recordETag = saveRecord(t, db.Client, tc.id, map[string]any{"name": "original"})
	}
	h.summaryETag = saveRecord(t, db.Client, testSummaryID, testSummary())
	return h
}

func (h *deleteHarness) run() (ctrl.Result, error) {
	return h.controller.Run(h.t.Context(), h.request)
}

// readSummary returns the stored summary, or nil if it is gone.
func (h *deleteHarness) readSummary() *summary {
	obj, err := h.db.Client.Get(h.t.Context(), testSummaryID)
	if err != nil {
		require.ErrorIs(h.t, err, &database.ErrNotFound{})
		return nil
	}
	s := &summary{}
	require.NoError(h.t, obj.As(s))
	return s
}

// mutate returns a change that rewrites the stored summary, bypassing the
// hooks, as a concurrent writer would.
func (h *deleteHarness) mutate(change func(*summary)) func(context.Context) {
	return func(context.Context) {
		s := h.readSummary()
		require.NotNil(h.t, s)
		change(s)
		saveRecord(h.t, h.db.Client, testSummaryID, s)
	}
}

func (h *deleteHarness) requireGone(id string) {
	_, err := h.db.Get(h.t.Context(), id)
	require.ErrorIs(h.t, err, &database.ErrNotFound{})
}

func requireSucceeded(t *testing.T, result ctrl.Result, err error) {
	t.Helper()
	require.NoError(t, err)
	require.Nil(t, result.Error)
}

func requireConflict(t *testing.T, result ctrl.Result, err error) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, result.Error)
	require.Equal(t, v1.CodeConflict, result.Error.Code)
	require.False(t, result.Requeue, "a retry could delete or overwrite a concurrent write")
}

func Test_DeleteControllers_DeleteWithETagReadBeforeSideEffects(t *testing.T) {
	for _, tc := range deleteControllerCases() {
		for _, seeded := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/seeded=%t", tc.name, seeded), func(t *testing.T) {
				h := newDeleteHarness(t, tc, seeded)
				result, err := h.run()
				requireSucceeded(t, result, err)
				var want []string // A missing record has nothing to delete.
				if seeded {
					want = []string{h.recordETag}
				}
				require.Equal(t, want, h.db.deleteETags[tc.id], "at most one delete, carrying the ETag read first")
				h.requireGone(tc.id)
			})
		}
	}
}

// A PUT that replaces the record after the delete read it wins: the delete
// conflicts and keeps the replacement. A replacement made before the summary is
// updated also owns the summary metadata, so the delete keeps that too.
func Test_DeleteControllers_ReplacedRecordConflicts(t *testing.T) {
	for _, tc := range deleteControllerCases() {
		for _, beforeSummaryUpdate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/beforeSummaryUpdate=%t", tc.name, beforeSummaryUpdate), func(t *testing.T) {
				h := newDeleteHarness(t, tc, true)
				var replacementETag string
				replace := func(context.Context) {
					replacementETag = saveRecord(t, h.db.Client, tc.id, map[string]any{"name": "replacement"})
				}
				if beforeSummaryUpdate {
					h.db.afterGet = once(testSummaryID, replace)
				} else {
					h.db.beforeDelete = once(tc.id, replace)
				}

				result, err := h.run()
				requireConflict(t, result, err)
				obj, err := h.db.Client.Get(t.Context(), tc.id)
				require.NoError(t, err)
				require.Equal(t, replacementETag, obj.ETag)
				require.Equal(t, map[string]any{"name": "replacement"}, obj.Data)

				checker := h.controller.(ctrl.OwnershipChecker)
				owns, err := checker.OwnsResource(obj, &ctrl.Request{OperationID: uuid.New(), ResourceID: tc.id})
				require.NoError(t, err)
				require.True(t, owns, "another operation still owns the record")
				owns, err = checker.OwnsResource(obj, h.request)
				require.NoError(t, err)
				require.False(t, owns, "a conflicting delete must not mark the replacement failed")

				if beforeSummaryUpdate {
					require.Equal(t, testSummary(), h.readSummary(), "the replacement's summary metadata is kept")
					require.Empty(t, h.db.deleteETags[testSummaryID])
					require.Empty(t, h.db.deleteETags[tc.id], "the replacement record is not deleted")
				}
			})
		}
	}
}

func replaceResourceType(s *summary) {
	entry := s.Properties.ResourceTypes["testResources"]
	entry.Description = new("replacement")
	s.Properties.ResourceTypes["testResources"] = entry
}

func addLocation(s *summary) {
	s.Properties.Locations["west"] = datamodel.ResourceProviderSummaryPropertiesLocation{}
}

func Test_ChildDelete_SummaryChangeBeforeSave(t *testing.T) {
	scenarios := []struct {
		name string
		// only limits the scenario to one child; empty runs it for every child.
		only string
		// change rewrites the summary; nil deletes it, as a parent delete would.
		change   func(*summary)
		conflict bool
		check    func(t *testing.T, s *summary)
	}{
		{name: "unrelated change is retried", change: addLocation, check: func(t *testing.T, s *summary) {
			require.Contains(t, s.Properties.Locations, "west", "the concurrent change is preserved")
		}},
		{name: "summary deleted by parent", check: func(t *testing.T, s *summary) {
			require.Nil(t, s, "the summary is not recreated")
		}},
		{name: "own cascaded api version removal", only: "resource type", change: func(s *summary) {
			delete(s.Properties.ResourceTypes["testResources"].APIVersions, "2025-01-01")
		}},
		// A location entry has no content, so a replacement is indistinguishable.
		{name: "replaced entry", only: "resource type", change: replaceResourceType, conflict: true},
		{name: "replaced entry", only: "api version", conflict: true, change: func(s *summary) {
			s.Properties.ResourceTypes["testResources"].APIVersions["2025-01-01"] = datamodel.ResourceProviderSummaryPropertiesAPIVersion{
				Schema: map[string]any{"replacement": true},
			}
		}},
	}
	for _, sc := range scenarios {
		for _, tc := range deleteControllerCases()[1:] {
			if sc.only != "" && sc.only != tc.name {
				continue
			}
			t.Run(sc.name+"/"+tc.name, func(t *testing.T) {
				h := newDeleteHarness(t, tc, true)
				change := func(ctx context.Context) { require.NoError(t, h.db.Client.Delete(ctx, testSummaryID)) }
				if sc.change != nil {
					change = h.mutate(sc.change)
				}
				h.db.beforeSave = once(testSummaryID, change)

				result, err := h.run()
				s := h.readSummary()
				if sc.conflict {
					requireConflict(t, result, err)
					require.True(t, summaryHasChild(s, tc.id), "the replacement entry is kept")
					require.Empty(t, h.db.deleteETags[tc.id], "the record is not deleted")
					obj, err := h.db.Get(t.Context(), tc.id)
					require.NoError(t, err)
					require.Equal(t, h.recordETag, obj.ETag)
					return
				}
				requireSucceeded(t, result, err)
				require.False(t, summaryHasChild(s, tc.id), "the child's entry is removed")
				h.requireGone(tc.id)
				if sc.check != nil {
					sc.check(t, s)
				}
			})
		}
	}
}

func Test_ResourceProviderDelete_SummaryChangeBeforeDelete(t *testing.T) {
	changes := map[string]struct {
		change func(*summary)
		// shrink marks a removal by an in-flight child delete, which is retried.
		shrink bool
	}{
		"removed location":      {shrink: true, change: func(s *summary) { delete(s.Properties.Locations, "east") }},
		"removed resource type": {shrink: true, change: func(s *summary) { delete(s.Properties.ResourceTypes, "testResources") }},
		"removed api version": {shrink: true, change: func(s *summary) {
			delete(s.Properties.ResourceTypes["testResources"].APIVersions, "2025-01-01")
		}},
		"added location": {change: addLocation},
		"added api version": {change: func(s *summary) {
			s.Properties.ResourceTypes["testResources"].APIVersions["2026-01-01"] = datamodel.ResourceProviderSummaryPropertiesAPIVersion{}
		}},
		"replaced resource type": {change: replaceResourceType},
		"removal with addition": {change: func(s *summary) {
			delete(s.Properties.Locations, "east")
			addLocation(s)
		}},
		"identical rewrite": {change: func(*summary) {}},
	}
	for name, c := range changes {
		t.Run(name, func(t *testing.T) {
			h := newDeleteHarness(t, deleteControllerCases()[0], true)
			h.db.beforeDelete = once(testSummaryID, h.mutate(c.change))

			result, err := h.run()
			summaryDeletes := h.db.deleteETags[testSummaryID]
			if !c.shrink {
				requireConflict(t, result, err)
				require.Equal(t, []string{h.summaryETag}, summaryDeletes, "no retry over a genuine conflict")
				require.NotNil(t, h.readSummary(), "the concurrently written summary is kept")
				require.Empty(t, h.db.deleteETags[testProviderID], "the provider record is kept when its summary changed")
				return
			}
			requireSucceeded(t, result, err)
			require.Nil(t, h.readSummary())
			require.Len(t, summaryDeletes, 2, "the summary delete is retried once with the new ETag")
			require.Equal(t, h.summaryETag, summaryDeletes[0])
			require.NotEqual(t, h.summaryETag, summaryDeletes[1])
			require.Equal(t, []string{h.recordETag}, h.db.deleteETags[testProviderID], "the provider keeps one conditional delete")
		})
	}
}

// summaryHasChild reports whether the summary still has the entry for the child id.
func summaryHasChild(s *summary, id string) bool {
	if s == nil {
		return false
	}
	var ok bool
	switch id {
	case testLocationID:
		_, ok = s.Properties.Locations["east"]
	case testResourceTypeID:
		_, ok = s.Properties.ResourceTypes["testResources"]
	case testAPIVersionID:
		_, ok = s.Properties.ResourceTypes["testResources"].APIVersions["2025-01-01"]
	}
	return ok
}

func Test_SummaryEntryRemove(t *testing.T) {
	const typeID = testProviderID + "/resourceTypes/testResources"
	versionID := func(resourceType string) string {
		return testProviderID + "/resourceTypes/" + resourceType + "/apiVersions/2025-01-01"
	}
	tests := []struct {
		name     string
		entry    func(resources.ID) summaryEntry
		id       string
		summary  *summary
		expected *summary
	}{
		{"location", locationSummaryEntry, testProviderID + "/locations/testLocation",
			summaryOf([]string{"testLocation", "testLocation2"}, nil), summaryOf([]string{"testLocation2"}, nil)},
		{"resource type", resourceTypeSummaryEntry, typeID,
			summaryOf(nil, map[string][]string{"testResources": nil, "testResources2": nil}), summaryOf(nil, map[string][]string{"testResources2": nil})},
		{"resource type stored with different casing", resourceTypeSummaryEntry, typeID,
			summaryOf(nil, map[string][]string{"testresources": nil, "testResources2": nil}), summaryOf(nil, map[string][]string{"testResources2": nil})},
		{"api version", apiVersionSummaryEntry, versionID("testResources"),
			summaryOf(nil, map[string][]string{"testResources": {"2025-01-01"}}), summaryOf(nil, map[string][]string{"testResources": {}})},
		{"missing api version", apiVersionSummaryEntry, versionID("testResources"),
			summaryOf(nil, map[string][]string{"testResources": {"2024-01-01"}}), summaryOf(nil, map[string][]string{"testResources": {"2024-01-01"}})},
		{"api version of missing resource type", apiVersionSummaryEntry, versionID("nonExistingResources"),
			summaryOf(nil, map[string][]string{"testResources": {"2025-01-01"}}), summaryOf(nil, map[string][]string{"testResources": {"2025-01-01"}})},
		{"api version of resource type stored with different casing", apiVersionSummaryEntry, versionID("testResources"),
			summaryOf(nil, map[string][]string{"testresources": {"2025-01-01"}}), summaryOf(nil, map[string][]string{"testresources": {}})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.entry(resources.MustParse(tt.id)).remove(tt.summary)
			require.Equal(t, tt.expected, tt.summary)
		})
	}
}

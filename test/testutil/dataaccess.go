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

package testutil

import (
	"context"
	"encoding/json"

	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

// RecordingCaller is a dataaccess.Caller backed by an in-memory store that records every request.
type RecordingCaller struct {
	Store   database.Client
	Reads   []dataaccess.Read
	Saves   []dataaccess.Save
	Deletes []dataaccess.Target
	// Cleanups records field-limited cleanup inventory updates.
	Cleanups []dataaccess.CleanupInventory
}

// NewRecordingCaller returns a RecordingCaller whose store holds seed, keyed by ID.
func NewRecordingCaller(ctx context.Context, seed map[string]any) (*RecordingCaller, error) {
	c := &RecordingCaller{Store: inmemory.NewClient()}
	for id, data := range seed {
		if err := c.Store.Save(ctx, &database.Object{Metadata: database.Metadata{ID: id}, Data: data}); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// ETag returns the stored ETag for id, or "" when it is absent.
func (c *RecordingCaller) ETag(ctx context.Context, id string) string {
	obj, err := c.Store.Get(ctx, id)
	if err != nil {
		return ""
	}
	return obj.ETag
}

func (c *RecordingCaller) Get(ctx context.Context, request dataaccess.Read) (*dataaccess.Object, error) {
	c.Reads = append(c.Reads, request)
	obj, err := c.Store.Get(ctx, request.Target)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(obj.Data)
	if err != nil {
		return nil, err
	}
	return &dataaccess.Object{ID: obj.ID, ETag: obj.ETag, Data: data}, nil
}

func (c *RecordingCaller) Save(ctx context.Context, request dataaccess.Save) (*dataaccess.Object, error) {
	c.Saves = append(c.Saves, request)
	var data map[string]any
	if err := json.Unmarshal(request.Object.Data, &data); err != nil {
		return nil, err
	}
	obj := &database.Object{Metadata: database.Metadata{ID: request.Object.ID}, Data: data}
	options := []database.SaveOptions{database.WithETag(request.ETag)}
	if request.CreateOnly {
		options = []database.SaveOptions{database.WithCreateOnly()}
	}
	if err := c.Store.Save(ctx, obj, options...); err != nil {
		return nil, err
	}
	return &dataaccess.Object{ID: obj.ID, ETag: obj.ETag}, nil
}

func (c *RecordingCaller) Delete(ctx context.Context, request dataaccess.Target) error {
	c.Deletes = append(c.Deletes, request)
	return c.Store.Delete(ctx, request.Target, database.WithETag(request.ETag))
}

// UpdateCleanupInventory records request and replaces only the cleanup inventory fields in the store.
func (c *RecordingCaller) UpdateCleanupInventory(ctx context.Context, request dataaccess.CleanupInventory) (*dataaccess.Object, error) {
	c.Cleanups = append(c.Cleanups, request)
	obj, err := c.Store.Get(ctx, request.Target)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(obj.Data)
	if err != nil {
		return nil, err
	}
	var data map[string]any
	if err := json.Unmarshal(encoded, &data); err != nil {
		return nil, err
	}
	properties, _ := data["properties"].(map[string]any)
	if properties == nil {
		return nil, &database.ErrInvalid{Message: "resource has no properties"}
	}
	status, _ := properties["status"].(map[string]any)
	if status == nil {
		status = map[string]any{}
	}
	status["outputResources"] = request.OutputResources
	status["pendingRecipeDeployments"] = request.PendingRecipeDeployments
	properties["status"] = status
	updated := &database.Object{Metadata: database.Metadata{ID: request.Target}, Data: data}
	if err := c.Store.Save(ctx, updated, database.WithETag(request.ETag)); err != nil {
		return nil, err
	}
	return &dataaccess.Object{ID: updated.ID, ETag: updated.ETag}, nil
}

// HeldOperation returns a fixed held operation for action on resourceID.
func HeldOperation(resourceID, action string) dataaccess.Operation {
	return dataaccess.Operation{
		Envelope: execution.Envelope{RecordID: "record", OperationID: "operation"},
		Attempt:  execution.Attempt{ID: "attempt", Generation: 1},
		Work:     execution.RoutedWork{ResourceID: resourceID, Action: action},
	}
}

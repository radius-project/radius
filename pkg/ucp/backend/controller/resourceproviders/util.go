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
	"strings"
	"sync"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// summaryNotFoundPolicy describes the policy to follow in updateSummaryWithETag
// when the summary resource is not found.
type summaryNotFoundPolicy string

const (
	summaryNotFoundFail   summaryNotFoundPolicy = "fail"
	summaryNotFoundCreate summaryNotFoundPolicy = "create"
	summaryNotFoundIgnore summaryNotFoundPolicy = "ignore"
)

// resolveResourceTypeKey returns the key under which name's entry is (or should be) stored in resourceTypes.
//
// Resource type names are case-insensitive. If an entry already exists under a different casing of
// name, that existing key is returned so callers never create a second entry that differs only by
// case. Otherwise name itself is returned.
func resolveResourceTypeKey(resourceTypes map[string]datamodel.ResourceProviderSummaryPropertiesResourceType, name string) string {
	if _, ok := resourceTypes[name]; ok {
		return name
	}

	for key := range resourceTypes {
		if strings.EqualFold(key, name) {
			return key
		}
	}

	return name
}

// resourceProviderSummaryIDFromRequest returns the resource provider summary ID from the resource
// id in the request. Returns the request resource ID, the summary ID, and an error.
//
// This function handles cases where the resource ID is a resource provider ID or one of the child-types
// like a location.
func resourceProviderSummaryIDFromRequest(request *ctrl.Request) (resources.ID, resources.ID, error) {
	id, err := resources.ParseResource(request.ResourceID)
	if err != nil {
		return resources.ID{}, resources.ID{}, err
	}

	// We need to find the first type segment of the ID. It should match the resource provider type.
	if !strings.EqualFold(id.TypeSegments()[0].Type, datamodel.ResourceProviderResourceType) {
		return resources.ID{}, resources.ID{}, fmt.Errorf("expected resource provider id or an id for a child-type of resource provider, got %q", id)
	}

	summaryID, err := datamodel.ResourceProviderSummaryIDFromParts(id.RootScope(), id.TypeSegments()[0].Name)
	if err != nil {
		return resources.ID{}, resources.ID{}, err
	}

	return id, summaryID, nil
}

// updateResourceProviderSummaryWithETag updates the summary with the provided function and saves it to the database client.
//
// All types of a namespace share one summary, so a save that loses a race with another writer, such as UCP startup or
// the registration of a sibling type, reads the summary and runs update again.
func updateResourceProviderSummaryWithETag(ctx context.Context, client database.Client, summaryID resources.ID, policy summaryNotFoundPolicy, update func(summary *datamodel.ResourceProviderSummary) error) error {
	for attempt := 0; attempt < maxSummaryAttempts; attempt++ {
		err := tryUpdateResourceProviderSummary(ctx, client, summaryID, policy, update)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return err
		}
	}

	return fmt.Errorf("summary %s kept changing during update: %w", summaryID, &database.ErrConcurrency{})
}

func tryUpdateResourceProviderSummary(ctx context.Context, client database.Client, summaryID resources.ID, policy summaryNotFoundPolicy, update func(summary *datamodel.ResourceProviderSummary) error) error {
	// There are a few cases here:
	// 1. The summary does not exist and we are allowed to create it (in the resource provider).
	// 2. The summary does not exist and we are not allowed to create it (in the child-types of resource provider).
	// 3. Any other error case.
	summary := &datamodel.ResourceProviderSummary{}

	obj, err := client.Get(ctx, summaryID.String())
	if errors.Is(err, &database.ErrNotFound{}) && policy == summaryNotFoundCreate {
		// This is fine. We will create a new summary.
		summary.ID = summaryID.String()
		summary.Name = summaryID.Name()
		summary.Type = summaryID.Type()

		obj = &database.Object{
			ID: summary.ID,
		}
	} else if errors.Is(err, &database.ErrNotFound{}) && policy == summaryNotFoundIgnore {
		return nil
	} else if errors.Is(err, &database.ErrNotFound{}) {
		return err
	} else if err != nil {
		return err
	} else {
		err = obj.As(summary)
		if err != nil {
			return err
		}
	}

	// At this point obj and summary should both be populated - run the provided
	// function to update it.
	err = update(summary)
	if err != nil {
		return err
	}

	// Now we can save, unless another writer changed or created the summary since we read it.
	var option database.SaveOptions = database.WithCreateOnly()
	if obj.ETag != "" {
		option = database.WithETag(obj.ETag)
	}

	obj.Data = summary
	err = client.Save(ctx, obj, option)
	if err != nil {
		return err
	}

	logger := ucplog.FromContextOrDiscard(ctx)
	logger.Info("Updated resource provider summary", "id", summaryID.String(), "data", summary)

	return nil
}

// readDeleteETag returns the ETag of the record a delete operation targets.
// Delete controllers read it before any side effect so their final delete
// removes only the incarnation they started on. An empty ETag means the
// record no longer exists.
func readDeleteETag(ctx context.Context, client database.Client, id string) (string, error) {
	obj, err := client.Get(ctx, id)
	if errors.Is(err, &database.ErrNotFound{}) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return obj.ETag, nil
}

// deleteOwnership is embedded in the resource provider delete controllers.
// It implements ctrl.OwnershipChecker for operations whose conditional
// delete found a changed record. The record may be a replacement, and it
// stores no owning operation, so the controller remembers those operations
// and the worker leaves the record's provisioning state alone for them.
// Controllers are shared across operations, so the set is keyed by
// operation ID and each entry is consumed by the ownership check.
type deleteOwnership struct {
	superseded sync.Map
}

// OwnsResource reports false for an operation whose conditional delete
// conflicted, and true otherwise.
func (o *deleteOwnership) OwnsResource(_ *database.Object, request *ctrl.Request) (bool, error) {
	_, superseded := o.superseded.LoadAndDelete(request.OperationID)
	return !superseded, nil
}

// requireRecordUnchanged fails the operation as a conflict, like
// deleteRecordWithETag, if the request's record no longer has etag: a PUT
// replaced or created it after the delete started, and the summary metadata
// now describes that record. A record that is gone, or never existed (an
// empty etag), leaves nothing for the summary to describe.
func requireRecordUnchanged(ctx context.Context, client database.Client, owners *deleteOwnership, request *ctrl.Request, etag string) (ctrl.Result, error) {
	current, err := readDeleteETag(ctx, client, request.ResourceID)
	if err != nil {
		return ctrl.Result{}, err
	} else if current == "" || current == etag {
		return ctrl.Result{}, nil
	}

	owners.superseded.Store(request.OperationID, struct{}{})
	return conflictResult(request.ResourceID, fmt.Sprintf("%s changed during delete; nothing was deleted", request.ResourceID)), nil
}

// deleteRecordWithETag makes exactly one conditional delete of the request's
// record. A record that changed after etag was read fails the operation as a
// conflict without requeueing, because a retry would read and delete the
// replacement, and owners records that the operation no longer owns it. A
// record that is already gone completes the delete.
func deleteRecordWithETag(ctx context.Context, client database.Client, owners *deleteOwnership, request *ctrl.Request, etag string) (ctrl.Result, error) {
	if etag == "" {
		return ctrl.Result{}, nil
	}
	id := request.ResourceID
	err := client.Delete(ctx, id, database.WithETag(etag))
	switch {
	case err == nil, errors.Is(err, &database.ErrNotFound{}):
		return ctrl.Result{}, nil
	case errors.Is(err, &database.ErrConcurrency{}):
		owners.superseded.Store(request.OperationID, struct{}{})
		return conflictResult(id, fmt.Sprintf("%s changed during delete; nothing was deleted", id)), nil
	default:
		return ctrl.Result{}, err
	}
}

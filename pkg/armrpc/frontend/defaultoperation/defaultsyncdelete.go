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

package defaultoperation

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/components/database"
)

// DefaultSyncDelete is the controller implementation to delete resource synchronously.
type DefaultSyncDelete[P interface {
	*T
	v1.ResourceDataModel
}, T any] struct {
	ctrl.Operation[P, T]
}

// NewDefaultSyncDelete creates a new DefaultSyncDelete.
func NewDefaultSyncDelete[P interface {
	*T
	v1.ResourceDataModel
}, T any](opts ctrl.Options, resourceOpts ctrl.ResourceOptions[T]) (ctrl.Controller, error) {
	return &DefaultSyncDelete[P, T]{ctrl.NewOperation[P](opts, resourceOpts)}, nil
}

// Run executes synchronous deletion operation. It retrieves the resource from the store, runs custom delete filters,
// and then deletes that exact incarnation (conditioned on its ETag) from the data store. A concurrent change returns
// 409 Conflict with nothing written. If the resource is not found, a No Content response is returned.
// If an error occurs during the delete, an error is returned.
func (e *DefaultSyncDelete[P, T]) Run(ctx context.Context, w http.ResponseWriter, req *http.Request) (rest.Response, error) {
	serviceCtx := v1.ARMRequestContextFromContext(ctx)

	old, etag, err := e.GetResource(ctx, serviceCtx.ResourceID)
	if err != nil {
		return nil, err
	}

	if old == nil {
		return rest.NewNoContentResponse(), nil
	}

	if r, err := e.PrepareResource(ctx, req, nil, old, etag); r != nil || err != nil {
		return r, err
	}

	for _, filter := range e.DeleteFilters() {
		if resp, err := filter(ctx, old, e.Options()); resp != nil || err != nil {
			return resp, err
		}
	}

	// Delete only the incarnation that was read and checked; a concurrent change writes nothing.
	if err := e.DatabaseClient().Delete(ctx, serviceCtx.ResourceID.String(), database.WithETag(etag)); err != nil {
		if errors.Is(&database.ErrNotFound{ID: serviceCtx.ResourceID.String()}, err) {
			return rest.NewNoContentResponse(), nil
		}
		if errors.Is(err, &database.ErrConcurrency{}) {
			return rest.NewConflictResponse(fmt.Sprintf("resource %s was modified concurrently; retry the delete", serviceCtx.ResourceID.String())), nil
		}
		return nil, err
	}

	return rest.NewOKResponse(nil), nil
}

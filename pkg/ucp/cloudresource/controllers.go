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

package cloudresource

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Controller serves one of a plane's resource routes with an Engine.
type Controller struct {
	run func(ctx context.Context, req *http.Request) (armrpc_rest.Response, error)
}

var _ armrpc_controller.Controller = (*Controller)(nil)

// Run serves the request.
func (c *Controller) Run(ctx context.Context, w http.ResponseWriter, req *http.Request) (armrpc_rest.Response, error) {
	return c.run(ctx, req)
}

// NewPutController creates the controller of PUT {scope}/providers/{type}/{alias}.
func NewPutController(opts armrpc_controller.Options, plane *Plane) (armrpc_controller.Controller, error) {
	e := NewEngine(plane, opts.DatabaseClient, opts.StatusManager, opts.PathBase)
	return &Controller{run: e.Put}, nil
}

// NewGetController creates the controller of GET {scope}/providers/{type}/{alias}.
func NewGetController(opts armrpc_controller.Options, plane *Plane) (armrpc_controller.Controller, error) {
	e := NewEngine(plane, opts.DatabaseClient, opts.StatusManager, opts.PathBase)
	return &Controller{run: e.Get}, nil
}

// NewDeleteController creates the controller of DELETE {scope}/providers/{type}/{alias}.
func NewDeleteController(opts armrpc_controller.Options, plane *Plane) (armrpc_controller.Controller, error) {
	e := NewEngine(plane, opts.DatabaseClient, opts.StatusManager, opts.PathBase)
	return &Controller{run: e.Delete}, nil
}

// NewGetWithPostController creates the controller of POST {scope}/providers/{type}/:get.
func NewGetWithPostController(opts armrpc_controller.Options, plane *Plane) (armrpc_controller.Controller, error) {
	e := NewEngine(plane, opts.DatabaseClient, opts.StatusManager, opts.PathBase)
	return &Controller{run: e.GetWithPost}, nil
}

// NewListController creates the controller of GET {scope}/providers/{type}.
func NewListController(opts armrpc_controller.Options, plane *Plane) (armrpc_controller.Controller, error) {
	e := NewEngine(plane, opts.DatabaseClient, opts.StatusManager, opts.PathBase)
	return &Controller{run: e.List}, nil
}

// NewOperationStatusController creates the controller of
// GET {scope}/providers/{namespace}/locations/{location}/operationStatuses/{operationId}. UCP owns every operation of
// the plane's resources, so the status is in UCP's data store. An operation that is not there returns 404.
func NewOperationStatusController(opts armrpc_controller.Options) (armrpc_controller.Controller, error) {
	return &Controller{run: func(ctx context.Context, req *http.Request) (armrpc_rest.Response, error) {
		id := v1.ARMRequestContextFromContext(ctx).ResourceID
		status, err := operationStatus(ctx, opts, id)
		if err != nil || status == nil {
			return notFoundOr(id, err)
		}
		if !status.Status.IsTerminal() {
			// A client polls again after Retry-After. Without it, an SDK poller waits its own default, 30 seconds.
			return armrpc_rest.NewOKResponseWithHeaders(status.AsyncOperationStatus, map[string]string{
				"Retry-After": strconv.Itoa(int(RetryAfter.Seconds())),
			}), nil
		}
		return armrpc_rest.NewOKResponse(status.AsyncOperationStatus), nil
	}}, nil
}

// NewOperationResultController creates the controller of
// GET {scope}/providers/{namespace}/locations/{location}/operationResults/{operationId}: 202 while the operation is in
// progress, and 204 when it finished.
func NewOperationResultController(opts armrpc_controller.Options) (armrpc_controller.Controller, error) {
	return &Controller{run: func(ctx context.Context, req *http.Request) (armrpc_rest.Response, error) {
		id := v1.ARMRequestContextFromContext(ctx).ResourceID
		status, err := operationStatus(ctx, opts, id)
		if err != nil || status == nil {
			return notFoundOr(id, err)
		}
		if !status.Status.IsTerminal() {
			return armrpc_rest.NewAsyncOperationResultResponse(map[string]string{
				"Location":    req.URL.String(),
				"Retry-After": strconv.Itoa(int(RetryAfter.Seconds())),
			}), nil
		}
		return armrpc_rest.NewNoContentResponse(), nil
	}}, nil
}

// operationStatus reads the status of the operation whose operationStatuses or operationResults ID is id. It returns
// nil when there is no such operation.
func operationStatus(ctx context.Context, opts armrpc_controller.Options, id resources.ID) (*statusmanager.Status, error) {
	operationID, err := uuid.Parse(id.Name())
	if err != nil {
		return nil, nil
	}
	if opts.StatusManager == nil {
		return nil, errors.New("async operations are not available: the status manager is not configured")
	}
	status, err := opts.StatusManager.Get(ctx, id, operationID)
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return status, nil
}

func notFoundOr(id resources.ID, err error) (armrpc_rest.Response, error) {
	if err != nil {
		return nil, err
	}
	return armrpc_rest.NewNotFoundResponse(id), nil
}

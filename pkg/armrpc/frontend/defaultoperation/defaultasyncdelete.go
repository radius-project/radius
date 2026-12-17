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
	"net/http"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/rest"
)

// DefaultAsyncDelete is the controller implementation to delete async resource.
type DefaultAsyncDelete[P interface {
	*T
	v1.ResourceDataModel
}, T any] struct {
	ctrl.Operation[P, T]
}

// NewDefaultAsyncDelete creates a new DefaultAsyncDelete.
func NewDefaultAsyncDelete[P interface {
	*T
	v1.ResourceDataModel
}, T any](opts ctrl.Options, resourceOpts ctrl.ResourceOptions[T]) (ctrl.Controller, error) {
	return &DefaultAsyncDelete[P, T]{ctrl.NewOperation[P](opts, resourceOpts)}, nil
}

// Run executes asynchronous delete operation by validating the request, executing custom delete filters, and starting async job, and returns an async response.
// When the "force" query parameter is set to "true", the provisioning state check is skipped,
// allowing deletion of resources stuck in non-terminal states (e.g., "Updating"), and the backend
// controller receives Request.Force.
func (e *DefaultAsyncDelete[P, T]) Run(ctx context.Context, w http.ResponseWriter, req *http.Request) (rest.Response, error) {
	serviceCtx := v1.ARMRequestContextFromContext(ctx)
	old, etag, err := e.GetResource(ctx, serviceCtx.ResourceID)
	if err != nil {
		return nil, err
	}

	if old == nil {
		return rest.NewNoContentResponse(), nil
	}

	force := req.URL.Query().Get("force") == "true"
	if force {
		// When force-deleting, skip the provisioning state check but still validate the ETag.
		if err := ctrl.ValidateETag(*serviceCtx, etag); err != nil {
			return rest.NewPreconditionFailedResponse(serviceCtx.ResourceID.String(), err.Error()), nil
		}
	} else {
		if r, err := e.PrepareResource(ctx, req, nil, old, etag); r != nil || err != nil {
			return r, err
		}
	}

	for _, filter := range e.DeleteFilters() {
		if resp, err := filter(ctx, old, e.Options()); resp != nil || err != nil {
			return resp, err
		}
	}
	P(old).GetBaseResource().DeletionRequested = true

	if r, err := e.PrepareAsyncDeleteOperation(ctx, old, e.AsyncOperationTimeout(), &etag, force); r != nil || err != nil {
		return r, err
	}

	return e.ConstructAsyncResponse(ctx, req.Method, etag, old)
}

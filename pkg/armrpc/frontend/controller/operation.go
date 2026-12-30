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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	sm "github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	// defaultAsyncPutTimeout is the default timeout duration of async put operation.
	defaultAsyncPutTimeout = time.Duration(2) * time.Minute

	// rollbackTimeout bounds the rollback of a resource whose async operation couldn't be queued.
	rollbackTimeout = 30 * time.Second
)

// Operation is the base operation controller.
type Operation[P interface {
	*T
	v1.ResourceDataModel
}, T any] struct {
	options Options

	resourceOptions ResourceOptions[T]
}

// NewOperation creates BaseController instance.
func NewOperation[P interface {
	*T
	v1.ResourceDataModel
}, T any](options Options, resourceOptions ResourceOptions[T]) Operation[P, T] {
	return Operation[P, T]{options, resourceOptions}
}

// Options gets the options for this controller.
func (b *Operation[P, T]) Options() *Options {
	return &b.options
}

// DatabaseClient gets database client for this controller.
func (b *Operation[P, T]) DatabaseClient() database.Client {
	return b.options.DatabaseClient
}

// ResourceType gets the resource type for this controller.
func (b *Operation[P, T]) ResourceType() string {
	return b.options.ResourceType
}

// DeploymentProcessor gets the deployment processor for this controller.
func (b *Operation[P, T]) StatusManager() sm.StatusManager {
	return b.options.StatusManager
}

// GetResourceFromRequest extracts and deserializes from HTTP request body to datamodel.
func (c *Operation[P, T]) GetResourceFromRequest(ctx context.Context, req *http.Request) (*T, error) {
	content, err := ReadJSONBody(req)
	if err != nil {
		return nil, err
	}

	serviceCtx := v1.ARMRequestContextFromContext(ctx)
	dm, err := c.resourceOptions.RequestConverter(content, serviceCtx.APIVersion)
	if err != nil {
		return nil, err
	}
	return dm, nil
}

// GetResource is the helper to get the resource via database client.
func (c *Operation[P, T]) GetResource(ctx context.Context, id resources.ID) (out *T, etag string, err error) {
	etag = ""
	out = new(T)
	var res *database.Object
	if res, err = c.DatabaseClient().Get(ctx, id.String()); err == nil {
		if err = res.As(out); err == nil {
			etag = res.ETag
			return
		}
	}

	out = nil
	if errors.Is(&database.ErrNotFound{ID: id.String()}, err) {
		err = nil
	}
	return
}

// SaveResource is the helper to save the resource via database client.
func (c *Operation[P, T]) SaveResource(ctx context.Context, id string, in *T, etag string) (string, error) {
	var option database.SaveOptions = database.WithETag(etag)
	// Callers pass the etag GetResource returned, so an empty etag means the target
	// was read as absent. Record-bound stores reject unconditional upserts.
	if _, bound := dataaccess.OperationFromContext(ctx); bound && etag == "" {
		option = database.WithCreateOnly()
	}
	return c.saveResource(ctx, id, in, option)
}

func (c *Operation[P, T]) saveResource(ctx context.Context, id string, in *T, option database.SaveOptions) (string, error) {
	nr := &database.Object{
		ID:   id,
		Data: in,
	}
	err := c.DatabaseClient().Save(ctx, nr, option)
	if err != nil {
		return "", err
	}
	return nr.ETag, nil
}

// PrepareResource validates incoming request and populate the metadata to new resource.
func (c *Operation[P, T]) PrepareResource(ctx context.Context, req *http.Request, newResource *T, oldResource *T, etag string) (rest.Response, error) {
	serviceCtx := v1.ARMRequestContextFromContext(ctx)

	if req.Method == http.MethodPatch && oldResource == nil {
		return rest.NewNotFoundResponse(serviceCtx.ResourceID), nil
	}

	if err := ValidateETag(*serviceCtx, etag); err != nil {
		return rest.NewPreconditionFailedResponse(serviceCtx.ResourceID.String(), err.Error()), nil
	}

	if oldResource != nil {
		state := P(oldResource).ProvisioningState()
		if !state.IsTerminal() {
			return rest.NewConflictResponse(fmt.Sprintf(InProgressStateMessageFormat, state)), nil
		}
	}

	if newResource != nil {
		var oldSystemData *v1.SystemData
		if oldResource != nil {
			oldSystemData = P(oldResource).GetSystemData()
			P(newResource).UpdateMetadata(serviceCtx, P(oldResource).GetBaseResource())
		} else {
			P(newResource).UpdateMetadata(serviceCtx, nil)
		}

		*P(newResource).GetSystemData() = v1.UpdateSystemData(oldSystemData, serviceCtx.SystemData())
	}

	return nil, nil
}

// PrepareAsyncOperation saves the initial state and queue the async operation.
func (c *Operation[P, T]) PrepareAsyncOperation(ctx context.Context, newResource *T, initialState v1.ProvisioningState, asyncTimeout time.Duration, etag *string) (rest.Response, error) {
	return c.prepareAsyncOperation(ctx, newResource, initialState, asyncTimeout, etag, false)
}

// PrepareAsyncDeleteOperation is PrepareAsyncOperation for a delete. force is passed to the backend controller as Request.Force.
func (c *Operation[P, T]) PrepareAsyncDeleteOperation(ctx context.Context, resource *T, asyncTimeout time.Duration, etag *string, force bool) (rest.Response, error) {
	return c.prepareAsyncOperation(ctx, resource, v1.ProvisioningStateAccepted, asyncTimeout, etag, force)
}

func (c *Operation[P, T]) prepareAsyncOperation(ctx context.Context, newResource *T, initialState v1.ProvisioningState, asyncTimeout time.Duration, etag *string, force bool) (rest.Response, error) {
	serviceCtx := v1.ARMRequestContextFromContext(ctx)
	held, bound := dataaccess.OperationFromContext(ctx)
	// Only enforce binds writes to held operations. DryRun issues no execution
	// records, so it keeps the direct path rather than denying every write.
	protected := c.options.Authorization.Mode == authz.ModeEnforce ||
		(c.options.DataAccess != nil && c.options.DataAccess.Mode == authz.ModeEnforce)
	if bound || protected {
		if !bound {
			return nil, &authz.DeniedError{Code: v1.CodeOperationNotAssigned, Action: serviceCtx.OperationType.String(), Target: serviceCtx.ResourceID.String()}
		}
		if c.options.DataAccess == nil {
			return nil, &authz.DeniedError{Code: v1.CodeAuthorizationUnavailable, Action: held.Work.Action, Target: held.Work.ResourceID}
		}
		// UCP binds force into the held work's input hash and copies it into
		// the queue request, so the controller's view must match what UCP
		// authorized; it can neither add nor drop force.
		if force != held.Work.Input.Force {
			return nil, &authz.DeniedError{Code: v1.CodeOperationInputMismatch, Action: held.Work.Action, Target: held.Work.ResourceID}
		}
		lifecycle, ok := c.options.DataAccess.Client.(interface {
			StartHeldAsync(context.Context, dataaccess.Object, string, time.Duration) (string, error)
		})
		if !ok {
			return nil, &authz.DeniedError{Code: v1.CodeAuthorizationUnavailable, Action: held.Work.Action, Target: held.Work.ResourceID}
		}
		P(newResource).SetProvisioningState(initialState)
		body, err := json.Marshal(newResource)
		if err != nil {
			return nil, err
		}
		saved, err := lifecycle.StartHeldAsync(ctx, dataaccess.Object{ID: serviceCtx.ResourceID.String(), Data: body}, *etag, asyncTimeout)
		*etag = saved
		return nil, err
	}

	P(newResource).SetProvisioningState(initialState)

	// PrepareResource checked If-Match and If-None-Match against the resource it read. Another request can create or
	// change the resource after that, so the save has to enforce them too.
	createOnly := serviceCtx.IfNoneMatch == "*" && *etag == ""
	var option database.SaveOptions = database.WithETag(*etag)
	if createOnly {
		option = database.WithCreateOnly()
	}
	var err error
	*etag, err = c.saveResource(ctx, serviceCtx.ResourceID.String(), newResource, option)
	// If-Match: * only requires that the resource exists, so a change to it doesn't break that condition.
	matchesVersion := serviceCtx.IfMatch != "" && serviceCtx.IfMatch != "*"
	if errors.Is(err, &database.ErrConcurrency{}) && (createOnly || matchesVersion) {
		return rest.NewPreconditionFailedResponse(serviceCtx.ResourceID.String(), "the resource was created or changed by another request"), nil
	} else if err != nil {
		return nil, err
	}

	options := sm.QueueOperationOptions{
		OperationTimeout: asyncTimeout,
		RetryAfter:       v1.DefaultRetryAfterDuration,
		Force:            force,
	}
	if c.resourceOptions.AsyncOperationRetryAfter != 0 {
		options.RetryAfter = c.resourceOptions.AsyncOperationRetryAfter
	}

	if err := c.StatusManager().QueueAsyncOperation(ctx, serviceCtx, options); err != nil {
		// Queueing often fails because the request was cancelled. Roll back anyway, or the resource keeps
		// its initial state with no operation, and every later request for it gets 409.
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		P(newResource).SetProvisioningState(v1.ProvisioningStateFailed)
		_, rbErr := c.SaveResource(rbCtx, serviceCtx.ResourceID.String(), newResource, *etag)
		if rbErr != nil {
			return nil, rbErr
		}
		return nil, err
	}

	return nil, nil
}

// ConstructSyncResponse constructs synchronous API response.
func (c *Operation[P, T]) ConstructSyncResponse(ctx context.Context, method, etag string, resource *T) (rest.Response, error) {
	serviceCtx := v1.ARMRequestContextFromContext(ctx)

	versioned, err := c.resourceOptions.ResponseConverter(resource, serviceCtx.APIVersion)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{"ETag": etag}
	return rest.NewOKResponseWithHeaders(versioned, headers), nil
}

// ConstructAsyncResponse creates an asynchronous response for a given resource, method and etag. It converts the resource
// to the appropriate version and sets the response code to either Accepted or Created depending on the method. It also sets
// the RetryAfter value if it is specified in the resourceOptions. If an error occurs, it is returned to the caller.
func (c *Operation[P, T]) ConstructAsyncResponse(ctx context.Context, method, etag string, resource *T) (rest.Response, error) {
	serviceCtx := v1.ARMRequestContextFromContext(ctx)

	versioned, err := c.resourceOptions.ResponseConverter(resource, serviceCtx.APIVersion)
	if err != nil {
		return nil, err
	}

	respCode := http.StatusAccepted
	if method == http.MethodPut || method == http.MethodPost {
		respCode = http.StatusCreated
	}

	response := rest.NewAsyncOperationResponse(versioned, serviceCtx.Location, respCode, serviceCtx.ResourceID, serviceCtx.OperationID, serviceCtx.APIVersion, "", "")
	if c.resourceOptions.AsyncOperationRetryAfter != 0 {
		response.RetryAfter = c.resourceOptions.AsyncOperationRetryAfter
	}
	return response, nil
}

// RequestConverter returns the request converter function for this controller.
func (b *Operation[P, T]) RequestConverter() v1.ConvertToDataModel[T] {
	return b.resourceOptions.RequestConverter
}

// ResponseConverter returns the response converter function for this controller.
func (b *Operation[P, T]) ResponseConverter() v1.ConvertToAPIModel[T] {
	return b.resourceOptions.ResponseConverter
}

// DeleteFilters returns the set of filters to execute on delete operations.
func (b *Operation[P, T]) DeleteFilters() []DeleteFilter[T] {
	return b.resourceOptions.DeleteFilters
}

// DeleteFilters returns the set of filters to execute on update (PUT/PATCH) operations.
func (b *Operation[P, T]) UpdateFilters() []UpdateFilter[T] {
	return b.resourceOptions.UpdateFilters
}

// AsyncOperationTimeout returns the timeput for the operation.
func (b *Operation[P, T]) AsyncOperationTimeout() time.Duration {
	if b.resourceOptions.AsyncOperationTimeout == 0 {
		return defaultAsyncPutTimeout
	}
	return b.resourceOptions.AsyncOperationTimeout
}

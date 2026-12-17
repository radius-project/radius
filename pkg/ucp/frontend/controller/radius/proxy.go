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

package radius

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/resourcegroups"
	"github.com/radius-project/radius/pkg/ucp/proxy"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/trackedresource"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	PlanesPath = "/planes"

	// ProcessOperationTimeout is the timeout for processing a tracked resource in the background.
	ProcessOperationTimeout = 12 * time.Hour

	// ProcessOperationRetryAfter is the retry interval for processing a tracked resource in the background.
	// This is used when the tracked resource is not in a terminal state.
	ProcessOperationRetryAfter = 5 * time.Second

	// EnqueueOperationRetryCount is the number of times to retry enqueueing an async operation before giving up.
	EnqueueOperationRetryCount = 10
)

type updater interface {
	Update(ctx context.Context, downstreamURL string, originalID resources.ID, version string) error
}

var _ armrpc_controller.Controller = (*ProxyController)(nil)

// ProxyController is the controller implementation to proxy requests to appropriate RP in Radius.
type ProxyController struct {
	armrpc_controller.Operation[*datamodel.RadiusPlane, datamodel.RadiusPlane]

	// defaultDownstream is the address of the dynamic resource provider to proxy requests to.
	defaultDownstream *url.URL

	// transport is the http.RoundTripper to use for proxying requests. Can be overridden for testing.
	transport http.RoundTripper

	// updater is used to process tracked resources. Can be overridden for testing.
	updater updater

	// binder binds a delegated operation to the proxied request. It is nil when component
	// authorization is off.
	binder RequestBinder

	planDeployment func(*http.Request, string) armrpc_rest.Response
}

// RequestBinder binds a delegated operation to a proxied request. It returns the request to
// forward, or a response to return to the caller without forwarding.
type RequestBinder interface {
	BindProxyRequest(req *http.Request, escapedPath string) (*http.Request, armrpc_rest.Response)
}

// ProxyOption configures a ProxyController.
type ProxyOption func(*ProxyController)

// WithRequestBinder sets the binder that runs on every proxied request before it is forwarded.
func WithRequestBinder(binder RequestBinder) ProxyOption {
	return func(p *ProxyController) {
		p.binder = binder
	}
}

// WithDeploymentPlanner enables server planning only on the non-record path.
func WithDeploymentPlanner(plan func(*http.Request, string) armrpc_rest.Response) ProxyOption {
	return func(p *ProxyController) {
		p.planDeployment = plan
	}
}

// NewProxyController creates a new ProxyPlane controller with the given options and returns it, or returns an error if the
// controller cannot be created.
func NewProxyController(opts armrpc_controller.Options, transport http.RoundTripper, defaultDownstream string, options ...ProxyOption) (armrpc_controller.Controller, error) {
	parsedDefaultDownstream, err := url.Parse(defaultDownstream)
	if err != nil {
		return nil, fmt.Errorf("failed to parse default downstream URL: %w", err)
	}

	updater := trackedresource.NewUpdater(opts.DatabaseClient, &http.Client{Transport: transport})
	controller := &ProxyController{
		Operation:         armrpc_controller.NewOperation(opts, armrpc_controller.ResourceOptions[datamodel.RadiusPlane]{}),
		transport:         transport,
		defaultDownstream: parsedDefaultDownstream,
		updater:           updater,
	}
	for _, option := range options {
		option(controller)
	}
	return controller, nil
}

// Run processes incoming HTTP requests by proxying them to a downstream resource provider or external system.
func (p *ProxyController) Run(ctx context.Context, w http.ResponseWriter, req *http.Request) (armrpc_rest.Response, error) {
	logger := ucplog.FromContextOrDiscard(ctx)

	logger.V(ucplog.LevelDebug).Info("starting proxy request")
	for key, value := range req.Header {
		logger.V(ucplog.LevelDebug).Info("incoming request header", "key", key, "value", ucplog.HeaderLogValue(key, value))
	}

	// NOTE: avoid using the request URL directly as the casing may have been normalized.
	// use the original URL instead.
	requestCtx := v1.ARMRequestContextFromContext(ctx)
	id := requestCtx.ResourceID
	relativePath := middleware.GetRelativePath(p.Options().PathBase, requestCtx.OriginalURL.Path)
	if id.IsEmpty() {
		message := "the request URL does not contain a valid resource ID"
		response := v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeInvalid, Message: message}}
		return armrpc_rest.NewBadRequestARMResponse(response), nil
	}

	apiVersion := requestCtx.APIVersion
	if apiVersion == "" {
		message := "the api-version query parameter is required"
		response := v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeInvalid, Message: message, Target: id.String()}}
		return armrpc_rest.NewBadRequestARMResponse(response), nil
	}

	downstreamURL, err := resourcegroups.ValidateDownstream(ctx, p.DatabaseClient(), id, v1.LocationGlobal, apiVersion)
	if errors.Is(err, &resourcegroups.NotFoundError{}) {
		return armrpc_rest.NewNotFoundResponseWithCause(id, err.Error()), nil
	} else if errors.Is(err, &resourcegroups.InvalidError{}) {
		response := v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeInvalid, Message: err.Error(), Target: id.String()}}
		return armrpc_rest.NewBadRequestARMResponse(response), nil
	} else if err != nil {
		return nil, fmt.Errorf("failed to validate downstream: %w", err)
	}

	if downstreamURL == nil {
		downstreamURL = p.defaultDownstream
	}

	if downstreamURL == nil {
		message := "No downstream address was configured for the resource provider, and no default downstream address was provided"
		response := v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeInvalid, Message: message, Target: id.String()}}
		return armrpc_rest.NewInternalServerErrorARMResponse(response), nil
	}

	proxyReq, err := p.PrepareProxyRequest(ctx, req, downstreamURL.String(), relativePath)
	if err != nil {
		return nil, err
	}
	if p.binder != nil {
		var response armrpc_rest.Response
		escapedPath := middleware.GetRelativePath(p.Options().PathBase, requestCtx.OriginalURL.EscapedPath())
		proxyReq, response = p.binder.BindProxyRequest(proxyReq, escapedPath)
		if response != nil {
			return response, nil
		}
	}

	if p.planDeployment != nil && req.Method == http.MethodPut && strings.EqualFold(id.Type(), "Microsoft.Resources/deployments") {
		if response := p.planDeployment(proxyReq, downstreamURL.String()); response != nil {
			return response, nil
		}
	}

	interceptor := &responseInterceptor{Inner: p.transport}
	if p.binder == nil && req.Method == http.MethodGet && len(id.TypeSegments()) > 0 && strings.EqualFold(id.TypeSegments()[0].Type, "Microsoft.Resources/deployments") {
		interceptor.Rewrite = func(response *http.Response) error {
			return expandDelegatedDeploymentOutputs(ctx, p.DatabaseClient(), response)
		}
	}
	sender := proxy.NewARMProxy(proxy.ReverseProxyOptions{RoundTripper: interceptor}, downstreamURL, nil)
	sender.ServeHTTP(w, proxyReq)

	if interceptor.Response == nil {
		logger.V(ucplog.LevelDebug).Error(err, "failed to proxy request")
		return nil, nil
	}

	// If we get here then we've successfully proxied the request. Now we interpret the response.
	logger.V(ucplog.LevelDebug).Info("finished proxy request", "http.statuscode", interceptor.Response.StatusCode)
	for key, value := range req.Header {
		logger.V(ucplog.LevelDebug).Info("outgoing response header", "key", key, "value", ucplog.HeaderLogValue(key, value))
	}

	if !p.ShouldTrackRequest(req.Method, id, interceptor.Response) {
		logger.V(ucplog.LevelDebug).Info("request does not need to be tracked")
		return nil, nil
	}

	if p.IsTerminalResponse(interceptor.Response) {
		logger.V(ucplog.LevelDebug).Info("response is terminal, updating tracked resource synchronously")
		err = p.UpdateTrackedResource(ctx, downstreamURL.String(), id, requestCtx.APIVersion)
		if errors.Is(err, &trackedresource.InProgressErr{}) {
			logger.V(ucplog.LevelDebug).Info("synchronous update failed, updating tracked resource asynchronously")
			// Continue executing
		} else if err != nil {
			// We can't return the response to the client if we failed to update the tracked resource. Instead
			// fallback to the async path.
			logger.Error(err, "failed to update tracked resource synchronously")
			// Continue executing
		} else {
			logger.V(ucplog.LevelDebug).Info("tracked resource updated synchronously")
			return nil, nil
		}
	} else {
		logger.V(ucplog.LevelDebug).Info("response is not terminal, updating tracked resource asynchronously")
	}

	// If we get here then we need to update the tracked resource, but the operation is not yet complete.
	err = p.EnqueueTrackedResourceUpdate(ctx, id, requestCtx.APIVersion)
	if err != nil {
		logger.Error(err, "failed to enqueue tracked resource update")
		return nil, nil
	}

	return nil, nil
}

// PrepareProxyRequest constructs and initializes the proxy request.
func (p *ProxyController) PrepareProxyRequest(ctx context.Context, originalReq *http.Request, downstream string, relativePath string) (*http.Request, error) {
	proxyReq := originalReq.Clone(ctx)
	requestURL, err := url.Parse(downstream)
	if err != nil {
		return nil, fmt.Errorf("failed to parse downstream URL: %w", err)
	}
	proxyReq.URL = requestURL
	proxyReq.URL.Path = relativePath
	proxyReq.URL.RawQuery = originalReq.URL.RawQuery

	refererURL := url.URL{
		Scheme:   "http",
		Host:     originalReq.Host,
		Path:     originalReq.URL.Path,
		RawQuery: originalReq.URL.RawQuery,
	}

	// As per https://github.com/golang/go/issues/28940#issuecomment-441749380, the way to check
	// for http vs https is check the TLS field
	if originalReq.TLS != nil {
		refererURL.Scheme = "https"
	}

	proxyReq.Header.Set("X-Forwarded-Proto", refererURL.Scheme)
	proxyReq.Header.Set(v1.RefererHeader, refererURL.String())

	// Clear route context, we don't want to inherit any state from Chi.
	proxyReq = proxyReq.WithContext(context.WithValue(ctx, chi.RouteCtxKey, nil))

	return proxyReq, nil
}

// ShouldTrackRequest returns true if the request should be tracked.
func (p *ProxyController) ShouldTrackRequest(httpMethod string, id resources.ID, resp *http.Response) bool {
	// Only track mutating requests.
	if !strings.EqualFold(httpMethod, http.MethodPut) && !strings.EqualFold(httpMethod, http.MethodPatch) && !strings.EqualFold(httpMethod, http.MethodDelete) {
		return false
	}

	// For now we just track top-level resources.
	if len(id.TypeSegments()) != 1 || !id.IsResource() {
		return false
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false // Not a success
	}

	return true
}

// IsTerminalResponse returns true if the response is terminal.
func (p *ProxyController) IsTerminalResponse(resp *http.Response) bool {
	return resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusAccepted
}

// UpdateTrackedResource updates the tracked resource synchronously.
func (p *ProxyController) UpdateTrackedResource(ctx context.Context, downstreamURL string, originalID resources.ID, apiVersion string) error {
	return p.updater.Update(ctx, downstreamURL, originalID, apiVersion)
}

// EnqueueTrackedResourceUpdate enqueues an async operation to update the tracked resource.
func (p *ProxyController) EnqueueTrackedResourceUpdate(ctx context.Context, id resources.ID, apiVersion string) error {
	logger := ucplog.FromContextOrDiscard(ctx)

	// We need to update the tracked resource entry in the database using optimistic concurrency. This means that we
	// need to read the existing entry, update it, and then write it back. If the write fails then we need to retry.
	//
	// This concurrency scheme ensures that the background process will "observe" the last state of the resource.
	//
	// Think of it like this, each time the resource is changing we poke the background process and say "hey, the
	// resource is changing, you should check it out". The background process then reads the resource and updates the
	// state.
	queueOperation := false
	var serviceCtx v1.ARMRequestContext
retry:
	for retryCount := 1; retryCount <= EnqueueOperationRetryCount; retryCount++ {
		// Resolve the tracking ID on every attempt, preferring an existing entry under the current (SHA-256) tracking
		// ID and falling back to a legacy (SHA-1) entry written by older versions of Radius. Resolving again after a
		// conflict follows an entry that the background migration moved to its current ID instead of recreating the
		// legacy entry. See issue #8084.
		trackingID, obj, err := trackedresource.ResolveTrackingEntry(ctx, p.DatabaseClient(), id)
		if err != nil {
			return err
		}

		// Create a serviceCtx for the operation that we're going to process on the resource.
		serviceCtx = *v1.ARMRequestContextFromContext(ctx)
		serviceCtx.ResourceID = trackingID
		serviceCtx.OperationType = v1.OperationType{Type: trackingID.Type(), Method: datamodel.OperationProcess}

		// Create the database entry for the tracked resource.
		//
		// If a non-terminal response was returned from the RP then at this instant the resource exists, even if it is
		// being deleted.
		entry := datamodel.GenericResourceFromID(id, trackingID)
		entry.Properties.APIVersion = apiVersion
		entry.Properties.OperationID = serviceCtx.OperationID.String()

		if obj != nil {
			err = obj.As(&entry)
			if err != nil {
				return err
			}
		}

		// Keep the existing provisioningState if possible. An attempt that lost a race decides again, so an operation is
		// not queued twice when the concurrent writer already queued one.
		queueOperation = entry.InternalMetadata.AsyncProvisioningState == "" || entry.InternalMetadata.AsyncProvisioningState.IsTerminal()
		if queueOperation {
			entry.InternalMetadata.AsyncProvisioningState = v1.ProvisioningStateAccepted
		}

		logger.V(ucplog.LevelDebug).Info("enqueuing tracked resource update")
		// A new entry is created only if no other writer created it since it was read, for example the migration moving
		// it to its current tracking ID.
		err = p.DatabaseClient().Save(ctx, &database.Object{ID: trackingID.String(), Data: entry}, trackedresource.SaveCondition(obj))
		if errors.Is(err, &database.ErrConcurrency{}) {
			// This means we hit a concurrency error saving the tracked resource entry. This means that the resource
			// was updated in the background. We should retry.
			logger.V(ucplog.LevelDebug).Info("enqueue tracked resource update failed due to concurrency error", "retryCount", retryCount)
			continue
		} else if err != nil {
			return err
		}

		break retry
	}

	// Only queue an operation if necessary, eg: if we changed the provisioningState.
	if !queueOperation {
		return nil
	}

	if err := p.StatusManager().QueueAsyncOperation(ctx, &serviceCtx, statusmanager.QueueOperationOptions{OperationTimeout: ProcessOperationTimeout, RetryAfter: ProcessOperationRetryAfter}); err != nil {
		return err
	}

	return nil
}

// responseInterceptor is a http.RoundTripper that records the response and error from the inner http.RoundTripper.
//
// This type is NOT thread-safe and should be created and used per-request.
type responseInterceptor struct {
	Inner   http.RoundTripper
	Rewrite func(*http.Response) error

	Response *http.Response
	Error    error
}

// RoundTrip implements http.RoundTripper by capturing the response and error.
func (i *responseInterceptor) RoundTrip(req *http.Request) (*http.Response, error) {
	i.Response, i.Error = i.Inner.RoundTrip(req)
	if i.Error == nil && i.Response != nil && i.Rewrite != nil {
		if err := i.Rewrite(i.Response); err != nil {
			i.Error = err
			return nil, err
		}
	}
	return i.Response, i.Error
}

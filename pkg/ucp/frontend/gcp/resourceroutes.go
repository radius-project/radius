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

package gcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"

	"github.com/go-chi/chi/v5"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/frontend/server"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	ucp_gcp "github.com/radius-project/radius/pkg/ucp/gcp"
	"github.com/radius-project/radius/pkg/ucp/gcp/gcpauth"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// scopePath is the scope of GCP resources: a project and a default location.
	scopePath = "/planes/gcp/{planeName}/projects/{projectId}/locations/{location}"

	resourceCollectionPath = scopePath + "/providers/{providerNamespace}/{resourceType}"
	operationResultsPath   = scopePath + "/providers/{providerNamespace}/locations/{operationLocation}/operationResults/{operationId}"
	operationStatusesPath  = scopePath + "/providers/{providerNamespace}/locations/{operationLocation}/operationStatuses/{operationId}"

	// OperationStatusResourceType and OperationResultsResourceType are the types of the GCP plane's operation status
	// and result routes.
	OperationStatusResourceType  = "System.GCP/operationStatuses"
	OperationResultsResourceType = "System.GCP/operationResults"
)

// InitializePlane creates options.GCPPlane when it isn't set yet. The server calls it before the frontend and backend
// start, so both use the same plane. Calls go to Google, or to options.Config.GCP.Endpoint, with tokens from the GCP
// credential registered with UCP, or options.Config.GCP.StaticToken for the GCP fake.
func InitializePlane(ctx context.Context, options *ucp.Options) error {
	if options.GCPPlane != nil {
		return nil
	}
	logger := ucplog.FromContextOrDiscard(ctx)
	var tokens ucp_gcp.TokenSource
	if token := options.Config.GCP.StaticToken; token != "" {
		logger.Info("The GCP plane sends a static token, for the GCP fake", "endpoint", options.Config.GCP.Endpoint)
		tokens = ucp_gcp.StaticToken(token)
	} else {
		var err error
		if tokens, err = gcpauth.NewPlaneTokenSource(options); err != nil {
			return err
		}
	}
	if options.Config.GCP.Endpoint != "" {
		logger.Info("The GCP plane calls an endpoint override instead of Google", "endpoint", options.Config.GCP.Endpoint)
	}
	plane, err := ucp_gcp.NewPlane(&ucp_gcp.Client{Tokens: tokens, Endpoint: options.Config.GCP.Endpoint}, fingerprintKeyLoader(ctx, options))
	if err != nil {
		return err
	}
	options.GCPPlane = plane
	return nil
}

// fingerprintKeyLoader returns a function that loads the HMAC key for fingerprints of write-only values once. The GCP
// plane reads the key the AWS plane reads, from the same mounted Secret; its fingerprints use their own domain.
func fingerprintKeyLoader(ctx context.Context, options *ucp.Options) func() (*cloudresource.FingerprintKey, error) {
	var once sync.Once
	var key *cloudresource.FingerprintKey
	var keyErr error
	return func() (*cloudresource.FingerprintKey, error) {
		once.Do(func() {
			path := options.Config.AWS.FingerprintKeyFile
			if path == "" {
				path = ucp_aws.DefaultFingerprintKeyFile
			}
			key, keyErr = cloudresource.LoadFingerprintKey(path)
			if keyErr != nil {
				ucplog.FromContextOrDiscard(ctx).Error(keyErr, "The fingerprint key is not available; GCP resource PUTs that set a write-only value will fail")
			}
		})
		return key, keyErr
	}
}

// resourceHandlers returns the routes that deploy GCP resources by alias: PUT, GET, and DELETE of
// {scope}/providers/{type}/{alias}, POST {scope}/providers/{type}/:get, list, and the operation status and result
// routes.
func (m *Module) resourceHandlers(ctx context.Context, baseRouter chi.Router) ([]server.HandlerOptions, error) {
	if err := InitializePlane(ctx, m.options); err != nil {
		return nil, err
	}
	plane := m.options.GCPPlane
	operationType := plane.OperationType()
	failClosed := enforceGuard(m.options.Config.Authorization.EffectiveMode())

	resourceCollectionRouter := server.NewSubrouter(baseRouter, resourceCollectionPath, failClosed)
	resource := func(method v1.OperationMethod, path string, factory func(controller.Options, *cloudresource.Plane) (controller.Controller, error)) server.HandlerOptions {
		return server.HandlerOptions{
			ParentRouter:  resourceCollectionRouter,
			Path:          path,
			Method:        method,
			OperationType: &v1.OperationType{Type: operationType, Method: method},
			ResourceType:  operationType,
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return factory(opts, plane)
			},
		}
	}
	return []server.HandlerOptions{
		resource(v1.OperationList, "", cloudresource.NewListController),
		resource(v1.OperationPut, "/{resourceName}", cloudresource.NewPutController),
		resource(v1.OperationGet, "/{resourceName}", cloudresource.NewGetController),
		resource(v1.OperationDelete, "/{resourceName}", cloudresource.NewDeleteController),
		resource(v1.OperationGetImperative, "/:get", cloudresource.NewGetWithPostController),
		{
			ParentRouter:      server.NewSubrouter(baseRouter, operationResultsPath, failClosed),
			Method:            v1.OperationGet,
			OperationType:     &v1.OperationType{Type: OperationResultsResourceType, Method: v1.OperationGet},
			ResourceType:      OperationResultsResourceType,
			ControllerFactory: cloudresource.NewOperationResultController,
		},
		{
			ParentRouter:      server.NewSubrouter(baseRouter, operationStatusesPath, failClosed),
			Method:            v1.OperationGet,
			OperationType:     &v1.OperationType{Type: OperationStatusResourceType, Method: v1.OperationGet},
			ResourceType:      OperationStatusResourceType,
			ControllerFactory: cloudresource.NewOperationStatusController,
		},
	}, nil
}

// errEnforce is why the GCP plane refuses resource requests when component authorization is enforced.
var errEnforce = errors.New("GCP resources aren't supported yet when component authorization is enforced: UCP's credential broker has no GCP issuer, so UCP can't bind GCP calls to an approved execution record")

// enforceGuard returns middleware that fails every GCP resource request closed in Enforce mode, before UCP saves a
// record or calls Google. Off and DryRun pass requests through.
func enforceGuard(mode authz.Mode) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if mode != authz.ModeEnforce {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeAuthorizationFailed, Message: errEnforce.Error()}})
		})
	}
}

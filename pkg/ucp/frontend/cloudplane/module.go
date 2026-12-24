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

// Package cloudplane is UCP's one module for every cloud a cloud provider plugin serves. It routes
// /planes/{cloud}/{planeName}/{scope}/providers/{type}/{alias} to the cloud-neutral core (pkg/ucp/cloudresource),
// whose handlers call the plugin (pkg/cloudprovider/adapter), and serves the plane's credentials. Adding a cloud adds
// a plugin and changes nothing here.
package cloudplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/frontend/server"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	"github.com/radius-project/radius/pkg/validator"
)

const (
	// OperationStatusResourceType and OperationResultsResourceType are the types of every cloud plane's operation
	// status and result routes.
	OperationStatusResourceType  = "System.Cloud/operationStatuses"
	OperationResultsResourceType = "System.Cloud/operationResults"

	// CredentialResourceType is the type of a cloud plane's credentials.
	CredentialResourceType = "System.Cloud/credentials"

	// PlaneResourceType is the type of a cloud plane.
	PlaneResourceType = "System.Cloud/planes"
)

// NewModules returns a module for each cloud plane in options.
func NewModules(options *ucp.Options) []modules.Initializer {
	out := []modules.Initializer{}
	for _, plane := range options.CloudPlanes {
		out = append(out, NewModule(options, plane))
	}
	return out
}

// NewModule creates the module of one cloud plane.
func NewModule(options *ucp.Options, plane *ucp.CloudPlane) *Module {
	m := Module{options: options, plane: plane, router: chi.NewRouter()}
	m.router.NotFound(validator.APINotFoundHandler())
	m.router.MethodNotAllowed(validator.APIMethodNotAllowedHandler())
	return &m
}

var _ modules.Initializer = &Module{}

// Module serves one cloud plane.
type Module struct {
	options *ucp.Options
	plane   *ucp.CloudPlane
	router  chi.Router
}

// PlaneType returns the plane type, such as stackit.
func (m *Module) PlaneType() string {
	return m.plane.Plane.Type
}

// scopePath returns the route of the plane's scope, such as
// /planes/stackit/{planeName}/projects/{scope0}/regions/{scope1}.
func scopePath(plane *cloudresource.Plane) string {
	path := "/planes/" + plane.Type + "/{planeName}"
	for i, segment := range plane.ScopeSegments {
		path += fmt.Sprintf("/%s/{scope%d}", segment, i)
	}
	return path
}

// Initialize registers the resource and credential routes.
func (m *Module) Initialize(ctx context.Context) (http.Handler, error) {
	baseRouter := server.NewSubrouter(m.router, m.options.Config.Server.PathBase+"/")
	plane := m.plane.Plane
	operationType := plane.OperationType()
	failClosed := enforceGuard(m.options.Config.Authorization.EffectiveMode(), plane.DisplayName)

	scope := scopePath(plane)
	resourceCollectionRouter := server.NewSubrouter(baseRouter, scope+"/providers/{providerNamespace}/{resourceType}", failClosed)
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
	secretClient, err := m.options.SecretProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}
	credentialRouter := server.NewSubrouter(baseRouter, "/planes/"+plane.Type+"/{planeName}/providers/System.Cloud/credentials/{credentialName}")
	credential := func(method v1.OperationMethod) server.HandlerOptions {
		return server.HandlerOptions{
			ParentRouter:  credentialRouter,
			Method:        method,
			OperationType: &v1.OperationType{Type: CredentialResourceType, Method: method},
			ResourceType:  CredentialResourceType,
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return &credentialController{plane: m.plane, secretClient: secretClient, method: method}, nil
			},
		}
	}

	handlerOptions := []server.HandlerOptions{
		resource(v1.OperationList, "", cloudresource.NewListController),
		resource(v1.OperationPut, "/{resourceName}", cloudresource.NewPutController),
		resource(v1.OperationGet, "/{resourceName}", cloudresource.NewGetController),
		resource(v1.OperationDelete, "/{resourceName}", cloudresource.NewDeleteController),
		resource(v1.OperationGetImperative, "/:get", cloudresource.NewGetWithPostController),
		{
			ParentRouter:      server.NewSubrouter(baseRouter, scope+"/providers/{providerNamespace}/locations/{operationLocation}/operationResults/{operationId}", failClosed),
			Method:            v1.OperationGet,
			OperationType:     &v1.OperationType{Type: OperationResultsResourceType, Method: v1.OperationGet},
			ResourceType:      OperationResultsResourceType,
			ControllerFactory: cloudresource.NewOperationResultController,
		},
		{
			ParentRouter:      server.NewSubrouter(baseRouter, scope+"/providers/{providerNamespace}/locations/{operationLocation}/operationStatuses/{operationId}", failClosed),
			Method:            v1.OperationGet,
			OperationType:     &v1.OperationType{Type: OperationStatusResourceType, Method: v1.OperationGet},
			ResourceType:      OperationStatusResourceType,
			ControllerFactory: cloudresource.NewOperationStatusController,
		},
		credential(v1.OperationGet),
		credential(v1.OperationPut),
		credential(v1.OperationDelete),
		{
			ParentRouter:  server.NewSubrouter(baseRouter, "/planes/"+plane.Type+"/{planeName}"),
			Method:        v1.OperationGet,
			OperationType: &v1.OperationType{Type: PlaneResourceType, Method: v1.OperationGet},
			ResourceType:  PlaneResourceType,
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return &planeController{plane: m.plane}, nil
			},
		},
	}

	databaseClient, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}
	ctrlOpts := controller.Options{
		Address:        m.options.Config.Server.Address(),
		DatabaseClient: databaseClient,
		PathBase:       m.options.Config.Server.PathBase,
		StatusManager:  m.options.StatusManager,
	}
	for _, h := range handlerOptions {
		if err := server.RegisterHandler(ctx, h, ctrlOpts); err != nil {
			return nil, err
		}
	}
	return m.router, nil
}

// enforceGuard returns middleware that fails every resource request closed in Enforce mode, before UCP saves a
// record or calls the plugin: UCP's credential broker has no issuer for plugin clouds yet. Off and DryRun pass
// requests through.
func enforceGuard(mode authz.Mode, cloud string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if mode != authz.ModeEnforce {
			return next
		}
		message := errors.New(cloud + " resources aren't supported yet when component authorization is enforced: UCP's credential broker has no issuer for cloud provider plugins").Error()
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeAuthorizationFailed, Message: message}})
		})
	}
}

// kindAllowed reports whether the plane accepts the credential kind.
func kindAllowed(plane *ucp.CloudPlane, kind string) bool {
	for _, k := range plane.CredentialKinds {
		if strings.EqualFold(k, kind) {
			return true
		}
	}
	return false
}

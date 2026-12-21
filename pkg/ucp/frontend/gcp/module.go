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

// Package gcp is UCP's GCP plane: plane and credential routes, and the routes that deploy GCP resources by alias
// under /planes/gcp/{planeName}/projects/{project}/locations/{location}.
package gcp

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/frontend/server"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	"github.com/radius-project/radius/pkg/validator"
)

// PlaneType is the type of the GCP plane, the first segment after /planes.
const PlaneType = "gcp"

// NewModule creates the GCP module.
func NewModule(options *ucp.Options) *Module {
	m := Module{options: options, router: chi.NewRouter()}
	m.router.NotFound(validator.APINotFoundHandler())
	m.router.MethodNotAllowed(validator.APIMethodNotAllowedHandler())
	return &m
}

var _ modules.Initializer = &Module{}

// Module serves the GCP plane.
type Module struct {
	options *ucp.Options
	router  chi.Router
}

// PlaneType returns the type of plane this module is for.
func (m *Module) PlaneType() string {
	return PlaneType
}

// Initialize registers the plane, credential, and resource routes.
func (m *Module) Initialize(ctx context.Context) (http.Handler, error) {
	baseRouter := server.NewSubrouter(m.router, m.options.Config.Server.PathBase+"/")

	handlerOptions, err := m.planeHandlers(ctx, baseRouter)
	if err != nil {
		return nil, err
	}
	resourceOptions, err := m.resourceHandlers(ctx, baseRouter)
	if err != nil {
		return nil, err
	}
	handlerOptions = append(handlerOptions, resourceOptions...)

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

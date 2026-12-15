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

package backend

import (
	"context"
	"fmt"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/worker"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/dynamicrp"
	"github.com/radius-project/radius/pkg/dynamicrp/backend/controller"
	"github.com/radius-project/radius/pkg/dynamicrp/backend/secret"
	"github.com/radius-project/radius/pkg/recipes/engine"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
)

// Service runs the backend for the dynamic-rp.
type Service struct {
	worker.Service
	options *dynamicrp.Options
	recipes engine.Engine
}

// NewService creates a new service to run the dynamic-rp backend.
func NewService(options *dynamicrp.Options) *Service {
	return &Service{
		options: options,
		Service: worker.Service{
			// Will be initialized later
		},
		recipes: nil, // Will be initialized later
	}
}

// Name returns the name of the service used for logging.
func (w *Service) Name() string {
	return "dynamic-rp async worker"
}

// Run runs the service.
func (w *Service) Run(ctx context.Context) error {
	if err := w.initialize(ctx); err != nil {
		return err
	}
	return w.Start(ctx)
}

// initialize wires the worker's stores and registers its controllers. In enforce mode the
// database client is the UCP component store and bound messages claim, update status and
// complete through the data-access client.
func (w *Service) initialize(ctx context.Context) error {
	if w.options.Config.Worker.MaxOperationConcurrency != nil {
		w.Service.Options.MaxOperationConcurrency = *w.options.Config.Worker.MaxOperationConcurrency
	}
	if w.options.Config.Worker.MaxOperationRetryCount != nil {
		w.Service.Options.MaxOperationRetryCount = *w.options.Config.Worker.MaxOperationRetryCount
	}
	if w.options.Config.Worker.DequeueInterval != nil {
		w.Service.Options.DequeueIntervalDuration = *w.options.Config.Worker.DequeueInterval
	}

	e, err := w.options.RecipeEngine()
	if err != nil {
		return err
	}

	w.recipes = e

	databaseClient, err := w.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}

	queueClient, err := w.options.QueueProvider.GetClient(ctx)
	if err != nil {
		return err
	}

	w.Service.DatabaseClient = databaseClient
	w.Service.QueueClient = queueClient
	w.Service.OperationStatusManager = w.options.StatusManager
	if w.options.DataAccessClient != nil {
		w.Service.Options.DataAccess = w.options.DataAccessClient
	}

	return w.registerControllers()
}

func (w *Service) registerControllers() error {
	kubeClient, err := w.options.KubernetesProvider.RuntimeClient()
	if err != nil {
		return fmt.Errorf("failed to get Kubernetes runtime client: %w", err)
	}

	options := ctrl.Options{
		DatabaseClient: w.Service.DatabaseClient,
		KubeClient:     kubeClient,
		DataAccess:     w.options.DataAccess,
	}

	ucp, err := v20231001preview.NewClientFactory(&aztoken.AnonymousCredential{}, sdk.NewClientOptions(w.options.UCP))
	if err != nil {
		return err
	}

	// The materializer talks back to UCP to create/delete the managed Radius.Security/secrets resources
	// that back recipe secret outputs.
	secretMaterializer := secret.NewMaterializer(sdk.NewClientOptions(w.options.UCP))

	return w.Service.Controllers().RegisterDefault(func(opts ctrl.Options) (ctrl.Controller, error) {
		return controller.NewDynamicResourceController(opts, ucp, secretMaterializer, w.recipes, w.options.Recipes.ConfigurationLoader)
	}, options)
}

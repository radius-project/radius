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

package server

import (
	"context"
	"fmt"
	"os"
	"sync"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/worker"
	"github.com/radius-project/radius/pkg/armrpc/builder"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/corerp/backend/deployment"
	"github.com/radius-project/radius/pkg/corerp/model"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/config"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// AsyncWorker is a service to run AsyncRequestProcessWorker.
type AsyncWorker struct {
	worker.Service

	options        hostoptions.HostOptions
	handlerBuilder []builder.Builder

	// dataAccess resolves the store for record-bound resource reads and writes.
	dataAccess *dataaccess.Resolver
}

// NewAsyncWorker creates new service instance to run AsyncRequestProcessWorker.
func NewAsyncWorker(options hostoptions.HostOptions, builder []builder.Builder) *AsyncWorker {
	return &AsyncWorker{
		options:        options,
		handlerBuilder: builder,
		Service:        worker.Service{
			// Will be initialized later
		},
	}
}

// Name represents the service name.
func (w *AsyncWorker) Name() string {
	return "radiusasyncworker"
}

func (w *AsyncWorker) init(ctx context.Context) error {
	workerOptions := worker.Options{}
	if w.options.Config.WorkerServer != nil {
		if w.options.Config.WorkerServer.MaxOperationConcurrency != nil {
			workerOptions.MaxOperationConcurrency = *w.options.Config.WorkerServer.MaxOperationConcurrency
		}
		if w.options.Config.WorkerServer.MaxOperationRetryCount != nil {
			workerOptions.MaxOperationRetryCount = *w.options.Config.WorkerServer.MaxOperationRetryCount
		}
		if w.options.Config.WorkerServer.DequeueInterval != nil {
			workerOptions.DequeueIntervalDuration = *w.options.Config.WorkerServer.DequeueInterval
		}
	}

	cfg := w.options.Config
	// In enforce mode the worker never opens the database; it consumes its own queue for
	// the bound claim path and enqueues nothing directly.
	databaseClient, _, err := config.NewProviderDatabase(ctx, &cfg.UCP, cfg.Authorization, cfg.DatabaseProvider)
	if err != nil {
		return err
	}

	queueClient, err := queueprovider.New(cfg.QueueProvider).GetClient(ctx)
	if err != nil {
		return err
	}
	producer := queueClient
	if cfg.Authorization.EffectiveMode() == authz.ModeEnforce {
		producer = config.NewProviderProducerQueue()
	}

	// In enforce, record-bound persistence and queued work go through
	// UCP data access only.
	resolver, client, err := newDataAccessResolver(w.options.Config, databaseClient)
	if err != nil {
		return err
	}
	w.dataAccess = resolver
	if client != nil {
		workerOptions.DataAccess = client
	}

	statusManager := statusmanager.New(databaseClient, producer, cfg.Env.RoleLocation)

	w.Service = worker.Service{
		DatabaseClient:         databaseClient,
		OperationStatusManager: statusManager,
		Options:                workerOptions,
		QueueClient:            queueClient,
	}

	return nil
}

// Run starts the service and worker.
func (w *AsyncWorker) Run(ctx context.Context) error {
	k8s, err := kubeutil.NewClients(w.options.K8sConfig)
	if err != nil {
		return fmt.Errorf("failed to initialize kubernetes clients: %w", err)
	}

	// Resolve the deployment target (the Kubernetes clients and application model
	// used to apply application output resources) lazily, on the first deployment
	// operation rather than at startup. This keeps applications-rp startup
	// independent of the external target cluster: when RADIUS_TARGET_KUBECONFIG is
	// set, the injected kubeconfig is read and the target clients/model are built
	// on first use, not when the worker starts (so a not-yet-mounted or
	// unreachable target only fails a deployment, never startup). The result is
	// cached after the first success; a failed resolution is retried on the next
	// operation, since the injected kubeconfig is mounted and refreshed out of
	// band. When RADIUS_TARGET_KUBECONFIG is unset the target is the control-plane
	// cluster and resolution cannot fail.
	var (
		targetMu      sync.Mutex
		targetModel   model.ApplicationModel
		targetClients *kubeutil.Clients
		targetReady   bool
	)
	resolveTarget := func(ctx context.Context) (model.ApplicationModel, *kubeutil.Clients, error) {
		targetMu.Lock()
		defer targetMu.Unlock()

		if targetReady {
			return targetModel, targetClients, nil
		}

		clients, err := w.deploymentTargetClients(ctx, k8s)
		if err != nil {
			return model.ApplicationModel{}, nil, err
		}

		appModel, err := model.NewApplicationModel(w.options.Arm, clients.RuntimeClient, clients.ClientSet, clients.DiscoveryClient, clients.DynamicClient)
		if err != nil {
			return model.ApplicationModel{}, nil, fmt.Errorf("failed to initialize application model: %w", err)
		}

		targetModel, targetClients, targetReady = appModel, clients, true
		return targetModel, targetClients, nil
	}

	err = w.init(ctx)
	if err != nil {
		return fmt.Errorf("failed to initialize async worker: %w", err)
	}

	for _, b := range w.handlerBuilder {
		opts := ctrl.Options{
			DatabaseClient: w.DatabaseClient,
			DataAccess:     w.dataAccess,
			KubeClient:     k8s.RuntimeClient,
			GetDeploymentProcessor: func() deployment.DeploymentProcessor {
				appModel, clients, err := resolveTarget(ctx)
				if err != nil {
					// Surface the resolution error to the operation rather than
					// silently deploying to the control-plane cluster.
					return deployment.NewFailedDeploymentProcessor(err)
				}
				return deployment.NewDeploymentProcessor(appModel, w.dataAccess, clients.RuntimeClient, clients.ClientSet, k8s.RuntimeClient, w.options.Config.Authorization)
			},
		}

		err := b.ApplyAsyncHandler(ctx, w.Controllers(), opts)
		if err != nil {
			panic(err)
		}
	}

	return w.Start(ctx)
}

// deploymentTargetClients returns the Kubernetes clients that application output
// resources should be deployed with. It returns the control-plane clients
// unchanged unless RADIUS_TARGET_KUBECONFIG is set, in which case it builds
// clients for the external cluster named by that kubeconfig. The injected
// kubeconfig is owned and refreshed out of band (by the workflow that mounts it);
// Radius reads it fresh on startup and never persists it.
func (w *AsyncWorker) deploymentTargetClients(ctx context.Context, controlPlane *kubeutil.Clients) (*kubeutil.Clients, error) {
	targetKubeconfigPath := os.Getenv(kubeutil.TargetKubeconfigEnvVar)
	if targetKubeconfigPath == "" {
		return controlPlane, nil
	}

	logger := ucplog.FromContextOrDiscard(ctx)
	logger.Info("Deploying application output resources to external target cluster",
		"kubeconfig", targetKubeconfigPath, "envVar", kubeutil.TargetKubeconfigEnvVar)

	targetConfig, err := kubeutil.NewClientConfigForTargetCluster(targetKubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load target kubeconfig from %s=%q: %w", kubeutil.TargetKubeconfigEnvVar, targetKubeconfigPath, err)
	}

	targetClients, err := kubeutil.NewClients(targetConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize target cluster kubernetes clients: %w", err)
	}

	return targetClients, nil
}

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

package ucp

import (
	"context"
	"fmt"
	"github.com/radius-project/radius/pkg/cloudprovider/protocol"

	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/components/secret/secretprovider"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	ucpconfig "github.com/radius-project/radius/pkg/ucp/config"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/radius-project/radius/pkg/validator"
	"github.com/radius-project/radius/swagger"
	kube_rest "k8s.io/client-go/rest"
)

// Options holds the configuration options and shared services for the UCP server.
//
// For testability, all fields on this struct MUST be constructed from the NewOptions function without any
// additional initialization required.
type Options struct {
	// AWSClients are the AWS clients that the AWS plane's frontend and backend share. NewOptions leaves them unset, and
	// server.NewServer creates the ones that are still unset before the frontend and backend start. Tests set them
	// first to use mocks.
	AWSClients ucp_aws.Clients

	// AWSPlaneIssuer is the credential broker for the AWS plane's clients in Enforce. The frontend sets it when it
	// builds the broker; until then brokered AWS-plane calls fail.
	AWSPlaneIssuer *DeferredAWSPlaneIssuer

	// CloudPlanes are the planes of the cloud provider plugins UCP serves, which the frontend and backend share.
	// NewOptions leaves them unset, and server.NewServer connects to the plugins Config.CloudProviders lists before
	// the frontend and backend start. Tests set them first to use an in-process plugin.
	CloudPlanes []*CloudPlane

	// Config is the configuration for the server.
	Config *Config

	// DatabaseProvider provides access to the database used for resource data.
	DatabaseProvider *databaseprovider.DatabaseProvider

	// Modules is the list of modules to initialize. This will default to nil (implying the default set), and
	// can be overridden by tests.
	Modules []modules.Initializer

	// QueueProvider provides access to the message queue client.
	QueueProvider *queueprovider.QueueProvider

	// SecretProvider provides access to secret store used for secret data.
	SecretProvider *secretprovider.SecretProvider

	// SpecLoader is the loader for the OpenAPI spec.
	SpecLoader *validator.Loader

	// StatusManager implements operations on async operation statuses.
	StatusManager statusmanager.StatusManager

	// UCP is the connection to UCP
	UCP sdk.Connection

	// UserAuthorization is nil unless the policy runtime is configured.
	// Its State/Ready methods distinguish unconfigured from unavailable policy.
	UserAuthorization *authorization.PolicyRuntime

	// Execution serves the execution APIs and binds routed operations. It is nil when
	// component authorization is off.
	Execution *execution.Runtime

	// Controller holds the controller execution authority. It is nil, and
	// controller execution unavailable, when authorization is off or the host
	// cannot be built.
	Controller *execution.ControllerHost
}

// NewOptions creates a new Options instance from the given configuration.
func NewOptions(ctx context.Context, config *Config) (*Options, error) {
	var err error
	options := Options{
		Config: config,

		Modules: nil, // Default to nil, which implies the default set of modules.

		AWSPlaneIssuer: &DeferredAWSPlaneIssuer{},

		DatabaseProvider: databaseprovider.FromOptions(config.Database),
		QueueProvider:    queueprovider.New(config.Queue),
		SecretProvider:   secretprovider.NewSecretProvider(config.Secrets)}

	databaseClient, err := options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}

	if config.UserAuthorization.Enabled {
		catalog, err := authorization.NewCatalog(nil)
		if err != nil {
			return nil, fmt.Errorf("create user authorization catalog: %w", err)
		}
		store, err := authorization.NewPolicyStore(databaseClient, catalog, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("create user authorization store: %w", err)
		}
		options.UserAuthorization, err = authorization.NewPolicyRuntime(store, nil)
		if err != nil {
			return nil, fmt.Errorf("create user authorization runtime: %w", err)
		}
	}

	// The runtime is built before the fence, while UCP's connection is not yet
	// set, so its Azure metadata lookup is bound after the connection below.
	azure := newAzureMetadata(config)
	var lookup execution.AzureMetadata
	if azure != nil {
		lookup = azure
	}
	// The controller host is built first, on the same gated execution database, so the runtime
	// binds controller deployment PUTs against the same live source verifier that issues their
	// records. Without a host, controller source records stay disabled.
	controller := func(db database.Client) ControllerSource {
		options.Controller = newControllerHost(ctx, config, db, controlPlaneRESTConfig, lookup, options.UserAuthorization)
		return controllerSource(options.Controller)
	}
	options.Execution, err = newExecutionServices(ctx, config, databaseClient, options.UserAuthorization, lookup, controller, openActivationGate)
	if err != nil {
		return nil, err
	}
	if options.Execution != nil {
		if _, err := LoadExecutionSlotKey(config.ExecutionSlotKeyFile); err != nil {
			ucplog.FromContextOrDiscard(ctx).Error(err, "The execution slot key is not available; runtime slots that read secret outputs will be denied",
				"secret", ExecutionSlotKeySecretName)
		}
	}
	if err := PublishExecutionModeFence(ctx, config, databaseClient); err != nil {
		return nil, err
	}

	queueClient, err := options.QueueProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}

	options.StatusManager = statusmanager.New(databaseClient, queueClient, config.Environment.RoleLocation)
	if err := installOutputDeletes(&options, databaseClient); err != nil {
		return nil, err
	}

	options.SpecLoader, err = validator.LoadSpec(ctx, "ucp", swagger.SpecFilesUCP, []string{config.Server.PathBase}, "")
	if err != nil {
		return nil, err
	}

	var cfg *kube_rest.Config
	if config.UCP.Kind == ucpconfig.UCPConnectionKindKubernetes {
		cfg, err = kubeutil.NewClientConfig(&kubeutil.ConfigOptions{
			// TODO: Allow to use custom context via configuration. - https://github.com/radius-project/radius/issues/5433
			ContextName: "",
			QPS:         kubeutil.DefaultServerQPS,
			Burst:       kubeutil.DefaultServerBurst,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to get kubernetes config: %w", err)
		}
	}

	options.UCP, err = ucpconfig.NewConnectionFromUCPConfig(&config.UCP, cfg, config.Authorization)
	if err != nil {
		return nil, err
	}

	if azure != nil {
		if err := azure.bind(options.SecretProvider, options.UCP); err != nil {
			return nil, err
		}
	}

	return &options, nil
}

// CloudPlane is the plane of a cloud provider plugin: the plane UCP's cloud-neutral core serves, and what the plugin
// described about the cloud.
type CloudPlane struct {
	Plane *cloudresource.Plane

	// CredentialKinds are the credential kinds the plugin accepts.
	CredentialKinds []string

	// ConsoleURL is the plugin's template of a link to a resource in the cloud's console.
	ConsoleURL string

	// Describe is everything the plugin described about its plane.
	Describe protocol.Plane
}

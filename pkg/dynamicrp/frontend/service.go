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

package frontend

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/servicecontext"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/authz/rpcheck"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/crypto/encryption"
	"github.com/radius-project/radius/pkg/dynamicrp"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/ucplog"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
)

func NewService(options *dynamicrp.Options) *Service {
	return &Service{
		options: options,
	}
}

// Service implements the hosting.Service interface for the UCP frontend API.
type Service struct {
	options *dynamicrp.Options
}

// Name gets this service name.
func (s *Service) Name() string {
	return "dynamic-rp api"
}

// Initialize sets up the router, database provider, secret provider, status manager, AWS config, AWS clients,
// registers the routes, configures the default planes, and sets up the http server with the appropriate middleware. It
// returns an http server and an error if one occurs.
func (s *Service) initialize(ctx context.Context) (*http.Server, error) {
	r := chi.NewRouter()

	databaseClient, err := s.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get database client: %w", err)
	}

	// Create UCP client for schema fetching
	ucpClient, err := v20231001preview.NewClientFactory(
		&aztoken.AnonymousCredential{},
		sdk.NewClientOptions(s.options.UCP),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create UCP client: %w", err)
	}

	// Create sensitive data handler for encrypting sensitive fields
	sensitiveDataHandler, err := s.createSensitiveDataHandler(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create sensitive data handler: %w", err)
	}

	controllerOptions := controller.Options{
		Address:        s.options.Config.Server.Address(),
		PathBase:       s.options.Config.Server.PathBase,
		DatabaseClient: databaseClient,
		StatusManager:  s.options.StatusManager,
		DataAccess:     s.options.DataAccess,

		KubeClient:   nil, // Unused by DynamicRP
		ResourceType: "",  // Set dynamically
	}

	err = s.registerRoutes(r, controllerOptions, ucpClient, sensitiveDataHandler)
	if err != nil {
		return nil, fmt.Errorf("failed to register routes: %w", err)
	}

	app := http.Handler(r)

	// In enforce mode, every routed write must carry a verifiable execution envelope. Admit runs
	// inside the ARM request context; Capture reads the request before its path is normalized.
	var ingress *dataaccess.FrontendIngress
	if s.options.DataAccessClient != nil {
		ingress, err = dataaccess.NewFrontendIngress(s.options.DataAccessClient, "dynamic-rp")
		if err != nil {
			return nil, err
		}
		app = ingress.Admit(app)
	}

	// Autodetect pathbase
	app = rpcheck.Middleware(databaseClient)(app)
	app = servicecontext.ARMRequestCtx("", s.options.Config.Environment.RoleLocation)(app)
	app = middleware.WithLogger(app)

	app = middleware.NormalizePath(app)
	if ingress != nil {
		app = ingress.Capture(app)
	}
	app = otelhttp.NewHandler(
		app,
		"dynamic-rp",
		otelhttp.WithMeterProvider(otel.GetMeterProvider()),
		otelhttp.WithTracerProvider(otel.GetTracerProvider()))

	// TODO: This is the workaround to fix the high cardinality of otelhttp.
	// Remove this once otelhttp middleware is fixed - https://github.com/open-telemetry/opentelemetry-go-contrib/issues/3765
	app = middleware.RemoveRemoteAddr(app)
	if s.options.Config.Authorization.EffectiveMode() != authz.ModeOff {
		app, err = s.options.Config.UCP.WithRPIdentityHandler(app, s.options.Config.Authorization, "dynamic-rp", s.options.UCP)
		if err != nil {
			return nil, err
		}
	}

	server := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", s.options.Config.Server.Host, s.options.Config.Server.Port),
		Handler:           app,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(ln net.Listener) context.Context {
			return ctx
		},
	}

	return server, nil
}

// Run sets up a server to listen on a given address, and shuts it down when the context is done. It returns an
// error if the server fails to start or stops unexpectedly.
func (s *Service) Run(ctx context.Context) error {
	logger := ucplog.FromContextOrDiscard(ctx)
	server, err := s.initialize(ctx)
	if err != nil {
		return err
	}
	err = s.options.Config.UCP.StartLoadedTrustReporting(ctx, s.options.Config.Authorization, "dynamic-rp",
		os.Getenv(mtls.PodUIDEnv), s.options.UCP)
	if err != nil {
		return err
	}

	// Handle shutdown based on the context
	go func() {
		<-ctx.Done()
		// We don't care about shutdown errors
		_ = server.Shutdown(ctx)
	}()

	logger.Info(fmt.Sprintf("listening on: '%s'...", server.Addr))
	// Only UCP routes requests to dynamic-rp.
	err = mtls.ListenAndServe(ctx, server, s.options.Config.Authorization, mtls.Receiver{Name: "dynamic-rp", AllowedCallers: []string{"ucp"}})
	if err == http.ErrServerClosed {
		// We expect this, safe to ignore.
		logger.Info("Server stopped...")
		return nil
	} else if err != nil {
		return err
	}

	logger.Info("Server stopped...")
	return nil
}

// createSensitiveDataHandler creates a SensitiveDataHandler for encrypting sensitive fields.
// It loads the encryption key from a Kubernetes secret.
func (s *Service) createSensitiveDataHandler(ctx context.Context) (*encryption.SensitiveDataHandler, error) {
	// Get Kubernetes runtime client from provider
	kubeClient, err := s.options.KubernetesProvider.RuntimeClient()
	if err != nil {
		return nil, fmt.Errorf("failed to get Kubernetes client: %w", err)
	}

	// Create key provider that loads encryption keys from Kubernetes secret
	keyProvider := encryption.NewKubernetesKeyProvider(kubeClient, nil)

	// Create handler with versioned key support
	handler, err := encryption.NewSensitiveDataHandlerFromProvider(ctx, keyProvider)
	if err != nil {
		return nil, fmt.Errorf("failed to create sensitive data handler from key provider: %w", err)
	}

	return handler, nil
}

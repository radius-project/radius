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
	"net"
	"net/http"
	"time"

	"github.com/radius-project/radius/pkg/armrpc/authentication"
	"github.com/radius-project/radius/pkg/armrpc/servicecontext"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/validator"
	"github.com/radius-project/radius/pkg/version"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
)

const (
	versionEndpoint = "/version"
	healthzEndpoint = "/healthz"
)

type Options struct {
	ServiceName   string
	Location      string
	Address       string
	PathBase      string
	EnableArmAuth bool
	Configure     func(chi.Router) error
	ArmCertMgr    *authentication.ArmCertManager

	// ReceiverName is the Radius component this server runs as, such as "applications-rp".
	// Callers' ServiceAccount tokens must have it as their audience when internal component
	// authorization is on.
	ReceiverName string

	// AllowedCallers lists the Radius components that may call this server when
	// internal component authorization is on. Empty allows any Radius component.
	AllowedCallers []string

	// Middlewares run after the ARM request context middleware.
	Middlewares []func(http.Handler) http.Handler

	// Ingress, when set, admits routed writes before any controller runs. Nil keeps the server
	// unchanged, which is the off-mode behavior.
	Ingress Ingress
}

// Ingress admits requests UCP routes to a provider. Capture runs before the URL path is lowercased
// so it reads the request exactly as UCP sent it; Admit runs after the ARM request context is
// installed and before routing.
type Ingress interface {
	Capture(http.Handler) http.Handler
	Admit(http.Handler) http.Handler
}

// New creates a frontend server that can listen on the provided address and serve requests - it creates an HTTP server with a router,
// configures the router with the given options, adds the default middlewares for logging, authentication, and service context, and
// then returns the server.
func New(ctx context.Context, options Options) (*http.Server, error) {
	r := chi.NewRouter()

	r.Use(middleware.Recoverer)
	r.Use(middleware.WithLogger)

	r.NotFound(validator.APINotFoundHandler())
	r.MethodNotAllowed(validator.APIMethodNotAllowedHandler())

	// add the arm cert validation if EnableAuth is true
	if options.EnableArmAuth {
		r.Use(authentication.ClientCertValidator(options.ArmCertMgr))
	}
	r.Use(servicecontext.ARMRequestCtx(options.PathBase, options.Location))
	r.Use(options.Middlewares...)
	if options.Ingress != nil {
		r.Use(options.Ingress.Admit)
	}

	r.Get(versionEndpoint, version.ReportVersionHandler)
	r.Get(healthzEndpoint, version.ReportVersionHandler)

	if options.Configure != nil {
		err := options.Configure(r)
		if err != nil {
			return nil, err
		}
	}

	var handler http.Handler = middleware.LowercaseURLPath(r)
	if options.Ingress != nil {
		handler = options.Ingress.Capture(handler)
	}
	handlerFunc := otelhttp.NewHandler(
		handler,
		options.ServiceName,
		otelhttp.WithMeterProvider(otel.GetMeterProvider()),
		otelhttp.WithTracerProvider(otel.GetTracerProvider()))

	// TODO: This is the workaround to fix the high cardinality of otelhttp.
	// Remove this once otelhttp middleware is fixed - https://github.com/open-telemetry/opentelemetry-go-contrib/issues/3765
	handlerFunc = middleware.RemoveRemoteAddr(handlerFunc)

	server := &http.Server{
		Addr:              options.Address,
		Handler:           handlerFunc,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(ln net.Listener) context.Context {
			return ctx
		},
	}

	return server, nil
}

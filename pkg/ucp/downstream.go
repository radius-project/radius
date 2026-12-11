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

package ucp

import (
	"errors"
	"net/http"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/proxy"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// authenticatedDownstreams are the resource providers that require UCP's ServiceAccount
// token when the authorization mode is not off.
var authenticatedDownstreams = []string{"applications-rp", "dynamic-rp"}

// NewDownstreamTransport returns the transport UCP uses to forward requests to resource
// providers. When authorization is not off, applications-rp, dynamic-rp, and the opted-in
// deployment engine receive UCP's projected token for that receiver. The radius provider uses
// HTTPS and verifies the receiver's SPIFFE certificate; external uses HTTP and relies on
// operator-managed transport security. Other downstreams are unchanged.
//
// When the mode is not off, the transport also removes any inbound
// X-Radius-Execution-Envelope header from every forwarded request and attaches
// UCP's own envelope only to a request bound with execution.WithRoutedOperation.
// In off mode the transport is unchanged.
func NewDownstreamTransport(config *Config) (http.RoundTripper, error) {
	components := append([]string(nil), authenticatedDownstreams...)
	if config.Routing.AuthenticateDeploymentEngine {
		if config.Authorization.EffectiveMode() == authz.ModeOff {
			return nil, errors.New("routing.authenticateDeploymentEngine requires a non-off authorization mode")
		}
		components = append(components, "bicep-de")
	}
	endpoints := []string{config.Routing.DefaultDownstreamEndpoint}
	for _, plane := range config.Initialization.Planes {
		for _, endpoint := range plane.Properties.ResourceProviders {
			endpoints = append(endpoints, endpoint)
		}
	}
	transport, err := mtls.NewUpgradeTransport(config.Authorization, http.DefaultTransport, components, endpoints...)
	if err != nil {
		return nil, err
	}
	// Below every transport that clones the request. execution.NewEnvelopeTransport
	// calls Request.Clone, which deep-copies the announced trailer while its values
	// are still empty, so restoring above it would be undone in dryRun and enforce.
	// The mtls transports below here copy with WithContext and keep the live map.
	transport = proxy.RestoreTrailers(transport)
	if config.Authorization.EffectiveMode() != authz.ModeOff {
		transport, err = execution.NewEnvelopeTransport(transport, config.Authorization.Namespace, components)
		if err != nil {
			return nil, err
		}
	}
	return otelhttp.NewTransport(transport), nil
}

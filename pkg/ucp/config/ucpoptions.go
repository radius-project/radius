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

package config

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/loadedtrust"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/authz/records"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"k8s.io/client-go/rest"
)

type UCPConnectionKind = string

const (
	// UCPConnectionKindDirect describes a direct connection to UCP. See pkg/sdk/NewDirectConnection.
	UCPConnectionKindDirect UCPConnectionKind = "direct"

	// KindKubernetes describes a Kubernetes connection to UCP. See pkg/sdk/NewKubernetesConnectionFromConfig.
	UCPConnectionKindKubernetes UCPConnectionKind = "kubernetes"
)

// UCPOptions represents the configuration for a UCP connection inside our host
// configuration file.
type UCPOptions struct {
	// Kind describes the kind of connection. Use UCPConnectionKindKubernetes for production and UCPConnectionKindDirect for testing with
	// a standalone UCP process.
	Kind UCPConnectionKind `yaml:"kind"`

	// Direct describes the connection options for a direct connection.
	Direct *UCPDirectConnectionOptions `yaml:"direct,omitempty"`
	// DataAccessEndpoint is the explicit internal UCP origin for token-authenticated
	// provider state/lease operations, separate from the business/API-server connection.
	DataAccessEndpoint string `yaml:"dataAccessEndpoint,omitempty"`
}

// UCPDirectConnectionOptions describes the connection options for a direct connection.
type UCPDirectConnectionOptions struct {
	// Endpoint is the URL endpoint for the connection.
	Endpoint string `yaml:"endpoint"`
}

// WithRPIdentityHandler only uses a direct business connection for UCP identity
// evidence. Kubernetes connections authenticate to the API server, not to UCP.
func (o UCPOptions) WithRPIdentityHandler(next http.Handler, authorization authz.Options, component string, conn sdk.Connection) (http.Handler, error) {
	if o.Kind == UCPConnectionKindDirect && conn != nil {
		return mtls.WithInternalIdentityClient(next, authorization, component, conn.Client(), conn.Endpoint())
	}
	return mtls.WithInternalIdentityClient(next, authorization, component, nil, "")
}

// StartLoadedTrustReporting reports the component's loaded trust to UCP until ctx
// ends, over the same direct business connection and transport as its UCP calls.
// It does nothing in Off. A Kubernetes connection does not reach UCP's internal
// listener, so nothing is reported and observers read the component as missing.
func (o UCPOptions) StartLoadedTrustReporting(ctx context.Context, authorization authz.Options, component, podUID string, conn sdk.Connection) error {
	if authorization.EffectiveMode() == authz.ModeOff {
		return nil
	}
	if o.Kind != UCPConnectionKindDirect || conn == nil {
		ucplog.FromContextOrDiscard(ctx).Info("Loaded-trust reporting requires a direct UCP connection; this component reads as missing", "component", component)
		return nil
	}
	producer, err := loadedtrust.NewProducer(loadedtrust.ProducerOptions{Component: component, Authorization: authorization, PodUID: podUID})
	if err != nil {
		return fmt.Errorf("failed to initialize loaded-trust reporting: %w", err)
	}
	send, err := loadedtrust.NewHTTPSender(authorization, conn.Client(), conn.Endpoint())
	if err != nil {
		return fmt.Errorf("failed to initialize loaded-trust reporting: %w", err)
	}
	go producer.Run(ctx, send)
	return nil
}

// NewConnectionFromUCPConfig creates a Connection for UCP endpoint. It checks if the connection kind is direct and if so,
// checks if the endpoint is provided and returns a direct connection, otherwise it returns a Kubernetes connection from
// the provided config. It returns an error if the endpoint is not provided when the connection kind is direct.
//
// When authorization is not off, a direct connection sends a projected token for the "ucp" audience.
// The radius provider requires HTTPS and verifies UCP's SPIFFE server certificate. The external
// provider requires HTTP and relies on operator-managed transport security. Kubernetes connections are unchanged.
func NewConnectionFromUCPConfig(option *UCPOptions, k8sConfig *rest.Config, authorization authz.Options) (sdk.Connection, error) {
	if option.Kind == UCPConnectionKindDirect {
		if option.Direct == nil || option.Direct.Endpoint == "" {
			return nil, errors.New("the property .ucp.direct.endpoint is required when using a direct connection")
		}
		if authorization.EffectiveMode() == authz.ModeOff {
			return sdk.NewDirectConnection(option.Direct.Endpoint)
		}

		endpoint, err := url.Parse(option.Direct.Endpoint)
		if err != nil {
			return nil, fmt.Errorf("failed to parse endpoint %q: %w", option.Direct.Endpoint, err)
		}
		if err := authorization.ValidateTLSProvider(); err != nil {
			return nil, err
		}
		scheme := "https"
		if authorization.EffectiveTLSProvider() == authz.TLSProviderExternal {
			scheme = "http"
		}
		if endpoint.Scheme != scheme {
			if scheme == "http" {
				return nil, errors.New("the property .ucp.direct.endpoint must use http with the external TLS provider")
			}
			return nil, fmt.Errorf("the property .ucp.direct.endpoint must use https when the authorization mode is %q", authorization.EffectiveMode())
		}
		transport, err := mtls.NewClientTransport(authorization, "ucp", endpoint.Host)
		if err != nil {
			return nil, err
		}
		return sdk.NewDirectConnectionWithTransport(option.Direct.Endpoint, &records.HeaderTransport{Inner: transport})
	} else if option.Kind == UCPConnectionKindKubernetes {
		return sdk.NewKubernetesConnectionFromConfig(k8sConfig)
	}

	return nil, errors.New("invalid connection kind: " + option.Kind)
}

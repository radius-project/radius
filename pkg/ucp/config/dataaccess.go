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

package config

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

// NewDataAccessClientFromUCPConfig returns the UCP data-access client a resource
// provider uses for record-bound persistence and queued work. It returns nil
// unless the authorization mode is enforce, so off and dryRun keep the legacy
// database path: dryRun issues no execution records for a provider to hold.
//
// In enforce mode it requires .ucp.dataAccessEndpoint, the explicit
// UCP-internal origin. The business connection is never a fallback: a Kubernetes
// connection cannot carry UCP-audience tokens, and a direct endpoint names the
// API surface rather than the internal route. Anything but an absolute origin
// is rejected rather than silently trimmed.
func NewDataAccessClientFromUCPConfig(option *UCPOptions, authorization authz.Options) (*dataaccess.Client, error) {
	if authorization.EffectiveMode() != authz.ModeEnforce {
		return nil, nil
	}
	origin, err := dataAccessOrigin(option, authorization)
	if err != nil {
		return nil, err
	}
	return dataaccess.NewClient(origin, authorization)
}

// NewCredentialBrokerClientFromUCPConfig returns the client a resource provider uses to obtain
// brokered tokens for the operation it holds. UCP serves the broker on the same internal origin
// as data access, so it uses .ucp.dataAccessEndpoint with the same rules. It returns nil unless
// the mode is enforce, so off and dryRun keep reading registered credentials.
func NewCredentialBrokerClientFromUCPConfig(option *UCPOptions, authorization authz.Options) (*credentialbroker.Client, error) {
	if authorization.EffectiveMode() != authz.ModeEnforce {
		return nil, nil
	}
	origin, err := dataAccessOrigin(option, authorization)
	if err != nil {
		return nil, err
	}
	return credentialbroker.NewClient(origin, authorization)
}

func dataAccessOrigin(option *UCPOptions, authorization authz.Options) (string, error) {
	if option == nil || option.DataAccessEndpoint == "" {
		return "", fmt.Errorf("the property .ucp.dataAccessEndpoint is required for data access in authorization mode %q", authorization.EffectiveMode())
	}
	endpoint, err := url.Parse(option.DataAccessEndpoint)
	if err != nil {
		return "", fmt.Errorf("failed to parse .ucp.dataAccessEndpoint %q: %w", option.DataAccessEndpoint, err)
	}
	if endpoint.Scheme == "" || endpoint.Host == "" || endpoint.Opaque != "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return "", errors.New("the property .ucp.dataAccessEndpoint must be an origin without path, credentials, query, or fragment")
	}
	origin := url.URL{Scheme: endpoint.Scheme, Host: endpoint.Host}
	return origin.String(), nil
}

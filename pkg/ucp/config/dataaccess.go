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
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

// NewDataAccessClientFromUCPConfig returns the UCP data-access client a resource
// provider uses for record-bound persistence. It returns nil unless the
// authorization mode is enforce, so off and dryRun keep the legacy database
// path: dryRun issues no execution records for a provider to hold.
//
// In enforce mode it requires the direct UCP connection, because
// the data-access route is served only on UCP's internal endpoint. The
// configured endpoint's API path is dropped; credentials, query and fragment
// are rejected rather than silently discarded.
func NewDataAccessClientFromUCPConfig(option *UCPOptions, authorization authz.Options) (*dataaccess.Client, error) {
	if authorization.EffectiveMode() != authz.ModeEnforce {
		return nil, nil
	}
	if option == nil || option.Kind != UCPConnectionKindDirect {
		return nil, fmt.Errorf("data access in authorization mode %q requires a direct UCP connection", authorization.EffectiveMode())
	}
	if option.Direct == nil || option.Direct.Endpoint == "" {
		return nil, errors.New("the property .ucp.direct.endpoint is required for data access")
	}
	endpoint, err := url.Parse(option.Direct.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to parse endpoint %q: %w", option.Direct.Endpoint, err)
	}
	if endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return nil, errors.New("the property .ucp.direct.endpoint must not carry credentials, query, or fragment")
	}
	origin := url.URL{Scheme: endpoint.Scheme, Host: endpoint.Host}
	return dataaccess.NewClient(origin.String(), authorization)
}

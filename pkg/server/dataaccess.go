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

package server

import (
	"fmt"

	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/config"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

// newDataAccessResolver returns the resolver for record-bound persistence and,
// in enforce, the UCP data-access client behind it. It fails rather
// than falling back to the direct store when the client cannot be built.
func newDataAccessResolver(cfg *hostoptions.ProviderConfig, direct database.Client) (*dataaccess.Resolver, *dataaccess.Client, error) {
	resolver := &dataaccess.Resolver{Mode: cfg.Authorization.EffectiveMode(), Direct: direct}
	client, err := config.NewDataAccessClientFromUCPConfig(&cfg.UCP, cfg.Authorization)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to initialize data access client: %w", err)
	}
	if client != nil {
		resolver.Client = client
	}
	return resolver, client, nil
}

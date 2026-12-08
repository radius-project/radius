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
	"fmt"
	"slices"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

// NewComponentRouter builds the trusted component router from UCP's startup configuration. Every
// owner must be a verified Radius component identity (the fixed list of Radius components whose
// ServiceAccount tokens UCP accepts) in the Radius namespace from authorization.namespace, other than
// UCP itself. The execution runtime uses it to assign routed operations.
func NewComponentRouter(config *Config) (*execution.ConfiguredRouter, error) {
	if config == nil || config.Authorization.Namespace == "" {
		return nil, fmt.Errorf("component ownership requires authorization.namespace")
	}
	namespace := config.Authorization.Namespace
	ucpIdentity, verifiable := verifiableComponents(namespace)
	for i, owner := range config.Routing.ComponentOwners {
		if owner.Component != ucpIdentity && !slices.Contains(verifiable, owner.Component) {
			return nil, fmt.Errorf("routing.componentOwners[%d]: %q is not a verified Radius component identity in namespace %q",
				i, owner.Component, namespace)
		}
	}
	return execution.NewConfiguredRouter(ucpIdentity, config.Routing.ComponentOwners)
}

// verifiableComponents returns UCP's canonical identity and the canonical identities of the fixed
// list of Radius components that UCP verifies in namespace. It is the only place that reads the
// component list.
func verifiableComponents(namespace string) (string, []string) {
	identities := make([]string, 0, len(authz.Components))
	for _, component := range authz.Components {
		identities = append(identities, authz.Identity{Component: component, Namespace: namespace}.String())
	}
	return authz.Identity{Component: "ucp", Namespace: namespace}.String(), identities
}

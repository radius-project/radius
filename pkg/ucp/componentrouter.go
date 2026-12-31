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
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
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
	if owner := config.Routing.RegisteredTypeOwner; owner != "" && (owner == ucpIdentity || !slices.Contains(verifiable, owner)) {
		return nil, fmt.Errorf("routing.registeredTypeOwner: %q is not a verified Radius component identity, other than UCP, in namespace %q",
			owner, namespace)
	}
	return execution.NewConfiguredRouter(ucpIdentity, config.Routing.ComponentOwners)
}

// NewComponentRouting builds the component router and catalog for UCP's database db. When
// routing.registeredTypeOwner is set and db is not nil, both also cover the resource types
// registered in db for default routing (see execution.RegisteredTypes), resolved on each request,
// so a type registered after UCP starts is owned and has permissions without a restart. The
// router decides ownership for both, so the catalog never knows a registered type the router
// does not assign to the registered type owner.
func NewComponentRouting(config *Config, db database.Client) (*execution.ConfiguredRouter, *authorization.Catalog, error) {
	router, err := NewComponentRouter(config)
	if err != nil {
		return nil, nil, err
	}
	catalog, err := NewComponentCatalog(config)
	if err != nil {
		return nil, nil, err
	}
	owner := config.Routing.RegisteredTypeOwner
	if owner == "" || db == nil {
		return router, catalog, nil
	}
	registered, err := execution.NewRegisteredTypes(db, time.Now)
	if err != nil {
		return nil, nil, err
	}
	ucpIdentity, _ := verifiableComponents(config.Authorization.Namespace)
	router, err = router.WithRegisteredTypes(ucpIdentity, owner, registered)
	if err != nil {
		return nil, nil, err
	}
	return router, catalog.WithRegisteredTypes(router), nil
}

// NewComponentCatalog builds the trusted data-access catalog: the release catalog plus every exact
// resource type in routing.componentOwners that the release catalog does not define. A namespace
// entry adds ownership but no type vocabulary. Types registered at runtime are added only by
// NewComponentRouting, through the router. The ownership table must pass NewComponentRouter
// validation.
func NewComponentCatalog(config *Config) (*authorization.Catalog, error) {
	if _, err := NewComponentRouter(config); err != nil {
		return nil, err
	}
	release, err := authorization.NewCatalog(nil)
	if err != nil {
		return nil, err
	}
	var registrations []authorization.Registration
	seen := map[string]bool{}
	for _, owner := range config.Routing.ComponentOwners {
		for _, resourceType := range owner.ResourceTypes {
			key := strings.ToLower(resourceType)
			if seen[key] || release.ValidatePermissions([]string{resourceType + "/write"}) == nil {
				continue
			}
			seen[key] = true
			registrations = append(registrations, authorization.Registration{Type: resourceType})
		}
	}
	return authorization.NewCatalog(registrations)
}

// executionRouting returns the catalog the execution runtime and controller host validate
// permissions against, and the router they assign routed work with: NewComponentRouting over db,
// so a type listed in routing.componentOwners or registered for default routing can be approved
// and issued like the data-access service accepts it. An invalid ownership table leaves the router
// nil, so routed work fails closed, and falls back to the release catalog rather than stopping UCP.
func executionRouting(config *Config, db database.Client) (*authorization.Catalog, *execution.ConfiguredRouter, error) {
	if router, catalog, err := NewComponentRouting(config, db); err == nil {
		return catalog, router, nil
	}
	catalog, err := authorization.NewCatalog(nil)
	return catalog, nil, err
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

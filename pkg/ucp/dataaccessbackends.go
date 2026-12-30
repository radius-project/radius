// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package ucp

import (
	"fmt"
	"slices"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
)

// DataAccessConfig configures UCP's data-access backends.
type DataAccessConfig struct {
	// Backends lists the store of each component that owns resource types. A component with no
	// entry has no store: its records are denied rather than served from UCP's own database.
	Backends []DataAccessBackend `yaml:"backends,omitempty"`
}

// DataAccessBackend is one component's store. Only UCP holds these credentials.
type DataAccessBackend struct {
	// Component is the owner's canonical <service>.<namespace>.svc identity.
	Component string `yaml:"component"`

	// Database configures the component's store.
	Database databaseprovider.Options `yaml:"databaseProvider"`
}

// ValidateDataAccessBackends checks that each backend belongs to a distinct verified component,
// other than UCP, that owns resource types in routing.componentOwners or is
// routing.registeredTypeOwner.
func ValidateDataAccessBackends(config *Config) error {
	if config == nil {
		return fmt.Errorf("data access backends require configuration")
	}
	if len(config.DataAccess.Backends) == 0 {
		return nil
	}
	if mode := config.Authorization.EffectiveMode(); mode != authz.ModeEnforce {
		return fmt.Errorf("dataAccess.backends must not be set in %s mode", mode)
	}
	if _, err := NewComponentRouter(config); err != nil {
		return err
	}
	ucpIdentity, verifiable := verifiableComponents(config.Authorization.Namespace)
	owning := map[string]bool{}
	if owner := config.Routing.RegisteredTypeOwner; owner != "" {
		owning[owner] = true
	}
	for _, owner := range config.Routing.ComponentOwners {
		if len(owner.Namespaces) > 0 || len(owner.ResourceTypes) > 0 {
			owning[owner.Component] = true
		}
	}
	seen := map[string]bool{}
	for i, backend := range config.DataAccess.Backends {
		switch {
		case backend.Component == ucpIdentity:
			return fmt.Errorf("dataAccess.backends[%d]: UCP's own database is not a component backend", i)
		case !slices.Contains(verifiable, backend.Component):
			return fmt.Errorf("dataAccess.backends[%d]: %q is not a verified Radius component identity in namespace %q",
				i, backend.Component, config.Authorization.Namespace)
		case seen[backend.Component]:
			return fmt.Errorf("dataAccess.backends[%d]: duplicate backend for %q", i, backend.Component)
		case !owning[backend.Component]:
			return fmt.Errorf("dataAccess.backends[%d]: %q owns no resource types", i, backend.Component)
		case backend.Database.Provider == "":
			return fmt.Errorf("dataAccess.backends[%d]: databaseProvider.provider is required", i)
		}
		seen[backend.Component] = true
	}
	return nil
}

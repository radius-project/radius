// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/internal/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
)

func (s *Service) initializeDataAccess(ctx context.Context) error {
	mode := s.options.Config.Authorization.EffectiveMode()
	switch mode {
	case authz.ModeOff, authz.ModeDryRun:
		// DryRun issues no execution records, so no provider holds an operation to claim.
		return nil
	case authz.ModeEnforce:
	default:
		return fmt.Errorf("invalid data access mode %q", mode)
	}
	identity, err := dataaccess.NewContextIdentity(s.options.Config.Authorization.Namespace)
	if err != nil {
		return err
	}
	db, err := s.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}
	router, catalog, err := ucp.NewComponentRouting(s.options.Config, db)
	if err != nil {
		return err
	}
	backends, err := s.componentBackends(ctx)
	if err != nil {
		return err
	}
	store := execution.NewStore(db, time.Now)
	queues := map[string]queue.Client{}
	for component, options := range s.options.Config.DataAccessQueues {
		allowed := slices.ContainsFunc(authz.Components, func(name string) bool {
			return component == (authz.Identity{Component: name, Namespace: s.options.Config.Authorization.Namespace}).String()
		})
		if !allowed || options.Name == "" {
			return errors.New("data access queue route requires a verified component and queue name")
		}
		client, err := queueprovider.New(options).GetClient(ctx)
		if err != nil {
			return fmt.Errorf("configure data access queue %s: %w", component, err)
		}
		queues[component] = client
	}
	mutations, err := dataaccess.NewService(dataaccess.Options{
		Database: backends, Reader: store.Reader, Inventory: store, Identity: identity,
		Catalog: catalog, Location: s.options.Config.Environment.RoleLocation, Now: time.Now, Queues: queues,
		// The component mode, not the user policy mode, decides delete bracketing.
		ComponentMode: mode,
	})
	if err != nil {
		return err
	}
	// Transport dryRun never grants anonymous or approval-free backend access.
	authority, err := execution.NewDependencyReadAuthority(execution.DependencyReadOptions{
		Store: store, Identity: identity, Router: router, Dependencies: dependency.NewResolver(),
		Now: time.Now, ComponentMode: authz.ModeEnforce,
	})
	if err != nil {
		return err
	}
	reads, err := dataaccess.NewResourceReader(backends, authority)
	if err != nil {
		return err
	}
	handler, err := dataaccess.NewHandler(mutations, reads, identity)
	if err != nil {
		return err
	}
	components, err := dataaccess.NewComponentService(backends, mutations, identity)
	if err != nil {
		return err
	}
	s.dataAccess, err = dataaccess.NewComponentHandler(components, identity, handler)
	return err
}

// componentBackends opens each owning component's store once. UCP's own database is never used
// for component records: an owner without a configured backend is denied as unavailable.
func (s *Service) componentBackends(ctx context.Context) (*dataaccess.Backends, error) {
	if s.componentStores != nil {
		return s.componentStores, nil
	}
	config := s.options.Config
	if err := ucp.ValidateDataAccessBackends(config); err != nil {
		return nil, err
	}
	db, err := s.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}
	router, _, err := ucp.NewComponentRouting(config, db)
	if err != nil {
		return nil, err
	}
	clients := map[string]database.Client{}
	for _, backend := range config.DataAccess.Backends {
		client, err := databaseprovider.FromOptions(backend.Database).GetClient(ctx)
		if err != nil {
			return nil, fmt.Errorf("data access backend for %s: %w", backend.Component, err)
		}
		clients[backend.Component] = client
	}
	backends, err := dataaccess.NewBackends(router, config.Routing.ComponentOwners, clients)
	if err != nil {
		return nil, err
	}
	s.componentStores = backends
	return backends, nil
}

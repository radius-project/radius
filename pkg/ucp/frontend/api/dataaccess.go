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
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/authorization"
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
	router, err := ucp.NewComponentRouter(s.options.Config)
	if err != nil {
		return err
	}
	db, err := s.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}
	catalog, err := authorization.NewCatalog(nil)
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
		Database: db, Reader: store.Reader, Inventory: store, Identity: identity,
		Catalog: catalog, Location: s.options.Config.Environment.RoleLocation, Now: time.Now, Queues: queues,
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
	reads, err := dataaccess.NewResourceReader(db, authority)
	if err != nil {
		return err
	}
	s.dataAccess, err = dataaccess.NewHandler(mutations, reads, identity)
	return err
}

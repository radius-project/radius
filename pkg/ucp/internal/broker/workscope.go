// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// workApproval returns a deployment record's approval with the one environment
// and application the grant's work item belongs to. A deployment may name
// several of each; UCP bound the sets server-side from preflight expansion
// when it issued the record. A record that names at most one of each and a
// delete-only record, whose cleanup is partitioned by one application and
// environment, are returned unchanged.
//
// Otherwise the work item's own target decides: an environment is its own
// environment, an application is its own application, and any other resource
// uses the references its bound body names, else those of the stored target.
// An application without an environment resolves to its stored application's
// environment. A work item that names no environment uses the plan's only
// environment; when there are several, a raw cloud resource uses the
// record's cloud environment and any other work item is denied. The resolved environment
// and application must be members of the approved sets, and an application of
// another environment is denied. Nothing a caller supplies outside the bound
// work item is read.
func (b *Broker) workApproval(ctx context.Context, read *execution.OperationRead, work execution.RoutedWork) (execution.Approval, error) {
	approval := read.Record.Approval
	environments, applications := approval.EnvironmentIDs(), approval.ApplicationIDs()
	if approval.DeleteOnly || (len(environments) <= 1 && len(applications) <= 1) {
		return approval, nil
	}
	target := work.ResourceID
	if target == "" && read.Operation != nil {
		target = read.Operation.Approval.ResourceID
	}
	environment, application, err := b.workReferences(ctx, target, work.Input)
	if err != nil {
		return execution.Approval{}, err
	}
	if application != "" && environment == "" {
		owner, err := b.readReferences(ctx, application)
		switch {
		case errors.Is(err, &database.ErrNotFound{}):
		case err != nil:
			return execution.Approval{}, err
		default:
			environment = owner.Properties.Environment
		}
	}
	switch {
	case environment != "":
	case len(environments) == 1:
		environment = environments[0]
	case approval.CloudEnvironment != "" && isCloudTarget(target):
		// A raw cloud resource names no environment. UCP chose the one whose
		// providers match the deployment's providerConfig.
		environment = approval.CloudEnvironment
	default:
		return execution.Approval{}, errors.New("deployment work item names no environment and the deployment names several")
	}
	if !execution.ContainsID(environments, environment) {
		return execution.Approval{}, errors.New("deployment work item's environment is not one the deployment was approved for")
	}
	if application != "" {
		if !execution.ContainsID(applications, application) {
			return execution.Approval{}, errors.New("deployment work item's application is not one the deployment was approved for")
		}
		owner, err := b.readReferences(ctx, application)
		switch {
		case errors.Is(err, &database.ErrNotFound{}):
		case err != nil:
			return execution.Approval{}, err
		case owner.Properties.Environment != "" && !execution.SameID(owner.Properties.Environment, environment):
			return execution.Approval{}, errors.New("deployment work item's application belongs to another environment")
		}
	}
	approval.Environment, approval.Application = environment, application
	return approval, nil
}

// workReferences is the environment and application a deployment work item
// names. See workApproval.
func (b *Broker) workReferences(ctx context.Context, target string, input execution.Input) (string, string, error) {
	var refs resourceReferences
	if input.Method == http.MethodPut || input.Method == http.MethodPatch {
		if len(input.Body) > 0 {
			if err := json.Unmarshal(input.Body, &refs); err != nil {
				return "", "", fmt.Errorf("decode deployment work body: %w", err)
			}
		}
	}
	id, err := resources.ParseResource(target)
	if err != nil {
		return refs.Properties.Environment, refs.Properties.Application, nil
	}
	resourceType := strings.ToLower(id.Type())
	switch {
	case isEnvironmentType(resourceType):
		return id.String(), "", nil
	case slices.Contains(applicationTypes, resourceType):
		if refs.Properties.Environment == "" {
			stored, err := b.readReferences(ctx, id.String())
			if err != nil && !errors.Is(err, &database.ErrNotFound{}) {
				return "", "", err
			}
			refs.Properties.Environment = stored.Properties.Environment
		}
		return refs.Properties.Environment, id.String(), nil
	}
	if refs.Properties.Environment == "" && refs.Properties.Application == "" {
		stored, err := b.readReferences(ctx, id.String())
		if err != nil && !errors.Is(err, &database.ErrNotFound{}) {
			return "", "", err
		}
		refs = stored
	}
	return refs.Properties.Environment, refs.Properties.Application, nil
}

// isCloudTarget reports whether target is a resource in the AWS or Azure plane.
func isCloudTarget(target string) bool {
	lower := strings.ToLower(target)
	return strings.HasPrefix(lower, "/planes/aws/") || strings.HasPrefix(lower, "/planes/azure/") || strings.HasPrefix(lower, "/subscriptions/")
}

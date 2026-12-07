// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// DependencyReadOptions contains the UCP-owned dependencies of a dependency
// read. Identity must read only verified context; a missing identity denies.
type DependencyReadOptions struct {
	Store         *Store
	Identity      model.ComponentIdentity
	Router        ComponentRouter
	Dependencies  DependencyResolver
	Now           func() time.Time
	ComponentMode authz.Mode
	// Controller must match the Authority's. When nil, a read under a record
	// that carries provenance is denied.
	Controller *ControllerSources
}

// DependencyReadAuthority checks a resource provider's dependency reads. It
// is the only dependency-read evaluator: ProviderAuthority delegates to it.
// It cannot issue or create work, so it needs no subject, policy, work or
// catalog dependency. It installs no handlers.
type DependencyReadAuthority struct{ options DependencyReadOptions }

// NewDependencyReadAuthority rejects incomplete dependencies and an invalid
// controller configuration.
func NewDependencyReadAuthority(options DependencyReadOptions) (*DependencyReadAuthority, error) {
	if options.Store == nil || options.Store.Reader == nil || options.Identity == nil || options.Router == nil ||
		options.Dependencies == nil || options.Now == nil {
		return nil, fmt.Errorf("dependency read authority requires trusted dependencies")
	}
	if err := options.Controller.validate(""); err != nil {
		return nil, err
	}
	return &DependencyReadAuthority{options: options}, nil
}

// CheckDependencyRead allows a provider to read a resource of a type it owns.
// Any other resource is readable only through a running operation the caller
// holds under an effectively active record, and only when the operation's
// bound input declares the target or the record's targets include it. Reads
// are not otherwise limited by deployment.
func (a *DependencyReadAuthority) CheckDependencyRead(ctx context.Context, read DependencyRead) error {
	if a.options.ComponentMode != authz.ModeEnforce {
		return ErrEnforcementDisabled
	}
	const action = http.MethodGet
	caller, verified := a.options.Identity.VerifiedComponent(ctx)
	if !verified || !model.ValidComponentName(caller) {
		return deny(v1.CodeInvalidAuthenticationInfo, action, read.Target, nil)
	}
	id, err := resources.ParseResource(read.Target)
	if err != nil || !id.IsResource() {
		return deny(v1.CodeGrantScopeExceeded, action, read.Target, err)
	}
	owner, err := a.options.Router.ComponentFor(ctx, id.Type())
	if err != nil {
		return deny(v1.CodeAuthorizationUnavailable, action, read.Target, err)
	}
	if owner != "" && !model.ValidComponentName(owner) {
		return deny(v1.CodeAuthorizationUnavailable, action, read.Target, fmt.Errorf("noncanonical owner"))
	}
	if owner == caller {
		return nil
	}
	if read.Parent == nil {
		return deny(v1.CodeOperationNotAssigned, action, read.Target, nil)
	}
	held, err := verifyParent(ctx, a.options.Store, a.options.Identity, a.options.Now, *read.Parent)
	if err != nil {
		return err
	}
	if err := checkSource(ctx, a.options.Controller, held.Record.Approval, action, read.Target); err != nil {
		return err
	}
	declared, err := a.options.Dependencies.Dependencies(ctx, *held.Operation, read.Parent.Work.Input)
	if err != nil {
		return deny(v1.CodeAuthorizationUnavailable, action, read.Target, err)
	}
	for _, target := range slices.Concat(declared, held.Record.Approval.Targets) {
		if model.SameID(target, read.Target) {
			return nil
		}
	}
	return deny(v1.CodeGrantScopeExceeded, action, read.Target, nil)
}

// verifyParent requires the verified caller to hold the parent's lease on a
// running operation under an active record whose ancestors are all active.
func verifyParent(ctx context.Context, store *Store, identity model.ComponentIdentity, now func() time.Time, parent ParentWork) (*model.OperationRead, error) {
	verifier, err := model.NewAssignedCallerVerifier(store.Reader, identity, now)
	if err != nil {
		return nil, deny(v1.CodeAuthorizationUnavailable, parent.Work.Input.Method, parent.Work.Input.Path, err)
	}
	return verifier.VerifyAssignedCaller(ctx, parent.Envelope, parent.Attempt, parent.Work)
}

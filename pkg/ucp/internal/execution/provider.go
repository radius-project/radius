// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// ComponentRouter is UCP's trusted routing catalog. It returns the component
// that owns resourceType, or "" when no component owns it. It must never take
// a component name from a request.
type ComponentRouter interface {
	ComponentFor(ctx context.Context, resourceType string) (string, error)
}

// DependencyResolver returns the resource IDs that op's bound input declares
// as connections or dependencies. input has already been verified against the
// operation's input hash. It must fail rather than return a partial list.
// No production resolver is installed by this layer.
type DependencyResolver interface {
	Dependencies(ctx context.Context, op model.Operation, input model.Input) ([]string, error)
}

// ProviderAuthorityOptions contains UCP-owned dependencies. Identity must read
// only verified context; a missing identity denies. Subjects and Policy are the
// optional user-policy overlay, as for AuthorityOptions.
type ProviderAuthorityOptions struct {
	Store         *Store
	Catalog       *authorization.Catalog
	Identity      model.ComponentIdentity
	Router        ComponentRouter
	Dependencies  DependencyResolver
	Subjects      SubjectResolver
	Work          WorkResolver
	Policy        PolicyEvaluator
	Now           func() time.Time
	ComponentMode authz.Mode
	// Controller must match the Authority's. When nil, work under a record
	// that carries provenance is denied.
	Controller *ControllerSources
}

// ProviderAuthority checks requests a resource provider makes to UCP while it
// holds an operation: dependency reads and child operations. It installs no
// handlers. Admitted work may finish; a later revocation applies at the next
// request.
type ProviderAuthority struct{ options ProviderAuthorityOptions }

// ParentWork identifies the operation the caller holds: its envelope, the
// attempt of its current lease and the routed work it is running.
type ParentWork struct {
	Envelope model.Envelope
	Attempt  model.Attempt
	Work     model.RoutedWork
}

// DependencyRead is a provider's request to read Target. Parent is nil for a
// read under the caller's standing permissions alone.
type DependencyRead struct {
	Target string
	Parent *ParentWork
}

// ChildRequest asks UCP to create child work under the parent's record. It has
// no component, submitter, subject or approval field: UCP derives them.
type ChildRequest struct {
	Parent ParentWork
	Input  model.Input
}

// NewProviderAuthority rejects incomplete dependencies.
func NewProviderAuthority(options ProviderAuthorityOptions) (*ProviderAuthority, error) {
	if options.Store == nil || options.Catalog == nil || options.Identity == nil || options.Router == nil ||
		options.Dependencies == nil || options.Work == nil || options.Now == nil {
		return nil, fmt.Errorf("provider authority requires trusted dependencies")
	}
	if err := options.Controller.validate(""); err != nil {
		return nil, err
	}
	return &ProviderAuthority{options: options}, nil
}

// CheckDependencyRead allows a provider to read a resource of a type it owns.
// Any other resource is readable only through a running operation the caller
// holds under an effectively active record, and only when the operation's bound input
// declares the target or the record's targets include it. Reads are not
// otherwise limited by deployment.
func (a *ProviderAuthority) CheckDependencyRead(ctx context.Context, read DependencyRead) error {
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
	held, err := a.verifyParent(ctx, *read.Parent)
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

// CreateChildOperation creates queued child work under the parent's record.
// The caller must hold the parent's lease. The child's resource and action
// must be an exact approved pair of the record, UCP assigns its component from
// the routing catalog, and, when the user overlay is on, the recorded user must
// still be permitted. It is idempotent: a request with the same parent and
// canonical input hash returns the existing child, but only after every check
// passes again.
func (a *ProviderAuthority) CreateChildOperation(ctx context.Context, req ChildRequest) (*model.Operation, error) {
	if a.options.ComponentMode != authz.ModeEnforce {
		return nil, ErrEnforcementDisabled
	}
	input := req.Input
	method, target := input.Method, input.Path
	held, err := a.verifyParent(ctx, req.Parent)
	if err != nil {
		return nil, err
	}
	approval := held.Record.Approval
	if err := checkSource(ctx, a.options.Controller, approval, method, target); err != nil {
		return nil, err
	}
	if _, err := input.Hash(); err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	if input.Recipe != nil && !reflect.DeepEqual(input.Recipe, approval.Recipe) {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, nil)
	}
	checks, err := mapRoute(a.options.Catalog, Route{Method: method, Path: target})
	if err != nil || len(checks) != 1 {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	check := checks[0]
	// Child work must be an executable route; prerequisites never authorize it.
	if !model.ContainsPair(approval.Routes, check.Permission, check.Target) {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, nil)
	}
	httpReq, err := childRequest(ctx, input)
	if err != nil {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	bounds, extra, err := a.options.Work.Callback(ctx, httpReq)
	if err != nil {
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	expected := WorkBounds{approval.Application, approval.Environment, approval.TemplateDigest, approval.Recipe}
	if !validBounds(bounds) || !reflect.DeepEqual(bounds, expected) {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, nil)
	}
	checks = append(checks, extra...)
	for _, c := range checks {
		if !contains(a.options.Catalog, approval, c) {
			return nil, deny(v1.CodeGrantScopeExceeded, method, target, nil)
		}
	}
	if err := checkDeleteOnly(ctx, a.options.Store, approval, checks, method, target); err != nil {
		return nil, err
	}
	id, err := resources.ParseResource(check.Target)
	if err != nil {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	component, err := a.options.Router.ComponentFor(ctx, id.Type())
	if err != nil || !model.ValidComponentName(component) || component == approval.Submitter {
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if err := a.recheckUser(ctx, approval, checks, method, target); err != nil {
		return nil, err
	}
	// Recheck after potentially slow policy evaluation: the parent must still
	// be held and its record unchanged when the child is persisted.
	if _, err := a.verifyParent(ctx, req.Parent); err != nil {
		return nil, err
	}
	latest, etag, err := a.options.Store.GetRecord(ctx, held.Record.ID)
	if err != nil {
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if latest == nil || !latest.Active(a.options.Now()) {
		return nil, deny(v1.CodeExecutionRecordNotActive, method, target, nil)
	}
	if !reflect.DeepEqual(latest.Approval, approval) {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, nil)
	}
	if _, err := model.CheckAncestors(ctx, a.options.Store, latest, a.options.Now()); err != nil {
		return nil, deny(model.AncestorDenialCode(err), method, target, err)
	}
	if err := checkSource(ctx, a.options.Controller, latest.Approval, method, target); err != nil {
		return nil, err
	}
	if err := checkDeleteOnly(ctx, a.options.Store, latest.Approval, checks, method, target); err != nil {
		return nil, err
	}
	binding, err := model.BindInput(strings.ToLower(check.Target), check.Permission, component, input)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	child, err := a.options.Store.createChildOperation(ctx, latest.ID, etag, binding, req.Parent.Envelope.OperationID)
	if err != nil {
		code := v1.CodeAuthorizationUnavailable
		if errors.Is(err, ErrNotActive) || errors.Is(err, &database.ErrConcurrency{}) {
			code = v1.CodeExecutionRecordNotActive
		} else if errors.Is(err, model.ErrOutsideBounds) {
			code = v1.CodeGrantScopeExceeded
		}
		return nil, deny(code, method, target, err)
	}
	return child, nil
}

// verifyParent requires the verified caller to hold the parent's lease on a
// running operation under an active record whose ancestors are all active.
func (a *ProviderAuthority) verifyParent(ctx context.Context, parent ParentWork) (*model.OperationRead, error) {
	verifier, err := model.NewAssignedCallerVerifier(a.options.Store.Reader, a.options.Identity, a.options.Now)
	if err != nil {
		return nil, deny(v1.CodeAuthorizationUnavailable, parent.Work.Input.Method, parent.Work.Input.Path, err)
	}
	return verifier.VerifyAssignedCaller(ctx, parent.Envelope, parent.Attempt, parent.Work)
}

// recheckUser applies the user-policy overlay to the recorded user, as
// Authority.CheckCallback does. The recorded subject is always validated.
func (a *ProviderAuthority) recheckUser(ctx context.Context, approval model.Approval, checks []authorization.Check, method, target string) error {
	principal, err := decodeSubject(approval.Subject)
	if err != nil {
		return deny(v1.CodeInvalidAuthenticationInfo, method, target, err)
	}
	_, err = CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
		return resolveSubject(ctx, a.options.Subjects, principal, approval.Subject, method, target)
	}, checks, method, target)
	return err
}

// childRequest presents child input to the trusted WorkResolver in the same
// shape as an engine callback.
func childRequest(ctx context.Context, input model.Input) (*http.Request, error) {
	u := &url.URL{Path: input.Path, RawQuery: url.Values{"api-version": {input.APIVersion}}.Encode()}
	req, err := http.NewRequestWithContext(ctx, input.Method, u.String(), bytes.NewReader(input.Body))
	if err != nil {
		return nil, err
	}
	if input.IfMatch != "" {
		req.Header.Set("If-Match", input.IfMatch)
	}
	if input.IfNoneMatch != "" {
		req.Header.Set("If-None-Match", input.IfNoneMatch)
	}
	return req, nil
}

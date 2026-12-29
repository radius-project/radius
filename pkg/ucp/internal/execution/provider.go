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
// dependency.Resolver is UCP's server-owned implementation; this layer does
// not install it in any request path.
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
	// SlotKey is the slot key; see RuntimeOptions.SlotKey.
	SlotKey []byte
	// Controller must match the Authority's. When nil, work under a record
	// that carries provenance is denied.
	Controller *ControllerSources
	// Submitter is the deployment engine; see RuntimeOptions.Submitter. It
	// executes but never submits a source record, and uses callbacks instead.
	Submitter string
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

// CheckDependencyRead applies DependencyReadAuthority.CheckDependencyRead
// with this authority's current options.
func (a *ProviderAuthority) CheckDependencyRead(ctx context.Context, read DependencyRead) error {
	reads := DependencyReadAuthority{options: DependencyReadOptions{
		Store: a.options.Store, Identity: a.options.Identity, Router: a.options.Router,
		Dependencies: a.options.Dependencies, Now: a.options.Now, ComponentMode: a.options.ComponentMode,
		Controller: a.options.Controller,
	}}
	return reads.CheckDependencyRead(ctx, read)
}

// CreateChildOperation creates queued child work under the parent's record.
// The caller must hold the parent's lease and must not be the record's submitter.
// The child's resource and action
// must be a planned route of the record, its resolved semantic checks exact
// approved pairs, UCP assigns its component from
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
	if int64(len(input.Body)) > model.MaxRoutedBodyBytes {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, errors.New("child input body exceeds the routed body limit"))
	}
	held, err := a.verifyParent(ctx, req.Parent)
	if err != nil {
		return nil, err
	}
	approval := held.Record.Approval
	// A direct record approves only its own write, so it has no children.
	if executor := held.Operation.Approval.AssignedComponent; approval.Direct || executor == approval.Submitter || executor == a.options.Submitter {
		return nil, deny(v1.CodeAuthorizationFailed, method, target, nil)
	}
	if err := checkSource(ctx, a.options.Controller, approval, method, target); err != nil {
		return nil, err
	}
	if _, err := input.Hash(); err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	if input.Recipe != nil && !reflect.DeepEqual(input.Recipe, approval.Recipe) {
		return nil, denyReason(v1.CodeGrantScopeExceeded, ReasonRecipeNotApproved, method, target, nil)
	}
	checks, err := mapRoute(a.options.Catalog, Route{Method: method, Path: target})
	if err != nil || len(checks) != 1 {
		return nil, denyReason(v1.CodeGrantScopeExceeded, ReasonRouteNotMapped, method, target, err)
	}
	check := checks[0]
	// Child work must be an executable route; prerequisites never authorize it.
	if !model.ContainsPair(approval.Routes, check.Permission, check.Target) {
		return nil, denyReason(v1.CodeGrantScopeExceeded, ReasonRouteNotPlanned, method, target, nil)
	}
	httpReq, err := childRequest(ctx, input)
	if err != nil {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	bounds, extra, err := a.options.Work.Callback(ctx, CallbackWork{Record: held.Record, Anchor: held.Operation, Request: httpReq,
		Outputs: evidenceFor(a.options.Store, a.options.Catalog, a.options.SlotKey, held.Record.ID)})
	if errors.Is(err, ErrUnplannedBody) {
		return nil, denyReason(v1.CodeGrantScopeExceeded, ReasonBodyNotApproved, method, target, err)
	}
	if err != nil {
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	expected := approvedBounds(approval)
	if !validBounds(bounds) || !reflect.DeepEqual(bounds, expected) {
		return nil, denyReason(v1.CodeGrantScopeExceeded, ReasonBoundsMismatch, method, target, nil)
	}
	if _, ok := plannedRoute(a.options.Catalog, approval, check); !ok {
		return nil, denyReason(v1.CodeGrantScopeExceeded, ReasonRouteNotPlanned, method, target, nil)
	}
	for _, c := range extra {
		if !contains(a.options.Catalog, approval, c) {
			return nil, denyReason(v1.CodeGrantScopeExceeded, ReasonCheckNotApproved, method, target, nil)
		}
	}
	checks = append(checks, extra...)
	if err := checkDeleteOnly(ctx, a.options.Store, approval, checks, method, target); err != nil {
		return nil, err
	}
	id, err := resources.ParseResource(check.Target)
	if err != nil {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	component, err := a.options.Router.ComponentFor(ctx, id.Type())
	if err != nil || !model.ValidComponentName(component) || component == approval.Submitter || component == a.options.Submitter {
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
		return nil, denyReason(v1.CodeGrantScopeExceeded, ReasonApprovalChanged, method, target, nil)
	}
	if _, err := model.CheckAncestors(ctx, a.options.Store, latest, a.options.Now()); err != nil {
		return nil, deny(model.AncestorDenialCode(err), method, target, err)
	}
	if err := checkSource(ctx, a.options.Controller, latest.Approval, method, target); err != nil {
		return nil, err
	}
	if err := checkGeneration(ctx, a.options.Store, latest, method, target); err != nil {
		return nil, err
	}
	if err := checkDeleteOnly(ctx, a.options.Store, latest.Approval, checks, method, target); err != nil {
		return nil, err
	}
	binding, fields, err := bindInput(strings.ToLower(check.Target), check.Permission, component, input)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	child, err := a.options.Store.createChildOperation(ctx, latest.ID, etag, binding, fields, req.Parent.Envelope.OperationID)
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

func (a *ProviderAuthority) verifyParent(ctx context.Context, parent ParentWork) (*model.OperationRead, error) {
	return verifyParent(ctx, a.options.Store, a.options.Identity, a.options.Now, parent)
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
	query := url.Values{"api-version": {input.APIVersion}}
	if input.Force {
		query.Set("force", "true")
	}
	u := &url.URL{Path: input.Path, RawQuery: query.Encode()}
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
	if input.ContentType != "" {
		req.Header.Set("Content-Type", input.ContentType)
	}
	if input.SystemData != "" {
		req.Header.Set("X-Ms-Arm-Resource-System-Data", input.SystemData)
	}
	return req, nil
}

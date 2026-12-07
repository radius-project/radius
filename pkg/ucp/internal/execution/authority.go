// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// ErrEnforcementDisabled prevents audit/bypass decisions from minting authority.
// Component mode alone gates execution records. Off and DryRun component modes
// never issue or check records; this inert core adds no legacy request handling.
var ErrEnforcementDisabled = errors.New("execution authority requires component enforcement")

// IdentitySource must read only verified context. In particular a DryRun request
// admitted without a verified component identity must return false.
type IdentitySource interface {
	Initiator(context.Context) (authorization.Identity, bool)
	Component(context.Context) (string, bool)
}

// SubjectResolver supplies a current, trusted identity for the recorded principal.
// It must fail if current groups cannot be resolved according to the host's
// identity policy. This package provides no group refresh mechanism. It is used
// only when the user-policy overlay is DryRun or Enforce.
type SubjectResolver interface {
	Resolve(context.Context, api.Principal) (authorization.Identity, error)
}

// PolicyEvaluator is the optional user-policy overlay, implemented by
// *authorization.PolicyRuntime. It must read mode and decisions from one fresh
// snapshot, skip resolve when Disabled, and fail when configured policy is
// unavailable or stale rather than serve an arbitrary old snapshot. A nil
// evaluator means user authorization is not configured.
type PolicyEvaluator interface {
	EvaluateChecks(resolve func() (authorization.Identity, error), checks []authorization.Check) (authorization.CheckEvaluation, error)
}

// Route identifies actual expanded work, not a caller-selected permission.
type Route struct {
	Method string
	Path   string
}

// WorkBounds are trusted resolved facts, including body-derived associations.
// TemplateDigest pins the template, not the per-operation canonical input.
type WorkBounds struct {
	Application    string
	Environment    string
	TemplateDigest string
	Recipe         *model.RecipeReference
}

// DeploymentPlan must describe complete expanded work before any side effects.
// Checks includes semantic requirements (references, administrative safety, etc.)
// that cannot be inferred from resource routes alone.
type DeploymentPlan struct {
	Bounds    WorkBounds
	Requests  []Route
	Checks    []authorization.Check
	ExpiresAt time.Time
}

// WorkResolver is a trusted engine/route adapter, not an HTTP body decoder that
// accepts asserted approval bounds. Expand must fail on incomplete expansion;
// Callback must resolve actual application/environment/recipe and additional
// checks from the routed work. No production adapter is installed by this layer.
type WorkResolver interface {
	Expand(context.Context, *http.Request) (DeploymentPlan, error)
	Callback(context.Context, *http.Request) (WorkBounds, []authorization.Check, error)
}

type recordStore interface {
	GetRecord(context.Context, string) (*model.Record, string, error)
	CreateRecord(context.Context, model.Approval, time.Time) (*model.Record, string, error)
}

// AuthorityOptions contains UCP-owned dependencies. Submitter comes from trusted
// routing configuration, never the initiating request. Requests must have the
// configured UCP path base removed, without cleaning or unescaping their paths.
// Subjects and Policy are optional: without user policy, a record binds the
// verified initiator and approved bounds and no user permission is checked.
type AuthorityOptions struct {
	Store         recordStore
	Catalog       *authorization.Catalog
	Identities    IdentitySource
	Subjects      SubjectResolver
	Work          WorkResolver
	Policy        PolicyEvaluator
	Submitter     string
	Now           func() time.Time
	ComponentMode authz.Mode
}

// Authority implements admission-time approval decisions only. It installs no
// handlers and assigns no operations. Admitted work may finish; a later
// revocation applies at the next request.
type Authority struct{ options AuthorityOptions }

// NewAuthority rejects incomplete dependencies. ComponentMode and the user
// policy mode are distinct controls: user mode is read live from Policy and
// never enables, disables or substitutes for component enforcement.
func NewAuthority(options AuthorityOptions) (*Authority, error) {
	if options.Store == nil || options.Catalog == nil || options.Identities == nil ||
		options.Work == nil || options.Now == nil ||
		!model.ValidComponentName(options.Submitter) {
		return nil, fmt.Errorf("execution authority requires trusted dependencies and a canonical submitter")
	}
	return &Authority{options: options}, nil
}

var pinnedDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Issue creates a root record only after complete expansion and, when the user
// overlay is on, user authorization. The caller cannot select submitter, subject
// or parent authority.
func (a *Authority) Issue(ctx context.Context, req *http.Request) (*model.Record, error) {
	if err := a.enabled(); err != nil {
		return nil, err
	}
	identity, verified := a.options.Identities.Initiator(ctx)
	subject, err := encodeSubject(identity.Principal)
	if !verified || err != nil {
		return nil, denial(v1.CodeInvalidAuthenticationInfo, req, err)
	}
	plan, err := a.options.Work.Expand(ctx, req)
	if err != nil {
		return nil, denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	if !validBounds(plan.Bounds) || len(plan.Requests) == 0 {
		return nil, denial(v1.CodeGrantScopeExceeded, req, nil)
	}
	now := a.options.Now()
	if !plan.ExpiresAt.After(now) || plan.ExpiresAt.After(now.Add(DefaultLifetime)) {
		return nil, denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	var routes []authorization.Check
	for _, route := range plan.Requests {
		mapped, err := a.mapRoute(route)
		if err != nil {
			return nil, denial(v1.CodeGrantScopeExceeded, req, err)
		}
		routes = append(routes, mapped...)
	}
	checks := append(slices.Clone(plan.Checks), routes...)
	approval := model.Approval{
		Subject: subject, Submitter: a.options.Submitter, Application: plan.Bounds.Application,
		Environment: plan.Bounds.Environment, TemplateDigest: plan.Bounds.TemplateDigest,
		Recipe: plan.Bounds.Recipe,
	}
	for _, check := range checks {
		if err := a.validCheck(check); err != nil {
			return nil, denial(v1.CodeGrantScopeExceeded, req, err)
		}
		approval.Bounds = append(approval.Bounds, model.ActionTarget{Action: check.Permission, Target: check.Target})
		if !slices.Contains(approval.Actions, check.Permission) {
			approval.Actions = append(approval.Actions, check.Permission)
		}
		if !slices.Contains(approval.Targets, check.Target) {
			approval.Targets = append(approval.Targets, check.Target)
		}
	}
	for _, route := range routes {
		pair := model.ActionTarget{Action: route.Permission, Target: route.Target}
		if !slices.Contains(approval.Routes, pair) {
			approval.Routes = append(approval.Routes, pair)
		}
	}
	if _, err := CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
		return identity, nil
	}, checks, req.Method, req.URL.Path); err != nil {
		return nil, err
	}
	// Policy/expansion may block. Do not let the store's default expiry renew
	// authority, or persist work whose explicit deadline has already passed.
	if !plan.ExpiresAt.After(a.options.Now()) {
		return nil, denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	record, _, err := a.options.Store.CreateRecord(ctx, approval, plan.ExpiresAt)
	if err != nil {
		return nil, denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	return record, nil
}

// CheckCallback checks authenticated submitter, immutable bounds and, when the
// user overlay is on, current user permissions. It never writes a record or extends its expiry. Parent-bearing
// records are rejected until effective-parent authorization is implemented.
func (a *Authority) CheckCallback(ctx context.Context, recordID string, req *http.Request) error {
	if err := a.enabled(); err != nil {
		return err
	}
	component, verified := a.options.Identities.Component(ctx)
	if !verified || !model.ValidComponentName(component) {
		return denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	record, _, err := a.options.Store.GetRecord(ctx, recordID)
	if err != nil {
		return denial(recordReadCode(err), req, err)
	}
	if record == nil {
		return denial(v1.CodeAuthorizationUnavailable, req, nil)
	}
	if !record.Active(a.options.Now()) {
		return denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	approval := record.Approval
	if component != approval.Submitter {
		return denial(v1.CodeAuthorizationFailed, req, nil)
	}
	if approval.ParentRecordID != "" || len(approval.Bounds) == 0 {
		return denial(v1.CodeGrantScopeExceeded, req, nil)
	}
	principal, err := decodeSubject(approval.Subject)
	if err != nil {
		return denial(v1.CodeInvalidAuthenticationInfo, req, err)
	}
	bounds, extra, err := a.options.Work.Callback(ctx, req)
	if err != nil {
		return denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	if !validBounds(bounds) || !model.SameID(bounds.Application, approval.Application) ||
		!model.SameID(bounds.Environment, approval.Environment) ||
		bounds.TemplateDigest != approval.TemplateDigest || !reflect.DeepEqual(bounds.Recipe, approval.Recipe) {
		return denial(v1.CodeGrantScopeExceeded, req, nil)
	}
	checks, err := a.mapRoute(Route{Method: req.Method, Path: req.URL.EscapedPath()})
	if err != nil {
		return denial(v1.CodeGrantScopeExceeded, req, err)
	}
	for _, check := range checks {
		if !model.ContainsPair(approval.Routes, check.Permission, check.Target) {
			return denial(v1.CodeGrantScopeExceeded, req, nil)
		}
	}
	checks = append(checks, extra...)
	for _, check := range checks {
		if !a.contains(approval, check) {
			return denial(v1.CodeGrantScopeExceeded, req, nil)
		}
	}
	if _, err := CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
		return a.resolveSubject(ctx, principal, approval.Subject, req)
	}, checks, req.Method, req.URL.Path); err != nil {
		return err
	}
	// Read last after potentially slow identity/policy resolution. A
	// revocation after this check applies at the next request.
	latest, _, err := a.options.Store.GetRecord(ctx, recordID)
	if err != nil {
		return denial(recordReadCode(err), req, err)
	}
	if latest == nil || !latest.Active(a.options.Now()) {
		return denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	if !reflect.DeepEqual(latest.Approval, approval) {
		return denial(v1.CodeGrantScopeExceeded, req, nil)
	}
	return nil
}

func recordReadCode(err error) string {
	switch {
	case errors.Is(err, &database.ErrNotFound{}):
		return v1.CodeExecutionRecordNotActive
	case errors.Is(err, &database.ErrInvalid{}):
		return v1.CodeGrantScopeExceeded
	default:
		return v1.CodeAuthorizationUnavailable
	}
}

func (a *Authority) enabled() error {
	if a.options.ComponentMode != authz.ModeEnforce {
		return ErrEnforcementDisabled
	}
	return nil
}

func (a *Authority) mapRoute(route Route) ([]authorization.Check, error) {
	if !model.SupportsInputMethod(route.Method) {
		return nil, fmt.Errorf("execution routes require a write method")
	}
	mapping, err := a.options.Catalog.MapRequest(route.Method, route.Path)
	if err != nil {
		return nil, err
	}
	if mapping.Kind != authorization.ResourceRequest || len(mapping.Checks) == 0 {
		return nil, fmt.Errorf("execution callbacks require concrete resource checks")
	}
	// Cloud credentials map to a plane rather than the actual cloud target.
	// Such routes need a separately defined cloud-target bounds protocol.
	selected := route.Path
	if route.Method == http.MethodPost {
		selected = selected[:strings.LastIndex(selected, "/")]
	}
	for _, check := range mapping.Checks {
		if strings.HasSuffix(strings.ToLower(check.Permission), "/credentials/use/action") {
			return nil, fmt.Errorf("cloud proxy bounds are not supported")
		}
		contains, err := authorization.ScopeContains(check.Target, selected)
		if err != nil || !contains {
			return nil, fmt.Errorf("execution route target must identify the selected resource")
		}
		reverse, err := authorization.ScopeContains(selected, check.Target)
		if err != nil || !reverse {
			return nil, fmt.Errorf("execution route target must identify the selected resource")
		}
	}
	return mapping.Checks, nil
}

func (a *Authority) validCheck(check authorization.Check) error {
	if err := a.options.Catalog.ValidatePermissions([]string{check.Permission}); err != nil {
		return err
	}
	_, err := authorization.ScopeContains(check.Target, check.Target)
	return err
}

func (a *Authority) contains(approval model.Approval, check authorization.Check) bool {
	if a.validCheck(check) != nil {
		return false
	}
	for _, bound := range approval.Bounds {
		if !model.SameID(bound.Action, check.Permission) {
			continue
		}
		// Exact pairs only. Scope ancestry validates canonical paths but does
		// not turn an expanded concrete target into blanket descendant access.
		within, err := authorization.ScopeContains(bound.Target, check.Target)
		if err == nil && within && model.SameID(bound.Target, check.Target) &&
			slices.Contains(approval.Actions, bound.Action) && slices.Contains(approval.Targets, bound.Target) {
			return true
		}
	}
	return false
}

// resolveSubject returns the recorded principal's current identity for the user
// overlay. Missing resolution fails closed as unavailable.
func (a *Authority) resolveSubject(ctx context.Context, principal api.Principal, recorded string, req *http.Request) (authorization.Identity, error) {
	if a.options.Subjects == nil {
		return authorization.Identity{}, fmt.Errorf("user authorization requires a subject resolver")
	}
	identity, err := a.options.Subjects.Resolve(ctx, principal)
	if err != nil {
		return identity, err
	}
	subject, err := encodeSubject(identity.Principal)
	if err != nil || subject != recorded {
		return identity, denial(v1.CodeInvalidAuthenticationInfo, req, err)
	}
	return identity, nil
}

func validBounds(bounds WorkBounds) bool {
	for _, id := range []string{bounds.Application, bounds.Environment} {
		if _, err := authorization.ScopeContains(id, id); err != nil {
			return false
		}
	}
	app, err := resources.Parse(bounds.Application)
	if err != nil || !slices.Contains([]string{"applications.core/applications", "radius.core/applications"}, strings.ToLower(app.Type())) {
		return false
	}
	env, err := resources.Parse(bounds.Environment)
	if err != nil || !slices.Contains([]string{"applications.core/environments", "radius.core/environments"}, strings.ToLower(env.Type())) ||
		!pinnedDigest.MatchString(bounds.TemplateDigest) {
		return false
	}
	if bounds.Recipe != nil {
		return bounds.Recipe.Validate() == nil
	}
	return true
}

// Subject is implementation-local persisted metadata, not a bearer grant. Its
// canonical encoding preserves principal type, issuer and subject, never groups.
func encodeSubject(principal api.Principal) (string, error) {
	if principal.Type == nil || principal.Issuer == nil || principal.Subject == nil ||
		!slices.Contains([]api.PrincipalType{api.PrincipalTypeUser, api.PrincipalTypeWorkload}, *principal.Type) ||
		strings.TrimSpace(*principal.Issuer) == "" || strings.TrimSpace(*principal.Subject) == "" ||
		!utf8.ValidString(*principal.Issuer) || !utf8.ValidString(*principal.Subject) ||
		*principal.Subject == "system:anonymous" || *principal.Subject == "system:unauthenticated" {
		return "", fmt.Errorf("invalid execution principal")
	}
	principal.DisplayName = nil
	data, err := json.Marshal(principal)
	if err != nil {
		return "", err
	}
	return "principal:v1:" + string(data), nil
}

func decodeSubject(subject string) (api.Principal, error) {
	var principal api.Principal
	data, ok := strings.CutPrefix(subject, "principal:v1:")
	if !ok {
		return principal, fmt.Errorf("unknown execution subject encoding")
	}
	if err := json.Unmarshal([]byte(data), &principal); err != nil {
		return principal, err
	}
	canonical, err := encodeSubject(principal)
	if err != nil || canonical != subject {
		return principal, fmt.Errorf("noncanonical execution subject")
	}
	return principal, nil
}

func denial(code string, req *http.Request, cause error) error {
	err := &authz.DeniedError{Code: code, Action: req.Method, Target: req.URL.Path}
	if cause != nil {
		return fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

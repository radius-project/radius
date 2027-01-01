// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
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
// ExpansionDigest, when set, pins the engine's complete expansion of that
// input, so a change that only the expansion reveals (for example a secure
// parameter value) is not the same approved work.
type WorkBounds struct {
	// Application and Environment are set only when the work names exactly
	// one of each. Applications and Environments list every application and
	// environment the work names, which may be none or several.
	Application     string
	Environment     string
	Applications    []string
	Environments    []string
	TemplateDigest  string
	ExpansionDigest string
	// PropertyReferences are body-derived resource IDs the expansion contains.
	// They add no actions or targets; nil when there are none.
	PropertyReferences []model.PropertyReference
	Recipe             *model.RecipeReference
}

// DeploymentPlan must describe complete expanded work before any side effects.
// Requests are the executable write routes. Reads are named-resource GETs the
// expansion performs; they become routes a callback may only read, admitted
// without an operation, never executable work. Checks includes semantic requirements (references, administrative
// safety, etc.) that cannot be inferred from resource routes alone.
type DeploymentPlan struct {
	Bounds   WorkBounds
	Requests []Route
	Reads    []Route
	Checks   []authorization.Check
	// Bodies pin the request body of each planned write, nested deployment
	// and action that carries one, as the deployment engine reported it.
	Bodies    []model.ApprovedBody
	ExpiresAt time.Time
	// EnvironmentScope is the cloud scope the expansion's own write of its one
	// environment declares, or nil when the expansion does not write it or
	// names no single environment. It, or else the scope the existing environment declares,
	// must declare the cloud of every cloud route.
	EnvironmentScope *CloudScope
	// AzureScope is the lowercased UCP ID of the Azure resource group the
	// deployment's provider configuration names, or empty when it names none.
	// The environment must declare Azure even when no route targets it,
	// because the engine deploys into it.
	AzureScope string
	// AWSScope is the lowercased UCP scope the deployment's AWS provider
	// configuration names, or empty when it names none.
	AWSScope string
	// EnvironmentScopes are the cloud scopes the expansion's own environment
	// writes declare, keyed by lowercased environment ID. A plan with several
	// environments and cloud work selects its cloud environment among them.
	EnvironmentScopes map[string]CloudScope
	// ExistingApplications are the applications the expansion references but
	// does not write. A root record also names the environment each one's
	// stored record names, never a claim the template makes.
	ExistingApplications []string
	// Kubernetes are the expansion's Kubernetes extension operations. Each
	// must be in the Kubernetes namespace of an environment the plan binds.
	Kubernetes []KubernetesOperation
	// EnvironmentNamespaces are the Kubernetes namespaces the expansion's own
	// environment writes name, keyed by lowercased environment ID, when the
	// plan has Kubernetes operations.
	EnvironmentNamespaces map[string]EnvironmentNamespace
	// ApplicationNamespaces are the kubernetesNamespace extension namespaces
	// the expansion's own Applications.Core application writes name, keyed by
	// lowercased application ID, when the plan has Kubernetes operations. An
	// empty one is the namespace Applications RP derives from the
	// environment's.
	ApplicationNamespaces map[string]string
}

// EnvironmentNamespace is the Kubernetes namespace an environment write names
// (see EnvironmentKubernetesNamespace). Defaulted is a write the resource
// provider gives the deployment target's default namespace; otherwise an
// empty Name binds no namespace.
type EnvironmentNamespace struct {
	Name      string
	Defaulted bool
}

// WorkResolver is a trusted engine/route adapter, not an HTTP body decoder that
// accepts asserted approval bounds. Expand must fail on incomplete expansion;
// Callback must resolve actual application/environment/recipe and additional
// checks from the routed work. PreflightResolver is the production adapter.
type WorkResolver interface {
	Expand(context.Context, *http.Request) (DeploymentPlan, error)
	Callback(context.Context, CallbackWork) (WorkBounds, []authorization.Check, error)
}

// CallbackWork is a request UCP has tied to stored state: Record is the record
// it runs under and Anchor is the operation whose lease holder made it. The
// authority reads both from its store and verifies the caller holds Anchor's
// lease before resolving; neither comes from the request.
type CallbackWork struct {
	Record  *model.Record
	Anchor  *model.Operation
	Request *http.Request
	// Outputs is the output evidence of Record's callback operations, which
	// a body's runtime slots are checked against. Nil admits no slot.
	Outputs outputEvidence
}

// CallbackAnchor names the root operation a submitter's callback runs under
// and the lease attempt the caller holds on it. The deployment engine sends
// both with every callback; see docs/architecture/ucp.md.
type CallbackAnchor struct {
	Envelope model.Envelope
	Attempt  model.Attempt
}

// ErrUnplannedBody means a callback or child body does not carry exactly the
// approved property references. Callers deny it as GrantScopeExceeded.
var ErrUnplannedBody = errors.New("request body is not the approved work")

type recordStore interface {
	GetRecord(context.Context, string) (*model.Record, string, error)
	GetOperation(context.Context, string, string) (*model.OperationRead, error)
	CreateRecord(context.Context, model.Approval, time.Time) (*model.Record, string, error)
	CreateNestedRecord(context.Context, string, string, model.Approval, time.Time) (*model.Record, string, error)
	CreateSourceRecord(context.Context, model.Approval, uint64, time.Time, Admission) (*model.Record, string, error)
	FindActiveRecord(context.Context, model.Approval) (*model.Record, string, error)
	PolicyGeneration(context.Context) (uint64, error)
	GetOwnedOutput(context.Context, string) (*model.OwnedOutput, string, error)
	ListOwnedOutputs(context.Context, model.SourceRef) ([]model.OwnedOutput, error)
	ReadPublishedControllerMappings(context.Context) (ControllerMappingState, error)
	readEvidence(context.Context, string, string) ([]model.OutputDigest, error)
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
	// SlotKey is the slot key; see RuntimeOptions.SlotKey.
	SlotKey []byte
	// Controller enables source-bound records. When nil, every record that
	// carries provenance is denied.
	Controller *ControllerSources
	// Environments reads an existing environment's cloud scope. When nil, a
	// plan with cloud routes whose expansion does not write its environment
	// is denied as unavailable.
	Environments EnvironmentScopes
	// DefaultKubernetesNamespace is the deployment target's default
	// namespace, which an environment written without a namespace is given.
	// When empty, a plan with Kubernetes extension operations that writes
	// such an environment is denied as unavailable.
	DefaultKubernetesNamespace string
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
	if err := options.Controller.validate(options.Submitter); err != nil {
		return nil, err
	}
	return &Authority{options: options}, nil
}

var pinnedDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// approvedBounds returns the work bounds an approval pins. Resolved work must
// equal them exactly, including both digests.
func approvedBounds(a model.Approval) WorkBounds {
	return WorkBounds{
		Application: a.Application, Environment: a.Environment, Applications: a.Applications, Environments: a.Environments,
		TemplateDigest: a.TemplateDigest, ExpansionDigest: a.ExpansionDigest, PropertyReferences: a.PropertyReferences, Recipe: a.Recipe,
	}
}

// Issue creates a root record only after complete expansion and, when the user
// overlay is on, user authorization. The caller cannot select submitter, subject
// or parent authority.
func (a *Authority) Issue(ctx context.Context, req *http.Request) (*model.Record, error) {
	record, _, err := a.issue(ctx, req)
	return record, err
}

// issue is Issue, also returning the new record's ETag.
func (a *Authority) issue(ctx context.Context, req *http.Request) (*model.Record, string, error) {
	if err := a.enabled(); err != nil {
		return nil, "", err
	}
	approval, expiresAt, _, err := a.plan(ctx, req, a.options.Submitter, nil)
	if err != nil {
		return nil, "", err
	}
	record, etag, err := a.options.Store.CreateRecord(ctx, approval, expiresAt)
	if err != nil {
		return nil, "", denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	return record, etag, nil
}

// Preview runs the checks Issue would run for req, in any component mode, and
// persists nothing. It returns the user-policy result and, when Issue would
// fail, the denial code it would return. It never fails: component dryRun
// logs the result and forwards the request unbound.
func (a *Authority) Preview(ctx context.Context, req *http.Request) (UserCheck, string) {
	_, _, user, err := a.plan(ctx, req, a.options.Submitter, nil)
	code := ""
	if err != nil {
		code = previewCode(err)
	}
	values := []any{"method", req.Method, "target", req.URL.Path, "wouldIssue", err == nil,
		"code", code, "userOutcome", string(user.Outcome), "userCode", user.Code, "reason", user.Reason,
		authz.LogFieldCaller, callerForLog(ctx)}
	if reason := reasonOf(err); reason != "" {
		values = append(values, authz.LogFieldReason, reason)
	}
	ucplog.FromContextOrDiscard(ctx).Info("Execution approval preview", values...)
	return user, code
}

// previewInvalid returns the message enforce would return for an invalid
// request, which names only a validated cause, and "" for any other err.
func previewInvalid(err error) string {
	if invalid, ok := errors.AsType[*invalidRequestError](err); ok {
		return invalid.Error()
	}
	return ""
}

// previewCode returns the response code enforce would return for err.
func previewCode(err error) string {
	var denied *authz.DeniedError
	var invalid *invalidRequestError
	switch {
	case errors.As(err, &denied):
		return denied.Code
	case errors.As(err, &invalid):
		if invalid.code != "" {
			return invalid.code
		}
		return v1.CodeInvalid
	case errors.Is(err, ErrAdapterUnavailable):
		return CodeExecutionAdapterUnavailable
	default:
		return v1.CodeAuthorizationUnavailable
	}
}

// IssueSource creates a root record for work the configured controller
// requests on behalf of a cluster source object. Only the controller, verified
// as the calling component, may call it, and it becomes the submitter. prov
// must come from the controller host's trusted reads, never from the request
// body; UCP checks its shape and cluster, verifies the source and owners live,
// and stores it unchanged. The initiator identity is the subject, as for
// Issue. admit is the current namespace policy; it runs before and after the
// write alongside a live source check (see Store.CreateSourceRecord).
// generation is the persisted policy generation of the snapshot admit
// evaluates (see Store.AdvancePolicyGeneration); a stale generation is denied
// as ExecutionRecordNotActive, wrapping ErrStalePolicyGeneration.
func (a *Authority) IssueSource(ctx context.Context, req *http.Request, prov model.Provenance, generation uint64, admit Admission) (*model.Record, error) {
	if err := a.enabled(); err != nil {
		return nil, err
	}
	controller := a.options.Controller
	component, verified := a.options.Identities.Component(ctx)
	if !verified || !model.ValidComponentName(component) {
		return nil, denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	if controller == nil || component != controller.Component {
		return nil, denial(v1.CodeAuthorizationFailed, req, nil)
	}
	if admit == nil {
		return nil, denial(v1.CodeGrantScopeExceeded, req, invalid("source-bound execution records require an admission check"))
	}
	// A deployment PUT pins its canonical input, so the controller's later PUT
	// under this record (see Runtime.bindSourceRecord) must send exactly the
	// input that was planned and admitted.
	rootInput, err := rootInputHash(req)
	if err != nil {
		return nil, denial(v1.CodeOperationInputMismatch, req, err)
	}
	approval, expiresAt, _, err := a.plan(ctx, req, controller.Component, &prov)
	if err != nil {
		return nil, err
	}
	approval.RootInputHash = rootInput
	var sourceErr error
	record, _, err := a.options.Store.CreateSourceRecord(ctx, approval, generation, expiresAt, func(ctx context.Context, current model.Approval) error {
		if err := admit(ctx, current); err != nil {
			return err
		}
		sourceErr = checkSource(ctx, controller, current, req.Method, req.URL.Path)
		return sourceErr
	})
	var sourceDenial *authz.DeniedError
	switch {
	case err == nil:
		return record, nil
	case errors.As(sourceErr, &sourceDenial):
		return nil, denial(sourceDenial.Code, req, err)
	case errors.Is(err, ErrStalePolicyGeneration):
		return nil, denial(v1.CodeExecutionRecordNotActive, req, err)
	case errors.Is(err, ErrNotAdmitted):
		return nil, denial(v1.CodeAuthorizationFailed, req, err)
	case errors.Is(err, &database.ErrInvalid{}):
		return nil, denial(v1.CodeGrantScopeExceeded, req, err)
	default:
		return nil, denial(v1.CodeAuthorizationUnavailable, req, err)
	}
}

// rootInputHash is the canonical input hash a deployment PUT pins as its
// record's RootInputHash; any other request pins none.
func rootInputHash(req *http.Request) (string, error) {
	if !deploymentCandidate(req, req.URL.EscapedPath()) {
		return "", nil
	}
	input, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
	if err != nil {
		return "", err
	}
	return input.Hash()
}

// plan expands req into an authorized approval for submitter and returns the
// user-policy result, which is zero when plan fails before the check. With prov it
// binds the approval to prov and checks the source before and after policy
// evaluation.
func (a *Authority) plan(ctx context.Context, req *http.Request, submitter string, prov *model.Provenance) (model.Approval, time.Time, UserCheck, error) {
	var user UserCheck
	if prov != nil {
		if err := prov.Validate(); err != nil {
			return model.Approval{}, time.Time{}, user, denial(v1.CodeGrantScopeExceeded, req, err)
		}
		p := *prov
		p.Owners = slices.Clone(p.Owners)
		prov = &p
	}
	identity, verified := a.options.Identities.Initiator(ctx)
	subject, err := encodeSubject(identity.Principal)
	if !verified || err != nil {
		return model.Approval{}, time.Time{}, user, denial(v1.CodeInvalidAuthenticationInfo, req, err)
	}
	plan, err := a.options.Work.Expand(withAzureLookupGate(ctx, a.rootAzureGate(req, identity)), req)
	if err != nil {
		return model.Approval{}, time.Time{}, user, expandError(req, err)
	}
	if err := a.bindApplicationEnvironments(ctx, req, &plan); err != nil {
		return model.Approval{}, time.Time{}, user, err
	}
	if !validBounds(plan.Bounds) {
		return model.Approval{}, time.Time{}, user, denialReason(v1.CodeGrantScopeExceeded, ReasonBoundsInvalid, req, nil)
	}
	if len(plan.Requests)+len(plan.Reads) == 0 {
		return model.Approval{}, time.Time{}, user, denialReason(v1.CodeGrantScopeExceeded, ReasonPlanEmpty, req, nil)
	}
	now := a.options.Now()
	if !plan.ExpiresAt.After(now) || plan.ExpiresAt.After(now.Add(DefaultLifetime)) {
		return model.Approval{}, time.Time{}, user, denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	routes, reads, checks, err := planChecks(a.options.Catalog, plan)
	if err != nil {
		return model.Approval{}, time.Time{}, user, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	cloudEnvironment, err := a.checkCloudScope(ctx, req, plan, checks)
	if err != nil {
		return model.Approval{}, time.Time{}, user, err
	}
	kubernetesNamespaces, err := a.checkKubernetesNamespaces(ctx, req, plan)
	if err != nil {
		return model.Approval{}, time.Time{}, user, err
	}
	approval := model.Approval{
		Subject: subject, Submitter: submitter, Provenance: prov, Application: plan.Bounds.Application,
		Environment: plan.Bounds.Environment, Applications: plan.Bounds.Applications,
		Environments: plan.Bounds.Environments, TemplateDigest: plan.Bounds.TemplateDigest,
		ExpansionDigest: plan.Bounds.ExpansionDigest, PropertyReferences: plan.Bounds.PropertyReferences,
		Bodies: plan.Bodies, Recipe: plan.Bounds.Recipe, CloudEnvironment: cloudEnvironment,
		KubernetesNamespaces: kubernetesNamespaces, PlannedAzureEnvironments: plannedAzureEnvironments(plan),
	}
	for _, check := range checks {
		if err := validCheck(a.options.Catalog, check); err != nil {
			return model.Approval{}, time.Time{}, user, denial(v1.CodeGrantScopeExceeded, req, err)
		}
		approval.Bounds = append(approval.Bounds, model.ActionTarget{Action: check.Permission, Target: check.Target})
		if !slices.Contains(approval.Actions, check.Permission) {
			approval.Actions = append(approval.Actions, check.Permission)
		}
		if !slices.Contains(approval.Targets, check.Target) {
			approval.Targets = append(approval.Targets, check.Target)
		}
	}
	for _, route := range slices.Concat(routes, reads) {
		bound := model.ActionTarget{Action: route.Permission, Target: route.Target}
		if !slices.Contains(approval.Routes, bound) {
			approval.Routes = append(approval.Routes, bound)
		}
	}
	if prov != nil {
		if err := checkSource(ctx, a.options.Controller, approval, req.Method, req.URL.Path); err != nil {
			return model.Approval{}, time.Time{}, user, err
		}
	}
	user, err = CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
		return identity, nil
	}, userChecks(checks), req.Method, req.URL.Path)
	if err != nil {
		return model.Approval{}, time.Time{}, user, err
	}
	// Policy/expansion may block. Do not let the store's default expiry renew
	// authority, or persist work whose explicit deadline has already passed.
	if !plan.ExpiresAt.After(a.options.Now()) {
		return model.Approval{}, time.Time{}, user, denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	if prov != nil {
		if err := checkSource(ctx, a.options.Controller, approval, req.Method, req.URL.Path); err != nil {
			return model.Approval{}, time.Time{}, user, err
		}
	}
	return approval, plan.ExpiresAt, user, nil
}

// IssueNested creates a narrowed child of parentRecordID for the work req
// expands to. Only the parent's submitter, verified as the calling component,
// may request it; the caller cannot select the subject, submitter, bounds or
// expiry. The parent and every ancestor must be active. The expanded work must
// have the parent's application, environment, template and recipe, and every
// check must be an exact parent pair. The child keeps the parent's subject,
// submitter and queue-wait limit and expires at the plan's expiry, clamped to
// the parent's (the parent's when the plan has none). When the user overlay is
// on, the parent's subject must still hold every child check under current
// policy. UCP writes the record with CreateNestedRecord, conditioned on the
// parent ETag read here.
//
// Denials: an unverified component is InvalidAuthenticationInfo; a component
// other than the submitter, or a policy denial, is AuthorizationFailed; an
// inactive, missing or concurrently changed parent or ancestor is
// ExecutionRecordNotActive; widened or mismatched work, an invalid chain or
// too deep a chain is GrantScopeExceeded; a deployment the resolver rejects
// as malformed is an invalidRequestError; other failures are
// AuthorizationUnavailable.
func (a *Authority) IssueNested(ctx context.Context, parentRecordID string, req *http.Request) (*model.Record, error) {
	return a.issueNested(ctx, parentRecordID, req, "", "")
}

// issueNested is IssueNested. A non-empty nestedDeployment is the planned
// parent deployment write that req, the nested deployment's own PUT, makes:
// the nested record then keeps its own pinned digests and property
// references, which must be a subset of the parent's, instead of the
// parent's, and still only parent pairs and routes.
// executor is the component that may request the child: the parent's
// submitter when empty, or the holder of the parent's anchor, which differs
// only for the deployment engine on a controller source root (see
// Authority.sourceRoot).
func (a *Authority) issueNested(ctx context.Context, parentRecordID string, req *http.Request, nestedDeployment, executor string) (*model.Record, error) {
	if err := a.enabled(); err != nil {
		return nil, err
	}
	component, verified := a.options.Identities.Component(ctx)
	if !verified || !model.ValidComponentName(component) {
		return nil, denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	parent, parentETag, err := a.options.Store.GetRecord(ctx, parentRecordID)
	if err != nil {
		return nil, denial(recordReadCode(err), req, err)
	}
	if parent == nil {
		return nil, denial(v1.CodeAuthorizationUnavailable, req, nil)
	}
	if parent.Approval.Direct {
		return nil, denial(v1.CodeGrantScopeExceeded, req, nil)
	}
	now := a.options.Now()
	if !parent.Active(now) {
		return nil, denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	p := parent.Approval
	if executor == "" {
		executor = p.Submitter
	}
	if component != executor {
		return nil, denial(v1.CodeAuthorizationFailed, req, nil)
	}
	if len(p.Bounds) == 0 {
		return nil, denialReason(v1.CodeGrantScopeExceeded, ReasonRecordHasNoBounds, req, nil)
	}
	depth, err := model.CheckAncestors(ctx, a.options.Store, parent, now)
	if err != nil {
		return nil, denial(model.AncestorDenialCode(err), req, err)
	}
	if depth+1 > model.MaxNestingDepth {
		return nil, denialReason(v1.CodeGrantScopeExceeded, ReasonNestingTooDeep, req, nil)
	}
	if err := checkSource(ctx, a.options.Controller, p, req.Method, req.URL.Path); err != nil {
		return nil, err
	}
	principal, err := decodeSubject(p.Subject)
	if err != nil {
		return nil, denial(v1.CodeInvalidAuthenticationInfo, req, err)
	}
	// The caller is the parent's engine, which UCP authorized when it issued
	// the parent; the environment's credential limits the pairs it reads.
	gate := func(context.Context) error { return nil }
	plan, err := a.options.Work.Expand(withAzureLookupGate(ctx, gate), req)
	if err != nil {
		return nil, expandError(req, err)
	}
	// A provider-requested recipe's nested deployments keep its pinned
	// recipe, which the engine's preflight cannot report.
	providerRequest := p.ProviderRequest != nil
	if providerRequest && plan.Bounds.Recipe == nil {
		plan.Bounds.Recipe = p.Recipe
	}
	// A nested record keeps its parent's applications and environments, and
	// may name only those. An application the parent names may not exist yet
	// while the parent deploys it, so a child's existing applications are
	// never read.
	if reason := nestedPlanReason(p, plan, nestedDeployment); reason != "" {
		return nil, denialReason(v1.CodeGrantScopeExceeded, reason, req, nil)
	}
	// The parent's expansion includes its nested deployments', so each
	// Kubernetes operation is in a namespace UCP approved for the parent,
	// including a provider-requested recipe's (see recipeNamespaces).
	for _, op := range plan.Kubernetes {
		if !slices.Contains(p.KubernetesNamespaces, op.Namespace) {
			return nil, denial(v1.CodeGrantScopeExceeded, req, ErrKubernetesNamespaceUnbound)
		}
	}
	// Every cloud pair must be an exact parent pair, whose cloud the parent's
	// issuance already required the environment to declare.
	routes, reads, checks, err := planChecks(a.options.Catalog, plan)
	if err != nil {
		return nil, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	approval := model.Approval{
		Subject: p.Subject, Submitter: p.Submitter, Application: p.Application, Environment: p.Environment,
		Applications: p.Applications, Environments: p.Environments, CloudEnvironment: p.CloudEnvironment,
		PlannedAzureEnvironments: p.PlannedAzureEnvironments, TemplateDigest: p.TemplateDigest, ExpansionDigest: p.ExpansionDigest,
		PropertyReferences: p.PropertyReferences, Bodies: p.Bodies, Recipe: p.Recipe,
		QueueWaitLimit: p.QueueWaitLimit, ParentRecordID: parent.ID,
		Provenance: p.Provenance, DeleteOnly: p.DeleteOnly, KubernetesNamespaces: p.KubernetesNamespaces,
		ProviderRequest: p.ProviderRequest,
	}
	if nestedDeployment != "" {
		approval.TemplateDigest, approval.ExpansionDigest = plan.Bounds.TemplateDigest, plan.Bounds.ExpansionDigest
		approval.PropertyReferences, approval.NestedDeployment = plan.Bounds.PropertyReferences, nestedDeployment
		approval.Bodies = plan.Bodies
	}
	for _, check := range checks {
		// A check that matches a planned route keeps that spelling, so the
		// child's routes are among its bounds.
		bound, ok := plannedRoute(a.options.Catalog, p, check)
		if !ok {
			bound, ok = matchPair(a.options.Catalog, p, p.Bounds, check)
		}
		if !ok {
			reason := ReasonCheckNotApproved
			if slices.Contains(routes, check) || slices.Contains(reads, check) {
				reason = ReasonRouteNotPlanned
			}
			return nil, denialReason(v1.CodeGrantScopeExceeded, reason, req, nil)
		}
		addBound(&approval, bound)
	}
	// A child's routes are parent routes: a parent's semantic check never
	// becomes a request the child may make.
	for _, route := range slices.Concat(routes, reads) {
		bound, ok := plannedRoute(a.options.Catalog, p, route)
		if !ok {
			return nil, denialReason(v1.CodeGrantScopeExceeded, ReasonRouteNotPlanned, req, nil)
		}
		addRoute(&approval, bound)
	}
	if err := checkDeleteOnly(ctx, a.options.Store, p, checks, req.Method, req.URL.Path); err != nil {
		return nil, err
	}
	expiresAt := nestedExpiry(parent, plan)
	if !expiresAt.After(now) {
		return nil, denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	// A provider-requested record's work is the environment's registered
	// recipe or the operation's managed secret, which the environment's
	// scope, not the user's rights, limits.
	if !providerRequest {
		if _, err := CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
			return resolveSubject(ctx, a.options.Subjects, principal, p.Subject, req.Method, req.URL.Path)
		}, userChecks(checks), req.Method, req.URL.Path); err != nil {
			return nil, err
		}
	}
	if err := checkSource(ctx, a.options.Controller, p, req.Method, req.URL.Path); err != nil {
		return nil, err
	}
	if !expiresAt.After(a.options.Now()) {
		return nil, denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	// The store rechecks the parent ETag and every ancestor before and after
	// the write, so a parent revoked during the user-policy check is not missed.
	record, _, err := a.options.Store.CreateNestedRecord(ctx, parent.ID, parentETag, approval, expiresAt)
	if err != nil {
		return nil, denial(createNestedCode(err), req, err)
	}
	return record, nil
}

// createNestedCode maps a CreateNestedRecord error to its denial code.
func createNestedCode(err error) string {
	switch {
	case errors.Is(err, ErrNotActive), errors.Is(err, &database.ErrConcurrency{}), errors.Is(err, &database.ErrNotFound{}):
		return v1.CodeExecutionRecordNotActive
	case errors.Is(err, &database.ErrInvalid{}):
		return v1.CodeGrantScopeExceeded
	default:
		return v1.CodeAuthorizationUnavailable
	}
}

// nestedPlanReason names the rule a nested plan fails against parent p, or
// returns "" when the plan is within it.
func nestedPlanReason(p model.Approval, plan DeploymentPlan, nestedDeployment string) string {
	switch {
	case !validBounds(plan.Bounds):
		return ReasonBoundsInvalid
	case !nestedBounds(p, plan.Bounds, nestedDeployment != ""):
		return ReasonBoundsMismatch
	case len(plan.Requests)+len(plan.Reads) == 0:
		return ReasonPlanEmpty
	case nestedDeployment != "" && !bodiesSubset(plan.Bodies, p.Bodies):
		return ReasonBodyNotApproved
	}
	return ""
}

// nestedExpiry is a nested record's expiry: its parent's, or its plan's when
// that is earlier.
func nestedExpiry(parent *model.Record, plan DeploymentPlan) time.Time {
	if !plan.ExpiresAt.IsZero() && plan.ExpiresAt.Before(parent.ExpiresAt) {
		return plan.ExpiresAt
	}
	return parent.ExpiresAt
}

// withinParentScope reports whether bounds name only applications and
// environments p names, compared as canonical IDs.
func withinParentScope(p model.Approval, bounds WorkBounds) bool {
	for _, id := range scopeIDs(bounds.Application, bounds.Applications) {
		if !model.ContainsID(p.ApplicationIDs(), id) {
			return false
		}
	}
	for _, id := range scopeIDs(bounds.Environment, bounds.Environments) {
		if !model.ContainsID(p.EnvironmentIDs(), id) {
			return false
		}
	}
	return true
}

// nestedBounds reports whether a nested record's resolved bounds fit its
// parent p. Its applications and environments must each be one of p's,
// compared as canonical IDs. A nested record for the parent's own work must
// otherwise have p's exact bounds. A nested deployment keeps p's recipe, and
// must pin its own expansion and reference only p's property references.
func nestedBounds(p model.Approval, bounds WorkBounds, deployment bool) bool {
	if !withinParentScope(p, bounds) {
		return false
	}
	if !deployment {
		expected := approvedBounds(p)
		bounds.Application, bounds.Environment = expected.Application, expected.Environment
		bounds.Applications, bounds.Environments = expected.Applications, expected.Environments
		return reflect.DeepEqual(bounds, expected)
	}
	if !reflect.DeepEqual(bounds.Recipe, p.Recipe) || !pinnedDigest.MatchString(bounds.ExpansionDigest) {
		return false
	}
	for _, ref := range bounds.PropertyReferences {
		if !slices.Contains(p.PropertyReferences, ref) {
			return false
		}
	}
	return true
}

func bodiesSubset(items, of []model.ApprovedBody) bool {
	for _, item := range items {
		if !model.ContainsBody(of, item) {
			return false
		}
	}
	return true
}

// issueNestedDeployment approves a planned nested deployment PUT the
// submitter makes while it runs anchor's operation. The PUT must map to one
// deployment write that is a planned route of the anchor's record; UCP then
// preflights the nested deployment's own body and issues a nested record for
// it with issueNested. The caller checks the anchor again once it has bound
// the deployment's operations.
func (a *Authority) issueNestedDeployment(ctx context.Context, anchor CallbackAnchor, req *http.Request, check authorization.Check) (*model.Record, error) {
	if err := a.enabled(); err != nil {
		return nil, err
	}
	component, verified := a.options.Identities.Component(ctx)
	if !verified || !model.ValidComponentName(component) {
		return nil, denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	held, err := a.anchor(ctx, component, anchor, req)
	if err != nil {
		return nil, err
	}
	bound, ok := plannedRoute(a.options.Catalog, held.Record.Approval, check)
	if !ok || !model.SameID(check.Permission, model.NestedDeploymentAction) {
		return nil, denialReason(v1.CodeGrantScopeExceeded, ReasonRouteNotPlanned, req, nil)
	}
	// The PUT must send the body the parent's approval pins for it, before
	// UCP preflights that body as the nested deployment.
	body, err := readBody(req)
	if err != nil {
		return nil, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	evidence := evidenceFor(a.options.Store, a.options.Catalog, a.options.SlotKey, held.Record.ID)
	if err := checkApprovedBodyWith(ctx, held.Record.Approval.Bodies, req.Method, req.URL.Path, body, evidence); err != nil {
		return nil, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("%w: %w", ErrUnplannedBody, err))
	}
	preflight, err := nestedPreflightRequest(req)
	if err != nil {
		return nil, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	return a.issueNested(ctx, held.Record.ID, preflight, bound.Target, a.executor(held.Record, held.Operation))
}

// nestedPreflightRequest returns the request UCP preflights for a nested
// deployment PUT. The deployment engine sends a nested deployment's
// properties as its template renders them; a Bicep module adds
// expressionEvaluationOptions with scope inner, which only affects how the
// parent evaluates the module and is removed here. Any other value, a
// duplicate key or a query other than one api-version is denied.
func nestedPreflightRequest(req *http.Request) (*http.Request, error) {
	query, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil || len(query) != 1 || len(query["api-version"]) != 1 {
		return nil, errors.New("nested deployment PUT must carry exactly one api-version")
	}
	body, err := readBody(req)
	if err != nil {
		return nil, err
	}
	if err := noDuplicateKeys(body); err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	// noDuplicateKeys rejects two spellings of the properties control name,
	// so at most one key matches it.
	propertiesKey := "properties"
	for key := range doc {
		if model.SameID(key, propertiesKey) {
			propertiesKey = key
		}
	}
	var properties map[string]json.RawMessage
	if err := json.Unmarshal(doc[propertiesKey], &properties); err != nil || properties == nil {
		return nil, errors.New("nested deployment PUT has no properties object")
	}
	for key, value := range properties {
		if !model.SameID(key, "expressionEvaluationOptions") {
			continue
		}
		var options map[string]string
		if err := json.Unmarshal(value, &options); err != nil || len(options) != 1 {
			return nil, errors.New("nested deployment expressionEvaluationOptions must be scope inner")
		}
		for name, scope := range options {
			if !model.SameID(name, "scope") || !model.SameID(scope, "inner") {
				return nil, errors.New("nested deployment expressionEvaluationOptions must be scope inner")
			}
		}
		delete(properties, key)
		if doc[propertiesKey], err = json.Marshal(properties); err != nil {
			return nil, err
		}
		if body, err = json.Marshal(doc); err != nil {
			return nil, err
		}
	}
	out := req.Clone(req.Context())
	out.URL.RawQuery = preflightAPIVersion
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	return out, nil
}

// noDuplicateKeys rejects JSON with a repeated object key at any depth, so
// the body UCP preflights cannot differ from the body a provider decodes.
// The deployment engine reads a template's control fields case-insensitively,
// so an object of control fields also may not repeat a key in another case;
// the dictionaries a template carries, such as a container's environment
// variables, are data and keep case-sensitive keys.
func noDuplicateKeys(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				name, _ := key.(string)
				if seen[name] {
					return fmt.Errorf("duplicate JSON key %q", name)
				}
				seen[name] = true
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		case json.Delim('['):
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		}
		return nil
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after JSON body")
	}
	return noControlAliases(body, deploymentDocument)
}

// controlKind is the deployment schema of a JSON value whose object keys the
// deployment engine reads case-insensitively.
type controlKind int

const (
	controlData controlKind = iota
	deploymentDocument
	deploymentProperties
	deploymentTemplate
	templateResources
	templateResource
	// namedDefinitions maps names to definition objects, such as parameters.
	namedDefinitions
	// namedData maps names to data values, such as variables.
	namedData
	definition
)

// noControlAliases rejects an object of kind's control fields that repeats a
// key in another case, at any depth of the deployment schema.
func noControlAliases(raw json.RawMessage, kind controlKind) error {
	if kind == controlData {
		return nil
	}
	if kind == templateResources {
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) == nil {
			for _, item := range list {
				if err := noControlAliases(item, templateResource); err != nil {
					return err
				}
			}
			return nil
		}
	}
	members, err := foldedMembers(raw)
	if err != nil || members == nil {
		return err
	}
	for key, value := range members {
		child := controlData
		switch kind {
		case deploymentDocument:
			if key == "properties" {
				child = deploymentProperties
			}
		case deploymentProperties:
			switch key {
			case "template":
				child = deploymentTemplate
			case "parameters":
				child = namedDefinitions
			}
		case deploymentTemplate:
			switch key {
			case "resources":
				child = templateResources
			case "parameters", "outputs":
				child = namedDefinitions
			case "variables", "functions", "definitions":
				child = namedData
			}
		case templateResources:
			child = templateResource
		case templateResource:
			var typ string
			_ = json.Unmarshal(members["type"], &typ)
			switch {
			case key == "resources":
				child = templateResources
			case key == "properties" && model.SameID(typ, "Microsoft.Resources/deployments"):
				child = deploymentProperties
			}
		case namedDefinitions:
			child = definition
		}
		if err := noControlAliases(value, child); err != nil {
			return err
		}
	}
	return nil
}

// foldedMembers returns raw's members by lowercased key, or nil when raw is
// not an object. A key repeated in another case is an error.
func foldedMembers(raw json.RawMessage) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, nil
	}
	members := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		folded := strings.ToLower(key)
		if _, ok := members[folded]; ok {
			return nil, fmt.Errorf("duplicate JSON key %q", key)
		}
		members[folded] = value
	}
	return members, nil
}

// CheckCallback checks a submitter's request made while it runs anchor's
// operation. The anchor must be a running root operation of an active record,
// assigned to the record's submitter and held by the verified caller under
// anchor's attempt: this ties the request to the deployment UCP approved and
// bound, not to anything the request asserts. The resolved work must have the
// record's exact bounds, its route must be a planned route of the record and
// every extra check an approved pair, and, when the user overlay is on, the
// recorded user must hold every check. It never writes a record or extends its
// expiry. A nested record also requires every ancestor to be active. The
// anchor, record and ancestors are checked again after the user-policy check.
//
// Denials: an unverified component is InvalidAuthenticationInfo; a component
// other than the submitter, or a policy denial, is AuthorizationFailed; a
// missing, malformed, unheld or non-root anchor is OperationNotAssigned; an
// inactive record or ancestor, or a source record issued under an older
// controller policy generation, is ExecutionRecordNotActive; an unplanned route,
// check or body is GrantScopeExceeded; other failures are
// AuthorizationUnavailable.
func (a *Authority) CheckCallback(ctx context.Context, anchor CallbackAnchor, req *http.Request) error {
	return a.checkCallback(ctx, anchor, req)
}

// checkCallback is CheckCallback. It also admits a GET of a target the
// record plans to write, the read a write implies. All other checks still
// apply, including the user's read.
func (a *Authority) checkCallback(ctx context.Context, anchor CallbackAnchor, req *http.Request) error {
	if err := a.enabled(); err != nil {
		return err
	}
	component, verified := a.options.Identities.Component(ctx)
	if !verified || !model.ValidComponentName(component) {
		return denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	held, err := a.anchor(ctx, component, anchor, req)
	if err != nil {
		return err
	}
	record := held.Record
	approval := record.Approval
	if len(approval.Bounds) == 0 {
		return denialReason(v1.CodeGrantScopeExceeded, ReasonRecordHasNoBounds, req, nil)
	}
	if _, err := model.CheckAncestors(ctx, a.options.Store, record, a.options.Now()); err != nil {
		return denial(model.AncestorDenialCode(err), req, err)
	}
	if err := checkGeneration(ctx, a.options.Store, record, req.Method, req.URL.Path); err != nil {
		return err
	}
	if err := checkSource(ctx, a.options.Controller, approval, req.Method, req.URL.Path); err != nil {
		return err
	}
	principal, err := decodeSubject(approval.Subject)
	if err != nil {
		return denial(v1.CodeInvalidAuthenticationInfo, req, err)
	}
	bounds, extra, err := a.options.Work.Callback(ctx, CallbackWork{Record: record, Anchor: held.Operation, Request: req,
		Outputs: evidenceFor(a.options.Store, a.options.Catalog, a.options.SlotKey, record.ID)})
	// A malformed resource reference is the caller's error, answered with
	// 400 like the provider's own validation; the request is not forwarded.
	if invalid, ok := errors.AsType[*invalidRequestError](err); ok {
		return invalid
	}
	if errors.Is(err, ErrUnplannedBody) {
		return denialReason(v1.CodeGrantScopeExceeded, ReasonBodyNotApproved, req, err)
	}
	if err != nil {
		return denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	// Application and environment compare as canonical IDs; every other
	// bound is exact.
	expected := approvedBounds(approval)
	same := validBounds(bounds) && sameScope(bounds, expected)
	bounds.Application, bounds.Environment = expected.Application, expected.Environment
	bounds.Applications, bounds.Environments = expected.Applications, expected.Environments
	if !same || !reflect.DeepEqual(bounds, expected) {
		return denialReason(v1.CodeGrantScopeExceeded, ReasonBoundsMismatch, req, nil)
	}
	checks, err := mapCallback(a.options.Catalog, Route{Method: req.Method, Path: req.URL.EscapedPath()})
	if err != nil {
		return denialReason(v1.CodeGrantScopeExceeded, ReasonRouteNotMapped, req, err)
	}
	for _, check := range checks {
		if _, ok := plannedRoute(a.options.Catalog, approval, check); ok {
			continue
		}
		if req.Method != http.MethodGet || len(checks) != 1 || !impliedByWrite(a.options.Catalog, approval, check) {
			return denialReason(v1.CodeGrantScopeExceeded, ReasonRouteNotPlanned, req, nil)
		}
	}
	for _, check := range extra {
		if !contains(a.options.Catalog, approval, check) {
			return denialReason(v1.CodeGrantScopeExceeded, ReasonCheckNotApproved, req, nil)
		}
	}
	checks = append(checks, extra...)
	if err := checkDeleteOnly(ctx, a.options.Store, approval, checks, req.Method, req.URL.Path); err != nil {
		return err
	}
	if approval.ProviderRequest == nil {
		if _, err := CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
			return resolveSubject(ctx, a.options.Subjects, principal, approval.Subject, req.Method, req.URL.Path)
		}, checks, req.Method, req.URL.Path); err != nil {
			return err
		}
	}
	// Read last after potentially slow identity/policy resolution. A
	// revocation or lost lease after this check applies at the next request.
	latest, err := a.anchor(ctx, component, anchor, req)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(latest.Record.Approval, approval) {
		return denialReason(v1.CodeGrantScopeExceeded, ReasonApprovalChanged, req, nil)
	}
	if _, err := model.CheckAncestors(ctx, a.options.Store, latest.Record, a.options.Now()); err != nil {
		return denial(model.AncestorDenialCode(err), req, err)
	}
	if err := checkGeneration(ctx, a.options.Store, latest.Record, req.Method, req.URL.Path); err != nil {
		return err
	}
	if err := checkSource(ctx, a.options.Controller, latest.Record.Approval, req.Method, req.URL.Path); err != nil {
		return err
	}
	return checkDeleteOnly(ctx, a.options.Store, latest.Record.Approval, checks, req.Method, req.URL.Path)
}

// impliedByWrite reports whether check reads a target that approval plans to
// write with the same resource type's write permission.
func impliedByWrite(catalog *authorization.Catalog, approval model.Approval, check authorization.Check) bool {
	prefix, ok := strings.CutSuffix(strings.ToLower(check.Permission), "/read")
	if !ok {
		return false
	}
	_, ok = plannedRoute(catalog, approval, authorization.Check{Permission: prefix + "/write", Target: check.Target})
	return ok
}

// checkPoll checks a submitter's status read of op, a callback operation UCP
// created under anchor's record that recorded the read's path from its
// provider's response. The anchor must be held, the record and its ancestors
// active and a source record issued under the current controller policy
// generation; the read adds no approval, so no user check applies.
func (a *Authority) checkPoll(ctx context.Context, anchor CallbackAnchor, req *http.Request, op *model.Operation) error {
	if err := a.enabled(); err != nil {
		return err
	}
	component, verified := a.options.Identities.Component(ctx)
	if !verified || !model.ValidComponentName(component) {
		return denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	held, err := a.anchor(ctx, component, anchor, req)
	if err != nil {
		return err
	}
	if op == nil || op.RecordID != held.Record.ID || op.ParentOperationID == "" || req.URL.EscapedPath() != req.URL.Path {
		return denialReason(v1.CodeGrantScopeExceeded, ReasonOperationNotInRecord, req, nil)
	}
	if _, err := model.CheckAncestors(ctx, a.options.Store, held.Record, a.options.Now()); err != nil {
		return denial(model.AncestorDenialCode(err), req, err)
	}
	if err := checkGeneration(ctx, a.options.Store, held.Record, req.Method, req.URL.Path); err != nil {
		return err
	}
	return checkSource(ctx, a.options.Controller, held.Record.Approval, req.Method, req.URL.Path)
}

// recheckAnchor checks again that the verified caller holds anchor.
func (a *Authority) recheckAnchor(ctx context.Context, anchor CallbackAnchor, req *http.Request) error {
	component, verified := a.options.Identities.Component(ctx)
	if !verified || !model.ValidComponentName(component) {
		return denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	_, err := a.anchor(ctx, component, anchor, req)
	return err
}

// anchor reads anchor's operation and record and requires the record to be
// active and component to be its executor, holding the lease of the record's
// root operation that UCP assigned to the executor. The executor is the
// record's submitter, except for the deployment root operation of a
// controller source record (see Authority.sourceRoot): the controller submits
// that record but the deployment engine runs it, so only the deployment
// engine may anchor callbacks on that one operation.
func (a *Authority) anchor(ctx context.Context, component string, anchor CallbackAnchor, req *http.Request) (*model.OperationRead, error) {
	read, err := a.options.Store.GetOperation(ctx, anchor.Envelope.RecordID, anchor.Envelope.OperationID)
	switch {
	case errors.Is(err, &database.ErrNotFound{}), errors.Is(err, &database.ErrInvalid{}):
		return nil, denial(v1.CodeOperationNotAssigned, req, err)
	case err != nil:
		return nil, denial(v1.CodeAuthorizationUnavailable, req, err)
	case read == nil || read.Record == nil || read.Operation == nil:
		return nil, denial(v1.CodeAuthorizationUnavailable, req, nil)
	}
	now := a.options.Now()
	record, op := read.Record, read.Operation
	// A direct record approves one provider write and anchors no callbacks.
	if record.Approval.Direct {
		return nil, denial(v1.CodeOperationNotAssigned, req, nil)
	}
	if !record.Active(now) {
		return nil, denial(v1.CodeExecutionRecordNotActive, req, nil)
	}
	executor := a.executor(record, op)
	if component != executor {
		return nil, denial(v1.CodeAuthorizationFailed, req, nil)
	}
	if record.ID != anchor.Envelope.RecordID || op.ID != anchor.Envelope.OperationID || op.RecordID != record.ID ||
		op.ParentOperationID != "" || op.Approval.AssignedComponent != executor ||
		op.Status != model.OperationRunning || op.Lease == nil || !op.Lease.HeldBy(component, anchor.Attempt, now) {
		return nil, denial(v1.CodeOperationNotAssigned, req, nil)
	}
	return read, nil
}

// executor is the component that runs op's work under record: the record's
// submitter, or the deployment engine on a controller source root.
func (a *Authority) executor(record *model.Record, op *model.Operation) string {
	if a.sourceRoot(record, op) {
		return a.options.Submitter
	}
	return record.Approval.Submitter
}

// sourceRoot reports whether op is the deployment root operation of a
// controller source record, which UCP assigns to the deployment engine rather
// than the record's submitter. Runtime.bindSourceRecord creates it for a root
// record, which pins its input; Runtime.bindNestedDeployment creates it for a
// nested deployment record under one, which pins none. Only those two create
// an operation under the derived ID.
func (a *Authority) sourceRoot(record *model.Record, op *model.Operation) bool {
	controller := a.options.Controller
	approval := record.Approval
	return controller != nil && approval.Submitter == controller.Component && approval.Provenance != nil &&
		model.PolicyBound(approval) && (approval.ParentRecordID == "") == (approval.RootInputHash != "") &&
		op.RecordID == record.ID && op.ParentOperationID == "" && op.ID == sourceRootOperationID(record.ID) &&
		op.Approval.AssignedComponent == a.options.Submitter
}

// checkGeneration denies a policy-bound record not issued under the current
// policy generation as ExecutionRecordNotActive, and a failed generation read
// as AuthorizationUnavailable.
func checkGeneration(ctx context.Context, store recordStore, record *model.Record, method, target string) error {
	if !model.PolicyBound(record.Approval) {
		return nil
	}
	current, err := store.PolicyGeneration(ctx)
	if err != nil {
		return deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if err := model.CheckPolicyGeneration(record, current); err != nil {
		return deny(v1.CodeExecutionRecordNotActive, method, target, err)
	}
	if err := checkSourcePublication(ctx, store, record); err != nil {
		return deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	return nil
}

// recordReadCode maps a record read failure to a denial code.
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

func mapRoute(catalog *authorization.Catalog, route Route) ([]authorization.Check, error) {
	if !model.SupportsInputMethod(route.Method) {
		return nil, fmt.Errorf("execution routes require a write method")
	}
	return mapRequest(catalog, route)
}

// mapCallback maps a callback route. A GET is admitted only as a read and
// creates no operation; every other callback is executable work.
func mapCallback(catalog *authorization.Catalog, route Route) ([]authorization.Check, error) {
	if route.Method == http.MethodGet {
		return mapReads(catalog, []Route{route})
	}
	return mapRoute(catalog, route)
}

// mapReads maps named-resource GETs to their read checks.
func mapReads(catalog *authorization.Catalog, reads []Route) ([]authorization.Check, error) {
	var checks []authorization.Check
	for _, read := range reads {
		if read.Method != http.MethodGet {
			return nil, fmt.Errorf("planned reads require the GET method")
		}
		mapped, err := mapRequest(catalog, read)
		if err != nil {
			return nil, err
		}
		checks = append(checks, mapped...)
	}
	return checks, nil
}

func mapRequest(catalog *authorization.Catalog, route Route) ([]authorization.Check, error) {
	mapping, err := catalog.MapRequest(route.Method, route.Path)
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

func validCheck(catalog *authorization.Catalog, check authorization.Check) error {
	if isCloudPair(check) {
		return validCloudCheck(check)
	}
	if err := catalog.ValidatePermissions([]string{check.Permission}); err != nil {
		return err
	}
	_, err := authorization.ScopeContains(check.Target, check.Target)
	return err
}

// plannedRoute returns the approval's planned route that check exactly
// matches. Only a route authorizes a request; other bounds are semantic
// checks, and a record without routes plans no requests.
func plannedRoute(catalog *authorization.Catalog, approval model.Approval, check authorization.Check) (model.ActionTarget, bool) {
	route, ok := matchPair(catalog, approval, approval.Routes, check)
	return route, ok && slices.Contains(approval.Bounds, route)
}

func contains(catalog *authorization.Catalog, approval model.Approval, check authorization.Check) bool {
	_, ok := matchPair(catalog, approval, approval.Bounds, check)
	return ok
}

// matchPair returns the pair of the approval's pairs that check exactly
// matches. A bound may be stored once per spelling, so each pair is tried.
func matchPair(catalog *authorization.Catalog, approval model.Approval, pairs []model.ActionTarget, check authorization.Check) (model.ActionTarget, bool) {
	if validCheck(catalog, check) != nil {
		return model.ActionTarget{}, false
	}
	for _, bound := range pairs {
		if !model.SameID(bound.Action, check.Permission) {
			continue
		}
		// Exact pairs only. Scope ancestry validates canonical paths but does
		// not turn an expanded concrete target into blanket descendant access.
		within := isCloudPair(check) && isCloudPair(authorization.Check{Permission: bound.Action, Target: bound.Target})
		if !within {
			contained, err := authorization.ScopeContains(bound.Target, check.Target)
			within = err == nil && contained
		}
		if within && model.SameID(bound.Target, check.Target) &&
			slices.Contains(approval.Actions, bound.Action) && slices.Contains(approval.Targets, bound.Target) {
			return bound, true
		}
	}
	return model.ActionTarget{}, false
}

// resolveSubject returns the recorded principal's current identity for the user
// overlay. Missing resolution fails closed as unavailable.
func resolveSubject(ctx context.Context, subjects SubjectResolver, principal api.Principal, recorded, method, target string) (authorization.Identity, error) {
	if subjects == nil {
		return authorization.Identity{}, fmt.Errorf("user authorization requires a subject resolver")
	}
	identity, err := subjects.Resolve(ctx, principal)
	if err != nil {
		return identity, err
	}
	subject, err := encodeSubject(identity.Principal)
	if err != nil || subject != recorded {
		return identity, deny(v1.CodeInvalidAuthenticationInfo, method, target, err)
	}
	return identity, nil
}

// validEnvironment reports whether id is one Radius environment.
func validEnvironment(id string) bool {
	if _, err := authorization.ScopeContains(id, id); err != nil {
		return false
	}
	env, err := resources.Parse(id)
	return err == nil && isEnvironmentType(env.Type())
}

// bindApplicationEnvironments adds to a plan the environment each existing
// application's stored record names, and a check of its use. It reads each
// record through the authority's own reader, never the template.
func (a *Authority) bindApplicationEnvironments(ctx context.Context, req *http.Request, plan *DeploymentPlan) error {
	if len(plan.ExistingApplications) == 0 {
		return nil
	}
	if a.options.Environments == nil {
		return denial(v1.CodeAuthorizationUnavailable, req, errors.New("an existing application's environment requires an environment reader"))
	}
	for _, application := range plan.ExistingApplications {
		environment, err := a.options.Environments.ApplicationEnvironment(ctx, application)
		switch {
		case errors.Is(err, ErrApplicationNotFound):
			return badRequest(ErrApplicationNotFound)
		case err != nil:
			return denial(v1.CodeAuthorizationUnavailable, req, err)
		case !validEnvironment(environment):
			return badRequest(ErrApplicationEnvironment)
		}
		// No body names an inferred environment, so its use is checked here,
		// as a properties.environment reference would be.
		check, err := a.options.Catalog.EnvironmentUseCheck(environment)
		if err != nil {
			return badRequest(ErrApplicationEnvironment)
		}
		if !slices.Contains(plan.Checks, check) {
			plan.Checks = append(plan.Checks, check)
		}
		plan.Bounds.Environments = appendFold(plan.Bounds.Environments, environment)
	}
	plan.Bounds.Environment = single(plan.Bounds.Environments)
	return nil
}

// scopeIDs returns set, or single when bounds from before sets existed name
// only it.
func scopeIDs(single string, set []string) []string {
	if len(set) == 0 && single != "" {
		return []string{single}
	}
	return set
}

// sameScope reports whether a and b name the same applications and
// environments, compared as canonical IDs in order.
func sameScope(a, b WorkBounds) bool {
	same := func(x, y []string) bool {
		return slices.EqualFunc(x, y, model.SameID)
	}
	return model.SameID(a.Application, b.Application) && model.SameID(a.Environment, b.Environment) &&
		same(a.Applications, b.Applications) && same(a.Environments, b.Environments)
}

// validScope reports whether set lists distinct resource IDs of one of
// types, and single is its only member when it has exactly one and empty
// otherwise. Bounds with only single, from before sets existed, are valid.
func validScope(single string, set []string, valid func(string) bool) bool {
	ids := set
	switch {
	case len(set) == 0 && single != "":
		ids = []string{single}
	case len(set) == 1 && !model.SameID(single, set[0]), len(set) != 1 && single != "":
		return false
	}
	for i, id := range ids {
		if !valid(id) || model.ContainsID(ids[:i], id) {
			return false
		}
	}
	return true
}

// validApplication reports whether id is one Radius application.
func validApplication(id string) bool {
	if _, err := authorization.ScopeContains(id, id); err != nil {
		return false
	}
	app, err := resources.Parse(id)
	return err == nil && isApplicationType(app.Type())
}

// validBounds reports whether bounds name valid, distinct applications and
// environments, any number of each, and pinned digests.
func validBounds(bounds WorkBounds) bool {
	if !validScope(bounds.Application, bounds.Applications, validApplication) ||
		!validScope(bounds.Environment, bounds.Environments, validEnvironment) ||
		!pinnedDigest.MatchString(bounds.TemplateDigest) ||
		(bounds.ExpansionDigest != "" && !pinnedDigest.MatchString(bounds.ExpansionDigest)) ||
		validPropertyReferences(bounds.PropertyReferences) != nil {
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

// codeInvalidTemplate is the engine's code for a template or parameters that
// fail its validation. UCP returns it with errInvalidTemplate, a fixed
// message, because the engine's own message can quote parameter values.
const codeInvalidTemplate = "InvalidTemplate"

var errInvalidTemplate = errors.New("Deployment template validation failed: the deployment engine rejected the template or its parameters before execution") //nolint:staticcheck // Matches the engine's message prefix.

// expandError maps an Expand failure. A deployment rejected locally as
// malformed is a caller error; its cause is dropped because it can quote
// request values, including secure ones. Incomplete expansion and deterministic
// engine rejections expose only validated reason codes; an InvalidTemplate
// rejection keeps the engine's code with a fixed message. A plane whose engine
// endpoint UCP cannot use is an unavailable adapter that names only the plane.
// Other failures are generic denials that never return engine or transport text.
func expandError(req *http.Request, err error) error {
	if errors.Is(err, ErrMalformedDeployment) {
		return badRequest(ErrMalformedDeployment)
	}
	if errors.Is(err, ErrUnsupportedDeploymentVersion) {
		return badRequest(ErrUnsupportedDeploymentVersion)
	}
	if errors.Is(err, ErrUnboundPropertyWrite) {
		return badRequest(ErrUnboundPropertyWrite)
	}
	if errors.Is(err, ErrInvalidPropertyReference) {
		return badRequest(ErrInvalidPropertyReference)
	}
	if errors.Is(err, ErrUnreportedBody) {
		return badRequest(ErrUnreportedBody)
	}
	if errors.Is(err, ErrRuntimeSlot) {
		return badRequest(ErrRuntimeSlot)
	}
	if errors.Is(err, ErrKubernetesNamespaceUnbound) {
		return badRequest(ErrKubernetesNamespaceUnbound)
	}
	if incomplete, ok := errors.AsType[*PreflightIncompleteError](err); ok {
		return badRequest(&PreflightIncompleteError{Reason: incomplete.Reason, Kubernetes: incomplete.Kubernetes})
	}
	if rejected, ok := errors.AsType[*preflight.RejectedError](err); ok &&
		rejected.StatusCode == http.StatusBadRequest &&
		(rejected.Code == "Invalid" || rejected.Code == "PreflightSideEffectBlocked") {
		return badRequest(fmt.Errorf("the deployment engine rejected the deployment: %s", rejected.Code))
	}
	if rejected, ok := errors.AsType[*preflight.RejectedError](err); ok &&
		rejected.StatusCode == http.StatusBadRequest && rejected.Code == codeInvalidTemplate {
		return &invalidRequestError{code: codeInvalidTemplate, err: errInvalidTemplate}
	}
	if unusable, ok := errors.AsType[*UnusablePlaneError](err); ok {
		return &UnusablePlaneError{Plane: unusable.Plane}
	}
	if gate, ok := errors.AsType[*azureGateError](err); ok {
		return gate.err
	}
	return denial(v1.CodeAuthorizationUnavailable, req, err)
}

// rootAzureGate returns the gate for a root deployment's Azure metadata
// lookup. The caller must hold the deployment write under user policy, as for
// any other deployment request, before UCP reads anything. The environment's
// credential, not its declared scope, limits the pairs UCP reads.
func (a *Authority) rootAzureGate(req *http.Request, identity authorization.Identity) azureLookupGate {
	return func(ctx context.Context) error {
		checks, err := mapRoute(a.options.Catalog, Route{Method: req.Method, Path: req.URL.EscapedPath()})
		if err != nil || len(checks) != 1 {
			return denial(v1.CodeGrantScopeExceeded, req, err)
		}
		_, err = CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
			return identity, nil
		}, checks, req.Method, req.URL.Path)
		return err
	}
}

func denial(code string, req *http.Request, cause error) error {
	return deny(code, req.Method, req.URL.Path, cause)
}

func deny(code, method, target string, cause error) error {
	return denyReason(code, "", method, target, cause)
}

// denialReason is denial with a closed-set reason (see reasons.go) that names
// the rule that denied the request.
func denialReason(code, reason string, req *http.Request, cause error) error {
	return denyReason(code, reason, req.Method, req.URL.Path, cause)
}

// denyReason is deny with a closed-set reason (see reasons.go) that names the
// rule that denied the request.
func denyReason(code, reason, method, target string, cause error) error {
	err := &authz.DeniedError{Code: code, Action: method, Target: target, Reason: reason}
	if cause != nil {
		return fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

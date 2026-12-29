// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
)

// ControllerSourceReader uses live reads from UCP's trusted cluster, not controller caches.
type ControllerSourceReader interface {
	model.SourceVerifier
	creationVerifier
	CaptureSource(context.Context, model.ObjectKey) (model.Provenance, error)
	LoadDeploymentInputs(context.Context, model.Provenance) (kubeauthz.DeploymentInputs, error)
}

// NamespacePolicySnapshot binds an immutable mapping to its persisted generation.
// The host publishes the pair atomically under its mapping fence.
type NamespacePolicySnapshot struct {
	Policy           *authz.NamespacePolicy
	PolicyGeneration uint64
}

// NamespacePolicySource reads snapshots compiled with the adapter's trusted
// Options.NewNamespacePolicy. The host fences calls with mapping publication.
type NamespacePolicySource func(context.Context) (NamespacePolicySnapshot, error)

// ControllerAuthority adapts controller identity and namespace mapping to B's
// execution authority. It installs no HTTP route or work expansion implementation.
type ControllerAuthority struct {
	// VerifyNamespace must use a live authoritative read. Configure it before
	// serving work; replacement cleanup fails closed without it.
	VerifyNamespace       func(context.Context, model.NamespaceKey) error
	mappingFence          sync.RWMutex
	publishedMappings     authz.NamespaceMappings
	publishedPolicy       *authz.NamespacePolicy
	mappingPublicationErr error
	authority             *Authority
	sources               ControllerSourceReader
	deletions             *ControllerSourceDeletions
	mappings              NamespacePolicySource
	component             string
	sourceAdmission       authz.Options
	// groups creates the source's mapped resource group before a record is
	// issued for it. The controller holds no group write of its own.
	groups groupEnsurer
	// coverage records successful source previews for dryRun; nil records none.
	coverage *PreviewCoverage
}

// NewControllerAuthority requires trusted source-bound work and UCP sourceOptions.
// Verified controller identity replaces caller principals; optional live user
// policy may narrow, never expand, namespace authority.
func NewControllerAuthority(options AuthorityOptions, sources ControllerSourceReader, mappings NamespacePolicySource, sourceOptions authz.Options) (*ControllerAuthority, error) {
	if sources == nil || mappings == nil || options.Controller == nil {
		return nil, fmt.Errorf("controller authority requires live sources and current namespace policy")
	}
	controller := *options.Controller
	namespace := strings.TrimSuffix(strings.TrimPrefix(controller.Component, "controller."), ".svc")
	if len(validation.IsDNS1123Label(namespace)) != 0 ||
		(authz.Identity{Component: "controller", Namespace: namespace}).String() != controller.Component {
		return nil, fmt.Errorf("controller authority requires the canonical controller token identity")
	}
	if sourceOptions.ControlPlaneNamespace != "" && sourceOptions.ControlPlaneNamespace != namespace ||
		sourceOptions.Namespace != "" && sourceOptions.Namespace != namespace {
		return nil, fmt.Errorf("source authorization namespace must match the controller identity")
	}
	// A fenced store carries the deletion markers that let B accept a
	// deleting source's stored provenance (deletionVerifier).
	controller.Verifier = sources
	fenced, ok := options.Store.(fencedStore)
	if ok {
		controller.Verifier = deletionVerifier{sources: sources, deletions: fenced.deletions, component: controller.Component}
	}
	options.Controller = &controller
	options.Identities = controllerIdentities{component: controller.Component}
	options.Subjects = namespaceSubjects{}
	a, err := NewAuthority(options)
	if err != nil {
		return nil, err
	}
	return &ControllerAuthority{
		authority: a, sources: sources, deletions: fenced.deletions, mappings: mappings, component: controller.Component,
		// Target-cluster exceptions cannot exempt control-plane sources.
		sourceAdmission: authz.Options{Namespace: namespace},
	}, nil
}

// IssueSource requires a verified controller and live source. Off and DryRun
// never mint records; complete trusted expansion remains a host prerequisite.
func (a *ControllerAuthority) IssueSource(ctx context.Context, req *http.Request, source model.ObjectKey) (*model.Record, error) {
	a.mappingFence.RLock()
	defer a.mappingFence.RUnlock()
	if err := a.authority.enabled(); err != nil {
		return nil, err
	}
	prov, err := a.captureSource(ctx, req, source)
	if err != nil {
		return nil, err
	}
	snapshot, inputs, err := a.sourceNamespacePolicy(ctx, prov, nil)
	if err != nil {
		return nil, err
	}
	if err := a.checkPublishedMapping(ctx, prov.Namespace.Name, snapshot); err != nil {
		return nil, denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	if a.groups != nil {
		// Only the source's own deployment PUT may create its group.
		if err := bindControllerDeployment(req, inputs); err != nil {
			return nil, badRequest(err)
		}
	}
	ctx = context.WithValue(ctx, controllerSourceKey{}, prov)
	var admissionErr error
	ensured := false
	record, err := a.authority.IssueSource(ctx, req, prov, snapshot.PolicyGeneration, func(ctx context.Context, approval model.Approval) error {
		if admissionErr = a.checkNamespace(ctx, approval, &snapshot); admissionErr != nil {
			return admissionErr
		}
		// Checked after the slow live reads, just before the group write, so
		// another replica's narrowing is seen. Publication and the write are
		// not one transaction: a narrowing committed in between can leave an
		// empty group, and binding refuses its record (checkSourcePublication).
		if err := a.checkPublishedMapping(ctx, prov.Namespace.Name, snapshot); err != nil {
			admissionErr = deny(v1.CodeAuthorizationUnavailable, "controller/reconcile", prov.Source.Name, err)
			return admissionErr
		}
		if ensured || a.groups == nil {
			return nil
		}
		// The work is planned and the mapping has admitted inputs.Scope, but
		// no record exists yet: the store writes it only after this first
		// admission. A group failure therefore leaves no issued record.
		if err := a.groups.Ensure(ctx, inputs.Scope, a.authorizeGroupCreate); err != nil {
			var denied *authz.DeniedError
			if errors.As(err, &denied) {
				admissionErr = err
				return admissionErr
			}
			admissionErr = denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("ensure source resource group: %w", err))
			return admissionErr
		}
		ensured = true
		return nil
	})
	// Preserve specific admission errors, including the deletion fence's,
	// across the core's AuthorizationFailed wrapper.
	if errors.Is(err, ErrSourceDeleting) {
		return nil, denial(v1.CodeSourceDeleting, req, err)
	}
	if errors.Is(err, ErrNotAdmitted) {
		var invalid *invalidRequestError
		if errors.As(admissionErr, &invalid) {
			return nil, invalid
		}
		var denied *authz.DeniedError
		if errors.As(admissionErr, &denied) {
			return nil, denial(denied.Code, req, err)
		}
	}
	return record, err
}

// authorizeGroupCreate requires user policy to let the source namespace's
// principal create the missing group, as UCP's resource group PUT would. The
// planned work never lists the group, so its checks do not cover it.
func (a *ControllerAuthority) authorizeGroupCreate(ctx context.Context, group string) error {
	mapping, err := a.authority.options.Catalog.MapRequest(http.MethodPut, group)
	if err != nil {
		return deny(v1.CodeGrantScopeExceeded, "controller/reconcile", group, err)
	}
	identity, ok := (controllerIdentities{component: a.component}).Initiator(ctx)
	if !ok {
		return deny(v1.CodeInvalidAuthenticationInfo, "controller/reconcile", group, nil)
	}
	_, err = CheckUser(ctx, a.authority.options.Policy, func() (authorization.Identity, error) {
		return identity, nil
	}, mapping.Checks, http.MethodPut, group)
	return err
}

// CheckCallback rechecks source, current policy, mapping and the held root lease.
// C3 must still revoke records to stop already queued/claimed work.
func (a *ControllerAuthority) CheckCallback(ctx context.Context, anchor CallbackAnchor, req *http.Request) error {
	a.mappingFence.RLock()
	defer a.mappingFence.RUnlock()
	if err := a.authority.enabled(); err != nil {
		return err
	}
	if a.mappingPublicationErr != nil {
		return denial(v1.CodeAuthorizationUnavailable, req, a.mappingPublicationErr)
	}
	if _, ok := (controllerIdentities{component: a.component}).Component(ctx); !ok {
		return denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	held, err := a.authority.anchor(ctx, a.component, anchor, req)
	if err != nil {
		return err
	}
	record := held.Record
	if err := a.checkRecordNamespace(ctx, record, req); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, controllerSourceKey{}, *record.Approval.Provenance)
	if err := a.authority.CheckCallback(ctx, anchor, req); err != nil {
		return err
	}
	if err := a.checkRecordNamespace(ctx, record, req); err != nil {
		return err
	}
	held, err = a.authority.anchor(ctx, a.component, anchor, req)
	if err != nil {
		return err
	}
	if _, err := model.CheckAncestors(ctx, a.authority.options.Store, held.Record, a.authority.options.Now()); err != nil {
		return denial(model.AncestorDenialCode(err), req, err)
	}
	if err := checkGeneration(ctx, a.authority.options.Store, held.Record, req.Method, req.URL.Path); err != nil {
		return err
	}
	return a.authority.recheckAnchor(ctx, anchor, req)
}

func (a *ControllerAuthority) checkRecordNamespace(ctx context.Context, record *model.Record, req *http.Request) error {
	if err := checkGeneration(ctx, a.authority.options.Store, record, req.Method, req.URL.Path); err != nil {
		return err
	}
	snapshot, err := a.namespacePolicy(ctx, nil, req.URL.Path)
	if err != nil {
		return err
	}
	if snapshot.PolicyGeneration != record.PolicyGeneration {
		return denial(v1.CodeExecutionRecordNotActive, req, ErrStalePolicyGeneration)
	}
	err = a.checkNamespace(ctx, record.Approval, &snapshot)
	if generationErr := checkGeneration(ctx, a.authority.options.Store, record, req.Method, req.URL.Path); generationErr != nil {
		return generationErr
	}
	if err != nil {
		return err
	}
	if err := a.checkPublishedMapping(ctx, record.Approval.Provenance.Namespace.Name, snapshot); err != nil {
		return denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	return nil
}

// CheckNamespace checks creation approvals against the current mapping.
// Delete-only inventory admission remains separate.
func (a *ControllerAuthority) CheckNamespace(ctx context.Context, approval model.Approval) error {
	a.mappingFence.RLock()
	defer a.mappingFence.RUnlock()
	return a.checkCurrentNamespace(ctx, approval)
}

func (a *ControllerAuthority) checkCurrentNamespace(ctx context.Context, approval model.Approval) error {
	if a.mappingPublicationErr != nil {
		return deny(v1.CodeAuthorizationUnavailable, "controller/reconcile", "", a.mappingPublicationErr)
	}
	snapshot, err := a.mappings(ctx)
	if err != nil {
		return deny(v1.CodeAuthorizationUnavailable, "controller/reconcile", approval.Application, err)
	}
	if err := a.checkNamespace(ctx, approval, &snapshot); err != nil {
		return err
	}
	err = a.checkPublishedMapping(ctx, approval.Provenance.Namespace.Name, snapshot)
	if err != nil {
		return deny(v1.CodeAuthorizationUnavailable, "controller/reconcile", approval.Provenance.Source.Name, err)
	}
	return nil
}

func (a *ControllerAuthority) checkNamespace(ctx context.Context, approval model.Approval, snapshot *NamespacePolicySnapshot) error {
	if err := a.checkApprovalSource(approval); err != nil {
		return err
	}
	current, _, err := a.sourceNamespacePolicy(ctx, *approval.Provenance, snapshot)
	if err != nil {
		return err
	}
	return checkApprovalTargets(current.Policy, approval)
}

// checkApprovalSource requires creation work bound to this controller, its
// source and the source namespace's principal.
func (a *ControllerAuthority) checkApprovalSource(approval model.Approval) error {
	const action = "controller/reconcile"
	if err := model.CheckSourceBinding(approval, a.component, a.authority.options.Controller.ClusterID); err != nil ||
		approval.Provenance == nil {
		return deny(v1.CodeGrantScopeExceeded, action, approval.Application, err)
	}
	principal, err := decodeSubject(approval.Subject)
	if err != nil || !namespacePrincipal(principal) || *principal.Subject != approval.Provenance.Namespace.Name {
		return deny(v1.CodeInvalidAuthenticationInfo, action, approval.Application, err)
	}
	if approval.DeleteOnly {
		return deny(v1.CodeGrantScopeExceeded, action, approval.Application, fmt.Errorf("delete-only work requires its separate inventory-derived admission path"))
	}
	// RecipeReference identifies an artifact, not its registered environment
	// resource. Do not treat the artifact URL as a resolved namespace reference.
	// A provider request's recipe is the one its environment registers for the
	// owner resource, which is checked instead (see checkApprovalTargets).
	if approval.Recipe != nil && approval.ProviderRequest == nil {
		return deny(v1.CodeGrantScopeExceeded, action, approval.Application, fmt.Errorf("controller recipe registration references are not resolved"))
	}
	return nil
}

// checkApprovalTargets admits the expanded application, environment and
// targets under the source namespace's mapping.
//
// A source may deploy any number of applications and environments. Every
// application's resource group and every environment must be mapped. A
// deployment of no application is checked against its targets' groups, which
// the mapping must admit as references anyway.
//
// A provider request is the source's work for the resource it names, which
// its parent's targets already included. Its own targets are what the
// environment's recipe or the managed secret create, not references the
// source wrote, so it is checked against that owner resource instead.
func checkApprovalTargets(policy *authz.NamespacePolicy, approval model.Approval) error {
	const action = "controller/reconcile"
	applications := approval.ApplicationIDs()
	targets := approval.Targets
	if approval.ProviderRequest != nil {
		targets = []string{approval.ProviderRequest.Resource}
	}
	scoped := applications
	if len(scoped) == 0 {
		scoped = targets
	}
	groups := make([]string, 0, len(scoped))
	for _, id := range scoped {
		parsed, err := resources.Parse(id)
		if err != nil {
			return deny(v1.CodeGrantScopeExceeded, action, id, err)
		}
		if group := strings.ToLower(parsed.RootScope()); !slices.Contains(groups, group) {
			groups = append(groups, group)
		}
	}
	environments := approval.EnvironmentIDs()
	if len(environments) == 0 {
		environments = []string{""}
	}
	references := append(slices.Clone(applications), targets...)
	for _, group := range groups {
		for _, environment := range environments {
			decision := policy.Check(approval.Provenance.Namespace.Name, action, authz.NamespaceTargets{
				ResourceGroup: group, Environment: environment, References: references,
			})
			if !decision.Allowed {
				return deny(v1.CodeAuthorizationFailed, action, decision.Target, nil)
			}
		}
	}
	return nil
}

// Issuance pins policy/generation, never live source inputs. It returns the
// inputs the mapping admitted.
func (a *ControllerAuthority) sourceNamespacePolicy(ctx context.Context, prov model.Provenance, snapshot *NamespacePolicySnapshot) (NamespacePolicySnapshot, kubeauthz.DeploymentInputs, error) {
	const action = "controller/reconcile"
	none := kubeauthz.DeploymentInputs{}
	if a.sourceAdmission.IsControllerSourceNamespace(prov.Namespace.Name) {
		return NamespacePolicySnapshot{}, none, controlPlaneSourceDenied(prov.Source.Name)
	}
	if prov.Source.Group != "radapp.io" || prov.Source.Kind != "DeploymentTemplate" {
		return NamespacePolicySnapshot{}, none, deny(v1.CodeGrantScopeExceeded, action, prov.Source.Name, fmt.Errorf("source type has no bound deployment input loader"))
	}
	input, err := a.sources.LoadDeploymentInputs(ctx, prov)
	if err != nil {
		return NamespacePolicySnapshot{}, none, sourceLoadError(err, func(code string) error {
			return deny(code, action, prov.Source.Name, err)
		})
	}
	targets, err := input.NamespaceTargets()
	if err != nil {
		return NamespacePolicySnapshot{}, none, deny(v1.CodeGrantScopeExceeded, action, prov.Source.Name, err)
	}
	current, err := a.namespacePolicy(ctx, snapshot, prov.Source.Name)
	if err != nil {
		return NamespacePolicySnapshot{}, none, err
	}
	decision := current.Policy.Check(prov.Namespace.Name, action, targets)
	if !decision.Allowed {
		return NamespacePolicySnapshot{}, none, deny(v1.CodeAuthorizationFailed, action, decision.Target, nil)
	}
	return current, input, nil
}

func (a *ControllerAuthority) namespacePolicy(ctx context.Context, snapshot *NamespacePolicySnapshot, target string) (NamespacePolicySnapshot, error) {
	const action = "controller/reconcile"
	var current NamespacePolicySnapshot
	var err error
	if snapshot == nil {
		current, err = a.mappings(ctx)
		if err != nil {
			return NamespacePolicySnapshot{}, deny(v1.CodeAuthorizationUnavailable, action, target, err)
		}
	} else {
		current = *snapshot
	}
	if current.Policy == nil || !model.ValidPolicyGeneration(current.PolicyGeneration) {
		return NamespacePolicySnapshot{}, deny(v1.CodeAuthorizationUnavailable, action, target,
			fmt.Errorf("namespace policy snapshot requires a policy and a valid generation"))
	}
	return current, nil
}

func sourceErrorCode(err error) string {
	if errors.Is(err, model.ErrSourceChanged) {
		return v1.CodeExecutionRecordNotActive
	}
	return v1.CodeAuthorizationUnavailable
}

// sourceLoadError maps a live source read failure: malformed source content
// is a bad request, and refuse names any other failure with sourceErrorCode.
func sourceLoadError(err error, refuse func(code string) error) error {
	if errors.Is(err, kubeauthz.ErrInvalidDeploymentInputs) {
		return badRequest(err)
	}
	return refuse(sourceErrorCode(err))
}

type controllerSourceKey struct{}

// ControllerSourceFromContext isolates captured/stored provenance, not a grant.
// WorkResolver must expand this exact source/snapshot, never unrelated request content.
func ControllerSourceFromContext(ctx context.Context) (model.Provenance, bool) {
	prov, ok := ctx.Value(controllerSourceKey{}).(model.Provenance)
	if !ok {
		return model.Provenance{}, false
	}
	prov.Owners = slices.Clone(prov.Owners)
	if prov.Snapshot != nil {
		prov.Snapshot = ptr.To(*prov.Snapshot)
	}
	if prov.Audit != nil {
		prov.Audit = ptr.To(*prov.Audit)
	}
	return prov, true
}

type controllerIdentities struct{ component string }

func (i controllerIdentities) Component(ctx context.Context) (string, bool) {
	id, ok := authz.IdentityFromContext(ctx)
	return id.String(), ok && id.Component == "controller" && id.String() == i.component
}

func (i controllerIdentities) Initiator(ctx context.Context) (authorization.Identity, bool) {
	_, verified := i.Component(ctx)
	prov, ok := ControllerSourceFromContext(ctx)
	namespace := prov.Namespace.Name
	if !verified || !ok || len(validation.IsDNS1123Label(namespace)) != 0 {
		return authorization.Identity{}, false
	}
	return namespaceIdentity(namespace), true
}

type namespaceSubjects struct{}

// ControllerSubjects resolves the namespace principals that controller source
// records carry and passes every other principal to inner, whose checks are
// unchanged. The radius-controller issuer is reserved for these principals:
// a Kubernetes issuer always has the kubernetes: prefix.
func ControllerSubjects(inner SubjectResolver) SubjectResolver {
	return controllerSubjects{inner: inner}
}

type controllerSubjects struct{ inner SubjectResolver }

func (s controllerSubjects) Resolve(ctx context.Context, principal api.Principal) (authorization.Identity, error) {
	if namespacePrincipal(principal) {
		return namespaceSubjects{}.Resolve(ctx, principal)
	}
	if s.inner == nil {
		return authorization.Identity{}, fmt.Errorf("no subject resolver accepts the principal")
	}
	return s.inner.Resolve(ctx, principal)
}

func (namespaceSubjects) Resolve(_ context.Context, principal api.Principal) (authorization.Identity, error) {
	if !namespacePrincipal(principal) {
		return authorization.Identity{}, fmt.Errorf("controller record requires a namespace workload principal")
	}
	return namespaceIdentity(*principal.Subject), nil
}

func namespacePrincipal(p api.Principal) bool {
	return p.Type != nil && *p.Type == api.PrincipalTypeWorkload &&
		p.Issuer != nil && *p.Issuer == "radius-controller" &&
		p.Subject != nil && len(validation.IsDNS1123Label(*p.Subject)) == 0
}

func namespaceIdentity(namespace string) authorization.Identity {
	typ, issuer := api.PrincipalTypeWorkload, "radius-controller"
	return authorization.Identity{Principal: api.Principal{Type: &typ, Issuer: &issuer, Subject: &namespace}}
}

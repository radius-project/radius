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
	mappings              NamespacePolicySource
	component             string
	sourceAdmission       authz.Options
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
	controller.Verifier = sources
	options.Controller = &controller
	options.Identities = controllerIdentities{component: controller.Component}
	options.Subjects = namespaceSubjects{}
	a, err := NewAuthority(options)
	if err != nil {
		return nil, err
	}
	return &ControllerAuthority{
		authority: a, sources: sources, mappings: mappings, component: controller.Component,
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
	if a.mappingPublicationErr != nil {
		return nil, denial(v1.CodeAuthorizationUnavailable, req, a.mappingPublicationErr)
	}
	if _, ok := (controllerIdentities{component: a.component}).Component(ctx); !ok {
		return nil, denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	if source.Group != "radapp.io" || source.Kind != "DeploymentTemplate" {
		return nil, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("unsupported controller source type"))
	}
	if a.sourceAdmission.IsControllerSourceNamespace(source.Namespace) {
		return nil, deny(v1.CodeAdmissionPolicyDenied, "controller/reconcile", req.URL.Path, nil)
	}
	prov, err := a.sources.CaptureSource(ctx, source)
	if err != nil {
		if errors.Is(err, kubeauthz.ErrInvalidDeploymentInputs) {
			return nil, badRequest(err)
		}
		return nil, denial(sourceErrorCode(err), req, err)
	}
	if prov.Source != source {
		return nil, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("live reader returned another source"))
	}
	snapshot, err := a.sourceNamespacePolicy(ctx, prov, nil)
	if err != nil {
		return nil, err
	}
	if err := a.checkPublishedMapping(ctx, prov.Namespace.Name, snapshot); err != nil {
		return nil, denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	ctx = context.WithValue(ctx, controllerSourceKey{}, prov)
	var admissionErr error
	record, err := a.authority.IssueSource(ctx, req, prov, snapshot.PolicyGeneration, func(ctx context.Context, approval model.Approval) error {
		if err := a.checkPublishedMapping(ctx, prov.Namespace.Name, snapshot); err != nil {
			admissionErr = deny(v1.CodeAuthorizationUnavailable, "controller/reconcile", prov.Source.Name, err)
			return admissionErr
		}
		admissionErr = a.checkNamespace(ctx, approval, &snapshot)
		return admissionErr
	})
	// Preserve specific admission errors across the core's AuthorizationFailed wrapper.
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
	if approval.Recipe != nil {
		return deny(v1.CodeGrantScopeExceeded, action, approval.Application, fmt.Errorf("controller recipe registration references are not resolved"))
	}
	current, err := a.sourceNamespacePolicy(ctx, *approval.Provenance, snapshot)
	if err != nil {
		return err
	}
	app, err := resources.Parse(approval.Application)
	if err != nil {
		return deny(v1.CodeGrantScopeExceeded, action, approval.Application, err)
	}
	decision := current.Policy.Check(approval.Provenance.Namespace.Name, action, authz.NamespaceTargets{
		ResourceGroup: app.RootScope(), Environment: approval.Environment,
		References: append([]string{approval.Application}, approval.Targets...),
	})
	if !decision.Allowed {
		return deny(v1.CodeAuthorizationFailed, action, decision.Target, nil)
	}
	return nil
}

// Issuance pins policy/generation, never live source inputs.
func (a *ControllerAuthority) sourceNamespacePolicy(ctx context.Context, prov model.Provenance, snapshot *NamespacePolicySnapshot) (NamespacePolicySnapshot, error) {
	const action = "controller/reconcile"
	if a.sourceAdmission.IsControllerSourceNamespace(prov.Namespace.Name) {
		return NamespacePolicySnapshot{}, deny(v1.CodeAdmissionPolicyDenied, action, prov.Source.Name, nil)
	}
	if prov.Source.Group != "radapp.io" || prov.Source.Kind != "DeploymentTemplate" {
		return NamespacePolicySnapshot{}, deny(v1.CodeGrantScopeExceeded, action, prov.Source.Name, fmt.Errorf("source type has no bound deployment input loader"))
	}
	input, err := a.sources.LoadDeploymentInputs(ctx, prov)
	if err != nil {
		if errors.Is(err, kubeauthz.ErrInvalidDeploymentInputs) {
			return NamespacePolicySnapshot{}, badRequest(err)
		}
		return NamespacePolicySnapshot{}, deny(sourceErrorCode(err), action, prov.Source.Name, err)
	}
	targets, err := input.NamespaceTargets()
	if err != nil {
		return NamespacePolicySnapshot{}, deny(v1.CodeGrantScopeExceeded, action, prov.Source.Name, err)
	}
	current, err := a.namespacePolicy(ctx, snapshot, prov.Source.Name)
	if err != nil {
		return NamespacePolicySnapshot{}, err
	}
	decision := current.Policy.Check(prov.Namespace.Name, action, targets)
	if !decision.Allowed {
		return NamespacePolicySnapshot{}, deny(v1.CodeAuthorizationFailed, action, decision.Target, nil)
	}
	return current, nil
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

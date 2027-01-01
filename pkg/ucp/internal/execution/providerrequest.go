/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/dynamicrp/backend/secret"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/radius-project/radius/pkg/upgrade/hashmigration"
)

// providerRequest reports whether a callback is a provider request: a write
// a resource provider makes under the operation UCP assigned to it, rather
// than a callback of the record's executor. recipe is the request's
// RecipeHeader values. Under a direct record, whose executor is the provider
// itself, only a delete is one: of the managed secret the operation's
// resource owns (see bindDirectSecretDelete) or, under that resource's
// delete, of a recipe output (see bindRecipeOutputDelete). The same holds
// under a controller source's delete-only record, whose output deletes UCP
// binds as root operations assigned to the output's provider.
func (r *Runtime) providerRequest(req *http.Request, anchor CallbackAnchor, recipe []string) bool {
	if len(recipe) > 0 {
		return true
	}
	ctx := req.Context()
	caller, verified := (model.ContextIdentity{}).VerifiedComponent(ctx)
	if !verified || caller == r.options.Submitter {
		return false
	}
	read, err := r.options.Store.GetOperation(ctx, anchor.Envelope.RecordID, anchor.Envelope.OperationID)
	if err != nil || read == nil || read.Record == nil || read.Operation == nil {
		return false
	}
	op, p := read.Operation, read.Record.Approval
	if op.Approval.AssignedComponent != caller {
		return false
	}
	if p.Direct {
		return req.Method == http.MethodDelete && op.ParentOperationID == "" && caller == p.Submitter &&
			(r.isManagedSecretOf(req, op.Approval.ResourceID) || model.IsDeleteAction(op.Approval.Action))
	}
	// UCP binds a source's output delete as a root operation of its
	// delete-only record, assigned to the output's provider.
	if p.DeleteOnly && op.ParentOperationID == "" {
		return req.Method == http.MethodDelete && caller != p.Submitter && model.IsDeleteAction(op.Approval.Action)
	}
	return op.ParentOperationID != "" && caller != p.Submitter
}

// managedSecretOf returns the ID of the managed Radius.Security/secrets
// resource that resource owns: the one secret.ManagedSecretName derives.
func managedSecretOf(resource string) (string, error) {
	owner, err := resources.ParseResource(resource)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/providers/%s/%s", owner.RootScope(), secret.SecuritySecretsResourceType, secret.ManagedSecretName(owner)), nil
}

// isManagedSecretOf reports whether req targets the managed secret resource
// owns.
func (r *Runtime) isManagedSecretOf(req *http.Request, resource string) bool {
	_, err := r.managedSecretCheck(req, resource)
	return err == nil
}

// managedSecretCheck returns req's one check, which must target the managed
// secret resource owns.
func (r *Runtime) managedSecretCheck(req *http.Request, resource string) (authorization.Check, error) {
	expected, err := managedSecretOf(resource)
	if err != nil {
		return authorization.Check{}, err
	}
	checks, err := mapRoute(r.options.Catalog, Route{Method: req.Method, Path: req.URL.EscapedPath()})
	if err != nil || len(checks) != 1 || !model.SameID(checks[0].Target, expected) {
		return authorization.Check{}, errors.New("a provider may write only the managed secret its operation's resource owns")
	}
	return checks[0], nil
}

// ownerOf returns the component that owns target's resource type.
func (r *Runtime) ownerOf(ctx context.Context, target string) (string, error) {
	id, err := resources.ParseResource(target)
	if err != nil {
		return "", err
	}
	return r.options.Router.ComponentFor(ctx, id.Type())
}

// revokeRecord revokes a record UCP issued for a request that was not bound
// or not accepted. It outlives the request's context.
func (r *Runtime) revokeRecord(ctx context.Context, id, message string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
	defer cancel()
	if _, err := r.options.Store.revoke(ctx, id); err != nil {
		ucplog.FromContextOrDiscard(ctx).Error(err, message, "recordId", id)
	}
}

// bindProviderRequest binds a write a resource provider makes while it holds
// an operation UCP assigned to it: a Bicep recipe deployment the deployment
// engine runs for the operation's resource, or the write or delete of the one
// managed secret that resource owns. The caller must be the verified
// component holding the operation's current attempt, and the operation's
// record and ancestors must be active. UCP issues a nested record for the
// request (see model.ProviderRequest) and a root operation of it assigned to
// the component that runs the work, whose envelope the request carries. The
// nested record is revoked when the request fails. Requests wait while a UCP
// pod of another release runs (see RuntimeOptions.ReleaseGate).
func (r *Runtime) bindProviderRequest(req *http.Request, anchor CallbackAnchor, recipe []string, input model.Input) (*model.Operation, callbackFinalizer, error) {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	if method != http.MethodPut && method != http.MethodDelete {
		return nil, nil, deny(v1.CodeGrantScopeExceeded, method, target, errors.New("a provider request is a write or delete"))
	}
	if reason, err := hashmigration.Wait(ctx, r.options.ReleaseGate); err != nil {
		return nil, nil, deny(v1.CodeAuthorizationUnavailable, method, target, fmt.Errorf("check for UCP pods of another release: %w", err))
	} else if reason != "" {
		return nil, nil, deny(v1.CodeAuthorizationUnavailable, method, target, fmt.Errorf("a UCP of another release may still read this request's record: %s", reason))
	}
	verifier, err := model.NewAssignedCallerVerifier(r.options.Store.Reader, model.ContextIdentity{}, r.options.Now)
	if err != nil {
		return nil, nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	held, err := verifier.VerifyHeldOperation(ctx, anchor.Envelope, anchor.Attempt, method, target)
	if err != nil {
		return nil, nil, err
	}
	parent, op := held.Record, held.Operation
	caller := op.Approval.AssignedComponent
	p := parent.Approval
	if (p.Direct || p.DeleteOnly) && len(recipe) == 0 && method == http.MethodDelete {
		if r.isManagedSecretOf(req, op.Approval.ResourceID) {
			return r.bindDirectSecretDelete(req, anchor, verifier, held, input)
		}
		return r.bindRecipeOutputDelete(req, anchor, verifier, held, input)
	}
	if p.Direct || p.DeleteOnly || caller == r.options.Submitter || caller == p.Submitter {
		return nil, nil, deny(v1.CodeGrantScopeExceeded, method, target, errors.New("provider requests are admitted only under a deployment's operation"))
	}
	depth, err := model.CheckAncestors(ctx, r.options.Store, parent, r.options.Now())
	if err != nil {
		return nil, nil, deny(model.AncestorDenialCode(err), method, target, err)
	}
	if depth+1 > model.MaxNestingDepth {
		return nil, nil, deny(v1.CodeGrantScopeExceeded, method, target, nil)
	}
	if err := checkGeneration(ctx, r.options.Store, parent, method, target); err != nil {
		return nil, nil, err
	}
	if err := checkSource(ctx, r.options.Controller, p, method, target); err != nil {
		return nil, nil, err
	}
	var approval model.Approval
	var expiresAt time.Time
	var executor string
	if len(recipe) > 0 {
		approval, expiresAt, executor, err = r.recipeRequest(req, parent, op, recipe)
	} else {
		approval, expiresAt, executor, err = r.managedSecretRequest(req, parent, op, input)
	}
	if err != nil {
		return nil, nil, err
	}
	checks, err := mapRoute(r.options.Catalog, Route{Method: method, Path: req.URL.EscapedPath()})
	if err != nil || len(checks) != 1 {
		return nil, nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	binding, fields, err := bindInput(strings.ToLower(checks[0].Target), checks[0].Permission, executor, input)
	if err != nil {
		return nil, nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	// Issuance may have read slowly; the caller must still hold the operation.
	if _, err := verifier.VerifyHeldOperation(ctx, anchor.Envelope, anchor.Attempt, method, target); err != nil {
		return nil, nil, err
	}
	_, parentETag, err := r.options.Store.GetRecord(ctx, parent.ID)
	if err != nil {
		return nil, nil, deny(recordReadCode(err), method, target, err)
	}
	nested, nestedETag, err := r.options.Store.CreateNestedRecord(ctx, parent.ID, parentETag, approval, expiresAt)
	if err != nil {
		return nil, nil, deny(createNestedCode(err), method, target, err)
	}
	revoke := func() { r.revokeRecord(ctx, nested.ID, "Failed to revoke an unbound provider request") }
	cleanup := func(cause error) (*model.Operation, callbackFinalizer, error) {
		revoke()
		return nil, nil, cause
	}
	if _, ok := plannedRoute(r.options.Catalog, nested.Approval, checks[0]); !ok {
		return cleanup(deny(v1.CodeGrantScopeExceeded, method, target, nil))
	}
	// A controller source's record is submitted by the controller, so its
	// deployment engine work runs as the record's source root (see
	// Authority.sourceRoot), as for a nested deployment.
	var nestedOp *model.Operation
	if nested.Approval.Provenance != nil && executor != nested.Approval.Submitter && executor == r.options.Submitter {
		nestedOp, err = r.options.Store.createSourceRoot(ctx, nested.ID, nestedETag, binding, fields)
	} else {
		nestedOp, _, err = r.options.Store.CreateBoundOperation(ctx, nested.ID, nestedETag, binding, fields)
	}
	if err != nil {
		return cleanup(deny(v1.CodeExecutionRecordNotActive, method, target, err))
	}
	if _, err := verifier.VerifyHeldOperation(ctx, anchor.Envelope, anchor.Attempt, method, target); err != nil {
		return cleanup(err)
	}
	if err := checkSource(ctx, r.options.Controller, nested.Approval, method, target); err != nil {
		return cleanup(err)
	}
	if err := checkGeneration(ctx, r.options.Store, nested, method, target); err != nil {
		return cleanup(err)
	}
	var recipeLogFields []any
	if len(recipe) > 0 {
		recipeLogFields = []any{
			"deploymentId", nestedOp.Approval.ResourceID, "recipeResourceId", op.Approval.ResourceID,
			"parentRecordId", parent.ID, "parentOperationId", op.ID,
			"recordId", nestedOp.RecordID, "operationId", nestedOp.ID,
		}
		ucplog.FromContextOrDiscard(ctx).Info("Bound Bicep recipe deployment to engine operation", recipeLogFields...)
	}
	// The executor finishes the nested operation itself; a request it
	// rejected leaves nothing to run. An unknown outcome may have reached it,
	// so the nested record is left to expire.
	finish := func(ctx context.Context, resp *http.Response, err error) {
		notSent := errors.Is(err, ErrEnvelopeBindingMismatch) || errors.Is(err, ErrEnvelopeBindingInvalid)
		if recipeLogFields != nil {
			outcome, status := "unknown", 0
			switch {
			case notSent:
				outcome = "notSent"
			case resp != nil:
				outcome, status = "response", resp.StatusCode
			}
			ucplog.FromContextOrDiscard(ctx).WithValues(recipeLogFields...).Info(
				"Bicep recipe deployment dispatch finished", "outcome", outcome, "statusCode", status)
		}
		if (resp != nil && resp.StatusCode >= http.StatusBadRequest) || notSent {
			revoke()
		}
	}
	return nestedOp, finish, nil
}

// recipeRequest resolves a provider's Bicep recipe deployment PUT. The
// declared recipe must be the one the declared environment, one of the
// parent's, registers for the held operation's resource type, and the
// deployment engine must own the target. The record pins the declared manifest digest
// and a digest of the submitted template, and its bounds are the preflight of
// that template, limited by the environment's cloud scope rather than by the
// parent's bounds. Its scope is the declared environment and the held
// resource's application (see recipeApplication), so the credential broker
// issues for the recipe's owner. The deployment engine is the record's
// executor.
//
// UCP does not yet read the template at the declared digest, so a provider
// that sends different content under a registered declaration is not caught
// here; the pinned template digest records what it sent. Issue #14284 tracks
// fetching and comparing that content.
func (r *Runtime) recipeRequest(req *http.Request, parent *model.Record, op *model.Operation, values []string) (model.Approval, time.Time, string, error) {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	fail := func(code string, err error) (model.Approval, time.Time, string, error) {
		return model.Approval{}, time.Time{}, "", deny(code, method, target, err)
	}
	if r.options.Environments == nil {
		return fail(v1.CodeAuthorizationUnavailable, errors.New("environment reads are not configured"))
	}
	if method != http.MethodPut || len(values) != 1 {
		return fail(v1.CodeOperationInputMismatch, errors.New("a recipe deployment PUT must carry exactly one recipe declaration"))
	}
	decl, err := model.ParseRecipeHeader(values[0])
	if err != nil {
		return fail(v1.CodeOperationInputMismatch, err)
	}
	owner, err := resources.ParseResource(op.Approval.ResourceID)
	if err != nil || !strings.EqualFold(owner.Type(), decl.ResourceType) {
		return fail(v1.CodeGrantScopeExceeded, errors.New("the declared resource type is not the held operation's resource type"))
	}
	p := parent.Approval
	if p.ProviderRequest != nil && p.ProviderRequest.Kind != model.ProviderRequestManagedSecret {
		return fail(v1.CodeGrantScopeExceeded, errors.New("a recipe may not request another recipe"))
	}
	// The rest of the request uses the record's own spelling of the
	// environment, never the header's.
	environments := p.EnvironmentIDs()
	i := slices.IndexFunc(environments, func(id string) bool { return model.SameID(id, decl.Environment) })
	if i < 0 {
		return fail(v1.CodeGrantScopeExceeded, errors.New("the recipe's environment is not one the operation's record names"))
	}
	environment := environments[i]
	registration, err := r.options.Environments.RecipeRegistration(ctx, environment, decl.ResourceType, decl.Name)
	switch {
	case errors.Is(err, ErrEnvironmentNotFound), errors.Is(err, ErrRecipeNotRegistered):
		return fail(v1.CodeGrantScopeExceeded, err)
	case err != nil:
		return fail(v1.CodeAuthorizationUnavailable, err)
	}
	if !strings.EqualFold(registration.Kind, "bicep") || registration.TemplatePath != decl.TemplatePath {
		return fail(v1.CodeGrantScopeExceeded, errors.New("the declared recipe is not the environment's registered Bicep recipe"))
	}
	repository, pinned := recipeRepository(decl.TemplatePath)
	if pinned != "" && pinned != decl.Digest {
		return fail(v1.CodeGrantScopeExceeded, errors.New("the declared digest is not the registered recipe's digest"))
	}
	checks, err := mapRoute(r.options.Catalog, Route{Method: method, Path: req.URL.EscapedPath()})
	if err != nil || len(checks) != 1 || !model.SameID(checks[0].Permission, model.NestedDeploymentAction) {
		return fail(v1.CodeGrantScopeExceeded, err)
	}
	if component, err := r.ownerOf(ctx, checks[0].Target); err != nil || component != r.options.Submitter {
		return fail(v1.CodeAuthorizationUnavailable, err)
	}
	body, err := readBody(req)
	if err != nil {
		return fail(v1.CodeOperationInputMismatch, err)
	}
	checksum, err := templateChecksum(body)
	if err != nil {
		return fail(v1.CodeOperationInputMismatch, err)
	}
	pin := &model.RecipeReference{Reference: repository + "@" + decl.Digest, Checksum: checksum}
	if err := pin.Validate(); err != nil {
		return fail(v1.CodeGrantScopeExceeded, err)
	}
	preflight, err := nestedPreflightRequest(req)
	if err != nil {
		return fail(v1.CodeGrantScopeExceeded, err)
	}
	// The provider holds an operation UCP approved; the environment's
	// credential limits the pairs the expansion reads.
	plan, err := r.options.Work.Expand(withAzureLookupGate(ctx, func(context.Context) error { return nil }), preflight)
	if err != nil {
		return model.Approval{}, time.Time{}, "", expandError(req, err)
	}
	if !validBounds(plan.Bounds) || len(plan.Requests)+len(plan.Reads) == 0 {
		return fail(v1.CodeGrantScopeExceeded, nil)
	}
	if !withinParentScope(p, plan.Bounds) {
		return fail(v1.CodeGrantScopeExceeded, errors.New("the recipe names an application or environment its parent does not"))
	}
	routes, reads, checks, err := planChecks(r.options.Catalog, plan)
	if err != nil {
		return fail(v1.CodeGrantScopeExceeded, err)
	}
	authority, err := r.authority()
	if err != nil {
		return fail(v1.CodeAuthorizationUnavailable, err)
	}
	// The recipe's cloud work uses the declared environment's credential.
	scoped := plan
	scoped.Bounds.Environment, scoped.Bounds.Environments = environment, nil
	if _, err := authority.checkCloudScope(ctx, req, scoped, checks); err != nil {
		return model.Approval{}, time.Time{}, "", err
	}
	if slices.ContainsFunc(checks, isCloudPair) && !model.SameID(credentialEnvironment(p), environment) {
		return fail(v1.CodeGrantScopeExceeded, errors.New("the recipe's cloud work requires its environment to be the record's credential environment"))
	}
	application, err := r.recipeApplication(ctx, req, p, op.Approval.ResourceID, environment)
	if err != nil {
		return model.Approval{}, time.Time{}, "", err
	}
	namespaces, err := r.recipeNamespaces(ctx, req, plan, application, environment)
	if err != nil {
		return model.Approval{}, time.Time{}, "", err
	}
	approval := inheritScope(parent)
	approval.Environment, approval.Environments = environment, nil
	approval.PlannedAzureEnvironments = model.PlannedWithin(approval.PlannedAzureEnvironments, approval.EnvironmentIDs())
	approval.Application, approval.Applications = application, nil
	approval.KubernetesNamespaces = namespaces
	approval.TemplateDigest, approval.ExpansionDigest = plan.Bounds.TemplateDigest, plan.Bounds.ExpansionDigest
	approval.PropertyReferences, approval.Bodies, approval.Recipe = plan.Bounds.PropertyReferences, plan.Bodies, pin
	approval.ProviderRequest = &model.ProviderRequest{Kind: model.ProviderRequestRecipe, Component: op.Approval.AssignedComponent,
		OperationID: op.ID, Resource: op.Approval.ResourceID}
	for _, check := range checks {
		if err := validCheck(r.options.Catalog, check); err != nil {
			return fail(v1.CodeGrantScopeExceeded, err)
		}
		addBound(&approval, model.ActionTarget{Action: check.Permission, Target: check.Target})
	}
	for _, route := range slices.Concat(routes, reads) {
		addRoute(&approval, model.ActionTarget{Action: route.Permission, Target: route.Target})
	}
	expiresAt := nestedExpiry(parent, plan)
	if !expiresAt.After(r.options.Now()) {
		return fail(v1.CodeExecutionRecordNotActive, nil)
	}
	return approval, expiresAt, r.options.Submitter, nil
}

// recipeApplication is the application of the recipe's owner, the held
// operation's resource: the application its approved body references, else
// the parent's only application. An application of another environment is
// denied when the owner's body references it and otherwise dropped, as is an
// application that does not exist; the recipe is then environment-scoped.
func (r *Runtime) recipeApplication(ctx context.Context, req *http.Request, p model.Approval, resource, environment string) (string, error) {
	method, target := req.Method, req.URL.Path
	var referenced []string
	for _, ref := range p.PropertyReferences {
		if model.SameID(ref.Source, resource) && strings.EqualFold(ref.Path, "/properties/application") && !model.ContainsID(referenced, ref.Target) {
			referenced = append(referenced, ref.Target)
		}
	}
	application := ""
	switch {
	case len(referenced) > 1:
		return "", deny(v1.CodeGrantScopeExceeded, method, target, errors.New("the recipe's owner references several applications"))
	case len(referenced) == 1:
		application = referenced[0]
	case len(p.ApplicationIDs()) == 1:
		application = p.ApplicationIDs()[0]
	default:
		return "", nil
	}
	if !model.ContainsID(p.ApplicationIDs(), application) {
		return "", deny(v1.CodeGrantScopeExceeded, method, target, errors.New("the recipe's application is not one the operation's record names"))
	}
	owner, err := r.options.Environments.ApplicationEnvironment(ctx, application)
	switch {
	case errors.Is(err, ErrApplicationNotFound):
		return "", nil
	case err != nil:
		return "", deny(v1.CodeAuthorizationUnavailable, method, target, err)
	case owner == "" || model.SameID(owner, environment):
		return application, nil
	case len(referenced) == 1:
		return "", deny(v1.CodeGrantScopeExceeded, method, target, errors.New("the recipe's application belongs to another environment"))
	}
	return "", nil
}

// recipeNamespaces approves the Kubernetes namespaces of a recipe's
// Kubernetes extension resources. The recipe runs as the declared
// environment's template identity (see model.OriginFor), whose RBAC reaches
// only that environment's namespace and the namespace of the recipe's
// application. Each namespace must be the environment's or the application's
// resolved namespace. It returns the sorted, distinct namespaces, which the
// credential broker requires before it issues the identity's token.
func (r *Runtime) recipeNamespaces(ctx context.Context, req *http.Request, plan DeploymentPlan, application, environment string) ([]string, error) {
	if len(plan.Kubernetes) == 0 {
		return nil, nil
	}
	method, target := req.Method, req.URL.Path
	envNamespace, err := r.options.Environments.KubernetesNamespace(ctx, environment)
	switch {
	case errors.Is(err, ErrEnvironmentNotFound):
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	case err != nil:
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	appNamespace, resolved := "", false
	var namespaces []string
	for _, op := range plan.Kubernetes {
		if op.Namespace != envNamespace {
			if application == "" {
				return nil, badRequest(ErrKubernetesNamespaceUnbound)
			}
			if !resolved {
				appNamespace, err = r.options.Environments.ApplicationNamespace(ctx, application)
				switch {
				case errors.Is(err, ErrApplicationNotFound):
				case err != nil:
					return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
				}
				resolved = true
			}
			if appNamespace == "" || op.Namespace != appNamespace {
				return nil, badRequest(ErrKubernetesNamespaceUnbound)
			}
		}
		namespaces = append(namespaces, op.Namespace)
	}
	slices.Sort(namespaces)
	return slices.Compact(namespaces), nil
}

// managedSecretRequest resolves a provider's write or delete of the managed
// Radius.Security/secrets resource that the operation's resource owns: the
// one target secret.ManagedSecretName derives from that resource. A write
// must name one of the parent's environments. The secret type's provider
// is the record's executor.
func (r *Runtime) managedSecretRequest(req *http.Request, parent *model.Record, op *model.Operation, input model.Input) (model.Approval, time.Time, string, error) {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	fail := func(code string, err error) (model.Approval, time.Time, string, error) {
		return model.Approval{}, time.Time{}, "", deny(code, method, target, err)
	}
	p := parent.Approval
	if p.ProviderRequest != nil {
		return fail(v1.CodeGrantScopeExceeded, errors.New("a provider request may not request a managed secret"))
	}
	check, err := r.managedSecretCheck(req, op.Approval.ResourceID)
	if err != nil {
		return fail(v1.CodeGrantScopeExceeded, err)
	}
	action := model.ManagedSecretWriteAction
	if method == http.MethodDelete {
		action = model.ManagedSecretDeleteAction
	}
	if !model.SameID(check.Permission, action) {
		return fail(v1.CodeGrantScopeExceeded, nil)
	}
	if method == http.MethodPut {
		environment, err := bodyEnvironment(input.Body)
		if err != nil || !model.ContainsID(p.EnvironmentIDs(), environment) {
			return fail(v1.CodeGrantScopeExceeded, errors.New("the managed secret must name one of the record's environments"))
		}
	}
	executor, err := r.ownerOf(ctx, check.Target)
	if err != nil || !model.ValidComponentName(executor) || executor == r.options.Submitter || executor == p.Submitter {
		return fail(v1.CodeAuthorizationUnavailable, err)
	}
	digest := sha256.Sum256(slices.Concat([]byte(method+" "+strings.ToLower(check.Target)+"\n"), input.Body))
	approval := inheritScope(parent)
	approval.TemplateDigest = "sha256:" + hex.EncodeToString(digest[:])
	approval.ProviderRequest = &model.ProviderRequest{Kind: model.ProviderRequestManagedSecret, Component: op.Approval.AssignedComponent,
		OperationID: op.ID, Resource: op.Approval.ResourceID}
	bound := model.ActionTarget{Action: check.Permission, Target: check.Target}
	addBound(&approval, bound)
	approval.Routes = []model.ActionTarget{bound}
	return approval, parent.ExpiresAt, executor, nil
}

// bindDirectSecretDelete binds the delete of the managed secret a resource
// owns, which the resource's provider makes while it holds the operation of
// the resource's direct delete (a user's `rad resource delete`). A direct
// record's executor is that provider, so the delete is not a provider request
// in the nested-record sense: a direct record has no nested records (see
// model.ValidateDirect). UCP instead issues the secret's delete, run by the
// secret type's provider (see issueCascadeDelete).
func (r *Runtime) bindDirectSecretDelete(req *http.Request, anchor CallbackAnchor, verifier *model.AssignedCallerVerifier, held *model.OperationRead, input model.Input) (*model.Operation, callbackFinalizer, error) {
	method, target := req.Method, req.URL.Path
	parent, op := held.Record, held.Operation
	if err := r.checkDirectDelete(req, held); err != nil {
		return nil, nil, err
	}
	if err := checkCascadedForce(req, held, input); err != nil {
		return nil, nil, err
	}
	check, err := r.managedSecretCheck(req, op.Approval.ResourceID)
	if err == nil && !model.SameID(check.Permission, model.ManagedSecretDeleteAction) {
		err = errors.New("a provider may delete only the managed secret its operation's resource owns")
	}
	if err != nil {
		return nil, nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	return r.issueCascadeDelete(req, anchor, verifier, parent, check, input)
}

// issueCascadeDelete issues the delete of a resource the held operation's
// resource owns. Under a controller source's delete-only record, when the
// source also owns check's target, the delete is bound as another operation
// of the source's delete-only record whose scope covers it, assigned to the
// owner of check's target: the source's cleanup then finds its receipt (see
// ControllerSourceDeletions.receipt), and the delete stays limited to what
// the source owns. That record is parent itself or, when the target was
// attributed to another application or environment than parent's resource,
// the source's record for that partition, which cleanup derived alongside
// parent. A target no inventory tracks gets its own direct record (see
// issueDirectDelete); any other target is refused (see cascadeRecord).
func (r *Runtime) issueCascadeDelete(req *http.Request, anchor CallbackAnchor, verifier *model.AssignedCallerVerifier, parent *model.Record, check authorization.Check, input model.Input) (*model.Operation, callbackFinalizer, error) {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	record, err := r.cascadeRecord(ctx, parent, check, method, target)
	if err != nil {
		return nil, nil, err
	}
	if record == nil {
		op, err := r.issueDirectDelete(req, anchor, verifier, parent, check, input)
		if err != nil {
			return nil, nil, err
		}
		return op, r.directFinalizer(op.RecordID, op.ID), nil
	}
	executor, err := r.ownerOf(ctx, check.Target)
	if err != nil || !model.ValidComponentName(executor) || executor == r.options.Submitter {
		return nil, nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	binding, fields, err := bindInput(strings.ToLower(check.Target), check.Permission, executor, input)
	if err != nil {
		return nil, nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	if _, err := verifier.VerifyHeldOperation(ctx, anchor.Envelope, anchor.Attempt, method, target); err != nil {
		return nil, nil, err
	}
	_, etag, err := r.options.Store.GetRecord(ctx, record.ID)
	if err != nil {
		return nil, nil, deny(v1.CodeExecutionRecordNotActive, method, target, err)
	}
	op, _, err := r.options.Store.CreateBoundOperation(ctx, record.ID, etag, binding, fields)
	if err != nil {
		// A record that failed its recheck after the operation was saved
		// leaves that operation committed; cancel it so it cannot be claimed.
		var committed *OperationCommittedError
		if errors.As(err, &committed) {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
			defer cancel()
			if cerr := r.options.Store.cancelOperation(cleanup, record.ID, committed.OperationID); cerr != nil {
				ucplog.FromContextOrDiscard(ctx).Error(cerr, "Failed to cancel a committed cascaded delete; it ends with its record instead",
					"recordId", record.ID, "operationId", committed.OperationID)
			}
		}
		return nil, nil, deny(v1.CodeExecutionRecordNotActive, method, target, err)
	}
	if _, err := verifier.VerifyHeldOperation(ctx, anchor.Envelope, anchor.Attempt, method, target); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
		defer cancel()
		if cerr := r.options.Store.cancelOperation(cleanup, op.RecordID, op.ID); cerr != nil {
			ucplog.FromContextOrDiscard(ctx).Error(cerr, "Failed to cancel an unsent cascaded delete; it ends with its record instead",
				"recordId", op.RecordID, "operationId", op.ID)
		}
		return nil, nil, err
	}
	return op, r.finalizer(op.RecordID, op.ID, func(_ context.Context, resp *http.Response, err error) (model.OperationStatus, []string) {
		return directOutcome(resp, err), nil
	}), nil
}

// cascadeRecord returns the delete-only record of parent's source whose scope
// covers check (see issueCascadeDelete), or nil when check's target gets its
// own direct record: parent is not a source's delete-only record, or no
// inventory tracks the target. Under a delete-only record it fails closed for
// any other target: one another source owns, one whose entry is pending,
// malformed or fenced, or one the source owns but no active record of the
// source covers. A direct record would delete those without the source's
// provenance.
func (r *Runtime) cascadeRecord(ctx context.Context, parent *model.Record, check authorization.Check, method, target string) (*model.Record, error) {
	p := parent.Approval
	if !p.DeleteOnly || p.Provenance == nil {
		return nil, nil
	}
	out, _, err := r.options.Store.GetOwnedOutput(ctx, strings.ToLower(check.Target))
	switch {
	case errors.Is(err, &database.ErrNotFound{}):
		return nil, nil
	case err != nil:
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, fmt.Errorf("read the cascaded delete's owned output: %w", err))
	case out.Origin != p.Provenance.Ref():
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, errors.New("a source's cleanup may not delete another source's output"))
	}
	checks := []authorization.Check{check}
	if checkDeleteOnly(ctx, r.options.Store, p, checks, method, target) == nil {
		return parent, nil
	}
	sibling, _, err := r.options.Store.FindDeleteOnlyRecord(ctx, p.Provenance.Ref(), p.Subject,
		model.ActionTarget{Action: check.Permission, Target: check.Target})
	switch {
	case errors.Is(err, &database.ErrNotFound{}):
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, errors.New("no active delete-only record of the source covers the cascaded delete"))
	case err != nil:
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if err := checkDeleteOnly(ctx, r.options.Store, sibling.Approval, checks, method, target); err != nil {
		return nil, err
	}
	return sibling, nil
}

// checkDirectDelete checks that held is the operation of a resource's delete
// under which a provider may delete another resource, and that its record is
// of the current generation. Under a direct record that is the operation of
// the resource's direct delete (a user's `rad resource delete`). Under a
// controller source's delete-only record it is the callback operation UCP
// assigned the resource's provider for the delete of one of the source's
// deletable owned outputs: the record's source is rechecked, and the delete
// must still be within the source's current inventory.
func (r *Runtime) checkDirectDelete(req *http.Request, held *model.OperationRead) error {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	parent, op := held.Record, held.Operation
	p := parent.Approval
	caller := op.Approval.AssignedComponent
	if method != http.MethodDelete || !model.IsDeleteAction(op.Approval.Action) {
		return deny(v1.CodeGrantScopeExceeded, method, target, errors.New("a provider may only delete the managed secret or recipe outputs of the resource it deletes"))
	}
	switch {
	case p.Direct:
		if op.ParentOperationID != "" || caller != p.Submitter ||
			len(p.Bounds) != 1 || !model.SameID(p.Bounds[0].Target, op.Approval.ResourceID) {
			return deny(v1.CodeGrantScopeExceeded, method, target, errors.New("under a direct record a provider may only delete the managed secret or recipe outputs of the resource it deletes"))
		}
	case p.DeleteOnly && p.Provenance != nil:
		if caller == p.Submitter || caller == r.options.Submitter {
			return deny(v1.CodeGrantScopeExceeded, method, target, errors.New("under a delete-only record a provider may only delete the managed secret or recipe outputs of the resource it deletes"))
		}
		if err := checkSource(ctx, r.options.Controller, p, method, target); err != nil {
			return err
		}
		checks := []authorization.Check{{Permission: op.Approval.Action, Target: op.Approval.ResourceID}}
		if err := checkDeleteOnly(ctx, r.options.Store, p, checks, method, target); err != nil {
			return err
		}
	default:
		return deny(v1.CodeGrantScopeExceeded, method, target, errors.New("a provider may delete another resource only under a direct or delete-only record"))
	}
	return checkGeneration(ctx, r.options.Store, parent, method, target)
}

// checkCascadedForce denies a forced delete a provider makes under held
// unless UCP bound held's operation to a forced delete: only a forced delete
// of the owning resource may force the deletes it cascades to. The provider
// chooses its request's force, so it cannot be the authority for it.
func checkCascadedForce(req *http.Request, held *model.OperationRead, input model.Input) error {
	if input.Force && !model.BoundForce(held.Operation) {
		return deny(v1.CodeGrantScopeExceeded, req.Method, req.URL.Path, errors.New("a provider may force a delete only under a forced delete of the resource that owns it"))
	}
	return nil
}

// issueDirectDelete issues check's delete its own direct record for parent's
// subject, run by the owner of check's target and expiring with parent, with
// the delete as its one bound, and returns the record's operation. The
// credential broker scopes it, as any direct delete, from the stored
// resource. The record does not name its parent, so revoking the parent does
// not revoke it; it closes when the delete finishes and otherwise expires
// with the parent. The caller must still hold anchor's operation.
func (r *Runtime) issueDirectDelete(req *http.Request, anchor CallbackAnchor, verifier *model.AssignedCallerVerifier, parent *model.Record, check authorization.Check, input model.Input) (*model.Operation, error) {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	executor, err := r.ownerOf(ctx, check.Target)
	if err != nil || !model.ValidComponentName(executor) || executor == r.options.Submitter {
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	binding, fields, err := bindInput(strings.ToLower(check.Target), check.Permission, executor, input)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	bound := model.ActionTarget{Action: check.Permission, Target: check.Target}
	approval := model.Approval{
		Subject: parent.Approval.Subject, Submitter: executor, Direct: true,
		Actions: []string{bound.Action}, Targets: []string{bound.Target},
		Bounds: []model.ActionTarget{bound}, Routes: []model.ActionTarget{bound},
	}
	// Issuance may have read slowly; the caller must still hold the operation.
	if _, err := verifier.VerifyHeldOperation(ctx, anchor.Envelope, anchor.Attempt, method, target); err != nil {
		return nil, err
	}
	record, etag, err := r.options.Store.CreateRecord(ctx, approval, parent.ExpiresAt)
	if err != nil {
		code := v1.CodeAuthorizationUnavailable
		if errors.Is(err, &database.ErrInvalid{}) {
			code = v1.CodeGrantScopeExceeded
		}
		return nil, deny(code, method, target, err)
	}
	revoke := func() { r.revokeRecord(ctx, record.ID, "Failed to revoke an unbound direct delete") }
	op, _, err := r.options.Store.CreateBoundOperation(ctx, record.ID, etag, binding, fields)
	if err != nil {
		revoke()
		return nil, deny(v1.CodeExecutionRecordNotActive, method, target, err)
	}
	if _, err := verifier.VerifyHeldOperation(ctx, anchor.Envelope, anchor.Attempt, method, target); err != nil {
		revoke()
		return nil, err
	}
	return op, nil
}

// bindRecipeOutputDelete binds the delete of a resource a recipe wrote, which
// the provider of the recipe's owner makes while it holds the operation of
// the owner's direct delete (a user's `rad resource delete`). UCP admits it
// only for a target whose recorded entry names that owner (see
// recordRecipeOutput): the user's delete of the owner removes what the
// owner's recipe created, and nothing else. A target with no entry is
// answered with 404 and not forwarded: no recipe UCP approved wrote it, so
// there is nothing the owner's delete may remove. An entry of another owner
// is denied. UCP issues the delete (see issueCascadeDelete), and its entry is
// removed once the delete has synchronously finished.
func (r *Runtime) bindRecipeOutputDelete(req *http.Request, anchor CallbackAnchor, verifier *model.AssignedCallerVerifier, held *model.OperationRead, input model.Input) (*model.Operation, callbackFinalizer, error) {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	parent, op := held.Record, held.Operation
	if err := r.checkDirectDelete(req, held); err != nil {
		return nil, nil, err
	}
	if err := checkCascadedForce(req, held, input); err != nil {
		return nil, nil, err
	}
	checks, err := mapRoute(r.options.Catalog, Route{Method: method, Path: req.URL.EscapedPath()})
	if err != nil || len(checks) != 1 || !model.IsDeleteAction(checks[0].Permission) || model.SameID(checks[0].Target, op.Approval.ResourceID) {
		return nil, nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	check := checks[0]
	entry, err := r.options.Store.readRecipeOutput(ctx, check.Target)
	if err != nil {
		return nil, nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if entry == nil {
		return nil, nil, &notFoundError{err: fmt.Errorf("no recipe output %q is recorded for the resource being deleted", target)}
	}
	owner := op.Approval.ResourceID
	if !model.SameID(entry.Owner, owner) {
		return nil, nil, deny(v1.CodeGrantScopeExceeded, method, target, errors.New("the target is another resource's recipe output"))
	}
	outputOp, finish, err := r.issueCascadeDelete(req, anchor, verifier, parent, check, input)
	if err != nil {
		return nil, nil, err
	}
	return outputOp, func(ctx context.Context, resp *http.Response, err error) {
		finish(ctx, resp, err)
		if err != nil || resp == nil || (resp.StatusCode != http.StatusNotFound && directOutcome(resp, nil) != model.OperationSucceeded) {
			return
		}
		if rerr := r.options.Store.removeRecipeOutput(ctx, check.Target, owner); rerr != nil {
			ucplog.FromContextOrDiscard(ctx).Error(rerr, "Failed to remove a deleted recipe output's entry", "resourceId", check.Target)
		}
	}, nil
}

// inheritScope returns a provider request's approval with parent's subject,
// submitter, scope and provenance. A controller source's request keeps its
// source, so its record is rechecked against that source and its policy
// generation, and what it creates is inventoried for the source.
func inheritScope(parent *model.Record) model.Approval {
	p := parent.Approval
	return model.Approval{
		Subject: p.Subject, Submitter: p.Submitter, Provenance: p.Provenance, Application: p.Application, Environment: p.Environment,
		Applications: slices.Clone(p.Applications), Environments: slices.Clone(p.Environments), CloudEnvironment: p.CloudEnvironment,
		PlannedAzureEnvironments: slices.Clone(p.PlannedAzureEnvironments),
		KubernetesNamespaces:     slices.Clone(p.KubernetesNamespaces), QueueWaitLimit: p.QueueWaitLimit, ParentRecordID: parent.ID,
	}
}

func addRoute(approval *model.Approval, route model.ActionTarget) {
	if !slices.Contains(approval.Routes, route) {
		approval.Routes = append(approval.Routes, route)
	}
}

func addBound(approval *model.Approval, bound model.ActionTarget) {
	if slices.Contains(approval.Bounds, bound) {
		return
	}
	approval.Bounds = append(approval.Bounds, bound)
	if !slices.Contains(approval.Actions, bound.Action) {
		approval.Actions = append(approval.Actions, bound.Action)
	}
	if !slices.Contains(approval.Targets, bound.Target) {
		approval.Targets = append(approval.Targets, bound.Target)
	}
}

// credentialEnvironment is the environment whose credential the broker
// issues for a record's cloud work (see broker cloudApproval).
func credentialEnvironment(a model.Approval) string {
	if a.Environment != "" {
		return a.Environment
	}
	if ids := a.EnvironmentIDs(); len(ids) == 1 {
		return ids[0]
	}
	return a.CloudEnvironment
}

// recipeRepository splits an OCI template path into its repository and the
// digest it pins, if any; a tag is dropped.
func recipeRepository(path string) (repository, digest string) {
	if repo, d, ok := strings.Cut(path, "@"); ok {
		return repo, d
	}
	if i := strings.LastIndex(path, ":"); i > strings.LastIndex(path, "/") {
		return path[:i], ""
	}
	return path, ""
}

// templateChecksum returns the sha256 digest of the canonical JSON of a
// deployment body's properties.template.
func templateChecksum(body []byte) (string, error) {
	if err := noDuplicateKeys(body); err != nil {
		return "", err
	}
	properties := jsonMembers([]json.RawMessage{body}, "properties")
	templates := jsonMembers(properties, "template")
	if len(properties) != 1 || len(templates) != 1 {
		return "", errors.New("a recipe deployment must carry exactly one inline template")
	}
	canonical, err := model.CanonicalJSON(templates[0])
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// bodyEnvironment returns a resource body's properties.environment.
func bodyEnvironment(body []byte) (string, error) {
	values := jsonMembers(jsonMembers([]json.RawMessage{body}, "properties"), "environment")
	if len(values) != 1 {
		return "", errors.New("the body must name exactly one environment")
	}
	var environment string
	if err := json.Unmarshal(values[0], &environment); err != nil || environment == "" {
		return "", errors.New("the body's environment must be a resource ID")
	}
	return environment, nil
}

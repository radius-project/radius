// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package userauth wires the experimental user RBAC API into the UCP listener.
package userauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/authzcheck"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const settingsPath = "/providers/radius.core/authorizationsettings/default"

// Options explicitly enables the prototype. Existing installations are unaffected.
type Options struct {
	Enabled bool `yaml:"enabled"`
	// KubernetesIssuer must identify this cluster, not just "kubernetes".
	KubernetesIssuer string `yaml:"kubernetesIssuer"`
	// AcceptIncompleteHistory is a visible POC-only waiver, not a production default.
	AcceptIncompleteHistory bool `yaml:"acceptIncompleteHistory"`
	// BootstrapAdministrators ("user:<name>" or "group:<name>") become radius-administrator at "/" on first start.
	BootstrapAdministrators []string `yaml:"bootstrapAdministrators"`
	// Mode is the starting user RBAC mode on first start. It defaults to Enforce.
	Mode string `yaml:"mode"`
}

// Runtime owns the policy store and cache for one UCP frontend.
type Runtime struct {
	Options       Options
	PathBase      string
	DB            database.Client
	Catalog       *authorization.Catalog
	Store         *authorization.PolicyStore
	Cache         *authorization.PolicyCache
	Kube          kubernetes.Interface
	ComponentMode authz.Mode
}

// New constructs the runtime without creating policy or launching goroutines.
func New(db database.Client, client kubernetes.Interface, options Options, pathBase string, mode authz.Mode) (*Runtime, error) {
	if !strings.HasPrefix(options.KubernetesIssuer, "kubernetes:") || strings.TrimPrefix(options.KubernetesIssuer, "kubernetes:") == "" {
		return nil, fmt.Errorf("userAuthorization.kubernetesIssuer must include a cluster trust domain")
	}
	if client == nil || mode == authz.ModeOff {
		return nil, fmt.Errorf("user RBAC requires Kubernetes and authenticated internal transport")
	}
	catalog, err := authorization.NewCatalog(nil)
	if err != nil {
		return nil, err
	}
	r := &Runtime{Options: options, PathBase: strings.TrimSuffix(pathBase, "/"), DB: db, Catalog: catalog, Kube: client, ComponentMode: mode}
	r.Store, err = authorization.NewPolicyStore(db, catalog, nil, r)
	if err != nil {
		return nil, err
	}
	r.Cache, err = authorization.NewPolicyCache(r.Store, nil)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// Run is joined by the frontend owner when its server stops.
func (r *Runtime) Run(ctx context.Context) error {
	return r.Cache.Run(ctx, func(err error) {
		ucplog.FromContextOrDiscard(ctx).Error(err, "user policy refresh failed")
	})
}

func (r *Runtime) identity(ctx context.Context) (authorization.Identity, error) {
	caller, ok := authzcheck.CallerFromContext(ctx)
	if !ok || caller.Kind != authzcheck.CallerUser || !caller.VerifiedProxy || caller.Name == "" ||
		caller.Name == "system:anonymous" || caller.Name == "system:unauthenticated" {
		return authorization.Identity{}, fmt.Errorf("InvalidAuthenticationInfo: verified Kubernetes principal required")
	}
	typ := api.PrincipalTypeUser
	if strings.HasPrefix(caller.Name, "system:serviceaccount:") {
		typ = api.PrincipalTypeWorkload
	}
	principal := func(typ api.PrincipalType, subject string) api.Principal {
		return api.Principal{Type: to.Ptr(typ), Issuer: to.Ptr(r.Options.KubernetesIssuer), Subject: to.Ptr(subject)}
	}
	id := authorization.Identity{Principal: principal(typ, caller.Name)}
	for _, group := range caller.Groups {
		if group == "" || group == "system:unauthenticated" {
			return authorization.Identity{}, fmt.Errorf("InvalidAuthenticationInfo: anonymous group")
		}
		id.Groups = append(id.Groups, principal(api.PrincipalTypeGroup, group))
	}
	return id, nil
}

func (r *Runtime) bootstrapAllowed(ctx context.Context, identity authorization.Identity) error {
	groups := make([]string, 0, len(identity.Groups))
	for _, g := range identity.Groups {
		groups = append(groups, *g.Subject)
	}
	review, err := r.Kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authv1.SubjectAccessReview{
		Spec: authv1.SubjectAccessReviewSpec{
			User: *identity.Principal.Subject, Groups: groups,
			ResourceAttributes: &authv1.ResourceAttributes{Group: "api.ucp.dev", Resource: "authorizationsettings", Name: "default", Verb: "update"},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("AuthorizationUnavailable: bootstrap SubjectAccessReview: %w", err)
	}
	if !review.Status.Allowed || review.Status.Denied || review.Status.EvaluationError != "" {
		return fmt.Errorf("AuthorizationFailed: Kubernetes bootstrap permission required")
	}
	return nil
}

// ValidateSettingsChange implements the store's trusted settings guard.
func (r *Runtime) ValidateSettingsChange(ctx context.Context, actor authorization.PolicyActor, before, after api.AuthorizationSettingsProperties) error {
	if after.Mode == nil {
		return fmt.Errorf("Invalid: mode is required")
	}
	if *before.Mode != api.UserAuthorizationModeEnforce {
		if err := r.bootstrapAllowed(ctx, actor.Identity); err != nil {
			return err
		}
	}
	if *after.Mode == api.UserAuthorizationModeEnforce && r.ComponentMode != authz.ModeEnforce {
		return fmt.Errorf("ComponentProtocolNotEnforced: internal authorization must be enforce")
	}
	if *after.Mode == api.UserAuthorizationModeEnforce && *before.Mode != api.UserAuthorizationModeEnforce {
		if !r.Options.AcceptIncompleteHistory {
			return fmt.Errorf("DryRunHistoryIncomplete: prototype has no durable 24-hour history; explicit installation waiver required")
		}
		ucplog.FromContextOrDiscard(ctx).Info("user RBAC history waiver used", "highImpact", true, "acceptIncompleteHistory", true, "principal", *actor.Identity.Principal.Subject)
	}
	if *before.Mode != api.UserAuthorizationModeDisabled && *after.Mode == api.UserAuthorizationModeDisabled {
		return fmt.Errorf("AuthorizationFailed: returning to Disabled requires recovery (not implemented in this POC)")
	}
	return nil
}

type installationVerifier struct {
	runtime *Runtime
}

// VerifyPolicyInitialization accepts only the policy derived from this installation's trusted settings.
func (v installationVerifier) VerifyPolicyInitialization(ctx context.Context, policy authorization.Policy) error {
	expected, err := v.runtime.installationPolicy()
	if err != nil {
		return err
	}
	if *policy.Settings.Properties.Mode != *expected.Settings.Properties.Mode || len(policy.Assignments) != len(expected.Assignments) {
		return fmt.Errorf("initial policy does not match installation settings")
	}
	if *policy.Settings.Properties.Mode == api.UserAuthorizationModeEnforce && v.runtime.ComponentMode != authz.ModeEnforce {
		return fmt.Errorf("ComponentProtocolNotEnforced: internal authorization must be enforce")
	}
	return nil
}

// installationPolicy makes each configured bootstrap administrator a radius-administrator at "/".
func (r *Runtime) installationPolicy() (authorization.Policy, error) {
	mode := api.UserAuthorizationMode(r.Options.Mode)
	if mode == "" {
		mode = api.UserAuthorizationModeEnforce
	}
	if !slices.Contains([]api.UserAuthorizationMode{api.UserAuthorizationModeDisabled, api.UserAuthorizationModeDryRun, api.UserAuthorizationModeEnforce}, mode) {
		return authorization.Policy{}, fmt.Errorf("userRBAC.mode must be Disabled, DryRun, or Enforce")
	}
	if len(r.Options.BootstrapAdministrators) == 0 {
		return authorization.Policy{}, fmt.Errorf("userRBAC.bootstrapAdministrators must name at least one administrator")
	}
	policy := authorization.Policy{
		Settings: api.AuthorizationSettingsResource{ID: to.Ptr(settingsPath), Properties: &api.AuthorizationSettingsProperties{Mode: to.Ptr(mode), Generation: to.Ptr(int64(0))}},
	}
	for i, entry := range r.Options.BootstrapAdministrators {
		typ, subject, ok := strings.Cut(entry, ":")
		if !ok || subject == "" {
			return authorization.Policy{}, fmt.Errorf("bootstrap administrator %q must be user:<name> or group:<name>", entry)
		}
		principal := api.Principal{Issuer: to.Ptr(r.Options.KubernetesIssuer), Subject: to.Ptr(subject)}
		switch {
		case typ == "user" && strings.HasPrefix(subject, "system:serviceaccount:"):
			principal.Type = to.Ptr(api.PrincipalTypeWorkload)
		case typ == "user":
			principal.Type = to.Ptr(api.PrincipalTypeUser)
		case typ == "group":
			principal.Type = to.Ptr(api.PrincipalTypeGroup)
		default:
			return authorization.Policy{}, fmt.Errorf("bootstrap administrator %q must be user:<name> or group:<name>", entry)
		}
		policy.Assignments = append(policy.Assignments, api.RoleAssignmentResource{
			ID: to.Ptr(fmt.Sprintf("/providers/Radius.Core/roleAssignments/bootstrap-%d", i)),
			Properties: &api.RoleAssignmentProperties{
				Principal: &principal, RoleDefinitionID: to.Ptr("/providers/Radius.Core/roleDefinitions/radius-administrator"),
				Scope: to.Ptr("/"), CreatedBy: to.Ptr("installation"),
				ManagedBy: &api.AssignmentManagement{Kind: to.Ptr(api.AssignmentManagementKindBootstrap)},
			},
		})
	}
	return policy, nil
}

// Bootstrap creates the first policy from installation settings when none exists.
// Existing policy is never replaced, so a restart or upgrade cannot change it.
func (r *Runtime) Bootstrap(ctx context.Context) error {
	_, err := r.Store.LoadPolicy(ctx, -1)
	if err == nil {
		return r.Cache.Refresh(ctx)
	}
	if !errors.Is(err, &database.ErrNotFound{}) {
		return err
	}
	policy, err := r.installationPolicy()
	if err != nil {
		return err
	}
	initializer, err := authorization.NewPolicyInitializer(r.Store, installationVerifier{r})
	if err != nil {
		return err
	}
	var conflict *database.ErrConcurrency
	if err := initializer.Initialize(ctx, policy); err != nil && !errors.As(err, &conflict) {
		return err
	} else if err == nil {
		ucplog.FromContextOrDiscard(ctx).Info("user RBAC bootstrapped from installation settings",
			"mode", *policy.Settings.Properties.Mode, "administrators", r.Options.BootstrapAdministrators, "highImpact", true)
	}
	return r.Cache.Refresh(ctx)
}

func write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		// A disconnected client cannot be notified through the response.
		ucplog.FromContextOrDiscard(context.Background()).Error(err, "write user authorization response")
	}
}

func fail(w http.ResponseWriter, err error) {
	status, code := http.StatusBadRequest, "Invalid"
	var conflict *database.ErrConcurrency
	switch {
	case errors.Is(err, authorization.ErrAuthorizationUnavailable):
		status, code = http.StatusServiceUnavailable, "AuthorizationUnavailable"
	case errors.Is(err, &database.ErrNotFound{}):
		status, code = http.StatusNotFound, "NotFound"
	case errors.As(err, &conflict), errors.Is(err, authorization.ErrPolicyConflict):
		status, code = http.StatusConflict, "Conflict"
	default:
		for _, c := range []string{"InvalidAuthenticationInfo", "AuthorizationFailed", "LastAdministratorProtected", "PrivilegeEscalationDenied", "ManagedByConflict", "BuiltInRoleImmutable", "ScopeNotAssignable", "RoleAssignmentImmutable", "RoleDefinitionInUse", "ComponentProtocolNotEnforced", "DryRunHistoryIncomplete", "AuthorizationIndeterminate", "AuthorizationUnavailable"} {
			if strings.Contains(err.Error(), c) {
				code = c
				status = http.StatusForbidden
				if c == "InvalidAuthenticationInfo" {
					status = http.StatusUnauthorized
				} else if c == "AuthorizationUnavailable" || c == "AuthorizationIndeterminate" {
					status = http.StatusServiceUnavailable
				}
				break
			}
		}
	}
	write(w, status, map[string]any{"error": map[string]string{"code": code, "message": err.Error()}})
}

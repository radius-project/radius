// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TargetProvisioning is the RBAC UCP creates on a remote target when the target kubeconfig may.
// UCP never binds an environment namespace here: it binds the template identity only in the
// namespaces Radius created for an environment, when it issues that environment a token.
type TargetProvisioning struct {
	// RecipeClusterRole is bound cluster-wide to the recipe service account by
	// ClusterRoleBinding radius-recipe-<role>. UCP never creates this role. Empty binds nothing.
	RecipeClusterRole string
	// TemplateRules are the rules of ClusterRole radius-template. Empty creates no ClusterRole;
	// UCP then only checks that it exists.
	TemplateRules []rbacv1.PolicyRule
}

// targetManagedByLabel marks target objects UCP created. UCP updates only objects that carry it.
const targetManagedByLabel = "app.kubernetes.io/managed-by"

// targetReadinessRetry is how long a failed readiness check is reported before it is repeated.
const targetReadinessRetry = 10 * time.Second

// TargetNotReadyError lists what the remote target lacks before the broker can issue tokens
// there. Its public text names only Kubernetes objects and permissions, never credentials.
type TargetNotReadyError struct {
	// Missing are objects that do not exist on the target and that UCP could not create.
	Missing []string
	// Denied are permissions the target kubeconfig lacks, as "<verb> <resource>" with the
	// object name and namespace when the check names them.
	Denied []string
}

func (e *TargetNotReadyError) Error() string { return "remote target is not ready: " + e.Public() }

// Public is the text reported to callers.
func (e *TargetNotReadyError) Public() string {
	var parts []string
	if len(e.Missing) > 0 {
		parts = append(parts, "Missing on the target cluster, and UCP could not create them: "+strings.Join(e.Missing, "; ")+".")
	}
	if len(e.Denied) > 0 {
		parts = append(parts, "The target kubeconfig is not allowed to: "+strings.Join(e.Denied, "; ")+".")
	}
	parts = append(parts, "Create them, or grant the target kubeconfig these permissions, as described in "+
		"'Target cluster prerequisites under component authorization' in the Radius Helm chart README.")
	return strings.Join(parts, " ")
}

func (e *TargetNotReadyError) empty() bool { return len(e.Missing) == 0 && len(e.Denied) == 0 }

// errTargetIsControlPlane is returned when the remote target kubeconfig reaches the control-plane cluster.
var errTargetIsControlPlane = errors.New("remote target is the control-plane cluster")

// targetReadiness caches the last readiness check of a remote target.
type targetReadiness struct {
	mu      sync.Mutex
	ready   bool
	err     error
	checked time.Time
}

// ready returns nil once the target has passed a readiness check. Otherwise it runs the check,
// or returns the last failure when it is more recent than targetReadinessRetry. distinct must
// return errTargetIsControlPlane, or another error, unless the target is a separate cluster;
// it runs before anything is written to the target.
func (r *RemoteTarget) ready(ctx context.Context, distinct func(context.Context) error) error {
	r.readiness.mu.Lock()
	defer r.readiness.mu.Unlock()
	if r.readiness.ready {
		return nil
	}
	now := r.now()
	if r.readiness.err != nil && now.Sub(r.readiness.checked) < targetReadinessRetry {
		return r.readiness.err
	}
	err := distinct(ctx)
	if err == nil {
		err = r.reconcile(ctx)
	}
	r.readiness.ready, r.readiness.err, r.readiness.checked = err == nil, err, now
	return err
}

// invalidate makes the next ready call check the target again, such as after the target
// refused a token request.
func (r *RemoteTarget) invalidate() {
	r.readiness.mu.Lock()
	defer r.readiness.mu.Unlock()
	if r.readiness.ready {
		r.readiness.ready, r.readiness.err = false, nil
	}
}

// reconcile creates the identities and roles the target lacks, when the kubeconfig may, and then
// checks the permissions the broker uses on every issuance. It returns a *TargetNotReadyError
// for what is still missing, or another error when the target cannot be read.
func (r *RemoteTarget) reconcile(ctx context.Context) error {
	report := &TargetNotReadyError{}
	steps := []func(context.Context, *TargetNotReadyError) error{
		r.ensureIdentityNamespace, r.ensureRecipeServiceAccount, r.ensureRecipeBinding, r.ensureTemplateRole, r.checkAccess,
	}
	for _, step := range steps {
		if err := step(ctx, report); err != nil {
			return err
		}
	}
	if report.empty() {
		return nil
	}
	return report
}

func (r *RemoteTarget) provisioningLabels(name string) map[string]string {
	return map[string]string{"app.kubernetes.io/name": name, "app.kubernetes.io/part-of": "radius", targetManagedByLabel: "ucp"}
}

func (r *RemoteTarget) ensureIdentityNamespace(ctx context.Context, report *TargetNotReadyError) error {
	name := r.identities.Namespace
	namespaces := r.tokens.CoreV1().Namespaces()
	_, err := namespaces.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsForbidden(err) {
		// checkAccess reports the missing "get namespaces".
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return readError("namespace "+name, err)
	}
	_, err = namespaces.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: name, Labels: map[string]string{"app.kubernetes.io/part-of": "radius", targetManagedByLabel: "ucp"},
	}}, metav1.CreateOptions{})
	return createResult(report, "Namespace "+name, err)
}

func (r *RemoteTarget) ensureRecipeServiceAccount(ctx context.Context, report *TargetNotReadyError) error {
	namespace, name := r.identities.Namespace, r.identities.RecipeServiceAccount
	accounts := r.tokens.CoreV1().ServiceAccounts(namespace)
	_, err := accounts.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsForbidden(err) {
		// A kubeconfig that may only request tokens cannot read the account; a token request
		// for a missing account then reports it.
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return readError("service account "+namespace+"/"+name, err)
	}
	automount := false
	_, err = accounts.Create(ctx, &corev1.ServiceAccount{
		ObjectMeta:                   metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: r.provisioningLabels(name)},
		AutomountServiceAccountToken: &automount,
	}, metav1.CreateOptions{})
	return createResult(report, "ServiceAccount "+namespace+"/"+name, err)
}

// ensureRecipeBinding binds the recipe service account to the configured recipe ClusterRole. It
// adds the service account to an existing binding only when UCP created that binding.
func (r *RemoteTarget) ensureRecipeBinding(ctx context.Context, report *TargetNotReadyError) error {
	role := r.identities.Provisioning.RecipeClusterRole
	if role == "" {
		return nil
	}
	if _, err := r.tokens.RbacV1().ClusterRoles().Get(ctx, role, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		report.Missing = append(report.Missing, "ClusterRole "+role+" (UCP does not create the recipe role)")
		return nil
	} else if err != nil && !apierrors.IsForbidden(err) {
		return readError("ClusterRole "+role, err)
	}

	name := RecipeServiceAccount + "-" + role
	subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: r.identities.RecipeServiceAccount, Namespace: r.identities.Namespace}
	description := fmt.Sprintf("ClusterRoleBinding %s from ClusterRole %s to ServiceAccount %s/%s", name, role, subject.Namespace, subject.Name)
	bindings := r.tokens.RbacV1().ClusterRoleBindings()
	existing, err := bindings.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsForbidden(err):
		return nil
	case apierrors.IsNotFound(err):
		_, err = bindings.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: r.provisioningLabels(RecipeServiceAccount)},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{subject},
		}, metav1.CreateOptions{})
		return createResult(report, description, err)
	case err != nil:
		return readError("ClusterRoleBinding "+name, err)
	}
	if existing.RoleRef.Kind == "ClusterRole" && existing.RoleRef.Name == role && slices.Contains(existing.Subjects, subject) {
		return nil
	}
	if existing.Labels[targetManagedByLabel] != "ucp" || existing.RoleRef.Name != role {
		report.Missing = append(report.Missing, description+" (a ClusterRoleBinding of that name exists that UCP does not manage)")
		return nil
	}
	existing.Subjects = append(existing.Subjects, subject)
	_, err = bindings.Update(ctx, existing, metav1.UpdateOptions{})
	return createResult(report, description, err)
}

// ensureTemplateRole creates ClusterRole radius-template, or updates its rules when UCP created
// it. A ClusterRole an operator created is used as it is.
func (r *RemoteTarget) ensureTemplateRole(ctx context.Context, report *TargetNotReadyError) error {
	rules := r.identities.Provisioning.TemplateRules
	roles := r.tokens.RbacV1().ClusterRoles()
	existing, err := roles.Get(ctx, TemplateClusterRole, metav1.GetOptions{})
	switch {
	case apierrors.IsForbidden(err):
		return nil
	case apierrors.IsNotFound(err):
		if len(rules) == 0 {
			report.Missing = append(report.Missing, "ClusterRole "+TemplateClusterRole)
			return nil
		}
		_, err = roles.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: TemplateClusterRole, Labels: r.provisioningLabels(TemplateClusterRole)},
			Rules:      rules,
		}, metav1.CreateOptions{})
		return createResult(report, "ClusterRole "+TemplateClusterRole, err)
	case err != nil:
		return readError("ClusterRole "+TemplateClusterRole, err)
	}
	if len(rules) == 0 || existing.Labels[targetManagedByLabel] != "ucp" || equalRules(existing.Rules, rules) {
		return nil
	}
	existing.Rules = rules
	if _, err := roles.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		if apierrors.IsForbidden(err) {
			report.Denied = append(report.Denied, "update clusterroles "+TemplateClusterRole+" (its rules are out of date)")
			return nil
		}
		return fmt.Errorf("update ClusterRole %s on the remote target: %w", TemplateClusterRole, err)
	}
	return nil
}

// accessCheck is a permission the broker uses on the target. An empty namespace checks every
// namespace, or a cluster-scoped resource when clusterScoped is set.
type accessCheck struct {
	verb, group, resource, subresource, namespace, name string
	clusterScoped                                       bool
}

func (c accessCheck) String() string {
	resource := c.resource
	if c.subresource != "" {
		resource += "/" + c.subresource
	}
	if c.group != "" {
		resource += "." + c.group
	}
	text := c.verb + " " + resource
	if c.name != "" {
		text += " " + c.name
	}
	switch {
	case c.namespace != "":
		return text + " in namespace " + c.namespace
	case c.clusterScoped:
		return text
	default:
		return text + " in all namespaces"
	}
}

// accessChecks are the permissions the broker uses on every issuance and namespace request.
func (r *RemoteTarget) accessChecks() []accessCheck {
	identity, templates := r.identities.Namespace, r.identities.TemplateNamespace
	checks := []accessCheck{
		{verb: "create", resource: "serviceaccounts", subresource: "token", namespace: identity, name: r.identities.RecipeServiceAccount},
		{verb: "create", resource: "serviceaccounts", subresource: "token", namespace: templates},
	}
	for _, verb := range []string{"get", "list", "create", "delete"} {
		checks = append(checks, accessCheck{verb: verb, resource: "serviceaccounts", namespace: templates})
	}
	for _, verb := range []string{"get", "list", "create", "update", "delete"} {
		checks = append(checks, accessCheck{verb: verb, group: rbacv1.GroupName, resource: "rolebindings"})
	}
	checks = append(checks, accessCheck{verb: "bind", group: rbacv1.GroupName, resource: "clusterroles", name: TemplateClusterRole, clusterScoped: true})
	for _, verb := range []string{"get", "create", "update"} {
		checks = append(checks, accessCheck{verb: verb, resource: "namespaces", clusterScoped: true})
	}
	return checks
}

// checkAccess asks the target API server, with SelfSubjectAccessReview, whether the kubeconfig
// holds each permission in accessChecks.
func (r *RemoteTarget) checkAccess(ctx context.Context, report *TargetNotReadyError) error {
	reviews := r.tokens.AuthorizationV1().SelfSubjectAccessReviews()
	for _, check := range r.accessChecks() {
		review, err := reviews.Create(ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb: check.verb, Group: check.group, Resource: check.resource, Subresource: check.subresource,
				Namespace: check.namespace, Name: check.name,
			},
		}}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("check %q on the remote target: %w", check, err)
		}
		if !review.Status.Allowed {
			report.Denied = append(report.Denied, check.String())
		}
	}
	return nil
}

// createResult records an object UCP could not create because the kubeconfig may not.
func createResult(report *TargetNotReadyError, description string, err error) error {
	switch {
	case err == nil, apierrors.IsAlreadyExists(err):
		return nil
	case apierrors.IsForbidden(err):
		report.Missing = append(report.Missing, description)
		return nil
	default:
		return fmt.Errorf("create %s on the remote target: %w", description, err)
	}
}

func readError(description string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("read %s on the remote target: %w", description, err)
}

// equalRules compares policy rules, treating nil and empty lists as equal.
func equalRules(a, b []rbacv1.PolicyRule) bool {
	return reflect.DeepEqual(normalizeRules(a), normalizeRules(b))
}

func normalizeRules(rules []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	normalized := make([]rbacv1.PolicyRule, 0, len(rules))
	orNil := func(values []string) []string {
		if len(values) == 0 {
			return nil
		}
		return values
	}
	for _, rule := range rules {
		normalized = append(normalized, rbacv1.PolicyRule{
			Verbs: orNil(rule.Verbs), APIGroups: orNil(rule.APIGroups), Resources: orNil(rule.Resources),
			ResourceNames: orNil(rule.ResourceNames), NonResourceURLs: orNil(rule.NonResourceURLs),
		})
	}
	return normalized
}

// issuanceNotReady reports a target refusal of a token or template identity request: a missing
// service account, or a permission the kubeconfig lacks.
func issuanceNotReady(namespace, name string, err error) *TargetNotReadyError {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return nil
	}
	switch {
	case apierrors.IsNotFound(err) && name != "":
		return &TargetNotReadyError{Missing: []string{"ServiceAccount " + namespace + "/" + name}}
	case apierrors.IsForbidden(err):
		details := status.Status().Details
		denied := "a request the broker makes"
		if details != nil && details.Kind != "" {
			resource := details.Kind
			if details.Group != "" {
				resource += "." + details.Group
			}
			denied = "access " + resource
			if details.Name != "" {
				denied += " " + details.Name
			}
		}
		return &TargetNotReadyError{Denied: []string{denied}}
	}
	return nil
}

// distinctProven is the readiness check's separation proof when the caller has just proven the
// target a separate cluster.
func distinctProven(context.Context) error { return nil }

// targetNotReady denies a request the remote target cannot serve yet. A *TargetNotReadyError
// becomes the denial's public detail; any other readiness failure, such as an unreachable
// target, is reported without detail.
func (b *Broker) targetNotReady(action, target string, err error) error {
	if errors.Is(err, errTargetIsControlPlane) {
		return denial(action, target, v1.CodeCredentialIssuanceDenied, err)
	}
	var notReady *TargetNotReadyError
	if errors.As(err, &notReady) {
		return denial(action, target, v1.CodeTargetClusterNotReady, err)
	}
	return denial(action, target, v1.CodeAuthorizationUnavailable, err)
}

// PrepareRemoteTarget creates the remote target's identities and roles, when the target
// kubeconfig may, and checks the kubeconfig's permissions. It first proves the target a separate
// cluster, and writes nothing to a target that is the control-plane cluster. Without a remote
// target it does nothing. Token and namespace requests run the same check until it passes.
func (b *Broker) PrepareRemoteTarget(ctx context.Context) error {
	if b.remoteTarget == nil {
		return nil
	}
	return b.remoteTarget.ready(ctx, func(ctx context.Context) error {
		opts, err := b.targetAuthorization(ctx, b.authz, b.authz.EffectiveControlPlaneNamespace())
		if err != nil {
			return fmt.Errorf("identify deployment target: %w", err)
		}
		if !opts.TargetClusterIsDistinct {
			return errTargetIsControlPlane
		}
		return nil
	})
}

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/kubeutil"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime_client "sigs.k8s.io/controller-runtime/pkg/client"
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

// recipeInstallAnnotation records, on a recipe service account UCP created, the installation
// that created it. UCP binds, and later deletes, only an account that carries its own value.
const recipeInstallAnnotation = "radius.dev/recipe-install"

// recipeSubjectAnnotationPrefix, followed by the installation ID, records on a recipe
// ClusterRoleBinding UCP manages the subject that installation added, as <namespace>/<name>.
// UCP removes only subjects it recorded, so operators' and other installations' subjects stay.
const recipeSubjectAnnotationPrefix = "radius.dev/recipe-subject-"

// templateInstallAnnotation records, on the radius-template ClusterRole UCP created, the
// installation that created it. Only that installation updates the role's rules.
const templateInstallAnnotation = "radius.dev/template-install"

// legacyRecipeBinding is the ClusterRoleBinding name earlier chart READMEs told operators to create.
const legacyRecipeBinding = RecipeServiceAccount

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

// targetReadinessTimeout bounds one readiness check of a remote target.
var targetReadinessTimeout = 30 * time.Second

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
	// Every caller waits on this check under the mutex, so bound it.
	checkCtx, cancel := context.WithTimeout(ctx, targetReadinessTimeout)
	defer cancel()
	err := distinct(checkCtx)
	if err == nil {
		err = r.reconcile(checkCtx)
	}
	if err != nil && ctx.Err() != nil {
		// The caller gave up; that says nothing about the target, so don't keep it for others.
		return err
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
	if r.install == "" {
		install, err := r.installID(ctx)
		if err != nil {
			return err
		}
		r.install = install
	}
	report := &TargetNotReadyError{}
	steps := []func(context.Context, *TargetNotReadyError) error{
		r.ensureRecipeIdentity, r.ensureTemplateRole, r.checkAccess,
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

// installID identifies this Radius installation on a target that several installations may
// share: the control-plane cluster's kube-system Namespace UID and the control-plane namespace.
func (r *RemoteTarget) installID(ctx context.Context) (string, error) {
	system := &corev1.Namespace{}
	if err := r.controlPlane.Get(ctx, runtime_client.ObjectKey{Name: "kube-system"}, system); err != nil {
		return "", fmt.Errorf("identify the control-plane cluster: %w", err)
	}
	if system.UID == "" {
		return "", errors.New("identify the control-plane cluster: kube-system namespace UID is empty")
	}
	sum := sha256.Sum256([]byte(string(system.UID) + "/" + r.identities.ControlPlaneNamespace))
	return hex.EncodeToString(sum[:8]), nil
}

func (r *RemoteTarget) subjectAnnotation() string { return recipeSubjectAnnotationPrefix + r.install }

func subjectString(subject rbacv1.Subject) string { return subject.Namespace + "/" + subject.Name }

// ownsRecipeAccount reports whether this installation created account.
func (r *RemoteTarget) ownsRecipeAccount(account metav1.Object) bool {
	return managedByUCP(account) && account.GetAnnotations()[recipeInstallAnnotation] == r.install
}

func provisioningLabels(name string) map[string]string {
	return map[string]string{"app.kubernetes.io/name": name, "app.kubernetes.io/part-of": "radius", targetManagedByLabel: "ucp"}
}

func managedByUCP(object metav1.Object) bool {
	return object.GetLabels()[targetManagedByLabel] == "ucp"
}

// ensureTarget reads object description on the target and, when it does not exist, creates it,
// or reports it missing when create is nil or the kubeconfig may not create it. It returns the
// object when it exists, and whether this call created it. A read the kubeconfig may not make
// is reported denied as read, since UCP cannot then tell whether the object exists.
func ensureTarget[T any](report *TargetNotReadyError, description string, read accessCheck, get func() (*T, error), create func() (*T, error)) (*T, bool, error) {
	existing, err := get()
	switch {
	case err == nil:
		return existing, false, nil
	case apierrors.IsForbidden(err):
		report.Denied = append(report.Denied, read.String())
		return nil, false, nil
	case !apierrors.IsNotFound(err):
		return nil, false, fmt.Errorf("read %s on the remote target: %w", description, err)
	case create == nil:
		report.Missing = append(report.Missing, description)
		return nil, false, nil
	}
	created, err := create()
	switch {
	case err == nil:
		return created, true, nil
	case apierrors.IsAlreadyExists(err):
		// Another writer created it after the read: use what it created.
		existing, _, err := ensureTarget(report, description, read, get, nil)
		return existing, false, err
	case apierrors.IsForbidden(err):
		report.Missing = append(report.Missing, description)
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("create %s on the remote target: %w", description, err)
}

// ensureRecipeIdentity creates the identity namespace and the recipe service account, and binds
// the service account to the configured recipe ClusterRole. UCP binds only a service account it
// created, so it never grants the role to an account someone else controls.
func (r *RemoteTarget) ensureRecipeIdentity(ctx context.Context, report *TargetNotReadyError) error {
	namespace, name := r.identities.Namespace, r.identities.RecipeServiceAccount
	namespaces := r.tokens.CoreV1().Namespaces()
	reported := len(report.Missing)
	_, _, err := ensureTarget(report, "Namespace "+namespace,
		accessCheck{verb: "get", resource: "namespaces", name: namespace, clusterScoped: true},
		func() (*corev1.Namespace, error) { return namespaces.Get(ctx, namespace, metav1.GetOptions{}) },
		func() (*corev1.Namespace, error) {
			return namespaces.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace, Labels: provisioningLabels(namespace)}}, metav1.CreateOptions{})
		})
	if err != nil {
		return err
	}
	accounts := r.tokens.CoreV1().ServiceAccounts(namespace)
	automount := false
	var create func() (*corev1.ServiceAccount, error)
	// A namespace UCP could not create can't hold the service account, so report the account
	// missing rather than failing its create.
	if len(report.Missing) == reported {
		create = func() (*corev1.ServiceAccount, error) {
			return accounts.Create(ctx, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: provisioningLabels(name),
					Annotations: map[string]string{recipeInstallAnnotation: r.install}},
				AutomountServiceAccountToken: &automount,
			}, metav1.CreateOptions{})
		}
	}
	account, _, err := ensureTarget(report, "ServiceAccount "+namespace+"/"+name,
		accessCheck{verb: "get", resource: "serviceaccounts", name: name, namespace: namespace},
		func() (*corev1.ServiceAccount, error) { return accounts.Get(ctx, name, metav1.GetOptions{}) }, create)
	if err != nil {
		return err
	}
	owned := account != nil && r.ownsRecipeAccount(account)
	// Prune first, so the current binding no longer holds a subject this installation recorded
	// before identityNamespace changed when ensureRecipeBinding records the current one. When a
	// grant can't be pruned, stop: recording the current subject would overwrite the annotation
	// that tracks the stale one.
	pruned := len(report.Missing) + len(report.Denied)
	if err := r.pruneRecipeBindings(ctx, report, owned); err != nil || len(report.Missing)+len(report.Denied) > pruned {
		return err
	}
	return r.ensureRecipeBinding(ctx, report, owned)
}

// ensureRecipeBinding binds the recipe service account to the configured recipe ClusterRole. It
// creates the binding, or adds the service account to an existing one, only when UCP created
// both the service account (bindable) and the binding.
func (r *RemoteTarget) ensureRecipeBinding(ctx context.Context, report *TargetNotReadyError, bindable bool) error {
	role := r.identities.Provisioning.RecipeClusterRole
	if role == "" {
		return nil
	}
	roles, bindings := r.tokens.RbacV1().ClusterRoles(), r.tokens.RbacV1().ClusterRoleBindings()
	reported := len(report.Missing) + len(report.Denied)
	if _, _, err := ensureTarget(report, "ClusterRole "+role+" (UCP does not create the recipe role)",
		accessCheck{verb: "get", group: rbacv1.GroupName, resource: "clusterroles", name: role, clusterScoped: true},
		func() (*rbacv1.ClusterRole, error) { return roles.Get(ctx, role, metav1.GetOptions{}) }, nil); err != nil || len(report.Missing)+len(report.Denied) > reported {
		return err
	}

	name := recipeBindingName(role)
	roleRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}
	subject := r.recipeSubject()
	// Accept the binding earlier chart READMEs described, when it grants this role to this
	// service account. UCP never modifies it. When it can't be read, check UCP's own binding.
	legacy, err := bindings.Get(ctx, legacyRecipeBinding, metav1.GetOptions{})
	switch {
	case err == nil && legacy.RoleRef == roleRef && slices.Contains(legacy.Subjects, subject):
		return nil
	case err != nil && !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err):
		return fmt.Errorf("read ClusterRoleBinding %s on the remote target: %w", legacyRecipeBinding, err)
	}
	description := fmt.Sprintf("ClusterRoleBinding %s from ClusterRole %s to ServiceAccount %s/%s", name, role, subject.Namespace, subject.Name)
	var create func() (*rbacv1.ClusterRoleBinding, error)
	if bindable {
		create = func() (*rbacv1.ClusterRoleBinding, error) {
			return bindings.Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name, Labels: provisioningLabels(RecipeServiceAccount),
					Annotations: map[string]string{r.subjectAnnotation(): subjectString(subject)}},
				RoleRef: roleRef, Subjects: []rbacv1.Subject{subject},
			}, metav1.CreateOptions{})
		}
	} else {
		description += " (UCP binds only a ServiceAccount it created)"
	}
	existing, _, err := ensureTarget(report, description,
		accessCheck{verb: "get", group: rbacv1.GroupName, resource: "clusterrolebindings", name: name, clusterScoped: true},
		func() (*rbacv1.ClusterRoleBinding, error) { return bindings.Get(ctx, name, metav1.GetOptions{}) }, create)
	if err != nil || existing == nil || (existing.RoleRef == roleRef && slices.Contains(existing.Subjects, subject)) {
		return err
	}
	if !bindable {
		report.Missing = append(report.Missing, description)
		return nil
	}
	if !managedByUCP(existing) || existing.RoleRef != roleRef {
		report.Missing = append(report.Missing, description+" (a ClusterRoleBinding of that name exists that UCP does not manage)")
		return nil
	}
	existing.Subjects = append(existing.Subjects, subject)
	if existing.Annotations == nil {
		existing.Annotations = map[string]string{}
	}
	existing.Annotations[r.subjectAnnotation()] = subjectString(subject)
	return r.updateTarget(report, "update clusterrolebindings "+name, func() error {
		_, err := bindings.Update(ctx, existing, metav1.UpdateOptions{})
		return err
	})
}

// pruneRecipeBindings undoes this installation's recipe grants that the configuration no longer
// uses: a subject it recorded on a binding of a previous recipeClusterRole, or a subject for a
// previous identityNamespace. It deletes a binding left without subjects and, best effort, the
// previous recipe service account when this installation created it. It never removes a subject
// it did not record, so operators' and other installations' grants stay.
func (r *RemoteTarget) pruneRecipeBindings(ctx context.Context, report *TargetNotReadyError, owned bool) error {
	bindings := r.tokens.RbacV1().ClusterRoleBindings()
	selector := metav1.FormatLabelSelector(&metav1.LabelSelector{MatchLabels: map[string]string{
		"app.kubernetes.io/name": RecipeServiceAccount, targetManagedByLabel: "ucp",
	}})
	list, err := bindings.List(ctx, metav1.ListOptions{LabelSelector: selector})
	if apierrors.IsForbidden(err) {
		return r.requireListIfCreator(ctx, report, owned)
	} else if err != nil {
		return fmt.Errorf("list recipe ClusterRoleBindings on the remote target: %w", err)
	}
	key, current := r.subjectAnnotation(), subjectString(r.recipeSubject())
	currentBinding := ""
	if role := r.identities.Provisioning.RecipeClusterRole; role != "" {
		currentBinding = recipeBindingName(role)
	}
	for i := range list.Items {
		binding := &list.Items[i]
		recorded, ok := binding.Annotations[key]
		if !ok || (binding.Name == currentBinding && recorded == current) {
			continue
		}
		namespace, name, _ := strings.Cut(recorded, "/")
		stale := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: namespace}
		if recorded != current {
			if err := r.deleteRecipeAccount(ctx, namespace, name); err != nil {
				return err
			}
		}
		binding.Subjects = slices.DeleteFunc(binding.Subjects, func(s rbacv1.Subject) bool { return s == stale })
		delete(binding.Annotations, key)
		reason := " (it holds a recipe grant this installation no longer uses)"
		if len(binding.Subjects) == 0 {
			err = r.updateTarget(report, "delete clusterrolebindings "+binding.Name+reason, func() error {
				err := bindings.Delete(ctx, binding.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &binding.ResourceVersion}})
				if apierrors.IsNotFound(err) {
					return nil
				}
				return err
			})
		} else {
			err = r.updateTarget(report, "update clusterrolebindings "+binding.Name+reason, func() error {
				_, err := bindings.Update(ctx, binding, metav1.UpdateOptions{})
				return err
			})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// requireListIfCreator handles a kubeconfig that may not list ClusterRoleBindings. One that may
// create them, or one whose installation created the current recipe service account (owned),
// could have created recipe grants it now cannot find to remove, so UCP reports the missing list
// permission. Otherwise, such as with the narrow kubeconfig in the chart README, where an operator
// creates the service account, there are no grants to remove, and UCP skips the step.
func (r *RemoteTarget) requireListIfCreator(ctx context.Context, report *TargetNotReadyError, owned bool) error {
	create := accessCheck{verb: "create", group: rbacv1.GroupName, resource: "clusterrolebindings", clusterScoped: true}
	if !owned {
		allowed, err := r.allowed(ctx, create)
		if err != nil || !allowed {
			return err
		}
	}
	list := create
	list.verb = "list"
	report.Denied = append(report.Denied, list.String()+" (UCP may create recipe ClusterRoleBindings and must find them to remove previous grants)")
	return nil
}

// deleteRecipeAccount deletes a previous recipe service account when this installation created
// it. It is best effort: the binding entry, which grants the role, is what must be removed, so a
// missing account, or one the kubeconfig may not read or delete, is left alone.
func (r *RemoteTarget) deleteRecipeAccount(ctx context.Context, namespace, name string) error {
	if namespace == "" || name == "" {
		return nil
	}
	accounts := r.tokens.CoreV1().ServiceAccounts(namespace)
	account, err := accounts.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("read previous recipe ServiceAccount %s/%s on the remote target: %w", namespace, name, err)
	}
	if !r.ownsRecipeAccount(account) {
		return nil
	}
	err = accounts.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &account.UID}})
	if err == nil || apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || apierrors.IsConflict(err) {
		return nil
	}
	return fmt.Errorf("delete previous recipe ServiceAccount %s/%s on the remote target: %w", namespace, name, err)
}

func recipeBindingName(role string) string { return RecipeServiceAccount + "-" + role }

func (r *RemoteTarget) recipeSubject() rbacv1.Subject {
	return rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: r.identities.RecipeServiceAccount, Namespace: r.identities.Namespace}
}

// ensureTemplateRole creates ClusterRole radius-template, or updates its rules when this
// installation created it. A ClusterRole an operator created is used as it is. One another
// installation created is not changed, and UCP reports it when its rules differ. Without rules,
// UCP only checks that it exists.
func (r *RemoteTarget) ensureTemplateRole(ctx context.Context, report *TargetNotReadyError) error {
	rules := r.identities.Provisioning.TemplateRules
	roles := r.tokens.RbacV1().ClusterRoles()
	var create func() (*rbacv1.ClusterRole, error)
	if len(rules) > 0 {
		create = func() (*rbacv1.ClusterRole, error) {
			return roles.Create(ctx, &rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{Name: TemplateClusterRole, Labels: provisioningLabels(TemplateClusterRole),
					Annotations: map[string]string{templateInstallAnnotation: r.install}},
				Rules: rules,
			}, metav1.CreateOptions{})
		}
	}
	existing, created, err := ensureTarget(report, "ClusterRole "+TemplateClusterRole,
		accessCheck{verb: "get", group: rbacv1.GroupName, resource: "clusterroles", name: TemplateClusterRole, clusterScoped: true},
		func() (*rbacv1.ClusterRole, error) { return roles.Get(ctx, TemplateClusterRole, metav1.GetOptions{}) }, create)
	if err != nil || created || existing == nil || create == nil || !managedByUCP(existing) ||
		equality.Semantic.DeepEqual(existing.Rules, rules) {
		return err
	}
	if existing.Annotations[templateInstallAnnotation] != r.install {
		report.Missing = append(report.Missing, "ClusterRole "+TemplateClusterRole+" with this installation's rules "+
			"(it exists with rules that another Radius installation set, and UCP updates only one this installation created)")
		return nil
	}
	existing.Rules = rules
	return r.updateTarget(report, "update clusterroles "+TemplateClusterRole+" (its rules are out of date)", func() error {
		_, err := roles.Update(ctx, existing, metav1.UpdateOptions{})
		return err
	})
}

// updateTarget runs update, reporting denied when the kubeconfig may not make it.
func (r *RemoteTarget) updateTarget(report *TargetNotReadyError, denied string, update func() error) error {
	err := update()
	if apierrors.IsForbidden(err) {
		report.Denied = append(report.Denied, denied)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s on the remote target: %w", denied, err)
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
	checks := []accessCheck{
		{verb: "create", resource: "serviceaccounts", subresource: "token", namespace: r.identities.Namespace, name: r.identities.RecipeServiceAccount},
		{verb: "create", resource: "serviceaccounts", subresource: "token", namespace: r.identities.TemplateNamespace},
	}
	each := func(check accessCheck, verbs ...string) {
		for _, verb := range verbs {
			check.verb = verb
			checks = append(checks, check)
		}
	}
	each(accessCheck{resource: "serviceaccounts", namespace: r.identities.TemplateNamespace}, "get", "list", "create", "delete")
	each(accessCheck{group: rbacv1.GroupName, resource: "rolebindings"}, "get", "list", "create", "update", "delete")
	each(accessCheck{group: rbacv1.GroupName, resource: "clusterroles", name: TemplateClusterRole, clusterScoped: true}, "bind")
	each(accessCheck{resource: "namespaces", clusterScoped: true}, "get", "create", "update")
	return checks
}

// checkAccess asks the target API server, with SelfSubjectAccessReview, whether the kubeconfig
// holds each permission in accessChecks.
func (r *RemoteTarget) checkAccess(ctx context.Context, report *TargetNotReadyError) error {
	for _, check := range r.accessChecks() {
		allowed, err := r.allowed(ctx, check)
		if err != nil {
			return err
		}
		if !allowed {
			report.Denied = append(report.Denied, check.String())
		}
	}
	return nil
}

// allowed asks the target API server, with a SelfSubjectAccessReview, whether the kubeconfig holds check.
func (r *RemoteTarget) allowed(ctx context.Context, check accessCheck) (bool, error) {
	review, err := r.tokens.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Verb: check.verb, Group: check.group, Resource: check.resource, Subresource: check.subresource,
			Namespace: check.namespace, Name: check.name,
		},
	}}, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("check %q on the remote target: %w", check, err)
	}
	return review.Status.Allowed, nil
}

// issuanceNotReady wraps err in a *TargetNotReadyError when the target refused a token or
// identity request because a service account is missing or the kubeconfig lacks a permission.
// It returns nil for any other error.
func issuanceNotReady(namespace, name string, err error) error {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return nil
	}
	var notReady *TargetNotReadyError
	switch {
	case apierrors.IsNotFound(err) && name != "":
		notReady = &TargetNotReadyError{Missing: []string{"ServiceAccount " + namespace + "/" + name}}
	case apierrors.IsForbidden(err):
		notReady = &TargetNotReadyError{Denied: []string{forbiddenRequest(status.Status())}}
	default:
		return nil
	}
	return fmt.Errorf("%w: %w", notReady, err)
}

// rbacForbidden matches the reason the Kubernetes authorization filter gives for a denial:
// User "<user>" cannot <verb> resource "<resource>[/<subresource>]" in API group "<group>"
// [in the namespace "<namespace>"].
var rbacForbidden = regexp.MustCompile(`cannot (\S+) resource "([^"/]+)(?:/([^"]+))?" in API group "([^"]*)"(?: in the namespace "([^"]+)")?`)

// forbiddenRequest names the refused request in the form accessCheck uses. Without the
// authorization filter's reason it names only the resource.
func forbiddenRequest(status metav1.Status) string {
	check := accessCheck{verb: "access", clusterScoped: true}
	if details := status.Details; details != nil {
		check.group, check.resource, check.name = details.Group, details.Kind, details.Name
	}
	if match := rbacForbidden.FindStringSubmatch(status.Message); match != nil {
		check.verb, check.resource, check.subresource, check.group, check.namespace = match[1], match[2], match[3], match[4], match[5]
	}
	if check.resource == "" {
		return "a request the broker makes"
	}
	return check.String()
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

// identifyTarget compares the control-plane and deployment-target cluster identities. When the
// target kubeconfig may not read the target's kube-system namespace, it reports that as a
// *TargetNotReadyError so the caller learns which permission to grant.
func (b *Broker) identifyTarget(ctx context.Context) (authz.Options, error) {
	opts, err := b.targetAuthorization(ctx, b.authz, b.authz.EffectiveControlPlaneNamespace())
	if err == nil {
		return opts, nil
	}
	err = fmt.Errorf("identify deployment target: %w", err)
	if b.remoteTarget != nil && errors.Is(err, kubeutil.ErrTargetUnidentified) {
		if notReady := issuanceNotReady("", "", err); notReady != nil {
			return opts, notReady
		}
	}
	return opts, err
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
		opts, err := b.identifyTarget(ctx)
		if err != nil {
			return err
		}
		if !opts.TargetClusterIsDistinct {
			return errTargetIsControlPlane
		}
		return nil
	})
}

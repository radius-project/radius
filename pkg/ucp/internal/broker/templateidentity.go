// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"time"

	"github.com/radius-project/radius/pkg/components/database"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	// DefaultTemplateNamespace holds the per-environment template service accounts.
	DefaultTemplateNamespace = "radius-deployers"
	// TemplateServiceAccountPrefix starts every per-environment template service account name.
	TemplateServiceAccountPrefix = "radius-template-"
	// TemplateClusterRole is the ClusterRole the template identity holds inside
	// an environment or application namespace. It is never bound cluster-wide.
	TemplateClusterRole = "radius-template"
	// TemplateRoleBinding is the RoleBinding the issuer keeps in each namespace
	// an environment's template identity deploys into.
	TemplateRoleBinding = "radius-template"
	// RecipeServiceAccount deploys approved recipes. It is shared by every environment.
	RecipeServiceAccount = "radius-recipe"

	// TemplateEnvironmentAnnotation records the environment a template service account
	// belongs to. A service account whose annotation names another environment is never used.
	TemplateEnvironmentAnnotation = "radius.dev/environment"
	// TemplateIdentityLabel names the service account a template RoleBinding grants, so the
	// sweep can find an environment's bindings.
	TemplateIdentityLabel = "radius.dev/template-identity"
)

var templateLabels = map[string]string{
	"app.kubernetes.io/name": TemplateClusterRole, "app.kubernetes.io/part-of": "radius", "app.kubernetes.io/managed-by": "ucp",
}

// errTemplateIdentityConflict marks a template service account or binding that belongs to
// another environment. The broker denies the token rather than repairing it.
var errTemplateIdentityConflict = errors.New("template identity belongs to another environment")

// TemplateServiceAccountName is the template service account of environmentID: the prefix and
// the first 20 hex characters of the SHA-256 of the lowercased environment ID.
func TemplateServiceAccountName(environmentID string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(environmentID)))
	return TemplateServiceAccountPrefix + hex.EncodeToString(sum[:])[:20]
}

// templateIdentities keeps the per-environment template service accounts in namespace and
// their RoleBindings in the namespaces each environment deploys into.
type templateIdentities struct {
	client    kubernetes.Interface
	namespace string
	// createNamespace creates namespace on first use. The chart creates it on the
	// control-plane cluster; UCP creates it on a remote target.
	createNamespace bool
	// tokenClient returns a client for the same API server that authenticates only with
	// an issued token. awaitAccess uses it to check the token's own access.
	tokenClient func(token string) (kubernetes.Interface, error)
}

// tokenClientFor returns a templateIdentities.tokenClient for the API server config reaches.
// The client keeps config's server and CA but none of its credentials.
func tokenClientFor(config *rest.Config) func(token string) (kubernetes.Interface, error) {
	return func(token string) (kubernetes.Interface, error) {
		tokenConfig := rest.AnonymousClientConfig(config)
		tokenConfig.BearerToken = token
		return kubernetes.NewForConfig(tokenConfig)
	}
}

// templateAccessTimeout bounds how long an issuance waits for the API server to enforce all of
// its template RoleBindings. A var so tests can shorten it.
var templateAccessTimeout = 10 * time.Second

// templateAccessInterval is how often an issuance checks whether its RoleBindings are enforced.
const templateAccessInterval = 50 * time.Millisecond

// templateBindingAttempts bounds how often a reconcile re-reads an object after losing a
// create or update race with a concurrent request.
const templateBindingAttempts = 5

func retryConflicts(reconcile func() error) error {
	var err error
	for range templateBindingAttempts {
		err = reconcile()
		if !apierrors.IsAlreadyExists(err) && !apierrors.IsConflict(err) {
			return err
		}
	}
	return err
}

// prepare readies request's environment template identity: its service account, and its
// RoleBinding in the environment namespace and in the application namespace, each only when
// Radius created that namespace for the environment or application and it still has the recorded
// UID. A namespace Radius did not create, including a pre-existing environment namespace such as
// default, is never bound; an administrator binds the environment's service account there.
// protected refuses namespaces the identity must never administer. It returns the service account
// and the namespaces it bound, for awaitAccess.
func (t templateIdentities) prepare(ctx context.Context, request KubernetesIssueRequest, protected func(string) error) (string, []string, error) {
	if request.Environment == "" {
		return "", nil, errors.New("the template identity requires an environment")
	}
	namespaces := []resolvedNamespace{{name: request.Namespace, uid: request.NamespaceUID}}
	if request.ApplicationNamespace != "" && request.ApplicationNamespace != request.Namespace {
		namespaces = append(namespaces, resolvedNamespace{name: request.ApplicationNamespace, uid: request.ApplicationNamespaceUID})
	}
	for _, namespace := range namespaces {
		if err := protectedTemplateNamespace(namespace.name, t.namespace); err != nil {
			return "", nil, err
		}
		if err := protected(namespace.name); err != nil {
			return "", nil, err
		}
	}
	serviceAccount, err := t.ensureServiceAccount(ctx, request.Environment)
	if err != nil {
		return "", nil, err
	}
	var bound []string
	for _, namespace := range namespaces {
		owned, err := t.ownedNamespace(ctx, namespace.name, namespace.uid)
		if err != nil {
			return "", nil, err
		}
		if !owned {
			continue
		}
		if err := t.ensureBinding(ctx, namespace.name, serviceAccount); err != nil {
			return "", nil, err
		}
		bound = append(bound, namespace.name)
	}
	return serviceAccount, bound, nil
}

// awaitAccess waits until the API server authorizes token in each namespace through the
// RoleBinding prepare keeps there. The RBAC authorizer reads bindings from an informer cache, so
// it enforces a binding shortly after the binding is written, and a token used at once could be
// denied. It checks every issuance, not only one that wrote a binding, because a concurrent
// issuance may have just written it. The check is a SelfSubjectAccessReview made with token for a
// request that ClusterRole TemplateClusterRole allows and that the identity cannot already make
// without that binding; see bindingProbe. A missing ClusterRole, or one that grants nothing beyond
// what the identity already holds, leaves nothing to wait for. The whole wait, across every
// namespace, is bounded by templateAccessTimeout. Each API server has its own cache, so on a
// cluster with several, one that did not answer the check may still deny for a moment.
func (t templateIdentities) awaitAccess(ctx context.Context, token string, namespaces []string) error {
	if len(namespaces) == 0 {
		return nil
	}
	role, err := t.client.RbacV1().ClusterRoles().Get(ctx, TemplateClusterRole, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read ClusterRole %s: %w", TemplateClusterRole, err)
	}
	client, err := t.tokenClient(token)
	if err != nil {
		return fmt.Errorf("create a client for the issued template token: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, templateAccessTimeout)
	defer cancel()
	probe, ok, err := t.bindingProbe(waitCtx, client, role.Rules)
	if err != nil || !ok {
		return err
	}
	for _, namespace := range namespaces {
		if err := awaitNamespaceAccess(ctx, waitCtx, client, namespace, probe); err != nil {
			return err
		}
	}
	return nil
}

// bindingProbe returns the first request from ruleProbes(rules) that client's identity may not
// make in the template namespace. UCP never binds the identity there, so a request it may make
// there, such as one every authenticated user may make, would not show that a binding is in
// effect. It returns false when there is no such request: the role then grants the identity
// nothing it lacks, so there is no first write a late binding could deny.
func (t templateIdentities) bindingProbe(ctx context.Context, client kubernetes.Interface, rules []rbacv1.PolicyRule) (authorizationv1.ResourceAttributes, bool, error) {
	for _, probe := range ruleProbes(rules) {
		probe.Namespace = t.namespace
		allowed, err := accessAllowed(ctx, client, probe)
		if err != nil {
			return authorizationv1.ResourceAttributes{}, false, fmt.Errorf("check the template identity's access in namespace %s: %w", t.namespace, err)
		}
		if !allowed {
			return probe, true, nil
		}
	}
	return authorizationv1.ResourceAttributes{}, false, nil
}

// ruleProbes returns every request the resource rules of rules allow, one per combination of a
// rule's API group, resource, verb and resource name. RBAC matches each of these independently, so
// each combination is allowed by its rule. Values are copied as written, wildcards included.
func ruleProbes(rules []rbacv1.PolicyRule) []authorizationv1.ResourceAttributes {
	var probes []authorizationv1.ResourceAttributes
	for _, rule := range rules {
		names := rule.ResourceNames
		if len(names) == 0 {
			names = []string{""}
		}
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				resource, subresource, _ := strings.Cut(resource, "/")
				for _, verb := range rule.Verbs {
					for _, name := range names {
						probes = append(probes, authorizationv1.ResourceAttributes{
							Group: group, Resource: resource, Subresource: subresource, Verb: verb, Name: name,
						})
					}
				}
			}
		}
	}
	return probes
}

// awaitNamespaceAccess waits until client's identity may make probe in namespace, until waitCtx,
// the deadline of the whole wait, ends. ctx is the issuance's own context.
func awaitNamespaceAccess(ctx, waitCtx context.Context, client kubernetes.Interface, namespace string, probe authorizationv1.ResourceAttributes) error {
	probe.Namespace = namespace
	err := wait.PollUntilContextCancel(waitCtx, templateAccessInterval, true, func(ctx context.Context) (bool, error) {
		return accessAllowed(ctx, client, probe)
	})
	if err != nil && ctx.Err() == nil && errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("the API server did not enforce RoleBinding %s/%s for the template identity within %s",
			namespace, TemplateRoleBinding, templateAccessTimeout)
	}
	if err != nil {
		return fmt.Errorf("check the template identity's access in namespace %s: %w", namespace, err)
	}
	return nil
}

// accessAllowed asks the API server, with a SelfSubjectAccessReview, whether client's identity may make probe.
func accessAllowed(ctx context.Context, client kubernetes.Interface, probe authorizationv1.ResourceAttributes) (bool, error) {
	review, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &probe},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return review.Status.Allowed, nil
}

// protectedTemplateNamespace refuses Kubernetes' reserved kube- namespaces, where namespace admin
// rights reach cluster-wide credentials, and the namespace holding the template identities.
func protectedTemplateNamespace(namespace, identities string) error {
	switch {
	case namespace == "":
		return errors.New("the template identity requires an environment namespace")
	case namespace == identities:
		return fmt.Errorf("the template identity cannot deploy into the identity namespace %s", namespace)
	case strings.HasPrefix(namespace, "kube-"):
		return fmt.Errorf("the template identity cannot deploy into the reserved namespace %s", namespace)
	}
	return nil
}

// requestToken requests a token for service account namespace/name with the API server's default audience.
func requestToken(ctx context.Context, client kubernetes.Interface, namespace, name string, duration time.Duration) (*authenticationv1.TokenRequest, error) {
	seconds := int64(duration / time.Second)
	return client.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, name, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds},
	}, metav1.CreateOptions{})
}

// ensureServiceAccount returns environmentID's template service account, creating it on first use.
func (t templateIdentities) ensureServiceAccount(ctx context.Context, environmentID string) (string, error) {
	name := TemplateServiceAccountName(environmentID)
	err := retryConflicts(func() error {
		accounts := t.client.CoreV1().ServiceAccounts(t.namespace)
		existing, err := accounts.Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			if !strings.EqualFold(existing.Annotations[TemplateEnvironmentAnnotation], environmentID) {
				return fmt.Errorf("%w: service account %s/%s", errTemplateIdentityConflict, t.namespace, name)
			}
			return nil
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("read template service account %s/%s: %w", t.namespace, name, err)
		}
		if t.createNamespace {
			if err := t.ensureNamespace(ctx); err != nil {
				return err
			}
		}
		_, err = accounts.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: t.namespace, Labels: templateLabels,
			Annotations: map[string]string{TemplateEnvironmentAnnotation: environmentID},
		}}, metav1.CreateOptions{})
		return err
	})
	if err != nil {
		return "", err
	}
	return name, nil
}

func (t templateIdentities) ensureNamespace(ctx context.Context) error {
	_, err := t.client.CoreV1().Namespaces().Get(ctx, t.namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = t.client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: t.namespace, Labels: map[string]string{"app.kubernetes.io/part-of": "radius", "app.kubernetes.io/managed-by": "ucp"},
		}}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("ensure template identity namespace %s: %w", t.namespace, err)
	}
	return nil
}

// ownedNamespace reports whether namespace still has the UID Radius recorded when it created it.
// A recreated or never-recorded namespace is not owned, so it is never bound automatically.
func (t templateIdentities) ownedNamespace(ctx context.Context, namespace, uid string) (bool, error) {
	if uid == "" {
		return false, nil
	}
	live, err := t.client.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read namespace %s: %w", namespace, err)
	}
	return string(live.UID) == uid, nil
}

// ensureBinding makes namespace's TemplateRoleBinding grant exactly TemplateClusterRole to
// serviceAccount. A binding to another role, or to another environment's template service
// account, is refused; any other subject is repaired. Concurrent requests re-read and
// re-validate rather than failing.
func (t templateIdentities) ensureBinding(ctx context.Context, namespace, serviceAccount string) error {
	return retryConflicts(func() error { return t.reconcileBinding(ctx, namespace, serviceAccount) })
}

func (t templateIdentities) reconcileBinding(ctx context.Context, namespace, serviceAccount string) error {
	roleRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole}
	subjects := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: serviceAccount, Namespace: t.namespace}}
	bindings := t.client.RbacV1().RoleBindings(namespace)

	existing, err := bindings.Get(ctx, TemplateRoleBinding, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = bindings.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: namespace, Labels: bindingLabels(serviceAccount)},
			RoleRef:    roleRef, Subjects: subjects,
		}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("bind the template identity in namespace %s: %w", namespace, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the template identity binding in namespace %s: %w", namespace, err)
	}
	// The role reference is immutable; a binding to any other role is not ours.
	if existing.RoleRef != roleRef {
		return fmt.Errorf("RoleBinding %s/%s grants %s %s, not ClusterRole %s", namespace, TemplateRoleBinding,
			existing.RoleRef.Kind, existing.RoleRef.Name, TemplateClusterRole)
	}
	for _, subject := range existing.Subjects {
		if t.isTemplateSubject(subject) && subject.Name != serviceAccount {
			return fmt.Errorf("%w: RoleBinding %s/%s grants %s", errTemplateIdentityConflict, namespace, TemplateRoleBinding, subject.Name)
		}
	}
	if slices.Equal(existing.Subjects, subjects) && existing.Labels[TemplateIdentityLabel] == serviceAccount {
		return nil
	}
	existing.Subjects = subjects
	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	for key, value := range bindingLabels(serviceAccount) {
		existing.Labels[key] = value
	}
	if _, err := bindings.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("repair the template identity binding in namespace %s: %w", namespace, err)
	}
	return nil
}

// hasBinding reports whether namespace has a RoleBinding, of any name, that grants
// ClusterRole TemplateClusterRole to environment's template service account. It only
// reads, so an administrator's binding is accepted and none is ever created. It returns
// the service account as <namespace>/<name>.
func (t templateIdentities) hasBinding(ctx context.Context, namespace, environment string) (string, bool, error) {
	serviceAccount := TemplateServiceAccountName(environment)
	qualified := t.namespace + "/" + serviceAccount
	roleRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole}
	bindings, err := t.client.RbacV1().RoleBindings(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return qualified, false, fmt.Errorf("read the RoleBindings in namespace %s: %w", namespace, err)
	}
	for _, binding := range bindings.Items {
		if binding.RoleRef != roleRef {
			continue
		}
		for _, subject := range binding.Subjects {
			if subject.Kind == rbacv1.ServiceAccountKind && subject.Name == serviceAccount && subject.Namespace == t.namespace {
				return qualified, true, nil
			}
		}
	}
	return qualified, false, nil
}

func (t templateIdentities) isTemplateSubject(subject rbacv1.Subject) bool {
	return subject.Kind == rbacv1.ServiceAccountKind && subject.Namespace == t.namespace &&
		strings.HasPrefix(subject.Name, TemplateServiceAccountPrefix)
}

func bindingLabels(serviceAccount string) map[string]string {
	labels := map[string]string{TemplateIdentityLabel: serviceAccount}
	for key, value := range templateLabels {
		labels[key] = value
	}
	return labels
}

// EnvironmentExistsFunc reports whether an environment still exists. An error leaves the
// environment's identity in place.
type EnvironmentExistsFunc func(ctx context.Context, environmentID string) (bool, error)

// sweep deletes the template service account of every environment that no longer exists,
// and the RoleBindings that still grant only that service account. It continues past
// failures and returns them joined; the next sweep retries.
func (t templateIdentities) sweep(ctx context.Context, exists EnvironmentExistsFunc) error {
	accounts, err := t.client.CoreV1().ServiceAccounts(t.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/name=" + TemplateClusterRole + ",app.kubernetes.io/managed-by=ucp",
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list template service accounts: %w", err)
	}
	var errs []error
	for _, account := range accounts.Items {
		environmentID := account.Annotations[TemplateEnvironmentAnnotation]
		if environmentID == "" || account.Name != TemplateServiceAccountName(environmentID) {
			continue
		}
		found, err := exists(ctx, environmentID)
		if err != nil {
			errs = append(errs, fmt.Errorf("check environment of %s: %w", account.Name, err))
			continue
		}
		if found {
			continue
		}
		if err := t.removeBindings(ctx, account.Name); err != nil {
			errs = append(errs, err)
			continue
		}
		uid := account.UID
		err = t.client.CoreV1().ServiceAccounts(t.namespace).Delete(ctx, account.Name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete template service account %s: %w", account.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (t templateIdentities) removeBindings(ctx context.Context, serviceAccount string) error {
	bindings, err := t.client.RbacV1().RoleBindings(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		LabelSelector: TemplateIdentityLabel + "=" + serviceAccount,
	})
	if err != nil {
		return fmt.Errorf("list bindings of %s: %w", serviceAccount, err)
	}
	only := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: serviceAccount, Namespace: t.namespace}}
	var errs []error
	for _, binding := range bindings.Items {
		if binding.Name != TemplateRoleBinding || !slices.Equal(binding.Subjects, only) {
			continue
		}
		uid, version := types.UID(binding.UID), binding.ResourceVersion
		err := t.client.RbacV1().RoleBindings(binding.Namespace).Delete(ctx, binding.Name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete binding %s/%s: %w", binding.Namespace, binding.Name, err))
		}
	}
	return errors.Join(errs...)
}

type templateSweeper interface {
	sweepTemplateIdentities(ctx context.Context, exists EnvironmentExistsFunc) error
}

// SweepTemplateIdentities deletes the template service accounts, and their RoleBindings, of
// environments that no longer exist. Removal is eventual: it happens on the next sweep after
// an environment is deleted, and until then the broker refuses tokens for that environment.
func (b *Broker) SweepTemplateIdentities(ctx context.Context) error {
	exists := func(ctx context.Context, environmentID string) (bool, error) {
		_, err := b.database.Get(ctx, environmentID)
		if errors.Is(err, &database.ErrNotFound{}) {
			return false, nil
		}
		return err == nil, err
	}
	var errs []error
	if b.remoteTarget != nil {
		errs = append(errs, b.remoteTarget.sweepTemplateIdentities(ctx, exists))
	}
	if sweeper, ok := b.controlPlane.(templateSweeper); ok {
		errs = append(errs, sweeper.sweepTemplateIdentities(ctx, exists))
	}
	return errors.Join(errs...)
}

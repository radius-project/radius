// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	runtime_client "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
)

// targetWrites are the create and update actions a fake target received.
func targetWrites(tokens *tokenRequests) []string {
	var writes []string
	for _, action := range tokens.client.Actions() {
		if (action.GetVerb() == "create" || action.GetVerb() == "update") && action.GetResource().Resource != "selfsubjectaccessreviews" &&
			action.GetSubresource() == "" {
			writes = append(writes, action.GetVerb()+" "+action.GetResource().Resource)
		}
	}
	return writes
}

// forbidWrites makes the fake target refuse every create and update except access reviews and
// token requests.
func forbidWrites(tokens *tokenRequests) {
	forbid := func(action k8stesting.Action) (bool, runtime.Object, error) {
		resource := action.GetResource()
		if resource.Resource == "selfsubjectaccessreviews" || action.GetSubresource() == "token" {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: resource.Group, Resource: resource.Resource}, "", errors.New("denied"))
	}
	tokens.client.PrependReactor("create", "*", forbid)
	tokens.client.PrependReactor("update", "*", forbid)
}

// rbacDenied is the Forbidden error the Kubernetes authorization filter returns.
func rbacDenied(resource schema.GroupResource, name, verb, requested, namespace string) error {
	reason := fmt.Sprintf(`User "radius-target-deployer" cannot %s resource %q in API group %q`, verb, requested, resource.Group)
	if namespace != "" {
		reason += fmt.Sprintf(` in the namespace %q`, namespace)
	}
	return apierrors.NewForbidden(resource, name, errors.New(reason))
}

func TestRemoteTargetReadiness(t *testing.T) {
	provisioned := TargetIdentities{
		Namespace: testIdentities.Namespace, RecipeServiceAccount: testIdentities.RecipeServiceAccount,
		Provisioning: TargetProvisioning{RecipeClusterRole: "recipe-deployer", TemplateRules: testTemplateRules},
	}
	recipeRole := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "recipe-deployer"}}
	newTarget := func(t *testing.T, tokens *tokenRequests) *RemoteTarget {
		t.Helper()
		remote, err := newRemoteTarget(tokens.clientset(), tokens.access.client, clusterWithKubeSystem(controlPlaneUID, nil), clusterWithKubeSystem(targetUID, nil), testEndpoint, provisioned)
		require.NoError(t, err)
		return remote
	}

	t.Run("creates the missing identities and roles when the kubeconfig may", func(t *testing.T) {
		tokens := &tokenRequests{objects: []runtime.Object{recipeRole}}
		remote := newTarget(t, tokens)
		require.NoError(t, remote.ready(t.Context(), distinctProven))

		ctx := t.Context()
		namespace, err := tokens.client.CoreV1().Namespaces().Get(ctx, testIdentities.Namespace, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "ucp", namespace.Labels[targetManagedByLabel])
		account, err := tokens.client.CoreV1().ServiceAccounts(testIdentities.Namespace).Get(ctx, testIdentities.RecipeServiceAccount, metav1.GetOptions{})
		require.NoError(t, err)
		require.False(t, *account.AutomountServiceAccountToken)
		binding, err := tokens.client.RbacV1().ClusterRoleBindings().Get(ctx, "radius-recipe-recipe-deployer", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, "recipe-deployer", binding.RoleRef.Name)
		require.Equal(t, []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "radius-recipe", Namespace: testIdentities.Namespace}}, binding.Subjects)
		role, err := tokens.client.RbacV1().ClusterRoles().Get(ctx, TemplateClusterRole, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, testTemplateRules, role.Rules)
		require.Equal(t, "ucp", role.Labels[targetManagedByLabel])

		tokens.client.ClearActions()
		require.NoError(t, remote.ready(t.Context(), distinctProven))
		require.Empty(t, tokens.client.Actions(), "a ready target is not checked again")
	})

	t.Run("names what it could not create and the permissions the kubeconfig lacks", func(t *testing.T) {
		tokens := &tokenRequests{denied: func(attributes *authorizationv1.ResourceAttributes) bool {
			return attributes.Verb == "bind" || attributes.Resource == "rolebindings" && attributes.Verb == "delete"
		}}
		remote := newTarget(t, tokens)
		forbidWrites(tokens)

		err := remote.ready(t.Context(), distinctProven)
		var notReady *TargetNotReadyError
		require.ErrorAs(t, err, &notReady)
		require.Equal(t, []string{
			"Namespace radius-identities",
			"ServiceAccount radius-identities/radius-recipe",
			"ClusterRole recipe-deployer (UCP does not create the recipe role)",
			"ClusterRole radius-template",
		}, notReady.Missing)
		require.Equal(t, []string{
			"delete rolebindings.rbac.authorization.k8s.io in all namespaces",
			"bind clusterroles.rbac.authorization.k8s.io radius-template",
		}, notReady.Denied)
		require.Contains(t, notReady.Public(), "Target cluster prerequisites under component authorization")
		require.NotContains(t, notReady.Public(), "denied", "the API server message is not public")
	})

	t.Run("does not take over a recipe binding that UCP did not create", func(t *testing.T) {
		tokens := &tokenRequests{objects: []runtime.Object{recipeRole, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "radius-recipe-recipe-deployer"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "recipe-deployer"},
		}}}
		remote := newTarget(t, tokens)
		var notReady *TargetNotReadyError
		require.ErrorAs(t, remote.ready(t.Context(), distinctProven), &notReady)
		require.Len(t, notReady.Missing, 1)
		require.Contains(t, notReady.Missing[0], "a ClusterRoleBinding of that name exists that UCP does not manage")
		binding, err := tokens.client.RbacV1().ClusterRoleBindings().Get(t.Context(), "radius-recipe-recipe-deployer", metav1.GetOptions{})
		require.NoError(t, err)
		require.Empty(t, binding.Subjects)
	})

	recipeSubject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "radius-recipe", Namespace: testIdentities.Namespace}
	operatorAccount := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: testIdentities.RecipeServiceAccount, Namespace: testIdentities.Namespace}}
	t.Run("binds only a recipe service account that UCP created", func(t *testing.T) {
		tokens := &tokenRequests{objects: []runtime.Object{recipeRole, operatorAccount}}
		remote := newTarget(t, tokens)
		var notReady *TargetNotReadyError
		require.ErrorAs(t, remote.ready(t.Context(), distinctProven), &notReady)
		require.Equal(t, []string{"ClusterRoleBinding radius-recipe-recipe-deployer from ClusterRole recipe-deployer to ServiceAccount " +
			testIdentities.Namespace + "/radius-recipe (UCP binds only a ServiceAccount it created)"}, notReady.Missing)
		_, err := tokens.client.RbacV1().ClusterRoleBindings().Get(t.Context(), "radius-recipe-recipe-deployer", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "UCP must not bind an account it did not create")

		// An operator's binding of that account is used as it is.
		tokens = &tokenRequests{objects: []runtime.Object{recipeRole, operatorAccount, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "radius-recipe-recipe-deployer"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "recipe-deployer"},
			Subjects:   []rbacv1.Subject{recipeSubject},
		}}}
		require.NoError(t, newTarget(t, tokens).ready(t.Context(), distinctProven))
	})

	t.Run("reports a read the kubeconfig may not make", func(t *testing.T) {
		tokens := &tokenRequests{objects: []runtime.Object{recipeRole}}
		remote := newTarget(t, tokens)
		tokens.client.PrependReactor("get", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
			get := action.(k8stesting.GetAction)
			if get.GetResource().Resource == "serviceaccounts" || get.GetResource().Resource == "clusterrolebindings" {
				return true, nil, apierrors.NewForbidden(get.GetResource().GroupResource(), get.GetName(), errors.New("denied"))
			}
			return false, nil, nil
		})
		var notReady *TargetNotReadyError
		require.ErrorAs(t, remote.ready(t.Context(), distinctProven), &notReady)
		require.Equal(t, []string{
			"get serviceaccounts radius-recipe in namespace " + testIdentities.Namespace,
			"get clusterrolebindings.rbac.authorization.k8s.io radius-recipe-recipe-deployer",
		}, notReady.Denied)
		require.Equal(t, []string{"create namespaces", "create clusterroles"}, targetWrites(tokens), "UCP creates no account or binding it cannot read")
	})

	t.Run("uses an object another writer created after the read", func(t *testing.T) {
		tokens := &tokenRequests{objects: []runtime.Object{recipeRole}}
		remote := newTarget(t, tokens)
		tokens.client.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "" {
				return false, nil, nil
			}
			// The other writer is an operator, so UCP must not bind the account.
			require.NoError(t, tokens.client.Tracker().Add(operatorAccount))
			return true, nil, apierrors.NewAlreadyExists(action.GetResource().GroupResource(), testIdentities.RecipeServiceAccount)
		})
		var notReady *TargetNotReadyError
		require.ErrorAs(t, remote.ready(t.Context(), distinctProven), &notReady)
		require.Len(t, notReady.Missing, 1)
		require.Contains(t, notReady.Missing[0], "UCP binds only a ServiceAccount it created")
	})

	// seeded builds a target whose objects may carry this installation's ID.
	seeded := func(t *testing.T, objects func(install string) []runtime.Object) (*RemoteTarget, *tokenRequests) {
		t.Helper()
		tokens := &tokenRequests{objects: []runtime.Object{recipeRole}}
		remote := newTarget(t, tokens)
		install, err := remote.installID(t.Context())
		require.NoError(t, err)
		for _, object := range objects(install) {
			require.NoError(t, tokens.client.Tracker().Add(object))
		}
		return remote, tokens
	}
	recorded := func(install string, subject rbacv1.Subject) map[string]string {
		return map[string]string{recipeSubjectAnnotationPrefix + install: subjectString(subject)}
	}
	recipeBinding := func(name, role string, annotations map[string]string, subjects ...rbacv1.Subject) *rbacv1.ClusterRoleBinding {
		return &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: provisioningLabels(RecipeServiceAccount), Annotations: annotations},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   subjects,
		}
	}
	other := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "radius-recipe", Namespace: "other-install"}

	t.Run("updates only a template ClusterRole this installation created", func(t *testing.T) {
		stale := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}}}
		managed := func(install string) map[string]string { return map[string]string{templateInstallAnnotation: install} }
		for name, test := range map[string]struct {
			labels       map[string]string
			annotations  func(install string) map[string]string
			want         []rbacv1.PolicyRule
			wantNotReady bool
		}{
			"created by this installation": {labels: provisioningLabels(TemplateClusterRole), annotations: managed, want: testTemplateRules},
			"created by another installation": {labels: provisioningLabels(TemplateClusterRole), want: stale, wantNotReady: true,
				annotations: func(string) map[string]string { return managed("another-installation") }},
			"created by operators": {labels: map[string]string{"app.kubernetes.io/part-of": "radius"}, want: stale,
				annotations: func(string) map[string]string { return nil }},
		} {
			t.Run(name, func(t *testing.T) {
				remote, tokens := seeded(t, func(install string) []runtime.Object {
					return []runtime.Object{&rbacv1.ClusterRole{
						ObjectMeta: metav1.ObjectMeta{Name: TemplateClusterRole, Labels: test.labels, Annotations: test.annotations(install)}, Rules: stale,
					}}
				})
				err := remote.ready(t.Context(), distinctProven)
				if test.wantNotReady {
					var notReady *TargetNotReadyError
					require.ErrorAs(t, err, &notReady)
					require.Len(t, notReady.Missing, 1)
					require.Contains(t, notReady.Missing[0], "another Radius installation set")
				} else {
					require.NoError(t, err)
				}
				role, err := tokens.client.RbacV1().ClusterRoles().Get(t.Context(), TemplateClusterRole, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, test.want, role.Rules)
			})
		}
	})

	t.Run("two installations sharing a target do not overwrite each other's template rules", func(t *testing.T) {
		tokens := &tokenRequests{objects: []runtime.Object{recipeRole}}
		owner := newTarget(t, tokens)
		require.NoError(t, owner.ready(t.Context(), distinctProven))

		otherRules := []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"*"}}}
		second, err := newRemoteTarget(tokens.client, tokens.access.client, clusterWithKubeSystem("another-control-plane", nil), clusterWithKubeSystem(targetUID, nil), testEndpoint,
			TargetIdentities{Namespace: "other-identities", RecipeServiceAccount: testIdentities.RecipeServiceAccount,
				Provisioning: TargetProvisioning{RecipeClusterRole: "recipe-deployer", TemplateRules: otherRules}})
		require.NoError(t, err)
		var notReady *TargetNotReadyError
		require.ErrorAs(t, second.ready(t.Context(), distinctProven), &notReady)
		require.Equal(t, []string{"ClusterRole radius-template with this installation's rules (it exists with rules that another Radius installation set, and UCP updates only one this installation created)"}, notReady.Missing)
		role, err := tokens.client.RbacV1().ClusterRoles().Get(t.Context(), TemplateClusterRole, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, testTemplateRules, role.Rules)

		// The installation that created the role still updates it.
		owner.identities.Provisioning.TemplateRules = otherRules
		owner.invalidate()
		require.NoError(t, owner.ready(t.Context(), distinctProven))
		role, err = tokens.client.RbacV1().ClusterRoles().Get(t.Context(), TemplateClusterRole, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, otherRules, role.Rules)
	})

	t.Run("accepts the recipe binding earlier chart READMEs described", func(t *testing.T) {
		tokens := &tokenRequests{objects: []runtime.Object{recipeRole, operatorAccount, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "radius-recipe"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "recipe-deployer"},
			Subjects:   []rbacv1.Subject{recipeSubject},
		}}}
		require.NoError(t, newTarget(t, tokens).ready(t.Context(), distinctProven))
		_, err := tokens.client.RbacV1().ClusterRoleBindings().Get(t.Context(), "radius-recipe-recipe-deployer", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err))
	})

	t.Run("reports the recipe service account missing when its namespace could not be created", func(t *testing.T) {
		tokens := &tokenRequests{objects: []runtime.Object{recipeRole}}
		remote := newTarget(t, tokens)
		tokens.client.PrependReactor("create", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "", errors.New("denied"))
		})
		tokens.client.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "" {
				return false, nil, nil
			}
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, testIdentities.Namespace)
		})
		var notReady *TargetNotReadyError
		require.ErrorAs(t, remote.ready(t.Context(), distinctProven), &notReady)
		require.Equal(t, []string{
			"Namespace radius-identities",
			"ServiceAccount radius-identities/radius-recipe",
			"ClusterRoleBinding radius-recipe-recipe-deployer from ClusterRole recipe-deployer to ServiceAccount radius-identities/radius-recipe (UCP binds only a ServiceAccount it created)",
		}, notReady.Missing)
		require.NotContains(t, targetWrites(tokens), "create serviceaccounts")
	})

	t.Run("binds only a recipe service account this installation created", func(t *testing.T) {
		remote, tokens := seeded(t, func(string) []runtime.Object {
			account := operatorAccount.DeepCopy()
			account.Labels = provisioningLabels(RecipeServiceAccount)
			account.Annotations = map[string]string{recipeInstallAnnotation: "another-installation"}
			return []runtime.Object{account}
		})
		var notReady *TargetNotReadyError
		require.ErrorAs(t, remote.ready(t.Context(), distinctProven), &notReady)
		require.Len(t, notReady.Missing, 1)
		require.Contains(t, notReady.Missing[0], "UCP binds only a ServiceAccount it created")
		_, err := tokens.client.RbacV1().ClusterRoleBindings().Get(t.Context(), "radius-recipe-recipe-deployer", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err))
	})

	t.Run("removes only its own grants of a previous recipe role", func(t *testing.T) {
		remote, tokens := seeded(t, func(install string) []runtime.Object {
			operatorOwned := recipeBinding("operator-cluster-admin", "cluster-admin", recorded(install, recipeSubject), recipeSubject)
			operatorOwned.Labels = nil
			shared := recorded(install, recipeSubject)
			shared[recipeSubjectAnnotationPrefix+"another-installation"] = subjectString(other)
			return []runtime.Object{
				recipeBinding("radius-recipe-cluster-admin", "cluster-admin", recorded(install, recipeSubject), recipeSubject),
				recipeBinding("radius-recipe-shared-admin", "cluster-admin", shared, recipeSubject, other),
				recipeBinding("radius-recipe-unrecorded", "cluster-admin", nil, recipeSubject),
				operatorOwned,
			}
		})
		require.NoError(t, remote.ready(t.Context(), distinctProven))

		bindings := tokens.client.RbacV1().ClusterRoleBindings()
		_, err := bindings.Get(t.Context(), "radius-recipe-cluster-admin", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "a binding left without subjects is deleted")
		shared, err := bindings.Get(t.Context(), "radius-recipe-shared-admin", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []rbacv1.Subject{other}, shared.Subjects, "another installation keeps its subject")
		require.Equal(t, map[string]string{recipeSubjectAnnotationPrefix + "another-installation": subjectString(other)}, shared.Annotations)
		for _, name := range []string{"radius-recipe-unrecorded", "operator-cluster-admin"} {
			kept, err := bindings.Get(t.Context(), name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, []rbacv1.Subject{recipeSubject}, kept.Subjects, "UCP removes only subjects it recorded on bindings it manages")
		}
		current, err := bindings.Get(t.Context(), "radius-recipe-recipe-deployer", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []rbacv1.Subject{recipeSubject}, current.Subjects)
		require.Equal(t, recorded(remote.install, recipeSubject), current.Annotations)
	})

	t.Run("removes the grant and account of a previous identity namespace", func(t *testing.T) {
		previous := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "radius-recipe", Namespace: "previous-identities"}
		previousAccount := func(install string) *corev1.ServiceAccount {
			return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
				Name: previous.Name, Namespace: previous.Namespace, UID: "previous-account",
				Labels: provisioningLabels(RecipeServiceAccount), Annotations: map[string]string{recipeInstallAnnotation: install},
			}}
		}
		for name, test := range map[string]struct {
			account     func(install string) *corev1.ServiceAccount
			wantDeleted bool
		}{
			"created by this installation": {account: previousAccount, wantDeleted: true},
			"created by an operator": {account: func(string) *corev1.ServiceAccount {
				return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: previous.Name, Namespace: previous.Namespace}}
			}},
			"created by another installation": {account: func(string) *corev1.ServiceAccount { return previousAccount("another-installation") }},
		} {
			t.Run(name, func(t *testing.T) {
				remote, tokens := seeded(t, func(install string) []runtime.Object {
					return []runtime.Object{test.account(install),
						recipeBinding("radius-recipe-recipe-deployer", "recipe-deployer", recorded(install, previous), previous, other)}
				})
				require.NoError(t, remote.ready(t.Context(), distinctProven))

				binding, err := tokens.client.RbacV1().ClusterRoleBindings().Get(t.Context(), "radius-recipe-recipe-deployer", metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, []rbacv1.Subject{other, recipeSubject}, binding.Subjects)
				require.Equal(t, recorded(remote.install, recipeSubject), binding.Annotations)
				_, err = tokens.client.CoreV1().ServiceAccounts(previous.Namespace).Get(t.Context(), previous.Name, metav1.GetOptions{})
				require.Equal(t, test.wantDeleted, apierrors.IsNotFound(err), "UCP deletes only a previous account this installation created")
			})
		}
	})

	t.Run("the sweep removes a previous grant recreated after the target became ready", func(t *testing.T) {
		remote, tokens := seeded(t, func(string) []runtime.Object { return nil })
		require.NoError(t, remote.ready(t.Context(), distinctProven))
		// An old UCP pod, still configured for recipe role cluster-admin, recreates its grant.
		require.NoError(t, tokens.client.Tracker().Add(
			recipeBinding("radius-recipe-cluster-admin", "cluster-admin", recorded(remote.install, recipeSubject), recipeSubject)))

		require.NoError(t, remote.sweepRecipeGrants(t.Context()))
		_, err := tokens.client.RbacV1().ClusterRoleBindings().Get(t.Context(), "radius-recipe-cluster-admin", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err))
	})

	t.Run("reports a previous recipe grant the kubeconfig may not remove", func(t *testing.T) {
		remote, tokens := seeded(t, func(install string) []runtime.Object {
			return []runtime.Object{recipeBinding("radius-recipe-cluster-admin", "cluster-admin", recorded(install, recipeSubject), recipeSubject)}
		})
		tokens.client.PrependReactor("delete", "clusterrolebindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "radius-recipe-cluster-admin", errors.New("denied"))
		})
		var notReady *TargetNotReadyError
		require.ErrorAs(t, remote.ready(t.Context(), distinctProven), &notReady)
		require.Equal(t, []string{"delete clusterrolebindings radius-recipe-cluster-admin (it holds a recipe grant this installation no longer uses)"}, notReady.Denied)
		_, err := tokens.client.RbacV1().ClusterRoleBindings().Get(t.Context(), "radius-recipe-recipe-deployer", metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "UCP grants the current subject only after removing the previous grant")
	})

	t.Run("keeps tracking a previous subject it may not remove", func(t *testing.T) {
		previous := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "radius-recipe", Namespace: "previous-identities"}
		remote, tokens := seeded(t, func(install string) []runtime.Object {
			return []runtime.Object{recipeBinding("radius-recipe-recipe-deployer", "recipe-deployer", recorded(install, previous), previous)}
		})
		tokens.client.PrependReactor("delete", "clusterrolebindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "radius-recipe-recipe-deployer", errors.New("denied"))
		})
		var notReady *TargetNotReadyError
		require.ErrorAs(t, remote.ready(t.Context(), distinctProven), &notReady)
		require.Equal(t, []string{"delete clusterrolebindings radius-recipe-recipe-deployer (it holds a recipe grant this installation no longer uses)"}, notReady.Denied)
		binding, err := tokens.client.RbacV1().ClusterRoleBindings().Get(t.Context(), "radius-recipe-recipe-deployer", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []rbacv1.Subject{previous}, binding.Subjects)
		require.Equal(t, recorded(remote.install, previous), binding.Annotations, "the previous subject is still recorded so a later check removes it")
	})

	t.Run("requires listing recipe bindings only from a kubeconfig that may have created them", func(t *testing.T) {
		listDenied := []string{"list clusterrolebindings.rbac.authorization.k8s.io (UCP may create recipe ClusterRoleBindings and must find them to remove previous grants)"}
		operatorBinding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "radius-recipe-recipe-deployer"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "recipe-deployer"},
			Subjects:   []rbacv1.Subject{recipeSubject},
		}
		for name, test := range map[string]struct {
			mayCreate  bool
			objects    []runtime.Object
			wantDenied []string
		}{
			"may create": {mayCreate: true, wantDenied: listDenied},
			// UCP created the recipe service account, so it may have bound it before the
			// kubeconfig lost its create permission.
			"may not create, and UCP created the account":         {wantDenied: listDenied},
			"may not create, and an operator created the account": {objects: []runtime.Object{operatorAccount, operatorBinding}},
		} {
			t.Run(name, func(t *testing.T) {
				tokens := &tokenRequests{objects: append([]runtime.Object{recipeRole}, test.objects...), denied: func(attributes *authorizationv1.ResourceAttributes) bool {
					return !test.mayCreate && attributes.Resource == "clusterrolebindings" && attributes.Verb == "create"
				}}
				remote := newTarget(t, tokens)
				tokens.client.PrependReactor("list", "clusterrolebindings", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "", errors.New("denied"))
				})
				err := remote.ready(t.Context(), distinctProven)
				if test.wantDenied == nil {
					require.NoError(t, err)
					return
				}
				var notReady *TargetNotReadyError
				require.ErrorAs(t, err, &notReady)
				require.Equal(t, test.wantDenied, notReady.Denied)
			})
		}
	})

	t.Run("repeats a failed check after the retry interval or when invalidated", func(t *testing.T) {
		tokens := &tokenRequests{}
		remote := newTarget(t, tokens)
		now := fixtureNow
		remote.now = func() time.Time { return now }
		require.Error(t, remote.ready(t.Context(), distinctProven), "the recipe ClusterRole is missing")

		tokens.client.ClearActions()
		require.Error(t, remote.ready(t.Context(), distinctProven))
		require.Empty(t, tokens.client.Actions(), "a recent failure is reported without contacting the target")

		_, err := tokens.client.RbacV1().ClusterRoles().Create(t.Context(), recipeRole, metav1.CreateOptions{})
		require.NoError(t, err)
		now = now.Add(targetReadinessRetry)
		require.NoError(t, remote.ready(t.Context(), distinctProven))

		remote.invalidate()
		tokens.client.ClearActions()
		require.NoError(t, remote.ready(t.Context(), distinctProven))
		require.NotEmpty(t, tokens.client.Actions(), "an invalidated target is checked again")
	})

	t.Run("bounds a check that hangs, and keeps no result of a cancelled caller", func(t *testing.T) {
		remote := newTarget(t, &tokenRequests{objects: []runtime.Object{recipeRole}})
		previous := targetReadinessTimeout
		targetReadinessTimeout = 10 * time.Millisecond
		t.Cleanup(func() { targetReadinessTimeout = previous })
		hang := func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}
		require.ErrorIs(t, remote.ready(t.Context(), hang), context.DeadlineExceeded)

		remote.readiness.err = nil
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, remote.ready(cancelled, hang), context.Canceled)
		require.NoError(t, remote.ready(t.Context(), distinctProven), "another caller checks the target again")
	})
}

func TestPrepareRemoteTarget(t *testing.T) {
	t.Run("writes nothing to a kubeconfig that reaches the control-plane cluster", func(t *testing.T) {
		f := newRemoteFixture(t, remoteConfig{target: clusterWithKubeSystem(controlPlaneUID, nil)})
		f.tokens.client.ClearActions()
		require.ErrorIs(t, f.broker.PrepareRemoteTarget(t.Context()), errTargetIsControlPlane)
		require.Empty(t, f.tokens.client.Actions())
	})

	t.Run("readies a separate target", func(t *testing.T) {
		f := newRemoteFixture(t, remoteConfig{})
		require.NoError(t, f.broker.PrepareRemoteTarget(t.Context()))
		require.Equal(t, []string{"create namespaces", "create serviceaccounts", "create clusterroles"}, targetWrites(f.tokens))
	})

	t.Run("does nothing without a remote target", func(t *testing.T) {
		f, _ := newControlPlaneFixture(t, fixtureConfig{}, nil)
		require.NoError(t, f.broker.PrepareRemoteTarget(t.Context()))
	})
}

func TestRemoteTargetNotReadyDenials(t *testing.T) {
	notReady := func(t *testing.T) *remoteFixture {
		t.Helper()
		f := newRemoteFixture(t, remoteConfig{tokens: &tokenRequests{denied: func(attributes *authorizationv1.ResourceAttributes) bool {
			return attributes.Resource == "rolebindings" && attributes.Verb == "create"
		}}})
		return f
	}
	requireNotReady := func(t *testing.T, err error) {
		t.Helper()
		var denied *authz.DeniedError
		require.ErrorAs(t, err, &denied)
		require.Equal(t, v1.CodeTargetClusterNotReady, denied.Code)
		require.Contains(t, denied.Detail, "create rolebindings.rbac.authorization.k8s.io in all namespaces")
	}

	t.Run("a token request", func(t *testing.T) {
		f := notReady(t)
		_, err := f.broker.KubernetesToken(f.ctx, f.grant)
		requireNotReady(t, err)
		require.Empty(t, f.tokens.requests, "no token is requested from a target that is not ready")
	})

	t.Run("reaches the caller as an actionable 503", func(t *testing.T) {
		f := notReady(t)
		response := serve(t, f.brokerFixture, f.ctx, http.MethodPost, credentialbroker.KubernetesTokenPath,
			credentialbroker.KubernetesTokenRequest{Grant: f.grant})
		body := responseBody[v1.ErrorResponse](t, response, http.StatusServiceUnavailable)
		require.Equal(t, v1.CodeTargetClusterNotReady, body.Error.Code)
		require.Contains(t, body.Error.Message, "create rolebindings.rbac.authorization.k8s.io in all namespaces")
		require.Contains(t, body.Error.Message, "Target cluster prerequisites under component authorization")
	})

	t.Run("a namespace request", func(t *testing.T) {
		f := notReady(t)
		_, err := f.broker.EnsureKubernetesNamespace(context.WithValue(t.Context(), testIdentityKey{}, holder), namespaceRequest("team-app"))
		requireNotReady(t, err)
	})

	t.Run("a namespace the kubeconfig may not create", func(t *testing.T) {
		f := newRemoteFixture(t, remoteConfig{})
		require.NoError(t, f.broker.PrepareRemoteTarget(t.Context()))
		forbidWrites(f.tokens)
		_, err := f.broker.EnsureKubernetesNamespace(context.WithValue(t.Context(), testIdentityKey{}, holder), namespaceRequest("team-app"))
		var denied *authz.DeniedError
		require.ErrorAs(t, err, &denied)
		require.Equal(t, v1.CodeTargetClusterNotReady, denied.Code)
		require.Contains(t, denied.Detail, "access namespaces")
		require.False(t, f.broker.remoteTarget.readiness.ready, "a refusal invalidates readiness")
	})

	forbidKubeSystem := &interceptor.Funcs{Get: func(context.Context, runtime_client.WithWatch, runtime_client.ObjectKey, runtime_client.Object, ...runtime_client.GetOption) error {
		return rbacDenied(schema.GroupResource{Resource: "namespaces"}, "kube-system", "get", "namespaces", "")
	}}
	t.Run("a kubeconfig that may not identify the target", func(t *testing.T) {
		f := newRemoteFixture(t, remoteConfig{target: clusterWithKubeSystem(targetUID, forbidKubeSystem)})
		for name, err := range map[string]error{
			"token":     second(f.broker.KubernetesToken(f.ctx, f.grant)),
			"namespace": second(f.broker.EnsureKubernetesNamespace(context.WithValue(t.Context(), testIdentityKey{}, holder), namespaceRequest("team-app"))),
		} {
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied, name)
			require.Equal(t, v1.CodeTargetClusterNotReady, denied.Code, name)
			require.Contains(t, denied.Detail, "get namespaces", name)
		}
	})

	t.Run("a control-plane identity failure is not a target prerequisite", func(t *testing.T) {
		f := newRemoteFixture(t, remoteConfig{controlPlane: clusterWithKubeSystem(controlPlaneUID, forbidKubeSystem)})
		_, err := f.broker.KubernetesToken(f.ctx, f.grant)
		var denied *authz.DeniedError
		require.ErrorAs(t, err, &denied)
		require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
	})
}

func second[T any](_ T, err error) error { return err }

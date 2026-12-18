//go:build !windows

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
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

// installDeploymentIdentities creates what the Helm chart's
// global/deployment-identities.yaml renders: the recipe identity and the template
// ClusterRole. UCP creates each environment's template service account itself.
func installDeploymentIdentities(t *testing.T, client kubernetes.Interface) {
	t.Helper()
	ctx := t.Context()
	for _, namespace := range []string{releaseNamespace, DefaultTemplateNamespace, "team", "team-app", "other"} {
		_, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	_, err := client.CoreV1().ServiceAccounts(releaseNamespace).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: RecipeServiceAccount}, AutomountServiceAccountToken: to.Ptr(false),
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = client.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: TemplateClusterRole},
		Rules:      chartTemplateRules,
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = client.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: RecipeServiceAccount},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: RecipeServiceAccount, Namespace: releaseNamespace}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}

// chartTemplateRules mirrors the radius-template ClusterRole rules in
// deploy/Chart/templates/global/deployment-identities.yaml.
var chartTemplateRules = []rbacv1.PolicyRule{
	{
		APIGroups: []string{""},
		Resources: []string{
			"configmaps", "endpoints", "events", "persistentvolumeclaims", "pods", "pods/attach", "pods/eviction",
			"pods/exec", "pods/log", "pods/portforward", "podtemplates", "replicationcontrollers",
			"replicationcontrollers/scale", "secrets", "serviceaccounts", "serviceaccounts/token", "services",
		},
		Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"},
	},
	{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get"}},
	{
		APIGroups: []string{rbacv1.GroupName}, Resources: []string{"roles", "rolebindings"},
		Verbs: []string{"create", "get", "update", "patch", "delete"},
	},
	{
		APIGroups: []string{
			"apps", "autoscaling", "batch", "coordination.k8s.io", "discovery.k8s.io", "events.k8s.io",
			"networking.k8s.io", "policy",
		},
		Resources: []string{"*"},
		Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"},
	},
	{
		APIGroups: []string{"projectcontour.io"}, Resources: []string{"httpproxies"},
		Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"},
	},
	{
		APIGroups: []string{"secrets-store.csi.x-k8s.io"}, Resources: []string{"secretproviderclasses"},
		Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"},
	},
	{
		APIGroups: []string{"dapr.io"}, Resources: []string{"components"},
		Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"},
	},
	{
		APIGroups: []string{"gateway.networking.k8s.io"}, Resources: []string{"httproutes", "tlsroutes", "tcproutes", "udproutes"},
		Verbs: []string{"get", "create", "patch", "delete"},
	},
}

func clusterRole(name string) *rbacv1.ClusterRole {
	return &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}},
	}
}

func configMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "app-config"}}
}

// TestControlPlaneIssuerAgainstAPIServer runs the control-plane issuer, alone
// and behind Broker.KubernetesToken as a consumer reaches it through
// credentialbroker.TargetRESTConfigForMode: the record, not the consumer,
// selects the identity, and a template deployment cannot create a ClusterRole
// while an approved recipe can.
func TestControlPlaneIssuerAgainstAPIServer(t *testing.T) {
	adminConfig := startAPIServer(t)
	admin, err := kubernetes.NewForConfig(adminConfig)
	require.NoError(t, err)
	installDeploymentIdentities(t, admin)
	issuer, err := NewControlPlaneIssuer(admin, releaseNamespace, DefaultTemplateNamespace)
	require.NoError(t, err)
	ctx := t.Context()

	namespaceUID := func(t *testing.T, name string) string {
		namespace, err := admin.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		return string(namespace.UID)
	}
	// newBroker's environment namespace is one Radius created for it.
	newBroker := func(t *testing.T, namespace string, recipe *model.RecipeReference) *brokerFixture {
		t.Helper()
		return newFixture(t, fixtureConfig{environment: ownedEnvironment(namespace, namespaceUID(t, namespace)), recipe: recipe,
			options: kubernetesOnly(func(o *Options) { o.ControlPlane = issuer })})
	}
	// consumer's record is for an application whose resolved namespace is
	// applicationNamespace with the recorded uid, or an application not created yet
	// when it is "".
	consumer := func(t *testing.T, recipe *model.RecipeReference, applicationNamespace, uid string) kubernetes.Interface {
		t.Helper()
		f := newBroker(t, "team", recipe)
		if applicationNamespace != "" {
			require.NoError(t, f.db.Save(ctx, &database.Object{Metadata: database.Metadata{ID: applicationID},
				Data: ownedApplication(environmentID, applicationNamespace, uid)}))
		}
		mounted := func() (*rest.Config, error) {
			t.Fatal("enforce must not read the standing configuration")
			return nil, nil
		}
		restConfig, err := credentialbroker.TargetRESTConfigForMode(ctx, authz.ModeEnforce, mounted, holderIssuer{f.broker}, &f.grant, adminConfig)
		require.NoError(t, err)
		client, err := kubernetes.NewForConfig(restConfig)
		require.NoError(t, err)
		return client
	}

	t.Run("issued tokens expire", func(t *testing.T) {
		token, err := issuer.IssueKubernetes(ctx, KubernetesIssueRequest{
			Identity: KubernetesTemplateIdentity, Environment: environmentID, Namespace: "team", Duration: 10 * time.Minute,
		})
		require.NoError(t, err)
		require.NotEmpty(t, token.Token)
		require.True(t, token.ExpirationTimestamp.After(time.Now()))
	})

	t.Run("template deployment is confined to the environment namespace", func(t *testing.T) {
		template := consumer(t, nil, "", "")
		require.Equal(t, "system:serviceaccount:radius-deployers:"+TemplateServiceAccountName(environmentID), username(t, template))
		_, err := template.CoreV1().ConfigMaps("team").Create(ctx, configMap(), metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = template.RbacV1().ClusterRoles().Create(ctx, clusterRole("template-escape"), metav1.CreateOptions{})
		requireForbidden(t, err)
		for _, namespace := range []string{"team-app", "other", releaseNamespace} {
			_, err = template.CoreV1().ConfigMaps(namespace).Create(ctx, configMap(), metav1.CreateOptions{})
			requireForbidden(t, err)
		}
		_, err = template.CoreV1().Namespaces().Update(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: "team", Labels: map[string]string{"pod-security.kubernetes.io/enforce": "privileged"},
		}}, metav1.UpdateOptions{})
		requireForbidden(t, err)
		requireForbidden(t, template.CoreV1().Namespaces().Delete(ctx, "team", metav1.DeleteOptions{}))

		// It cannot grant itself more inside its namespace: without escalate or bind,
		// a Role or RoleBinding may grant only what it already holds there.
		for _, rule := range []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"update"}},
			{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"escalate"}},
			{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"roles"}, Verbs: []string{"escalate", "bind"}},
		} {
			_, err = template.RbacV1().Roles("team").Create(ctx, &rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{Name: "escalated"}, Rules: []rbacv1.PolicyRule{rule},
			}, metav1.CreateOptions{})
			requireForbidden(t, err)
		}
		_, err = template.RbacV1().RoleBindings("team").Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "admin"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			Subjects: []rbacv1.Subject{{
				Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccountName(environmentID), Namespace: DefaultTemplateNamespace,
			}},
		}, metav1.CreateOptions{})
		requireForbidden(t, err)
	})

	t.Run("template deployment manages Roles only in its bound namespace", func(t *testing.T) {
		template := consumer(t, nil, "", "")
		// Applications RP gives a container's service account a Role it holds itself.
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "container-secrets"},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list"}}},
		}
		binding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "container-secrets"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "container", Namespace: "team"}},
		}
		_, err := template.RbacV1().Roles("team").Create(ctx, role, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = template.RbacV1().RoleBindings("team").Create(ctx, binding, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = template.RbacV1().Roles("team").Patch(ctx, role.Name, types.MergePatchType,
			[]byte(`{"metadata":{"labels":{"radius.dev/resource":"container"}}}`), metav1.PatchOptions{})
		require.NoError(t, err)
		require.NoError(t, template.RbacV1().RoleBindings("team").Delete(ctx, binding.Name, metav1.DeleteOptions{}))
		require.NoError(t, template.RbacV1().Roles("team").Delete(ctx, role.Name, metav1.DeleteOptions{}))

		for _, namespace := range []string{"team-app", "other", releaseNamespace} {
			_, err = template.RbacV1().Roles(namespace).Create(ctx, role, metav1.CreateOptions{})
			requireForbidden(t, err)
			_, err = template.RbacV1().RoleBindings(namespace).Create(ctx, binding, metav1.CreateOptions{})
			requireForbidden(t, err)
		}
		_, err = template.RbacV1().Roles("team").List(ctx, metav1.ListOptions{})
		requireForbidden(t, err)
	})

	t.Run("template deployment reads only its bound namespace object", func(t *testing.T) {
		template := consumer(t, nil, "", "")
		_, err := template.CoreV1().Namespaces().Get(ctx, "team", metav1.GetOptions{})
		require.NoError(t, err)
		for _, namespace := range []string{"other", releaseNamespace} {
			_, err = template.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
			requireForbidden(t, err)
		}
		_, err = template.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
		requireForbidden(t, err)
	})

	t.Run("template deployment is not bound in a namespace Radius did not create", func(t *testing.T) {
		template := consumer(t, nil, "other", "")
		_, err := template.CoreV1().ConfigMaps("other").Create(ctx, configMap(), metav1.CreateOptions{})
		requireForbidden(t, err)
	})

	t.Run("template identities of different environments are isolated", func(t *testing.T) {
		other := TemplateServiceAccountName(environmentID + "-other")
		token, err := issuer.IssueKubernetes(ctx, KubernetesIssueRequest{
			Identity: KubernetesTemplateIdentity, Environment: environmentID + "-other", Namespace: "other", Duration: 10 * time.Minute,
		})
		require.NoError(t, err)
		require.Equal(t, "system:serviceaccount:radius-deployers:"+other, token.ServiceAccount)
		template := consumer(t, nil, "", "")
		_, err = template.CoreV1().ConfigMaps("other").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "isolated"}}, metav1.CreateOptions{})
		requireForbidden(t, err)
	})

	t.Run("template deployment reaches its application namespace", func(t *testing.T) {
		template := consumer(t, nil, "team-app", namespaceUID(t, "team-app"))
		for _, namespace := range []string{"team", "team-app"} {
			_, err := template.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "app-namespace-config"}}, metav1.CreateOptions{})
			require.NoError(t, err)
		}
		for _, namespace := range []string{"other", releaseNamespace} {
			_, err := template.CoreV1().ConfigMaps(namespace).Create(ctx, configMap(), metav1.CreateOptions{})
			requireForbidden(t, err)
		}
	})

	t.Run("approved recipe deployment can create a ClusterRole", func(t *testing.T) {
		recipe := consumer(t, &model.RecipeReference{Reference: pinnedRecipe}, "", "")
		require.Equal(t, "system:serviceaccount:radius-system:radius-recipe", username(t, recipe))
		_, err := recipe.RbacV1().ClusterRoles().Create(ctx, clusterRole("approved-recipe"), metav1.CreateOptions{})
		require.NoError(t, err)
	})

	t.Run("a pre-existing environment namespace is bound only by an administrator", func(t *testing.T) {
		const environment = environmentID + "-preexisting"
		const namespace = "preexisting"
		_, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		require.NoError(t, err)
		issue := func() kubernetes.Interface {
			token, err := issuer.IssueKubernetes(ctx, KubernetesIssueRequest{
				Identity: KubernetesTemplateIdentity, Environment: environment, Namespace: namespace, Duration: 10 * time.Minute,
			})
			require.NoError(t, err)
			client, err := kubernetes.NewForConfig(&rest.Config{Host: adminConfig.Host, TLSClientConfig: rest.TLSClientConfig{CAData: adminConfig.CAData}, BearerToken: token.Token})
			require.NoError(t, err)
			return client
		}
		_, err = issue().CoreV1().ConfigMaps(namespace).Create(ctx, configMap(), metav1.CreateOptions{})
		requireForbidden(t, err)
		_, err = admin.RbacV1().RoleBindings(namespace).Get(ctx, TemplateRoleBinding, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "UCP must not bind a namespace Radius did not create")

		subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccountName(environment), Namespace: DefaultTemplateNamespace}
		binding, err := admin.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "admin-template"}, RoleRef: templateRoleRef,
			Subjects: []rbacv1.Subject{subject},
		}, metav1.CreateOptions{})
		grantedAt := time.Now()
		require.NoError(t, err)
		client := issue()
		_, err = client.CoreV1().ConfigMaps(namespace).Create(ctx, configMap(), metav1.CreateOptions{})
		if apierrors.IsForbidden(err) {
			t.Logf("ConfigMap create forbidden %s after RoleBinding %s/%s was created (resourceVersion=%s, role=%s, subject=%s/%s)",
				time.Since(grantedAt), namespace, binding.Name, binding.ResourceVersion, binding.RoleRef.Name, subject.Namespace, subject.Name)
			logConfigMapCreateAccess(t, client, namespace, grantedAt)
		}
		require.NoError(t, err)
		_, err = admin.RbacV1().RoleBindings(namespace).Get(ctx, TemplateRoleBinding, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err))
	})

	t.Run("the control-plane namespace is denied for every identity", func(t *testing.T) {
		for _, recipe := range []*model.RecipeReference{nil, {Reference: pinnedRecipe}} {
			f := newBroker(t, releaseNamespace, recipe)
			_, err := f.broker.KubernetesToken(f.ctx, f.grant)
			denialCode(t, err, v1.CodeCredentialIssuanceDenied)
		}
	})
}

func logConfigMapCreateAccess(t *testing.T, client kubernetes.Interface, namespace string, grantedAt time.Time) {
	t.Helper()

	// Observe the same identity's access without retrying the failed write.
	err := wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 3*time.Second, true, func(ctx context.Context) (bool, error) {
		review, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: namespace, Verb: "create", Resource: "configmaps"},
			},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, err
		}

		status := review.Status
		t.Logf("ConfigMap create access %s after RoleBinding creation: allowed=%t denied=%t reason=%q evaluationError=%q",
			time.Since(grantedAt), status.Allowed, status.Denied, status.Reason, status.EvaluationError)
		return status.Allowed, nil
	})
	if err != nil {
		t.Logf("ConfigMap create access observation ended: %v", err)
	}
}

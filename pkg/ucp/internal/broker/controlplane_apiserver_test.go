//go:build !windows

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/to"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// installDeploymentIdentities creates what the Helm chart's
// global/deployment-identities.yaml renders for the two identities.
func installDeploymentIdentities(t *testing.T, client kubernetes.Interface) {
	t.Helper()
	ctx := t.Context()
	for _, namespace := range []string{releaseNamespace, "team", "team-app", "other"} {
		_, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	for _, name := range []string{TemplateServiceAccount, RecipeServiceAccount} {
		_, err := client.CoreV1().ServiceAccounts(releaseNamespace).Create(ctx, &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: name}, AutomountServiceAccountToken: to.Ptr(false),
		}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	_, err := client.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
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
	{
		APIGroups: []string{
			"apps", "autoscaling", "batch", "coordination.k8s.io", "discovery.k8s.io", "events.k8s.io",
			"networking.k8s.io", "policy", "rbac.authorization.k8s.io",
		},
		Resources: []string{"*"},
		Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"},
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
	issuer, err := NewControlPlaneIssuer(admin, releaseNamespace)
	require.NoError(t, err)
	ctx := t.Context()

	newBroker := func(t *testing.T, namespace string, recipe *model.RecipeReference) *brokerFixture {
		t.Helper()
		return newFixture(t, fixtureConfig{environment: kubernetesEnvironment(namespace), recipe: recipe,
			options: kubernetesOnly(func(o *Options) { o.ControlPlane = issuer })})
	}
	// consumer's record is for an application whose resolved namespace is
	// applicationNamespace, or an application not created yet when it is "".
	consumer := func(t *testing.T, recipe *model.RecipeReference, applicationNamespace string) kubernetes.Interface {
		t.Helper()
		f := newBroker(t, "team", recipe)
		if applicationNamespace != "" {
			require.NoError(t, f.db.Save(ctx, &database.Object{Metadata: database.Metadata{ID: applicationID},
				Data: kubernetesApplication(environmentID, applicationNamespace)}))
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
		token, err := issuer.IssueKubernetes(ctx, KubernetesIssueRequest{Identity: KubernetesTemplateIdentity, Namespace: "team", Duration: 10 * time.Minute})
		require.NoError(t, err)
		require.NotEmpty(t, token.Token)
		require.True(t, token.ExpirationTimestamp.After(time.Now()))
	})

	t.Run("template deployment is confined to the environment namespace", func(t *testing.T) {
		template := consumer(t, nil, "")
		require.Equal(t, "system:serviceaccount:radius-system:radius-template", username(t, template))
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

		// It cannot grant itself more inside its namespace.
		_, err = template.RbacV1().Roles("team").Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "namespace-editor"},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"update"}}},
		}, metav1.CreateOptions{})
		requireForbidden(t, err)
		_, err = template.RbacV1().RoleBindings("team").Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "admin"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccount, Namespace: releaseNamespace}},
		}, metav1.CreateOptions{})
		requireForbidden(t, err)
	})

	t.Run("template deployment reaches its application namespace", func(t *testing.T) {
		template := consumer(t, nil, "team-app")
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
		recipe := consumer(t, &model.RecipeReference{Reference: pinnedRecipe}, "")
		require.Equal(t, "system:serviceaccount:radius-system:radius-recipe", username(t, recipe))
		_, err := recipe.RbacV1().ClusterRoles().Create(ctx, clusterRole("approved-recipe"), metav1.CreateOptions{})
		require.NoError(t, err)
	})

	t.Run("the control-plane namespace is denied for every identity", func(t *testing.T) {
		for _, recipe := range []*model.RecipeReference{nil, {Reference: pinnedRecipe}} {
			f := newBroker(t, releaseNamespace, recipe)
			_, err := f.broker.KubernetesToken(f.ctx, f.grant)
			denialCode(t, err, v1.CodeCredentialIssuanceDenied)
		}
	})
}

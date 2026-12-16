// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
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

func TestRemoteTargetReadiness(t *testing.T) {
	provisioned := TargetIdentities{
		Namespace: testIdentities.Namespace, RecipeServiceAccount: testIdentities.RecipeServiceAccount,
		Provisioning: TargetProvisioning{RecipeClusterRole: "recipe-deployer", TemplateRules: testTemplateRules},
	}
	recipeRole := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "recipe-deployer"}}
	newTarget := func(t *testing.T, tokens *tokenRequests) *RemoteTarget {
		t.Helper()
		remote, err := newRemoteTarget(tokens.clientset(), clusterWithKubeSystem(controlPlaneUID, nil), clusterWithKubeSystem(targetUID, nil), testEndpoint, provisioned)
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

	t.Run("updates only a template ClusterRole that UCP manages", func(t *testing.T) {
		stale := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}}}
		for name, test := range map[string]struct {
			labels map[string]string
			want   []rbacv1.PolicyRule
		}{
			"managed by UCP":       {labels: map[string]string{targetManagedByLabel: "ucp"}, want: testTemplateRules},
			"created by operators": {labels: map[string]string{"app.kubernetes.io/part-of": "radius"}, want: stale},
		} {
			t.Run(name, func(t *testing.T) {
				tokens := &tokenRequests{objects: []runtime.Object{recipeRole, &rbacv1.ClusterRole{
					ObjectMeta: metav1.ObjectMeta{Name: TemplateClusterRole, Labels: test.labels}, Rules: stale,
				}}}
				remote := newTarget(t, tokens)
				require.NoError(t, remote.ready(t.Context(), distinctProven))
				role, err := tokens.client.RbacV1().ClusterRoles().Get(t.Context(), TemplateClusterRole, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, test.want, role.Rules)
			})
		}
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
		return apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "kube-system", errors.New("denied"))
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
			require.Contains(t, denied.Detail, "access namespaces kube-system", name)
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

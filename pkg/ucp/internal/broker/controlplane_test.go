// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"errors"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/stretchr/testify/require"
)

const releaseNamespace = "radius-system"

// newTestIssuer returns an issuer over a fake clientset whose TokenRequests
// succeed and record the requested service account and lifetime.
func newTestIssuer(t *testing.T, objects ...runtime.Object) (*ControlPlaneIssuer, *fake.Clientset, *[]*authenticationv1.TokenRequest) {
	t.Helper()
	client := fake.NewClientset(objects...)
	var requests []*authenticationv1.TokenRequest
	client.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create := action.(k8stesting.CreateActionImpl)
		if create.GetSubresource() != "token" {
			return false, nil, nil
		}
		request := create.GetObject().(*authenticationv1.TokenRequest).DeepCopy()
		request.Name, request.Namespace = create.Name, create.GetNamespace()
		requests = append(requests, request)
		request.Status = authenticationv1.TokenRequestStatus{
			Token: "token-for-" + request.Name, ExpirationTimestamp: metav1.NewTime(fixtureNow.Add(time.Hour)),
		}
		return true, request, nil
	})
	issuer, err := NewControlPlaneIssuer(client, releaseNamespace)
	require.NoError(t, err)
	return issuer, client, &requests
}

func requireNoRoleBindings(t *testing.T, client *fake.Clientset, namespace string) {
	t.Helper()
	bindings, err := client.RbacV1().RoleBindings(namespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, bindings.Items)
}

func TestNewControlPlaneIssuerRejectsMissingDependencies(t *testing.T) {
	_, err := NewControlPlaneIssuer(nil, releaseNamespace)
	require.Error(t, err)
	_, err = NewControlPlaneIssuer(fake.NewClientset(), "")
	require.Error(t, err)
}

func TestControlPlaneIssuerTemplateBindsOnlyTheEnvironmentNamespace(t *testing.T) {
	templateSubject := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccount, Namespace: releaseNamespace}}
	for name, objects := range map[string][]runtime.Object{
		"no binding": nil,
		// Extra subjects on an existing binding are removed.
		"tampered binding": {&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: "team"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole},
			Subjects:   append(templateSubject, rbacv1.Subject{Kind: rbacv1.UserKind, Name: "mallory"}),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			issuer, client, requests := newTestIssuer(t, objects...)
			token, err := issuer.IssueKubernetes(t.Context(), KubernetesIssueRequest{
				Identity: KubernetesTemplateIdentity, Namespace: "team", Duration: 30 * time.Minute,
			})
			require.NoError(t, err)
			require.Equal(t, KubernetesIssuedToken{
				Token: "token-for-radius-template", ExpirationTimestamp: fixtureNow.Add(time.Hour),
				ServiceAccount: "system:serviceaccount:radius-system:radius-template", Namespace: "team",
			}, token)

			require.Len(t, *requests, 1)
			request := (*requests)[0]
			require.Equal(t, releaseNamespace, request.Namespace)
			require.Equal(t, TemplateServiceAccount, request.Name)
			require.Equal(t, int64(1800), *request.Spec.ExpirationSeconds)

			binding, err := client.RbacV1().RoleBindings("team").Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole}, binding.RoleRef)
			require.Equal(t, templateSubject, binding.Subjects)

			bindings, err := client.RbacV1().ClusterRoleBindings().List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Empty(t, bindings.Items, "the template identity must never get a cluster-wide binding")
		})
	}
}

func TestControlPlaneIssuerTemplateBindsTheApplicationNamespace(t *testing.T) {
	templateSubject := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccount, Namespace: releaseNamespace}}
	for name, tc := range map[string]struct {
		namespace string
		objects   []runtime.Object
	}{
		"default application namespace": {namespace: "team-app"},
		// Extra subjects on the application namespace's binding are removed.
		"overridden application namespace with a tampered binding": {namespace: "storefront", objects: []runtime.Object{&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: "storefront"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole},
			Subjects:   append(templateSubject, rbacv1.Subject{Kind: rbacv1.UserKind, Name: "mallory"}),
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			issuer, client, requests := newTestIssuer(t, tc.objects...)
			token, err := issuer.IssueKubernetes(t.Context(), KubernetesIssueRequest{
				Identity: KubernetesTemplateIdentity, Namespace: "team", ApplicationNamespace: tc.namespace, Duration: time.Hour,
			})
			require.NoError(t, err)
			require.Equal(t, "team", token.Namespace)
			require.Len(t, *requests, 1)
			for _, namespace := range []string{"team", tc.namespace} {
				binding, err := client.RbacV1().RoleBindings(namespace).Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole}, binding.RoleRef)
				require.Equal(t, templateSubject, binding.Subjects)
			}
			bindings, err := client.RbacV1().ClusterRoleBindings().List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Empty(t, bindings.Items)
		})
	}
}

func TestControlPlaneIssuerTemplateRefusesForeignRoleRef(t *testing.T) {
	for name, namespace := range map[string]string{"environment namespace": "team", "application namespace": "team-app"} {
		t.Run(name, func(t *testing.T) {
			foreign := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			}
			issuer, _, requests := newTestIssuer(t, foreign)
			_, err := issuer.IssueKubernetes(t.Context(), KubernetesIssueRequest{
				Identity: KubernetesTemplateIdentity, Namespace: "team", ApplicationNamespace: "team-app", Duration: 10 * time.Minute,
			})
			require.ErrorContains(t, err, "cluster-admin")
			require.Empty(t, *requests, "no token is issued while a binding grants a different role")
		})
	}
}

func TestControlPlaneIssuerRecipeUsesItsOwnIdentityWithoutBinding(t *testing.T) {
	issuer, client, requests := newTestIssuer(t)
	token, err := issuer.IssueKubernetes(t.Context(), KubernetesIssueRequest{
		Identity: KubernetesRecipeIdentity, Namespace: "team", Duration: time.Hour,
	})
	require.NoError(t, err)
	require.Equal(t, "system:serviceaccount:radius-system:radius-recipe", token.ServiceAccount)
	require.Equal(t, "team", token.Namespace)
	require.Len(t, *requests, 1)
	require.Equal(t, RecipeServiceAccount, (*requests)[0].Name)
	require.Equal(t, int64(3600), *(*requests)[0].Spec.ExpirationSeconds)
	requireNoRoleBindings(t, client, "team")
}

func TestControlPlaneIssuerRejectsInvalidRequests(t *testing.T) {
	tests := map[string]KubernetesIssueRequest{
		"unknown identity": {Identity: "engine", Namespace: "team", Duration: time.Hour},
		"empty identity":   {Namespace: "team", Duration: time.Hour},
		"below minimum":    {Identity: KubernetesRecipeIdentity, Namespace: "team", Duration: 9 * time.Minute},
	}
	for _, namespace := range []string{"", releaseNamespace, "kube-system", "kube-public", "kube-node-lease"} {
		tests["protected namespace "+namespace] = KubernetesIssueRequest{
			Identity: KubernetesTemplateIdentity, Namespace: namespace, Duration: 10 * time.Minute,
		}
	}
	// A protected application namespace refuses the token before either namespace is bound.
	for _, namespace := range []string{releaseNamespace, "kube-system"} {
		tests["protected application namespace "+namespace] = KubernetesIssueRequest{
			Identity: KubernetesTemplateIdentity, Namespace: "team", ApplicationNamespace: namespace, Duration: 10 * time.Minute,
		}
	}
	for name, request := range tests {
		t.Run(name, func(t *testing.T) {
			issuer, client, requests := newTestIssuer(t)
			_, err := issuer.IssueKubernetes(t.Context(), request)
			require.Error(t, err)
			require.Empty(t, *requests)
			requireNoRoleBindings(t, client, request.Namespace)
			requireNoRoleBindings(t, client, request.ApplicationNamespace)
		})
	}
}

func TestControlPlaneIssuerReturnsKubernetesFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		verb, resource string
		identity       KubernetesIdentity
		response       runtime.Object
		err            error
	}{
		"binding read": {verb: "get", resource: "rolebindings", identity: KubernetesTemplateIdentity,
			err: apierrors.NewForbidden(schema.GroupResource{Resource: "rolebindings"}, TemplateRoleBinding, errors.New("denied"))},
		"token request": {verb: "create", resource: "serviceaccounts", identity: KubernetesRecipeIdentity,
			err: apierrors.NewNotFound(corev1.Resource("serviceaccounts"), RecipeServiceAccount)},
		"empty token": {verb: "create", resource: "serviceaccounts", identity: KubernetesRecipeIdentity,
			response: &authenticationv1.TokenRequest{}},
	} {
		t.Run(name, func(t *testing.T) {
			issuer, client, requests := newTestIssuer(t)
			client.PrependReactor(tc.verb, tc.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, tc.response, tc.err
			})
			_, err := issuer.IssueKubernetes(t.Context(), KubernetesIssueRequest{Identity: tc.identity, Namespace: "team", Duration: time.Hour})
			require.Error(t, err)
			require.Empty(t, *requests)
		})
	}
}

// TestControlPlaneIssuerTemplateBindingRaces covers a concurrent request that
// creates or repairs the binding between this request's read and its write.
func TestControlPlaneIssuerTemplateBindingRaces(t *testing.T) {
	gvr := rbacv1.SchemeGroupVersion.WithResource("rolebindings")
	roleRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole}
	templateSubject := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccount, Namespace: releaseNamespace}}
	binding := func(roleRef rbacv1.RoleRef, subjects ...rbacv1.Subject) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: "team"}, RoleRef: roleRef, Subjects: subjects}
	}
	tampered := binding(roleRef, append(templateSubject, rbacv1.Subject{Kind: rbacv1.UserKind, Name: "mallory"})...)
	conflict := apierrors.NewConflict(schema.GroupResource{Group: rbacv1.GroupName, Resource: "rolebindings"}, TemplateRoleBinding, errors.New("modified"))

	for name, tc := range map[string]struct {
		existing []runtime.Object
		verb     string
		// race runs in place of this request's first write, as a concurrent
		// request would, and returns the error that write sees.
		race    func(*testing.T, *fake.Clientset) error
		always  bool
		wantErr string
	}{
		"another request creates the binding first": {verb: "create", race: func(t *testing.T, c *fake.Clientset) error {
			require.NoError(t, c.Tracker().Add(binding(roleRef, templateSubject...)))
			return apierrors.NewAlreadyExists(schema.GroupResource{Group: rbacv1.GroupName, Resource: "rolebindings"}, TemplateRoleBinding)
		}},
		"a concurrently created binding to another role is refused": {verb: "create", wantErr: "cluster-admin", race: func(t *testing.T, c *fake.Clientset) error {
			require.NoError(t, c.Tracker().Add(binding(rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"}, templateSubject...)))
			return apierrors.NewAlreadyExists(schema.GroupResource{Group: rbacv1.GroupName, Resource: "rolebindings"}, TemplateRoleBinding)
		}},
		"another request repairs the binding first": {existing: []runtime.Object{tampered}, verb: "update", race: func(t *testing.T, c *fake.Clientset) error {
			require.NoError(t, c.Tracker().Update(gvr, binding(roleRef, templateSubject...), "team"))
			return conflict
		}},
		"persistent conflicts give up": {existing: []runtime.Object{tampered}, verb: "update", always: true, wantErr: "repair the template identity binding",
			race: func(*testing.T, *fake.Clientset) error { return conflict }},
	} {
		t.Run(name, func(t *testing.T) {
			issuer, client, requests := newTestIssuer(t, tc.existing...)
			raced := 0
			client.PrependReactor(tc.verb, "rolebindings", func(k8stesting.Action) (bool, runtime.Object, error) {
				if raced > 0 && !tc.always {
					return false, nil, nil
				}
				raced++
				return true, nil, tc.race(t, client)
			})
			_, err := issuer.IssueKubernetes(t.Context(), KubernetesIssueRequest{Identity: KubernetesTemplateIdentity, Namespace: "team", Duration: time.Hour})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, *requests)
				if tc.always {
					require.Equal(t, templateBindingAttempts, raced)
				}
				return
			}
			require.NoError(t, err)
			require.Len(t, *requests, 1)
			got, err := client.RbacV1().RoleBindings("team").Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, roleRef, got.RoleRef)
			require.Equal(t, templateSubject, got.Subjects)
		})
	}
}

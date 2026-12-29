// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"errors"
	"slices"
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

// ownedEnvironmentNamespaces are the environment namespaces newTestIssuer's cluster holds,
// with the UID Applications RP recorded when UCP created each for its environment.
var ownedEnvironmentNamespaces = map[string]string{"team": "uid-team", "other": "uid-other"}

// templateRequest is a template identity request for namespace, which Radius created for the
// environment when ownedEnvironmentNamespaces records it.
func templateRequest(namespace string) KubernetesIssueRequest {
	return KubernetesIssueRequest{
		Identity: KubernetesTemplateIdentity, Environment: testEnvironment,
		Namespace: namespace, NamespaceUID: ownedEnvironmentNamespaces[namespace], Duration: time.Hour,
	}
}

// newTestIssuer returns newEmptyTestIssuer over objects and each of
// ownedEnvironmentNamespaces that objects does not hold.
func newTestIssuer(t *testing.T, objects ...runtime.Object) (*ControlPlaneIssuer, *fake.Clientset, *[]*authenticationv1.TokenRequest) {
	t.Helper()
	for name, uid := range ownedEnvironmentNamespaces {
		if !slices.ContainsFunc(objects, func(o runtime.Object) bool {
			namespace, ok := o.(*corev1.Namespace)
			return ok && namespace.Name == name
		}) {
			objects = append(objects, namespaceObject(name, uid))
		}
	}
	return newEmptyTestIssuer(t, objects...)
}

// newEmptyTestIssuer returns an issuer over a fake clientset holding only objects,
// whose TokenRequests succeed and record the requested service account and lifetime.
func newEmptyTestIssuer(t *testing.T, objects ...runtime.Object) (*ControlPlaneIssuer, *fake.Clientset, *[]*authenticationv1.TokenRequest) {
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
	issuer, err := NewControlPlaneIssuer(client, testRESTConfig, releaseNamespace, DefaultTemplateNamespace)
	require.NoError(t, err)
	issuer.templates.tokenClient = (&tokenAccess{}).client
	return issuer, client, &requests
}

func requireNoRoleBindings(t *testing.T, client *fake.Clientset, namespace string) {
	t.Helper()
	bindings, err := client.RbacV1().RoleBindings(namespace).List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, bindings.Items)
}

func TestNewControlPlaneIssuerRejectsMissingDependencies(t *testing.T) {
	_, err := NewControlPlaneIssuer(nil, testRESTConfig, releaseNamespace, DefaultTemplateNamespace)
	require.Error(t, err)
	_, err = NewControlPlaneIssuer(fake.NewClientset(), nil, releaseNamespace, DefaultTemplateNamespace)
	require.Error(t, err)
	_, err = NewControlPlaneIssuer(fake.NewClientset(), testRESTConfig, "", DefaultTemplateNamespace)
	require.Error(t, err)
	_, err = NewControlPlaneIssuer(fake.NewClientset(), testRESTConfig, releaseNamespace, "")
	require.Error(t, err)
	_, err = NewControlPlaneIssuer(fake.NewClientset(), testRESTConfig, releaseNamespace, releaseNamespace)
	require.Error(t, err)
}

func TestControlPlaneIssuerTemplateBindsOnlyTheEnvironmentNamespace(t *testing.T) {
	for name, objects := range map[string][]runtime.Object{
		"no binding": nil,
		// Extra subjects on an existing binding are removed.
		"tampered binding": {&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: "team"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole},
			Subjects:   append(slices.Clone(templateSubject), rbacv1.Subject{Kind: rbacv1.UserKind, Name: "mallory"}),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			issuer, client, requests := newTestIssuer(t, objects...)
			request := templateRequest("team")
			request.Duration = 30 * time.Minute
			token, err := issuer.IssueKubernetes(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, KubernetesIssuedToken{
				Token: "token-for-" + templateAccount, ExpirationTimestamp: fixtureNow.Add(time.Hour),
				ServiceAccount: "system:serviceaccount:radius-deployers:" + templateAccount, Namespace: "team",
			}, token)

			require.Len(t, *requests, 1)
			tokenRequest := (*requests)[0]
			require.Equal(t, DefaultTemplateNamespace, tokenRequest.Namespace)
			require.Equal(t, templateAccount, tokenRequest.Name)
			require.Equal(t, int64(1800), *tokenRequest.Spec.ExpirationSeconds)

			account, err := client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), templateAccount, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, testEnvironment, account.Annotations[TemplateEnvironmentAnnotation])

			binding, err := client.RbacV1().RoleBindings("team").Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, templateRoleRef, binding.RoleRef)
			require.Equal(t, templateSubject, binding.Subjects)
			require.Equal(t, templateAccount, binding.Labels[TemplateIdentityLabel])

			bindings, err := client.RbacV1().ClusterRoleBindings().List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Empty(t, bindings.Items, "the template identity must never get a cluster-wide binding")
		})
	}
}

func TestControlPlaneIssuerTemplateBindsOnlyAnOwnedEnvironmentNamespace(t *testing.T) {
	adminBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "admin-template", Namespace: "default"},
		RoleRef:    templateRoleRef, Subjects: templateSubject,
	}
	for name, tc := range map[string]struct {
		namespace, uid string
		objects        []runtime.Object
		bound          bool
	}{
		"namespace Radius created": {namespace: "team", uid: "uid-team", bound: true},
		"pre-existing namespace":   {namespace: "default", objects: []runtime.Object{namespaceObject("default", "uid-default")}},
		"namespace recreated since Radius created it": {namespace: "team", uid: "uid-team",
			objects: []runtime.Object{namespaceObject("team", "uid-recreated")}},
		"pre-existing namespace an administrator bound": {namespace: "default",
			objects: []runtime.Object{namespaceObject("default", "uid-default"), adminBinding}},
	} {
		t.Run(name, func(t *testing.T) {
			issuer, client, requests := newTestIssuer(t, tc.objects...)
			request := templateRequest(tc.namespace)
			request.NamespaceUID = tc.uid
			token, err := issuer.IssueKubernetes(t.Context(), request)
			require.NoError(t, err, "an unowned environment namespace is not bound, but the token is issued")
			require.Equal(t, tc.namespace, token.Namespace)
			require.Len(t, *requests, 1)

			_, err = client.RbacV1().RoleBindings(tc.namespace).Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
			if !tc.bound {
				require.True(t, apierrors.IsNotFound(err), "a namespace Radius did not create for the environment is never bound")
				bindings, err := client.RbacV1().RoleBindings(tc.namespace).List(t.Context(), metav1.ListOptions{})
				require.NoError(t, err)
				for _, binding := range bindings.Items {
					require.Equal(t, "admin-template", binding.Name, "an administrator's binding is left as is")
					require.Equal(t, templateSubject, binding.Subjects)
				}
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestControlPlaneIssuerTemplateBindsOnlyOwnedApplicationNamespaces(t *testing.T) {
	for name, tc := range map[string]struct {
		namespace, uid string
		objects        []runtime.Object
		bound          bool
	}{
		"default namespace Radius created": {namespace: "team-app", uid: "uid-1",
			objects: []runtime.Object{namespaceObject("team-app", "uid-1")}, bound: true},
		// Extra subjects on the application namespace's binding are removed.
		"override namespace Radius created, with a tampered binding": {namespace: "storefront", uid: "uid-2", bound: true,
			objects: []runtime.Object{namespaceObject("storefront", "uid-2"), &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: "storefront"},
				RoleRef:    templateRoleRef,
				Subjects:   append(slices.Clone(templateSubject), rbacv1.Subject{Kind: rbacv1.UserKind, Name: "mallory"}),
			}}},
		"default namespace without an ownership record": {namespace: "team-app",
			objects: []runtime.Object{namespaceObject("team-app", "uid-1")}},
		"override namespace without an ownership record": {namespace: "shared",
			objects: []runtime.Object{namespaceObject("shared", "uid-3")}},
		"namespace recreated since Radius created it": {namespace: "team-app", uid: "uid-old",
			objects: []runtime.Object{namespaceObject("team-app", "uid-new")}},
		"namespace deleted since Radius created it": {namespace: "team-app", uid: "uid-1"},
	} {
		t.Run(name, func(t *testing.T) {
			issuer, client, requests := newTestIssuer(t, tc.objects...)
			request := templateRequest("team")
			request.ApplicationNamespace, request.ApplicationNamespaceUID = tc.namespace, tc.uid
			token, err := issuer.IssueKubernetes(t.Context(), request)
			require.NoError(t, err, "an unowned application namespace is not bound, but the token is issued")
			require.Equal(t, "team", token.Namespace)
			require.Len(t, *requests, 1)

			binding, err := client.RbacV1().RoleBindings("team").Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, templateSubject, binding.Subjects)
			binding, err = client.RbacV1().RoleBindings(tc.namespace).Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
			if !tc.bound {
				require.True(t, apierrors.IsNotFound(err), "a namespace Radius did not create for the environment is never bound")
				return
			}
			require.NoError(t, err)
			require.Equal(t, templateRoleRef, binding.RoleRef)
			require.Equal(t, templateSubject, binding.Subjects)
		})
	}
}

func TestControlPlaneIssuerTemplateIdentitiesArePerEnvironment(t *testing.T) {
	issuer, client, requests := newTestIssuer(t, namespaceObject("team-app", "uid-1"))
	request := templateRequest("team")
	request.ApplicationNamespace, request.ApplicationNamespaceUID = "team-app", "uid-1"
	_, err := issuer.IssueKubernetes(t.Context(), request)
	require.NoError(t, err)

	other := templateRequest("other")
	other.Environment = otherEnvironment
	token, err := issuer.IssueKubernetes(t.Context(), other)
	require.NoError(t, err)
	otherAccount := TemplateServiceAccountName(otherEnvironment)
	require.Equal(t, "system:serviceaccount:radius-deployers:"+otherAccount, token.ServiceAccount)
	require.Len(t, *requests, 2)
	require.Equal(t, otherAccount, (*requests)[1].Name)

	// The other environment's identity is bound only in its own namespace.
	for namespace, want := range map[string]string{"team": templateAccount, "team-app": templateAccount, "other": otherAccount} {
		binding, err := client.RbacV1().RoleBindings(namespace).Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: want, Namespace: DefaultTemplateNamespace}}, binding.Subjects)
	}

	// Another environment that names this environment's namespace is refused, not rebound.
	other.Namespace, other.NamespaceUID = "team-app", "uid-1"
	_, err = issuer.IssueKubernetes(t.Context(), other)
	require.ErrorIs(t, err, errTemplateIdentityConflict)
	require.Len(t, *requests, 2)
}

func TestControlPlaneIssuerTemplateRefusesAnotherEnvironmentsServiceAccount(t *testing.T) {
	// A hash collision, or a tampered annotation, must not share an identity across environments.
	issuer, _, requests := newTestIssuer(t, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name: templateAccount, Namespace: DefaultTemplateNamespace,
		Annotations: map[string]string{TemplateEnvironmentAnnotation: otherEnvironment},
	}})
	_, err := issuer.IssueKubernetes(t.Context(), templateRequest("team"))
	require.ErrorIs(t, err, errTemplateIdentityConflict)
	require.Empty(t, *requests)
}

func TestControlPlaneIssuerTemplateRefusesForeignRoleRef(t *testing.T) {
	for name, namespace := range map[string]string{"environment namespace": "team", "application namespace": "team-app"} {
		t.Run(name, func(t *testing.T) {
			foreign := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			}
			issuer, _, requests := newTestIssuer(t, foreign, namespaceObject("team-app", "uid-1"))
			request := templateRequest("team")
			request.ApplicationNamespace, request.ApplicationNamespaceUID = "team-app", "uid-1"
			_, err := issuer.IssueKubernetes(t.Context(), request)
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
	tests["no environment"] = KubernetesIssueRequest{Identity: KubernetesTemplateIdentity, Namespace: "team", Duration: time.Hour}
	for _, namespace := range []string{"", releaseNamespace, DefaultTemplateNamespace, "kube-system", "kube-public", "kube-node-lease"} {
		tests["protected namespace "+namespace] = templateRequest(namespace)
	}
	// A protected application namespace refuses the token before either namespace is bound.
	for _, namespace := range []string{releaseNamespace, DefaultTemplateNamespace, "kube-system"} {
		request := templateRequest("team")
		request.ApplicationNamespace, request.ApplicationNamespaceUID = namespace, "uid"
		tests["protected application namespace "+namespace] = request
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
			request := templateRequest("team")
			request.Identity = tc.identity
			_, err := issuer.IssueKubernetes(t.Context(), request)
			require.Error(t, err)
			require.Empty(t, *requests)
		})
	}
}

// TestControlPlaneIssuerTemplateBindingRaces covers a concurrent request that
// creates or repairs the binding between this request's read and its write.
func TestControlPlaneIssuerTemplateBindingRaces(t *testing.T) {
	gvr := rbacv1.SchemeGroupVersion.WithResource("rolebindings")
	roleRef := templateRoleRef
	binding := func(roleRef rbacv1.RoleRef, subjects ...rbacv1.Subject) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: "team"}, RoleRef: roleRef, Subjects: subjects}
	}
	tampered := binding(roleRef, append(slices.Clone(templateSubject), rbacv1.Subject{Kind: rbacv1.UserKind, Name: "mallory"})...)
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
			_, err := issuer.IssueKubernetes(t.Context(), templateRequest("team"))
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

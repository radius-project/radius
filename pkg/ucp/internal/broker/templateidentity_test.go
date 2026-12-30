// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testEnvironment  = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/environments/env"
	otherEnvironment = "/planes/radius/local/resourceGroups/rg/providers/Radius.Core/environments/other"
)

var (
	templateRoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole}
	templateAccount = TemplateServiceAccountName(testEnvironment)
	templateSubject = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: templateAccount, Namespace: DefaultTemplateNamespace}}
)

func namespaceObject(name, uid string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}}
}

func TestTemplateServiceAccountName(t *testing.T) {
	name := TemplateServiceAccountName(testEnvironment)
	require.Regexp(t, `^radius-template-[0-9a-f]{20}$`, name)
	require.Equal(t, name, TemplateServiceAccountName(strings.ToUpper(testEnvironment)), "environment IDs are case-insensitive")
	require.NotEqual(t, name, TemplateServiceAccountName(otherEnvironment))
}

func TestTemplateIdentitiesSweep(t *testing.T) {
	identities := func(objects ...runtime.Object) (templateIdentities, *fake.Clientset) {
		client := fake.NewClientset(objects...)
		return templateIdentities{client: client, namespace: DefaultTemplateNamespace, createNamespace: true}, client
	}
	templates, client := identities(namespaceObject("team", "uid-team"), namespaceObject("team-app", "uid-app"))
	for _, environment := range []string{testEnvironment, otherEnvironment} {
		account, err := templates.ensureServiceAccount(t.Context(), environment)
		require.NoError(t, err)
		require.NoError(t, templates.ensureBinding(t.Context(), "ns-"+account, account))
	}
	require.NoError(t, templates.ensureBinding(t.Context(), "team-app", templateAccount))
	// An administrator's binding that also grants a user is not deleted with the identity.
	shared := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: "shared", Labels: bindingLabels(templateAccount)},
		RoleRef:    templateRoleRef, Subjects: append([]rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "admin"}}, templateSubject...),
	}
	_, err := client.RbacV1().RoleBindings("shared").Create(t.Context(), shared, metav1.CreateOptions{})
	require.NoError(t, err)

	deleted := map[string]bool{testEnvironment: true}
	exists := func(_ context.Context, environment string) (bool, error) { return !deleted[environment], nil }
	require.NoError(t, templates.sweep(t.Context(), exists))

	_, err = client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), templateAccount, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "the deleted environment's service account is removed")
	for _, namespace := range []string{"ns-" + templateAccount, "team-app"} {
		_, err = client.RbacV1().RoleBindings(namespace).Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
		require.True(t, apierrors.IsNotFound(err), "binding in %s is removed", namespace)
	}
	_, err = client.RbacV1().RoleBindings("shared").Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
	require.NoError(t, err)

	other := TemplateServiceAccountName(otherEnvironment)
	_, err = client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), other, metav1.GetOptions{})
	require.NoError(t, err, "a live environment's service account is kept")
	_, err = client.RbacV1().RoleBindings("ns-"+other).Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
	require.NoError(t, err)

	t.Run("an unreadable environment keeps its identity", func(t *testing.T) {
		templates, client := identities()
		account, err := templates.ensureServiceAccount(t.Context(), testEnvironment)
		require.NoError(t, err)
		err = templates.sweep(t.Context(), func(context.Context, string) (bool, error) { return false, errors.New("database down") })
		require.ErrorContains(t, err, "database down")
		_, err = client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), account, metav1.GetOptions{})
		require.NoError(t, err)
	})

	t.Run("no identity namespace yet", func(t *testing.T) {
		templates, _ := identities()
		require.NoError(t, templates.sweep(t.Context(), exists))
	})
}

// TestBrokerSweepTemplateIdentities removes a deleted environment's identity after
// the broker has refused it new tokens.
func TestBrokerSweepTemplateIdentities(t *testing.T) {
	f := newRemoteFixture(t, remoteConfig{})
	_, err := f.broker.KubernetesToken(f.ctx, f.grant)
	require.NoError(t, err)
	account := TemplateServiceAccountName(environmentID)

	require.NoError(t, f.broker.SweepTemplateIdentities(t.Context()))
	_, err = f.tokens.client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), account, metav1.GetOptions{})
	require.NoError(t, err, "a live environment keeps its identity")

	require.NoError(t, f.db.Delete(t.Context(), environmentID))
	_, err = f.broker.KubernetesToken(f.ctx, f.grant)
	require.Error(t, err)
	require.NoError(t, f.broker.SweepTemplateIdentities(t.Context()))
	_, err = f.tokens.client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), account, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	_, err = f.tokens.client.RbacV1().RoleBindings("team").Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}

// TestTemplateIssuanceAwaitsBindings covers both issuers: a template token is returned only once
// the API server enforces the RoleBinding UCP keeps in each namespace it bound for the token.
func TestTemplateIssuanceAwaitsBindings(t *testing.T) {
	previous := templateAccessTimeout
	templateAccessTimeout = 300 * time.Millisecond
	t.Cleanup(func() { templateAccessTimeout = previous })

	// The first rule grants what every authenticated user already holds through system:basic-user,
	// so only the second shows that a binding is in effect.
	templateRole := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: TemplateClusterRole},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"authorization.k8s.io"}, Resources: []string{"selfsubjectaccessreviews"}, Verbs: []string{"create"}},
			{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"create", "get"}},
		},
	}
	namespaces := []runtime.Object{namespaceObject("team", "uid-team"), namespaceObject("team-app", "uid-app")}
	type newIssuer func(t *testing.T, tokenClient func(string) (kubernetes.Interface, error), objects ...runtime.Object) (KubernetesIssuer, *fake.Clientset)
	issuers := map[string]newIssuer{
		"control plane": func(t *testing.T, tokenClient func(string) (kubernetes.Interface, error), objects ...runtime.Object) (KubernetesIssuer, *fake.Clientset) {
			issuer, client, _ := newEmptyTestIssuer(t, objects...)
			issuer.templates.tokenClient = tokenClient
			return issuer, client
		},
		"remote target": func(t *testing.T, tokenClient func(string) (kubernetes.Interface, error), objects ...runtime.Object) (KubernetesIssuer, *fake.Clientset) {
			tokens := &tokenRequests{objects: objects}
			remote, err := newRemoteTarget(tokens.clientset(), tokenClient, clusterWithKubeSystem(controlPlaneUID, nil),
				clusterWithKubeSystem(targetUID, nil), testEndpoint, testIdentities)
			require.NoError(t, err)
			return remote, tokens.client
		},
	}
	bound := KubernetesIssueRequest{
		Identity: KubernetesTemplateIdentity, Environment: testEnvironment, Namespace: "team", NamespaceUID: "uid-team",
		ApplicationNamespace: "team-app", ApplicationNamespaceUID: "uid-app", Duration: 10 * time.Minute,
	}
	review := func(token, namespace, group, resource string) tokenReview {
		return tokenReview{token: token, attributes: authorizationv1.ResourceAttributes{
			Namespace: namespace, Verb: "create", Group: group, Resource: resource,
		}}
	}
	// enforcedAfter allows what system:basic-user grants every authenticated user everywhere, and
	// anything else only in the namespaces UCP bound, from the given check on.
	enforcedAfter := func(checks int) func(authorizationv1.ResourceAttributes, int) (bool, error) {
		return func(attributes authorizationv1.ResourceAttributes, n int) (bool, error) {
			switch {
			case basicUser(attributes):
				return true, nil
			case attributes.Namespace == DefaultTemplateNamespace:
				return false, nil
			default:
				return checks > 0 && n >= checks, nil
			}
		}
	}

	for name, newIssuer := range issuers {
		t.Run(name, func(t *testing.T) {
			withRole := append(slices.Clone(namespaces), templateRole)

			t.Run("waits until the API server enforces each binding", func(t *testing.T) {
				access := &tokenAccess{allowed: enforcedAfter(3)}
				issuer, _ := newIssuer(t, access.client, withRole...)
				token, err := issuer.IssueKubernetes(t.Context(), bound)
				require.NoError(t, err)
				require.Equal(t, []tokenReview{
					// The probe skips the rule the identity holds without a binding.
					review(token.Token, DefaultTemplateNamespace, "authorization.k8s.io", "selfsubjectaccessreviews"),
					review(token.Token, DefaultTemplateNamespace, "", "configmaps"),
					review(token.Token, "team", "", "configmaps"), review(token.Token, "team", "", "configmaps"),
					review(token.Token, "team", "", "configmaps"),
					review(token.Token, "team-app", "", "configmaps"), review(token.Token, "team-app", "", "configmaps"),
					review(token.Token, "team-app", "", "configmaps"),
				}, access.recorded())
			})

			t.Run("probes past an allowed combination within one rule", func(t *testing.T) {
				mixed := &rbacv1.ClusterRole{
					ObjectMeta: metav1.ObjectMeta{Name: TemplateClusterRole},
					Rules: []rbacv1.PolicyRule{{
						APIGroups: []string{"authorization.k8s.io", ""}, Resources: []string{"selfsubjectaccessreviews", "configmaps"},
						Verbs: []string{"create"},
					}},
				}
				access := &tokenAccess{allowed: enforcedAfter(2)}
				issuer, _ := newIssuer(t, access.client, append(slices.Clone(namespaces), mixed)...)
				token, err := issuer.IssueKubernetes(t.Context(), bound)
				require.NoError(t, err)
				require.Equal(t, []tokenReview{
					review(token.Token, DefaultTemplateNamespace, "authorization.k8s.io", "selfsubjectaccessreviews"),
					review(token.Token, DefaultTemplateNamespace, "authorization.k8s.io", "configmaps"),
					review(token.Token, "team", "authorization.k8s.io", "configmaps"), review(token.Token, "team", "authorization.k8s.io", "configmaps"),
					review(token.Token, "team-app", "authorization.k8s.io", "configmaps"), review(token.Token, "team-app", "authorization.k8s.io", "configmaps"),
				}, access.recorded())
			})

			t.Run("bounds the whole wait, not each namespace", func(t *testing.T) {
				start := time.Now()
				// The environment namespace's binding takes effect most of the way into the wait, and
				// the application namespace's never does.
				access := &tokenAccess{allowed: func(attributes authorizationv1.ResourceAttributes, _ int) (bool, error) {
					switch {
					case basicUser(attributes):
						return true, nil
					case attributes.Namespace == "team":
						return time.Since(start) >= 3*templateAccessTimeout/4, nil
					default:
						return false, nil
					}
				}}
				issuer, _ := newIssuer(t, access.client, withRole...)
				start = time.Now()
				_, err := issuer.IssueKubernetes(t.Context(), bound)
				require.ErrorContains(t, err, "the API server did not enforce RoleBinding team-app/radius-template")
				require.Less(t, time.Since(start), 3*templateAccessTimeout/2)
			})

			t.Run("fails when a binding is never enforced", func(t *testing.T) {
				access := &tokenAccess{allowed: enforcedAfter(0)}
				issuer, _ := newIssuer(t, access.client, withRole...)
				_, err := issuer.IssueKubernetes(t.Context(), bound)
				require.ErrorContains(t, err, "the API server did not enforce RoleBinding team/radius-template for the template identity within 300ms")
			})

			t.Run("fails when the access check fails", func(t *testing.T) {
				for _, failing := range []string{DefaultTemplateNamespace, "team"} {
					access := &tokenAccess{allowed: func(attributes authorizationv1.ResourceAttributes, _ int) (bool, error) {
						if attributes.Namespace == failing {
							return false, errors.New("unavailable")
						}
						return false, nil
					}}
					issuer, _ := newIssuer(t, access.client, withRole...)
					_, err := issuer.IssueKubernetes(t.Context(), bound)
					require.ErrorContains(t, err, "check the template identity's access in namespace "+failing+": unavailable")
				}
			})

			t.Run("fails when the token client cannot be built", func(t *testing.T) {
				failing := func(string) (kubernetes.Interface, error) { return nil, errors.New("bad config") }
				issuer, _ := newIssuer(t, failing, withRole...)
				_, err := issuer.IssueKubernetes(t.Context(), bound)
				require.ErrorContains(t, err, "create a client for the issued template token: bad config")
			})

			t.Run("fails when the ClusterRole cannot be read", func(t *testing.T) {
				access := &tokenAccess{}
				issuer, client := newIssuer(t, access.client, withRole...)
				client.PrependReactor("get", "clusterroles", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("unavailable")
				})
				_, err := issuer.IssueKubernetes(t.Context(), bound)
				require.ErrorContains(t, err, "read ClusterRole radius-template: unavailable")
				require.Empty(t, access.recorded())
			})

			t.Run("does not wait when the ClusterRole grants nothing new", func(t *testing.T) {
				for name, objects := range map[string][]runtime.Object{
					"missing": namespaces,
					"empty":   append(slices.Clone(namespaces), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: TemplateClusterRole}}),
				} {
					access := &tokenAccess{}
					issuer, _ := newIssuer(t, access.client, objects...)
					_, err := issuer.IssueKubernetes(t.Context(), bound)
					require.NoError(t, err, name)
					require.Empty(t, access.recorded(), name)
				}
				// Every combination is one the identity already holds in the template namespace.
				access := &tokenAccess{}
				issuer, _ := newIssuer(t, access.client, withRole...)
				token, err := issuer.IssueKubernetes(t.Context(), bound)
				require.NoError(t, err)
				getConfigMaps := review(token.Token, DefaultTemplateNamespace, "", "configmaps")
				getConfigMaps.attributes.Verb = "get"
				require.Equal(t, []tokenReview{
					review(token.Token, DefaultTemplateNamespace, "authorization.k8s.io", "selfsubjectaccessreviews"),
					review(token.Token, DefaultTemplateNamespace, "", "configmaps"), getConfigMaps,
				}, access.recorded())
			})

			t.Run("checks only the namespaces it bound", func(t *testing.T) {
				for _, request := range []KubernetesIssueRequest{
					// Radius did not create the environment namespace, so UCP binds only the application's.
					{Identity: KubernetesTemplateIdentity, Environment: testEnvironment, Namespace: "team", ApplicationNamespace: "team-app",
						ApplicationNamespaceUID: "uid-app", Duration: 10 * time.Minute},
					// The recipe identity has no namespace bindings.
					{Identity: KubernetesRecipeIdentity, Environment: testEnvironment, Namespace: "team", NamespaceUID: "uid-team", Duration: 10 * time.Minute},
				} {
					access := &tokenAccess{allowed: enforcedAfter(1)}
					issuer, _ := newIssuer(t, access.client, withRole...)
					token, err := issuer.IssueKubernetes(t.Context(), request)
					require.NoError(t, err)
					var want []tokenReview
					if request.Identity == KubernetesTemplateIdentity {
						want = []tokenReview{
							review(token.Token, DefaultTemplateNamespace, "authorization.k8s.io", "selfsubjectaccessreviews"),
							review(token.Token, DefaultTemplateNamespace, "", "configmaps"),
							review(token.Token, "team-app", "", "configmaps"),
						}
					}
					require.Equal(t, want, access.recorded())
				}
			})
		})
	}
}

// basicUser reports whether system:basic-user, which every authenticated user holds, allows attributes.
func basicUser(attributes authorizationv1.ResourceAttributes) bool {
	return attributes.Group == "authorization.k8s.io" && attributes.Verb == "create" &&
		(attributes.Resource == "selfsubjectaccessreviews" || attributes.Resource == "selfsubjectrulesreviews")
}

func TestRuleProbes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rules []rbacv1.PolicyRule
		want  []authorizationv1.ResourceAttributes
	}{
		{name: "no rules"},
		{
			name: "every combination of one rule",
			rules: []rbacv1.PolicyRule{{
				APIGroups: []string{"authorization.k8s.io", ""}, Resources: []string{"selfsubjectaccessreviews", "configmaps"}, Verbs: []string{"create"},
			}},
			want: []authorizationv1.ResourceAttributes{
				{Group: "authorization.k8s.io", Resource: "selfsubjectaccessreviews", Verb: "create"},
				{Group: "authorization.k8s.io", Resource: "configmaps", Verb: "create"},
				{Resource: "selfsubjectaccessreviews", Verb: "create"},
				{Resource: "configmaps", Verb: "create"},
			},
		},
		{
			name:  "verbs and resource names",
			rules: []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "patch"}, ResourceNames: []string{"web", "api"}}},
			want: []authorizationv1.ResourceAttributes{
				{Group: "apps", Resource: "deployments", Verb: "get", Name: "web"},
				{Group: "apps", Resource: "deployments", Verb: "get", Name: "api"},
				{Group: "apps", Resource: "deployments", Verb: "patch", Name: "web"},
				{Group: "apps", Resource: "deployments", Verb: "patch", Name: "api"},
			},
		},
		{
			name: "subresources and wildcards",
			rules: []rbacv1.PolicyRule{
				{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"create"}},
				{APIGroups: []string{"*"}, Resources: []string{"*/scale"}, Verbs: []string{"*"}},
			},
			want: []authorizationv1.ResourceAttributes{
				{Resource: "pods", Subresource: "exec", Verb: "create"},
				{Group: "*", Resource: "*", Subresource: "scale", Verb: "*"},
			},
		},
		{
			name: "skips rules that match no resource request",
			rules: []rbacv1.PolicyRule{
				{NonResourceURLs: []string{"/healthz"}, Verbs: []string{"get"}},
				{APIGroups: []string{""}, Resources: []string{"secrets"}},
				{APIGroups: []string{""}, Verbs: []string{"get"}},
				{Resources: []string{"secrets"}, Verbs: []string{"get"}},
				{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}},
			},
			want: []authorizationv1.ResourceAttributes{{Resource: "secrets", Verb: "get"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ruleProbes(tc.rules))
		})
	}
}

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"net/http"
	"strings"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	otherEnvironmentID = "/planes/radius/local/resourceGroups/other/providers/Radius.Core/environments/other"
	otherApplicationID = "/planes/radius/local/resourceGroups/other/providers/Applications.Core/applications/other"
)

// assignNamespaceUIDs makes client's namespace creates return a UID, as an API server does.
func assignNamespaceUIDs(client *fake.Clientset) {
	client.PrependReactor("create", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
		action.(k8stesting.CreateActionImpl).GetObject().(*corev1.Namespace).UID = types.UID("uid-" + action.(k8stesting.CreateActionImpl).GetObject().(*corev1.Namespace).Name)
		return false, nil, nil
	})
}

// newNamespaceFixture builds a broker whose control-plane issuer uses a fake
// clientset seeded with objects, and a context verified as Applications RP.
func newNamespaceFixture(t *testing.T, objects ...runtime.Object) (*brokerFixture, *fake.Clientset) {
	t.Helper()
	issuer, client, _ := newEmptyTestIssuer(t, objects...)
	assignNamespaceUIDs(client)
	f := newFixture(t, fixtureConfig{
		environment: kubernetesEnvironment("team"),
		options:     kubernetesOnly(func(o *Options) { o.ControlPlane = issuer }),
	})
	f.ctx = context.WithValue(t.Context(), testIdentityKey{}, holder)
	return f, client
}

func namespaceRequest(namespace string) credentialbroker.KubernetesNamespaceRequest {
	return credentialbroker.KubernetesNamespaceRequest{
		Environment: environmentID, Application: applicationID, Namespace: namespace, Create: true,
	}
}

func TestEnsureKubernetesNamespaceCreatesAndLabels(t *testing.T) {
	f, client := newNamespaceFixture(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "existing", UID: "existing-uid", Labels: map[string]string{"pod-security.kubernetes.io/enforce": "privileged"},
	}})

	created, err := f.broker.EnsureKubernetesNamespace(f.ctx, namespaceRequest("team-app"))
	require.NoError(t, err)
	require.Equal(t, &credentialbroker.KubernetesNamespace{UID: "uid-team-app", Created: true}, created)
	live, err := client.CoreV1().Namespaces().Get(t.Context(), "team-app", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"pod-security.kubernetes.io/enforce": "baseline", "pod-security.kubernetes.io/audit": "baseline", "pod-security.kubernetes.io/warn": "baseline",
	}, live.Labels)

	request := namespaceRequest("existing")
	request.PodSecurityLevel = string(authz.PodSecurityLevelRestricted)
	existing, err := f.broker.EnsureKubernetesNamespace(f.ctx, request)
	require.NoError(t, err)
	require.Equal(t, &credentialbroker.KubernetesNamespace{UID: "existing-uid"}, existing)
	live, err = client.CoreV1().Namespaces().Get(t.Context(), "existing", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "privileged", live.Labels["pod-security.kubernetes.io/enforce"], "existing labels are kept")
	require.Equal(t, "restricted", live.Labels["pod-security.kubernetes.io/warn"])

	request = credentialbroker.KubernetesNamespaceRequest{Environment: environmentID, Namespace: "missing"}
	missing, err := f.broker.EnsureKubernetesNamespace(f.ctx, request)
	require.NoError(t, err)
	require.Equal(t, &credentialbroker.KubernetesNamespace{}, missing)
	_, err = client.CoreV1().Namespaces().Get(t.Context(), "missing", metav1.GetOptions{})
	require.Error(t, err, "create=false must not create the namespace")
}

// UCP, which holds the target kubeconfig, resolves the deployment target's
// default namespace for an environment that omits one, without touching the target.
func TestEnsureKubernetesNamespaceResolvesDefault(t *testing.T) {
	f, client := newNamespaceFixture(t)
	request := credentialbroker.KubernetesNamespaceRequest{Environment: environmentID, ResolveDefault: true}

	resolved, err := f.broker.EnsureKubernetesNamespace(f.ctx, request)
	require.NoError(t, err)
	require.Equal(t, &credentialbroker.KubernetesNamespace{Namespace: "default"}, resolved)

	f.broker.remoteTarget = &RemoteTarget{defaultNamespace: "workloads"}
	resolved, err = f.broker.EnsureKubernetesNamespace(f.ctx, request)
	require.NoError(t, err)
	require.Equal(t, &credentialbroker.KubernetesNamespace{Namespace: "workloads"}, resolved)

	namespaces, err := client.CoreV1().Namespaces().List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, namespaces.Items)
}

// A namespace Radius created for an environment or application is reported as
// created to a later ensure for the same owner, so a retry after the owner's
// save failed still records it as owned. It is not reported as created to any
// other owner, nor when it was created outside Radius.
func TestEnsureKubernetesNamespaceRetryKeepsOwnership(t *testing.T) {
	f, client := newNamespaceFixture(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "outside", UID: "outside-uid"}})
	request := credentialbroker.KubernetesNamespaceRequest{Environment: environmentID, Namespace: "team-env", Create: true}
	first, err := f.broker.EnsureKubernetesNamespace(f.ctx, request)
	require.NoError(t, err)
	require.Equal(t, &credentialbroker.KubernetesNamespace{UID: "uid-team-env", Created: true}, first)
	live, err := client.CoreV1().Namespaces().Get(t.Context(), "team-env", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, strings.ToLower(environmentID), live.Annotations[NamespaceOwnerAnnotation])

	retry, err := f.broker.EnsureKubernetesNamespace(f.ctx, request)
	require.NoError(t, err)
	require.Equal(t, first, retry, "a retry for the same environment keeps ownership")

	other := credentialbroker.KubernetesNamespaceRequest{Environment: otherEnvironmentID, Namespace: "team-env", Create: true}
	notOwned, err := f.broker.EnsureKubernetesNamespace(f.ctx, other)
	require.NoError(t, err)
	require.Equal(t, &credentialbroker.KubernetesNamespace{UID: "uid-team-env"}, notOwned)

	outside, err := f.broker.EnsureKubernetesNamespace(f.ctx, credentialbroker.KubernetesNamespaceRequest{Environment: environmentID, Namespace: "outside", Create: true})
	require.NoError(t, err)
	require.Equal(t, &credentialbroker.KubernetesNamespace{UID: "outside-uid"}, outside)
}

// A Radius.Core environment requires an existing namespace that an administrator has
// bound for the environment's template identity. UCP only reads the bindings: it
// accepts any RoleBinding that grants ClusterRole radius-template to the environment's
// service account, reports a namespace without one as unbound, and never creates a
// namespace or a binding.
func TestEnsureKubernetesNamespaceRequiresTemplateBinding(t *testing.T) {
	serviceAccount := TemplateServiceAccountName(environmentID)
	qualified := DefaultTemplateNamespace + "/" + serviceAccount
	templateRole := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole}
	subject := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: serviceAccount, Namespace: DefaultTemplateNamespace}
	binding := func(namespace, name string, roleRef rbacv1.RoleRef, subjects ...rbacv1.Subject) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, RoleRef: roleRef, Subjects: subjects}
	}
	namespace := func(name string, annotations map[string]string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid"), Annotations: annotations}}
	}
	f, client := newNamespaceFixture(t,
		namespace("bound", nil), binding("bound", "admin-chosen-name", templateRole,
			rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "someone", Namespace: "elsewhere"}, subject),
		namespace("unbound", nil),
		namespace("other-role", nil), binding("other-role", TemplateRoleBinding, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "admin"}, subject),
		namespace("other-identity", nil), binding("other-identity", TemplateRoleBinding, templateRole,
			rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccountName(otherEnvironmentID), Namespace: DefaultTemplateNamespace}),
		namespace("other-sa-namespace", nil), binding("other-sa-namespace", TemplateRoleBinding, templateRole,
			rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: serviceAccount, Namespace: "default"}),
		namespace("created-by-radius", map[string]string{NamespaceOwnerAnnotation: strings.ToLower(environmentID)}),
	)
	require.Equal(t, "radius-template-", serviceAccount[:len(TemplateServiceAccountPrefix)])
	require.Len(t, serviceAccount, len(TemplateServiceAccountPrefix)+20)

	for name, want := range map[string]*credentialbroker.KubernetesNamespace{
		"bound":              {UID: "bound-uid", TemplateServiceAccount: qualified},
		"unbound":            {UID: "unbound-uid", TemplateServiceAccount: qualified, TemplateUnbound: true},
		"other-role":         {UID: "other-role-uid", TemplateServiceAccount: qualified, TemplateUnbound: true},
		"other-identity":     {UID: "other-identity-uid", TemplateServiceAccount: qualified, TemplateUnbound: true},
		"other-sa-namespace": {UID: "other-sa-namespace-uid", TemplateServiceAccount: qualified, TemplateUnbound: true},
		// UCP binds a namespace it created for the environment when it issues a token.
		"created-by-radius": {UID: "created-by-radius-uid", Created: true},
		"missing":           {},
	} {
		t.Run(name, func(t *testing.T) {
			ensured, err := f.broker.EnsureKubernetesNamespace(f.ctx, credentialbroker.KubernetesNamespaceRequest{
				Environment: environmentID, Namespace: name, RequireTemplateBinding: true,
			})
			require.NoError(t, err)
			require.Equal(t, want, ensured)
		})
	}

	_, err := client.CoreV1().Namespaces().Get(t.Context(), "missing", metav1.GetOptions{})
	require.Error(t, err, "a missing namespace is not created")
	for name, labeled := range map[string]bool{
		"bound": true, "created-by-radius": true,
		"unbound": false, "other-role": false, "other-identity": false, "other-sa-namespace": false,
	} {
		live, err := client.CoreV1().Namespaces().Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err)
		if labeled {
			require.NotEmpty(t, live.Labels, "%s gets its Pod Security labels", name)
		} else {
			require.Empty(t, live.Labels, "a rejected request leaves %s unchanged", name)
		}
	}
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "rolebindings" {
			require.Equal(t, "list", action.GetVerb(), "UCP only reads RoleBindings")
		}
	}
}

func TestEnsureKubernetesNamespaceAllowsTheEnvironmentsOwnClaims(t *testing.T) {
	f, _ := newNamespaceFixture(t)
	require.NoError(t, f.db.Save(t.Context(), &database.Object{
		Metadata: database.Metadata{ID: applicationID}, Data: kubernetesApplication(environmentID, "team-app"),
	}))
	for _, request := range []credentialbroker.KubernetesNamespaceRequest{
		{Environment: environmentID, Namespace: "team", Create: true},
		namespaceRequest("team-app"),
		// An environment that is not yet saved may claim its namespace.
		{Environment: otherEnvironmentID, Namespace: "fresh", Create: true},
	} {
		_, err := f.broker.EnsureKubernetesNamespace(f.ctx, request)
		require.NoError(t, err, request.Namespace)
	}
}

func TestEnsureKubernetesNamespaceDenials(t *testing.T) {
	for name, tc := range map[string]struct {
		ctx        func(context.Context) context.Context
		unverified bool
		request    credentialbroker.KubernetesNamespaceRequest
		seed       map[string]map[string]any
		code       string
		message    string
	}{
		"unverified caller": {
			unverified: true,
			request:    namespaceRequest("team-app"), code: v1.CodeInvalidAuthenticationInfo,
		},
		"wrong component": {
			ctx: func(ctx context.Context) context.Context {
				return context.WithValue(ctx, testIdentityKey{}, "dynamic-rp.radius-system.svc")
			},
			request: namespaceRequest("team-app"), code: v1.CodeAuthorizationFailed, message: "may not ensure namespaces",
		},
		"invalid namespace": {request: namespaceRequest("Team_App"), code: v1.CodeAuthorizationFailed, message: "is invalid"},
		"default naming a namespace": {
			request: credentialbroker.KubernetesNamespaceRequest{Environment: environmentID, Namespace: "team", ResolveDefault: true},
			code:    v1.CodeAuthorizationFailed, message: "names no namespace",
		},
		"invalid pod level":  {request: credentialbroker.KubernetesNamespaceRequest{Environment: environmentID, Namespace: "team", PodSecurityLevel: "privileged"}, code: v1.CodeAuthorizationFailed},
		"not an environment": {request: credentialbroker.KubernetesNamespaceRequest{Environment: applicationID, Namespace: "team"}, code: v1.CodeAuthorizationFailed},
		"control-plane namespace": {
			request: namespaceRequest(releaseNamespace), code: v1.CodeAdmissionPolicyDenied, message: "control-plane namespace",
		},
		"reserved namespace":          {request: namespaceRequest("kube-system"), code: v1.CodeAdmissionPolicyDenied},
		"template identity namespace": {request: namespaceRequest(DefaultTemplateNamespace), code: v1.CodeAdmissionPolicyDenied},
		"another environment's application": {
			request: credentialbroker.KubernetesNamespaceRequest{Environment: environmentID, Application: otherApplicationID, Namespace: "team-other"},
			seed:    map[string]map[string]any{otherApplicationID: kubernetesApplication(otherEnvironmentID, "")},
			code:    v1.CodeAuthorizationFailed, message: "application belongs to another environment",
		},
		"application of a missing environment": {
			request: credentialbroker.KubernetesNamespaceRequest{Environment: otherEnvironmentID, Application: otherApplicationID, Namespace: "team-other"},
			code:    v1.CodeAuthorizationFailed,
		},
		"namespace of another environment in another resource group": {
			request: namespaceRequest("shared"),
			seed:    map[string]map[string]any{otherEnvironmentID: {"properties": map[string]any{"providers": map[string]any{"kubernetes": map[string]any{"namespace": "shared"}}}}},
			code:    v1.CodeAuthorizationFailed, message: "claimed by another environment",
		},
		"namespace of another environment's application": {
			request: namespaceRequest("shared"),
			seed:    map[string]map[string]any{otherApplicationID: kubernetesApplication(otherEnvironmentID, "shared")},
			code:    v1.CodeAuthorizationFailed, message: "claimed by another environment",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, client := newNamespaceFixture(t)
			for id, data := range tc.seed {
				require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: id}, Data: data}))
			}
			ctx := f.ctx
			if tc.unverified {
				ctx = t.Context()
			}
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			namespace, err := f.broker.EnsureKubernetesNamespace(ctx, tc.request)
			require.Nil(t, namespace)
			denialCode(t, err, tc.code)
			if tc.message != "" {
				require.ErrorContains(t, err, tc.message)
			}
			namespaces, err := client.CoreV1().Namespaces().List(t.Context(), metav1.ListOptions{})
			require.NoError(t, err)
			require.Empty(t, namespaces.Items, "a denied request must not create a namespace")
		})
	}
}

func TestEnsureKubernetesNamespaceRequiresAKubernetesIssuer(t *testing.T) {
	f := newFixture(t, fixtureConfig{})
	namespace, err := f.broker.EnsureKubernetesNamespace(context.WithValue(t.Context(), testIdentityKey{}, holder), namespaceRequest("team-app"))
	require.Nil(t, namespace)
	denialCode(t, err, v1.CodeAuthorizationUnavailable)
}

func TestEnsureKubernetesNamespaceRemoteTarget(t *testing.T) {
	f := newRemoteFixture(t, remoteConfig{})
	assignNamespaceUIDs(f.tokens.client)
	ctx := context.WithValue(t.Context(), testIdentityKey{}, holder)

	// The control-plane namespace name is not protected on a distinct target.
	for _, name := range []string{"team-app", releaseNamespace} {
		created, err := f.broker.EnsureKubernetesNamespace(ctx, namespaceRequest(name))
		require.NoError(t, err)
		require.Equal(t, &credentialbroker.KubernetesNamespace{UID: "uid-" + name, Created: true}, created)
		_, err = f.tokens.client.CoreV1().Namespaces().Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err, "the namespace is created on the target")
	}

	// The template binding is read on the target, in its template identity namespace.
	_, err := f.tokens.client.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "workloads"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	request := credentialbroker.KubernetesNamespaceRequest{Environment: environmentID, Namespace: "workloads", RequireTemplateBinding: true}
	unbound, err := f.broker.EnsureKubernetesNamespace(ctx, request)
	require.NoError(t, err)
	qualified := f.broker.remoteTarget.templates.namespace + "/" + TemplateServiceAccountName(environmentID)
	require.Equal(t, &credentialbroker.KubernetesNamespace{UID: "uid-workloads", TemplateServiceAccount: qualified, TemplateUnbound: true}, unbound)
	_, err = f.tokens.client.RbacV1().RoleBindings("workloads").Create(t.Context(), &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: TemplateClusterRole},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccountName(environmentID), Namespace: f.broker.remoteTarget.templates.namespace}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	bound, err := f.broker.EnsureKubernetesNamespace(ctx, request)
	require.NoError(t, err)
	require.Equal(t, &credentialbroker.KubernetesNamespace{UID: "uid-workloads", TemplateServiceAccount: qualified}, bound)

	for _, name := range []string{testIdentities.Namespace, DefaultTemplateNamespace} {
		namespace, err := f.broker.EnsureKubernetesNamespace(ctx, namespaceRequest(name))
		require.Nil(t, namespace)
		denialCode(t, err, v1.CodeAdmissionPolicyDenied)
	}
}

func TestHandlerEnsureKubernetesNamespace(t *testing.T) {
	f, _ := newNamespaceFixture(t)
	response := serve(t, f, f.ctx, http.MethodPost, credentialbroker.KubernetesNamespacePath, namespaceRequest("team-app"))
	require.Equal(t, credentialbroker.KubernetesNamespace{UID: "uid-team-app", Created: true},
		responseBody[credentialbroker.KubernetesNamespace](t, response, http.StatusOK))

	response = serve(t, f, context.WithValue(t.Context(), testIdentityKey{}, "dynamic-rp.radius-system.svc"), http.MethodPost, credentialbroker.KubernetesNamespacePath, namespaceRequest("team-app"))
	require.Equal(t, http.StatusForbidden, response.Code)

	response = serve(t, f, f.ctx, http.MethodPut, credentialbroker.KubernetesNamespacePath, namespaceRequest("team-app"))
	require.Equal(t, http.StatusMethodNotAllowed, response.Code)
}

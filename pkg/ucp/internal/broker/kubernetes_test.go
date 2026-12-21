// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"cmp"
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	runtime_client "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	controlPlaneUID = types.UID("control-plane-kube-system")
	targetUID       = types.UID("target-kube-system")
	pinnedRecipe    = "ghcr.io/radius-project/recipes/redis@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

var testIdentities = TargetIdentities{
	Namespace: "radius-identities", RecipeServiceAccount: "radius-recipe",
	Provisioning: TargetProvisioning{TemplateRules: testTemplateRules},
}

var testTemplateRules = []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "create"}}}

var testEndpoint = credentialbroker.KubernetesEndpoint{
	Server: "https://target.example:6443", CertificateAuthorityData: []byte("target-ca"), TLSServerName: "target",
}

func kubernetesEnvironment(namespace string) map[string]any {
	return map[string]any{"properties": map[string]any{"compute": map[string]any{
		"kind": "kubernetes", "kubernetes": map[string]any{"namespace": namespace},
	}}}
}

// ownedEnvironment is an Applications.Core environment whose namespace Radius created
// with uid.
func ownedEnvironment(namespace, uid string) map[string]any {
	return map[string]any{"properties": map[string]any{"compute": map[string]any{
		"kind": "kubernetes", "kubernetes": map[string]any{"namespace": namespace, "namespaceUid": uid},
	}}}
}

// kubernetesOnly configures Kubernetes issuance alone, in enforce mode, with edit applied.
func kubernetesOnly(edit func(*Options)) func(*Options) {
	return func(o *Options) {
		o.AWS, o.Azure, o.Authorization = nil, nil, authz.Options{Mode: authz.ModeEnforce}
		edit(o)
	}
}

func clusterWithKubeSystem(uid types.UID, funcs *interceptor.Funcs) runtime_client.Client {
	builder := fake.NewClientBuilder().WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: uid}})
	if funcs != nil {
		builder = builder.WithInterceptorFuncs(*funcs)
	}
	return builder.Build()
}

// tokenRequests is a fake target API server's TokenRequest endpoint.
type tokenRequests struct {
	requests []*authenticationv1.TokenRequest
	names    []string
	response func(*authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error)
	// objects seed the target cluster.
	objects []runtime.Object
	client  *k8sfake.Clientset
	// denied, when set, denies the SelfSubjectAccessReviews it returns true for. Others are allowed.
	denied func(*authorizationv1.ResourceAttributes) bool
	// access is the target API server as an issued template token reaches it.
	access tokenAccess
}

// testRESTConfig configures an issuer whose clients the test replaces.
var testRESTConfig = &rest.Config{Host: "https://cluster.test"}

// tokenReview is a SelfSubjectAccessReview an issued token made.
type tokenReview struct {
	token      string
	attributes authorizationv1.ResourceAttributes
}

// tokenAccess fakes the API server an issued template token reaches. It records each
// SelfSubjectAccessReview with the token that made it.
type tokenAccess struct {
	mu      sync.Mutex
	reviews []tokenReview
	// allowed, when set, answers a review of attributes; n counts the reviews of those
	// attributes so far, from 1. Otherwise every review is allowed.
	allowed func(attributes authorizationv1.ResourceAttributes, n int) (bool, error)
}

func (a *tokenAccess) client(token string) (kubernetes.Interface, error) {
	client := k8sfake.NewClientset()
	client.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		a.mu.Lock()
		defer a.mu.Unlock()
		attributes := *review.Spec.ResourceAttributes
		a.reviews = append(a.reviews, tokenReview{token: token, attributes: attributes})
		if a.allowed == nil {
			review.Status.Allowed = true
			return true, review, nil
		}
		n := 0
		for _, earlier := range a.reviews {
			if earlier.attributes == attributes {
				n++
			}
		}
		allowed, err := a.allowed(attributes, n)
		review.Status.Allowed = allowed
		return true, review, err
	})
	return client, nil
}

func (a *tokenAccess) recorded() []tokenReview {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.reviews)
}

func (r *tokenRequests) clientset() *k8sfake.Clientset {
	clientset := k8sfake.NewClientset(r.objects...)
	r.client = clientset
	clientset.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview).DeepCopy()
		review.Status.Allowed = r.denied == nil || !r.denied(review.Spec.ResourceAttributes)
		return true, review, nil
	})
	clientset.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create := action.(k8stesting.CreateActionImpl)
		if create.GetSubresource() != "token" {
			return false, nil, nil
		}
		request := create.GetObject().(*authenticationv1.TokenRequest)
		r.requests = append(r.requests, request)
		r.names = append(r.names, action.GetNamespace()+"/"+create.Name)
		if r.response != nil {
			response, err := r.response(request.DeepCopy())
			return true, response, err
		}
		issued := request.DeepCopy()
		issued.Status = authenticationv1.TokenRequestStatus{
			Token:               "issued-" + create.Name,
			ExpirationTimestamp: metav1.NewTime(fixtureNow.Add(time.Duration(*request.Spec.ExpirationSeconds) * time.Second)),
		}
		return true, issued, nil
	})
	return clientset
}

type remoteFixture struct {
	*brokerFixture
	tokens *tokenRequests
}

type remoteConfig struct {
	fixture      fixtureConfig
	namespace    string
	controlPlane runtime_client.Client
	target       runtime_client.Client
	tokens       *tokenRequests
}

func newRemoteFixture(t *testing.T, config remoteConfig) *remoteFixture {
	t.Helper()
	t.Setenv(kubeutil.TargetKubeconfigEnvVar, "/var/run/radius/target-kubeconfig/kubeconfig")
	if config.namespace == "" {
		config.namespace = "team"
	}
	if config.tokens == nil {
		config.tokens = &tokenRequests{}
	}
	if config.fixture.environment == nil {
		// By default Radius created the environment namespace on the target.
		uid := "uid-" + config.namespace
		config.fixture.environment = ownedEnvironment(config.namespace, uid)
		config.tokens.objects = append(config.tokens.objects, namespaceObject(config.namespace, uid))
	}
	if config.controlPlane == nil {
		config.controlPlane = clusterWithKubeSystem(controlPlaneUID, nil)
	}
	if config.target == nil {
		config.target = clusterWithKubeSystem(targetUID, nil)
	}
	remote, err := newRemoteTarget(config.tokens.clientset(), config.tokens.access.client, config.controlPlane, config.target, testEndpoint, testIdentities)
	require.NoError(t, err)
	config.fixture.options = kubernetesOnly(func(o *Options) { o.RemoteTarget = remote })
	return &remoteFixture{brokerFixture: newFixture(t, config.fixture), tokens: config.tokens}
}

type fakeControlPlaneIssuer struct {
	requests []KubernetesIssueRequest
}

func (f *fakeControlPlaneIssuer) IssueKubernetes(_ context.Context, request KubernetesIssueRequest) (KubernetesIssuedToken, error) {
	f.requests = append(f.requests, request)
	return KubernetesIssuedToken{
		Token: "control-plane-token", ExpirationTimestamp: fixtureNow.Add(time.Hour),
		ServiceAccount: "system:serviceaccount:radius-system:radius-" + string(request.Identity), Namespace: request.Namespace,
	}, nil
}

// newControlPlaneFixture issues through a fake control-plane issuer. The
// environment defaults to namespace team; edit, if any, further edits options.
func newControlPlaneFixture(t *testing.T, config fixtureConfig, edit func(*Options)) (*brokerFixture, *fakeControlPlaneIssuer) {
	t.Helper()
	issuer := &fakeControlPlaneIssuer{}
	if config.environment == nil {
		config.environment = kubernetesEnvironment("team")
	}
	config.options = kubernetesOnly(func(o *Options) {
		o.ControlPlane = issuer
		if edit != nil {
			edit(o)
		}
	})
	return newFixture(t, config), issuer
}

// kubernetesIssuers builds a fixture for each Kubernetes issuer and reports
// how many tokens that issuer was asked for.
var kubernetesIssuers = map[string]func(*testing.T, fixtureConfig) (*brokerFixture, func() int){
	"remote target": func(t *testing.T, config fixtureConfig) (*brokerFixture, func() int) {
		f := newRemoteFixture(t, remoteConfig{fixture: config})
		return f.brokerFixture, func() int { return len(f.tokens.requests) }
	},
	"control plane": func(t *testing.T, config fixtureConfig) (*brokerFixture, func() int) {
		f, issuer := newControlPlaneFixture(t, config, nil)
		return f, func() int { return len(issuer.requests) }
	},
}

// requireKubernetesDenied requires f's grant to be denied with code, and an
// error containing each of contains, before any token is requested.
func requireKubernetesDenied(t *testing.T, f *brokerFixture, requested func() int, code string, contains ...string) {
	t.Helper()
	token, err := f.broker.KubernetesToken(f.ctx, f.grant)
	require.Nil(t, token)
	denialCode(t, err, code)
	for _, want := range contains {
		require.ErrorContains(t, err, want)
	}
	require.Zero(t, requested())
}

func TestKubernetesTokenRemoteTarget(t *testing.T) {
	account := TemplateServiceAccountName(environmentID)
	t.Run("issues the environment's template identity token for the current holder", func(t *testing.T) {
		f := newRemoteFixture(t, remoteConfig{})
		token, err := f.broker.KubernetesToken(f.ctx, f.grant)
		require.NoError(t, err)
		require.Equal(t, &credentialbroker.KubernetesToken{
			Token: "issued-" + account, ExpirationTimestamp: f.now.Add(DefaultMaxKubernetesDuration),
			Endpoint: testEndpoint, Namespace: "team",
			ServiceAccount: "system:serviceaccount:radius-deployers:" + account,
		}, token)
		require.Equal(t, []string{"radius-deployers/" + account}, f.tokens.names)
		// The broker creates the identity namespace, the service account and the
		// environment namespace binding on the target.
		_, err = f.tokens.client.CoreV1().Namespaces().Get(t.Context(), DefaultTemplateNamespace, metav1.GetOptions{})
		require.NoError(t, err)
		created, err := f.tokens.client.CoreV1().ServiceAccounts(DefaultTemplateNamespace).Get(t.Context(), account, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, environmentID, created.Annotations[TemplateEnvironmentAnnotation])
		binding, err := f.tokens.client.RbacV1().RoleBindings("team").Get(t.Context(), TemplateRoleBinding, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: account, Namespace: DefaultTemplateNamespace}}, binding.Subjects)
		require.Equal(t, int64(time.Hour/time.Second), *f.tokens.requests[0].Spec.ExpirationSeconds)
		require.Empty(t, f.tokens.requests[0].Spec.Audiences, "the token is for the target API server's default audience")
		require.Nil(t, f.tokens.requests[0].Spec.BoundObjectRef)
	})

	t.Run("issues the recipe identity token when the record pins a recipe", func(t *testing.T) {
		f := newRemoteFixture(t, remoteConfig{fixture: fixtureConfig{recipe: &model.RecipeReference{Reference: pinnedRecipe}}})
		token, err := f.broker.KubernetesToken(f.ctx, f.grant)
		require.NoError(t, err)
		require.Equal(t, "issued-radius-recipe", token.Token)
		require.Equal(t, "system:serviceaccount:radius-identities:radius-recipe", token.ServiceAccount)
		require.Equal(t, []string{"radius-identities/radius-recipe"}, f.tokens.names, "the template account must not be requested")
	})

	t.Run("caps lifetime at record expiry within the TokenRequest minimum", func(t *testing.T) {
		for expiresIn, want := range map[time.Duration]time.Duration{
			30 * time.Minute: 30 * time.Minute,
			5 * time.Minute:  minKubernetesDuration,
		} {
			f := newRemoteFixture(t, remoteConfig{fixture: fixtureConfig{expiresIn: expiresIn}})
			_, err := f.broker.KubernetesToken(f.ctx, f.grant)
			require.NoError(t, err)
			require.Equal(t, int64(want/time.Second), *f.tokens.requests[0].Spec.ExpirationSeconds)
		}
	})

	for name, tc := range map[string]remoteConfig{
		"reads the Radius.Core environment namespace": {fixture: fixtureConfig{environment: providersEnv(map[string]any{
			"kubernetes": map[string]any{"namespace": "radius-core-team"},
		})}},
		"a distinct target's radius-system namespace is not the control plane": {namespace: "radius-system"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRemoteFixture(t, tc)
			token, err := f.broker.KubernetesToken(f.ctx, f.grant)
			require.NoError(t, err)
			require.Equal(t, cmp.Or(tc.namespace, "radius-core-team"), token.Namespace)
		})
	}

	t.Run("denies a kubeconfig that aliases the control-plane cluster", func(t *testing.T) {
		// Same kube-system UID through a different address or credential: the
		// target is the control-plane cluster, whatever its namespace.
		for _, namespace := range []string{"team", "radius-system"} {
			f := newRemoteFixture(t, remoteConfig{namespace: namespace, target: clusterWithKubeSystem(controlPlaneUID, nil)})
			requireKubernetesDenied(t, f.brokerFixture, func() int { return len(f.tokens.requests) }, v1.CodeCredentialIssuanceDenied, "control-plane cluster")
		}
	})

	failing := &interceptor.Funcs{Get: func(context.Context, runtime_client.WithWatch, runtime_client.ObjectKey, runtime_client.Object, ...runtime_client.GetOption) error {
		return errors.New("forbidden")
	}}
	for name, tc := range map[string]struct {
		config remoteConfig
		edit   func(*testing.T, *brokerFixture)
		code   string
	}{
		// An unreadable cluster identity is not proof of separation.
		"control plane read fails":  {config: remoteConfig{controlPlane: clusterWithKubeSystem(controlPlaneUID, failing)}, code: v1.CodeAuthorizationUnavailable},
		"target read fails":         {config: remoteConfig{target: clusterWithKubeSystem(targetUID, failing)}, code: v1.CodeAuthorizationUnavailable},
		"target UID is empty":       {config: remoteConfig{target: clusterWithKubeSystem("", nil)}, code: v1.CodeAuthorizationUnavailable},
		"target has no kube-system": {config: remoteConfig{target: fake.NewClientBuilder().Build()}, code: v1.CodeAuthorizationUnavailable},
		"no target kubeconfig is configured": {
			edit: func(t *testing.T, _ *brokerFixture) { t.Setenv(kubeutil.TargetKubeconfigEnvVar, "") },
			code: v1.CodeCredentialIssuanceDenied,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRemoteFixture(t, tc.config)
			if tc.edit != nil {
				tc.edit(t, f.brokerFixture)
			}
			requireKubernetesDenied(t, f.brokerFixture, func() int { return len(f.tokens.requests) }, tc.code)
		})
	}

	t.Run("a failed TokenRequest names the missing service account or permission", func(t *testing.T) {
		resource := schema.GroupResource{Resource: "serviceaccounts"}
		for name, test := range map[string]struct {
			err  error
			want string
			// detail is the public detail of a TargetClusterNotReady denial, or empty when the
			// failure is not a denial.
			detail string
		}{
			"missing service account": {
				err:    apierrors.NewNotFound(resource, account),
				want:   "Missing on the target cluster, and UCP could not create them: ServiceAccount radius-deployers/" + account,
				detail: "ServiceAccount radius-deployers/" + account,
			},
			"kubeconfig may not request tokens": {
				err:    rbacDenied(resource, account, "create", "serviceaccounts/token", DefaultTemplateNamespace),
				want:   "The target kubeconfig is not allowed to: create serviceaccounts/token " + account + " in namespace radius-deployers",
				detail: "The target kubeconfig is not allowed to: create serviceaccounts/token " + account + " in namespace radius-deployers",
			},
			"forbidden without the authorizer's reason": {
				err:    apierrors.NewForbidden(resource, account, errors.New("no")),
				want:   "The target kubeconfig is not allowed to: access serviceaccounts " + account,
				detail: "The target kubeconfig is not allowed to: access serviceaccounts " + account,
			},
			"other failure": {
				err:  errors.New("connection refused"),
				want: "request token for service account radius-deployers/" + account + " on the remote target: connection refused",
			},
		} {
			t.Run(name, func(t *testing.T) {
				f := newRemoteFixture(t, remoteConfig{tokens: &tokenRequests{
					response: func(*authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error) { return nil, test.err },
				}})
				_, err := f.broker.KubernetesToken(f.ctx, f.grant)
				require.ErrorContains(t, err, test.want)
				require.ErrorIs(t, err, test.err)
				var denied *authz.DeniedError
				if test.detail == "" {
					require.False(t, errors.As(err, &denied))
					return
				}
				require.ErrorAs(t, err, &denied)
				require.Equal(t, v1.CodeTargetClusterNotReady, denied.Code)
				require.Contains(t, denied.Detail, test.detail)
				require.NotContains(t, denied.Detail, test.err.Error(), "the API server message is not public")
			})
		}
	})

	t.Run("denies a template identity that belongs to another environment", func(t *testing.T) {
		for name, object := range map[string]runtime.Object{
			"service account annotated for another environment": &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
				Name: account, Namespace: DefaultTemplateNamespace,
				Annotations: map[string]string{TemplateEnvironmentAnnotation: otherEnvironment},
			}},
			"environment namespace bound to another environment": &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: TemplateRoleBinding, Namespace: "team"}, RoleRef: templateRoleRef,
				Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: TemplateServiceAccountName(otherEnvironment), Namespace: DefaultTemplateNamespace}},
			},
		} {
			t.Run(name, func(t *testing.T) {
				f := newRemoteFixture(t, remoteConfig{tokens: &tokenRequests{objects: []runtime.Object{object}}})
				requireKubernetesDenied(t, f.brokerFixture, func() int { return len(f.tokens.requests) }, v1.CodeCredentialIssuanceDenied)
			})
		}
	})

	t.Run("rejects incomplete TokenRequests", func(t *testing.T) {
		for name, response := range map[string]func(*authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error){
			"no token": func(r *authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error) {
				r.Status.ExpirationTimestamp = metav1.Now()
				return r, nil
			},
			"no expiry": func(r *authenticationv1.TokenRequest) (*authenticationv1.TokenRequest, error) {
				r.Status.Token = "token"
				return r, nil
			},
		} {
			t.Run(name, func(t *testing.T) {
				f := newRemoteFixture(t, remoteConfig{tokens: &tokenRequests{response: response}})
				_, err := f.broker.KubernetesToken(f.ctx, f.grant)
				require.Error(t, err)
				var denied *authz.DeniedError
				require.False(t, errors.As(err, &denied))
			})
		}
	})
}

func TestKubernetesTokenControlPlane(t *testing.T) {
	t.Run("issues an in-cluster token for an environment namespace", func(t *testing.T) {
		f, issuer := newControlPlaneFixture(t, fixtureConfig{}, nil)
		token, err := f.broker.KubernetesToken(f.ctx, f.grant)
		require.NoError(t, err)
		require.Empty(t, token.Endpoint, "an empty endpoint means the consumer's own cluster")
		require.Equal(t, []KubernetesIssueRequest{{
			Identity: KubernetesTemplateIdentity, Environment: environmentID, Namespace: "team", Duration: time.Hour,
		}}, issuer.requests)
	})

	t.Run("passes the environment namespace UID Radius recorded", func(t *testing.T) {
		for name, environment := range map[string]map[string]any{
			"Applications.Core": ownedEnvironment("team", "uid-team"),
			"Radius.Core": {"properties": map[string]any{"providers": map[string]any{
				"kubernetes": map[string]any{"namespace": "team", "namespaceUid": "uid-team"},
			}}},
		} {
			t.Run(name, func(t *testing.T) {
				f, issuer := newControlPlaneFixture(t, fixtureConfig{environment: environment}, nil)
				_, err := f.broker.KubernetesToken(f.ctx, f.grant)
				require.NoError(t, err)
				require.Len(t, issuer.requests, 1)
				require.Equal(t, "team", issuer.requests[0].Namespace)
				require.Equal(t, "uid-team", issuer.requests[0].NamespaceUID)
			})
		}
	})

	t.Run("issues the recipe identity when the record pins a recipe", func(t *testing.T) {
		f, issuer := newControlPlaneFixture(t, fixtureConfig{recipe: &model.RecipeReference{Reference: pinnedRecipe}}, nil)
		token, err := f.broker.KubernetesToken(f.ctx, f.grant)
		require.NoError(t, err)
		require.Equal(t, "system:serviceaccount:radius-system:radius-recipe", token.ServiceAccount)
		require.Equal(t, []KubernetesIssueRequest{{
			Identity: KubernetesRecipeIdentity, Environment: environmentID, Namespace: "team", Duration: time.Hour,
		}}, issuer.requests)
	})

	for name, tc := range map[string]struct {
		namespace string
		edit      func(*testing.T, *Options)
		code      string
	}{
		"the control-plane namespace": {namespace: "radius-system", code: v1.CodeCredentialIssuanceDenied},
		"a target authorization failure is unavailable": {
			edit: func(_ *testing.T, o *Options) {
				o.TargetAuthorization = func(context.Context, authz.Options, string) (authz.Options, error) {
					return authz.Options{}, errors.New("identity read failed")
				}
			},
			code: v1.CodeAuthorizationUnavailable,
		},
		"a mounted target kubeconfig without a remote target fails closed": {
			namespace: "radius-system",
			edit: func(t *testing.T, _ *Options) {
				t.Setenv(kubeutil.TargetKubeconfigEnvVar, "/var/run/radius/target-kubeconfig/kubeconfig")
			},
			code: v1.CodeAuthorizationUnavailable,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, issuer := newControlPlaneFixture(t, fixtureConfig{environment: kubernetesEnvironment(cmp.Or(tc.namespace, "team"))}, func(o *Options) {
				if tc.edit != nil {
					tc.edit(t, o)
				}
			})
			requireKubernetesDenied(t, f, func() int { return len(issuer.requests) }, tc.code)
		})
	}
}

func kubernetesApplication(environment, namespace string) map[string]any {
	return map[string]any{"properties": map[string]any{"environment": environment, "status": map[string]any{
		"compute": map[string]any{"kind": "kubernetes", "kubernetes": map[string]any{"namespace": namespace}},
	}}}
}

func ownedApplication(environment, namespace, uid string) map[string]any {
	return map[string]any{"properties": map[string]any{"environment": environment, "status": map[string]any{
		"compute": map[string]any{"kind": "kubernetes", "kubernetes": map[string]any{"namespace": namespace, "namespaceUid": uid}},
	}}}
}

func TestKubernetesTokenApplicationNamespace(t *testing.T) {
	for name, tc := range map[string]struct {
		application map[string]any
		recipe      *model.RecipeReference
		want, uid   string
	}{
		"default application namespace":            {application: kubernetesApplication(environmentID, "team-app"), want: "team-app"},
		"namespace Radius created":                 {application: ownedApplication(environmentID, "team-app", "uid-1"), want: "team-app", uid: "uid-1"},
		"kubernetesNamespace override":             {application: kubernetesApplication(environmentID, "storefront"), want: "storefront"},
		"application not created yet":              {},
		"application without a namespace":          {application: map[string]any{"properties": map[string]any{"environment": environmentID}}},
		"application in the environment namespace": {application: kubernetesApplication(environmentID, "team")},
		"recipe identity is not bound":             {application: kubernetesApplication(environmentID, "team-app"), recipe: &model.RecipeReference{Reference: pinnedRecipe}},
	} {
		t.Run(name, func(t *testing.T) {
			f, issuer := newControlPlaneFixture(t, fixtureConfig{recipe: tc.recipe}, nil)
			if tc.application != nil {
				require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: applicationID}, Data: tc.application}))
			}
			token, err := f.broker.KubernetesToken(f.ctx, f.grant)
			require.NoError(t, err)
			require.Equal(t, "team", token.Namespace)
			require.Len(t, issuer.requests, 1)
			require.Equal(t, "team", issuer.requests[0].Namespace)
			require.Equal(t, tc.want, issuer.requests[0].ApplicationNamespace)
			require.Equal(t, tc.uid, issuer.requests[0].ApplicationNamespaceUID)
		})
	}

	for name, application := range map[string]string{"environment-scoped record": "", "record application is not an application resource": "/app"} {
		t.Run(name, func(t *testing.T) {
			f, _ := newControlPlaneFixture(t, fixtureConfig{}, nil)
			namespace, err := f.broker.applicationNamespace(t.Context(), model.Approval{Application: application, Environment: environmentID}, "team")
			require.NoError(t, err)
			require.Zero(t, namespace)
		})
	}

	for name, tc := range map[string]struct {
		application map[string]any
		code        string
	}{
		"the control-plane namespace": {application: kubernetesApplication(environmentID, "radius-system"), code: v1.CodeCredentialIssuanceDenied},
		"an invalid namespace":        {application: kubernetesApplication(environmentID, "Not_A_Namespace"), code: v1.CodeCredentialIssuanceDenied},
		"another environment's application": {
			application: kubernetesApplication("/planes/radius/local/resourceGroups/team/providers/Applications.Core/environments/other", "team-app"),
			code:        v1.CodeCredentialIssuanceDenied,
		},
	} {
		t.Run("denies "+name, func(t *testing.T) {
			f, issuer := newControlPlaneFixture(t, fixtureConfig{}, nil)
			require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: applicationID}, Data: tc.application}))
			requireKubernetesDenied(t, f, func() int { return len(issuer.requests) }, tc.code)
		})
	}
}

// TestKubernetesTokenNestedDeployment checks that the template identity is
// issued for a nested deployment only when the record approved a Kubernetes
// extension resource in the environment's or the application's namespace.
func TestKubernetesTokenNestedDeployment(t *testing.T) {
	deployment := "/planes/radius/local/resourcegroups/team/providers/microsoft.resources/deployments/recipe1"
	nested := func(namespaces ...string) fixtureConfig {
		return fixtureConfig{target: deployment, approval: func(a *model.Approval, w *model.RoutedWork) {
			w.Action = model.NestedDeploymentAction
			a.Actions = []string{model.NestedDeploymentAction}
			a.Bounds = []model.ActionTarget{{Action: model.NestedDeploymentAction, Target: deployment}}
			a.Routes, a.KubernetesNamespaces = a.Bounds, namespaces
		}}
	}
	for name, tc := range map[string]struct {
		namespaces []string
		want       string
	}{
		"the environment namespace":                  {namespaces: []string{"team"}, want: "team"},
		"the application namespace":                  {namespaces: []string{"team-app"}, want: "team-app"},
		"the environment and application namespaces": {namespaces: []string{"team", "team-app"}, want: "team"},
	} {
		t.Run("issues for "+name, func(t *testing.T) {
			f, issuer := newControlPlaneFixture(t, nested(tc.namespaces...), nil)
			require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: applicationID}, Data: kubernetesApplication(environmentID, "team-app")}))
			token, err := f.broker.KubernetesToken(f.ctx, f.grant)
			require.NoError(t, err)
			require.Equal(t, tc.want, token.Namespace, "the token names the namespace the deployment engine deploys in")
			require.Len(t, issuer.requests, 1)
			require.Equal(t, KubernetesTemplateIdentity, issuer.requests[0].Identity)
			require.Equal(t, "team-app", issuer.requests[0].ApplicationNamespace)
		})
	}
	for name, namespaces := range map[string][]string{"no namespace": nil, "another namespace": {"other"}} {
		t.Run("denies "+name, func(t *testing.T) {
			f, issuer := newControlPlaneFixture(t, nested(namespaces...), nil)
			require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: applicationID}, Data: kubernetesApplication(environmentID, "team-app")}))
			requireKubernetesDenied(t, f, func() int { return len(issuer.requests) }, v1.CodeCredentialIssuanceDenied, "no approved Kubernetes extension resource")
		})
	}
}

// TestKubernetesTokenDirectRecord checks that a direct record, which names no
// environment, is issued for the environment and application its checked body
// or stored target names.
func TestKubernetesTokenDirectRecord(t *testing.T) {
	for name, tc := range map[string]struct {
		method, body string
		stored       map[string]any
	}{
		"put":    {method: http.MethodPut, body: `{"properties":{"application":"` + applicationID + `"}}`},
		"delete": {method: http.MethodDelete, stored: references("", applicationID)},
	} {
		t.Run(name, func(t *testing.T) {
			f, issuer := newControlPlaneFixture(t, fixtureConfig{}, nil)
			require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: applicationID}, Data: ownedApplication(environmentID, "team-app", "uid-1")}))
			f.useDirect(t, tc.method, tc.body, tc.stored)
			token, err := f.broker.KubernetesToken(f.ctx, f.grant)
			require.NoError(t, err)
			require.Equal(t, "team", token.Namespace)
			require.Len(t, issuer.requests, 1)
			require.Equal(t, environmentID, issuer.requests[0].Environment)
			require.Equal(t, "team-app", issuer.requests[0].ApplicationNamespace)
			require.Equal(t, "uid-1", issuer.requests[0].ApplicationNamespaceUID)
		})
	}

	// A delete whose application was deleted first resolves its environment
	// through the default namespace of its provider-written Kubernetes outputs.
	orphan := func(environment string, namespaces ...string) map[string]any {
		stored := references(environment, applicationID)
		var outputs []any
		for _, ns := range namespaces {
			outputs = append(outputs, map[string]any{"id": "/planes/kubernetes/local/namespaces/" + ns + "/providers/apps/Deployment/web"})
		}
		stored["properties"].(map[string]any)["status"] = map[string]any{"outputResources": outputs}
		return stored
	}
	for name, stored := range map[string]map[string]any{
		"delete after its application, through the default namespace": orphan("", "team-app"),
		"delete after its application, naming its environment":        orphan(environmentID, "storefront"),
	} {
		t.Run(name, func(t *testing.T) {
			f, issuer := newControlPlaneFixture(t, fixtureConfig{}, nil)
			f.useDirect(t, http.MethodDelete, "", stored)
			token, err := f.broker.KubernetesToken(f.ctx, f.grant)
			require.NoError(t, err)
			require.Equal(t, "team", token.Namespace)
			require.Len(t, issuer.requests, 1)
			require.Equal(t, environmentID, issuer.requests[0].Environment)
		})
	}
	for name, stored := range map[string]map[string]any{
		"an override namespace":      orphan("", "storefront"),
		"outputs in two namespaces":  orphan("", "team-app", "other-app"),
		"no Kubernetes outputs":      orphan(""),
		"another environment's name": orphan("", "other-app"),
	} {
		t.Run("denies a delete after its application with "+name, func(t *testing.T) {
			f, issuer := newControlPlaneFixture(t, fixtureConfig{}, nil)
			f.useDirect(t, http.MethodDelete, "", stored)
			requireKubernetesDenied(t, f, func() int { return len(issuer.requests) }, v1.CodeCredentialIssuanceDenied, "environment cannot be resolved")
		})
	}
	t.Run("denies a put after its application was deleted", func(t *testing.T) {
		f, issuer := newControlPlaneFixture(t, fixtureConfig{}, nil)
		f.useDirect(t, http.MethodPut, `{"properties":{"application":"`+applicationID+`"}}`, nil)
		requireKubernetesDenied(t, f, func() int { return len(issuer.requests) }, v1.CodeCredentialIssuanceDenied, "application not found")
	})

	t.Run("denies a delete of a missing target", func(t *testing.T) {
		f, issuer := newControlPlaneFixture(t, fixtureConfig{}, nil)
		f.useDirect(t, http.MethodDelete, "", nil)
		requireKubernetesDenied(t, f, func() int { return len(issuer.requests) }, v1.CodeCredentialIssuanceDenied, "names no environment")
	})
}

// TestKubernetesTokenUnsavedEnvironment checks that the template identity is issued for the
// namespace UCP approved when the record's own deployment writes its environment and the
// engine asks before that write is saved, and that any other unsaved environment is denied.
func TestKubernetesTokenUnsavedEnvironment(t *testing.T) {
	environmentWrite := model.ActionTarget{Action: "applications.core/environments/write", Target: environmentID}
	writes := func(namespaces ...string) fixtureConfig {
		return fixtureConfig{approval: func(a *model.Approval, _ *model.RoutedWork) {
			a.Actions = append(a.Actions, environmentWrite.Action)
			a.Targets = append(a.Targets, environmentWrite.Target)
			a.Bounds = append(a.Bounds, environmentWrite)
			a.Routes = append(a.Routes, environmentWrite)
			a.KubernetesNamespaces = namespaces
		}}
	}
	t.Run("issues for the approved namespace", func(t *testing.T) {
		f, issuer := newControlPlaneFixture(t, writes("team"), nil)
		require.NoError(t, f.db.Delete(t.Context(), environmentID))
		token, err := f.broker.KubernetesToken(f.ctx, f.grant)
		require.NoError(t, err)
		require.Equal(t, "team", token.Namespace)
		require.Len(t, issuer.requests, 1)
		require.Equal(t, KubernetesTemplateIdentity, issuer.requests[0].Identity)
		require.Equal(t, environmentID, issuer.requests[0].Environment)
		require.Equal(t, "team", issuer.requests[0].Namespace)
		require.Empty(t, issuer.requests[0].NamespaceUID, "an unsaved environment has no recorded UID, so Radius binds nothing")
	})
	for name, config := range map[string]fixtureConfig{
		"without a write of the environment": {approval: func(a *model.Approval, _ *model.RoutedWork) { a.KubernetesNamespaces = []string{"team"} }},
		"with two approved namespaces":       writes("team", "team-app"),
		"with no approved namespace":         writes(),
		"for a recipe": {approval: func(a *model.Approval, w *model.RoutedWork) {
			writes("team").approval(a, w)
		}, recipe: &model.RecipeReference{Reference: pinnedRecipe}},
	} {
		t.Run("denies "+name, func(t *testing.T) {
			f, issuer := newControlPlaneFixture(t, config, nil)
			require.NoError(t, f.db.Delete(t.Context(), environmentID))
			requireKubernetesDenied(t, f, func() int { return len(issuer.requests) }, v1.CodeCredentialIssuanceDenied, "environment not found")
		})
	}
}

func TestKubernetesTokenDenials(t *testing.T) {
	t.Run("not configured", func(t *testing.T) {
		f := newFixture(t, fixtureConfig{environment: kubernetesEnvironment("team")})
		requireKubernetesDenied(t, f, func() int { return 0 }, v1.CodeAuthorizationUnavailable)
	})
	for issuerName, newIssuer := range kubernetesIssuers {
		t.Run(issuerName+" deleted environment", func(t *testing.T) {
			// A record can outlive its environment; its environment's identity is swept, never reissued.
			f, requested := newIssuer(t, fixtureConfig{})
			require.NoError(t, f.db.Delete(t.Context(), environmentID))
			requireKubernetesDenied(t, f, requested, v1.CodeCredentialIssuanceDenied, "environment not found")
		})
		for name, tc := range map[string]struct {
			environment map[string]any
			options     func(*Options)
			code        string
		}{
			"missing environment namespace": {environment: map[string]any{"properties": map[string]any{}}, code: v1.CodeCredentialIssuanceDenied},
			"invalid environment namespace": {environment: kubernetesEnvironment("Not_A_Namespace"), code: v1.CodeCredentialIssuanceDenied},
			"environment unreadable": {
				options: func(o *Options) { o.Database = failingDatabase{Client: o.Database, err: errors.New("database down")} },
				code:    v1.CodeAuthorizationUnavailable,
			},
		} {
			t.Run(issuerName+" "+name, func(t *testing.T) {
				f, requested := newIssuer(t, fixtureConfig{environment: tc.environment})
				f.rebuild(t, tc.options)
				requireKubernetesDenied(t, f, requested, tc.code)
			})
		}
	}
}

func TestNewRemoteTarget(t *testing.T) {
	controlPlane := clusterWithKubeSystem(controlPlaneUID, nil)
	server := httptest.NewTLSServer(http.NotFoundHandler())
	server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	valid := &rest.Config{Host: "https://target.example:6443", BearerToken: "broker-credential",
		TLSClientConfig: rest.TLSClientConfig{CAData: ca, ServerName: "target"}}
	remote, err := NewRemoteTarget(valid, controlPlane, testIdentities)
	require.NoError(t, err)
	require.Equal(t, credentialbroker.KubernetesEndpoint{
		Server: "https://target.example:6443", CertificateAuthorityData: ca, TLSServerName: "target",
	}, remote.endpoint)

	for name, edit := range map[string]func(*rest.Config, *TargetIdentities) *rest.Config{
		"insecure":                   func(c *rest.Config, _ *TargetIdentities) *rest.Config { c.Insecure = true; return c },
		"http":                       func(c *rest.Config, _ *TargetIdentities) *rest.Config { c.Host = "http://target.example"; return c },
		"no namespace":               func(c *rest.Config, i *TargetIdentities) *rest.Config { i.Namespace = ""; return c },
		"invalid template namespace": func(c *rest.Config, i *TargetIdentities) *rest.Config { i.TemplateNamespace = "Bad"; return c },
		"no recipe":                  func(c *rest.Config, i *TargetIdentities) *rest.Config { i.RecipeServiceAccount = ""; return c },
		"invalid name":               func(c *rest.Config, i *TargetIdentities) *rest.Config { i.RecipeServiceAccount = "Bad Name"; return c },
		"recipe identity looks like a template identity": func(c *rest.Config, i *TargetIdentities) *rest.Config {
			i.Namespace, i.RecipeServiceAccount = DefaultTemplateNamespace, TemplateServiceAccountPrefix+"recipe"
			return c
		},
	} {
		t.Run(name, func(t *testing.T) {
			identities := testIdentities
			_, err := NewRemoteTarget(edit(rest.CopyConfig(valid), &identities), controlPlane, identities)
			require.Error(t, err)
		})
	}
	_, err = NewRemoteTarget(valid, nil, testIdentities)
	require.Error(t, err)
}

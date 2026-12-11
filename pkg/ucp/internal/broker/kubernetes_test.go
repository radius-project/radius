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
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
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
	Namespace: "radius-deployers", TemplateServiceAccount: "radius-template", RecipeServiceAccount: "radius-recipe",
}

var testEndpoint = credentialbroker.KubernetesEndpoint{
	Server: "https://target.example:6443", CertificateAuthorityData: []byte("target-ca"), TLSServerName: "target",
}

func kubernetesEnvironment(namespace string) map[string]any {
	return map[string]any{"properties": map[string]any{"compute": map[string]any{
		"kind": "kubernetes", "kubernetes": map[string]any{"namespace": namespace},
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
}

func (r *tokenRequests) clientset() *k8sfake.Clientset {
	clientset := k8sfake.NewClientset()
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
	if config.fixture.environment == nil {
		config.fixture.environment = kubernetesEnvironment(config.namespace)
	}
	if config.controlPlane == nil {
		config.controlPlane = clusterWithKubeSystem(controlPlaneUID, nil)
	}
	if config.target == nil {
		config.target = clusterWithKubeSystem(targetUID, nil)
	}
	if config.tokens == nil {
		config.tokens = &tokenRequests{}
	}
	remote, err := newRemoteTarget(config.tokens.clientset(), config.controlPlane, config.target, testEndpoint, testIdentities)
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
	t.Run("issues the template identity token for the current holder", func(t *testing.T) {
		f := newRemoteFixture(t, remoteConfig{})
		token, err := f.broker.KubernetesToken(f.ctx, f.grant)
		require.NoError(t, err)
		require.Equal(t, &credentialbroker.KubernetesToken{
			Token: "issued-radius-template", ExpirationTimestamp: f.now.Add(DefaultMaxKubernetesDuration),
			Endpoint: testEndpoint, Namespace: "team",
			ServiceAccount: "system:serviceaccount:radius-deployers:radius-template",
		}, token)
		require.Equal(t, []string{"radius-deployers/radius-template"}, f.tokens.names)
		require.Equal(t, int64(time.Hour/time.Second), *f.tokens.requests[0].Spec.ExpirationSeconds)
		require.Empty(t, f.tokens.requests[0].Spec.Audiences, "the token is for the target API server's default audience")
		require.Nil(t, f.tokens.requests[0].Spec.BoundObjectRef)
	})

	t.Run("issues the recipe identity token when the record pins a recipe", func(t *testing.T) {
		f := newRemoteFixture(t, remoteConfig{fixture: fixtureConfig{recipe: &model.RecipeReference{Reference: pinnedRecipe}}})
		token, err := f.broker.KubernetesToken(f.ctx, f.grant)
		require.NoError(t, err)
		require.Equal(t, "issued-radius-recipe", token.Token)
		require.Equal(t, "system:serviceaccount:radius-deployers:radius-recipe", token.ServiceAccount)
		require.Equal(t, []string{"radius-deployers/radius-recipe"}, f.tokens.names, "the template account must not be requested")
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

	t.Run("a failed TokenRequest names the target service account and the prerequisite", func(t *testing.T) {
		resource := schema.GroupResource{Resource: "serviceaccounts"}
		for name, test := range map[string]struct {
			err  error
			want string
		}{
			"missing service account": {
				err:  apierrors.NewNotFound(resource, "radius-template"),
				want: "service account radius-deployers/radius-template does not exist on the remote target",
			},
			"kubeconfig may not request tokens": {
				err:  apierrors.NewForbidden(resource, "radius-template", errors.New("no")),
				want: `the target kubeconfig needs "create" on "serviceaccounts/token" for radius-template in namespace radius-deployers`,
			},
			"other failure": {
				err:  errors.New("connection refused"),
				want: "request token for service account radius-deployers/radius-template on the remote target: connection refused",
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
				require.False(t, errors.As(err, &denied))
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
		require.Equal(t, []KubernetesIssueRequest{{Identity: KubernetesTemplateIdentity, Namespace: "team", Duration: time.Hour}}, issuer.requests)
	})

	t.Run("issues the recipe identity when the record pins a recipe", func(t *testing.T) {
		f, issuer := newControlPlaneFixture(t, fixtureConfig{recipe: &model.RecipeReference{Reference: pinnedRecipe}}, nil)
		token, err := f.broker.KubernetesToken(f.ctx, f.grant)
		require.NoError(t, err)
		require.Equal(t, "system:serviceaccount:radius-system:radius-recipe", token.ServiceAccount)
		require.Equal(t, []KubernetesIssueRequest{{Identity: KubernetesRecipeIdentity, Namespace: "team", Duration: time.Hour}}, issuer.requests)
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

func TestKubernetesTokenApplicationNamespace(t *testing.T) {
	for name, tc := range map[string]struct {
		application map[string]any
		recipe      *model.RecipeReference
		want        string
	}{
		"default application namespace":            {application: kubernetesApplication(environmentID, "team-app"), want: "team-app"},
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
		})
	}

	for name, application := range map[string]string{"environment-scoped record": "", "record application is not an application resource": "/app"} {
		t.Run(name, func(t *testing.T) {
			f, _ := newControlPlaneFixture(t, fixtureConfig{}, nil)
			namespace, err := f.broker.applicationNamespace(t.Context(), model.Approval{Application: application, Environment: environmentID}, "team")
			require.NoError(t, err)
			require.Empty(t, namespace)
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

func TestKubernetesTokenDenials(t *testing.T) {
	t.Run("not configured", func(t *testing.T) {
		f := newFixture(t, fixtureConfig{environment: kubernetesEnvironment("team")})
		requireKubernetesDenied(t, f, func() int { return 0 }, v1.CodeAuthorizationUnavailable)
	})
	for issuerName, newIssuer := range kubernetesIssuers {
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
		"insecure":     func(c *rest.Config, _ *TargetIdentities) *rest.Config { c.Insecure = true; return c },
		"http":         func(c *rest.Config, _ *TargetIdentities) *rest.Config { c.Host = "http://target.example"; return c },
		"no namespace": func(c *rest.Config, i *TargetIdentities) *rest.Config { i.Namespace = ""; return c },
		"no template":  func(c *rest.Config, i *TargetIdentities) *rest.Config { i.TemplateServiceAccount = ""; return c },
		"no recipe":    func(c *rest.Config, i *TargetIdentities) *rest.Config { i.RecipeServiceAccount = ""; return c },
		"invalid name": func(c *rest.Config, i *TargetIdentities) *rest.Config { i.RecipeServiceAccount = "Bad Name"; return c },
		"same identities": func(c *rest.Config, i *TargetIdentities) *rest.Config {
			i.RecipeServiceAccount = i.TemplateServiceAccount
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

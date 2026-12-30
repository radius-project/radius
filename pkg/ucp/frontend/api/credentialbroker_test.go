// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package api

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/sdk"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/internal/broker"
	"github.com/radius-project/radius/pkg/ucp/internal/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	controller_fake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func brokerIssuers(aws, azure bool) ucp.CredentialBrokerConfig {
	return ucp.CredentialBrokerConfig{AWS: &ucp.CredentialIssuerConfig{Enabled: aws}, Azure: &ucp.CredentialIssuerConfig{Enabled: azure}}
}

func withKubernetes(config ucp.CredentialBrokerConfig, remote *ucp.RemoteTargetIssuerConfig) ucp.CredentialBrokerConfig {
	config.Kubernetes = &ucp.KubernetesIssuerConfig{Enabled: true, RemoteTarget: remote}
	return config
}

func fakeKubernetesClients() (kubernetesClients, error) {
	return kubernetesClients{
		Tokens: fake.NewClientset(), Runtime: controller_fake.NewClientBuilder().Build(), Config: &rest.Config{Host: "https://control-plane.test"},
	}, nil
}

func brokerTestOptions(t *testing.T, mode authz.Mode, broker ucp.CredentialBrokerConfig, authMethod string) *ucp.Options {
	t.Helper()
	options := identityTestOptions(t, &ucp.Config{
		Authorization:    authz.Options{Mode: mode, Namespace: "radius-system"},
		CredentialBroker: broker,
		Identity:         ucp.IdentityConfig{AuthMethod: authMethod},
		Routing: ucp.RoutingConfig{ComponentOwners: []execution.ComponentOwnership{
			{Component: "applications-rp.radius-system.svc", Namespaces: []string{"Applications.Core"}},
		}},
		DataAccess: ucp.DataAccessConfig{Backends: []ucp.DataAccessBackend{
			{Component: "applications-rp.radius-system.svc", Database: databaseprovider.Options{Provider: databaseprovider.TypeInMemory}},
		}},
	}, nil)
	conn, err := sdk.NewDirectConnection("http://localhost:9443/apis/api.ucp.dev/v1alpha3")
	require.NoError(t, err)
	options.UCP = conn
	return options
}

func postJSON(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(w, r)
	return w
}

func postBroker(handler http.Handler, path string) int {
	return postJSON(handler, http.MethodPost, path, `{}`).Code
}

// Off mode builds no broker and ignores missing config; dryRun builds none either, and its paths
// answer 503 even for a lease left by an earlier enforce epoch; with no enabled issuer nothing is
// built and the paths return 503. The broker is never reachable through the aggregated API server, and the
// AWS plane's clients, built before the broker, receive it only once it exists.
func TestCredentialBrokerInitialization(t *testing.T) {
	cases := []struct {
		name    string
		mode    authz.Mode
		issuers ucp.CredentialBrokerConfig
		auth    string
		status  int
		built   bool
	}{
		{name: "off", mode: authz.ModeOff, issuers: brokerIssuers(true, true), auth: ucp.AuthUCPCredential, status: http.StatusNotFound},
		{name: "off without config", mode: authz.ModeOff, auth: ucp.AuthDefault, status: http.StatusNotFound},
		{name: "dryRun", mode: authz.ModeDryRun, issuers: brokerIssuers(true, true), auth: ucp.AuthUCPCredential, status: http.StatusServiceUnavailable},
		{name: "enforce without issuers", mode: authz.ModeEnforce, issuers: brokerIssuers(false, false), auth: ucp.AuthDefault, status: http.StatusServiceUnavailable},
		// The holder check runs first and rejects a caller with no verified identity.
		{name: "enforce", mode: authz.ModeEnforce, issuers: brokerIssuers(true, true), auth: ucp.AuthUCPCredential, status: http.StatusUnauthorized, built: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := brokerTestOptions(t, tc.mode, tc.issuers, tc.auth)
			options.AWSPlaneIssuer = &ucp.DeferredAWSPlaneIssuer{}
			s := NewService(options)
			require.NoError(t, s.initializeCredentialBroker(t.Context()))
			require.Equal(t, tc.built, s.credentialBroker != nil)

			_, err := options.AWSPlaneIssuer.AWSPlaneToken(t.Context(), credentialbroker.AWSPlaneWork{})
			require.Error(t, err)
			require.Equal(t, !tc.built, errors.Is(err, ucp.ErrAWSPlaneIssuerNotReady))

			aggregation := &http.Server{Handler: http.NotFoundHandler()}
			internal := s.internalServer(aggregation)
			for _, path := range []string{credentialbroker.AWSTokenPath, credentialbroker.AzureTokenPath, credentialbroker.KubernetesTokenPath} {
				require.Equal(t, tc.status, postBroker(internal.Handler, path), path)
				require.Equal(t, http.StatusNotFound, postBroker(aggregation.Handler, path), path)
			}
		})
	}
}

func TestCredentialBrokerConfigFailsStartup(t *testing.T) {
	remote := func(kubeconfig, namespace string) ucp.CredentialBrokerConfig {
		return withKubernetes(brokerIssuers(false, false), &ucp.RemoteTargetIssuerConfig{Kubeconfig: kubeconfig, Namespace: namespace})
	}
	cases := []struct {
		name       string
		broker     ucp.CredentialBrokerConfig
		authMethod string
		namespace  string
	}{
		{name: "missing broker config", authMethod: ucp.AuthUCPCredential},
		{name: "missing AWS issuer config", broker: ucp.CredentialBrokerConfig{Azure: &ucp.CredentialIssuerConfig{}}, authMethod: ucp.AuthUCPCredential},
		{name: "missing Azure issuer config", broker: ucp.CredentialBrokerConfig{AWS: &ucp.CredentialIssuerConfig{}}, authMethod: ucp.AuthUCPCredential},
		{name: "AWS issuer without registered credentials", broker: brokerIssuers(true, false), authMethod: ucp.AuthDefault},
		{name: "Azure issuer without registered credentials", broker: brokerIssuers(false, true)},
		{name: "missing trusted namespace", broker: brokerIssuers(true, true), authMethod: ucp.AuthUCPCredential, namespace: "-"},
		{name: "remote target without kubeconfig", broker: remote("", "radius-deployers"), authMethod: ucp.AuthDefault},
		{name: "remote target without namespace", broker: remote("/etc/radius/target-kubeconfig/kubeconfig", ""), authMethod: ucp.AuthDefault},
		{name: "unreadable remote target kubeconfig", broker: remote("/nonexistent/kubeconfig", "radius-deployers"), authMethod: ucp.AuthDefault},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := brokerTestOptions(t, authz.ModeEnforce, tc.broker, tc.authMethod)
			if tc.namespace == "-" {
				options.Config.Authorization.Namespace = ""
			}
			s := NewService(options)
			s.kubernetesClients = fakeKubernetesClients
			require.Error(t, s.initializeCredentialBroker(t.Context()))
		})
	}
}

// DryRun binds no execution records, so like off it builds no broker and ignores its configuration.
func TestCredentialBrokerIgnoresMissingConfigOutsideEnforceMode(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		s := NewService(brokerTestOptions(t, mode, ucp.CredentialBrokerConfig{}, ucp.AuthDefault))
		require.NoError(t, s.initializeCredentialBroker(t.Context()))
		require.Nil(t, s.credentialBroker)
	}
}

func TestCredentialBrokerKubernetesIssuers(t *testing.T) {
	t.Run("control plane", func(t *testing.T) {
		s := NewService(brokerTestOptions(t, authz.ModeEnforce, withKubernetes(brokerIssuers(false, false), nil), ucp.AuthDefault))
		s.kubernetesClients = fakeKubernetesClients
		options, err := s.credentialBrokerOptions(t.Context())
		require.NoError(t, err)
		require.NotNil(t, options.ControlPlane)
		require.Nil(t, options.RemoteTarget)

		// Kubernetes issuance needs no registered cloud credential.
		require.NoError(t, s.initializeCredentialBroker(t.Context()))
		require.NotNil(t, s.credentialBroker)
		internal := s.internalServer(&http.Server{Handler: http.NotFoundHandler()})
		require.Equal(t, http.StatusUnauthorized, postBroker(internal.Handler, credentialbroker.KubernetesTokenPath))
		require.Equal(t, http.StatusUnauthorized, postBroker(internal.Handler, credentialbroker.AWSTokenPath))
	})
	t.Run("remote target", func(t *testing.T) {
		s := NewService(brokerTestOptions(t, authz.ModeEnforce, withKubernetes(brokerIssuers(false, false),
			&ucp.RemoteTargetIssuerConfig{Kubeconfig: writeTargetKubeconfig(t), Namespace: "radius-deployers"}), ucp.AuthDefault))
		s.kubernetesClients = fakeKubernetesClients
		options, err := s.credentialBrokerOptions(t.Context())
		require.NoError(t, err)
		require.NotNil(t, options.RemoteTarget)
	})
	t.Run("disabled", func(t *testing.T) {
		config := brokerIssuers(true, false)
		config.Kubernetes = &ucp.KubernetesIssuerConfig{Enabled: false}
		s := NewService(brokerTestOptions(t, authz.ModeEnforce, config, ucp.AuthUCPCredential))
		s.kubernetesClients = func() (kubernetesClients, error) {
			t.Fatal("disabled issuer built Kubernetes clients")
			return kubernetesClients{}, nil
		}
		options, err := s.credentialBrokerOptions(t.Context())
		require.NoError(t, err)
		require.Nil(t, options.ControlPlane)
		require.Nil(t, options.RemoteTarget)
		// The broker derives token scope from the record's environment, which lives in the store of
		// the component that owns its type, never UCP's own database.
		require.IsType(t, &dataaccess.Backends{}, options.Database)
		require.Equal(t, s.options.Config.Authorization, options.Authorization)
		// AWS-plane delete-only work is authorized against the owned-output inventory.
		require.NotNil(t, options.Reader)
		require.NotNil(t, options.Inventory)
	})
}

func writeTargetKubeconfig(t *testing.T) string {
	t.Helper()
	caFile, _ := frontendProxyCertificate(t, "target")
	ca, err := os.ReadFile(caFile)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(path, []byte(`apiVersion: v1
kind: Config
clusters:
- name: target
  cluster:
    server: https://target.example:6443
    certificate-authority-data: `+base64.StdEncoding.EncodeToString(ca)+`
users:
- name: broker
  user:
    token: broker-token
contexts:
- name: target
  context:
    cluster: target
    user: broker
current-context: target
`), 0600))
	return path
}

func TestTargetProvisioning(t *testing.T) {
	require.Equal(t, broker.TargetProvisioning{}, targetProvisioning(nil))
	require.Equal(t, broker.TargetProvisioning{
		RecipeClusterRole: "cluster-admin",
		TemplateRules:     []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"a"}, Verbs: []string{"get"}}},
	}, targetProvisioning(&ucp.RemoteTargetProvisioningConfig{
		RecipeClusterRole: "cluster-admin",
		TemplateRules:     []ucp.PolicyRuleConfig{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"a"}, Verbs: []string{"get"}}},
	}))
}

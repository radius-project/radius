//go:build !windows

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	runtime_client "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// holderIssuer presents the holder's verified identity to the in-process
// broker, as the internal listener's authentication would.
type holderIssuer struct{ broker *Broker }

func (h holderIssuer) KubernetesToken(ctx context.Context, grant credentialbroker.Grant) (*credentialbroker.KubernetesToken, error) {
	return h.broker.KubernetesToken(context.WithValue(ctx, testIdentityKey{}, holder), grant)
}

// kubeconfigFixture issues for a remote target read from kubeconfig into namespace,
// which Radius created for the environment with uid.
func kubeconfigFixture(t *testing.T, kubeconfig, namespace, uid string, controlPlane runtime_client.Client, identities TargetIdentities) *brokerFixture {
	t.Helper()
	remote, err := NewRemoteTargetFromKubeconfig(kubeconfig, controlPlane, identities)
	require.NoError(t, err)
	return newFixture(t, fixtureConfig{environment: ownedEnvironment(namespace, uid),
		options: kubernetesOnly(func(o *Options) { o.RemoteTarget = remote })})
}

// consumerFor is the client a consumer builds from f's issued token.
func consumerFor(t *testing.T, f *brokerFixture) kubernetes.Interface {
	t.Helper()
	config, err := credentialbroker.RESTConfig(t.Context(), holderIssuer{f.broker}, f.grant, nil)
	require.NoError(t, err)
	consumer, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	return consumer
}

// startAPIServer starts an envtest API server with RBAC authorization and
// returns its admin configuration.
func startAPIServer(t *testing.T) *rest.Config {
	t.Helper()
	if testing.Short() {
		t.Skip("envtest API server tests are skipped in short mode")
	}
	environment := &envtest.Environment{UseExistingCluster: to.Ptr(false)}
	config, err := environment.Start()
	require.NoError(t, err, "start envtest; set KUBEBUILDER_ASSETS")
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	return config
}

func requireForbidden(t *testing.T, err error) {
	t.Helper()
	require.True(t, apierrors.IsForbidden(err), "want Forbidden, got %v", err)
}

// username is the user the API server authenticates client as.
func username(t *testing.T, client kubernetes.Interface) string {
	t.Helper()
	review, err := client.AuthenticationV1().SelfSubjectReviews().Create(t.Context(), &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	require.NoError(t, err)
	return review.Status.UserInfo.Username
}

// TestRemoteTargetAPIServer runs the broker against a real kube-apiserver as
// the remote target. The broker's kubeconfig holds only the documented target
// prerequisites: it manages template service accounts in radius-deployers, binds
// the radius-template ClusterRole and mints the deployment identities' tokens; the
// issued token carries only the RBAC bound to its identity.
func TestRemoteTargetAPIServer(t *testing.T) {
	admin := startAPIServer(t)
	adminClient, err := kubernetes.NewForConfig(admin)
	require.NoError(t, err)
	ctx := t.Context()

	create := func(_ any, err error) {
		t.Helper()
		require.NoError(t, err)
	}
	for _, name := range []string{"radius-system", testIdentities.Namespace, DefaultTemplateNamespace} {
		create(adminClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}))
	}
	team, err := adminClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	teamUID := string(team.UID)
	for _, account := range []struct{ namespace, name string }{
		{"radius-system", "ucp"},
		{testIdentities.Namespace, testIdentities.RecipeServiceAccount},
	} {
		create(adminClient.CoreV1().ServiceAccounts(account.namespace).Create(ctx,
			&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: account.name}}, metav1.CreateOptions{}))
	}

	// The broker's own target credential: mint the recipe identity's token, manage
	// template service accounts and their bindings, and read namespaces to tell the
	// target from the control plane and owned namespaces from recreated ones.
	broker := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "ucp", Namespace: "radius-system"}
	for namespace, rules := range map[string][]rbacv1.PolicyRule{
		testIdentities.Namespace: {
			{APIGroups: []string{""}, Resources: []string{"serviceaccounts/token"}, Verbs: []string{"create"}, ResourceNames: []string{testIdentities.RecipeServiceAccount}},
			{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, Verbs: []string{"get"}, ResourceNames: []string{testIdentities.RecipeServiceAccount}},
		},
		DefaultTemplateNamespace: {
			{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, Verbs: []string{"get", "list", "create", "delete"}},
			{APIGroups: []string{""}, Resources: []string{"serviceaccounts/token"}, Verbs: []string{"create"}},
		},
	} {
		create(adminClient.RbacV1().Roles(namespace).Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "radius-broker"}, Rules: rules,
		}, metav1.CreateOptions{}))
		create(adminClient.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "radius-broker"}, Subjects: []rbacv1.Subject{broker},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "radius-broker"},
		}, metav1.CreateOptions{}))
	}
	create(adminClient.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "radius-broker-identity"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "create", "update"}},
			{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"rolebindings"}, Verbs: []string{"get", "list", "create", "update", "delete"}},
			{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles"}, Verbs: []string{"get", "bind"}, ResourceNames: []string{TemplateClusterRole}},
		},
	}, metav1.CreateOptions{}))
	create(adminClient.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "radius-broker-identity"}, Subjects: []rbacv1.Subject{broker},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "radius-broker-identity"},
	}, metav1.CreateOptions{}))

	// The operator-installed template ClusterRole manages ConfigMaps; UCP binds it
	// in the environment namespace only.
	create(adminClient.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: TemplateClusterRole},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"create", "get"}}},
	}, metav1.CreateOptions{}))
	create(adminClient.CoreV1().Secrets("radius-system").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "database-secret"}, StringData: map[string]string{"password": "control-plane"},
	}, metav1.CreateOptions{}))

	brokerToken, err := adminClient.CoreV1().ServiceAccounts("radius-system").CreateToken(ctx, "ucp",
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: to.Ptr(int64(3600))}}, metav1.CreateOptions{})
	require.NoError(t, err)
	brokerCredential := brokerToken.Status.Token
	server := rest.CopyConfig(admin)
	serverURL, _, err := rest.DefaultServerUrlFor(server)
	require.NoError(t, err)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"target": {Server: serverURL.String(), CertificateAuthorityData: admin.CAData}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"broker": {Token: brokerCredential}},
		Contexts:       map[string]*clientcmdapi.Context{"target": {Cluster: "target", AuthInfo: "broker"}},
		CurrentContext: "target",
	}, kubeconfig))
	t.Setenv(kubeutil.TargetKubeconfigEnvVar, kubeconfig)

	brokerConfig, err := kubeutil.NewClientConfigForTargetCluster(kubeconfig)
	require.NoError(t, err)
	brokerClient, err := kubernetes.NewForConfig(brokerConfig)
	require.NoError(t, err)
	t.Run("the broker credential can only mint deployment identity tokens", func(t *testing.T) {
		_, err := brokerClient.CoreV1().Secrets("radius-system").List(ctx, metav1.ListOptions{})
		requireForbidden(t, err)
		_, err = brokerClient.CoreV1().ConfigMaps("team").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "broker"}}, metav1.CreateOptions{})
		requireForbidden(t, err)
		_, err = brokerClient.CoreV1().ServiceAccounts("radius-system").CreateToken(ctx, "ucp", &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		requireForbidden(t, err)
	})

	t.Run("issues a token that carries only its identity's RBAC", func(t *testing.T) {
		f := kubeconfigFixture(t, kubeconfig, "team", teamUID, clusterWithKubeSystem(controlPlaneUID, nil), testIdentities)
		token, err := f.broker.KubernetesToken(f.ctx, f.grant)
		require.NoError(t, err)
		require.Equal(t, serverURL.String(), token.Endpoint.Server)
		require.Equal(t, admin.CAData, token.Endpoint.CertificateAuthorityData)
		require.WithinDuration(t, time.Now().Add(DefaultMaxKubernetesDuration), token.ExpirationTimestamp, 5*time.Minute)
		encoded, err := json.Marshal(token)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), brokerCredential, "the broker's kubeconfig credential must never reach a consumer")
		kubeconfigBytes, err := os.ReadFile(kubeconfig)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), string(kubeconfigBytes))

		consumer := consumerFor(t, f)
		_, err = consumer.CoreV1().ConfigMaps("team").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "deployed"}}, metav1.CreateOptions{})
		require.NoError(t, err)

		require.Equal(t, "system:serviceaccount:radius-deployers:"+TemplateServiceAccountName(environmentID), username(t, consumer))

		_, err = consumer.CoreV1().Secrets("radius-system").Get(ctx, "database-secret", metav1.GetOptions{})
		requireForbidden(t, err)
		_, err = consumer.CoreV1().ConfigMaps("radius-system").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "escape"}}, metav1.CreateOptions{})
		requireForbidden(t, err)
		_, err = consumer.CoreV1().ServiceAccounts(testIdentities.Namespace).CreateToken(ctx, testIdentities.RecipeServiceAccount,
			&authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		requireForbidden(t, err)

		f.revoke(t)
		_, err = f.broker.KubernetesToken(f.ctx, f.grant)
		denialCode(t, err, v1.CodeExecutionRecordNotActive)
		// Revocation stops new tokens; an issued token works until it expires.
		_, err = consumer.CoreV1().ConfigMaps("team").Get(ctx, "deployed", metav1.GetOptions{})
		require.NoError(t, err)
	})

	t.Run("denies a kubeconfig that aliases the control-plane cluster", func(t *testing.T) {
		// The control plane reads the same apiserver through its own admin
		// credential: a different address or user, the same cluster.
		controlPlane, err := kubeutil.NewRuntimeClient(admin)
		require.NoError(t, err)
		f := kubeconfigFixture(t, kubeconfig, "team", teamUID, controlPlane, testIdentities)
		_, err = f.broker.KubernetesToken(f.ctx, f.grant)
		denialCode(t, err, v1.CodeCredentialIssuanceDenied)
		require.ErrorContains(t, err, "control-plane cluster")
	})
}

/*
Copyright 2023 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/corerp/backend/deployment"
	"github.com/radius-project/radius/pkg/corerp/renderers"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/config"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/test/k8sutil"
)

const testTargetKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: target
  cluster:
    server: https://target.example:6443
    insecure-skip-tls-verify: true
contexts:
- name: target
  context:
    cluster: target
    user: target
current-context: target
users:
- name: target
  user:
    token: fake-token
`

func Test_deploymentTargetClients_NoEnvVar_ReturnsControlPlane(t *testing.T) {
	// Ensure the env var is unset for this test.
	t.Setenv(kubeutil.TargetKubeconfigEnvVar, "")

	w := &AsyncWorker{}
	controlPlane := &kubeutil.Clients{}

	got, err := w.deploymentTargetClients(t.Context(), controlPlane)
	require.NoError(t, err)
	require.Same(t, controlPlane, got, "with no target kubeconfig the control-plane clients must be returned unchanged")
}

func Test_deploymentTargetClients_ValidKubeconfig_ReturnsTargetClients(t *testing.T) {
	dir := t.TempDir()
	kubeconfigPath := filepath.Join(dir, "target.kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfigPath, []byte(testTargetKubeconfig), 0600))
	t.Setenv(kubeutil.TargetKubeconfigEnvVar, kubeconfigPath)

	w := &AsyncWorker{}
	controlPlane := &kubeutil.Clients{}

	got, err := w.deploymentTargetClients(t.Context(), controlPlane)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotSame(t, controlPlane, got, "with a target kubeconfig set, distinct target clients must be returned")
}

func Test_deploymentTargetClients_UnreadableKubeconfig_ReturnsError(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "does-not-exist.kubeconfig")
	t.Setenv(kubeutil.TargetKubeconfigEnvVar, missingPath)

	w := &AsyncWorker{}

	_, err := w.deploymentTargetClients(t.Context(), &kubeutil.Clients{})
	require.Error(t, err)
	require.Contains(t, err.Error(), kubeutil.TargetKubeconfigEnvVar)
	require.Contains(t, err.Error(), missingPath)
}

func newDataAccessTestWorker(t *testing.T, ucp config.UCPOptions, authorization authz.Options) *AsyncWorker {
	t.Helper()
	return NewAsyncWorker(hostoptions.HostOptions{Config: &hostoptions.ProviderConfig{
		DatabaseProvider: databaseprovider.Options{Provider: databaseprovider.TypeInMemory},
		QueueProvider:    queueprovider.QueueProviderOptions{Provider: queueprovider.TypeInmemory, Name: "applications-rp"},
		UCP:              ucp,
		Authorization:    authorization,
	}}, nil)
}

func Test_init_DataAccessResolver(t *testing.T) {
	tokens := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokens, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokens, "ucp", "token"), []byte("token"), 0o600))
	external := authz.Options{Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, Namespace: "radius-system", TokenDirectory: tokens}
	direct := config.UCPOptions{Kind: config.UCPConnectionKindKubernetes, DataAccessEndpoint: "http://ucp.radius-system.svc:9444"}

	t.Run("off keeps the direct store", func(t *testing.T) {
		w := newDataAccessTestWorker(t, config.UCPOptions{Kind: config.UCPConnectionKindKubernetes}, authz.Options{})
		require.NoError(t, w.init(t.Context()))
		require.Equal(t, authz.ModeOff, w.dataAccess.Mode)
		require.Nil(t, w.dataAccess.Client)
		require.Same(t, w.DatabaseClient, w.dataAccess.Direct)
		require.Nil(t, w.Service.Options.DataAccess)
	})

	t.Run("enforce binds the data-access client and never opens the provider database", func(t *testing.T) {
		w := newDataAccessTestWorker(t, direct, external)
		// Unreachable: opening it would fail init.
		w.options.Config.DatabaseProvider = databaseprovider.Options{Provider: databaseprovider.TypePostgreSQL, PostgreSQL: databaseprovider.PostgreSQLOptions{URL: "postgres://applications_rp@127.0.0.1:1/applications_rp?connect_timeout=1"}}
		require.NoError(t, w.init(t.Context()))
		require.Equal(t, authz.ModeEnforce, w.dataAccess.Mode)
		require.NotNil(t, w.dataAccess.Client)
		// Queue messages are claimed through the same client.
		require.Same(t, w.dataAccess.Client, w.Service.Options.DataAccess)
		err := w.Service.DatabaseClient.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: "/planes/radius/local/resourceGroups/g/providers/Applications.Core/containers/c"}})
		var denied *authz.DeniedError
		require.ErrorAs(t, err, &denied, "writes without a held operation are denied, not sent to PostgreSQL")
		// The worker still consumes its own queue; producers go through UCP enqueue.
		require.NotNil(t, w.Service.QueueClient)
	})

	t.Run("enforce without a data-access endpoint fails startup", func(t *testing.T) {
		w := newDataAccessTestWorker(t, config.UCPOptions{Kind: config.UCPConnectionKindKubernetes}, external)
		require.ErrorContains(t, w.init(t.Context()), ".ucp.dataAccessEndpoint is required")
	})

	t.Run("dryRun keeps the direct store without a client", func(t *testing.T) {
		dryRun := external
		dryRun.Mode, dryRun.TokenDirectory = authz.ModeDryRun, t.TempDir()
		w := newDataAccessTestWorker(t, direct, dryRun)
		require.NoError(t, w.init(t.Context()))
		require.Equal(t, authz.ModeDryRun, w.dataAccess.Mode)
		require.Nil(t, w.dataAccess.Client)
		require.Same(t, w.DatabaseClient, w.dataAccess.Direct)
		require.Nil(t, w.Service.Options.DataAccess)
	})
}

type recordingKubernetesIssuer struct {
	grants []credentialbroker.Grant
}

func (r *recordingKubernetesIssuer) KubernetesToken(_ context.Context, grant credentialbroker.Grant) (*credentialbroker.KubernetesToken, error) {
	r.grants = append(r.grants, grant)
	return &credentialbroker.KubernetesToken{Token: "brokered", ExpirationTimestamp: time.Now().Add(time.Hour), Namespace: "env"}, nil
}

func TestBrokeredDeploymentProcessor(t *testing.T) {
	// A mounted target kubeconfig must never be read in enforce mode.
	path := filepath.Join(t.TempDir(), "target.kubeconfig")
	require.NoError(t, os.WriteFile(path, []byte(testTargetKubeconfig), 0600))
	t.Setenv(kubeutil.TargetKubeconfigEnvVar, path)
	inCluster := &rest.Config{Host: "https://kubernetes.default.svc", BearerToken: "provider-sa"}
	id := resources.MustParse("/planes/radius/local/resourceGroups/g/providers/Applications.Core/containers/c")
	op := dataaccess.Operation{
		Envelope: execution.Envelope{RecordID: "r-1", OperationID: "op-1"},
		Attempt:  execution.Attempt{ID: "a-1", Generation: 1},
		Work:     execution.RoutedWork{ResourceID: id.String(), Action: "PUT"},
	}

	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			issuer := &recordingKubernetesIssuer{}
			var built []*rest.Config
			build := func(config *rest.Config) (deployment.DeploymentProcessor, error) {
				built = append(built, config)
				return deployment.NewFailedDeploymentProcessor(errors.New("built")), nil
			}
			dp := brokeredDeploymentProcessor(mode, issuer, inCluster, build)

			// Without a held operation no target clients are built and nothing is deployed.
			_, err := dp.Deploy(t.Context(), id, renderers.RendererOutput{})
			require.ErrorContains(t, err, "requires an operation grant")
			require.Empty(t, built)
			require.Empty(t, issuer.grants)

			held := dataaccess.WithOperation(t.Context(), op)
			_, err = dp.Deploy(held, id, renderers.RendererOutput{})
			require.ErrorContains(t, err, "built")
			require.Len(t, built, 1)
			require.Equal(t, inCluster.Host, built[0].Host)
			require.Empty(t, built[0].BearerToken, "the provider's own credentials must be removed")
			require.Equal(t, []credentialbroker.Grant{credentialbroker.NewGrant(op.Envelope, op.Attempt, op.Work)}, issuer.grants)

			_, err = brokeredDeploymentProcessor(mode, nil, inCluster, build).Deploy(held, id, renderers.RendererOutput{})
			require.ErrorContains(t, err, "requires the credential broker")
		})
	}
}

func TestGatewayDiscoveryClient(t *testing.T) {
	inCluster := &rest.Config{Host: "https://kubernetes.default.svc"}
	controlPlane := k8sutil.NewFakeKubeClient(nil)

	require.Equal(t, controlPlane, gatewayDiscoveryClient(rest.AnonymousClientConfig(inCluster), inCluster, controlPlane),
		"an in-cluster target reads the gateway with the control-plane client")
	require.Nil(t, gatewayDiscoveryClient(&rest.Config{Host: "https://target.example:6443"}, inCluster, controlPlane),
		"a remote target's gateway is not read from the control-plane cluster")
	require.Nil(t, gatewayDiscoveryClient(nil, inCluster, controlPlane))
}

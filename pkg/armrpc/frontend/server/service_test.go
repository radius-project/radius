/*
Copyright 2026 The Radius Authors.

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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	manager "github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/armrpc/hostoptions"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/ucp/config"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

func TestServiceInitProtectedModesHoldNoBackend(t *testing.T) {
	tokens := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokens, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokens, "ucp", "token"), []byte("token"), 0o600))
	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			s := &Service{Options: hostoptions.HostOptions{K8sConfig: &rest.Config{Host: "http://127.0.0.1:1"}, Config: &hostoptions.ProviderConfig{
				// Unreachable: opening either backend would fail Init.
				DatabaseProvider: databaseprovider.Options{Provider: databaseprovider.TypePostgreSQL, PostgreSQL: databaseprovider.PostgreSQLOptions{URL: "postgres://applications_rp@127.0.0.1:1/applications_rp?connect_timeout=1"}},
				QueueProvider:    queueprovider.QueueProviderOptions{Provider: queueprovider.TypeAPIServer, Name: "applications-rp", APIServer: queueprovider.APIServerOptions{Context: "missing", Namespace: "radius-system"}},
				Server:           &hostoptions.ServerOptions{},
				UCP:              config.UCPOptions{Kind: config.UCPConnectionKindKubernetes, DataAccessEndpoint: "http://ucp.radius-system.svc:9444"},
				Authorization:    authz.Options{Mode: mode, TLSProvider: authz.TLSProviderExternal, Namespace: "radius-system", TokenDirectory: tokens},
			}}}
			require.NoError(t, s.Init(t.Context()))
			store, err := s.DatabaseProvider.GetClient(t.Context())
			require.NoError(t, err)
			const target = "/planes/radius/local/resourceGroups/g/providers/Applications.Core/containers/c"
			err = store.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: target}})
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied)
			require.Equal(t, v1.CodeOperationNotAssigned, denied.Code)

			id, err := resources.ParseResource(target)
			require.NoError(t, err)
			// The legacy producer path is denied: providers enqueue only through UCP.
			require.Error(t, s.OperationStatusManager.QueueAsyncOperation(t.Context(), &v1.ARMRequestContext{ResourceID: id}, manager.QueueOperationOptions{}))
		})
	}
}

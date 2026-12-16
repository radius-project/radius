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

package dynamicrp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	ucpconfig "github.com/radius-project/radius/pkg/ucp/config"
	"github.com/stretchr/testify/require"
)

func Test_initProviderBackends(t *testing.T) {
	tokens := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokens, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokens, "ucp", mtls.TokenFile), []byte("token"), 0o600))
	target := &database.Object{Metadata: database.Metadata{ID: "/planes/radius/local/resourceGroups/g/providers/Applications.Datastores/redisCaches/c"}, Data: map[string]any{}}
	config := func(mode authz.Mode, db databaseprovider.Options) *Options {
		return &Options{Config: &Config{
			Database:      db,
			Queue:         queueprovider.QueueProviderOptions{Provider: queueprovider.TypeInmemory, Name: "dynamic-rp"},
			UCP:           ucpconfig.UCPOptions{Kind: ucpconfig.UCPConnectionKindKubernetes, DataAccessEndpoint: "http://ucp.radius-system:9444"},
			Authorization: authz.Options{Mode: mode, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokens, Namespace: "radius-system"},
		}}
	}

	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode)+" uses the configured database and queue", func(t *testing.T) {
			backends := config(mode, databaseprovider.Options{Provider: databaseprovider.TypeInMemory})
			producer, err := initProviderBackends(t.Context(), backends)
			require.NoError(t, err)
			require.Nil(t, backends.DataAccess)
			require.Nil(t, backends.DataAccessClient)
			store, err := backends.DatabaseProvider.GetClient(t.Context())
			require.NoError(t, err)
			require.NoError(t, store.Save(t.Context(), target))
			require.NoError(t, producer.Enqueue(t.Context(), queue.NewMessage("m")))
		})
	}

	t.Run("enforce holds no database and cannot enqueue", func(t *testing.T) {
		// Unreachable: opening it would fail.
		backends := config(authz.ModeEnforce, databaseprovider.Options{Provider: databaseprovider.TypePostgreSQL,
			PostgreSQL: databaseprovider.PostgreSQLOptions{URL: "postgres://dynamic_rp@127.0.0.1:1/dynamic_rp?connect_timeout=1"}})
		producer, err := initProviderBackends(t.Context(), backends)
		require.NoError(t, err)
		require.NotNil(t, backends.DataAccessClient)
		require.Same(t, backends.DataAccessClient, backends.DataAccess.Client)
		require.Nil(t, backends.DataAccess.Direct)
		store, err := backends.DatabaseProvider.GetClient(t.Context())
		require.NoError(t, err)
		var denied *authz.DeniedError
		require.ErrorAs(t, store.Save(t.Context(), target), &denied)
		require.ErrorIs(t, producer.Enqueue(t.Context(), queue.NewMessage("m")), ucpconfig.ErrProviderEnqueue)

		// A component that cannot reach UCP data access fails startup rather than writing directly.
		backends.Config.UCP.DataAccessEndpoint = ""
		_, err = initProviderBackends(t.Context(), &Options{Config: &Config{UCP: backends.Config.UCP, Authorization: backends.Config.Authorization}})
		require.ErrorContains(t, err, ".ucp.dataAccessEndpoint is required")
	})
}

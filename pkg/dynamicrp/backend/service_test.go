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

package backend

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/kubernetesclient/kubernetesclientprovider"
	"github.com/radius-project/radius/pkg/components/queue/queueprovider"
	"github.com/radius-project/radius/pkg/dynamicrp"
	"github.com/radius-project/radius/pkg/recipes/driver"
	"github.com/radius-project/radius/pkg/sdk"
	ucpconfig "github.com/radius-project/radius/pkg/ucp/config"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type storer interface {
	Store(ctx context.Context) (database.Client, error)
}

var widget = &database.Object{Metadata: database.Metadata{ID: "/planes/radius/local/resourceGroups/g/providers/Contoso.Example/widgets/w"}, Data: map[string]any{}}

// newWorker initializes a worker and returns it with the store its widget PUT controller resolves.
func newWorker(t *testing.T, store database.Client, client *dataaccess.Client, resolver *dataaccess.Resolver) (*Service, database.Client, error) {
	t.Helper()
	kube := kubernetesclientprovider.FromConfig(nil)
	kube.SetRuntimeClient(fake.NewClientBuilder().Build())
	ucp, err := sdk.NewDirectConnection("http://localhost:9000")
	require.NoError(t, err)
	options := &dynamicrp.Options{
		Config:             &dynamicrp.Config{},
		DatabaseProvider:   databaseprovider.FromClient(store),
		QueueProvider:      queueprovider.New(queueprovider.QueueProviderOptions{Provider: queueprovider.TypeInmemory, Name: "dynamic-rp"}),
		StatusManager:      statusmanager.New(store, ucpconfig.NewProviderProducerQueue(), "local"),
		KubernetesProvider: kube,
		UCP:                ucp,
		DataAccess:         resolver,
		DataAccessClient:   client,
	}
	options.Recipes.Drivers = map[string]func(*dynamicrp.Options) (driver.Driver, error){}
	w := NewService(options)
	require.NoError(t, w.initialize(t.Context()))
	controller, err := w.Service.Controllers().Get(v1.OperationType{Type: "Contoso.Example/widgets", Method: v1.OperationPut})
	require.NoError(t, err)
	resolved, err := controller.(storer).Store(t.Context())
	return w, resolved, err
}

func TestWorkerBindsEveryWriteToUCPOutsideOffMode(t *testing.T) {
	tokens := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokens, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokens, "ucp", mtls.TokenFile), []byte("token"), 0o600))
	// The address is never dialed: every write without a held operation is refused locally.
	client, err := dataaccess.NewClient("http://ucp.radius-system:9444", authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokens, Namespace: "radius-system",
	})
	require.NoError(t, err)
	store := dataaccess.NewComponentStore(client)
	w, _, err := newWorker(t, store, client, &dataaccess.Resolver{Mode: authz.ModeEnforce, Client: client})

	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied, "a controller without a held operation has no store")
	require.Same(t, client, w.Service.Options.DataAccess, "bound messages claim, update and complete through UCP")
	require.Same(t, store, w.Service.DatabaseClient, "the worker holds the component store, not a database")
	require.ErrorAs(t, w.Service.DatabaseClient.Save(t.Context(), widget), &denied, "a worker write without a held operation is refused")
}

func TestWorkerKeepsTheDatabaseInOffMode(t *testing.T) {
	store := inmemory.NewClient()
	w, resolved, err := newWorker(t, store, nil, nil)
	require.NoError(t, err)
	require.Nil(t, w.Service.Options.DataAccess)
	require.Same(t, store, w.Service.DatabaseClient)
	require.NoError(t, resolved.Save(t.Context(), widget))
}

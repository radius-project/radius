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

package ucp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	dynamiccontroller "github.com/radius-project/radius/pkg/dynamicrp/backend/controller"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	internaldataaccess "github.com/radius-project/radius/pkg/ucp/internal/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
	"github.com/stretchr/testify/require"
)

const (
	dynamicContainer = "/planes/radius/local/resourceGroups/g/providers/Radius.Compute/containers/c"
	otherContainer   = "/planes/radius/local/resourceGroups/g/providers/Radius.Compute/containers/other"
	listedWidget     = "/planes/radius/local/resourceGroups/g/providers/Contoso.Example/widgets/w"
	unlistedWidget   = "/planes/radius/local/resourceGroups/g/providers/Contoso.Unlisted/widgets/w"
)

// dynamicRPDataAccess is UCP's data-access server, built from the chart ownership table, behind a
// transport that maps each bearer token to the component that presented it.
type dynamicRPDataAccess struct {
	db     database.Client
	store  *execution.Store
	server *httptest.Server
	now    time.Time
}

func newDynamicRPDataAccess(t *testing.T) *dynamicRPDataAccess {
	t.Helper()
	config, err := LoadConfig([]byte(chartComponentOwners + `    - component: "dynamic-rp.radius-system.svc"
      resourceTypes:
        - Contoso.Example/widgets
`))
	require.NoError(t, err)
	router, err := NewComponentRouter(config)
	require.NoError(t, err)
	catalog, err := NewComponentCatalog(config)
	require.NoError(t, err)

	f := &dynamicRPDataAccess{db: inmemory.NewClient(), now: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)}
	clock := func() time.Time { return f.now }
	f.store = execution.NewStore(inmemory.NewClient(), clock)
	identity, err := internaldataaccess.NewContextIdentity("radius-system")
	require.NoError(t, err)
	mutations, err := internaldataaccess.NewService(internaldataaccess.Options{
		Database: f.db, Reader: f.store.Reader, Inventory: f.store, Identity: identity,
		Catalog: catalog, Location: "local", Now: clock,
	})
	require.NoError(t, err)
	authority, err := execution.NewDependencyReadAuthority(execution.DependencyReadOptions{
		Store: f.store, Identity: identity, Router: router, Dependencies: dependency.NewResolver(),
		Now: clock, ComponentMode: authz.ModeEnforce,
	})
	require.NoError(t, err)
	reads, err := internaldataaccess.NewResourceReader(f.db, authority)
	require.NoError(t, err)
	handler, err := internaldataaccess.NewHandler(mutations, reads, identity)
	require.NoError(t, err)
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		component := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		ctx := authz.WithIdentity(r.Context(), authz.Identity{Component: component, Namespace: "radius-system"})
		handler.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(f.server.Close)
	return f
}

// resolver returns the record-bound store resolver a component builds at startup.
func (f *dynamicRPDataAccess) resolver(t *testing.T, component string) *dataaccess.Resolver {
	t.Helper()
	tokens := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tokens, "ucp"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tokens, "ucp", mtls.TokenFile), []byte(component), 0o600))
	client, err := dataaccess.NewClient(f.server.URL, authz.Options{
		Mode: authz.ModeEnforce, TLSProvider: authz.TLSProviderExternal, TokenDirectory: tokens, Namespace: "radius-system",
	})
	require.NoError(t, err)
	return &dataaccess.Resolver{Mode: authz.ModeEnforce, Client: client}
}

// assign creates an approved record and an operation for target that dynamic-rp has claimed.
func (f *dynamicRPDataAccess) assign(t *testing.T, method, target string) dataaccess.Operation {
	t.Helper()
	resourceType := strings.SplitN(strings.SplitN(target, "/providers/", 2)[1], "/", 3)
	action := resourceType[0] + "/" + resourceType[1] + "/write"
	if method == http.MethodDelete {
		action = resourceType[0] + "/" + resourceType[1] + "/delete"
	}
	work := model.RoutedWork{ResourceID: target, Action: action, Input: model.Input{
		Method: method, Path: target, APIVersion: "2025-08-01-preview", Body: []byte(`{"properties":{}}`),
	}}
	record, etag, err := f.store.CreateRecord(t.Context(), model.Approval{
		Subject: "fixture-user", Submitter: "bicep-de.radius-system.svc",
		Application: "/app", Environment: "/env", TemplateDigest: "sha256:fixture",
		Actions: []string{action}, Targets: []string{target},
		Bounds: []model.ActionTarget{{Action: action, Target: target}}, Routes: []model.ActionTarget{{Action: action, Target: target}},
	}, f.now.Add(time.Hour))
	require.NoError(t, err)
	approval, err := model.BindInput(strings.ToLower(target), action, "dynamic-rp.radius-system.svc", work.Input)
	require.NoError(t, err)
	op, _, err := f.store.CreateOperation(t.Context(), record.ID, etag, approval)
	require.NoError(t, err)
	claim, err := f.store.ClaimOperation(t.Context(), op.Envelope(), "dynamic-rp.radius-system.svc", work, time.Minute)
	require.NoError(t, err)
	return dataaccess.Operation{Envelope: op.Envelope(), Attempt: claim.Attempt(), Work: work}
}

func (f *dynamicRPDataAccess) seed(t *testing.T, id string) *database.Object {
	t.Helper()
	obj := &database.Object{Metadata: database.Metadata{ID: id}, Data: map[string]any{"name": "seeded"}}
	require.NoError(t, f.db.Save(t.Context(), obj))
	return obj
}

func (f *dynamicRPDataAccess) requireUnchanged(t *testing.T, seeded *database.Object) {
	t.Helper()
	stored, err := f.db.Get(t.Context(), seeded.ID)
	require.NoError(t, err)
	require.Equal(t, seeded.ETag, stored.ETag)
	require.Equal(t, map[string]any{"name": "seeded"}, stored.Data)
}

func requireDenied(t *testing.T, err error, code string) {
	t.Helper()
	var remote *dataaccess.RemoteError
	require.True(t, errors.As(err, &remote), "want a UCP denial, got %v", err)
	require.Equal(t, code, remote.Details.Code)
}

func deleteThroughDynamicRP(t *testing.T, resolver *dataaccess.Resolver, op dataaccess.Operation, target string) error {
	t.Helper()
	controller, err := dynamiccontroller.NewInertDeleteController(ctrl.Options{DatabaseClient: failingDatabase{}, DataAccess: resolver})
	require.NoError(t, err)
	_, err = controller.Run(dataaccess.WithOperation(t.Context(), op), &ctrl.Request{ResourceID: target})
	return err
}

// failingDatabase is the direct store dynamic-rp must never use in enforce mode.
type failingDatabase struct{ database.Client }

func Test_DynamicRPDataAccess_AssignedWritesSucceed(t *testing.T) {
	t.Parallel()
	f := newDynamicRPDataAccess(t)
	resolver := f.resolver(t, "dynamic-rp")

	// A release dynamic type and an operator-listed custom type are both owned by dynamic-rp.
	for _, target := range []string{dynamicContainer, listedWidget} {
		seeded := f.seed(t, target)
		op := f.assign(t, http.MethodPut, target)
		store, err := resolver.Store(dataaccess.WithOperation(t.Context(), op))
		require.NoError(t, err)

		read, err := store.Get(t.Context(), target)
		require.NoError(t, err, target)
		require.Equal(t, seeded.ETag, read.ETag)
		require.Error(t, store.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: target}, Data: map[string]any{"name": "x"}}),
			"an unconditional upsert is rejected")
		require.NoError(t, store.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: target}, Data: map[string]any{"name": "updated"}},
			database.WithETag(read.ETag)), target)
		stored, err := f.db.Get(t.Context(), target)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"name": "updated"}, stored.Data)

		f.seed(t, target)
		require.NoError(t, deleteThroughDynamicRP(t, resolver, f.assign(t, http.MethodDelete, target), target), target)
		_, err = f.db.Get(t.Context(), target)
		require.ErrorIs(t, err, &database.ErrNotFound{})
	}
}

func Test_DynamicRPDataAccess_RogueAndUnassignedWritesDenied(t *testing.T) {
	t.Parallel()

	t.Run("rogue component holding dynamic-rp's operation", func(t *testing.T) {
		t.Parallel()
		f := newDynamicRPDataAccess(t)
		seeded := f.seed(t, dynamicContainer)
		rogue := f.resolver(t, "applications-rp")
		requireDenied(t, deleteThroughDynamicRP(t, rogue, f.assign(t, http.MethodDelete, dynamicContainer), dynamicContainer), "OperationNotAssigned")
		store, err := rogue.Store(dataaccess.WithOperation(t.Context(), f.assign(t, http.MethodPut, dynamicContainer)))
		require.NoError(t, err)
		requireDenied(t, store.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: dynamicContainer}, Data: map[string]any{"name": "rogue"}},
			database.WithETag(seeded.ETag)), "OperationNotAssigned")
		f.requireUnchanged(t, seeded)
	})

	t.Run("target outside the assigned operation", func(t *testing.T) {
		t.Parallel()
		f := newDynamicRPDataAccess(t)
		seeded := f.seed(t, otherContainer)
		resolver := f.resolver(t, "dynamic-rp")
		err := deleteThroughDynamicRP(t, resolver, f.assign(t, http.MethodDelete, dynamicContainer), otherContainer)
		require.Error(t, err)
		requireDenied(t, err, "GrantScopeExceeded")
		f.requireUnchanged(t, seeded)
	})

	t.Run("custom type the ownership table does not list", func(t *testing.T) {
		t.Parallel()
		f := newDynamicRPDataAccess(t)
		seeded := f.seed(t, unlistedWidget)
		resolver := f.resolver(t, "dynamic-rp")
		requireDenied(t, deleteThroughDynamicRP(t, resolver, f.assign(t, http.MethodDelete, unlistedWidget), unlistedWidget), "GrantScopeExceeded")
		f.requireUnchanged(t, seeded)
	})

	t.Run("no held operation", func(t *testing.T) {
		t.Parallel()
		f := newDynamicRPDataAccess(t)
		seeded := f.seed(t, dynamicContainer)
		controller, err := dynamiccontroller.NewInertDeleteController(ctrl.Options{DatabaseClient: failingDatabase{}, DataAccess: f.resolver(t, "dynamic-rp")})
		require.NoError(t, err)
		_, err = controller.Run(t.Context(), &ctrl.Request{ResourceID: dynamicContainer})
		var denied *authz.DeniedError
		require.ErrorAs(t, err, &denied)
		f.requireUnchanged(t, seeded)
	})
}

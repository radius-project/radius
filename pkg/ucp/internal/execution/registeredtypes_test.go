// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/stretchr/testify/require"
)

const widgetsProvider = "/planes/radius/local/providers/System.Resources/resourceProviders/Contoso.Example"

func saveRecord(t *testing.T, db database.Client, id string, data any) {
	t.Helper()
	require.NoError(t, db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: id}, Data: data}))
}

// registerType saves the records `rad resource-type create` leaves for typeName under provider.
func registerType(t *testing.T, db database.Client, provider string, typeName string, address *string) {
	t.Helper()
	saveRecord(t, db, provider+"/resourceTypes/"+typeName, &datamodel.ResourceType{
		BaseResource: datamodelBase(provider+"/resourceTypes/"+typeName, typeName),
	})
	saveRecord(t, db, provider+"/locations/global", &datamodel.Location{
		BaseResource: datamodelBase(provider+"/locations/global", "global"),
		Properties: datamodel.LocationProperties{
			Address:       address,
			ResourceTypes: map[string]datamodel.LocationResourceTypeConfiguration{typeName: {}},
		},
	})
}

func newRegistrationDB(t *testing.T, planes ...string) database.Client {
	t.Helper()
	db := inmemory.NewClient()
	for _, plane := range planes {
		saveRecord(t, db, plane, &datamodel.RadiusPlane{BaseResource: datamodelBase(plane, "plane")})
	}
	return db
}

func TestRegisteredTypes_RegisteredType(t *testing.T) {
	t.Parallel()

	t.Run("a registered type resolves with its registered casing", func(t *testing.T) {
		t.Parallel()
		db := newRegistrationDB(t, "/planes/radius/local")
		registerType(t, db, widgetsProvider, "widgets", nil)
		lookup, err := NewRegisteredTypes(db, time.Now)
		require.NoError(t, err)

		for _, query := range []string{"Contoso.Example/widgets", "contoso.example/WIDGETS"} {
			got, err := lookup.RegisteredType(t.Context(), query)
			require.NoError(t, err)
			require.Equal(t, "Contoso.Example/widgets", got, query)
		}
		registered, err := lookup.RegisteredNamespace(t.Context(), "contoso.example")
		require.NoError(t, err)
		require.True(t, registered)
	})

	t.Run("unregistered and malformed types fail closed", func(t *testing.T) {
		t.Parallel()
		db := newRegistrationDB(t, "/planes/radius/local")
		registerType(t, db, widgetsProvider, "widgets", nil)
		lookup, err := NewRegisteredTypes(db, time.Now)
		require.NoError(t, err)

		for _, query := range []string{"Contoso.Example/gadgets", "Other.Example/widgets", "Contoso.Example/widgets/parts", "Contoso.Example", "/widgets", ""} {
			got, err := lookup.RegisteredType(t.Context(), query)
			require.NoError(t, err)
			require.Empty(t, got, query)
		}
		registered, err := lookup.RegisteredNamespace(t.Context(), "Other.Example")
		require.NoError(t, err)
		require.False(t, registered)
	})

	t.Run("a location entry without a type record is not registered", func(t *testing.T) {
		t.Parallel()
		db := newRegistrationDB(t, "/planes/radius/local")
		saveRecord(t, db, widgetsProvider+"/locations/global", &datamodel.Location{
			BaseResource: datamodelBase(widgetsProvider+"/locations/global", "global"),
			Properties:   datamodel.LocationProperties{ResourceTypes: map[string]datamodel.LocationResourceTypeConfiguration{"widgets": {}}},
		})
		lookup, err := NewRegisteredTypes(db, time.Now)
		require.NoError(t, err)

		got, err := lookup.RegisteredType(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("a type record the location does not list is not registered", func(t *testing.T) {
		t.Parallel()
		db := newRegistrationDB(t, "/planes/radius/local")
		registerType(t, db, widgetsProvider, "gadgets", nil)
		saveRecord(t, db, widgetsProvider+"/resourceTypes/widgets", &datamodel.ResourceType{
			BaseResource: datamodelBase(widgetsProvider+"/resourceTypes/widgets", "widgets"),
		})
		lookup, err := NewRegisteredTypes(db, time.Now)
		require.NoError(t, err)

		got, err := lookup.RegisteredType(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("an explicit provider address in any plane fails closed", func(t *testing.T) {
		t.Parallel()
		db := newRegistrationDB(t, "/planes/radius/local", "/planes/radius/other")
		registerType(t, db, widgetsProvider, "widgets", nil)
		registerType(t, db, "/planes/radius/other/providers/System.Resources/resourceProviders/Contoso.Example", "widgets", new("http://elsewhere:8080"))
		lookup, err := NewRegisteredTypes(db, time.Now)
		require.NoError(t, err)

		got, err := lookup.RegisteredType(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Empty(t, got)
		registered, err := lookup.RegisteredNamespace(t.Context(), "Contoso.Example")
		require.NoError(t, err)
		require.False(t, registered)
	})

	t.Run("a registration is cached for the TTL and a miss is never cached", func(t *testing.T) {
		t.Parallel()
		db := newRegistrationDB(t, "/planes/radius/local")
		now := time.Unix(1000, 0)
		lookup, err := NewRegisteredTypes(db, func() time.Time { return now })
		require.NoError(t, err)

		got, err := lookup.RegisteredType(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Empty(t, got)

		// Registered after the miss: usable at once.
		registerType(t, db, widgetsProvider, "widgets", nil)
		got, err = lookup.RegisteredType(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Equal(t, "Contoso.Example/widgets", got)

		// Unregistered: still served from the cache until the TTL passes.
		require.NoError(t, db.Delete(t.Context(), widgetsProvider+"/resourceTypes/widgets"))
		got, err = lookup.RegisteredType(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Equal(t, "Contoso.Example/widgets", got)

		now = now.Add(RegisteredTypeTTL)
		got, err = lookup.RegisteredType(t.Context(), "Contoso.Example/widgets")
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("a registered namespace is cached for the TTL and a miss is never cached", func(t *testing.T) {
		t.Parallel()
		db := newRegistrationDB(t, "/planes/radius/local")
		now := time.Unix(1000, 0)
		lookup, err := NewRegisteredTypes(db, func() time.Time { return now })
		require.NoError(t, err)

		registered, err := lookup.RegisteredNamespace(t.Context(), "Contoso.Example")
		require.NoError(t, err)
		require.False(t, registered)

		registerType(t, db, widgetsProvider, "widgets", nil)
		registered, err = lookup.RegisteredNamespace(t.Context(), "contoso.example")
		require.NoError(t, err)
		require.True(t, registered)

		// Served from the cache without reading the provider until the TTL passes.
		require.NoError(t, db.Delete(t.Context(), widgetsProvider+"/locations/global"))
		registered, err = lookup.RegisteredNamespace(t.Context(), "Contoso.Example")
		require.NoError(t, err)
		require.True(t, registered)

		now = now.Add(RegisteredTypeTTL)
		registered, err = lookup.RegisteredNamespace(t.Context(), "Contoso.Example")
		require.NoError(t, err)
		require.False(t, registered)
	})

	t.Run("a database error is returned", func(t *testing.T) {
		t.Parallel()
		lookup, err := NewRegisteredTypes(unavailableDB{inmemory.NewClient()}, time.Now)
		require.NoError(t, err)

		got, err := lookup.RegisteredType(t.Context(), "Contoso.Example/widgets")
		require.Error(t, err)
		require.Empty(t, got)
		_, err = lookup.RegisteredNamespace(t.Context(), "Contoso.Example")
		require.Error(t, err)
	})

	t.Run("construction requires a database and a clock", func(t *testing.T) {
		t.Parallel()
		_, err := NewRegisteredTypes(nil, time.Now)
		require.Error(t, err)
		_, err = NewRegisteredTypes(inmemory.NewClient(), nil)
		require.Error(t, err)
	})
}

func datamodelBase(id string, name string) v1.BaseResource {
	return v1.BaseResource{TrackedResource: v1.TrackedResource{ID: id, Name: name}}
}

type unavailableDB struct {
	database.Client
}

func (unavailableDB) Query(context.Context, database.Query, ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	return nil, errors.New("database unavailable")
}

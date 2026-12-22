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

package lakeformation

import (
	"math"
	"net/http"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
)

func newPermissions() (*trackedPermissions, *fakeAPI, *awsfake.CloudControl) {
	store := awsfake.NewCloudControl()
	api := newFakeAPI(store)
	return &trackedPermissions{Permissions: NewPermissions(api, api), api: api}, api, store
}

// grantOutside grants perms to the analyst on resource outside Radius.
func grantOutside(t *testing.T, store *awsfake.CloudControl, resource map[string]any, perms ...string) {
	properties := permissionsOf(resource, list(perms...), nil)
	store.Put(outsideType, identifierOf(t, properties), properties)
}

// Test_Permissions_CoveredByWildcard grants SELECT on some columns of a table and on the whole table, while the
// principal also has SELECT on every table of the database, granted outside Radius. AWS then lists only the
// whole-table grant, so the handler reads each template's permissions as held, a redeploy changes nothing, and a
// delete revokes only the template's grant: the wildcard grant stays.
func Test_Permissions_CoveredByWildcard(t *testing.T) {
	ctx := t.Context()
	wildcard := map[string]any{"TableResource": map[string]any{"DatabaseName": "sales", "TableWildcard": map[string]any{}}}
	for name, resource := range map[string]map[string]any{
		"some columns":          {"TableWithColumnsResource": map[string]any{"DatabaseName": "sales", "Name": "orders", "ColumnNames": list("c1")}},
		"every column but some": {"TableWithColumnsResource": map[string]any{"DatabaseName": "sales", "Name": "orders", "ColumnWildcard": map[string]any{"ExcludedColumnNames": list("c2")}}},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, store := newPermissions()
			grantOutside(t, store, wildcard, "SELECT")
			outside := identifierOf(t, permissionsOf(wildcard, list("SELECT"), nil))
			properties := permissionsOf(resource, list("SELECT"), nil)
			id, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
			require.NoError(t, err)
			got, err := h.ReadScoped(ctx, native.RegionScope(region), id, []map[string]any{properties})
			require.NoError(t, err, "the grant AWS lists only as the wildcard's is still the template's")
			require.Equal(t, properties["Permissions"], got["Permissions"], "a redeploy changes nothing")
			require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), id, []map[string]any{properties}))
			require.Equal(t, list("SELECT"), store.Resource(outsideType, outside)["Permissions"], "the delete leaves the wildcard grant")
		})
	}
}

func requireRejected(t *testing.T, err error, message string) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, message)
}

// Test_Permissions_Resources grants, reads, and revokes permissions on each kind of resource, next to permissions on
// the same table granted outside Radius. Each resource gets permissions its kind takes. AWS takes no grant option with
// SELECT on some columns, and doesn't let a principal hold ALTER on a table next to SELECT on some of its columns, so
// those get no grant option and no outside grant.
func Test_Permissions_Resources(t *testing.T) {
	table := map[string]any{"TableResource": map[string]any{"DatabaseName": "sales", "Name": "orders"}}
	tests := []struct {
		name     string
		resource map[string]any
		perms    []any
		grants   []any
		outside  bool
	}{
		{"database in a catalog", map[string]any{"DatabaseResource": map[string]any{"CatalogId": account, "Name": "sales"}}, list("ALTER"), list("ALTER"), true},
		{"table", table, list("SELECT"), list("SELECT"), true},
		{"every table", map[string]any{"TableResource": map[string]any{"DatabaseName": "sales", "TableWildcard": map[string]any{}}}, list("SELECT"), list("SELECT"), true},
		{"columns", map[string]any{"TableWithColumnsResource": map[string]any{"DatabaseName": "sales", "Name": "orders", "ColumnNames": list("id", "total")}}, list("SELECT"), nil, false},
		{"every column but some", map[string]any{"TableWithColumnsResource": map[string]any{
			"DatabaseName": "sales", "Name": "orders", "ColumnWildcard": map[string]any{"ExcludedColumnNames": list("card")},
		}}, list("SELECT"), nil, false},
		{"data location", map[string]any{"DataLocationResource": map[string]any{"S3Resource": "arn:aws:s3:::radius-lake/data"}}, list("DATA_LOCATION_ACCESS"), list("DATA_LOCATION_ACCESS"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			h, _, store := newPermissions()
			if tt.outside {
				grantOutside(t, store, table, "ALTER")
			}
			properties := permissionsOf(tt.resource, tt.perms, tt.grants)
			id, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
			require.NoError(t, err)
			resolved, err := h.ResolveIdentifier(ctx, native.RegionScope(region), identifierOf(t, properties))
			require.NoError(t, err)
			require.Equal(t, resolved, id, "Create returns the resolved identifier")

			got, err := h.ReadScoped(ctx, native.RegionScope(region), id, []map[string]any{properties})
			require.NoError(t, err)
			require.Equal(t, properties["Permissions"], got["Permissions"])
			require.Equal(t, properties["PermissionsWithGrantOption"], got["PermissionsWithGrantOption"])
			require.Equal(t, tt.resource, got["Resource"])
			require.Equal(t, id, got["Id"])

			require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), id, []map[string]any{properties}))
			_, err = h.Read(ctx, native.RegionScope(region), id)
			if _, isTable := tt.resource["TableResource"]; isTable && tt.name == "table" {
				require.NoError(t, err, "the permission granted outside Radius stays")
			} else {
				require.ErrorIs(t, err, native.ErrNotFound)
			}
		})
	}
}

// Test_Permissions_GrantOptionOnly deploys a template that sets only PermissionsWithGrantOption. The permissions
// themselves are granted too, and a delete revokes them.
func Test_Permissions_GrantOptionOnly(t *testing.T) {
	ctx := t.Context()
	h, _, store := newPermissions()
	properties := permissionsOf(salesDatabase, nil, list("DESCRIBE"))
	delete(properties, "Permissions")
	id, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
	require.NoError(t, err)
	got, err := h.ReadScoped(ctx, native.RegionScope(region), id, []map[string]any{properties})
	require.NoError(t, err)
	require.Equal(t, list("DESCRIBE"), got["Permissions"])

	// Adding a permission keeps the one with grant option.
	desired := with(properties, map[string]any{"Permissions": list("ALTER")})
	require.NoError(t, h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(region), Identifier: id, Current: got, Desired: desired, Patch: patchOf(t, got, desired)}))
	got, err = h.Read(ctx, native.RegionScope(region), id)
	require.NoError(t, err)
	require.Equal(t, list("DESCRIBE", "ALTER"), got["Permissions"])
	require.Equal(t, list("DESCRIBE"), got["PermissionsWithGrantOption"])

	require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), id, []map[string]any{properties, desired}))
	require.Zero(t, store.Count(permissionsType))
}

// Test_Permissions_IdentifierFromCloudControl reads and deletes permissions whose identifier Cloud Control assigned,
// so the principal and resource come from the properties UCP has.
func Test_Permissions_IdentifierFromCloudControl(t *testing.T) {
	ctx := t.Context()
	h, _, store := newPermissions()
	properties := permissionsOf(salesDatabase, list("ALTER"), nil)
	store.Put(permissionsType, "id-1", properties)

	_, err := h.Read(ctx, native.RegionScope(region), "id-1")
	require.ErrorContains(t, err, "names no DataLakePrincipal and Resource")
	got, err := h.ReadScoped(ctx, native.RegionScope(region), "id-1", []map[string]any{{"Permissions": list("ALTER")}, properties})
	require.NoError(t, err)
	require.Equal(t, list("ALTER"), got["Permissions"])
	require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), "id-1", []map[string]any{properties}))
	require.Zero(t, store.Count(permissionsType))
}

// Test_Permissions_Delete checks that Delete fails and that DeleteScoped without managed permissions revokes nothing,
// so a delete never revokes permissions granted outside Radius.
func Test_Permissions_Delete(t *testing.T) {
	ctx := t.Context()
	h, api, store := newPermissions()
	grantOutside(t, store, salesDatabase, "CREATE_TABLE")
	properties := permissionsOf(salesDatabase, list("ALTER"), nil)
	id, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
	require.NoError(t, err)
	api.takeCalls()

	require.ErrorContains(t, h.Delete(ctx, native.RegionScope(region), id), "DeleteScoped")
	require.ErrorIs(t, h.DeleteScoped(ctx, native.RegionScope(region), id, nil), native.ErrNotFound)
	require.Empty(t, api.takeCalls(), "nothing is revoked")
	require.Equal(t, 1, store.Count(permissionsType))
	require.Equal(t, 1, store.Count(outsideType))

	require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), id, []map[string]any{properties}))
	require.Zero(t, store.Count(permissionsType))
	require.Equal(t, 1, store.Count(outsideType), "a delete keeps a permission granted outside Radius")
}

// Test_Permissions_TableShapes grants permissions on tables that ListPermissions returns in other shapes than they were
// granted, and checks that a read finds them, a redeploy changes nothing, and a delete revokes them.
func Test_Permissions_TableShapes(t *testing.T) {
	tests := []struct {
		name     string
		resource map[string]any
		perms    []any
	}{
		{"SELECT only on a table", map[string]any{"TableResource": map[string]any{"DatabaseName": "sales", "Name": "orders"}}, list("SELECT")},
		{"SELECT and others on a table", map[string]any{"TableResource": map[string]any{"DatabaseName": "sales", "Name": "orders"}}, list("SELECT", "ALTER")},
		{"every table", map[string]any{"TableResource": map[string]any{"DatabaseName": "sales", "TableWildcard": map[string]any{}}}, list("SELECT", "DESCRIBE")},
		{"every table by name", map[string]any{"TableResource": map[string]any{"DatabaseName": "sales", "Name": allTables}}, list("SELECT", "DESCRIBE")},
		{"every column", map[string]any{"TableWithColumnsResource": map[string]any{"DatabaseName": "sales", "Name": "orders", "ColumnWildcard": map[string]any{}}}, list("SELECT", "ALTER")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			h, api, store := newPermissions()
			properties := permissionsOf(tt.resource, tt.perms, list("SELECT"))
			id, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
			require.NoError(t, err)

			got, err := h.ReadScoped(ctx, native.RegionScope(region), id, []map[string]any{properties})
			require.NoError(t, err)
			require.Equal(t, tt.perms, got["Permissions"])
			require.Equal(t, list("SELECT"), got["PermissionsWithGrantOption"])

			api.takeCalls()
			require.NoError(t, h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(region), Identifier: id, Current: got, Desired: properties, Patch: patchOf(t, got, properties)}))
			require.Empty(t, api.takeCalls(), "a redeploy grants nothing again")

			require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), id, []map[string]any{properties}))
			require.Zero(t, store.Count(permissionsType))
		})
	}
}

func Test_Permissions_Errors(t *testing.T) {
	ctx := t.Context()
	h, api, _ := newPermissions()
	create := func(properties map[string]any) error {
		_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
		return err
	}

	requireRejected(t, create(map[string]any{"Resource": salesDatabase, "Permissions": list("ALTER")}), "Set DataLakePrincipal and Resource")
	noID := permissionsOf(salesDatabase, list("ALTER"), nil)
	noID["DataLakePrincipal"] = map[string]any{"Other": "x"}
	requireRejected(t, create(noID), "DataLakePrincipalIdentifier")
	requireRejected(t, create(permissionsOf(map[string]any{"CatalogResource": map[string]any{}}, list("ALTER"), nil)), "Set one of DatabaseResource")
	requireRejected(t, create(permissionsOf(salesDatabase, list(), nil)), "Set Permissions or PermissionsWithGrantOption")
	_, err := h.Permissions.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: permissionsOf(map[string]any{"DatabaseResource": map[string]any{"Name": math.NaN()}}, list("ALTER"), nil)})
	require.ErrorContains(t, err, "unsupported value")

	api.errs["GrantPermissions"] = nativefake.ClientError(notFoundCode, "no such database")
	require.ErrorContains(t, create(permissionsOf(salesDatabase, list("ALTER"), nil)), notFoundCode)
	delete(api.errs, "GrantPermissions")

	properties := permissionsOf(salesDatabase, list("ALTER", "DESCRIBE"), nil)
	id := identifierOf(t, properties)
	require.NoError(t, create(properties))

	api.errs["ListPermissions"] = nativefake.ClientError(notFoundCode, "no such database")
	_, err = h.Read(ctx, native.RegionScope(region), id)
	require.ErrorIs(t, err, native.ErrNotFound)
	failure := nativefake.ServerError("InternalServiceException", "failed")
	api.errs["ListPermissions"] = failure
	_, err = h.Read(ctx, native.RegionScope(region), id)
	require.ErrorIs(t, err, failure)
	require.ErrorIs(t, h.DeleteScoped(ctx, native.RegionScope(region), id, []map[string]any{properties}), failure)
	delete(api.errs, "ListPermissions")

	// A revoke AWS rejected applied none of it. One whose answer doesn't show whether it took effect is unknown.
	desired := with(properties, map[string]any{"Permissions": list("DESCRIBE")})
	for _, tt := range []struct {
		err       error
		outcome   native.Outcome
		client    bool
		throttled bool
	}{
		{nativefake.ClientError("InvalidInputException", "invalid"), native.OutcomeRejected, true, false},
		{nativefake.ServerError("InternalServiceException", "failed"), native.OutcomeUnknown, false, false},
		{nativefake.ClientError("ThrottlingException", "Rate exceeded"), native.OutcomeRejected, false, true},
	} {
		api.errs["RevokePermissions"] = tt.err
		err = h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(region), Identifier: id, Current: properties, Desired: desired, Patch: patchOf(t, properties, desired), Owned: []map[string]any{properties}})
		var f *native.Failure
		require.ErrorAs(t, err, &f)
		require.Equal(t, tt.outcome, f.Outcome)
		require.Equal(t, tt.client, f.ClientError)
		require.Equal(t, tt.throttled, f.Throttled)
		perms, grants := managedOf(f.Owned)
		require.Equal(t, []string{"ALTER", "DESCRIBE"}, perms, "the revoke isn't confirmed, so the alias still owns ALTER")
		require.Empty(t, grants)
	}
	delete(api.errs, "RevokePermissions")

	api.errs["GrantPermissions"] = nativefake.ClientError(notFoundCode, "no such database")
	err = h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(region), Identifier: id, Current: properties, Desired: with(properties, map[string]any{grantOptionsKey: list("ALTER")})})
	requireRejected(t, err, grantOptionsKey)
	require.ErrorContains(t, create(with(properties, map[string]any{grantOptionsKey: list("ALTER")})), grantOptionsKey)
	delete(api.errs, "GrantPermissions")

	err = h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(region), Identifier: "id-1", Current: map[string]any{}, Desired: map[string]any{}})
	require.ErrorContains(t, err, "names no DataLakePrincipal and Resource")
	err = h.DeleteScoped(ctx, native.RegionScope(region), "id-1", []map[string]any{{}})
	require.ErrorContains(t, err, "names no DataLakePrincipal and Resource")
	_, err = h.ReadScoped(ctx, native.RegionScope(region), "id-1", []map[string]any{permissionsOf(map[string]any{"Other": map[string]any{}}, nil, nil)})
	requireRejected(t, err, "Set one of DatabaseResource")
}

// Test_Permissions_OwnedAfterFailure updates permissions the alias owns, ALTER and DESCRIBE, to DESCRIBE,
// CREATE_TABLE, and the grant option of DROP, which the principal has without grant option, granted outside Radius.
// The update revokes ALTER, then grants CREATE_TABLE and DROP with grant option. When the grant fails in a way that
// may have applied it, the alias owns CREATE_TABLE and the grant option of DROP, but never DROP, and a rollback or a
// delete leaves DROP to the principal.
func Test_Permissions_OwnedAfterFailure(t *testing.T) {
	ctx := t.Context()
	last := permissionsOf(salesDatabase, list("ALTER", "DESCRIBE"), nil)
	next := permissionsOf(salesDatabase, list("DESCRIBE", "CREATE_TABLE"), list("DROP"))
	for _, tt := range []struct {
		name    string
		call    string
		err     error
		outcome native.Outcome
		perms   []string
		grants  []string
	}{
		{"the revoke's response is lost", "RevokePermissions", nativefake.ServerError("InternalServiceException", "failed"), native.OutcomeUnknown, []string{"ALTER", "DESCRIBE"}, []string{}},
		{"AWS rejects the grant", "GrantPermissions", nativefake.ClientError("InvalidInputException", "invalid"), native.OutcomePartial, []string{"DESCRIBE"}, []string{}},
		{"the grant's response is lost", "GrantPermissions", nativefake.ServerError("InternalServiceException", "failed"), native.OutcomePartial, []string{"CREATE_TABLE", "DESCRIBE"}, []string{"DROP"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, api, store := newPermissions()
			grantOutside(t, store, salesDatabase, "DROP")
			id, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: last})
			require.NoError(t, err)
			owned := []map[string]any{last}
			current, err := h.ReadScoped(ctx, native.RegionScope(region), id, append(owned, next))
			require.NoError(t, err)
			require.Equal(t, list("ALTER", "DESCRIBE", "DROP"), current["Permissions"], "the template lists DROP, which the principal has")

			saved := [][]map[string]any{}
			request := native.UpdateRequest{Scope: native.RegionScope(region), Identifier: id, Current: current, Desired: next, Patch: patchOf(t, current, next), Owned: owned,
				Checkpoint: func(sets []map[string]any) error { saved = append(saved, sets); return nil }}

			api.errs[tt.call] = tt.err
			err = h.Update(ctx, request)
			delete(api.errs, tt.call)
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tt.outcome, failure.Outcome)
			perms, grants := managedOf(failure.Owned)
			slices.Sort(perms)
			require.Equal(t, tt.perms, perms)
			require.Equal(t, tt.grants, grants)
			for _, sets := range saved {
				perms, _ := managedOf(sets)
				require.NotContains(t, perms, "DROP", "no checkpoint makes DROP, which the principal had, the alias's")
			}

			// A rollback reads what the alias owns, and revokes what it may have added that the last template doesn't
			// grant, leaving DROP.
			if tt.call == "GrantPermissions" && tt.outcome == native.OutcomePartial && len(tt.grants) > 0 {
				api.errs = map[string]error{}
				require.NoError(t, h.grant(ctx, region, mustTarget(t, id), []string{"CREATE_TABLE", "DROP"}, []string{"DROP"}), "the grant took effect before its response was lost")
			}
			rollback, err := h.ReadScoped(ctx, native.RegionScope(region), id, append(failure.Owned, last))
			require.NoError(t, err)
			require.NoError(t, h.Update(ctx, native.UpdateRequest{Scope: native.RegionScope(region), Identifier: id, Current: rollback, Desired: last, Patch: patchOf(t, rollback, last), Owned: failure.Owned}))
			all, err := h.Read(ctx, native.RegionScope(region), id)
			require.NoError(t, err)
			require.ElementsMatch(t, list("ALTER", "DESCRIBE", "DROP"), all["Permissions"])
			require.Empty(t, all["PermissionsWithGrantOption"], "the rollback revokes the grant option the alias may have added")

			require.NoError(t, h.DeleteScoped(ctx, native.RegionScope(region), id, append(failure.Owned, last)))
			all, err = h.Read(ctx, native.RegionScope(region), id)
			require.NoError(t, err)
			require.Equal(t, list("DROP"), all["Permissions"], "the delete leaves DROP, granted outside Radius")
		})
	}
}

// mustTarget returns the principal and resource of the identifier.
func mustTarget(t *testing.T, identifier string) target {
	t.Helper()
	got, err := targetOf(identifier)
	require.NoError(t, err)
	return got
}

// Test_Deploy_LegacyGrantOptionsKey deletes, through UCP's controllers and worker, permissions whose record an older UCP
// saved from a template that set grantOptionsKey, listing DROP. The principal has DROP with grant option, granted
// outside Radius. UCP reads grant options the alias owns without their permission only from the members it owns, so
// the delete revokes only DESCRIBE, and leaves DROP and its grant option.
func Test_Deploy_LegacyGrantOptionsKey(t *testing.T) {
	var store *awsfake.CloudControl
	s := permissionsSuite(t, salesDatabase, map[string]any{"DatabaseResource": map[string]any{"Name": "marketing"}},
		list("DESCRIBE"), nil, list("DESCRIBE"), list("DESCRIBE"), nil, "DROP")
	newHandler := s.NewHandler
	s.NewHandler = func(st *awsfake.CloudControl) native.Handler {
		store = st
		return newHandler(st)
	}
	properties := permissionsOf(salesDatabase, list("DESCRIBE"), nil)
	d := nativetest.NewDeployment(t, s)
	d.Deploy(properties)
	outside := with(properties, map[string]any{"Permissions": list("DROP"), "PermissionsWithGrantOption": list("DROP")})
	store.Put(outsideType, identifierOf(t, outside), outside)

	d.Edit(func(rec *datamodel.AWSResource) {
		rec.Properties.LastApplied[grantOptionsKey] = list("DROP")
	})
	d.Remove()
	entry := store.Resource(outsideType, identifierOf(t, outside))
	require.Equal(t, list("DROP"), entry["Permissions"])
	require.Equal(t, list("DROP"), entry["PermissionsWithGrantOption"], "the delete leaves the grant option granted outside Radius")
}

// Test_Deploy_StopAfterTakeOverReserve takes over permissions the principal has from outside Radius, DESCRIBE, with a
// template that also grants ALTER, but UCP stops right after it reserves the record, before it sends anything. The
// alias owns nothing yet, so a DELETE once the update is stale revokes nothing, and leaves DESCRIBE.
func Test_Deploy_StopAfterTakeOverReserve(t *testing.T) {
	var store *awsfake.CloudControl
	s := permissionsSuite(t, salesDatabase, map[string]any{"DatabaseResource": map[string]any{"Name": "marketing"}},
		list("DESCRIBE"), nil, list("DESCRIBE"), list("DESCRIBE"), nil, "DROP")
	newHandler := s.NewHandler
	s.NewHandler = func(st *awsfake.CloudControl) native.Handler {
		store = st
		return newHandler(st)
	}
	d := nativetest.NewDeployment(t, s)
	outside := permissionsOf(salesDatabase, list("DESCRIBE"), nil)
	store.Put(outsideType, identifierOf(t, outside), outside)

	d.StopAfterReserve()
	status, _ := d.Put(permissionsOf(salesDatabase, list("DESCRIBE", "ALTER"), nil))
	require.GreaterOrEqual(t, status, http.StatusBadRequest)
	require.Equal(t, list("DESCRIBE"), store.Resource(outsideType, identifierOf(t, outside))["Permissions"], "nothing was sent")

	d.DeleteStale()
	require.Equal(t, list("DESCRIBE"), store.Resource(outsideType, identifierOf(t, outside))["Permissions"], "the delete leaves DESCRIBE, granted outside Radius")
}

func Test_Matches(t *testing.T) {
	db := func(catalog *string, name string) *types.Resource {
		return &types.Resource{Database: &types.DatabaseResource{CatalogId: catalog, Name: aws.String(name)}}
	}
	table := func(name string, wildcard bool) *types.Resource {
		r := &types.Resource{Table: &types.TableResource{DatabaseName: aws.String("sales"), Name: aws.String(name)}}
		if wildcard {
			r.Table.TableWildcard = &types.TableWildcard{}
		}
		return r
	}
	columns := func(names []string, excluded []string) *types.Resource {
		r := &types.Resource{TableWithColumns: &types.TableWithColumnsResource{DatabaseName: aws.String("Sales"), Name: aws.String("Orders"), ColumnNames: names}}
		if excluded != nil {
			r.TableWithColumns.ColumnWildcard = &types.ColumnWildcard{ExcludedColumnNames: excluded}
		}
		return r
	}
	allColumns := func(name string) *types.Resource {
		return &types.Resource{TableWithColumns: &types.TableWithColumnsResource{DatabaseName: aws.String("sales"), Name: aws.String(name), ColumnWildcard: &types.ColumnWildcard{}}}
	}
	location := func(arn string) *types.Resource {
		return &types.Resource{DataLocation: &types.DataLocationResource{ResourceArn: aws.String(arn)}}
	}
	tests := []struct {
		name string
		want *types.Resource
		got  *types.Resource
		same bool
	}{
		{"database in any catalog", db(nil, "Sales"), db(aws.String(account), "sales"), true},
		{"database in another catalog", db(aws.String("111122223333"), "sales"), db(aws.String(account), "sales"), false},
		{"another database", db(nil, "sales"), db(nil, "marketing"), false},
		{"table", table("orders", false), table("ORDERS", false), true},
		{"every table for a table", table("", true), table("", false), false},
		{"columns in another order", columns([]string{"id", "Total"}, nil), columns([]string{"total", "id"}, nil), true},
		{"other columns", columns([]string{"id"}, nil), columns([]string{"total"}, nil), false},
		{"every column but some", columns(nil, []string{"card"}), columns(nil, []string{"Card"}), true},
		{"every column but others", columns(nil, []string{"card"}), columns(nil, []string{"ssn"}), false},
		{"columns for every column", columns([]string{"id"}, nil), columns(nil, []string{}), false},
		{"columns for a table", columns([]string{"id"}, nil), table("orders", false), false},
		{"data location", location("arn:aws:s3:::a"), location("arn:aws:s3:::a"), true},
		{"another data location", location("arn:aws:s3:::a"), location("arn:aws:s3:::b"), false},
		{"table listed as every column", table("orders", false), columns(nil, []string{}), true},
		{"every column listed as a table", columns(nil, []string{}), table("orders", false), true},
		{"every column but some for a table", columns(nil, []string{"card"}), table("orders", false), false},
		{"table for some columns", table("orders", false), columns([]string{"id"}, nil), false},
		{"every table listed by name", table("", true), table(allTables, false), true},
		{"every table listed with the wildcard", table("", true), table(allTables, true), true},
		{"every table listed as every column", table("", true), columns(nil, []string{}), false},
		{"every table listed as every column of ALL_TABLES", table("", true), allColumns(allTables), true},
		{"every table for one table", table("", true), table("orders", false), false},
		{"nothing", db(nil, "sales"), nil, false},
		{"no kind", &types.Resource{}, db(nil, "sales"), false},
	}
	for _, tt := range tests {
		require.Equal(t, tt.same, matches(tt.want, tt.got), tt.name)
	}
}

func Test_Permissions_Identifier(t *testing.T) {
	h := NewPermissions(nil, nil)
	id, err := h.Identifier(map[string]any{
		"Resource":          map[string]any{"TableResource": map[string]any{"Name": "t", "DatabaseName": "d"}},
		"DataLakePrincipal": map[string]any{"DataLakePrincipalIdentifier": analyst},
		"Permissions":       list("SELECT"),
	})
	require.NoError(t, err)
	require.Equal(t, `{"DataLakePrincipal":{"DataLakePrincipalIdentifier":"`+analyst+`"},"Resource":{"TableResource":{"DatabaseName":"d","Name":"t"}}}`, id)

	id, err = h.Identifier(map[string]any{"Resource": salesDatabase})
	require.NoError(t, err)
	require.Empty(t, id)
}

// Test_Permissions_ResolveIdentifier checks that ResolveIdentifier asks STS only for a CatalogId, drops only the
// current account's, and returns an STS failure.
func Test_Permissions_ResolveIdentifier(t *testing.T) {
	principal := map[string]any{"DataLakePrincipalIdentifier": "arn:aws:iam::123456789012:role/analyst"}
	idOf := func(resource map[string]any) string {
		return identifierOf(t, map[string]any{"DataLakePrincipal": principal, "Resource": resource})
	}
	table := func(catalog string) map[string]any {
		m := map[string]any{"DatabaseName": "sales", "Name": "orders"}
		if catalog != "" {
			m["CatalogId"] = catalog
		}
		return map[string]any{"TableResource": m}
	}

	t.Run("no CatalogId makes no STS call", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		id, err := NewPermissions(api, api).ResolveIdentifier(t.Context(), native.RegionScope(region), idOf(table("")))
		require.NoError(t, err)
		require.Equal(t, idOf(table("")), id)
		require.Empty(t, api.calls)
	})

	t.Run("the current account's CatalogId is dropped", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		id, err := NewPermissions(api, api).ResolveIdentifier(t.Context(), native.RegionScope(region), idOf(table(account)))
		require.NoError(t, err)
		require.Equal(t, idOf(table("")), id)
	})

	t.Run("another account's CatalogId stays", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		id, err := NewPermissions(api, api).ResolveIdentifier(t.Context(), native.RegionScope(region), idOf(table("210987654321")))
		require.NoError(t, err)
		require.Equal(t, idOf(table("210987654321")), id)
	})

	t.Run("an STS failure is returned", func(t *testing.T) {
		api := newFakeAPI(awsfake.NewCloudControl())
		api.errs["GetCallerIdentity"] = clientError("ExpiredToken")
		_, err := NewPermissions(api, api).ResolveIdentifier(t.Context(), native.RegionScope(region), idOf(table(account)))
		require.ErrorContains(t, err, "ExpiredToken")
	})

	t.Run("an identifier Cloud Control assigned stays", func(t *testing.T) {
		id, err := NewPermissions(nil, nil).ResolveIdentifier(t.Context(), native.RegionScope(region), "abc123")
		require.NoError(t, err)
		require.Equal(t, "abc123", id)
	})
}

// Test_Permissions_ReadNamesTarget checks that a read finds the permissions of the target the identifier names, not of
// a template for another target, as when a PUT sends one target as name and another in its properties.
func Test_Permissions_ReadNamesTarget(t *testing.T) {
	ctx := t.Context()
	h, _, _ := newPermissions()
	sales := permissionsOf(salesDatabase, list("DESCRIBE"), nil)
	_, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: sales})
	require.NoError(t, err)

	marketing := identifierOf(t, permissionsOf(map[string]any{"DatabaseResource": map[string]any{"Name": "marketing"}}, list("DESCRIBE"), nil))
	_, err = h.ReadScoped(ctx, native.RegionScope(region), marketing, []map[string]any{sales})
	require.ErrorIs(t, err, native.ErrNotFound)
}

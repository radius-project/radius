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
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation/types"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// patchOf returns the patch from current to desired for the properties desired sets and the removed ones, as UCP
// computes it.
func patchOf(t *testing.T, current map[string]any, desired map[string]any, removed ...string) jsondiff.Patch {
	relevant := map[string]any{}
	for _, names := range [][]string{keys(desired), removed} {
		for _, k := range names {
			if v, ok := current[k]; ok {
				relevant[k] = v
			}
		}
	}
	a, err := json.Marshal(relevant)
	require.NoError(t, err)
	b, err := json.Marshal(desired)
	require.NoError(t, err)
	patch, err := jsondiff.CompareJSON(a, b)
	require.NoError(t, err)
	return patch
}

func keys(m map[string]any) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

func newSettings(t *testing.T, stored map[string]any) (*DataLakeSettings, *fakeAPI) {
	store := awsfake.NewCloudControl()
	if stored != nil {
		store.Put(settingsType, settingsIdentifier, stored)
	}
	api := newFakeAPI(store)
	return NewDataLakeSettings(api), api
}

func awsSettings(t *testing.T, api *fakeAPI) *types.DataLakeSettings {
	out, err := api.GetDataLakeSettings(t.Context(), &lakeformation.GetDataLakeSettingsInput{})
	require.NoError(t, err)
	return out.DataLakeSettings
}

func update(t *testing.T, h native.Handler, current map[string]any, desired map[string]any, removed ...string) error {
	return h.Update(t.Context(), updateRequest(t, current, desired, removed...))
}

// updateRequest returns the request of an update of the settings from current to desired, by an alias that owns the
// admins current lists, as UCP gives it.
func updateRequest(t *testing.T, current map[string]any, desired map[string]any, removed ...string) native.UpdateRequest {
	request := native.UpdateRequest{
		Scope: native.RegionScope(region), Identifier: settingsIdentifier, Current: current, Desired: desired, Patch: patchOf(t, current, desired, removed...),
	}
	if current != nil {
		request.Owned = []map[string]any{current}
	}
	return request
}

// Test_DataLakeSettings_Append deploys admins with MutationType APPEND to settings that have an admin added outside
// Radius. Every deploy keeps that admin and doesn't see it as a change, until the template replaces the admins.
func Test_DataLakeSettings_Append(t *testing.T) {
	ctx := t.Context()
	h, api := newSettings(t, map[string]any{"Admins": admins(outside)})

	first := map[string]any{"MutationType": "APPEND", "Admins": admins(adminA)}
	id, err := h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: first})
	require.NoError(t, err)
	require.Equal(t, settingsIdentifier, id)
	all, err := h.Read(ctx, native.RegionScope(region), settingsIdentifier)
	require.NoError(t, err)
	require.Equal(t, admins(outside, adminA), all["Admins"])
	require.Equal(t, settingsIdentifier, all["Id"])

	// Last-applied properties never hold the write-only MutationType.
	applied := map[string]any{"Admins": admins(adminA)}
	second := map[string]any{"MutationType": "append", "Admins": admins(adminB)}
	current, err := h.ReadScoped(ctx, native.RegionScope(region), settingsIdentifier, []map[string]any{applied, second})
	require.NoError(t, err)
	require.Equal(t, admins(adminA), current["Admins"], "an admin added outside Radius is not a change")
	require.NoError(t, update(t, h, current, second))
	require.Equal(t, []string{outside, adminB}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins))

	applied = map[string]any{"Admins": admins(adminB)}
	current, err = h.ReadScoped(ctx, native.RegionScope(region), settingsIdentifier, []map[string]any{applied, second})
	require.NoError(t, err)
	require.Equal(t, admins(adminB), current["Admins"], "a redeploy sees no change")

	// Removing Admins removes only the managed admins.
	third := map[string]any{"MutationType": "APPEND"}
	current, err = h.ReadScoped(ctx, native.RegionScope(region), settingsIdentifier, []map[string]any{applied, third})
	require.NoError(t, err)
	require.NoError(t, update(t, h, current, third, "Admins"))
	require.Equal(t, []string{outside}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins))

	// No managed admin is left, and the settings still exist.
	current, err = h.ReadScoped(ctx, native.RegionScope(region), settingsIdentifier, []map[string]any{third})
	require.NoError(t, err)
	require.NotContains(t, current, "Admins")

	// Without APPEND, the template's admins replace every admin.
	replace := map[string]any{"Admins": admins(adminB)}
	current, err = h.ReadScoped(ctx, native.RegionScope(region), settingsIdentifier, []map[string]any{{}, replace})
	require.NoError(t, err)
	require.Equal(t, admins(outside), current["Admins"])
	require.NoError(t, update(t, h, current, replace))
	require.Equal(t, []string{adminB}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins))
}

// Test_DataLakeSettings_AppendRemovalFails fails an APPEND update that replaces the managed admin adminB with reader.
// A failed read before the Put changed nothing, and neither did a Put AWS rejected, so the alias owns what it did. A
// Put AWS may have applied may have added reader, so the alias owns reader too, but never outside, which AWS had
// before the update and the template also lists. The Put's removal of adminB isn't confirmed, so the alias still owns
// it.
func Test_DataLakeSettings_AppendRemovalFails(t *testing.T) {
	appendAdmins := func(ids ...string) map[string]any {
		return map[string]any{"MutationType": "APPEND", "Admins": admins(ids...)}
	}
	for _, tt := range []struct {
		name    string
		call    string
		err     error
		current map[string]any
		desired map[string]any
		outcome native.Outcome
		client  bool
		owned   []string
	}{
		{"read fails", "GetDataLakeSettings", nativefake.ServerError("InternalServiceException", "failed"), appendAdmins(outside, adminA, adminB), appendAdmins(outside, adminA, reader), native.OutcomeRejected, false, nil},
		{"read is denied", "GetDataLakeSettings", nativefake.ClientError("AccessDeniedException", "denied"), appendAdmins(outside, adminA, adminB), appendAdmins(outside, adminA, reader), native.OutcomeRejected, true, nil},
		{"put fails", "PutDataLakeSettings", nativefake.ServerError("InternalServiceException", "failed"), appendAdmins(outside, adminA, adminB), appendAdmins(outside, adminA, reader), native.OutcomeUnknown, false, []string{adminA, adminB, reader}},
		{"put is denied", "PutDataLakeSettings", nativefake.ClientError("AccessDeniedException", "denied"), appendAdmins(outside, adminA, adminB), appendAdmins(outside, adminA, reader), native.OutcomeRejected, true, []string{adminA, adminB}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, api := newSettings(t, map[string]any{"Admins": admins(outside, adminA, adminB)})
			api.errs[tt.call] = tt.err
			request := updateRequest(t, tt.current, tt.desired)
			request.Owned = []map[string]any{appendAdmins(adminA, adminB)}
			err := h.Update(t.Context(), request)
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tt.outcome, failure.Outcome)
			require.Equal(t, tt.client, failure.ClientError)
			if tt.owned == nil {
				require.Nil(t, failure.Owned, "nothing was sent, so UCP keeps what the alias owned")
			} else {
				require.Equal(t, tt.owned, sortedOwnedAdmins(failure.Owned))
			}
			delete(api.errs, tt.call)
			require.Equal(t, []string{outside, adminA, adminB}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins))
		})
	}

	t.Run("a value the settings can't take is rejected before any change", func(t *testing.T) {
		h, api := newSettings(t, map[string]any{"Admins": admins(outside, adminA, adminB)})
		desired := with(appendAdmins(adminA, reader), map[string]any{"Parameters": map[string]any{"CROSS_ACCOUNT_VERSION": 4}})
		err := update(t, h, appendAdmins(adminA, adminB), desired)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.True(t, failure.ClientError)
		require.Nil(t, failure.Owned)
		require.Equal(t, []string{outside, adminA, adminB}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins))
	})

	t.Run("an update without APPEND that fails owns the admins it owned and those its Put may add", func(t *testing.T) {
		h, api := newSettings(t, map[string]any{"Admins": admins(outside, adminA)})
		api.errs["PutDataLakeSettings"] = nativefake.ServerError("InternalServiceException", "failed")
		err := update(t, h, map[string]any{"Admins": admins(adminA)}, map[string]any{"Admins": admins(adminB)})
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome)
		require.Contains(t, failure.Message, "failed")
		require.Equal(t, []string{adminA, adminB}, sortedOwnedAdmins(failure.Owned))
	})

	t.Run("a throttled put is rejected and not the request's fault", func(t *testing.T) {
		h, api := newSettings(t, map[string]any{"Admins": admins(outside, adminA, adminB)})
		api.errs["PutDataLakeSettings"] = nativefake.ClientError("ThrottlingException", "Rate exceeded")
		var failure *native.Failure
		require.ErrorAs(t, update(t, h, appendAdmins(adminA, adminB), appendAdmins(adminA)), &failure)
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
		require.False(t, failure.ClientError)
		require.True(t, failure.Throttled)
	})
}

// Test_DataLakeSettings_CheckpointFromPutSnapshot updates APPEND admins to add reader, after UCP's read showed reader,
// but someone removed it outside Radius before the update's own read. The Put adds reader back, so the update saves
// reader as the alias's before the Put, from the read the Put is built from, not from UCP's earlier read.
func Test_DataLakeSettings_CheckpointFromPutSnapshot(t *testing.T) {
	appendAdmins := func(ids ...string) map[string]any {
		return map[string]any{"MutationType": mutationAppend, "Admins": admins(ids...)}
	}
	h, api := newSettings(t, map[string]any{"Admins": admins(outside, adminA)})
	request := updateRequest(t, appendAdmins(adminA, reader), appendAdmins(adminA, reader))
	request.Patch = patchOf(t, appendAdmins(adminA), appendAdmins(adminA, reader))
	request.Owned = []map[string]any{appendAdmins(adminA)}
	saved := [][]string{}
	request.Checkpoint = func(sets []map[string]any) error {
		saved = append(saved, sortedOwnedAdmins(sets))
		return nil
	}
	api.failer.FailOn(0, nativefake.ServerError("InternalServiceException", "failed"), true)
	err := h.Update(t.Context(), request)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, [][]string{{adminA, reader}}, saved, "the update saves reader before the Put")
	require.Equal(t, []string{adminA, reader}, sortedOwnedAdmins(failure.Owned))
	require.Equal(t, []string{outside, adminA, reader}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins), "the Put added reader")
}

// Test_Deploy_ReplaceThenRollback updates APPEND adminA, next to an admin added outside Radius, to REPLACE with
// reader, and the Put takes effect, but its response is lost, or UCP stops after it. A rollback to APPEND adminA must
// remove reader, which the alias may have added, and put adminA back. The admin from outside Radius is gone: REPLACE
// removed it, and nothing can tell UCP it was there.
func Test_Deploy_ReplaceThenRollback(t *testing.T) {
	appendA := map[string]any{"MutationType": mutationAppend, "Admins": admins(adminA)}
	replaceReader := map[string]any{"MutationType": "REPLACE", "Admins": admins(reader)}
	for name, interrupt := range map[string]func(d *nativetest.Deployment, api *fakeAPI){
		"the Put's response is lost": func(d *nativetest.Deployment, api *fakeAPI) {
			api.failer.FailOn(0, nativefake.ServerError("InternalServiceException", "failed"), true)
			status, _ := d.Put(replaceReader)
			require.Equal(t, http.StatusInternalServerError, status)
		},
		"UCP stops after the Put": func(d *nativetest.Deployment, api *fakeAPI) {
			d.StopAt(func(stop func()) { api.failer.AfterCall(0, stop) })
			status, _ := d.Put(replaceReader)
			require.GreaterOrEqual(t, status, http.StatusBadRequest)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var api *fakeAPI
			s := settingsSuite(t, mutationAppend)
			s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
				store.Put(settingsType, settingsIdentifier, map[string]any{"Admins": admins(outside)})
				api = newFakeAPI(store)
				return NewDataLakeSettings(api)
			}
			d := nativetest.NewDeployment(t, s)
			d.Deploy(appendA)
			interrupt(d, api)
			require.Equal(t, []string{reader}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins), "the Put applied")

			d.DeployStale(appendA)
			require.Equal(t, []string{adminA}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins), "the rollback removes reader")
		})
	}
}

// Test_Deploy_ReplaceRetryAfterFailedPut deploys admin adminA, without APPEND, so the template replaces the admins.
// Someone adds outside as an admin, and a redeploy's Put, which would remove it, fails before it reaches AWS. A retry
// of the same template must still see outside, which the template doesn't list, and remove it.
func Test_Deploy_ReplaceRetryAfterFailedPut(t *testing.T) {
	var api *fakeAPI
	s := settingsSuite(t, "")
	s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		api = newFakeAPI(store)
		return NewDataLakeSettings(api)
	}
	d := nativetest.NewDeployment(t, s)
	replaceA := map[string]any{"Admins": admins(adminA)}
	d.Deploy(replaceA)
	store := api.store
	current := store.Resource(settingsType, settingsIdentifier)
	current["Admins"] = admins(adminA, outside)
	store.Put(settingsType, settingsIdentifier, current)

	api.failer.FailOn(0, nativefake.ServerError("InternalServiceException", "failed"), false)
	status, _ := d.Put(replaceA)
	require.Equal(t, http.StatusInternalServerError, status)
	require.Equal(t, []string{adminA, outside}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins), "the Put never reached AWS")

	d.Deploy(replaceA)
	require.Equal(t, []string{adminA}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins), "the retry removes outside")
}

// Test_DataLakeSettings_RemoveOwnedFromPutSnapshot updates APPEND admins from adminA and reader to adminA. UCP's read
// didn't show reader, but the read the Put is built from does. The alias owns reader, so the Put removes it.
func Test_DataLakeSettings_RemoveOwnedFromPutSnapshot(t *testing.T) {
	appendAdmins := func(ids ...string) map[string]any {
		return map[string]any{"MutationType": mutationAppend, "Admins": admins(ids...)}
	}
	h, api := newSettings(t, map[string]any{"Admins": admins(outside, adminA, reader)})
	request := updateRequest(t, appendAdmins(adminA), appendAdmins(adminA))
	request.Patch = patchOf(t, appendAdmins(adminA, reader), appendAdmins(adminA))
	request.Owned = []map[string]any{appendAdmins(adminA, reader)}
	require.NoError(t, h.Update(t.Context(), request))
	require.Equal(t, []string{outside, adminA}, sdkPrincipalIDs(awsSettings(t, api).DataLakeAdmins), "the Put removes reader")
}

// sortedOwnedAdmins returns the admins sets list, each once, sorted.
func sortedOwnedAdmins(sets []map[string]any) []string {
	out := []string{}
	for _, m := range sets {
		out = union(out, principalIDs(m, "Admins"))
	}
	slices.Sort(out)
	return out
}

// Test_DataLakeSettings_Removed removes every setting from the template. Each goes back to AWS's default, except
// Parameters, which keeps AWS's value.
func Test_DataLakeSettings_Removed(t *testing.T) {
	principal := map[string]any{"DataLakePrincipalIdentifier": analyst}
	defaults := []any{map[string]any{"Principal": principal, "Permissions": list("SELECT")}}
	h, api := newSettings(t, map[string]any{
		"Admins":                           admins(adminA),
		"ReadOnlyAdmins":                   admins(reader),
		"AllowExternalDataFiltering":       true,
		"AllowFullTableExternalDataAccess": true,
		"ExternalDataFilteringAllowList":   admins(analyst),
		"AuthorizedSessionTagValueList":    list("engine"),
		"CreateDatabaseDefaultPermissions": defaults,
		"CreateTableDefaultPermissions":    defaults,
		"TrustedResourceOwners":            list("111122223333"),
		"Parameters":                       map[string]any{"CROSS_ACCOUNT_VERSION": "4"},
	})
	current, err := h.Read(t.Context(), native.RegionScope(region), settingsIdentifier)
	require.NoError(t, err)
	removed := keys(current)
	require.NoError(t, update(t, h, current, map[string]any{}, removed...))

	got := awsSettings(t, api)
	iamOnly := []types.PrincipalPermissions{{
		Principal:   &types.DataLakePrincipal{DataLakePrincipalIdentifier: aws.String(iamAllowedPrincipals)},
		Permissions: []types.Permission{types.PermissionAll},
	}}
	require.Equal(t, &types.DataLakeSettings{
		AllowExternalDataFiltering:       aws.Bool(false),
		AllowFullTableExternalDataAccess: aws.Bool(false),
		CreateDatabaseDefaultPermissions: iamOnly,
		CreateTableDefaultPermissions:    iamOnly,
		Parameters:                       map[string]string{"CROSS_ACCOUNT_VERSION": "4"},
	}, got)
}

// Test_DataLakeSettings_Parameters changes, adds, and removes parameters one at a time, and keeps the ones AWS sets.
func Test_DataLakeSettings_Parameters(t *testing.T) {
	h, api := newSettings(t, map[string]any{"Parameters": map[string]any{"CROSS_ACCOUNT_VERSION": "3", "SET_CONTEXT": "TRUE", "a/b~c": "1"}})
	err := h.Update(t.Context(), native.UpdateRequest{
		Scope: native.RegionScope(region), Identifier: settingsIdentifier,
		Desired: map[string]any{"Parameters": map[string]any{"CROSS_ACCOUNT_VERSION": "4", "NEW": "x"}},
		Patch: jsondiff.Patch{
			{Type: jsondiff.OperationReplace, Path: "/Parameters/CROSS_ACCOUNT_VERSION", Value: "4"},
			{Type: jsondiff.OperationRemove, Path: "/Parameters/a~1b~0c"},
			{Type: jsondiff.OperationAdd, Path: "/Parameters/NEW", Value: "x"},
			{Type: jsondiff.OperationAdd, Path: "/ParametersOther", Value: "ignored"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"CROSS_ACCOUNT_VERSION": "4", "SET_CONTEXT": "TRUE", "NEW": "x"}, awsSettings(t, api).Parameters)

	h, api = newSettings(t, map[string]any{"TrustedResourceOwners": list("111122223333")})
	err = h.Update(t.Context(), native.UpdateRequest{
		Scope: native.RegionScope(region), Identifier: settingsIdentifier,
		Desired: map[string]any{"Parameters": map[string]any{"CROSS_ACCOUNT_VERSION": "4"}},
		Patch:   jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/Parameters", Value: map[string]any{"CROSS_ACCOUNT_VERSION": "4"}}},
	})
	require.NoError(t, err)
	got := awsSettings(t, api)
	require.Equal(t, map[string]string{"CROSS_ACCOUNT_VERSION": "4"}, got.Parameters)
	require.Equal(t, []string{"111122223333"}, got.TrustedResourceOwners, "a setting the patch doesn't change stays")

	h, api = newSettings(t, map[string]any{"TrustedResourceOwners": list("111122223333")})
	err = h.Update(t.Context(), native.UpdateRequest{
		Scope: native.RegionScope(region), Identifier: settingsIdentifier,
		Desired: map[string]any{"Parameters": map[string]any{"K": "V"}},
		Patch:   jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/Parameters/K", Value: "V"}},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"K": "V"}, awsSettings(t, api).Parameters)
}

// Test_DataLakeSettings_Create sets the template's settings over the ones AWS has.
func Test_DataLakeSettings_Create(t *testing.T) {
	h, api := newSettings(t, map[string]any{
		"Admins":                admins(outside),
		"TrustedResourceOwners": list("111122223333"),
		"Parameters":            map[string]any{"SET_CONTEXT": "TRUE"},
	})
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{
		"Admins":                     admins(adminA),
		"AllowExternalDataFiltering": true,
		"Parameters":                 map[string]any{"CROSS_ACCOUNT_VERSION": "4"},
	}})
	require.NoError(t, err)
	got := awsSettings(t, api)
	require.Equal(t, []string{adminA}, sdkPrincipalIDs(got.DataLakeAdmins), "without APPEND, the template's admins replace them")
	require.Equal(t, []string{"111122223333"}, got.TrustedResourceOwners)
	require.True(t, aws.ToBool(got.AllowExternalDataFiltering))
	require.Equal(t, map[string]string{"SET_CONTEXT": "TRUE", "CROSS_ACCOUNT_VERSION": "4"}, got.Parameters)
}

func Test_DataLakeSettings_Errors(t *testing.T) {
	ctx := t.Context()
	h, api := newSettings(t, nil)
	_, err := h.Read(ctx, native.RegionScope(region), settingsIdentifier)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, update(t, h, map[string]any{}, map[string]any{"TrustedResourceOwners": list("1")}), native.ErrNotFound)

	_, err = h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{"Admins": "not a list"}})
	require.ErrorContains(t, err, "failed to read the properties")

	api.errs["PutDataLakeSettings"] = nativefake.ClientError("AccessDeniedException", "denied")
	_, err = h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{"Admins": admins(adminA)}})
	require.ErrorContains(t, err, "AccessDeniedException")

	failure := nativefake.ServerError("InternalServiceException", "failed")
	api.errs["GetDataLakeSettings"] = failure
	_, err = h.Read(ctx, native.RegionScope(region), settingsIdentifier)
	require.ErrorIs(t, err, failure)
	require.NotErrorIs(t, err, native.ErrNotFound)
	_, err = h.Create(ctx, native.CreateRequest{Scope: native.RegionScope(region), Properties: map[string]any{}})
	require.ErrorIs(t, err, failure)

	h, _ = newSettings(t, map[string]any{})
	require.ErrorContains(t, update(t, h, map[string]any{}, map[string]any{"Admins": "not a list"}), "failed to read the properties")

	h, api = newSettings(t, nil)
	api.empty = true
	properties, err := h.Read(ctx, native.RegionScope(region), settingsIdentifier)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"Id": settingsIdentifier}, properties)
}

// Test_Unsupported checks the calls UCP never makes for a type, and that every operation finishes at once.
func Test_Unsupported(t *testing.T) {
	ctx := t.Context()
	settings := NewDataLakeSettings(nil)
	require.NoError(t, settings.Delete(ctx, native.RegionScope(region), settingsIdentifier))
	require.NoError(t, settings.DeleteScoped(ctx, native.RegionScope(region), settingsIdentifier, nil))
	for _, h := range []native.Handler{settings, NewPermissions(nil, nil), NewResource(nil)} {
		if h.Options().List == native.ListNone {
			resources, err := h.List(ctx, native.RegionScope(region))
			require.NoError(t, err)
			require.Empty(t, resources)
		}
		for _, op := range []native.Operation{native.OperationCreate, native.OperationUpdate, native.OperationDelete} {
			progress, err := h.Progress(ctx, native.RegionScope(region), "id", op)
			require.NoError(t, err)
			require.True(t, progress.Done)
		}
	}
}

func Test_InRegion(t *testing.T) {
	o := lakeformation.Options{}
	inRegion("eu-west-2")(&o)
	require.Equal(t, "eu-west-2", o.Region)
}

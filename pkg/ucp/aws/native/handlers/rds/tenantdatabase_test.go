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

package rds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

const tenantID = "app-cdb|pdb1"

// newTenant returns a handler whose fake has the instance app-cdb with the available tenant database pdb1, created
// from properties.
func newTenant(t *testing.T, properties map[string]any) (*TenantDatabase, *fakeAPI) {
	store := awsfake.NewCloudControl()
	addInstance(store, "app-cdb")
	api := newFakeAPI(store)
	h := NewTenantDatabase(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: properties})
	require.NoError(t, err)
	require.Equal(t, tenantID, id)
	waitTenant(t, h, native.OperationCreate)
	return h, api
}

func waitTenant(t *testing.T, h *TenantDatabase, op native.Operation) {
	for range 5 {
		progress, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, op)
		require.NoError(t, err)
		if progress.Done {
			return
		}
	}
	t.Fatalf("the %s didn't finish", op)
}

func Test_TenantDatabase_Identifier(t *testing.T) {
	h := NewTenantDatabase(newFakeAPI(awsfake.NewCloudControl()))
	id, err := h.Identifier(map[string]any{"DBInstanceIdentifier": "App-CDB", "TenantDBName": "PDB1"})
	require.NoError(t, err)
	require.Equal(t, tenantID, id, "neither name is case-sensitive")
	id, err = h.Identifier(map[string]any{"DBInstanceIdentifier": "app-cdb"})
	require.NoError(t, err)
	require.Empty(t, id)

	for _, bad := range []string{"app-cdb", "|pdb1", "app-cdb|"} {
		_, err := h.Read(t.Context(), native.RegionScope(region), bad)
		var failure *native.Failure
		require.ErrorAs(t, err, &failure, bad)
		require.True(t, failure.ClientError)
	}
}

func Test_TenantDatabase_Read(t *testing.T) {
	h, api := newTenant(t, with(tenant, map[string]any{"MasterUserPassword": nil, "ManageMasterUserPassword": true, "MasterUserSecretKmsKeyId": keyID}))
	properties, err := h.Read(t.Context(), native.RegionScope(region), tenantID)
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"DBInstanceIdentifier":     "app-cdb",
		"TenantDBName":             "pdb1",
		"MasterUsername":           "admin",
		"CharacterSetName":         "AL32UTF8",
		"NcharCharacterSetName":    "AL16UTF16",
		"ManageMasterUserPassword": true,
		"MasterUserSecret": map[string]any{
			"SecretArn":    "arn:aws:secretsmanager:us-west-2:123456789012:secret:rds!tdb-" + resourceID(tenantID),
			"SecretStatus": "active",
			"KmsKeyId":     keyID,
		},
		"TenantDatabaseARN":        arnPrefix + "db:app-cdb:pdb1",
		"TenantDatabaseResourceId": "tdb-" + resourceID(tenantID),
		"DbiResourceId":            "db-" + resourceID("app-cdb"),
		"Tags":                     []any{map[string]any{"Key": "owner", "Value": ""}, map[string]any{"Key": "team", "Value": "a"}},
	}, properties)

	_, err = h.Read(t.Context(), native.RegionScope(region), "app-cdb|missing")
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Read(t.Context(), native.RegionScope(region), "missing|pdb1")
	require.ErrorIs(t, err, native.ErrNotFound, "a missing instance has no tenant databases")
	api.errs["DescribeTenantDatabases"] = fault("TenantDatabaseNotFound")
	_, err = h.Read(t.Context(), native.RegionScope(region), tenantID)
	require.ErrorIs(t, err, native.ErrNotFound)
	api.errs["DescribeTenantDatabases"] = fault("ThrottlingException")
	_, err = h.Read(t.Context(), native.RegionScope(region), tenantID)
	require.ErrorContains(t, err, "ThrottlingException")
}

// recordingAPI records the ModifyTenantDatabase inputs it passes on.
type recordingAPI struct {
	API
	modifies []*rds.ModifyTenantDatabaseInput
}

func (r *recordingAPI) ModifyTenantDatabase(ctx context.Context, in *rds.ModifyTenantDatabaseInput, opts ...func(*rds.Options)) (*rds.ModifyTenantDatabaseOutput, error) {
	r.modifies = append(r.modifies, in)
	return r.API.ModifyTenantDatabase(ctx, in, opts...)
}

func Test_TenantDatabase_Update(t *testing.T) {
	update := func(t *testing.T, h *TenantDatabase, desired map[string]any, ops ...jsondiff.Operation) error {
		current, err := h.Read(t.Context(), native.RegionScope(region), tenantID)
		require.NoError(t, err)
		return h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: tenantID, Current: current, Desired: desired, Patch: ops})
	}
	replace := func(path string, value any) jsondiff.Operation {
		return jsondiff.Operation{Type: jsondiff.OperationReplace, Path: "/" + path, Value: value}
	}
	remove := func(path string) jsondiff.Operation {
		return jsondiff.Operation{Type: jsondiff.OperationRemove, Path: "/" + path}
	}

	t.Run("turning on RDS's management sends the key and no password", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		rec := &recordingAPI{API: api}
		h.api = rec
		desired := with(tenant, map[string]any{"MasterUserPassword": nil, "ManageMasterUserPassword": true, "MasterUserSecretKmsKeyId": keyID})
		require.NoError(t, update(t, h, desired, replace("ManageMasterUserPassword", true), remove("MasterUserPassword"), replace("MasterUserSecretKmsKeyId", keyID)))
		require.Len(t, rec.modifies, 1)
		require.True(t, aws.ToBool(rec.modifies[0].ManageMasterUserPassword))
		require.Nil(t, rec.modifies[0].MasterUserPassword)
		require.Equal(t, keyID, aws.ToString(rec.modifies[0].MasterUserSecretKmsKeyId))
		waitTenant(t, h, native.OperationUpdate)

		t.Run("removing ManageMasterUserPassword turns it off with the template's password", func(t *testing.T) {
			rec.modifies = nil
			require.NoError(t, update(t, h, tenant, remove("ManageMasterUserPassword"), replace("MasterUserPassword", "pass-one-1234")))
			require.Len(t, rec.modifies, 1)
			require.False(t, aws.ToBool(rec.modifies[0].ManageMasterUserPassword))
			require.NotNil(t, rec.modifies[0].ManageMasterUserPassword)
			require.Equal(t, "pass-one-1234", aws.ToString(rec.modifies[0].MasterUserPassword))
			require.Nil(t, rec.modifies[0].MasterUserSecretKmsKeyId)
		})
	})

	t.Run("turning management off sends an unchanged password too", func(t *testing.T) {
		h, api := newTenant(t, with(tenant, map[string]any{"MasterUserPassword": nil, "ManageMasterUserPassword": true}))
		rec := &recordingAPI{API: api}
		h.api = rec
		require.NoError(t, update(t, h, with(tenant, map[string]any{"ManageMasterUserPassword": false}), replace("ManageMasterUserPassword", false)))
		require.Equal(t, "pass-one-1234", aws.ToString(rec.modifies[0].MasterUserPassword))
	})

	t.Run("turning management off without a password fails with AWS's error", func(t *testing.T) {
		h, _ := newTenant(t, with(tenant, map[string]any{"MasterUserPassword": nil, "ManageMasterUserPassword": true}))
		err := update(t, h, with(tenant, map[string]any{"MasterUserPassword": nil}), remove("ManageMasterUserPassword"))
		require.ErrorContains(t, err, "MissingParameter")
	})

	t.Run("a removed password or key changes nothing", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		rec := &recordingAPI{API: api}
		h.api = rec
		require.NoError(t, update(t, h, with(tenant, map[string]any{"MasterUserPassword": nil}), remove("MasterUserPassword"), remove("MasterUserSecretKmsKeyId")))
		require.Empty(t, rec.modifies)
	})

	t.Run("a key sent again after RDS started managing the password needs no call", func(t *testing.T) {
		managed := with(tenant, map[string]any{"MasterUserPassword": nil, "ManageMasterUserPassword": true, "MasterUserSecretKmsKeyId": keyID})
		h, api := newTenant(t, managed)
		rec := &recordingAPI{API: api}
		h.api = rec
		for _, key := range []string{keyID, keyArn} {
			require.NoError(t, update(t, h, with(managed, map[string]any{"MasterUserSecretKmsKeyId": key}), replace("MasterUserSecretKmsKeyId", key)), key)
		}
		require.Empty(t, rec.modifies, "AWS already uses the key, and can't take it again")

		for _, key := range []string{"other-key", "alias/app-secret"} {
			err := update(t, h, with(managed, map[string]any{"MasterUserSecretKmsKeyId": key}), replace("MasterUserSecretKmsKeyId", key))
			var failure *native.Failure
			require.ErrorAs(t, err, &failure, key)
			require.True(t, failure.ClientError)
			require.Contains(t, failure.Message, keyID, "the message names the key AWS uses")
		}
		require.Empty(t, rec.modifies)
	})

	t.Run("a key without RDS's management is sent, so AWS rejects it", func(t *testing.T) {
		h, _ := newTenant(t, tenant)
		err := update(t, h, with(tenant, map[string]any{"MasterUserSecretKmsKeyId": keyID}), replace("MasterUserSecretKmsKeyId", keyID))
		require.ErrorContains(t, err, "InvalidParameterCombination")
	})

	t.Run("turning management off doesn't send the key", func(t *testing.T) {
		managed := with(tenant, map[string]any{"MasterUserPassword": nil, "ManageMasterUserPassword": true, "MasterUserSecretKmsKeyId": keyID})
		h, api := newTenant(t, managed)
		rec := &recordingAPI{API: api}
		h.api = rec
		desired := with(tenant, map[string]any{"ManageMasterUserPassword": false, "MasterUserSecretKmsKeyId": "other-key"})
		require.NoError(t, update(t, h, desired, replace("ManageMasterUserPassword", false), replace("MasterUserSecretKmsKeyId", "other-key")))
		require.Nil(t, rec.modifies[0].MasterUserSecretKmsKeyId)
	})

	t.Run("replacing a tag of 50 removes the old key first", func(t *testing.T) {
		many := []any{}
		for i := range maxTags {
			many = append(many, map[string]any{"Key": fmt.Sprintf("key-%02d", i), "Value": "v"})
		}
		h, api := newTenant(t, with(tenant, map[string]any{"Tags": many}))
		replaced := append([]any{map[string]any{"Key": "new-key", "Value": "v"}}, many[1:]...)
		require.NoError(t, update(t, h, with(tenant, map[string]any{"Tags": replaced}), replace("Tags", replaced)))
		stored := api.store.Resource(tenantDatabaseType, tenantID)
		require.Len(t, stored["Tags"], maxTags)
	})

	t.Run("a tenant database that is gone is not found", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		current, err := h.Read(t.Context(), native.RegionScope(region), tenantID)
		require.NoError(t, err)
		api.store.Remove(tenantDatabaseType, tenantID)
		err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(region), Identifier: tenantID, Current: current, Desired: tenant})
		require.ErrorIs(t, err, native.ErrNotFound)
	})

	t.Run("a failed read before any change applied none of the update", func(t *testing.T) {
		for name, readErr := range map[string]error{
			"server error": &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusServiceUnavailable}},
				Err:      &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "Service unavailable."},
			},
			"throttled": throttling(),
			"denied after an SDK retry": &retry.MaxAttemptsError{Attempt: 2, Err: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}},
				Err:      &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"},
			}},
		} {
			h, api := newTenant(t, tenant)
			current, err := h.Read(t.Context(), native.RegionScope(region), tenantID)
			require.NoError(t, err)
			api.errs["DescribeTenantDatabases"] = readErr
			api.errs["ModifyTenantDatabase"] = fmt.Errorf("unexpected call")
			err = h.Update(t.Context(), native.UpdateRequest{
				Scope: native.RegionScope(region), Identifier: tenantID, Current: current, Desired: with(tenant, map[string]any{"MasterUserPassword": "pass-two-5678"}),
				Patch: jsondiff.Patch{replace("MasterUserPassword", "pass-two-5678")},
			})
			var failure *native.Failure
			require.ErrorAs(t, err, &failure, name)
			require.Equal(t, native.OutcomeRejected, failure.Outcome, "%s: nothing was sent, so the last-applied values stay", name)
			require.Equal(t, name == "denied after an SDK retry", failure.ClientError, "%s: a read's last answer decides", name)
			require.Equal(t, name == "throttled", failure.Throttled, name)
		}
	})
}

func Test_TenantDatabase_DeleteToken(t *testing.T) {
	h := NewTenantDatabase(newFakeAPI(awsfake.NewCloudControl()))
	h.now = func() time.Time { return time.Date(2026, 11, 4, 21, 27, 51, 0, time.FixedZone("PST", -8*3600)) }
	hash := func(identifier string) string {
		sum := sha256.Sum256([]byte(identifier))
		return hex.EncodeToString(sum[:4])
	}
	for identifier, want := range map[string]string{
		tenantID:           "app-cdb-pdb1-final-20261105-052751-" + hash(tenantID),
		"app-cdb|PDB1":     "app-cdb-pdb1-final-20261105-052751-" + hash(tenantID),
		"app-cdb|pdb_1":    "app-cdb-pdb-1-final-20261105-052751-" + hash("app-cdb|pdb_1"),
		"app-cdb|_p$#d_":   "app-cdb-p-d-final-20261105-052751-" + hash("app-cdb|_p$#d_"),
		"app-cdb|$_":       "app-cdb-final-20261105-052751-" + hash("app-cdb|$_"),
		"app-cdb|pdb--two": "app-cdb-pdb-two-final-20261105-052751-" + hash("app-cdb|pdb--two"),
	} {
		token, err := h.DeleteToken(t.Context(), native.RegionScope(region), identifier)
		require.NoError(t, err)
		require.Equal(t, want, token, identifier)
		require.True(t, validSnapshotID(token), token)
	}

	// Names that read the same once sanitized and joined still get different snapshots.
	tokens := map[string]bool{}
	for _, identifier := range []string{"app-cdb|pdb", "app|cdb-pdb", "app-cdb|pdb_1", "app-cdb|pdb-1"} {
		token, err := h.DeleteToken(t.Context(), native.RegionScope(region), identifier)
		require.NoError(t, err)
		require.False(t, tokens[token], identifier)
		tokens[token] = true
	}

	_, err := h.DeleteToken(t.Context(), native.RegionScope(region), "app-cdb")
	require.Error(t, err)
}

func Test_TenantDatabase_Delete(t *testing.T) {
	t.Run("deletes with a final snapshot", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), tenantID))
		require.Len(t, api.snapshots, 1)
		progress, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationDelete)
		require.NoError(t, err)
		require.Equal(t, native.Progress{State: "deleting", Waiting: "deleted"}, progress)
		progress, err = h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationDelete)
		require.NoError(t, err)
		require.Equal(t, native.Progress{State: "instance backing-up", Waiting: "instance available"}, progress, "the tenant database is gone, but the instance is still busy")
		_, err = h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationDelete)
		require.ErrorIs(t, err, native.ErrNotFound)
		require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(region), tenantID), native.ErrNotFound)
	})

	t.Run("a tenant database AWS is already deleting needs no call", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), tenantID, "snap-one"))
		api.errs["DeleteTenantDatabase"] = fmt.Errorf("unexpected call")
		require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), tenantID, "snap-one"))
		require.Equal(t, []string{"snap-one"}, api.snapshots, "a retried delete takes no second snapshot")
	})

	t.Run("a delete AWS rejects for a delete that started since the read succeeds", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		api.errs["DeleteTenantDatabase"] = fault("InvalidDBInstanceState")
		h.api = deleteRace{API: api, reads: new(int)}
		require.NoError(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), tenantID, "snap-one"))
	})

	t.Run("a retried delete whose check read is throttled has an unknown outcome", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		api.errs["DeleteTenantDatabase"] = &retry.MaxAttemptsError{Attempt: 2, Err: fault("InvalidDBInstanceState")}
		h.api = throttledReread{API: api, reads: new(int)}
		err := h.DeleteWithToken(t.Context(), native.RegionScope(region), tenantID, "snap-one")
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomeUnknown, failure.Outcome, "an earlier attempt may have started the delete")
		require.True(t, failure.Throttled)
		require.False(t, failure.ClientError)
		require.Contains(t, failure.Message, "whether an earlier attempt started the delete")

		h.api = goneOnReread{API: api, reads: new(int)}
		api.errs["DeleteTenantDatabase"] = &retry.MaxAttemptsError{Attempt: 2, Err: fault("InvalidDBInstanceState")}
		require.ErrorIs(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), tenantID, "snap-one"), native.ErrNotFound, "a tenant database gone by the check read is deleted")

		h.api = throttledReread{API: api, reads: new(int)}
		api.errs["DeleteTenantDatabase"] = fault("InvalidDBInstanceState")
		require.ErrorContains(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), tenantID, "snap-one"), "Throttling", "without a retry, the read's error is returned")
	})

	t.Run("a check read denied after its own SDK retry is AWS's answer", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		api.errs["DeleteTenantDatabase"] = fault("InvalidDBInstanceState")
		h.api = deniedReread{API: api, reads: new(int)}
		err := h.DeleteWithToken(t.Context(), native.RegionScope(region), tenantID, "snap-one")
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.True(t, failure.ClientError, "the read changed nothing, so its retry doesn't make the delete's outcome unknown")
		require.Equal(t, native.OutcomeRejected, failure.Outcome)
	})

	t.Run("the instance's only tenant database can't be deleted", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		instance := api.store.Resource(instanceType, "app-cdb")
		instance["InitialTenants"] = 0
		api.store.Put(instanceType, "app-cdb", instance)
		require.ErrorContains(t, h.Delete(t.Context(), native.RegionScope(region), tenantID), "InvalidParameterCombination")
		require.Empty(t, api.snapshots)
	})

	t.Run("a final snapshot needs the tenant database available", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		api.status[tenantID] = "backing-up"
		requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), tenantID), `the tenant database "pdb1" of the DB instance "app-cdb" is backing-up`)
		require.Empty(t, api.snapshots)
	})
}

// deleteRace reports the tenant database as available to the handler's first read and deleting after it, as when a
// delete starts between the read and the handler's call.
type deleteRace struct {
	API
	reads *int
}

func (d deleteRace) DescribeTenantDatabases(ctx context.Context, in *rds.DescribeTenantDatabasesInput, opts ...func(*rds.Options)) (*rds.DescribeTenantDatabasesOutput, error) {
	out, err := d.API.DescribeTenantDatabases(ctx, in, opts...)
	if err == nil {
		*d.reads++
		out.TenantDatabases[0].Status = aws.String(map[bool]string{true: "available", false: "deleting"}[*d.reads == 1])
	}
	return out, err
}

// throttledReread throttles every read of the tenant database after the handler's first, as RDS does when the account
// makes too many calls.
type throttledReread struct {
	API
	reads *int
}

func (d throttledReread) DescribeTenantDatabases(ctx context.Context, in *rds.DescribeTenantDatabasesInput, opts ...func(*rds.Options)) (*rds.DescribeTenantDatabasesOutput, error) {
	*d.reads++
	if *d.reads > 1 {
		return nil, throttling()
	}
	return d.API.DescribeTenantDatabases(ctx, in, opts...)
}

// deniedReread denies every read after the handler's first, with a 403 the SDK got on a retry.
type deniedReread struct {
	API
	reads *int
}

func (d deniedReread) DescribeTenantDatabases(ctx context.Context, in *rds.DescribeTenantDatabasesInput, opts ...func(*rds.Options)) (*rds.DescribeTenantDatabasesOutput, error) {
	*d.reads++
	if *d.reads > 1 {
		return nil, &retry.MaxAttemptsError{Attempt: 2, Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}},
			Err:      &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"},
		}}
	}
	return d.API.DescribeTenantDatabases(ctx, in, opts...)
}

// throttling returns RDS's answer to a call it throttled, as the SDK reports it.
func throttling() error {
	return &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}},
		Err:      &smithy.GenericAPIError{Code: "Throttling", Message: "Rate exceeded"},
	}
}

// goneOnReread reports the tenant database as gone to every read after the handler's first, as when an earlier attempt
// of a delete finished.
type goneOnReread struct {
	API
	reads *int
}

func (d goneOnReread) DescribeTenantDatabases(ctx context.Context, in *rds.DescribeTenantDatabasesInput, opts ...func(*rds.Options)) (*rds.DescribeTenantDatabasesOutput, error) {
	*d.reads++
	if *d.reads > 1 {
		return &rds.DescribeTenantDatabasesOutput{}, nil
	}
	return d.API.DescribeTenantDatabases(ctx, in, opts...)
}

func Test_TenantDatabase_List(t *testing.T) {
	h, api := newTenant(t, tenant)
	addInstance(api.store, "other-cdb")
	for _, name := range []string{"pdb2", "pdb3"} {
		_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(tenant, map[string]any{"DBInstanceIdentifier": "other-cdb", "TenantDBName": name})})
		require.NoError(t, err)
		_, err = api.DescribeDBInstances(t.Context(), &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String("other-cdb")})
		require.NoError(t, err, "RDS changes one tenant database of an instance at a time")
	}
	resources, err := h.List(t.Context(), native.RegionScope(region))
	require.NoError(t, err)
	ids := []string{}
	for _, r := range resources {
		ids = append(ids, r.Identifier)
		require.NotContains(t, r.Properties, "MasterUserPassword")
	}
	require.Equal(t, []string{tenantID, "other-cdb|pdb2", "other-cdb|pdb3"}, ids, "List reads every page")

	api.errs["DescribeTenantDatabases"] = fault("ThrottlingException")
	_, err = h.List(t.Context(), native.RegionScope(region))
	require.ErrorContains(t, err, "ThrottlingException")
}

func Test_TenantDatabase_Progress(t *testing.T) {
	h, _ := newTenant(t, tenant)
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{
		Scope: native.RegionScope(region), Identifier: tenantID, Desired: with(tenant, map[string]any{"MasterUserPassword": "pass-two-5678"}),
		Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/MasterUserPassword", Value: "pass-two-5678"}},
	}))
	progress, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "modifying", Waiting: "available"}, progress, "a pending password isn't applied yet")
	progress, err = h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "instance backing-up", Waiting: "instance available"}, progress, "the instance is still busy")
	progress, err = h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	require.False(t, pending(&types.TenantDatabase{}))
	require.True(t, pending(&types.TenantDatabase{PendingModifiedValues: &types.TenantDatabasePendingModifiedValues{TenantDBName: aws.String("pdb2")}}))
	require.True(t, pending(&types.TenantDatabase{MasterUserSecret: &types.MasterUserSecret{SecretStatus: aws.String("creating")}}), "a secret RDS is making isn't applied yet")
	require.False(t, pending(&types.TenantDatabase{MasterUserSecret: &types.MasterUserSecret{SecretStatus: aws.String("Active")}}))
}

func Test_TenantDatabase_Errors(t *testing.T) {
	h, api := newTenant(t, tenant)
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(tenant, map[string]any{"MasterUsername": 5})})
	require.ErrorContains(t, err, "MasterUsername", "a value of the wrong type is rejected before any call")

	api.errs["CreateTenantDatabase"] = fault("TenantDatabaseQuotaExceeded")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(region), Properties: with(tenant, map[string]any{"TenantDBName": "pdb2"})})
	require.ErrorContains(t, err, "TenantDatabaseQuotaExceeded")

	require.Error(t, h.Delete(t.Context(), native.RegionScope(region), "app-cdb"), "an identifier without a tenant database name is rejected")

	api.errs["DeleteTenantDatabase"] = fault("InvalidDBInstanceState")
	h.api = deleteGone{API: api, store: api}
	require.ErrorIs(t, h.DeleteWithToken(t.Context(), native.RegionScope(region), tenantID, "snap-one"), native.ErrNotFound, "a tenant database deleted since the read is not found")
}

// deleteGone removes the tenant database before DeleteTenantDatabase, as when another delete finishes between the
// handler's read and its call.
type deleteGone struct {
	API
	store *fakeAPI
}

func (d deleteGone) DeleteTenantDatabase(ctx context.Context, in *rds.DeleteTenantDatabaseInput, opts ...func(*rds.Options)) (*rds.DeleteTenantDatabaseOutput, error) {
	d.store.store.Remove(tenantDatabaseType, tenantID)
	return d.API.DeleteTenantDatabase(ctx, in, opts...)
}

func Test_TenantDatabase_ProgressSecret(t *testing.T) {
	h, api := newTenant(t, tenant)
	rec := &recordingAPI{API: api}
	h.api = rec
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{
		Scope: native.RegionScope(region), Identifier: tenantID,
		Desired: with(tenant, map[string]any{"MasterUserPassword": nil, "ManageMasterUserPassword": true}),
		Patch:   jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/ManageMasterUserPassword", Value: true}},
	}))
	progress, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "available", Waiting: "available"}, progress, "RDS reports the tenant database available while it still makes the secret")
	waitTenant(t, h, native.OperationUpdate)
	properties, err := h.Read(t.Context(), native.RegionScope(region), tenantID)
	require.NoError(t, err)
	require.Equal(t, "active", properties["MasterUserSecret"].(map[string]any)["SecretStatus"])
}

func Test_TenantDatabase_instanceBusy(t *testing.T) {
	for status, busy := range map[string]bool{
		"available": false, "Available": false, "backing-up": true, "modifying": true, "rebooting": true,
		"a-status-rds-adds-later": true, "storage-optimization": false, "storage-initialization": false, "stopped": false, "deleting": false, "storage-full": false,
		"incompatible-parameters": false, "inaccessible-encryption-credentials": false, "failed": false,
	} {
		require.Equal(t, busy, instanceBusyStates.Busy(status), status)
	}
}

func Test_TenantDatabase_InstanceGoneOrUnreadable(t *testing.T) {
	h, api := newTenant(t, tenant)
	api.errs["DescribeDBInstances"] = fault("ThrottlingException")
	_, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationCreate)
	require.ErrorContains(t, err, "ThrottlingException", "UCP reads again rather than finish while it can't tell")

	api.errs["DescribeDBInstances"] = fault("DBInstanceNotFound")
	progress, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)

	_, err = h.instanceProgress(t.Context(), region, "app-cdb", nil)
	require.Error(t, err, "an identifier without a tenant database name is rejected")
}

func Test_TenantDatabase_WhenInstanceFree(t *testing.T) {
	busy := func(api *fakeAPI, status string) {
		instance := api.store.Resource(instanceType, "app-cdb")
		instance["Status"] = status
		api.store.Put(instanceType, "app-cdb", instance)
	}
	second := native.CreateRequest{Scope: native.RegionScope(region), Properties: with(tenant, map[string]any{"TenantDBName": "pdb2"})}

	t.Run("a second tenant database while RDS backs the instance up waits, then deploys", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		busy(api, "backing-up")
		_, err := h.Create(t.Context(), second)
		requireNotReady(t, err, `the DB instance "app-cdb" is backing-up`)
		require.Nil(t, api.store.Resource(tenantDatabaseType, "app-cdb|pdb2"), "nothing is sent while the instance is busy")
		_, err = h.Create(t.Context(), second)
		require.NoError(t, err, "the instance is free once RDS finished the backup")
	})

	t.Run("a call RDS rejects while another tenant database changes waits", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		rejects := 1
		h.api = busyOnce{API: api, rejects: &rejects, tenant: "modifying"}
		_, err := h.Create(t.Context(), second)
		requireNotReady(t, err, `the tenant database "pdb1" of the DB instance "app-cdb" is modifying`)
		_, err = h.Create(t.Context(), second)
		require.NoError(t, err)
	})

	t.Run("a call RDS rejects while nothing reads as busy keeps RDS's error", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		rejects := 1
		h.api = busyOnce{API: api, rejects: &rejects}
		_, err := h.Create(t.Context(), second)
		requireRDSError(t, err, "InvalidDBInstanceState")
	})

	t.Run("a failed read of the tenant databases after RDS's rejection keeps RDS's error", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		rejects := 1
		h.api = busyOnce{API: api, rejects: &rejects, tenant: "modifying", tenantReadErr: throttling()}
		_, err := h.Create(t.Context(), second)
		requireRDSError(t, err, "InvalidDBInstanceState")
	})

	t.Run("a call RDS rejects because the instance became busy after the read waits", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		rejects := 1
		h.api = busyOnce{API: api, rejects: &rejects, status: "modifying"}
		_, err := h.Create(t.Context(), second)
		requireNotReady(t, err, `the DB instance "app-cdb" is modifying`)
	})

	t.Run("a call RDS rejects after the instance stopped keeps RDS's error", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		rejects := 1
		h.api = busyOnce{API: api, rejects: &rejects, status: "stopped"}
		_, err := h.Create(t.Context(), second)
		requireRDSError(t, err, "InvalidDBInstanceState")
	})

	t.Run("a retried call RDS rejects keeps its error", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		rejects := 1
		h.api = busyOnce{API: api, rejects: &rejects, retried: true}
		_, err := h.Create(t.Context(), second)
		requireRDSError(t, err, "InvalidDBInstanceState")
	})

	t.Run("a failed read after RDS's rejection keeps RDS's error", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		rejects := 1
		h.api = busyOnce{API: api, rejects: &rejects, readErr: throttling()}
		_, err := h.Create(t.Context(), second)
		requireRDSError(t, err, "InvalidDBInstanceState")
	})

	t.Run("updates and deletes check the instance too", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		busy(api, "modifying")
		api.errs["ModifyTenantDatabase"] = fmt.Errorf("unexpected call")
		api.errs["DeleteTenantDatabase"] = fmt.Errorf("unexpected call")
		err := h.Update(t.Context(), native.UpdateRequest{
			Scope: native.RegionScope(region), Identifier: tenantID, Desired: with(tenant, map[string]any{"ManageMasterUserPassword": true}),
			Patch: jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/ManageMasterUserPassword", Value: true}},
		})
		requireNotReady(t, err, `the DB instance "app-cdb" is modifying`)
		require.False(t, notReadyOf(err).WriteOnly, "the call sends no write-only value, so UCP waits")
		requireNotReady(t, h.Delete(t.Context(), native.RegionScope(region), tenantID), `the DB instance "app-cdb" is modifying`)
	})

	t.Run("an update that sends a write-only value is marked, so UCP answers 409", func(t *testing.T) {
		managed := with(tenant, map[string]any{"MasterUserPassword": nil, "ManageMasterUserPassword": true})
		for _, tt := range []struct {
			name    string
			from    map[string]any
			request native.UpdateRequest
		}{
			{
				// The password's fingerprint is unchanged, so the patch doesn't hold it, but turning management off
				// sends it.
				name: "the password, to turn management off",
				from: managed,
				request: native.UpdateRequest{
					Desired: with(tenant, map[string]any{"ManageMasterUserPassword": false}),
					Patch:   jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/ManageMasterUserPassword", Value: false}},
				},
			},
			{
				name: "a new password",
				from: tenant,
				request: native.UpdateRequest{
					Desired: with(tenant, map[string]any{"MasterUserPassword": "pass-two-5678"}),
					Patch:   jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/MasterUserPassword", Value: "pass-two-5678"}},
				},
			},
			{
				// The key applies only to the call that turns management on, which sends it whatever the patch holds.
				name: "the key, to turn management on",
				from: tenant,
				request: native.UpdateRequest{
					Desired: with(tenant, map[string]any{"ManageMasterUserPassword": true, "MasterUserSecretKmsKeyId": keyID}),
					Patch:   jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/ManageMasterUserPassword", Value: true}},
				},
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				h, api := newTenant(t, tt.from)
				tt.request.Scope, tt.request.Identifier = native.RegionScope(region), tenantID
				busy(api, "backing-up")
				err := h.Update(t.Context(), tt.request)
				requireNotReady(t, err, `the DB instance "app-cdb" is backing-up`)
				require.True(t, notReadyOf(err).WriteOnly)

				busy(api, "available")
				rejects := 1
				h.api = busyOnce{API: api, rejects: &rejects, status: "modifying"}
				err = h.Update(t.Context(), tt.request)
				requireNotReady(t, err, `the DB instance "app-cdb" is modifying`)
				require.True(t, notReadyOf(err).WriteOnly, "RDS rejected the call after the read")
			})
		}
	})

	t.Run("a tag-only update is sent while the instance is busy, and waits if RDS rejects it", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		retag := native.UpdateRequest{
			Scope: native.RegionScope(region), Identifier: tenantID, Current: tenant, Desired: with(tenant, map[string]any{"Tags": tags("team", "b")}),
			Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/Tags", Value: tags("team", "b")}},
		}
		busy(api, "modifying")
		require.NoError(t, h.Update(t.Context(), retag), "RDS decides")

		api.errs["RemoveTagsFromResource"] = fault("InvalidDBInstanceState")
		err := h.Update(t.Context(), retag)
		requireNotReady(t, err, `the DB instance "app-cdb" is modifying`)
		require.False(t, notReadyOf(err).WriteOnly)
	})

	t.Run("a tag call rejected after the password changed fails instead of waiting", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		api.errs["RemoveTagsFromResource"] = fault("InvalidDBInstanceState")
		err := h.Update(t.Context(), native.UpdateRequest{
			Scope: native.RegionScope(region), Identifier: tenantID, Current: tenant,
			Desired: with(tenant, map[string]any{"ManageMasterUserPassword": true, "Tags": tags("team", "b")}),
			Patch: jsondiff.Patch{
				{Type: jsondiff.OperationAdd, Path: "/ManageMasterUserPassword", Value: true},
				{Type: jsondiff.OperationReplace, Path: "/Tags", Value: tags("team", "b")},
			},
		})
		requireRDSError(t, err, "InvalidDBInstanceState")
		var failure *native.Failure
		require.ErrorAs(t, err, &failure)
		require.Equal(t, native.OutcomePartial, failure.Outcome, "AWS changed the password's management")
	})

	t.Run("an instance that won't be available gets RDS's error", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		busy(api, "stopped")
		_, err := h.Create(t.Context(), second)
		requireRDSError(t, err, "InvalidDBInstanceState")
	})

	t.Run("storage optimization leaves the instance available", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		busy(api, "storage-optimization")
		_, err := h.Create(t.Context(), second)
		require.NoError(t, err)
	})

	t.Run("an instance that is gone or unreadable fails", func(t *testing.T) {
		h, api := newTenant(t, tenant)
		api.errs["DescribeDBInstances"] = fault("ThrottlingException")
		_, err := h.Create(t.Context(), second)
		require.ErrorContains(t, err, "ThrottlingException")
		api.errs["DescribeDBInstances"] = fault("DBInstanceNotFound")
		_, err = h.Create(t.Context(), second)
		require.ErrorIs(t, err, native.ErrNotFound)
	})
}

func Test_TenantDatabase_Options(t *testing.T) {
	require.Equal(t, readyTimeout, NewTenantDatabase(nil).Options().ReadyTimeout, "a call while the instance is busy waits")
}

// requireNotReady requires err to be NotReady, so UCP waits for the instance, with reason in its reason.
func requireNotReady(t *testing.T, err error, reason string) {
	t.Helper()
	require.NotNil(t, notReadyOf(err), "%v", err)
	require.Contains(t, notReadyOf(err).Reason, reason)
}

// notReadyOf returns the NotReady in err, or nil.
func notReadyOf(err error) *native.NotReady {
	var notReady *native.NotReady
	if errors.As(err, &notReady) {
		return notReady
	}
	return nil
}

// requireRDSError requires err to be RDS's error with the code, not NotReady.
func requireRDSError(t *testing.T, err error, code string) {
	t.Helper()
	require.Nil(t, notReadyOf(err), "%v", err)
	require.ErrorContains(t, err, code)
}

// busyOnce rejects the next rejects calls of CreateTenantDatabase and ModifyTenantDatabase with
// InvalidDBInstanceState, as RDS does when another change starts between the handler's read of the instance and its
// call. When status is set, the instance reads as status after the rejection, and when tenant is set, the tenant
// database pdb1 does. When retried is true, the rejection is the SDK's last attempt of several. When readErr or
// tenantReadErr is set, every read of the instance or of tenant databases after the rejection fails with it.
type busyOnce struct {
	API
	rejects       *int
	status        string
	tenant        string
	retried       bool
	readErr       error
	tenantReadErr error
}

func (b busyOnce) reject() error {
	*b.rejects--
	if b.status != "" {
		store := b.API.(*fakeAPI).store
		instance := store.Resource(instanceType, "app-cdb")
		instance["Status"] = b.status
		store.Put(instanceType, "app-cdb", instance)
	}
	if b.tenant != "" {
		b.API.(*fakeAPI).status[tenantID] = b.tenant
	}
	if b.readErr != nil {
		b.API.(*fakeAPI).errs["DescribeDBInstances"] = b.readErr
	}
	if b.tenantReadErr != nil {
		b.API.(*fakeAPI).errs["DescribeTenantDatabases"] = b.tenantReadErr
	}
	if b.retried {
		return &retry.MaxAttemptsError{Attempt: 2, Err: fault("InvalidDBInstanceState")}
	}
	return fault("InvalidDBInstanceState")
}

func (b busyOnce) CreateTenantDatabase(ctx context.Context, in *rds.CreateTenantDatabaseInput, opts ...func(*rds.Options)) (*rds.CreateTenantDatabaseOutput, error) {
	if *b.rejects > 0 {
		return nil, b.reject()
	}
	return b.API.CreateTenantDatabase(ctx, in, opts...)
}

func (b busyOnce) ModifyTenantDatabase(ctx context.Context, in *rds.ModifyTenantDatabaseInput, opts ...func(*rds.Options)) (*rds.ModifyTenantDatabaseOutput, error) {
	if *b.rejects > 0 {
		return nil, b.reject()
	}
	return b.API.ModifyTenantDatabase(ctx, in, opts...)
}

// setSecretStatus sets the status of the secret RDS manages for the tenant database pdb1.
func setSecretStatus(api *fakeAPI, status string) {
	t := api.store.Resource(tenantDatabaseType, tenantID)
	t["MasterUserSecret"].(map[string]any)["SecretStatus"] = status
	api.store.Put(tenantDatabaseType, tenantID, t)
}

func Test_TenantDatabase_ProgressSecretStatus(t *testing.T) {
	managed := with(tenant, map[string]any{"MasterUserPassword": nil, "ManageMasterUserPassword": true})
	for _, op := range []native.Operation{native.OperationCreate, native.OperationUpdate} {
		t.Run(string(op), func(t *testing.T) {
			h, api := newTenant(t, managed)
			for _, status := range []string{"creating", "rotating", "Rotating"} {
				setSecretStatus(api, status)
				progress, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, op)
				require.NoError(t, err)
				require.Equal(t, native.Progress{State: "available", Waiting: "available"}, progress, "a %s secret passes on its own", status)
			}

			setSecretStatus(api, "impaired")
			progress, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, op)
			require.NoError(t, err)
			require.True(t, progress.Done, "an impaired secret doesn't pass on its own, so the operation doesn't wait for it")
			require.NotNil(t, progress.Failure)
			require.Equal(t, native.OutcomeApplied, progress.Failure.Outcome, "AWS applied the change, so the next deploy doesn't send it again")
			require.True(t, progress.Failure.ClientError)
			require.Contains(t, progress.Failure.Message, "impaired")
			require.Contains(t, progress.Failure.Message, "ManageMasterUserPassword")
			require.Contains(t, progress.Failure.Message, "arn:aws:secretsmanager:", "the message names the secret")

			setSecretStatus(api, "a-status-rds-adds-later")
			progress, err = h.Progress(t.Context(), native.RegionScope(region), tenantID, op)
			require.NoError(t, err)
			require.Equal(t, native.Progress{Done: true, State: "available"}, progress, "a status RDS adds later doesn't hold the operation until its timeout")

			setSecretStatus(api, "active")
			progress, err = h.Progress(t.Context(), native.RegionScope(region), tenantID, op)
			require.NoError(t, err)
			require.Equal(t, native.Progress{Done: true, State: "available"}, progress)
		})
	}

	t.Run("an impaired secret waits for a busy instance first", func(t *testing.T) {
		h, api := newTenant(t, managed)
		setSecretStatus(api, "impaired")
		instance := api.store.Resource(instanceType, "app-cdb")
		instance["Status"] = "backing-up"
		api.store.Put(instanceType, "app-cdb", instance)
		progress, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationUpdate)
		require.NoError(t, err)
		require.Equal(t, native.Progress{State: "instance backing-up", Waiting: "instance available"}, progress)
	})

	t.Run("a delete doesn't check the secret", func(t *testing.T) {
		h, api := newTenant(t, managed)
		setSecretStatus(api, "impaired")
		require.NoError(t, h.Delete(t.Context(), native.RegionScope(region), tenantID))
		progress, err := h.Progress(t.Context(), native.RegionScope(region), tenantID, native.OperationDelete)
		require.NoError(t, err)
		require.Nil(t, progress.Failure)
	})
}

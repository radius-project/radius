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

package awsproxy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/retry"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	// encodedType has a native handler whose identifier is Name in lowercase, while its schema's primary identifier
	// is Id, which a read returns with the same value, like a DocumentDB cluster.
	encodedType = "AWS::Test::Encoded"
	encodedPath = providers + "AWS.Test/Encoded/app-encoded"
)

func init() {
	harnessSchemas[encodedType] = `{"primaryIdentifier": ["/properties/Id"]}`
}

// newKeepHarness returns a harness whose nativeType and assignedType handlers send a delete token, like a DocumentDB
// cluster's final snapshot, in a region where Cloud Control can create both types. The handlers switch to Cloud
// Control there until keep is called, as an older UCP did for every type.
func newKeepHarness(t *testing.T) *nativeHarness {
	h := newNativeHarness(t)
	catalog := schemas.Catalog{Native: map[string]string{nativeType: nativeSchemas[nativeType], assignedType: nativeSchemas[assignedType]}}
	registry, err := native.NewRegistry(catalog, h.fake.DeleteTokens(), h.assigned.DeleteTokens())
	require.NoError(t, err)
	h.native = registry
	h.provisioningTypes[nativeType] = cftypes.ProvisioningTypeFullyMutable
	h.provisioningTypes[assignedType] = cftypes.ProvisioningTypeFullyMutable
	return h
}

// keep makes both handlers keep their types where Cloud Control can create them, as this UCP does.
func (h *nativeHarness) keep() {
	h.fake.Opts.Routing = native.KeepNative
	h.assigned.Opts.Routing = native.KeepNative
	h.fake.Calls()
	h.assigned.Calls()
	h.cc.Calls()
}

// requireDeletedWithToken finishes the queued delete and requires the native handler to have deleted the resource
// with one delete token, and Cloud Control to have deleted nothing.
func (h *nativeHarness) requireDeletedWithToken(fake *nativefake.Handler, path string) {
	h.t.Helper()
	for _, result := range h.finish() {
		require.Nil(h.t, result.Error)
	}
	require.Nil(h.t, h.record(path))
	require.Equal(h.t, 1, fake.Copies(), "the native delete takes one copy, such as a final snapshot")
	require.NotContains(h.t, operations(h.cc.Calls()), "DeleteResource")
}

func Test_Native_KeepNative(t *testing.T) {
	t.Run("a kept type uses its native handler where Cloud Control can create it", func(t *testing.T) {
		h := newKeepHarness(t)
		h.keep()
		h.deploy(nativePath, nativeProperties(1))
		require.Equal(t, []string{"Read", "Create"}, methods(h.fake.Calls()))
		require.Empty(t, h.cc.Calls())
		require.Equal(t, records.HandlerNative, h.record(nativePath).Properties.Handler)

		require.Equal(t, http.StatusAccepted, h.delete(nativePath, testOwner).status)
		h.requireDeletedWithToken(h.fake, nativePath)
	})

	t.Run("a type that switches still uses Cloud Control where it can create it", func(t *testing.T) {
		h := newKeepHarness(t)
		h.deploy(nativePath, nativeProperties(1))
		require.Equal(t, http.StatusAccepted, h.delete(nativePath, testOwner).status)
		h.finish()
		require.Empty(t, h.fake.Calls())
		require.Equal(t, []string{"GetResource", "CreateResource", "DeleteResource"}, operations(h.cc.Calls()))
		require.Zero(t, h.fake.Copies())
	})

	t.Run("a resource Cloud Control created moves to the native handler", func(t *testing.T) {
		h := newKeepHarness(t)
		h.deploy(nativePath, nativeProperties(1))
		require.Empty(t, h.record(nativePath).Properties.Handler, "Cloud Control created it")
		h.keep()

		resp := h.get(nativePath)
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"Read"}, methods(h.fake.Calls()))

		resp = h.put(nativePath, nativeProperties(1))
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, []string{"Read"}, methods(h.fake.Calls()), "the unchanged template writes nothing to AWS")

		// The first delete call fails before it reaches AWS, so the retry must send the same delete token.
		h.fake.Errors["Delete"] = nativefake.ServerError("InternalFailure", "unavailable")
		resp = h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusInternalServerError, resp.status, resp.raw)
		require.Equal(t, "app-native-final-1", h.record(nativePath).Properties.DeleteToken)
		delete(h.fake.Errors, "Delete")

		resp = h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		rec := h.record(nativePath)
		require.Equal(t, "app-native-final-1", rec.Properties.DeleteToken, "the retry sends the same token")
		require.Equal(t, records.HandlerNative, rec.Properties.Handler)
		h.requireDeletedWithToken(h.fake, nativePath)
		require.Empty(t, h.cc.Calls())
	})
}

// Test_Native_KeepNative_PendingOperations covers records whose operation hasn't finished when a type moves to its
// native handler, or away from it. An operation AWS accepted finishes with the handler that started it, and so does
// finding a first create. A new delete after that uses the handler routing picks.
func Test_Native_KeepNative_PendingOperations(t *testing.T) {
	// loseCloudControlCreate sends a PUT whose Cloud Control create reaches AWS while UCP fails to save the result, as
	// when UCP stops, so the record has the create's client token, and the identifier only when the template gave it.
	// It makes the record stale, so the next request resumes it.
	loseCloudControlCreate := func(h *nativeHarness, path string, properties map[string]any) {
		h.t.Helper()
		allow := 1
		inner := h.db
		h.db = saveFailingDB{Client: inner, allow: &allow, err: errors.New("database is down")}
		require.Equal(h.t, http.StatusInternalServerError, h.put(path, properties).status)
		h.db = inner
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }
		h.t.Cleanup(func() { records.Now = time.Now })
		rec := h.record(path)
		require.Empty(h.t, rec.Properties.Handler, "Cloud Control started the create")
		require.NotEmpty(h.t, rec.Properties.ClientToken)
		h.keep()
	}

	t.Run("a delete finds a create Cloud Control started, then deletes natively", func(t *testing.T) {
		h := newKeepHarness(t)
		loseCloudControlCreate(h, assignedPath, map[string]any{"Size": 1})
		require.Empty(t, h.record(assignedPath).Properties.AWSIdentifier)

		resp := h.delete(assignedPath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()), "Cloud Control finds the create it started")
		rec := h.record(assignedPath)
		require.Equal(t, records.HandlerNative, rec.Properties.Handler)
		require.NotEmpty(t, rec.Properties.DeleteToken)
		records.Now = time.Now
		h.requireDeletedWithToken(h.assigned, assignedPath)
		require.Zero(t, h.cc.Count(assignedType))
	})

	t.Run("a delete that can't save the native handler sends nothing, and the next delete sends it natively", func(t *testing.T) {
		h := newKeepHarness(t)
		loseCloudControlCreate(h, assignedPath, map[string]any{"Size": 1})
		inner := h.db
		// Resuming the create, the reservation, and the found create save; saving the native handler loses a race.
		h.failSavesAfter(3, &database.ErrConcurrency{})

		resp := h.delete(assignedPath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "at the same time")
		require.Empty(t, h.assigned.Calls())
		require.NotContains(t, operations(h.cc.Calls()), "DeleteResource")
		h.db = inner
		rec := h.record(assignedPath)
		require.NotEmpty(t, rec.Properties.AWSIdentifier)
		require.Empty(t, rec.Properties.Handler)

		// The reservation stays until it goes stale, and the next delete resumes it.
		records.Now = func() time.Time { return time.Now().Add(2 * (records.StaleAfter + time.Minute)) }
		resp = h.delete(assignedPath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		records.Now = time.Now
		h.requireDeletedWithToken(h.assigned, assignedPath)
	})

	t.Run("a delete waits for a create Cloud Control is still running, then deletes natively", func(t *testing.T) {
		h := newKeepHarness(t)
		h.cc.PendingReads = 1
		loseCloudControlCreate(h, assignedPath, map[string]any{"Size": 1})

		resp := h.delete(assignedPath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "still running in AWS. Delete again when it finishes.")
		require.Empty(t, h.record(assignedPath).Properties.Handler, "Cloud Control finishes its create")
		records.Now = time.Now
		for _, result := range h.finish() {
			require.Nil(t, result.Error)
		}
		require.Empty(t, h.assigned.Calls())

		resp = h.delete(assignedPath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		h.requireDeletedWithToken(h.assigned, assignedPath)
	})

	t.Run("a delete of a create Cloud Control started, whose identifier the template gave, deletes natively", func(t *testing.T) {
		h := newKeepHarness(t)
		loseCloudControlCreate(h, nativePath, nativeProperties(1))
		rec := h.record(nativePath)
		require.Equal(t, "app-native", rec.Properties.AWSIdentifier)

		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		require.Empty(t, h.cc.Calls(), "the native handler finds the cluster, so nothing sends the create again")
		require.Equal(t, []string{"Delete"}, writes(h.fake.Calls()))
		records.Now = time.Now
		h.requireDeletedWithToken(h.fake, nativePath)
	})

	t.Run("a delete waits natively for a create Cloud Control started that is still creating", func(t *testing.T) {
		h := newKeepHarness(t)
		loseCloudControlCreate(h, nativePath, nativeProperties(1))
		h.fake.SetRunning("app-native", native.OperationCreate, 3)

		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "still running in AWS. Delete again when it finishes.")
		require.Empty(t, h.cc.Calls())
		rec := h.record(nativePath)
		require.Equal(t, records.HandlerNative, rec.Properties.Handler, "the native handler waits for the cluster")
		require.NotEmpty(t, rec.Properties.ClientToken, "a PUT can't take the create as finished")
		records.Now = time.Now
		for _, result := range h.finish() {
			require.Nil(t, result.Error)
		}
		require.Empty(t, h.record(nativePath).Properties.ClientToken)

		resp = h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		h.requireDeletedWithToken(h.fake, nativePath)
	})

	t.Run("a delete waits for a create Cloud Control accepted and hasn't started, whose identifier the template gave", func(t *testing.T) {
		h := newKeepHarness(t)
		h.cc.PendingReads = 1
		loseCloudControlCreate(h, nativePath, nativeProperties(1))
		// Cloud Control accepted the create, but it is PENDING, so AWS has no cluster yet.
		created := h.cc.Resource(nativeType, "app-native")
		h.cc.Remove(nativeType, "app-native")

		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "still running in AWS. Delete again when it finishes.")
		require.Equal(t, []string{"CreateResource"}, operations(h.cc.Calls()), "Cloud Control finds the create by its client token")
		require.Empty(t, writes(h.fake.Calls()), "the native handler can't tell the create is coming")
		rec := h.record(nativePath)
		require.NotNil(t, rec, "the record stays, so the resource the create makes is never orphaned")
		require.Empty(t, rec.Properties.Handler, "Cloud Control waits for its create")

		h.cc.Put(nativeType, "app-native", created)
		records.Now = time.Now
		for _, result := range h.finish() {
			require.Nil(t, result.Error)
		}
		require.Empty(t, h.record(nativePath).Properties.ClientToken)

		resp = h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		h.requireDeletedWithToken(h.fake, nativePath)
	})

	t.Run("a delete of a create Cloud Control no longer knows finds the cluster natively", func(t *testing.T) {
		h := newKeepHarness(t)
		loseCloudControlCreate(h, nativePath, nativeProperties(1))
		// Cloud Control keeps a client token for 36 hours, so a later resend would be a new create, which fails
		// because the cluster exists.
		h.cc.ExpireClientTokens()

		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		require.Empty(t, h.cc.Calls())
		records.Now = time.Now
		h.requireDeletedWithToken(h.fake, nativePath)
		require.Zero(t, h.cc.Count(nativeType))
	})

	t.Run("a delete approved only to delete doesn't send again a create Cloud Control started", func(t *testing.T) {
		h := newKeepHarness(t)
		loseCloudControlCreate(h, nativePath, nativeProperties(1))
		h.cc.Remove(nativeType, "app-native")
		bindWork(t, &execution.AWSPlaneWork{RecordID: testRecordID, ResourceID: strings.ToLower(nativePath), Action: execution.AWSPlaneAction(resources.MustParse(nativePath), execution.AWSPlaneDelete)})

		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		require.Contains(t, resp.message(), "must be resumed by a request approved to write it")
		require.Empty(t, h.cc.Calls(), "finding the create may send one")
		require.Empty(t, writes(h.fake.Calls()))
		require.NotNil(t, h.record(nativePath))
	})

	t.Run("a native delete of a create Cloud Control started resumes as a delete after UCP loses it", func(t *testing.T) {
		h := newKeepHarness(t)
		loseCloudControlCreate(h, nativePath, nativeProperties(1))
		h.fake.Waits = 3
		inner := h.db
		// Resuming the create, the reservation, the found create, and the delete token save; saving the delete AWS
		// accepted fails.
		h.failSavesAfter(4, errors.New("database is down"))
		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusInternalServerError, resp.status, resp.raw)
		require.Equal(t, []string{"Delete"}, methods(h.fake.Calls()), "the native delete reached AWS")
		h.db = inner
		rec := h.record(nativePath)
		require.Empty(t, rec.Properties.ClientToken, "the delete no longer looks for the create")
		token := rec.Properties.DeleteToken
		require.NotEmpty(t, token)

		records.Now = func() time.Time { return time.Now().Add(2 * (records.StaleAfter + time.Minute)) }
		resp = h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		require.Equal(t, []string{"Delete"}, methods(h.fake.Calls()), "the delete is sent again, not a create search")
		require.Equal(t, token, h.record(nativePath).Properties.DeleteToken)
		records.Now = time.Now
		h.requireDeletedWithToken(h.fake, nativePath)
	})

	t.Run("a Cloud Control delete AWS accepted finishes with Cloud Control", func(t *testing.T) {
		h := newKeepHarness(t)
		h.deploy(nativePath, nativeProperties(1))
		require.Equal(t, http.StatusAccepted, h.delete(nativePath, testOwner).status)
		h.keep()

		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusConflict, resp.status, resp.raw)
		for _, result := range h.finish() {
			require.Nil(t, result.Error)
		}
		require.Nil(t, h.record(nativePath))
		require.Empty(t, h.fake.Calls())
		require.Zero(t, h.fake.Copies())
	})

	t.Run("a Cloud Control update AWS accepted whose save UCP lost finishes with Cloud Control", func(t *testing.T) {
		h := newKeepHarness(t)
		h.deploy(nativePath, nativeProperties(1))
		inner := h.db
		// The reservation saves; saving the request token after Cloud Control accepted the update fails.
		h.failSavesAfter(1, errors.New("database is down"))
		require.Equal(t, http.StatusInternalServerError, h.put(nativePath, nativeProperties(2)).status)
		h.db = inner
		rec := h.record(nativePath)
		require.Equal(t, records.OperationUpdate, rec.Properties.PendingOperation)
		require.Empty(t, rec.Properties.RequestToken)
		h.keep()
		defer func() { records.Now = time.Now }()
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }

		resp := h.put(nativePath, nativeProperties(3))
		require.Equal(t, http.StatusCreated, resp.status, resp.raw)
		require.Contains(t, operations(h.cc.Calls()), "UpdateResource", "Cloud Control may still run its update, so it serves the next one")
		require.Empty(t, writes(h.fake.Calls()))
		records.Now = time.Now
		for _, result := range h.finish() {
			require.Nil(t, result.Error)
		}
		require.Empty(t, h.record(nativePath).Properties.Handler)

		h.deploy(nativePath, nativeProperties(4))
		require.Equal(t, []string{"Update"}, writes(h.fake.Calls()), "the next deploy is a new operation, which the native handler sends")
		require.NotContains(t, operations(h.cc.Calls()), "UpdateResource")
	})

	t.Run("a delete after a Cloud Control update UCP never tracked is a new native delete", func(t *testing.T) {
		h := newKeepHarness(t)
		h.deploy(nativePath, nativeProperties(1))
		h.saveRecord(nativePath, func(rec *datamodel.AWSResource) {
			rec.Properties.PendingOperation = records.OperationUpdate
			rec.Properties.PendingLastApplied = map[string]any{"Name": "app-native", "Size": 2}
			rec.SetProvisioningState(v1.ProvisioningStateUpdating)
		})
		h.keep()
		defer func() { records.Now = time.Now }()
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }

		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		require.Empty(t, h.cc.Calls(), "the delete is a new operation, so it doesn't lose the native delete's copy")
		records.Now = time.Now
		h.requireDeletedWithToken(h.fake, nativePath)
	})

	t.Run("a Cloud Control delete UCP reserved but never tracked is sent again with Cloud Control", func(t *testing.T) {
		h := newKeepHarness(t)
		h.deploy(nativePath, nativeProperties(1))
		h.saveRecord(nativePath, func(rec *datamodel.AWSResource) {
			rec.Properties.PendingOperation = records.OperationDelete
			rec.SetProvisioningState(v1.ProvisioningStateDeleting)
		})
		h.keep()
		defer func() { records.Now = time.Now }()
		records.Now = func() time.Time { return time.Now().Add(records.StaleAfter + time.Minute) }

		resp := h.delete(nativePath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw)
		require.Equal(t, []string{"DeleteResource"}, operations(h.cc.Calls()), "the delete may have reached AWS")
		require.Empty(t, writes(h.fake.Calls()))
		records.Now = time.Now
		for _, result := range h.finish() {
			require.Nil(t, result.Error)
		}
		require.Nil(t, h.record(nativePath))
	})

	t.Run("a native delete that fails after Cloud Control found its create keeps the create's values", func(t *testing.T) {
		h := newKeepHarness(t)
		loseCloudControlCreate(h, assignedPath, map[string]any{"Size": 1})
		h.assigned.Errors["Delete"] = nativefake.ClientError("InvalidDBClusterStateFault", "the cluster is busy")

		resp := h.delete(assignedPath, testOwner)
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		rec := h.record(assignedPath)
		require.Empty(t, rec.Properties.ClientToken)
		require.EqualValues(t, 1, rec.Properties.LastApplied["Size"], "Radius owns the values the create applied")
		require.Nil(t, rec.Properties.PendingLastApplied)
	})

	t.Run("a delete whose native handler save fails releases the record for the next delete", func(t *testing.T) {
		h := newKeepHarness(t)
		loseCloudControlCreate(h, assignedPath, map[string]any{"Size": 1})
		inner := h.db
		// Resuming the create, the reservation, and the found create save; saving the native handler fails once.
		h.db = failOnceDB{Client: inner, skip: 3, err: errors.New("database is down"), n: new(int)}

		resp := h.delete(assignedPath, testOwner)
		require.Equal(t, http.StatusInternalServerError, resp.status, resp.raw)
		h.db = inner
		rec := h.record(assignedPath)
		require.NotEqual(t, v1.ProvisioningStateDeleting, rec.ProvisioningState(), "the release saves with the record's ETag")
		require.Empty(t, writes(h.assigned.Calls()))

		records.Now = time.Now
		resp = h.delete(assignedPath, testOwner)
		require.Equal(t, http.StatusAccepted, resp.status, resp.raw, "the next delete doesn't wait for the reservation to go stale")
		h.requireDeletedWithToken(h.assigned, assignedPath)
	})

	t.Run("a native delete AWS accepted finishes natively after the type switches to Cloud Control", func(t *testing.T) {
		h := newKeepHarness(t)
		h.provisioningTypes[nativeType] = cftypes.ProvisioningTypeNonProvisionable
		h.deploy(nativePath, nativeProperties(1))
		require.Equal(t, http.StatusAccepted, h.delete(nativePath, testOwner).status)
		h.provisioningTypes[nativeType] = cftypes.ProvisioningTypeFullyMutable
		h.fake.Calls()

		h.requireDeletedWithToken(h.fake, nativePath)
		require.Empty(t, h.cc.Calls())
	})
}

// Test_Native_KeepNative_Existing checks that `existing` finds a resource of a kept type by the properties and IDs
// Cloud Control took for it, now that the native handler reads it.
func Test_Native_KeepNative_Existing(t *testing.T) {
	newHarness := func(t *testing.T) (*nativeHarness, *nativefake.Handler) {
		h := newKeepHarness(t)
		h.keep()
		encoded := nativefake.New(encodedType, h.cc)
		encoded.Opts.Routing = native.KeepNative
		encoded.Opts.List = native.ListRegion
		encoded.IdentifierOf = func(properties map[string]any) (string, error) {
			name, _ := properties["Name"].(string)
			return strings.ToLower(name), nil
		}
		catalog := schemas.Catalog{Native: map[string]string{
			encodedType: `{"typeName": "AWS::Test::Encoded", "properties": {"Id": {"type": "string"}, "Name": {"type": "string"}}, "primaryIdentifier": ["/properties/Id"], "readOnlyProperties": ["/properties/Id"]}`,
		}}
		registry, err := native.NewRegistry(catalog, encoded.Encoding())
		require.NoError(t, err)
		h.native = registry
		h.provisioningTypes[encodedType] = cftypes.ProvisioningTypeFullyMutable
		h.cc.Put(encodedType, "app-encoded", map[string]any{"Id": "app-encoded", "Name": "app-encoded"})
		return h, encoded
	}
	getWithPost := func(h *nativeHarness, body map[string]any) response {
		return h.do(func(o armrpc_controller.Options, c ucp_aws.Clients) (armrpc_controller.Controller, error) {
			return NewGetAWSResourceWithPost(o, c, retry.NewNoOpRetryer())
		}, http.MethodPost, providers+"AWS.Test/Encoded/:get", "", body)
	}

	t.Run("by the primary identifier, which the handler's identifier doesn't read", func(t *testing.T) {
		h, encoded := newHarness(t)
		resp := getWithPost(h, map[string]any{"properties": map[string]any{"Id": "app-encoded"}})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, providers+"AWS.Test/Encoded/app-encoded", resp.body["id"])
		require.Equal(t, []string{"Read"}, methods(encoded.Calls()))
		require.Empty(t, h.cc.Calls())
	})

	t.Run("by a primary identifier that isn't a string", func(t *testing.T) {
		h, encoded := newHarness(t)
		resp := getWithPost(h, map[string]any{"properties": map[string]any{"Id": 5}})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Equal(t, "identifier property Id must be a string", resp.message())
		require.Empty(t, encoded.Calls())
	})

	t.Run("by a primary identifier that isn't a string, for a handler with no encoding", func(t *testing.T) {
		h := newKeepHarness(t)
		h.keep()
		resp := h.do(func(o armrpc_controller.Options, c ucp_aws.Clients) (armrpc_controller.Controller, error) {
			return NewGetAWSResourceWithPost(o, c, retry.NewNoOpRetryer())
		}, http.MethodPost, providers+"AWS.Test/Native/:get", "", map[string]any{"properties": map[string]any{"Name": 5}})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Contains(t, resp.message(), "identifier property Name must be a string")
		require.Empty(t, h.fake.Calls())
	})

	t.Run("without any identifier", func(t *testing.T) {
		h, encoded := newHarness(t)
		resp := getWithPost(h, map[string]any{"properties": map[string]any{"Other": "x"}})
		require.Equal(t, http.StatusBadRequest, resp.status, resp.raw)
		require.Contains(t, resp.message(), "Set the primary identifier properties")
		require.Empty(t, encoded.Calls())
	})

	t.Run("by the ID a list returned", func(t *testing.T) {
		h, encoded := newHarness(t)
		resp := h.do(NewListAWSResources, http.MethodGet, providers+"AWS.Test/Encoded", "", nil)
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		items := resp.body["value"].([]any)
		require.Len(t, items, 1)
		id := items[0].(map[string]any)["id"].(string)

		h.headers = map[string]string{sdkclients.AWSResourceIDHeader: id}
		resp = getWithPost(h, map[string]any{"name": "app-encoded"})
		require.Equal(t, http.StatusOK, resp.status, resp.raw)
		require.Equal(t, id, resp.body["id"])
		require.Equal(t, []string{"List", "Read"}, methods(encoded.Calls()))
		require.Empty(t, h.cc.Calls())
	})
}

// failOnceDB fails the save of an AWS resource record that comes after skip others, once, with err.
type failOnceDB struct {
	database.Client
	skip int
	err  error
	n    *int
}

func (f failOnceDB) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if strings.Contains(strings.ToLower(obj.ID), "/providers/aws.") && !strings.Contains(strings.ToLower(obj.ID), "operationstatuses") {
		*f.n++
		if *f.n == f.skip+1 {
			return f.err
		}
	}
	return f.Client.Save(ctx, obj, options...)
}

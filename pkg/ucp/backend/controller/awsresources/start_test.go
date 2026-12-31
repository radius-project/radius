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

package awsresources

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

const (
	startType = "AWS::Test::Native"
	startID   = "/planes/aws/aws/accounts/1234567/regions/us-west-2/providers/AWS.Test/Native/app-native"
)

// startFixture has a record whose native operation waits for AWS to take its first call.
type startFixture struct {
	t     *testing.T
	db    database.Client
	store *records.Store
	id    resources.ID
	cc    *awsfake.CloudControl
	fake  *nativefake.Handler
	op    uuid.UUID

	// handler, when set, is the handler the worker calls instead of fake.
	handler native.Handler
}

func newStartFixture(t *testing.T, op string) *startFixture {
	ucp_aws.MinPollInterval, ucp_aws.MaxPollInterval = time.Millisecond, time.Millisecond
	ucp_aws.MinResendInterval, ucp_aws.MaxResendInterval = time.Millisecond, time.Millisecond
	id, err := resources.ParseResource(startID)
	require.NoError(t, err)
	db := inmemory.NewClient()
	cc := awsfake.NewCloudControl()
	cc.Identifiers[startType] = "Name"
	f := &startFixture{t: t, db: db, store: records.NewStore(db), id: id, cc: cc, fake: nativefake.New(startType, cc), op: uuid.New()}
	f.fake.Opts.ReadyTimeout = time.Hour

	rec := records.NewRecord(id, "owner")
	rec.Properties.Handler = records.HandlerNative
	rec.Properties.RequestToken = f.op.String()
	rec.Properties.PendingOperation = op
	rec.Properties.StartState = records.StartWaiting
	rec.Properties.StartReason = nativefake.BusyReason
	rec.Properties.AWSIdentifier = "app-native"
	if op == records.OperationCreate {
		rec.Properties.ClientToken = "token"
	} else {
		cc.Put(startType, "app-native", map[string]any{"Name": "app-native", "Size": 1})
	}
	rec.SetProvisioningState(records.StateOf(op))
	_, err = f.store.Save(t.Context(), rec, "")
	require.NoError(t, err)
	return f
}

func (f *startFixture) clients() ucp_aws.Clients {
	f.t.Helper()
	var handler native.Handler = f.fake
	if f.handler != nil {
		handler = f.handler
	}
	registry, err := native.NewRegistry(schemas.Catalog{HandWritten: map[string]string{startType: `{"typeName": "AWS::Test::Native", "primaryIdentifier": ["/properties/Name"]}`}}, handler)
	require.NoError(f.t, err)
	return ucp_aws.Clients{CloudControl: f.cc, Native: registry}
}

// send runs sendStart with db for the operation op.
func (f *startFixture) send(ctx context.Context, db database.Client, op string) (*datamodel.AWSResource, ctrl.Result, error) {
	f.t.Helper()
	c, err := NewAwaitController(ctrl.Options{DatabaseClient: db}, f.clients(), v1.OperationPut)
	require.NoError(f.t, err)
	return c.(*AwaitController).sendStart(ctx, records.NewStore(db), f.id, &ctrl.Request{ResourceID: startID, OperationID: f.op}, op)
}

// owns reports whether the operation f.op owns the record, as the async worker asks before it writes the record's
// state.
func (f *startFixture) owns() bool {
	f.t.Helper()
	obj, err := f.db.Get(f.t.Context(), startID)
	require.NoError(f.t, err)
	c, err := NewAwaitController(ctrl.Options{DatabaseClient: f.db}, f.clients(), v1.OperationPut)
	require.NoError(f.t, err)
	owns, err := c.(ctrl.OwnershipChecker).OwnsResource(obj, &ctrl.Request{ResourceID: startID, OperationID: f.op})
	require.NoError(f.t, err)
	return owns
}

func (f *startFixture) record() *datamodel.AWSResource {
	f.t.Helper()
	rec, _, err := f.store.Get(f.t.Context(), f.id)
	require.NoError(f.t, err)
	return rec
}

// saveFails is a data store whose saves fail from the save numbered from, counting from 1, and whose reads run
// beforeRead, when set, before the read numbered at.
type saveFails struct {
	database.Client
	from       int32
	saves      *atomic.Int32
	at         int32
	reads      *atomic.Int32
	beforeRead func()
}

func newSaveFails(db database.Client, from int32) saveFails {
	return saveFails{Client: db, from: from, saves: &atomic.Int32{}, reads: &atomic.Int32{}}
}

func (d saveFails) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	if d.beforeRead != nil && d.reads.Add(1) == d.at {
		d.beforeRead()
	}
	return d.Client.Get(ctx, id, options...)
}

func (d saveFails) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if d.from > 0 && d.saves.Add(1) >= d.from {
		return errors.New("database is down")
	}
	return d.Client.Save(ctx, obj, options...)
}

func Test_SendStart_RecordErrors(t *testing.T) {
	t.Run("the record can't be read", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		rec, result, err := f.send(t.Context(), brokenDB{Client: f.db, failGet: true}, records.OperationCreate)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.True(t, result.Requeue)
		require.Empty(t, f.fake.Calls())
	})

	t.Run("a newer operation replaced it", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		f.op = uuid.New()
		rec, result, err := f.send(t.Context(), f.db, records.OperationCreate)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
		require.False(t, f.owns(), "the worker leaves the newer operation's record alone")
		require.Empty(t, f.fake.Calls())
	})

	t.Run("a request removes the record before the worker saves that it sends", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		db := newSaveFails(f.db, 0)
		db.at, db.beforeRead = 1, func() { require.NoError(t, f.db.Delete(t.Context(), startID)) }
		rec, result, err := f.send(t.Context(), db, records.OperationCreate)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
		require.Empty(t, f.fake.Calls(), "the worker sends nothing")
	})

	// Each save that fails leaves the record as it was saved last, so the redelivered operation continues from there.
	saves := map[string]struct {
		from  int32
		busy  int
		state string
	}{
		"saving that it sends":       {from: 1, state: records.StartWaiting},
		"saving that AWS took it":    {from: 2, state: records.StartSending},
		"saving that it waits again": {from: 2, busy: 1, state: records.StartSending},
	}
	for name, tc := range saves {
		t.Run(name+" fails", func(t *testing.T) {
			f := newStartFixture(t, records.OperationCreate)
			f.fake.SetBusy(tc.busy)
			rec, result, err := f.send(t.Context(), newSaveFails(f.db, tc.from), records.OperationCreate)
			require.NoError(t, err)
			require.Nil(t, rec)
			require.True(t, result.Requeue)
			require.Equal(t, tc.state, f.record().Properties.StartState)
		})
	}

	t.Run("a request replaces it while AWS answers that it is busy", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		f.fake.SetBusy(1)
		f.fake.OnStart = func() {
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			rec.Properties.RequestToken = uuid.New().String()
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
		rec, result, err := f.send(t.Context(), f.db, records.OperationUpdate)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
	})

	t.Run("a request replaces it while AWS takes the call", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		f.fake.OnStart = func() {
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			rec.Properties.RequestToken = uuid.New().String()
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
		rec, result, err := f.send(t.Context(), f.db, records.OperationUpdate)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
	})
}

func Test_SendStart_Stops(t *testing.T) {
	t.Run("while the call is in flight", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		ctx, cancel := context.WithCancel(t.Context())
		f.fake.OnStart = cancel
		f.fake.Errors["Create"] = context.Canceled
		rec, _, err := f.send(ctx, f.db, records.OperationCreate)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, rec)
		require.Equal(t, records.StartSending, f.record().Properties.StartState, "the redelivered operation can't tell whether AWS took it")
	})

	t.Run("while it waits", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		ctx, cancel := context.WithCancel(t.Context())
		f.fake.SetBusy(-1)
		f.fake.OnStart = cancel
		rec, _, err := f.send(ctx, f.db, records.OperationCreate)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, rec)
		require.Equal(t, records.StartWaiting, f.record().Properties.StartState)
	})
}

func Test_SendStart_Delete(t *testing.T) {
	t.Run("gone", func(t *testing.T) {
		f := newStartFixture(t, records.OperationDelete)
		f.cc.Remove(startType, "app-native")
		rec, result, err := f.send(t.Context(), f.db, records.OperationDelete)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.Nil(t, result.Error)
		require.Nil(t, f.record())
	})

	t.Run("gone, and the record can't be removed", func(t *testing.T) {
		f := newStartFixture(t, records.OperationDelete)
		f.cc.Remove(startType, "app-native")
		rec, result, err := f.send(t.Context(), brokenDelete{Client: f.db}, records.OperationDelete)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.True(t, result.Requeue)
	})

	t.Run("gone, and a request replaced it", func(t *testing.T) {
		f := newStartFixture(t, records.OperationDelete)
		f.cc.Remove(startType, "app-native")
		f.fake.OnStart = func() {
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			rec.Properties.RequestToken = uuid.New().String()
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
		_, result, err := f.send(t.Context(), f.db, records.OperationDelete)
		require.NoError(t, err)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
	})
}

// brokenDelete is a data store whose deletes fail.
type brokenDelete struct {
	database.Client
}

func (b brokenDelete) Delete(ctx context.Context, id string, options ...database.DeleteOptions) error {
	return errors.New("database is down")
}

func Test_SendStart_Failures(t *testing.T) {
	t.Run("no native handler while the call may be in flight", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		stepClock(t, records.StaleAfter)
		f.store = records.NewStore(f.db)
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		rec.Properties.StartState = records.StartSending
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)

		c, err := NewAwaitController(ctrl.Options{DatabaseClient: f.db}, ucp_aws.Clients{CloudControl: f.cc}, v1.OperationPut)
		require.NoError(t, err)
		_, result, err := c.(*AwaitController).sendStart(t.Context(), f.store, f.id, &ctrl.Request{ResourceID: startID, OperationID: f.op}, records.OperationUpdate)
		require.NoError(t, err)
		require.True(t, strings.Contains(result.Error.Message, "UCP has no native handler"))
		require.Equal(t, v1.ProvisioningStateFailed, f.record().ProvisioningState())
	})

	t.Run("no native handler while the operation waits", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		c, err := NewAwaitController(ctrl.Options{DatabaseClient: f.db}, ucp_aws.Clients{CloudControl: f.cc}, v1.OperationPut)
		require.NoError(t, err)
		_, result, err := c.(*AwaitController).sendStart(t.Context(), f.store, f.id, &ctrl.Request{ResourceID: startID, OperationID: f.op}, records.OperationCreate)
		require.NoError(t, err)
		require.Contains(t, result.Error.Message, "UCP has no native handler")
		requireNoResource(t, f.record())
	})

	t.Run("settling the failure finds a newer operation", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		f.fake.Errors["Update"] = nativefake.ClientError("ValidationException", "bad size")
		f.fake.OnStart = func() {
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			rec.Properties.StartState = records.StartSending
			rec.Properties.RequestToken = uuid.New().String()
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
		_, result, err := f.send(t.Context(), f.db, records.OperationUpdate)
		require.NoError(t, err)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
	})

	t.Run("settling the failure can't save", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		f.fake.Errors["Update"] = nativefake.ClientError("ValidationException", "bad size")
		_, result, err := f.send(t.Context(), newSaveFails(f.db, 2), records.OperationUpdate)
		require.NoError(t, err)
		require.True(t, result.Requeue)
	})

	t.Run("a create with no properties", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		rec, _, err := f.send(t.Context(), f.db, records.OperationCreate)
		require.NoError(t, err)
		require.NotNil(t, rec)
		require.Equal(t, map[string]any{}, f.fake.Calls()[0].Properties)
	})
}

// run runs the operation with the worker, as the async worker does, with the native operation type.
func (f *startFixture) run(method v1.OperationMethod, db database.Client) ctrl.Result {
	f.t.Helper()
	c, err := NewAwaitController(ctrl.Options{DatabaseClient: db}, f.clients(), method)
	require.NoError(f.t, err)
	result, err := c.Run(f.t.Context(), &ctrl.Request{ResourceID: startID, OperationID: f.op, OperationType: records.NativeOperationType + "|" + string(method)})
	require.NoError(f.t, err)
	return result
}

func Test_Run_WaitingStart(t *testing.T) {
	t.Run("sends the call once AWS takes it, then waits for it", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		rec.Properties.PendingLastApplied = map[string]any{"Name": "app-native", "Size": 2}
		rec.Properties.StartPatch = []map[string]any{{"op": "replace", "path": "/Size", "value": 2}}
		rec.Properties.UpdateToken = "update-token"
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)
		f.fake.SetBusy(2)

		result := f.run(v1.OperationPut, f.db)
		require.Nil(t, result.Error)
		calls := f.fake.Calls()
		require.Len(t, calls, 3)
		for _, c := range calls {
			require.Equal(t, "update-token", c.Token)
		}
		rec = f.record()
		require.Equal(t, v1.ProvisioningStateSucceeded, rec.ProvisioningState())
		require.Empty(t, rec.Properties.StartState)
		require.EqualValues(t, 2, f.cc.Resource(startType, "app-native")["Size"])
	})

	t.Run("ReadyTimeout passes", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		stepClock(t, time.Hour)
		f.fake.Opts.ReadyTimeout = time.Minute
		result := f.run(v1.OperationPut, f.db)
		require.Equal(t, `UCP waited 1m0s for AWS to take the create of the AWS resource "app-native", because the parent "parent-1" is busy. Nothing was sent to AWS. Deploy again.`, result.Error.Message)
		requireNoResource(t, f.record())
		require.Empty(t, f.fake.Calls())
	})

	t.Run("ReadyTimeout passes after a call that changed AWS", func(t *testing.T) {
		f := newStartFixture(t, records.OperationDelete)
		f.fake.Opts.ReadyTimeout = 5 * time.Minute
		f.fake.SetBusy(-1)
		f.fake.SetBusyChanged(true)
		stepClock(t, time.Minute)
		result := f.run(v1.OperationDelete, f.db)
		require.Equal(t, `UCP waited 5m0s for AWS to take the delete of the AWS resource "app-native", because the parent "parent-1" is busy. AWS has applied part of it. Deploy again.`, result.Error.Message,
			"the worker saved that its call changed AWS, and the message says so")
		require.NotEmpty(t, f.fake.Calls())
	})

	t.Run("ReadyTimeout passes after a call that changed AWS, then throttles", func(t *testing.T) {
		f := newStartFixture(t, records.OperationDelete)
		f.fake.Opts.ReadyTimeout = 5 * time.Minute
		f.fake.SetBusy(1)
		f.fake.SetBusyChanged(true)
		f.fake.Errors["Delete"] = nativefake.ClientError("ThrottlingException", "Rate exceeded")
		stepClock(t, time.Minute)
		result := f.run(v1.OperationDelete, f.db)
		require.Equal(t, `UCP waited 5m0s for AWS to take the delete of the AWS resource "app-native", because AWS limited the rate of calls. AWS has applied part of it. Deploy again.`, result.Error.Message,
			"a throttled attempt after the call that changed AWS doesn't clear what the worker saved")
		require.Greater(t, len(f.fake.Calls()), 2, "the worker sent the delete again after the throttles")
	})

	t.Run("an update the worker may have sent before it stopped", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		stepClock(t, records.StaleAfter)
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		rec.Properties.StartState = records.StartSending
		rec.Properties.UpdateToken = "update-token"
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)

		result := f.run(v1.OperationPut, f.db)
		require.Equal(t, `UCP stopped while it sent the update of the AWS resource "app-native", so it can't tell whether AWS took it. Deploy again to continue.`, result.Error.Message)
		require.Empty(t, f.fake.Calls())
		require.Equal(t, "update-token", f.record().Properties.UpdateToken)
	})

	t.Run("AWS rejects the update", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		f.fake.Errors["Update"] = nativefake.ClientError("ValidationException", "bad size")
		result := f.run(v1.OperationPut, f.db)
		require.Equal(t, v1.CodeInvalid, result.Error.Code)
		rec := f.record()
		require.Equal(t, v1.ProvisioningStateFailed, rec.ProvisioningState())
		require.Empty(t, rec.Properties.StartState)
	})

	t.Run("the generated name doesn't fit", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		f.fake.Opts.NameProperty = "Name"
		registry, err := native.NewRegistry(schemas.Catalog{HandWritten: map[string]string{startType: `{"typeName": "AWS::Test::Native", "properties": {"Name": {"type": "string"}}, "primaryIdentifier": ["/properties/Name"]}`}}, f.fake)
		require.NoError(t, err)
		registry.Lookup(startType).NameRules.MinLength = 100
		c, err := NewAwaitController(ctrl.Options{DatabaseClient: f.db}, ucp_aws.Clients{CloudControl: f.cc, Native: registry}, v1.OperationPut)
		require.NoError(t, err)
		result, err := c.Run(t.Context(), &ctrl.Request{ResourceID: startID, OperationID: f.op})
		require.NoError(t, err)
		require.Equal(t, v1.CodeInvalid, result.Error.Code)
		require.Contains(t, result.Error.Message, "doesn't fit the rules of Name")
		require.Empty(t, f.fake.Calls())
	})
}

func Test_Run_Replaced(t *testing.T) {
	t.Run("a create whose record a request removed", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		require.NoError(t, f.db.Delete(t.Context(), startID))
		result := f.run(v1.OperationPut, f.db)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
		require.Nil(t, f.record())
	})

	t.Run("a delete whose record is gone is done", func(t *testing.T) {
		f := newStartFixture(t, records.OperationDelete)
		require.NoError(t, f.db.Delete(t.Context(), startID))
		result := f.run(v1.OperationDelete, f.db)
		require.Nil(t, result.Error)
	})

	// A request replaced the operation and failed with an unknown outcome, so the record has a pending operation and
	// no request token. The replaced operation must leave the record as the request left it.
	t.Run("a request that replaced it left no request token", func(t *testing.T) {
		f := newStartFixture(t, records.OperationDelete)
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		records.DropWaiting(rec)
		rec.Properties.RequestToken = ""
		rec.SetProvisioningState(v1.ProvisioningStateAccepted)
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)
		before := f.record()

		result := f.run(v1.OperationDelete, f.db)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
		require.Equal(t, before, f.record())
		require.False(t, f.owns())
	})
}

// racingSave is a data store where another request saves the record just before each save, so the save loses the
// race.
type racingSave struct {
	database.Client
	before func()
}

func (r racingSave) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	r.before()
	return r.Client.Save(ctx, obj, options...)
}

// removeBeforeSave is a data store where a request removes the record just before the first save, so that save loses
// the race and the retry finds no record.
type removeBeforeSave struct {
	database.Client
	once *atomic.Bool
}

func (r removeBeforeSave) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if r.once.CompareAndSwap(false, true) {
		if err := r.Client.Delete(ctx, obj.ID); err != nil {
			return err
		}
	}
	return r.Client.Save(ctx, obj, options...)
}

func Test_SendStart_RecordRemovedDuringSave(t *testing.T) {
	f := newStartFixture(t, records.OperationCreate)
	rec, result, err := f.send(t.Context(), removeBeforeSave{Client: f.db, once: &atomic.Bool{}}, records.OperationCreate)
	require.NoError(t, err)
	require.Nil(t, rec)
	require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
	require.Empty(t, f.fake.Calls(), "the worker never sends a create whose record a request removed")
	require.Nil(t, f.record())
}

// Test_SendStart_OverlappingDeliveries runs a second delivery of the operation, as when the queue hands it out again
// while the first still runs. Only one delivery can send the call.
func Test_SendStart_OverlappingDeliveries(t *testing.T) {
	t.Run("a claim another delivery left behind", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		stepClock(t, records.StaleAfter)
		db := newSaveFails(f.db, 0)
		// The first read is the one before this delivery saves that it sends the call.
		db.at, db.beforeRead = 1, func() {
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			rec.Properties.StartState = records.StartSending
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
		rec, result, err := f.send(t.Context(), db, records.OperationCreate)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.Empty(t, f.fake.Calls(), "only the delivery that claimed the call sends it")
		require.Contains(t, result.Error.Message, "can't tell whether AWS took it")
		kept := f.record()
		require.NotEmpty(t, kept.Properties.ClientToken, "the next deploy finds the create the other delivery sent")
		require.False(t, records.IsWaiting(kept))
	})

	t.Run("the other delivery already sent the call AWS took", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		db := newSaveFails(f.db, 0)
		db.at, db.beforeRead = 1, func() {
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			records.ClearStart(rec)
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
		rec, _, err := f.send(t.Context(), db, records.OperationCreate)
		require.NoError(t, err)
		require.NotNil(t, rec, "this delivery waits for the call the other one sent")
		require.Empty(t, f.fake.Calls())
	})

	t.Run("waits while another delivery sends the call, and then follows it", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		rec.Properties.StartState, rec.Properties.StartHolder = records.StartSending, "other-worker"
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)

		db := newSaveFails(f.db, 0)
		// The other delivery's call is taken before this one reads the record again.
		db.at, db.beforeRead = 2, func() {
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			records.ClearStart(rec)
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
		got, result, err := f.send(t.Context(), db, records.OperationCreate)
		require.NoError(t, err)
		require.Nil(t, result.Error, "a live claim is never released by another delivery")
		require.NotNil(t, got)
		require.Empty(t, f.fake.Calls())
		require.Equal(t, f.op.String(), f.record().Properties.RequestToken)
	})

	t.Run("follows another delivery that finished the operation", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		rec.Properties.StartState, rec.Properties.StartHolder = records.StartSending, "other-worker"
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)

		db := newSaveFails(f.db, 0)
		db.at, db.beforeRead = 2, func() {
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			records.ClearStart(rec)
			records.ApplyPending(rec)
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
		_, result, err := f.send(t.Context(), db, records.OperationCreate)
		require.NoError(t, err)
		require.Equal(t, v1.ProvisioningStateSucceeded, result.ProvisioningState(), "the saved result, not canceled")
		require.Empty(t, f.fake.Calls())
	})

	t.Run("stops while it waits for another delivery", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		rec.Properties.StartState, rec.Properties.StartHolder = records.StartSending, "other-worker"
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, _, err = f.send(ctx, f.db, records.OperationCreate)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, records.StartSending, f.record().Properties.StartState, "the other delivery's claim stays")
	})
}

// Test_Run_FailedCreateRedelivered runs a waiting create the worker fails again, as when the worker stops after it
// saves the failure and before it saves the operation's status. The redelivered operation reports the same failure.
func Test_Run_FailedCreateRedelivered(t *testing.T) {
	cases := map[string]func(f *startFixture){
		"ReadyTimeout passes": func(f *startFixture) {
			stepClock(f.t, time.Hour)
			f.fake.Opts.ReadyTimeout = time.Minute
		},
		"AWS rejects it": func(f *startFixture) {
			f.fake.Errors["Create"] = nativefake.ClientError("ValidationException", "bad size")
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newStartFixture(t, records.OperationCreate)
			setup(f)
			first := f.run(v1.OperationPut, f.db)
			require.NotNil(t, first.Error)

			again := f.run(v1.OperationPut, f.db)
			require.Equal(t, v1.ProvisioningStateFailed, again.ProvisioningState())
			require.Equal(t, first.Error.Message, again.Error.Message)

			rec := f.record()
			require.Empty(t, rec.Properties.ClientToken, "nothing of the create is in AWS")
			require.Empty(t, rec.Properties.AWSIdentifier, "no other alias is kept from the identifier")
			require.Nil(t, rec.Properties.PendingLastApplied)
		})
	}
}

// Test_Run_WaitingStartThrottled checks that a create the worker sends once AWS takes it settles as the request's does
// (awsapi.StartError), except a throttle AWS took nothing of: the worker waits and sends it again until ReadyTimeout,
// and AWS throttling every attempt then fails it as Throttled and keeps nothing of it. A throttle or a client fault
// after the SDK retried the create, whose earlier attempt may have reached AWS, keeps the create.
func Test_Run_WaitingStartThrottled(t *testing.T) {
	// retried returns err as the SDK returns it after it used up its attempts at the call.
	retried := func(err error) error {
		var op *smithy.OperationError
		require.ErrorAs(t, err, &op)
		return &smithy.OperationError{ServiceID: op.ServiceID, OperationName: op.OperationName, Err: &awsretry.MaxAttemptsError{Attempt: 3, Err: op.Err}}
	}
	throttle := nativefake.ClientError("ThrottlingException", "Rate exceeded")
	cases := []struct {
		name string
		err  error
		code string
		kept bool
	}{
		{"AWS throttles every attempt", throttle, v1.CodeThrottled, false},
		{"AWS throttles a retry", retried(throttle), v1.CodeThrottled, true},
		{"AWS rejects a retry", retried(nativefake.ClientError("AlreadyExistsException", "it exists")), v1.CodeInternal, true},
	}
	t.Run("AWS throttles once", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		f.fake.Errors["Create"] = throttle
		creates := 0
		f.fake.OnStart = func() {
			if creates++; creates == 2 {
				delete(f.fake.Errors, "Create")
			}
		}
		result := f.run(v1.OperationPut, f.db)
		require.Nil(t, result.Error)
		require.Equal(t, 2, creates, "the throttled create is sent again")
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newStartFixture(t, records.OperationCreate)
			f.fake.Opts.ReadyTimeout = 50 * time.Millisecond
			f.fake.Errors["Create"] = tc.err
			result := f.run(v1.OperationPut, f.db)
			require.NotNil(t, result.Error)
			require.Equal(t, tc.code, result.Error.Code, result.Error.Message)
			if !tc.kept {
				requireNoResource(t, f.record())
				return
			}
			rec := f.record()
			require.Equal(t, v1.ProvisioningStateFailed, rec.ProvisioningState())
			require.Equal(t, "token", rec.Properties.ClientToken, "an earlier attempt may have made the resource")
		})
	}
}

// Test_Run_WaitingStartRetriedBySDK checks #13965 against errors a real RDS client returns, with the attempts
// awsapi.RecordAttempts keeps, as every native handler's client does: AWS answers the first attempt of the worker's
// deferred create with a 503, which it may have applied, and the SDK's retry with a 4xx. The worker reports the outcome
// as unknown, as the request does since #14111, so it keeps what finds the resource instead of failing with BadRequest
// and dropping it. A throttled retry is Throttled.
func Test_Run_WaitingStartRetriedBySDK(t *testing.T) {
	if awsreplay.Recording() {
		t.Skip("the cassette is written by hand from RDS's error responses; recording it needs AWS to fail on purpose")
	}
	s := awsreplay.New(t, "testdata/waited-start-retries.json")
	cfg := s.Config(t.Context())
	cfg.RetryMaxAttempts = 3
	cfg.Retryer = func() aws.Retryer {
		return awsretry.NewStandard(func(o *awsretry.StandardOptions) {
			o.Backoff = awsretry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		})
	}
	client := rds.NewFromConfig(cfg)
	create := func() error {
		_, err := client.CreateTenantDatabase(t.Context(), &rds.CreateTenantDatabaseInput{
			DBInstanceIdentifier: aws.String("radius-rec-cdb"),
			TenantDBName:         aws.String("pdbrec"),
			MasterUsername:       aws.String("admin"),
			MasterUserPassword:   aws.String("Abc@12345678"),
		})
		return err
	}

	for _, tc := range []struct {
		name string
		code string
	}{
		{"AWS rejects the retry with TenantDatabaseAlreadyExists", v1.CodeInternal},
		{"AWS throttles the retry", v1.CodeThrottled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := create()
			require.True(t, awsapi.Retried(err), "%v", err)
			f := newStartFixture(t, records.OperationCreate)
			f.fake.Errors["Create"] = err
			result := f.run(v1.OperationPut, f.db)
			require.NotNil(t, result.Error)
			require.Equal(t, tc.code, result.Error.Code, result.Error.Message)
			require.Contains(t, result.Error.Message, "an earlier attempt may have reached AWS")
			rec := f.record()
			require.Equal(t, v1.ProvisioningStateFailed, rec.ProvisioningState())
			require.Equal(t, "token", rec.Properties.ClientToken, "an earlier attempt may have made the resource")
			require.Equal(t, "app-native", rec.Properties.AWSIdentifier)
		})
	}
}

// requireNoResource requires a failed record that holds no resource, as the worker leaves after a first create AWS never
// had.
func requireNoResource(t *testing.T, rec *datamodel.AWSResource) {
	t.Helper()
	require.NotNil(t, rec)
	require.Equal(t, v1.ProvisioningStateFailed, rec.ProvisioningState())
	require.Empty(t, rec.Properties.ClientToken)
	require.Empty(t, rec.Properties.AWSIdentifier)
	require.Empty(t, rec.Properties.RequestToken)
	require.NotNil(t, rec.Properties.LastRequestError)
	require.False(t, records.IsWaiting(rec))
}

func Test_SendStart_DeleteFullyApplied(t *testing.T) {
	f := newStartFixture(t, records.OperationDelete)
	f.fake.LostResponses["Delete"] = &native.Failure{Message: "removing a tag failed after the delete", Outcome: native.OutcomeApplied}
	_, result, err := f.send(t.Context(), f.db, records.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, "removing a tag failed after the delete", result.Error.Message)
	require.Nil(t, f.record(), "a delete AWS fully applied removes the record")
}

func Test_ClaimTaken_Error(t *testing.T) {
	require.EqualError(t, &claimTaken{state: records.StartSending}, `another delivery of the operation changed its start state to "sending"`)
}

// Test_SendStart_TimeoutWhileAnotherDeliverySends runs out the wait of one delivery while another delivery of the
// operation sends the call. The create may reach AWS, so the record keeps what finds it.
func Test_SendStart_TimeoutWhileAnotherDeliverySends(t *testing.T) {
	f := newStartFixture(t, records.OperationCreate)
	stepClock(t, time.Hour)
	f.fake.Opts.ReadyTimeout = time.Minute
	db := newSaveFails(f.db, 0)
	// The second read is the one the timeout settles the record with.
	db.at, db.beforeRead = 2, func() {
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		rec.Properties.StartState = records.StartSending
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)
	}
	_, result, err := f.send(t.Context(), db, records.OperationCreate)
	require.NoError(t, err)
	require.Contains(t, result.Error.Message, "can't tell whether AWS took it")
	rec := f.record()
	require.Equal(t, "token", rec.Properties.ClientToken, "the next request finds the create the other delivery sent")
	require.Equal(t, "app-native", rec.Properties.AWSIdentifier)
}

// Test_Run_FailedCreateAfterResourceGone fails a waiting create of an alias whose earlier resource was deleted outside
// Radius. The record keeps nothing of the earlier resource, as a request that removes it would.
func Test_Run_FailedCreateAfterResourceGone(t *testing.T) {
	f := newStartFixture(t, records.OperationCreate)
	rec, etag, err := f.store.Get(t.Context(), f.id)
	require.NoError(t, err)
	rec.Properties.LastApplied = map[string]any{"Tags": []any{"team"}}
	rec.Properties.UnresolvedPaths = []string{"Tags"}
	rec.Properties.Fingerprints = &datamodel.AWSFingerprints{KeyID: "key", Digests: map[string]string{"Password": "d"}}
	rec.Properties.CreateToken = "earlier"
	rec.Properties.DeleteToken = "final-1"
	_, err = f.store.Save(t.Context(), rec, etag)
	require.NoError(t, err)
	stepClock(t, time.Hour)
	f.fake.Opts.ReadyTimeout = time.Minute

	result := f.run(v1.OperationPut, f.db)
	require.NotNil(t, result.Error)
	kept := f.record()
	requireNoResource(t, kept)
	require.Nil(t, kept.Properties.LastApplied, "the alias owns nothing of the next resource it takes over")
	require.Empty(t, kept.Properties.UnresolvedPaths)
	require.Nil(t, kept.Properties.Fingerprints)
	require.Empty(t, kept.Properties.CreateToken)
	require.Empty(t, kept.Properties.DeleteToken)
	require.Equal(t, "owner", kept.Properties.Owner)
	require.Equal(t, records.HandlerNative, kept.Properties.Handler)
}

func Test_SendStart_TimeoutSaveErrors(t *testing.T) {
	t.Run("a request replaced it", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		stepClock(t, time.Hour)
		f.fake.Opts.ReadyTimeout = time.Minute
		db := newSaveFails(f.db, 0)
		db.at, db.beforeRead = 2, func() {
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			rec.Properties.RequestToken = uuid.New().String()
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
		_, result, err := f.send(t.Context(), db, records.OperationUpdate)
		require.NoError(t, err)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
	})

	t.Run("the record can't be saved", func(t *testing.T) {
		f := newStartFixture(t, records.OperationUpdate)
		stepClock(t, time.Hour)
		f.fake.Opts.ReadyTimeout = time.Minute
		_, result, err := f.send(t.Context(), newSaveFails(f.db, 1), records.OperationUpdate)
		require.NoError(t, err)
		require.True(t, result.Requeue)
		require.True(t, records.IsWaiting(f.record()))
	})
}

// Test_SendStart_WaitsWithoutSaving checks that a delivery that waits for another one's claim only reads the record,
// so it doesn't race the sender's renewals.
func Test_SendStart_WaitsWithoutSaving(t *testing.T) {
	f := newStartFixture(t, records.OperationCreate)
	rec, etag, err := f.store.Get(t.Context(), f.id)
	require.NoError(t, err)
	rec.Properties.StartState, rec.Properties.StartHolder = records.StartSending, "other-worker"
	_, err = f.store.Save(t.Context(), rec, etag)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	saves := &atomic.Int32{}
	db := newSaveFails(racingSave{Client: f.db, before: func() { saves.Add(1) }}, 0)
	db.at, db.beforeRead = 5, cancel
	_, _, err = f.send(ctx, db, records.OperationCreate)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, saves.Load())
}

// Test_SendStart_RenewedAsItEnds renews the other delivery's claim between this delivery's read that finds the claim
// stale and its save that fails the operation, so this one watches the renewed claim again before it fails it.
func Test_SendStart_RenewedAsItEnds(t *testing.T) {
	f := newStartFixture(t, records.OperationCreate)
	stepClock(t, records.StaleAfter)
	rec, etag, err := f.store.Get(t.Context(), f.id)
	require.NoError(t, err)
	rec.Properties.StartState, rec.Properties.StartHolder = records.StartSending, "other-worker"
	_, err = f.store.Save(t.Context(), rec, etag)
	require.NoError(t, err)

	db := newSaveFails(f.db, 0)
	// The first read finds the claim, and the second is the one before the save that fails the operation.
	db.at, db.beforeRead = 2, func() {
		rec, etag, err := f.store.Get(t.Context(), f.id)
		require.NoError(t, err)
		rec.Properties.StartRenewal++
		_, err = f.store.Save(t.Context(), rec, etag)
		require.NoError(t, err)
	}
	_, result, err := f.send(t.Context(), db, records.OperationCreate)
	require.NoError(t, err)
	require.Contains(t, result.Error.Message, "can't tell whether AWS took it")
	require.Greater(t, db.reads.Load(), int32(3), "it read the renewed claim again")
	require.Empty(t, f.fake.Calls())
	require.False(t, records.IsWaiting(f.record()))
}

// Test_SendStart_ClaimAfterLostRace saves the record between this delivery's read and save, so the save that claims the
// call loses the race and is tried again. The retry claims the call and sends it.
func Test_SendStart_ClaimAfterLostRace(t *testing.T) {
	f := newStartFixture(t, records.OperationCreate)
	raced := &atomic.Bool{}
	db := racingSave{Client: f.db, before: func() {
		if raced.CompareAndSwap(false, true) {
			// Another delivery claims the call and puts it back, so the record this one claims from changed.
			rec, etag, err := f.store.Get(t.Context(), f.id)
			require.NoError(t, err)
			rec.Properties.StartReason = "busy again"
			_, err = f.store.Save(t.Context(), rec, etag)
			require.NoError(t, err)
		}
	}}
	got, result, err := f.send(t.Context(), db, records.OperationCreate)
	require.NoError(t, err)
	require.Nil(t, result.Error)
	require.NotNil(t, got)
	require.True(t, raced.Load())
	require.Len(t, f.fake.Calls(), 1, "the retry claimed the call and sent it once")
}

// stepClock makes Now move step forward on each read, so a test passes the readiness deadline, or watches a claim stay
// the same for records.StaleAfter, without waiting and whatever the system clock's resolution. It returns a function
// that stops the clock.
func stepClock(t *testing.T, step time.Duration) (stop func()) {
	t.Helper()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(step)
		return at
	}
	t.Cleanup(func() { Now = time.Now })
	return func() {
		mu.Lock()
		defer mu.Unlock()
		step = 0
	}
}

// heldCreate is a handler whose Create waits until the test releases it, or its context ends, before it calls the fake,
// as an AWS SDK call that honors its context.
type heldCreate struct {
	*nativefake.Handler
	entered chan struct{}
	release chan struct{}
}

func holdCreate(f *startFixture) heldCreate {
	h := heldCreate{Handler: f.fake, entered: make(chan struct{}), release: make(chan struct{})}
	f.handler = h
	return h
}

func (h heldCreate) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	close(h.entered)
	select {
	case <-h.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return h.Handler.Create(ctx, request)
}

// claimTiming sets how often a sender renews its claim and how long its lease lasts, until the test ends.
func claimTiming(t *testing.T, renew time.Duration, lease time.Duration) {
	oldRenew, oldLease := records.ClaimRenewInterval, records.ClaimLease
	records.ClaimRenewInterval, records.ClaimLease = renew, lease
	t.Cleanup(func() { records.ClaimRenewInterval, records.ClaimLease = oldRenew, oldLease })
}

// renewedPast is a data store that waits for a newer renewal on every read while the record still shows the
// sender's claim, and counts how many reads saw a new renewal so a test can wait for the watcher to observe it.
type renewedPast struct {
	database.Client
	reads int32
	done  *atomic.Int32
	last  *atomic.Int64
}

func newRenewedPast(db database.Client, reads int32) renewedPast {
	return renewedPast{Client: db, reads: reads, done: &atomic.Int32{}, last: &atomic.Int64{}}
}

func (d renewedPast) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	for wait := time.Now().Add(10 * time.Second); time.Now().Before(wait); {
		obj, err := d.Client.Get(ctx, id, options...)
		if err != nil {
			return nil, err
		}
		rec := &datamodel.AWSResource{}
		if err := obj.As(rec); err != nil {
			return nil, err
		}
		if rec.Properties.StartState != records.StartSending {
			return obj, nil
		}
		if renewal := int64(rec.Properties.StartRenewal); renewal > d.last.Load() {
			d.last.Store(renewal)
			if d.done.Load() < d.reads {
				d.done.Add(1)
			}
			return obj, nil
		}
		time.Sleep(time.Millisecond)
	}
	return nil, errors.New("the sender didn't renew its claim")
}

// bumpRenewal advances StartRenewal before each read except for a run of three, until stopped, so the watcher sees
// the claim change between reads and has to restart its stale countdown each time.
type bumpRenewal struct {
	database.Client
	store   *records.Store
	id      resources.ID
	reads   *atomic.Int32
	skip    [3]int32
	stopped *atomic.Bool
}

func newBumpRenewal(db database.Client, id resources.ID, skip ...int32) bumpRenewal {
	b := bumpRenewal{Client: db, store: records.NewStore(db), id: id, reads: &atomic.Int32{}, stopped: &atomic.Bool{}}
	copy(b.skip[:], skip)
	return b
}

// stop ends the bumps, as when the sender stops renewing its claim.
func (d bumpRenewal) stop() {
	d.stopped.Store(true)
}

func (d bumpRenewal) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	n := d.reads.Add(1)
	if !d.stopped.Load() && n != d.skip[0] && n != d.skip[1] && n != d.skip[2] {
		rec, etag, err := d.store.Get(ctx, d.id)
		if err == nil && rec != nil {
			rec.Properties.StartRenewal++
			_, _ = d.store.Save(ctx, rec, etag)
		}
	}
	return d.Client.Get(ctx, id, options...)
}

// holdLastSave is a data store whose saves that clear the claim wait until the watcher has read the record more times
// again, as counted by reads, so the sender's last save always races the watcher's reads.
type holdLastSave struct {
	database.Client
	reads *atomic.Int32
	more  int32
}

func (d holdLastSave) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	rec := &datamodel.AWSResource{}
	if err := obj.As(rec); err == nil && rec.Properties.StartState == "" {
		for target := d.reads.Load() + d.more; d.reads.Load() < target; {
			if err := sleep(ctx, time.Millisecond); err != nil {
				return err
			}
		}
	}
	return d.Client.Save(ctx, obj, options...)
}

// Test_SendStart_Lease checks that a worker that sends a call that waited keeps its claim while it is alive, so
// another delivery never fails the operation, which would let a request remove the record while the call creates the
// resource, and that a sender that can't keep its claim stops its call.
func Test_SendStart_Lease(t *testing.T) {
	t.Run("another delivery waits for a live sender however long it sends", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		claimTiming(t, time.Millisecond, time.Hour)
		held := holdCreate(f)
		// A send that can't finish fails the test instead of hanging it.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		type sent struct {
			rec    *datamodel.AWSResource
			result ctrl.Result
			err    error
		}
		first := make(chan sent, 1)
		go func() {
			rec, result, err := f.send(ctx, f.db, records.OperationCreate)
			first <- sent{rec, result, err}
		}()
		<-held.entered

		// The other delivery's clock moves most of StaleAfter on each read, so it would take the sender for stopped
		// after two reads that see the same claim.
		stepClock(t, records.StaleAfter/2)
		db := newRenewedPast(f.db, 5)
		second := make(chan sent, 1)
		go func() {
			rec, result, err := f.send(ctx, db, records.OperationCreate)
			second <- sent{rec, result, err}
		}()
		require.Eventually(t, func() bool { return db.done.Load() == db.reads }, 10*time.Second, time.Millisecond)
		require.Equal(t, records.StartSending, f.record().Properties.StartState, "the sender keeps its claim")
		close(held.release)

		for _, got := range []sent{<-first, <-second} {
			require.NoError(t, got.err)
			require.Nil(t, got.result.Error)
			require.NotNil(t, got.rec, "%+v", got.result)
		}
		require.Len(t, f.fake.Calls(), 1, "only the sender creates the resource")
		rec := f.record()
		require.False(t, records.IsWaiting(rec))
		require.Empty(t, rec.Properties.StartHolder)
		require.NotNil(t, f.cc.Resource(startType, rec.Properties.AWSIdentifier), "the record keeps the resource the sender made")
	})

	t.Run("a watcher restarts its stale countdown when the claim changes", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		claimTiming(t, time.Hour, time.Hour)
		held := holdCreate(f)
		// A send that can't finish fails the test instead of hanging it.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		type sent struct {
			rec    *datamodel.AWSResource
			result ctrl.Result
			err    error
		}
		db := newBumpRenewal(f.db, f.id, 6, 7, 8)
		// The sender's last save waits until the watcher read the record 8 more times, enough for it to take an
		// unchanged claim for stopped, so the save always races the watcher.
		first := make(chan sent, 1)
		go func() {
			rec, result, err := f.send(ctx, holdLastSave{Client: f.db, reads: db.reads, more: 8}, records.OperationCreate)
			first <- sent{rec, result, err}
		}()
		<-held.entered

		stopClock := stepClock(t, records.StaleAfter/8)
		second := make(chan sent, 1)
		go func() {
			rec, result, err := f.send(ctx, db, records.OperationCreate)
			second <- sent{rec, result, err}
		}()
		var early *sent
		require.Eventually(t, func() bool {
			select {
			case got := <-second:
				early = &got
				return true
			default:
			}
			return db.reads.Load() >= 12
		}, 10*time.Second, time.Millisecond)
		if early != nil {
			require.FailNow(t, "the watcher took a live sender for stopped", "error: %v", early.result.Error)
		}
		require.Equal(t, records.StartSending, f.record().Properties.StartState, "the watcher still sees a live sender")
		// Bumps after the release could make the sender's last save lose every retry and leave the claim, and the
		// watcher, seeing it still change, would wait for it forever. Stopping the clock first keeps the watcher from
		// taking the sender for stopped once the claim stays the same, however long the sender takes to save.
		stopClock()
		db.stop()
		close(held.release)
		for _, got := range []sent{<-first, <-second} {
			require.NoError(t, got.err)
			require.Nil(t, got.result.Error)
			require.NotNil(t, got.rec)
		}
	})

	t.Run("a sender whose lease ends stops its call", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		claimTiming(t, time.Hour, 10*time.Millisecond)
		holdCreate(f)
		rec, result, err := f.send(t.Context(), f.db, records.OperationCreate)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.Equal(t, `UCP stopped sending the create of the AWS resource "app-native", because it couldn't keep its claim on the call, so it can't tell whether AWS took it. Deploy again to continue.`, result.Error.Message)
		require.Empty(t, f.fake.Calls(), "the call never reached AWS")
		kept := f.record()
		require.False(t, records.IsWaiting(kept))
		require.Empty(t, kept.Properties.StartHolder)
		require.NotEmpty(t, kept.Properties.ClientToken, "the next deploy looks for the create")
	})

	t.Run("a sender that can't save its renewals stops its call", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		claimTiming(t, time.Millisecond, 50*time.Millisecond)
		held := holdCreate(f)
		// The first save claims the call, and the rest fail.
		_, result, err := f.send(t.Context(), newSaveFails(f.db, 2), records.OperationCreate)
		require.NoError(t, err)
		require.True(t, result.Requeue, "it can't save the failure either, so the operation runs again")
		select {
		case <-held.entered:
		default:
			t.Fatal("the call started")
		}
		require.Empty(t, f.fake.Calls(), "the call never reached AWS")
		require.Equal(t, records.StartSending, f.record().Properties.StartState, "another delivery ends the claim once it stops changing")
	})

	t.Run("a sender whose claim another worker took stops its call", func(t *testing.T) {
		f := newStartFixture(t, records.OperationCreate)
		claimTiming(t, time.Millisecond, time.Hour)
		held := holdCreate(f)
		go func() {
			<-held.entered
			takeClaim(t, f, "other-worker")
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		rec, result, err := f.send(ctx, f.db, records.OperationCreate)
		require.NoError(t, err)
		require.Nil(t, rec)
		require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
		require.Empty(t, f.fake.Calls(), "the call never reached AWS")
		require.Equal(t, "other-worker", f.record().Properties.StartHolder)
	})
}

// takeClaim saves holder as the claim's holder, as another worker that took it, trying again when a renewal saves the
// record first.
func takeClaim(t *testing.T, f *startFixture, holder string) {
	for {
		rec, etag, err := f.store.Get(t.Context(), f.id)
		if err != nil {
			t.Error(err)
			return
		}
		rec.Properties.StartHolder = holder
		_, err = f.store.Save(t.Context(), rec, etag)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			if err != nil {
				t.Error(err)
			}
			return
		}
	}
}

// claimHolders is a data store that keeps the holder of each claim saved.
type claimHolders struct {
	database.Client
	mu      *sync.Mutex
	holders *[]string
}

func (d claimHolders) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	rec := &datamodel.AWSResource{}
	if err := obj.As(rec); err == nil && rec.Properties.StartState == records.StartSending && rec.Properties.StartRenewal == 0 {
		d.mu.Lock()
		*d.holders = append(*d.holders, rec.Properties.StartHolder)
		d.mu.Unlock()
	}
	return d.Client.Save(ctx, obj, options...)
}

// Test_SendStart_HolderPerClaim checks that each claim of an operation has its own holder, so a worker that watched
// the claim of an attempt AWS didn't take never takes a later claim for the same one.
func Test_SendStart_HolderPerClaim(t *testing.T) {
	f := newStartFixture(t, records.OperationCreate)
	f.fake.SetBusy(1)
	holders := []string{}
	db := claimHolders{Client: f.db, mu: &sync.Mutex{}, holders: &holders}
	rec, _, err := f.send(t.Context(), db, records.OperationCreate)
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.Len(t, holders, 2)
	require.NotEqual(t, holders[0], holders[1])
}

// failedAfterTakeover is a handler whose Create fails after another worker took the claim.
type failedAfterTakeover struct {
	*nativefake.Handler
	f *startFixture
}

func (h failedAfterTakeover) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	takeClaim(h.f.t, h.f, "other-worker")
	return "", errors.New("the service failed")
}

// Test_SendStart_FailedAfterTakeover checks that a sender whose call fails after another worker took its claim leaves
// the operation to that worker, instead of reporting it succeeded.
func Test_SendStart_FailedAfterTakeover(t *testing.T) {
	for _, lease := range []time.Duration{time.Hour, 0} {
		t.Run(lease.String(), func(t *testing.T) {
			f := newStartFixture(t, records.OperationCreate)
			// A lease of 0 ends the claim before the call returns.
			claimTiming(t, time.Hour, lease)
			f.handler = failedAfterTakeover{Handler: f.fake, f: f}
			rec, result, err := f.send(t.Context(), f.db, records.OperationCreate)
			require.NoError(t, err)
			require.Nil(t, rec)
			require.Equal(t, v1.ProvisioningStateCanceled, result.ProvisioningState())
			kept := f.record()
			require.Equal(t, "other-worker", kept.Properties.StartHolder, "the other worker's claim stays")
			require.Equal(t, records.StartSending, kept.Properties.StartState)
		})
	}
}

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

package controller

import (
	"context"
	"encoding/json"
	"testing"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	ctrl "github.com/radius-project/radius/pkg/armrpc/asyncoperation/controller"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const dataAccessTarget = "/planes/radius/local/resourceGroups/g/providers/Radius.Compute/containers/c"

var heldOperation = dataaccess.Operation{
	Envelope: execution.Envelope{RecordID: "record", OperationID: "operation"},
	Attempt:  execution.Attempt{ID: "attempt", Generation: 1},
	Work:     execution.RoutedWork{ResourceID: dataAccessTarget, Action: "DELETE"},
}

type recordingCaller struct {
	reads   []dataaccess.Read
	deletes []dataaccess.Target
}

func (r *recordingCaller) Get(_ context.Context, request dataaccess.Read) (*dataaccess.Object, error) {
	r.reads = append(r.reads, request)
	return &dataaccess.Object{ID: request.Target, ETag: "etag", Data: json.RawMessage(`{"name":"c"}`)}, nil
}

func (r *recordingCaller) Save(context.Context, dataaccess.Save) (*dataaccess.Object, error) {
	panic("unexpected save")
}

func (r *recordingCaller) Delete(_ context.Context, request dataaccess.Target) error {
	r.deletes = append(r.deletes, request)
	return nil
}

// enforcedOptions returns controller options whose direct database fails the test on any call.
func enforcedOptions(t *testing.T, caller dataaccess.Caller) ctrl.Options {
	return ctrl.Options{
		DatabaseClient: database.NewMockClient(gomock.NewController(t)),
		DataAccess:     &dataaccess.Resolver{Mode: authz.ModeEnforce, Client: caller},
	}
}

func Test_InertDeleteController_DataAccess(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			caller := &recordingCaller{}
			opts := enforcedOptions(t, caller)
			opts.DataAccess.Mode = mode
			controller, err := NewInertDeleteController(opts)
			require.NoError(t, err)

			request := &ctrl.Request{ResourceID: dataAccessTarget}
			_, err = controller.Run(t.Context(), request)
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied, "no held operation never falls back to the database")
			require.Equal(t, v1.CodeOperationNotAssigned, denied.Code)
			require.Empty(t, caller.deletes)

			result, err := controller.Run(dataaccess.WithOperation(t.Context(), heldOperation), request)
			require.NoError(t, err)
			require.Equal(t, ctrl.Result{}, result)
			require.Equal(t, []dataaccess.Target{{Operation: heldOperation, Target: dataAccessTarget}}, caller.deletes)
		})
	}
}

func Test_DynamicResourceController_DataAccess(t *testing.T) {
	caller := &recordingCaller{}
	opts := enforcedOptions(t, caller)
	c, err := NewDynamicResourceController(opts, nil, nil, nil, nil)
	require.NoError(t, err)
	controller := c.(*DynamicResourceController)

	_, err = controller.getResourceDataFromStorage(t.Context(), dataAccessTarget)
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Empty(t, caller.reads)

	data, err := controller.getResourceDataFromStorage(dataaccess.WithOperation(t.Context(), heldOperation), dataAccessTarget)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"name": "c"}, data)
	parent := heldOperation
	require.Equal(t, []dataaccess.Read{{Target: dataAccessTarget, Parent: &parent}}, caller.reads)

	// Every selected controller inherits the record-bound store.
	name := "Radius.Compute/containers"
	for _, method := range []v1.OperationMethod{v1.OperationPut, v1.OperationDelete} {
		for _, capabilities := range [][]*string{nil, {toPtr("ManualResourceProvisioning")}} {
			selected, err := controller.selectController(v1.OperationType{Type: name, Method: method}, &v20231001preview.ResourceTypeResource{
				Name: &name, Properties: &v20231001preview.ResourceTypeProperties{Capabilities: capabilities},
			})
			require.NoError(t, err)
			store, err := selected.(interface {
				Store(context.Context) (database.Client, error)
			}).Store(t.Context())
			require.ErrorAs(t, err, &denied, "%s %v", method, capabilities)
			require.Nil(t, store)
		}
	}
}

func toPtr[T any](v T) *T { return &v }

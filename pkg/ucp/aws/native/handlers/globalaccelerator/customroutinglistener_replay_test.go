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

package globalaccelerator

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The listener recordings need a custom routing accelerator with no listener on ports 7000 to 7299,
// RADIUS_REC_ACCELERATOR_ARN.

// Test_Replay_CustomRoutingListener creates a listener, finds it by its accelerator and port ranges, widens its port
// ranges, and deletes it, against AWS's responses. Each change leaves the accelerator IN_PROGRESS until AWS deploys it.
// Find sends the create again with the create's client token, which AWS answers with the listener. With another token,
// as for a listener another writer made with the same values, AWS refuses the create with InvalidPortRangeException,
// so Find returns a conflict. That Find runs with the delete permissions, as for a DELETE of a lost create.
func Test_Replay_CustomRoutingListener(t *testing.T) {
	s := awsreplay.New(t, "testdata/customroutinglistener.json")
	h := NewCustomRoutingListener(globalaccelerator.NewFromConfig(s.Config(t.Context())))
	properties := map[string]any{"AcceleratorArn": s.Input("RADIUS_REC_ACCELERATOR_ARN"), "PortRanges": portRanges(7000, 7099)}
	update := map[string]any{"AcceleratorArn": properties["AcceleratorArn"], "PortRanges": portRanges(7000, 7099, 7200, 7299)}
	recording{
		handler:    h,
		session:    s,
		properties: properties,
		update:     update,
		afterCreate: func(t *testing.T, identifier string, token string) {
			end := s.Scope(listenerType, "create")
			found, err := h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: token, FromRecord: true})
			end()
			require.NoError(t, err)
			require.Equal(t, identifier, found, "Find finds the listener by its port ranges, and AWS returns it for the create's token")

			end = s.Scope(listenerType, "delete")
			found, err = h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: uuid.NewString(), FromRecord: true})
			end()
			require.Empty(t, found, "a listener another writer made is never adopted")
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.Conflict, "AWS refused the create sent again: %v", err)
			require.Contains(t, failure.Message, codeInvalidPortRange)
		},
		created: func(t *testing.T, got map[string]any) { nativetest.RequireSubset(t, properties, got) },
		updated: func(t *testing.T, got map[string]any) { nativetest.RequireSubset(t, update, got) },
	}.run(t)
}

// Test_Replay_CustomRoutingListenerRejected creates a listener of an accelerator AWS doesn't have, which AWS rejects,
// so UCP answers 400 and drops the record, and deletes a listener AWS doesn't have, which is not found.
func Test_Replay_CustomRoutingListenerRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/customroutinglistenerrejected.json")
	h := NewCustomRoutingListener(globalaccelerator.NewFromConfig(s.Config(t.Context())))
	missing := "arn:aws:globalaccelerator::" + s.Input("RADIUS_REC_ACCOUNT") + ":accelerator/00000000-0000-4000-8000-000000000000"
	end := s.Scope(listenerType, "create")
	arn, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: uuid.NewString(), Properties: map[string]any{
		"AcceleratorArn": missing, "PortRanges": portRanges(7000, 7099),
	}})
	end()
	require.Empty(t, arn, "AWS made nothing")
	requireRejected(t, err, codeAcceleratorNotFound)

	end = s.Scope(listenerType, "delete")
	err = h.Delete(t.Context(), testRegion, missing+"/listener/00000000")
	end()
	require.ErrorIs(t, err, native.ErrNotFound)
}

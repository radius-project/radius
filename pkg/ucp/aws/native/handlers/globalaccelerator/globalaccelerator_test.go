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
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

const (
	// testRegion is a region other than apiRegion, to show the handlers call apiRegion whatever the request's.
	testRegion = "eu-west-1"

	// testAcceleratorArn and testListenerArn are an accelerator and a listener seed puts in the store, which the
	// listener and endpoint group tests use. The listener has ports 5000 to 5999.
	testAcceleratorArn = "arn:aws:globalaccelerator::" + testAccount + ":accelerator/0000aaaa-0000-4000-8000-000000000000"
	testListenerArn    = testAcceleratorArn + "/listener/0000aaaa"
)

func readSchema(t *testing.T, name string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + name)
	require.NoError(t, err)
	return string(b)
}

// seed puts testAcceleratorArn and testListenerArn in store, deployed.
func seed(store *awsfake.CloudControl) {
	seedAccelerator(store)
	store.Put(listenerType, testListenerArn, map[string]any{
		"ListenerArn": testListenerArn, "AcceleratorArn": testAcceleratorArn,
		"PortRanges": []any{map[string]any{"FromPort": float64(5000), "ToPort": float64(5999)}},
	})
}

// seedAccelerator puts testAcceleratorArn in store, deployed.
func seedAccelerator(store *awsfake.CloudControl) {
	store.Put(acceleratorType, testAcceleratorArn, map[string]any{
		"AcceleratorArn": testAcceleratorArn, "Name": "seed", "Enabled": true, "IpAddressType": ipv4, "FlowLogsEnabled": false,
		"Ipv4Addresses": []any{"192.0.2.200", "192.0.2.201"}, "DnsName": "a0000000000000000.awsglobalaccelerator.com",
	})
}

// newSeeded returns a fake with seed's accelerator and listener.
func newSeeded() *fake {
	store := awsfake.NewCloudControl()
	seed(store)
	return newFake(store)
}

// requireFailure requires err to be a *native.Failure with the outcome and client error, and returns its message.
func requireFailure(t *testing.T, err error, outcome native.Outcome, client bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, client, failure.ClientError, failure.Message)
	return failure.Message
}

// requireNotReady requires err to be a *native.NotReady, and returns its reason.
func requireNotReady(t *testing.T, err error) string {
	t.Helper()
	var notReady *native.NotReady
	require.True(t, errors.As(err, &notReady), "want NotReady, got %v", err)
	return notReady.Reason
}

// requireWait requires err to be a *native.NotReady that says whether AWS changed part of the operation
// (native.NotReady.Changed), and returns its reason.
func requireWait(t *testing.T, err error, changed bool) string {
	t.Helper()
	var notReady *native.NotReady
	require.True(t, errors.As(err, &notReady), "want NotReady, got %v", err)
	require.Equal(t, changed, notReady.Changed, notReady.Reason)
	return notReady.Reason
}

// with returns properties with changes, where a nil value removes the property.
func with(properties map[string]any, changes map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range properties {
		out[k] = v
	}
	for k, v := range changes {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

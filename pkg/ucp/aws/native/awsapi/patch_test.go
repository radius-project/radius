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

package awsapi

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

func Test_Patched(t *testing.T) {
	current := map[string]any{
		"Name":  "a",
		"Forms": map[string]any{"Kept": map[string]any{"Required": false}, "Removed": map[string]any{"Required": true}},
	}
	patched, err := Patched(native.UpdateRequest{Current: current, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationReplace, Path: "/Name", Value: "b"},
		{Type: jsondiff.OperationRemove, Path: "/Forms/Removed"},
		{Type: jsondiff.OperationAdd, Path: "/Forms/Added", Value: map[string]any{"Required": true}},
	}}, "the settings")
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"Name":  "b",
		"Forms": map[string]any{"Kept": map[string]any{"Required": false}, "Added": map[string]any{"Required": true}},
	}, patched, "a value the patch doesn't touch stays as AWS has it")
	require.Equal(t, "a", current["Name"], "Current is left as it is")

	_, err = Patched(native.UpdateRequest{Current: current, Patch: jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/Missing"}}}, "the settings")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.False(t, failure.ClientError)
	require.Contains(t, failure.Message, "UCP's update doesn't apply to the settings AWS has: ")
	require.Contains(t, failure.Message, ". Deploy again.")
}

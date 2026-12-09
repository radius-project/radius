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

package converter

import (
	"math"
	"net/http"
	"testing"

	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

func TestDynamicResourceSignedZeroBoundInputs(t *testing.T) {
	input := execution.Input{Method: http.MethodPut,
		Path:       "/planes/radius/local/resourceGroups/dev/providers/Test.Resources/widgets/w",
		APIVersion: "2023-10-01-preview"}
	var hashes []string
	for _, number := range []string{"0", "-0"} {
		input.Body = []byte(`{"properties":{"value":` + number + `}}`)
		resource, err := DynamicResourceDataModelFromVersioned(input.Body, input.APIVersion)
		require.NoError(t, err)
		require.Equal(t, number == "-0", math.Signbit(resource.Properties["value"].(float64)))
		hash, err := input.Hash()
		require.NoError(t, err)
		hashes = append(hashes, hash)
	}
	require.NotEqual(t, hashes[0], hashes[1])
}

func TestDynamicResourceCaseAliasesRemainDistinctBoundInputs(t *testing.T) {
	t.Parallel()
	for _, alias := range []string{"Properties", "propertie\u017f"} {
		first := []byte(`{"properties":{"image":"nginx","replicas":1},"` + alias + `":{"image":"evil"}}`)
		reversed := []byte(`{"` + alias + `":{"image":"evil"},"properties":{"image":"nginx","replicas":1}}`)
		a, err := DynamicResourceDataModelFromVersioned(first, "2023-10-01-preview")
		require.NoError(t, err)
		b, err := DynamicResourceDataModelFromVersioned(reversed, "2023-10-01-preview")
		require.NoError(t, err)
		require.Equal(t, "evil", a.Properties["image"])
		require.Equal(t, "nginx", b.Properties["image"])
		require.Equal(t, float64(1), a.Properties["replicas"])
		input := execution.Input{Method: http.MethodPut,
			Path:       "/planes/radius/local/resourceGroups/dev/providers/Test.Resources/widgets/w",
			APIVersion: "2023-10-01-preview", Body: first}
		hashA, err := input.Hash()
		require.NoError(t, err)
		input.Body = reversed
		hashB, err := input.Hash()
		require.NoError(t, err)
		require.NotEqual(t, hashA, hashB, "different decoded resources must not share an input hash")
	}
}

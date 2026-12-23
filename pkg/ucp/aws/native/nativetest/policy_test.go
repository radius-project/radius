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

package nativetest

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_WithUnquotedCondition_QuotedScalars(t *testing.T) {
	for _, policy := range []string{
		`{"Statement":[{"Effect":"Allow"}]}`,
		`{"Statement":{"Effect":"Allow"}}`,
	} {
		unquoted := WithUnquotedCondition(policy)
		require.Contains(t, unquoted, `"aws:SecureTransport":true`)
		require.Contains(t, unquoted, `"aws:MultiFactorAuthAge":3600`)

		var doc any
		require.NoError(t, json.Unmarshal([]byte(unquoted), &doc))
		b, err := json.Marshal(QuotedScalars(doc))
		require.NoError(t, err)
		require.Contains(t, string(b), `"aws:SecureTransport":"true"`)
		require.Contains(t, string(b), `"aws:MultiFactorAuthAge":"3600"`)
	}
	require.Equal(t, "not json", WithUnquotedCondition("not json"))
	require.Equal(t, []any{"1700000000", "x"}, QuotedScalars([]any{float64(1700000000), "x"}))
}

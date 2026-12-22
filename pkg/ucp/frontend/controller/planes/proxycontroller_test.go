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

package planes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/stretchr/testify/require"
)

func Test_ProxyController_DebugHeaderLogsRedactSecrets(t *testing.T) {
	const proof = "winnerOnlyProofZ3VhcmQtdGhpcy1zZWNyZXQ"
	c, err := NewProxyController(armrpc_controller.Options{})
	require.NoError(t, err)

	var logs strings.Builder
	logger := funcr.New(func(prefix, args string) { logs.WriteString(args + "\n") }, funcr.Options{Verbosity: ucplog.LevelDebug})
	ctx := logr.NewContext(t.Context(), logger)

	// The path is not a plane URL, so Run stops after logging the headers.
	req := httptest.NewRequest(http.MethodGet, "/not-a-plane", nil)
	req.Header[strings.ToLower(execution.AttemptHeader)] = []string{"v=2;attemptId=6f1c2f4e-8a63-4d55-9b1e-0f3a8c7d2e10;generation=3;proof=" + proof}
	req.Header.Set("Authorization", "Bearer plane-token-secret")

	_, err = c.Run(ctx, httptest.NewRecorder(), req.WithContext(ctx))
	require.Error(t, err)

	output := logs.String()
	require.Contains(t, output, "incoming request header", "DEBUG header logs must be captured")
	require.NotContains(t, output, proof)
	require.NotContains(t, output, "plane-token-secret")
}

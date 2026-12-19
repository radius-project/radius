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

package execution

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
)

func TestPreviewCoverage(t *testing.T) {
	const (
		group      = "/planes/radius/local/resourceGroups/team"
		deployment = group + "/providers/Microsoft.Resources/deployments/dt"
		env        = group + "/providers/Applications.Core/environments/team-env"
	)
	now := time.Now()
	coverage := NewPreviewCoverage(func() time.Time { return now })
	coverage.add(previewEntry{
		approval: model.Approval{Routes: []model.ActionTarget{{Action: "Applications.Core/environments/write", Target: env}}},
		expires:  now.Add(time.Minute), deployment: deployment, group: group,
	})

	controller := []struct {
		method, path string
		want         bool
	}{
		{http.MethodPut, deployment, true},
		{http.MethodPut, strings.ToLower(deployment), true},
		{http.MethodPut, group, true},
		{http.MethodDelete, env, true},
		{http.MethodPut, env, false},
		{http.MethodDelete, deployment, false},
		{http.MethodDelete, deploymentTarget, false},
		{http.MethodPut, deploymentTarget, false},
		{http.MethodPut, "/planes/radius/local/resourceGroups/other", false},
		{http.MethodPost, deployment, false},
	}
	for _, tc := range controller {
		require.Equal(t, tc.want, coverage.coversController(tc.method, tc.path), "controller %s %s", tc.method, tc.path)
	}
	now = now.Add(time.Minute)
	require.False(t, coverage.coversController(http.MethodPut, deployment), "expired")

	// The plan's expiry is capped at the coverage lifetime, and the oldest
	// entry is dropped past the entry bound.
	coverage.add(previewEntry{deployment: "/first", expires: now.Add(24 * time.Hour)})
	now = now.Add(previewCoverageLifetime - time.Second)
	require.True(t, coverage.coversController(http.MethodPut, "/first"))
	for range previewCoverageEntries {
		coverage.add(previewEntry{deployment: "/later"})
	}
	require.False(t, coverage.coversController(http.MethodPut, "/first"), "the oldest entry is dropped")
	now = now.Add(time.Second)
	require.True(t, coverage.coversController(http.MethodPut, "/later"))

	var none *PreviewCoverage
	none.add(previewEntry{deployment: "/first"})
	require.False(t, none.coversController(http.MethodPut, "/first"))
}

// Coverage only changes dryRun logging; enforce ignores it.
func TestPreviewCoverageModes(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, covered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/covered=%t", mode, covered), func(t *testing.T) {
				_, r, _ := sourceRuntime(t)
				r.options.ComponentMode = mode
				if covered {
					r.options.Coverage.add(previewEntry{deployment: deploymentTarget})
				}
				dryRun := mode == authz.ModeDryRun
				require.Equal(t, dryRun && covered, r.CoversPreview("controller", http.MethodPut, deploymentTarget))
				require.False(t, r.CoversPreview("bicep-de", http.MethodPut, deploymentTarget))

				var logs []string
				ctx := logr.NewContext(controllerContext(t), funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{}))
				_, response := r.BindProxyRequest(deploymentRequest(ctx, deploymentTarget, "{}"), deploymentTarget)
				if mode == authz.ModeEnforce {
					requireResponse(t, response, http.StatusForbidden, v1.CodeAuthorizationFailed)
					return
				}
				require.Nil(t, response)
				output := strings.Join(logs, "\n")
				require.Equal(t, dryRun && !covered, strings.Contains(output, `"authzWouldDeny":true`))
				require.Equal(t, dryRun && covered, strings.Contains(output, "Execution preview covers request"))
			})
		}
	}
	require.False(t, NewRuntime(RuntimeOptions{ComponentMode: authz.ModeDryRun}).CoversPreview("controller", http.MethodPut, deploymentTarget),
		"no controller source is configured")
}

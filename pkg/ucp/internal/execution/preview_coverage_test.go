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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/ucp/authorization"
)

func TestPreviewCoverage(t *testing.T) {
	const (
		group      = "/planes/radius/local/resourceGroups/team"
		deployment = group + "/providers/Microsoft.Resources/deployments/dt"
		env        = group + "/providers/Applications.Core/environments/team-env"
		secrets    = group + "/providers/Applications.Core/secretStores/team-secrets"
	)
	now := time.Now()
	coverage := NewPreviewCoverage(func() time.Time { return now })
	coverage.add(previewEntry{
		approval: model.Approval{Subject: "subject", RootInputHash: "planned", Routes: []model.ActionTarget{
			{Action: "Applications.Core/environments/write", Target: env},
			{Action: "Applications.Core/secretStores/listSecrets/action", Target: secrets},
		}},
		expires: now.Add(time.Minute), deployment: deployment, group: group, source: "uid",
	})
	hash := func(h string) func(model.Approval) bool {
		return func(a model.Approval) bool { return h != "" && a.RootInputHash == h }
	}

	puts := []struct {
		path, hash string
		want       bool
	}{
		{deployment, "planned", true},
		{strings.ToLower(deployment), "planned", true},
		{deployment, "changed", false},
		{deployment, "", false},
		{group, "", true},
		{env, "planned", false},
		{"/planes/radius/local/resourceGroups/other", "", false},
	}
	for _, tc := range puts {
		require.Equal(t, tc.want, coverage.coversPut(tc.path, hash(tc.hash)), "PUT %s with %q", tc.path, tc.hash)
	}

	// Output DELETEs are covered only for previewed writes, and only after a
	// deletion preview of the same source.
	require.Empty(t, coverage.deleteSubjects(env), "the source is not being deleted")
	coverage.add(previewEntry{deleting: "other-uid", expires: now.Add(time.Minute)})
	require.Empty(t, coverage.deleteSubjects(env), "another source is being deleted")
	coverage.add(previewEntry{deleting: "uid", expires: now.Add(time.Minute)})
	require.Equal(t, []string{"subject"}, coverage.deleteSubjects(env))
	require.Equal(t, []string{"subject"}, coverage.deleteSubjects(strings.ToLower(env)))
	for _, path := range []string{secrets, deployment, group} {
		require.Empty(t, coverage.deleteSubjects(path), "DELETE %s", path)
	}

	now = now.Add(time.Minute)
	require.False(t, coverage.coversPut(group, hash("")), "expired")
	require.Empty(t, coverage.deleteSubjects(env), "expired")

	// The plan's expiry is capped at the coverage lifetime, and the oldest
	// entry is dropped past the entry bound.
	coverage.add(previewEntry{group: "/first", expires: now.Add(24 * time.Hour)})
	now = now.Add(previewCoverageLifetime - time.Second)
	require.True(t, coverage.coversPut("/first", hash("")))
	for range previewCoverageEntries {
		coverage.add(previewEntry{group: "/later"})
	}
	require.False(t, coverage.coversPut("/first", hash("")), "the oldest entry is dropped")
	now = now.Add(time.Second)
	require.True(t, coverage.coversPut("/later", hash("")))

	var none *PreviewCoverage
	none.add(previewEntry{group: "/first"})
	require.False(t, none.coversPut("/first", hash("")))
	require.Empty(t, none.deleteSubjects("/first"))
}

// Coverage only changes dryRun logging, and only for the input the preview
// approved; enforce ignores it.
func TestPreviewCoverageModes(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, body := range []string{deploymentBody, `{"properties":{"mode":"Complete","template":{"resources":{}}}}`} {
			covered := body == deploymentBody
			t.Run(fmt.Sprintf("%s/covered=%t", mode, covered), func(t *testing.T) {
				_, r, _ := sourceRuntime(t)
				r.options.ComponentMode = mode
				// The controller previews, and UCP's router forwards, the
				// normalized path; the hook sees the path as sent.
				target := middleware.NormalizeRoutingPath(deploymentTarget)
				input, err := model.InputFromRequest(deploymentRequest(t.Context(), target, deploymentBody), "", model.MaxRoutedBodyBytes)
				require.NoError(t, err)
				planned, err := input.Hash()
				require.NoError(t, err)
				r.options.Coverage.add(previewEntry{approval: model.Approval{RootInputHash: planned}, deployment: target})
				dryRun := mode == authz.ModeDryRun

				req := deploymentRequest(t.Context(), deploymentTarget, body)
				require.Equal(t, dryRun && covered, r.CoversPreview("controller", req, deploymentTarget))
				forwarded, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				require.Equal(t, body, string(forwarded), "the body stays forwardable")
				require.False(t, r.CoversPreview("bicep-de", deploymentRequest(t.Context(), deploymentTarget, body), deploymentTarget))

				var logs []string
				ctx := logr.NewContext(controllerContext(t), funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{}))
				_, response := r.BindProxyRequest(deploymentRequest(ctx, target, body), target)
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
	req := deploymentRequest(t.Context(), deploymentTarget, deploymentBody)
	require.False(t, NewRuntime(RuntimeOptions{ComponentMode: authz.ModeDryRun}).CoversPreview("controller", req, deploymentTarget),
		"no controller source is configured")
}

// A covered deployment PUT rechecks the live source, as enforce's record
// check does: a source that started terminating after its preview is no
// longer covered.
func TestPreviewCoverageTerminatingSource(t *testing.T) {
	for name, terminating := range map[string]bool{"live": false, "terminating": true} {
		t.Run(name, func(t *testing.T) {
			f, r, v := sourceRuntime(t)
			r.options.ComponentMode = authz.ModeDryRun
			target := middleware.NormalizeRoutingPath(deploymentTarget)
			input, err := model.InputFromRequest(deploymentRequest(t.Context(), target, deploymentBody), "", model.MaxRoutedBodyBytes)
			require.NoError(t, err)
			approval := subjectApproval(t, f, sourceProvenance())
			approval.RootInputHash, err = input.Hash()
			require.NoError(t, err)
			r.options.Coverage.add(previewEntry{approval: approval, deployment: target})
			if terminating {
				v.terminate()
			}

			require.Equal(t, !terminating, r.CoversPreview("controller", deploymentRequest(t.Context(), deploymentTarget, deploymentBody), deploymentTarget))
		})
	}
}

// A DELETE is covered only while the previewed subject may still delete the
// output, as enforce's delete-only record requires; a write is not enough.
func TestPreviewCoverageDeletePermission(t *testing.T) {
	for name, denied := range map[string]bool{"allowed": false, "delete denied": true} {
		t.Run(name, func(t *testing.T) {
			f, r, _ := sourceRuntime(t)
			r.options.ComponentMode = authz.ModeDryRun
			approval := subjectApproval(t, f, sourceProvenance())
			approval.Routes = []model.ActionTarget{{Action: ownedWrite, Target: ownedResource}}
			r.options.Coverage.add(previewEntry{approval: approval, source: sourceProvenance().Source.UID})
			r.options.Coverage.add(previewEntry{deleting: sourceProvenance().Source.UID})
			f.denied = denied
			f.policyChecks = nil

			req := httptest.NewRequest(http.MethodDelete, "http://ucp"+ownedResource, nil).WithContext(controllerContext(t))
			require.Equal(t, !denied, r.CoversPreview("controller", req, ownedResource))
			require.Equal(t, []authorization.Check{{Permission: ownedDelete, Target: ownedResource}}, f.policyChecks,
				"the subject's current delete permission is checked")
		})
	}
}

// Enforce refuses a deployment PUT without the runtime's issue adapters, so
// dryRun does not cover one, and does not reach the missing router.
func TestPreviewCoverageMissingRouter(t *testing.T) {
	_, r, _ := sourceRuntime(t)
	r.options.ComponentMode = authz.ModeDryRun
	r.options.Router = nil
	target := middleware.NormalizeRoutingPath(deploymentTarget)
	input, err := model.InputFromRequest(deploymentRequest(t.Context(), target, deploymentBody), "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	planned, err := input.Hash()
	require.NoError(t, err)
	r.options.Coverage.add(previewEntry{approval: model.Approval{RootInputHash: planned}, deployment: target})

	require.NotPanics(t, func() {
		require.False(t, r.CoversPreview("controller", deploymentRequest(t.Context(), deploymentTarget, deploymentBody), deploymentTarget))
	})
	var logs []string
	ctx := logr.NewContext(controllerContext(t), funcr.NewJSON(func(entry string) { logs = append(logs, entry) }, funcr.Options{}))
	require.NotPanics(t, func() {
		_, response := r.BindProxyRequest(deploymentRequest(ctx, target, deploymentBody), target)
		require.Nil(t, response)
	})
	require.Contains(t, strings.Join(logs, "\n"), `"authzWouldDeny":true`)
}

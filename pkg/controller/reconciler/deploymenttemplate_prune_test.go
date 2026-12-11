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

package reconciler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments/v3"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
)

type c10Pruner struct {
	requests []kubeauthz.SourcePruneRequest
	out      kubeauthz.SourcePruneResponse
	err      error
}

// c10Deletes records the compatibility path's DELETE and stops it there.
type c10Deletes struct {
	c6Deployments
	deleted []string
}

func (d *c10Deletes) Delete(_ context.Context, resourceID, _ string) (sdkclients.Poller[sdkclients.ClientDeleteResponse], error) {
	d.deleted = append(d.deleted, resourceID)
	return nil, errors.New("stop after dispatch")
}

func (p *c10Pruner) PruneSource(_ context.Context, request kubeauthz.SourcePruneRequest) (kubeauthz.SourcePruneResponse, error) {
	p.requests = append(p.requests, request)
	return p.out, p.err
}

// TestC10EnforcePrunesUndeclaredOutputs asks UCP for the outputs a live,
// up-to-date template no longer declares. Status only names the source; the
// outputs leave status, and the template becomes Ready, only on UCP's Pruned
// report. Every other answer, including outputs UCP defers deleting, keeps
// them PendingDelete with the finalizer.
func TestC10EnforcePrunesUndeclaredOutputs(t *testing.T) {
	stale := c3Group + "/providers/Applications.Core/containers/old"
	shared := c3Group + "/providers/Applications.Core/containers/shared"
	current := c3Group + "/providers/Applications.Core/containers/web"
	// many lists shared and 2999 other long IDs another source claims: joined,
	// they would exceed the CRD's 32,768-character condition message limit.
	many := []string{shared}
	for i := range 2999 {
		many = append(many, fmt.Sprintf("%s/providers/Applications.Core/containers/s%04d-%s", c3Group, i, strings.Repeat("x", 40)))
	}
	for _, tc := range []struct {
		name      string
		out       kubeauthz.SourcePruneResponse
		err       error
		outputs   []string
		phrase    radappiov1alpha3.DeploymentTemplatePhrase
		condition metav1.ConditionStatus
		reason    string
		message   string
		denied    string
	}{
		{name: "pruned", out: kubeauthz.SourcePruneResponse{Pruned: true}, outputs: []string{current}, phrase: radappiov1alpha3.DeploymentTemplatePhraseReady},
		{name: "deferred", out: kubeauthz.SourcePruneResponse{Deferred: []string{stale}}, outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: v1.CodeAuthorizationUnavailable,
			message: "Enforce retains 1 output(s) this template no longer declares: UCP reports them but does not yet delete the outputs of a live template."},
		{name: "deferred and pending", out: kubeauthz.SourcePruneResponse{Deferred: []string{stale}, Pending: []string{shared}}, outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: v1.CodeAuthorizationUnavailable,
			message: "Enforce retains 2 output(s) this template no longer declares: UCP reports them but does not yet delete the outputs of a live template. UCP has create or delete work in flight for 1 of them."},
		{name: "shared", out: kubeauthz.SourcePruneResponse{Pruned: true, Shared: []string{shared}}, outputs: []string{shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: reasonOutputShared},
		{name: "shared beyond the condition limit", out: kubeauthz.SourcePruneResponse{Pruned: true, Shared: many}, outputs: []string{shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: reasonOutputShared,
			message: "Enforce retains outputs this template no longer declares while another source still claims 3000 of them: " + strings.Join(many[:10], ", ") + " and 2990 more."},
		{name: "shared list trimmed", out: kubeauthz.SourcePruneResponse{Pruned: true, Shared: []string{shared}, SharedOmitted: 4}, outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: reasonOutputShared,
			message: "Enforce retains outputs this template no longer declares while another source still claims 5 of them: " + shared + " and 4 more. UCP listed only some of the shared outputs, so status keeps every output this template no longer declares."},
		{name: "deferred and pending trimmed", out: kubeauthz.SourcePruneResponse{Deferred: []string{stale}, DeferredOmitted: 2, PendingOmitted: 3}, outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: v1.CodeAuthorizationUnavailable,
			message: "Enforce retains 6 output(s) this template no longer declares: UCP reports them but does not yet delete the outputs of a live template. UCP has create or delete work in flight for 3 of them."},
		{name: "deployment in progress", out: kubeauthz.SourcePruneResponse{Blocked: kubeauthz.PruneDeploymentInProgress}, outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: kubeauthz.PruneDeploymentInProgress},
		{name: "failed deployment", out: kubeauthz.SourcePruneResponse{Blocked: kubeauthz.PruneDeploymentNotSucceeded}, outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: kubeauthz.PruneDeploymentNotSucceeded},
		{name: "ucp unavailable", err: &SourceIssueError{Status: http.StatusServiceUnavailable, Code: v1.CodeAuthorizationUnavailable}, outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: v1.CodeAuthorizationUnavailable, denied: v1.CodeAuthorizationUnavailable},
		{name: "unmapped namespace", err: &SourceIssueError{Status: http.StatusForbidden, Code: v1.CodeAuthorizationFailed}, outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: v1.CodeAuthorizationFailed, denied: v1.CodeAuthorizationFailed},
		{name: "transport error", err: errors.New("dial tcp: refused"), outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: v1.CodeAuthorizationUnavailable, denied: v1.CodeAuthorizationUnavailable},
		{name: "preview answer", out: kubeauthz.SourcePruneResponse{DryRun: true, Pruned: true}, outputs: []string{stale, shared, current},
			phrase: radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, condition: metav1.ConditionFalse, reason: v1.CodeAuthorizationUnavailable, denied: v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pruner := &c10Pruner{out: tc.out, err: tc.err}
			r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, &c6Issuer{respond: issued("record")}, &c6Deployments{})
			r.Authorization.Pruner = pruner
			c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{
				Phase: coordinatorIdle, Outputs: []radappiov1alpha3.DeploymentOutputStatus{
					{ID: stale, State: outputPendingDelete}, {ID: shared, State: outputPendingDelete}, {ID: current, State: outputCurrent},
				},
			}, nil)

			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			if tc.denied != "" {
				var denied *authz.DeniedError
				require.ErrorAs(t, err, &denied)
				require.Equal(t, tc.denied, denied.Code)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, []kubeauthz.SourcePruneRequest{{Source: kubeauthz.SourceIssueSource{Namespace: "team-a", Name: "template", UID: c3UID}}}, pruner.requests,
				"the request names only the source")
			live := c6Current(t, r, template)
			var ids []string
			for _, output := range live.Status.Coordinator.Outputs {
				ids = append(ids, output.ID)
			}
			require.Equal(t, tc.outputs, ids)
			require.Equal(t, tc.phrase, live.Status.Phrase)
			require.Contains(t, live.Finalizers, DeploymentTemplateFinalizer)
			condition := meta.FindStatusCondition(live.Status.Conditions, deletionAuthorizedCondition)
			if tc.reason == "" {
				require.Nil(t, condition)
				return
			}
			require.NotNil(t, condition)
			require.Equal(t, tc.condition, condition.Status)
			require.Equal(t, tc.reason, condition.Reason)
			require.LessOrEqual(t, utf8.RuneCountInString(condition.Message), maxConditionMessage)
			if tc.message != "" {
				require.Equal(t, tc.message, condition.Message)
			}
		})
	}
}

// TestC10EnforceKeepsDeclaredTrackerOutput deletes the tracker of an output
// an unchanged template still declares. Enforce keeps the template's spec hash,
// so prune runs without a redeploy, and UCP reports nothing stale because the
// output is declared. Its silence must not drop the output or release the
// tracker. Once a spec change stops declaring it, the next deployment and
// UCP's Pruned report release both, without another PUT.
func TestC10EnforceKeepsDeclaredTrackerOutput(t *testing.T) {
	output := c3Group + "/providers/Applications.Core/containers/web"
	pruner := &c10Pruner{out: kubeauthz.SourcePruneResponse{Pruned: true}}
	deployments := &c6Deployments{state: armdeployments.ProvisioningStateSucceeded, outputs: []*armdeployments.ResourceReference{{ID: &output}}}
	r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, &c6Issuer{respond: issued("record")}, deployments)
	r.Authorization.Pruner = pruner
	c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{
		Phase: coordinatorIdle, Outputs: []radappiov1alpha3.DeploymentOutputStatus{{ID: output, State: outputCurrent}},
	}, nil)
	seeded := c6Current(t, r, template)
	seeded.Status.OutputResources = []string{output}
	require.NoError(t, r.Client.Status().Update(t.Context(), seeded))
	trackers := func() []radappiov1alpha3.DeploymentResource {
		children, err := r.ownedTrackers(t.Context(), c6Current(t, r, template))
		require.NoError(t, err)
		return children
	}
	reconcile := func(times int) {
		for range times {
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			require.NoError(t, err)
		}
	}
	require.NoError(t, c6Reconcile(t, r, template, func() bool { return len(trackers()) == 1 }))
	tracker := trackers()[0]
	require.NoError(t, r.Client.Delete(t.Context(), &tracker))

	reconcile(4)
	require.NotEmpty(t, pruner.requests, "an unchanged template reaches prune without a redeploy")
	require.Empty(t, deployments.raw, "a deferred delete does not redeploy an unchanged template")
	children := trackers()
	require.Len(t, children, 1)
	require.Contains(t, children[0].Finalizers, DeploymentResourceFinalizer, "UCP's silence about a declared output releases nothing")
	live := c6Current(t, r, template)
	require.Equal(t, []radappiov1alpha3.DeploymentOutputStatus{{ID: output, State: outputPendingDelete}}, live.Status.Coordinator.Outputs)
	require.Equal(t, radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup, live.Status.Phrase)
	condition := meta.FindStatusCondition(live.Status.Conditions, deletionAuthorizedCondition)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, v1.CodeAuthorizationUnavailable, condition.Reason)
	require.Equal(t, "Enforce retains 1 output(s) this template still declares but whose trackers were deleted: UCP deletes an output of a live template only after the template stops declaring it.", condition.Message)

	live.Spec.Template = `{"resources":{"changed":true}}`
	require.NoError(t, r.Client.Update(t.Context(), live))
	deployments.outputs = []*armdeployments.ResourceReference{}
	reconcile(8)
	require.Len(t, deployments.raw, 1, "a spec change deploys once")
	require.Empty(t, trackers(), "the tracker is released once UCP reports the undeclared output pruned")
	live = c6Current(t, r, template)
	require.Empty(t, live.Status.Coordinator.Outputs)
	require.Equal(t, radappiov1alpha3.DeploymentTemplatePhraseReady, live.Status.Phrase)
	require.Nil(t, meta.FindStatusCondition(live.Status.Conditions, deletionAuthorizedCondition))
}

// TestC10PruneStatusWriteFails keeps the outputs PendingDelete when the Ready
// status that follows UCP's Pruned report cannot be written.
func TestC10PruneStatusWriteFails(t *testing.T) {
	stale := c3Group + "/providers/Applications.Core/containers/old"
	pruner := &c10Pruner{out: kubeauthz.SourcePruneResponse{Pruned: true}}
	r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, &c6Issuer{respond: issued("record")}, &c6Deployments{})
	r.Authorization.Pruner = pruner
	c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{
		Phase: coordinatorIdle, Outputs: []radappiov1alpha3.DeploymentOutputStatus{{ID: stale, State: outputPendingDelete}},
	}, nil)
	written := errors.New("status write failed")
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if obj.(*radappiov1alpha3.DeploymentTemplate).Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady {
				return written
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})

	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
	require.ErrorIs(t, err, written)
	require.Len(t, pruner.requests, 1)
	live := c6Current(t, r, template)
	require.Equal(t, []radappiov1alpha3.DeploymentOutputStatus{{ID: stale, State: outputPendingDelete}}, live.Status.Coordinator.Outputs)
	require.Contains(t, live.Finalizers, DeploymentTemplateFinalizer)
}

// TestC10PruneOnlyInEnforce keeps Off and DryRun on the compatibility delete
// path: a configured pruner is never called there.
func TestC10PruneOnlyInEnforce(t *testing.T) {
	output := c3Group + "/providers/Applications.Core/containers/old"
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			pruner := &c10Pruner{out: kubeauthz.SourcePruneResponse{Pruned: true}}
			deployments := &c10Deletes{}
			r, template, _ := c6Fixture(t, mode, c3Group, &c6Issuer{respond: issued("record")}, deployments)
			r.Authorization.Pruner = pruner
			c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{
				Phase: coordinatorIdle, Outputs: []radappiov1alpha3.DeploymentOutputStatus{{ID: output, State: outputPendingDelete}},
			}, nil)

			_, _ = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			require.Empty(t, pruner.requests)
			live := c6Current(t, r, template)
			require.Nil(t, meta.FindStatusCondition(live.Status.Conditions, deletionAuthorizedCondition))
			require.Equal(t, []string{output}, deployments.deleted, "the controller dispatches the delete itself")
		})
	}
}

func TestSourcePrunerHTTP(t *testing.T) {
	var status int
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, "/base"+kubeauthz.SourcePrunePath, req.URL.Path)
		require.Equal(t, "api-version="+kubeauthz.SourceIssueAPIVersion, req.URL.RawQuery)
		var request map[string]any
		require.NoError(t, json.NewDecoder(req.Body).Decode(&request))
		require.Equal(t, map[string]any{"source": map[string]any{"namespace": "team-a", "name": "template", "uid": c3UID}}, request)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	pruner, err := NewSourcePruner(server.URL+"/base/", server.Client())
	require.NoError(t, err)
	request := kubeauthz.SourcePruneRequest{Source: kubeauthz.SourceIssueSource{Namespace: "team-a", Name: "template", UID: c3UID}}

	status, body = http.StatusOK, `{"deferred":["y"],"deferredOmitted":3,"shared":["x"],"sharedOmitted":2,"pendingOmitted":1}`
	out, err := pruner.PruneSource(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, kubeauthz.SourcePruneResponse{Deferred: []string{"y"}, DeferredOmitted: 3, Shared: []string{"x"}, SharedOmitted: 2, PendingOmitted: 1}, out)

	for _, tc := range []struct {
		status int
		body   string
	}{
		{status: http.StatusServiceUnavailable, body: `{"error":{"code":"AuthorizationUnavailable"}}`},
		{status: http.StatusAccepted, body: `{"pruned":true}`},
		{status: http.StatusOK, body: `{"pruned":`},
	} {
		status, body = tc.status, tc.body
		out, err := pruner.PruneSource(t.Context(), request)
		require.Error(t, err, "status %d never proves a prune", tc.status)
		require.False(t, out.Pruned)
	}

	release := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(stalled.Close)
	t.Cleanup(func() { close(release) })
	slow, err := NewSourcePruner(stalled.URL, stalled.Client())
	require.NoError(t, err)
	slow.(*httpSourcePruner).timeout = 10 * time.Millisecond
	_, err = slow.PruneSource(t.Context(), request)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a stalled UCP must not hold the reconcile")

	_, err = NewSourcePruner("relative", server.Client())
	require.Error(t, err)
}

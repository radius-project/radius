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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type c8Deleter struct {
	requests []kubeauthz.SourceDeleteRequest
	// deadlines records whether each request's context had a deadline.
	deadlines []bool
	respond   func(call int) (kubeauthz.SourceDeleteResponse, error)
}

func (d *c8Deleter) DeleteSource(ctx context.Context, request kubeauthz.SourceDeleteRequest) (kubeauthz.SourceDeleteResponse, error) {
	_, deadline := ctx.Deadline()
	d.requests = append(d.requests, request)
	d.deadlines = append(d.deadlines, deadline)
	return d.respond(len(d.requests))
}

// c8ReconcileOrphan reconciles an orphaned tracker whose owner is in the
// given state, with UCP answering through respond.
func c8ReconcileOrphan(t *testing.T, owner string, mode authz.Mode, respond func(int) (kubeauthz.SourceDeleteResponse, error)) (client.Client, *radappiov1alpha3.DeploymentResource, *c8Deleter, error) {
	t.Helper()
	c, tracker := c8OrphanTracker(t, owner)
	deleter := &c8Deleter{respond: respond}
	authorization := c3Authorization(t, mode)
	authorization.Deleter = deleter
	r := DeploymentResourceReconciler{Client: c, Authorization: authorization, EventRecorder: record.NewFakeRecorder(5)}
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tracker)})
	return c, tracker, deleter, err
}

func c8Steps(steps ...kubeauthz.SourceDeleteResponse) func(int) (kubeauthz.SourceDeleteResponse, error) {
	return func(call int) (kubeauthz.SourceDeleteResponse, error) {
		return steps[min(call, len(steps))-1], nil
	}
}

// c8Refuse answers every request with UCP's refusal.
func c8Refuse(status int, code string) func(int) (kubeauthz.SourceDeleteResponse, error) {
	return func(int) (kubeauthz.SourceDeleteResponse, error) {
		return kubeauthz.SourceDeleteResponse{}, &SourceIssueError{Status: status, Code: code}
	}
}

const c8Output = c3Group + "/providers/Applications.Core/containers/web"

// c8Fixture builds a terminating template that owns one tracker, plus a
// foreign tracker for the same output owned by another template UID. The
// deployments client is nil, so any legacy DELETE or poll panics.
func c8Fixture(t *testing.T, mode authz.Mode, deleter SourceDeleter) (*DeploymentTemplateReconciler, *radappiov1alpha3.DeploymentTemplate, *record.FakeRecorder) {
	t.Helper()
	template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "template"}, `{"resources":{}}`, c6Config(c3Group), nil)
	template.UID = c3UID
	template.Finalizers = []string{DeploymentTemplateFinalizer}
	owned := makeDeploymentResource(client.ObjectKey{Namespace: "team-a", Name: "owned"}, c8Output)
	owned.Finalizers = []string{DeploymentResourceFinalizer}
	owned.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(template, radappiov1alpha3.GroupVersion.WithKind(deploymentTemplateKind))}
	foreignOwner := template.DeepCopy()
	foreignOwner.UID = "44444444-4444-4444-8444-444444444444"
	foreign := makeDeploymentResource(client.ObjectKey{Namespace: "team-a", Name: "foreign"}, c8Output)
	foreign.Finalizers = []string{DeploymentResourceFinalizer}
	foreign.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(foreignOwner, radappiov1alpha3.GroupVersion.WithKind(deploymentTemplateKind))}
	c := c3Client(t, template, owned, foreign,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: template.Namespace, UID: "22222222-2222-4222-8222-222222222222"}})
	live := &radappiov1alpha3.DeploymentTemplate{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), live))
	live.Status.Coordinator = &radappiov1alpha3.DeploymentCoordinatorStatus{
		Phase: coordinatorPutRunning, ResourceID: c3Group + "/providers/Microsoft.Resources/deployments/deploymenttemplate-1",
		Outputs: []radappiov1alpha3.DeploymentOutputStatus{{ID: c8Output, State: outputCurrent}},
	}
	live.Status.Operation = &radappiov1alpha3.ResourceOperation{OperationKind: radappiov1alpha3.OperationKindPut, ResumeToken: "forged-token"}
	live.Status.OutputResources = []string{c8Output}
	require.NoError(t, c.Status().Update(t.Context(), live))
	require.NoError(t, c.Delete(t.Context(), live))

	authorization := c3Authorization(t, mode)
	authorization.SourceReader = c
	authorization.Deleter = deleter
	events := record.NewFakeRecorder(20)
	return &DeploymentTemplateReconciler{
		Client: c, APIReader: c, Scheme: c.Scheme(), Authorization: authorization, Radius: NewMockRadiusClient(),
		ResourceDeploymentsClient: &c6Deployments{}, EventRecorder: events,
		DelayInterval: time.Nanosecond, DeleteRetryInterval: time.Nanosecond,
	}, template, events
}

func c8Tracker(t *testing.T, c client.Client, name string) *radappiov1alpha3.DeploymentResource {
	t.Helper()
	tracker := &radappiov1alpha3.DeploymentResource{}
	err := c.Get(t.Context(), client.ObjectKey{Namespace: "team-a", Name: name}, tracker)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return tracker
}

func TestC8EnforceReleasesOnlyOnUCPReport(t *testing.T) {
	deleter := &c8Deleter{respond: c8Steps(kubeauthz.SourceDeleteResponse{}, kubeauthz.SourceDeleteResponse{}, kubeauthz.SourceDeleteResponse{Released: true})}
	r, template, events := c8Fixture(t, authz.ModeEnforce, deleter)
	key := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)}

	for range 2 {
		result, err := r.Reconcile(t.Context(), key)
		require.NoError(t, err)
		require.NotZero(t, result.RequeueAfter, "the controller polls UCP until it releases")
		current := c6Current(t, r, template)
		require.Contains(t, current.Finalizers, DeploymentTemplateFinalizer)
		require.Equal(t, radappiov1alpha3.DeploymentTemplatePhraseDeleting, current.Status.Phrase)
		condition := meta.FindStatusCondition(current.Status.Conditions, deletionAuthorizedCondition)
		require.NotNil(t, condition)
		require.Equal(t, metav1.ConditionTrue, condition.Status)
		require.Equal(t, reasonDeletionInProgress, condition.Reason)
		require.Equal(t, coordinatorPutRunning, current.Status.Coordinator.Phase, "Enforce never advances the coordinator from status")
		require.Equal(t, "forged-token", current.Status.Operation.ResumeToken, "Enforce never polls an editable resume token")
		require.NotNil(t, c8Tracker(t, r.Client, "owned"), "trackers stay until UCP releases")
	}
	require.Equal(t, kubeauthz.SourceDeleteRequest{Source: kubeauthz.SourceIssueSource{Namespace: "team-a", Name: "template", UID: c3UID}}, deleter.requests[0])

	require.NoError(t, c6Reconcile(t, r, template, func() bool {
		return apierrors.IsNotFound(r.Client.Get(t.Context(), client.ObjectKeyFromObject(template), &radappiov1alpha3.DeploymentTemplate{}))
	}))
	require.Nil(t, c8Tracker(t, r.Client, "owned"), "the template's own tracker is retired before release")
	foreign := c8Tracker(t, r.Client, "foreign")
	require.NotNil(t, foreign)
	require.Equal(t, []string{DeploymentResourceFinalizer}, foreign.Finalizers, "a tracker owned by another UID is untouched")
	require.Contains(t, <-events.Events, reasonOutputsRetained)
	for i, request := range deleter.requests {
		require.Equal(t, c3UID, request.Source.UID)
		require.False(t, request.Preview || deleter.deadlines[i], "Enforce asks for the real lifecycle")
	}
}

// retireOwnedTracker deletes and releases only the tracker it observed: one
// that changed, was replaced or was disowned after it was listed is kept.
func TestC8RetireOwnedTracker(t *testing.T) {
	const other = "example.com/other"
	setFinalizers := func(finalizers ...string) func(*testing.T, *DeploymentTemplateReconciler, *radappiov1alpha3.DeploymentResource) {
		return func(t *testing.T, r *DeploymentTemplateReconciler, stale *radappiov1alpha3.DeploymentResource) {
			stale.Finalizers = finalizers
			require.NoError(t, r.Client.Update(t.Context(), stale))
		}
	}
	for name, tt := range map[string]struct {
		change  func(*testing.T, *DeploymentTemplateReconciler, *radappiov1alpha3.DeploymentResource)
		wantErr bool
		// finalizers are the live tracker's afterwards; nil means it is gone.
		finalizers  []string
		terminating bool
	}{
		"edited": {wantErr: true, finalizers: []string{DeploymentResourceFinalizer}, change: func(t *testing.T, r *DeploymentTemplateReconciler, stale *radappiov1alpha3.DeploymentResource) {
			live := stale.DeepCopy()
			live.Labels = map[string]string{"edited": "true"}
			require.NoError(t, r.Client.Update(t.Context(), live))
		}},
		"replaced": {wantErr: true, finalizers: []string{DeploymentResourceFinalizer}, change: func(t *testing.T, r *DeploymentTemplateReconciler, stale *radappiov1alpha3.DeploymentResource) {
			live := stale.DeepCopy()
			live.Finalizers = nil
			require.NoError(t, r.Client.Update(t.Context(), live))
			require.NoError(t, r.Client.Delete(t.Context(), live))
			live = makeDeploymentResource(client.ObjectKeyFromObject(stale), c8Output)
			live.Finalizers = []string{DeploymentResourceFinalizer}
			require.NoError(t, r.Client.Create(t.Context(), live))
		}},
		"disowned on reread": {wantErr: true, finalizers: []string{DeploymentResourceFinalizer}, terminating: true, change: func(_ *testing.T, r *DeploymentTemplateReconciler, _ *radappiov1alpha3.DeploymentResource) {
			r.APIReader = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					err := c.Get(ctx, key, obj, opts...)
					obj.SetOwnerReferences(nil)
					return err
				},
			})
		}},
		"without finalizers": {change: setFinalizers()},
		"foreign finalizer":  {finalizers: []string{other}, terminating: true, change: setFinalizers(other)},
		"own finalizer":      {},
		"terminating tracker": {change: func(t *testing.T, r *DeploymentTemplateReconciler, stale *radappiov1alpha3.DeploymentResource) {
			require.NoError(t, r.Client.Delete(t.Context(), stale))
			require.NoError(t, r.Client.Get(t.Context(), client.ObjectKeyFromObject(stale), stale))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, template, _ := c8Fixture(t, authz.ModeEnforce, nil)
			owner := c6Current(t, r, template)
			stale := c8Tracker(t, r.Client, "owned")
			if tt.change != nil {
				tt.change(t, r, stale)
			}
			err := r.retireOwnedTracker(t.Context(), stale, owner)
			current := c8Tracker(t, r.Client, "owned")
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tt.finalizers == nil {
				require.Nil(t, current)
				return
			}
			require.Equal(t, tt.finalizers, current.Finalizers)
			require.Equal(t, tt.terminating, current.DeletionTimestamp != nil)
		})
	}
}

// Every failed write in Enforce deletion keeps the finalizer.
func TestC8DeletionWriteFailuresKeepFinalizer(t *testing.T) {
	failed := errors.New("api server unavailable")
	failDeletionStatus := interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if template, ok := obj.(*radappiov1alpha3.DeploymentTemplate); ok && meta.FindStatusCondition(template.Status.Conditions, deletionAuthorizedCondition) != nil {
				return failed
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}
	released := c8Steps(kubeauthz.SourceDeleteResponse{Released: true})
	for name, tt := range map[string]struct {
		mode    authz.Mode
		respond func(int) (kubeauthz.SourceDeleteResponse, error)
		funcs   interceptor.Funcs
		// reader wraps the API reader instead of the client.
		reader bool
	}{
		"in-progress status": {mode: authz.ModeEnforce, respond: c8Steps(kubeauthz.SourceDeleteResponse{}), funcs: failDeletionStatus},
		"refusal status":     {mode: authz.ModeEnforce, respond: c8Refuse(http.StatusForbidden, v1.CodeGrantScopeExceeded), funcs: failDeletionStatus},
		"tracker list": {mode: authz.ModeEnforce, respond: released, reader: true, funcs: interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*radappiov1alpha3.DeploymentResourceList); ok {
					return failed
				}
				return c.List(ctx, list, opts...)
			},
		}},
		"tracker delete": {mode: authz.ModeEnforce, respond: released, funcs: interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*radappiov1alpha3.DeploymentResource); ok {
					return failed
				}
				return c.Delete(ctx, obj, opts...)
			},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, template, _ := c8Fixture(t, tt.mode, &c8Deleter{respond: tt.respond})
			wrapped := interceptor.NewClient(r.Client.(client.WithWatch), tt.funcs)
			if tt.reader {
				r.APIReader = wrapped
			} else {
				r.Client = wrapped
			}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			require.ErrorIs(t, err, failed)
			require.Contains(t, c6Current(t, r, template).Finalizers, DeploymentTemplateFinalizer)
		})
	}
}

func TestC8EnforceRetainsFinalizerWithoutRelease(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		dryRun bool
		reason string
		// message, when set, is the exact condition message and a Warning
		// event; otherwise no event is recorded.
		message string
	}{
		"not configured": {reason: v1.CodeAuthorizationUnavailable},
		"transport":      {err: errors.New("connection reset"), reason: v1.CodeAuthorizationUnavailable},
		"not found": {err: &SourceIssueError{Status: http.StatusNotFound, Code: v1.CodeAuthorizationUnavailable, Message: "Not Found"},
			reason: v1.CodeAuthorizationUnavailable},
		"denied": {err: &SourceIssueError{Status: http.StatusForbidden, Code: v1.CodeGrantScopeExceeded, Message: "namespace UID changed"},
			reason: v1.CodeAuthorizationFailed},
		"recreated source": {err: &SourceIssueError{Status: http.StatusForbidden, Code: v1.CodeExecutionRecordNotActive, Message: "source changed"},
			reason: v1.CodeExecutionRecordNotActive},
		"pending inventory": {err: &SourceIssueError{Status: http.StatusServiceUnavailable, Code: v1.CodeAuthorizationUnavailable, Message: "pending"},
			reason: v1.CodeAuthorizationUnavailable},
		"preview in enforce": {dryRun: true, reason: v1.CodeAuthorizationUnavailable},
		// The user must delete the output with force, so UCP's message,
		// with its hint, is the condition and a Warning event.
		"unrecoverable recipe cleanup": {err: &SourceIssueError{Status: http.StatusConflict, Code: recipes.RecipeCleanupInventoryUnavailable,
			Message: "Output " + c8Output + " cannot be deleted. " + recipes.ForceDeleteHint},
			reason: recipes.RecipeCleanupInventoryUnavailable, message: "Output " + c8Output + " cannot be deleted. " + recipes.ForceDeleteHint},
	} {
		t.Run(name, func(t *testing.T) {
			var deleter SourceDeleter
			if name != "not configured" {
				deleter = &c8Deleter{respond: func(int) (kubeauthz.SourceDeleteResponse, error) {
					// Released alongside a refusal or preview must still never release.
					return kubeauthz.SourceDeleteResponse{Released: true, DryRun: tc.dryRun}, tc.err
				}}
			}
			r, template, events := c8Fixture(t, authz.ModeEnforce, deleter)
			for range 2 {
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
				var denied *authz.DeniedError
				if tc.message != "" {
					// A blocked recipe cleanup waits for the user; it is not an authorization denial.
					require.ErrorIs(t, err, tc.err)
					require.False(t, errors.As(err, &denied))
				} else {
					require.ErrorAs(t, err, &denied)
					require.Equal(t, tc.reason, denied.Code)
				}
				current := c6Current(t, r, template)
				require.Equal(t, []string{DeploymentTemplateFinalizer}, current.Finalizers)
				require.Equal(t, []string{c8Output}, current.Status.OutputResources)
				require.Equal(t, []string{DeploymentResourceFinalizer}, c8Tracker(t, r.Client, "owned").Finalizers)
				if deleter != nil {
					condition := meta.FindStatusCondition(current.Status.Conditions, deletionAuthorizedCondition)
					require.NotNil(t, condition)
					require.Equal(t, metav1.ConditionFalse, condition.Status)
					require.Equal(t, tc.reason, condition.Reason)
					if tc.message != "" {
						require.Equal(t, tc.message, condition.Message)
						require.Equal(t, "Warning "+tc.reason+" "+tc.message, <-events.Events)
					}
				}
				require.Empty(t, events.Events)
			}
		})
	}

	// Reconcile refuses Enforce without a deleter first; the deletion step
	// still fails closed on its own.
	t.Run("deletion step without a deleter", func(t *testing.T) {
		r, template, _ := c8Fixture(t, authz.ModeEnforce, nil)
		_, err := r.reconcileSourceDeletion(t.Context(), c6Current(t, r, template))
		var denied *authz.DeniedError
		require.ErrorAs(t, err, &denied)
		require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
		current := c6Current(t, r, template)
		require.Equal(t, []string{DeploymentTemplateFinalizer}, current.Finalizers)
		condition := meta.FindStatusCondition(current.Status.Conditions, deletionAuthorizedCondition)
		require.NotNil(t, condition)
		require.Equal(t, metav1.ConditionFalse, condition.Status)
	})
}

// TestC8OffAndDryRunKeepLegacyDeletion shows UCP never gates Off or DryRun
// deletion. DryRun previews once per generation and its diagnostic status
// write is advisory; Off never calls UCP.
func TestC8OffAndDryRunKeepLegacyDeletion(t *testing.T) {
	for name, tc := range map[string]struct {
		mode        authz.Mode
		respond     func(int) (kubeauthz.SourceDeleteResponse, error)
		failPreview bool
		calls       int
	}{
		"off":             {mode: authz.ModeOff, respond: c8Steps(kubeauthz.SourceDeleteResponse{Released: true}), calls: 0},
		"dry run":         {mode: authz.ModeDryRun, respond: c8Steps(kubeauthz.SourceDeleteResponse{DryRun: true}), calls: 1},
		"dry run refusal": {mode: authz.ModeDryRun, respond: c8Refuse(http.StatusForbidden, v1.CodeExecutionRecordNotActive), calls: 1},
		// The unrecorded preview repeats on the next reconcile.
		"dry run status fails": {mode: authz.ModeDryRun, respond: c8Steps(kubeauthz.SourceDeleteResponse{DryRun: true}), failPreview: true, calls: 2},
	} {
		t.Run(name, func(t *testing.T) {
			deleter := &c8Deleter{respond: tc.respond}
			r, template, _ := c8Fixture(t, tc.mode, deleter)
			failedPreview := false
			if tc.failPreview {
				r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if template, ok := obj.(*radappiov1alpha3.DeploymentTemplate); ok && !failedPreview &&
							meta.FindStatusCondition(template.Status.Conditions, deletionAuthorizedCondition) != nil {
							failedPreview = true
							return errors.New("api server unavailable")
						}
						return c.SubResource(sub).Update(ctx, obj, opts...)
					},
				})
			}
			live := c6Current(t, r, template)
			live.Status.Coordinator = &radappiov1alpha3.DeploymentCoordinatorStatus{Phase: coordinatorIdle}
			live.Status.Operation = nil
			live.Status.OutputResources = nil
			require.NoError(t, r.Client.Status().Update(t.Context(), live))
			require.NoError(t, c6Reconcile(t, r, template, func() bool {
				return apierrors.IsNotFound(r.Client.Get(t.Context(), client.ObjectKeyFromObject(template), &radappiov1alpha3.DeploymentTemplate{}))
			}), "the compatibility path releases the template")
			require.Len(t, deleter.requests, tc.calls)
			for i, request := range deleter.requests {
				require.True(t, request.Preview && deleter.deadlines[i], "DryRun asks for a bounded preview")
			}
			require.Equal(t, tc.failPreview, failedPreview)
		})
	}
}

func TestSourceDeleterHTTP(t *testing.T) {
	var status int
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, "/base"+kubeauthz.SourceDeletePath, req.URL.Path)
		require.Equal(t, "api-version="+kubeauthz.SourceIssueAPIVersion, req.URL.RawQuery)
		var request kubeauthz.SourceDeleteRequest
		require.NoError(t, json.NewDecoder(req.Body).Decode(&request))
		require.Equal(t, kubeauthz.SourceIssueSource{Namespace: "team-a", Name: "template", UID: c3UID}, request.Source)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	deleter, err := NewSourceDeleter(server.URL+"/base/", server.Client())
	require.NoError(t, err)
	request := kubeauthz.SourceDeleteRequest{Source: kubeauthz.SourceIssueSource{Namespace: "team-a", Name: "template", UID: c3UID}}

	status, body = http.StatusOK, `{"released":true}`
	out, err := deleter.DeleteSource(t.Context(), request)
	require.NoError(t, err)
	require.True(t, out.Released)

	for _, tc := range []struct {
		status int
		body   string
	}{
		{status: http.StatusNotFound, body: `{"released":true}`},
		{status: http.StatusForbidden, body: `{"error":{"code":"GrantScopeExceeded"}}`},
		{status: http.StatusAccepted, body: `{"released":true}`},
	} {
		status, body = tc.status, tc.body
		out, err := deleter.DeleteSource(t.Context(), request)
		var refusal *SourceIssueError
		require.ErrorAs(t, err, &refusal, "status %d never proves cleanup", tc.status)
		require.False(t, out.Released)
	}
	status, body = http.StatusOK, `{"released":`
	out, err = deleter.DeleteSource(t.Context(), request)
	require.Error(t, err)
	require.False(t, out.Released)

	release := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(stalled.Close)
	t.Cleanup(func() { close(release) })
	slow, err := NewSourceDeleter(stalled.URL, stalled.Client())
	require.NoError(t, err)
	slow.(*httpSourceDeleter).timeout = 10 * time.Millisecond
	_, err = slow.DeleteSource(t.Context(), request)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a stalled UCP must not hold the reconcile")

	require.Error(t, postUCP(t.Context(), server.Client(), server.URL, "source deletion", func() {}, nil), "an unencodable request is never sent")
	require.Error(t, postUCP(t.Context(), server.Client(), "://", "source deletion", request, nil), "a malformed target is never sent")
	_, err = NewSourceDeleter("relative", server.Client())
	require.Error(t, err)
	_, err = NewSourceDeleter(server.URL, nil)
	require.Error(t, err)
}

// c8OrphanTracker builds a terminating tracker whose controlling template is
// missing, recreated under another UID, still live, or absent from its owner
// references.
func c8OrphanTracker(t *testing.T, owner string) (client.Client, *radappiov1alpha3.DeploymentResource) {
	t.Helper()
	now := metav1.Now()
	template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "template"}, "{}", "{}", nil)
	template.UID = c3UID
	tracker := makeDeploymentResource(client.ObjectKey{Namespace: "team-a", Name: "tracker"}, "/forged/spec")
	tracker.DeletionTimestamp = &now
	tracker.Finalizers = []string{DeploymentResourceFinalizer}
	if owner != "no controller" {
		tracker.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(template,
			radappiov1alpha3.GroupVersion.WithKind("DeploymentTemplate"))}
	}
	objects := []client.Object{tracker}
	switch owner {
	case "recreated":
		template.UID = "22222222-2222-4222-8222-222222222222"
		objects = append(objects, template)
	case "live":
		objects = append(objects, template)
	}
	return c3Client(t, objects...), tracker
}

func c8TrackerFinalizers(t *testing.T, c client.Client, tracker *radappiov1alpha3.DeploymentResource) []string {
	t.Helper()
	if current := c8Tracker(t, c, tracker.Name); current != nil {
		return current.Finalizers
	}
	return nil
}

// Enforce releases an orphaned tracker's finalizer only on UCP's report that
// the vanished template's state is settled, and deletes nothing either way.
func TestC8OrphanTrackerReleasesOnlyOnUCPConfirmation(t *testing.T) {
	for _, owner := range []string{"missing", "recreated"} {
		t.Run(owner+"/released", func(t *testing.T) {
			c, tracker, deleter, err := c8ReconcileOrphan(t, owner, authz.ModeEnforce, c8Steps(kubeauthz.SourceDeleteResponse{Released: true}))
			require.NoError(t, err)
			require.Equal(t, []kubeauthz.SourceDeleteRequest{{
				Source: kubeauthz.SourceIssueSource{Namespace: "team-a", Name: "template", UID: c3UID}, Vanished: true,
			}}, deleter.requests, "the request names the tracker's owner reference, which UCP reads itself")
			require.Empty(t, c8TrackerFinalizers(t, c, tracker))
		})
	}

	for name, tt := range map[string]struct {
		respond func(int) (kubeauthz.SourceDeleteResponse, error)
		code    string
	}{
		"pending":     {c8Refuse(http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable), v1.CodeAuthorizationUnavailable},
		"live source": {c8Refuse(http.StatusForbidden, v1.CodeExecutionRecordNotActive), v1.CodeExecutionRecordNotActive},
		"transport": {func(int) (kubeauthz.SourceDeleteResponse, error) {
			return kubeauthz.SourceDeleteResponse{}, errors.New("dial")
		}, v1.CodeAuthorizationUnavailable},
		"not released": {c8Steps(kubeauthz.SourceDeleteResponse{}), v1.CodeAuthorizationUnavailable},
		"dry run":      {c8Steps(kubeauthz.SourceDeleteResponse{DryRun: true, Released: true}), v1.CodeAuthorizationUnavailable},
	} {
		t.Run("missing/"+name, func(t *testing.T) {
			c, tracker, _, err := c8ReconcileOrphan(t, "missing", authz.ModeEnforce, tt.respond)
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied)
			require.Equal(t, tt.code, denied.Code)
			require.Equal(t, tracker.Finalizers, c8TrackerFinalizers(t, c, tracker))
		})
	}

	// A live owner retires its own trackers; a tracker with no controlling
	// template has nothing UCP can confirm. Neither calls UCP.
	for _, owner := range []string{"live", "no controller"} {
		t.Run(owner, func(t *testing.T) {
			c, tracker, deleter, err := c8ReconcileOrphan(t, owner, authz.ModeEnforce, c8Steps(kubeauthz.SourceDeleteResponse{Released: true}))
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied)
			require.Empty(t, deleter.requests)
			require.Equal(t, tracker.Finalizers, c8TrackerFinalizers(t, c, tracker))
		})
	}
}

// Off never calls UCP and DryRun only previews; both keep the legacy orphan
// path, which removes the finalizer whatever UCP reports.
func TestC8OrphanTrackerOffAndDryRunKeepLegacyRelease(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		for name, respond := range map[string]func(int) (kubeauthz.SourceDeleteResponse, error){
			"settled": c8Steps(kubeauthz.SourceDeleteResponse{DryRun: true}),
			"refused": c8Refuse(http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable),
		} {
			t.Run(string(mode)+"/"+name, func(t *testing.T) {
				c, tracker, deleter, err := c8ReconcileOrphan(t, "missing", mode, respond)
				require.NoError(t, err)
				require.Empty(t, c8TrackerFinalizers(t, c, tracker))
				if mode == authz.ModeOff {
					require.Empty(t, deleter.requests)
				} else {
					require.Len(t, deleter.requests, 1)
					require.True(t, deleter.requests[0].Vanished && deleter.requests[0].Preview && deleter.deadlines[0])
				}
			})
		}
	}
}

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	execution "github.com/radius-project/radius/pkg/authz/execution"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestC3DryRunTrackerDeletionLogsDecision(t *testing.T) {
	child := makeDeploymentResource(client.ObjectKey{Namespace: "team-a", Name: "orphan"}, "/legacy")
	child.Finalizers, child.DeletionTimestamp = []string{DeploymentResourceFinalizer}, new(metav1.Now())
	c := c3Client(t, child)
	var decisions []map[string]any
	logger := funcr.NewJSON(func(entry string) {
		var line map[string]any
		require.NoError(t, json.Unmarshal([]byte(entry), &line))
		if line[authz.LogFieldWouldDeny] == true {
			decisions = append(decisions, line)
		}
	}, funcr.Options{})
	r := &DeploymentResourceReconciler{Client: c, Authorization: c3Authorization(t, authz.ModeDryRun), EventRecorder: record.NewFakeRecorder(5)}
	_, err := r.Reconcile(logr.NewContext(t.Context(), logger), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(child)})
	require.NoError(t, err)
	require.Len(t, decisions, 1)
	require.Equal(t, "controller/reconcile", decisions[0][authz.LogFieldAction])
	require.Equal(t, "team-a/orphan", decisions[0][authz.LogFieldTarget])
	require.Equal(t, v1.CodeAuthorizationUnavailable, decisions[0][authz.LogFieldCode])
	require.Error(t, c.Get(t.Context(), client.ObjectKeyFromObject(child), child))
}

func TestC3TrackerRefreshesAfterOwnerOnlyChange(t *testing.T) {
	owner := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "owner"}, "{}", `{"deployments":{"value":{"scope":"`+c3Group+`"}}}`, nil)
	owner.UID = c3UID
	child := makeDeploymentResource(client.ObjectKey{Namespace: "team-a", Name: "tracker"}, "/legacy")
	child.OwnerReferences = []metav1.OwnerReference{{APIVersion: radappiov1alpha3.GroupVersion.String(), Kind: deploymentTemplateKind, Name: owner.Name, UID: owner.UID, Controller: new(true)}}
	c := c3Client(t, owner, child)
	r := &DeploymentResourceReconciler{Client: c, Authorization: c3Authorization(t, authz.ModeEnforce)}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(child)}
	result, err := r.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "owner-only changes must eventually refresh tracker status")
	owner.Spec.ProviderConfig = `{"deployments":{"value":{"scope":"/planes/radius/local/resourceGroups/rg-b"}}}`
	require.NoError(t, c.Update(t.Context(), owner))
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), request.NamespacedName, child))
	require.Equal(t, v1.CodeAuthorizationFailed, child.Status.Conditions[0].Reason)
}

func TestC3TemplateSourceContinuity(t *testing.T) {
	for _, change := range []string{"unchanged", "uid", "generation", "spec", "owner", "unavailable", "missing namespace", "missing template"} {
		t.Run(change, func(t *testing.T) {
			template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "template"}, "{}", `{"deployments":{"value":{"scope":"`+c3Group+`"}}}`, nil)
			template.UID = c3UID
			live := template.DeepCopy()
			switch change {
			case "uid":
				live.UID = "22222222-2222-4222-8222-222222222222"
			case "generation":
				live.Generation++
			case "spec":
				live.Spec.Template = `{"changed":true}`
			case "owner":
				live.OwnerReferences = []metav1.OwnerReference{{APIVersion: "radapp.io/v1alpha3", Kind: "DeploymentTemplate", Name: "other", UID: "another"}}
			}
			c := c3Client(t, live)
			if change == "missing template" {
				require.NoError(t, c.Delete(t.Context(), live))
			}
			if change != "missing namespace" {
				require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a", UID: c3UID}}))
			}
			a := c3Authorization(t, authz.ModeEnforce)
			a.SourceReader = c
			if change == "unavailable" {
				a.SourceReader = c3UnavailableReader{}
			}
			err := a.verifyTemplateSource(t.Context(), template)
			switch change {
			case "unchanged":
				require.NoError(t, err, "matching reads still are not permission")
				code, _ := a.templateDecision(template)
				require.Equal(t, v1.CodeAuthorizationUnavailable, code)
			case "unavailable", "missing namespace":
				require.Error(t, err)
				require.False(t, errors.Is(err, execution.ErrSourceChanged))
			default:
				require.ErrorIs(t, err, execution.ErrSourceChanged)
			}
			// Dispatcher reads the selected source first; its independent live
			// continuity read must not turn a replacement into new authority.
			dispatchClient := c3Client(t, template)
			r := &DeploymentTemplateReconciler{Client: dispatchClient, APIReader: dispatchClient, Authorization: a}
			_, dispatchErr := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			var denied *authz.DeniedError
			require.ErrorAs(t, dispatchErr, &denied)
			want := v1.CodeAuthorizationUnavailable
			if errors.Is(err, execution.ErrSourceChanged) {
				want = v1.CodeExecutionRecordNotActive
			}
			require.Equal(t, want, denied.Code)
			require.NoError(t, dispatchClient.Get(t.Context(), client.ObjectKeyFromObject(template), template))
			require.Equal(t, want, template.Status.Conditions[0].Reason)
			require.Empty(t, template.Finalizers, "source check precedes dispatcher initialization")
		})
	}
}

func TestC3EnforceGatesEveryCoordinatorPhase(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		for _, phase := range []string{coordinatorIdle, coordinatorPutDispatching, coordinatorPutRunning,
			coordinatorPutInventoryPending, coordinatorDeleteDispatching, coordinatorDeleteRunning,
			coordinatorRetryWaiting, coordinatorBlocked} {
			t.Run(phase+"/mapped="+boolName(mapped), func(t *testing.T) {
				r, owner, sdk, _ := coordinatorFixture(t)
				r.Authorization = c3Authorization(t, authz.ModeEnforce)
				want := v1.CodeAuthorizationFailed
				if mapped {
					var err error
					r.Authorization.Policy, err = authz.NewNamespacePolicy(authz.NamespaceMappings{
						"test": {Revision: 1, ResourceGroups: []string{"/planes/radius/local/resourceGroups/test"}},
					})
					require.NoError(t, err)
					want = v1.CodeAuthorizationUnavailable
				}
				owner.Status.Coordinator.Phase = phase
				owner.Status.Coordinator.ResourceID = "/editable-target"
				owner.Status.Coordinator.Outputs = []radappiov1alpha3.DeploymentOutputStatus{{ID: "/editable-output", State: outputPendingDelete}}
				owner.Status.Operation = &radappiov1alpha3.ResourceOperation{ResumeToken: "editable-token", OperationKind: radappiov1alpha3.OperationKindDelete}
				require.NoError(t, r.Client.Status().Update(t.Context(), owner))
				before := owner.DeepCopy()
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(owner)})
				var denied *authz.DeniedError
				require.ErrorAs(t, err, &denied)
				require.Equal(t, want, denied.Code)
				require.Zero(t, sdk.putCalls.Load())
				require.Zero(t, sdk.deleteCalls.Load())
				require.NoError(t, r.Client.Get(t.Context(), client.ObjectKeyFromObject(owner), owner))
				require.Equal(t, before.Status.Coordinator, owner.Status.Coordinator)
				require.Equal(t, before.Status.Operation, owner.Status.Operation)
				require.Equal(t, before.Finalizers, owner.Finalizers)
				require.Equal(t, want, owner.Status.Conditions[0].Reason)
			})
		}
	}
}

func TestC3PassiveTrackerOwnerConditions(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, ownerState := range []string{"mapped", "issuable", "unmapped", "recreated", "missing"} {
			t.Run(string(mode)+"/"+ownerState, func(t *testing.T) {
				owner := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "owner"}, "{}", `{"deployments":{"value":{"scope":"`+c3Group+`"}}}`, nil)
				owner.UID = c3UID
				if ownerState == "unmapped" {
					owner.Spec.ProviderConfig = `{"deployments":{"value":{"scope":"/planes/radius/local/resourceGroups/rg-b"}}}`
				}
				child := makeDeploymentResource(client.ObjectKey{Namespace: "team-a", Name: "tracker"}, "/editable-id")
				child.Finalizers = []string{DeploymentResourceFinalizer}
				child.OwnerReferences = []metav1.OwnerReference{{APIVersion: "radapp.io/v1alpha3", Kind: deploymentTemplateKind, Name: owner.Name, UID: owner.UID, Controller: new(true)}}
				child.Status.Operation = &radappiov1alpha3.ResourceOperation{OperationKind: radappiov1alpha3.OperationKindDelete, ResumeToken: "legacy-token"}
				before := child.DeepCopy()
				if ownerState == "recreated" {
					owner.UID = "22222222-2222-4222-8222-222222222222"
				}
				c := c3Client(t, child)
				if ownerState != "missing" {
					require.NoError(t, c.Create(t.Context(), owner))
				}
				// The passive type has no UCP/deployment client to invoke.
				r := &DeploymentResourceReconciler{Client: c, APIReader: c, Authorization: c3Authorization(t, mode)}
				if ownerState == "issuable" {
					// Even an owner that may deploy leaves its tracker unavailable.
					r.Authorization.Issuer = &c6Issuer{}
				}
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(child)})
				require.NoError(t, err)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(child), child))
				require.Equal(t, before.Status.Operation, child.Status.Operation)
				require.Equal(t, before.Status.Phrase, child.Status.Phrase)
				require.Equal(t, before.Status.ProvisionedResourceID, child.Status.ProvisionedResourceID)
				require.Equal(t, before.Finalizers, child.Finalizers)
				if mode == authz.ModeOff {
					require.Empty(t, child.Status.Conditions)
					return
				}
				want := v1.CodeAuthorizationUnavailable
				switch ownerState {
				case "unmapped":
					want = v1.CodeAuthorizationFailed
				case "recreated":
					want = v1.CodeExecutionRecordNotActive
				}
				require.Equal(t, want, child.Status.Conditions[0].Reason)
				require.Contains(t, child.Status.Conditions[0].Message, "Passive")
			})
		}
	}
}

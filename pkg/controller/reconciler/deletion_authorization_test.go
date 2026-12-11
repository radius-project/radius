// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"errors"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestC4PassiveTrackerDeletionRetainsFinalizersAndLegacyEvidence(t *testing.T) {
	for _, polling := range []bool{false, true} {
		for _, owner := range []string{"missing", "recreated", "edited scope"} {
			t.Run(boolName(polling)+"/"+owner, func(t *testing.T) {
				now := metav1.Now()
				template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "template"}, "{}", "{}", nil)
				template.UID = c3UID
				template.DeletionTimestamp = &now
				template.Finalizers = []string{DeploymentTemplateFinalizer}
				template.Status.OutputResources = []string{"/forged/output"}
				resource := makeDeploymentResource(client.ObjectKey{Namespace: "team-a", Name: "output"}, "/forged/spec")
				resource.UID = "33333333-3333-4333-8333-333333333333"
				resource.Status.Id = "/forged/status"
				resource.DeletionTimestamp = &now
				resource.Finalizers = []string{DeploymentResourceFinalizer}
				resource.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(template,
					radappiov1alpha3.GroupVersion.WithKind("DeploymentTemplate"))}
				objects := []client.Object{resource}
				switch owner {
				case "recreated":
					template.UID = "22222222-2222-4222-8222-222222222222"
					objects = append(objects, template)
				case "edited scope":
					template.Spec.ProviderConfig = `{"deployments":{"type":"radius","value":{"scope":"/planes/radius/local/resourceGroups/narrowed"}}}`
					objects = append(objects, template)
				}
				if polling {
					template.Status.Operation = &radappiov1alpha3.ResourceOperation{
						OperationKind: radappiov1alpha3.OperationKindPut, ResumeToken: "forged-put-token",
					}
					resource.Status.Operation = &radappiov1alpha3.ResourceOperation{
						OperationKind: radappiov1alpha3.OperationKindDelete, ResumeToken: "forged-delete-token",
					}
				}
				c := c3Client(t, objects...)
				r := DeploymentResourceReconciler{Client: c, Authorization: c3Authorization(t, authz.ModeEnforce)}
				// Repeat with a fresh reconciler to model a controller restart.
				for range 2 {
					_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(resource)})
					var denied *authz.DeniedError
					require.ErrorAs(t, err, &denied)
					want := v1.CodeAuthorizationUnavailable
					if owner == "recreated" {
						want = v1.CodeExecutionRecordNotActive
					}
					require.Equal(t, want, denied.Code)
					current := &radappiov1alpha3.DeploymentResource{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(resource), current))
					require.Equal(t, resource.Finalizers, current.Finalizers)
					require.Equal(t, resource.Status.Operation, current.Status.Operation)
					require.Equal(t, resource.Spec, current.Spec)
					require.Equal(t, resource.Status.Id, current.Status.Id)
					r = DeploymentResourceReconciler{Client: c, Authorization: c3Authorization(t, authz.ModeEnforce)}
				}
			})
		}
	}
}

func TestC4DeletionOffAndDryRunKeepLegacyResume(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			now := metav1.Now()
			template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "template"}, "{}", "{}", nil)
			template.DeletionTimestamp = &now
			template.Finalizers = []string{DeploymentTemplateFinalizer}
			template.Status.Operation = &radappiov1alpha3.ResourceOperation{
				OperationKind: radappiov1alpha3.OperationKindDelete, ResumeToken: "legacy-delete-token",
			}
			resource := makeDeploymentResource(client.ObjectKey{Namespace: "team-a", Name: "output"}, "/legacy")
			resource.DeletionTimestamp = &now
			resource.Finalizers = []string{DeploymentResourceFinalizer}
			resource.Status.Operation = &radappiov1alpha3.ResourceOperation{
				OperationKind: radappiov1alpha3.OperationKindDelete, ResumeToken: "legacy-delete-token",
			}
			resource.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(template,
				radappiov1alpha3.GroupVersion.WithKind("DeploymentTemplate"))}
			c := c3Client(t, template, resource)
			sentinel, calls := errors.New("legacy resume reached"), 0
			deployments := &c3Deployments{onCall: func() error { calls++; return sentinel }}
			dt := DeploymentTemplateReconciler{Client: c, Authorization: c3Authorization(t, mode),
				ResourceDeploymentsClient: deployments, EventRecorder: record.NewFakeRecorder(20)}
			dr := DeploymentResourceReconciler{Client: c, Authorization: c3Authorization(t, mode),
				EventRecorder: record.NewFakeRecorder(20)}
			template.Status.Coordinator = &radappiov1alpha3.DeploymentCoordinatorStatus{
				Phase:      coordinatorDeleteRunning,
				ResourceID: c3Group + "/providers/Applications.Core/containers/output",
			}
			require.NoError(t, c.Status().Update(t.Context(), template))
			_, err := dt.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			require.NoError(t, err, "coordinator records polling failure and requeues")
			_, err = dr.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(resource)})
			require.NoError(t, err)
			require.Equal(t, 1, calls, "only the template resumes; the tracker remains passive")
		})
	}
}

func TestC4CoordinatorCleanupAuthorizationPreservesDurableState(t *testing.T) {
	for _, phase := range []string{coordinatorIdle, coordinatorDeleteDispatching, coordinatorDeleteRunning, coordinatorRetryWaiting, coordinatorPutInventoryPending} {
		t.Run(phase, func(t *testing.T) {
			now := metav1.NewTime(time.Now().Truncate(time.Second))
			template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "template"}, "{}", "{}", nil)
			template.UID = c3UID
			template.DeletionTimestamp = &now
			template.Finalizers = []string{DeploymentTemplateFinalizer}
			template.Status.Coordinator = &radappiov1alpha3.DeploymentCoordinatorStatus{
				Phase: phase, ResourceID: "/forged/active-target", SubmittedHash: "retained-input",
				Outputs: []radappiov1alpha3.DeploymentOutputStatus{
					{ID: "/forged/compatibility-inventory", State: outputPendingDelete},
				},
				RetryAfter: &now,
			}
			template.Status.Operation = &radappiov1alpha3.ResourceOperation{
				OperationKind: radappiov1alpha3.OperationKindDelete, ResumeToken: "untrusted-resume",
			}
			template.Status.OutputResources = []string{"/forged/latest-put-output"}
			child := makeDeploymentResource(client.ObjectKey{Namespace: template.Namespace, Name: "tracker"}, "/forged/tracker-spec")
			child.Status.ProvisionedResourceID = "/forged/projection-id"
			child.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(template,
				radappiov1alpha3.GroupVersion.WithKind("DeploymentTemplate"))}
			child.Finalizers = []string{DeploymentResourceFinalizer}
			child.DeletionTimestamp = &now
			c := c3Client(t, template, child)
			for range 2 {
				r := DeploymentTemplateReconciler{Client: c, Authorization: c3Authorization(t, authz.ModeEnforce)}
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
				var denied *authz.DeniedError
				require.ErrorAs(t, err, &denied)
				require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
				current := &radappiov1alpha3.DeploymentTemplate{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), current))
				require.Equal(t, template.Status.Coordinator, current.Status.Coordinator)
				require.Equal(t, template.Status.Operation, current.Status.Operation)
				require.Equal(t, template.Status.OutputResources, current.Status.OutputResources)
				require.Equal(t, template.Finalizers, current.Finalizers)
				currentChild := &radappiov1alpha3.DeploymentResource{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(child), currentChild))
				require.Equal(t, child.Status, currentChild.Status)
				require.Equal(t, child.Finalizers, currentChild.Finalizers)
			}
		})
	}
}

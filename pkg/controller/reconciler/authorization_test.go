// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package reconciler

import (
	"context"
	"errors"
	"testing"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	ucpapi "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	c3Group = "/planes/radius/local/resourceGroups/rg-a"
	c3UID   = "11111111-1111-4111-8111-111111111111"
)

func c3Client(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, sourcev1.AddToScheme(s))
	require.NoError(t, radappiov1alpha3.AddToScheme(s))
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).
		WithStatusSubresource(&radappiov1alpha3.DeploymentTemplate{}, &radappiov1alpha3.DeploymentResource{}).Build()
}

func c3Authorization(t *testing.T, mode authz.Mode) ReconcileAuthorization {
	t.Helper()
	policy, err := authz.NewNamespacePolicy(authz.NamespaceMappings{
		"team-a": {Revision: 1, ResourceGroups: []string{c3Group}},
	})
	require.NoError(t, err)
	return ReconcileAuthorization{Options: authz.Options{Mode: mode}, Policy: policy}
}

func TestC3TemplatePreflightBeforeAllSideEffects(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, policy := range []string{"unmapped", "mapped", "unavailable"} {
			for _, polling := range []bool{false, true} {
				t.Run(string(mode)+"/"+policy+"/polling="+boolName(polling), func(t *testing.T) {
					scope := c3Group
					if policy == "unmapped" {
						scope = "/planes/radius/local/resourceGroups/rg-b"
					}
					template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "template"}, "{}", `{"deployments":{"type":"radius","value":{"scope":"`+scope+`"}}}`, nil)
					template.UID = c3UID
					if polling {
						template.Status.Operation = &radappiov1alpha3.ResourceOperation{
							OperationKind: radappiov1alpha3.OperationKindPut, ResumeToken: "editable-untrusted-token",
						}
					}
					c := c3Client(t, template, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: template.Namespace, UID: "22222222-2222-4222-8222-222222222222"}})
					// These fakes deliberately return a sentinel at the first side
					// effect. In Enforce even that call must never be reached.
					sentinel := errors.New("legacy operation reached")
					calls := 0
					deployments := &c3Deployments{onCall: func() error { calls++; return sentinel }}
					groups := &c3Radius{onCall: func() error { calls++; return sentinel }}
					r := DeploymentTemplateReconciler{
						Client: c, APIReader: c, Scheme: c.Scheme(), Authorization: c3Authorization(t, mode), Radius: groups,
						ResourceDeploymentsClient: deployments, EventRecorder: record.NewFakeRecorder(20),
					}
					if policy == "unavailable" {
						r.Authorization.Policy = nil
					}
					_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
					if mode != authz.ModeEnforce {
						for step := 0; step < 5 && calls == 0; step++ {
							require.NoError(t, err)
							_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
						}
					}
					current := &radappiov1alpha3.DeploymentTemplate{}
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), current))
					if mode == authz.ModeEnforce {
						var denied *authz.DeniedError
						require.ErrorAs(t, err, &denied)
						want := v1.CodeAuthorizationFailed
						if policy != "unmapped" {
							want = v1.CodeAuthorizationUnavailable
						}
						require.Equal(t, want, denied.Code)
						require.Zero(t, calls, "must not create a group, resource or resume a token")
						condition := meta.FindStatusCondition(current.Status.Conditions, authorizationCondition)
						require.NotNil(t, condition)
						require.Equal(t, want, condition.Reason)
						require.NotEmpty(t, condition.Message)
						require.Equal(t, template.Status.Operation, current.Status.Operation)
						require.Empty(t, current.Finalizers)
					} else {
						require.NoError(t, err, "main persists operation errors and schedules retry")
						require.Positive(t, calls, "Off/DryRun must retain the legacy path")
						if polling {
							require.Equal(t, template.Status.Operation, current.Status.Operation, "failed read preserves the coordinator token")
						} else {
							require.Contains(t, current.Status.Coordinator.Message, sentinel.Error())
						}
						if mode == authz.ModeDryRun {
							require.NotNil(t, meta.FindStatusCondition(current.Status.Conditions, authorizationCondition))
						}

					}
				})
			}
		}
	}
}

// Embedding the real interfaces makes any unexpected method call panic rather
// than silently succeed; only the expected legacy first call is implemented.
type c3Deployments struct {
	sdkclients.ResourceDeploymentsClient
	onCall func() error
}

func (c *c3Deployments) ContinueCreateOperation(context.Context, string) (sdkclients.Poller[sdkclients.ClientCreateOrUpdateResponse], error) {
	return nil, c.onCall()
}

func (c *c3Deployments) ContinueDeleteOperation(context.Context, string) (sdkclients.Poller[sdkclients.ClientDeleteResponse], error) {
	return nil, c.onCall()
}

type c3Radius struct {
	RadiusClient
	onCall func() error
}

func (c *c3Radius) Groups(string) ResourceGroupClient {
	return &c3Groups{onCall: c.onCall}
}

type c3Groups struct {
	ResourceGroupClient
	onCall func() error
}

func (c *c3Groups) Get(context.Context, string, *ucpapi.ResourceGroupsClientGetOptions) (ucpapi.ResourceGroupsClientGetResponse, error) {
	return ucpapi.ResourceGroupsClientGetResponse{}, c.onCall()
}

// boolName keeps table names readable without generating anonymous case IDs.
func boolName(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func TestC3EnforceRetainsFinalizersAndTokens(t *testing.T) {
	now := metav1.Now()
	for _, deleting := range []bool{false, true} {
		t.Run(boolName(deleting), func(t *testing.T) {
			template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "template"}, "{}", "{}", nil)
			template.Finalizers = []string{DeploymentTemplateFinalizer}
			resource := makeDeploymentResource(client.ObjectKey{Namespace: "team-a", Name: "output"}, "/forged")
			resource.Finalizers = []string{DeploymentResourceFinalizer}
			resource.Status.Operation = &radappiov1alpha3.ResourceOperation{OperationKind: radappiov1alpha3.OperationKindDelete, ResumeToken: "forged"}
			if deleting {
				template.DeletionTimestamp, resource.DeletionTimestamp = &now, &now
			}
			c := c3Client(t, template, resource)
			dt := &DeploymentTemplateReconciler{Client: c, Authorization: c3Authorization(t, authz.ModeEnforce)}
			dr := &DeploymentResourceReconciler{Client: c, Authorization: c3Authorization(t, authz.ModeEnforce)}
			_, err := dt.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			require.Error(t, err)
			_, err = dr.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(resource)})
			if deleting {
				require.Error(t, err)
			} else {
				require.NoError(t, err, "passive tracker does not resume its token")
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), template))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(resource), resource))
			require.Equal(t, []string{DeploymentTemplateFinalizer}, template.Finalizers)
			require.Equal(t, []string{DeploymentResourceFinalizer}, resource.Finalizers)
			require.Equal(t, "forged", resource.Status.Operation.ResumeToken)
			require.Equal(t, v1.CodeAuthorizationUnavailable, resource.Status.Conditions[0].Reason)
		})
	}
}

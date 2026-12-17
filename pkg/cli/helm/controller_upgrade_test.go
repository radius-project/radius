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

package helm

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func expectControllerStrategyMigration(client *MockHelmClient, reuseValues bool) *gomock.Call {
	return client.EXPECT().MigrateControllerStrategy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "radius", "radius-system", reuseValues).Return(nil).Call
}

func legacyPortDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dynamic-rp", Namespace: "radius-system", UID: "original", ResourceVersion: "1",
			Labels: map[string]string{helmManagedByLabel: helmManagedByValue},
			Annotations: map[string]string{
				helmReleaseNameAnnotation: "radius", helmReleaseNamespaceAnnotation: "radius-system",
			},
			ManagedFields: []metav1.ManagedFieldsEntry{{
				Manager: "rad", Operation: metav1.ManagedFieldsOperationApply, APIVersion: "apps/v1", FieldsType: "FieldsV1",
				FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:template":{"f:spec":{"f:containers":{"k:{\"name\":\"dynamic-rp\"}":{"f:ports":{"k:{\"containerPort\":5443,\"protocol\":\"TCP\"}":{}}}}}}}}`),
			}},
		},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "dynamic-rp", Ports: []corev1.ContainerPort{{Name: "dynamic-rp", ContainerPort: 5443, Protocol: corev1.ProtocolTCP}},
		}}}}},
	}
}

func TestMigrateDynamicRPPortRejectsForeignDeployment(t *testing.T) {
	t.Parallel()
	for _, key := range []string{helmReleaseNameAnnotation, helmReleaseNamespaceAnnotation, helmManagedByLabel} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			d := legacyPortDeployment()
			if key == helmManagedByLabel {
				d.Labels[key] = "another-manager"
			} else {
				d.Annotations[key] = "another-release-or-namespace"
			}
			client := fake.NewClientset(d)
			err := migrateDynamicRPPort(t.Context(), client.AppsV1().Deployments(d.Namespace), "radius", d.Namespace)
			require.ErrorContains(t, err, "not owned by Helm release")
			require.Len(t, client.Actions(), 1)
			require.True(t, client.Actions()[0].Matches("get", "deployments"))
		})
	}
}

func TestMigrateDynamicRPPortRejectsStalePatch(t *testing.T) {
	t.Parallel()
	for _, changed := range []string{"resourceVersion", "uid"} {
		t.Run(changed, func(t *testing.T) {
			t.Parallel()
			d := legacyPortDeployment()
			client := fake.NewClientset(d)
			live := d.DeepCopy()
			// Change only one precondition so removing either guard breaks its case.
			if changed == "uid" {
				live.UID = "replacement"
			} else {
				live.ResourceVersion = "2"
			}
			live.Labels["owner"] = "operator"
			live.ManagedFields = append(live.ManagedFields, metav1.ManagedFieldsEntry{
				Manager: "operator", Operation: metav1.ManagedFieldsOperationApply, APIVersion: "apps/v1", FieldsType: "FieldsV1",
				FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{"f:owner":{}}}}`),
			})
			client.PrependReactor("patch", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
				require.NoError(t, client.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("deployments"), live, live.Namespace))
				return false, nil, nil // Let the tracker apply the actual JSON Patch.
			})
			deployments := client.AppsV1().Deployments(d.Namespace)
			err := migrateDynamicRPPort(t.Context(), deployments, "radius", d.Namespace)
			require.ErrorContains(t, err, "/metadata/"+changed)
			after, err := deployments.Get(t.Context(), d.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, live, after)
		})
	}
}

func TestMigrateControllerDeployment(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"migrate", "already migrated", "missing", "foreign release", "foreign namespace", "foreign manager", "get forbidden", "patch forbidden", "concurrent edit", "concurrent replacement"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name: "controller", Namespace: "custom-namespace", UID: "original", ResourceVersion: "1",
					Labels: map[string]string{"app.kubernetes.io/managed-by": "Helm"},
					Annotations: map[string]string{
						"meta.helm.sh/release-name":      "custom-release",
						"meta.helm.sh/release-namespace": "custom-namespace",
					},
				},
				Spec: appsv1.DeploymentSpec{Strategy: appsv1.DeploymentStrategy{
					Type: appsv1.RollingUpdateDeploymentStrategyType, RollingUpdate: &appsv1.RollingUpdateDeployment{},
				}},
			}
			switch name {
			case "already migrated":
				deployment.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
			case "foreign release":
				deployment.Annotations["meta.helm.sh/release-name"] = "another-release"
			case "foreign namespace":
				deployment.Annotations["meta.helm.sh/release-namespace"] = "another-namespace"
			case "foreign manager":
				deployment.Labels["app.kubernetes.io/managed-by"] = "another-manager"
			}
			client := fake.NewClientset()
			if name != "missing" {
				require.NoError(t, client.Tracker().Add(deployment))
			}
			forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, deployment.Name, errors.New("denied"))
			if name == "get forbidden" {
				client.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, forbidden
				})
			}
			patches := 0
			client.PrependReactor("patch", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
				patches++
				if name == "patch forbidden" {
					return true, nil, forbidden
				}
				if name == "concurrent edit" || name == "concurrent replacement" {
					changed := deployment.DeepCopy()
					if name == "concurrent edit" {
						changed.ResourceVersion = "2"
					} else {
						changed.UID = "replacement"
					}
					require.NoError(t, client.Tracker().Update(appsv1.SchemeGroupVersion.WithResource("deployments"), changed, changed.Namespace))
				}
				return false, nil, nil
			})

			err := migrateControllerDeployment(t.Context(), client.AppsV1().Deployments(deployment.Namespace), "custom-release", deployment.Namespace)
			switch name {
			case "migrate":
				require.NoError(t, err)
				require.Equal(t, 1, patches)
				after, err := client.AppsV1().Deployments(deployment.Namespace).Get(t.Context(), deployment.Name, metav1.GetOptions{})
				require.NoError(t, err)
				expected := deployment.DeepCopy()
				expected.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
				require.Equal(t, expected, after)
			case "missing", "already migrated":
				require.NoError(t, err)
				require.Zero(t, patches)
			case "foreign release", "foreign namespace", "foreign manager":
				require.ErrorContains(t, err, "not owned by Helm release")
				require.Zero(t, patches)
			case "get forbidden", "patch forbidden":
				require.ErrorIs(t, err, forbidden)
			default:
				require.ErrorContains(t, err, "failed to migrate controller")
				after, getErr := client.AppsV1().Deployments(deployment.Namespace).Get(t.Context(), deployment.Name, metav1.GetOptions{})
				require.NoError(t, getErr)
				require.Equal(t, deployment.Spec.Strategy, after.Spec.Strategy)
			}
		})
	}
}

func TestRadiusControllerMigrationFailureStopsUpgrade(t *testing.T) {
	for _, reinstall := range []bool{false, true} {
		t.Run(map[bool]string{false: "upgrade", true: "reinstall"}[reinstall], func(t *testing.T) {
			client := NewMockHelmClient(gomock.NewController(t))
			options := NewDefaultClusterOptions()
			options.Contour.Disabled = true
			options.Radius.Reinstall = reinstall
			options.RadiusInstalled = true
			expectChartPull(t, client, radiusChartRef(options), newTestContourChart())

			failure := errors.New("controller patch denied")
			client.EXPECT().MigrateControllerStrategy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), "radius", "radius-system", true).Return(failure)
			impl := withoutUCPAPIService(&Impl{Helm: client})
			expectRadiusBaseline(t, client, options)
			var err error
			if reinstall {
				err = impl.InstallRadius(t.Context(), options, "test-context")
			} else {
				err = impl.UpgradeRadius(t.Context(), options, "test-context")
			}
			require.ErrorIs(t, err, failure)
		})
	}
}

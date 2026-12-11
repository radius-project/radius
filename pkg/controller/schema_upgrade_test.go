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

package controller

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"
)

func deploymentStatusCRDs(t *testing.T) (*apiextensionsv1.CustomResourceDefinition, *apiextensionsv1.CustomResourceDefinition) {
	t.Helper()
	load := func(name string) *apiextensionsv1.CustomResourceDefinition {
		data, err := os.ReadFile("../../deploy/Chart/crds/radius/radapp.io_" + name + ".yaml")
		require.NoError(t, err)
		crd := &apiextensionsv1.CustomResourceDefinition{}
		require.NoError(t, yaml.Unmarshal(data, crd))
		return crd
	}
	return load("deploymentresources"), load("deploymenttemplates")
}

func TestDeploymentStatusSchemaUpgradePreservesSchemas(t *testing.T) {
	t.Parallel()
	resource, template := deploymentStatusCRDs(t)
	delete(resource.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties, "provisionedResourceID")
	template.Spec.Versions = append(template.Spec.Versions, *template.Spec.Versions[0].DeepCopy())
	template.Spec.Versions[1].Name = "v1alpha2"
	template.Spec.Versions[1].Storage = false
	status := template.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
	coordinator := status.Properties["coordinator"]
	delete(coordinator.Properties, "message")
	delete(coordinator.Properties, "retryAfter")
	delete(coordinator.Properties, "recordID")
	coordinator.Properties["futureField"] = apiextensionsv1.JSONSchemaProps{Type: "boolean"}
	status.Properties["coordinator"] = coordinator
	before := template.DeepCopy()
	patches := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(resource, template).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	require.NoError(t, ensureDeploymentResourceSchema(t.Context(), c))
	require.Equal(t, 2, patches)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), template))
	expected := before.Spec.DeepCopy()
	expectedStatus := expected.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
	expectedCoordinator := expectedStatus.Properties["coordinator"]
	expectedCoordinator.Properties["message"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
	expectedCoordinator.Properties["retryAfter"] = apiextensionsv1.JSONSchemaProps{Type: "string", Format: "date-time"}
	expectedCoordinator.Properties["recordID"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
	require.Equal(t, *expected, template.Spec, "only the missing coordinator property may change")
	require.NoError(t, ensureDeploymentResourceSchema(t.Context(), c))
	require.Equal(t, 2, patches, "already migrated schemas must not be patched")
}

func TestC3AuthorizationConditionSchemaUpgrade(t *testing.T) {
	for _, failure := range []string{"none", "legacy validation", "get denied", "patch denied", "incompatible list", "incompatible keys", "missing list", "missing keys", "incompatible enum", "incompatible minimum", "incompatible minLength", "incompatible maxLength", "incompatible pattern"} {
		t.Run(failure, func(t *testing.T) {
			resource, template := deploymentStatusCRDs(t)
			generated := template.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["conditions"]
			for _, crd := range []*apiextensionsv1.CustomResourceDefinition{resource, template} {
				delete(crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties, "conditions")
			}
			if strings.Contains(failure, "list") || strings.Contains(failure, "keys") {
				condition := deploymentAuthorizationConditionSchema()
				switch failure {
				case "incompatible list":
					condition.XListType = new("atomic")
				case "incompatible keys":
					condition.XListMapKeys = []string{"message"}
				case "missing list":
					condition.XListType = nil
				case "missing keys":
					condition.XListMapKeys = nil
				}
				template.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["conditions"] = condition
			}
			if failure == "legacy validation" {
				legacy := generated.DeepCopy()
				for name, field := range legacy.Items.Schema.Properties {
					field.Enum, field.MaxLength, field.MinLength, field.Minimum, field.Pattern = nil, nil, nil, nil, ""
					legacy.Items.Schema.Properties[name] = field
				}
				template.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["conditions"] = *legacy
			}
			if strings.HasPrefix(failure, "incompatible ") && !strings.Contains(failure, "list") && !strings.Contains(failure, "keys") {
				condition := deploymentAuthorizationConditionSchema()
				name := "reason"
				field := condition.Items.Schema.Properties[name]
				switch failure {
				case "incompatible enum":
					name = "status"
					field = condition.Items.Schema.Properties[name]
					field.Enum = []apiextensionsv1.JSON{{Raw: []byte(`"True"`)}}
				case "incompatible minimum":
					name = "observedGeneration"
					field = condition.Items.Schema.Properties[name]
					field.Minimum = new(float64(1))
				case "incompatible minLength":
					field.MinLength = new(int64(2))
				case "incompatible maxLength":
					field.MaxLength = new(int64(3))
				case "incompatible pattern":
					field.Pattern = "^True$"
				}
				condition.Items.Schema.Properties[name] = field
				template.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["conditions"] = condition
			}
			original := template.DeepCopy()
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(resource, template).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
					if failure == "get denied" {
						return errors.New("condition schema read denied")
					}
					return c.Get(ctx, key, object, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if failure == "patch denied" {
						return errors.New("condition schema write denied")
					}
					return c.Patch(ctx, object, patch, opts...)
				},
			}).Build()
			err := ensureDeploymentResourceSchema(t.Context(), c)
			if failure != "none" && failure != "legacy validation" && !strings.HasPrefix(failure, "missing ") {
				require.Error(t, err)
				if failure == "get denied" {
					return
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), template))
				require.Equal(t, original.Spec, template.Spec, "failed migration must not replace the installed schema")
				return
			}
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), template))
			expected := original.DeepCopy()
			expected.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["conditions"] = generated
			for i := range template.Spec.Versions {
				actual, want := template.Spec.Versions[i].Schema.OpenAPIV3Schema, expected.Spec.Versions[i].Schema.OpenAPIV3Schema
				stripSchemaDescriptions(actual)
				stripSchemaDescriptions(want)
			}
			require.Equal(t, expected.Spec, template.Spec, "upgrade must match generated validation without replacing unrelated schema")
			require.NoError(t, ensureDeploymentResourceSchema(t.Context(), c), "repeat migration is idempotent")
		})
	}

}

func stripSchemaDescriptions(s *apiextensionsv1.JSONSchemaProps) {
	s.Description = ""
	slices.Sort(s.Required)
	for name, property := range s.Properties {
		stripSchemaDescriptions(&property)
		s.Properties[name] = property
	}
	if s.Items != nil && s.Items.Schema != nil {
		stripSchemaDescriptions(s.Items.Schema)
	}
}

func TestDeploymentStatusSchemaUpgradeFailure(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"deploymentresources.radapp.io", "deploymenttemplates.radapp.io"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, failure := range []string{"get", "patch", "version", "schema", "status", "subresource", "type"} {
				t.Run(failure, func(t *testing.T) {
					t.Parallel()
					resource, template := deploymentStatusCRDs(t)
					target, field := resource, "provisionedResourceID"
					if name == template.Name {
						target, field = template, "coordinator"
					}
					status := target.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
					delete(status.Properties, field)
					switch failure {
					case "version":
						target.Spec.Versions[0].Name = "v1alpha2"
					case "schema":
						target.Spec.Versions[0].Schema = nil
					case "status":
						delete(target.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties, "status")
					case "subresource":
						target.Spec.Versions[0].Subresources.Status = nil
					case "type":
						status.Properties[field] = apiextensionsv1.JSONSchemaProps{Type: "integer"}
					}
					c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(resource, template).WithInterceptorFuncs(interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if failure == "get" && key.Name == name {
								return errors.New("schema read denied")
							}
							return c.Get(ctx, key, obj, opts...)
						},
						Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
							if failure == "patch" && obj.GetName() == name {
								return errors.New("schema patch denied")
							}
							return c.Patch(ctx, obj, patch, opts...)
						},
					}).Build()
					err := ensureDeploymentResourceSchema(t.Context(), c)
					require.ErrorContains(t, err, name)
					if failure == "get" || failure == "patch" {
						require.ErrorContains(t, err, "denied")
					}
				})
			}
		})
	}
}

func TestDeploymentStatusSchemaUpgradeRetriesConflict(t *testing.T) {
	t.Parallel()
	resource, template := deploymentStatusCRDs(t)
	delete(template.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties, "coordinator")
	attempts := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(resource, template).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			attempts++
			if attempts == 1 {
				return apierrors.NewConflict(schema.GroupResource{Group: apiextensionsv1.GroupName, Resource: "customresourcedefinitions"}, obj.GetName(), errors.New("concurrent update"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	require.NoError(t, ensureDeploymentResourceSchema(t.Context(), c))
	require.Equal(t, 2, attempts)
}

func TestDeploymentCoordinatorSchemaUpgradeRejectsInvalidNestedTypes(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"phase", "outputs", "items", "id", "state", "retryAfter", "retryAfterFormat"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			resource, template := deploymentStatusCRDs(t)
			coordinator := template.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["coordinator"]
			switch field {
			case "phase", "outputs", "retryAfter":
				coordinator.Properties[field] = apiextensionsv1.JSONSchemaProps{Type: "integer"}
			case "retryAfterFormat":
				coordinator.Properties["retryAfter"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
			case "items":
				outputs := coordinator.Properties["outputs"]
				outputs.Items = &apiextensionsv1.JSONSchemaPropsOrArray{JSONSchemas: []apiextensionsv1.JSONSchemaProps{{Type: "string"}}}
				coordinator.Properties["outputs"] = outputs
			default:
				coordinator.Properties["outputs"].Items.Schema.Properties[field] = apiextensionsv1.JSONSchemaProps{Type: "integer"}
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(resource, template).Build()
			require.ErrorContains(t, ensureDeploymentResourceSchema(t.Context(), c), "coordinator")
		})
	}
}

func TestDeploymentCoordinatorSchemaUpgradeRepairsPartialInventory(t *testing.T) {
	t.Parallel()
	resource, template := deploymentStatusCRDs(t)
	coordinator := template.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["coordinator"]
	outputs := coordinator.Properties["outputs"]
	outputs.Items.Schema.Required = nil
	delete(outputs.Items.Schema.Properties, "state")
	coordinator.Properties["outputs"] = outputs
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(resource, template).Build()
	require.NoError(t, ensureDeploymentResourceSchema(t.Context(), c))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(template), template))
	_, expected := deploymentStatusCRDs(t)
	actualCoordinator := template.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["coordinator"]
	require.Equal(t, "string", actualCoordinator.Properties["outputs"].Items.Schema.Properties["state"].Type)
	require.Equal(t, expected.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["coordinator"].Properties["outputs"].Items.Schema.Required, actualCoordinator.Properties["outputs"].Items.Schema.Required)
}

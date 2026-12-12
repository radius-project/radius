//go:build !windows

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
	"os"
	"testing"
	"time"

	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestDeploymentResourceSchemaUpgrade(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is required for the schema upgrade regression")
	}

	ctx := t.Context()
	crd, templateCRD := deploymentStatusCRDs(t)
	status := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
	delete(status.Properties, "provisionedResourceID")
	delete(templateCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties, "coordinator")
	env := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd, templateCRD}}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "schema-upgrade"}}))
	child := &radappiov1alpha3.DeploymentResource{
		ObjectMeta: metav1.ObjectMeta{Namespace: "schema-upgrade", Name: "legacy"},
		Spec:       radappiov1alpha3.DeploymentResourceSpec{Id: "/planes/kubernetes/local/namespaces/schema-upgrade/providers/core/ConfigMap/output"},
	}
	require.NoError(t, c.Create(ctx, child))
	child.Status.ProvisionedResourceID = child.Spec.Id
	require.NoError(t, c.Status().Update(ctx, child))
	require.Empty(t, child.Status.ProvisionedResourceID, "old schema must reproduce status pruning")
	template := &radappiov1alpha3.DeploymentTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: "schema-upgrade", Name: "legacy"},
	}
	require.NoError(t, c.Create(ctx, template))
	coordinator := &radappiov1alpha3.DeploymentCoordinatorStatus{
		Phase: "DeleteDispatching",
		Outputs: []radappiov1alpha3.DeploymentOutputStatus{
			{ID: child.Spec.Id, State: "PendingDelete"},
			{ID: child.Spec.Id + "-current", State: "Current"},
		},
		ResourceID:    child.Spec.Id,
		RecordID:      "issued-record-id",
		SubmittedHash: "submitted-template-hash",
		Message:       "request outcome is unknown",
		RetryAfter:    &metav1.Time{Time: time.Date(2026, 11, 9, 23, 0, 0, 0, time.UTC)},
		Attempts:      3,
	}
	template.Status.Coordinator = coordinator.DeepCopy()
	template.Status.Operation = &radappiov1alpha3.ResourceOperation{ResumeToken: "existing-resume-token"}
	require.NoError(t, c.Status().Update(ctx, template))
	require.Nil(t, template.Status.Coordinator, "old template schema must reproduce coordinator pruning")
	require.Equal(t, "existing-resume-token", template.Status.Operation.ResumeToken)
	require.NoError(t, ensureDeploymentResourceSchema(ctx, c))
	require.Eventually(t, func() bool {
		if err := c.Get(ctx, client.ObjectKeyFromObject(child), child); err != nil {
			return false
		}
		child.Status.ProvisionedResourceID = child.Spec.Id
		return c.Status().Update(ctx, child) == nil && child.Status.ProvisionedResourceID == child.Spec.Id
	}, 10*time.Second, 100*time.Millisecond, "migrated schema must preserve provenance on existing children")
	require.Eventually(t, func() bool {
		if err := c.Get(ctx, client.ObjectKeyFromObject(template), template); err != nil {
			return false
		}
		template.Status.Coordinator = coordinator.DeepCopy()
		return c.Status().Update(ctx, template) == nil && template.Status.Coordinator != nil
	}, 10*time.Second, 100*time.Millisecond, "migrated schema must preserve coordinator intent on existing templates")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(template), template))
	require.NotNil(t, template.Status.Coordinator.RetryAfter)
	template.Status.Coordinator.RetryAfter.Time = template.Status.Coordinator.RetryAfter.UTC()
	require.Equal(t, coordinator, template.Status.Coordinator)
	require.Equal(t, "existing-resume-token", template.Status.Operation.ResumeToken)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: crd.Name}, crd))
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: templateCRD.Name}, templateCRD))
	rv := crd.ResourceVersion
	templateRV := templateCRD.ResourceVersion
	require.NoError(t, ensureDeploymentResourceSchema(ctx, c))
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: crd.Name}, crd))
	require.Equal(t, rv, crd.ResourceVersion, "migration must be idempotent")
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: templateCRD.Name}, templateCRD))
	require.Equal(t, templateRV, templateCRD.ResourceVersion, "template migration must be idempotent")
	require.Contains(t, crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties, "operation", "preserve unrelated schema")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(child), child))
	require.Equal(t, child.Spec.Id, child.Status.ProvisionedResourceID)
}

// Releases before the retry count installed a coordinator schema without attempts. The migration must add it, or the
// API server drops the count on every status write and the retry delay never grows.
func TestDeploymentCoordinatorAttemptsSchemaUpgrade(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is required for the schema upgrade regression")
	}

	ctx := t.Context()
	crd, templateCRD := deploymentStatusCRDs(t)
	delete(templateCRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["coordinator"].Properties, "attempts")
	env := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd, templateCRD}}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "attempts-upgrade"}}))
	template := &radappiov1alpha3.DeploymentTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "attempts-upgrade", Name: "retrying"}}
	require.NoError(t, c.Create(ctx, template))
	template.Status.Coordinator = &radappiov1alpha3.DeploymentCoordinatorStatus{Phase: "RetryWaiting", Attempts: 3}
	require.NoError(t, c.Status().Update(ctx, template))
	require.Zero(t, template.Status.Coordinator.Attempts, "old coordinator schema must reproduce attempts pruning")
	require.NoError(t, ensureDeploymentResourceSchema(ctx, c))
	require.Eventually(t, func() bool {
		if err := c.Get(ctx, client.ObjectKeyFromObject(template), template); err != nil {
			return false
		}
		template.Status.Coordinator.Attempts = 3
		return c.Status().Update(ctx, template) == nil && template.Status.Coordinator.Attempts == 3
	}, 10*time.Second, 100*time.Millisecond, "migrated schema must preserve the retry count")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(template), template))
	require.EqualValues(t, 3, template.Status.Coordinator.Attempts)
}

func TestSecretReferenceCRDUpgrade(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is required for the Secret-reference CRD upgrade regression")
	}
	ctx := t.Context()
	resource, templateCRD := deploymentStatusCRDs(t)
	upgraded := []*apiextensionsv1.CustomResourceDefinition{resource.DeepCopy(), templateCRD.DeepCopy()}
	for _, crd := range []*apiextensionsv1.CustomResourceDefinition{resource, templateCRD} {
		properties := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties
		delete(properties["spec"].Properties, "parameterReferences")
		status := properties["status"]
		for _, field := range []string{"attemptedInputRevision", "appliedInputRevision", "pendingSubmission"} {
			delete(status.Properties, field)
		}
		delete(status.Properties["operation"].Properties, "deploymentId")
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	applyCRD := func(crd *apiextensionsv1.CustomResourceDefinition) {
		t.Helper()
		object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(crd)
		require.NoError(t, err)
		configuration := client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: object})
		require.NoError(t, c.Apply(ctx, configuration, client.FieldOwner("radius-secret-input-upgrade")))
	}
	for _, crd := range []*apiextensionsv1.CustomResourceDefinition{resource, templateCRD} {
		applyCRD(crd)
	}
	require.NoError(t, envtest.WaitForCRDs(cfg, []*apiextensionsv1.CustomResourceDefinition{resource, templateCRD},
		envtest.CRDInstallOptions{MaxTime: 10 * time.Second, PollInterval: 100 * time.Millisecond}))
	require.NoError(t, ensureDeploymentResourceSchema(ctx, c))
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "secret-schema-upgrade"}}))
	references := map[string]radappiov1alpha3.ParameterReference{
		"password": {SecretKeyRef: radappiov1alpha3.SecretKeyReference{Name: "credentials", Key: "password"}},
	}
	template := &radappiov1alpha3.DeploymentTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: "secret-schema-upgrade", Name: "app"},
		Spec: radappiov1alpha3.DeploymentTemplateSpec{
			Template: `{"parameters":{"password":{"type":"secureString"}}}`, ParameterReferences: references,
		},
	}
	require.NoError(t, c.Create(ctx, template))
	require.Empty(t, template.Spec.ParameterReferences, "startup migration alone does not protect reference fields from pruning")
	setInputStatus := func() {
		template.Status.AttemptedInputRevision = "attempt"
		template.Status.AppliedInputRevision = "applied"
		template.Status.PendingSubmission = "/pending"
		template.Status.Operation = &radappiov1alpha3.ResourceOperation{
			OperationKind: radappiov1alpha3.OperationKindPut, DeploymentID: "/deployment",
		}
	}
	setInputStatus()
	require.NoError(t, c.Status().Update(ctx, template))
	require.Empty(t, template.Status.AttemptedInputRevision)
	require.Empty(t, template.Status.AppliedInputRevision)
	require.Empty(t, template.Status.PendingSubmission)
	require.Empty(t, template.Status.Operation.DeploymentID)
	// Match the documented server-side CRD apply, without forcing ownership.
	for _, crd := range upgraded {
		applyCRD(crd)
	}
	// Schema updates cannot restore fields already pruned from existing objects.
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(template), template))
	require.Empty(t, template.Spec.ParameterReferences)
	require.Eventually(t, func() bool {
		if err := c.Get(ctx, client.ObjectKeyFromObject(template), template); err != nil {
			return false
		}
		template.Spec.ParameterReferences = references
		return c.Update(ctx, template) == nil && len(template.Spec.ParameterReferences) == 1
	}, 10*time.Second, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		if err := c.Get(ctx, client.ObjectKeyFromObject(template), template); err != nil {
			return false
		}
		setInputStatus()
		return c.Status().Update(ctx, template) == nil &&
			template.Status.AttemptedInputRevision == "attempt" &&
			template.Status.AppliedInputRevision == "applied" &&
			template.Status.PendingSubmission == "/pending" &&
			template.Status.Operation != nil && template.Status.Operation.DeploymentID == "/deployment"
	}, 10*time.Second, 100*time.Millisecond)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(template), template))
	require.Equal(t, references, template.Spec.ParameterReferences)
}

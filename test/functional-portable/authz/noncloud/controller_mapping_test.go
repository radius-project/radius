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

package authz

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/azure/clientv2"
	"github.com/radius-project/radius/pkg/azure/tokencredentials"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	ucp "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/test/rp"
)

const (
	// mappedNamespace must have a global.rbac.namespaceMappings entry in the installed release.
	// The authz-noncloud CI leg maps it to one resource group.
	mappedNamespace = "authz-boundary-mapped"
	emptyTemplate   = `{"$schema":"https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#","contentVersion":"1.0.0.0","resources":[],"outputs":{}}`
	templateTimeout = 3 * time.Minute
)

// testControllerNamespaceMapping creates two DeploymentTemplates in mappedNamespace: a control
// that targets its mapped resource group and a neighbor that targets an unmapped group. Only
// the neighbor is denied; enforce stops it before any operation or group creation, and dryRun
// logs the would-deny and still deploys it.
func testControllerNamespaceMapping(t *testing.T) {
	mode := requireInternalAuthMode(t)
	options := rp.NewRPTestOptions(t)
	ctx := t.Context()

	mapped := mappedGroup(t)
	neighbor := fmt.Sprintf("authz-neighbor-%d", time.Now().UnixNano())
	groups, err := ucp.NewResourceGroupsClient(&tokencredentials.AnonymousCredential{}, sdk.NewClientOptions(options.Connection))
	require.NoError(t, err)

	_, err = options.K8sClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: mappedNamespace}}, metav1.CreateOptions{})
	require.NoError(t, err, "namespace %s must not exist; an earlier run may not have finished cleanup", mappedNamespace)
	logs := newControllerDenialLogs(t, options, mode, mappedNamespace+"/neighbor")

	templates := map[string]string{"control": mapped, "neighbor": neighbor}
	t.Cleanup(func() {
		cleanupControllerMapping(t, options, mode, groups, templates)
	})
	for name, group := range templates {
		config, err := sdkclients.NewDefaultProviderConfig(group).String()
		require.NoError(t, err)
		require.NoError(t, options.Client.Create(ctx, &radappiov1alpha3.DeploymentTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mappedNamespace},
			Spec:       radappiov1alpha3.DeploymentTemplateSpec{Template: emptyTemplate, ProviderConfig: config},
		}))
	}

	denied := waitForTemplate(t, options.Client, "neighbor", func(dt *radappiov1alpha3.DeploymentTemplate) bool {
		c := meta.FindStatusCondition(dt.Status.Conditions, "Authorized")
		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == v1.CodeAuthorizationFailed
	})
	logs.requireNew(t)
	if mode == authz.ModeDryRun {
		for name := range templates {
			waitForTemplate(t, options.Client, name, func(dt *radappiov1alpha3.DeploymentTemplate) bool {
				return dt.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady
			})
		}
		return
	}

	// The control is authorized but cannot be Ready until Stack D's isolation readiness lets UCP
	// issue its execution record.
	waitForTemplate(t, options.Client, "control", func(dt *radappiov1alpha3.DeploymentTemplate) bool {
		return meta.IsStatusConditionTrue(dt.Status.Conditions, "Authorized")
	})
	require.Nil(t, denied.Status.Operation, "enforce starts no operation for an unmapped group")
	require.Empty(t, denied.Status.OutputResources)
	_, err = groups.Get(ctx, "local", neighbor, nil)
	require.Truef(t, clientv2.Is404Error(err), "enforce must not create unmapped resource group %s: %v", neighbor, err)
}

// mappedGroup returns the resource group name mapped to mappedNamespace in the installed release,
// and skips the test when the release has no such mapping. CI installs it for the authz legs, so
// in CI (GITHUB_ACTIONS=true) a missing mapping fails the test rather than silently skipping it.
func mappedGroup(t *testing.T) string {
	t.Helper()
	global, _ := installedValues(t)["global"].(map[string]any)
	rbac, _ := global["rbac"].(map[string]any)
	mappings, _ := rbac["namespaceMappings"].(map[string]any)
	mapping, _ := mappings[mappedNamespace].(map[string]any)
	groups, _ := mapping["resourceGroups"].([]any)
	if len(groups) == 0 {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("CI installs the authz legs with global.rbac.namespaceMappings.%[1]s; the installed release has no mapping for %[1]s", mappedNamespace)
		}
		t.Skipf("requires an install with global.rbac.namespaceMappings.%[1]s.resourceGroups[0]=/planes/radius/local/resourceGroups/%[1]s; the installed release has no mapping for %[1]s", mappedNamespace)
	}
	group, _ := groups[0].(string)
	require.True(t, strings.HasPrefix(group, "/planes/radius/local/resourceGroups/"), "unexpected mapped group %q", group)
	return path.Base(group)
}

func waitForTemplate(t *testing.T, c client.Client, name string, done func(*radappiov1alpha3.DeploymentTemplate) bool) *radappiov1alpha3.DeploymentTemplate {
	t.Helper()
	dt := &radappiov1alpha3.DeploymentTemplate{}
	err := wait.PollUntilContextTimeout(t.Context(), 2*time.Second, templateTimeout, true, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, client.ObjectKey{Namespace: mappedNamespace, Name: name}, dt); err != nil {
			return false, err
		}
		return done(dt), nil
	})
	require.NoErrorf(t, err, "DeploymentTemplate %s/%s did not reach the expected state; status: %+v", mappedNamespace, name, dt.Status)
	return dt
}

// cleanupControllerMapping deletes the templates, namespace and resource groups so the enforce
// rerun can recreate mappedNamespace.
func cleanupControllerMapping(t *testing.T, options rp.RPTestOptions, mode authz.Mode, groups *ucp.ResourceGroupsClient, templates map[string]string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute) //nolint:usetesting // t.Context() is canceled before cleanup runs.
	defer cancel()
	for name := range templates {
		dt := &radappiov1alpha3.DeploymentTemplate{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mappedNamespace}}
		if err := options.Client.Delete(ctx, dt); client.IgnoreNotFound(err) != nil {
			t.Logf("failed to delete DeploymentTemplate %s: %v", name, err)
		}
		if mode != authz.ModeEnforce {
			continue
		}
		// Enforce keeps the finalizer (DeletionAuthorized=False/AuthorizationUnavailable) until
		// Stack D lets UCP delete recorded outputs. These templates have none, so the test
		// releases its own finalizers rather than leaving the namespace terminating.
		if err := options.Client.Get(ctx, client.ObjectKeyFromObject(dt), dt); err == nil {
			patch := client.MergeFrom(dt.DeepCopy())
			dt.Finalizers = nil
			if err := options.Client.Patch(ctx, dt, patch); client.IgnoreNotFound(err) != nil {
				t.Logf("failed to release DeploymentTemplate %s: %v", name, err)
			}
		}
	}
	if err := options.K8sClient.CoreV1().Namespaces().Delete(ctx, mappedNamespace, metav1.DeleteOptions{}); client.IgnoreNotFound(err) != nil {
		t.Logf("failed to delete namespace %s: %v", mappedNamespace, err)
	}
	err := wait.PollUntilContextCancel(ctx, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := options.K8sClient.CoreV1().Namespaces().Get(ctx, mappedNamespace, metav1.GetOptions{})
		return apierrors.IsNotFound(err), nil
	})
	if err != nil {
		t.Errorf("namespace %s was not deleted: %v", mappedNamespace, err)
	}
	for _, group := range templates {
		if _, err := groups.Delete(ctx, "local", group, nil); err != nil && !clientv2.Is404Error(err) {
			t.Logf("failed to delete resource group %s: %v", group, err)
		}
	}
}

// newControllerDenialLogs counts controller AuthorizationFailed lines for a template.
func newControllerDenialLogs(t *testing.T, options rp.RPTestOptions, mode authz.Mode, target string) *denialLogs {
	t.Helper()
	d := &denialLogs{marker: denialMarker(mode), component: "controller", subject: "DeploymentTemplate " + target,
		match: func(entry map[string]any) bool {
			return entry[authz.LogFieldCode] == v1.CodeAuthorizationFailed &&
				entry[authz.LogFieldAction] == "controller/reconcile" && entry[authz.LogFieldTarget] == target
		}}
	return d.start(t, options.K8sClient)
}

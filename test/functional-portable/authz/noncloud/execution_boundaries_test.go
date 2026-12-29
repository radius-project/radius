/*
Copyright 2023 The Radius Authors.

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
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/azure/clientv2"
	"github.com/radius-project/radius/pkg/azure/tokencredentials"
	ucpv1alpha1 "github.com/radius-project/radius/pkg/components/database/apiserverstore/api/ucp.dev/v1alpha1"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/controller/reconciler"
	"github.com/radius-project/radius/pkg/sdk"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	ucp "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/test"
	"github.com/radius-project/radius/test/rogue"
	"github.com/radius-project/radius/test/rp"
	"github.com/radius-project/radius/test/step"
	"github.com/radius-project/radius/test/validation"
)

const (
	// ucpExecutionPath is UCP's execution API prefix on its internal listener, which the
	// deployment engine and the controller call.
	ucpExecutionPath = "ucp.radius-system.svc:9444" + ucpAggregatedPrefix
	// environmentWriteAction is the action UCP assigns an environment PUT.
	environmentWriteAction = "Radius.Core/environments/write"
	// Token directories for a rogue pod that holds more than one component's UCP token.
	engineTokenDir     = "bicep-de"
	controllerTokenDir = "controller"
	providerTokenDir   = "applications-rp"
	dynamicRPTokenDir  = "dynamic-rp"
)

// liveExecution is the execution record and operation UCP issued for one environment write
// of a real `rad deploy`, read from UCP's storage as a cluster administrator could.
type liveExecution struct {
	record    execution.Record
	operation execution.Operation
}

// deployEnvironmentForExecution deploys an environment through the deployment engine, then
// calls verify with the live record and operation UCP issued for that environment's write.
// verify runs while the record is still active, before the test deletes the environment.
func deployEnvironmentForExecution(t *testing.T, short string, verify func(ctx context.Context, t *testing.T, options rp.RPTestOptions, envID string, live liveExecution)) {
	prefix := "authz-xb-" + short
	env := prefix + "-env"
	test := rp.NewRPTest(t, prefix, []rp.TestStep{{
		RPResources: &validation.RPResourceSet{Resources: []validation.RPResource{
			{Name: env, Type: validation.CoreEnvironmentsResource},
		}},
		SkipObjectValidation: true,
	}})
	envID := test.Options.Workspace.Scope + "/providers/Radius.Core/environments/" + env
	// The environment claims the namespace RPTest creates, which in enforce must be bound to the
	// environment's template identity first.
	test.PreSetup = rp.NewEnvironmentNamespacePreSetup(env, prefix)
	test.Steps[0].Executor = step.NewDeployExecutor("testdata/engine-deploy-env-only.bicep", "envName="+env, "envNamespace="+prefix)
	test.Steps[0].PostStepVerify = func(ctx context.Context, t *testing.T, test rp.RPTest) {
		verify(ctx, t, test.Options, envID, findLiveExecution(ctx, t, test.Options.K8sConfig, envID))
	}
	test.Test(t)
}

// findLiveExecution returns the active record and the applications-rp operation UCP issued for
// envID's write. It reads UCP's own storage objects, the ucp.dev Resources in radius-system,
// the way TestHashCompatibilityUpgrade reads tracked resources; no Radius API exposes them.
func findLiveExecution(ctx context.Context, t *testing.T, config *rest.Config, envID string) liveExecution {
	t.Helper()
	// The shared test client's scheme is read by parallel tests, so registering the ucp.dev types
	// on it races. Use a private scheme instead.
	scheme := runtime.NewScheme()
	require.NoError(t, ucpv1alpha1.AddToScheme(scheme))
	c, err := client.New(config, client.Options{Scheme: scheme})
	require.NoError(t, err)
	recordPrefix := strings.ToLower(execution.RootScope + "/providers/" + execution.RecordType + "/")
	operationPrefix := strings.ToLower(execution.RootScope + "/providers/" + execution.OperationType + "/")

	var found liveExecution
	require.EventuallyWithT(t, func(c2 *assert.CollectT) {
		all := &ucpv1alpha1.ResourceList{}
		if !assert.NoError(c2, c.List(ctx, all, client.InNamespace(radiusNamespace))) {
			return
		}
		records := map[string]execution.Record{}
		var operations []execution.Operation
		for _, resource := range all.Items {
			for _, entry := range resource.Entries {
				id := strings.ToLower(entry.ID)
				switch {
				case strings.HasPrefix(id, recordPrefix):
					var record execution.Record
					if assert.NoError(c2, json.Unmarshal(entry.Data.Raw, &record)) {
						records[record.ID] = record
					}
				case strings.HasPrefix(id, operationPrefix):
					var op execution.Operation
					if assert.NoError(c2, json.Unmarshal(entry.Data.Raw, &op)) &&
						strings.EqualFold(op.Approval.ResourceID, envID) && strings.EqualFold(op.Approval.Action, environmentWriteAction) {
						operations = append(operations, op)
					}
				}
			}
		}
		for _, op := range operations {
			record, ok := records[op.RecordID]
			if ok && record.Active(time.Now()) && strings.HasPrefix(op.Approval.AssignedComponent, "applications-rp.") {
				found = liveExecution{record: record, operation: op}
				return
			}
		}
		assert.Failf(c2, "no live execution", "no active record with an applications-rp operation for %s among %d operations", envID, len(operations))
	}, time.Minute, 2*time.Second)
	t.Logf("live execution: record %s (submitter %s), operation %s (assigned %s)",
		found.record.ID, found.record.Approval.Submitter, found.operation.ID, found.operation.Approval.AssignedComponent)
	return found
}

// ucpTokens starts a rogue pod that holds each component's UCP token under its own directory.
func ucpTokens(t *testing.T, options test.TestOptions, components ...string) *verifiedClient {
	t.Helper()
	tokens := map[string]string{}
	for _, component := range components {
		tokens[component] = serviceAccountToken(t, options.K8sClient, component, "ucp")
	}
	return newReceiverClient(t, options, "ucp", tokens)
}

// executionRequest returns a POST of body to UCP's execution API route, sent with the token in
// tokenDir.
func (c *verifiedClient) executionRequest(t *testing.T, route, tokenDir string, body any) rogue.Request {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	scheme := "https"
	if c.tlsProvider == authz.TLSProviderExternal {
		scheme = "http"
	}
	req := c.request(scheme+"://"+ucpExecutionPath+route+"?api-version="+kubeauthz.SourceIssueAPIVersion, tokenDir)
	req.Method = http.MethodPost
	req.Headers = map[string]string{"Content-Type": "application/json"}
	req.Body = string(data)
	return req
}

// dataAccessRequestAs is dataAccessRequest sent with the token in tokenDir.
func (c *verifiedClient) dataAccessRequestAs(t *testing.T, operation, tokenDir string, body any) rogue.Request {
	t.Helper()
	req := c.dataAccessRequest(t, operation, body)
	req.TokenDirectory = tokenDir
	return req
}

// testOperationInputMismatch claims the live operation UCP assigned to applications-rp for a
// real deployment's environment write, with the right envelope, resource and action but a body
// that does not hash to the operation's approved inputHash. UCP rejects the claim with
// OperationInputMismatch (409) before any lease or status change. A control shows the envelope
// is real: the same claim from dynamic-rp, which the operation is not assigned to, is rejected
// with OperationNotAssigned (403).
func testOperationInputMismatch(t *testing.T) {
	if mode := requireInternalAuthMode(t); mode != authz.ModeEnforce {
		t.Skip("UCP issues execution records and serves the data-access routes only in enforce")
	}
	deployEnvironmentForExecution(t, "input", func(ctx context.Context, t *testing.T, options rp.RPTestOptions, envID string, live liveExecution) {
		c := ucpTokens(t, options.TestOptions, providerTokenDir, dynamicRPTokenDir)
		claim := wire.ClaimRequest{
			Envelope: execution.Envelope{RecordID: live.record.ID, OperationID: live.operation.ID},
			Work: execution.RoutedWork{
				ResourceID: live.operation.Approval.ResourceID,
				Action:     live.operation.Approval.Action,
				Input: execution.Input{
					Method: http.MethodPut, Path: live.operation.Approval.ResourceID, APIVersion: ucpAPIVersion,
					ContentType: "application/json",
					Body:        []byte(`{"location":"global","properties":{"compute":{"kind":"kubernetes","namespace":"authz-input-mismatch"}}}`),
				},
			},
		}

		resp, err := c.Do(ctx, c.dataAccessRequestAs(t, "claim", dynamicRPTokenDir, claim))
		require.NoError(t, err)
		requireARMError(t, resp, http.StatusForbidden, v1.CodeOperationNotAssigned)

		resp, err = c.Do(ctx, c.dataAccessRequestAs(t, "claim", providerTokenDir, claim))
		require.NoError(t, err)
		requireARMError(t, resp, http.StatusConflict, v1.CodeOperationInputMismatch)
	})
}

// testRecordScopeExceeded asks UCP for a nested record under the live root record the
// deployment engine was issued for a real deployment, for a deployment that creates another
// environment the root record never named. The installed preflight resolver expands only complete
// deployments, so UCP serves no nested issuance: the engine plans nested deployments as callbacks
// of the root record instead. UCP refuses the request with ExecutionAdapterUnavailable (503) and
// deploys nothing. A control shows the record is real and active: the same request from
// applications-rp, which did not submit the record, is rejected with AuthorizationFailed (403).
// A callback outside the record's scope is rejected with GrantScopeExceeded (403) only for the
// holder of the root operation's lease, whose proof UCP never stores, so that rejection is covered
// by the pkg/ucp/internal/execution callback unit tests.
// executionAdapterUnavailable is the code UCP returns for an execution API whose adapters the
// installation does not provide.
const executionAdapterUnavailable = "ExecutionAdapterUnavailable"

func testRecordScopeExceeded(t *testing.T) {
	if mode := requireInternalAuthMode(t); mode != authz.ModeEnforce {
		t.Skip("UCP issues execution records and serves the execution routes only in enforce")
	}
	deployEnvironmentForExecution(t, "scope", func(ctx context.Context, t *testing.T, options rp.RPTestOptions, envID string, live liveExecution) {
		require.False(t, live.record.Approval.Direct, "a deployment's root record is not a direct record")
		require.Contains(t, live.record.Approval.Submitter, "bicep-de.", "the deployment engine submits a deployment's root record")
		id, err := resources.ParseResource(envID)
		require.NoError(t, err)
		group := id.FindScope("resourceGroups")
		require.NotEmpty(t, group)

		c := ucpTokens(t, options.TestOptions, engineTokenDir, providerTokenDir)
		other := "authz-xb-scope-other"
		providerConfig := sdkclients.NewDefaultProviderConfig(group)
		template := map[string]any{
			"$schema":         "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
			"languageVersion": "2.1-experimental",
			"contentVersion":  "1.0.0.0",
			"imports":         map[string]any{"Radius": map[string]any{"provider": "Radius", "version": "latest"}},
			"resources": map[string]any{
				"env": map[string]any{
					"import": "Radius",
					"type":   "Applications.Core/environments@2023-10-01-preview",
					"properties": map[string]any{
						"name": other,
						"properties": map[string]any{
							"compute": map[string]any{"kind": "kubernetes", "resourceId": "self", "namespace": other},
						},
					},
				},
			},
		}
		nested := map[string]any{"request": map[string]any{
			"method":      http.MethodPut,
			"path":        fmt.Sprintf("/planes/radius/local/resourcegroups/%s/providers/Microsoft.Resources/deployments/%s", group, other),
			"apiVersion":  kubeauthz.SourceDeploymentAPIVersion,
			"contentType": "application/json",
			"body": map[string]any{"properties": map[string]any{
				"mode": "Incremental", "template": template, "parameters": map[string]any{}, "providerConfig": providerConfig,
			}},
		}}
		route := "/internal/execution/records/" + live.record.ID + "/nested"

		resp, err := c.Do(ctx, c.executionRequest(t, route, providerTokenDir, nested))
		require.NoError(t, err)
		requireARMError(t, resp, http.StatusForbidden, v1.CodeAuthorizationFailed)

		resp, err = c.Do(ctx, c.executionRequest(t, route, engineTokenDir, nested))
		require.NoError(t, err)
		requireARMError(t, resp, http.StatusServiceUnavailable, executionAdapterUnavailable)

		_, err = options.ManagementClient.GetEnvironment(ctx, options.Workspace.Scope+"/providers/Applications.Core/environments/"+other)
		require.True(t, clientv2.Is404Error(err), "UCP must not deploy the out-of-scope environment: %v", err)
	})
}

// testControllerSourceDeletion drives UCP's controller source deletion route the way a
// compromised controller credential could, and checks that UCP, not the caller, decides when a
// DeploymentTemplate's finalizer may be released:
//   - a request for a live, non-terminating template with its real UID is refused with
//     ExecutionRecordNotActive (403), and so is a request that claims the live template vanished;
//   - a request naming a stale UID for the live template is refused with ExecutionRecordNotActive;
//   - the controller's route rejects another component's valid token with AuthorizationFailed (403);
//   - none of those requests releases the template, and deleting it through Kubernetes still lets
//     the controller and UCP finish the deletion and release the finalizer.
func testControllerSourceDeletion(t *testing.T) {
	if mode := requireInternalAuthMode(t); mode != authz.ModeEnforce {
		t.Skip("UCP's controller source deletion lifecycle runs only in enforce; dryRun previews it")
	}
	options := rp.NewRPTestOptions(t)
	ctx := t.Context()
	mapped := mappedGroup(t)
	groups, err := ucp.NewResourceGroupsClient(&tokencredentials.AnonymousCredential{}, sdk.NewClientOptions(options.Connection))
	require.NoError(t, err)

	_, err = options.K8sClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: mappedNamespace}}, metav1.CreateOptions{})
	require.NoError(t, err, "namespace %s must not exist; an earlier run may not have finished cleanup", mappedNamespace)
	const name = "deletion"
	t.Cleanup(func() {
		cleanupControllerMapping(t, options, authz.ModeEnforce, groups, map[string]string{name: mapped})
	})
	config, err := sdkclients.NewDefaultProviderConfig(mapped).String()
	require.NoError(t, err)
	require.NoError(t, options.Client.Create(ctx, &radappiov1alpha3.DeploymentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mappedNamespace},
		Spec:       radappiov1alpha3.DeploymentTemplateSpec{Template: emptyTemplate, ProviderConfig: config},
	}))
	live := waitForTemplate(t, options.Client, name, func(dt *radappiov1alpha3.DeploymentTemplate) bool {
		return dt.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady
	})
	require.Contains(t, live.Finalizers, reconciler.DeploymentTemplateFinalizer)

	c := ucpTokens(t, options.TestOptions, controllerTokenDir, providerTokenDir)
	source := func(uid string) kubeauthz.SourceIssueSource {
		return kubeauthz.SourceIssueSource{Namespace: mappedNamespace, Name: name, UID: uid}
	}
	refusals := []struct {
		name     string
		tokenDir string
		request  kubeauthz.SourceDeleteRequest
		status   int
		code     string
	}{
		{"OtherComponent", providerTokenDir, kubeauthz.SourceDeleteRequest{Source: source(string(live.UID))}, http.StatusForbidden, v1.CodeAuthorizationFailed},
		{"NotTerminating", controllerTokenDir, kubeauthz.SourceDeleteRequest{Source: source(string(live.UID))}, http.StatusForbidden, v1.CodeExecutionRecordNotActive},
		{"LiveClaimedVanished", controllerTokenDir, kubeauthz.SourceDeleteRequest{Source: source(string(live.UID)), Vanished: true}, http.StatusForbidden, v1.CodeExecutionRecordNotActive},
		{"StaleUID", controllerTokenDir, kubeauthz.SourceDeleteRequest{Source: source(uuid.NewString())}, http.StatusForbidden, v1.CodeExecutionRecordNotActive},
	}
	for _, refusal := range refusals {
		resp, err := c.Do(ctx, c.executionRequest(t, kubeauthz.SourceDeletePath, refusal.tokenDir, refusal.request))
		require.NoError(t, err, refusal.name)
		require.Equalf(t, refusal.status, resp.StatusCode, "%s: %+v", refusal.name, resp)
		requireARMError(t, resp, refusal.status, refusal.code)
	}

	after := &radappiov1alpha3.DeploymentTemplate{}
	require.NoError(t, options.Client.Get(ctx, client.ObjectKeyFromObject(live), after))
	require.Equal(t, live.UID, after.UID)
	require.Nil(t, after.DeletionTimestamp)
	require.Contains(t, after.Finalizers, reconciler.DeploymentTemplateFinalizer, "a refused request must not release the finalizer")

	require.NoError(t, options.Client.Delete(ctx, after))
	err = wait.PollUntilContextTimeout(ctx, 2*time.Second, templateTimeout, true, func(ctx context.Context) (bool, error) {
		err := options.Client.Get(ctx, client.ObjectKeyFromObject(live), &radappiov1alpha3.DeploymentTemplate{})
		return client.IgnoreNotFound(err) == nil && err != nil, client.IgnoreNotFound(err)
	})
	require.NoError(t, err, "UCP must release the finalizer of a deleted template through the controller's deletion lifecycle")
}

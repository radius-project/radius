/*
Copyright 2024 The Radius Authors.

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
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments/v3"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/hashutil"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const deploymentTemplateTestControllerDelayInterval = time.Millisecond * 100

func SetupDeploymentTemplateTest(t *testing.T) (*mockRadiusClient, *sdkclients.MockResourceDeploymentsClient, k8sclient.Client) {
	t.Helper()
	SkipWithoutEnvironment(t)
	ctx, cancel := context.WithCancel(t.Context())
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme: scheme,
		Controller: crconfig.Controller{
			SkipNameValidation: new(true),
		},
		Metrics: server.Options{BindAddress: "0"},
	})
	require.NoError(t, err)
	radius := NewMockRadiusClient()
	deployments := sdkclients.NewMockResourceDeploymentsClient()
	//nolint:staticcheck // SA1019: migration to the new events API requires significant refactoring.
	err = (&DeploymentTemplateReconciler{
		APIReader: mgr.GetAPIReader(), Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
		EventRecorder: mgr.GetEventRecorderFor("deploymenttemplate-controller"),
		Radius:        radius, ResourceDeploymentsClient: deployments,
		DelayInterval: deploymentTemplateTestControllerDelayInterval,
	}).SetupWithManager(mgr)
	require.NoError(t, err)
	//nolint:staticcheck // SA1019: migration to the new events API requires significant refactoring.
	err = (&DeploymentResourceReconciler{
		APIReader: mgr.GetAPIReader(), Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
		EventRecorder: mgr.GetEventRecorderFor("deploymentresource-controller"),
	}).SetupWithManager(mgr)
	require.NoError(t, err)
	startManager(t, mgr, ctx, cancel)
	return radius, deployments, mgr.GetClient()
}

func Test_DeploymentTemplateReconciler_ComputeHash(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec radappiov1alpha3.DeploymentTemplateSpec
		hash string
	}{
		{name: "empty", hash: "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"},
		{
			name: "simple",
			spec: radappiov1alpha3.DeploymentTemplateSpec{Template: "{}", Parameters: map[string]string{}, ProviderConfig: "{}"},
			hash: "950829dab3e33b280e2ef52a7484c51d19a51498a74aab1d7f4d2781d6e65953",
		},
		{
			name: "complex",
			spec: radappiov1alpha3.DeploymentTemplateSpec{
				Template:       `{"resources":[{"type":"Microsoft.Resources/deployments","apiVersion":"2020-06-01","name":"test-deploymenttemplate-basic","properties":{"mode":"Incremental","template":{},"parameters":{}}}]}`,
				Parameters:     map[string]string{"param1": "value1", "param2": "value2"},
				ProviderConfig: `{"AWS":{"type":"aws","value":{"scope":"scope"}}}`,
			},
			hash: "ff16a7bcb2db8d7c1280eb761b376939dfc3856a74cfd77b986a1c0f25abf5dd",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := &radappiov1alpha3.DeploymentTemplate{Spec: tc.spec}
			hash, err := computeHash(owner)
			require.NoError(t, err)
			require.Equal(t, tc.hash, hash)
			owner.Status.StatusHash = hash
			require.True(t, isUpToDate(owner))
			owner.Status.StatusHash = "incorrecthash"
			require.False(t, isUpToDate(owner))
		})
	}
}

func Test_DeploymentTemplateReconciler_IsUpToDate(t *testing.T) {
	owner := &radappiov1alpha3.DeploymentTemplate{
		Spec: radappiov1alpha3.DeploymentTemplateSpec{Template: "{}", Parameters: map[string]string{}, ProviderConfig: "{}"},
		Status: radappiov1alpha3.DeploymentTemplateStatus{
			StatusHash: "47ee899e74561942ee36a02ffd80be955e251583",
		},
	}
	require.True(t, isUpToDate(owner), "legacy SHA-1 hashes must not cause an unnecessary PUT after upgrade")
	hash, err := computeHash(owner)
	require.NoError(t, err)
	require.Equal(t, hash, owner.Status.StatusHash, "a legacy hash is replaced with the current hash, which Reconcile saves")
}

func Test_ParseDeploymentScopeFromProviderConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		config any
		scope  string
	}{
		{name: "string", config: `{"deployments":{"type":"deployments","value":{"scope":"deploymentsscope"}}}`, scope: "deploymentsscope"},
		{name: "bytes", config: []byte(`{"deployments":{"value":{"scope":"deploymentsscope"}}}`), scope: "deploymentsscope"},
		{name: "missing deployments", config: `{"radius":{"value":{"scope":"deploymentsscope"}}}`},
		{name: "empty scope", config: `{"deployments":{"value":{"scope":""}}}`},
		{name: "invalid JSON", config: "{"},
		{name: "invalid type", config: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scope, err := ParseDeploymentScopeFromProviderConfig(tc.config)
			if tc.scope == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.scope, scope)
		})
	}
}

type templateReconcileFixture struct {
	t           *testing.T
	client      k8sclient.WithWatch
	reader      k8sclient.Reader
	scheme      *runtime.Scheme
	deployments *sdkclients.MockResourceDeploymentsClient
	key         types.NamespacedName
}

func newTemplateReconcileFixture(t *testing.T) *templateReconcileFixture {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, radappiov1alpha3.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, rbacv1.AddToScheme(s))
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion, rbacv1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Namespace"), meta.RESTScopeRoot)
	mapper.Add(rbacv1.SchemeGroupVersion.WithKind("ClusterRole"), meta.RESTScopeRoot)
	key := types.NamespacedName{Namespace: "test", Name: "inventory"}
	providerConfig, err := sdkclients.NewDefaultProviderConfig(key.Namespace).String()
	require.NoError(t, err)
	owner := makeDeploymentTemplate(key, "{}", providerConfig, nil)
	owner.UID = "owner"
	owner.Generation = 1
	c := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).
		WithStatusSubresource(&radappiov1alpha3.DeploymentTemplate{}, &radappiov1alpha3.DeploymentResource{}).
		WithObjects(owner, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: key.Namespace}}).Build()
	return &templateReconcileFixture{
		t: t, client: c, reader: c, scheme: s,
		deployments: sdkclients.NewMockResourceDeploymentsClient(), key: key,
	}
}

func (f *templateReconcileFixture) owner() *radappiov1alpha3.DeploymentTemplate {
	f.t.Helper()
	owner := &radappiov1alpha3.DeploymentTemplate{}
	require.NoError(f.t, f.client.Get(f.t.Context(), f.key, owner))
	return owner
}

func (f *templateReconcileFixture) step() ctrl.Result {
	f.t.Helper()
	owner := f.owner()
	if state := owner.Status.Coordinator; state != nil && state.Phase == coordinatorDeleteRunning && state.RetryAfter != nil {
		// Advance Kubernetes polling without bypassing terminal-failure backoff.
		past := metav1.NewTime(time.Now().Add(-time.Minute))
		state.RetryAfter = &past
		require.NoError(f.t, f.client.Status().Update(f.t.Context(), owner))
	}
	// Recreate the reconciler so only persisted lifecycle state can drive progress.
	r := &DeploymentTemplateReconciler{
		Client: f.client, APIReader: f.reader, Scheme: f.scheme,
		Radius: NewMockRadiusClient(), ResourceDeploymentsClient: f.deployments,
		EventRecorder: record.NewFakeRecorder(100),
	}
	result, err := r.Reconcile(f.t.Context(), ctrl.Request{NamespacedName: f.key})
	require.NoError(f.t, err)
	return result
}

func (f *templateReconcileFixture) until(predicate func(*radappiov1alpha3.DeploymentTemplate) bool) *radappiov1alpha3.DeploymentTemplate {
	f.t.Helper()
	for range 30 {
		if owner := f.owner(); predicate(owner) {
			return owner
		}
		f.step()
	}
	f.t.Fatalf("template did not reach expected state: status=%+v coordinator=%+v", f.owner().Status, f.owner().Status.Coordinator)
	return nil
}

func (f *templateReconcileFixture) runningPut() *radappiov1alpha3.DeploymentTemplate {
	f.t.Helper()
	return f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
		return owner.Status.Coordinator != nil && owner.Status.Coordinator.Phase == coordinatorPutRunning && owner.Status.Operation != nil
	})
}

func (f *templateReconcileFixture) ready() *radappiov1alpha3.DeploymentTemplate {
	f.t.Helper()
	return f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
		return owner.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady && owner.Status.Operation == nil
	})
}

func (f *templateReconcileFixture) completePut(ids ...string) {
	f.t.Helper()
	owner := f.owner()
	require.NotNil(f.t, owner.Status.Operation)
	require.EqualValues(f.t, radappiov1alpha3.OperationKindPut, owner.Status.Operation.OperationKind)
	f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, func(state *sdkclients.OperationState) {
		refs := make([]*armdeployments.ResourceReference, 0, len(ids))
		for _, id := range ids {
			refs = append(refs, &armdeployments.ResourceReference{ID: new(id)})
		}
		state.Value = sdkclients.ClientCreateOrUpdateResponse{Properties: &armdeployments.DeploymentPropertiesExtended{OutputResources: refs}}
	})
	f.step()
}

func (f *templateReconcileFixture) changeTemplate(template string) {
	f.t.Helper()
	owner := f.owner()
	owner.Spec.Template = template
	owner.Generation++
	require.NoError(f.t, f.client.Update(f.t.Context(), owner))
}

func (f *templateReconcileFixture) expireRetry() {
	f.t.Helper()
	owner := f.owner()
	require.Equal(f.t, coordinatorRetryWaiting, owner.Status.Coordinator.Phase)
	require.NotNil(f.t, owner.Status.Coordinator.RetryAfter)
	require.Positive(f.t, f.step().RequeueAfter)
	require.Equal(f.t, coordinatorRetryWaiting, f.owner().Status.Coordinator.Phase, "retry deadline must survive immediate events")
	owner = f.owner()
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	owner.Status.Coordinator.RetryAfter = &past
	require.NoError(f.t, f.client.Status().Update(f.t.Context(), owner))
}

func (f *templateReconcileFixture) tracker(id string) *radappiov1alpha3.DeploymentResource {
	f.t.Helper()
	children := &radappiov1alpha3.DeploymentResourceList{}
	require.NoError(f.t, f.client.List(f.t.Context(), children, k8sclient.InNamespace(f.key.Namespace)))
	for i := range children.Items {
		if children.Items[i].Spec.Id == id && isOwnedBy(children.Items[i], f.owner()) {
			return &children.Items[i]
		}
	}
	f.t.Fatalf("no owned tracker for %s", id)
	return nil
}

func (f *templateReconcileFixture) drainDeletion() {
	f.t.Helper()
	for range 60 {
		owner := &radappiov1alpha3.DeploymentTemplate{}
		err := f.client.Get(f.t.Context(), f.key, owner)
		if apierrors.IsNotFound(err) {
			return
		}
		require.NoError(f.t, err)
		if owner.Status.Operation != nil {
			require.EqualValues(f.t, radappiov1alpha3.OperationKindDelete, owner.Status.Operation.OperationKind)
			f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, nil)
		}
		f.step()
	}
	f.t.Fatal("template finalizer did not drain")
}

func Test_DeploymentTemplateReconciler_Basic(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	f.runningPut()
	require.Contains(t, f.owner().Finalizers, DeploymentTemplateFinalizer)
	f.completePut()
	owner := f.ready()
	require.True(t, isUpToDate(owner))
	require.Empty(t, owner.Status.Coordinator.Outputs)
	require.NoError(t, f.client.Delete(t.Context(), owner))
	f.drainDeletion()
}

func Test_DeploymentTemplateReconciler_FailureRecovery(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	first := f.runningPut().Status.Operation.ResumeToken
	f.deployments.CompleteOperation(first, func(state *sdkclients.OperationState) {
		state.Err = errors.New("known terminal PUT failure")
		response := state.Value.(sdkclients.ClientCreateOrUpdateResponse)
		response.Properties.OutputResources = []*armdeployments.ResourceReference{}
		state.Value = response
	})
	f.step()
	require.Equal(t, coordinatorPutInventoryPending, f.owner().Status.Coordinator.Phase)
	requireRetryDelay(t, DeleteRetryDelay, f.step().RequeueAfter)
	owner := f.owner()
	require.Equal(t, coordinatorRetryWaiting, owner.Status.Coordinator.Phase)
	require.Equal(t, radappiov1alpha3.DeploymentTemplatePhraseFailed, owner.Status.Phrase)
	require.Nil(t, owner.Status.Operation)
	require.False(t, isUpToDate(owner))
	f.expireRetry()
	second := f.runningPut().Status.Operation.ResumeToken
	require.NotEqual(t, first, second)
	f.completePut()
	require.True(t, isUpToDate(f.ready()))
}

// requireRetryDelay checks that a retry waits the base delay plus less than a fifth of it.
func requireRetryDelay(t *testing.T, want, got time.Duration, msgAndArgs ...any) {
	t.Helper()
	require.GreaterOrEqual(t, got, want, msgAndArgs...)
	require.Less(t, got, want+want/5, msgAndArgs...)
}

// failPut fails the next PUT and returns its retry delay.
func (f *templateReconcileFixture) failPut() time.Duration {
	f.t.Helper()
	f.deployments.CompleteOperation(f.runningPut().Status.Operation.ResumeToken, func(state *sdkclients.OperationState) {
		state.Err = errors.New("known terminal PUT failure")
		response := state.Value.(sdkclients.ClientCreateOrUpdateResponse)
		response.Properties.OutputResources = []*armdeployments.ResourceReference{}
		state.Value = response
	})
	f.step()
	delay := f.step().RequeueAfter
	f.expireRetry()
	return delay
}

func Test_DeploymentTemplateReconciler_RetryBackoff(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	for _, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 4 * time.Minute} {
		requireRetryDelay(t, want, f.failPut())
	}
	submitted := f.owner().Spec.Template
	f.changeTemplate(`{"resources": `)
	requireRetryDelay(t, 30*time.Second, f.step().RequeueAfter, "a spec change must reset the delay before validation")
	f.expireRetry()
	requireRetryDelay(t, time.Minute, f.step().RequeueAfter, "validation failures must count")
	f.expireRetry()
	f.changeTemplate(submitted)
	requireRetryDelay(t, 30*time.Second, f.failPut(), "reverting to the submitted spec must reset the delay")
	requireRetryDelay(t, time.Minute, f.failPut())
	f.runningPut()
	f.completePut()
	require.Zero(t, f.ready().Status.Coordinator.Attempts, "a success must reset the delay")
}

// Deleting a tracker deletes its output and then redeploys the unchanged spec, so only the delete's success can
// reset the delay before that PUT.
func Test_DeploymentTemplateReconciler_OutputDeleteSuccessResetsBackoff(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	id := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/output"
	f.runningPut()
	f.completePut(id)
	f.ready()
	require.NoError(t, f.client.Delete(t.Context(), f.tracker(id)))
	runningDelete := func() string {
		t.Helper()
		return f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
			return owner.Status.Coordinator.Phase == coordinatorDeleteRunning && owner.Status.Operation != nil
		}).Status.Operation.ResumeToken
	}
	for _, want := range []time.Duration{30 * time.Second, time.Minute} {
		f.deployments.CompleteOperation(runningDelete(), func(state *sdkclients.OperationState) {
			state.Err = errors.New("known terminal DELETE failure")
		})
		requireRetryDelay(t, want, f.step().RequeueAfter)
		f.expireRetry()
	}
	f.deployments.CompleteOperation(runningDelete(), nil)
	requireRetryDelay(t, 30*time.Second, f.failPut(), "a successful delete must reset the delay")
}

// Templates that fail together, as in a shared outage, must not retry together.
func Test_DeploymentTemplateReconciler_RetryJitter(t *testing.T) {
	t.Parallel()
	first, second := newTemplateReconcileFixture(t), newTemplateReconcileFixture(t)
	require.NotEqual(t, first.failPut(), second.failPut())
}

// Argo CD and other GitOps tools compare observedGeneration with generation, so an invalid update must be observed
// when it fails validation, and reverting to the deployed spec must be observed without a deployment.
func Test_DeploymentTemplateReconciler_InvalidUpdateThenRevert(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	f.runningPut()
	f.completePut()
	deployed := f.ready()
	f.changeTemplate(`{"resources": `)

	f.step()
	owner := f.owner()
	require.Equal(t, radappiov1alpha3.DeploymentTemplatePhraseFailed, owner.Status.Phrase)
	require.Equal(t, owner.Generation, owner.Status.ObservedGeneration)
	require.Contains(t, owner.Status.Coordinator.Message, "invalid template")

	f.expireRetry()
	f.changeTemplate(deployed.Spec.Template)
	owner = f.ready()
	require.Nil(t, owner.Status.Operation, "reverting to the deployed spec must not deploy")
	require.Equal(t, owner.Generation, owner.Status.ObservedGeneration)
	require.Empty(t, owner.Status.Coordinator.Message)
	require.Zero(t, owner.Status.Coordinator.Attempts, "reverting to the deployed spec must reset the delay")
}

func Test_DeploymentTemplateReconciler_SpecChangedDuringOperation(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	first := f.runningPut()
	submittedHash := first.Status.Coordinator.SubmittedHash
	f.changeTemplate(`{"resources":[]}`)
	f.step()
	require.Equal(t, first.Status.Operation, f.owner().Status.Operation, "a changed spec must not overlap the running PUT")
	f.completePut()
	require.Equal(t, submittedHash, f.owner().Status.StatusHash)
	second := f.runningPut()
	require.NotEqual(t, first.Status.Operation.ResumeToken, second.Status.Operation.ResumeToken)
	require.NotEqual(t, submittedHash, second.Status.Coordinator.SubmittedHash)
	f.completePut()
	require.True(t, isUpToDate(f.ready()))
}

// A status hash that an older version of Radius computed with SHA-1 is replaced with the current hash and saved without
// a deployment, so the controller no longer needs SHA-1 for the template.
func Test_DeploymentTemplateReconciler_MigratesLegacyStatusHash(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	f.runningPut()
	f.completePut()
	owner := f.ready()
	current := owner.Status.StatusHash
	require.NotEmpty(t, current)

	// Record the status an older version of Radius wrote: the SHA-1 hash of the same spec.
	data, err := json.Marshal(owner.Spec)
	require.NoError(t, err)
	owner.Status.StatusHash = hashutil.LegacyHex(data)
	require.NoError(t, f.client.Status().Update(t.Context(), owner))

	f.step()
	owner = f.owner()
	require.Nil(t, owner.Status.Operation, "a legacy hash of the same spec must not start a deployment")
	require.Equal(t, radappiov1alpha3.DeploymentTemplatePhraseReady, owner.Status.Phrase)
	require.Equal(t, current, owner.Status.StatusHash, "the current hash must be saved")
}

func Test_DeploymentTemplateReconciler_OutputResources(t *testing.T) {
	t.Parallel()
	for _, keepContainer := range []bool{false, true} {
		name := "empty outputs"
		if keepContainer {
			name = "retired dependency"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTemplateReconcileFixture(t)
			envID := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/environments/environment"
			appID := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/applications/application"
			containerID := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/container"
			f.runningPut()
			f.completePut(envID, appID, containerID, containerID)
			owner := f.owner()
			require.Len(t, owner.Status.Coordinator.Outputs, 3, "duplicate outputs must be deduplicated durably")
			children := &radappiov1alpha3.DeploymentResourceList{}
			require.NoError(t, f.client.List(t.Context(), children))
			require.Empty(t, children.Items, "inventory must be committed before tracker projection")
			f.ready()
			for _, id := range []string{envID, appID, containerID} {
				child := f.tracker(id)
				expectedName, err := generateDeploymentResourceName(id)
				require.NoError(t, err)
				require.Equal(t, expectedName, child.Name)
				require.Equal(t, id, child.Status.ProvisionedResourceID)
				require.Contains(t, child.Finalizers, DeploymentResourceFinalizer)
			}
			f.changeTemplate(`{"resources":[]}`)
			f.runningPut()
			if keepContainer {
				f.completePut(containerID)
				for range 5 {
					f.step()
				}
				owner = f.owner()
				require.Equal(t, outputPendingDelete, findOutput(owner, envID).State)
				require.Nil(t, owner.Status.Operation)
				require.Empty(t, f.deployments.DeletedResourceIDs(), "dependencies must outlive current leaf outputs")
				require.NoError(t, f.client.Delete(t.Context(), owner))
				f.drainDeletion()
			} else {
				f.completePut()
				for range 20 {
					owner = f.owner()
					if owner.Status.Operation != nil {
						require.NotEqual(t, containerID, owner.Status.Coordinator.ResourceID, "leaf DELETE must complete before dependencies")
						f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, nil)
					}
					if owner.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady {
						break
					}
					// The first pending DELETE is the leaf, even though dependencies are listed first.
					if len(f.deployments.DeletedResourceIDs()) == 0 {
						f.step()
						owner = f.owner()
						require.Equal(t, containerID, owner.Status.Coordinator.ResourceID)
						f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, nil)
					}
					f.step()
				}
				require.Empty(t, f.ready().Status.Coordinator.Outputs)
			}
			deleted := f.deployments.DeletedResourceIDs()
			require.Len(t, deleted, 3)
			require.ElementsMatch(t, []string{containerID, envID, appID}, deleted)
		})
	}
}

func Test_DeploymentTemplateReconciler_KubernetesOutputCleanup(t *testing.T) {
	t.Parallel()
	for _, removeOutput := range []bool{false, true} {
		name := "delete-template"
		if removeOutput {
			name = "remove-output"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTemplateReconcileFixture(t)
			output := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: "output", Namespace: f.key.Namespace, Finalizers: []string{"example.com/hold"},
			}}
			require.NoError(t, f.client.Create(t.Context(), output))
			id := "/planes/kubernetes/local/namespaces/test/providers/core/ConfigMap/output"
			f.runningPut()
			f.completePut(id)
			f.ready()
			child := f.tracker(id)
			if removeOutput {
				f.changeTemplate(`{"resources":[]}`)
				f.runningPut()
				f.completePut()
			} else {
				require.NoError(t, f.client.Delete(t.Context(), f.owner()))
			}
			owner := f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
				return owner.Status.Coordinator.Phase == coordinatorDeleteRunning
			})
			require.Contains(t, owner.Finalizers, DeploymentTemplateFinalizer)
			require.Equal(t, id, owner.Status.Coordinator.ResourceID)
			require.Nil(t, owner.Status.Operation, "Kubernetes deletion must not create a UCP token")
			require.NoError(t, f.client.Get(t.Context(), k8sclient.ObjectKeyFromObject(output), output))
			require.NotNil(t, output.DeletionTimestamp)
			for range 3 {
				f.step()
				require.NotNil(t, findOutput(f.owner(), id), "external finalizers must retain authoritative inventory")
			}
			require.NoError(t, f.client.Get(t.Context(), k8sclient.ObjectKeyFromObject(output), output))
			output.Finalizers = nil
			require.NoError(t, f.client.Update(t.Context(), output))
			if removeOutput {
				require.Empty(t, f.ready().Status.Coordinator.Outputs)
			} else {
				f.drainDeletion()
			}
			require.True(t, apierrors.IsNotFound(f.client.Get(t.Context(), k8sclient.ObjectKeyFromObject(child), child)))
			require.Empty(t, f.deployments.DeletedResourceIDs())
		})
	}
}

func Test_DeploymentTemplateReconciler_RemoveAndReaddOutput(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	id := "/planes/kubernetes/local/namespaces/test/providers/core/ConfigMap/output"
	output := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "output", Namespace: f.key.Namespace, Finalizers: []string{"example.com/hold"},
	}}
	require.NoError(t, f.client.Create(t.Context(), output))
	f.runningPut()
	f.completePut(id)
	f.ready()
	f.changeTemplate(`{"resources":[]}`)
	f.runningPut()
	f.completePut()
	f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
		return owner.Status.Coordinator.Phase == coordinatorDeleteRunning
	})
	f.changeTemplate("{}")
	for range 3 {
		f.step()
		owner := f.owner()
		require.Equal(t, coordinatorDeleteRunning, owner.Status.Coordinator.Phase)
		require.Nil(t, owner.Status.Operation)
		require.NotEqual(t, radappiov1alpha3.DeploymentTemplatePhraseReady, owner.Status.Phrase)
	}
	require.NoError(t, f.client.Get(t.Context(), k8sclient.ObjectKeyFromObject(output), output))
	output.Finalizers = nil
	require.NoError(t, f.client.Update(t.Context(), output))
	f.runningPut()
	recreated := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "output", Namespace: f.key.Namespace}}
	require.NoError(t, f.client.Create(t.Context(), recreated))
	f.completePut(id)
	f.ready()
	for range 3 {
		f.step()
	}
	require.NoError(t, f.client.Get(t.Context(), k8sclient.ObjectKeyFromObject(recreated), recreated))
	require.Nil(t, recreated.DeletionTimestamp, "old cleanup must not delete a reintroduced output")
	require.Equal(t, id, f.tracker(id).Status.ProvisionedResourceID)
}

func Test_DeploymentTemplateReconciler_CompletedPutWithTerminatingTracker(t *testing.T) {
	t.Parallel()
	for _, deleteDuringPut := range []bool{false, true} {
		t.Run(map[bool]string{false: "repair output", true: "delete template"}[deleteDuringPut], func(t *testing.T) {
			t.Parallel()
			f := newTemplateReconcileFixture(t)
			firstID := "/planes/kubernetes/local/namespaces/test/providers/core/ConfigMap/first"
			secondID := "/planes/kubernetes/local/namespaces/test/providers/core/ConfigMap/second"
			for _, name := range []string{"first", "second"} {
				require.NoError(t, f.client.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: f.key.Namespace}}))
			}
			f.runningPut()
			f.completePut(firstID)
			f.ready()
			f.changeTemplate(`{"resources":[]}`)
			f.runningPut()
			child := f.tracker(firstID)
			require.NoError(t, f.client.Delete(t.Context(), child))
			if deleteDuringPut {
				require.NoError(t, f.client.Delete(t.Context(), f.owner()))
			}
			f.completePut(firstID, secondID)
			require.ElementsMatch(t, []string{firstID, secondID}, f.owner().Status.OutputResources)
			require.Nil(t, f.owner().Status.Operation, "completed inventory must not depend on tracker retirement")
			if deleteDuringPut {
				f.drainDeletion()
				require.True(t, apierrors.IsNotFound(f.client.Get(t.Context(), types.NamespacedName{Namespace: "test", Name: "second"}, &corev1.ConfigMap{})))
			} else {
				f.runningPut()
				require.Empty(t, f.owner().Status.StatusHash, "deleting a current output must force a repair PUT")
				f.completePut(firstID, secondID)
				require.True(t, isUpToDate(f.ready()))
			}
		})
	}
}

func Test_DeploymentTemplateReconciler_ExistingTrackerAtQuota(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	id := "/planes/kubernetes/local/namespaces/test/providers/core/ConfigMap/output"
	f.runningPut()
	child := makeDeploymentResource(types.NamespacedName{Namespace: "test", Name: "legacy-output"}, id)
	child.Finalizers = []string{DeploymentResourceFinalizer}
	require.NoError(t, controllerutil.SetControllerReference(f.owner(), child, f.scheme))
	require.NoError(t, f.client.Create(t.Context(), child))
	creates := 0
	f.client = interceptor.NewClient(f.client, interceptor.Funcs{
		Create: func(ctx context.Context, c k8sclient.WithWatch, obj k8sclient.Object, opts ...k8sclient.CreateOption) error {
			if _, ok := obj.(*radappiov1alpha3.DeploymentResource); ok {
				creates++
				return apierrors.NewForbidden(schema.GroupResource{Group: "radapp.io", Resource: "deploymentresources"}, obj.GetName(), errors.New("quota exceeded"))
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	f.completePut(id)
	f.ready()
	require.Zero(t, creates, "legacy tracker identity must be adopted without duplicate POST at quota")
	require.Equal(t, child.Name, f.tracker(id).Name)
	require.Equal(t, id, f.tracker(id).Status.ProvisionedResourceID)
}

func Test_DeploymentTemplateReconciler_RejectsNonControllerTracker(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	id := "/planes/kubernetes/local/namespaces/test/providers/core/ConfigMap/output"
	name, err := generateDeploymentResourceName(id)
	require.NoError(t, err)
	child := makeDeploymentResource(types.NamespacedName{Namespace: "test", Name: name}, id)
	require.NoError(t, controllerutil.SetControllerReference(f.owner(), child, f.scheme))
	child.OwnerReferences[0].Controller = new(false)
	child.Finalizers = []string{DeploymentResourceFinalizer}
	require.NoError(t, f.client.Create(t.Context(), child))
	f.runningPut()
	f.completePut(id)
	r := &DeploymentTemplateReconciler{Client: f.client, APIReader: f.reader, Scheme: f.scheme}
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: f.key})
	require.ErrorContains(t, err, "does not match")
	require.NoError(t, f.client.Get(t.Context(), k8sclient.ObjectKeyFromObject(child), child))
	require.Empty(t, child.Status.ProvisionedResourceID)
	require.Nil(t, child.DeletionTimestamp)
	require.NotNil(t, findOutput(f.owner(), id), "a projection conflict must not discard completed inventory")
}

func Test_DeploymentTemplateReconciler_DeleteInventoryBypassesCache(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	id := "/planes/kubernetes/local/namespaces/test/providers/core/ConfigMap/output"
	f.runningPut()
	f.completePut(id)
	f.ready()
	child := f.tracker(id)
	underlying := f.client
	f.client = interceptor.NewClient(underlying, interceptor.Funcs{
		List: func(ctx context.Context, c k8sclient.WithWatch, list k8sclient.ObjectList, opts ...k8sclient.ListOption) error {
			if children, ok := list.(*radappiov1alpha3.DeploymentResourceList); ok {
				children.Items = nil
				return nil
			}
			return c.List(ctx, list, opts...)
		},
	})
	require.NoError(t, underlying.Delete(t.Context(), f.owner()))
	f.drainDeletion()
	require.True(t, apierrors.IsNotFound(underlying.Get(t.Context(), k8sclient.ObjectKeyFromObject(child), child)), "uncached inventory must retire the real tracker before finalizing")
}

func Test_DeploymentTemplateReconciler_DisappearingCompletedOutputTracker(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	id := "/planes/kubernetes/local/namespaces/test/providers/core/ConfigMap/output"
	f.runningPut()
	f.completePut(id)
	f.ready()
	child := f.tracker(id)
	child.Finalizers = nil
	require.NoError(t, f.client.Update(t.Context(), child))
	require.NoError(t, f.client.Delete(t.Context(), child))
	for range 3 {
		f.step()
	}
	require.Equal(t, id, f.tracker(id).Status.ProvisionedResourceID)
	require.Nil(t, f.owner().Status.Operation, "a missing projection must not redeploy an intact output")
	require.Empty(t, f.deployments.DeletedResourceIDs())
	require.True(t, isUpToDate(f.owner()))
}

func Test_DeploymentTemplateReconciler_NamespaceTerminatesDuringPut(t *testing.T) {
	t.Parallel()
	for _, templateFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "namespace first", true: "template first"}[templateFirst], func(t *testing.T) {
			t.Parallel()
			f := newTemplateReconcileFixture(t)
			oldID := "/planes/kubernetes/local/namespaces/target/providers/core/ConfigMap/old"
			cmID := "/planes/kubernetes/local/namespaces/target/providers/core/ConfigMap/output"
			roleID := "/planes/kubernetes/local/providers/rbac.authorization.k8s.io/ClusterRole/output"
			envID := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/environments/environment"
			redisID := "/planes/radius/local/resourceGroups/test/providers/Applications.Datastores/redisCaches/redis"
			for _, name := range []string{"old", "output"} {
				require.NoError(t, f.client.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "target"}}))
			}
			require.NoError(t, f.client.Create(t.Context(), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "output"}}))
			f.runningPut()
			f.completePut(oldID, envID)
			f.ready()
			f.changeTemplate(`{"resources":[]}`)
			f.runningPut()
			ns := &corev1.Namespace{}
			require.NoError(t, f.client.Get(t.Context(), types.NamespacedName{Name: f.key.Namespace}, ns))
			ns.Finalizers = []string{"example.com/hold"}
			require.NoError(t, f.client.Update(t.Context(), ns))
			require.NoError(t, f.client.Delete(t.Context(), ns))
			if templateFirst {
				require.NoError(t, f.client.Delete(t.Context(), f.owner()))
			}
			childCreates := 0
			f.client = interceptor.NewClient(f.client, interceptor.Funcs{
				Create: func(ctx context.Context, c k8sclient.WithWatch, obj k8sclient.Object, opts ...k8sclient.CreateOption) error {
					if _, ok := obj.(*radappiov1alpha3.DeploymentResource); ok {
						childCreates++
						return apierrors.NewForbidden(schema.GroupResource{Resource: "deploymentresources"}, obj.GetName(), errors.New("namespace is terminating"))
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			f.completePut(envID, redisID, cmID, roleID)
			require.Len(t, f.owner().Status.Coordinator.Outputs, 5, "retired and newly completed outputs must survive namespace termination")
			for range 60 {
				owner := &radappiov1alpha3.DeploymentTemplate{}
				err := f.client.Get(t.Context(), f.key, owner)
				if apierrors.IsNotFound(err) {
					break
				}
				require.NoError(t, err)
				if owner.Status.Operation != nil {
					require.EqualValues(t, radappiov1alpha3.OperationKindDelete, owner.Status.Operation.OperationKind)
					if owner.Status.Coordinator.ResourceID == envID {
						require.Nil(t, findOutput(owner, redisID), "tracked environment must outlive untracked Redis")
						require.Nil(t, findOutput(owner, cmID))
						require.Nil(t, findOutput(owner, roleID))
					}
					f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, nil)
				}
				f.step()
			}
			require.True(t, apierrors.IsNotFound(f.client.Get(t.Context(), f.key, &radappiov1alpha3.DeploymentTemplate{})))
			require.Zero(t, childCreates, "cleanup must not need new trackers in a terminating namespace")
			require.ElementsMatch(t, []string{redisID, envID}, f.deployments.DeletedResourceIDs())
			for _, name := range []string{"old", "output"} {
				require.True(t, apierrors.IsNotFound(f.client.Get(t.Context(), types.NamespacedName{Namespace: "target", Name: name}, &corev1.ConfigMap{})))
			}
			require.True(t, apierrors.IsNotFound(f.client.Get(t.Context(), types.NamespacedName{Name: "output"}, &rbacv1.ClusterRole{})))
		})
	}
}

func Test_DeploymentTemplateReconciler_UntrackedOutputCleanupFailuresAndScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		id   string
		fail bool
	}{
		{name: "known terminal Radius failure", id: "/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/output", fail: true},
		{name: "Radius outside scope", id: "/planes/radius/local/resourceGroups/other/providers/Applications.Core/containers/output"},
		{name: "remote Kubernetes cluster", id: "/planes/kubernetes/remote/namespaces/test/providers/core/ConfigMap/output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newTemplateReconcileFixture(t)
			f.runningPut()
			f.completePut(tc.id)
			require.NoError(t, f.client.Delete(t.Context(), f.owner()))
			if tc.fail {
				owner := f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
					return owner.Status.Coordinator.Phase == coordinatorDeleteRunning
				})
				first := owner.Status.Operation.ResumeToken
				f.deployments.CompleteOperation(first, func(state *sdkclients.OperationState) {
					state.Err = errors.New("known terminal DELETE failure")
				})
				requireRetryDelay(t, DeleteRetryDelay, f.step().RequeueAfter)
				owner = f.owner()
				require.Equal(t, coordinatorRetryWaiting, owner.Status.Coordinator.Phase)
				require.NotNil(t, findOutput(owner, tc.id))
				require.Nil(t, owner.Status.Operation)
				require.Contains(t, owner.Finalizers, DeploymentTemplateFinalizer)
				f.expireRetry()
				owner = f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
					return owner.Status.Operation != nil
				})
				require.NotEqual(t, first, owner.Status.Operation.ResumeToken)
			}
			f.drainDeletion()
			if !tc.fail {
				require.Empty(t, f.deployments.DeletedResourceIDs(), "out-of-scope inventory must only be forgotten")
			}
		})
	}
}

func Test_DeploymentTemplateReconciler_KubernetesCleanupFailure(t *testing.T) {
	t.Parallel()
	for _, forbidden := range []bool{false, true} {
		t.Run(map[bool]string{false: "uncertain outcome", true: "authorization failure"}[forbidden], func(t *testing.T) {
			t.Parallel()
			f := newTemplateReconcileFixture(t)
			id := "/planes/kubernetes/local/namespaces/test/providers/core/ConfigMap/output"
			output := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "output", Namespace: "test"}}
			require.NoError(t, f.client.Create(t.Context(), output))
			f.runningPut()
			f.completePut(id)
			require.NoError(t, f.client.Delete(t.Context(), f.owner()))
			deletes := 0
			deny := true
			f.client = interceptor.NewClient(f.client, interceptor.Funcs{
				Delete: func(ctx context.Context, c k8sclient.WithWatch, obj k8sclient.Object, opts ...k8sclient.DeleteOption) error {
					if obj.GetObjectKind().GroupVersionKind().Kind == "ConfigMap" {
						deletes++
						if deny {
							if forbidden {
								return apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New("denied"))
							}
							return errors.New("connection lost after sending DELETE")
						}
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			owner := f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
				return owner.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseFailed
			})
			require.NotNil(t, findOutput(owner, id))
			require.Contains(t, owner.Finalizers, DeploymentTemplateFinalizer)
			require.Nil(t, owner.Status.Operation)
			require.NoError(t, f.client.Get(t.Context(), k8sclient.ObjectKeyFromObject(output), output))
			if forbidden {
				require.Equal(t, coordinatorRetryWaiting, owner.Status.Coordinator.Phase)
				f.expireRetry()
				deny = false
				f.drainDeletion()
			} else {
				require.Equal(t, coordinatorBlocked, owner.Status.Coordinator.Phase)
				deny = false
				for range 4 {
					f.step()
				}
				require.Equal(t, 1, deletes, "an ambiguous DELETE must never be replayed automatically")
				require.NotNil(t, findOutput(f.owner(), id))
			}
			require.Empty(t, f.deployments.DeletedResourceIDs())
		})
	}
}

func Test_DeploymentTemplateReconciler_AdoptsLegacyPut(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	first := f.runningPut()
	token := first.Status.Operation.ResumeToken
	first.Status.Coordinator = nil
	require.NoError(t, f.client.Status().Update(t.Context(), first))
	f.step()
	owner := f.owner()
	require.Equal(t, coordinatorPutRunning, owner.Status.Coordinator.Phase)
	require.Equal(t, token, owner.Status.Operation.ResumeToken)
	require.Empty(t, owner.Status.Coordinator.SubmittedHash, "legacy operations have no trustworthy submitted hash")
	f.completePut()
	require.Empty(t, f.owner().Status.StatusHash)
	next := f.runningPut()
	require.NotEqual(t, token, next.Status.Operation.ResumeToken, "unknown legacy spec must be repaired once, not accepted as current")
	f.completePut()
	f.ready()
	for range 4 {
		f.step()
		require.Nil(t, f.owner().Status.Operation, "the repair PUT must not loop")
		require.True(t, isUpToDate(f.owner()))
	}
}

func Test_DeploymentTemplateReconciler_UpdateUnblocksDependencyCleanup(t *testing.T) {
	t.Parallel()
	for _, readdEnvironment := range []bool{false, true} {
		t.Run(map[bool]string{false: "remove leaf", true: "reintroduce dependency"}[readdEnvironment], func(t *testing.T) {
			t.Parallel()
			f := newTemplateReconcileFixture(t)
			envID := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/environments/environment"
			containerID := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/container"
			f.runningPut()
			f.completePut(envID, containerID)
			f.ready()
			f.changeTemplate(`{"resources":[]}`)
			f.runningPut()
			f.completePut(containerID)
			for range 4 {
				f.step()
			}
			owner := f.owner()
			require.Equal(t, outputPendingDelete, findOutput(owner, envID).State)
			require.Nil(t, owner.Status.Operation)
			require.Empty(t, f.deployments.DeletedResourceIDs())
			f.changeTemplate(`{"resources":{}}`)
			f.runningPut()
			if readdEnvironment {
				f.completePut(envID, containerID)
				f.ready()
				for range 5 {
					f.step()
					require.Nil(t, f.owner().Status.Operation, "reintroduced dependency must not start a PUT loop")
					require.True(t, isUpToDate(f.owner()))
					require.Equal(t, outputCurrent, findOutput(f.owner(), envID).State)
				}
				require.Empty(t, f.deployments.DeletedResourceIDs())
				require.NoError(t, f.client.Delete(t.Context(), f.owner()))
				f.drainDeletion()
			} else {
				f.completePut()
				for range 20 {
					owner = f.owner()
					if owner.Status.Operation != nil {
						if owner.Status.Coordinator.ResourceID == envID {
							require.Nil(t, findOutput(owner, containerID), "leaf cleanup must complete before dependency deletion")
						}
						f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, nil)
					}
					if owner.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady {
						break
					}
					f.step()
				}
				require.Empty(t, f.ready().Status.Coordinator.Outputs)
			}
			require.ElementsMatch(t, []string{containerID, envID}, f.deployments.DeletedResourceIDs())
		})
	}
}

func Test_DeploymentTemplateReconciler_DependencyCleanupBarrier(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	id := "/planes/radius/local/resourceGroups/test/providers/Applications.Core/containers/container"
	f.runningPut()
	f.completePut(id)
	f.ready()
	f.changeTemplate(`{"resources":[]}`)
	f.runningPut()
	f.completePut()
	first := f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
		return owner.Status.Coordinator.Phase == coordinatorDeleteRunning
	}).Status.Operation
	f.changeTemplate(`{"resources":{}}`)
	for range 4 {
		f.step()
		require.Equal(t, first, f.owner().Status.Operation, "spec updates must never overlap an outstanding DELETE")
		require.Equal(t, coordinatorDeleteRunning, f.owner().Status.Coordinator.Phase)
	}
	f.deployments.CompleteOperation(first.ResumeToken, nil)
	second := f.runningPut().Status.Operation
	require.EqualValues(t, radappiov1alpha3.OperationKindPut, second.OperationKind)
	require.NotEqual(t, first.ResumeToken, second.ResumeToken)
}

func Test_DeploymentTemplateReconciler_SelfContainingNamespaceCleanup(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	ns := &corev1.Namespace{}
	require.NoError(t, f.client.Get(t.Context(), types.NamespacedName{Name: "test"}, ns))
	ns.Finalizers = []string{"example.com/hold"}
	require.NoError(t, f.client.Update(t.Context(), ns))
	f.runningPut()
	id := "/planes/kubernetes/local/providers/core/Namespace/test"
	f.completePut(id)
	f.ready()
	require.NoError(t, f.client.Delete(t.Context(), f.owner()))
	f.drainDeletion()
	require.NoError(t, f.client.Get(t.Context(), types.NamespacedName{Name: "test"}, ns))
	require.NotNil(t, ns.DeletionTimestamp, "template must not wait for its own namespace content deletion")
	require.Empty(t, f.deployments.DeletedResourceIDs())
}

func Test_DeploymentTemplateReconciler_DeployingGenerationAndDisplayLabels(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	containerID := "/planes/radius/local/resourceGroups/test/providers/Radius.Compute/containers/vote"
	f.runningPut()
	f.completePut(containerID)
	f.ready()

	child := f.tracker(containerID)
	drReconciler := &DeploymentResourceReconciler{
		Client:        f.client,
		APIReader:     f.reader,
		Scheme:        f.scheme,
		EventRecorder: record.NewFakeRecorder(10),
	}
	_, err := drReconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: k8sclient.ObjectKeyFromObject(child)})
	require.NoError(t, err)

	child = f.tracker(containerID)
	require.Equal(t, map[string]string{
		DeploymentResourceTypeLabel:   "Radius.Compute.containers",
		DeploymentResourcePhraseLabel: "Ready",
	}, child.Labels)

	// Start deploying a new generation: owned DeploymentResource must get deploying-generation annotation
	// and its display label must transition to Updating.
	f.changeTemplate(`{"resources":[]}`)
	f.runningPut()
	child = f.tracker(containerID)
	require.Equal(t, "2", child.Annotations[DeploymentResourceDeployingAnnotation])

	_, err = drReconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: k8sclient.ObjectKeyFromObject(child)})
	require.NoError(t, err)
	child = f.tracker(containerID)
	require.Equal(t, "Updating", child.Labels[DeploymentResourcePhraseLabel])

	// Completing the deployment clears deploying-generation and restores Ready label.
	f.completePut(containerID)
	f.ready()
	child = f.tracker(containerID)
	_, hasDeploying := child.Annotations[DeploymentResourceDeployingAnnotation]
	require.False(t, hasDeploying)

	_, err = drReconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: k8sclient.ObjectKeyFromObject(child)})
	require.NoError(t, err)
	child = f.tracker(containerID)
	require.Equal(t, "Ready", child.Labels[DeploymentResourcePhraseLabel])

	// Failing a deployment also clears deploying-generation; when radapp.io/source-revision
	// is set on the DeploymentTemplate, deploying-generation carries that commit hash.
	owner := f.owner()
	owner.Annotations = map[string]string{
		DeploymentTemplateSourceRevisionAnnotation: "deadbeef1234",
	}
	owner.Spec.Template = `{"resources":{"broken":{}}}`
	owner.Generation++
	require.NoError(t, f.client.Update(t.Context(), owner))

	owner = f.runningPut()
	child = f.tracker(containerID)
	require.Equal(t, "deadbeef1234", child.Annotations[DeploymentResourceDeployingAnnotation])

	f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, func(state *sdkclients.OperationState) {
		state.Err = errors.New("recipe execution failed")
	})
	f.step()
	child = f.tracker(containerID)
	_, hasDeploying = child.Annotations[DeploymentResourceDeployingAnnotation]
	require.False(t, hasDeploying, "failed deployment must clear deploying-generation annotation")
}

func Test_DeploymentTemplateReconciler_RadiusCoreOutputResources(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	const prefix = "/planes/radius/local/resourceGroups/test/providers/"
	packID := prefix + "Radius.Core/recipePacks/pack"
	voteID := prefix + "Radius.Compute/containers/vote"
	envID := prefix + "Radius.Core/environments/env"
	appID := prefix + "Radius.Core/applications/app"

	f.runningPut()
	f.completePut(packID, voteID, envID, appID)
	owner := f.ready()
	require.ElementsMatch(t, []string{packID, voteID, envID, appID}, owner.Status.OutputResources)

	children := &radappiov1alpha3.DeploymentResourceList{}
	require.NoError(t, f.client.List(t.Context(), children, k8sclient.InNamespace(f.key.Namespace)))
	var tracked []string
	for _, child := range children.Items {
		tracked = append(tracked, child.Spec.Id)
	}
	require.ElementsMatch(t, []string{packID, voteID, envID}, tracked, "every output except Radius.Core/applications should get a DeploymentResource CR")

	// A template update that omits Radius.Core/* outputs while keeping leaf workload voteID marks the
	// omitted Core outputs PendingDelete (ReadyPendingCleanup) and waits while the dependent leaf
	// workload remains Current. Reintroducing them restores Current without deleting them.
	f.changeTemplate(`{"resources":["vote-only"]}`)
	f.runningPut()
	f.completePut(voteID)
	owner = f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
		return owner.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReadyPendingCleanup
	})
	require.Equal(t, []string{voteID}, owner.Status.OutputResources)
	require.Empty(t, f.deployments.DeletedResourceIDs(), "Core outputs must wait while a dependent leaf output remains Current")

	f.changeTemplate(`{"resources":["all-restored"]}`)
	f.runningPut()
	f.completePut(packID, voteID, envID, appID)
	owner = f.ready()
	require.ElementsMatch(t, []string{packID, voteID, envID, appID}, owner.Status.OutputResources)

	// When a template update omits both leaf and Radius.Core/* outputs, the coordinator deletes
	// tracked workload resources first, then Radius.Core/applications -> Radius.Core/environments
	// -> Radius.Core/recipePacks, empties inventory, and reports Ready.
	f.changeTemplate(`{"resources":[]}`)
	f.runningPut()
	f.completePut()
	var deleteOrder []string
	for range 60 {
		current := f.owner()
		if current.Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady && len(current.Status.Coordinator.Outputs) == 0 {
			break
		}
		if current.Status.Operation != nil {
			require.EqualValues(t, radappiov1alpha3.OperationKindDelete, current.Status.Operation.OperationKind)
			deleteOrder = append(deleteOrder, current.Status.Coordinator.ResourceID)
			f.deployments.CompleteOperation(current.Status.Operation.ResumeToken, nil)
		}
		f.step()
	}
	owner = f.owner()
	require.Equal(t, radappiov1alpha3.DeploymentTemplatePhraseReady, owner.Status.Phrase)
	require.Empty(t, owner.Status.Coordinator.Outputs)
	require.Equal(t, []string{voteID, appID, envID, packID}, deleteOrder)
}

func Test_DeploymentTemplateReconciler_DeletedEnvironmentTrackerWaitsForCurrentApplication(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	const prefix = "/planes/radius/local/resourceGroups/test/providers/"
	envID := prefix + "Radius.Core/environments/env"
	appID := prefix + "Radius.Core/applications/app"

	f.runningPut()
	f.completePut(envID, appID)
	f.ready()

	// Deleting only the environment's tracker must not delete the environment while the
	// application that depends on it is still current; the next deployment restores it.
	require.NoError(t, f.client.Delete(t.Context(), f.tracker(envID)))
	f.runningPut()
	require.Empty(t, f.deployments.DeletedResourceIDs(), "environment must not be deleted before its current application")
	f.completePut(envID, appID)
	owner := f.ready()
	require.Equal(t, outputCurrent, findOutput(owner, envID).State)
	require.Nil(t, f.tracker(envID).DeletionTimestamp)
	require.Empty(t, f.deployments.DeletedResourceIDs())
}

func Test_DeploymentTemplateReconciler_DeletedPartialEnvironmentTrackerWaitsForCurrentApplication(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	const prefix = "/planes/radius/local/resourceGroups/test/providers/"
	envID := prefix + "Radius.Core/environments/env"
	appID := prefix + "Radius.Core/applications/app"
	failPut := func(ids ...string) {
		t.Helper()
		f.deployments.CompleteOperation(f.runningPut().Status.Operation.ResumeToken, func(state *sdkclients.OperationState) {
			state.Err = errors.New("known terminal PUT failure")
			response := state.Value.(sdkclients.ClientCreateOrUpdateResponse)
			response.Properties.OutputResources = nil
			for _, id := range ids {
				response.Properties.OutputResources = append(response.Properties.OutputResources, &armdeployments.ResourceReference{ID: new(id)})
			}
			state.Value = response
		})
		f.until(func(owner *radappiov1alpha3.DeploymentTemplate) bool {
			return owner.Status.Coordinator.Phase == coordinatorRetryWaiting
		})
		f.expireRetry()
	}

	// The failed PUT's partial outputs are Current but never enter status.outputResources.
	failPut(envID, appID)
	require.Empty(t, f.owner().Status.OutputResources)

	// Deleting the environment's tracker during a retry that also fails must not delete the
	// environment while the application that depends on it is still current.
	f.runningPut()
	require.NoError(t, f.client.Delete(t.Context(), f.tracker(envID)))
	failPut(envID, appID)
	f.runningPut()
	require.Empty(t, f.deployments.DeletedResourceIDs(), "environment must not be deleted before its current application")
	f.completePut(envID, appID)
	owner := f.ready()
	require.Equal(t, outputCurrent, findOutput(owner, envID).State)
	require.Nil(t, f.tracker(envID).DeletionTimestamp)
	require.Empty(t, f.deployments.DeletedResourceIDs())
}

func Test_DeploymentTemplateReconciler_RetriesClearingDeployingAnnotationOnFailure(t *testing.T) {
	t.Parallel()

	t.Run("retries after completePut patch failure", func(t *testing.T) {
		t.Parallel()
		f := newTemplateReconcileFixture(t)
		containerID := "/planes/radius/local/resourceGroups/test/providers/Radius.Compute/containers/vote"

		f.runningPut()
		f.completePut(containerID)
		f.ready()

		f.changeTemplate(`{"resources":["v2"]}`)
		owner := f.runningPut()
		child := f.tracker(containerID)
		require.Equal(t, "2", child.Annotations[DeploymentResourceDeployingAnnotation])

		f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, func(state *sdkclients.OperationState) {
			state.Value = sdkclients.ClientCreateOrUpdateResponse{
				Properties: &armdeployments.DeploymentPropertiesExtended{
					OutputResources: []*armdeployments.ResourceReference{{ID: new(containerID)}},
				},
			}
		})

		failPatch := true
		wrappedClient := interceptor.NewClient(f.client, interceptor.Funcs{
			Patch: func(ctx context.Context, c k8sclient.WithWatch, obj k8sclient.Object, patch k8sclient.Patch, opts ...k8sclient.PatchOption) error {
				if _, isDR := obj.(*radappiov1alpha3.DeploymentResource); isDR && failPatch {
					return errors.New("transient apiserver conflict clearing deploying annotation")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		r := &DeploymentTemplateReconciler{
			Client:                    wrappedClient,
			APIReader:                 f.reader,
			Scheme:                    f.scheme,
			Radius:                    NewMockRadiusClient(),
			ResourceDeploymentsClient: f.deployments,
			EventRecorder:             record.NewFakeRecorder(20),
		}

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: f.key})
		require.ErrorContains(t, err, "transient apiserver conflict")
		// Coordinator phase is already durably saved as Idle, while child still has deploying-generation.
		require.Equal(t, coordinatorIdle, f.owner().Status.Coordinator.Phase)
		require.Equal(t, "2", f.tracker(containerID).Annotations[DeploymentResourceDeployingAnnotation])

		// Subsequent reconcile retries clearing deploying-generation and succeeds.
		failPatch = false
		_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: f.key})
		require.NoError(t, err)
		_, hasDeploying := f.tracker(containerID).Annotations[DeploymentResourceDeployingAnnotation]
		require.False(t, hasDeploying)
	})

	t.Run("retries after terminal failure and blocked transitions", func(t *testing.T) {
		t.Parallel()
		f := newTemplateReconcileFixture(t)
		containerID := "/planes/radius/local/resourceGroups/test/providers/Radius.Compute/containers/vote"

		f.runningPut()
		f.completePut(containerID)
		f.ready()

		// Start a second PUT so Phase is PutRunning and child has deploying-generation=2,
		// then fail the operation so pollPut transitions to PutInventoryPending -> RetryWaiting.
		f.changeTemplate(`{"resources":["broken"]}`)
		owner := f.runningPut()
		require.Equal(t, "2", f.tracker(containerID).Annotations[DeploymentResourceDeployingAnnotation])

		f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, func(state *sdkclients.OperationState) {
			state.Err = errors.New("recipe execution failed")
			state.Value = sdkclients.ClientCreateOrUpdateResponse{
				Properties: &armdeployments.DeploymentPropertiesExtended{
					OutputResources: []*armdeployments.ResourceReference{},
				},
			}
		})

		failPatch := true
		wrappedClient := interceptor.NewClient(f.client, interceptor.Funcs{
			Patch: func(ctx context.Context, c k8sclient.WithWatch, obj k8sclient.Object, patch k8sclient.Patch, opts ...k8sclient.PatchOption) error {
				if _, isDR := obj.(*radappiov1alpha3.DeploymentResource); isDR && failPatch {
					return errors.New("transient apiserver conflict on failure cleanup")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		r := &DeploymentTemplateReconciler{
			Client:                    wrappedClient,
			APIReader:                 f.reader,
			Scheme:                    f.scheme,
			Radius:                    NewMockRadiusClient(),
			ResourceDeploymentsClient: f.deployments,
			EventRecorder:             record.NewFakeRecorder(20),
		}

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: f.key})
		require.ErrorContains(t, err, "transient apiserver conflict on failure cleanup")
		require.Equal(t, coordinatorPutInventoryPending, f.owner().Status.Coordinator.Phase)
		require.Equal(t, "2", f.tracker(containerID).Annotations[DeploymentResourceDeployingAnnotation])

		// Next reconcile retries clearing deploying-generation and advances to RetryWaiting.
		failPatch = false
		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: f.key})
		require.NoError(t, err)
		require.Positive(t, res.RequeueAfter)
		require.Equal(t, coordinatorRetryWaiting, f.owner().Status.Coordinator.Phase)
		_, hasDeploying := f.tracker(containerID).Annotations[DeploymentResourceDeployingAnnotation]
		require.False(t, hasDeploying)
	})
}

func Test_DeploymentTemplateReconciler_FailureStatusAndWarningEvents(t *testing.T) {
	t.Parallel()
	f := newTemplateReconcileFixture(t)
	recorder := record.NewFakeRecorder(20)
	owner := f.runningPut()

	rawARMError := "PUT https://ucp.radius/deployments\n--------------------------------------------------------------------------------\nRESPONSE 400: 400 Bad Request\n--------------------------------------------------------------------------------\n" +
		`{"error":{"code":"DeploymentFailed","message":"At least one resource deployment operation failed.","details":[{"code":"RecipeError","message":"failed to deploy PostgreSQL recipe"}]}}` +
		"\n--------------------------------------------------------------------------------"
	f.deployments.CompleteOperation(owner.Status.Operation.ResumeToken, func(state *sdkclients.OperationState) {
		state.Err = errors.New(rawARMError)
	})

	r := &DeploymentTemplateReconciler{
		Client:                    f.client,
		APIReader:                 f.reader,
		Scheme:                    f.scheme,
		Radius:                    NewMockRadiusClient(),
		ResourceDeploymentsClient: f.deployments,
		EventRecorder:             recorder,
	}
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: f.key})
	require.NoError(t, err)

	owner = f.owner()
	expectedMsg := "DeploymentFailed: At least one resource deployment operation failed. (RecipeError: failed to deploy PostgreSQL recipe)"
	require.Equal(t, radappiov1alpha3.DeploymentTemplatePhraseFailed, owner.Status.Phrase)
	require.Equal(t, expectedMsg, owner.Status.Coordinator.Message)

	select {
	case ev := <-recorder.Events:
		require.Contains(t, ev, "Warning ResourceError "+expectedMsg)
	default:
		t.Fatal("expected Warning ResourceError event on DeploymentTemplate when deployment fails before output resources exist")
	}
}

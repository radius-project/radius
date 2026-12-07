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
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments/v3"
	radapp "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/hashutil"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func referenceDeployment(t *testing.T) *radapp.DeploymentTemplate {
	t.Helper()
	provider, err := sdkclients.GenerateProviderConfig("default", "", "").String()
	require.NoError(t, err)
	return &radapp.DeploymentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "app", UID: "deployment-uid", Generation: 1, Finalizers: []string{DeploymentTemplateFinalizer}},
		Status:     radapp.DeploymentTemplateStatus{Coordinator: &radapp.DeploymentCoordinatorStatus{Phase: coordinatorIdle}},
		Spec: radapp.DeploymentTemplateSpec{
			Template:   `{"parameters":{"password":{"type":"secureString"},"application":{"type":"string"}},"resources":[]}`,
			Parameters: map[string]string{"application": "orders"},
			ParameterReferences: map[string]radapp.ParameterReference{
				"password": {SecretKeyRef: radapp.SecretKeyReference{Name: "credentials", Key: "password"}},
			},
			ProviderConfig: provider,
		},
	}
}

func secretTestClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, radapp.AddToScheme(scheme))
	objects = append(objects, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app"}})
	return fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&radapp.DeploymentTemplate{}, &radapp.DeploymentResource{}).WithObjects(objects...).Build()
}

type countingReader struct {
	client.Reader
	secrets int
	fail    bool
}

func (r *countingReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if _, ok := object.(*corev1.Secret); ok {
		r.secrets++
		if r.fail {
			return errors.New("protected-api-error-resolved-secret-marker")
		}
	}
	return r.Reader.Get(ctx, key, object, options...)
}

func resolverForTest(reader client.Reader) *SecretInputResolver {
	return &SecretInputResolver{accountReader: reader, newReader: func(string) (client.Reader, error) { return reader, nil }}
}

func TestSecretInputsFreshReadsAndRevision(t *testing.T) {
	deployment := referenceDeployment(t)
	deployment.Spec.Template = `{"parameters":{"password":{"type":"secureString"},"other":{"type":"secureString"},"application":{"type":"string"}}}`
	deployment.Spec.ParameterReferences["other"] = radapp.ParameterReference{
		SecretKeyRef: radapp.SecretKeyReference{Name: "credentials", Key: "empty"},
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "app", UID: "original"},
		Data: map[string][]byte{"password": []byte(" \nresolved-secret-marker "), "empty": {}}}
	c := secretTestClient(t, secret, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: secretReaderAccount, Namespace: "app"}})
	reader := &countingReader{Reader: c}
	resolver := resolverForTest(reader)
	original := deployment.DeepCopy()
	values, revision, err := resolver.Resolve(t.Context(), deployment)
	require.NoError(t, err)
	require.Equal(t, " \nresolved-secret-marker ", values["password"]["value"])
	require.Equal(t, "", values["other"]["value"])
	require.Equal(t, 1, reader.secrets)
	require.Equal(t, original, deployment)

	values, sameRevision, err := resolver.Resolve(t.Context(), deployment)
	require.NoError(t, err)
	require.Equal(t, revision, sameRevision)
	require.Equal(t, 2, reader.secrets)
	require.Equal(t, "orders", values["application"]["value"])
	current := &corev1.Secret{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(secret), current))
	current.Data["password"] = []byte("rotated")
	require.NoError(t, c.Update(t.Context(), current))
	_, updatedRevision, err := resolver.Resolve(t.Context(), deployment)
	require.NoError(t, err)
	require.NotEqual(t, revision, updatedRevision)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(secret), current))
	current.Labels = map[string]string{"metadata": "only"}
	require.NoError(t, c.Update(t.Context(), current))
	_, metadataRevision, err := resolver.Resolve(t.Context(), deployment)
	require.NoError(t, err)
	require.NotEqual(t, updatedRevision, metadataRevision)
	reader.fail = true
	_, _, err = resolver.Resolve(t.Context(), deployment)
	require.ErrorContains(t, err, "SecretInputUnavailable")
	require.NotContains(t, err.Error(), "resolved-secret-marker")
}

func TestSecretInputsUnavailableAndInvalid(t *testing.T) {
	for _, test := range []struct {
		name    string
		account bool
		secret  bool
		data    map[string][]byte
	}{
		{"missing account", false, true, map[string][]byte{"password": []byte("resolved-secret-marker")}},
		{"missing Secret", true, false, nil},
		{"missing key", true, true, map[string][]byte{"other": []byte("resolved-secret-marker")}},
		{"invalid UTF8", true, true, map[string][]byte{"password": {0xff}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			objects := []client.Object{}
			if test.account {
				objects = append(objects, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: secretReaderAccount, Namespace: "app"}})
			}
			if test.secret {
				objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "app"}, Data: test.data})
			}
			reader := &countingReader{Reader: secretTestClient(t, objects...)}
			_, _, err := resolverForTest(reader).Resolve(t.Context(), referenceDeployment(t))
			require.Error(t, err)
			require.NotContains(t, err.Error(), "resolved-secret-marker")
			if !test.account {
				require.Zero(t, reader.secrets)
			}
		})
	}
}

type inputDeploymentClient struct {
	sdkclients.ResourceDeploymentsClient
	put func(context.Context, sdkclients.Deployment, string) error
	get func(string) (sdkclients.ClientCreateOrUpdateResponse, error)
}

func (c *inputDeploymentClient) CreateOrUpdate(ctx context.Context, deployment sdkclients.Deployment, id, version string) (sdkclients.Poller[sdkclients.ClientCreateOrUpdateResponse], error) {
	return nil, c.put(ctx, deployment, id)
}

func (c *inputDeploymentClient) Get(_ context.Context, id, version string) (sdkclients.ClientCreateOrUpdateResponse, error) {
	return c.get(id)
}

type failingStatusClient struct {
	client.Client
	updates int
	failAt  int
}

type recordingInputClient struct {
	*sdkclients.MockResourceDeploymentsClient
	token string
}

func (c *recordingInputClient) CreateOrUpdate(ctx context.Context, deployment sdkclients.Deployment, id, version string) (sdkclients.Poller[sdkclients.ClientCreateOrUpdateResponse], error) {
	poller, err := c.MockResourceDeploymentsClient.CreateOrUpdate(ctx, deployment, id, version)
	if err != nil {
		return nil, err
	}
	c.token, err = poller.ResumeToken()
	return poller, err
}

func TestSecretSharedClientRecoveryLifecycle(t *testing.T) {
	for _, terminal := range []armdeployments.ProvisioningState{armdeployments.ProvisioningStateSucceeded, armdeployments.ProvisioningStateFailed} {
		t.Run(string(terminal), func(t *testing.T) {
			deployment := referenceDeployment(t)
			c := secretTestClient(t, deployment,
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: secretReaderAccount, Namespace: "app"}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "app"}, Data: map[string][]byte{"password": []byte("resolved-secret-marker")}})
			engine := &recordingInputClient{MockResourceDeploymentsClient: sdkclients.NewMockResourceDeploymentsClient()}
			r := &DeploymentTemplateReconciler{
				Client: c, Scheme: c.Scheme(), Radius: NewMockRadiusClient(), EventRecorder: record.NewFakeRecorder(20),
				ResourceDeploymentsClient: engine, SecretInputs: resolverForTest(c),
			}
			coordinatorStep(t, r, deployment)
			require.Equal(t, coordinatorPutRunning, deployment.Status.Coordinator.Phase)
			require.Empty(t, deployment.Status.Operation.ResumeToken)
			attempted := deployment.Status.AttemptedInputRevision
			response, err := engine.Get(t.Context(), deployment.Status.Operation.DeploymentID, sdkclients.DeploymentsClientAPIVersion)
			require.NoError(t, err)
			require.Equal(t, armdeployments.ProvisioningStateRunning, *response.Properties.ProvisioningState)
			coordinatorStep(t, r, deployment)
			require.Equal(t, coordinatorPutRunning, deployment.Status.Coordinator.Phase)
			id := "/planes/radius/local/resourceGroups/default/providers/Applications.Core/containers/output"
			engine.CompleteOperation(engine.token, func(state *sdkclients.OperationState) {
				response := state.Value.(sdkclients.ClientCreateOrUpdateResponse)
				response.Properties.OutputResources = []*armdeployments.ResourceReference{{ID: &id}}
				state.Value = response
				if terminal == armdeployments.ProvisioningStateFailed {
					state.Err = errors.New("restricted engine failure")
				}
			})
			response, err = engine.Get(t.Context(), deployment.Status.Operation.DeploymentID, sdkclients.DeploymentsClientAPIVersion)
			require.NoError(t, err)
			require.Equal(t, terminal, *response.Properties.ProvisioningState)
			coordinatorStep(t, r, deployment)
			if terminal == armdeployments.ProvisioningStateSucceeded {
				require.Equal(t, attempted, deployment.Status.AppliedInputRevision)
				require.Equal(t, coordinatorIdle, deployment.Status.Coordinator.Phase)
			} else {
				require.Equal(t, coordinatorPutInventoryPending, deployment.Status.Coordinator.Phase)
				coordinatorStep(t, r, deployment)
				require.Equal(t, coordinatorRetryWaiting, deployment.Status.Coordinator.Phase)
				require.Empty(t, deployment.Status.AppliedInputRevision)
			}
			require.Equal(t, []radapp.DeploymentOutputStatus{{ID: id, State: outputCurrent}}, deployment.Status.Coordinator.Outputs)
			if terminal == armdeployments.ProvisioningStateSucceeded {
				current := deployment.Status.StatusHash
				data, err := json.Marshal(deployment.Spec)
				require.NoError(t, err)
				deployment.Status.StatusHash = hashutil.LegacyHex(data)
				require.NoError(t, c.Status().Update(t.Context(), deployment))
				coordinatorStep(t, r, deployment)
				require.Equal(t, current, deployment.Status.StatusHash)
				require.Equal(t, attempted, deployment.Status.AppliedInputRevision)
				require.Equal(t, coordinatorIdle, deployment.Status.Coordinator.Phase)
				require.Nil(t, deployment.Status.Operation, "hash migration must not redeploy unchanged Secret inputs")
			}
		})
	}
}

func (c *failingStatusClient) Status() client.SubResourceWriter {
	return &failingStatusWriter{SubResourceWriter: c.Client.Status(), owner: c}
}

type failingStatusWriter struct {
	client.SubResourceWriter
	owner *failingStatusClient
}

func (w *failingStatusWriter) Update(ctx context.Context, object client.Object, options ...client.SubResourceUpdateOption) error {
	w.owner.updates++
	if w.owner.updates == w.owner.failAt {
		return errors.New("injected status write failure")
	}
	return w.SubResourceWriter.Update(ctx, object, options...)
}

func TestSecretSubmissionRecoveryRotationAndRetry(t *testing.T) {
	deployment := referenceDeployment(t)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "app", UID: "first"},
		Data: map[string][]byte{"password": []byte("resolved-secret-marker")}}
	base := secretTestClient(t, deployment, secret, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: secretReaderAccount, Namespace: "app"}})
	// The first status write saves intent; the second (after PUT) loses the acknowledgement.
	c := &failingStatusClient{Client: base, failAt: 2}
	puts := 0
	state := armdeployments.ProvisioningStateRunning
	var submittedID string
	engine := &inputDeploymentClient{
		put: func(ctx context.Context, request sdkclients.Deployment, id string) error {
			puts++
			submittedID = id
			stored := &radapp.DeploymentTemplate{}
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(deployment), stored))
			require.Equal(t, coordinatorPutDispatching, stored.Status.Coordinator.Phase)
			require.Equal(t, id, stored.Status.Coordinator.ResourceID)
			require.NotEmpty(t, stored.Status.AttemptedInputRevision)
			if puts == 1 {
				require.Empty(t, stored.Status.AppliedInputRevision)
			}
			require.Equal(t, "resolved-secret-marker", request.Properties.Parameters.(map[string]map[string]string)["password"]["value"])
			return nil
		},
		get: func(id string) (sdkclients.ClientCreateOrUpdateResponse, error) {
			require.Equal(t, submittedID, id)
			return sdkclients.ClientCreateOrUpdateResponse{DeploymentExtended: armdeployments.DeploymentExtended{
				Properties: &armdeployments.DeploymentPropertiesExtended{ProvisioningState: &state, OutputResources: []*armdeployments.ResourceReference{}},
			}}, nil
		},
	}
	reconciler := &DeploymentTemplateReconciler{
		Client: c, Scheme: base.Scheme(), EventRecorder: record.NewFakeRecorder(50), Radius: NewMockRadiusClient(),
		ResourceDeploymentsClient: engine, SecretInputs: resolverForTest(base),
	}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: deployment.Name, Namespace: deployment.Namespace}}
	_, err := reconciler.Reconcile(t.Context(), request)
	require.ErrorContains(t, err, "status write failure")
	require.Equal(t, 1, puts)
	stored := &radapp.DeploymentTemplate{}
	require.NoError(t, base.Get(t.Context(), request.NamespacedName, stored))
	attempted := stored.Status.AttemptedInputRevision
	require.Equal(t, coordinatorPutDispatching, stored.Status.Coordinator.Phase)
	// A restarted reconciler recovers the deployment through GET without a new PUT.
	result, err := reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.NotZero(t, result.RequeueAfter)
	require.Equal(t, 1, puts)
	require.NoError(t, base.Get(t.Context(), request.NamespacedName, stored))
	require.Empty(t, stored.Status.PendingSubmission)
	require.Empty(t, stored.Status.Operation.ResumeToken)
	require.Equal(t, submittedID, stored.Status.Operation.DeploymentID)
	require.Empty(t, stored.Status.AppliedInputRevision)

	state = armdeployments.ProvisioningStateSucceeded
	result, err = reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.NotZero(t, result.RequeueAfter)
	require.Equal(t, 1, puts)
	require.NoError(t, base.Get(t.Context(), request.NamespacedName, stored))
	require.Equal(t, attempted, stored.Status.AppliedInputRevision)
	coordinatorStep(t, reconciler, stored)
	require.Equal(t, radapp.DeploymentTemplatePhraseReady, stored.Status.Phrase)
	serialized, err := json.Marshal(stored)
	require.NoError(t, err)
	require.NotContains(t, string(serialized), "resolved-secret-marker")
	// A rotation with unchanged spec starts a new attempt; the applied revision stays old.
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(secret), secret))
	secret.Labels = map[string]string{"rotation": "metadata-only"}
	require.NoError(t, base.Update(t.Context(), secret))
	_, err = reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 2, puts)
	require.NoError(t, base.Get(t.Context(), request.NamespacedName, stored))
	require.NotEqual(t, attempted, stored.Status.AttemptedInputRevision)
	require.Equal(t, attempted, stored.Status.AppliedInputRevision)
	// A failed deployment must retry even when the previous successful spec hash matches.
	state = armdeployments.ProvisioningStateFailed
	coordinatorStep(t, reconciler, stored)
	require.Equal(t, coordinatorPutInventoryPending, stored.Status.Coordinator.Phase)
	coordinatorStep(t, reconciler, stored)
	require.Equal(t, coordinatorRetryWaiting, stored.Status.Coordinator.Phase)
	stored.Status.Coordinator.RetryAfter = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	require.NoError(t, base.Status().Update(t.Context(), stored))
	coordinatorStep(t, reconciler, stored)
	require.Equal(t, 3, puts)
	require.NoError(t, base.Get(t.Context(), request.NamespacedName, stored))
	require.Equal(t, attempted, stored.Status.AppliedInputRevision)
}

func TestSecretSubmissionUncertainFailsClosed(t *testing.T) {
	deployment := referenceDeployment(t)
	c := secretTestClient(t, deployment,
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: secretReaderAccount, Namespace: "app"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "app"},
			Data: map[string][]byte{"password": []byte("resolved-secret-marker")}})
	events := record.NewFakeRecorder(20)
	puts := 0
	engine := &inputDeploymentClient{
		put: func(context.Context, sdkclients.Deployment, string) error {
			puts++
			return errors.New("HTTP response echoes resolved-secret-marker")
		},
		get: func(string) (sdkclients.ClientCreateOrUpdateResponse, error) {
			return sdkclients.ClientCreateOrUpdateResponse{}, errors.New("lookup echoes resolved-secret-marker")
		},
	}
	r := &DeploymentTemplateReconciler{
		Client: c, Scheme: c.Scheme(), Radius: NewMockRadiusClient(), EventRecorder: events,
		SecretInputs: resolverForTest(c), ResourceDeploymentsClient: engine,
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)}
	for range 3 {
		_, err := r.Reconcile(t.Context(), request)
		require.NoError(t, err)
	}
	require.Equal(t, 1, puts)
	stored := &radapp.DeploymentTemplate{}
	require.NoError(t, c.Get(t.Context(), request.NamespacedName, stored))
	require.Equal(t, coordinatorPutRunning, stored.Status.Coordinator.Phase)
	require.NotEmpty(t, stored.Status.Operation.DeploymentID)
	require.Empty(t, stored.Status.AppliedInputRevision)
	data, err := json.Marshal(stored)
	require.NoError(t, err)
	require.NotContains(t, string(data), "resolved-secret-marker")
	for len(events.Events) > 0 {
		require.NotContains(t, <-events.Events, "resolved-secret-marker")
	}
}

func TestSecretMissingSubmissionRecovery(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		for _, outcome := range []string{"retry", "delete", "transient"} {
			t.Run(fmt.Sprintf("restarted=%t/%s", restarted, outcome), func(t *testing.T) {
				deployment := referenceDeployment(t)
				deployment.Status.AppliedInputRevision = "previous-success"
				if restarted {
					deployment.Status.Coordinator.Phase = coordinatorPutDispatching
					deployment.Status.Coordinator.ResourceID = "/deployment"
					deployment.Status.AttemptedInputRevision = "lost-attempt"
				}
				c := secretTestClient(t, deployment,
					&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: secretReaderAccount, Namespace: "app"}},
					&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "app"},
						Data: map[string][]byte{"password": []byte("resolved-secret-marker")}})
				puts := 0
				code := http.StatusNotFound
				if outcome == "transient" {
					code = http.StatusServiceUnavailable
				}
				events := record.NewFakeRecorder(20)
				r := &DeploymentTemplateReconciler{
					Client: c, Scheme: c.Scheme(), Radius: NewMockRadiusClient(), EventRecorder: events,
					SecretInputs: resolverForTest(c),
					ResourceDeploymentsClient: &inputDeploymentClient{
						put: func(context.Context, sdkclients.Deployment, string) error {
							puts++
							return errors.New("submission timeout resolved-secret-marker")
						},
						get: func(string) (sdkclients.ClientCreateOrUpdateResponse, error) {
							return sdkclients.ClientCreateOrUpdateResponse{}, &azcore.ResponseError{
								StatusCode: code, ErrorCode: "resolved-secret-marker",
							}
						},
					},
				}
				coordinatorStep(t, r, deployment)
				require.Equal(t, coordinatorPutRunning, deployment.Status.Coordinator.Phase)
				attempted := deployment.Status.AttemptedInputRevision
				priorPuts := puts
				coordinatorStep(t, r, deployment)
				require.Equal(t, "previous-success", deployment.Status.AppliedInputRevision)
				if outcome == "transient" {
					require.Equal(t, coordinatorPutRunning, deployment.Status.Coordinator.Phase)
					require.NotNil(t, deployment.Status.Operation)
				} else {
					require.Equal(t, coordinatorRetryWaiting, deployment.Status.Coordinator.Phase)
					require.Nil(t, deployment.Status.Operation)
					require.NotNil(t, deployment.Status.Coordinator.RetryAfter)
					data, err := json.Marshal(deployment.Status)
					require.NoError(t, err)
					require.NotContains(t, string(data), "resolved-secret-marker")
					deployment.Status.Coordinator.RetryAfter = &metav1.Time{Time: time.Now().Add(-time.Minute)}
					require.NoError(t, c.Status().Update(t.Context(), deployment))
					if outcome == "delete" {
						require.NoError(t, c.Delete(t.Context(), deployment))
						_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
						require.NoError(t, err)
						require.Error(t, c.Get(t.Context(), client.ObjectKeyFromObject(deployment), &radapp.DeploymentTemplate{}))
						require.Equal(t, priorPuts, puts)
					} else {
						coordinatorStep(t, r, deployment)
						require.Equal(t, priorPuts+1, puts)
						require.Equal(t, coordinatorPutRunning, deployment.Status.Coordinator.Phase)
						require.Equal(t, "previous-success", deployment.Status.AppliedInputRevision)
						if restarted {
							require.NotEqual(t, attempted, deployment.Status.AttemptedInputRevision)
						}
					}
				}
				for len(events.Events) > 0 {
					require.NotContains(t, <-events.Events, "resolved-secret-marker")
				}
			})
		}
	}
}

func TestPrunedReferencesFailBeforeDispatch(t *testing.T) {
	for _, parameterType := range []string{"secureString", "string"} {
		t.Run(parameterType, func(t *testing.T) {
			deployment := referenceDeployment(t)
			deployment.Spec.ParameterReferences = nil
			deployment.Spec.Template = fmt.Sprintf(`{"parameters":{"password":{"type":%q}}}`, parameterType)
			require.Empty(t, deployment.Status.AttemptedInputRevision)
			c := secretTestClient(t, deployment)
			r := &DeploymentTemplateReconciler{
				Client: c, EventRecorder: record.NewFakeRecorder(10),
				// No engine client is configured: any submission would panic.
			}
			coordinatorStep(t, r, deployment)
			require.Equal(t, coordinatorRetryWaiting, deployment.Status.Coordinator.Phase)
			require.Contains(t, deployment.Status.Coordinator.Message, `SecretInputInvalid: required parameter "password" is unbound`)
			require.Nil(t, deployment.Status.Operation)
			require.Empty(t, deployment.Status.Coordinator.ResourceID)
		})
	}
}

func TestSecretInputFailureDoesNotReusePreviousSuccess(t *testing.T) {
	deployment := referenceDeployment(t)
	deployment.Generation = 2
	deployment.Status.ObservedGeneration = 1
	hash, err := computeHash(deployment)
	require.NoError(t, err)
	deployment.Status.StatusHash = hash
	deployment.Status.Phrase = radapp.DeploymentTemplatePhraseReady
	deployment.Status.AppliedInputRevision = "previous-success"
	c := secretTestClient(t, deployment)
	r := &DeploymentTemplateReconciler{
		Client: c, Scheme: c.Scheme(), EventRecorder: record.NewFakeRecorder(20),
		SecretInputs: resolverForTest(c),
		// No engine client is configured: any submission would panic.
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)}
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)
	stored := &radapp.DeploymentTemplate{}
	require.NoError(t, c.Get(t.Context(), request.NamespacedName, stored))
	require.Equal(t, radapp.DeploymentTemplatePhraseFailed, stored.Status.Phrase)
	require.Equal(t, deployment.Generation, stored.Status.ObservedGeneration)
	require.Contains(t, stored.Status.Coordinator.Message, "SecretInputUnavailable")
	require.Equal(t, "previous-success", stored.Status.AppliedInputRevision)
	require.Nil(t, stored.Status.Operation)
}

func TestSecretFailureStillProjectsCommittedOutputs(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid=%t", invalid), func(t *testing.T) {
			deployment := referenceDeployment(t)
			id := "/planes/radius/local/resourceGroups/default/providers/Applications.Core/containers/output"
			deployment.Status.Coordinator.Outputs = []radapp.DeploymentOutputStatus{{ID: id, State: outputCurrent}}
			deployment.Status.OutputResources = []string{id}
			deployment.Status.StatusHash = "committed-spec"
			deployment.Status.AppliedInputRevision = "committed-inputs"
			if invalid {
				deployment.Spec.Template = `{"parameters":{"password":{"type":"string"},"application":{"type":"string"}}}`
			}
			c := secretTestClient(t, deployment)
			r := &DeploymentTemplateReconciler{
				Client: c, Scheme: c.Scheme(), EventRecorder: record.NewFakeRecorder(20),
				SecretInputs: resolverForTest(c),
				// No engine client is configured: committed outputs need no submission.
			}
			coordinatorStep(t, r, deployment)
			require.Equal(t, coordinatorRetryWaiting, deployment.Status.Coordinator.Phase)
			require.Equal(t, radapp.DeploymentTemplatePhraseFailed, deployment.Status.Phrase)
			require.Equal(t, "committed-inputs", deployment.Status.AppliedInputRevision)
			require.Equal(t, []radapp.DeploymentOutputStatus{{ID: id, State: outputCurrent}}, deployment.Status.Coordinator.Outputs)
			trackers := &radapp.DeploymentResourceList{}
			require.NoError(t, c.List(t.Context(), trackers))
			require.Len(t, trackers.Items, 1)
			require.Equal(t, id, trackers.Items[0].Spec.Id)
			require.Equal(t, id, trackers.Items[0].Status.ProvisionedResourceID)
			require.Equal(t, deployment.UID, trackers.Items[0].OwnerReferences[0].UID)
			deployment.Status.Coordinator.RetryAfter = &metav1.Time{Time: time.Now().Add(-time.Minute)}
			require.NoError(t, c.Status().Update(t.Context(), deployment))
			coordinatorStep(t, r, deployment)
			require.NoError(t, c.List(t.Context(), trackers))
			require.Len(t, trackers.Items, 1, "input retries must preserve the existing projection")
		})
	}
}

func TestSecretOperationOutputTrackingRetry(t *testing.T) {
	deployment := referenceDeployment(t)
	deployment.UID = "deployment-uid"
	deployment.Status.Operation = &radapp.ResourceOperation{OperationKind: radapp.OperationKindPut, DeploymentID: "/deployment"}
	deployment.Status.AttemptedInputRevision = "attempt"
	deployment.Status.Coordinator.Phase = coordinatorPutRunning
	deployment.Status.Coordinator.ResourceID = "/deployment"
	deployment.Status.ObservedGeneration = deployment.Generation
	base := secretTestClient(t, deployment)
	c := &failingStatusClient{Client: base, failAt: 1}
	state := armdeployments.ProvisioningStateSucceeded
	id := "/planes/radius/local/resourceGroups/default/providers/Applications.Core/applications/test"
	r := &DeploymentTemplateReconciler{
		Client: c, Scheme: base.Scheme(), EventRecorder: record.NewFakeRecorder(10),
		ResourceDeploymentsClient: &inputDeploymentClient{
			get: func(string) (sdkclients.ClientCreateOrUpdateResponse, error) {
				return sdkclients.ClientCreateOrUpdateResponse{DeploymentExtended: armdeployments.DeploymentExtended{
					Properties: &armdeployments.DeploymentPropertiesExtended{
						ProvisioningState: &state, OutputResources: []*armdeployments.ResourceReference{{ID: &id}},
					},
				}}, nil
			},
		},
	}
	// Output tracking succeeded, but saving the applied revision failed.
	_, err := r.pollPut(t.Context(), deployment)
	require.ErrorContains(t, err, "status write failure")
	require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(deployment), deployment))
	require.Empty(t, deployment.Status.AppliedInputRevision)
	_, err = r.pollPut(t.Context(), deployment)
	require.NoError(t, err)
	require.Equal(t, "attempt", deployment.Status.AppliedInputRevision)
	// Inventory is durable before trackers are projected, even if inputs are now unavailable.
	require.Len(t, deployment.Status.Coordinator.Outputs, 1)
	resources := &radapp.DeploymentResourceList{}
	require.NoError(t, base.List(t.Context(), resources))
	require.Empty(t, resources.Items)
}

func TestSecretCoordinatorAdoptsPendingSubmission(t *testing.T) {
	deployment := referenceDeployment(t)
	deployment.Status.Coordinator = nil
	deployment.Status.PendingSubmission = "/deployment"
	deployment.Status.AttemptedInputRevision = "attempt"
	c := secretTestClient(t, deployment)
	state := armdeployments.ProvisioningStateSucceeded
	r := &DeploymentTemplateReconciler{
		Client: c, EventRecorder: record.NewFakeRecorder(10),
		ResourceDeploymentsClient: &inputDeploymentClient{
			get: func(id string) (sdkclients.ClientCreateOrUpdateResponse, error) {
				require.Equal(t, "/deployment", id)
				return sdkclients.ClientCreateOrUpdateResponse{DeploymentExtended: armdeployments.DeploymentExtended{
					Properties: &armdeployments.DeploymentPropertiesExtended{ProvisioningState: &state, OutputResources: []*armdeployments.ResourceReference{}},
				}}, nil
			},
		},
	}
	coordinatorStep(t, r, deployment)
	require.Empty(t, deployment.Status.PendingSubmission)
	require.Equal(t, coordinatorPutRunning, deployment.Status.Coordinator.Phase)
	require.Equal(t, "/deployment", deployment.Status.Coordinator.ResourceID)
	require.Empty(t, deployment.Status.Operation.ResumeToken)
	coordinatorStep(t, r, deployment)
	require.Equal(t, "attempt", deployment.Status.AppliedInputRevision)
}

func TestSecretCoordinatorRetainsFailedInventory(t *testing.T) {
	deployment := referenceDeployment(t)
	deployment.Status.Coordinator.Phase = coordinatorPutRunning
	deployment.Status.Coordinator.ResourceID = "/deployment"
	deployment.Status.Operation = &radapp.ResourceOperation{OperationKind: radapp.OperationKindPut, DeploymentID: "/deployment"}
	deployment.Status.AttemptedInputRevision = "attempt"
	deployment.Status.AppliedInputRevision = "previous-success"
	c := secretTestClient(t, deployment)
	state := armdeployments.ProvisioningStateFailed
	var outputs []*armdeployments.ResourceReference
	events := record.NewFakeRecorder(10)
	r := &DeploymentTemplateReconciler{
		Client: c, EventRecorder: events,
		ResourceDeploymentsClient: &inputDeploymentClient{
			get: func(string) (sdkclients.ClientCreateOrUpdateResponse, error) {
				return sdkclients.ClientCreateOrUpdateResponse{DeploymentExtended: armdeployments.DeploymentExtended{
					Properties: &armdeployments.DeploymentPropertiesExtended{ProvisioningState: &state, OutputResources: outputs},
				}}, nil
			},
		},
	}
	coordinatorStep(t, r, deployment)
	require.Equal(t, coordinatorPutInventoryPending, deployment.Status.Coordinator.Phase)
	coordinatorStep(t, r, deployment)
	require.Equal(t, coordinatorPutInventoryPending, deployment.Status.Coordinator.Phase, "missing inventory cannot permit another submission")
	require.NotNil(t, deployment.Status.Operation)
	id := "/planes/radius/local/resourceGroups/default/providers/Applications.Core/containers/partial"
	outputs = []*armdeployments.ResourceReference{{ID: &id}}
	coordinatorStep(t, r, deployment)
	require.Equal(t, coordinatorRetryWaiting, deployment.Status.Coordinator.Phase)
	require.Equal(t, []radapp.DeploymentOutputStatus{{ID: id, State: outputCurrent}}, deployment.Status.Coordinator.Outputs)
	require.Equal(t, "previous-success", deployment.Status.AppliedInputRevision)
}

func TestSecretSuccessfulGetRequiresExplicitInventory(t *testing.T) {
	for _, inventory := range []string{"omitted", "null"} {
		for _, replacement := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replacement=%t", inventory, replacement), func(t *testing.T) {
				deployment := referenceDeployment(t)
				oldID := "/planes/radius/local/resourceGroups/default/providers/Applications.Core/containers/old"
				newID := "/planes/radius/local/resourceGroups/default/providers/Applications.Core/containers/new"
				deployment.Status.Coordinator.Phase = coordinatorPutRunning
				deployment.Status.Coordinator.ResourceID = "/deployment"
				deployment.Status.Coordinator.SubmittedHash = "new-spec"
				deployment.Status.Coordinator.Outputs = []radapp.DeploymentOutputStatus{{ID: oldID, State: outputCurrent}}
				deployment.Status.OutputResources = []string{oldID}
				deployment.Status.StatusHash = "previous-spec"
				deployment.Status.AppliedInputRevision = "previous-inputs"
				deployment.Status.AttemptedInputRevision = "new-inputs"
				deployment.Status.Operation = &radapp.ResourceOperation{OperationKind: radapp.OperationKindPut, DeploymentID: "/deployment"}
				c := secretTestClient(t, deployment)
				raw := `{"properties":{"provisioningState":"Succeeded"}}`
				if inventory == "null" {
					raw = `{"properties":{"provisioningState":"Succeeded","outputResources":null}}`
				}
				var response sdkclients.ClientCreateOrUpdateResponse
				require.NoError(t, json.Unmarshal([]byte(raw), &response))
				r := &DeploymentTemplateReconciler{
					Client: c, EventRecorder: record.NewFakeRecorder(10),
					ResourceDeploymentsClient: &inputDeploymentClient{
						get: func(string) (sdkclients.ClientCreateOrUpdateResponse, error) { return response, nil },
					},
				}
				for range 2 {
					coordinatorStep(t, r, deployment)
					require.Equal(t, coordinatorPutRunning, deployment.Status.Coordinator.Phase)
					require.NotNil(t, deployment.Status.Operation)
					require.Equal(t, "previous-spec", deployment.Status.StatusHash)
					require.Equal(t, "previous-inputs", deployment.Status.AppliedInputRevision)
					require.Equal(t, []string{oldID}, deployment.Status.OutputResources)
					require.Equal(t, []radapp.DeploymentOutputStatus{{ID: oldID, State: outputCurrent}}, deployment.Status.Coordinator.Outputs)
				}
				response.Properties.OutputResources = []*armdeployments.ResourceReference{}
				if replacement {
					response.Properties.OutputResources = append(response.Properties.OutputResources, &armdeployments.ResourceReference{ID: &newID})
				}
				coordinatorStep(t, r, deployment)
				require.Equal(t, coordinatorIdle, deployment.Status.Coordinator.Phase)
				require.Nil(t, deployment.Status.Operation)
				require.Equal(t, "new-inputs", deployment.Status.AppliedInputRevision)
				require.Equal(t, "new-spec", deployment.Status.StatusHash)
				require.Equal(t, outputPendingDelete, deployment.Status.Coordinator.Outputs[0].State)
				if replacement {
					require.Equal(t, []string{newID}, deployment.Status.OutputResources)
					require.Equal(t, radapp.DeploymentOutputStatus{ID: newID, State: outputCurrent}, deployment.Status.Coordinator.Outputs[1])
				} else {
					require.Empty(t, deployment.Status.OutputResources)
				}
			})
		}
	}
}

func TestSecretGetProgressAndSafeFailure(t *testing.T) {
	deployment := referenceDeployment(t)
	deployment.Status.Coordinator.Phase = coordinatorPutRunning
	deployment.Status.Coordinator.ResourceID = "/deployment"
	deployment.Status.AttemptedInputRevision = "attempt"
	deployment.Status.Operation = &radapp.ResourceOperation{OperationKind: radapp.OperationKindPut, DeploymentID: "/deployment"}
	child := &radapp.DeploymentResource{
		ObjectMeta: metav1.ObjectMeta{
			Name: "output", Namespace: deployment.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: radapp.GroupVersion.String(), Kind: "DeploymentTemplate",
				Name: deployment.Name, UID: deployment.UID, Controller: new(true),
			}},
		},
	}
	c := secretTestClient(t, deployment, child)
	state := armdeployments.ProvisioningStateRunning
	events := record.NewFakeRecorder(10)
	r := &DeploymentTemplateReconciler{
		Client: c, EventRecorder: events,
		ResourceDeploymentsClient: &inputDeploymentClient{
			get: func(string) (sdkclients.ClientCreateOrUpdateResponse, error) {
				return sdkclients.ClientCreateOrUpdateResponse{DeploymentExtended: armdeployments.DeploymentExtended{
					Properties: &armdeployments.DeploymentPropertiesExtended{ProvisioningState: &state},
				}}, nil
			},
		},
	}
	coordinatorStep(t, r, deployment)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(child), child))
	require.Equal(t, "1", child.Annotations[DeploymentResourceDeployingAnnotation])
	_, err := r.failedPutInventoryPending(t.Context(), deployment, errors.New("engine echoes resolved-secret-marker"))
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(child), child))
	require.NotContains(t, child.Annotations, DeploymentResourceDeployingAnnotation)
	require.NotContains(t, deployment.Status.Coordinator.Message, "resolved-secret-marker")
	require.Contains(t, deployment.Status.Coordinator.Message, "restricted engine diagnostics")
	for len(events.Events) > 0 {
		require.NotContains(t, <-events.Events, "resolved-secret-marker")
	}
}

func TestSecretRotationDuringOperationAndDeletion(t *testing.T) {
	deployment := referenceDeployment(t)
	deployment.Status.Operation = &radapp.ResourceOperation{OperationKind: radapp.OperationKindPut, DeploymentID: "/deployment"}
	deployment.Status.AttemptedInputRevision = "old-attempt"
	deployment.Status.Coordinator.Phase = coordinatorPutRunning
	deployment.Status.Coordinator.ResourceID = "/deployment"
	deployment.Status.ObservedGeneration = deployment.Generation
	deployment.Finalizers = []string{DeploymentTemplateFinalizer}
	c := secretTestClient(t, deployment)
	state := armdeployments.ProvisioningStateRunning
	r := &DeploymentTemplateReconciler{
		Client: c, Scheme: c.Scheme(), EventRecorder: record.NewFakeRecorder(20),
		ResourceDeploymentsClient: &inputDeploymentClient{
			get: func(string) (sdkclients.ClientCreateOrUpdateResponse, error) {
				return sdkclients.ClientCreateOrUpdateResponse{DeploymentExtended: armdeployments.DeploymentExtended{
					Properties: &armdeployments.DeploymentPropertiesExtended{ProvisioningState: &state, OutputResources: []*armdeployments.ResourceReference{}},
				}}, nil
			},
		},
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)}
	// No input resolver exists, so an input read while tracking the operation would fail.
	_, err := r.Reconcile(t.Context(), request)
	require.NoError(t, err)
	state = armdeployments.ProvisioningStateSucceeded
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), request.NamespacedName, deployment))
	require.Equal(t, "old-attempt", deployment.Status.AppliedInputRevision)
	require.Equal(t, radapp.DeploymentTemplatePhraseFailed, deployment.Status.Phrase)
	// Deletion must finish without resolving now-unavailable inputs.
	require.NoError(t, c.Delete(t.Context(), deployment))
	require.NoError(t, c.Get(t.Context(), request.NamespacedName, deployment))
	deployment.Status.Coordinator.RetryAfter = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	require.NoError(t, c.Status().Update(t.Context(), deployment))
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.Error(t, c.Get(t.Context(), request.NamespacedName, &radapp.DeploymentTemplate{}))
}

type failingDeploymentResourceListClient struct {
	client.Client
	fail bool
}

func (c *failingDeploymentResourceListClient) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	if _, ok := list.(*radapp.DeploymentResourceList); ok && c.fail {
		return errors.New("injected DeploymentResource list failure")
	}
	return c.Client.List(ctx, list, options...)
}

func TestDeploymentTemplateDeletionRetriesListFailure(t *testing.T) {
	deployment := referenceDeployment(t)
	deployment.Spec.ParameterReferences = nil
	deployment.Finalizers = []string{DeploymentTemplateFinalizer}
	base := secretTestClient(t, deployment)
	require.NoError(t, base.Delete(t.Context(), deployment))
	c := &failingDeploymentResourceListClient{Client: base, fail: true}
	r := &DeploymentTemplateReconciler{
		Client: c, EventRecorder: record.NewFakeRecorder(10),
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)}
	_, err := r.Reconcile(t.Context(), request)
	require.ErrorContains(t, err, "injected DeploymentResource list failure")
	stored := &radapp.DeploymentTemplate{}
	require.NoError(t, base.Get(t.Context(), request.NamespacedName, stored))
	require.Contains(t, stored.Finalizers, DeploymentTemplateFinalizer)
	c.fail = false
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.Error(t, base.Get(t.Context(), request.NamespacedName, stored))
}

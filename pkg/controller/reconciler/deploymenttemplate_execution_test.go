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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armdeployments/v3"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	"github.com/radius-project/radius/pkg/middleware"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const c6PathBase = "/apis/api.ucp.dev/v1alpha3"

func c6Config(scope string) string {
	return `{"deployments":{"type":"radius","value":{"scope":"` + scope + `"}}}`
}

// c6Fixture builds a template reconciler whose authorization reads the live
// source from the same fake API server the reconciler writes.
func c6Fixture(t *testing.T, mode authz.Mode, scope string, issuer SourceIssuer, deployments sdkclients.ResourceDeploymentsClient) (*DeploymentTemplateReconciler, *radappiov1alpha3.DeploymentTemplate, *mockRadiusClient) {
	t.Helper()
	template := makeDeploymentTemplate(client.ObjectKey{Namespace: "team-a", Name: "template"}, `{"resources":{}}`, c6Config(scope), nil)
	template.UID = c3UID
	c := c3Client(t, template, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: template.Namespace, UID: "22222222-2222-4222-8222-222222222222"}})
	authorization := c3Authorization(t, mode)
	authorization.SourceReader = c
	authorization.Issuer = issuer
	radius := NewMockRadiusClient()
	r := &DeploymentTemplateReconciler{
		Client: c, APIReader: c, Scheme: c.Scheme(), Authorization: authorization, Radius: radius,
		ResourceDeploymentsClient: deployments, EventRecorder: record.NewFakeRecorder(100),
		DelayInterval: time.Nanosecond, DeleteRetryInterval: time.Nanosecond,
	}
	return r, template, radius
}

// c6Reconcile runs reconcile steps until done reports true or an error.
func c6Reconcile(t *testing.T, r *DeploymentTemplateReconciler, template *radappiov1alpha3.DeploymentTemplate, done func() bool) error {
	t.Helper()
	for step := 0; step < 10; step++ {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)}); err != nil {
			return err
		}
		if done() {
			return nil
		}
		// Retry deadlines have second precision; expire them rather than sleep.
		current := c6Current(t, r, template)
		if state := current.Status.Coordinator; state != nil && state.Phase == coordinatorRetryWaiting && state.RetryAfter != nil {
			past := metav1.NewTime(time.Now().Add(-time.Minute))
			state.RetryAfter = &past
			require.NoError(t, r.Client.Status().Update(t.Context(), current))
		}
	}
	return errors.New("reconcile did not reach the expected state")
}

func c6Current(t *testing.T, r *DeploymentTemplateReconciler, template *radappiov1alpha3.DeploymentTemplate) *radappiov1alpha3.DeploymentTemplate {
	t.Helper()
	current := &radappiov1alpha3.DeploymentTemplate{}
	require.NoError(t, r.Client.Get(t.Context(), client.ObjectKeyFromObject(template), current))
	return current
}

func c6Groups(radius *mockRadiusClient) int {
	radius.lock.Lock()
	defer radius.lock.Unlock()
	return len(radius.groups)
}

// c6Issuer records issuance and preview requests in requests and verify
// requests in verifies. Verification succeeds unless verify is set.
type c6Issuer struct {
	requests []kubeauthz.SourceIssueRequest
	respond  func(call int, request kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error)
	verifies []kubeauthz.SourceVerifyInput
	verify   func(kubeauthz.SourceVerifyInput) error
	// unconfirmed answers a verify request without confirming it.
	unconfirmed bool
}

func (i *c6Issuer) IssueSource(_ context.Context, request kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error) {
	if in := request.Verify; in != nil {
		i.verifies = append(i.verifies, *in)
		if i.verify != nil {
			if err := i.verify(*in); err != nil {
				return kubeauthz.SourceIssueResponse{}, err
			}
		}
		return kubeauthz.SourceIssueResponse{RecordID: in.RecordID, Verified: !i.unconfirmed}, nil
	}
	i.requests = append(i.requests, request)
	return i.respond(len(i.requests), request)
}

type c6Put struct {
	resourceID, apiVersion string
	body                   []byte
	header                 http.Header
}

// c6Deployments embeds a nil client so any unexpected call panics.
type c6Deployments struct {
	sdkclients.ResourceDeploymentsClient
	raw    []c6Put
	legacy []string
	rawErr error
	getErr error
	reads  []string
	state  armdeployments.ProvisioningState
	// outputs is the inventory Get reports unless omitInventory is set.
	outputs       []*armdeployments.ResourceReference
	omitInventory bool
}

func (d *c6Deployments) Get(_ context.Context, resourceID, _ string) (sdkclients.ClientCreateOrUpdateResponse, error) {
	d.reads = append(d.reads, resourceID)
	// getErr describes the first dispatched deployment; a retry's is readable.
	if d.getErr != nil && (len(d.raw) == 0 || resourceID == d.raw[0].resourceID) {
		return sdkclients.ClientCreateOrUpdateResponse{}, d.getErr
	}
	outputs := append([]*armdeployments.ResourceReference{}, d.outputs...)
	if d.omitInventory {
		outputs = nil
	}
	return sdkclients.ClientCreateOrUpdateResponse{ID: &resourceID, Properties: &armdeployments.DeploymentPropertiesExtended{
		ProvisioningState: &d.state, OutputResources: outputs,
	}}, nil
}

func (d *c6Deployments) CreateOrUpdateRaw(_ context.Context, resourceID, apiVersion string, body []byte, header http.Header) (sdkclients.Poller[sdkclients.ClientCreateOrUpdateResponse], error) {
	d.raw = append(d.raw, c6Put{resourceID: resourceID, apiVersion: apiVersion, body: bytes.Clone(body), header: header.Clone()})
	if d.rawErr != nil {
		return nil, d.rawErr
	}
	return c6DonePoller{id: resourceID}, nil
}

func (d *c6Deployments) CreateOrUpdate(_ context.Context, _ sdkclients.Deployment, resourceID, _ string) (sdkclients.Poller[sdkclients.ClientCreateOrUpdateResponse], error) {
	d.legacy = append(d.legacy, resourceID)
	return c6DonePoller{id: resourceID}, nil
}

type c6DonePoller struct{ id string }

func (p c6DonePoller) Done() bool                                   { return true }
func (p c6DonePoller) Poll(context.Context) (*http.Response, error) { return nil, nil }
func (p c6DonePoller) ResumeToken() (string, error)                 { return "", errors.New("done") }
func (p c6DonePoller) Result(context.Context) (sdkclients.ClientCreateOrUpdateResponse, error) {
	return sdkclients.ClientCreateOrUpdateResponse{ID: &p.id, Properties: &armdeployments.DeploymentPropertiesExtended{}}, nil
}
func (p c6DonePoller) PollUntilDone(ctx context.Context, _ *sdkclients.PollUntilDoneOptions) (sdkclients.ClientCreateOrUpdateResponse, error) {
	return p.Result(ctx)
}

// c6Seed gives the live template a finalizer and the stored coordinator state.
func c6Seed(t *testing.T, r *DeploymentTemplateReconciler, template *radappiov1alpha3.DeploymentTemplate, state *radappiov1alpha3.DeploymentCoordinatorStatus, operation *radappiov1alpha3.ResourceOperation) {
	t.Helper()
	live := c6Current(t, r, template)
	live.Finalizers = []string{DeploymentTemplateFinalizer}
	require.NoError(t, r.Client.Update(t.Context(), live))
	live.Status.Coordinator, live.Status.Operation = state, operation
	hash, err := computeHash(live)
	require.NoError(t, err)
	live.Status.StatusHash = hash
	require.NoError(t, r.Client.Status().Update(t.Context(), live))
}

func issued(id string) func(int, kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error) {
	return func(int, kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error) {
		return kubeauthz.SourceIssueResponse{RecordID: id}, nil
	}
}

// TestC6EnforceSendsExactlyTheIssuedPut drives the real issuer and SDK client
// against a fake UCP. The PUT on the wire must hash to the input UCP issued
// the record for, carry exactly one record header and no attempt header, and
// group creation must follow issuance.
func TestC6EnforceSendsExactlyTheIssuedPut(t *testing.T) {
	var mu sync.Mutex
	var radius *mockRadiusClient
	var issuedHash, sentHash string
	var issuedRequests int
	var verified []kubeauthz.SourceVerifyInput
	var sent *http.Request
	// UCP normalizes routing segments before its handlers capture the input,
	// so the fake runs the production middleware ahead of the proxy.
	server := httptest.NewServer(middleware.NormalizePath(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == c6PathBase+kubeauthz.SourceIssuePath:
			require.Equal(t, "api-version="+kubeauthz.SourceIssueAPIVersion, req.URL.RawQuery)
			var issue kubeauthz.SourceIssueRequest
			require.NoError(t, json.NewDecoder(req.Body).Decode(&issue))
			require.Equal(t, kubeauthz.SourceIssueSource{Namespace: "team-a", Name: "template", UID: c3UID}, issue.Source)
			w.Header().Set("Content-Type", "application/json")
			if issue.Verify != nil {
				verified = append(verified, *issue.Verify)
				_ = json.NewEncoder(w).Encode(kubeauthz.SourceIssueResponse{RecordID: issue.Verify.RecordID, Verified: true})
				return
			}
			issuedRequests++
			require.Zero(t, c6Groups(radius), "issuance must precede any group mutation")
			in := issue.Request
			var err error
			issuedHash, err = model.Input{Method: in.Method, Path: in.Path, APIVersion: in.APIVersion, ContentType: in.ContentType, Body: in.Body}.Hash()
			require.NoError(t, err)
			_ = json.NewEncoder(w).Encode(kubeauthz.SourceIssueResponse{RecordID: "record-1", InputHash: issuedHash})
		case req.Method == http.MethodPut:
			input, err := model.InputFromRequest(req, c6PathBase, model.MaxRoutedBodyBytes)
			require.NoError(t, err)
			sentHash, err = input.Hash()
			require.NoError(t, err)
			sent = req.Clone(t.Context())
			fallthrough
		case req.Method == http.MethodGet && sent != nil && req.URL.Path == sent.URL.Path:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"` + strings.TrimPrefix(req.URL.Path, c6PathBase) + `","properties":{"provisioningState":"Succeeded","outputResources":[]}}`))
		default:
			t.Errorf("unexpected UCP request %s %s", req.Method, req.URL)
			w.WriteHeader(http.StatusTeapot)
		}
	})))
	t.Cleanup(server.Close)

	endpoint := server.URL + c6PathBase
	issuer, err := NewSourceIssuer(endpoint, server.Client())
	require.NoError(t, err)
	deployments, err := sdkclients.NewResourceDeploymentsClient(&sdkclients.Options{BaseURI: endpoint})
	require.NoError(t, err)
	r, template, mock := c6Fixture(t, authz.ModeEnforce, c3Group, issuer, deployments)
	mu.Lock()
	radius = mock
	mu.Unlock()

	require.NoError(t, c6Reconcile(t, r, template, func() bool {
		return c6Current(t, r, template).Status.Phrase == radappiov1alpha3.DeploymentTemplatePhraseReady
	}))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, issuedRequests)
	require.NotNil(t, sent)
	require.Equal(t, []kubeauthz.SourceVerifyInput{{RecordID: "record-1", DeploymentID: strings.TrimPrefix(sent.URL.Path, c6PathBase)}}, verified,
		"Enforce adopts outputs only after UCP verifies the deployment against its record")
	require.Equal(t, issuedHash, sentHash, "the sent PUT must be the issued input")
	require.Equal(t, []string{"record-1"}, sent.Header.Values(kubeauthz.RecordHeader))
	require.Empty(t, sent.Header.Values(kubeauthz.AttemptHeader))
	require.Empty(t, sent.Header.Values(model.EnvelopeHeader))
	require.Zero(t, c6Groups(mock), "Enforce never creates groups: issuance ensures the mapped group in UCP")

	current := c6Current(t, r, template)
	condition := meta.FindStatusCondition(current.Status.Conditions, executionRecordCondition)
	require.NotNil(t, condition)
	require.Equal(t, reasonRecordIssued, condition.Reason)
	authorized := meta.FindStatusCondition(current.Status.Conditions, authorizationCondition)
	require.NotNil(t, authorized)
	require.Equal(t, metav1.ConditionTrue, authorized.Status)
	require.Contains(t, current.Finalizers, DeploymentTemplateFinalizer)
}

// TestC6EnforceRefusalStopsBeforeMutation covers each refusal: nothing is
// created or sent, the finalizer stays, and the next attempt issues anew.
func TestC6EnforceRefusalStopsBeforeMutation(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		resp   kubeauthz.SourceIssueResponse
		reason string
	}{
		{name: "denied", err: &SourceIssueError{Status: http.StatusForbidden, Code: v1.CodeAuthorizationFailed, Message: "namespace not mapped"}, reason: v1.CodeAuthorizationFailed},
		{name: "recreated or changed source", err: &SourceIssueError{Status: http.StatusConflict, Code: v1.CodeExecutionRecordNotActive, Message: "source changed"}, reason: v1.CodeExecutionRecordNotActive},
		{name: "source deleting", err: &SourceIssueError{Status: http.StatusConflict, Code: v1.CodeSourceDeleting, Message: "deletion in progress"}, reason: v1.CodeSourceDeleting},
		{name: "host unavailable", err: &SourceIssueError{Status: http.StatusServiceUnavailable, Code: v1.CodeAuthorizationUnavailable, Message: "not ready"}, reason: v1.CodeAuthorizationUnavailable},
		{name: "transport failure", err: errors.New("connection refused"), reason: v1.CodeAuthorizationUnavailable},
		{name: "no record", resp: kubeauthz.SourceIssueResponse{}, reason: v1.CodeAuthorizationUnavailable},
		{name: "dry-run response", resp: kubeauthz.SourceIssueResponse{RecordID: "record", DryRun: true}, reason: v1.CodeAuthorizationUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issuer := &c6Issuer{respond: func(call int, _ kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error) {
				if call > 1 {
					return kubeauthz.SourceIssueResponse{RecordID: "record-2"}, nil
				}
				return tc.resp, tc.err
			}}
			deployments := &c6Deployments{}
			r, template, radius := c6Fixture(t, authz.ModeEnforce, c3Group, issuer, deployments)
			require.NoError(t, c6Reconcile(t, r, template, func() bool { return len(issuer.requests) > 0 }))

			current := c6Current(t, r, template)
			condition := meta.FindStatusCondition(current.Status.Conditions, executionRecordCondition)
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, tc.reason, condition.Reason)
			require.Equal(t, coordinatorRetryWaiting, current.Status.Coordinator.Phase)
			require.NotNil(t, current.Status.Coordinator.RetryAfter)
			require.Empty(t, current.Status.Coordinator.ResourceID)
			require.Contains(t, current.Finalizers, DeploymentTemplateFinalizer)
			require.Zero(t, c6Groups(radius), "no resource group before a record")
			require.Empty(t, deployments.raw)
			require.Empty(t, deployments.legacy)

			// A refused attempt is terminal; the retry issues a fresh record.
			require.NoError(t, c6Reconcile(t, r, template, func() bool { return len(deployments.raw) > 0 }))
			require.Len(t, issuer.requests, 2)
			require.Equal(t, []string{"record-2"}, deployments.raw[0].header.Values(kubeauthz.RecordHeader))
		})
	}
}

func TestC6EnforceUnmappedOrUnconfiguredNeverIssues(t *testing.T) {
	for _, tc := range []struct {
		name, scope, reason string
		noIssuer            bool
	}{
		{name: "unmapped scope", scope: "/planes/radius/local/resourceGroups/rg-b", reason: v1.CodeAuthorizationFailed},
		{name: "no issuer", scope: c3Group, noIssuer: true, reason: v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer := &c6Issuer{respond: issued("record")}
			deployments := &c6Deployments{}
			r, template, radius := c6Fixture(t, authz.ModeEnforce, tc.scope, issuer, deployments)
			if tc.noIssuer {
				r.Authorization.Issuer = nil
			}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			var denied *authz.DeniedError
			require.ErrorAs(t, err, &denied)
			require.Equal(t, tc.reason, denied.Code)
			require.Empty(t, issuer.requests)
			require.Zero(t, c6Groups(radius))
			require.Empty(t, deployments.raw)
			require.Empty(t, c6Current(t, r, template).Finalizers)
		})
	}
}

// TestC6SourceChangeAfterIssuanceIsNotSent edits the template while UCP is
// issuing. The stale record's PUT is never sent; the next attempt issues a new
// record for the new spec.
func TestC6SourceChangeAfterIssuanceIsNotSent(t *testing.T) {
	var r *DeploymentTemplateReconciler
	var template *radappiov1alpha3.DeploymentTemplate
	issuer := &c6Issuer{}
	issuer.respond = func(call int, _ kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error) {
		if call == 1 {
			live := c6Current(t, r, template)
			live.Spec.Template = `{"resources":{"changed":true}}`
			require.NoError(t, r.Client.Update(t.Context(), live))
		}
		return kubeauthz.SourceIssueResponse{RecordID: []string{"", "record-1", "record-2"}[call]}, nil
	}
	deployments := &c6Deployments{}
	r, template, _ = c6Fixture(t, authz.ModeEnforce, c3Group, issuer, deployments)

	err := c6Reconcile(t, r, template, func() bool { return len(issuer.requests) > 0 })
	require.Error(t, err, "the stale attempt must stop")
	require.Empty(t, deployments.raw)

	require.NoError(t, c6Reconcile(t, r, template, func() bool { return len(deployments.raw) > 0 }))
	require.Len(t, issuer.requests, 2)
	require.NotEqual(t, issuer.requests[0].Request.Body, issuer.requests[1].Request.Body)
	require.Equal(t, issuer.requests[1].Request.Body, deployments.raw[0].body)
	require.Equal(t, []string{"record-2"}, deployments.raw[0].header.Values(kubeauthz.RecordHeader))
}

// An Enforce PUT never replays its single-use record. A definite refusal
// retries on a fresh record. An uncertain outcome is resolved by reading the
// confined deployment the PUT named; if that deployment is missing, the
// coordinator blocks for manual recovery, keeping the record ID, because a
// missing deployment does not prove UCP never bound the record.
func TestC6EnforceUncertainPutRecovery(t *testing.T) {
	notFound := &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: v1.CodeNotFound}
	unavailable := &azcore.ResponseError{StatusCode: http.StatusServiceUnavailable, ErrorCode: v1.CodeAuthorizationUnavailable}
	for _, tc := range []struct {
		name          string
		rawErr        error
		getErr        error
		after         string
		final         string
		recordsIssued int
	}{
		{name: "rejected", rawErr: &azcore.ResponseError{StatusCode: http.StatusForbidden, ErrorCode: v1.CodeExecutionRecordNotActive},
			after: coordinatorRetryWaiting, final: coordinatorIdle, recordsIssued: 2},
		{name: "unavailable and deployment missing", rawErr: unavailable, getErr: notFound, after: coordinatorPutRunning, final: coordinatorBlocked, recordsIssued: 1},
		{name: "connection lost and deployment missing", rawErr: errors.New("connection reset"), getErr: notFound,
			after: coordinatorPutRunning, final: coordinatorBlocked, recordsIssued: 1},
		{name: "unavailable but admitted", rawErr: unavailable, after: coordinatorPutRunning, final: coordinatorIdle, recordsIssued: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer := &c6Issuer{respond: func(call int, _ kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error) {
				return kubeauthz.SourceIssueResponse{RecordID: fmt.Sprintf("record-%d", call)}, nil
			}}
			deployments := &c6Deployments{rawErr: tc.rawErr, getErr: tc.getErr, state: armdeployments.ProvisioningStateSucceeded}
			r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, issuer, deployments)
			require.NoError(t, c6Reconcile(t, r, template, func() bool { return len(deployments.raw) > 0 }))
			require.Equal(t, tc.after, c6Current(t, r, template).Status.Coordinator.Phase, c6Current(t, r, template).Status.Coordinator.Message)

			deployments.rawErr = nil
			require.NoError(t, c6Reconcile(t, r, template, func() bool {
				return c6Current(t, r, template).Status.Coordinator.Phase == tc.final
			}))
			for range 3 {
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
				require.NoError(t, err)
			}
			state := c6Current(t, r, template).Status.Coordinator
			require.Equal(t, tc.final, state.Phase, state.Message)
			require.Len(t, issuer.requests, tc.recordsIssued)
			require.Len(t, deployments.raw, tc.recordsIssued)
			if tc.after == coordinatorPutRunning {
				require.Equal(t, deployments.raw[0].resourceID, deployments.reads[0], "the uncertain PUT is resolved by its own deployment")
			}
			for i, put := range deployments.raw {
				require.Equal(t, []string{fmt.Sprintf("record-%d", i+1)}, put.header.Values(kubeauthz.RecordHeader))
				require.Equal(t, deployments.raw[0].body, put.body)
			}
			if tc.final == coordinatorBlocked {
				require.Equal(t, "deployment record is missing; establish the PUT outcome and complete output inventory before resuming", state.Message)
				require.Equal(t, "record-1", state.RecordID, "the record ID is kept for recovery")
				require.Equal(t, deployments.raw[0].resourceID, state.ResourceID)
				require.Empty(t, issuer.verifies, "nothing is adopted")
				return
			}
			if tc.recordsIssued > 1 {
				require.NotEqual(t, deployments.raw[0].resourceID, deployments.raw[1].resourceID, "each attempt binds its own deployment")
			}
			last := deployments.raw[len(deployments.raw)-1]
			require.Equal(t, []kubeauthz.SourceVerifyInput{{RecordID: fmt.Sprintf("record-%d", tc.recordsIssued), DeploymentID: last.resourceID}}, issuer.verifies)
			require.Empty(t, state.RecordID, "a completed attempt keeps no record")
		})
	}
}

// A restart between dispatch and recording the outcome reads the confined
// deployment it dispatched; Enforce PUTs have no Secret input revision.
func TestC6EnforceRestartRecoversDispatchedPut(t *testing.T) {
	confined := c3Group + "/providers/Microsoft.Resources/deployments/" + kubeauthz.SourceDeploymentPrefix(c3UID) + "0a1b2c3d"
	deployments := &c6Deployments{state: armdeployments.ProvisioningStateSucceeded}
	issuer := &c6Issuer{respond: issued("record")}
	r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, issuer, deployments)
	c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{Phase: coordinatorPutDispatching, ResourceID: confined, RecordID: "record"}, nil)
	require.NoError(t, c6Reconcile(t, r, template, func() bool {
		return c6Current(t, r, template).Status.Coordinator.Phase == coordinatorIdle
	}))
	require.Equal(t, []string{confined}, deployments.reads)
	require.Empty(t, issuer.requests, "an admitted PUT is not dispatched again")
	require.Equal(t, []kubeauthz.SourceVerifyInput{{RecordID: "record", DeploymentID: confined}}, issuer.verifies)
	require.Empty(t, deployments.raw)
}

// TestC6OffAndDryRunParity keeps the compatibility PUT: Off never asks UCP;
// DryRun previews the record but sends neither the record nor a raw PUT. Local
// input refusals are denials, as in Enforce, even though UCP is not asked.
func TestC6OffAndDryRunParity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   authz.Mode
		err    error
		config string
		calls  int
		reason string
	}{
		{name: "off", mode: authz.ModeOff},
		{name: "preview", mode: authz.ModeDryRun, calls: 1, reason: reasonRecordPreview},
		{name: "denied", mode: authz.ModeDryRun, err: &SourceIssueError{Status: http.StatusForbidden, Code: v1.CodeAuthorizationFailed}, calls: 1, reason: v1.CodeAuthorizationFailed},
		{name: "unreachable", mode: authz.ModeDryRun, err: errors.New("unreachable"), calls: 1, reason: v1.CodeAuthorizationUnavailable},
		{name: "unbindable inputs", mode: authz.ModeDryRun, config: strings.Replace(c6Config(c3Group), `"}}}`, `","extra":true}}}`, 1), reason: v1.CodeAuthorizationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer := &c6Issuer{respond: func(int, kubeauthz.SourceIssueRequest) (kubeauthz.SourceIssueResponse, error) {
				return kubeauthz.SourceIssueResponse{DryRun: true}, tc.err
			}}
			deployments := &c6Deployments{}
			r, template, radius := c6Fixture(t, tc.mode, c3Group, issuer, deployments)
			if tc.config != "" {
				live := c6Current(t, r, template)
				live.Spec.ProviderConfig = tc.config
				require.NoError(t, r.Client.Update(t.Context(), live))
			}
			require.NoError(t, c6Reconcile(t, r, template, func() bool { return len(deployments.legacy) > 0 }))
			require.Len(t, issuer.requests, tc.calls)
			for _, request := range issuer.requests {
				require.True(t, request.Preview, "DryRun must never ask an Enforce server to issue")
			}
			require.Empty(t, deployments.raw)
			require.Equal(t, 1, c6Groups(radius))
			condition := meta.FindStatusCondition(c6Current(t, r, template).Status.Conditions, executionRecordCondition)
			if tc.reason == "" {
				require.Nil(t, condition)
				return
			}
			require.NotNil(t, condition)
			require.Equal(t, tc.reason, condition.Reason)
		})
	}
}

// accountReads counts the resolver's reader-account GETs and impersonated
// reader constructions.
type accountReads struct {
	client.Reader
	gets, impersonations int
}

func (a *accountReads) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	a.gets++
	return a.Reader.Get(ctx, key, object, options...)
}

// TestC6SecretReferencesAreNotReadInEnforce refuses Secret parameter
// references in Enforce before the resolver impersonates the deployer or reads
// anything, whether or not radius-deployer exists. Off and DryRun still
// resolve them.
func TestC6SecretReferencesAreNotReadInEnforce(t *testing.T) {
	for _, tc := range []struct {
		mode     authz.Mode
		deployer bool
	}{
		{mode: authz.ModeEnforce},
		{mode: authz.ModeEnforce, deployer: true},
		{mode: authz.ModeOff},
		{mode: authz.ModeDryRun},
	} {
		t.Run(fmt.Sprintf("%s/deployer=%t", tc.mode, tc.deployer), func(t *testing.T) {
			issuer := &c6Issuer{respond: issued("record")}
			deployments := &c6Deployments{}
			r, template, _ := c6Fixture(t, tc.mode, c3Group, issuer, deployments)
			if tc.deployer {
				require.NoError(t, r.Client.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: secretReaderAccount, Namespace: template.Namespace}}))
			}
			reads := &accountReads{Reader: r.Client}
			r.SecretInputs = &SecretInputResolver{accountReader: reads, newReader: func(string) (client.Reader, error) {
				reads.impersonations++
				return nil, errors.New("impersonation is not configured")
			}}
			live := c6Current(t, r, template)
			live.Spec.Template = `{"parameters":{"password":{"type":"secureString"}},"resources":{}}`
			live.Spec.ParameterReferences = map[string]radappiov1alpha3.ParameterReference{
				"password": {SecretKeyRef: radappiov1alpha3.SecretKeyReference{Name: "credentials", Key: "password"}},
			}
			require.NoError(t, r.Client.Update(t.Context(), live))
			require.NoError(t, c6Reconcile(t, r, template, func() bool {
				state := c6Current(t, r, template).Status.Coordinator
				return state != nil && state.Phase == coordinatorRetryWaiting
			}))

			current := c6Current(t, r, template)
			require.Empty(t, issuer.requests)
			require.Empty(t, deployments.raw)
			require.Empty(t, deployments.legacy)
			require.Contains(t, current.Finalizers, DeploymentTemplateFinalizer)
			condition := meta.FindStatusCondition(current.Status.Conditions, executionRecordCondition)
			if tc.mode != authz.ModeEnforce {
				require.Positive(t, reads.gets, "Off and DryRun resolve Secret inputs")
				require.Nil(t, condition)
				require.Contains(t, current.Status.Coordinator.Message, "SecretInputUnavailable")
				return
			}
			require.Zero(t, reads.gets)
			require.Zero(t, reads.impersonations)
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, v1.CodeAuthorizationFailed, condition.Reason)
			require.Contains(t, condition.Message, kubeauthz.ErrSecretParameterReferences.Error())
		})
	}
}

// TestC6EnforcePollsOnlyTheConfinedDeployment polls by reading the stored
// deployment ID, never the editable resume token, and reads nothing unless the
// ID is exactly a deployment UCP could have issued for this template.
func TestC6EnforcePollsOnlyTheConfinedDeployment(t *testing.T) {
	name := kubeauthz.SourceDeploymentPrefix(c3UID) + "0a1b2c3d"
	confined := c3Group + "/providers/Microsoft.Resources/deployments/" + name
	other := c3Group + "/providers/Microsoft.Resources/deployments/" + kubeauthz.SourceDeploymentPrefix("33333333-3333-4333-8333-333333333333") + "0a1b2c3d"
	for _, tc := range []struct {
		name, resourceID, phase, want string
		state                         armdeployments.ProvisioningState
	}{
		{name: "running", resourceID: confined, phase: coordinatorPutRunning, want: coordinatorPutRunning},
		{name: "succeeded", resourceID: confined, phase: coordinatorPutRunning, state: armdeployments.ProvisioningStateSucceeded, want: coordinatorIdle},
		{name: "failed", resourceID: confined, phase: coordinatorPutRunning, state: armdeployments.ProvisioningStateFailed, want: coordinatorPutInventoryPending},
		{name: "another template", resourceID: other, phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "another template's failed inventory", resourceID: other, phase: coordinatorPutInventoryPending, want: coordinatorBlocked},
		{name: "unmapped scope", resourceID: "/planes/radius/local/resourceGroups/rg-b/providers/Microsoft.Resources/deployments/" + name, phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "dot segment", resourceID: c3Group + "/../rg-a/providers/Microsoft.Resources/deployments/" + name, phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "deployment child", resourceID: confined + "/operations/1", phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "another resource type", resourceID: c3Group + "/providers/Applications.Core/containers/" + name, phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "bare prefix", resourceID: strings.TrimSuffix(confined, "0a1b2c3d"), phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "escaped suffix", resourceID: confined + "%2F..%2Fx", phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "query in name", resourceID: confined + "?api-version=1", phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "fragment in name", resourceID: confined + "#x", phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "space in name", resourceID: confined + " x", phase: coordinatorPutRunning, want: coordinatorBlocked},
		{name: "not a resource ID", resourceID: "deployments/" + name, phase: coordinatorPutRunning, want: coordinatorBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployments := &c6Deployments{state: tc.state}
			r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, &c6Issuer{respond: issued("record")}, deployments)
			c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{Phase: tc.phase, ResourceID: tc.resourceID, RecordID: "record", Message: "failed"},
				&radappiov1alpha3.ResourceOperation{OperationKind: radappiov1alpha3.OperationKindPut,
					ResumeToken: `{"type":"x","token":{"origURL":"https://evil.test/a","pollURL":"https://evil.test/b"}}`})

			_, _ = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			current := c6Current(t, r, template)
			require.Equal(t, tc.want, current.Status.Coordinator.Phase, current.Status.Coordinator.Message)
			if tc.want == coordinatorBlocked {
				require.Empty(t, deployments.reads, "an unconfined deployment must not be read")
				require.Contains(t, current.Status.Coordinator.Message, "Enforce will not")
				return
			}
			require.Equal(t, []string{tc.resourceID}, deployments.reads)
		})
	}
}

// TestC6EnforceReadsASuccessfulPutBack reads a successful Enforce PUT back
// by its confined ID: the PUT response carries no authoritative inventory, so
// completing from it would mark every previous output for deletion.
func TestC6EnforceReadsASuccessfulPutBack(t *testing.T) {
	previous := c3Group + "/providers/Applications.Core/containers/old"
	for _, tc := range []struct {
		name          string
		omitInventory bool
		want          string
		previousState string
	}{
		{name: "inventory omitted", omitInventory: true, want: coordinatorPutRunning, previousState: outputCurrent},
		{name: "inventory read back", want: coordinatorIdle, previousState: outputCurrent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployments := &c6Deployments{
				state: armdeployments.ProvisioningStateSucceeded, omitInventory: tc.omitInventory,
				outputs: []*armdeployments.ResourceReference{{ID: &previous}},
			}
			r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, &c6Issuer{respond: issued("record")}, deployments)
			c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{
				Phase: coordinatorIdle, Outputs: []radappiov1alpha3.DeploymentOutputStatus{{ID: previous, State: outputCurrent}},
			}, nil)
			live := c6Current(t, r, template)
			live.Status.StatusHash = ""
			require.NoError(t, r.Client.Status().Update(t.Context(), live))

			require.NoError(t, c6Reconcile(t, r, template, func() bool { return len(deployments.raw) > 0 }))
			current := c6Current(t, r, template)
			require.NotNil(t, findOutput(current, previous))
			require.Equal(t, tc.previousState, findOutput(current, previous).State, "the PUT response is not an authoritative inventory")
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			require.NoError(t, err)
			current = c6Current(t, r, template)
			require.Len(t, deployments.raw, 1)
			require.Equal(t, []string{deployments.raw[0].resourceID}, deployments.reads)
			require.Equal(t, tc.want, current.Status.Coordinator.Phase)
			require.Equal(t, tc.previousState, findOutput(current, previous).State)
		})
	}
}

// TestC6EnforceVerifiesDeploymentBeforeAdoptingOutputs adopts a deployment's
// outputs in Enforce only after UCP confirms, from the live source and its own
// records, that this template's record bound that exact deployment. The stored
// record ID is only a lookup key. A refusal, including a record retention
// removed, fails the attempt without adopting or deleting anything, and the
// next attempt issues a fresh record. An outage retries and keeps the
// finalizer. DryRun and Off never verify.
func TestC6EnforceVerifiesDeploymentBeforeAdoptingOutputs(t *testing.T) {
	confined := c3Group + "/providers/Microsoft.Resources/deployments/" + kubeauthz.SourceDeploymentPrefix(c3UID) + "0a1b2c3d"
	previous := c3Group + "/providers/Applications.Core/containers/old"
	produced := c3Group + "/providers/Applications.Core/containers/foreign"
	refused := func(code string, status int) func(kubeauthz.SourceVerifyInput) error {
		return func(in kubeauthz.SourceVerifyInput) error {
			if in.RecordID == "record-2" {
				return nil
			}
			return &SourceIssueError{Status: status, Code: code, Message: "not verified"}
		}
	}
	for _, tc := range []struct {
		name     string
		mode     authz.Mode
		phase    string
		recordID string
		state    armdeployments.ProvisioningState
		verify   func(kubeauthz.SourceVerifyInput) error
		// unconfirmed answers without confirming.
		unconfirmed bool
		verifies    int
		want        string
		reason      string
		adopted     bool
	}{
		{name: "verified", mode: authz.ModeEnforce, phase: coordinatorPutRunning, state: armdeployments.ProvisioningStateSucceeded,
			verifies: 1, want: coordinatorIdle, adopted: true},
		{name: "verified failed inventory", mode: authz.ModeEnforce, phase: coordinatorPutInventoryPending, state: armdeployments.ProvisioningStateFailed,
			verifies: 1, want: coordinatorRetryWaiting, adopted: true},
		{name: "forged prefix with an edited record", mode: authz.ModeEnforce, phase: coordinatorPutRunning, state: armdeployments.ProvisioningStateSucceeded,
			verify: refused(v1.CodeAuthorizationFailed, http.StatusForbidden), verifies: 1, want: coordinatorRetryWaiting, reason: v1.CodeAuthorizationFailed},
		{name: "forged failed inventory", mode: authz.ModeEnforce, phase: coordinatorPutInventoryPending, state: armdeployments.ProvisioningStateFailed,
			verify: refused(v1.CodeAuthorizationFailed, http.StatusForbidden), verifies: 1, want: coordinatorRetryWaiting, reason: v1.CodeAuthorizationFailed},
		{name: "record not retained", mode: authz.ModeEnforce, phase: coordinatorPutRunning, state: armdeployments.ProvisioningStateSucceeded,
			verify: refused(v1.CodeExecutionRecordNotActive, http.StatusForbidden), verifies: 1, want: coordinatorRetryWaiting, reason: v1.CodeExecutionRecordNotActive},
		{name: "no stored record", mode: authz.ModeEnforce, phase: coordinatorPutRunning, recordID: "-", state: armdeployments.ProvisioningStateSucceeded,
			want: coordinatorRetryWaiting, reason: v1.CodeExecutionRecordNotActive},
		{name: "outage", mode: authz.ModeEnforce, phase: coordinatorPutRunning, state: armdeployments.ProvisioningStateSucceeded,
			verify: refused(v1.CodeAuthorizationUnavailable, http.StatusServiceUnavailable), verifies: 1, want: coordinatorPutRunning},
		{name: "unreachable", mode: authz.ModeEnforce, phase: coordinatorPutInventoryPending, state: armdeployments.ProvisioningStateFailed,
			verify: func(kubeauthz.SourceVerifyInput) error { return errors.New("connection refused") }, verifies: 1, want: coordinatorPutInventoryPending},
		{name: "unconfirmed answer", mode: authz.ModeEnforce, phase: coordinatorPutRunning, state: armdeployments.ProvisioningStateSucceeded,
			unconfirmed: true, verifies: 1, want: coordinatorPutRunning},
		{name: "dry run", mode: authz.ModeDryRun, phase: coordinatorPutRunning, state: armdeployments.ProvisioningStateSucceeded,
			verify: refused(v1.CodeAuthorizationFailed, http.StatusForbidden), want: coordinatorIdle, adopted: true},
		{name: "off", mode: authz.ModeOff, phase: coordinatorPutRunning, state: armdeployments.ProvisioningStateSucceeded,
			verify: refused(v1.CodeAuthorizationFailed, http.StatusForbidden), want: coordinatorIdle, adopted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer := &c6Issuer{respond: issued("record-2"), verify: tc.verify, unconfirmed: tc.unconfirmed}
			deployments := &c6Deployments{state: tc.state, outputs: []*armdeployments.ResourceReference{{ID: &produced}}}
			r, template, _ := c6Fixture(t, tc.mode, c3Group, issuer, deployments)
			recordID := "record-1"
			if tc.recordID == "-" {
				recordID = ""
			}
			c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{
				Phase: tc.phase, ResourceID: confined, RecordID: recordID, Message: "failed",
				Outputs: []radappiov1alpha3.DeploymentOutputStatus{{ID: previous, State: outputCurrent}},
			}, &radappiov1alpha3.ResourceOperation{OperationKind: radappiov1alpha3.OperationKindPut, DeploymentID: confined})
			// Dispatch clears the status hash so a failed attempt is retried.
			inFlight := c6Current(t, r, template)
			inFlight.Status.StatusHash = ""
			require.NoError(t, r.Client.Status().Update(t.Context(), inFlight))

			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
			require.NoError(t, err)
			current := c6Current(t, r, template)
			require.Equal(t, tc.want, current.Status.Coordinator.Phase, current.Status.Coordinator.Message)
			require.Len(t, issuer.verifies, tc.verifies)
			for _, in := range issuer.verifies {
				require.Equal(t, kubeauthz.SourceVerifyInput{RecordID: "record-1", DeploymentID: confined}, in)
			}
			require.Equal(t, tc.adopted, findOutput(current, produced) != nil, "outputs are adopted only from a verified deployment")
			require.NotNil(t, findOutput(current, previous), "verification never deletes")
			require.Contains(t, current.Finalizers, DeploymentTemplateFinalizer)
			require.Empty(t, issuer.requests)
			require.Empty(t, deployments.raw)
			if tc.reason == "" {
				return
			}
			condition := meta.FindStatusCondition(current.Status.Conditions, executionRecordCondition)
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, tc.reason, condition.Reason)
			require.Contains(t, condition.Message, "did not adopt")
			require.Equal(t, outputCurrent, findOutput(current, previous).State)
			require.Empty(t, current.Status.Coordinator.RecordID)

			// The refused attempt is terminal; the next one issues a fresh record.
			require.NoError(t, c6Reconcile(t, r, template, func() bool { return len(deployments.raw) > 0 }))
			require.Len(t, issuer.requests, 1)
			require.Equal(t, []string{"record-2"}, deployments.raw[0].header.Values(kubeauthz.RecordHeader))
			require.NotEqual(t, confined, deployments.raw[0].resourceID)
		})
	}
}

// TestC6EnforceDefersOutputDeletes retains outputs that a live template's new
// deployment no longer produced: UCP deletes recorded outputs only when the
// template itself is deleted.
func TestC6EnforceDefersOutputDeletes(t *testing.T) {
	output := c3Group + "/providers/Applications.Core/containers/old"
	r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, &c6Issuer{respond: issued("record")}, &c6Deployments{})
	c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{
		Phase: coordinatorIdle, Outputs: []radappiov1alpha3.DeploymentOutputStatus{{ID: output, State: outputPendingDelete}},
	}, nil)

	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
	require.NoError(t, err)
	current := c6Current(t, r, template)
	condition := meta.FindStatusCondition(current.Status.Conditions, deletionAuthorizedCondition)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, []radappiov1alpha3.DeploymentOutputStatus{{ID: output, State: outputPendingDelete}}, current.Status.Coordinator.Outputs)
	require.Contains(t, current.Finalizers, DeploymentTemplateFinalizer)
	_, err = r.dispatchDelete(t.Context(), current, output)
	require.ErrorAs(t, err, new(*authz.DeniedError), "Enforce never dispatches an output delete")

	// A running delete from before Enforce is not resumed either.
	current.Status.Coordinator.Phase = coordinatorDeleteRunning
	current.Status.Coordinator.ResourceID = output
	current.Status.Operation = &radappiov1alpha3.ResourceOperation{OperationKind: radappiov1alpha3.OperationKindDelete, ResumeToken: "operation-1"}
	require.NoError(t, r.Client.Status().Update(t.Context(), current))
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, v1.CodeAuthorizationUnavailable, denied.Code)
	require.Equal(t, radappiov1alpha3.OperationKind(radappiov1alpha3.OperationKindDelete), c6Current(t, r, template).Status.Operation.OperationKind)
}

// A terminating tracker keeps its finalizer while Enforce defers its output's
// delete: retiring it would report a deletion that never happened.
func TestC6EnforceDefersTerminatingTrackerRetirement(t *testing.T) {
	output := c3Group + "/providers/Applications.Core/containers/old"
	// The template still produces the output, so a redeploy would only re-add it.
	deployments := &c6Deployments{state: armdeployments.ProvisioningStateSucceeded, outputs: []*armdeployments.ResourceReference{{ID: &output}}}
	r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, &c6Issuer{respond: issued("record")}, deployments)
	c6Seed(t, r, template, &radappiov1alpha3.DeploymentCoordinatorStatus{
		Phase: coordinatorIdle, Outputs: []radappiov1alpha3.DeploymentOutputStatus{{ID: output, State: outputCurrent}},
	}, nil)
	trackers := func() []radappiov1alpha3.DeploymentResource {
		children, err := r.ownedTrackers(t.Context(), c6Current(t, r, template))
		require.NoError(t, err)
		return children
	}
	require.NoError(t, c6Reconcile(t, r, template, func() bool { return len(trackers()) == 1 }))
	tracker := trackers()[0]
	require.NoError(t, r.Client.Delete(t.Context(), &tracker))

	for range 3 {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
		require.NoError(t, err)
	}
	children := trackers()
	require.Len(t, children, 1, "the tracker outlives its deferred output delete")
	require.NotNil(t, children[0].DeletionTimestamp)
	require.Contains(t, children[0].Finalizers, DeploymentResourceFinalizer)
	current := c6Current(t, r, template)
	require.Equal(t, []radappiov1alpha3.DeploymentOutputStatus{{ID: output, State: outputPendingDelete}}, current.Status.Coordinator.Outputs)
	condition := meta.FindStatusCondition(current.Status.Conditions, deletionAuthorizedCondition)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Empty(t, deployments.raw, "a deferred delete does not redeploy an unchanged template")
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result, "the deferral settles")

	live := c6Current(t, r, template)
	live.Spec.Template = `{"resources":{"changed":true}}`
	require.NoError(t, r.Client.Update(t.Context(), live))
	for range 6 {
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(template)})
		require.NoError(t, err)
	}
	require.Len(t, deployments.raw, 1, "a spec change still deploys, once")
	current = c6Current(t, r, template)
	require.Equal(t, []radappiov1alpha3.DeploymentOutputStatus{{ID: output, State: outputPendingDelete}}, current.Status.Coordinator.Outputs)
	require.Contains(t, trackers()[0].Finalizers, DeploymentResourceFinalizer)
}

// issueRecord refuses before asking UCP when it cannot send the exact PUT,
// and a deferred delete that cannot record its condition returns that error.
func TestC6IssueRecordRefusesUnsendablePut(t *testing.T) {
	inScope := c3Group + "/providers/Microsoft.Resources/deployments/d"
	for name, tc := range map[string]struct {
		noIssuer, legacyClient bool
		secret                 bool
		resourceID             string
		status                 int
		code                   string
	}{
		"no issuer":         {noIssuer: true, resourceID: inScope, code: v1.CodeAuthorizationUnavailable},
		"legacy client":     {legacyClient: true, resourceID: inScope, code: v1.CodeAuthorizationUnavailable},
		"secret parameters": {secret: true, resourceID: inScope, status: http.StatusBadRequest, code: v1.CodeAuthorizationFailed},
		"outside scope":     {resourceID: "/planes/radius/local/resourceGroups/rg-b/providers/Microsoft.Resources/deployments/d", status: http.StatusBadRequest, code: v1.CodeAuthorizationFailed},
	} {
		t.Run(name, func(t *testing.T) {
			issuer := &c6Issuer{respond: issued("record")}
			r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, issuer, &c6Deployments{})
			if tc.noIssuer {
				r.Authorization.Issuer = nil
			}
			if tc.legacyClient {
				r.ResourceDeploymentsClient = struct {
					sdkclients.ResourceDeploymentsClient
				}{}
			}
			if tc.secret {
				template.Spec.ParameterReferences = map[string]radappiov1alpha3.ParameterReference{"password": {}}
			}
			_, _, err := r.issueRecord(t.Context(), template, tc.resourceID)
			refusal, ok := errors.AsType[*SourceIssueError](err)
			require.True(t, ok, "%v", err)
			require.Equal(t, tc.status, refusal.Status)
			require.Equal(t, tc.code, refusal.Code)
			require.Empty(t, issuer.requests)
		})
	}
	t.Run("deferred delete save fails", func(t *testing.T) {
		r, template, _ := c6Fixture(t, authz.ModeEnforce, c3Group, &c6Issuer{}, &c6Deployments{})
		template.Name = "not-stored"
		template.Status.Coordinator = &radappiov1alpha3.DeploymentCoordinatorStatus{}
		_, err := r.deleteUnavailable(t.Context(), template)
		require.Error(t, err)
		_, denied := errors.AsType[*authz.DeniedError](err)
		require.False(t, denied, "the save error is returned, not the denial")
	})
}

func TestSourceIssuerHTTP(t *testing.T) {
	var status int
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, "/base"+kubeauthz.SourceIssuePath, req.URL.Path)
		require.Equal(t, "api-version="+kubeauthz.SourceIssueAPIVersion, req.URL.RawQuery)
		require.Equal(t, "application/json", req.Header.Get("Content-Type"))
		var issue kubeauthz.SourceIssueRequest
		require.NoError(t, json.NewDecoder(req.Body).Decode(&issue))
		require.Equal(t, "template", issue.Source.Name)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	issuer, err := NewSourceIssuer(server.URL+"/base/", server.Client())
	require.NoError(t, err)
	request := kubeauthz.SourceIssueRequest{Source: kubeauthz.SourceIssueSource{Namespace: "team-a", Name: "template", UID: c3UID}}

	status, body = http.StatusOK, `{"recordId":"record-1","inputHash":"h"}`
	resp, err := issuer.IssueSource(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "record-1", resp.RecordID)

	for _, tc := range []struct {
		status     int
		body, code string
		reason     string
	}{
		{status: http.StatusForbidden, body: `{"error":{"code":"AuthorizationFailed","message":"no"}}`, code: v1.CodeAuthorizationFailed, reason: v1.CodeAuthorizationFailed},
		{status: http.StatusConflict, body: `{"error":{"code":"ExecutionRecordNotActive","message":"changed"}}`, code: v1.CodeExecutionRecordNotActive, reason: v1.CodeExecutionRecordNotActive},
		{status: http.StatusServiceUnavailable, body: `not json`, code: v1.CodeAuthorizationUnavailable, reason: v1.CodeAuthorizationUnavailable},
		{status: http.StatusInternalServerError, body: `{"error":{"code":"Internal"}}`, code: "Internal", reason: v1.CodeAuthorizationUnavailable},
	} {
		status, body = tc.status, tc.body
		_, err := issuer.IssueSource(t.Context(), request)
		var refusal *SourceIssueError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, tc.status, refusal.Status)
		require.Equal(t, tc.code, refusal.Code)
		require.Equal(t, tc.reason, issueReason(err))
	}

	status, body = http.StatusOK, `{"recordId":"`+strings.Repeat("x", maxIssueResponseBytes)+`"}`
	_, err = issuer.IssueSource(t.Context(), request)
	require.ErrorContains(t, err, "too large")
	status, body = http.StatusOK, `not json`
	_, err = issuer.IssueSource(t.Context(), request)
	require.ErrorContains(t, err, "decode execution record response")
	_, err = (&httpSourceIssuer{url: "http://[::1", client: server.Client(), timeout: time.Second}).IssueSource(t.Context(), request)
	require.Error(t, err)

	release := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(stalled.Close)
	t.Cleanup(func() { close(release) })
	slow, err := NewSourceIssuer(stalled.URL, stalled.Client())
	require.NoError(t, err)
	slow.(*httpSourceIssuer).timeout = 10 * time.Millisecond
	_, err = slow.IssueSource(t.Context(), request)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a stalled UCP must not hold the reconcile")

	for _, endpoint := range []string{"", "relative/path", "https://ucp.test/base?x=1"} {
		_, err := NewSourceIssuer(endpoint, server.Client())
		require.Error(t, err, endpoint)
	}
	_, err = NewSourceIssuer(server.URL, nil)
	require.Error(t, err)
}

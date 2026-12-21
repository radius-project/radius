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

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
)

const (
	directSecretStore = authorityScope + "/providers/Applications.Core/secretStores/creds"
	directApplication = authorityScope + "/providers/Applications.Core/applications/app"
	directEnvironment = authorityScope + "/providers/Applications.Core/environments/env"
)

// directRuntime is an enforce runtime whose router assigns containers and
// secret stores to testOwner and deployments to the deployment engine.
func directRuntime(t *testing.T) (*authorityFixture, *Runtime) {
	t.Helper()
	f, r := enforcedRuntime(t)
	r.options.Router = &routerFake{owners: map[string]string{
		"applications.core/containers":    testOwner,
		"applications.core/secretstores":  testOwner,
		"microsoft.resources/deployments": f.component,
	}}
	r.options.Environments = &fakeEnvironments{applicationEnvironment: directEnvironment}
	return f, r
}

func directRequest(ctx context.Context, method, path, body string) *http.Request {
	return httptest.NewRequest(method, "http://applications-rp"+path+"?api-version="+testAPIVersion, strings.NewReader(body)).WithContext(ctx)
}

func aliceContext(t *testing.T) context.Context { return requestHeaderContext(t, t.Context(), "alice") }

// In enforce, a user's direct write of a provider-owned resource is bound to a
// direct record that approves only that write and to one operation assigned
// to the owner and pinned to the exact request, which the envelope transport
// then delivers with the envelope. Synchronous (secret store) and
// asynchronous (container) writes are bound the same way.
func TestDirectWriteBound(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body, action string
		references                       []authorization.Check
	}{
		{"secret store put", http.MethodPut, directSecretStore, `{"properties":{"type":"generic"}}`, "Applications.Core/secretStores/write", nil},
		{"secret store patch", http.MethodPatch, directSecretStore, `{"properties":{}}`, "Applications.Core/secretStores/write", nil},
		{"secret store delete", http.MethodDelete, directSecretStore, "", "Applications.Core/secretStores/delete", nil},
		{"list secrets", http.MethodPost, directSecretStore + "/listSecrets", "", "Applications.Core/secretStores/listSecrets/action", nil},
		{"container put", http.MethodPut, authorityTarget, `{"properties":{"application":"` + directApplication + `"}}`, "Applications.Core/containers/write",
			[]authorization.Check{
				{Permission: "Applications.Core/applications/write", Target: strings.ToLower(directApplication)},
				{Permission: "Applications.Core/environments/use/action", Target: strings.ToLower(directEnvironment)},
			}},
		{"container patch", http.MethodPatch, authorityTarget, `{"properties":{"environment":"` + directEnvironment + `"}}`, "Applications.Core/containers/write",
			[]authorization.Check{{Permission: "Applications.Core/environments/use/action", Target: strings.ToLower(directEnvironment)}}},
		{"container delete", http.MethodDelete, authorityTarget, "", "Applications.Core/containers/delete", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := directRuntime(t)
			out, response := bindProxy(r, directRequest(aliceContext(t), tc.method, tc.path, tc.body))
			require.Nil(t, response)
			op := routedOp(out)
			require.NotNil(t, op)
			// The catalog check names the target in lower case.
			resource := strings.ToLower(strings.TrimSuffix(tc.path, "/listSecrets"))
			require.Equal(t, model.OperationApproval{
				ResourceID: resource, Action: tc.action, AssignedComponent: testOwner, InputHash: op.Approval.InputHash,
			}, op.Approval)
			require.Equal(t, 1, f.evaluations)
			require.Equal(t, append([]authorization.Check{{Permission: tc.action, Target: resource}}, tc.references...), f.policyChecks,
				"a direct write's body references are checked for the user, as a deployment's are")

			records := storedRecords(t, f.store)
			require.Len(t, records, 1)
			record := records[op.Envelope().RecordID]
			pair := []model.ActionTarget{{Action: tc.action, Target: resource}}
			require.True(t, record.Approval.Direct)
			require.Equal(t, testOwner, record.Approval.Submitter)
			require.Equal(t, pair, record.Approval.Bounds)
			require.Equal(t, pair, record.Approval.Routes)
			require.Empty(t, record.Approval.Application)
			require.Equal(t, f.now.Add(DefaultLifetime), record.ExpiresAt)
			require.Zero(t, record.PolicyGeneration)

			next, transport := deploymentTransport(t)
			_, err := transport.RoundTrip(out)
			require.NoError(t, err)
			var env model.Envelope
			require.NoError(t, json.Unmarshal(mustDecodeHeader(t, next.req.Header.Get(model.EnvelopeHeader)), &env))
			require.Equal(t, op.Envelope(), env)
			input, err := model.InputFromRequest(next.req, "", model.MaxRoutedBodyBytes)
			require.NoError(t, err)
			hash, err := input.Hash()
			require.NoError(t, err)
			require.Equal(t, op.Approval.InputHash, hash, "the provider re-derives the bound input")
			requireInputFields(t, f.store, op, next.req)
		})
	}
}

// A user's forced delete (rad resource delete --force) is bound with force,
// and the provider re-derives the same input from the delivered request, so
// the forced delete is admitted rather than refused as noncanonical input.
func TestDirectForceDeleteBound(t *testing.T) {
	f, r := directRuntime(t)
	req := directRequest(aliceContext(t), http.MethodDelete, authorityTarget, "")
	req.URL.RawQuery += "&force=true"
	out, response := bindProxy(r, req)
	require.Nil(t, response)
	op := routedOp(out)
	require.NotNil(t, op)
	require.Equal(t, "Applications.Core/containers/delete", op.Approval.Action)

	next, transport := deploymentTransport(t)
	_, err := transport.RoundTrip(out)
	require.NoError(t, err)
	input, err := model.InputFromRequest(next.req, "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	require.True(t, input.Force, "the provider receives the forced delete it was approved for")
	hash, err := input.Hash()
	require.NoError(t, err)
	require.Equal(t, op.Approval.InputHash, hash)
	requireInputFields(t, f.store, op, next.req)
}

// The credential broker scopes a direct record's tokens by the environment
// and application its body names, so a direct write is denied, and issues no
// record, unless the user may use every reference it names. A malformed
// reference is the caller's error, answered with 400 before the policy is
// asked.
func TestDirectWriteReferencesChecked(t *testing.T) {
	for _, tc := range []struct {
		name, method, body string
		deny               string
		status             int
		code               string
	}{
		{"put names an unusable environment", http.MethodPut, `{"properties":{"environment":"` + directEnvironment + `"}}`, directEnvironment, http.StatusForbidden, v1.CodeAuthorizationFailed},
		{"patch names an unwritable application", http.MethodPatch, `{"properties":{"application":"` + directApplication + `"}}`, directApplication, http.StatusForbidden, v1.CodeAuthorizationFailed},
		{"case variant of properties", http.MethodPut, `{"Properties":{"environment":"` + directEnvironment + `"}}`, directEnvironment, http.StatusForbidden, v1.CodeAuthorizationFailed},
		{"malformed reference", http.MethodPut, `{"properties":{"application":"/app"}}`, "", http.StatusBadRequest, v1.CodeInvalid},
		{"put names only an application in an unusable environment", http.MethodPut, `{"properties":{"application":"` + directApplication + `"}}`, directEnvironment, http.StatusForbidden, v1.CodeAuthorizationFailed},
		{"patch names only an application in an unusable environment", http.MethodPatch, `{"properties":{"application":"` + directApplication + `"}}`, directEnvironment, http.StatusForbidden, v1.CodeAuthorizationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := directRuntime(t)
			f.deniedTarget = tc.deny
			_, response := bindProxy(r, directRequest(aliceContext(t), tc.method, authorityTarget, tc.body))
			require.NotNil(t, response)
			rec := httptest.NewRecorder()
			require.NoError(t, response.Apply(t.Context(), rec, httptest.NewRequest(http.MethodGet, "/", nil)))
			requireHTTPCode(t, rec, tc.status, tc.code)
			require.Empty(t, storedRecords(t, f.store))
		})
	}
}

// The environment of an application a direct write names comes from the
// application's stored record. A missing application or an unreadable or
// invalid record denies the write before the policy is asked, and issues no
// record.
func TestDirectWriteApplicationEnvironment(t *testing.T) {
	body := `{"properties":{"application":"` + directApplication + `"}}`
	for _, tc := range []struct {
		name         string
		environments EnvironmentScopes
		status       int
		code         string
	}{
		{"no environment reader", nil, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable},
		{"missing application", &fakeEnvironments{applicationErr: ErrApplicationNotFound}, http.StatusBadRequest, v1.CodeInvalid},
		{"unreadable application", &fakeEnvironments{applicationErr: errors.New("downstream unavailable")}, http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable},
		{"application names no environment", &fakeEnvironments{}, http.StatusBadRequest, v1.CodeInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := directRuntime(t)
			r.options.Environments = tc.environments
			_, response := bindProxy(r, directRequest(aliceContext(t), http.MethodPut, authorityTarget, body))
			require.NotNil(t, response)
			rec := httptest.NewRecorder()
			require.NoError(t, response.Apply(t.Context(), rec, httptest.NewRequest(http.MethodGet, "/", nil)))
			requireHTTPCode(t, rec, tc.status, tc.code)
			require.Zero(t, f.evaluations)
			require.Empty(t, storedRecords(t, f.store))
		})
	}
}

// A direct write expands no work, so it is bound without the work adapter,
// which an installation without deployment-engine authentication leaves
// unset. Deployments still need it.
func TestDirectWriteBoundWithoutWork(t *testing.T) {
	_, r := directRuntime(t)
	r.options.Work = nil
	require.Error(t, r.Missing(APIIssue))

	out, response := bindProxy(r, directRequest(aliceContext(t), http.MethodPut, directSecretStore, `{"properties":{"type":"generic"}}`))
	require.Nil(t, response)
	op := routedOp(out)
	require.NotNil(t, op)
	require.Equal(t, testOwner, op.Approval.AssignedComponent)
}

// The provider cannot widen a direct operation: it cannot anchor callbacks on
// it, create children under it or nest a record beneath it.
func TestDirectRecordCannotBeWidened(t *testing.T) {
	f, r := directRuntime(t)
	out, response := bindProxy(r, directRequest(aliceContext(t), http.MethodPut, authorityTarget, `{}`))
	require.Nil(t, response)
	op, work := directWork(t, out)
	anchor := CallbackAnchor{Envelope: op.Envelope(), Attempt: claimWork(t, f, op, work)}

	ctx := componentContext(t.Context(), "applications-rp")
	cb, response := bindProxy(r, callbackRequest(t, ctx, anchor, `{"properties":{}}`))
	require.Nil(t, cb)
	requireHTTPCode(t, applyResponse(t, response), http.StatusForbidden, v1.CodeOperationNotAssigned)

	w := serve(t, r, ctx, http.MethodPost, "/records/"+op.Envelope().RecordID+"/nested", issueJSON(authorityTarget))
	requireHTTPCode(t, w, http.StatusForbidden, v1.CodeGrantScopeExceeded)
	require.Len(t, storedRecords(t, f.store), 1)
}

// Direct writes are approved only for an authenticated user that the user
// overlay allows; anything else persists nothing.
func TestDirectWriteDenied(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ctx    func(*testing.T) context.Context
		change func(*authorityFixture, *Runtime)
		status int
		code   string
		// revoked marks a failure after the record was created, which revokes it.
		revoked bool
	}{
		{name: "user policy denies", change: func(f *authorityFixture, _ *Runtime) { f.denied = true },
			status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
		{name: "user policy unavailable", change: func(f *authorityFixture, _ *Runtime) {
			f.policyErr = authorization.ErrAuthorizationUnavailable
		}, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "unauthenticated caller", ctx: func(t *testing.T) context.Context { return t.Context() },
			status: http.StatusUnauthorized, code: v1.CodeInvalidAuthenticationInfo},
		{name: "deployment engine without anchor", ctx: func(t *testing.T) context.Context { return componentContext(t.Context(), "bicep-de") },
			status: http.StatusForbidden, code: v1.CodeExecutionRecordNotActive},
		{name: "router unavailable", change: func(_ *authorityFixture, r *Runtime) {
			r.options.Router = &routerFake{err: authorization.ErrAuthorizationUnavailable}
		}, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "missing adapter", change: func(_ *authorityFixture, r *Runtime) { r.options.Catalog = nil },
			status: http.StatusServiceUnavailable, code: CodeExecutionAdapterUnavailable},
		{name: "isolation unknown", change: func(_ *authorityFixture, r *Runtime) { r.options.IsolationReadiness = nil },
			status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "operation not created", change: func(_ *authorityFixture, r *Runtime) {
			r.options.Store.db = &sourceFaultDB{Client: r.options.Store.db, save: "executionOperations"}
		}, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable, revoked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := directRuntime(t)
			if tc.change != nil {
				tc.change(f, r)
			}
			ctx := aliceContext(t)
			if tc.ctx != nil {
				ctx = tc.ctx(t)
			}
			out, response := bindProxy(r, directRequest(ctx, http.MethodPut, directSecretStore, `{}`))
			require.Nil(t, out)
			requireHTTPCode(t, applyResponse(t, response), tc.status, tc.code)
			records := storedRecords(t, f.store)
			if !tc.revoked {
				require.Empty(t, records)
				return
			}
			require.Len(t, records, 1)
			for _, record := range records {
				require.Equal(t, model.RecordRevoked, record.Status)
			}
		})
	}
}

// Writes UCP cannot attribute to a provider other than the deployment engine,
// reads, and writes from other verified components are forwarded unbound as
// before; the receiver decides.
func TestDirectWriteUnbound(t *testing.T) {
	for _, tc := range []struct {
		name, method, path string
		ctx                func(*testing.T) context.Context
	}{
		{"read", http.MethodGet, directSecretStore, aliceContext},
		{"unowned type", http.MethodPut, authorityScope + "/providers/Applications.Datastores/redisCaches/c", aliceContext},
		{"deployment engine owned delete", http.MethodDelete, deploymentTarget, aliceContext},
		{"collection post", http.MethodPost, authorityScope + "/providers/Applications.Core/secretStores", aliceContext},
		{"other plane", http.MethodPut, "/planes/aws/aws/accounts/1/regions/r/providers/AWS.S3/Bucket/b", aliceContext},
		{"other verified component", http.MethodPut, directSecretStore, func(t *testing.T) context.Context {
			return componentContext(t.Context(), "dynamic-rp")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := directRuntime(t)
			req := directRequest(tc.ctx(t), tc.method, tc.path, "")
			out, response := bindProxy(r, req)
			require.Nil(t, response)
			require.Same(t, req, out)
			require.Zero(t, f.evaluations)
			require.Empty(t, storedRecords(t, f.store))
		})
	}
}

// Outside enforce a direct write is forwarded unbound. dryRun logs the
// decision enforce would make; off does not look at the write.
func TestDirectWriteOutsideEnforce(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       authz.Mode
		denied     bool
		wantLog    bool
		wouldIssue bool
	}{
		{"dry run allowed", authz.ModeDryRun, false, true, true},
		{"dry run denied", authz.ModeDryRun, true, true, false},
		{"off", authz.ModeOff, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := directRuntime(t)
			r.options.ComponentMode = tc.mode
			f.denied = tc.denied
			logCore, logs := observer.New(zap.InfoLevel)
			ctx := logr.NewContext(aliceContext(t), zapr.NewLogger(zap.New(logCore)))
			req := directRequest(ctx, http.MethodPut, directSecretStore, `{}`)
			out, response := bindProxy(r, req)
			require.Nil(t, response)
			require.Same(t, req, out)
			require.Empty(t, storedRecords(t, f.store))
			previews := logs.FilterMessage("Execution approval preview").FilterField(zap.Bool("direct", true))
			if !tc.wantLog {
				require.Zero(t, previews.Len())
				return
			}
			require.Equal(t, 1, previews.Len())
			require.Equal(t, tc.wouldIssue, previews.All()[0].ContextMap()["wouldIssue"])
		})
	}
}

// directWork is the work the provider derives from out's direct operation.
func directWork(t *testing.T, out *http.Request) (*model.Operation, model.RoutedWork) {
	t.Helper()
	op := routedOp(out)
	require.NotNil(t, op)
	input, err := model.InputFromRequest(out, "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	return op, model.RoutedWork{ResourceID: op.Approval.ResourceID, Action: op.Approval.Action, Input: input}
}

// claimWork claims op for testOwner, as the provider's frontend ingress does.
func claimWork(t *testing.T, f *authorityFixture, op *model.Operation, work model.RoutedWork) model.Attempt {
	t.Helper()
	claim, err := f.store.ClaimOperation(t.Context(), op.Envelope(), testOwner, work, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, claim.Outcome)
	return claim.Attempt()
}

func requireDirectState(t *testing.T, f *authorityFixture, op *model.Operation, status model.OperationStatus, recordStatus model.RecordStatus) {
	t.Helper()
	read, err := f.store.GetOperation(t.Context(), op.RecordID, op.ID)
	require.NoError(t, err)
	require.Equal(t, status, read.Operation.Status)
	require.Equal(t, recordStatus, read.Record.Status)
}

// Each direct write has its own record and operation, so an earlier write's
// operation, even one whose lease its provider still holds, never blocks a
// later direct write, an asynchronous write or a deployment's write of the
// same resource. This is the regression suite's create, update, listSecrets,
// delete and recreate of one secret store.
func TestDirectWritesOfTheSameResource(t *testing.T) {
	steps := []struct{ method, path, body string }{
		{http.MethodPut, directSecretStore, `{"properties":{"type":"generic"}}`},
		{http.MethodPut, directSecretStore, `{"properties":{"type":"generic","data":{}}}`},
		{http.MethodPost, directSecretStore + "/listSecrets", ""},
		{http.MethodDelete, directSecretStore, ""},
		{http.MethodPut, directSecretStore, `{"properties":{"type":"generic"}}`},
	}
	t.Run("while earlier operations are held", func(t *testing.T) {
		f, r := directRuntime(t)
		var held []*model.Operation
		for _, step := range steps {
			out, response := bindProxy(r, directRequest(aliceContext(t), step.method, step.path, step.body))
			require.Nil(t, response)
			op, work := directWork(t, out)
			claimWork(t, f, op, work)
			held = append(held, op)
		}
		// A deployment's operation on the same resource is claimed too.
		target := strings.ToLower(directSecretStore)
		action := "Applications.Core/secretStores/write"
		bound := []model.ActionTarget{{Action: action, Target: target}}
		record, etag, err := f.store.CreateRecord(t.Context(), model.Approval{
			Subject: "user", Submitter: f.component, Application: "/app", Environment: "/env", TemplateDigest: "sha256:fixture",
			Actions: []string{action}, Targets: []string{target}, Bounds: bound, Routes: bound,
		}, f.now.Add(DefaultLifetime))
		require.NoError(t, err)
		input := model.Input{Method: http.MethodPut, Path: directSecretStore, APIVersion: testAPIVersion, Body: []byte(`{}`)}
		binding, err := model.BindInput(target, action, testOwner, input)
		require.NoError(t, err)
		op, _, err := f.store.CreateOperation(t.Context(), record.ID, etag, binding)
		require.NoError(t, err)
		claimWork(t, f, op, model.RoutedWork{ResourceID: target, Action: action, Input: input})
		for _, op := range held {
			requireDirectState(t, f, op, model.OperationRunning, model.RecordActive)
		}
	})

	t.Run("answered synchronously", func(t *testing.T) {
		f, r := directRuntime(t)
		for _, step := range steps {
			out, response := bindProxy(r, directRequest(aliceContext(t), step.method, step.path, step.body))
			require.Nil(t, response)
			op, work := directWork(t, out)
			claimWork(t, f, op, work)
			_, transport := deploymentTransport(t)
			resp, err := transport.RoundTrip(out)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			requireDirectState(t, f, op, model.OperationSucceeded, model.RecordClosed)
		}
		require.Len(t, storedRecords(t, f.store), len(steps))
	})
}

// A synchronous direct write ends with its provider's response: the
// operation takes the response's outcome and the record is closed. A write
// handed to the provider's worker ends when the worker completes it, and an
// unknown outcome changes nothing, so the record expires.
func TestDirectWriteEnds(t *testing.T) {
	async := http.Header{"Azure-Asyncoperation": {"http://applications-rp" + authorityScope + "/providers/Applications.Core/locations/global/operationStatuses/1"}}
	for _, tc := range []struct {
		name    string
		claim   bool
		release bool
		next    recordingTransport
		op      model.OperationStatus
		record  model.RecordStatus
	}{
		{name: "succeeded", claim: true, next: recordingTransport{status: http.StatusOK}, op: model.OperationSucceeded, record: model.RecordClosed},
		{name: "created", claim: true, next: recordingTransport{status: http.StatusCreated}, op: model.OperationSucceeded, record: model.RecordClosed},
		{name: "rejected by the provider", claim: true, next: recordingTransport{status: http.StatusBadRequest}, op: model.OperationFailed, record: model.RecordClosed},
		{name: "denied before claim", next: recordingTransport{status: http.StatusForbidden}, op: model.OperationFailed, record: model.RecordClosed},
		{name: "unknown outcome", claim: true, next: recordingTransport{err: context.DeadlineExceeded}, op: model.OperationRunning, record: model.RecordActive},
		{name: "accepted", claim: true, next: recordingTransport{status: http.StatusAccepted}, op: model.OperationRunning, record: model.RecordActive},
		{name: "handed to the worker", claim: true, release: true, next: recordingTransport{status: http.StatusCreated, header: async},
			op: model.OperationQueued, record: model.RecordActive},
		{name: "handed off without a status header", claim: true, release: true, next: recordingTransport{status: http.StatusOK},
			op: model.OperationQueued, record: model.RecordActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, r := directRuntime(t)
			out, response := bindProxy(r, directRequest(aliceContext(t), http.MethodPut, authorityTarget, `{}`))
			require.Nil(t, response)
			op, work := directWork(t, out)
			if tc.claim {
				attempt := claimWork(t, f, op, work)
				if tc.release {
					require.NoError(t, f.store.ReleaseLease(t.Context(), op.Envelope(), testOwner, attempt))
				}
			}
			next := tc.next
			transport, err := NewEnvelopeTransport(&next, "radius-system", []string{"applications-rp"})
			require.NoError(t, err)
			_, _ = transport.RoundTrip(out)
			requireDirectState(t, f, op, tc.op, tc.record)
			if !tc.release {
				return
			}
			// The worker claims and completes the operation, which closes the record.
			attempt := claimWork(t, f, op, work)
			_, err = f.store.CompleteOperation(t.Context(), op.Envelope(), testOwner, attempt, model.OperationSucceeded, nil)
			require.NoError(t, err)
			requireDirectState(t, f, op, model.OperationSucceeded, model.RecordClosed)
		})
	}
}

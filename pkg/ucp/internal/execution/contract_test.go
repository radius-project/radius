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
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/proxy"
	"github.com/stretchr/testify/require"
)

// asyncStatusPath is the status resource the applications RP names for an
// accepted write.
const asyncStatusPath = "/planes/radius/local/providers/Applications.Core/locations/global/operationStatuses/op-1"

const nestedDeploymentPath = authorityScope + "/providers/Microsoft.Resources/deployments/child"

const statusPlane = "/planes/radius/local"

// statusMount is the path prefix the UCP frontend serves planes under.
const statusMount = "/apis/api.ucp.dev/v1alpha3"

const asyncResultPath = "/planes/radius/local/providers/Applications.Core/locations/global/operationResults/op-1"

func TestWriteOutcome(t *testing.T) {
	t.Parallel()
	async := func(status int, name, value string) *http.Response {
		header := http.Header{}
		header.Set(name, value)
		return &http.Response{StatusCode: status, Header: header}
	}
	for name, tc := range map[string]struct {
		resp   *http.Response
		err    error
		status model.OperationStatus
		paths  []string
	}{
		"ok":                    {resp: &http.Response{StatusCode: http.StatusOK}, status: model.OperationSucceeded},
		"created":               {resp: &http.Response{StatusCode: http.StatusCreated}, status: model.OperationSucceeded},
		"no content":            {resp: &http.Response{StatusCode: http.StatusNoContent}, status: model.OperationSucceeded},
		"server error":          {resp: &http.Response{StatusCode: http.StatusInternalServerError}, status: model.OperationFailed},
		"rejected":              {resp: &http.Response{StatusCode: http.StatusBadRequest}, status: model.OperationFailed},
		"redirect":              {resp: &http.Response{StatusCode: http.StatusTemporaryRedirect}, status: model.OperationFailed},
		"transport error":       {err: errors.New("reset")},
		"pre-send refusal":      {err: ErrEnvelopeBindingMismatch, status: model.OperationFailed},
		"invalid binding":       {err: ErrEnvelopeBindingInvalid, status: model.OperationFailed},
		"no response":           {},
		"async header":          {resp: async(http.StatusCreated, "Azure-AsyncOperation", "http://applications-rp"+asyncStatusPath+"?api-version=x"), paths: []string{asyncStatusPath}},
		"location header":       {resp: async(http.StatusAccepted, "Location", "https://ucp/apis/api.ucp.dev/v1alpha3"+asyncStatusPath), paths: []string{asyncStatusPath}},
		"plane-relative header": {resp: async(http.StatusAccepted, "Location", "http://applications-rp"+strings.TrimPrefix(asyncStatusPath, statusPlane)+"?api-version=x"), paths: []string{asyncStatusPath}},
		"non-status header":     {resp: async(http.StatusAccepted, "Location", "http://applications-rp"+authorityTarget), status: model.OperationSucceeded},
		"ok async header":       {resp: async(http.StatusOK, "Azure-AsyncOperation", "http://applications-rp"+asyncStatusPath), paths: []string{asyncStatusPath}},
	} {
		status, paths := writeOutcome(tc.resp, tc.err, statusMount, statusPlane)
		require.Equal(t, tc.status, status, name)
		require.Equal(t, tc.paths, paths, name)
	}
}

// statusPath records the path the proxy's header rewrite gives the client,
// and only for a structural status resource.
func TestStatusPath(t *testing.T) {
	t.Parallel()
	relative := strings.TrimPrefix(asyncStatusPath, statusPlane)
	for value, want := range map[string]string{
		"http://applications-rp" + asyncStatusPath + "?api-version=x":                                                             asyncStatusPath,
		"/apis/api.ucp.dev/v1alpha3" + nestedDeploymentPath + "/operationStatuses/1":                                              nestedDeploymentPath + "/operationStatuses/1",
		"http://de" + nestedDeploymentPath + "/deploymentOperationStatuses/1":                                                     "",
		"http://applications-rp" + statusPlane + "/resourceGroups/planes/providers/Applications.Core/containers/web/operations/1": statusPlane + "/resourceGroups/planes/providers/Applications.Core/containers/web/operations/1",
		"http://applications-rp/provider" + asyncStatusPath:                                                                       "",
		"http://applications-rp/apis/api.ucp.dev/v1alpha2" + asyncStatusPath:                                                      "",
		"http://applications-rp" + relative + "?api-version=x":                                                                    asyncStatusPath,
		relative: asyncStatusPath,
		"http://applications-rp" + authorityTarget + "/operations/1":                                                            authorityTarget + "/operations/1",
		"http://applications-rp" + asyncResultPath:                                                                              asyncResultPath,
		"http://applications-rp" + authorityTarget:                                                                              "",
		"http://applications-rp/providers/Applications.Core/locations/global/operationStatuses":                                 "",
		"http://applications-rp" + asyncStatusPath[:len(asyncStatusPath)-4] + "%2Fop-1":                                         "",
		"http://applications-rp" + statusPlane + "/resourceGroups/operationStatuses/providers/Applications.Core/containers/web": "",
		"http://applications-rp/planes/radius/other/providers/Applications.Core/locations/global/operationStatuses/op-1":        "",
		"providers/Applications.Core/locations/global/operationStatuses/op-1":                                                   "",
		"":         "",
		"::bad::/": "",
	} {
		got, ok := statusPath(value, statusMount, statusPlane)
		require.Equal(t, want != "", ok, value)
		require.Equal(t, want, got, value)
	}
}

// A poll ends an operation only on evidence the operation ended: a terminal
// status document, a completed result, or a status resource that no longer
// exists. A retryable error or an unreadable document leaves it open.
func TestPollOutcome(t *testing.T) {
	t.Parallel()
	body := func(status int, s string) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(s))}
	}
	oversized := `{"status":"Running","pad":"` + strings.Repeat("x", maxStatusBodyBytes) + `"}`
	for name, tc := range map[string]struct {
		resp  *http.Response
		err   error
		path  string
		paths []string
		want  model.OperationStatus
	}{
		"transport error":    {err: errors.New("reset")},
		"accepted":           {resp: body(http.StatusAccepted, `{"status":"Succeeded"}`)},
		"redirect":           {resp: body(http.StatusFound, "")},
		"running":            {resp: body(http.StatusOK, `{"status":"Running"}`)},
		"succeeded":          {resp: body(http.StatusOK, `{"status":"Succeeded"}`), want: model.OperationSucceeded},
		"failed":             {resp: body(http.StatusOK, `{"status":"failed"}`), want: model.OperationFailed},
		"canceled":           {resp: body(http.StatusOK, `{"status":"Canceled"}`), want: model.OperationCancelled},
		"cancelled":          {resp: body(http.StatusOK, `{"status":"Cancelled"}`), want: model.OperationCancelled},
		"no status":          {resp: body(http.StatusOK, `{"id":"x"}`)},
		"malformed":          {resp: body(http.StatusOK, `{"status":"Succ`)},
		"empty status":       {resp: body(http.StatusNoContent, "")},
		"oversized running":  {resp: body(http.StatusOK, oversized)},
		"not found":          {resp: body(http.StatusNotFound, ""), want: model.OperationFailed},
		"gone":               {resp: body(http.StatusGone, ""), want: model.OperationFailed},
		"throttled":          {resp: body(http.StatusTooManyRequests, "")},
		"unavailable":        {resp: body(http.StatusServiceUnavailable, "")},
		"result":             {resp: body(http.StatusOK, `{"id":"x"}`), path: asyncResultPath, want: model.OperationSucceeded},
		"empty result":       {resp: body(http.StatusNoContent, ""), path: asyncResultPath, want: model.OperationSucceeded},
		"result with status": {resp: body(http.StatusNoContent, ""), path: asyncResultPath, paths: []string{asyncStatusPath, asyncResultPath}},
		"failed result":      {resp: body(http.StatusOK, `{"status":"Failed"}`), path: asyncResultPath, want: model.OperationFailed},
		"running result":     {resp: body(http.StatusAccepted, ""), path: asyncResultPath},
		"blank result":       {resp: body(http.StatusOK, " \n"), path: asyncResultPath, want: model.OperationSucceeded},
		"truncated result":   {resp: body(http.StatusOK, `{"status":"Failed`), path: asyncResultPath},
		"malformed result":   {resp: body(http.StatusOK, `not json`), path: asyncResultPath},
		"non-object result":  {resp: body(http.StatusOK, `[]`), path: asyncResultPath},
		"null result":        {resp: body(http.StatusOK, `null`), path: asyncResultPath},
		"oversized result":   {resp: body(http.StatusOK, oversized), path: asyncResultPath},
		"unreadable result":  {resp: &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(errors.New("reset")))}, path: asyncResultPath},
	} {
		path, paths := tc.path, tc.paths
		if path == "" {
			path = asyncStatusPath
		}
		if paths == nil {
			paths = []string{path}
		}
		require.Equal(t, tc.want, pollOutcome(t.Context(), tc.resp, tc.err, path, paths), name)
	}

	for _, s := range []string{`{"status":"Succeeded","properties":{}}`, oversized} {
		resp := body(http.StatusOK, s)
		pollOutcome(t.Context(), resp, nil, asyncStatusPath, []string{asyncStatusPath})
		restored, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, s, string(restored), "the caller still reads the whole body")
	}

	// A status or result body that stalls is abandoned at the finalizer's
	// deadline and leaves the operation open.
	for _, path := range []string{asyncStatusPath, asyncResultPath} {
		reader, writer := io.Pipe()
		t.Cleanup(func() { _ = writer.Close() })
		go func() { _, _ = writer.Write([]byte(`{"status":"Succeeded"`)) }()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		done := make(chan model.OperationStatus, 1)
		stalled := &http.Response{StatusCode: http.StatusOK, Body: reader}
		go func() { done <- pollOutcome(ctx, stalled, nil, path, []string{path}) }()
		select {
		case got := <-done:
			require.Empty(t, got, path)
		case <-time.After(10 * time.Second):
			require.FailNow(t, "a stalled body held the finalizer past its deadline", path)
		}
		cancel()
		_, err := io.ReadAll(stalled.Body)
		require.Error(t, err, "the caller sees the abandoned body fail")
	}
}

// A callback's step is its record, route and approved body. A body that
// already completed on its route is never forwarded again, and an older body
// cannot follow a newer one, so a redelivery cannot overwrite later work. A
// body whose last attempt failed may retry while it is still the route's
// latest work.
func TestCallbackRedelivery(t *testing.T) {
	const bodyA, bodyB = `{"properties":{"a":1}}`, `{"properties":{"b":1}}`
	type step struct {
		body     string
		status   int
		admitted bool
	}
	for name, steps := range map[string][]step{
		"completed body is not forwarded again": {
			{bodyA, http.StatusOK, true}, {bodyA, http.StatusOK, false}},
		"older body cannot overwrite newer": {
			{bodyA, http.StatusOK, true}, {bodyB, http.StatusOK, true}, {bodyA, http.StatusOK, false}, {bodyB, http.StatusOK, false}},
		"failed body retries while latest": {
			{bodyA, http.StatusServiceUnavailable, true}, {bodyA, http.StatusOK, true}, {bodyA, http.StatusOK, false}},
		"failed body cannot follow newer": {
			{bodyA, http.StatusServiceUnavailable, true}, {bodyB, http.StatusOK, true}, {bodyA, http.StatusOK, false}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newContractHarness(t)
			record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
			anchor := rootAnchor(t, h.r.options.Store, record.ID)
			calls := 0
			var ids []string
			for i, st := range steps {
				*h.next = recordingTransport{status: st.status}
				out, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, st.body))
				if !st.admitted {
					require.Nil(t, out, "step %d", i)
					require.Equal(t, http.StatusConflict, status, "step %d: %s", i, code)
					require.Equal(t, v1.CodeConflict, code)
					require.Zero(t, h.next.calls, "step %d is not forwarded", i)
					continue
				}
				require.NotNil(t, out, "step %d: %d %s", i, status, code)
				require.Equal(t, 1, h.next.calls)
				calls++
				ids = append(ids, routedOp(out).ID)
			}
			require.Len(t, slices.Compact(slices.Clone(ids)), calls, "each forwarded attempt has its own operation")
		})
	}

	t.Run("completed nested deployment is not reissued", func(t *testing.T) {
		h, _, anchor := nestedHarness(t)
		out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
		require.NotNil(t, out, "%d %s", status, code)
		preflights := len(h.f.expanded)
		*h.next = recordingTransport{}
		out, status, code = h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
		require.Nil(t, out)
		require.Equal(t, http.StatusConflict, status, code)
		require.Zero(t, h.next.calls)
		require.Len(t, h.f.expanded, preflights, "a completed nested deployment gets no new nested record")
	})
}

// contractHarness drives callbacks through BindProxyRequest and the envelope
// transport as the proxy does.
type contractHarness struct {
	f         *authorityFixture
	r         *Runtime
	next      *recordingTransport
	transport http.RoundTripper
	submitter context.Context
}

func newContractHarness(t *testing.T) *contractHarness {
	t.Helper()
	f, r := enforcedRuntime(t)
	next := &recordingTransport{}
	transport, err := NewEnvelopeTransport(next, "radius-system", []string{"applications-rp", "dynamic-rp", "bicep-de"})
	require.NoError(t, err)
	return &contractHarness{f: f, r: r, next: next, transport: transport, submitter: componentContext(t.Context(), "bicep-de")}
}

// stamped returns a request the submitter makes under anchor.
func stamped(t *testing.T, ctx context.Context, anchor CallbackAnchor, method, url, body string) *http.Request {
	t.Helper()
	req := callbackRequest(t, ctx, anchor, body)
	out := httptest.NewRequest(method, url, strings.NewReader(body)).WithContext(ctx)
	out.Header = req.Header
	return out
}

// send binds req and, when admitted, forwards it. It returns the bound
// request, or the denial's status and code.
func (h *contractHarness) send(t *testing.T, req *http.Request) (*http.Request, int, string) {
	t.Helper()
	out, response := bindProxy(h.r, req)
	if response != nil {
		status, code := denialOf(t, h.submitter, response)
		return nil, status, code
	}
	_, _ = h.transport.RoundTrip(out)
	return out, 0, ""
}

func denialOf(t *testing.T, ctx context.Context, response rest.Response) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	require.NoError(t, response.Apply(ctx, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
	var body v1.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	require.NotNil(t, body.Error)
	return rec.Code, body.Error.Code
}

// nextBody is a second callback body for the route the tests write, so a
// probe that the route is released is not a redelivery of the first body.
const nextBody = `{"properties":{"next":1}}`

// UCP finalizes a callback operation from its provider's response, so the
// one-open-operation rule makes a retry wait only while the earlier attempt
// is in flight.
func TestCallbackOperationFinalization(t *testing.T) {
	putBody := func(h *contractHarness, t *testing.T, anchor CallbackAnchor, body string) (*model.Operation, int, string) {
		out, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, body))
		if out == nil {
			return nil, status, code
		}
		op := routedOp(out)
		require.NotNil(t, op)
		return stored(t, h.r.options.Store, op.Envelope()).Operation, 0, ""
	}
	put := func(h *contractHarness, t *testing.T, anchor CallbackAnchor) (*model.Operation, int, string) {
		return putBody(h, t, anchor, `{"properties":{}}`)
	}
	for name, tc := range map[string]struct {
		next func(*recordingTransport)
		want model.OperationStatus
	}{
		"succeeded":       {func(n *recordingTransport) {}, model.OperationSucceeded},
		"no content":      {func(n *recordingTransport) { n.status = http.StatusNoContent }, model.OperationSucceeded},
		"rejected":        {func(n *recordingTransport) { n.status = http.StatusBadRequest }, model.OperationFailed},
		"server error":    {func(n *recordingTransport) { n.status = http.StatusBadGateway }, model.OperationFailed},
		"transport error": {func(n *recordingTransport) { n.err = errors.New("reset") }, model.OperationQueued},
	} {
		t.Run(name, func(t *testing.T) {
			h := newContractHarness(t)
			record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
			anchor := rootAnchor(t, h.r.options.Store, record.ID)
			tc.next(h.next)
			op, _, _ := put(h, t, anchor)
			require.Equal(t, tc.want, op.Status)
			*h.next = recordingTransport{}
			retry, status, code := put(h, t, anchor)
			if !op.Final() {
				require.Nil(t, retry)
				require.Equal(t, http.StatusConflict, status, code)
				require.Zero(t, h.next.calls)
				return
			}
			if op.Status == model.OperationSucceeded {
				require.Nil(t, retry, "a completed body is not forwarded again")
				require.Equal(t, http.StatusConflict, status, code)
				require.Zero(t, h.next.calls)
				retry, status, code = putBody(h, t, anchor, nextBody)
			}
			require.NotNil(t, retry, "a retry after a final response is admitted: %d %s", status, code)
			require.NotEqual(t, op.ID, retry.ID)
		})
	}

	t.Run("pre-send refusal releases route", func(t *testing.T) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		out, response := bindProxy(h.r, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
		require.Nil(t, response)
		op := routedOp(out)
		out.URL.Host = "dynamic-rp"
		_, err := h.transport.RoundTrip(out)
		require.ErrorIs(t, err, ErrEnvelopeBindingMismatch)
		require.Zero(t, h.next.calls)
		require.Equal(t, model.OperationFailed, stored(t, h.r.options.Store, op.Envelope()).Operation.Status)
		retry, response := bindProxy(h.r, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
		require.Nil(t, response)
		require.NotEqual(t, op.ID, routedOp(retry).ID)
	})

	t.Run("claim survives HTTP outcome", func(t *testing.T) {
		for _, scenario := range []string{
			"lost reply", "terminal reply", "nested lost reply",
			"completed before accepted reply", "failed before accepted reply",
			"completed after accepted reply", "failed after accepted reply",
		} {
			t.Run(scenario, func(t *testing.T) {
				accepted := strings.Contains(scenario, "accepted")
				completeBefore := strings.Contains(scenario, "before")
				finalState := model.OperationSucceeded
				if strings.HasPrefix(scenario, "failed") {
					finalState = model.OperationFailed
				}
				holderResult := json.RawMessage(`{"holder":"result"}`)
				h := newContractHarness(t)
				record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
				anchor := rootAnchor(t, h.r.options.Store, record.ID)
				component := testOwner
				request := callbackRequest(t, h.submitter, anchor, `{"properties":{}}`)
				nested := strings.HasPrefix(scenario, "nested")
				if nested {
					h, record, anchor = nestedHarness(t)
					component = h.f.component
					request = nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody)
				}
				type received struct {
					claim *Claim
					err   error
				}
				results := make(chan received, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					envelope, err := model.EnvelopeFromHeader(req.Header)
					if err != nil {
						results <- received{err: err}
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					read, err := h.r.options.Store.GetOperation(req.Context(), envelope.RecordID, envelope.OperationID)
					if err != nil {
						results <- received{err: err}
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					input, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
					if err != nil {
						results <- received{err: err}
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					claim, err := h.r.options.Store.ClaimOperation(req.Context(), envelope, component,
						model.RoutedWork{ResourceID: read.Operation.Approval.ResourceID, Action: read.Operation.Approval.Action, Input: input}, DefaultLeaseDuration)
					if err == nil && completeBefore {
						_, err = h.r.options.Store.CompleteOperation(req.Context(), envelope, component, claim.Attempt(), finalState, holderResult)
					}
					results <- received{claim: claim, err: err}
					if accepted {
						w.Header().Set("Azure-AsyncOperation", "http://applications-rp"+asyncStatusPath)
						w.WriteHeader(http.StatusAccepted)
						return
					}
					if scenario == "terminal reply" {
						w.WriteHeader(http.StatusOK)
						return
					}
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
				}))
				t.Cleanup(server.Close)
				next := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
				}}
				t.Cleanup(next.CloseIdleConnections)
				transport, err := NewEnvelopeTransport(next, "radius-system", []string{"applications-rp", "bicep-de"})
				require.NoError(t, err)
				out, response := bindProxy(h.r, request)
				require.Nil(t, response)
				resp, err := transport.RoundTrip(out)
				if scenario == "terminal reply" || accepted {
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
				} else {
					require.Error(t, err)
				}
				var result received
				select {
				case result = <-results:
				default:
					t.Fatal("the receiver did not attempt a claim")
				}
				require.NoError(t, result.err)
				require.Equal(t, ClaimAcquired, result.claim.Outcome)
				op := stored(t, h.r.options.Store, result.claim.Operation.Envelope()).Operation
				if accepted {
					if !completeBefore {
						_, err = h.r.options.Store.CompleteOperation(t.Context(), op.Envelope(), component, result.claim.Attempt(), finalState, holderResult)
						require.NoError(t, err)
						op = stored(t, h.r.options.Store, op.Envelope()).Operation
					}
					require.Equal(t, finalState, op.Status)
					require.JSONEq(t, string(holderResult), string(op.Result))
					require.Equal(t, result.claim.Operation.Lease, op.Lease)
					require.Equal(t, []string{asyncStatusPath}, op.StatusPaths)
					h.next.body = `{"status":"Succeeded"}`
					poll := stamped(t, h.submitter, anchor, http.MethodGet, "http://applications-rp"+asyncStatusPath+"?api-version="+testAPIVersion, "")
					out, status, code := h.send(t, poll)
					require.NotNil(t, out, "%d %s", status, code)
					require.Equal(t, 1, h.next.calls)
					poll = stamped(t, h.submitter, anchor, http.MethodGet, "http://applications-rp"+asyncStatusPath+"-unrecorded?api-version="+testAPIVersion, "")
					out, status, code = h.send(t, poll)
					require.Nil(t, out)
					require.Equal(t, http.StatusForbidden, status, code)
					require.Equal(t, 1, h.next.calls)
					after := stored(t, h.r.options.Store, op.Envelope()).Operation
					require.Equal(t, finalState, after.Status)
					require.JSONEq(t, string(holderResult), string(after.Result))
					return
				}
				require.Equal(t, model.OperationRunning, op.Status)
				require.Equal(t, result.claim.Operation.Lease, op.Lease)
				current, _, err := h.r.options.Store.GetRecord(t.Context(), op.RecordID)
				require.NoError(t, err)
				require.Equal(t, model.RecordActive, current.Status)
				if nested {
					ops := callbackOps(t, h.r.options.Store, record.ID, anchor.Envelope.OperationID)
					require.Len(t, ops, 1)
					require.Equal(t, model.OperationQueued, ops[0].Status)
				}
				retry := callbackRequest(t, h.submitter, anchor, `{"properties":{}}`)
				if nested {
					retry = nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody)
				}
				_, response = bindProxy(h.r, retry)
				require.NotNil(t, response)
				status, code := denialOf(t, h.submitter, response)
				require.Equal(t, http.StatusConflict, status, code)
				_, err = h.r.options.Store.CompleteOperation(t.Context(), op.Envelope(), component, result.claim.Attempt(), model.OperationSucceeded, nil)
				require.NoError(t, err)
				if !nested {
					// A redelivery of the completed body is not forwarded
					// again, so it gets no new operation the receiver would
					// run.
					_, response = bindProxy(h.r, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
					require.NotNil(t, response, "a completed body is not forwarded again")
					status, code = denialOf(t, h.submitter, response)
					require.Equal(t, http.StatusConflict, status, code)
					_, response = bindProxy(h.r, callbackRequest(t, h.submitter, anchor, nextBody))
					require.Nil(t, response, "only the holder's completion releases running work")
				}
			})
		}
	})

	t.Run("released claim survives HTTP outcome", func(t *testing.T) {
		for _, scenario := range []string{"503 lost release acknowledgement", "400", "200", "204", "transport error", "poll 404", "poll 410", "poll succeeded", "poll failed"} {
			t.Run(scenario, func(t *testing.T) {
				h := newContractHarness(t)
				record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
				anchor := rootAnchor(t, h.r.options.Store, record.ID)
				out, response := bindProxy(h.r, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
				require.Nil(t, response)
				op := routedOp(out)
				input, err := model.InputFromRequest(out, "", model.MaxRoutedBodyBytes)
				require.NoError(t, err)
				work := model.RoutedWork{ResourceID: op.Approval.ResourceID, Action: op.Approval.Action, Input: input}
				s := unwrapStore(h.r.options.Store)
				claim, err := s.ClaimOperation(t.Context(), op.Envelope(), testOwner, work, DefaultLeaseDuration)
				require.NoError(t, err)
				require.Equal(t, ClaimAcquired, claim.Outcome)
				if strings.Contains(scenario, "lost release") {
					db := &callbackAckLossDB{Client: s.db, anchorID: anchor.Envelope.OperationID, fail: errors.New("release committed but acknowledgement lost")}
					s.db = db
					require.ErrorContains(t, s.ReleaseLease(t.Context(), op.Envelope(), testOwner, claim.Attempt()), "release committed but acknowledgement lost")
					require.Nil(t, db.fail)
					s.db = db.Client
				} else {
					require.NoError(t, s.ReleaseLease(t.Context(), op.Envelope(), testOwner, claim.Attempt()))
				}
				released := stored(t, s, op.Envelope()).Operation
				require.Equal(t, model.OperationQueued, released.Status)
				if strings.HasPrefix(scenario, "poll") {
					h.next.status = http.StatusAccepted
					h.next.header = http.Header{"Azure-Asyncoperation": {"http://applications-rp" + asyncStatusPath}}
				} else {
					switch scenario {
					case "503 lost release acknowledgement":
						h.next.status = http.StatusServiceUnavailable
					case "400":
						h.next.status = http.StatusBadRequest
					case "204":
						h.next.status = http.StatusNoContent
					case "transport error":
						h.next.err = errors.New("reply lost")
					}
				}
				resp, err := h.transport.RoundTrip(out)
				if scenario == "transport error" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
				}
				if strings.HasPrefix(scenario, "poll") {
					*h.next = recordingTransport{}
					switch scenario {
					case "poll 404":
						h.next.status = http.StatusNotFound
					case "poll 410":
						h.next.status = http.StatusGone
					case "poll succeeded":
						h.next.body = `{"status":"Succeeded"}`
					case "poll failed":
						h.next.body = `{"status":"Failed"}`
					}
					poll, status, code := h.send(t, stamped(t, h.submitter, anchor, http.MethodGet,
						"http://applications-rp"+asyncStatusPath+"?api-version="+testAPIVersion, ""))
					require.NotNil(t, poll, "%d %s", status, code)
				}
				after := stored(t, s, op.Envelope()).Operation
				require.Equal(t, model.OperationQueued, after.Status)
				require.Equal(t, released.Lease, after.Lease)
				_, response = bindProxy(h.r, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
				require.NotNil(t, response)
				status, code := denialOf(t, h.submitter, response)
				require.Equal(t, http.StatusConflict, status, code)
				worker, err := s.ClaimOperation(t.Context(), op.Envelope(), testOwner, work, DefaultLeaseDuration)
				require.NoError(t, err)
				require.Equal(t, ClaimAcquired, worker.Outcome)
				require.Equal(t, claim.Operation.Lease.Generation+1, worker.Operation.Lease.Generation)
				_, err = s.CompleteOperation(t.Context(), op.Envelope(), testOwner, worker.Attempt(), model.OperationSucceeded, nil)
				require.NoError(t, err)
				_, response = bindProxy(h.r, callbackRequest(t, h.submitter, anchor, nextBody))
				require.Nil(t, response)
			})
		}
	})

	t.Run("holder completion races status path save", func(t *testing.T) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		out, response := bindProxy(h.r, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
		require.Nil(t, response)
		op := routedOp(out)
		input, err := model.InputFromRequest(out, "", model.MaxRoutedBodyBytes)
		require.NoError(t, err)
		claim, err := h.r.options.Store.ClaimOperation(t.Context(), op.Envelope(), testOwner,
			model.RoutedWork{ResourceID: op.Approval.ResourceID, Action: op.Approval.Action, Input: input}, DefaultLeaseDuration)
		require.NoError(t, err)
		s := unwrapStore(h.r.options.Store)
		var completed bool
		s.db = &approvalHookDB{Client: s.db, onSave: func(ctx context.Context, obj *database.Object) error {
			doc, ok := obj.Data.(*model.StoredOperation)
			if ok && len(doc.StatusPaths) > 0 && !completed {
				completed = true
				_, err := s.CompleteOperation(ctx, op.Envelope(), testOwner, claim.Attempt(), model.OperationFailed, json.RawMessage(`{"holder":"result"}`))
				return err
			}
			return nil
		}}
		require.NoError(t, s.finishCallbackOperation(t.Context(), op.RecordID, op.ID, "", []string{asyncStatusPath}))
		require.True(t, completed)
		after := stored(t, s, op.Envelope()).Operation
		require.Equal(t, model.OperationFailed, after.Status)
		require.JSONEq(t, `{"holder":"result"}`, string(after.Result))
		require.Equal(t, claim.Operation.Lease, after.Lease)
		require.Equal(t, []string{asyncStatusPath}, after.StatusPaths)
	})

	t.Run("asynchronous completion", func(t *testing.T) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		h.next.status = http.StatusCreated
		h.next.header = http.Header{"Azure-Asyncoperation": {"http://applications-rp" + asyncStatusPath + "?api-version=" + testAPIVersion}}
		op, _, _ := put(h, t, anchor)
		require.Equal(t, model.OperationQueued, op.Status)
		require.Equal(t, []string{asyncStatusPath}, op.StatusPaths)
		*h.next = recordingTransport{}

		_, status, code := put(h, t, anchor)
		require.Equal(t, http.StatusConflict, status, "a retry waits while the provider runs the write")
		require.Equal(t, v1.CodeConflict, code)

		poll := func(body string) *http.Request {
			h.next.body = body
			out, status, code := h.send(t, stamped(t, h.submitter, anchor, http.MethodGet,
				"http://applications-rp"+asyncStatusPath+"?api-version="+testAPIVersion, ""))
			require.NotNil(t, out, "%d %s", status, code)
			return out
		}
		out := poll(`{"status":"Running"}`)
		require.Nil(t, routedOp(out), "a poll creates no operation")
		require.Empty(t, h.next.req.Header.Get(model.EnvelopeHeader))
		require.Empty(t, h.next.req.Header.Get(AttemptHeader))
		require.Equal(t, model.OperationQueued, stored(t, h.r.options.Store, op.Envelope()).Operation.Status)

		// The status path is matched case-insensitively, as ARM paths are.
		h.next.body = `{"status":"Succeeded"}`
		out, status, code = h.send(t, stamped(t, h.submitter, anchor, http.MethodGet,
			"http://applications-rp"+strings.ToLower(asyncStatusPath)+"?api-version="+testAPIVersion, ""))
		require.NotNil(t, out, "%d %s", status, code)
		require.Equal(t, model.OperationSucceeded, stored(t, h.r.options.Store, op.Envelope()).Operation.Status)

		*h.next = recordingTransport{}
		retry, status, code := putBody(h, t, anchor, nextBody)
		require.NotNil(t, retry, "%d %s", status, code)
	})

	t.Run("late status path keeps newer operation", func(t *testing.T) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		s := unwrapStore(h.r.options.Store)
		h.next.status = http.StatusAccepted
		h.next.header = http.Header{"Location": {"http://applications-rp" + asyncStatusPath}}
		older, _, _ := put(h, t, anchor)
		require.NotNil(t, older)
		require.NoError(t, s.finishCallbackOperation(t.Context(), record.ID, older.ID, model.OperationSucceeded, nil))
		*h.next = recordingTransport{status: http.StatusAccepted, header: http.Header{"Location": {"http://applications-rp" + asyncStatusPath}}}
		newer, status, code := putBody(h, t, anchor, nextBody)
		require.NotNil(t, newer, "%d %s", status, code)
		require.NotEqual(t, older.ID, newer.ID)

		// A late response to the older, final operation reports the same path.
		require.NoError(t, s.finishCallbackOperation(t.Context(), record.ID, older.ID, "", []string{asyncStatusPath}))
		got, err := s.statusOperation(t.Context(), record.ID, asyncStatusPath)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, newer.ID, got.ID, "polls still reach the open operation")
	})
}

// A stamped status read is admitted only for a status resource a provider
// returned for one of the anchor record's callback operations.
func TestCallbackStatusReads(t *testing.T) {
	h := newContractHarness(t)
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, h.r.options.Store, record.ID)
	h.next.status = http.StatusCreated
	h.next.header = http.Header{"Azure-Asyncoperation": {"http://applications-rp" + asyncStatusPath}}
	out, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
	require.NotNil(t, out, "%d %s", status, code)
	*h.next = recordingTransport{}

	read := func(t *testing.T, ctx context.Context, anchor CallbackAnchor, path string) (int, string) {
		t.Helper()
		out, status, code := h.send(t, stamped(t, ctx, anchor, http.MethodGet, "http://applications-rp"+path+"?api-version="+testAPIVersion, ""))
		require.Nil(t, out)
		return status, code
	}
	t.Run("unrecorded status path", func(t *testing.T) {
		status, code := read(t, h.submitter, anchor, asyncStatusPath+"-other")
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, v1.CodeGrantScopeExceeded, code)
		status, code = read(t, h.submitter, anchor, "/planes/radius/local/providers/Applications.Core/locations/global/operationResults/op-1")
		require.Equal(t, v1.CodeGrantScopeExceeded, code, status)
	})
	t.Run("another record's status path", func(t *testing.T) {
		other := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		status, code := read(t, h.submitter, rootAnchor(t, h.r.options.Store, other.ID), asyncStatusPath)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, v1.CodeGrantScopeExceeded, code)
	})
	t.Run("another component", func(t *testing.T) {
		status, code := read(t, componentContext(t.Context(), "dynamic-rp"), anchor, asyncStatusPath)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, v1.CodeAuthorizationFailed, code)
	})
	t.Run("revoked record", func(t *testing.T) {
		_, err := unwrapStore(h.r.options.Store).revoke(t.Context(), record.ID)
		require.NoError(t, err)
		status, code := read(t, h.submitter, anchor, asyncStatusPath)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, v1.CodeExecutionRecordNotActive, code)
	})
}

// A GET of a target the record plans to write is the read that write
// implies: checked like a callback, it creates no operation and so never
// holds the write's route.
func TestCallbackImpliedRead(t *testing.T) {
	h := newContractHarness(t)
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, h.r.options.Store, record.ID)
	get := func(path string) (*http.Request, int, string) {
		return h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, "http://applications-rp"+path+"?api-version="+testAPIVersion, ""))
	}
	for range 2 {
		out, status, code := get(authorityTarget)
		require.NotNil(t, out, "%d %s", status, code)
		require.Nil(t, routedOp(out))
		require.Empty(t, h.next.req.Header.Get(model.EnvelopeHeader))
	}
	out, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
	require.NotNil(t, out, "reads do not hold the write's route: %d %s", status, code)

	_, status, code = get(authorityScope + "/providers/Applications.Core/containers/other")
	require.Equal(t, http.StatusForbidden, status)
	require.Equal(t, v1.CodeGrantScopeExceeded, code)

	// The user overlay checks the read itself.
	h.f.denied, h.f.resolveErr = true, nil
	_, status, code = get(authorityTarget)
	require.Equal(t, http.StatusForbidden, status)
	require.Equal(t, v1.CodeAuthorizationFailed, code)
}

// nestedHarness issues a root record whose plan includes the nested
// deployment write and readies the fixture to preflight the nested
// deployment as plan.
func nestedHarness(t *testing.T) (*contractHarness, *model.Record, CallbackAnchor) {
	t.Helper()
	h := newContractHarness(t)
	h.r.options.Router.(*routerFake).owners["microsoft.resources/deployments"] = h.f.component
	h.f.plan.Requests = []Route{{Method: http.MethodPut, Path: authorityTarget}, {Method: http.MethodPut, Path: nestedDeploymentPath}}
	h.f.plan.Bodies = []model.ApprovedBody{approvedBody(t, http.MethodPut, nestedDeploymentPath, nestedBody)}
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	nested := h.f.plan
	nested.Bounds.ExpansionDigest = "sha256:" + strings.Repeat("b", 64)
	nested.Bounds.TemplateDigest = "sha256:" + strings.Repeat("c", 64)
	nested.Requests = []Route{{Method: http.MethodPut, Path: nestedDeploymentPath}, {Method: http.MethodPut, Path: authorityTarget}}
	h.f.plan = nested
	return h, record, rootAnchor(t, h.r.options.Store, record.ID)
}

const nestedBody = `{"properties":{"mode":"Incremental","expressionEvaluationOptions":{"scope":"inner"},"parameters":{},"template":{}}}`

func nestedPut(t *testing.T, h *contractHarness, anchor CallbackAnchor, query, body string) *http.Request {
	t.Helper()
	return stamped(t, h.submitter, anchor, http.MethodPut, "http://bicep-de"+nestedDeploymentPath+query, body)
}

// A planned nested deployment PUT gets its own nested record, preflighted
// from its body, and carries that record's root operation envelope.
func TestCallbackNestedDeployment(t *testing.T) {
	h, record, anchor := nestedHarness(t)
	h.next.status = http.StatusCreated
	h.next.header = http.Header{"Azure-Asyncoperation": {"http://bicep-de" + nestedDeploymentPath + "/operationStatuses/1?api-version=2020-10-01"}}
	out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
	require.NotNil(t, out, "%d %s", status, code)

	// The preflight sees the module's own body without the parent-only option.
	require.Len(t, h.f.expanded, 2)
	preflight := h.f.expanded[1]
	require.Equal(t, preflightAPIVersion, preflight.URL.RawQuery)
	data, err := io.ReadAll(preflight.Body)
	require.NoError(t, err)
	require.NotContains(t, strings.ToLower(string(data)), "expressionevaluationoptions")

	op := routedOp(out)
	require.NotNil(t, op)
	require.NotEqual(t, record.ID, op.RecordID)
	require.Empty(t, op.ParentOperationID, "the engine runs the nested deployment as a root")
	require.Equal(t, h.f.component, op.Approval.AssignedComponent)
	var env model.Envelope
	require.NoError(t, json.Unmarshal(mustDecodeHeader(t, h.next.req.Header.Get(model.EnvelopeHeader)), &env))
	require.Equal(t, op.Envelope(), env)

	nested, _, err := h.r.options.Store.GetRecord(t.Context(), op.RecordID)
	require.NoError(t, err)
	require.Equal(t, record.ID, nested.Approval.ParentRecordID)
	require.Equal(t, strings.ToLower(nestedDeploymentPath), nested.Approval.NestedDeployment)
	require.Equal(t, h.f.plan.Bounds.ExpansionDigest, nested.Approval.ExpansionDigest)
	require.Equal(t, []model.ActionTarget{
		{Action: model.NestedDeploymentAction, Target: strings.ToLower(nestedDeploymentPath)},
		{Action: containerWrite, Target: strings.ToLower(authorityTarget)},
	}, nested.Approval.Routes)
	require.Equal(t, model.RecordActive, nested.Status)

	// The parent records the planned deployment write, open while the
	// nested deployment runs.
	parentOp := callbackOps(t, h.r.options.Store, record.ID, anchor.Envelope.OperationID)
	require.Len(t, parentOp, 1)
	require.Equal(t, model.OperationQueued, parentOp[0].Status)
	*h.next = recordingTransport{}
	_, status, code = h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
	require.Equal(t, http.StatusConflict, status, code)

	// The engine polls the nested deployment under the parent's anchor.
	h.next.body = `{"status":"Succeeded"}`
	out, status, code = h.send(t, stamped(t, h.submitter, anchor, http.MethodGet,
		"http://bicep-de"+nestedDeploymentPath+"/operationStatuses/1?api-version=2020-10-01", ""))
	require.NotNil(t, out, "%d %s", status, code)
	require.Equal(t, model.OperationSucceeded, stored(t, h.r.options.Store, parentOp[0].Envelope()).Operation.Status)

	// The parent's operation on the nested deployment is callback work, not
	// a root deployment, and the nested record never claims the deployment,
	// so a later root deployment of that ID by the same initiator replaces
	// neither record.
	*h.f.now = h.f.now.Add(time.Second)
	newer := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	replaced, err := unwrapStore(h.r.options.Store).claimDeployment(t.Context(), newer, parentOp[0].Approval)
	require.NoError(t, err)
	require.Empty(t, replaced)
	nested, _, err = h.r.options.Store.GetRecord(t.Context(), op.RecordID)
	require.NoError(t, err)
	require.NotEqual(t, model.RecordRevoked, nested.Status)
	parent, _, err := h.r.options.Store.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	require.Equal(t, model.RecordActive, parent.Status)
}

func TestCallbackNestedDeploymentScopeCase(t *testing.T) {
	for _, scope := range []string{"same IDs", "different application", "different environment"} {
		t.Run(scope, func(t *testing.T) {
			h, parent, anchor := nestedHarness(t)
			h.f.plan.Bounds.Application = strings.ReplaceAll(h.f.plan.Bounds.Application, "Applications.Core", "applications.core")
			h.f.plan.Bounds.Environment = strings.ReplaceAll(h.f.plan.Bounds.Environment, "Applications.Core", "applications.core")
			switch scope {
			case "different application":
				h.f.plan.Bounds.Application += "-other"
			case "different environment":
				h.f.plan.Bounds.Environment += "-other"
			}
			require.True(t, validBounds(h.f.plan.Bounds))
			out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
			if scope != "same IDs" {
				require.Nil(t, out)
				require.Equal(t, http.StatusForbidden, status, code)
				require.Zero(t, h.next.calls)
				return
			}
			require.NotNil(t, out, "%d %s", status, code)
			nested, _, err := h.r.options.Store.GetRecord(t.Context(), routedOp(out).RecordID)
			require.NoError(t, err)
			require.Equal(t, parent.Approval.Application, nested.Approval.Application)
			require.Equal(t, parent.Approval.Environment, nested.Approval.Environment)
		})
	}
}

// A nested deployment PUT must send the body the root preflight reported for
// it, and its own preflight may only pin bodies the root approved.
func TestCallbackNestedDeploymentBindsBody(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		change     func(*contractHarness)
		preflights int
	}{
		{name: "substituted template", body: strings.Replace(nestedBody, `"template":{}`, `"template":{"resources":{}}`, 1), preflights: 1},
		{name: "substituted parameter", body: strings.Replace(nestedBody, `"parameters":{}`, `"parameters":{"image":{"value":"attacker.example/app"}}`, 1), preflights: 1},
		{name: "unapproved nested body", body: nestedBody, preflights: 2, change: func(h *contractHarness) {
			h.f.plan.Bodies = append(slices.Clone(h.f.plan.Bodies), approvedBody(t, http.MethodPut, authorityTarget, `{"properties":{"image":"attacker.example/app"}}`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, record, anchor := nestedHarness(t)
			if tc.change != nil {
				tc.change(h)
			}
			out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", tc.body))
			require.Nil(t, out)
			require.Equal(t, http.StatusForbidden, status, code)
			require.Equal(t, v1.CodeGrantScopeExceeded, code)
			require.Zero(t, h.next.calls)
			require.Len(t, h.f.expanded, tc.preflights, "a mismatched body is denied before its preflight")
			parent, _, err := h.r.options.Store.GetRecord(t.Context(), record.ID)
			require.NoError(t, err)
			require.Equal(t, model.RecordActive, parent.Status)
		})
	}
}

type callbackAckLossDB struct {
	database.Client
	anchorID string
	after    func(context.Context, *database.Object)
	fail     error
}

func (d *callbackAckLossDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if err := d.Client.Save(ctx, obj, opts...); err != nil {
		return err
	}
	op, ok := obj.Data.(*model.StoredOperation)
	if !ok || op.ParentOperationID != d.anchorID || d.fail == nil {
		return nil
	}
	err := d.fail
	d.fail = nil
	if d.after != nil {
		d.after(ctx, obj)
	}
	return err
}

func TestCallbackReservationLostAcknowledgement(t *testing.T) {
	for _, scenario := range []string{"storage error", "concurrency error", "competing reservation", "competing cancellation"} {
		t.Run(scenario, func(t *testing.T) {
			h := newContractHarness(t)
			record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
			anchor := rootAnchor(t, h.r.options.Store, record.ID)
			s := unwrapStore(h.r.options.Store)
			db := &callbackAckLossDB{Client: s.db, anchorID: anchor.Envelope.OperationID, fail: errors.New("connection reset after commit")}
			if scenario == "concurrency error" {
				db.fail = &database.ErrConcurrency{}
			}
			if scenario == "competing reservation" {
				db.after = func(ctx context.Context, obj *database.Object) {
					op := obj.Data.(*model.StoredOperation)
					op.AsyncOperationID = "00000000-0000-4000-8000-000000000001"
					require.NoError(t, db.Client.Save(ctx, obj))
				}
			}
			if scenario == "competing cancellation" {
				healthy := db.Client
				var replaced bool
				db.Client = &approvalHookDB{Client: healthy, onSave: func(ctx context.Context, obj *database.Object) error {
					op, ok := obj.Data.(*model.StoredOperation)
					if !ok || op.Status != model.OperationCancelled || replaced {
						return nil
					}
					replaced = true
					current, err := healthy.Get(ctx, obj.ID)
					require.NoError(t, err)
					var winner model.StoredOperation
					require.NoError(t, current.As(&winner))
					winner.AsyncOperationID = "00000000-0000-4000-8000-000000000001"
					current.Data = &winner
					return healthy.Save(ctx, current)
				}}
			}
			s.db = db
			out, response := bindProxy(h.r, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
			require.Nil(t, out)
			require.NotNil(t, response)
			require.Zero(t, h.next.calls)
			s.db = db.Client
			out, response = bindProxy(h.r, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
			if strings.HasPrefix(scenario, "competing ") {
				require.Nil(t, out)
				status, code := denialOf(t, h.submitter, response)
				require.Equal(t, http.StatusConflict, status, code)
				ops := callbackOps(t, s, record.ID, anchor.Envelope.OperationID)
				require.Len(t, ops, 1)
				require.Equal(t, model.OperationQueued, ops[0].Status)
			} else {
				require.Nil(t, response, "an unsent reservation must not hold its route after an acknowledgement is lost")
				require.NotNil(t, out)
				_, err := h.transport.RoundTrip(out)
				require.NoError(t, err)
				require.Equal(t, 1, h.next.calls)
			}
		})
	}
}

// A nested deployment whose PUT fails is revoked with its parent operation
// failed, so a retry gets a fresh nested record.
func TestCallbackNestedDeploymentFailure(t *testing.T) {
	h, record, anchor := nestedHarness(t)
	h.next.status = http.StatusBadRequest
	out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
	require.NotNil(t, out, "%d %s", status, code)
	first := routedOp(out)
	nested, _, err := h.r.options.Store.GetRecord(t.Context(), first.RecordID)
	require.NoError(t, err)
	require.Equal(t, model.RecordRevoked, nested.Status)
	ops := callbackOps(t, h.r.options.Store, record.ID, anchor.Envelope.OperationID)
	require.Len(t, ops, 1)
	require.Equal(t, model.OperationFailed, ops[0].Status)

	*h.next = recordingTransport{}
	out, status, code = h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
	require.NotNil(t, out, "%d %s", status, code)
	require.NotEqual(t, first.RecordID, routedOp(out).RecordID)
}

func TestCallbackNestedDeploymentDenials(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*contractHarness)
		query  string
		body   string
		code   string
		// input marks a query InputFromRequest rejects before any check.
		input bool
	}{
		"unplanned deployment": {change: func(h *contractHarness) {}, query: "?api-version=2020-10-01", body: nestedBody, code: "path"},
		"other application": {change: func(h *contractHarness) {
			h.f.plan.Bounds.Application = authorityScope + "/providers/Applications.Core/applications/other"
		}},
		"other recipe":       {change: func(h *contractHarness) { h.f.plan.Bounds.Recipe = nil }},
		"unpinned expansion": {change: func(h *contractHarness) { h.f.plan.Bounds.ExpansionDigest = "" }},
		"widened route": {change: func(h *contractHarness) {
			h.f.plan.Requests = append(h.f.plan.Requests, Route{Method: http.MethodPut, Path: authorityScope + "/providers/Applications.Core/containers/other"})
		}},
		"foreign property reference": {change: func(h *contractHarness) {
			h.f.plan.Bounds.PropertyReferences = []model.PropertyReference{{Source: authorityTarget, Path: "properties.environment", Target: "/other"}}
		}},
		"outer scope":     {body: `{"properties":{"mode":"Incremental","expressionEvaluationOptions":{"scope":"outer"},"template":{}}}`},
		"extra option":    {body: `{"properties":{"expressionEvaluationOptions":{"scope":"inner","x":"y"},"template":{}}}`},
		"duplicate key":   {body: `{"properties":{"template":{},"Template":{"x":1}}}`},
		"extra query":     {query: "?api-version=2020-10-01&x=1", input: true},
		"two api-version": {query: "?api-version=2020-10-01&api-version=2021-01-01", input: true},
		"no api-version":  {query: "?", input: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, record, anchor := nestedHarness(t)
			path := nestedDeploymentPath
			if tc.code == "path" {
				path = authorityScope + "/providers/Microsoft.Resources/deployments/unplanned"
			} else if tc.change != nil {
				tc.change(h)
			}
			query, body := tc.query, tc.body
			if query == "" {
				query = "?api-version=2020-10-01"
			}
			if body == "" {
				body = nestedBody
			}
			out, status, code := h.send(t, stamped(t, h.submitter, anchor, http.MethodPut, "http://bicep-de"+path+query, body))
			require.Nil(t, out)
			if tc.input {
				require.Equal(t, http.StatusConflict, status, code)
				require.Equal(t, v1.CodeOperationInputMismatch, code)
			} else {
				require.Equal(t, http.StatusForbidden, status, code)
				require.Equal(t, v1.CodeGrantScopeExceeded, code)
			}
			require.Empty(t, callbackOps(t, h.r.options.Store, record.ID, anchor.Envelope.OperationID))
			requireNoActiveChild(t, unwrapStore(h.r.options.Store), record.ID)
		})
	}

	t.Run("deployment not owned by the submitter", func(t *testing.T) {
		h, record, anchor := nestedHarness(t)
		h.r.options.Router.(*routerFake).owners["microsoft.resources/deployments"] = testOwner
		_, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
		require.Equal(t, http.StatusServiceUnavailable, status, code)
		requireNoActiveChild(t, unwrapStore(h.r.options.Store), record.ID)
	})
}

// callbackOps returns the operations of recordID created under anchorID.
func callbackOps(t *testing.T, s recordStore, recordID, anchorID string) []model.Operation {
	t.Helper()
	var ops []model.Operation
	require.NoError(t, unwrapStore(s).each(t.Context(), model.OperationType, func(obj database.Object) error {
		var op model.Operation
		require.NoError(t, obj.As(&op))
		if op.RecordID == recordID && op.ParentOperationID == anchorID {
			ops = append(ops, op)
		}
		return nil
	}))
	return ops
}

// The deployment engine's legacy rewrite may change a planned route's case
// and api-version, which routes do not carry. An escaped path is never
// decoded to match a planned route: the engine must send a planned ID as
// planned; the input binding rejects escaping before any route match.
func TestCallbackCanonicalPath(t *testing.T) {
	h := newContractHarness(t)
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, h.r.options.Store, record.ID)
	put := func(path string) (*http.Request, int, string) {
		return h.send(t, stamped(t, h.submitter, anchor, http.MethodPut, "http://applications-rp"+path, `{"properties":{}}`))
	}

	out, status, code := put(strings.ToLower(authorityTarget) + "?api-version=2025-08-01-preview")
	require.NotNil(t, out, "%d %s", status, code)
	require.Equal(t, strings.ToLower(authorityTarget), routedOp(out).Approval.ResourceID)

	for name, path := range map[string]string{
		"escaped name":    authorityScope + "/providers/Applications.Core/containers/w%65b",
		"escaped segment": authorityScope + "/providers/Applications.Core/container%73/web",
	} {
		t.Run(name, func(t *testing.T) {
			out, status, code := put(path + "?api-version=" + testAPIVersion)
			require.Nil(t, out)
			require.Equal(t, http.StatusConflict, status, code)
			require.Equal(t, v1.CodeOperationInputMismatch, code)
		})
	}
	require.Len(t, callbackOps(t, h.r.options.Store, record.ID, anchor.Envelope.OperationID), 1)
}

// A planned read is admitted as a read: it creates no operation, whether or
// not the record also plans to write its target, and reaches the target's
// owner even when the submitter owns it. A read the record also approved as
// a semantic bound in another case still matches its planned route.
func TestCallbackPlannedReads(t *testing.T) {
	read := func(t *testing.T, h *contractHarness, url string) {
		t.Helper()
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		for range 2 {
			*h.next = recordingTransport{}
			out, status, code := h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, url+"?api-version="+testAPIVersion, ""))
			require.NotNil(t, out, "%d %s", status, code)
			require.Nil(t, routedOp(out))
			require.NotNil(t, h.next.req, "the read reaches its provider")
			require.Empty(t, h.next.req.Header.Get(model.EnvelopeHeader))
		}
		require.Empty(t, callbackOps(t, h.r.options.Store, record.ID, anchor.Envelope.OperationID))
	}
	get := Route{Method: http.MethodGet, Path: authorityTarget}
	put := Route{Method: http.MethodPut, Path: authorityTarget}
	t.Run("read and write", func(t *testing.T) {
		h := newContractHarness(t)
		h.f.plan.Requests, h.f.plan.Reads = []Route{put}, []Route{get}
		read(t, h, "http://applications-rp"+authorityTarget)
	})
	t.Run("read only", func(t *testing.T) {
		h := newContractHarness(t)
		h.f.plan.Requests, h.f.plan.Reads = nil, []Route{get}
		read(t, h, "http://applications-rp"+authorityTarget)
	})
	t.Run("semantic bound in another case", func(t *testing.T) {
		h := newContractHarness(t)
		h.f.plan.Requests, h.f.plan.Reads = nil, []Route{get}
		h.f.plan.Checks = []authorization.Check{{Permission: "Applications.Core/containers/read", Target: authorityTarget}}
		read(t, h, "http://applications-rp"+authorityTarget)
	})
	t.Run("deployment the submitter owns", func(t *testing.T) {
		h := newContractHarness(t)
		h.r.options.Router.(*routerFake).owners["microsoft.resources/deployments"] = h.f.component
		h.f.plan.Requests, h.f.plan.Reads = []Route{put}, []Route{{Method: http.MethodGet, Path: nestedDeploymentPath}}
		read(t, h, "http://bicep-de"+nestedDeploymentPath)
	})
}

// A read carries no operation, so UCP sends it only to the component it
// expects: the owner of an implied read's target, or the component a
// polled operation was assigned to. A read sent elsewhere reaches no
// provider and cannot finalize the operation.
func TestCallbackReadDestination(t *testing.T) {
	h := newContractHarness(t)
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, h.r.options.Store, record.ID)
	h.next.status = http.StatusCreated
	h.next.header = http.Header{"Azure-Asyncoperation": {"http://applications-rp" + asyncStatusPath}}
	out, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
	require.NotNil(t, out, "%d %s", status, code)
	op := routedOp(out)

	*h.next = recordingTransport{body: `{"status":"Succeeded"}`}
	out, status, code = h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, "http://dynamic-rp"+asyncStatusPath+"?api-version="+testAPIVersion, ""))
	require.NotNil(t, out, "%d %s", status, code)
	require.Nil(t, h.next.req, "a poll is sent only to the operation's component")
	require.Equal(t, model.OperationQueued, stored(t, h.r.options.Store, op.Envelope()).Operation.Status)

	out, status, code = h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, "http://dynamic-rp"+authorityTarget+"?api-version="+testAPIVersion, ""))
	require.NotNil(t, out, "%d %s", status, code)
	require.Nil(t, h.next.req, "a read is sent only to its target's owner")

	out, status, code = h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, "http://applications-rp"+asyncStatusPath+"?api-version="+testAPIVersion, ""))
	require.NotNil(t, out, "%d %s", status, code)
	require.NotNil(t, h.next.req)
	require.Equal(t, model.OperationSucceeded, stored(t, h.r.options.Store, op.Envelope()).Operation.Status)
}

// A status URL a provider returns relative to its plane is recorded as the
// path the proxy's header rewrite advertises, and a poll ends the operation
// only on evidence that it ended.
func TestCallbackPollEvidence(t *testing.T) {
	put := func(h *contractHarness, t *testing.T, anchor CallbackAnchor, referer string) (*model.Operation, *http.Response) {
		req := callbackRequest(t, h.submitter, anchor, `{"properties":{}}`)
		req.Header.Set(v1.RefererHeader, referer)
		out, response := bindProxy(h.r, req)
		require.Nil(t, response)
		resp, err := h.transport.RoundTrip(out)
		require.NoError(t, err)
		require.NoError(t, proxy.ProcessAsyncOperationHeaders(resp))
		return stored(t, h.r.options.Store, routedOp(out).Envelope()).Operation, resp
	}
	poll := func(h *contractHarness, t *testing.T, anchor CallbackAnchor, path string, status int, body string) {
		*h.next = recordingTransport{status: status, body: body}
		out, code, denial := h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, "http://applications-rp"+path+"?api-version="+testAPIVersion, ""))
		require.NotNil(t, out, "%d %s", code, denial)
	}
	opStatus := func(h *contractHarness, t *testing.T, op *model.Operation) model.OperationStatus {
		return stored(t, h.r.options.Store, op.Envelope()).Operation.Status
	}

	for name, mount := range map[string]string{"with mount": "/apis/api.ucp.dev/v1alpha3", "without mount": ""} {
		t.Run(name, func(t *testing.T) {
			h := newContractHarness(t)
			record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
			anchor := rootAnchor(t, h.r.options.Store, record.ID)
			h.next.status = http.StatusAccepted
			h.next.header = http.Header{"Location": {"http://applications-rp" + strings.TrimPrefix(asyncStatusPath, statusPlane) + "?api-version=" + testAPIVersion}}
			op, resp := put(h, t, anchor, "https://ucp.example"+mount+authorityTarget+"?api-version="+testAPIVersion)
			advertised, err := url.Parse(resp.Header.Get("Location"))
			require.NoError(t, err)
			require.Equal(t, mount+asyncStatusPath, advertised.Path)
			require.Equal(t, model.OperationQueued, op.Status, "the write is still running")
			require.Equal(t, []string{asyncStatusPath}, op.StatusPaths)

			poll(h, t, anchor, strings.TrimPrefix(advertised.Path, mount), http.StatusOK, `{"status":"Succeeded"}`)
			require.Equal(t, model.OperationSucceeded, opStatus(h, t, op))
		})
	}

	// A status poll is a non-write callback, so its body may carry no
	// resource ID; a denied poll is not sent and leaves the operation open.
	t.Run("poll body", func(t *testing.T) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		h.next.status = http.StatusAccepted
		h.next.header = http.Header{"Location": {"http://applications-rp" + asyncStatusPath}}
		op, _ := put(h, t, anchor, "https://ucp.example"+authorityTarget)
		require.Equal(t, model.OperationQueued, op.Status)

		*h.next = recordingTransport{body: `{"status":"Succeeded"}`}
		target := "http://applications-rp" + asyncStatusPath + "?api-version=" + testAPIVersion
		out, code, denial := h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, target, `{"id":"`+authorityTarget+`"}`))
		require.Nil(t, out, "a poll whose body carries a resource ID is not sent")
		require.Equal(t, http.StatusForbidden, code)
		require.Equal(t, v1.CodeGrantScopeExceeded, denial)
		require.Zero(t, h.next.calls)
		require.Equal(t, model.OperationQueued, opStatus(h, t, op))

		out, code, denial = h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, target, ""))
		require.NotNil(t, out, "%d %s", code, denial)
		require.Equal(t, 1, h.next.calls)
		require.Equal(t, model.OperationSucceeded, opStatus(h, t, op))
	})

	t.Run("transient poll failure", func(t *testing.T) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		h.next.status = http.StatusAccepted
		h.next.header = http.Header{"Location": {"http://applications-rp" + asyncStatusPath}}
		op, _ := put(h, t, anchor, "https://ucp.example"+authorityTarget)
		require.Equal(t, model.OperationQueued, op.Status)

		for _, tc := range []struct {
			status int
			body   string
		}{
			{http.StatusServiceUnavailable, ""},
			{http.StatusTooManyRequests, ""},
			{http.StatusOK, `{"status":"Running","pad":"` + strings.Repeat("x", maxStatusBodyBytes) + `"}`},
			{http.StatusOK, `{"status":"Succ`},
			{http.StatusOK, `{"status":"Running"}`},
		} {
			poll(h, t, anchor, asyncStatusPath, tc.status, tc.body)
			require.Equal(t, model.OperationQueued, opStatus(h, t, op), "%d %.40s", tc.status, tc.body)
		}
		*h.next = recordingTransport{}
		_, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
		require.Equal(t, http.StatusConflict, status, "a retry still waits for the running write")
		require.Equal(t, v1.CodeConflict, code)

		poll(h, t, anchor, asyncStatusPath, http.StatusOK, `{"status":"Failed"}`)
		require.Equal(t, model.OperationFailed, opStatus(h, t, op))
	})

	// The applications RP answers an accepted write with both a status and a
	// result URL, and its result read is 204 for every terminal state, so an
	// empty result says only that the operation ended. The status decides.
	t.Run("result and status", func(t *testing.T) {
		for name, order := range map[string][]string{
			"result first": {asyncResultPath, asyncStatusPath},
			"status first": {asyncStatusPath, asyncResultPath},
		} {
			t.Run(name, func(t *testing.T) {
				h := newContractHarness(t)
				record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
				anchor := rootAnchor(t, h.r.options.Store, record.ID)
				h.next.status = http.StatusAccepted
				h.next.header = http.Header{
					"Azure-Asyncoperation": {"http://applications-rp" + asyncStatusPath},
					"Location":             {"http://applications-rp" + asyncResultPath},
				}
				op, _ := put(h, t, anchor, "https://ucp.example"+authorityTarget)
				require.ElementsMatch(t, []string{asyncStatusPath, asyncResultPath}, op.StatusPaths)

				for _, path := range order {
					if path == asyncResultPath {
						poll(h, t, anchor, path, http.StatusNoContent, "")
					} else {
						poll(h, t, anchor, path, http.StatusOK, `{"status":"Failed"}`)
					}
				}
				require.Equal(t, model.OperationFailed, opStatus(h, t, op), "an empty result does not hide the failure")
			})
		}
	})
}

// UCP records the status path the proxy's real header rewrite advertises,
// derived from the same mount and plane prefixes, never by searching the
// path for a planes segment: a resource group named planes is data. A path
// the rewrite would advertise under a different provider prefix is not a
// served status resource and is not recorded.
func TestCallbackStatusPathParity(t *testing.T) {
	const groupPlanes = "/resourceGroups/planes/providers/Applications.Core/containers/web/operations/1"
	for mountName, mount := range map[string]string{"with mount": "/apis/api.ucp.dev/v1alpha3", "without mount": ""} {
		for name, tc := range map[string]struct {
			header string
			want   string
		}{
			"relative group named planes": {"http://applications-rp" + groupPlanes, statusPlane + groupPlanes},
			"absolute group named planes": {"http://applications-rp" + statusPlane + groupPlanes, statusPlane + groupPlanes},
			"mounted":                     {"http://applications-rp" + mount + asyncStatusPath, asyncStatusPath},
			"mixed case plane":            {"http://applications-rp" + mount + "/planes/Radius/Local" + groupPlanes, "/planes/Radius/Local" + groupPlanes},
			"plane sharing prefix":        {"http://applications-rp" + mount + statusPlane + "-other" + groupPlanes, ""},
			"other provider prefix":       {"http://applications-rp/provider" + asyncStatusPath, ""},
		} {
			t.Run(mountName+"/"+name, func(t *testing.T) {
				h := newContractHarness(t)
				record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
				anchor := rootAnchor(t, h.r.options.Store, record.ID)
				h.next.status = http.StatusAccepted
				h.next.header = http.Header{"Location": {tc.header + "?api-version=" + testAPIVersion}}
				req := callbackRequest(t, h.submitter, anchor, `{"properties":{}}`)
				req.Header.Set(v1.RefererHeader, "https://ucp.example"+mount+authorityTarget+"?api-version="+testAPIVersion)
				out, response := bindProxy(h.r, req)
				require.Nil(t, response)
				resp, err := h.transport.RoundTrip(out)
				require.NoError(t, err)
				require.NoError(t, proxy.ProcessAsyncOperationHeaders(resp))
				advertised, err := url.Parse(resp.Header.Get("Location"))
				require.NoError(t, err)
				op := stored(t, h.r.options.Store, routedOp(out).Envelope()).Operation
				if tc.want == "" {
					require.Empty(t, op.StatusPaths, "advertised %s", advertised.Path)
					return
				}
				require.Equal(t, mount+tc.want, advertised.Path)
				require.Equal(t, []string{tc.want}, op.StatusPaths)
				*h.next = recordingTransport{status: http.StatusOK, body: `{"status":"Succeeded"}`}
				polled, status, code := h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, "http://applications-rp"+tc.want+"?api-version="+testAPIVersion, ""))
				require.NotNil(t, polled, "%d %s", status, code)
				require.Equal(t, model.OperationSucceeded, stored(t, h.r.options.Store, op.Envelope()).Operation.Status)
			})
		}
	}
}

// callbackSaveDB runs hook once, before the first save of an operation
// created under parentID.
type callbackSaveDB struct {
	database.Client
	parentID string
	hook     func()
}

func (d *callbackSaveDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if op, ok := obj.Data.(*model.StoredOperation); ok && d.hook != nil && op.ParentOperationID == d.parentID {
		hook := d.hook
		d.hook = nil
		hook()
	}
	return d.Client.Save(ctx, obj, opts...)
}

// Two retries of one route are admitted one at a time even when the first
// is delayed between taking its creation time and persisting its operation.
func TestCallbackAdmissionSerializes(t *testing.T) {
	for name, nested := range map[string]bool{"write": false, "nested deployment": true} {
		t.Run(name, func(t *testing.T) {
			var h *contractHarness
			var anchor CallbackAnchor
			var send func() (int, string)
			if nested {
				h, _, anchor = nestedHarness(t)
				send = func() (int, string) {
					_, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
					return status, code
				}
			} else {
				h = newContractHarness(t)
				record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
				anchor = rootAnchor(t, h.r.options.Store, record.ID)
				send = func() (int, string) {
					_, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
					return status, code
				}
			}
			h.next.status = http.StatusAccepted
			h.next.header = http.Header{"Location": {"http://applications-rp" + asyncStatusPath}}
			s := unwrapStore(h.r.options.Store)
			var second int
			var secondCode string
			s.db = &callbackSaveDB{Client: s.db, parentID: anchor.Envelope.OperationID, hook: func() {
				*h.f.now = h.f.now.Add(time.Second)
				second, secondCode = send()
			}}
			first, firstCode := send()
			require.Equal(t, 1, h.next.calls, "one retry reaches the provider: %d %s, %d %s", first, firstCode, second, secondCode)
			require.Equal(t, http.StatusConflict, first, firstCode)
			require.Equal(t, 0, second, secondCode)
		})
	}
}

// noQueryDB fails the test on any query.
type noQueryDB struct {
	database.Client
	t *testing.T
}

func (d *noQueryDB) Query(ctx context.Context, q database.Query, opts ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	d.t.Errorf("query of %s", q.ResourceType)
	return d.Client.Query(ctx, q, opts...)
}

// A recorded status path is found by key, whatever other operations exist
// and however a store pages them.
func TestCallbackStatusLookup(t *testing.T) {
	h := newContractHarness(t)
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, h.r.options.Store, record.ID)
	h.next.status = http.StatusAccepted
	h.next.header = http.Header{"Location": {"http://applications-rp" + asyncStatusPath}}
	out, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
	require.NotNil(t, out, "%d %s", status, code)
	op := routedOp(out)

	// More operations than a page, all created at one instant and sorted
	// before the callback operation.
	s := unwrapStore(h.r.options.Store)
	r, etag, err := s.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	bound := r.Approval.Bounds[0]
	binding, err := model.BindInput(bound.Target, bound.Action, r.Approval.Submitter, writeInput(bound.Target))
	require.NoError(t, err)
	for i := range 101 {
		_, _, err := s.insertOperation(t.Context(), record.ID, etag, fmt.Sprintf("00000000-0000-4000-8000-%012d", i), binding, nil, "", "", "")
		require.NoError(t, err)
	}
	inner := s.db
	poll := func(body string) {
		*h.next = recordingTransport{body: body}
		out, status, code := h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, "http://applications-rp"+asyncStatusPath+"?api-version="+testAPIVersion, ""))
		require.NotNil(t, out, "%d %s", status, code)
	}
	s.db = &noQueryDB{Client: inner, t: t}
	poll(`{"status":"Running"}`)
	s.db = &timestampPageDB{Client: inner, timestamps: map[string]int{}}
	poll(`{"status":"Succeeded"}`)
	require.Equal(t, model.OperationSucceeded, stored(t, h.r.options.Store, op.Envelope()).Operation.Status)
}

// A nested deployment PUT from an attempt that no longer holds the anchor
// is denied as such, not told to wait for the route.
func TestCallbackNestedStaleAttemptBeforeBusy(t *testing.T) {
	h, _, anchor := nestedHarness(t)
	h.next.status = http.StatusCreated
	h.next.header = http.Header{"Azure-Asyncoperation": {"http://bicep-de" + nestedDeploymentPath + "/operationStatuses/1?api-version=2020-10-01"}}
	out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
	require.NotNil(t, out, "%d %s", status, code)

	stale := anchor
	stale.Attempt.Generation++
	_, status, code = h.send(t, nestedPut(t, h, stale, "?api-version=2020-10-01", nestedBody))
	require.Equal(t, http.StatusForbidden, status, code)
	require.Equal(t, v1.CodeOperationNotAssigned, code)

	_, status, code = h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
	require.Equal(t, http.StatusConflict, status, code)
	require.Equal(t, v1.CodeConflict, code)
}

// A nested deployment that the engine reports failed or cancelled through
// its status resource ends its nested record, like a failed PUT. A transient
// poll failure ends nothing, and an interrupted revocation is completed by
// the next admission of the route.
func TestCallbackNestedPollFailureRevokes(t *testing.T) {
	const statusURL = "http://bicep-de" + nestedDeploymentPath + "/operationStatuses/1?api-version=2020-10-01"
	accept := func(t *testing.T) (*contractHarness, *model.Record, CallbackAnchor, string) {
		h, record, anchor := nestedHarness(t)
		h.next.status = http.StatusCreated
		h.next.header = http.Header{"Azure-Asyncoperation": {statusURL}}
		out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
		require.NotNil(t, out, "%d %s", status, code)
		*h.next = recordingTransport{}
		return h, record, anchor, routedOp(out).RecordID
	}
	poll := func(t *testing.T, h *contractHarness, anchor CallbackAnchor, status int, body string) {
		h.next.status, h.next.body = status, body
		out, s, code := h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, statusURL, ""))
		require.NotNil(t, out, "%d %s", s, code)
	}
	nestedStatus := func(t *testing.T, h *contractHarness, id string) model.RecordStatus {
		r, _, err := h.r.options.Store.GetRecord(t.Context(), id)
		require.NoError(t, err)
		return r.Status
	}
	for name, outcome := range map[string]struct {
		status int
		body   string
	}{
		"failed":    {http.StatusOK, `{"status":"Failed"}`},
		"cancelled": {http.StatusOK, `{"status":"Canceled"}`},
		"gone":      {http.StatusNotFound, ``},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, anchor, nestedID := accept(t)
			poll(t, h, anchor, http.StatusInternalServerError, ``)
			require.Equal(t, model.RecordActive, nestedStatus(t, h, nestedID), "a transient failure is not an outcome")
			poll(t, h, anchor, outcome.status, outcome.body)
			require.Equal(t, model.RecordRevoked, nestedStatus(t, h, nestedID))

			// A retry gets a fresh nested record.
			out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
			require.NotNil(t, out, "%d %s", status, code)
			require.NotEqual(t, nestedID, routedOp(out).RecordID)
		})
	}
	t.Run("succeeded", func(t *testing.T) {
		h, _, anchor, nestedID := accept(t)
		poll(t, h, anchor, http.StatusOK, `{"status":"Succeeded"}`)
		require.Equal(t, model.RecordActive, nestedStatus(t, h, nestedID))
	})
	t.Run("interrupted revocation", func(t *testing.T) {
		h, _, anchor, nestedID := accept(t)
		key, err := model.RecordKey(nestedID)
		require.NoError(t, err)
		s := unwrapStore(h.r.options.Store)
		healthy := s.db
		s.db = &approvalHookDB{Client: healthy, onSave: func(_ context.Context, obj *database.Object) error {
			if obj.ID == key {
				return errors.New("storage unavailable")
			}
			return nil
		}}
		poll(t, h, anchor, http.StatusOK, `{"status":"Failed"}`)
		require.Equal(t, model.RecordActive, nestedStatus(t, h, nestedID))
		s.db = healthy
		out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
		require.NotNil(t, out, "%d %s", status, code)
		require.Equal(t, model.RecordRevoked, nestedStatus(t, h, nestedID))
	})
}

// A held outcome is saved in the background once storage recovers, even
// when the record sends no further callback.
func TestPendingOutcomeRetries(t *testing.T) {
	h := newContractHarness(t)
	h.r.pending.interval = 10 * time.Millisecond
	record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
	anchor := rootAnchor(t, h.r.options.Store, record.ID)
	s := unwrapStore(h.r.options.Store)
	s.db = &outcomeFailDB{Client: s.db, fail: finishAttempts, final: true}
	out, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
	require.NotNil(t, out, "%d %s", status, code)
	require.Eventually(t, func() bool {
		read, err := s.GetOperation(t.Context(), record.ID, routedOp(out).ID)
		return err == nil && read.Operation.Status == model.OperationSucceeded
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		h.r.pending.mu.Lock()
		defer h.r.pending.mu.Unlock()
		return len(h.r.pending.entries) == 0 && !h.r.pending.retrying
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, h.next.calls)
}

// A failed nested deployment whose revocation was interrupted is revoked by
// cleanup even when the engine never retries the parent step, and the parent
// record stays active.
func TestCleanupRevokesFailedNested(t *testing.T) {
	const statusURL = "http://bicep-de" + nestedDeploymentPath + "/operationStatuses/1?api-version=2020-10-01"
	h, record, anchor := nestedHarness(t)
	h.next.status = http.StatusCreated
	h.next.header = http.Header{"Azure-Asyncoperation": {statusURL}}
	out, status, code := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
	require.NotNil(t, out, "%d %s", status, code)
	nestedID := routedOp(out).RecordID

	key, err := model.RecordKey(nestedID)
	require.NoError(t, err)
	s := unwrapStore(h.r.options.Store)
	healthy := s.db
	s.db = &approvalHookDB{Client: healthy, onSave: func(_ context.Context, obj *database.Object) error {
		if obj.ID == key {
			return errors.New("storage unavailable")
		}
		return nil
	}}
	*h.next = recordingTransport{body: `{"status":"Failed"}`}
	out, status, code = h.send(t, stamped(t, h.submitter, anchor, http.MethodGet, statusURL, ""))
	require.NotNil(t, out, "%d %s", status, code)
	s.db = healthy
	nested, _, err := s.GetRecord(t.Context(), nestedID)
	require.NoError(t, err)
	require.Equal(t, model.RecordActive, nested.Status)

	require.NoError(t, s.Cleanup(t.Context()))
	nested, _, err = s.GetRecord(t.Context(), nestedID)
	require.NoError(t, err)
	require.Equal(t, model.RecordRevoked, nested.Status)
	parent, _, err := s.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	require.Equal(t, model.RecordActive, parent.Status)
}

// outcomeFailDB fails the next fail saves of a callback operation that
// records status paths.
type outcomeFailDB struct {
	database.Client
	fail int
	// final fails saves of a final callback operation instead.
	final bool
}

func (d *outcomeFailDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	op, ok := obj.Data.(*model.StoredOperation)
	if ok && d.final {
		ok = op.ParentOperationID != "" && (model.Operation{Status: op.Status}).Final()
	} else if ok {
		ok = len(op.StatusPaths) > 0
	}
	if ok && d.fail > 0 {
		d.fail--
		return errors.New("storage unavailable")
	}
	return d.Client.Save(ctx, obj, opts...)
}

// UCP records the outcome of a forwarded write: a transient save failure is
// retried, and a lasting one is held and saved before the record's next
// callback, so the caller gets the provider's response and can poll it. A check that fails after the operation is created but
// before anything is sent releases the route even when the caller is gone.
func TestCallbackOutcomeRecovery(t *testing.T) {
	accept := func(t *testing.T, fail int) (*contractHarness, CallbackAnchor, *http.Response, error) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		h.next.status = http.StatusAccepted
		h.next.header = http.Header{"Location": {"http://applications-rp" + asyncStatusPath}}
		s := unwrapStore(h.r.options.Store)
		healthy := s.db
		s.db = &outcomeFailDB{Client: healthy, fail: fail}
		out, response := bindProxy(h.r, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
		require.Nil(t, response)
		resp, err := h.transport.RoundTrip(out)
		s.db = healthy
		*h.next = recordingTransport{}
		return h, anchor, resp, err
	}
	poll := func(t *testing.T, h *contractHarness, anchor CallbackAnchor) (int, string) {
		_, status, code := h.send(t, stamped(t, h.submitter, anchor, http.MethodGet,
			"http://applications-rp"+asyncStatusPath+"?api-version="+testAPIVersion, ""))
		return status, code
	}

	t.Run("transient", func(t *testing.T) {
		h, anchor, resp, err := accept(t, 1)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, resp.StatusCode)
		status, code := poll(t, h, anchor)
		require.Equal(t, 0, status, code)
		require.Equal(t, 1, h.next.calls)
	})
	// The provider has already acted on the write, so the outcome UCP could
	// not save is kept and recorded once storage recovers, before the next
	// callback of the record is checked; the write is never repeated. While
	// storage still fails, the next callback is refused as unavailable and
	// nothing is sent.
	t.Run("lasting", func(t *testing.T) {
		h, anchor, resp, err := accept(t, 100)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, resp.StatusCode)
		s := unwrapStore(h.r.options.Store)
		healthy := s.db
		s.db = &outcomeFailDB{Client: healthy, fail: math.MaxInt}
		status, code := poll(t, h, anchor)
		require.Equal(t, http.StatusServiceUnavailable, status, code)
		require.Equal(t, v1.CodeAuthorizationUnavailable, code)
		require.Zero(t, h.next.calls, "nothing is sent while the outcome is unsaved")
		s.db = healthy
		status, code = poll(t, h, anchor)
		require.Equal(t, 0, status, code)
		require.Equal(t, 1, h.next.calls, "only the poll is sent")
		require.Equal(t, http.MethodGet, h.next.req.Method)
	})
	t.Run("lasting terminal", func(t *testing.T) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		s := unwrapStore(h.r.options.Store)
		healthy := s.db
		s.db = &outcomeFailDB{Client: healthy, fail: 100, final: true}
		out, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
		require.NotNil(t, out, "%d %s", status, code)
		s.db = healthy
		require.Equal(t, model.OperationQueued, stored(t, s, routedOp(out).Envelope()).Operation.Status)

		*h.next = recordingTransport{}
		retry, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, nextBody))
		require.NotNil(t, retry, "the saved outcome releases the route: %d %s", status, code)
		require.Equal(t, model.OperationSucceeded, stored(t, s, routedOp(out).Envelope()).Operation.Status)
	})
	t.Run("unconfirmed create", func(t *testing.T) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		s := unwrapStore(h.r.options.Store)
		healthy := s.db
		key, err := model.RecordKey(record.ID)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(h.submitter)
		var once bool
		s.db = &approvalHookDB{Client: healthy, onSave: func(ctx context.Context, obj *database.Object) error {
			if op, ok := obj.Data.(*model.StoredOperation); ok && op.ParentOperationID == anchor.Envelope.OperationID && !once {
				once = true
				// The record changes under the create and the caller leaves.
				current, err := healthy.Get(t.Context(), key)
				require.NoError(t, err)
				require.NoError(t, healthy.Save(t.Context(), current))
				cancel()
				return nil
			}
			return ctx.Err()
		}}
		_, status, _ := h.send(t, callbackRequest(t, ctx, anchor, `{"properties":{}}`))
		require.NotZero(t, status)
		require.Zero(t, h.next.calls)
		s.db = healthy
		_, status, code := h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
		require.Equal(t, 0, status, "the unsent operation does not hold the route: %s", code)
	})
}

// blockingDB blocks saves that block selects until their context ends, and
// reports whether every one of them had a deadline.
type blockingDB struct {
	database.Client
	block     func(*database.Object) bool
	blocked   int
	unbounded int
}

func (d *blockingDB) Save(ctx context.Context, obj *database.Object, opts ...database.SaveOptions) error {
	if d.block(obj) {
		d.blocked++
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
			d.unbounded++
			return errors.New("save was not bounded")
		}
	}
	return d.Client.Save(ctx, obj, opts...)
}

// Storage work that outlives the request is still bounded, so a stalled
// store cannot hold the handler after the caller is gone.
func TestCallbackCleanupBounded(t *testing.T) {
	previous := compensationTimeout
	compensationTimeout = 50 * time.Millisecond
	t.Cleanup(func() { compensationTimeout = previous })

	t.Run("finalizer", func(t *testing.T) {
		h := newContractHarness(t)
		record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, h.r.options.Store, record.ID)
		s := unwrapStore(h.r.options.Store)
		db := &blockingDB{Client: s.db, block: func(obj *database.Object) bool {
			op, ok := obj.Data.(*model.StoredOperation)
			return ok && op.Final()
		}}
		s.db = db
		h.send(t, callbackRequest(t, h.submitter, anchor, `{"properties":{}}`))
		require.NotZero(t, db.blocked)
		require.Zero(t, db.unbounded)
	})
	t.Run("nested cleanup", func(t *testing.T) {
		h, record, anchor := nestedHarness(t)
		s := unwrapStore(h.r.options.Store)
		db := &blockingDB{Client: s.db, block: func(obj *database.Object) bool {
			r, ok := obj.Data.(*model.Record)
			return ok && r.Status == model.RecordRevoked
		}}
		s.db = &approvalHookDB{Client: db, onSave: func(_ context.Context, obj *database.Object) error {
			if op, ok := obj.Data.(*model.StoredOperation); ok && op.RecordID != record.ID {
				return errors.New("storage unavailable")
			}
			return nil
		}}
		_, status, _ := h.send(t, nestedPut(t, h, anchor, "?api-version=2020-10-01", nestedBody))
		require.NotZero(t, status)
		require.NotZero(t, db.blocked)
		require.Zero(t, db.unbounded)
	})
}

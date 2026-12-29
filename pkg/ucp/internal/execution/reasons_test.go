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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// requireInputFields asserts that op was stored with the field digests of in,
// so a mismatched claim or receipt can name the fields that differ.
func requireInputFields(t *testing.T, s *Store, op *model.Operation, req *http.Request) {
	t.Helper()
	in, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
	require.NoError(t, err)
	fields, err := in.FieldDigests()
	require.NoError(t, err)
	require.NotEmpty(t, fields)
	require.Equal(t, fields, stored(t, s, op.Envelope()).Operation.InputFields)
}

func TestClaimMismatchNamesFields(t *testing.T) {
	t.Parallel()
	s, _ := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	approved := routedWork()
	fields, err := approved.Input.FieldDigests()
	require.NoError(t, err)
	op, _, err := s.CreateBoundOperation(t.Context(), r.ID, etag, operation(), fields)
	require.NoError(t, err)
	require.Equal(t, fields, stored(t, s, op.Envelope()).Operation.InputFields)

	for name, tc := range map[string]struct {
		mutate     func(*model.RoutedWork)
		wantReason string
		wantFields []string
	}{
		"body": {func(w *model.RoutedWork) {
			w.Input.Body = []byte(`{"properties":{"password":"hunter2"}}`)
		}, ReasonInputDiffers, []string{model.SensitiveInputField}},
		"precondition and resource": {func(w *model.RoutedWork) {
			w.Input.IfNoneMatch = "*"
			w.ResourceID = "/other"
		}, ReasonInputDiffers, []string{claimFieldResourceID, "ifNoneMatch", model.SensitiveInputField}},
		"malformed body": {func(w *model.RoutedWork) {
			w.Input.Body = []byte(`{`)
		}, ReasonInputInvalid, nil},
	} {
		t.Run(name, func(t *testing.T) {
			w := routedWork()
			tc.mutate(&w)
			_, err := s.ClaimOperation(t.Context(), op.Envelope(), worker, w, DefaultLeaseDuration)
			require.ErrorIs(t, err, ErrInputMismatch)
			mismatch, ok := errors.AsType[*inputMismatchError](err)
			require.True(t, ok, "got %v", err)
			require.Equal(t, tc.wantReason, mismatch.reason)
			require.Equal(t, tc.wantFields, mismatch.fields)
			require.NotContains(t, err.Error(), "hunter2")
		})
	}
}

func TestErrorResponseNamesDenialDetail(t *testing.T) {
	t.Parallel()
	const target = "/leases/claim"
	ctx := componentContext(t.Context(), "dynamic-rp")
	for name, tc := range map[string]struct {
		err         error
		wantStatus  int
		wantCode    string
		wantMessage string
		wantReason  string
		wantFields  string
		wantCause   string
		// wantType is the logged cause type, checked when set.
		wantType string
		// logMessage defaults to the denial log.
		logMessage string
		// unverified sends the request with no verified caller.
		unverified bool
	}{
		"claim input mismatch": {
			err:         fmt.Errorf("claim: %w", &inputMismatchError{reason: ReasonInputDiffers, fields: []string{"body", "ifMatch"}}),
			wantStatus:  http.StatusConflict,
			wantCode:    v1.CodeOperationInputMismatch,
			wantMessage: "(reason input-differs; mismatched input fields: body, ifMatch)",
			wantReason:  ReasonInputDiffers,
			wantFields:  "body,ifMatch",
			wantCause:   ErrInputMismatch.Error(),
		},
		"unplanned body": {
			err:         fmt.Errorf("resolve /secret: %w", errors.Join(&authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: http.MethodPut, Target: target}, ErrUnplannedBody)),
			wantStatus:  http.StatusForbidden,
			wantCode:    v1.CodeGrantScopeExceeded,
			wantMessage: "(reason body-not-approved)",
			wantReason:  ReasonBodyNotApproved,
			wantCause:   ErrUnplannedBody.Error(),
		},
		"downstream response body": {
			err: errors.Join(&authz.DeniedError{Code: v1.CodeAuthorizationFailed, Action: http.MethodPut, Target: target},
				fmt.Errorf("%w: %w", ErrAzureMetadataUnavailable, azureResponseError(t, logSentinel))),
			wantStatus: http.StatusForbidden,
			wantCode:   v1.CodeAuthorizationFailed,
			wantCause:  ErrAzureMetadataUnavailable.Error(),
		},
		"source deletion waiting for settled work": {
			err:        denial(v1.CodeAuthorizationUnavailable, httptest.NewRequest(http.MethodPut, target, nil), fmt.Errorf("%w: record r1 is still active", errSourceDeletionPending)),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   v1.CodeAuthorizationUnavailable,
			wantCause:  errSourceDeletionPending.Error(),
		},
		"conflict with downstream response body": {
			err:        fmt.Errorf("%w: %w", ErrLeaseHeld, azureResponseError(t, logSentinel)),
			wantStatus: http.StatusConflict,
			wantCode:   v1.CodeConflict,
			wantCause:  ErrLeaseHeld.Error(),
			wantType:   "*exported.ResponseError",
			logMessage: "Execution API request conflicted",
		},
		"conflict from an unverified caller": {
			err:        ErrLeaseHeld,
			wantStatus: http.StatusConflict,
			wantCode:   v1.CodeConflict,
			wantCause:  ErrLeaseHeld.Error(),
			logMessage: "Execution API request conflicted",
			unverified: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, wantCaller := ctx, worker
			if tc.unverified {
				ctx, wantCaller = t.Context(), unknownCaller
			}
			ctx, logs := observedContext(ctx)
			rec := httptest.NewRecorder()
			response := ErrorResponse(ctx, tc.err, http.MethodPut, target)
			require.NoError(t, response.Apply(ctx, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
			requireHTTPCode(t, rec, tc.wantStatus, tc.wantCode)
			var body v1.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Contains(t, body.Error.Message, tc.wantMessage)
			require.NotContains(t, rec.Body.String(), worker, "the caller is logged, never returned")

			message := tc.logMessage
			if message == "" {
				message = "Execution API denied request"
			}
			entries := logs.FilterMessage(message).All()
			require.Len(t, entries, 1, "logs: %v", logs.All())
			denial := entries[0].ContextMap()
			require.Equal(t, wantCaller, denial[authz.LogFieldCaller])
			reason, _ := denial[authz.LogFieldReason].(string)
			require.Equal(t, tc.wantReason, reason)
			require.Equal(t, tc.wantCause, denial["cause"])
			if tc.wantType != "" {
				require.Equal(t, tc.wantType, denial["causeType"])
			}
			requireNoLogged(t, logs, rec.Body.String(), logSentinel)
			if tc.wantFields == "" {
				require.NotContains(t, denial, authz.LogFieldFields)
			} else {
				require.Equal(t, tc.wantFields, denial[authz.LogFieldFields])
			}
		})
	}
}

// logSentinel stands for a secret a downstream response body can carry.
const logSentinel = "sentinel-response-secret"

func azureResponseError(t *testing.T, body string) error {
	request := httptest.NewRequest(http.MethodGet, "https://management.azure.com/subscriptions/s/resourcegroups/g", nil)
	return runtime.NewResponseError(&http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"AuthorizationFailed","message":"` + body + `"}}`)),
		Request:    request,
	})
}

// requireNoLogged fails if sentinel appears in the response or in any field
// of any log entry.
func requireNoLogged(t *testing.T, logs *observer.ObservedLogs, response, sentinel string) {
	t.Helper()
	require.NotContains(t, response, sentinel)
	for _, entry := range logs.All() {
		require.NotContains(t, entry.Message, sentinel)
		require.NotContains(t, fmt.Sprint(entry.ContextMap()), sentinel)
	}
}

// observedContext returns ctx logging to an in-memory observer.
func observedContext(ctx context.Context) (context.Context, *observer.ObservedLogs) {
	core, logs := observer.New(zap.InfoLevel)
	return logr.NewContext(ctx, zapr.NewLogger(zap.New(core))), logs
}

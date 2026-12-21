// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// FrontendIngress admits writes UCP routes to a provider in enforce mode. It verifies the
// execution envelope UCP attached against the request the provider received, claims the operation
// through UCP and runs the controller under the sole held operation. Reads pass through. A
// request without a verifiable envelope never reaches a controller, so writes fail closed until
// UCP attaches envelopes.
type FrontendIngress struct {
	client *Client
	ucp    string
	self   string
	now    func() time.Time
}

// NewFrontendIngress returns the ingress for component, the provider's short name such as
// "applications-rp". The namespace comes from the client's trusted configuration.
func NewFrontendIngress(client *Client, component string) (*FrontendIngress, error) {
	if client == nil || client.namespace == "" {
		return nil, errors.New("frontend ingress requires a data-access client with a namespace")
	}
	self, ucp := component+"."+client.namespace+".svc", "ucp."+client.namespace+".svc"
	if !execution.ValidComponentName(self) || self == ucp {
		return nil, errors.New("frontend ingress requires a canonical provider component")
	}
	return &FrontendIngress{client: client, ucp: ucp, self: self, now: time.Now}, nil
}

type capturedInputKey struct{}

type capturedInput struct {
	input execution.Input
	err   error
}

// Capture reads a write's input exactly as received, before the path is lowercased, because UCP
// hashed the request it sent with its original path.
func (i *FrontendIngress) Capture(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWrite(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		input, err := execution.InputFromRequest(r, "", execution.MaxRoutedBodyBytes)
		ctx := context.WithValue(r.Context(), capturedInputKey{}, capturedInput{input: input, err: err})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Admit verifies, claims and dispatches a routed write. It must run after the ARM request context
// is installed.
func (i *FrontendIngress) Admit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWrite(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		captured, ok := ctx.Value(capturedInputKey{}).(capturedInput)
		arm := v1.ARMRequestContextFromContext(ctx)
		if !ok || arm == nil {
			i.fail(w, r, errors.New("frontend ingress is not fully installed"))
			return
		}
		if captured.err != nil {
			writeIngressError(w, r, http.StatusBadRequest, v1.ErrorDetails{Code: v1.CodeInvalidRequestContent, Message: "The request cannot be verified as routed input."})
			return
		}
		work, err := routedWork(r, arm, captured.input)
		if err != nil {
			writeIngressError(w, r, http.StatusBadRequest, v1.ErrorDetails{Code: v1.CodeInvalidRequestContent, Message: err.Error()})
			return
		}
		verifier, err := execution.NewUCPRequestVerifier(NewAuthorityReader(i.client), execution.ContextIdentity{}, i.now, i.ucp, i.self)
		if err != nil {
			i.fail(w, r, err)
			return
		}
		if _, err := verifier.VerifyRequestFromUCP(ctx, r.Header, work); err != nil {
			i.fail(w, r, err)
			return
		}
		envelope, err := execution.EnvelopeFromHeader(r.Header)
		if err != nil {
			i.fail(w, r, err)
			return
		}
		claimed, claim, err := i.client.ClaimFrontend(ctx, ClaimRequest{Envelope: envelope, Work: work})
		if err != nil {
			i.fail(w, r, err)
			return
		}
		if claim.Outcome == "completed" {
			result := claim.Result
			if len(result) == 0 {
				result = json.RawMessage(`{}`)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(result)
			return
		}
		execution.RemoveEnvelopeHeader(r.Header)
		held, _ := OperationFromContext(claimed)
		tracked := &heldResponseWriter{ResponseWriter: w, ctx: claimed, client: i.client, held: held}
		next.ServeHTTP(tracked, r.WithContext(withHandoffTracker(claimed, &tracked.handedOff)))
		if !tracked.wroteHeader {
			// net/http would answer 200 implicitly, after the operation could be settled.
			tracked.WriteHeader(http.StatusOK)
		}
	})
}

// heldResponseWriter settles the claimed operation when the controller answers without handing the
// work off. Once a provider claims an operation, only its holder may end it, so the response alone
// never does.
//
// A rejection releases the operation. Otherwise it stays held until its lease expires, and UCP
// answers the caller's retry of the same callback with a conflict that hides the controller's
// error. The lease is released before the rejection is written, so the retry claims the operation
// again and runs the controller, which reports the error again or, once its cause is fixed,
// succeeds. Completing the operation instead would make the retry replay it as a success.
//
// A synchronous success, such as a listSecrets action or a synchronous PUT, completes the
// operation as succeeded before the response is written. UCP pins the evidence of the response's
// outputs as it receives the response, before it relays it, so a dependent write whose runtime
// slots read those outputs can be checked against them. Left running, the operation has no
// evidence and every such write is denied. The completion records the same result a worker
// records, never the response body, so UCP stores no secret a synchronous action returned. A
// redelivery of the same envelope replays that result, not the response; a write built from the
// replay fails the check of its runtime slots.
type heldResponseWriter struct {
	http.ResponseWriter
	ctx         context.Context
	client      *Client
	held        Operation
	handedOff   atomic.Bool
	wroteHeader bool
}

func (w *heldResponseWriter) WriteHeader(status int) {
	if !w.wroteHeader && status >= http.StatusOK {
		w.wroteHeader = true
		if !w.handedOff.Load() {
			switch {
			case status >= http.StatusBadRequest:
				w.release()
			case status < http.StatusMultipleChoices:
				w.complete()
			}
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *heldResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *heldResponseWriter) release() {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), heldReleaseTimeout)
	defer cancel()
	if err := w.client.Release(ctx, w.held); err != nil {
		ucplog.FromContextOrDiscard(w.ctx).Error(err, "Failed to release a rejected routed request's operation; it stays held until its lease expires",
			"recordId", w.held.Envelope.RecordID, "operationId", w.held.Envelope.OperationID)
	}
}

// complete ends a synchronous success's operation as succeeded. A failure leaves the operation
// running, so a write that reads its outputs is still denied rather than admitted without evidence.
func (w *heldResponseWriter) complete() {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), heldReleaseTimeout)
	defer cancel()
	if err := w.client.Complete(ctx, Complete{Operation: w.held, State: execution.OperationSucceeded, Result: syncSucceededResult}); err != nil {
		ucplog.FromContextOrDiscard(w.ctx).Error(err, "Failed to complete a synchronous routed request's operation; writes that read its outputs are denied",
			"recordId", w.held.Envelope.RecordID, "operationId", w.held.Envelope.OperationID)
	}
}

// syncSucceededResult is the result a worker records for a succeeded operation.
var syncSucceededResult = json.RawMessage(`{"state":"` + string(v1.ProvisioningStateSucceeded) + `"}`)

// heldReleaseTimeout bounds settling a routed request's operation.
const heldReleaseTimeout = 10 * time.Second

type handoffKey struct{}

// withHandoffTracker lets StartHeldAsync record that the controller handed the held operation off.
func withHandoffTracker(ctx context.Context, handedOff *atomic.Bool) context.Context {
	return context.WithValue(ctx, handoffKey{}, handedOff)
}

// markHandoff records that the held operation was handed off, so a later rejection leaves it to
// the hand-off's own lifecycle.
func markHandoff(ctx context.Context) {
	if handedOff, ok := ctx.Value(handoffKey{}).(*atomic.Bool); ok {
		handedOff.Store(true)
	}
}

// routedWork names the work the provider received. ClaimFrontend requires the ARM context's
// resource ID; the action follows UCP's request mapping, compared case-insensitively.
func routedWork(r *http.Request, arm *v1.ARMRequestContext, input execution.Input) (execution.RoutedWork, error) {
	typ := arm.ResourceID.Type()
	if typ == "" || arm.ResourceID.Name() == "" {
		return execution.RoutedWork{}, errors.New("routed writes must target a resource")
	}
	var action string
	switch r.Method {
	case http.MethodPut, http.MethodPatch:
		action = typ + "/write"
	case http.MethodDelete:
		action = typ + "/delete"
	case http.MethodPost:
		path := strings.TrimSuffix(r.URL.Path, "/")
		action = typ + "/" + path[strings.LastIndex(path, "/")+1:] + "/action"
	}
	return execution.RoutedWork{ResourceID: arm.ResourceID.String(), Action: action, Input: input}, nil
}

func (i *FrontendIngress) fail(w http.ResponseWriter, r *http.Request, err error) {
	ucplog.FromContextOrDiscard(r.Context()).Info("Frontend ingress denied a routed request", "error", err.Error())
	var denied *authz.DeniedError
	if errors.As(err, &denied) {
		if response, convErr := denied.ErrorResponse(); convErr == nil && response.Error != nil {
			writeIngressError(w, r, authz.StatusForCode(denied.Code), *response.Error)
			return
		}
	}
	var remote *RemoteError
	if errors.As(err, &remote) {
		writeIngressError(w, r, remote.Status, remote.Details)
		return
	}
	if errors.Is(err, execution.ErrEnvelopeMissing) || errors.Is(err, execution.ErrEnvelopeMalformed) ||
		errors.Is(err, execution.ErrEnvelopeTooLarge) || errors.Is(err, execution.ErrEnvelopeUnsupportedVersion) {
		writeIngressError(w, r, authz.StatusForCode(v1.CodeOperationNotAssigned), v1.ErrorDetails{Code: v1.CodeOperationNotAssigned, Message: "The request carries no valid execution envelope."})
		return
	}
	writeIngressError(w, r, http.StatusInternalServerError, v1.ErrorDetails{Code: v1.CodeInternal, Message: "The routed request could not be admitted."})
}

func writeIngressError(w http.ResponseWriter, r *http.Request, status int, details v1.ErrorDetails) {
	if details.Target == "" {
		details.Target = r.URL.Path
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v1.ErrorResponse{Error: &details})
}

func isWrite(method string) bool {
	switch method {
	case http.MethodPut, http.MethodPatch, http.MethodPost, http.MethodDelete:
		return true
	}
	return false
}

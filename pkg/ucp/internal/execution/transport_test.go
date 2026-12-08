// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

const (
	transportNamespace = "radius-system"
	routedBody         = `{"properties":{}}`
	routedURL          = "http://dynamic-rp:8082/resource?api-version=2023-10-01-preview"
)

var transportComponents = []string{"applications-rp", "dynamic-rp"}

// recorder captures what the next transport receives.
type recorder struct {
	requests []*http.Request
	bodies   []string
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		_ = req.Body.Close()
		body = string(b)
	}
	r.requests = append(r.requests, req)
	r.bodies = append(r.bodies, body)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

// trackedBody reports whether the transport closed the request body.
type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error { b.closed = true; return nil }

func boundOperation(t *testing.T) (*Store, *model.Operation) {
	t.Helper()
	s, _ := fixture(t)
	r, etag, err := s.CreateRecord(t.Context(), approval(), time.Time{})
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, operation())
	require.NoError(t, err)
	return s, op
}

func routedRequest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	require.NoError(t, err)
	return req
}

func newTransport(t *testing.T, next http.RoundTripper) http.RoundTripper {
	t.Helper()
	transport, err := NewEnvelopeTransport(next, transportNamespace, transportComponents)
	require.NoError(t, err)
	return transport
}

func TestNewEnvelopeTransportRequiresConfiguration(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]struct {
		next       http.RoundTripper
		namespace  string
		components []string
	}{
		"nil next":            {nil, transportNamespace, transportComponents},
		"empty namespace":     {&recorder{}, "", transportComponents},
		"no components":       {&recorder{}, transportNamespace, nil},
		"noncanonical member": {&recorder{}, transportNamespace, []string{"Dynamic-RP"}},
	} {
		_, err := NewEnvelopeTransport(args.next, args.namespace, args.components)
		require.Error(t, err, name)
	}
}

func TestEnvelopeTransportStripsInboundHeader(t *testing.T) {
	t.Parallel()
	_, op := boundOperation(t)
	spoof, err := op.Envelope().MarshalHeader()
	require.NoError(t, err)

	next := &recorder{}
	req := routedRequest(t, http.MethodPut, routedURL, routedBody)
	req.Header.Set(model.EnvelopeHeader, spoof)
	req.Header["x-radius-execution-envelope"] = []string{spoof}
	req.Header.Set("X-Other", "kept")

	resp, err := newTransport(t, next).RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Len(t, next.requests, 1)
	_, err = model.EnvelopeFromHeader(next.requests[0].Header)
	require.ErrorIs(t, err, model.ErrEnvelopeMissing, "an unbound request never carries an envelope")
	require.Equal(t, "kept", next.requests[0].Header.Get("X-Other"))
	require.Equal(t, routedBody, next.bodies[0])
	require.Len(t, req.Header.Values(model.EnvelopeHeader), 1, "the caller's request is not mutated")
}

func TestEnvelopeTransportReadDestinationHostMatching(t *testing.T) {
	t.Parallel()
	for host, want := range map[string]error{
		"dynamic-rp": nil, "dynamic-rp.radius-system": nil, "dynamic-rp.radius-system.svc": nil,
		"Dynamic-RP.Radius-System.svc.cluster.local.": nil,
		"ｄｙｎａｍｉｃ-rp.radius-system":                    nil, "dynamic-rp\u3002radius-system": nil,
		"dynamic-rp.other-ns.svc.cluster.local": ErrEnvelopeBindingMismatch,
		"applications-rp.radius-system.svc":     ErrEnvelopeBindingMismatch,
		"applications-rp\u3002radius-system":    ErrEnvelopeBindingMismatch,
		"unknown":                               ErrEnvelopeBindingMismatch,
		"dynamic-rp\u200d.radius-system":        ErrEnvelopeBindingInvalid,
	} {
		t.Run(host, func(t *testing.T) {
			next := &recorder{}
			transport := newTransport(t, next)
			req := routedRequest(t, http.MethodGet, "http://"+host+":8082/resource", "")
			req = req.WithContext(withReadDestination(req.Context(), "dynamic-rp.radius-system.svc"))
			_, err := transport.RoundTrip(req)
			if want != nil {
				require.ErrorIs(t, err, want)
				require.Empty(t, next.requests)
			} else {
				require.NoError(t, err)
				require.Len(t, next.requests, 1)
			}
		})
	}
}

func TestEnvelopeTransportAttachesBoundEnvelope(t *testing.T) {
	t.Parallel()
	_, op := boundOperation(t)
	want, err := op.Envelope().MarshalHeader()
	require.NoError(t, err)

	// The authenticated transport underneath accepts every spelling of the
	// Service DNS name, so binding must accept the same spellings.
	for _, host := range []string{"dynamic-rp:8082", "dynamic-rp.radius-system:8082", "dynamic-rp.radius-system.svc",
		"dynamic-rp.radius-system.svc.cluster.local", "DYNAMIC-RP.radius-system.svc", "dynamic-rp.radius-system.svc.",
		"dynamic-rp.radius-system.svc.custom.cluster:8082",
		"dynamic-rp.radius-system.svc.cluster.local:8082", "Dynamic-RP.Radius-System.SVC:8082", "dynamic-rp.radius-system.svc.:8082",
		"DYNAMIC-RP.radius-system.svc.cluster.local.:8082",
		"ｄｙｎａｍｉｃ-rp.radius-system:5443", "dynamic-rp\u3002radius-system:5443",
		"dynamic\u00ad-rp.radius-system.svc.cluster.local:5443"} {
		t.Run(host, func(t *testing.T) {
			next := &recorder{}
			req := routedRequest(t, http.MethodPut, "http://"+host+"/resource?api-version=2023-10-01-preview", routedBody)
			req.Header.Set(model.EnvelopeHeader, "v=1;recordId=spoofed")
			req = req.WithContext(WithRoutedOperation(req.Context(), op))

			resp, err := newTransport(t, next).RoundTrip(req)
			require.NoError(t, err, host)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, []string{want}, next.requests[0].Header.Values(model.EnvelopeHeader), host)
			require.Equal(t, routedBody, next.bodies[0], "the forwarded body is unchanged")
		})
	}
}

func TestEnvelopeTransportFailsClosedOnBindingMismatch(t *testing.T) {
	t.Parallel()
	_, op := boundOperation(t)
	nonCanonical := *op
	nonCanonical.ID = strings.ToUpper(op.ID)

	for name, tc := range map[string]struct {
		op       *model.Operation
		method   string
		target   string
		body     string
		sentinel error
	}{
		"other component":      {op, http.MethodPut, "http://applications-rp:8080/resource?api-version=2023-10-01-preview", routedBody, ErrEnvelopeBindingMismatch},
		"IDNA other component": {op, http.MethodPut, "http://applications-rp\u3002radius-system:5443/resource?api-version=2023-10-01-preview", routedBody, ErrEnvelopeBindingMismatch},
		"invalid IDNA":         {op, http.MethodPut, "http://dynamic-rp\u200d.radius-system:5443/resource?api-version=2023-10-01-preview", routedBody, ErrEnvelopeBindingInvalid},
		"IDNA other body":      {op, http.MethodPut, "http://dynamic-rp\u3002radius-system:5443/resource?api-version=2023-10-01-preview", `{"properties":{"x":1}}`, ErrEnvelopeBindingMismatch},
		"unknown host":         {op, http.MethodPut, "http://dynamic-rp.other-ns:8082/resource?api-version=2023-10-01-preview", routedBody, ErrEnvelopeBindingMismatch},
		"other component FQDN": {op, http.MethodPut, "http://Applications-RP.radius-system.svc.cluster.local.:8080/resource?api-version=2023-10-01-preview", routedBody, ErrEnvelopeBindingMismatch},
		"other namespace FQDN": {op, http.MethodPut, "http://dynamic-rp.other-ns.svc.cluster.local:8082/resource?api-version=2023-10-01-preview", routedBody, ErrEnvelopeBindingMismatch},
		"svc label prefix":     {op, http.MethodPut, "http://dynamic-rp.radius-system.svcx:8082/resource?api-version=2023-10-01-preview", routedBody, ErrEnvelopeBindingMismatch},
		"component suffix":     {op, http.MethodPut, "http://x-dynamic-rp.radius-system.svc:8082/resource?api-version=2023-10-01-preview", routedBody, ErrEnvelopeBindingMismatch},
		"other body":           {op, http.MethodPut, routedURL, `{"properties":{"x":1}}`, ErrEnvelopeBindingMismatch},
		"other path":           {op, http.MethodPut, "http://dynamic-rp:8082/other?api-version=2023-10-01-preview", routedBody, ErrEnvelopeBindingMismatch},
		"other method":         {op, http.MethodPatch, routedURL, routedBody, ErrEnvelopeBindingMismatch},
		"extra query":          {op, http.MethodPut, routedURL + "&x=1", routedBody, ErrEnvelopeBindingInvalid},
		"oversize body":        {op, http.MethodPut, routedURL, strings.Repeat(" ", int(model.MaxRoutedBodyBytes)+1), ErrEnvelopeBindingInvalid},
		"noncanonical IDs":     {&nonCanonical, http.MethodPut, routedURL, routedBody, ErrEnvelopeBindingInvalid},
		"nil bound op value":   {nil, http.MethodPut, routedURL, routedBody, ErrEnvelopeBindingInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			next := &recorder{}
			body := &trackedBody{Reader: strings.NewReader(tc.body)}
			req := routedRequest(t, tc.method, tc.target, "")
			req.Body = body
			req = req.WithContext(WithRoutedOperation(req.Context(), tc.op))

			resp, err := newTransport(t, next).RoundTrip(req)
			require.Nil(t, resp)
			require.ErrorIs(t, err, tc.sentinel)
			require.Empty(t, next.requests, "a mismatched request is never sent")
			require.True(t, body.closed, "RoundTrip closes the body on error")
		})
	}
}

// TestEnvelopeRoundTrip forwards a bound request through the transport to a
// resource provider handler that verifies it with the real verifier against
// UCP's store.
func TestEnvelopeRoundTrip(t *testing.T) {
	t.Parallel()
	store, op := boundOperation(t)
	verifier, err := model.NewUCPRequestVerifier(model.NewReader(store.db), model.ContextIdentity{}, store.now, "ucp.radius-system.svc", "dynamic-rp.radius-system.svc")
	require.NoError(t, err)

	type result struct {
		read *model.OperationRead
		err  error
	}
	results := make(chan result, 1)
	rp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The test server stands in for mTLS authentication of UCP.
		ctx := authz.WithIdentity(r.Context(), authz.Identity{Component: "ucp", Namespace: transportNamespace})
		in, err := model.InputFromRequest(r, "", model.MaxRoutedBodyBytes)
		if err != nil {
			results <- result{err: err}
			return
		}
		read, err := verifier.VerifyRequestFromUCP(ctx, r.Header, model.RoutedWork{ResourceID: "/resource", Action: "write", Input: in})
		results <- result{read, err}
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(body)
	}))
	t.Cleanup(rp.Close)

	// Route every downstream alias to the test server.
	dial := &redirect{target: rp.Listener.Addr().String()}
	client := &http.Client{Transport: newTransport(t, dial)}

	send := func(bound *model.Operation, spoof string) result {
		t.Helper()
		req := routedRequest(t, http.MethodPut, routedURL, routedBody)
		if spoof != "" {
			req.Header.Set(model.EnvelopeHeader, spoof)
		}
		if bound != nil {
			req = req.WithContext(WithRoutedOperation(req.Context(), bound))
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		echoed, _ := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, routedBody, string(echoed))
		return <-results
	}

	accepted := send(op, "")
	require.NoError(t, accepted.err)
	require.Equal(t, op.ID, accepted.read.Operation.ID)

	// A spoofed envelope on an unbound request is stripped, so the receiver
	// denies it as unassigned instead of trusting the caller's copy.
	envelope, err := op.Envelope().MarshalHeader()
	require.NoError(t, err)
	spoofed := send(nil, envelope)
	require.Nil(t, spoofed.read)
	denied, ok := errors.AsType[*authz.DeniedError](spoofed.err)
	require.True(t, ok, "expected denial, got %v", spoofed.err)
	require.Equal(t, v1.CodeOperationNotAssigned, denied.Code)
	require.ErrorIs(t, spoofed.err, model.ErrEnvelopeMissing)
}

// redirect sends every request to target while keeping the original Host.
type redirect struct{ target string }

func (r *redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Host = r.target
	out.Host = req.URL.Host
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		out.Body = io.NopCloser(bytes.NewReader(b))
	}
	return http.DefaultTransport.RoundTrip(out)
}

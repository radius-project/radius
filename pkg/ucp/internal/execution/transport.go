// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/mtls"
)

var (
	// ErrEnvelopeBindingMismatch means a request bound to an execution
	// operation is not the work that operation approved: it goes to another
	// component or carries other input. UCP does not send it.
	ErrEnvelopeBindingMismatch = errors.New("forwarded request does not match its execution operation")
	// ErrEnvelopeBindingInvalid means a bound request or operation cannot be
	// checked, for example a nil operation or unreadable input. UCP does not
	// send it.
	ErrEnvelopeBindingInvalid = errors.New("forwarded request binding is invalid")
)

type routedOperationKey struct{}

// WithRoutedOperation binds the request UCP is about to forward to op. Only a
// UCP component that holds op from its own store may call it. The envelope
// transport then attaches op's envelope, after checking that the request is
// op's approved work for op's assigned component.
func WithRoutedOperation(ctx context.Context, op *model.Operation) context.Context {
	return context.WithValue(ctx, routedOperationKey{}, routedOperation{op: op})
}

// withRoutedPath binds req, as WithRoutedOperation does, and records the
// escaped path op's input was bound from. The transport then accepts the
// request under a downstream path base, such as the one a custom deployment
// engine URL adds, and removes that base before hashing.
func withRoutedPath(req *http.Request, op *model.Operation) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), routedOperationKey{}, routedOperation{op: op, path: req.URL.EscapedPath()}))
}

// routedOperation distinguishes a bound nil operation, which fails closed, from
// an unbound request. path, when set, is the escaped path op's input was bound
// from.
type routedOperation struct {
	op   *model.Operation
	path string
}

type finalizerKey struct{}

type readDestinationKey struct{}

// withReadDestination has the envelope transport send an unbound request
// only to component, the one UCP admitted a callback read for.
func withReadDestination(ctx context.Context, component string) context.Context {
	return context.WithValue(ctx, readDestinationKey{}, component)
}

// callbackFinalizer records the downstream outcome of a request UCP admitted
// for an execution operation: the response, or the transport error when no
// response was received. It may replace resp.Body after reading it, and must
// leave an equivalent body.
type callbackFinalizer func(ctx context.Context, resp *http.Response, err error)

// withFinalizer has the envelope transport call finish once, after the
// request is sent or fails.
func withFinalizer(ctx context.Context, finish callbackFinalizer) context.Context {
	return context.WithValue(ctx, finalizerKey{}, finish)
}

// NewEnvelopeTransport returns a transport that removes every inbound copy of
// model.EnvelopeHeader, so an external caller can never supply one. A request
// bound with WithRoutedOperation gets the operation's canonical envelope only
// when its destination host is the operation's assigned component and its
// input hashes to the operation's InputHash. Otherwise RoundTrip returns
// ErrEnvelopeBindingMismatch or ErrEnvelopeBindingInvalid and sends nothing.
// An unbound request is forwarded without reading its body.
//
// namespace and components name the destinations next authenticates. A
// destination host names a component exactly when mtls.NormalizeComponentHost,
// the authenticated transport's own matcher, says it does.
func NewEnvelopeTransport(next http.RoundTripper, namespace string, components []string) (http.RoundTripper, error) {
	if next == nil || namespace == "" || len(components) == 0 {
		return nil, errors.New("envelope transport requires a next transport, namespace and components")
	}
	for _, c := range components {
		if !model.ValidComponentName(c + "." + namespace + ".svc") {
			return nil, fmt.Errorf("envelope transport component %q is not canonical", c)
		}
	}
	return &envelopeTransport{next: next, namespace: namespace, components: slices.Clone(components)}, nil
}

type envelopeTransport struct {
	next       http.RoundTripper
	namespace  string
	components []string
}

// RoundTrip implements http.RoundTripper.
func (t *envelopeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.roundTrip(req)
	if finish, ok := req.Context().Value(finalizerKey{}).(callbackFinalizer); ok && finish != nil {
		// The outcome is recorded even when the caller has gone away.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), compensationTimeout)
		finish(ctx, resp, err)
		cancel()
	}
	return resp, err
}

func (t *envelopeTransport) roundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	model.RemoveEnvelopeHeader(out.Header)

	bound, ok := req.Context().Value(routedOperationKey{}).(routedOperation)
	if !ok {
		if reader, ok := req.Context().Value(readDestinationKey{}).(string); ok {
			if err := t.checkReadDestination(out, reader); err != nil {
				if out.Body != nil {
					_ = out.Body.Close()
				}
				return nil, err
			}
		}
		return t.next.RoundTrip(out)
	}
	value, err := t.bind(out, bound)
	if err != nil {
		// RoundTrip must close the body even when it returns an error.
		if out.Body != nil {
			_ = out.Body.Close()
		}
		return nil, err
	}
	out.Header.Set(model.EnvelopeHeader, value)
	return t.next.RoundTrip(out)
}

// checkReadDestination checks that out is sent to reader, the component UCP
// admitted an unbound callback read for.
func (t *envelopeTransport) checkReadDestination(out *http.Request, reader string) error {
	_, component, err := mtls.NormalizeComponentHost(hostname(out.URL.Host), t.namespace, t.components)
	if err != nil {
		return fmt.Errorf("%w: invalid destination host: %w", ErrEnvelopeBindingInvalid, err)
	}
	if component == "" || component+"."+t.namespace+".svc" != reader {
		return fmt.Errorf("%w: destination is not the component the read was admitted for", ErrEnvelopeBindingMismatch)
	}
	return nil
}

// bind checks that out is the bound operation's approved work and returns its
// envelope. On success out.Body is replaced with the bytes that were hashed.
func (t *envelopeTransport) bind(out *http.Request, bound routedOperation) (string, error) {
	op := bound.op
	if op == nil {
		return "", fmt.Errorf("%w: no operation", ErrEnvelopeBindingInvalid)
	}
	value, err := op.Envelope().MarshalHeader()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrEnvelopeBindingInvalid, err)
	}
	_, component, err := mtls.NormalizeComponentHost(hostname(out.URL.Host), t.namespace, t.components)
	if err != nil {
		return "", fmt.Errorf("%w: invalid destination host: %w", ErrEnvelopeBindingInvalid, err)
	}
	if component == "" || component+"."+t.namespace+".svc" != op.Approval.AssignedComponent {
		return "", fmt.Errorf("%w: destination is not the assigned component", ErrEnvelopeBindingMismatch)
	}
	// The proxy has already removed UCP's path base. It then adds the
	// downstream URL's path base, if any, in front of the bound path; only
	// that base is removed before hashing.
	base := ""
	if bound.path != "" {
		prefix, ok := strings.CutSuffix(out.URL.EscapedPath(), bound.path)
		if !ok || (prefix != "" && (!strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/"))) {
			return "", fmt.Errorf("%w: path is not the bound path under a path base", ErrEnvelopeBindingMismatch)
		}
		base = prefix
	}
	in, err := model.InputFromRequest(out, base, model.MaxRoutedBodyBytes)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrEnvelopeBindingInvalid, err)
	}
	hash, err := in.Hash()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrEnvelopeBindingMismatch, err)
	}
	if hash != op.Approval.InputHash {
		return "", fmt.Errorf("%w: input differs from the approved input", ErrEnvelopeBindingMismatch)
	}
	return value, nil
}

func hostname(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return hostport
}

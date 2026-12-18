// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

// sendRequest sends one PUT with ctx through an SDK pipeline whose transport
// answers status, and returns the last request's headers and the call count.
func sendRequest(t *testing.T, ctx context.Context, status int) (http.Header, int) {
	t.Helper()
	var header http.Header
	calls := 0
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		header = req.Header.Clone()
		return &http.Response{StatusCode: status, Body: http.NoBody, Request: req}, nil
	})
	pipeline := azruntime.NewPipeline("test", "v1", azruntime.PipelineOptions{}, &policy.ClientOptions{Transport: transport})
	req, err := azruntime.NewRequest(ctx, http.MethodPut, "http://ucp.invalid/resource")
	require.NoError(t, err)
	_, err = pipeline.Do(req)
	require.NoError(t, err)
	return header, calls
}

func TestProviderRequestContext(t *testing.T) {
	t.Parallel()
	op := Operation{
		Envelope: execution.Envelope{RecordID: uuid.NewString(), OperationID: uuid.NewString()},
		Attempt:  execution.Attempt{ID: uuid.NewString(), Generation: 2, Proof: strings.Repeat("A", 43)},
	}
	wantEnvelope, err := op.Envelope.MarshalHeader()
	require.NoError(t, err)
	wantAttempt, err := execution.FormatAttemptHeader(op.Attempt)
	require.NoError(t, err)
	setExtra := func(h http.Header) error { h.Set("X-Extra", "value"); return nil }

	t.Run("held operation", func(t *testing.T) {
		t.Parallel()
		ctx, err := ProviderRequestContext(WithOperation(t.Context(), op), setExtra)
		require.NoError(t, err)
		header, calls := sendRequest(t, ctx, http.StatusServiceUnavailable)
		// UCP approves a provider request once, so it is not retried.
		require.Equal(t, 1, calls)
		require.Equal(t, wantEnvelope, header.Get(execution.EnvelopeHeader))
		require.Equal(t, wantAttempt, header.Get(execution.AttemptHeader))
		require.Equal(t, "value", header.Get("X-Extra"))
	})
	t.Run("no operation", func(t *testing.T) {
		t.Parallel()
		ctx, err := ProviderRequestContext(t.Context(), func(http.Header) error { return errors.New("must not be called") })
		require.NoError(t, err)
		header, _ := sendRequest(t, ctx, http.StatusOK)
		require.Empty(t, header.Get(execution.EnvelopeHeader))
		require.Empty(t, header.Get(execution.AttemptHeader))
	})
	t.Run("set fails", func(t *testing.T) {
		t.Parallel()
		_, err := ProviderRequestContext(WithOperation(t.Context(), op), func(http.Header) error { return errors.New("boom") })
		require.ErrorContains(t, err, "boom")
	})
}

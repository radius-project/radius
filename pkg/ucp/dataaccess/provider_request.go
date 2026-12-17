// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"fmt"
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/radius-project/radius/pkg/authz/execution"
)

// ProviderRequestContext returns ctx carrying, when ctx holds a claimed
// operation, the held operation's envelope and lease attempt, which make an
// SDK request sent with it a provider request UCP approves under that
// operation. set, if not nil, adds the request's own headers. UCP approves
// each provider request once, so the SDK does not retry it. Without a held
// operation ctx is returned unchanged and set is not called.
func ProviderRequestContext(ctx context.Context, set func(http.Header) error) (context.Context, error) {
	op, ok := OperationFromContext(ctx)
	if !ok {
		return ctx, nil
	}
	header, err := execution.CallbackHeaders(op.Envelope, op.Attempt)
	if err != nil {
		return nil, fmt.Errorf("failed to build the provider request's operation headers: %w", err)
	}
	if set != nil {
		if err := set(header); err != nil {
			return nil, err
		}
	}
	ctx = policy.WithRetryOptions(ctx, policy.RetryOptions{MaxRetries: -1})
	return policy.WithHTTPHeader(ctx, header), nil
}

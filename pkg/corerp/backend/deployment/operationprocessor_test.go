// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package deployment

import (
	"context"
	"errors"
	"testing"

	"github.com/radius-project/radius/pkg/corerp/renderers"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
)

type contextKey struct{}

// Each call resolves the processor from that call's context, so target credentials follow the
// operation held in it rather than one resolved when the controller was built.
func TestOperationDeploymentProcessorResolvesPerCall(t *testing.T) {
	var seen []any
	resolveErr := errors.New("no grant")
	p := NewOperationDeploymentProcessor(func(ctx context.Context) (DeploymentProcessor, error) {
		seen = append(seen, ctx.Value(contextKey{}))
		if ctx.Value(contextKey{}) == nil {
			return nil, resolveErr
		}
		return NewFailedDeploymentProcessor(errors.New("delegated")), nil
	})
	id := resources.MustParse("/planes/radius/local/resourceGroups/g/providers/Applications.Core/containers/c")
	held := context.WithValue(t.Context(), contextKey{}, "op-1")

	_, err := p.Render(held, id, nil)
	require.ErrorContains(t, err, "delegated")
	_, err = p.Deploy(held, id, renderers.RendererOutput{})
	require.ErrorContains(t, err, "delegated")
	require.ErrorContains(t, p.Delete(held, id, []rpv1.OutputResource{}), "delegated")
	_, err = p.FetchSecrets(held, ResourceData{})
	require.ErrorContains(t, err, "delegated")

	// Without a held operation nothing is delegated: the resolution error is returned.
	_, err = p.Deploy(t.Context(), id, renderers.RendererOutput{})
	require.ErrorIs(t, err, resolveErr)
	require.ErrorIs(t, p.Delete(t.Context(), id, nil), resolveErr)
	require.Equal(t, []any{"op-1", "op-1", "op-1", "op-1", nil, nil}, seen)
}

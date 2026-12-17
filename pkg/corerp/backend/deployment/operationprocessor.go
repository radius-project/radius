// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package deployment

import (
	"context"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/corerp/renderers"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// NewOperationDeploymentProcessor returns a processor that resolves its delegate from each call's
// context. In authorization mode enforce the deployment target is reached only with brokered
// tokens for the operation held in that context, so the target clients cannot be built once at
// startup. A resolution error fails the call; nothing falls back to the provider's own identity.
func NewOperationDeploymentProcessor(resolve func(context.Context) (DeploymentProcessor, error)) DeploymentProcessor {
	return &operationDeploymentProcessor{resolve: resolve}
}

var _ DeploymentProcessor = (*operationDeploymentProcessor)(nil)

type operationDeploymentProcessor struct {
	resolve func(context.Context) (DeploymentProcessor, error)
}

func (p *operationDeploymentProcessor) Render(ctx context.Context, id resources.ID, resource v1.DataModelInterface) (renderers.RendererOutput, error) {
	dp, err := p.resolve(ctx)
	if err != nil {
		return renderers.RendererOutput{}, err
	}
	return dp.Render(ctx, id, resource)
}

func (p *operationDeploymentProcessor) Deploy(ctx context.Context, id resources.ID, rendererOutput renderers.RendererOutput) (rpv1.DeploymentOutput, error) {
	dp, err := p.resolve(ctx)
	if err != nil {
		return rpv1.DeploymentOutput{}, err
	}
	return dp.Deploy(ctx, id, rendererOutput)
}

func (p *operationDeploymentProcessor) Delete(ctx context.Context, id resources.ID, outputResources []rpv1.OutputResource) error {
	dp, err := p.resolve(ctx)
	if err != nil {
		return err
	}
	return dp.Delete(ctx, id, outputResources)
}

func (p *operationDeploymentProcessor) FetchSecrets(ctx context.Context, resourceData ResourceData) (map[string]any, error) {
	dp, err := p.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return dp.FetchSecrets(ctx, resourceData)
}

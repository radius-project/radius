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

package ucp

import (
	"context"
	"errors"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

// ErrAWSPlaneIssuerNotReady means the credential broker has not been built yet,
// so an AWS-plane call cannot get brokered credentials.
var ErrAWSPlaneIssuerNotReady = errors.New("the AWS plane credential broker is not ready")

// executionAWSPlaneBinding adapts the execution package's AWS-plane binding to
// the credential broker's.
type executionAWSPlaneBinding struct {
	bound func(context.Context) (execution.AWSPlaneWork, bool)
}

var _ credentialbroker.AWSPlaneBinding = executionAWSPlaneBinding{}

// NewAWSPlaneBinding returns the binding UCP's execution-record check sets on
// AWS-plane request and worker contexts.
func NewAWSPlaneBinding() credentialbroker.AWSPlaneBinding {
	return executionAWSPlaneBinding{bound: execution.BoundAWSPlaneWork}
}

// BoundAWSPlaneWork copies the bound record, resource and action.
func (b executionAWSPlaneBinding) BoundAWSPlaneWork(ctx context.Context) (credentialbroker.AWSPlaneWork, bool) {
	work, ok := b.bound(ctx)
	if !ok {
		return credentialbroker.AWSPlaneWork{}, false
	}
	return credentialbroker.AWSPlaneWork{RecordID: work.RecordID, ResourceID: work.ResourceID, Action: work.Action}, true
}

// DeferredAWSPlaneIssuer lets the AWS clients, which the server creates before
// the frontend starts, use the credential broker the frontend builds later.
// Until Set is called every call fails with ErrAWSPlaneIssuerNotReady.
type DeferredAWSPlaneIssuer struct {
	mu     sync.RWMutex
	issuer credentialbroker.AWSPlaneTokenIssuer
}

var _ credentialbroker.AWSPlaneTokenIssuer = (*DeferredAWSPlaneIssuer)(nil)

// Set sets the issuer that later calls use.
func (d *DeferredAWSPlaneIssuer) Set(issuer credentialbroker.AWSPlaneTokenIssuer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.issuer = issuer
}

// AWSPlaneToken calls the issuer, or fails if it is not set.
func (d *DeferredAWSPlaneIssuer) AWSPlaneToken(ctx context.Context, work credentialbroker.AWSPlaneWork) (*credentialbroker.AWSToken, error) {
	d.mu.RLock()
	issuer := d.issuer
	d.mu.RUnlock()
	if issuer == nil {
		return nil, ErrAWSPlaneIssuerNotReady
	}
	return issuer.AWSPlaneToken(ctx, work)
}

// ConfigureAWSPlane sets the credentials of the AWS plane's clients for the
// component authorization mode. In Enforce each call is brokered from its bound
// execution record, and an unbound call fails. Off and DryRun keep cfg's
// registered credential. A nil issuer is one that is never set, so every
// brokered call fails.
func ConfigureAWSPlane(cfg *aws.Config, config *Config, issuer *DeferredAWSPlaneIssuer) error {
	if issuer == nil {
		issuer = &DeferredAWSPlaneIssuer{}
	}
	return configureAWSPlane(cfg, config, issuer, NewAWSPlaneBinding())
}

func configureAWSPlane(cfg *aws.Config, config *Config, issuer credentialbroker.AWSPlaneTokenIssuer, binding credentialbroker.AWSPlaneBinding) error {
	return ucp_aws.ConfigureAWSPlaneCredentials(cfg, config.Authorization.EffectiveMode(), issuer, binding)
}

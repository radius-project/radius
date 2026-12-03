/*
Copyright 2023 The Radius Authors.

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
	"fmt"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// ExecutionRuntimeOrFallback returns the installed runtime or a fail-closed
// runtime without adapters for frontends outside Off mode.
func ExecutionRuntimeOrFallback(options *Options) *execution.Runtime {
	mode := options.Config.Authorization.EffectiveMode()
	if mode == authz.ModeOff {
		return nil
	}
	if options.Execution != nil {
		return options.Execution
	}
	return execution.NewRuntime(execution.RuntimeOptions{
		ComponentMode: mode,
		Submitter:     authz.Identity{Component: "bicep-de", Namespace: options.Config.Authorization.Namespace}.String(),
	})
}

// NewExecutionRuntime builds the execution API runtime when component authorization is not off,
// and returns nil when it is off. Adapters UCP cannot build from its configuration are left unset
// so their APIs fail closed with execution.ErrAdapterUnavailable: no production WorkResolver
// exists yet, so record issuance, callbacks and child operations report work as missing.
// Isolation readiness is also left unset until backend-access verification is
// available, so even the lease API cannot activate or reuse an enforce epoch.
//
// User authorization is an optional overlay, not an adapter. policy is nil unless
// userAuthorization.enabled is set; then no user check runs. Otherwise execution.CheckUser reads
// the mode from the policy runtime on every request, so Disabled skips the check.
func NewExecutionRuntime(config *Config, db database.Client, policy *authorization.PolicyRuntime) (*execution.Runtime, error) {
	mode := config.Authorization.EffectiveMode()
	if mode == authz.ModeOff {
		return nil, nil
	}
	catalog, err := authorization.NewCatalog(nil)
	if err != nil {
		return nil, fmt.Errorf("create execution catalog: %w", err)
	}
	options := execution.RuntimeOptions{
		ComponentMode: mode,
		Catalog:       catalog,
		Dependencies:  dependency.NewResolver(),
		Submitter:     authz.Identity{Component: "bicep-de", Namespace: config.Authorization.Namespace}.String(),
		Now:           time.Now,
	}
	// An invalid ownership table leaves the router missing, so the APIs that route fail closed
	// without changing whether UCP starts.
	if router, err := NewComponentRouter(config); err == nil {
		options.Router = router
	}
	if db != nil {
		options.Store = execution.NewStore(db, time.Now).WithNonEnforceConfirmation(config.ExecutionModeFence.ConfirmNonEnforceStopped)
	}
	// Avoid a typed-nil interface, so an unconfigured policy runtime means no overlay.
	if policy != nil {
		options.Policy = policy
	}
	if issuer := kubernetesIssuer(config); issuer != "" {
		subjects, err := execution.NewKubernetesSubjectResolver(issuer)
		if err != nil {
			return nil, fmt.Errorf("create execution subject resolver: %w", err)
		}
		options.Subjects = subjects
	}
	return execution.NewRuntime(options), nil
}

// PublishExecutionModeFence latches in the mode fence that this UCP serves outside component
// authorization enforce mode, so no inventory owner from before it can authorize a delete once
// enforce resumes, and enforce cannot resume until an operator confirms the latch's token. UCP is
// the only publisher; resource providers are fenced by credential revocation. Callers publish
// before they serve; a failure must stop startup. The latch never expires, so it needs no renewal. In enforce mode it publishes nothing and only logs an unconfirmed latch, so an operator
// can read its token. It does nothing without a database.
func PublishExecutionModeFence(ctx context.Context, config *Config, db database.Client) error {
	if db == nil {
		return nil
	}
	logger := ucplog.FromContextOrDiscard(ctx)
	if config.Authorization.EffectiveMode() == authz.ModeEnforce {
		fence, _, err := model.ReadModeFence(ctx, db)
		confirmation := config.ExecutionModeFence.ConfirmNonEnforceStopped
		if err == nil && fence.Mode == model.FenceNonEnforce && fence.NonEnforceToken != confirmation {
			logger.Info("Execution APIs stay closed until every non-enforce UCP has stopped and "+
				"executionModeFence.confirmNonEnforceStopped is set to the latch token",
				"epoch", fence.Epoch, "token", fence.NonEnforceToken)
		}
		return nil
	}
	fence, err := model.PublishNonEnforce(ctx, db)
	if err != nil {
		return fmt.Errorf("publish execution mode fence: %w", err)
	}
	logger.Info("Published the non-enforce execution mode latch; enforce mode stays closed until "+
		"this UCP has stopped and the token is confirmed", "epoch", fence.Epoch, "token", fence.NonEnforceToken)
	return nil
}

func kubernetesIssuer(config *Config) string {
	if config.KubernetesCallerAuthentication != nil {
		return config.KubernetesCallerAuthentication.KubernetesIssuer
	}
	if config.CallerAuthentication != nil {
		return config.CallerAuthentication.KubernetesIssuer
	}
	return ""
}

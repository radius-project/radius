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
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/kubeutil"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

// ActivationVerifier confirms that every direct provider write path is revoked.
// providerrevocation.Gate implements it.
type ActivationVerifier interface {
	Verify(ctx context.Context) error
}

// GateEnforceActivation returns db with the provider revocation gate in front of enforce activation.
// The execution model's ActivateEnforce writes the mode fence only when it starts an enforce epoch
// and reuses an active epoch without writing, so the gate runs on that write and not on every
// execution request. A gate failure leaves the fence unwritten: no epoch starts and the latch, if
// any, stays. Every other call passes through unchanged.
func GateEnforceActivation(db database.Client, verifier ActivationVerifier) database.Client {
	return &enforceActivationGate{Client: db, verifier: verifier}
}

type enforceActivationGate struct {
	database.Client
	verifier ActivationVerifier
}

func (g *enforceActivationGate) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if obj != nil && obj.ID == model.FenceKey() && startsEnforce(obj.Data) {
		if err := g.verifier.Verify(ctx); err != nil {
			return fmt.Errorf("enforce not activated: %w", err)
		}
	}
	return g.Client.Save(ctx, obj, options...)
}

// startsEnforce reports whether a fence write starts an enforce epoch. A value that does not decode
// counts as one, so the gate fails closed.
func startsEnforce(data any) bool {
	var fence model.ModeFence
	switch value := data.(type) {
	case model.ModeFence:
		fence = value
	case *model.ModeFence:
		if value == nil {
			return true
		}
		fence = *value
	default:
		raw, err := json.Marshal(data)
		if err != nil || json.Unmarshal(raw, &fence) != nil {
			return true
		}
	}
	return fence.Mode != model.FenceNonEnforce
}

// openActivationGate opens the provider revocation gate from UCP's own Kubernetes and database
// credentials. The gate's clients live as long as UCP.
func openActivationGate(ctx context.Context, config *Config) (ActivationVerifier, error) {
	restConfig, err := kubeutil.NewClientConfig(&kubeutil.ConfigOptions{
		QPS:   kubeutil.DefaultServerQPS,
		Burst: kubeutil.DefaultServerBurst,
	})
	if err != nil {
		return nil, fmt.Errorf("provider revocation Kubernetes configuration: %w", err)
	}
	gate, err := OpenProviderRevocationGate(ctx, config, restConfig)
	if err != nil {
		return nil, err
	}
	return gate, nil
}

// executionDatabase returns the database the execution store uses and, in enforce mode, the
// provider revocation verifier. In enforce mode, enforce activation passes the provider revocation
// gate, and UCP fails to start if the gate cannot be built. Only enforce mode activates an epoch,
// so other modes use db unchanged and return no verifier.
func executionDatabase(ctx context.Context, config *Config, db database.Client, open func(context.Context, *Config) (ActivationVerifier, error)) (database.Client, ActivationVerifier, error) {
	if db == nil || config.Authorization.EffectiveMode() != authz.ModeEnforce {
		return db, nil, nil
	}
	verifier, err := open(ctx, config)
	if err != nil {
		return nil, nil, fmt.Errorf("open provider revocation gate: %w", err)
	}
	return GateEnforceActivation(db, verifier), verifier, nil
}

// newExecutionServices builds UCP's production execution runtime. In enforce mode the provider
// revocation verifier gates both enforce activation and the runtime's isolation readiness, so
// execution mutations and deployment approvals serve only while provider write isolation
// verifies, and an absent verifier fails them closed. Off and dry-run modes open no gate.
// controller, when set, builds the controller source from the same execution database, so
// controller source records pass the same enforce activation gate.
func newExecutionServices(ctx context.Context, config *Config, db database.Client, policy *authorization.PolicyRuntime, azure execution.AzureMetadata, controller func(database.Client) ControllerSource, open func(context.Context, *Config) (ActivationVerifier, error)) (*execution.Runtime, error) {
	executionClient, verifier, err := executionDatabase(ctx, config, db, open)
	if err != nil {
		return nil, err
	}
	var source ControllerSource
	if controller != nil {
		source = controller(executionClient)
	}
	var readiness func(context.Context) error
	if config.Authorization.EffectiveMode() == authz.ModeEnforce {
		readiness = IsolationReadiness(verifier, IsolationReadinessInterval, time.Now)
	}
	return newExecutionRuntime(config, executionClient, policy, azure, source, readiness)
}

// IsolationReadinessInterval is how long a successful provider revocation check is reused. The
// execution runtime checks readiness on every request, and one check costs a SubjectAccessReview
// per provider verb plus a PostgreSQL query, so a success is reused for this long. Provider
// credentials restored after a success are therefore noticed within this interval.
const IsolationReadinessInterval = 5 * time.Second

// IsolationReadiness adapts verifier to the execution runtime's isolation readiness check. A
// success is reused for ttl; a failure is never reused, so the next request checks again. Checks
// are serialized, so concurrent requests share one check. A nil verifier always fails.
func IsolationReadiness(verifier ActivationVerifier, ttl time.Duration, now func() time.Time) func(context.Context) error {
	if verifier == nil || now == nil {
		return func(context.Context) error { return errors.New("provider revocation gate is not configured") }
	}
	var (
		mu       sync.Mutex
		verified time.Time
		ok       bool
	)
	return func(ctx context.Context) error {
		mu.Lock()
		defer mu.Unlock()
		if ok && now().Sub(verified) < ttl {
			return nil
		}
		ok = false
		if err := verifier.Verify(ctx); err != nil {
			return err
		}
		verified, ok = now(), true
		return nil
	}
}

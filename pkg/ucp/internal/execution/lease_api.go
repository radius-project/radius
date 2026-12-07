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

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
)

// ErrUnauthenticated means the request context carries no verified,
// canonical component identity.
var ErrUnauthenticated = errors.New("execution lease request has no verified component identity")

// WorkerLeaseAPI is the UCP-owned entry point for a worker's claim, extend,
// release and complete requests. Workers never write the execution store
// directly: a UCP handler authenticates the worker and calls these methods,
// which take the holder's component name only from the verified identity.
//
// It is not wired to any route yet. Exposing it requires a UCP HTTP handler,
// the production component identity source, and worker clients.
type WorkerLeaseAPI struct {
	store    *Store
	identity model.ComponentIdentity
	lease    time.Duration
}

// NewWorkerLeaseAPI requires the store, the verified identity source and the
// lease duration granted on claim and extension.
func NewWorkerLeaseAPI(store *Store, identity model.ComponentIdentity, lease time.Duration) (*WorkerLeaseAPI, error) {
	if store == nil || identity == nil {
		return nil, errors.New("worker lease API requires a store and a verified identity source")
	}
	if lease <= 0 || lease > MaxLeaseDuration {
		return nil, fmt.Errorf("worker lease duration must be positive and at most %s", MaxLeaseDuration)
	}
	return &WorkerLeaseAPI{store: store, identity: identity, lease: lease}, nil
}

// Claim calls Store.ClaimOperation as the verified component.
func (a *WorkerLeaseAPI) Claim(ctx context.Context, envelope model.Envelope, work model.RoutedWork) (*Claim, error) {
	component, err := a.caller(ctx)
	if err != nil {
		return nil, err
	}
	return a.store.ClaimOperation(ctx, envelope, component, work, a.lease)
}

// Extend calls Store.ExtendLease as the verified component.
func (a *WorkerLeaseAPI) Extend(ctx context.Context, envelope model.Envelope, attempt model.Attempt) (*model.Lease, error) {
	component, err := a.caller(ctx)
	if err != nil {
		return nil, err
	}
	return a.store.ExtendLease(ctx, envelope, component, attempt, a.lease)
}

// Release calls Store.ReleaseLease as the verified component.
func (a *WorkerLeaseAPI) Release(ctx context.Context, envelope model.Envelope, attempt model.Attempt) error {
	component, err := a.caller(ctx)
	if err != nil {
		return err
	}
	return a.store.ReleaseLease(ctx, envelope, component, attempt)
}

// Complete calls Store.CompleteOperation as the verified component.
func (a *WorkerLeaseAPI) Complete(ctx context.Context, envelope model.Envelope, attempt model.Attempt, status model.OperationStatus, result json.RawMessage) (*model.Operation, error) {
	component, err := a.caller(ctx)
	if err != nil {
		return nil, err
	}
	return a.store.CompleteOperation(ctx, envelope, component, attempt, status, result)
}

func (a *WorkerLeaseAPI) caller(ctx context.Context) (string, error) {
	component, verified := a.identity.VerifiedComponent(ctx)
	if !verified || !model.ValidComponentName(component) {
		return "", ErrUnauthenticated
	}
	return component, nil
}

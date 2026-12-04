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
	"testing"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/stretchr/testify/require"
)

func TestNewWorkerLeaseAPIRequiresExplicitConfiguration(t *testing.T) {
	s, _ := fixture(t)
	id := callerIdentity{worker, true}
	_, err := NewWorkerLeaseAPI(s, id, DefaultLeaseDuration)
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		store    *Store
		identity model.ComponentIdentity
		lease    time.Duration
	}{
		"nil store":           {nil, id, DefaultLeaseDuration},
		"nil identity":        {s, nil, DefaultLeaseDuration},
		"zero lease":          {s, id, 0},
		"lease above maximum": {s, id, MaxLeaseDuration + time.Nanosecond},
	} {
		_, err := NewWorkerLeaseAPI(tc.store, tc.identity, tc.lease)
		require.Error(t, err, name)
	}
}

func TestWorkerLeaseAPIUsesVerifiedIdentityOnly(t *testing.T) {
	s, _ := fixture(t)
	env, _ := queuedOperation(t, s, approval())

	for name, id := range map[string]callerIdentity{
		"missing context":   {"", false},
		"unverified worker": {worker, false},
		"noncanonical name": {"dynamic-rp", true},
	} {
		t.Run(name, func(t *testing.T) {
			api, err := NewWorkerLeaseAPI(s, id, DefaultLeaseDuration)
			require.NoError(t, err)
			_, err = api.Claim(t.Context(), env, routedWork())
			require.ErrorIs(t, err, ErrUnauthenticated)
			require.Equal(t, model.OperationQueued, stored(t, s, env).Operation.Status)
		})
	}

	intruder, err := NewWorkerLeaseAPI(s, callerIdentity{other, true}, DefaultLeaseDuration)
	require.NoError(t, err)
	_, err = intruder.Claim(t.Context(), env, routedWork())
	require.ErrorIs(t, err, ErrNotAssigned)

	api, err := NewWorkerLeaseAPI(s, callerIdentity{worker, true}, DefaultLeaseDuration)
	require.NoError(t, err)
	c, err := api.Claim(t.Context(), env, routedWork())
	require.NoError(t, err)
	attempt := c.Attempt()

	_, err = intruder.Extend(t.Context(), env, attempt)
	require.ErrorIs(t, err, ErrNotAssigned)
	require.ErrorIs(t, intruder.Release(t.Context(), env, attempt), ErrNotAssigned)
	_, err = intruder.Complete(t.Context(), env, attempt, model.OperationSucceeded, nil)
	require.ErrorIs(t, err, ErrNotAssigned)

	_, err = api.Extend(t.Context(), env, attempt)
	require.NoError(t, err)
	op, err := api.Complete(t.Context(), env, attempt, model.OperationSucceeded, json.RawMessage(`{"ok":true}`))
	require.NoError(t, err)
	require.Equal(t, model.OperationSucceeded, op.Status)
	require.ErrorIs(t, api.Release(t.Context(), env, attempt), ErrOperationFinal)
}

func TestWorkerLeaseAPIWithContextIdentity(t *testing.T) {
	s, _ := fixture(t)
	env, _ := queuedOperation(t, s, approval())
	api, err := NewWorkerLeaseAPI(s, model.ContextIdentity{}, DefaultLeaseDuration)
	require.NoError(t, err)

	workerCtx := componentContext(t.Context(), "dynamic-rp")
	for name, ctx := range map[string]context.Context{
		"missing":                 t.Context(),
		"masked":                  authz.WithoutIdentity(workerCtx),
		"noncanonical":            componentContext(t.Context(), "Dynamic-RP"),
		"request-header workload": requestHeaderContext(t, t.Context(), "system:serviceaccount:radius-system:dynamic-rp"),
	} {
		_, err := api.Claim(ctx, env, routedWork())
		require.ErrorIs(t, err, ErrUnauthenticated, name)
	}
	_, err = api.Claim(componentContext(t.Context(), "applications-rp"), env, routedWork())
	require.ErrorIs(t, err, ErrNotAssigned)
	require.Equal(t, model.OperationQueued, stored(t, s, env).Operation.Status)

	c, err := api.Claim(workerCtx, env, routedWork())
	require.NoError(t, err)
	require.Equal(t, worker, c.Operation.Lease.Holder)
}

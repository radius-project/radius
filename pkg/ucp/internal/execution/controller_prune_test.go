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
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/stretchr/testify/require"
)

const (
	pruneKept  = ownedResource
	pruneStale = "/planes/radius/local/resourcegroups/dev/providers/applications.core/containers/old"
	pruneApp   = "/planes/radius/local/resourcegroups/dev/providers/radius.core/applications/app"
	pruneOther = "/planes/radius/local/resourcegroups/dev/providers/applications.core/containers/other"
)

// c10Approval is sourceApproval with the namespace subject C8 records for
// controller work.
func c10Approval(t *testing.T, p model.Provenance) model.Approval {
	t.Helper()
	a := sourceApproval(p)
	subject, err := encodeSubject(namespaceIdentity(p.Namespace.Name).Principal)
	require.NoError(t, err)
	a.Subject = subject
	return a
}

// c10Routed returns base approving ownedWrite on each target.
func c10Routed(base model.Approval, targets ...string) model.Approval {
	a := base
	a.Actions, a.Targets, a.Bounds = []string{ownedWrite}, targets, nil
	for _, target := range targets {
		a.Bounds = append(a.Bounds, model.ActionTarget{Action: ownedWrite, Target: target})
	}
	a.Routes = a.Bounds
	return a
}

// c10Owned inventories resourceID for base's source and completes the write.
func c10Owned(t *testing.T, s *Store, base model.Approval, resourceID string) {
	t.Helper()
	w := claimWrite(t, s, base, ownedWrite, resourceID)
	w.prepare(t, s, resourceID)
	_, err := w.confirm(s, resourceID)
	require.NoError(t, err)
	c8Complete(t, s, w)
}

// c10Root issues a root deployment record for base routing to targets, one
// second after the last when now is set. bind claims its root operation;
// a non-empty status then completes it.
func c10Root(t *testing.T, s *Store, now *time.Time, base model.Approval, bind bool, status model.OperationStatus, targets ...string) *model.Record {
	t.Helper()
	if now != nil {
		*now = now.Add(time.Second)
	}
	a := c10Routed(base, targets...)
	a.RootInputHash = model.InputHashPrefix + strings.Repeat("a", 64)
	r, etag, err := s.CreateSourceRecord(t.Context(), a, policyGeneration(t, s, a), time.Time{}, admitAll)
	require.NoError(t, err)
	if !bind {
		return r
	}
	input := writeInput(targets[0])
	binding, err := model.BindInput(targets[0], ownedWrite, worker, input)
	require.NoError(t, err)
	op, err := s.createSourceRoot(t.Context(), r.ID, etag, binding, nil)
	require.NoError(t, err)
	c, err := s.ClaimOperation(t.Context(), op.Envelope(), worker,
		model.RoutedWork{ResourceID: targets[0], Action: ownedWrite, Input: input}, DefaultLeaseDuration)
	require.NoError(t, err)
	if status != "" {
		_, err = s.CompleteOperation(t.Context(), op.Envelope(), worker, c.Attempt(), status, json.RawMessage(`{"outputs":{"n":1}}`))
		require.NoError(t, err)
	}
	return r
}

// c10Executor records every output delete it is asked to start. Prune must
// never ask: it reports stale outputs and deletes none.
type c10Executor struct {
	deleted []string
}

func (e *c10Executor) StartOutputDelete(_ context.Context, _ model.SourceRef, output model.OwnedOutput) error {
	e.deleted = append(e.deleted, output.ResourceID)
	return nil
}

// c10StartDelete runs C8's delete-only flow for output, stopping after the
// prepare when stage names it.
func c10StartDelete(t *testing.T, s *Store, prov model.Provenance, output, stage string) {
	t.Helper()
	a := deleteOnlyApproval(prov)
	a.Targets = []string{output}
	a.Bounds = []model.ActionTarget{{Action: ownedDelete, Target: output}}
	a.Routes = a.Bounds
	a.TemplateDigest = DeleteOnlyDigest(a.Targets)
	r, etag, err := fencedStore{Store: s, deletions: NewControllerSourceDeletions(s)}.
		CreateSourceRecord(t.Context(), a, 0, time.Time{}, admitAll)
	require.NoError(t, err)
	d := claimOn(t, s, r, etag, ownedDelete, output)
	token, err := s.PrepareDelete(t.Context(), d.envelope, worker, d.attempt, output)
	require.NoError(t, err)
	if stage == "prepare" {
		return
	}
	require.NoError(t, s.FinishDelete(t.Context(), d.envelope, worker, d.attempt, output, token, nil))
}

// c10Exists reports whether UCP still inventories resourceID.
func c10Exists(t *testing.T, s *Store, resourceID string) bool {
	t.Helper()
	_, _, err := s.GetInventoryEntry(t.Context(), resourceID)
	if err == nil {
		return true
	}
	require.ErrorIs(t, err, &database.ErrNotFound{})
	return false
}

// TestC10PruneSource derives the stale set from UCP's own records and
// inventory: outputs sourceA owns that its latest successful deployment no
// longer routes to. Every case starts with sourceA owning pruneKept and
// pruneStale, and no case starts a delete.
func TestC10PruneSource(t *testing.T) {
	succeeded := model.OperationSucceeded
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, s *Store, d *ControllerSourceDeletions, now *time.Time)
		prov  *model.Provenance // the live source; sourceA when nil
		want  ControllerPruneResponse
		err   error
		// then runs after the first call; thenWant is the next call's answer.
		then     func(t *testing.T, s *Store, now *time.Time)
		thenWant ControllerPruneResponse
	}{
		{
			name: "everything still declared",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept, pruneStale)
			},
			want: ControllerPruneResponse{Pruned: true},
		},
		{
			name: "undeclared output deferred",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept, pruneStale)
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
			},
			want: ControllerPruneResponse{Deferred: []string{pruneStale}},
		},
		{
			name: "every undeclared output deferred",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Owned(t, s, c10Approval(t, sourceA), pruneApp)
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
			},
			want: ControllerPruneResponse{Deferred: []string{pruneStale, pruneApp}},
		},
		{
			name: "another source's output is never selected",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Owned(t, s, c10Approval(t, sourceB), pruneOther)
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept, pruneStale)
			},
			want: ControllerPruneResponse{Pruned: true},
		},
		{
			name: "shared with another source's latest deployment",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
				c10Root(t, s, now, c10Approval(t, sourceB), true, model.OperationFailed, pruneStale)
			},
			want: ControllerPruneResponse{Pruned: true, Shared: []string{pruneStale}},
		},
		{
			name: "shared with an unbound record",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
				claimUnbound(t, s, pruneStale)
			},
			want: ControllerPruneResponse{Pruned: true, Shared: []string{pruneStale}},
		},
		{
			name: "delete prepared",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
				c10StartDelete(t, s, sourceA, pruneStale, "prepare")
			},
			want: ControllerPruneResponse{Pending: []string{pruneStale}},
		},
		{
			name: "delete finished elsewhere",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
				c10StartDelete(t, s, sourceA, pruneStale, "")
			},
			want: ControllerPruneResponse{Pruned: true},
		},
		{
			name: "root ended without a deployment",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept, pruneStale)
				r := c10Root(t, s, now, c10Approval(t, sourceA), false, "", pruneKept)
				_, etag, err := s.GetRecord(t.Context(), r.ID)
				require.NoError(t, err)
				_, err = s.EndRecord(t.Context(), r.ID, etag, model.RecordRevoked)
				require.NoError(t, err)
			},
			want: ControllerPruneResponse{Pruned: true},
		},
		{
			name: "inventory subject from another namespace",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				a := c10Approval(t, sourceA)
				subject, err := encodeSubject(namespaceIdentity("foreign").Principal)
				require.NoError(t, err)
				a.Subject = subject
				c10Owned(t, s, a, pruneOther)
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept, pruneStale)
			},
			err: &database.ErrInvalid{},
		},
		{
			name: "no deployment",
			want: ControllerPruneResponse{Blocked: kubeauthz.PruneNoCompletedDeployment},
		},
		{
			name: "latest deployment failed",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept, pruneStale)
				c10Root(t, s, now, c10Approval(t, sourceA), true, model.OperationFailed, pruneKept)
			},
			want: ControllerPruneResponse{Blocked: kubeauthz.PruneDeploymentNotSucceeded},
		},
		{
			name: "latest deployment cancelled while its lease is live",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, model.OperationCancelled, pruneKept)
			},
			want: ControllerPruneResponse{Blocked: kubeauthz.PruneDeploymentInProgress},
		},
		{
			name: "latest deployment running",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept, pruneStale)
				c10Root(t, s, now, c10Approval(t, sourceA), true, "", pruneKept)
			},
			want: ControllerPruneResponse{Blocked: kubeauthz.PruneDeploymentInProgress},
		},
		{
			name: "concurrent PUT issued but not bound",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept, pruneStale)
				c10Root(t, s, now, c10Approval(t, sourceA), false, "", pruneKept)
			},
			want: ControllerPruneResponse{Blocked: kubeauthz.PruneDeploymentInProgress},
		},
		{
			name: "source write running",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
				claimWrite(t, s, c10Approval(t, sourceA), ownedWrite, pruneOther)
			},
			want: ControllerPruneResponse{Blocked: kubeauthz.PruneDeploymentInProgress},
		},
		{
			name: "source deletion started",
			setup: func(t *testing.T, s *Store, d *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
				_, err := d.BeginSourceDeletion(t.Context(), sourceA)
				require.NoError(t, err)
			},
			err: ErrSourceDeleting,
		},
		// The review regressions below each deleted pruneStale before prune
		// withheld its delete path.
		{
			name: "basis issued for an older generation",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
			},
			prov: func() *model.Provenance {
				live := sourceA
				live.Snapshot = &model.SourceSnapshot{Generation: sourceA.Snapshot.Generation + 1}
				return &live
			}(),
			want: ControllerPruneResponse{Blocked: kubeauthz.PruneDeploymentOutdated},
		},
		{
			name: "same source declares the output after the scan",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
			},
			want: ControllerPruneResponse{Deferred: []string{pruneStale}},
			then: func(t *testing.T, s *Store, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), false, "", pruneKept, pruneStale)
			},
			thenWant: ControllerPruneResponse{Blocked: kubeauthz.PruneDeploymentInProgress},
		},
		{
			name: "another source declares the output after the scan",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
			},
			want: ControllerPruneResponse{Deferred: []string{pruneStale}},
			then: func(t *testing.T, s *Store, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceB), false, "", pruneStale)
			},
			thenWant: ControllerPruneResponse{Pruned: true, Shared: []string{pruneStale}},
		},
		{
			name: "shared claim removed by retention",
			setup: func(t *testing.T, s *Store, _ *ControllerSourceDeletions, now *time.Time) {
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
				c10Root(t, s, now, c10Approval(t, sourceB), true, succeeded, pruneStale)
			},
			want: ControllerPruneResponse{Pruned: true, Shared: []string{pruneStale}},
			then: func(t *testing.T, s *Store, now *time.Time) {
				*now = now.Add(DefaultLifetime + Retention + time.Hour)
				require.NoError(t, s.Cleanup(t.Context()))
				c10Root(t, s, now, c10Approval(t, sourceA), true, succeeded, pruneKept)
			},
			thenWant: ControllerPruneResponse{Deferred: []string{pruneStale}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, d, now := c8Deletions(t)
			c10Owned(t, s, c10Approval(t, sourceA), pruneKept)
			c10Owned(t, s, c10Approval(t, sourceA), pruneStale)
			if tc.setup != nil {
				tc.setup(t, s, d, now)
			}
			executor := &c10Executor{}
			d.outputs = executor
			prov := sourceA
			if tc.prov != nil {
				prov = *tc.prov
			}
			out, err := d.PruneSource(t.Context(), prov, controllerComponent)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, out)
			}
			if tc.then != nil {
				tc.then(t, s, now)
				out, err = d.PruneSource(t.Context(), prov, controllerComponent)
				require.NoError(t, err)
				require.Equal(t, tc.thenWant, out)
			}
			require.Empty(t, executor.deleted)
			require.True(t, c10Exists(t, s, pruneKept))
			if tc.name != "delete finished elsewhere" {
				require.True(t, c10Exists(t, s, pruneStale))
			}
		})
	}
}

// c10FaultDB fails, or appends row to, the nth query of kind once armed.
type c10FaultDB struct {
	database.Client
	kind string
	nth  int
	seen int
	row  any
}

func (d *c10FaultDB) Query(ctx context.Context, q database.Query, opts ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	if d.kind == "" || q.ResourceType != d.kind {
		return d.Client.Query(ctx, q, opts...)
	}
	if d.seen++; d.seen != d.nth {
		return d.Client.Query(ctx, q, opts...)
	}
	if d.row == nil {
		return nil, errUnavailable
	}
	out, err := d.Client.Query(ctx, q, opts...)
	if err != nil {
		return nil, err
	}
	out.Items = append(out.Items, database.Object{Metadata: database.Metadata{ID: "corrupt"}, Data: d.row})
	return out, nil
}

// TestC10PruneSourceStoreFaults checks that a prune fails closed when UCP cannot read or decode its own execution state. Queries run
// in this order: records and inventory for the stored source, records, then
// operations for the basis, inventory for the listed outputs, inventory for
// the stale set.
func TestC10PruneSourceStoreFaults(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		nth  int
		row  any
		err  string
	}{
		{name: "records unreadable", kind: model.RecordType, nth: 2, err: "query execution state"},
		{name: "operations unreadable", kind: model.OperationType, nth: 1, err: "query execution state"},
		{name: "operation undecodable", kind: model.OperationType, nth: 1, row: "corrupt", err: "read corrupt: decode execution operation"},
		{name: "listed outputs unreadable", kind: model.InventoryType, nth: 2, err: "query owned outputs"},
		{name: "inventory undecodable", kind: model.InventoryType, nth: 3, row: "corrupt", err: "decode owned output corrupt"},
		{name: "inventory entry invalid", kind: model.InventoryType, nth: 3, row: map[string]any{}, err: "inventory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := inmemory.NewClient()
			_, err := model.ActivateEnforce(t.Context(), db, "")
			require.NoError(t, err)
			faults := &c10FaultDB{Client: db}
			now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
			s := NewStore(faults, func() time.Time { return now })
			d := NewControllerSourceDeletions(s)
			c10Owned(t, s, c10Approval(t, sourceA), pruneKept)
			c10Owned(t, s, c10Approval(t, sourceA), pruneStale)
			c10Root(t, s, &now, c10Approval(t, sourceA), true, model.OperationSucceeded, pruneKept)
			faults.kind, faults.nth, faults.row = tc.kind, tc.nth, tc.row

			out, err := d.PruneSource(t.Context(), sourceA, controllerComponent)
			require.ErrorContains(t, err, tc.err)
			require.Equal(t, ControllerPruneResponse{}, out)
			require.True(t, c10Exists(t, s, pruneStale))
		})
	}
}

// TestC10ControllerPruneDenials checks the denials the host table cannot
// reach: the authority's own caller check behind the host, and the preview's
// source and policy checks.
func TestC10ControllerPruneDenials(t *testing.T) {
	req := controllerDeleteRequest(controllerCtx(t.Context()), "")
	for _, tc := range []struct {
		name string
		call func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (ControllerPruneResponse, error)
		code string
	}{
		{name: "prune without controller identity", code: v1.CodeInvalidAuthenticationInfo,
			call: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (ControllerPruneResponse, error) {
				return h.authority.PruneSource(t.Context(), req, sources.prov.Source)
			}},
		{name: "preview without controller identity", code: v1.CodeInvalidAuthenticationInfo,
			call: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (ControllerPruneResponse, error) {
				return h.authority.PreviewPrune(t.Context(), req, sources.prov.Source, h.plan.policy)
			}},
		{name: "preview inputs unavailable", code: v1.CodeAuthorizationUnavailable,
			call: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (ControllerPruneResponse, error) {
				sources.inputErr = errors.New("template unavailable")
				return h.PruneSource(controllerCtx(t.Context()), req, sources.prov.Source, true, noActivate)
			}},
		{name: "preview cloud scope", code: v1.CodeGrantScopeExceeded,
			call: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (ControllerPruneResponse, error) {
				sources.config = &sdkclients.ProviderConfig{
					Deployments: &sdkclients.Deployments{Value: sdkclients.Value{Scope: authorityScope}},
					Az:          &sdkclients.Az{Value: sdkclients.Value{Scope: "/subscriptions/sub"}},
				}
				return h.PruneSource(controllerCtx(t.Context()), req, sources.prov.Source, true, noActivate)
			}},
		{name: "preview without policy", code: v1.CodeAuthorizationUnavailable,
			call: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (ControllerPruneResponse, error) {
				return h.authority.PreviewPrune(controllerCtx(t.Context()), req, sources.prov.Source, nil)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sources := newDeleteHost(t, authz.ModeEnforce)
			out, err := tc.call(t, h, sources)
			require.Equal(t, ControllerPruneResponse{}, out)
			requireAuthorityCode(t, err, tc.code)
		})
	}
}

// TestC10ControllerHostPruneSource checks the caller, the live source and its
// namespace authority before UCP reads any execution state for the prune.
func TestC10ControllerHostPruneSource(t *testing.T) {
	req := controllerDeleteRequest(controllerCtx(t.Context()), "")
	owned := func(t *testing.T, h *ControllerHost, prov model.Provenance, stale bool) {
		a := c10Approval(t, prov)
		a.Submitter = adapterControllerComponent
		c10Owned(t, h.store, a, pruneKept)
		if stale {
			c10Owned(t, h.store, a, pruneStale)
		}
		c10Root(t, h.store, nil, a, true, model.OperationSucceeded, pruneKept)
	}
	t.Run("pruned", func(t *testing.T) {
		h, sources := newDeleteHost(t, authz.ModeEnforce)
		owned(t, h, sources.prov, false)
		out, err := h.PruneSource(controllerCtx(t.Context()), req, sources.prov.Source, false, noActivate)
		require.NoError(t, err)
		require.Equal(t, ControllerPruneResponse{Pruned: true}, out)
	})
	t.Run("deferred without an executor", func(t *testing.T) {
		h, sources := newDeleteHost(t, authz.ModeEnforce)
		owned(t, h, sources.prov, true)
		out, err := h.PruneSource(controllerCtx(t.Context()), req, sources.prov.Source, false, noActivate)
		require.NoError(t, err)
		require.Equal(t, ControllerPruneResponse{Deferred: []string{pruneStale}}, out)
		require.True(t, c10Exists(t, h.store, pruneStale))
	})
	t.Run("preview reads and changes nothing", func(t *testing.T) {
		h, sources := newDeleteHost(t, authz.ModeDryRun)
		activated := false
		out, err := h.PruneSource(controllerCtx(t.Context()), req, sources.prov.Source, true, func(context.Context) error { activated = true; return nil })
		require.NoError(t, err)
		require.Equal(t, ControllerPruneResponse{DryRun: true}, out)
		require.False(t, activated)
		_, err = h.PruneSource(controllerCtx(t.Context()), req, sources.prov.Source, false, noActivate)
		require.ErrorIs(t, err, ErrEnforcementDisabled, "DryRun never prunes")
	})
	for _, tc := range []struct {
		name  string
		edit  func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey)
		code  string
		isErr error
	}{
		{name: "wrong controller identity", code: v1.CodeInvalidAuthenticationInfo,
			edit: func(t *testing.T, _ *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				return t.Context(), sources.prov.Source
			}},
		{name: "isolation unavailable", isErr: ErrIsolationUnavailable},
		{name: "not a template", code: v1.CodeGrantScopeExceeded,
			edit: func(t *testing.T, _ *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				source := sources.prov.Source
				source.Kind = "Deployment"
				return controllerCtx(t.Context()), source
			}},
		{name: "control-plane namespace", code: v1.CodeAdmissionPolicyDenied,
			edit: func(t *testing.T, _ *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				source := sources.prov.Source
				source.Namespace = "radius-system"
				return controllerCtx(t.Context()), source
			}},
		{name: "reader unavailable", code: v1.CodeAuthorizationUnavailable,
			edit: func(t *testing.T, _ *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				sources.controllerSourceFixture.err = errors.New("api server unavailable")
				return controllerCtx(t.Context()), sources.prov.Source
			}},
		{name: "invalid provenance", code: v1.CodeGrantScopeExceeded,
			edit: func(t *testing.T, _ *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				source := sources.prov.Source
				sources.prov.Source.UID = ""
				return controllerCtx(t.Context()), source
			}},
		{name: "reader returns another source", code: v1.CodeGrantScopeExceeded,
			edit: func(t *testing.T, _ *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				source := sources.prov.Source
				source.Name = "other"
				return controllerCtx(t.Context()), source
			}},
		{name: "mapping publication failed", code: v1.CodeAuthorizationUnavailable,
			edit: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				h.authority.mappingPublicationErr = errors.New("publication failed")
				return controllerCtx(t.Context()), sources.prov.Source
			}},
		{name: "source verification fails", code: v1.CodeAuthorizationUnavailable,
			edit: func(t *testing.T, _ *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				sources.fail(errors.New("verifier unavailable"))
				return controllerCtx(t.Context()), sources.prov.Source
			}},
		{name: "published mapping drifted", code: v1.CodeAuthorizationUnavailable,
			edit: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				h.authority.publishedPolicy = nil
				return controllerCtx(t.Context()), sources.prov.Source
			}},
		{name: "no prune store", code: v1.CodeAuthorizationUnavailable,
			edit: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				h.authority.deletions = nil
				return controllerCtx(t.Context()), sources.prov.Source
			}},
		{name: "source deleting", code: v1.CodeSourceDeleting,
			edit: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				_, err := h.deletions.BeginSourceDeletion(t.Context(), sources.prov)
				require.NoError(t, err)
				return controllerCtx(t.Context()), sources.prov.Source
			}},
		{name: "enforce epoch ended", code: v1.CodeAuthorizationUnavailable,
			edit: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				owned(t, h, sources.prov, true)
				_, err := model.PublishNonEnforce(t.Context(), h.store.db)
				require.NoError(t, err)
				return controllerCtx(t.Context()), sources.prov.Source
			}},
		{name: "foreign record binds the source", code: v1.CodeGrantScopeExceeded,
			edit: func(t *testing.T, h *ControllerHost, sources *hostDeletingSources) (context.Context, model.ObjectKey) {
				createSource(t, h.store, sourceApproval(sources.prov))
				return controllerCtx(t.Context()), sources.prov.Source
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sources := newDeleteHost(t, authz.ModeEnforce)
			ctx, source := controllerCtx(t.Context()), sources.prov.Source
			activate := noActivate
			if tc.edit != nil {
				ctx, source = tc.edit(t, h, sources)
			} else {
				activate = func(context.Context) error { return ErrIsolationUnavailable }
			}
			out, err := h.PruneSource(ctx, req, source, false, activate)
			require.Equal(t, ControllerPruneResponse{}, out)
			if tc.isErr != nil {
				require.ErrorIs(t, err, tc.isErr)
				return
			}
			requireAuthorityCode(t, err, tc.code)
		})
	}
	t.Run("unmapped namespace", func(t *testing.T) {
		store, _ := fixture(t)
		base := newHostSources()
		base.prov = sourceProvenance()
		base.prov.Source.Kind = "DeploymentTemplate"
		sources := &hostDeletingSources{hostSourceFixture: base}
		h := newTestHost(t, store, sources, authz.ModeEnforce, emptyMapping(1))
		require.NoError(t, h.publishWith(t.Context(), store))
		for _, preview := range []bool{false, true} {
			_, err := h.PruneSource(controllerCtx(t.Context()), req, sources.prov.Source, preview, noActivate)
			requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
		}
	})
}

type fakePruner struct {
	out      ControllerPruneResponse
	err      error
	calls    int
	preview  bool
	source   model.ObjectKey
	activate bool
}

func (f *fakePruner) PruneSource(ctx context.Context, _ *http.Request, source model.ObjectKey, preview bool, activate func(context.Context) error) (ControllerPruneResponse, error) {
	f.calls++
	f.source, f.preview = source, preview
	if f.activate {
		if err := activate(ctx); err != nil {
			return ControllerPruneResponse{}, err
		}
	}
	return f.out, f.err
}

func controllerPruneRequest(ctx context.Context, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, issuePathBase+BasePath+ControllerPrunePath+"?api-version="+APIVersion, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req.WithContext(ctx)
}

func pruneBody(t *testing.T, request ControllerPruneRequest) string {
	t.Helper()
	data, err := json.Marshal(request)
	require.NoError(t, err)
	return string(data)
}

func servePrune(t *testing.T, runtime *Runtime, pruner controllerPruner, req *http.Request) (*httptest.ResponseRecorder, ControllerPruneResponse) {
	t.Helper()
	recorder := httptest.NewRecorder()
	controllerPruneHandler(runtime, pruner).ServeHTTP(recorder, req)
	var out ControllerPruneResponse
	if recorder.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &out))
	}
	return recorder, out
}

func TestControllerPruneRoute(t *testing.T) {
	enforce := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce})
	store, _ := fixture(t)
	template := model.ObjectKey{Group: "radapp.io", Kind: "DeploymentTemplate", Namespace: "team-a", Name: "web", UID: sourceUID}
	for _, tc := range []struct {
		name        string
		runtime     *Runtime
		pruner      *fakePruner
		noPruner    bool
		ctx         context.Context
		body        string
		status      int
		code        string
		want        ControllerPruneResponse
		wantPreview bool
	}{
		{name: "enforce reports the prune", runtime: enforce, pruner: &fakePruner{out: ControllerPruneResponse{Pruned: true, Shared: []string{pruneStale}}},
			status: http.StatusOK, want: ControllerPruneResponse{Pruned: true, Shared: []string{pruneStale}}},
		{name: "dryrun server previews", runtime: NewRuntime(RuntimeOptions{ComponentMode: authz.ModeDryRun}), pruner: &fakePruner{out: ControllerPruneResponse{DryRun: true}},
			status: http.StatusOK, want: ControllerPruneResponse{DryRun: true}, wantPreview: true},
		{name: "preview request previews", runtime: enforce, pruner: &fakePruner{out: ControllerPruneResponse{DryRun: true}},
			body: pruneBody(t, ControllerPruneRequest{Source: c8Source, Preview: true}), status: http.StatusOK, want: ControllerPruneResponse{DryRun: true}, wantPreview: true},
		{name: "forged output list", runtime: enforce, pruner: &fakePruner{},
			body: `{"source":{"namespace":"team-a","name":"web","uid":"` + sourceUID + `"},"outputs":["` + pruneKept + `"]}`, status: http.StatusBadRequest},
		{name: "missing uid", runtime: enforce, pruner: &fakePruner{},
			body: pruneBody(t, ControllerPruneRequest{Source: ControllerIssueSource{Namespace: "team-a", Name: "web"}}), status: http.StatusBadRequest},
		{name: "not json", runtime: enforce, pruner: &fakePruner{}, body: `{`, status: http.StatusBadRequest},
		{name: "oversized", runtime: enforce, pruner: &fakePruner{}, body: strings.Repeat(" ", int(maxRequestBytes)+1), status: http.StatusBadRequest},
		{name: "wrong api version", runtime: enforce, pruner: &fakePruner{}, status: http.StatusBadRequest},
		{name: "off", pruner: &fakePruner{}, status: http.StatusServiceUnavailable},
		{name: "unverified caller", runtime: enforce, pruner: &fakePruner{}, ctx: t.Context(), status: http.StatusUnauthorized},
		{name: "no host", runtime: enforce, noPruner: true, status: http.StatusServiceUnavailable, code: v1.CodeAuthorizationUnavailable},
		{name: "isolation unavailable", runtime: NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce, Store: store}), pruner: &fakePruner{activate: true},
			status: http.StatusServiceUnavailable},
		{name: "no store", runtime: enforce, pruner: &fakePruner{activate: true}, status: http.StatusServiceUnavailable},
		{name: "denied", runtime: enforce, pruner: &fakePruner{err: deny(v1.CodeAuthorizationFailed, http.MethodPost, ControllerPrunePath, nil)},
			status: http.StatusForbidden, code: v1.CodeAuthorizationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = controllerCtx(t.Context())
			}
			body := tc.body
			if body == "" {
				body = pruneBody(t, ControllerPruneRequest{Source: c8Source})
			}
			req := controllerPruneRequest(ctx, body)
			if tc.name == "wrong api version" {
				req.URL.RawQuery = "api-version=1999-01-01"
			}
			var pruner controllerPruner
			if !tc.noPruner {
				pruner = tc.pruner
			}
			recorder, out := servePrune(t, tc.runtime, pruner, req)
			require.Equal(t, tc.status, recorder.Code, recorder.Body.String())
			if tc.code != "" {
				require.Equal(t, tc.code, issueErrorCode(t, recorder))
			}
			if tc.status != http.StatusOK {
				return
			}
			require.Equal(t, tc.want, out)
			require.Equal(t, 1, tc.pruner.calls)
			require.Equal(t, template, tc.pruner.source)
			require.Equal(t, tc.wantPreview, tc.pruner.preview)
		})
	}
}

func TestMountControllerPruneBesideIssuance(t *testing.T) {
	router := chi.NewRouter()
	runtime := NewRuntime(RuntimeOptions{ComponentMode: authz.ModeEnforce})
	MountControllerIssuance(router, issuePathBase, runtime, nil)
	MountControllerPrune(router, issuePathBase, runtime, nil)

	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, controllerPruneRequest(controllerCtx(t.Context()), pruneBody(t, ControllerPruneRequest{Source: c8Source})))
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code, "a missing host is unavailable, not unrouted")

	h, _ := newDeleteHost(t, authz.ModeEnforce)
	router = chi.NewRouter()
	MountControllerPrune(router, issuePathBase, runtime, h)
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, issuePathBase+BasePath+ControllerPrunePath, nil))
	require.Equal(t, http.StatusMethodNotAllowed, recorder.Code)
	require.Equal(t, BasePath+ControllerPrunePath, kubeauthz.SourcePrunePath)
}

// TestC10PruneSourceBoundsListing reports a stale set whose IDs alone exceed
// the controller's 64 KiB response limit. The answer stays inside it: Shared
// is listed first and in full while the budget allows, and every list counts
// the IDs it leaves out, so no stale output goes unreported.
func TestC10PruneSourceBoundsListing(t *testing.T) {
	s, d, now := c8Deletions(t)
	d.outputs = &c10Executor{}
	c10Owned(t, s, c10Approval(t, sourceA), pruneKept)
	id := func(kind string, i int) string {
		return fmt.Sprintf("/planes/radius/local/resourcegroups/dev/providers/applications.core/containers/%s%03d-%s", kind, i, strings.Repeat("x", 180))
	}
	const sharedN, deferredN = 60, 300
	for i := range sharedN {
		c10Owned(t, s, c10Approval(t, sourceA), id("s", i))
		claimUnbound(t, s, id("s", i))
	}
	for i := range deferredN {
		c10Owned(t, s, c10Approval(t, sourceA), id("d", i))
	}
	c10Root(t, s, now, c10Approval(t, sourceA), true, model.OperationSucceeded, pruneKept)

	out, err := d.PruneSource(t.Context(), sourceA, controllerComponent)
	require.NoError(t, err)
	body, err := json.Marshal(out)
	require.NoError(t, err)
	require.Less(t, len(body), 64<<10)
	require.False(t, out.Pruned)
	require.Len(t, out.Shared, sharedN, "Shared is listed first and fits")
	require.Zero(t, out.SharedOmitted)
	require.NotZero(t, out.DeferredOmitted)
	require.Equal(t, deferredN, len(out.Deferred)+out.DeferredOmitted)
	require.Equal(t, id("d", 0), out.Deferred[0])
	require.Empty(t, out.Pending)
	require.Zero(t, out.PendingOmitted)
}

// TestC10BoundPruneListing trims the lists by their JSON size, so IDs that
// JSON escapes cannot inflate the response past the bound, and lists nothing
// after the first trimmed list.
func TestC10BoundPruneListing(t *testing.T) {
	ids := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s%04d%s", prefix, i, strings.Repeat("<&>", 100))
		}
		return out
	}
	for _, tc := range []struct {
		name                              string
		in                                ControllerPruneResponse
		shared, pending, deferred         int
		sharedOmit, pendingOmit, defOmits int
	}{
		{name: "fits", in: ControllerPruneResponse{Shared: ids("s", 2), Pending: ids("p", 2), Deferred: ids("d", 2)}, shared: 2, pending: 2, deferred: 2},
		{name: "deferred trimmed", in: ControllerPruneResponse{Shared: ids("s", 2), Pending: ids("p", 2), Deferred: ids("d", 100)}, shared: 2, pending: 2, deferred: 14, defOmits: 86},
		{name: "shared trimmed lists nothing after it", in: ControllerPruneResponse{Shared: ids("s", 100), Pending: ids("p", 2), Deferred: ids("d", 2)},
			shared: 18, sharedOmit: 82, pendingOmit: 2, defOmits: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := tc.in
			boundPruneListing(&out)
			require.Equal(t, []int{tc.shared, tc.sharedOmit, tc.pending, tc.pendingOmit, tc.deferred, tc.defOmits},
				[]int{len(out.Shared), out.SharedOmitted, len(out.Pending), out.PendingOmitted, len(out.Deferred), out.DeferredOmitted})
			listed, err := json.Marshal(slices.Concat(out.Shared, out.Pending, out.Deferred))
			require.NoError(t, err)
			require.LessOrEqual(t, len(listed), kubeauthz.MaxPruneListedBytes)
			require.Equal(t, tc.in.Shared[:tc.shared], out.Shared)
		})
	}
}

// TestC10RoutesByRoot groups each record's declared routes under the topmost
// record of its parent chain once, as the per-root ancestor walk did: nested
// records and the children of delete-only records count toward their root,
// delete routes and delete-only records do not, a record whose parent
// retention removed counts toward no root, and a cyclic chain toward none.
func TestC10RoutesByRoot(t *testing.T) {
	record := func(id, parent string, deleteOnly bool, targets ...string) *model.Record {
		r := &model.Record{ID: id}
		r.Approval.ParentRecordID, r.Approval.DeleteOnly = parent, deleteOnly
		for _, target := range targets {
			r.Approval.Routes = append(r.Approval.Routes, model.ActionTarget{Action: ownedWrite, Target: target})
		}
		return r
	}
	removal := record("remove", "root", false)
	removal.Approval.Routes = []model.ActionTarget{{Action: ownedDelete, Target: "/Gone"}}
	records := []*model.Record{
		record("grandchild", "child", false, "/C"),
		record("root", "", false, "/A"),
		record("child", "root", false, "/B"),
		record("cleanup", "root", true, "/D"),
		record("under-cleanup", "cleanup", false, "/E"),
		removal,
		record("other", "", false, "/F"),
		record("orphan", "retained-away", false, "/G"),
		record("loop-a", "loop-b", false, "/H"),
		record("loop-b", "loop-a", false, "/I"),
	}
	got := routesByRoot(records)
	require.Equal(t, map[string]bool{"/a": true, "/b": true, "/c": true, "/e": true}, got["root"])
	require.Equal(t, map[string]bool{"/f": true}, got["other"])
	require.Equal(t, map[string]bool{"/g": true}, got["orphan"])
	require.NotContains(t, got, "loop-a")
	require.NotContains(t, got, "loop-b")
	require.NotContains(t, got, "")
}

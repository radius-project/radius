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

package execution

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/components/database"
)

// ControllerPrunePath is the controller output prune route under BasePath.
const ControllerPrunePath = "/sources/prune"

// The prune wire types are shared with the controller.
type (
	ControllerPruneRequest  = kubeauthz.SourcePruneRequest
	ControllerPruneResponse = kubeauthz.SourcePruneResponse
)

// controllerPruner is the controller host's output prune surface.
type controllerPruner interface {
	PruneSource(ctx context.Context, req *http.Request, source model.ObjectKey, preview bool, activate func(context.Context) error) (ControllerPruneResponse, error)
}

// MountControllerPrune installs the controller output prune route beside
// issuance. It reports the recorded outputs the live source's latest
// successful deployment no longer declares and deletes none of them: deleting
// an output of a live source waits for an issuance-wide declaration fence.
func MountControllerPrune(router chi.Router, pathBase string, runtime *Runtime, host *ControllerHost) {
	var pruner controllerPruner
	if host != nil {
		pruner = host
	}
	router.Post(pathBase+BasePath+ControllerPrunePath, controllerPruneHandler(runtime, pruner))
}

func controllerPruneHandler(runtime *Runtime, pruner controllerPruner) http.HandlerFunc {
	return controllerRoute(runtime, func(ctx context.Context, req *http.Request, mode authz.Mode, body []byte, activate func(context.Context) error) (ControllerPruneResponse, error) {
		var in ControllerPruneRequest
		if err := decode(body, &in); err != nil {
			return ControllerPruneResponse{}, err
		}
		source := model.ObjectKey{Group: "radapp.io", Kind: "DeploymentTemplate", Namespace: in.Source.Namespace, Name: in.Source.Name, UID: in.Source.UID}
		if source.Namespace == "" || source.Name == "" || source.UID == "" {
			return ControllerPruneResponse{}, badRequest(errors.New("source namespace, name and uid are required"))
		}
		if pruner == nil {
			return ControllerPruneResponse{}, ErrControllerAuthorityUnavailable
		}
		return pruner.PruneSource(ctx, req, source, in.Preview || mode != authz.ModeEnforce, activate)
	})
}

// PruneSource verifies the caller, then the live source, and, unless
// previewing, reports the recorded outputs the source's latest successful
// deployment no longer declares. activate runs only after the caller is
// verified as the controller. A preview reads no execution state. Neither
// changes anything.
func (h *ControllerHost) PruneSource(ctx context.Context, req *http.Request, source model.ObjectKey, preview bool, activate func(context.Context) error) (ControllerPruneResponse, error) {
	authority, err := h.verifiedAuthority(ctx, req)
	if err != nil {
		return ControllerPruneResponse{}, err
	}
	if preview {
		policy := h.plan.policy
		if snapshot := h.snapshot.Load(); snapshot != nil {
			policy = snapshot.Policy
		}
		return authority.PreviewPrune(ctx, req, source, policy)
	}
	if err := activate(ctx); err != nil {
		return ControllerPruneResponse{}, err
	}
	return authority.PruneSource(ctx, req, source)
}

// PreviewPrune runs PruneSource's caller, source and namespace checks against
// policy, as PreviewSource does for issuance, since DryRun publishes no
// mapping. It reads no execution state and grants nothing.
func (a *ControllerAuthority) PreviewPrune(ctx context.Context, req *http.Request, source model.ObjectKey, policy *authz.NamespacePolicy) (ControllerPruneResponse, error) {
	a.mappingFence.RLock()
	defer a.mappingFence.RUnlock()
	prov, err := a.pruneSource(ctx, req, source)
	if err != nil {
		return ControllerPruneResponse{}, err
	}
	inputs, err := a.sources.LoadDeploymentInputs(ctx, prov)
	if err != nil {
		return ControllerPruneResponse{}, denial(sourceErrorCode(err), req, err)
	}
	targets, err := inputs.NamespaceTargets()
	if err != nil {
		return ControllerPruneResponse{}, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if policy == nil {
		return ControllerPruneResponse{}, denial(v1.CodeAuthorizationUnavailable, req, errors.New("namespace policy is not compiled"))
	}
	if decision := policy.Check(prov.Namespace.Name, "controller/reconcile", targets); !decision.Allowed {
		return ControllerPruneResponse{}, deny(v1.CodeAuthorizationFailed, "controller/reconcile", decision.Target, nil)
	}
	return ControllerPruneResponse{DryRun: true}, nil
}

// PruneSource requires the verified controller, a live, verified source under
// a published namespace mapping that still admits it, and no deletion of the
// source or its owners. The request names only the source: UCP derives the
// stale outputs from its own inventory and records (see
// ControllerSourceDeletions.PruneSource), so a forged status output is never
// reported.
func (a *ControllerAuthority) PruneSource(ctx context.Context, req *http.Request, source model.ObjectKey) (ControllerPruneResponse, error) {
	a.mappingFence.RLock()
	defer a.mappingFence.RUnlock()
	if err := a.authority.enabled(); err != nil {
		return ControllerPruneResponse{}, err
	}
	prov, err := a.pruneSource(ctx, req, source)
	if err != nil {
		return ControllerPruneResponse{}, err
	}
	snapshot, _, err := a.sourceNamespacePolicy(ctx, prov, nil)
	if err != nil {
		return ControllerPruneResponse{}, err
	}
	if err := a.checkPublishedMapping(ctx, prov.Namespace.Name, snapshot); err != nil {
		return ControllerPruneResponse{}, denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	if a.deletions == nil {
		return ControllerPruneResponse{}, denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("output prune store is unavailable"))
	}
	out, err := a.deletions.PruneSource(ctx, prov, a.component)
	switch {
	case err == nil:
		return out, nil
	case errors.Is(err, ErrSourceDeleting):
		return ControllerPruneResponse{}, denial(v1.CodeSourceDeleting, req, err)
	case errors.Is(err, ErrAdapterUnavailable), errors.Is(err, model.ErrFenceUnavailable), errors.Is(err, model.ErrInventoryFenced):
		return ControllerPruneResponse{}, denial(v1.CodeAuthorizationUnavailable, req, err)
	default:
		return ControllerPruneResponse{}, denial(deletionErrorCode(err), req, err)
	}
}

// pruneSource is the caller and live source check both prune paths share.
func (a *ControllerAuthority) pruneSource(ctx context.Context, req *http.Request, source model.ObjectKey) (model.Provenance, error) {
	if a.mappingPublicationErr != nil {
		return model.Provenance{}, denial(v1.CodeAuthorizationUnavailable, req, a.mappingPublicationErr)
	}
	if _, ok := (controllerIdentities{component: a.component}).Component(ctx); !ok {
		return model.Provenance{}, denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	if source.Group != "radapp.io" || source.Kind != "DeploymentTemplate" {
		return model.Provenance{}, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("unsupported controller source type"))
	}
	if a.sourceAdmission.IsControllerSourceNamespace(source.Namespace) {
		return model.Provenance{}, deny(v1.CodeAdmissionPolicyDenied, "controller/reconcile", req.URL.Path, nil)
	}
	prov, err := a.sources.CaptureSource(ctx, source)
	if err != nil {
		return model.Provenance{}, denial(sourceErrorCode(err), req, err)
	}
	if err := prov.Validate(); err != nil {
		return model.Provenance{}, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if prov.Source != source || prov.ClusterID != a.authority.options.Controller.ClusterID {
		return model.Provenance{}, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("live reader returned another source or cluster"))
	}
	if err := a.sources.VerifySource(ctx, prov); err != nil {
		return model.Provenance{}, denial(sourceErrorCode(err), req, err)
	}
	return prov, nil
}

// PruneSource reports the outputs UCP recorded for the live source prov that
// its latest deployment no longer declares. It deletes none of them.
//
// The basis is the latest root deployment record UCP issued for the exact
// source. It must have a final, succeeded root operation, its source snapshot
// must equal prov's live one, and no other work of the source's may be live: a
// pending, running, failed or cancelled latest deployment may declare only
// part of the template, and an older generation's declares another template,
// so either blocks the prune. Declared outputs are the non-delete routes of
// the basis record and of every record issued under it. A stale output is an
// inventory entry the source owns whose resource is not declared.
//
// A stale output that another source's latest retained deployment, or any
// active record of another source or of none, still routes to is Shared. A
// stale output whose create or delete is in flight, or that is outside the
// active enforce epoch, is Pending. Every other stale output is Deferred.
//
// Deleting Deferred outputs is withheld: a record issued after this scan, by
// any issuance path, could declare one again, and retention can remove the
// record that made one Shared. Deleting them needs a declaration fence every
// issuance path writes and delete admission checks.
func (d *ControllerSourceDeletions) PruneSource(ctx context.Context, prov model.Provenance, component string) (ControllerPruneResponse, error) {
	ref := prov.Ref()
	if err := d.CheckSourceCreation(ctx, model.Approval{Provenance: &prov}); err != nil {
		return ControllerPruneResponse{}, err
	}
	if _, _, err := d.storedSource(ctx, ref, component); err != nil {
		return ControllerPruneResponse{}, err
	}
	records, err := d.records(ctx, func(*model.Record) bool { return true })
	if err != nil {
		return ControllerPruneResponse{}, err
	}
	ops := map[string][]model.Operation{}
	if err := d.store.each(ctx, model.OperationType, func(obj database.Object) error {
		var op model.StoredOperation
		if err := obj.As(&op); err != nil {
			return fmt.Errorf("decode execution operation %s: %w", obj.ID, err)
		}
		ops[op.RecordID] = append(ops[op.RecordID], op.Operation)
		return nil
	}); err != nil {
		return ControllerPruneResponse{}, err
	}
	basis, blocked := d.pruneBasis(records, ops, prov)
	if blocked != "" {
		return ControllerPruneResponse{Blocked: blocked}, nil
	}
	byRoot := routesByRoot(records)
	declared := byRoot[basis.ID]
	shared := map[string]bool{}
	for _, r := range records {
		p := r.Approval.Provenance
		if r.Approval.DeleteOnly || (p != nil && p.ClusterID == ref.ClusterID && p.Source.UID == ref.Source.UID) {
			continue
		}
		if r.Active(d.store.now()) {
			markRoutes(shared, r)
		}
	}
	for _, root := range latestRoots(records, ref) {
		maps.Copy(shared, byRoot[root.ID])
	}

	listed, err := d.store.ListOwnedOutputs(ctx, ref)
	if err != nil {
		return ControllerPruneResponse{}, err
	}
	out := ControllerPruneResponse{}
	if err := d.store.each(ctx, model.InventoryType, func(obj database.Object) error {
		var entry model.InventoryEntry
		if err := obj.As(&entry); err != nil {
			return fmt.Errorf("decode owned output %s: %w", obj.ID, err)
		}
		if err := entry.Validate(); err != nil {
			return err
		}
		o := entry.Owned
		if o == nil || o.Origin != ref || declared[strings.ToLower(entry.ResourceID)] {
			return nil
		}
		if err := checkDeletionSubject(o.Subject, prov.Namespace.Name); err != nil {
			return invalid(err.Error())
		}
		switch {
		case shared[strings.ToLower(entry.ResourceID)]:
			out.Shared = append(out.Shared, entry.ResourceID)
		case !entry.Deletable() || !slices.ContainsFunc(listed, func(l model.OwnedOutput) bool { return sameOutput(l, *o) }):
			out.Pending = append(out.Pending, entry.ResourceID)
		default:
			out.Deferred = append(out.Deferred, entry.ResourceID)
		}
		return nil
	}); err != nil {
		return ControllerPruneResponse{}, err
	}
	slices.Sort(out.Pending)
	slices.Sort(out.Deferred)
	slices.Sort(out.Shared)
	out.Pruned = len(out.Pending) == 0 && len(out.Deferred) == 0
	boundPruneListing(&out)
	return out, nil
}

// boundPruneListing trims out's lists to kubeauthz.MaxPruneListedBytes of
// JSON, Shared first, then Pending, then Deferred, and counts the IDs each
// list leaves out. Once one list is trimmed, the later ones list nothing.
// Sizes are of the JSON encoding, so IDs that JSON escapes cannot inflate the
// response past the bound.
func boundPruneListing(out *ControllerPruneResponse) {
	budget := kubeauthz.MaxPruneListedBytes
	for _, list := range []struct {
		ids     *[]string
		omitted *int
	}{{&out.Shared, &out.SharedOmitted}, {&out.Pending, &out.PendingOmitted}, {&out.Deferred, &out.DeferredOmitted}} {
		n := 0
		for ; n < len(*list.ids); n++ {
			encoded, _ := json.Marshal((*list.ids)[n])
			if len(encoded)+1 > budget {
				budget = 0
				break
			}
			budget -= len(encoded) + 1
		}
		*list.omitted = len(*list.ids) - n
		*list.ids = (*list.ids)[:n]
	}
}

// pruneBasis returns the source's latest root deployment record whose root
// operation succeeded, or why there is none to prune against. Live work of the
// source, including a newer root that is not yet bound, blocks the prune, as
// does a basis issued for another source snapshot than prov's live one.
func (d *ControllerSourceDeletions) pruneBasis(records []*model.Record, ops map[string][]model.Operation, prov model.Provenance) (*model.Record, string) {
	now, ref := d.store.now(), prov.Ref()
	var roots []*model.Record
	for _, r := range records {
		if r.Approval.DeleteOnly || r.Approval.Provenance == nil || r.Approval.Provenance.Ref() != ref {
			continue
		}
		for _, op := range ops[r.ID] {
			if (!op.Final() && (r.Active(now) || d.leaseHeld(op))) || (op.Status == model.OperationCancelled && d.leaseHeld(op)) {
				return nil, kubeauthz.PruneDeploymentInProgress
			}
		}
		if rootRecord(r) {
			roots = append(roots, r)
		}
	}
	slices.SortFunc(roots, func(x, y *model.Record) int {
		return cmp.Or(y.CreatedAt.Compare(x.CreatedAt), strings.Compare(y.ID, x.ID))
	})
	for _, r := range roots {
		index := slices.IndexFunc(ops[r.ID], func(op model.Operation) bool { return op.ID == sourceRootOperationID(r.ID) })
		switch {
		case index < 0 && r.Active(now):
			return nil, kubeauthz.PruneDeploymentInProgress
		case index < 0:
			// The record ended without a deployment PUT; it declares nothing.
			continue
		case ops[r.ID][index].Status != model.OperationSucceeded:
			return nil, kubeauthz.PruneDeploymentNotSucceeded
		case !sameSnapshot(r.Approval.Provenance.Snapshot, prov.Snapshot):
			return nil, kubeauthz.PruneDeploymentOutdated
		default:
			return r, ""
		}
	}
	return nil, kubeauthz.PruneNoCompletedDeployment
}

// sameSnapshot reports whether x and y bind the same source snapshot. A
// missing snapshot matches nothing.
func sameSnapshot(x, y *model.SourceSnapshot) bool {
	return x != nil && y != nil && *x == *y
}

func rootRecord(r *model.Record) bool {
	return !r.Approval.DeleteOnly && r.Approval.Provenance != nil && r.Approval.RootInputHash != "" && r.Approval.ParentRecordID == ""
}

// latestRoots returns the latest root deployment record of every source other
// than ref's, whatever its status: its deployment may still own or recreate
// the resources it routes to.
func latestRoots(records []*model.Record, ref model.SourceRef) []*model.Record {
	latest := map[model.SourceRef]*model.Record{}
	for _, r := range records {
		if !rootRecord(r) {
			continue
		}
		p := r.Approval.Provenance
		if p.ClusterID == ref.ClusterID && p.Source.UID == ref.Source.UID {
			continue
		}
		if current, ok := latest[p.Ref()]; !ok || cmp.Or(r.CreatedAt.Compare(current.CreatedAt), strings.Compare(r.ID, current.ID)) > 0 {
			latest[p.Ref()] = r
		}
	}
	return slices.Collect(maps.Values(latest))
}

// routesByRoot returns the lower-cased targets of the non-delete routes of
// every non-delete-only record, grouped by the topmost record of its parent
// chain, so one pass over the records serves every root a prune reads. A
// record counts toward a root only if the root is an ancestor of it or the
// record itself; a chain broken by retention ends at the record whose parent
// is gone, and a cyclic chain counts toward no root.
func routesByRoot(records []*model.Record) map[string]map[string]bool {
	byID := make(map[string]*model.Record, len(records))
	for _, r := range records {
		byID[r.ID] = r
	}
	tops := make(map[string]string, len(records))
	topOf := func(r *model.Record) string {
		var path []string
		top := ""
		for current, steps := r, 0; ; steps++ {
			if known, ok := tops[current.ID]; ok {
				top = known
				break
			}
			path = append(path, current.ID)
			parent := byID[current.Approval.ParentRecordID]
			if parent == nil {
				top = current.ID
				break
			}
			if steps >= len(records) {
				break
			}
			current = parent
		}
		for _, id := range path {
			tops[id] = top
		}
		return top
	}
	groups := map[string]map[string]bool{}
	for _, r := range records {
		top := topOf(r)
		if r.Approval.DeleteOnly || top == "" {
			continue
		}
		if groups[top] == nil {
			groups[top] = map[string]bool{}
		}
		markRoutes(groups[top], r)
	}
	return groups
}

func markRoutes(targets map[string]bool, r *model.Record) {
	for _, route := range r.Approval.Routes {
		if !model.IsDeleteAction(route.Action) {
			targets[strings.ToLower(route.Target)] = true
		}
	}
}

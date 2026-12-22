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
	"slices"
	"strings"
	"sync"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// OutputDeleteBinder binds the DELETE UCP is about to forward for one owned
// output. req must be the outgoing request with UCP's path base removed, and
// escapedPath the escaped path with the same base removed. It returns the
// request to forward, carrying the operation it was bound to.
type OutputDeleteBinder func(req *http.Request, escapedPath string) (*http.Request, error)

// OutputDeleteDispatcher forwards a DELETE of id to the provider that owns it,
// through UCP's routed proxy path. It must call bind exactly once, on the
// outgoing request, before sending it, and send the request bind returns. When
// force is set the DELETE carries force=true, which the bound operation's
// input pins. It returns an error unless the provider accepted the delete;
// acceptance is not evidence of deletion.
type OutputDeleteDispatcher interface {
	DispatchOutputDelete(ctx context.Context, id resources.ID, force bool, bind OutputDeleteBinder) error
}

// recipeCleanupInventoryUnavailable is the error code (recipes.
// RecipeCleanupInventoryUnavailable) a provider fails a delete with when it
// cannot recover which resources a failed recipe deployment created. Only
// force=true lets the provider skip that deployment and delete the rest.
const recipeCleanupInventoryUnavailable = "RecipeCleanupInventoryUnavailable"

// InstallOutputDeletes installs the production SourceOutputExecutor, which
// forwards each frozen output's delete through dispatch. A nil host, runtime
// or dispatcher installs nothing, so a source with owned outputs keeps its
// finalizer. It must be called before the host serves requests.
func (h *ControllerHost) InstallOutputDeletes(runtime *Runtime, dispatch OutputDeleteDispatcher) {
	if h == nil || h.deletions == nil || runtime == nil || dispatch == nil {
		return
	}
	h.deletions.outputs = &controllerOutputDeleter{authority: h.Authority, store: h.store, runtime: runtime, dispatch: dispatch}
}

// controllerOutputDeleter is the production SourceOutputExecutor. For each
// frozen output it reissues the source's delete-only authority with
// DeriveSourceDeletion, which reauthenticates the controller and reverifies the
// trusted source, the pinned owner chain, the current inventory and the user
// overlay. It then binds one operation on that authority's record to the
// provider that owns the output and forwards the DELETE, so the provider's
// data-access delete runs the inventory prepare/finish protocol whose finish is
// the deletion receipt.
type controllerOutputDeleter struct {
	authority func() (*ControllerAuthority, error)
	store     *Store
	runtime   *Runtime
	dispatch  OutputDeleteDispatcher
}

var _ SourceOutputExecutor = (*controllerOutputDeleter)(nil)

// StartOutputDelete returns nil once the provider accepted the delete; the
// lifecycle then waits for its receipt. Every failure leaves the output in the
// frozen inventory, so the finalizer stays.
func (e *controllerOutputDeleter) StartOutputDelete(ctx context.Context, source model.SourceRef, output model.OwnedOutput) error {
	method, target := http.MethodDelete, output.ResourceID
	id, check, err := e.route(output)
	if errors.Is(err, ErrAdapterUnavailable) {
		return deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if err != nil {
		return deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	authority, err := e.authority()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, id.String(), nil)
	if err != nil {
		return deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	records, err := authority.DeriveSourceDeletion(ctx, req, source.Source)
	if err != nil {
		return err
	}
	record, err := deleteRecordFor(records, source, check)
	if err != nil {
		return deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	owner, err := e.owner(ctx, id)
	if err != nil {
		return deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if err := e.runtime.activate(ctx); err != nil {
		return err
	}
	bound := &outputDeleteBinding{store: e.store, catalog: e.runtime.options.Catalog, recordID: record.ID,
		path: id.String(), check: check, owner: owner}
	force, err := e.inventoryUnrecoverable(ctx, record, output)
	if err != nil {
		return err
	}
	if force {
		if forced, ok := ctx.Value(forcedOutputsKey{}).(*forcedOutputs); ok {
			forced.ids = append(forced.ids, output.ResourceID)
		}
		ucplog.FromContextOrDiscard(ctx).Info("Forcing a source's output delete: its owning provider cannot recover a failed recipe deployment's resources, which are left in place",
			"resourceId", output.ResourceID, "sourceKind", source.Source.Kind, "sourceNamespace", source.Source.Namespace, "sourceName", source.Source.Name)
	}
	dispatchErr := e.dispatch.DispatchOutputDelete(ctx, id, force, bound.bind)
	if dispatchErr == nil {
		if bound.operation() == nil {
			return deny(v1.CodeAuthorizationUnavailable, method, target, errors.New("the dispatcher sent no bound delete"))
		}
		return nil
	}
	// A bound operation the provider did not accept would block the receipt
	// until its record expires; cancel it so the next step retries.
	if op := bound.operation(); op != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
		defer cancel()
		if err := e.store.cancelOperation(cleanup, op.RecordID, op.ID); err != nil {
			ucplog.FromContextOrDiscard(ctx).Error(err, "Failed to cancel an unaccepted output delete; it ends with its record instead",
				"recordId", op.RecordID, "operationId", op.ID)
		}
	}
	var denied *authz.DeniedError
	if errors.As(dispatchErr, &denied) {
		return dispatchErr
	}
	return deny(v1.CodeAuthorizationUnavailable, method, target, dispatchErr)
}

// forcedOutputs collects the outputs whose delete one deletion step forced, so
// the route can report them to the controller.
type forcedOutputs struct{ ids []string }

type forcedOutputsKey struct{}

// withForcedOutputs returns ctx with forced collecting this step's forced
// output deletes.
func withForcedOutputs(ctx context.Context, forced *forcedOutputs) context.Context {
	return context.WithValue(ctx, forcedOutputsKey{}, forced)
}

// inventoryUnrecoverable reports whether the owning provider already failed
// this source's delete of output because a failed recipe deployment's
// inventory cannot be recovered. Without force that delete fails on every
// retry, and the user has no other way to delete a source-owned output, so the
// retry is forced: the provider still deletes every resource it can identify
// and reports the deployments it skipped. Only a failed delete operation on a
// delete-only record of the same source counts; nothing the source or the user
// can edit selects force.
func (e *controllerOutputDeleter) inventoryUnrecoverable(ctx context.Context, record *model.Record, output model.OwnedOutput) (bool, error) {
	source := record.Approval.Provenance.Ref()
	found := false
	err := eachOperation(ctx, e.store, func(op model.Operation) error {
		if found || op.Status != model.OperationFailed || !model.IsDeleteAction(op.Approval.Action) ||
			!model.SameID(op.Approval.ResourceID, output.ResourceID) || failureCode(op.Result) != recipeCleanupInventoryUnavailable {
			return nil
		}
		r, _, err := e.store.GetRecord(ctx, op.RecordID)
		if errors.Is(err, &database.ErrNotFound{}) {
			return nil
		}
		if err != nil {
			return err
		}
		found = r.Approval.DeleteOnly && r.Approval.Provenance != nil && r.Approval.Provenance.Ref() == source
		return nil
	})
	return found, err
}

// failureCode returns the error code of a provider's completion result, or ""
// when it has none.
func failureCode(result json.RawMessage) string {
	var body struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if len(result) == 0 || json.Unmarshal(result, &body) != nil || body.Error == nil {
		return ""
	}
	return body.Error.Code
}

// route returns the single catalog check of the output's DELETE. Only a
// resource on a radius plane can be deleted through the routed proxy path;
// cloud outputs are ErrAdapterUnavailable, as they were with no executor.
func (e *controllerOutputDeleter) route(output model.OwnedOutput) (resources.ID, authorization.Check, error) {
	if e.runtime.options.Catalog == nil {
		return resources.ID{}, authorization.Check{}, fmt.Errorf("%w: no route catalog is configured", ErrAdapterUnavailable)
	}
	id, err := resources.ParseResource(output.ResourceID)
	if err != nil || !id.IsResource() || !strings.HasPrefix(strings.ToLower(id.String()), "/planes/radius/") {
		return resources.ID{}, authorization.Check{}, fmt.Errorf("%w: output %s is not a radius-plane resource", ErrAdapterUnavailable, output.ResourceID)
	}
	check, err := singleDeleteCheck(e.runtime.options.Catalog, id.String())
	if err != nil {
		return resources.ID{}, authorization.Check{}, err
	}
	if !model.SameID(check.Target, output.ResourceID) {
		return resources.ID{}, authorization.Check{}, fmt.Errorf("the delete route targets %s, not the output", check.Target)
	}
	return id, check, nil
}

// owner returns the component that owns id's type. The deployment engine, an
// unowned type and a noncanonical owner are unavailable.
func (e *controllerOutputDeleter) owner(ctx context.Context, id resources.ID) (string, error) {
	if e.runtime.options.Router == nil {
		return "", ErrAdapterUnavailable
	}
	owner, err := e.runtime.options.Router.ComponentFor(ctx, id.Type())
	if err != nil {
		return "", err
	}
	if owner == "" || owner == e.runtime.options.Submitter || !model.ValidComponentName(owner) {
		return "", fmt.Errorf("%w: no provider other than the deployment engine owns %s", ErrAdapterUnavailable, id.Type())
	}
	return owner, nil
}

// singleDeleteCheck maps a DELETE of escapedPath to exactly one check.
func singleDeleteCheck(catalog *authorization.Catalog, escapedPath string) (authorization.Check, error) {
	checks, err := mapRoute(catalog, Route{Method: http.MethodDelete, Path: escapedPath})
	if err != nil {
		return authorization.Check{}, err
	}
	if len(checks) != 1 {
		return authorization.Check{}, fmt.Errorf("the delete maps to %d checks, not one", len(checks))
	}
	return checks[0], nil
}

// deleteRecordFor returns the delete-only record for source that approves
// check. DeriveSourceDeletion returns one per partition of the source's
// current outputs.
func deleteRecordFor(records []*model.Record, source model.SourceRef, check authorization.Check) (*model.Record, error) {
	index := slices.IndexFunc(records, func(r *model.Record) bool {
		a := r.Approval
		return a.DeleteOnly && a.Provenance != nil && a.Provenance.Ref() == source &&
			model.ContainsPair(a.Routes, check.Permission, check.Target)
	})
	if index < 0 {
		return nil, errors.New("no delete-only record of the source approves the output's delete")
	}
	return records[index], nil
}

// outputDeleteBinding binds one forwarded DELETE to an operation on the
// selected delete-only record. It binds at most once.
type outputDeleteBinding struct {
	store    *Store
	catalog  *authorization.Catalog
	recordID string
	path     string
	check    authorization.Check
	owner    string

	mu    sync.Mutex
	bound bool
	op    *model.Operation
}

func (b *outputDeleteBinding) operation() *model.Operation {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.op
}

// bind checks that req is the exact DELETE the record approves, creates its
// operation assigned to the owner and pinned to req's input, and returns req
// bound to that operation.
func (b *outputDeleteBinding) bind(req *http.Request, escapedPath string) (*http.Request, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	method, target := req.Method, req.URL.Path
	if b.bound {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, errors.New("an output delete binds once"))
	}
	b.bound = true
	if method != http.MethodDelete || escapedPath != b.path || req.URL.EscapedPath() != b.path {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, errors.New("the forwarded request is not the approved delete"))
	}
	check, err := singleDeleteCheck(b.catalog, escapedPath)
	if err != nil || check != b.check {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, errors.New("the forwarded request maps to another check"))
	}
	input, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	binding, fields, err := bindInput(strings.ToLower(check.Target), check.Permission, b.owner, input)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	ctx := req.Context()
	_, etag, err := b.store.GetRecord(ctx, b.recordID)
	if err != nil {
		return nil, deny(v1.CodeExecutionRecordNotActive, method, target, err)
	}
	op, _, err := b.store.CreateBoundOperation(ctx, b.recordID, etag, binding, fields)
	if op != nil {
		// A committed operation must be cancelled if the delete is not sent.
		b.op = op
	}
	if err != nil {
		return nil, deny(v1.CodeExecutionRecordNotActive, method, target, err)
	}
	return withRoutedPath(req, op), nil
}

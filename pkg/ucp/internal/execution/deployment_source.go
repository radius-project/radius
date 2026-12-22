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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// controllerRequest reports whether req is from the verified controller and
// mutates or carries an execution header, so no controller mutation falls
// through to unbound forwarding.
func (r *Runtime) controllerRequest(req *http.Request) bool {
	controller := r.options.Controller
	if controller == nil {
		return false
	}
	caller, verified := (model.ContextIdentity{}).VerifiedComponent(req.Context())
	if !verified || caller != controller.Component {
		return false
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return true
	}
	return len(headerValues(req.Header, RecordHeader))+len(headerValues(req.Header, AttemptHeader))+
		len(headerValues(req.Header, model.EnvelopeHeader)) > 0
}

// bindControllerRequest accepts only a deployment PUT naming, in exactly one
// RecordHeader, a source record issued for that PUT; only a record carries the
// source's namespace mapping. Execution headers are always removed. Off
// forwards unchecked, DryRun logs the would-deny, unless a source preview
// covers the request (see PreviewCoverage), and forwards unbound, and
// Enforce binds with bindSourceRecord.
func (r *Runtime) bindControllerRequest(req *http.Request, escapedPath string) (*http.Request, rest.Response) {
	records := headerValues(req.Header, RecordHeader)
	extra := len(headerValues(req.Header, AttemptHeader)) + len(headerValues(req.Header, model.EnvelopeHeader))
	removeHeader(req.Header, RecordHeader)
	removeHeader(req.Header, AttemptHeader)
	model.RemoveEnvelopeHeader(req.Header)
	mode := r.Mode()
	if mode == authz.ModeOff {
		return req, nil
	}
	var err error
	switch {
	case len(records) == 0 && extra == 0:
		err = denyReason(v1.CodeAuthorizationFailed, ReasonSourceRecordMissing, req.Method, req.URL.Path,
			errors.New("a controller mutation requires a source record issued for it"))
	case len(records) != 1 || extra != 0 || !deploymentCandidate(req, escapedPath):
		err = denyReason(v1.CodeAuthorizationFailed, ReasonSourceRecordInvalid, req.Method, req.URL.Path,
			errors.New("a controller may only name one source record for a deployment PUT"))
	}
	if mode == authz.ModeDryRun {
		if err == nil {
			err = r.previewSourceRecord(req, records[0], escapedPath)
		}
		if err != nil && len(records) == 0 && extra == 0 && r.coversController(req, req.URL.Path, escapedPath) {
			// No record is issued in dryRun; a previewed source covers the
			// request it would have issued one for.
			ucplog.FromContextOrDiscard(req.Context()).Info("Execution preview covers request",
				"method", req.Method, "target", req.URL.Path)
			return req, nil
		}
		if err != nil {
			// DryRun's Apply logs the standard would-deny entry and allows.
			_ = authz.Apply(req.Context(), authz.ModeDryRun, authz.Decision{
				Code: previewCode(err), Action: req.Method, Target: req.URL.Path, Rule: "controllerSourceRecord",
				Caller: callerForLog(req.Context()), Reason: reasonOf(err),
			})
			return req, nil
		}
		ucplog.FromContextOrDiscard(req.Context()).Info("Execution source record preview",
			"method", req.Method, "target", req.URL.Path, "wouldBind", true)
		return req, nil
	}
	if mode != authz.ModeEnforce {
		return req, nil
	}
	var op *model.Operation
	if err == nil {
		op, err = r.bindSourceDeployment(req, records[0], escapedPath)
	}
	if err != nil {
		return nil, bindErrorResponse(req, err)
	}
	return withRoutedPath(req, op), nil
}

// coversController reports whether a controller request without a record is
// work a controller preview approved (see PreviewCoverage). path and
// escapedPath are the request path without UCP's path base.
func (r *Runtime) coversController(req *http.Request, path, escapedPath string) bool {
	switch req.Method {
	case http.MethodPut:
		var hash string
		hashed, ok := false, false
		return r.options.Coverage.coversPut(path, func(approval model.Approval) bool {
			if !hashed {
				hash, ok = r.previewInputHash(req, path, escapedPath)
				hashed = true
			}
			return ok && hash == approval.RootInputHash &&
				checkSource(req.Context(), r.options.Controller, approval, req.Method, path) == nil
		})
	case http.MethodDelete:
		return r.coversDelete(req, path, escapedPath)
	}
	return false
}

// coversDelete reports whether a DELETE of path removes an output a source
// preview approved writing, once that source's deletion preview succeeded,
// and the preview's subject may still delete it. Enforce's delete-only
// records check the same permission (deriveDeleteOnly); a write permission
// alone does not cover a delete.
func (r *Runtime) coversDelete(req *http.Request, path, escapedPath string) bool {
	subjects := r.options.Coverage.deleteSubjects(path)
	if len(subjects) == 0 {
		return false
	}
	route := Route{Method: http.MethodDelete, Path: escapedPath}
	mapped, err := planRoute(r.options.Catalog, route)
	if err != nil || len(mapped) != 1 || !model.IsDeleteAction(mapped[0].Permission) {
		return false
	}
	credentials, err := cloudUserChecks(r.options.Catalog, []Route{route})
	if err != nil {
		return false
	}
	checks := userChecks(append([]authorization.Check{mapped[0]}, credentials...))
	ctx := req.Context()
	for _, subject := range subjects {
		principal, err := decodeSubject(subject)
		if err != nil {
			continue
		}
		if _, err := CheckUser(ctx, r.options.Policy, func() (authorization.Identity, error) {
			return resolveSubject(ctx, r.options.Subjects, principal, subject, http.MethodDelete, path)
		}, checks, http.MethodDelete, path); err == nil {
			return true
		}
	}
	return false
}

// previewInputHash is the input hash enforce would compare with a source
// record's RootInputHash for req sent as a deployment PUT of path (see
// checkSourceRecord). req's body stays forwardable.
func (r *Runtime) previewInputHash(req *http.Request, path, escapedPath string) (string, bool) {
	// Enforce refuses the PUT without these adapters (bindSourceDeployment),
	// and deploymentRoute needs the router.
	if r.Missing(APIIssue) != nil {
		return "", false
	}
	body, ok := peekBody(req, model.MaxRoutedBodyBytes)
	if !ok {
		return "", false
	}
	check := req.Clone(req.Context())
	check.Body = io.NopCloser(bytes.NewReader(body))
	check.URL.Path, check.URL.RawPath = path, escapedPath
	route, err := r.deploymentRoute(check, escapedPath)
	if err != nil {
		return "", false
	}
	binding, err := model.BindInput(strings.ToLower(route.check.Target), route.check.Permission, route.component, route.input)
	if err != nil {
		return "", false
	}
	return binding.InputHash, true
}

// bindSourceDeployment runs the request checks bindDeployment makes, then
// binds the PUT to the named source record instead of issuing one.
func (r *Runtime) bindSourceDeployment(req *http.Request, recordID, escapedPath string) (*model.Operation, error) {
	ctx := req.Context()
	if err := r.Missing(APIIssue); err != nil {
		return nil, err
	}
	if err := r.checkIsolation(ctx); err != nil {
		return nil, err
	}
	route, err := r.deploymentRoute(req, escapedPath)
	if err != nil {
		return nil, err
	}
	if err := r.activate(ctx); err != nil {
		return nil, err
	}
	return r.bindSourceRecord(ctx, recordID, route, req.Method, req.URL.Path)
}

// previewSourceRecord runs bindSourceRecord's checks for dryRun. It writes
// nothing, revokes nothing and leaves req forwardable with its body intact.
func (r *Runtime) previewSourceRecord(req *http.Request, recordID, escapedPath string) error {
	ctx := req.Context()
	if err := r.Missing(APIIssue); err != nil {
		return err
	}
	body, ok := peekBody(req, model.MaxRoutedBodyBytes)
	if !ok {
		return deny(v1.CodeOperationInputMismatch, req.Method, req.URL.Path, errors.New("request body is unreadable or too large"))
	}
	preview := req.Clone(ctx)
	preview.Body = io.NopCloser(bytes.NewReader(body))
	route, err := r.deploymentRoute(preview, escapedPath)
	if err != nil {
		return err
	}
	record, _, err := r.loadSourceRecord(ctx, recordID, req.Method, req.URL.Path)
	if err != nil {
		return err
	}
	_, err = r.checkSourceRecord(ctx, record, route, req.Method, req.URL.Path)
	return err
}

// bindSourceRecord binds a checked deployment PUT to the controller source
// record recordID (see checkSourceRecord). Each record binds once, to a root
// operation whose ID derives from the record (Store.createSourceRoot). A record
// the controller did not submit is denied untouched, so naming one cannot
// revoke another submitter's work; any later failure, including a replay,
// revokes it.
func (r *Runtime) bindSourceRecord(ctx context.Context, recordID string, route deploymentRoute, method, target string) (*model.Operation, error) {
	record, etag, err := r.loadSourceRecord(ctx, recordID, method, target)
	if err != nil {
		return nil, err
	}
	op, err := r.bindLoadedSource(ctx, record, etag, route, method, target)
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
		defer cancel()
		if _, rerr := r.options.Store.revoke(cleanup, record.ID); rerr != nil {
			ucplog.FromContextOrDiscard(ctx).Error(rerr, "Failed to revoke an unbound source record", "recordId", record.ID)
		}
		return nil, err
	}
	return op, nil
}

func (r *Runtime) bindLoadedSource(ctx context.Context, record *model.Record, etag string, route deploymentRoute, method, target string) (*model.Operation, error) {
	binding, err := r.checkSourceRecord(ctx, record, route, method, target)
	if err != nil {
		return nil, err
	}
	fields, _ := route.input.FieldDigests()
	op, err := r.options.Store.createSourceRoot(ctx, record.ID, etag, binding, fields)
	if err != nil {
		code := v1.CodeAuthorizationUnavailable
		if errors.Is(err, ErrNotActive) || errors.Is(err, &database.ErrConcurrency{}) || errors.Is(err, &database.ErrNotFound{}) {
			code = v1.CodeExecutionRecordNotActive
		}
		return nil, deny(code, method, target, err)
	}
	if _, err := r.options.Store.claimDeployment(ctx, record, op.Approval); err != nil {
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	// The live source read and the writes above are slow; a generation or
	// mapping publication committed meanwhile is not visible to the store's
	// generation check. Recheck before forwarding; the caller revokes the
	// record, so the unrouted root can never act.
	if err := checkGeneration(ctx, r.options.Store, record, method, target); err != nil {
		return nil, err
	}
	return op, nil
}

// loadSourceRecord reads recordID and requires that the configured controller
// submitted it as a root source record. A record that fails this check is
// never revoked.
func (r *Runtime) loadSourceRecord(ctx context.Context, recordID, method, target string) (*model.Record, string, error) {
	controller := r.options.Controller
	if controller == nil {
		return nil, "", deny(v1.CodeAuthorizationFailed, method, target, nil)
	}
	if _, err := model.RecordKey(recordID); err != nil {
		return nil, "", deny(v1.CodeExecutionRecordNotActive, method, target, err)
	}
	record, etag, err := r.options.Store.GetRecord(ctx, recordID)
	if err != nil {
		return nil, "", deny(recordReadCode(err), method, target, err)
	}
	if record == nil || etag == "" {
		return nil, "", deny(v1.CodeAuthorizationUnavailable, method, target, nil)
	}
	approval := record.Approval
	if approval.Submitter != controller.Component || approval.Provenance == nil || approval.ParentRecordID != "" {
		return nil, "", deny(v1.CodeAuthorizationFailed, method, target, errors.New("the record is not a controller source record"))
	}
	return record, etag, nil
}

// checkSourceRecord requires an active, policy-bound record under the current
// generation, an unchanged source, no bound root, and a planned route whose
// input hash is the pinned RootInputHash. It writes nothing.
func (r *Runtime) checkSourceRecord(ctx context.Context, record *model.Record, route deploymentRoute, method, target string) (model.OperationApproval, error) {
	approval := record.Approval
	if !record.Active(r.options.Now()) || !model.PolicyBound(approval) {
		return model.OperationApproval{}, deny(v1.CodeExecutionRecordNotActive, method, target, nil)
	}
	if err := checkGeneration(ctx, r.options.Store, record, method, target); err != nil {
		return model.OperationApproval{}, err
	}
	if approval.RootInputHash == "" {
		return model.OperationApproval{}, deny(v1.CodeGrantScopeExceeded, method, target,
			errors.New("the source record was not issued for a deployment"))
	}
	if err := checkSource(ctx, r.options.Controller, approval, method, target); err != nil {
		return model.OperationApproval{}, err
	}
	if _, err := r.options.Store.GetOperation(ctx, record.ID, sourceRootOperationID(record.ID)); err == nil {
		return model.OperationApproval{}, deny(v1.CodeExecutionRecordNotActive, method, target,
			fmt.Errorf("%w: the source record is already bound", ErrNotActive))
	} else if !errors.Is(err, &database.ErrNotFound{}) {
		return model.OperationApproval{}, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if _, ok := plannedRoute(r.options.Catalog, approval, route.check); !ok {
		return model.OperationApproval{}, denyReason(v1.CodeGrantScopeExceeded, ReasonRouteNotPlanned, method, target, nil)
	}
	binding, err := model.BindInput(strings.ToLower(route.check.Target), route.check.Permission, route.component, route.input)
	if err != nil {
		return model.OperationApproval{}, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	if binding.InputHash != approval.RootInputHash {
		return model.OperationApproval{}, denyReason(v1.CodeOperationInputMismatch, ReasonInputDiffers, method, target,
			errors.New("the deployment input differs from the one the source record approved"))
	}
	return binding, nil
}

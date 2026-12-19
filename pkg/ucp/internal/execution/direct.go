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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// directAdapters are the adapters a direct write uses. It expands no work,
// so an installation without deployment-engine authentication, which leaves
// the work adapter unset, still binds direct writes.
var directAdapters = []string{AdapterStore, AdapterCatalog, AdapterSubmitter, AdapterRouter}

// missingDirect returns a MissingAdaptersError, reported for APIIssue, if r
// lacks an adapter that direct writes use.
func (r *Runtime) missingDirect() error {
	return r.missing(APIIssue, directAdapters)
}

// directAuthority is the authority that issues direct records. Direct
// issuance never expands or resolves work, so a runtime without a work
// resolver gets one that fails closed.
func (r *Runtime) directAuthority() (*Authority, error) {
	if r.options.Work != nil {
		return r.authority()
	}
	options := r.authorityOptions()
	options.Work = unavailableWork{}
	return NewAuthority(options)
}

// unavailableWork is the work resolver of a runtime that has none.
type unavailableWork struct{}

func (unavailableWork) Expand(context.Context, *http.Request) (DeploymentPlan, error) {
	return DeploymentPlan{}, ErrAdapterUnavailable
}

func (unavailableWork) Callback(context.Context, CallbackWork) (WorkBounds, []authorization.Check, error) {
	return WorkBounds{}, nil, ErrAdapterUnavailable
}

// directCandidate reports whether req is a write that a caller other than a
// verified component sends straight to a resource on a radius plane, outside
// any deployment. Like deploymentCandidate it checks every spelling of the
// path. Requests from verified components keep their own paths: the
// deployment engine's unanchored writes are denied, the controller's are
// bound to its source records, and any other component's are forwarded
// unbound, so a receiver that requires an operation denies them.
func directCandidate(req *http.Request, escapedPath string) bool {
	switch req.Method {
	case http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodPost:
	default:
		return false
	}
	if _, verified := (model.ContextIdentity{}).VerifiedComponent(req.Context()); verified {
		return false
	}
	for _, path := range []string{req.URL.Path, req.URL.EscapedPath(), escapedPath} {
		if strings.HasPrefix(strings.ToLower(path), "/planes/radius/") {
			return true
		}
	}
	return false
}

// directRoute returns the single catalog check of a direct write and the
// component that owns its target. ok is false, with a nil error, when the
// write maps to no single resource check or its target has no owner other
// than the deployment engine: such a request is forwarded unbound, as before
// direct writes were bound, and a receiver that requires an operation denies
// it. It writes nothing and does not read req.Body, so dryRun runs it too.
// The caller must have checked that the runtime can bind direct writes
// (missingDirect).
func (r *Runtime) directRoute(req *http.Request, escapedPath string) (route deploymentRoute, ok bool, err error) {
	method, target := req.Method, req.URL.Path
	checks, err := mapRoute(r.options.Catalog, Route{Method: method, Path: req.URL.EscapedPath()})
	if err != nil || len(checks) != 1 {
		return deploymentRoute{}, false, nil
	}
	check := checks[0]
	id, err := resources.ParseResource(check.Target)
	if err != nil || !id.IsResource() || !strings.HasPrefix(strings.ToLower(check.Target), "/planes/radius/") {
		return deploymentRoute{}, false, nil
	}
	component, err := r.options.Router.ComponentFor(req.Context(), id.Type())
	if err != nil {
		return deploymentRoute{}, true, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if component == "" || component == r.options.Submitter {
		return deploymentRoute{}, false, nil
	}
	if !model.ValidComponentName(component) {
		return deploymentRoute{}, true, deny(v1.CodeAuthorizationUnavailable, method, target, fmt.Errorf("noncanonical owner"))
	}
	// The operation binds the exact path UCP sends, so it must be the
	// spelling the caller sent.
	if escapedPath != req.URL.EscapedPath() {
		return deploymentRoute{}, true, deny(v1.CodeOperationInputMismatch, method, target, errors.New("the request path is not in canonical escaped form"))
	}
	return deploymentRoute{check: check, component: component}, true, nil
}

// bindDirect approves a direct write and binds it to the component that owns
// its target. UCP checks the verified initiator under the user overlay for
// the write's single catalog check, issues a direct root record that approves
// only that check (see model.ValidateDirect), and creates the record's one
// operation, assigned to the owner and pinned to the exact routed input
// (method, path, api-version, bound headers and canonical body), so the
// provider cannot widen it. The record expires after DefaultLifetime, like a
// deployment's, so an asynchronous provider's worker can still complete the
// operation; it is never extended. A record whose operation cannot be bound
// is revoked.
func (r *Runtime) bindDirect(req *http.Request, route deploymentRoute) (*model.Operation, error) {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	if err := r.checkIsolation(ctx); err != nil {
		return nil, err
	}
	// InputFromRequest restores req.Body with the bytes it hashed.
	input, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	binding, fields, err := bindInput(strings.ToLower(route.check.Target), route.check.Permission, route.component, input)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	if err := r.activate(ctx); err != nil {
		return nil, err
	}
	authority, err := r.directAuthority()
	if err != nil {
		return nil, fmt.Errorf("create execution authority: %w", err)
	}
	record, etag, err := authority.issueDirect(ctx, req, route.check, route.component, input.Body)
	if err != nil {
		return nil, err
	}
	op, _, err := r.options.Store.CreateBoundOperation(ctx, record.ID, etag, binding, fields)
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
		defer cancel()
		if _, rerr := r.options.Store.revoke(cleanup, record.ID); rerr != nil {
			ucplog.FromContextOrDiscard(ctx).Error(rerr, "Failed to revoke an unbound direct approval", "recordId", record.ID)
		}
		code := v1.CodeAuthorizationUnavailable
		if errors.Is(err, ErrNotActive) || errors.Is(err, &database.ErrConcurrency{}) {
			code = v1.CodeExecutionRecordNotActive
		}
		return nil, deny(code, method, target, err)
	}
	return op, nil
}

// previewDirect observes the approval of a direct write in component dryRun.
// It runs the checks enforce makes, including the user overlay, and logs what
// enforce would decide. It persists nothing and never rejects the request,
// which is forwarded unbound.
func (r *Runtime) previewDirect(req *http.Request, escapedPath string) {
	ctx := req.Context()
	log := ucplog.FromContextOrDiscard(ctx)
	if err := r.missingDirect(); err != nil {
		log.Info("Execution approval preview skipped", "target", req.URL.Path, "reason", err.Error())
		return
	}
	route, ok, err := r.directRoute(req, escapedPath)
	if !ok {
		return
	}
	var user UserCheck
	if err == nil {
		var authority *Authority
		if authority, err = r.directAuthority(); err == nil {
			// InputFromRequest restores req.Body for the forwarded request.
			var input model.Input
			if input, err = model.InputFromRequest(req, "", model.MaxRoutedBodyBytes); err == nil {
				_, user, err = authority.planDirect(ctx, req, route.check, route.component, input.Body)
			}
		}
	}
	code := ""
	if err != nil {
		code = previewCode(err)
	}
	log.Info("Execution approval preview", "method", req.Method, "target", req.URL.Path, "direct", true,
		"wouldIssue", err == nil, "code", code, "userOutcome", string(user.Outcome), "userCode", user.Code, "reason", user.Reason)
}

// issueDirect creates the direct root record of check, a direct write that
// owner runs, for the verified initiator, with the canonical request body.
// See Runtime.bindDirect.
func (a *Authority) issueDirect(ctx context.Context, req *http.Request, check authorization.Check, owner string, body []byte) (*model.Record, string, error) {
	if err := a.enabled(); err != nil {
		return nil, "", err
	}
	approval, _, err := a.planDirect(ctx, req, check, owner, body)
	if err != nil {
		return nil, "", err
	}
	record, etag, err := a.options.Store.CreateRecord(ctx, approval, a.options.Now().Add(DefaultLifetime))
	if err != nil {
		return nil, "", denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	return record, etag, nil
}

// planDirect returns the approval of a direct write and the user-policy
// result, which is zero when planDirect fails before the check. The user
// overlay evaluates the same checks a deployment would for this write: the
// write itself and, for a PUT or PATCH, the environment, application and
// other references body names. The credential broker trusts those references
// to scope the record's tokens, so they must be ones the initiator may use.
func (a *Authority) planDirect(ctx context.Context, req *http.Request, check authorization.Check, owner string, body []byte) (model.Approval, UserCheck, error) {
	var user UserCheck
	identity, verified := a.options.Identities.Initiator(ctx)
	subject, err := encodeSubject(identity.Principal)
	if !verified || err != nil {
		return model.Approval{}, user, denial(v1.CodeInvalidAuthenticationInfo, req, err)
	}
	if !model.ValidComponentName(owner) || owner == a.options.Submitter {
		return model.Approval{}, user, denial(v1.CodeGrantScopeExceeded, req, nil)
	}
	if err := validCheck(a.options.Catalog, check); err != nil || isCloudPair(check) {
		return model.Approval{}, user, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	checks, err := directReferenceChecks(a.options.Catalog, req.Method, check.Target, body)
	// A malformed resource reference is the caller's error, answered with 400
	// as a callback's is; no record is issued and the write is not forwarded.
	if errors.Is(err, authorization.ErrInvalidReference) {
		return model.Approval{}, user, badRequest(err)
	}
	if err != nil {
		return model.Approval{}, user, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if checks, err = a.directApplicationEnvironments(ctx, req, checks); err != nil {
		return model.Approval{}, user, err
	}
	user, err = CheckUser(ctx, a.options.Policy, func() (authorization.Identity, error) {
		return identity, nil
	}, userChecks(append([]authorization.Check{check}, checks...)), req.Method, req.URL.Path)
	if err != nil {
		return model.Approval{}, user, err
	}
	bound := model.ActionTarget{Action: check.Permission, Target: check.Target}
	return model.Approval{
		Subject: subject, Submitter: owner, Direct: true,
		Actions: []string{check.Permission}, Targets: []string{check.Target},
		Bounds: []model.ActionTarget{bound}, Routes: []model.ActionTarget{bound},
	}, user, nil
}

// directApplicationEnvironments adds to checks a use check of the environment
// that each application a direct write names is stored in. The credential
// broker scopes the write's tokens to that environment, so a body that names
// only properties.application must not skip the check a body naming the
// environment gets. As for a deployment (see bindApplicationEnvironments),
// the environment comes from the application's stored record, never the body.
func (a *Authority) directApplicationEnvironments(ctx context.Context, req *http.Request, checks []authorization.Check) ([]authorization.Check, error) {
	result := checks
	for _, check := range checks {
		if !isApplicationWrite(check.Permission) {
			continue
		}
		if a.options.Environments == nil {
			return nil, denial(v1.CodeAuthorizationUnavailable, req, errors.New("a direct write's application environment requires an environment reader"))
		}
		environment, err := a.options.Environments.ApplicationEnvironment(ctx, check.Target)
		switch {
		case errors.Is(err, ErrApplicationNotFound):
			return nil, badRequest(ErrApplicationNotFound)
		case err != nil:
			return nil, denial(v1.CodeAuthorizationUnavailable, req, err)
		case !validEnvironment(environment):
			return nil, badRequest(ErrApplicationEnvironment)
		}
		use, err := a.options.Catalog.EnvironmentUseCheck(environment)
		if err != nil {
			return nil, badRequest(ErrApplicationEnvironment)
		}
		if !slices.Contains(result, use) {
			result = append(result, use)
		}
	}
	return result, nil
}

// isApplicationWrite reports whether permission is the write of an application.
func isApplicationWrite(permission string) bool {
	return strings.EqualFold(permission, "Applications.Core/applications/write") ||
		strings.EqualFold(permission, "Radius.Core/applications/write")
}

// directReferenceChecks returns the reference checks of a direct PUT or PATCH
// body: those of its top-level properties, as for a deployment's write. For a
// PATCH they cover only the references the patch names; the stored resource's
// other references were checked when they were written. Other methods and
// empty bodies have none.
func directReferenceChecks(catalog *authorization.Catalog, method, target string, body []byte) ([]authorization.Check, error) {
	if (method != http.MethodPut && method != http.MethodPatch) || len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	var actual map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&actual); err != nil {
		return nil, fmt.Errorf("invalid resource body: %w", err)
	}
	// Providers decode members case-insensitively, so every case variant of
	// properties is checked.
	var checks []authorization.Check
	for name, properties := range actual {
		if !model.SameID(name, "properties") {
			continue
		}
		found, err := catalog.ReferenceChecks(method, target, map[string]any{"properties": properties}, authorization.ReferenceOptions{CloudPlanes: cloudPlanes})
		if errors.Is(err, authorization.ErrInvalidReference) {
			return nil, err
		}
		if err != nil {
			return nil, fmt.Errorf("invalid resource reference: %w", err)
		}
		checks = append(checks, found...)
	}
	return checks, nil
}

// directFinalizer ends the direct record of a synchronous direct write once
// the provider has answered it. The operation takes the outcome of the
// provider's final response and the record is closed, so a direct write keeps
// no live authority after it finishes. A response that hands the write to the
// provider's worker (202, or a status header), or an unknown transport
// outcome, changes nothing: the worker's completion closes the record (see
// Store.CompleteOperation), and otherwise the record expires.
func (r *Runtime) directFinalizer(recordID, opID string) callbackFinalizer {
	return func(ctx context.Context, resp *http.Response, err error) {
		status := directOutcome(resp, err)
		if status == "" {
			return
		}
		if ferr := r.options.Store.finishDirect(ctx, recordID, opID, status); ferr != nil {
			ucplog.FromContextOrDiscard(ctx).Error(ferr, "Failed to end a direct write's record; it expires instead",
				"recordId", recordID, "operationId", opID)
		}
	}
}

// directOutcome returns the final state of a direct write's operation from
// the provider's response, or "" when the response does not end it.
func directOutcome(resp *http.Response, err error) model.OperationStatus {
	if errors.Is(err, ErrEnvelopeBindingMismatch) || errors.Is(err, ErrEnvelopeBindingInvalid) {
		return model.OperationFailed
	}
	if err != nil || resp == nil || resp.StatusCode == http.StatusAccepted {
		return ""
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		for _, name := range asyncHeaders {
			if resp.Header.Get(name) != "" {
				return ""
			}
		}
		return model.OperationSucceeded
	}
	return model.OperationFailed
}

// finishDirect ends a synchronous direct write: it gives the operation status
// unless the operation is final or was handed to a worker, then closes the
// direct record. A handed-off operation, queued under a released lease, is
// left to the worker, whose completion closes the record.
func (s *Store) finishDirect(ctx context.Context, recordID, operationID string, status model.OperationStatus) error {
	for range cancelAttempts {
		read, err := s.GetOperation(ctx, recordID, operationID)
		if err != nil {
			return err
		}
		if !read.Record.Approval.Direct {
			return invalid("not a direct execution record")
		}
		op := read.Operation
		if !op.Final() {
			if op.Status == model.OperationQueued && op.Lease != nil {
				return nil
			}
			op.Status = status
			if _, err := s.saveOperation(ctx, read); errors.Is(err, &database.ErrConcurrency{}) {
				continue
			} else if err != nil {
				return err
			}
		}
		return s.closeDirect(ctx, recordID)
	}
	return fmt.Errorf("finish direct operation %s: %w", operationID, &database.ErrConcurrency{})
}

// closeDirect closes an active direct record. A record that has already
// ended is left as it is.
func (s *Store) closeDirect(ctx context.Context, recordID string) error {
	for range cancelAttempts {
		record, etag, err := s.GetRecord(ctx, recordID)
		if err != nil {
			return err
		}
		if !record.Approval.Direct {
			return invalid("not a direct execution record")
		}
		if record.Status != model.RecordActive {
			return nil
		}
		_, err = s.EndRecord(ctx, recordID, etag, model.RecordClosed)
		if errors.Is(err, &database.ErrConcurrency{}) {
			continue
		}
		if errors.Is(err, ErrNotActive) {
			return nil
		}
		return err
	}
	return fmt.Errorf("close direct record %s: %w", recordID, &database.ErrConcurrency{})
}

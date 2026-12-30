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
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// deploymentCandidate reports whether req is a header-less PUT that UCP could
// forward to the deployment engine on a radius plane. Every such request is
// approved or rejected in enforce; none is forwarded unbound. The match is
// deliberately broader than a well-formed deployment route: it folds case and
// checks the decoded path, its escaping and the caller's escaped path, so an
// odd spelling of the route is rejected rather than slipping past approval.
func deploymentCandidate(req *http.Request, escapedPath string) bool {
	if req.Method != http.MethodPut {
		return false
	}
	for _, path := range []string{req.URL.Path, req.URL.EscapedPath(), escapedPath} {
		path = strings.ToLower(path)
		if strings.HasPrefix(path, "/planes/radius/") && strings.Contains(path, "/providers/microsoft.resources/") {
			return true
		}
	}
	return false
}

// compensationTimeout bounds storage work that must finish after the request
// may have been cancelled, such as revoking an approval that could not be
// bound or recording a callback's outcome, so it cannot use the request's
// deadline. Tests shorten it.
var compensationTimeout = 30 * time.Second

// bindDeployment approves a deployment PUT and binds it to the deployment
// engine. Authority.Issue expands the exact body into a root record for the
// verified initiator; UCP then creates the record's operation for the
// deployment itself, assigned to the submitter, and makes it the initiator's
// current approval of the deployment (see Store.claimDeployment), revoking
// the one it replaces. A record whose operation cannot be bound is revoked.
// As for a named callback, escapedPath must be the canonical escaping of
// req's path, because the operation would otherwise bind a spelling the
// caller did not send.
func (r *Runtime) bindDeployment(req *http.Request, escapedPath string) (*model.Operation, error) {
	ctx := req.Context()
	if err := r.Missing(APIIssue); err != nil {
		return nil, err
	}
	if err := r.checkIsolation(ctx); err != nil {
		return nil, err
	}
	// The route is checked before activation, so a malformed request cannot
	// start an enforce epoch.
	route, err := r.deploymentRoute(req, escapedPath)
	if err != nil {
		return nil, err
	}
	if err := r.activate(ctx); err != nil {
		return nil, err
	}
	authority, err := r.authority()
	if err != nil {
		return nil, fmt.Errorf("create execution authority: %w", err)
	}
	issue := req.Clone(ctx)
	issue.Body = io.NopCloser(bytes.NewReader(route.input.Body))
	record, etag, err := authority.issue(ctx, issue)
	if err != nil {
		return nil, err
	}
	op, err := r.bindRoot(ctx, record, etag, route, req.Method, req.URL.Path)
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
		defer cancel()
		if _, rerr := r.options.Store.revoke(cleanup, record.ID); rerr != nil {
			ucplog.FromContextOrDiscard(ctx).Error(rerr, "Failed to revoke an unbound deployment approval", "recordId", record.ID)
		}
		return nil, err
	}
	return op, nil
}

// deploymentRoute is what bindDeployment binds a deployment PUT to.
type deploymentRoute struct {
	input     model.Input
	check     authorization.Check
	component string
}

// deploymentRoute runs the checks bindDeployment makes before issuing: the
// caller's escaping, the routed input, a single catalog check and an owner
// that is the submitter. It writes nothing, so dryRun runs it too. It
// consumes req.Body and restores it with the bytes it read.
func (r *Runtime) deploymentRoute(req *http.Request, escapedPath string) (deploymentRoute, error) {
	method, target := req.Method, req.URL.Path
	if escapedPath != req.URL.EscapedPath() {
		return deploymentRoute{}, deny(v1.CodeOperationInputMismatch, method, target, errors.New("the deployment path is not in canonical escaped form"))
	}
	// InputFromRequest restores req.Body with the bytes it hashed.
	input, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
	if err != nil {
		return deploymentRoute{}, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	checks, err := mapRoute(r.options.Catalog, Route{Method: method, Path: req.URL.EscapedPath()})
	if err != nil || len(checks) != 1 {
		return deploymentRoute{}, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	check := checks[0]
	id, err := resources.ParseResource(check.Target)
	if err != nil {
		return deploymentRoute{}, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	// The deployment engine runs the deployment, so its owner must be the
	// submitter. Any other owner would turn a root approval into an
	// unreviewed grant to that component.
	component, err := r.options.Router.ComponentFor(req.Context(), id.Type())
	if err != nil || !model.ValidComponentName(component) {
		return deploymentRoute{}, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if component != r.options.Submitter {
		return deploymentRoute{}, deny(v1.CodeGrantScopeExceeded, method, target, nil)
	}
	return deploymentRoute{input: input, check: check, component: component}, nil
}

func (r *Runtime) bindRoot(ctx context.Context, record *model.Record, etag string, route deploymentRoute, method, target string) (*model.Operation, error) {
	if _, ok := plannedRoute(r.options.Catalog, record.Approval, route.check); !ok {
		return nil, denyReason(v1.CodeGrantScopeExceeded, ReasonRouteNotPlanned, method, target, nil)
	}
	binding, fields, err := bindInput(strings.ToLower(route.check.Target), route.check.Permission, route.component, route.input)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	op, _, err := r.options.Store.CreateBoundOperation(ctx, record.ID, etag, binding, fields)
	if err != nil {
		code := v1.CodeAuthorizationUnavailable
		if errors.Is(err, ErrNotActive) || errors.Is(err, &database.ErrConcurrency{}) {
			code = v1.CodeExecutionRecordNotActive
		}
		return nil, deny(code, method, target, err)
	}
	if _, err := r.options.Store.claimDeployment(ctx, record, op.Approval); err != nil {
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	return op, nil
}

// previewDeployment observes the approval of a deployment PUT in component
// dryRun. It runs the checks enforce makes before issuing, then, if they
// pass, Authority.Preview, and logs what enforce would decide. It persists
// nothing and leaves req forwardable with its body intact; it never rejects
// the request.
func (r *Runtime) previewDeployment(req *http.Request, escapedPath string) {
	ctx := req.Context()
	log := ucplog.FromContextOrDiscard(ctx)
	if err := r.Missing(APIIssue); err != nil {
		log.Info("Execution approval preview skipped", "target", req.URL.Path, "reason", err.Error())
		return
	}
	body, ok := peekBody(req, model.MaxRoutedBodyBytes)
	if !ok {
		log.Info("Execution approval preview", "method", req.Method, "target", req.URL.Path, "wouldIssue", false,
			"code", v1.CodeOperationInputMismatch, "reason", "request body is unreadable or too large")
		return
	}
	authority, err := r.authority()
	if err != nil {
		log.Info("Execution approval preview skipped", "target", req.URL.Path, "reason", err.Error())
		return
	}
	preview := req.Clone(ctx)
	preview.Body = io.NopCloser(bytes.NewReader(body))
	if _, err := r.deploymentRoute(preview, escapedPath); err != nil {
		log.Info("Execution approval preview", "method", req.Method, "target", req.URL.Path, "wouldIssue", false,
			"code", previewCode(err))
		return
	}
	preview.Body = io.NopCloser(bytes.NewReader(body))
	authority.Preview(ctx, preview)
}

// peekBody reads up to limit bytes of req.Body and restores it so the
// request still forwards every byte, including any it did not read. It
// reports false when the body is larger than limit or a read fails.
func peekBody(req *http.Request, limit int64) ([]byte, bool) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, true
	}
	original := req.Body
	prefix, err := io.ReadAll(io.LimitReader(original, limit+1))
	req.Body = &peekedBody{ReadCloser: original, prefix: bytes.NewReader(prefix), err: err}
	return prefix, err == nil && int64(len(prefix)) <= limit
}

type peekedBody struct {
	io.ReadCloser
	prefix *bytes.Reader
	err    error
}

func (b *peekedBody) Read(p []byte) (int, error) {
	if b.prefix.Len() > 0 {
		return b.prefix.Read(p)
	}
	if b.err != nil {
		err := b.err
		b.err = nil
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

// deploymentApprovalType stores, for each initiator, submitter and
// deployment, the root record that currently approves it.
const deploymentApprovalType = "UCP.Internal/executionDeploymentApprovals"

var deploymentApprovalNamespace = uuid.MustParse("3c7e9a41-5d2b-4e8f-b06a-9f14c2d87e53")

// deploymentApproval names the root record that currently approves one
// initiator's PUTs of one deployment for one submitter.
type deploymentApproval struct {
	Subject    string `json:"subject"`
	Submitter  string `json:"submitter"`
	ResourceID string `json:"resourceId"`
	Action     string `json:"action"`
	RecordID   string `json:"recordId"`
}

// key returns the storage key of a's deployment, which excludes RecordID.
func (a deploymentApproval) key() (string, error) {
	name, err := json.Marshal([]string{a.Subject, a.Submitter, a.ResourceID, a.Action})
	if err != nil {
		return "", err
	}
	return model.RootScope + "/providers/" + deploymentApprovalType + "/" + uuid.NewSHA1(deploymentApprovalNamespace, name).String(), nil
}

// claimDeployment makes keep the current approval of work, keyed by keep's
// initiator and submitter and work's resource and action, and revokes the
// record it replaces. It returns that record's ID, or "" when there was none.
//
// Claims of one deployment serialize on a conditional write of its key, so
// the last claim wins whatever the records' timestamps. The replaced record
// is revoked before the key moves; if that fails, the key still names it, so
// the next claim revokes it again and resumes an interrupted cascade. A record
// that never claimed has no operation an envelope was sent for, so it grants
// nothing and expires.
func (s *Store) claimDeployment(ctx context.Context, keep *model.Record, work model.OperationApproval) (string, error) {
	want := deploymentApproval{Subject: keep.Approval.Subject, Submitter: keep.Approval.Submitter,
		ResourceID: work.ResourceID, Action: work.Action, RecordID: keep.ID}
	key, err := want.key()
	if err != nil {
		return "", err
	}
	for range cancelAttempts {
		previous, option, err := s.readDeploymentApproval(ctx, key, want)
		if err != nil {
			return "", err
		}
		if previous == keep.ID {
			return "", nil
		}
		if previous != "" {
			if _, err := s.revoke(ctx, previous); err != nil {
				return "", err
			}
		}
		_, err = s.save(ctx, key, &want, option)
		if errors.Is(err, &database.ErrConcurrency{}) {
			continue
		}
		if err != nil {
			return "", err
		}
		return previous, nil
	}
	return "", fmt.Errorf("claim deployment approval: %w", &database.ErrConcurrency{})
}

// readDeploymentApproval returns the record ID stored at key and the save
// option that replaces it, or "" and a create-only option when there is none.
// A stored value for another deployment, or with an invalid record ID, is an
// error, so it blocks the claim rather than being overwritten.
func (s *Store) readDeploymentApproval(ctx context.Context, key string, want deploymentApproval) (string, database.SaveOptions, error) {
	obj, err := s.db.Get(ctx, key)
	if errors.Is(err, &database.ErrNotFound{}) {
		return "", database.WithCreateOnly(), nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("read deployment approval: %w", err)
	}
	var current deploymentApproval
	if err := obj.As(&current); err != nil {
		return "", nil, fmt.Errorf("decode deployment approval: %w", err)
	}
	if _, err := model.RecordKey(current.RecordID); err != nil || obj.ETag == "" || current.Subject != want.Subject ||
		current.Submitter != want.Submitter || current.ResourceID != want.ResourceID || current.Action != want.Action {
		return "", nil, invalid("invalid persisted deployment approval")
	}
	return current.RecordID, database.WithETag(obj.ETag), nil
}

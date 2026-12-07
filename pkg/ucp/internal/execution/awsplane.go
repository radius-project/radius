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
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
)

// AWS-plane verbs. An AWS-plane action is the lowercased UCP resource type
// and one verb, such as aws.s3/bucket/write, in the same form as the
// <type>/<verb> actions records hold for Radius resources.
const (
	AWSPlaneRead   = "read"
	AWSPlaneWrite  = "write"
	AWSPlaneDelete = "delete"
)

// AWSPlaneWork is the single unit of AWS-plane work a request or worker
// operation is bound to: the record that approves it, the lowercased UCP
// AWS resource ID and the action (see AWSPlaneAction).
type AWSPlaneWork struct {
	RecordID   string
	ResourceID string
	Action     string
}

type awsPlaneKey struct{}

// withAWSPlaneWork binds work to ctx, replacing any earlier binding. Only
// this package binds, and only after the record approved work.
func withAWSPlaneWork(ctx context.Context, work AWSPlaneWork) context.Context {
	return context.WithValue(ctx, awsPlaneKey{}, work)
}

// BoundAWSPlaneWork returns the AWS-plane work ctx is bound to. It returns
// false when nothing is bound: outside component enforce mode (no records
// exist in Off or DryRun), for a request that names no record, and for a
// worker operation that no named request queued. A caller that needs a
// record, such as a credential broker, decides what an unbound context means;
// the binding itself grants nothing, and the caller re-reads the record
// before it relies on it.
func BoundAWSPlaneWork(ctx context.Context) (AWSPlaneWork, bool) {
	work, ok := ctx.Value(awsPlaneKey{}).(AWSPlaneWork)
	return work, ok
}

// AWSPlaneBinding reads BoundAWSPlaneWork. It lets a consumer depend on an
// interface rather than this package.
type AWSPlaneBinding struct{}

// BoundAWSPlaneWork returns BoundAWSPlaneWork(ctx).
func (AWSPlaneBinding) BoundAWSPlaneWork(ctx context.Context) (AWSPlaneWork, bool) {
	return BoundAWSPlaneWork(ctx)
}

// AWSPlaneAction returns the action for verb on the AWS resource type of id.
func AWSPlaneAction(id resources.ID, verb string) string {
	return strings.ToLower(id.Type()) + "/" + verb
}

// AWSPlaneMiddleware binds AWS-plane resource requests with
// BindAWSPlaneRequest. A nil runtime is off.
func AWSPlaneMiddleware(r *Runtime, pathBase string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			bound, response := r.BindAWSPlaneRequest(req, pathBase)
			if response != nil {
				_ = response.Apply(req.Context(), w, req)
				return
			}
			next.ServeHTTP(w, bound)
		})
	}
}

// AWSPlaneStatusMiddleware removes RecordHeader and AttemptHeader from
// AWS-plane operation status and result requests. They only read UCP's
// database, so there is no AWS work to bind.
func AWSPlaneStatusMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		removeHeader(req.Header, RecordHeader)
		removeHeader(req.Header, AttemptHeader)
		next.ServeHTTP(w, req)
	})
}

// BindAWSPlaneRequest binds an AWS-plane resource request to the record it
// names. It always removes RecordHeader and AttemptHeader, whose lease proof
// is never AWS-plane authority and is never forwarded. A verified submitter
// must anchor mutations to a record (dry-run logs a missing anchor); other
// requests without a record, or outside enforce mode, stay unbound.
//
// In enforce mode the request must name exactly one record and one AWS
// resource alias and action (PUT writes, DELETE deletes, GET reads; a POST
// <collection>/:get without the AWS resource ID header reads the lowercased
// collection by the identifier its body names; a list, or a /:get that names
// an AWS resource ID, is outside every record), named alike by an unescaped
// path and by the ARM request context. The record must plan that pair as a
// route, a PUT or read by identifier must carry the body the record pins, and
// the caller, record and recorded user must approve it. The returned request
// is bound with that work (see BoundAWSPlaneWork). A failure returns 403 for
// work outside the record, 503 when UCP cannot decide and 400 for a malformed
// resource ID header.
func (r *Runtime) BindAWSPlaneRequest(req *http.Request, pathBase string) (*http.Request, rest.Response) {
	records := headerValues(req.Header, RecordHeader)
	removeHeader(req.Header, RecordHeader)
	removeHeader(req.Header, AttemptHeader)
	if len(records) == 0 && r.Mode() != authz.ModeOff && (req.Method == http.MethodPut || req.Method == http.MethodDelete) {
		caller, verified := (ContextIdentities{}).Component(req.Context())
		if verified && caller == r.options.Submitter {
			action := req.Method
			if id, verb, _, err := awsPlaneRequest(req, pathBase); err == nil {
				action = AWSPlaneAction(id, verb)
			}
			err := authz.Apply(req.Context(), r.Mode(), authz.Decision{
				Code: v1.CodeExecutionRecordNotActive, Action: action, Target: req.URL.Path,
			})
			if err != nil {
				return nil, ErrorResponse(req.Context(), err, req.Method, req.URL.Path)
			}
		}
	}
	if len(records) == 0 || r.Mode() != authz.ModeEnforce {
		return req, nil
	}
	work, err := r.bindAWSPlaneRequest(req, records, pathBase)
	if invalid, ok := errors.AsType[*invalidAWSResourceError](err); ok {
		return nil, errorResponse(http.StatusBadRequest, v1.CodeInvalid, invalid.Error(), req.URL.Path)
	}
	if err != nil {
		return nil, ErrorResponse(req.Context(), err, req.Method, req.URL.Path)
	}
	return req.WithContext(withAWSPlaneWork(req.Context(), work)), nil
}

func (r *Runtime) bindAWSPlaneRequest(req *http.Request, records []string, pathBase string) (AWSPlaneWork, error) {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	if err := r.awsPlaneReady(ctx); err != nil {
		return AWSPlaneWork{}, err
	}
	if len(records) != 1 {
		return AWSPlaneWork{}, deny(v1.CodeExecutionRecordNotActive, method, target, errors.New("the request must name exactly one execution record"))
	}
	recordID := records[0]
	if err := checkRecordID(recordID, method, target); err != nil {
		return AWSPlaneWork{}, err
	}
	if req.URL.RawPath != "" && req.URL.RawPath != req.URL.Path {
		// The router splits the escaped path, which may name another handler than the path read here.
		return AWSPlaneWork{}, deny(v1.CodeGrantScopeExceeded, method, target, errors.New("the request path is escaped"))
	}
	id, verb, lookup, err := awsPlaneRequest(req, pathBase)
	if err != nil {
		return AWSPlaneWork{}, err
	}
	work := AWSPlaneWork{RecordID: recordID, ResourceID: strings.ToLower(id.String()), Action: AWSPlaneAction(id, verb)}
	contextID := work.ResourceID
	if lookup {
		// The request context of a POST names its collection and action.
		contextID += awsLookupSuffix
	}
	if strings.ToLower(v1.ARMRequestContextFromContext(ctx).ResourceID.String()) != contextID {
		// The controller acts on the request context's ID, which a Referer equal under case folding may set to
		// another stored resource than the path names.
		return AWSPlaneWork{}, deny(v1.CodeGrantScopeExceeded, method, target, errors.New("the request context names another resource"))
	}
	if err := r.checkAWSPlane(ctx, work, id, method, target, req); err != nil {
		return AWSPlaneWork{}, err
	}
	return work, nil
}

// invalidAWSResourceError is a malformed AWS resource ID header.
type invalidAWSResourceError struct{ message string }

func (e *invalidAWSResourceError) Error() string { return e.message }

// awsPlaneRequest returns the AWS resource and verb of req, and whether req
// is a read by identifier, whose resource is the collection it reads from. A
// request that does not name exactly one AWS resource or collection read,
// such as a list, is outside every record.
func awsPlaneRequest(req *http.Request, pathBase string) (resources.ID, string, bool, error) {
	method, target := req.Method, req.URL.Path
	outside := func(cause error) (resources.ID, string, bool, error) {
		return resources.ID{}, "", false, deny(v1.CodeGrantScopeExceeded, method, target, cause)
	}
	path := strings.TrimPrefix(req.URL.Path, pathBase)
	switch method {
	case http.MethodPut, http.MethodDelete, http.MethodGet:
		id, err := resources.Parse(path)
		if err != nil || !resources_aws.IsAWSResource(id) {
			return outside(fmt.Errorf("the request does not name one AWS resource"))
		}
		return id, awsVerbs[method], false, nil
	case http.MethodPost:
		collectionPath, ok := strings.CutSuffix(path, "/:get")
		if !ok {
			return outside(fmt.Errorf("the AWS action is not bound to one resource"))
		}
		collection, err := resources.Parse(collectionPath)
		if err != nil || !collection.IsResourceCollection() {
			return outside(fmt.Errorf("the request does not name an AWS resource type"))
		}
		values := req.Header.Values(sdkclients.AWSResourceIDHeader)
		if len(values) == 0 {
			// A read by the name or identifier properties its body holds. The
			// record pins that body, so the read is the planned one.
			if _, err := cloudPair(Route{Method: method, Path: path}); err != nil {
				return outside(err)
			}
			return collection, AWSPlaneRead, true, nil
		}
		if values[0] == "" {
			return outside(fmt.Errorf("the %s header is empty", sdkclients.AWSResourceIDHeader))
		}
		id, err := resources.ParseResource(values[0])
		if len(values) > 1 || err != nil || !resources_aws.IsAWSResource(id) ||
			!model.SameID(id.RootScope(), collection.RootScope()) || !model.SameID(id.Type(), collection.Type()) {
			return resources.ID{}, "", false, &invalidAWSResourceError{message: fmt.Sprintf("The %s header must be one ID of an AWS resource of type %s in %s.",
				sdkclients.AWSResourceIDHeader, collection.Type(), collection.RootScope())}
		}
		// The header's name is AWS's identifier, not an alias: an alias of the same name may manage another AWS
		// resource, and the target's case, which the identifier may keep, is lost. A record approves aliases only.
		return outside(fmt.Errorf("a read by AWS identifier is not bound to a record"))
	}
	return outside(fmt.Errorf("the method is not an AWS resource action"))
}

// BindAWSPlaneWork binds a worker operation to work, the record, resource
// and action that the request which queued it was bound to. It returns ctx
// unbound outside enforce mode. In enforce mode the record must still be
// active and approve work; the caller and user checks are not repeated,
// because the operation continues work the record approved for its request.
// A returned error fails the operation; use AWSPlaneFailure to tell an
// outage, which should be retried, from a denial.
func (r *Runtime) BindAWSPlaneWork(ctx context.Context, work AWSPlaneWork) (context.Context, error) {
	if r.Mode() != authz.ModeEnforce {
		return ctx, nil
	}
	if err := r.awsPlaneReady(ctx); err != nil {
		return nil, err
	}
	method, target := work.Action, work.ResourceID
	if err := checkRecordID(work.RecordID, method, target); err != nil {
		return nil, err
	}
	id, err := resources.ParseResource(work.ResourceID)
	if err != nil || !resources_aws.IsAWSResource(id) || work.ResourceID != strings.ToLower(id.String()) ||
		!model.SameID(work.Action, AWSPlaneAction(id, AWSPlaneWrite)) &&
			!model.SameID(work.Action, AWSPlaneAction(id, AWSPlaneDelete)) {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, errors.New("the operation is not one AWS resource write or delete"))
	}
	if err := r.checkAWSPlane(ctx, work, id, method, target, nil); err != nil {
		return nil, err
	}
	return withAWSPlaneWork(ctx, work), nil
}

// AWSPlaneFailure returns the error details of a BindAWSPlaneWork error, and
// whether it is an outage the worker should retry rather than a denial.
func AWSPlaneFailure(ctx context.Context, err error, work AWSPlaneWork) (v1.ErrorDetails, bool) {
	details := v1.ErrorDetails{Code: v1.CodeAuthorizationUnavailable, Message: err.Error(), Target: work.ResourceID}
	response, ok := ErrorResponse(ctx, err, work.Action, work.ResourceID).(*authz.DeniedResponse)
	if !ok {
		return details, true
	}
	if response.Body.Error != nil {
		details = *response.Body.Error
	}
	return details, response.StatusCode == http.StatusServiceUnavailable
}

// awsPlaneReady fails when the AWS plane's adapters are missing or the
// runtime cannot activate enforcement.
func (r *Runtime) awsPlaneReady(ctx context.Context) error {
	if err := r.Missing(APIAWSPlane); err != nil {
		return err
	}
	return r.activate(ctx)
}

// checkRecordID requires recordID to be a canonical lowercase UUID.
func checkRecordID(recordID, method, target string) error {
	if _, err := uuid.Parse(recordID); err != nil || strings.ToLower(recordID) != recordID {
		return deny(v1.CodeExecutionRecordNotActive, method, target, errors.New("the record ID is not a canonical UUID"))
	}
	return nil
}

// checkAWSPlane checks that the record approves work now. For a request, the
// verified caller must be the record's submitter, a PUT must match its pinned
// body, and the recorded user must pass the optional credential-use check.
// The record is read again last, so a change during these checks is seen.
func (r *Runtime) checkAWSPlane(ctx context.Context, work AWSPlaneWork, id resources.ID, method, target string, req *http.Request) error {
	var component string
	if req != nil {
		var verified bool
		component, verified = ContextIdentities{}.Component(ctx)
		if !verified || !model.ValidComponentName(component) {
			return deny(v1.CodeInvalidAuthenticationInfo, method, target, nil)
		}
	}
	approval, err := r.approveAWSPlane(ctx, work, method, target, component)
	if err != nil {
		return err
	}
	if req != nil {
		if method == http.MethodPut || method == http.MethodPost {
			// A read by identifier is pinned at its POST route, like a PUT at
			// its resource, and must carry that body.
			path := id.String()
			if method == http.MethodPost {
				path += awsLookupSuffix
				if !slices.ContainsFunc(approval.Bodies, func(b model.ApprovedBody) bool {
					return b.Method == method && model.SameID(b.Target, path)
				}) {
					return deny(v1.CodeGrantScopeExceeded, method, target, fmt.Errorf("%w: the record pins no body for the read", ErrUnplannedBody))
				}
			}
			body, err := readBody(req)
			if err != nil {
				return deny(v1.CodeGrantScopeExceeded, method, target, err)
			}
			if err := checkApprovedBody(approval.Bodies, method, path, body); err != nil {
				return deny(v1.CodeGrantScopeExceeded, method, target, fmt.Errorf("%w: %w", ErrUnplannedBody, err))
			}
		}
		principal, err := decodeSubject(approval.Subject)
		if err != nil {
			return deny(v1.CodeInvalidAuthenticationInfo, method, target, err)
		}
		checks, err := awsPlaneUserChecks(r.options.Catalog, id)
		if err != nil {
			return deny(v1.CodeGrantScopeExceeded, method, target, err)
		}
		if _, err := CheckUser(ctx, r.options.Policy, func() (authorization.Identity, error) {
			return resolveSubject(ctx, r.options.Subjects, principal, approval.Subject, method, target)
		}, checks, method, target); err != nil {
			return err
		}
	}
	latest, err := r.approveAWSPlane(ctx, work, method, target, component)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(latest, approval) {
		return deny(v1.CodeGrantScopeExceeded, method, target, errors.New("the record changed during the check"))
	}
	return nil
}

// approveAWSPlane returns the approval of work's record when the record is
// active, has active ancestors and an unchanged source, and approves
// exactly work. A non-empty submitter must be the record's.
func (r *Runtime) approveAWSPlane(ctx context.Context, work AWSPlaneWork, method, target, submitter string) (model.Approval, error) {
	o := r.options
	record, _, err := o.Store.GetRecord(ctx, work.RecordID)
	if err != nil {
		return model.Approval{}, deny(recordReadCode(err), method, target, err)
	}
	if record == nil {
		return model.Approval{}, deny(v1.CodeAuthorizationUnavailable, method, target, nil)
	}
	if !record.Active(o.Now()) {
		return model.Approval{}, deny(v1.CodeExecutionRecordNotActive, method, target, nil)
	}
	approval := record.Approval
	if submitter != "" && submitter != approval.Submitter {
		return model.Approval{}, deny(v1.CodeAuthorizationFailed, method, target, nil)
	}
	if len(approval.Bounds) == 0 {
		return model.Approval{}, deny(v1.CodeGrantScopeExceeded, method, target, nil)
	}
	if _, err := model.CheckAncestors(ctx, o.Store, record, o.Now()); err != nil {
		return model.Approval{}, deny(model.AncestorDenialCode(err), method, target, err)
	}
	if err := checkSource(ctx, nil, approval, method, target); err != nil {
		return model.Approval{}, err
	}
	err = model.CheckWorkScope(ctx, o.Store, approval, work.Action, work.ResourceID)
	switch {
	case errors.Is(err, model.ErrOutsideBounds):
		return model.Approval{}, deny(v1.CodeGrantScopeExceeded, method, target, err)
	case err != nil:
		return model.Approval{}, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	case !approvesExactly(approval, work):
		return model.Approval{}, deny(v1.CodeGrantScopeExceeded, method, target, errors.New("the record does not plan the work as a request"))
	}
	return approval, nil
}

// approvesExactly reports whether approval plans the pair work names as a
// request, by lowercase identity: the pair must be a route as well as a
// bound, since other bounds are semantic checks that authorize no request.
func approvesExactly(approval model.Approval, work AWSPlaneWork) bool {
	pair := func(b model.ActionTarget) bool {
		return strings.ToLower(b.Target) == work.ResourceID && strings.ToLower(b.Action) == work.Action
	}
	for _, route := range approval.Routes {
		if pair(route) && slices.Contains(approval.Bounds, route) {
			return true
		}
	}
	return false
}

// awsPlaneUserChecks returns the checks the recorded user must pass to have
// UCP call AWS with the plane's credential, as for a direct request.
func awsPlaneUserChecks(catalog *authorization.Catalog, id resources.ID) ([]authorization.Check, error) {
	mapping, err := catalog.MapRequest(http.MethodGet, id.RootScope()+"/providers/"+id.Type())
	if err != nil {
		return nil, err
	}
	if mapping.Kind != authorization.ResourceRequest || len(mapping.Checks) == 0 {
		return nil, errors.New("the AWS resource type maps to no credential check")
	}
	return mapping.Checks, nil
}

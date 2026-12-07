package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// RecordHeader names the execution record a submitter's proxied callback
	// runs under. UCP removes it before forwarding in every non-off mode.
	RecordHeader = "X-Radius-Execution-Record"

	// CodeExecutionEnforcementRequired is returned by every execution API
	// outside component-authorization enforce mode.
	CodeExecutionEnforcementRequired = "ExecutionEnforcementRequired"

	// CodeExecutionAdapterUnavailable is returned when an API's required
	// adapter is not configured.
	CodeExecutionAdapterUnavailable = "ExecutionAdapterUnavailable"

	// CodeExecutionModeFenced is returned in enforce mode while a non-enforce
	// latch is set and the operator has not confirmed its token.
	CodeExecutionModeFenced = "ExecutionModeFenced"
)

// Adapter names reported by MissingAdaptersError and Runtime.Status.
const (
	AdapterStore        = "store"
	AdapterCatalog      = "catalog"
	AdapterWork         = "work"
	AdapterWorkCallback = "workCallback"
	AdapterWorkNested   = "workNested"
	AdapterSubmitter    = "submitter"
	AdapterRouter       = "router"
	AdapterDependencies = "dependencies"
)

// API names reported by MissingAdaptersError and Runtime.Status.
const (
	APIIssue       = "issue"
	APIIssueNested = "issueNested"
	APICallback    = "callback"
	APIChildren    = "children"
	APILeases      = "leases"
)

var (
	// ErrAdapterUnavailable matches a MissingAdaptersError. It is distinct
	// from ErrEnforcementDisabled: the mode allows the API but UCP lacks a
	// dependency it needs, so the request fails closed.
	ErrAdapterUnavailable = errors.New("execution adapter is not configured")

	// ErrEnforcementRequired means an execution API was called while
	// component authorization is not in enforce mode.
	ErrEnforcementRequired = errors.New("execution APIs require component authorization enforce mode")

	// ErrIsolationUnavailable means provider-write isolation is not verified.
	ErrIsolationUnavailable = errors.New("execution isolation readiness is unavailable")
)

// MissingAdaptersError names the adapters API needs but does not have.
type MissingAdaptersError struct {
	API     string
	Missing []string
}

// Error implements error.
func (e *MissingAdaptersError) Error() string {
	return fmt.Sprintf("execution %s API is missing required adapters: %s", e.API, strings.Join(e.Missing, ", "))
}

// Is matches ErrAdapterUnavailable.
func (e *MissingAdaptersError) Is(target error) bool { return target == ErrAdapterUnavailable }

// requirements lists the adapters each API needs. Component authorization
// alone gates the APIs. The user-policy subject resolver and policy are an
// optional overlay read by CheckUser on each request, not adapters: when the
// overlay is on and either is unavailable, the request fails with 503
// AuthorizationUnavailable.
var requirements = map[string][]string{
	APIIssue:       {AdapterStore, AdapterCatalog, AdapterWork, AdapterSubmitter, AdapterRouter},
	APIIssueNested: {AdapterStore, AdapterCatalog, AdapterWork, AdapterWorkNested, AdapterSubmitter},
	APICallback:    {AdapterStore, AdapterCatalog, AdapterWorkCallback, AdapterSubmitter, AdapterRouter},
	APIChildren:    {AdapterStore, AdapterCatalog, AdapterWorkCallback, AdapterRouter, AdapterDependencies},
	APILeases:      {AdapterStore},
}

// RuntimeOptions are the UCP-owned dependencies of the execution APIs. Any
// field may be unset; an API whose dependencies are unset fails closed with a
// MissingAdaptersError. Caller identity is always read from verified request
// context and cannot be configured.
type RuntimeOptions struct {
	ComponentMode authz.Mode
	// IsolationReadiness must verify live provider-write isolation. An absent
	// or failing check keeps execution unavailable, including epoch reuse.
	IsolationReadiness func(context.Context) error
	Store              *Store
	Catalog            *authorization.Catalog
	Work               WorkResolver
	// Subjects and Policy are the optional user-policy overlay. A nil Policy
	// means user authorization is not configured, and no user check runs.
	Subjects     SubjectResolver
	Policy       PolicyEvaluator
	Router       ComponentRouter
	Dependencies DependencyResolver
	// Submitter is the component that submits root records, such as
	// bicep-de.<namespace>.svc.
	Submitter     string
	Now           func() time.Time
	LeaseDuration time.Duration
}

// Runtime serves the execution APIs in UCP.
type Runtime struct{ options RuntimeOptions }

// NewRuntime returns a Runtime. It does not fail on missing adapters; each
// API reports them when called.
func NewRuntime(options RuntimeOptions) *Runtime {
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.LeaseDuration <= 0 {
		options.LeaseDuration = DefaultLeaseDuration
	}
	return &Runtime{options: options}
}

// Mode returns the component authorization mode. A nil Runtime is off.
func (r *Runtime) Mode() authz.Mode {
	if r == nil {
		return authz.ModeOff
	}
	return r.options.ComponentMode
}

func (r *Runtime) present(adapter string) bool {
	o := r.options
	switch adapter {
	case AdapterStore:
		return o.Store != nil
	case AdapterCatalog:
		return o.Catalog != nil
	case AdapterWork:
		return o.Work != nil
	case AdapterWorkCallback, AdapterWorkNested:
		// An expand-only resolver, such as PreflightResolver, cannot resolve
		// callbacks or prove that a nested deployment is a subset of its
		// parent's approved expansion, so the callback, children and nested
		// issuance APIs stay fail-closed.
		expandOnly, ok := o.Work.(interface{ ExpandOnly() bool })
		return o.Work != nil && !(ok && expandOnly.ExpandOnly())
	case AdapterSubmitter:
		return model.ValidComponentName(o.Submitter)
	case AdapterRouter:
		return o.Router != nil
	case AdapterDependencies:
		return o.Dependencies != nil
	}
	return false
}

// Missing returns a MissingAdaptersError if api lacks a required adapter. A
// nil Runtime is missing everything.
func (r *Runtime) Missing(api string) error {
	required, ok := requirements[api]
	if !ok {
		return fmt.Errorf("unknown execution API %q", api)
	}
	var missing []string
	for _, adapter := range required {
		if r == nil || !r.present(adapter) {
			missing = append(missing, adapter)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return &MissingAdaptersError{API: api, Missing: missing}
}

// Status is the read-only adapter status of every execution API.
type Status struct {
	Mode    authz.Mode          `json:"mode"`
	Missing map[string][]string `json:"missing"`
}

// Status lists the missing adapters of each API. It has no side effects.
func (r *Runtime) Status() Status {
	status := Status{Mode: r.Mode(), Missing: map[string][]string{}}
	for api := range requirements {
		var missing *MissingAdaptersError
		if errors.As(r.Missing(api), &missing) {
			status.Missing[api] = missing.Missing
		} else {
			status.Missing[api] = []string{}
		}
	}
	return status
}

func (r *Runtime) authority() (*Authority, error) {
	return NewAuthority(AuthorityOptions{
		Store: r.options.Store, Catalog: r.options.Catalog, Identities: ContextIdentities{},
		Subjects: r.options.Subjects, Work: r.options.Work, Policy: r.options.Policy,
		Submitter: r.options.Submitter, Now: r.options.Now,
		ComponentMode: r.options.ComponentMode,
	})
}

func (r *Runtime) provider() (*ProviderAuthority, error) {
	return NewProviderAuthority(ProviderAuthorityOptions{
		Store: r.options.Store, Catalog: r.options.Catalog, Identity: model.ContextIdentity{},
		Router: r.options.Router, Dependencies: r.options.Dependencies, Subjects: r.options.Subjects,
		Work: r.options.Work, Policy: r.options.Policy, Now: r.options.Now,
		ComponentMode: r.options.ComponentMode,
	})
}

func (r *Runtime) leases() (*WorkerLeaseAPI, error) {
	return NewWorkerLeaseAPI(r.options.Store, model.ContextIdentity{}, r.options.LeaseDuration)
}

// BindProxyRequest prepares a request UCP is about to proxy to a resource
// provider. It always removes RecordHeader. In enforce mode a request that
// names a record must pass Authority.CheckCallback; UCP then creates an
// operation for the request's input under that record. A header-less PUT that
// can reach the deployment engine on a radius plane is approved with
// Authority.Issue instead, and UCP creates the root operation for the
// deployment (see bindDeployment). Either is bound as WithRoutedOperation
// binds it, with its path, so the envelope transport attaches the envelope,
// including under a downstream path base. Any failure returns a
// response and req must not be forwarded. In dryRun a deployment PUT is
// previewed and forwarded unbound; any other request, and every request
// outside enforce and dryRun, is returned unbound.
// Verified submitter mutations without a record header are denied before
// root or callback dispatch in enforce, and reported in dryRun.
//
// req must be the outgoing request, with UCP's path base already removed.
// escapedPath is the caller's escaped path with the same base removed. A named
// callback or deployment whose escaped path differs from the canonical
// escaping of req's path is denied, because the operation would bind a
// spelling the caller did not send.
func (r *Runtime) BindProxyRequest(req *http.Request, escapedPath string) (*http.Request, rest.Response) {
	recordID := req.Header.Get(RecordHeader)
	named := len(req.Header.Values(RecordHeader)) > 0
	req.Header.Del(RecordHeader)
	if !named && req.Method != http.MethodGet && req.Method != http.MethodHead {
		caller, verified := (model.ContextIdentity{}).VerifiedComponent(req.Context())
		if verified && caller == r.options.Submitter {
			err := authz.Apply(req.Context(), r.Mode(), authz.Decision{
				Code: v1.CodeExecutionRecordNotActive, Action: req.Method, Target: req.URL.Path,
			})
			if err != nil {
				return nil, ErrorResponse(req.Context(), err, req.Method, req.URL.Path)
			}
		}
	}
	mode := r.Mode()
	if mode == authz.ModeDryRun && !named && deploymentCandidate(req, escapedPath) {
		r.previewDeployment(req, escapedPath)
		return req, nil
	}
	if mode != authz.ModeEnforce {
		return req, nil
	}
	var op *model.Operation
	var err error
	switch {
	case named:
		op, err = r.bindCallback(req, recordID, escapedPath)
	case deploymentCandidate(req, escapedPath):
		op, err = r.bindDeployment(req, escapedPath)
	default:
		return req, nil
	}
	if err != nil {
		var invalid *invalidRequestError
		if errors.As(err, &invalid) {
			return nil, rest.NewBadRequestResponse(invalid.Error())
		}
		return nil, ErrorResponse(req.Context(), err, req.Method, req.URL.Path)
	}
	return withRoutedPath(req, op), nil
}

func (r *Runtime) bindCallback(req *http.Request, recordID, escapedPath string) (*model.Operation, error) {
	ctx := req.Context()
	if err := r.Missing(APICallback); err != nil {
		return nil, err
	}
	method, target := req.Method, req.URL.Path
	if _, err := uuid.Parse(recordID); err != nil || strings.ToLower(recordID) != recordID {
		return nil, deny(v1.CodeExecutionRecordNotActive, method, target, err)
	}
	if escapedPath != req.URL.EscapedPath() {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, errors.New("the callback path is not in canonical escaped form"))
	}
	// InputFromRequest restores req.Body with the bytes it hashed.
	input, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	if err := r.activate(ctx); err != nil {
		return nil, err
	}
	authority, err := r.authority()
	if err != nil {
		return nil, fmt.Errorf("create execution authority: %w", err)
	}
	check := req.Clone(ctx)
	check.Body = io.NopCloser(bytes.NewReader(input.Body))
	if err := authority.CheckCallback(ctx, recordID, check); err != nil {
		return nil, err
	}
	record, etag, err := r.options.Store.GetRecord(ctx, recordID)
	if err != nil {
		return nil, deny(recordReadCode(err), method, target, err)
	}
	if record == nil || !record.Active(r.options.Now()) {
		return nil, deny(v1.CodeExecutionRecordNotActive, method, target, nil)
	}
	checks, err := mapRoute(r.options.Catalog, Route{Method: method, Path: req.URL.EscapedPath()})
	if err != nil || len(checks) != 1 {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	id, err := resources.ParseResource(checks[0].Target)
	if err != nil {
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	component, err := r.options.Router.ComponentFor(ctx, id.Type())
	if err != nil || !model.ValidComponentName(component) || component == record.Approval.Submitter {
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	binding, err := model.BindInput(strings.ToLower(checks[0].Target), checks[0].Permission, component, input)
	if err != nil {
		return nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	op, _, err := r.options.Store.CreateOperation(ctx, recordID, etag, binding)
	if err != nil {
		code := v1.CodeAuthorizationUnavailable
		if errors.Is(err, model.ErrOutsideBounds) {
			code = v1.CodeGrantScopeExceeded
		} else if errors.Is(err, ErrNotActive) || errors.Is(err, &database.ErrConcurrency{}) {
			code = v1.CodeExecutionRecordNotActive
		}
		return nil, deny(code, method, target, err)
	}
	return op, nil
}

// activate starts or reuses the enforce epoch of the mode fence. It fails
// while an unconfirmed non-enforce latch is set and when the fence cannot be
// read or written, so no API serves under an epoch a non-enforce publication
// ended. Live isolation readiness is required even when reusing an epoch.
func (r *Runtime) activate(ctx context.Context) error {
	if err := r.checkIsolation(ctx); err != nil {
		return err
	}
	if _, err := r.options.Store.ActivateEnforce(ctx); err != nil {
		return fmt.Errorf("activate execution enforce epoch: %w", err)
	}
	return nil
}

func (r *Runtime) checkIsolation(ctx context.Context) error {
	if r.options.IsolationReadiness == nil {
		return ErrIsolationUnavailable
	}
	if err := r.options.IsolationReadiness(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrIsolationUnavailable, err)
	}
	return nil
}

// leaseCodes maps worker lease errors to public denial codes.
var leaseCodes = []struct {
	err  error
	code string
}{
	{ErrUnauthenticated, v1.CodeInvalidAuthenticationInfo},
	{ErrNotAssigned, v1.CodeOperationNotAssigned},
	{ErrInputMismatch, v1.CodeOperationInputMismatch},
	{ErrQueueWaitExceeded, v1.CodeQueueWaitLimitExceeded},
	{ErrNotActive, v1.CodeExecutionRecordNotActive},
	{ErrOperationCancelled, v1.CodeConflict},
	{ErrOperationFinal, v1.CodeConflict},
	{ErrLeaseHeld, v1.CodeConflict},
	{ErrNotLeaseHolder, v1.CodeConflict},
	{ErrLeaseExpired, v1.CodeConflict},
	{ErrOperationChanged, v1.CodeConflict},
	{model.ErrOutsideBounds, v1.CodeGrantScopeExceeded},
}

// ErrorResponse converts an execution API error to an ARM error response.
// Errors without a public mapping are logged and returned as
// AuthorizationUnavailable, so internal details are not exposed.
func ErrorResponse(ctx context.Context, err error, method, target string) rest.Response {
	if errors.Is(err, ErrIsolationUnavailable) {
		ucplog.FromContextOrDiscard(ctx).Error(err, "Execution isolation is unavailable")
		return errorResponse(http.StatusServiceUnavailable, v1.CodeAuthorizationUnavailable, ErrIsolationUnavailable.Error(), target)
	}
	if invalid, ok := errors.AsType[*invalidRequestError](err); ok {
		return rest.NewBadRequestResponse(invalid.Error())
	}
	var denied *authz.DeniedError
	if errors.As(err, &denied) {
		if response, rerr := denied.Response(); rerr == nil {
			return response
		}
	}
	switch {
	case errors.Is(err, ErrAdapterUnavailable):
		ucplog.FromContextOrDiscard(ctx).Info("Execution API adapter unavailable", "reason", err.Error())
		return errorResponse(http.StatusServiceUnavailable, CodeExecutionAdapterUnavailable, err.Error(), target)
	case errors.Is(err, ErrEnforcementRequired), errors.Is(err, ErrEnforcementDisabled):
		return errorResponse(http.StatusServiceUnavailable, CodeExecutionEnforcementRequired, ErrEnforcementRequired.Error(), target)
	case errors.Is(err, model.ErrNonEnforceActive):
		ucplog.FromContextOrDiscard(ctx).Info("Execution API refused until the operator confirms the non-enforce latch", "reason", err.Error())
		return errorResponse(http.StatusServiceUnavailable, CodeExecutionModeFenced, model.ErrNonEnforceActive.Error(), target)
	}
	for _, mapping := range leaseCodes {
		if errors.Is(err, mapping.err) {
			if mapping.code == v1.CodeConflict {
				return errorResponse(http.StatusConflict, v1.CodeConflict, mapping.err.Error(), target)
			}
			response, _ := (&authz.DeniedError{Code: mapping.code, Action: method, Target: target}).Response()
			return response
		}
	}
	if errors.Is(err, &database.ErrNotFound{}) {
		response, _ := (&authz.DeniedError{Code: v1.CodeExecutionRecordNotActive, Action: method, Target: target}).Response()
		return response
	}
	ucplog.FromContextOrDiscard(ctx).Error(err, "Execution API failed")
	response, _ := (&authz.DeniedError{Code: v1.CodeAuthorizationUnavailable, Action: method, Target: target}).Response()
	return response
}

func errorResponse(status int, code, message, target string) rest.Response {
	return &authz.DeniedResponse{StatusCode: status, Body: v1.ErrorResponse{Error: &v1.ErrorDetails{Code: code, Message: message, Target: target}}}
}

package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/radius-project/radius/pkg/upgrade/hashmigration"
)

const (
	// RecordHeader optionally names the execution record of a submitter's
	// proxied callback. When present it must equal the record of the
	// callback's envelope. UCP removes it before forwarding in every mode.
	RecordHeader = "X-Radius-Execution-Record"

	// AttemptHeader carries the lease attempt under which a component makes a
	// callback. See model.AttemptHeader. Header logs redact its proof through
	// ucplog.HeaderLogValue.
	AttemptHeader = model.AttemptHeader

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
	// APIAWSPlane binds AWS-plane requests and worker operations to records.
	APIAWSPlane = "awsPlane"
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
	APIAWSPlane:    {AdapterStore, AdapterCatalog},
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
	// Environments reads the cloud scope an existing environment declares.
	// When it is unset, work with a cloud route outside a scope its own
	// expansion declares fails closed.
	Environments EnvironmentScopes
	// DefaultKubernetesNamespace is the deployment target's default
	// namespace (see AuthorityOptions).
	DefaultKubernetesNamespace string
	// Submitter is the component that submits root records, such as
	// bicep-de.<namespace>.svc.
	Submitter string
	// Controller enables controller source records (see Authority.IssueSource)
	// and binding a controller's deployment PUT to one with RecordHeader (see
	// bindSourceRecord). When nil, a request carrying a controller's record
	// header is denied.
	Controller    *ControllerSources
	Now           func() time.Time
	LeaseDuration time.Duration
	// SlotKey is the per-installation key of the evidence of runtime slots
	// that read secret outputs; see slotMAC. Without a key of at least
	// MinSlotKeyBytes, every such slot is denied; other slots are unaffected.
	SlotKey []byte
	// ReleaseGate is closed while a UCP pod of another release runs. Provider
	// requests (see bindProviderRequest) wait for it: their records carry
	// model.Approval.ProviderRequest, which an earlier UCP does not know, so it
	// would derive the wrong broker identity for them and reject their bounds.
	// Nil leaves provider requests ungated, as outside a Kubernetes cluster.
	ReleaseGate hashmigration.Gate
	// Coverage records the work successful dryRun previews approved, so dryRun
	// reports only requests enforce would reject. The controller host shares
	// it; nil gives the runtime its own.
	Coverage *PreviewCoverage
}

// Runtime serves the execution APIs in UCP.
type Runtime struct {
	options RuntimeOptions
	// pending holds callback outcomes not saved yet.
	pending *pendingOutcomes
}

// NewRuntime returns a Runtime. It does not fail on missing adapters; each
// API reports them when called.
func NewRuntime(options RuntimeOptions) *Runtime {
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.LeaseDuration <= 0 {
		options.LeaseDuration = DefaultLeaseDuration
	}
	if options.Coverage == nil {
		options.Coverage = NewPreviewCoverage(options.Now)
	}
	return &Runtime{options: options, pending: &pendingOutcomes{interval: pendingRetryInterval}}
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
	case AdapterWorkCallback:
		return o.Work != nil
	case AdapterWorkNested:
		// A resolver that expands only complete deployments, such as
		// PreflightResolver, cannot prove that a nested record for its
		// parent's own work is a subset of the parent's approved expansion,
		// so the nested issuance API stays fail-closed.
		rootOnly, ok := o.Work.(interface{ RootExpansionOnly() bool })
		return o.Work != nil && !(ok && rootOnly.RootExpansionOnly())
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
	return r.missing(api, required)
}

// missing reports, as API api, the adapters in required that r lacks.
func (r *Runtime) missing(api string, required []string) error {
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

// CoversPreview reports, in dryRun only, whether a verified component's
// request without an execution record is work a successful dryRun preview
// approved (see PreviewCoverage). escapedPath is req's escaped path without
// UCP's path base. It runs before UCP's router, so the path is first
// normalized as the router would. It is false in every other mode.
func (r *Runtime) CoversPreview(component string, req *http.Request, escapedPath string) bool {
	if r.Mode() != authz.ModeDryRun || r.options.Controller == nil || component != "controller" {
		return false
	}
	// Previewed paths carry no escapes; an escaped request is never covered.
	if path, err := url.PathUnescape(escapedPath); err != nil || path != escapedPath {
		return false
	}
	path := middleware.NormalizeRoutingPath(escapedPath)
	return r.coversController(req, path, path)
}

func (r *Runtime) authority() (*Authority, error) {
	return NewAuthority(r.authorityOptions())
}

func (r *Runtime) authorityOptions() AuthorityOptions {
	return AuthorityOptions{
		Store: r.options.Store, Catalog: r.options.Catalog, Identities: ContextIdentities{},
		Subjects: r.options.Subjects, Work: r.options.Work, Policy: r.options.Policy,
		Submitter: r.options.Submitter, Controller: r.options.Controller, Now: r.options.Now,
		ComponentMode: r.options.ComponentMode, Environments: r.options.Environments,
		SlotKey: r.options.SlotKey, DefaultKubernetesNamespace: r.options.DefaultKubernetesNamespace,
	}
}

func (r *Runtime) provider() (*ProviderAuthority, error) {
	return NewProviderAuthority(ProviderAuthorityOptions{
		Store: r.options.Store, Catalog: r.options.Catalog, Identity: model.ContextIdentity{},
		Router: r.options.Router, Dependencies: r.options.Dependencies, Subjects: r.options.Subjects,
		Work: r.options.Work, Policy: r.options.Policy, Now: r.options.Now,
		ComponentMode: r.options.ComponentMode, SlotKey: r.options.SlotKey,
		Controller: r.options.Controller, Submitter: r.options.Submitter,
	})
}

func (r *Runtime) leases() (*WorkerLeaseAPI, error) {
	return NewWorkerLeaseAPI(r.options.Store, model.ContextIdentity{}, r.options.LeaseDuration)
}

// BindProxyRequest prepares a request UCP is about to proxy to a resource
// provider. It always removes RecordHeader, AttemptHeader and any inbound
// envelope header. A request carrying any of them is a submitter's callback:
// in enforce mode it must carry exactly one envelope naming a root operation
// of its record, exactly one AttemptHeader and at most one RecordHeader equal
// to the envelope's record, and pass Authority.CheckCallback; UCP then creates
// an operation for the request's input under that root operation. A
// header-less PUT that can reach the deployment engine on a radius plane is
// approved with Authority.Issue instead, and UCP creates the root operation
// for the deployment (see bindDeployment). Either is bound as
// WithRoutedOperation binds it, with its path, so the envelope transport
// attaches the new envelope, including under a downstream path base. Any
// failure returns a response and req must not be forwarded. A direct write,
// one a caller other than a verified component sends straight to a
// provider-owned resource on a radius plane, is bound to a direct record and
// its one operation (see Runtime.bindDirect), which end with the provider's
// synchronous response or its worker's completion (see
// Runtime.directFinalizer). In dryRun a deployment PUT or direct write is
// previewed and forwarded unbound; any other request, and
// every request outside enforce and dryRun, is returned unbound.
// Verified submitter mutations without any callback header are denied before
// root or callback dispatch in enforce. DryRun creates no records, so its
// authenticated engine callbacks are expected to arrive without an anchor.
//
// req must be the outgoing request, with UCP's path base already removed.
// escapedPath is the caller's escaped path with the same base removed. A named
// callback or deployment whose escaped path differs from the canonical
// escaping of req's path is denied, because the operation would bind a
// spelling the caller did not send.
func (r *Runtime) BindProxyRequest(req *http.Request, escapedPath string) (*http.Request, rest.Response) {
	// The controller never sends a callback, and none of its mutations may be
	// forwarded unbound: each one must name the source record issued for its
	// deployment PUT, so it is checked before the headers are read as a
	// callback anchor.
	if r.controllerRequest(req) {
		return r.bindControllerRequest(req, escapedPath)
	}
	anchor, named, anchorErr := callbackAnchor(req.Header)
	removeHeader(req.Header, RecordHeader)
	removeHeader(req.Header, AttemptHeader)
	recipeValues := headerValues(req.Header, model.RecipeHeader)
	removeHeader(req.Header, model.RecipeHeader)
	model.RemoveEnvelopeHeader(req.Header)
	mode := r.Mode()
	if mode == authz.ModeEnforce && !named && req.Method != http.MethodGet && req.Method != http.MethodHead {
		caller, verified := (model.ContextIdentity{}).VerifiedComponent(req.Context())
		if verified && caller == r.options.Submitter {
			err := authz.Apply(req.Context(), mode, authz.Decision{
				Code: v1.CodeExecutionRecordNotActive, Action: req.Method, Target: req.URL.Path,
				Caller: caller, Reason: ReasonCallbackHeaderMissing,
			})
			if err != nil {
				return nil, ErrorResponse(req.Context(), err, req.Method, req.URL.Path)
			}
		}
	}
	if mode == authz.ModeDryRun && !named && deploymentCandidate(req, escapedPath) {
		r.previewDeployment(req, escapedPath)
		return req, nil
	}
	if mode == authz.ModeDryRun && !named && directCandidate(req, escapedPath) {
		r.previewDirect(req, escapedPath)
		return req, nil
	}
	if mode != authz.ModeEnforce {
		return req, nil
	}
	var op *model.Operation
	var finish callbackFinalizer
	var reader string
	var err error
	switch {
	case named:
		op, finish, reader, err = r.bindCallback(req, anchor, anchorErr, escapedPath, recipeValues)
	case deploymentCandidate(req, escapedPath):
		op, err = r.bindDeployment(req, escapedPath)
	case directCandidate(req, escapedPath):
		// As for a deployment, an incomplete runtime denies the write: it
		// cannot tell whether a provider owns the target.
		if err = r.missingDirect(); err != nil {
			break
		}
		route, direct, rerr := r.directRoute(req, escapedPath)
		if rerr == nil && !direct {
			return req, nil
		}
		if err = rerr; err == nil {
			op, err = r.bindDirect(req, route)
		}
		if err == nil {
			finish = r.directFinalizer(op.RecordID, op.ID)
		}
	default:
		return req, nil
	}
	if err != nil {
		return nil, bindErrorResponse(req, err)
	}
	if finish != nil {
		req = req.WithContext(withFinalizer(req.Context(), finish))
	}
	if reader != "" {
		req = req.WithContext(withReadDestination(req.Context(), reader))
	}
	if op == nil {
		return req, nil
	}
	return withRoutedPath(req, op), nil
}

func bindErrorResponse(req *http.Request, err error) rest.Response {
	var invalid *invalidRequestError
	if errors.As(err, &invalid) {
		return invalid.response()
	}
	var notFound *notFoundError
	if errors.As(err, &notFound) {
		return notFound.response()
	}
	return ErrorResponse(req.Context(), err, req.Method, req.URL.Path)
}

// callbackAnchor decodes a callback's anchor from header. named reports
// whether header carries any callback header.
func callbackAnchor(header http.Header) (anchor CallbackAnchor, named bool, err error) {
	records := headerValues(header, RecordHeader)
	attempts := headerValues(header, AttemptHeader)
	envelopes := headerValues(header, model.EnvelopeHeader)
	if len(records)+len(attempts)+len(envelopes) == 0 {
		return CallbackAnchor{}, false, nil
	}
	envelope, err := model.EnvelopeFromHeader(header)
	if err != nil {
		return CallbackAnchor{}, true, err
	}
	if len(attempts) != 1 {
		return CallbackAnchor{}, true, errors.New("callback must carry exactly one attempt header")
	}
	attempt, err := model.ParseAttemptHeader(attempts[0])
	if err != nil {
		return CallbackAnchor{}, true, err
	}
	if len(records) > 1 || (len(records) == 1 && records[0] != envelope.RecordID) {
		return CallbackAnchor{}, true, errors.New("callback record header does not match its envelope")
	}
	return CallbackAnchor{Envelope: envelope, Attempt: attempt}, true, nil
}

func headerValues(header http.Header, name string) []string {
	var values []string
	for key, vals := range header {
		if model.SameID(key, name) {
			values = append(values, vals...)
		}
	}
	return values
}

func removeHeader(header http.Header, name string) {
	for key := range header {
		if model.SameID(key, name) {
			delete(header, key)
		}
	}
}

// StripInboundHeaders removes, from every request UCP receives, the headers
// only UCP may send to a component: the Azure metadata a preflight carries.
// The deployment engine trusts that header from UCP's authenticated call, so
// no caller may have UCP forward one.
func StripInboundHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		removeHeader(req.Header, preflight.AzureMetadataHeader)
		next.ServeHTTP(w, req)
	})
}

// bindCallback binds a callback. A write gets a new callback operation and
// a finalizer that records its outcome. A read gets no operation: bindCallback
// returns the component the read must reach, the owner of its target or, for
// a status read, the component the polled operation was assigned to.
func (r *Runtime) bindCallback(req *http.Request, anchor CallbackAnchor, anchorErr error, escapedPath string, recipe []string) (*model.Operation, callbackFinalizer, string, error) {
	ctx := req.Context()
	if err := r.Missing(APICallback); err != nil {
		return nil, nil, "", err
	}
	method, target := req.Method, req.URL.Path
	if anchorErr != nil {
		return nil, nil, "", deny(v1.CodeOperationNotAssigned, method, target, anchorErr)
	}
	if escapedPath != req.URL.EscapedPath() {
		return nil, nil, "", deny(v1.CodeOperationInputMismatch, method, target, errors.New("the callback path is not in canonical escaped form"))
	}
	// InputFromRequest restores req.Body with the bytes it hashed.
	input, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
	if err != nil {
		return nil, nil, "", deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	if err := r.activate(ctx); err != nil {
		return nil, nil, "", err
	}
	authority, err := r.authority()
	if err != nil {
		return nil, nil, "", fmt.Errorf("create execution authority: %w", err)
	}
	recordID := anchor.Envelope.RecordID
	// The record's known outcomes are saved before its next callback is
	// checked, so a status path the caller was given is pollable and a
	// finished operation no longer holds its route.
	if err := r.flushPending(ctx, recordID); err != nil {
		return nil, nil, "", deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	// A provider's write under the operation it holds is a provider
	// request, never a callback of the record's executor.
	if method != http.MethodGet && method != http.MethodHead && r.providerRequest(req, anchor, recipe) {
		op, finish, err := r.bindProviderRequest(req, anchor, recipe, input)
		return op, finish, "", err
	}
	if len(recipe) > 0 {
		return nil, nil, "", deny(v1.CodeOperationInputMismatch, method, target, errors.New("only a provider's recipe deployment PUT declares a recipe"))
	}
	if method == http.MethodGet {
		// A status read is admitted only for a status resource a provider
		// returned for one of the record's callback operations.
		op, err := r.options.Store.statusOperation(ctx, recordID, target)
		if err != nil {
			return nil, nil, "", deny(v1.CodeAuthorizationUnavailable, method, target, err)
		}
		if op != nil {
			if err := authority.checkPoll(ctx, anchor, req, op); err != nil {
				return nil, nil, "", err
			}
			// A poll is a non-write callback, so like any other its body
			// may carry no resource ID.
			if _, err := checkBodyReferences(method, target, input.Body, nil, true, nil); err != nil {
				return nil, nil, "", deny(v1.CodeGrantScopeExceeded, method, target, err)
			}
			return nil, r.finalizer(recordID, op.ID, pollOutcomeFor(target, op.StatusPaths)), op.Approval.AssignedComponent, nil
		}
		if statusLike(target) {
			return nil, nil, "", deny(v1.CodeGrantScopeExceeded, method, target, nil)
		}
	}
	if method == http.MethodPut {
		checks, err := mapRoute(r.options.Catalog, Route{Method: method, Path: req.URL.EscapedPath()})
		if err == nil && len(checks) == 1 && model.SameID(checks[0].Permission, model.NestedDeploymentAction) {
			op, finish, err := r.bindNestedDeployment(req, anchor, authority, checks[0], input)
			return op, finish, "", err
		}
	}
	check := req.Clone(ctx)
	check.Body = io.NopCloser(bytes.NewReader(input.Body))
	if err := authority.checkCallback(ctx, anchor, check); err != nil {
		return nil, nil, "", err
	}
	record, etag, err := r.options.Store.GetRecord(ctx, recordID)
	if err != nil {
		return nil, nil, "", deny(recordReadCode(err), method, target, err)
	}
	if record == nil || !record.Active(r.options.Now()) {
		return nil, nil, "", deny(v1.CodeExecutionRecordNotActive, method, target, nil)
	}
	checks, err := mapCallback(r.options.Catalog, Route{Method: method, Path: req.URL.EscapedPath()})
	if err != nil || len(checks) != 1 {
		return nil, nil, "", deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	id, err := resources.ParseResource(checks[0].Target)
	if err != nil {
		return nil, nil, "", deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	component, err := r.options.Router.ComponentFor(ctx, id.Type())
	if err != nil || !model.ValidComponentName(component) {
		return nil, nil, "", deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	if method == http.MethodGet || (method == http.MethodPost &&
		model.SameID(checks[0].Permission, "Microsoft.Resources/deployments/listOutputsWithSecureValues/action")) {
		// A read is checked but creates no operation, so it never holds a
		// route's one open operation. It may read what the submitter owns.
		// A read of a write's resource that slots read outputs of records
		// them once the write has succeeded, and so does a nested
		// deployment's listOutputsWithSecureValues that slots read secret
		// outputs of, on the deployment's callback operation. A read of an
		// existing resource that slots read outputs of records them once.
		if outputs := readSlotOutputs(record.Approval.Bodies, target); method == http.MethodGet && len(outputs) > 0 {
			return nil, r.readSourceOutputs(recordID, target, outputs), component, nil
		}
		if outputs := slotOutputs(record.Approval.Bodies, target); method == http.MethodGet && len(outputs) > 0 {
			if binding, err := sourceBinding(r.options.Catalog, target); err == nil {
				return nil, r.readOutputs(recordID, binding, outputs, false), component, nil
			}
		}
		if secrets := secretSlotOutputs(record.Approval.Bodies, target); method == http.MethodPost && len(secrets) > 0 {
			if binding, err := sourceBinding(r.options.Catalog, target[:strings.LastIndex(target, "/")]); err == nil {
				return nil, r.readOutputs(recordID, binding, secrets, true), component, nil
			}
		}
		return nil, nil, component, nil
	}
	// A write routed back to the record's submitter, or to the deployment
	// engine that runs a controller source record, would let the caller
	// approve its own work.
	if component == record.Approval.Submitter || component == r.options.Submitter {
		return nil, nil, "", deny(v1.CodeAuthorizationUnavailable, method, target, nil)
	}
	binding, fields, err := bindInput(strings.ToLower(checks[0].Target), checks[0].Permission, component, input)
	if err != nil {
		return nil, nil, "", deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	digest, err := stepDigest(record.Approval.Bodies, method, target, input.Body)
	if err != nil {
		return nil, nil, "", deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	// A recipe's write is recorded for the recipe's owner before it is
	// forwarded, so that owner's delete can remove it (see
	// bindRecipeOutputDelete).
	if pr := record.Approval.ProviderRequest; pr != nil && pr.Kind == model.ProviderRequestRecipe &&
		(method == http.MethodPut || method == http.MethodPatch) {
		out := recipeOutput{ResourceID: checks[0].Target, Owner: pr.Resource, RecordID: record.ID, RecordedAt: r.options.Now()}
		if err := r.options.Store.recordRecipeOutput(ctx, out); err != nil {
			return nil, nil, "", deny(v1.CodeAuthorizationUnavailable, method, target, err)
		}
	}
	op, err := r.createCallbackOperation(ctx, recordID, etag, binding, fields, digest, anchor.Envelope.OperationID, "", method, target)
	if err != nil {
		return nil, nil, "", err
	}
	return op, r.writeFinalizer(recordID, op.ID, slotOutputs(record.Approval.Bodies, target), secretSlotOutputs(record.Approval.Bodies, target),
		writeOutcomeFor(rewritePrefixes(req, target))), "", nil
}

// createCallbackOperation creates a callback operation for binding and its
// step digest under recordID's anchor operation. At most one open operation is
// allowed per planned route and record: a retry waits until the earlier
// operation is final, which UCP records from the provider's response. A step
// that succeeded, or that later work on the route followed, is not forwarded
// again.
func (r *Runtime) createCallbackOperation(ctx context.Context, recordID, etag string, binding model.OperationApproval, fields model.InputFieldDigests, digest, anchorID, nestedRecordID, method, target string) (*model.Operation, error) {
	op, err := r.options.Store.reserveCallbackOperation(ctx, recordID, etag, binding, fields, digest, anchorID, nestedRecordID)
	switch {
	case err == nil:
		return op, nil
	case errors.Is(err, ErrCallbackInProgress), errors.Is(err, ErrCallbackReplayed):
		return nil, err
	case errors.Is(err, model.ErrOutsideBounds):
		return nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	case errors.Is(err, ErrNotActive), errors.Is(err, &database.ErrConcurrency{}):
		return nil, deny(v1.CodeExecutionRecordNotActive, method, target, err)
	default:
		return nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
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

// bindNestedDeployment binds a planned nested deployment PUT the record's
// executor makes while it runs anchor's operation. The executor is the
// submitter, or the deployment engine on a controller source root, whose
// nested record's root operation is then a source root too. The deployment engine runs the
// nested deployment itself, so the PUT gets its own nested record, issued by
// Authority.issueNestedDeployment from a preflight of its body, and a root
// operation of that record assigned to the executor; the request carries
// that operation's envelope. The parent record gets a callback operation for
// the planned deployment write, which the PUT's response and the
// executor's status reads finalize. A nested record whose PUT fails is
// revoked.
func (r *Runtime) bindNestedDeployment(req *http.Request, anchor CallbackAnchor, authority *Authority, check authorization.Check, input model.Input) (*model.Operation, callbackFinalizer, error) {
	ctx := req.Context()
	method, target := req.Method, req.URL.Path
	recordID := anchor.Envelope.RecordID
	record, _, err := r.options.Store.GetRecord(ctx, recordID)
	if err != nil {
		return nil, nil, deny(recordReadCode(err), method, target, err)
	}
	if record == nil || !record.Active(r.options.Now()) {
		return nil, nil, deny(v1.CodeExecutionRecordNotActive, method, target, nil)
	}
	// A source record acts only while C3's mapping publication is complete at
	// its generation; the nested record's generation CAS cannot see a mapping
	// committed before the generation advances.
	if err := checkGeneration(ctx, r.options.Store, record, method, target); err != nil {
		return nil, nil, err
	}
	id, err := resources.ParseResource(check.Target)
	if err != nil {
		return nil, nil, deny(v1.CodeGrantScopeExceeded, method, target, err)
	}
	// The deployment engine runs a controller source record's deployment, so
	// it is that record's executor only on the source root (see
	// Authority.sourceRoot). Without that operation the executor stays the
	// submitter, and recheckAnchor denies a caller that does not hold it.
	executor := record.Approval.Submitter
	if read, err := r.options.Store.GetOperation(ctx, recordID, anchor.Envelope.OperationID); err == nil && read != nil && read.Operation != nil {
		executor = authority.executor(record, read.Operation)
	}
	component, err := r.options.Router.ComponentFor(ctx, id.Type())
	if err != nil || component != executor {
		return nil, nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	binding, fields, err := bindInput(strings.ToLower(check.Target), check.Permission, component, input)
	if err != nil {
		return nil, nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	digest, err := stepDigest(record.Approval.Bodies, method, target, input.Body)
	if err != nil {
		return nil, nil, deny(v1.CodeOperationInputMismatch, method, target, err)
	}
	// The caller must hold the anchor before it learns the route is busy.
	if err := authority.recheckAnchor(ctx, anchor, req); err != nil {
		return nil, nil, err
	}
	if _, err := r.options.Store.nextCallbackOperation(ctx, recordID, binding, digest); errors.Is(err, ErrCallbackInProgress) || errors.Is(err, ErrCallbackReplayed) {
		return nil, nil, err
	} else if err != nil {
		return nil, nil, deny(v1.CodeAuthorizationUnavailable, method, target, err)
	}
	issue := req.Clone(ctx)
	issue.Body = io.NopCloser(bytes.NewReader(input.Body))
	nested, err := authority.issueNestedDeployment(ctx, anchor, issue, check)
	if err != nil {
		return nil, nil, err
	}
	var parentOp *model.Operation
	cleanup := func(cause error) (*model.Operation, callbackFinalizer, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), compensationTimeout)
		defer cancel()
		var errs []error
		if _, err := r.options.Store.revoke(ctx, nested.ID); err != nil {
			errs = append(errs, err)
		}
		if parentOp != nil {
			if err := r.options.Store.cancelOperation(ctx, recordID, parentOp.ID); err != nil {
				errs = append(errs, err)
			}
		}
		if len(errs) > 0 {
			ucplog.FromContextOrDiscard(ctx).Error(errors.Join(errs...), "Failed to release an unbound nested deployment", "recordId", nested.ID)
		}
		return nil, nil, cause
	}
	// Like a root record, the nested record must plan its own deployment.
	if _, ok := plannedRoute(r.options.Catalog, nested.Approval, check); !ok {
		return cleanup(denyReason(v1.CodeGrantScopeExceeded, ReasonRouteNotPlanned, method, target, nil))
	}
	_, etag, err := r.options.Store.GetRecord(ctx, recordID)
	if err != nil {
		return cleanup(deny(recordReadCode(err), method, target, err))
	}
	if parentOp, err = r.createCallbackOperation(ctx, recordID, etag, binding, fields, digest, anchor.Envelope.OperationID, nested.ID, method, target); err != nil {
		return cleanup(err)
	}
	_, nestedETag, err := r.options.Store.GetRecord(ctx, nested.ID)
	if err != nil {
		return cleanup(deny(recordReadCode(err), method, target, err))
	}
	// Under a controller source record the nested record's root is also a
	// source root, so the deployment engine can anchor its callbacks.
	var op *model.Operation
	if executor != record.Approval.Submitter {
		op, err = r.options.Store.createSourceRoot(ctx, nested.ID, nestedETag, binding, fields)
	} else {
		op, _, err = r.options.Store.CreateBoundOperation(ctx, nested.ID, nestedETag, binding, fields)
	}
	if err != nil {
		return cleanup(deny(v1.CodeExecutionRecordNotActive, method, target, err))
	}
	if err := authority.recheckAnchor(ctx, anchor, req); err != nil {
		return cleanup(err)
	}
	// Publication may have begun during the slow issuance reads.
	if err := checkGeneration(ctx, r.options.Store, nested, method, target); err != nil {
		return cleanup(err)
	}
	// The parent operation ends the nested record when it fails.
	return op, r.writeFinalizer(recordID, parentOp.ID, slotOutputs(record.Approval.Bodies, target), nil, writeOutcomeFor(rewritePrefixes(req, target))), nil
}

// ErrCallbackInProgress means the record already has an open operation for a
// callback's resource and action. The caller retries once it is final.
var ErrCallbackInProgress = errors.New("an operation for this callback is already in progress")

// ErrCallbackReplayed means the callback's approved body already succeeded on
// its route, or later work on the route followed it. UCP does not forward it
// again, so a redelivery cannot overwrite newer work.
var ErrCallbackReplayed = errors.New("this callback's work already completed or was superseded on its route")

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
	{ErrCallbackInProgress, v1.CodeConflict},
	{ErrCallbackReplayed, v1.CodeConflict},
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
		return invalid.response()
	}
	if blocked, ok := errors.AsType[*RecipeCleanupBlockedError](err); ok {
		return errorResponse(http.StatusConflict, recipes.RecipeCleanupInventoryUnavailable, blocked.Error(), target)
	}
	var denied *authz.DeniedError
	if errors.As(err, &denied) {
		denied = withDenialDetail(denied, err)
		logDenial(ctx, denied, err)
		if response, rerr := denied.Response(); rerr == nil {
			if slot, ok := errors.AsType[*slotEvidenceError](err); ok {
				if r, ok := response.(*authz.DeniedResponse); ok && r.Body.Error != nil {
					r.Body.Error.Message += ": " + slot.Error()
				}
			}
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
				values := []any{"action", method, "target", target, authz.LogFieldCaller, callerForLog(ctx)}
				ucplog.FromContextOrDiscard(ctx).Info("Execution API request conflicted", append(values, causeLogFields(err)...)...)
				return errorResponse(http.StatusConflict, v1.CodeConflict, mapping.err.Error(), target)
			}
			denied := withDenialDetail(&authz.DeniedError{Code: mapping.code, Action: method, Target: target}, err)
			logDenial(ctx, denied, err)
			response, _ := denied.Response()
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

package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// APIVersion is the only api-version the execution APIs accept.
	APIVersion = "2025-08-01-preview"

	// BasePath is the execution API prefix under UCP's path base.
	BasePath = "/internal/execution"

	// maxRequestBytes bounds an execution API body: one routed input body
	// plus its JSON envelope.
	maxRequestBytes = 2*model.MaxRoutedBodyBytes + 64*1024
)

// workRequest is the wire form of model.Input and carries every field its
// hash covers. An absent body differs from "body":null, and an absent or null
// recipe differs from a present one.
// workRequest is the wire form of model.Input. It carries every field the
// input hash covers, so a worker can present exactly the input UCP bound.
type workRequest struct {
	Method           string                 `json:"method"`
	Path             string                 `json:"path"`
	APIVersion       string                 `json:"apiVersion"`
	IfMatch          string                 `json:"ifMatch,omitempty"`
	IfNoneMatch      string                 `json:"ifNoneMatch,omitempty"`
	ContentType      string                 `json:"contentType,omitempty"`
	SystemData       string                 `json:"systemData,omitempty"`
	Body             json.RawMessage        `json:"body,omitempty"`
	Recipe           *model.RecipeReference `json:"recipe,omitempty"`
	RecipeParameters json.RawMessage        `json:"recipeParameters,omitempty"`
	Force            bool                   `json:"force,omitempty"`
}

func (w workRequest) input() model.Input {
	in := model.Input{Method: w.Method, Path: w.Path, APIVersion: w.APIVersion,
		IfMatch: w.IfMatch, IfNoneMatch: w.IfNoneMatch, ContentType: w.ContentType, SystemData: w.SystemData,
		Body: bytes.Clone(w.Body), RecipeParameters: bytes.Clone(w.RecipeParameters), Force: w.Force}
	if w.Recipe != nil {
		recipe := *w.Recipe
		in.Recipe = &recipe
	}
	return in
}

type routedWorkBody struct {
	ResourceID string      `json:"resourceId"`
	Action     string      `json:"action"`
	Input      workRequest `json:"input"`
}

func (w routedWorkBody) model() model.RoutedWork {
	return model.RoutedWork{ResourceID: w.ResourceID, Action: w.Action, Input: w.Input.input()}
}

type issueRequest struct {
	Request workRequest `json:"request"`
}

type claimRequest struct {
	Envelope model.Envelope `json:"envelope"`
	Work     routedWorkBody `json:"work"`
}

type leaseRequest struct {
	Envelope model.Envelope `json:"envelope"`
	Attempt  model.Attempt  `json:"attempt"`
}

type completeRequest struct {
	Envelope model.Envelope        `json:"envelope"`
	Attempt  model.Attempt         `json:"attempt"`
	Status   model.OperationStatus `json:"status"`
	Result   json.RawMessage       `json:"result,omitempty"`
}

type childRequestBody struct {
	Parent struct {
		Envelope model.Envelope `json:"envelope"`
		Attempt  model.Attempt  `json:"attempt"`
		Work     routedWorkBody `json:"work"`
	} `json:"parent"`
	Input workRequest `json:"input"`
}

type claimResponse struct {
	Outcome   ClaimOutcome     `json:"outcome"`
	Attempt   *model.Attempt   `json:"attempt,omitempty"`
	Operation *model.Operation `json:"operation"`
}

// Mount registers the execution APIs on router under pathBase+BasePath. It
// must be called on UCP's shared API router so every route runs behind the
// listener's authentication middleware; the routes add no bypass of their own.
func (r *Runtime) Mount(router chi.Router, pathBase string) {
	router.Route(pathBase+BasePath, func(api chi.Router) {
		api.Get("/status", r.serveStatus)
		api.Post("/records/{recordId}/nested", r.handle(APIIssueNested, r.issueNested))
		api.Post("/operations/children", r.handle(APIChildren, r.createChild))
		api.Post("/leases/claim", r.handle(APILeases, r.claim))
		api.Post("/leases/extend", r.handle(APILeases, r.extend))
		api.Post("/leases/release", r.handle(APILeases, r.release))
		api.Post("/leases/complete", r.handle(APILeases, r.complete))
	})
}

type apiFunc func(w http.ResponseWriter, req *http.Request, body []byte) (any, int, error)

// handle authenticates and gates by mode, adapters and isolation readiness,
// then checks api-version and reads a bounded body. Each handler validates its
// input before activating the epoch and accessing records.
func (r *Runtime) handle(api string, fn apiFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		if !verifiedCaller(req) {
			apply(w, req, rest.NewClientAuthenticationFailedARMResponse())
			return
		}
		if r.Mode() != authz.ModeEnforce {
			apply(w, req, ErrorResponse(ctx, ErrEnforcementRequired, req.Method, req.URL.Path))
			return
		}
		if err := r.Missing(api); err != nil {
			apply(w, req, ErrorResponse(ctx, err, req.Method, req.URL.Path))
			return
		}
		if err := r.checkIsolation(ctx); err != nil {
			apply(w, req, ErrorResponse(ctx, err, req.Method, req.URL.Path))
			return
		}
		if response := checkAPIVersion(req); response != nil {
			apply(w, req, response)
			return
		}
		body, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBytes+1))
		if err != nil || int64(len(body)) > maxRequestBytes {
			apply(w, req, rest.NewBadRequestResponse("execution request body is unreadable or too large"))
			return
		}
		result, status, err := fn(w, req, body)
		if err != nil {
			var invalid *invalidRequestError
			if errors.As(err, &invalid) {
				apply(w, req, invalid.response())
				return
			}
			apply(w, req, ErrorResponse(ctx, err, req.Method, req.URL.Path))
			return
		}
		writeJSON(w, req, status, result)
	}
}

// serveStatus lists missing adapters. It is read-only, reveals no policy or
// record data and still requires a verified caller.
func (r *Runtime) serveStatus(w http.ResponseWriter, req *http.Request) {
	if !verifiedCaller(req) {
		apply(w, req, rest.NewClientAuthenticationFailedARMResponse())
		return
	}
	if response := checkAPIVersion(req); response != nil {
		apply(w, req, response)
		return
	}
	writeJSON(w, req, http.StatusOK, r.Status())
}

func (r *Runtime) issueNested(_ http.ResponseWriter, req *http.Request, body []byte) (any, int, error) {
	var in issueRequest
	if err := decode(body, &in); err != nil {
		return nil, 0, err
	}
	authority, err := r.authority()
	if err != nil {
		return nil, 0, err
	}
	work, err := workHTTPRequest(req, in.Request)
	if err != nil {
		return nil, 0, err
	}
	if _, err := model.RecordKey(chi.URLParam(req, "recordId")); err != nil {
		return nil, 0, badRequest(err)
	}
	if err := r.activate(req.Context()); err != nil {
		return nil, 0, err
	}
	record, err := authority.IssueNested(req.Context(), chi.URLParam(req, "recordId"), work)
	return record, http.StatusCreated, err
}

func (r *Runtime) createChild(_ http.ResponseWriter, req *http.Request, body []byte) (any, int, error) {
	var in childRequestBody
	if err := decode(body, &in); err != nil {
		return nil, 0, err
	}
	if err := checkEnvelope(in.Parent.Envelope); err != nil {
		return nil, 0, err
	}
	if err := checkAttempt(in.Parent.Attempt); err != nil {
		return nil, 0, err
	}
	if err := checkRoutedWork(in.Parent.Work); err != nil {
		return nil, 0, err
	}
	if _, err := in.Input.input().Hash(); err != nil {
		return nil, 0, badRequest(err)
	}
	if int64(len(in.Input.Body)) > model.MaxRoutedBodyBytes {
		return nil, 0, deny(v1.CodeOperationInputMismatch, req.Method, req.URL.Path, errors.New("child input body exceeds the routed body limit"))
	}
	if err := r.activate(req.Context()); err != nil {
		return nil, 0, err
	}
	provider, err := r.provider()
	if err != nil {
		return nil, 0, err
	}
	op, err := provider.CreateChildOperation(req.Context(), ChildRequest{
		Parent: ParentWork{Envelope: in.Parent.Envelope, Attempt: in.Parent.Attempt, Work: in.Parent.Work.model()},
		Input:  in.Input.input(),
	})
	return op, http.StatusCreated, err
}

func (r *Runtime) claim(_ http.ResponseWriter, req *http.Request, body []byte) (any, int, error) {
	var in claimRequest
	if err := decode(body, &in); err != nil {
		return nil, 0, err
	}
	if err := checkEnvelope(in.Envelope); err != nil {
		return nil, 0, err
	}
	if err := checkRoutedWork(in.Work); err != nil {
		return nil, 0, err
	}
	if err := r.activate(req.Context()); err != nil {
		return nil, 0, err
	}
	leases, err := r.leases()
	if err != nil {
		return nil, 0, err
	}
	claim, err := leases.Claim(req.Context(), in.Envelope, in.Work.model())
	if err != nil {
		r.logEngineLeaseResult(req.Context(), "claim", in.Envelope, model.Attempt{}, "", err)
		return nil, 0, err
	}
	response := claimResponse{Outcome: claim.Outcome, Operation: claim.Operation}
	attempt := claim.Attempt()
	if attempt.ID != "" {
		response.Attempt = &attempt
	}
	r.logEngineLeaseResult(req.Context(), "claim", in.Envelope, attempt, string(claim.Outcome), nil)
	return response, http.StatusOK, nil
}

func (r *Runtime) extend(_ http.ResponseWriter, req *http.Request, body []byte) (any, int, error) {
	var in leaseRequest
	if err := decode(body, &in); err != nil {
		return nil, 0, err
	}
	if err := checkEnvelope(in.Envelope); err != nil {
		return nil, 0, err
	}
	if err := checkAttempt(in.Attempt); err != nil {
		return nil, 0, err
	}
	if err := r.activate(req.Context()); err != nil {
		return nil, 0, err
	}
	leases, err := r.leases()
	if err != nil {
		return nil, 0, err
	}
	lease, err := leases.Extend(req.Context(), in.Envelope, in.Attempt)
	return lease, http.StatusOK, err
}

func (r *Runtime) release(_ http.ResponseWriter, req *http.Request, body []byte) (any, int, error) {
	var in leaseRequest
	if err := decode(body, &in); err != nil {
		return nil, 0, err
	}
	if err := checkEnvelope(in.Envelope); err != nil {
		return nil, 0, err
	}
	if err := checkAttempt(in.Attempt); err != nil {
		return nil, 0, err
	}
	if err := r.activate(req.Context()); err != nil {
		return nil, 0, err
	}
	leases, err := r.leases()
	if err != nil {
		return nil, 0, err
	}
	err = leases.Release(req.Context(), in.Envelope, in.Attempt)
	r.logEngineLeaseResult(req.Context(), "release", in.Envelope, in.Attempt, "accepted", err)
	return struct{}{}, http.StatusOK, err
}

func (r *Runtime) complete(_ http.ResponseWriter, req *http.Request, body []byte) (any, int, error) {
	var in completeRequest
	if err := decode(body, &in); err != nil {
		return nil, 0, err
	}
	if err := checkEnvelope(in.Envelope); err != nil {
		return nil, 0, err
	}
	if in.Status != model.OperationSucceeded && in.Status != model.OperationFailed && in.Status != model.OperationCancelled {
		return nil, 0, badRequest(errors.New("status must be succeeded, failed or cancelled"))
	}
	if err := checkAttempt(in.Attempt); err != nil {
		return nil, 0, err
	}
	if err := r.activate(req.Context()); err != nil {
		return nil, 0, err
	}
	leases, err := r.leases()
	if err != nil {
		return nil, 0, err
	}
	op, err := leases.Complete(req.Context(), in.Envelope, in.Attempt, in.Status, in.Result)
	r.logEngineLeaseResult(req.Context(), "complete", in.Envelope, in.Attempt, "accepted", err)
	return op, http.StatusOK, err
}

func (r *Runtime) logEngineLeaseResult(ctx context.Context, action string, env model.Envelope, attempt model.Attempt, outcome string, err error) {
	caller, verified := (model.ContextIdentity{}).VerifiedComponent(ctx)
	if !verified || caller != r.options.Submitter {
		return
	}
	if err != nil {
		outcome = "failed"
	}
	fields := []any{"action", action, "outcome", outcome, "recordId", env.RecordID, "operationId", env.OperationID}
	if attempt.ID != "" {
		fields = append(fields, "attemptId", attempt.ID, "generation", attempt.Generation)
	}
	fields = append(fields, causeLogFields(err)...)
	ucplog.FromContextOrDiscard(ctx).Info("Deployment engine lease result", fields...)
}

// workHTTPRequest validates the embedded request as routed input and returns
// it as the request the authority plans.
func workHTTPRequest(req *http.Request, work workRequest) (*http.Request, error) {
	if work.Recipe != nil {
		return nil, badRequest(errors.New("a nested record request is an HTTP request and cannot carry a recipe"))
	}
	input := work.input()
	if _, err := input.Hash(); err != nil {
		return nil, badRequest(err)
	}
	out, err := childRequest(req.Context(), input)
	if err != nil {
		return nil, badRequest(err)
	}
	return out, nil
}

// verifiedCaller reports whether UCP's middleware verified the caller as a
// Radius component or as a Kubernetes user or workload.
func verifiedCaller(req *http.Request) bool {
	if _, ok := (model.ContextIdentity{}).VerifiedComponent(req.Context()); ok {
		return true
	}
	_, ok := (ContextIdentities{}).Initiator(req.Context())
	return ok
}

func checkAPIVersion(req *http.Request) rest.Response {
	values := req.URL.Query()["api-version"]
	if len(values) == 1 && values[0] == APIVersion {
		return nil
	}
	return rest.NewBadRequestARMResponse(v1.ErrorResponse{Error: &v1.ErrorDetails{
		Code:    v1.CodeInvalidApiVersionParameter,
		Message: fmt.Sprintf("execution APIs require api-version %s", APIVersion),
		Target:  req.URL.Path,
	}})
}

// invalidRequestError is a caller error answered with 400. A nonempty code
// replaces BadRequest in the response, and the response then carries only
// err's text.
type invalidRequestError struct {
	err  error
	code string
}

func (e *invalidRequestError) Error() string { return "invalid execution request: " + e.err.Error() }
func (e *invalidRequestError) Unwrap() error { return e.err }

func (e *invalidRequestError) response() rest.Response {
	if e.code != "" {
		return rest.NewBadRequestResponseWithCode(e.code, e.err.Error())
	}
	return rest.NewBadRequestResponse(e.Error())
}

func badRequest(err error) error { return &invalidRequestError{err: err} }

// notFoundError is answered with 404: the request names nothing UCP lets the
// caller reach, and it is not forwarded.
type notFoundError struct{ err error }

func (e *notFoundError) Error() string { return "execution request target not found: " + e.err.Error() }
func (e *notFoundError) Unwrap() error { return e.err }

func (e *notFoundError) response() rest.Response {
	return rest.NewNotFoundMessageResponse(e.err.Error())
}

// checkEnvelope rejects an envelope whose IDs are absent or not canonical
// UUIDs. Such IDs cannot name stored work, so the request is a caller mistake
// rather than an unavailable store.
func checkEnvelope(env model.Envelope) error {
	if _, err := model.RecordKey(env.RecordID); err != nil {
		return badRequest(fmt.Errorf("envelope recordId: %w", err))
	}
	if _, err := model.OperationKey(env.OperationID); err != nil {
		return badRequest(fmt.Errorf("envelope operationId: %w", err))
	}
	return nil
}

func checkAttempt(attempt model.Attempt) error {
	if _, err := model.OperationKey(attempt.ID); err != nil {
		return badRequest(fmt.Errorf("attempt id: %w", err))
	}
	if attempt.Generation == 0 {
		return badRequest(errors.New("attempt generation must be positive"))
	}
	// Only the winning claim response carries the proof; a holder call
	// without its canonical form is a caller mistake, not a lost lease.
	if attempt.ProofDigest() == "" {
		return badRequest(errors.New("attempt proof must be the canonical proof from the winning claim"))
	}
	return nil
}

func checkRoutedWork(work routedWorkBody) error {
	if work.ResourceID == "" || work.Action == "" {
		return badRequest(errors.New("work resourceId and action are required"))
	}
	if _, err := work.Input.input().Hash(); err != nil {
		return badRequest(err)
	}
	return nil
}

// decode reads exactly one JSON object and rejects unknown fields.
func decode(body []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return badRequest(err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return badRequest(errors.New("body has trailing data"))
	}
	return nil
}

func apply(w http.ResponseWriter, req *http.Request, response rest.Response) {
	if err := response.Apply(req.Context(), w, req); err != nil {
		ucplog.FromContextOrDiscard(req.Context()).Error(err, "Failed to write execution API response")
	}
}

func writeJSON(w http.ResponseWriter, req *http.Request, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		apply(w, req, ErrorResponse(req.Context(), err, req.Method, req.URL.Path))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

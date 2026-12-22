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
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	// ControllerIssuePath is the controller source issuance route under BasePath.
	ControllerIssuePath = "/sources/issue"

	// controllerDeploymentAPIVersion is the only deployment PUT the controller
	// may present for issuance. The preflight resolver requires it.
	controllerDeploymentAPIVersion = kubeauthz.SourceDeploymentAPIVersion

	controllerDeploymentsSegment = "/providers/microsoft.resources/deployments/"
)

// The issuance wire types are shared with the controller.
type (
	ControllerIssueSource   = kubeauthz.SourceIssueSource
	ControllerIssueInput    = kubeauthz.SourceIssueInput
	ControllerIssueRequest  = kubeauthz.SourceIssueRequest
	ControllerIssueResponse = kubeauthz.SourceIssueResponse
)

// controllerIssuer is the controller host's issuance surface.
type controllerIssuer interface {
	Issue(ctx context.Context, req *http.Request, source model.ObjectKey, activate func(context.Context) error) (*model.Record, error)
	Preview(ctx context.Context, req *http.Request, source model.ObjectKey) error
	Verify(ctx context.Context, req *http.Request, source model.ObjectKey, recordID string) error
}

// MountControllerIssuance installs the controller issuance route beside the
// execution APIs. The route issues only through the controller host, which
// re-verifies the caller, the live source and the namespace mapping.
func MountControllerIssuance(router chi.Router, pathBase string, runtime *Runtime, host *ControllerHost) {
	router.Post(pathBase+BasePath+ControllerIssuePath, controllerIssueHandler(runtime, host))
}

// controllerRoute serves a controller execution route. It verifies the
// controller caller, refuses Off, checks the API version and reads a bounded
// body before serve runs, and maps serve's errors to responses. activate
// starts the enforce epoch; serve calls it only after its own checks.
func controllerRoute[T any](runtime *Runtime, serve func(ctx context.Context, req *http.Request, mode authz.Mode, body []byte, activate func(context.Context) error) (T, error)) http.HandlerFunc {
	activate := func(ctx context.Context) error {
		if runtime == nil || runtime.options.Store == nil {
			return ErrAdapterUnavailable
		}
		return runtime.activate(ctx)
	}
	return func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		if !verifiedCaller(req) {
			apply(w, req, rest.NewClientAuthenticationFailedARMResponse())
			return
		}
		mode := runtime.Mode()
		if mode == authz.ModeOff {
			apply(w, req, ErrorResponse(ctx, ErrEnforcementRequired, req.Method, req.URL.Path))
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
		result, err := serve(ctx, req, mode, body, activate)
		if err != nil {
			if invalid, ok := errors.AsType[*invalidRequestError](err); ok {
				apply(w, req, invalid.response())
				return
			}
			// The response carries only the code; log the cause so a refused
			// controller request can be diagnosed from UCP's logs.
			ucplog.FromContextOrDiscard(ctx).Info("Controller execution request refused", "path", req.URL.Path, "reason", err.Error())
			apply(w, req, ErrorResponse(ctx, err, req.Method, req.URL.Path))
			return
		}
		writeJSON(w, req, http.StatusOK, result)
	}
}

func controllerIssueHandler(runtime *Runtime, issuer controllerIssuer) http.HandlerFunc {
	return controllerRoute(runtime, func(ctx context.Context, _ *http.Request, mode authz.Mode, body []byte, activate func(context.Context) error) (ControllerIssueResponse, error) {
		var in ControllerIssueRequest
		if err := decode(body, &in); err != nil {
			return ControllerIssueResponse{}, err
		}
		if in.Verify != nil {
			return verifyControllerDeployment(ctx, issuer, in)
		}
		source, deployment, hash, err := validateControllerIssue(ctx, in)
		if err != nil {
			return ControllerIssueResponse{}, err
		}
		if issuer == nil {
			return ControllerIssueResponse{}, ErrControllerAuthorityUnavailable
		}
		if in.Preview || mode != authz.ModeEnforce {
			if err := issuer.Preview(ctx, deployment, source); err != nil {
				ucplog.FromContextOrDiscard(ctx).Info("Execution source record preview", "target", deployment.URL.Path,
					"wouldIssue", false, "code", previewCode(err), "invalid", previewInvalid(err))
				return ControllerIssueResponse{}, err
			}
			return ControllerIssueResponse{InputHash: hash, DryRun: true}, nil
		}
		record, err := issuer.Issue(ctx, deployment, source, activate)
		if err != nil {
			return ControllerIssueResponse{}, err
		}
		if record == nil || record.ID == "" {
			return ControllerIssueResponse{}, ErrAdapterUnavailable
		}
		expiresAt := record.ExpiresAt
		return ControllerIssueResponse{RecordID: record.ID, ExpiresAt: &expiresAt, InputHash: hash}, nil
	})
}

// verifyControllerDeployment answers a Verify request. It is read-only: it
// neither starts the enforce epoch nor writes, so it runs in DryRun as well.
func verifyControllerDeployment(ctx context.Context, issuer controllerIssuer, in ControllerIssueRequest) (ControllerIssueResponse, error) {
	source, deployment, err := validateControllerVerify(ctx, in)
	if err != nil {
		return ControllerIssueResponse{}, err
	}
	if issuer == nil {
		return ControllerIssueResponse{}, ErrControllerAuthorityUnavailable
	}
	if err := issuer.Verify(ctx, deployment, source, in.Verify.RecordID); err != nil {
		return ControllerIssueResponse{}, err
	}
	return ControllerIssueResponse{RecordID: in.Verify.RecordID, Verified: true}, nil
}

// controllerIssueSource is the DeploymentTemplate a request names.
func controllerIssueSource(in ControllerIssueRequest) (model.ObjectKey, error) {
	source := model.ObjectKey{Group: "radapp.io", Kind: "DeploymentTemplate", Namespace: in.Source.Namespace, Name: in.Source.Name, UID: in.Source.UID}
	if source.Namespace == "" || source.Name == "" || source.UID == "" {
		return model.ObjectKey{}, badRequest(errors.New("source namespace, name and uid are required"))
	}
	return source, nil
}

// validateControllerVerify accepts a Verify request that carries no
// deployment input and names a normalized deployment confined to the source.
// The returned request is a GET of that deployment, for error reporting.
func validateControllerVerify(ctx context.Context, in ControllerIssueRequest) (model.ObjectKey, *http.Request, error) {
	source, err := controllerIssueSource(in)
	if err != nil {
		return model.ObjectKey{}, nil, err
	}
	if in.Preview || in.Request.Method != "" || in.Request.Path != "" || in.Request.APIVersion != "" || in.Request.ContentType != "" || len(in.Request.Body) != 0 {
		return model.ObjectKey{}, nil, badRequest(errors.New("a verify request carries no deployment input and is not a preview"))
	}
	if _, err := model.RecordKey(in.Verify.RecordID); err != nil {
		return model.ObjectKey{}, nil, badRequest(fmt.Errorf("verify record ID: %w", err))
	}
	id := in.Verify.DeploymentID
	if middleware.NormalizeRoutingPath(id) != id {
		return model.ObjectKey{}, nil, badRequest(errors.New("verify deployment ID must use UCP's normalized planes and resourcegroups segments"))
	}
	if _, err := kubeauthz.SourceDeploymentScope(source.UID, id); err != nil {
		return model.ObjectKey{}, nil, badRequest(err)
	}
	return source, (&http.Request{Method: http.MethodGet, URL: &url.URL{Path: id}}).WithContext(ctx), nil
}

// validate accepts only an inline deployment PUT and rebuilds it as the
// request the authority plans. The returned hash is the execution input hash
// of that request, which equals the hash of the PUT the controller sends.
func validateControllerIssue(ctx context.Context, in ControllerIssueRequest) (model.ObjectKey, *http.Request, string, error) {
	invalid := func(err error) (model.ObjectKey, *http.Request, string, error) {
		return model.ObjectKey{}, nil, "", badRequest(err)
	}
	source, err := controllerIssueSource(in)
	if err != nil {
		return model.ObjectKey{}, nil, "", err
	}
	r := in.Request
	if r.Method != http.MethodPut || r.APIVersion != controllerDeploymentAPIVersion || r.ContentType != "application/json" {
		return invalid(fmt.Errorf("request must be a JSON deployment PUT with api-version %s", controllerDeploymentAPIVersion))
	}
	if len(r.Body) == 0 || int64(len(r.Body)) > model.MaxRoutedBodyBytes {
		return invalid(errors.New("request body is empty or too large"))
	}
	input := model.Input{Method: r.Method, Path: r.Path, APIVersion: r.APIVersion, ContentType: r.ContentType, Body: r.Body}
	hash, err := input.Hash()
	if err != nil {
		return invalid(err)
	}
	deployment, err := childRequest(ctx, input)
	if err != nil || deployment.URL.EscapedPath() != r.Path {
		return invalid(errors.New("request path must be an unescaped deployment path"))
	}
	// The PUT is bound after UCP's router normalizes its routing segments, so
	// a record issued for another spelling could never bind.
	if middleware.NormalizeRoutingPath(r.Path) != r.Path {
		return invalid(errors.New("request path must use UCP's normalized planes and resourcegroups segments"))
	}
	if _, err := kubeauthz.SourceDeploymentScope(source.UID, r.Path); err != nil {
		return invalid(fmt.Errorf("%w: its name must be %q and a short alphanumeric suffix", err, kubeauthz.SourceDeploymentPrefix(source.UID)))
	}
	return source, deployment, hash, nil
}

// Issue mints a source-bound record for the verified controller. activate
// runs only after the caller is verified as the controller, so other callers
// cannot start the enforce epoch.
func (h *ControllerHost) Issue(ctx context.Context, req *http.Request, source model.ObjectKey, activate func(context.Context) error) (*model.Record, error) {
	authority, err := h.Authority()
	if err != nil {
		return nil, err
	}
	if _, ok := (controllerIdentities{component: authority.component}).Component(ctx); !ok {
		return nil, denial(v1.CodeInvalidAuthenticationInfo, req, nil)
	}
	if err := activate(ctx); err != nil {
		return nil, err
	}
	return authority.IssueSource(ctx, req, source)
}

// Preview performs DryRun issuance checks without minting a record. DryRun
// does not publish a policy generation, so it judges the configured mapping.
func (h *ControllerHost) Preview(ctx context.Context, req *http.Request, source model.ObjectKey) error {
	authority, err := h.Authority()
	if err != nil {
		return err
	}
	policy := h.plan.policy
	if snapshot := h.snapshot.Load(); snapshot != nil {
		policy = snapshot.Policy
	}
	return authority.PreviewSource(ctx, req, source, policy)
}

// Verify confirms that the controller's deployment is the one a record this
// host issued for source was bound to. It writes nothing.
func (h *ControllerHost) Verify(ctx context.Context, req *http.Request, source model.ObjectKey, recordID string) error {
	authority, err := h.Authority()
	if err != nil {
		return err
	}
	return authority.VerifySourceDeployment(ctx, req, source, recordID)
}

// VerifySourceDeployment checks that recordID is a root source record the
// controller was issued for the live source, and that its root operation was
// created for exactly the deployment req names. The record ID comes from
// editable status, so it is a lookup key only: a record of another source or
// submitter, one revoked before its deployment was routed, or one bound to
// another deployment is refused. Closed and expired records are accepted,
// since a deployment can outlive its record. A record or operation that is
// gone, for example by retention, is ExecutionRecordNotActive.
func (a *ControllerAuthority) VerifySourceDeployment(ctx context.Context, req *http.Request, source model.ObjectKey, recordID string) error {
	a.mappingFence.RLock()
	defer a.mappingFence.RUnlock()
	prov, err := a.captureSource(ctx, req, source)
	if err != nil {
		return err
	}
	store := a.authority.options.Store
	record, _, err := store.GetRecord(ctx, recordID)
	if err != nil {
		return denial(recordReadCode(err), req, err)
	}
	approval := record.Approval
	if approval.Submitter != a.component || approval.Provenance == nil || approval.ParentRecordID != "" || approval.Provenance.Source != prov.Source {
		return denial(v1.CodeAuthorizationFailed, req, errors.New("the record is not this source's controller record"))
	}
	if record.Status == model.RecordRevoked {
		return denial(v1.CodeExecutionRecordNotActive, req, errors.New("the record was revoked"))
	}
	read, err := store.GetOperation(ctx, recordID, sourceRootOperationID(recordID))
	if err != nil {
		return denial(recordReadCode(err), req, err)
	}
	if !strings.EqualFold(read.Operation.Approval.ResourceID, req.URL.Path) {
		return denial(v1.CodeAuthorizationFailed, req, errors.New("the record was bound to another deployment"))
	}
	return nil
}

// PreviewSource runs IssueSource's checks against policy without writing: the
// caller, source and namespace checks, request binding, then the same
// read-only planning as issuance (deployment preflight, cloud scope and user
// policy), admission of the expanded targets and, for a missing source group,
// the user-policy check issuance makes before creating it. It does not create
// the group, check the published mapping or mint a record. It is DryRun's
// would-deny signal and grants nothing; a successful preview is recorded in
// the host's PreviewCoverage, which dryRun alone consults.
func (a *ControllerAuthority) PreviewSource(ctx context.Context, req *http.Request, source model.ObjectKey, policy *authz.NamespacePolicy) error {
	a.mappingFence.RLock()
	defer a.mappingFence.RUnlock()
	prov, err := a.captureSource(ctx, req, source)
	if err != nil {
		return err
	}
	inputs, err := a.sources.LoadDeploymentInputs(ctx, prov)
	if err != nil {
		return sourceLoadError(err, func(code string) error { return denial(code, req, err) })
	}
	targets, err := inputs.NamespaceTargets()
	if err != nil {
		return denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if policy == nil {
		return denial(v1.CodeAuthorizationUnavailable, req, errors.New("namespace policy is not compiled"))
	}
	if decision := policy.Check(prov.Namespace.Name, "controller/reconcile", targets); !decision.Allowed {
		return deny(v1.CodeAuthorizationFailed, "controller/reconcile", decision.Target, nil)
	}
	if err := bindControllerDeployment(req, inputs); err != nil {
		return badRequest(err)
	}
	rootInput, err := rootInputHash(req)
	if err != nil {
		return denial(v1.CodeOperationInputMismatch, req, err)
	}
	ctx = context.WithValue(ctx, controllerSourceKey{}, prov)
	approval, expires, _, err := a.authority.plan(ctx, req, a.component, &prov)
	if err != nil {
		return err
	}
	approval.RootInputHash = rootInput
	if err := a.checkApprovalSource(approval); err != nil {
		return err
	}
	if err := checkApprovalTargets(policy, approval); err != nil {
		return err
	}
	if a.groups != nil {
		// Issuance creates a missing group only if user policy allows it.
		if err := a.groups.Preview(ctx, inputs.Scope, a.authorizeGroupCreate); err != nil {
			if _, ok := errors.AsType[*authz.DeniedError](err); ok {
				return err
			}
			return denial(v1.CodeAuthorizationUnavailable, req, fmt.Errorf("check source resource group: %w", err))
		}
	}
	a.coverage.add(previewEntry{approval: approval, expires: expires, deployment: req.URL.Path, group: inputs.Scope, source: prov.Source.UID})
	return nil
}

// controlPlaneSourceDenied refuses a reserved controller source namespace,
// naming the admission rule an AdmissionPolicyDenied response requires.
func controlPlaneSourceDenied(target string) error {
	return &authz.DeniedError{Code: v1.CodeAdmissionPolicyDenied, Action: "controller/reconcile", Target: target, Rule: authz.RuleControlPlaneNamespace}
}

// captureSource runs the caller and source checks shared by IssueSource and
// PreviewSource. Control-plane source namespaces are refused before the live
// source is read. The caller holds mappingFence.
func (a *ControllerAuthority) captureSource(ctx context.Context, req *http.Request, source model.ObjectKey) (model.Provenance, error) {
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
		return model.Provenance{}, controlPlaneSourceDenied(req.URL.Path)
	}
	prov, err := a.sources.CaptureSource(ctx, source)
	if err != nil {
		return model.Provenance{}, sourceLoadError(err, func(code string) error { return denial(code, req, err) })
	}
	if prov.Source != source {
		return model.Provenance{}, denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("live reader returned another source"))
	}
	return prov, nil
}

// controllerSourceWork binds controller work to its live source before the
// deployment engine preflights it. The deployment must target the template's
// scope and carry exactly the template's normalized deployment, so a record
// can approve only what the source names.
type controllerSourceWork struct {
	inner   WorkResolver
	sources ControllerSourceReader
}

func (w controllerSourceWork) Expand(ctx context.Context, req *http.Request) (DeploymentPlan, error) {
	prov, ok := ControllerSourceFromContext(ctx)
	if !ok {
		return DeploymentPlan{}, errControllerWorkUnavailable
	}
	inputs, err := w.sources.LoadDeploymentInputs(ctx, prov)
	if err != nil {
		return DeploymentPlan{}, fmt.Errorf("load controller source inputs: %w", err)
	}
	if err := bindControllerDeployment(req, inputs); err != nil {
		return DeploymentPlan{}, err
	}
	if w.inner == nil {
		return DeploymentPlan{}, fmt.Errorf("%w: deployment preflight is not configured", ErrAdapterUnavailable)
	}
	return w.inner.Expand(ctx, req)
}

func (w controllerSourceWork) Callback(ctx context.Context, work CallbackWork) (WorkBounds, []authorization.Check, error) {
	if _, ok := ControllerSourceFromContext(ctx); !ok {
		return WorkBounds{}, nil, errControllerWorkUnavailable
	}
	if w.inner == nil {
		return WorkBounds{}, nil, fmt.Errorf("%w: deployment preflight is not configured", ErrAdapterUnavailable)
	}
	return w.inner.Callback(ctx, work)
}

// bindControllerDeployment requires the deployment PUT to target the source's
// scope and carry the source's normalized deployment. The body is restored.
func bindControllerDeployment(req *http.Request, inputs kubeauthz.DeploymentInputs) error {
	if req == nil || req.URL == nil || req.Method != http.MethodPut || req.URL.EscapedPath() != req.URL.Path {
		return ErrMalformedDeployment
	}
	index := strings.Index(strings.ToLower(req.URL.Path), controllerDeploymentsSegment)
	if index <= 0 || inputs.Scope == "" || !strings.EqualFold(req.URL.Path[:index], inputs.Scope) {
		return fmt.Errorf("%w: deployment scope is not the source's scope", ErrMalformedDeployment)
	}
	if req.Body == nil {
		return ErrMalformedDeployment
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, model.MaxRoutedBodyBytes+1))
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil || int64(len(body)) > model.MaxRoutedBodyBytes {
		return ErrMalformedDeployment
	}
	want, err := json.Marshal(inputs.Deployment)
	if err == nil {
		want, err = model.CanonicalJSON(want)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMalformedDeployment, err)
	}
	got, err := model.CanonicalJSON(body)
	if err != nil || !bytes.Equal(got, want) {
		return fmt.Errorf("%w: deployment is not the source's deployment", ErrMalformedDeployment)
	}
	return nil
}

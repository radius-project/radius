// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// PreflightClient asks the deployment engine to expand a deployment without
// side effects. preflight.Client implements it.
type PreflightClient interface {
	Preflight(ctx context.Context, deploymentPath string, body []byte) (*preflight.Result, error)
}

// PreflightResolver is the production WorkResolver Expand. It sends the exact
// deployment body to the deployment engine's preflight endpoint and approves
// only the complete expansion it returns, bound to both the input and the
// expansion digest. It does not resolve callbacks or nested deployments.
type PreflightResolver struct {
	clients  map[string]PreflightClient
	unusable map[string]bool
	now      func() time.Time
}

// NewPreflightResolver returns a resolver that uses clients, keyed by radius
// plane name, to preflight deployments in that plane. A deployment in any
// other plane is denied.
func NewPreflightResolver(clients map[string]PreflightClient, now func() time.Time) (*PreflightResolver, error) {
	if len(clients) == 0 || now == nil {
		return nil, errors.New("preflight resolver requires a client and a clock")
	}
	out := make(map[string]PreflightClient, len(clients))
	for plane, client := range clients {
		if !ValidPlaneName(plane) || client == nil {
			return nil, fmt.Errorf("invalid preflight client for plane %q", plane)
		}
		key := strings.ToLower(plane)
		if _, ok := out[key]; ok {
			return nil, fmt.Errorf("duplicate preflight client for plane %q", plane)
		}
		out[key] = client
	}
	return &PreflightResolver{clients: out, now: now}, nil
}

// WithUnusablePlanes records radius planes whose deployment engine endpoint UCP
// cannot use. A deployment in one of them fails with ErrAdapterUnavailable, even
// if another client has the same name, and the error does not include the
// endpoint.
func (r *PreflightResolver) WithUnusablePlanes(planes ...string) *PreflightResolver {
	if r.unusable == nil {
		r.unusable = map[string]bool{}
	}
	for _, plane := range planes {
		r.unusable[strings.ToLower(plane)] = true
	}
	return r
}

// ValidPlaneName reports whether name is a radius plane name that a deployment
// path Expand accepts can name.
func ValidPlaneName(name string) bool { return namePattern.MatchString(name) }

// ExpandOnly reports that the resolver expands only complete root deployments.
// It cannot resolve callbacks, and it cannot prove that a nested deployment is
// a subset of its parent's approved expansion: the expansion digest covers the
// deployment's own ID and operation tree, so a genuine child never matches its
// parent. The runtime therefore does not count it as the workCallback or
// workNested adapter.
func (*PreflightResolver) ExpandOnly() bool { return true }

// Callback is not implemented by preflight; callbacks fail closed.
func (*PreflightResolver) Callback(context.Context, *http.Request) (WorkBounds, []authorization.Check, error) {
	return WorkBounds{}, nil, fmt.Errorf("preflight resolver does not resolve callbacks: %w", ErrAdapterUnavailable)
}

const preflightAPIVersion = "api-version=2020-10-01"

// ErrUnsupportedDeploymentVersion matches an Expand error for an unsupported
// deployment API version, before any preflight call.
var ErrUnsupportedDeploymentVersion = errors.New("preflight requires exactly " + preflightAPIVersion)

// ErrMalformedDeployment matches an Expand error for a deployment body that UCP
// rejects locally, before any preflight call.
var ErrMalformedDeployment = errors.New("the deployment is not a supported inline incremental deployment")

// ErrPlanScope means a complete expansion cannot fit one execution approval.
var ErrPlanScope = errors.New("preflight must name exactly one application and one environment")

// ErrUnboundCredentialWrite rejects resource writes whose credential references
// cannot yet be authorized from the preflight contract.
var ErrUnboundCredentialWrite = errors.New("preflight cannot approve gateway, Bicep settings or Terraform settings writes until credential-reference permission checks are available")

// ErrUnboundPropertyWrite rejects writes with unresolved semantic reference checks.
var ErrUnboundPropertyWrite = errors.New("preflight cannot approve writes with property references until semantic reference permission checks are available")

// PreflightIncompleteError reports a deterministic expansion failure. Reason is
// the engine's validated reason code, never its free-form detail or resource ID.
type PreflightIncompleteError struct {
	Reason string
}

// Error implements error.
func (e *PreflightIncompleteError) Error() string {
	return fmt.Sprintf("the deployment cannot be authorized before execution: preflight is incomplete (%s); provide concrete deployment inputs", e.Reason)
}

// UnusablePlaneError is the Expand error for a deployment in a radius plane
// that has no deployment engine endpoint UCP can use, because none is
// configured or the configured one is unusable. It matches
// ErrAdapterUnavailable. Its message names only the plane, never the endpoint,
// so the authority can return it to the caller.
type UnusablePlaneError struct {
	// Plane is the plane name from the deployment path.
	Plane string
}

// Error implements error.
func (e *UnusablePlaneError) Error() string {
	return fmt.Sprintf("plane %q has no deployment engine endpoint UCP can use for preflight: %s", e.Plane, ErrAdapterUnavailable)
}

// Is matches ErrAdapterUnavailable.
func (e *UnusablePlaneError) Is(target error) bool { return target == ErrAdapterUnavailable }

var (
	namePattern       = regexp.MustCompile(`^[A-Za-z0-9_.()-]{1,90}$`)
	actionNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
	deploymentPattern = regexp.MustCompile(`(?i)^/planes/radius/([^/]+)/resourcegroups/([^/]+)/providers/microsoft\.resources/deployments/([^/]+)$`)
)

// Expand preflights the deployment PUT in req and returns the work it
// approves. Any incomplete, unknown or inconsistent result denies.
func (r *PreflightResolver) Expand(ctx context.Context, req *http.Request) (DeploymentPlan, error) {
	now := r.now()
	path := req.URL.EscapedPath()
	match := deploymentPattern.FindStringSubmatch(path)
	if req.Method != http.MethodPut || path != req.URL.Path || match == nil ||
		!namePattern.MatchString(match[1]) || !namePattern.MatchString(match[2]) || !namePattern.MatchString(match[3]) {
		return DeploymentPlan{}, errors.New("preflight approves only radius-plane deployment PUTs")
	}
	if req.URL.RawQuery != preflightAPIVersion {
		return DeploymentPlan{}, ErrUnsupportedDeploymentVersion
	}
	if r.unusable[strings.ToLower(match[1])] {
		return DeploymentPlan{}, &UnusablePlaneError{Plane: match[1]}
	}
	client, ok := r.clients[strings.ToLower(match[1])]
	if !ok {
		return DeploymentPlan{}, &UnusablePlaneError{Plane: match[1]}
	}
	body, err := readBody(req)
	if err != nil {
		return DeploymentPlan{}, err
	}
	input, err := preflight.ParseInput(body)
	if err != nil {
		return DeploymentPlan{}, fmt.Errorf("%w: %w", ErrMalformedDeployment, err)
	}

	// Preflight is UCP's own call, not routed work for an operation.
	result, err := client.Preflight(context.WithValue(ctx, routedOperationKey{}, nil), path, body)
	if err != nil {
		return DeploymentPlan{}, err
	}
	if result.InputDigest != input.Digest {
		return DeploymentPlan{}, errors.New("deployment engine preflight input digest does not match the request")
	}
	if !sameFold(result.SecureParameterNames, input.SecureParameterNames) {
		return DeploymentPlan{}, errors.New("deployment engine preflight secure parameters do not match the request")
	}
	if !result.Complete {
		return DeploymentPlan{}, &PreflightIncompleteError{Reason: incompleteReason(result.Deployment.Operations)}
	}
	scope := path[:len(path)-len("/providers/microsoft.resources/deployments/")-len(match[3])]
	if !model.SameID(result.Deployment.ID, path) || !model.SameID(result.Deployment.Scope, scope) {
		return DeploymentPlan{}, errors.New("deployment engine preflight describes another deployment")
	}

	e := expansion{seen: map[Route]bool{}}
	e.add(Route{Method: http.MethodPut, Path: path})
	if err := e.operations(result.Deployment.Operations); err != nil {
		return DeploymentPlan{}, err
	}
	if len(e.applications) != 1 || len(e.environments) != 1 {
		return DeploymentPlan{}, ErrPlanScope
	}
	return DeploymentPlan{
		Bounds: WorkBounds{
			Application: e.applications[0], Environment: e.environments[0],
			TemplateDigest: input.Digest, ExpansionDigest: result.ExpansionDigest,
		},
		Requests:  e.routes,
		Reads:     e.reads,
		ExpiresAt: now.Add(DefaultLifetime),
	}, nil
}

func incompleteReason(ops []preflight.Operation) string {
	for _, op := range ops {
		if op.Unknown != nil {
			return op.Unknown.Reason
		}
		for _, ref := range op.References {
			if ref.Unknown != nil {
				return ref.Unknown.Reason
			}
		}
		if reason := incompleteReason(op.Children); reason != "" {
			return reason
		}
	}
	return ""
}

func readBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, fmt.Errorf("%w: deployment request has no body", ErrMalformedDeployment)
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, model.MaxRoutedBodyBytes+1))
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > model.MaxRoutedBodyBytes {
		return nil, fmt.Errorf("%w: deployment request body is too large", ErrMalformedDeployment)
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

type expansion struct {
	routes       []Route
	reads        []Route
	seen         map[Route]bool
	applications []string
	environments []string
}

// add records a planned request once. GETs are read prerequisites; every
// other method is an executable route.
func (e *expansion) add(route Route) {
	if e.seen[route] {
		return
	}
	e.seen[route] = true
	if route.Method == http.MethodGet {
		e.reads = append(e.reads, route)
		return
	}
	e.routes = append(e.routes, route)
}

var kindMethods = map[string]string{
	preflight.KindWrite:            http.MethodPut,
	preflight.KindRead:             http.MethodGet,
	preflight.KindAction:           http.MethodPost,
	preflight.KindNestedDeployment: http.MethodPut,
}

func (e *expansion) operations(ops []preflight.Operation) error {
	for _, op := range ops {
		method, ok := kindMethods[op.Kind]
		if !ok {
			return fmt.Errorf("preflight operation %q has unapprovable kind %q", op.OperationID, op.Kind)
		}
		if op.Unknown != nil || op.ID == nil || op.Method == nil || *op.Method != method {
			return fmt.Errorf("preflight operation %q is not a concrete %s", op.OperationID, method)
		}
		id, err := e.target(*op.ID)
		if err != nil {
			return err
		}
		if op.Kind == preflight.KindWrite {
			switch strings.ToLower(id.Type()) {
			case "applications.core/gateways", "radius.core/bicepsettings", "radius.core/terraformsettings":
				return ErrUnboundCredentialWrite
			}
		}
		if op.Type != nil && !model.SameID(*op.Type, id.Type()) {
			return fmt.Errorf("preflight operation %q type does not match its target", op.OperationID)
		}
		if (op.ActionName != nil) != (op.Kind == preflight.KindAction) {
			return fmt.Errorf("preflight operation %q has an unexpected action name", op.OperationID)
		}
		if op.Kind != preflight.KindNestedDeployment && len(op.Children) > 0 {
			return fmt.Errorf("preflight operation %q has unexpected children", op.OperationID)
		}
		route := Route{Method: method, Path: *op.ID}
		if op.Kind == preflight.KindAction {
			if route.Path, err = actionPath(*op.ID, *op.ActionName); err != nil {
				return err
			}
		}
		if op.Kind == preflight.KindNestedDeployment && !model.SameID(id.Type(), "Microsoft.Resources/deployments") {
			return fmt.Errorf("preflight nested deployment %q is not a deployment", op.OperationID)
		}
		e.add(route)
		for _, ref := range op.References {
			if ref.Kind == preflight.ReferenceProperty {
				if err := e.property(op, ref); err != nil {
					return err
				}
				continue
			}
			if err := e.reference(ref); err != nil {
				return err
			}
		}
		if err := e.operations(op.Children); err != nil {
			return err
		}
	}
	return nil
}

func (e *expansion) reference(ref preflight.Reference) error {
	if ref.Kind == preflight.ReferenceDependency {
		// A dependency orders work the expansion already lists; it needs no
		// route of its own, but a named target must still be well formed.
		if ref.ID != nil {
			_, err := e.target(*ref.ID)
			return err
		}
		return nil
	}
	if ref.ID == nil {
		return fmt.Errorf("preflight %s reference has no target", ref.Kind)
	}
	if _, err := e.target(*ref.ID); err != nil {
		return err
	}
	switch ref.Kind {
	case preflight.ReferenceRead:
		if ref.ActionName != nil {
			return errors.New("preflight read reference has an action name")
		}
		e.add(Route{Method: http.MethodGet, Path: *ref.ID})
	case preflight.ReferenceAction:
		if ref.ActionName == nil {
			return errors.New("preflight action reference has no action name")
		}
		path, err := actionPath(*ref.ID, *ref.ActionName)
		if err != nil {
			return err
		}
		e.add(Route{Method: http.MethodPost, Path: path})
	default:
		return fmt.Errorf("preflight reference has unapprovable kind %q", ref.Kind)
	}
	return nil
}

// property rejects writes until the preflight contract can resolve all
// semantic reference checks, not just report resource IDs from the body.
func (e *expansion) property(op preflight.Operation, ref preflight.Reference) error {
	if op.Kind != preflight.KindWrite {
		return fmt.Errorf("preflight operation %q has a property reference but is not a write", op.OperationID)
	}
	if ref.Unknown != nil || ref.ID == nil || ref.Path == nil || ref.ActionName != nil {
		return fmt.Errorf("preflight operation %q has an unresolved property reference", op.OperationID)
	}
	if !strings.HasPrefix(strings.ToLower(*ref.ID), "/planes/radius/") {
		return fmt.Errorf("preflight property reference %q is outside the radius plane", *ref.ID)
	}
	if _, err := e.target(*ref.ID); err != nil {
		return err
	}
	return ErrUnboundPropertyWrite
}

// target validates a concrete UCP resource ID and records it if it names an
// application or environment.
func (e *expansion) target(id string) (resources.ID, error) {
	if !strings.HasPrefix(strings.ToLower(id), "/planes/") || strings.ContainsAny(id, "%?#") ||
		strings.ContainsFunc(id, isSpace) || strings.Contains(id, "//") || strings.HasSuffix(id, "/") {
		return resources.ID{}, fmt.Errorf("preflight target %q is not a canonical UCP resource ID", id)
	}
	parsed, err := resources.ParseResource(id)
	if err != nil || !parsed.IsResource() {
		return resources.ID{}, fmt.Errorf("preflight target %q is not a UCP resource ID", id)
	}
	if _, err := authorization.ScopeContains(id, id); err != nil {
		return resources.ID{}, err
	}
	switch strings.ToLower(parsed.Type()) {
	case "applications.core/applications", "radius.core/applications":
		e.applications = appendFold(e.applications, id)
	case "applications.core/environments", "radius.core/environments":
		e.environments = appendFold(e.environments, id)
	}
	return parsed, nil
}

func actionPath(id, action string) (string, error) {
	if !actionNamePattern.MatchString(action) {
		return "", fmt.Errorf("preflight action name %q is invalid", action)
	}
	return id + "/" + action, nil
}

func isSpace(r rune) bool {
	return r <= ' ' || r == 0x7f || r == 0x85 || r == 0xa0 || r == 0x2028 || r == 0x2029
}

func appendFold(values []string, value string) []string {
	for _, v := range values {
		if model.SameID(v, value) {
			return values
		}
	}
	return append(values, value)
}

func sameFold(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(name string) (string, bool) {
		if name == "" {
			return "", false
		}
		for i := range len(name) {
			if name[i] > 0x7f {
				return "", false
			}
		}
		return strings.ToLower(name), true
	}
	remaining := make(map[string]struct{}, len(b))
	for _, name := range b {
		folded, valid := key(name)
		if !valid {
			return false
		}
		if _, exists := remaining[folded]; exists {
			return false
		}
		remaining[folded] = struct{}{}
	}
	for _, name := range a {
		folded, valid := key(name)
		if !valid {
			return false
		}
		if _, exists := remaining[folded]; !exists {
			return false
		}
		delete(remaining, folded)
	}
	return true
}

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/delegation"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
)

// PreflightClient asks the deployment engine to expand a deployment without
// side effects. preflight.Client implements it.
type PreflightClient interface {
	Preflight(ctx context.Context, deploymentPath string, body []byte, azure []preflight.AzureTarget) (*preflight.Result, error)
}

// AzureMetadata reads, with the credential UCP has registered for Azure, the
// subscription and resource group metadata the deployment engine needs to
// preflight a deployment scoped to that resource group. The engine has no
// credential before a lease, so UCP reads it and sends it with the preflight.
type AzureMetadata interface {
	Lookup(ctx context.Context, subscriptionID, resourceGroupName string) (preflight.AzureTarget, error)
}

// ErrAzureMetadataUnavailable means UCP could not read the Azure metadata a
// deployment's preflight needs, so it did not preflight the deployment.
var ErrAzureMetadataUnavailable = errors.New("UCP could not read the Azure subscription and resource group the deployment names")

// azureMetadataRounds bounds how many times Expand preflights again after the
// engine names Azure pairs it needs.
const azureMetadataRounds = 3

// lookupGate requires deployment write permission before preflight reads
// Azure metadata or stored recipe registrations on behalf of the caller.
type lookupGate func(ctx context.Context) error

type lookupGateKey struct{}

func withLookupGate(ctx context.Context, gate lookupGate) context.Context {
	return context.WithValue(ctx, lookupGateKey{}, gate)
}

// lookupGateError is a gate's denial, returned unchanged by Issue.
type lookupGateError struct{ err error }

func (e *lookupGateError) Error() string { return e.err.Error() }
func (e *lookupGateError) Unwrap() error { return e.err }

func checkLookup(ctx context.Context, unavailable error) error {
	gate, _ := ctx.Value(lookupGateKey{}).(lookupGate)
	if gate == nil {
		return fmt.Errorf("%w: no authorization gate for the lookup", unavailable)
	}
	if err := gate(ctx); err != nil {
		return &lookupGateError{err: err}
	}
	return nil
}

// azureLookups is the Azure metadata one Expand has read, in order. It reads
// a pair only after the Authority's gate authorizes the caller, once.
type azureLookups struct {
	resolver *PreflightResolver
	gated    bool
	targets  []preflight.AzureTarget
}

func (l *azureLookups) has(pair preflight.AzureScope) bool {
	return slices.ContainsFunc(l.targets, func(target preflight.AzureTarget) bool { return target.Scope().SameScope(pair) })
}

// add reads pair's metadata with the environment's Azure credential.
func (l *azureLookups) add(ctx context.Context, pair preflight.AzureScope) error {
	if l.resolver.azure == nil {
		return ErrAzureMetadataUnavailable
	}
	if !l.gated {
		if err := checkLookup(ctx, ErrAzureMetadataUnavailable); err != nil {
			return err
		}
		l.gated = true
	}
	target, err := l.resolver.azure.Lookup(ctx, pair.SubscriptionID, pair.ResourceGroupName)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAzureMetadataUnavailable, err)
	}
	if target.Scope() != pair {
		return fmt.Errorf("%w: the lookup described another resource group", ErrAzureMetadataUnavailable)
	}
	l.targets = append(l.targets, target)
	return nil
}

// PreflightResolver is the production WorkResolver. Expand sends the exact
// deployment body to the deployment engine's preflight endpoint and approves
// only the complete expansion it returns, bound to both the input and the
// expansion digest. Callback resolves a request anchored to a root operation
// UCP created for an approved deployment: its bounds are the record's own,
// and a write body must carry only approved property references. It
// does not resolve the bounds of a nested record for its parent's own work.
type PreflightResolver struct {
	clients  map[string]PreflightClient
	unusable map[string]bool
	catalog  *authorization.Catalog
	now      func() time.Time
	azure    AzureMetadata
	registry delegation.Registry
}

// NewPreflightResolver returns a resolver that uses clients, keyed by radius
// plane name, to preflight deployments in that plane. A deployment in any
// other plane is denied. catalog derives the semantic checks of property
// references.
func NewPreflightResolver(clients map[string]PreflightClient, catalog *authorization.Catalog, now func() time.Time) (*PreflightResolver, error) {
	if len(clients) == 0 || catalog == nil || now == nil {
		return nil, errors.New("preflight resolver requires a client, a catalog and a clock")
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
	return &PreflightResolver{clients: out, catalog: catalog, now: now}, nil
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

// WithAzureMetadata sets how the resolver reads the Azure metadata of a
// deployment whose provider configuration names an Azure resource group.
// Without it such a deployment is denied before preflight.
func (r *PreflightResolver) WithAzureMetadata(lookup AzureMetadata) *PreflightResolver {
	r.azure = lookup
	return r
}

// WithDelegationRegistry supplies the server-owned registrations for grouped provisioning.
func (r *PreflightResolver) WithDelegationRegistry(registry delegation.Registry) *PreflightResolver {
	r.registry = registry
	return r
}

// ValidPlaneName reports whether name is a radius plane name that a deployment
// path Expand accepts can name.
func ValidPlaneName(name string) bool { return namePattern.MatchString(name) }

// RootExpansionOnly reports that Expand resolves only complete deployments.
// It cannot prove that a nested record for its parent's own work, issued
// through IssueNested, is a subset of the parent's approved expansion: the
// expansion digest covers the deployment's own ID and operation tree, so a
// genuine child never matches its parent. The runtime therefore does not
// count it as the workNested adapter. A planned nested deployment PUT is
// still bound as a callback, with its own pinned expansion.
func (*PreflightResolver) RootExpansionOnly() bool { return true }

// Callback resolves work.Request, a request made under work.Anchor, an
// operation of work.Record whose lease the authority verified the caller
// holds: the root operation for a submitter's callback, or the parent of a
// provider's child. Its bounds are always the record's approved bounds, never
// the request's. A request with a body, and every PUT, must send a canonical
// body approved for its route (see checkApprovedBodyWith). A PUT body must
// carry exactly the record's property references for the target (or a subset
// when the route has several approved bodies), whose semantic checks are the
// extra checks; any other body must carry no resource IDs. A write of an
// environment that declares a cloud also checks credential use on that
// cloud's trusted plane, and a credential field of a gateway or settings write
// may name only a secret approved for it. The caller still requires the route
// to be planned.
func (r *PreflightResolver) Callback(ctx context.Context, work CallbackWork) (WorkBounds, []authorization.Check, error) {
	req := work.Request
	if work.Record == nil || work.Anchor == nil || req == nil || req.URL == nil || work.Anchor.RecordID != work.Record.ID {
		return WorkBounds{}, nil, errors.New("callback is not anchored to an operation of its record")
	}
	path := req.URL.EscapedPath()
	if path != req.URL.Path {
		return WorkBounds{}, nil, errors.New("callback path must not be escaped")
	}
	write := req.Method == http.MethodPut || req.Method == http.MethodPatch
	if write {
		if _, err := resources.ParseResource(path); err != nil {
			return WorkBounds{}, nil, err
		}
	}
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = readBody(req); err != nil {
			return WorkBounds{}, nil, err
		}
	}
	approval := work.Record.Approval
	refs := sourceReferences(approval.PropertyReferences, path)
	if err := checkApprovedBodyWith(ctx, approval.Bodies, req.Method, path, body, work.Outputs); err != nil {
		return WorkBounds{}, nil, fmt.Errorf("%w: %w", ErrUnplannedBody, err)
	}
	if err := checkBodyReferences(req.Method, path, body, approval.PropertyReferences, len(routeBodies(approval.Bodies, req.Method, path)) <= 1); err != nil {
		return WorkBounds{}, nil, fmt.Errorf("%w: %w", ErrUnplannedBody, err)
	}
	if err := checkCredentialFields(path, body, refs); err != nil {
		return WorkBounds{}, nil, fmt.Errorf("%w: %w", ErrUnplannedBody, err)
	}
	var extra []authorization.Check
	if req.Method == http.MethodPut {
		var err error
		if extra, _, err = propertyChecks(r.catalog, refs); err != nil {
			return WorkBounds{}, nil, err
		}
	}
	if !write {
		return approvedBounds(approval), extra, nil
	}
	extra = append(extra, cloudCredentialChecks(path, body)...)
	if len(bytes.TrimSpace(body)) > 0 {
		var actual map[string]any
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.UseNumber()
		if err := decoder.Decode(&actual); err != nil {
			return WorkBounds{}, nil, fmt.Errorf("%w: invalid resource body", ErrUnplannedBody)
		}
		// Typed fields can carry IDs the preflight string scanner does not
		// recognize. Check the actual body, not only its reported references.
		for name, properties := range actual {
			if !model.SameID(name, "properties") {
				continue
			}
			checks, err := r.catalog.ReferenceChecks(req.Method, path, map[string]any{"properties": properties}, authorization.ReferenceOptions{CloudPlanes: cloudPlanes})
			if err != nil {
				return WorkBounds{}, nil, fmt.Errorf("%w: invalid typed resource reference: %w", ErrUnplannedBody, err)
			}
			for _, check := range checks {
				if !slices.Contains(extra, check) {
					return WorkBounds{}, nil, fmt.Errorf("%w: typed resource reference is not approved", ErrUnplannedBody)
				}
			}
		}
	}
	return approvedBounds(approval), extra, nil
}

// credentialFields describes credential references in gateway and settings
// writes. "*" matches any dictionary key.
var credentialFields = map[string]struct {
	path       []string
	targetType string
}{
	"applications.core/gateways":    {[]string{"properties", "tls", "certificateFrom"}, "Applications.Core/secretStores"},
	"radius.core/bicepsettings":     {[]string{"properties", "registryAuthentications", "*", "basicAuthSecretId"}, "Radius.Security/secrets"},
	"radius.core/terraformsettings": {[]string{"properties", "terraformrc", "credentials", "*", "secret"}, "Radius.Security/secrets"},
}

// checkCredentialFields requires every secret a gateway or settings body at
// path names in a credential field to be one of refs, the property references
// approved for the write. The providers decode members case-insensitively, so
// every case variant of each member is inspected. A credential field that is
// not a string or null is refused.
func checkCredentialFields(path string, body []byte, refs []model.PropertyReference) error {
	id, err := resources.ParseResource(path)
	if err != nil {
		return nil
	}
	fields, ok := credentialFields[strings.ToLower(id.Type())]
	if !ok {
		return nil
	}
	raws := []json.RawMessage{body}
	for _, name := range fields.path {
		raws = jsonMembers(raws, name)
	}
	values := make([]string, len(raws))
	for i, raw := range raws {
		if err := json.Unmarshal(raw, &values[i]); err != nil {
			return errors.New("a credential field is not a resource ID")
		}
	}
	for _, value := range values {
		if value != "" && !slices.ContainsFunc(refs, func(ref model.PropertyReference) bool { return model.SameID(ref.Target, value) }) {
			return errors.New("a credential field names a secret that is not approved for the write")
		}
	}
	return nil
}

// jsonMembers returns the values of the members of the objects in raws whose
// names equal name in any case; "*" matches every member. Other values are
// skipped.
func jsonMembers(raws []json.RawMessage, name string) []json.RawMessage {
	var values []json.RawMessage
	for _, raw := range raws {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil {
			continue
		}
		for key, value := range object {
			if name == "*" || model.SameID(key, name) {
				values = append(values, value)
			}
		}
	}
	return values
}

// isEnvironmentType reports whether typ is an environment type, whose
// properties.providers declares the clouds it uses.
func isEnvironmentType(typ string) bool {
	return model.SameID(typ, "Applications.Core/environments") || model.SameID(typ, "Radius.Core/environments")
}

// isApplicationType reports whether typ is an application type.
func isApplicationType(typ string) bool {
	return model.SameID(typ, "Applications.Core/applications") || model.SameID(typ, "Radius.Core/applications")
}

// cloudCredentialChecks returns credential use on the trusted plane of each
// cloud an environment body at path declares, sorted. The providers decode
// properties, providers, azure and aws by exact member name, but a body may
// also carry case variants the scanner does not refuse. Every variant is
// therefore inspected, so the one the provider keeps is always among them and
// the answer never depends on map order: a cloud declared under any variant
// requires its check.
func cloudCredentialChecks(path string, body []byte) []authorization.Check {
	id, err := resources.ParseResource(path)
	if err != nil || !isEnvironmentType(id.Type()) {
		return nil
	}
	providers := jsonMembers(jsonMembers([]json.RawMessage{body}, "properties"), "providers")
	var checks []authorization.Check
	for _, cloud := range []struct{ name, namespace string }{{"aws", "AWS"}, {"azure", "Azure"}} {
		if len(jsonMembers(providers, cloud.name)) > 0 {
			checks = append(checks, authorization.Check{Permission: "System." + cloud.namespace + "/credentials/use/action", Target: cloudPlanes[cloud.name]})
		}
	}
	return checks
}

const preflightAPIVersion = "api-version=2020-10-01"

// ErrUnsupportedDeploymentVersion matches an Expand error for an unsupported
// deployment API version, before any preflight call.
var ErrUnsupportedDeploymentVersion = errors.New("preflight requires exactly " + preflightAPIVersion)

// ErrMalformedDeployment matches an Expand error for a deployment body that UCP
// rejects locally, before any preflight call.
var ErrMalformedDeployment = errors.New("the deployment is not a supported inline incremental deployment")

// ErrApplicationNotFound means a deployment references an existing
// application that does not exist, so it has no environment to bind.
var ErrApplicationNotFound = errors.New("the deployment's existing application does not exist")

// ErrApplicationEnvironment means an existing application's stored record
// names no environment the deployment can be bound to.
var ErrApplicationEnvironment = errors.New("the deployment's existing application names no environment")

// ErrUnboundPropertyWrite rejects writes with unresolved semantic reference checks.
var ErrUnboundPropertyWrite = errors.New("preflight cannot approve writes with property references until semantic reference permission checks are available")

// ErrUnreportedBody means the engine did not report the exact body of a
// write or nested deployment, so UCP cannot bind that request's values.
var ErrUnreportedBody = errors.New("preflight must report the exact request body of every write and nested deployment")

// ErrRuntimeSlot means a reported body has a value the engine resolves only
// while it runs that UCP cannot check against an approved output: its source
// is not a write the operation depends on at the same level, or not one on
// the Radius plane, whose responses UCP observes.
var ErrRuntimeSlot = errors.New("preflight reports a body value resolved at run time from a source UCP cannot verify")

// checkApprovedBody reports whether body is an approved body of the request
// method on path. bodies pin, for each planned route that carries one, the
// digest of the body the deployment engine reported when UCP approved the
// work, with secure and runtime values masked. A request whose route has
// approved bodies must match one of them once the values at its secure and
// runtime paths are masked the same way; a missing or extra masked value is a
// mismatch. Each runtime value must also be the output evidence names for
// its slot; with nil evidence, no body with slots matches. A PUT must always
// have an approved body. Any other request may carry only an empty body or an
// empty JSON object. The error never quotes the body.
func checkApprovedBody(bodies []model.ApprovedBody, method, path string, body []byte) error {
	return checkApprovedBodyWith(context.Background(), bodies, method, path, body, nil)
}

// checkApprovedBodyWith is checkApprovedBody with the evidence of the
// record's callback operations; see checkSlots.
func checkApprovedBodyWith(ctx context.Context, bodies []model.ApprovedBody, method, path string, body []byte, evidence outputEvidence) error {
	routed := routeBodies(bodies, method, path)
	if len(routed) == 0 {
		if method != http.MethodPut && emptyBody(body) {
			return nil
		}
		return errors.New("the request body was not reported when the work was approved")
	}
	if _, err := preflight.Canonical(body); err != nil {
		return errors.New("the request body is not canonical JSON")
	}
	var slotErr error
	for _, approved := range routed {
		if !matchesBody(approved, body) {
			continue
		}
		if slotErr = checkSlots(ctx, approved, body, evidence); slotErr == nil {
			return nil
		}
	}
	if slotErr != nil {
		return slotErr
	}
	return errors.New("the request body differs from the body approved for its route")
}

// stepDigest returns the digest that identifies a callback body's step on its
// route: the digest of the approved body it matches, so a changed secure value
// is the same step, or else the digest of its canonical form. An empty body
// has none.
func stepDigest(bodies []model.ApprovedBody, method, path string, body []byte) (string, error) {
	for _, approved := range routeBodies(bodies, method, path) {
		if matchesBody(approved, body) {
			return approved.Digest, nil
		}
	}
	if emptyBody(body) {
		return "", nil
	}
	return preflight.Digest(body)
}

// routeBodies returns the approved bodies of the request method on path.
func routeBodies(bodies []model.ApprovedBody, method, path string) []model.ApprovedBody {
	var routed []model.ApprovedBody
	for _, approved := range bodies {
		if approved.Method == method && model.SameID(approved.Target, path) {
			routed = append(routed, approved)
		}
	}
	return routed
}

// matchesBody reports whether body is approved once its secure and runtime
// values are masked.
func matchesBody(approved model.ApprovedBody, body []byte) bool {
	digest, err := preflight.MaskedSlotDigest(body, approved.SecurePaths, slotPaths(approved.Slots))
	return err == nil && digest == approved.Digest
}

// emptyBody reports whether body carries no values.
func emptyBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return true
	}
	canonical, err := preflight.Canonical(trimmed)
	return err == nil && string(canonical) == "{}"
}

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
	ctx = context.WithValue(ctx, routedOperationKey{}, nil)
	lookups := azureLookups{resolver: r}
	azureScope := ""
	if input.Azure != nil {
		// UCP first supplies the pair the deployment's provider configuration
		// names, which is the pair the engine deploys into.
		if err := lookups.add(ctx, *input.Azure); err != nil {
			return DeploymentPlan{}, err
		}
		azureScope = strings.ToLower("/planes/azure/azure/subscriptions/" + input.Azure.SubscriptionID + "/resourcegroups/" + input.Azure.ResourceGroupName)
	}
	var result *preflight.Result
	for round := 0; ; round++ {
		result, err = client.Preflight(ctx, path, body, lookups.targets)
		var required *preflight.AzureMetadataRequiredError
		if !errors.As(err, &required) {
			break
		}
		// The engine names the further pairs it needs. UCP reads each new
		// one and preflights again with all of them, a bounded number of
		// times; only the environment's credential limits the pairs.
		fresh := slices.DeleteFunc(slices.Clone(required.Targets), lookups.has)
		if round == azureMetadataRounds || len(fresh) == 0 || len(lookups.targets)+len(fresh) > preflight.MaxAzureMetadataTargets {
			return DeploymentPlan{}, fmt.Errorf("%w: the deployment engine requires Azure metadata UCP did not supply", ErrAzureMetadataUnavailable)
		}
		for _, pair := range fresh {
			if err := lookups.add(ctx, pair); err != nil {
				return DeploymentPlan{}, err
			}
		}
	}
	if err != nil {
		return DeploymentPlan{}, err
	}
	scope := path[:len(path)-len("/providers/microsoft.resources/deployments/")-len(match[3])]
	if err := validateExpansion(input, result, path, scope); err != nil {
		return DeploymentPlan{}, err
	}

	e := expansion{seen: map[Route]bool{}, scopes: map[string]CloudScope{}, namespaces: map[string]EnvironmentNamespace{}}
	e.add(Route{Method: http.MethodPut, Path: path})
	if err := e.operations(result.Deployment.Operations); err != nil {
		return DeploymentPlan{}, err
	}
	if r.registry != nil && delegation.HasDynamicWrites(result.Deployment.Operations) {
		// The same deployment-write gate protects reads of Core registrations.
		if !lookups.gated {
			if err := checkLookup(ctx, ErrAdapterUnavailable); err != nil {
				return DeploymentPlan{}, err
			}
		}
		plan, err := delegation.NewResolver(r.registry).Resolve(ctx, result.Deployment)
		if err != nil {
			return DeploymentPlan{}, err
		}
		if len(plan.Groups) != 0 {
			// Never issue an ordinary record for a group, even when every
			// participant also appears as a separate PUT in the expansion.
			return DeploymentPlan{}, &groupAuthorizationRequired{groups: plan.Groups}
		}
	}
	// A deployment may name any number of applications and environments. An
	// application it references but does not write is existing: the
	// authority adds the environment that application's stored record names.
	var existing []string
	for _, id := range e.applications {
		if !model.ContainsID(e.writtenApplications, id) {
			existing = append(existing, id)
		}
	}
	for _, collection := range e.lookupReferences {
		if !e.seen[Route{Method: http.MethodPost, Path: collection + awsLookupSuffix}] {
			return DeploymentPlan{}, fmt.Errorf("preflight read reference to AWS collection %q names no planned read", collection)
		}
	}
	if len(e.kubernetesOperations) > 0 && e.namespaceErr != nil {
		return DeploymentPlan{}, e.namespaceErr
	}
	var environmentScope *CloudScope
	environmentScopes := make(map[string]CloudScope, len(e.scopes))
	var environmentNamespaces map[string]EnvironmentNamespace
	for _, id := range e.environments {
		if scope, ok := e.scopes[strings.ToLower(id)]; ok {
			environmentScopes[strings.ToLower(id)] = scope
		}
		if namespace, ok := e.namespaces[strings.ToLower(id)]; ok && len(e.kubernetesOperations) > 0 {
			if environmentNamespaces == nil {
				environmentNamespaces = map[string]EnvironmentNamespace{}
			}
			environmentNamespaces[strings.ToLower(id)] = namespace
		}
	}
	if len(e.environments) == 1 {
		if scope, ok := e.scopes[strings.ToLower(e.environments[0])]; ok {
			environmentScope = &scope
		}
	}
	checks, dependencies, err := propertyChecks(r.catalog, e.properties)
	if err != nil {
		return DeploymentPlan{}, err
	}
	checks = append(checks, e.credentials...)
	for _, target := range dependencies {
		e.add(Route{Method: http.MethodGet, Path: target})
	}
	return DeploymentPlan{
		Bounds: WorkBounds{
			Application: single(e.applications), Environment: single(e.environments),
			Applications: e.applications, Environments: e.environments,
			TemplateDigest: input.Digest, ExpansionDigest: result.ExpansionDigest,
			PropertyReferences: e.properties,
		},
		Requests:              e.routes,
		Reads:                 e.reads,
		Checks:                checks,
		Bodies:                e.bodies,
		EnvironmentScope:      environmentScope,
		AzureScope:            azureScope,
		AWSScope:              input.AWS,
		EnvironmentScopes:     environmentScopes,
		ExistingApplications:  existing,
		Kubernetes:            e.kubernetesOperations,
		EnvironmentNamespaces: environmentNamespaces,
		ExpiresAt:             now.Add(DefaultLifetime),
	}, nil
}

func validateExpansion(input preflight.Input, result *preflight.Result, path, scope string) error {
	if result == nil || result.InputDigest != input.Digest {
		return errors.New("deployment engine preflight input digest does not match the request")
	}
	if !sameFold(result.SecureParameterNames, input.SecureParameterNames) {
		return errors.New("deployment engine preflight secure parameters do not match the request")
	}
	if !result.Complete {
		return &PreflightIncompleteError{Reason: incompleteReason(result.Deployment.Operations)}
	}
	if !model.SameID(result.Deployment.ID, path) || !model.SameID(result.Deployment.Scope, scope) {
		return errors.New("deployment engine preflight describes another deployment")
	}
	return nil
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
		return nil, fmt.Errorf("%w: request has no body", ErrMalformedDeployment)
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, model.MaxRoutedBodyBytes+1))
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > model.MaxRoutedBodyBytes {
		return nil, fmt.Errorf("%w: request body is too large", ErrMalformedDeployment)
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
	// writtenApplications are the applications the expansion writes.
	writtenApplications []string
	properties          []model.PropertyReference
	bodies              []model.ApprovedBody
	// credentials are credential use on the cloud planes the environment
	// writes declare.
	credentials []authorization.Check
	// scopes are the cloud scopes the expansion's environment writes declare,
	// by lowercased environment ID.
	scopes map[string]CloudScope
	// namespaces are the Kubernetes namespaces the expansion's environment
	// writes name, by lowercased environment ID.
	namespaces map[string]EnvironmentNamespace
	// namespaceErr is why an environment write's Kubernetes namespace is
	// unusable.
	namespaceErr error
	// lookupReferences are the AWS collections that read references name;
	// each must be the target of a planned read by identifier.
	lookupReferences []string
	// kubernetesOperations are the expansion's Kubernetes extension
	// operations.
	kubernetesOperations []KubernetesOperation
}

// add records a planned request once. GETs and AWS reads by identifier are
// read prerequisites; every other method is an executable route.
func (e *expansion) add(route Route) {
	if e.seen[route] {
		return
	}
	e.seen[route] = true
	if route.Method == http.MethodGet || isAWSLookup(route) {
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
	level := make(map[string]preflight.Operation, len(ops))
	for _, op := range ops {
		level[op.OperationID] = op
	}
	for _, op := range ops {
		method, ok := kindMethods[op.Kind]
		if !ok {
			return fmt.Errorf("preflight operation %q has unapprovable kind %q", op.OperationID, op.Kind)
		}
		if op.Unknown != nil || op.ID == nil || op.Method == nil {
			return fmt.Errorf("preflight operation %q is not a concrete %s", op.OperationID, method)
		}
		// An AWS read by name or identifier properties is a POST to the
		// resource type's collection, whose body names the resource.
		lookup := op.Kind == preflight.KindRead && *op.Method == http.MethodPost
		if *op.Method != method && !lookup {
			return fmt.Errorf("preflight operation %q is not a concrete %s", op.OperationID, method)
		}
		opID := armToUCP(*op.ID)
		if isKubernetesPath(opID) {
			if err := e.kubernetes(op, opID); err != nil {
				return err
			}
			continue
		}
		id, err := e.target(opID, lookup)
		if err != nil {
			return err
		}
		if lookup != (id.IsResourceCollection()) {
			return fmt.Errorf("preflight operation %q is not a concrete %s", op.OperationID, method)
		}
		if op.Kind == preflight.KindWrite && isApplicationType(id.Type()) {
			e.writtenApplications = appendFold(e.writtenApplications, opID)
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
		route := Route{Method: method, Path: opID}
		switch {
		case op.Kind == preflight.KindAction:
			if route.Path, err = actionPath(opID, *op.ActionName); err != nil {
				return err
			}
		case lookup:
			route = Route{Method: http.MethodPost, Path: opID + awsLookupSuffix}
		}
		if op.Kind == preflight.KindNestedDeployment && !model.SameID(id.Type(), "Microsoft.Resources/deployments") {
			return fmt.Errorf("preflight nested deployment %q is not a deployment", op.OperationID)
		}
		e.add(route)
		if err := e.body(op, route, level); err != nil {
			return err
		}
		for _, ref := range op.References {
			if ref.Kind == preflight.ReferenceProperty {
				if err := e.property(op, opID, ref); err != nil {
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

// body records the body op reports for route. A write or nested deployment
// must report one, a read must not, and an action may. level holds the
// operations at op's level by operationId, for its runtime slots; see slots.
func (e *expansion) body(op preflight.Operation, route Route, level map[string]preflight.Operation) error {
	switch {
	case op.Body == nil && (op.Kind == preflight.KindWrite || op.Kind == preflight.KindNestedDeployment || isAWSLookup(route)):
		return ErrUnreportedBody
	case op.Body == nil:
		return nil
	case op.Kind == preflight.KindRead && !isAWSLookup(route):
		return fmt.Errorf("preflight read %q reports a request body", op.OperationID)
	}
	if route.Method == http.MethodPut {
		for _, check := range cloudCredentialChecks(route.Path, op.Body.Content) {
			if !slices.Contains(e.credentials, check) {
				e.credentials = append(e.credentials, check)
			}
		}
		if err := e.environmentScope(route.Path, op.Body.Content); err != nil {
			return err
		}
	}
	slots, err := bodySlots(op, level)
	if err != nil {
		return err
	}
	body := model.ApprovedBody{Method: route.Method, Target: route.Path, Digest: op.Body.Digest, SecurePaths: op.Body.SecurePaths, Slots: slots}
	if model.ContainsBody(e.bodies, body) {
		return nil
	}
	if len(e.bodies) == model.MaxApprovedBodies {
		return errors.New("preflight reports too many request bodies")
	}
	e.bodies = append(e.bodies, body)
	return nil
}

// bodySlots returns the approved slots of op's runtime values. Each output a
// slot reads must come from an operation at op's level that op depends on,
// with a concrete target on the Radius plane: a write or nested deployment,
// whose responses UCP observes and records digests of; or a list action, a
// POST .../list* of a Radius resource or listOutputsWithSecureValues of a
// nested deployment at op's level, whose first response UCP records keyed
// digests of. Any other slot is ErrRuntimeSlot. Only a write or nested
// deployment body may have slots.
func bodySlots(op preflight.Operation, level map[string]preflight.Operation) ([]model.BodySlot, error) {
	if len(op.Body.RuntimeSlots) == 0 {
		return nil, nil
	}
	if op.Kind != preflight.KindWrite && op.Kind != preflight.KindNestedDeployment {
		return nil, fmt.Errorf("%w: preflight action %q has runtime values", ErrRuntimeSlot, op.OperationID)
	}
	slots := make([]model.BodySlot, 0, len(op.Body.RuntimeSlots))
	for _, slot := range op.Body.RuntimeSlots {
		approved := model.BodySlot{Path: slot.Path}
		if slot.Parts == nil {
			ref, err := slotRef(op, level, slot.Source, slot.Output)
			if err != nil {
				return nil, err
			}
			approved.Source, approved.Action, approved.Output = ref.Source, ref.Action, ref.Output
		} else {
			approved.Render = slot.Render
		}
		for _, part := range slot.Parts {
			if !part.Ref() {
				approved.Parts = append(approved.Parts, model.SlotPart{Text: part.Text})
				continue
			}
			ref, err := slotRef(op, level, part.Source, part.Output)
			if err != nil {
				return nil, err
			}
			approved.Parts = append(approved.Parts, model.SlotPart{Source: ref.Source, Action: ref.Action, Output: ref.Output})
		}
		slots = append(slots, approved)
	}
	if preflight.PathsOverlap(append(slices.Clone(op.Body.SecurePaths), slotPaths(slots)...)) {
		return nil, fmt.Errorf("%w: preflight operation %q has overlapping masked values", ErrRuntimeSlot, op.OperationID)
	}
	return slots, nil
}

// slotRef returns the approved form of the output at output of the operation
// at op's level whose operationId is source; see bodySlots.
func slotRef(op preflight.Operation, level map[string]preflight.Operation, source, output string) (model.SlotRef, error) {
	src, ok := level[source]
	switch {
	case !ok || source == op.OperationID || !slices.Contains(op.DependsOn, source):
		return model.SlotRef{}, fmt.Errorf("%w: preflight operation %q has a runtime value whose source is not a dependency at its level", ErrRuntimeSlot, op.OperationID)
	case src.ID == nil, src.Unknown != nil:
		return model.SlotRef{}, fmt.Errorf("%w: preflight operation %q has a runtime value whose source is not concrete", ErrRuntimeSlot, op.OperationID)
	case !strings.HasPrefix(strings.ToLower(*src.ID), "/planes/radius/"):
		return model.SlotRef{}, fmt.Errorf("%w: preflight operation %q has a runtime value whose source is not on the Radius plane", ErrRuntimeSlot, op.OperationID)
	}
	switch src.Kind {
	case preflight.KindWrite, preflight.KindNestedDeployment:
		return model.SlotRef{Source: *src.ID, Output: output}, nil
	case preflight.KindAction:
		if src.ActionName == nil || !listAction(*src.ActionName) {
			break
		}
		// listOutputsWithSecureValues is the only list action of a deployment,
		// which must be nested at op's level.
		deployment := model.SameID(resourceType(*src.ID), "Microsoft.Resources/deployments")
		if deployment == strings.EqualFold(*src.ActionName, model.ListOutputsWithSecureValues) && (!deployment || nestedDeploymentAt(level, *src.ID)) {
			return model.SlotRef{Source: *src.ID, Action: *src.ActionName, Output: output}, nil
		}
	}
	return model.SlotRef{}, fmt.Errorf("%w: preflight operation %q has a runtime value whose source is not a concrete write or list action", ErrRuntimeSlot, op.OperationID)
}

// nestedDeploymentAt reports whether level has a nested deployment of id.
func nestedDeploymentAt(level map[string]preflight.Operation, id string) bool {
	for _, o := range level {
		if o.Kind == preflight.KindNestedDeployment && o.ID != nil && model.SameID(*o.ID, id) {
			return true
		}
	}
	return false
}

// listAction reports whether name is a list action, which returns values
// without changing its resource.
func listAction(name string) bool {
	return actionNamePattern.MatchString(name) && len(name) > len("list") && strings.EqualFold(name[:len("list")], "list")
}

// resourceType returns the resource type of id, or "".
func resourceType(id string) string {
	parsed, err := resources.ParseResource(id)
	if err != nil {
		return ""
	}
	return parsed.Type()
}

// slotPaths returns the paths of slots.
func slotPaths(slots []model.BodySlot) []string {
	paths := make([]string, len(slots))
	for i, slot := range slots {
		paths[i] = slot.Path
	}
	return paths
}

func (e *expansion) reference(ref preflight.Reference) error {
	if ref.Kind == preflight.ReferenceDependency {
		// A dependency orders work the expansion already lists; it needs no
		// route of its own, but a named target must still be well formed.
		if ref.ID != nil && isKubernetesPath(armToUCP(*ref.ID)) {
			_, err := kubernetesTarget(armToUCP(*ref.ID))
			return err
		}
		if ref.ID != nil {
			_, err := e.target(armToUCP(*ref.ID), true)
			return err
		}
		return nil
	}
	if ref.ID == nil {
		return fmt.Errorf("preflight %s reference has no target", ref.Kind)
	}
	target := armToUCP(*ref.ID)
	id, err := e.target(target, ref.Kind == preflight.ReferenceRead)
	if err != nil {
		return err
	}
	switch ref.Kind {
	case preflight.ReferenceRead:
		if ref.ActionName != nil {
			return errors.New("preflight read reference has an action name")
		}
		if id.IsResourceCollection() {
			// A reference to an AWS read by identifier names its collection.
			// It grants nothing of its own: Expand requires the planned read,
			// whose body the record pins.
			e.lookupReferences = appendFold(e.lookupReferences, target)
			return nil
		}
		e.add(Route{Method: http.MethodGet, Path: target})
	case preflight.ReferenceAction:
		if ref.ActionName == nil {
			return errors.New("preflight action reference has no action name")
		}
		path, err := actionPath(target, *ref.ActionName)
		if err != nil {
			return err
		}
		e.add(Route{Method: http.MethodPost, Path: path})
	default:
		return fmt.Errorf("preflight reference has unapprovable kind %q", ref.Kind)
	}
	return nil
}

// property records a resource ID in a write body. It adds no route: the ID
// joins the application and environment derivation, is kept in the bounds,
// and Expand derives its semantic checks with propertyChecks, which rejects
// a reference no catalog rule checks with ErrUnboundPropertyWrite. A secret a
// gateway or settings write names in a credential field is also a planned
// read.
func (e *expansion) property(op preflight.Operation, source string, ref preflight.Reference) error {
	if op.Kind != preflight.KindWrite {
		return fmt.Errorf("preflight operation %q has a property reference but is not a write", op.OperationID)
	}
	if ref.Unknown != nil || ref.ID == nil || ref.Path == nil || ref.ActionName != nil {
		return fmt.Errorf("preflight operation %q has an unresolved property reference", op.OperationID)
	}
	target := armToUCP(*ref.ID)
	cloudTarget := isCloudPath(target)
	if !cloudTarget && !strings.HasPrefix(strings.ToLower(target), "/planes/radius/") {
		return fmt.Errorf("preflight property reference %q is outside the radius and cloud planes", *ref.ID)
	}
	if _, err := e.target(target, false); err != nil {
		return err
	}
	if isCloudPath(source) {
		// The engine sends a cloud write's body to the cloud, which resolves
		// a cloud ID in it with the environment's credential; the record pins
		// that body. A Radius ID there grants the cloud nothing UCP checks, so
		// it is refused.
		if !cloudTarget {
			return fmt.Errorf("%w: cloud write %q names Radius resource %q", ErrUnboundPropertyWrite, source, *ref.ID)
		}
		return nil
	}
	// The ID is kept as the body spells it, since UCP matches the body of the
	// write against it.
	property := model.PropertyReference{Source: source, Path: *ref.Path, Target: *ref.ID}
	if slices.Contains(e.properties, property) {
		return nil
	}
	if len(e.properties) == model.MaxPropertyReferences {
		return errors.New("preflight has too many property references")
	}
	e.properties = append(e.properties, property)
	// The resource provider reads a credential a gateway or settings write
	// names while it runs that write, so the secret is a planned read of the
	// deployment. Its use is still checked by the write's reference checks.
	if parsed, err := resources.ParseResource(source); err == nil && !cloudTarget {
		if _, ok := credentialFields[strings.ToLower(parsed.Type())]; ok {
			e.add(Route{Method: http.MethodGet, Path: *ref.ID})
		}
	}
	return nil
}

// environmentScope records the cloud scope and Kubernetes namespace a write
// of an environment at path declares in body. Writes of one environment must
// agree.
func (e *expansion) environmentScope(path string, body []byte) error {
	id, err := resources.ParseResource(path)
	if err != nil || !isEnvironmentType(id.Type()) {
		return nil
	}
	scope, err := EnvironmentCloudScope(id.Type(), body)
	if err != nil {
		return err
	}
	key := strings.ToLower(path)
	if previous, ok := e.scopes[key]; ok && previous != scope {
		return fmt.Errorf("%w: preflight writes environment %q with different cloud scopes", ErrCloudScopeConflict, path)
	}
	e.scopes[key] = scope
	// A namespace matters only to Kubernetes extension operations, so an
	// unusable one fails the plan only when it has them.
	var namespace EnvironmentNamespace
	if namespace.Name, namespace.Defaulted, err = EnvironmentKubernetesNamespace(id.Type(), body); err != nil {
		e.namespaceErr = fmt.Errorf("%w: environment %q: %w", ErrKubernetesNamespaceUnbound, path, err)
		return nil
	}
	if previous, ok := e.namespaces[key]; ok && previous != namespace {
		e.namespaceErr = fmt.Errorf("%w: preflight writes environment %q: %w", ErrKubernetesNamespaceUnbound, path, errKubernetesNamespaceConflict)
		return nil
	}
	e.namespaces[key] = namespace
	return nil
}

// target validates a concrete UCP resource ID and records it if it names an
// application or environment. A cloud ID must name one resource of a regional
// AWS scope, or one resource of an Azure subscription or resource group, as
// cloudPair requires; when collection is true it may instead name a regional
// AWS resource type's collection, the target of a read by identifier.
func (e *expansion) target(id string, collection bool) (resources.ID, error) {
	if isCloudPath(id) {
		parsed, err := cloudID(id)
		lower := strings.ToLower(id)
		switch {
		case err != nil:
		case strings.HasPrefix(lower, awsPlanePrefix) && awsRegional(parsed) &&
			(resources_aws.IsAWSResource(parsed) || collection && parsed.IsResourceCollection()):
			return parsed, nil
		case strings.HasPrefix(lower, azurePlanePrefix) && azureScoped(parsed) && parsed.IsResource():
			return parsed, nil
		}
		return resources.ID{}, fmt.Errorf("preflight target %q is not one cloud resource in a scope UCP can bound", id)
	}
	if isKubernetesPath(id) {
		return resources.ID{}, fmt.Errorf("preflight target %q is a Kubernetes resource, which only a Kubernetes extension operation may name", id)
	}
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

// isAWSLookup reports whether route is an AWS read by identifier.
func isAWSLookup(route Route) bool {
	return route.Method == http.MethodPost && strings.HasSuffix(route.Path, awsLookupSuffix) &&
		strings.HasPrefix(strings.ToLower(route.Path), awsPlanePrefix)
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

// single returns the only member of ids, or "" when it has none or several.
func single(ids []string) string {
	if len(ids) == 1 {
		return ids[0]
	}
	return ""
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

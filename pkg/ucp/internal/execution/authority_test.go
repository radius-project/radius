// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/google/uuid"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const authorityScope = "/planes/radius/local/resourceGroups/dev"
const authorityTarget = authorityScope + "/providers/Applications.Core/containers/web"

type authorityFixture struct {
	store     *Store
	now       *time.Time
	identity  authorization.Identity
	component string
	verified  bool
	plan      DeploymentPlan
	bounds    WorkBounds
	denied    bool
	// deniedTarget denies only the checks on this target.
	deniedTarget string
	mode         api.UserAuthorizationMode
	resolves     int
	evaluations  int
	policyErr    error
	resolveErr   error
	policyChecks []authorization.Check
	onEvaluate   func()
	workErr      error
	extra        []authorization.Check
	incomplete   bool
	callbacksMu  sync.Mutex
	callbacks    []CallbackWork
	expanded     []*http.Request
	// checkBodies makes Callback check the request body against the
	// record's approved bodies, as PreflightResolver does.
	checkBodies bool
	// azure makes Expand run the Azure lookup gate before it reads metadata,
	// as the resolver does.
	azure        bool
	azureLookups int
}

func newAuthorityFixture(t *testing.T) (*authorityFixture, *Authority) {
	t.Helper()
	store, now := fixture(t)
	f := &authorityFixture{
		store: store, now: now, component: "bicep-de.radius-system.svc", verified: true,
		mode: api.UserAuthorizationModeEnforce,
		identity: authorization.Identity{Principal: api.Principal{
			Type: to.Ptr(api.PrincipalTypeUser), Issuer: to.Ptr("kubernetes:cluster-id"), Subject: to.Ptr("alice"),
		}},
		bounds: WorkBounds{
			Application:    authorityScope + "/providers/Applications.Core/applications/app",
			Environment:    authorityScope + "/providers/Applications.Core/environments/env",
			TemplateDigest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Recipe:         &model.RecipeReference{Reference: "registry/recipe@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		},
	}
	f.plan = DeploymentPlan{Bounds: f.bounds, Requests: []Route{{Method: http.MethodPut, Path: authorityTarget}}, ExpiresAt: now.Add(time.Hour)}
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	a, err := NewAuthority(AuthorityOptions{
		Store: store, Catalog: catalog, Identities: f, Subjects: f, Work: f, Policy: f,
		Submitter: f.component, Now: func() time.Time { return *now },
		ComponentMode: authz.ModeEnforce,
	})
	require.NoError(t, err)
	return f, a
}

func (f *authorityFixture) Initiator(context.Context) (authorization.Identity, bool) {
	return f.identity, f.verified
}
func (f *authorityFixture) Component(context.Context) (string, bool) { return f.component, f.verified }
func (f *authorityFixture) Resolve(context.Context, api.Principal) (authorization.Identity, error) {
	f.resolves++
	return f.identity, f.resolveErr
}
func (f *authorityFixture) Expand(ctx context.Context, req *http.Request) (DeploymentPlan, error) {
	f.callbacksMu.Lock()
	f.expanded = append(f.expanded, req)
	f.callbacksMu.Unlock()
	if f.azure {
		if err := checkAzureLookup(ctx); err != nil {
			return DeploymentPlan{}, err
		}
		f.azureLookups++
	}
	return f.plan, f.workErr
}
func (f *authorityFixture) Callback(_ context.Context, work CallbackWork) (WorkBounds, []authorization.Check, error) {
	f.callbacksMu.Lock()
	f.callbacks = append(f.callbacks, work)
	f.callbacksMu.Unlock()
	if f.checkBodies {
		body, err := readBody(work.Request)
		if err != nil {
			return WorkBounds{}, nil, err
		}
		req := work.Request
		if err := checkApprovedBodyWith(req.Context(), work.Record.Approval.Bodies, req.Method, req.URL.Path, body, work.Outputs); err != nil {
			return WorkBounds{}, nil, fmt.Errorf("%w: %w", ErrUnplannedBody, err)
		}
	}
	return f.bounds, f.extra, f.workErr
}

// anchorFor queues and claims a root operation of recordID for the record's
// submitter, as the deployment engine holds its deployment, and returns the
// callback anchor naming it.
func anchorFor(t *testing.T, a interface{ store() *Store }, recordID string) CallbackAnchor {
	t.Helper()
	return rootAnchor(t, a.store(), recordID)
}

func (a *Authority) store() *Store { return unwrapStore(a.options.Store) }

func unwrapStore(s recordStore) *Store {
	switch s := s.(type) {
	case *Store:
		return s
	case *authorityStoreProbe:
		return unwrapStore(s.recordStore)
	}
	panic("unknown record store")
}

func rootAnchor(t *testing.T, s *Store, recordID string) CallbackAnchor {
	t.Helper()
	r, etag, err := s.GetRecord(t.Context(), recordID)
	require.NoError(t, err)
	// The anchor must be an executable pair: a route that is also a bound.
	i := slices.IndexFunc(r.Approval.Routes, func(route model.ActionTarget) bool { return slices.Contains(r.Approval.Bounds, route) })
	require.GreaterOrEqual(t, i, 0, "record has no executable route")
	bound := r.Approval.Routes[i]
	input := writeInput(bound.Target)
	binding, err := model.BindInput(bound.Target, bound.Action, r.Approval.Submitter, input)
	require.NoError(t, err)
	op, _, err := s.CreateOperation(t.Context(), r.ID, etag, binding)
	require.NoError(t, err)
	c, err := s.ClaimOperation(t.Context(), op.Envelope(), r.Approval.Submitter,
		model.RoutedWork{ResourceID: bound.Target, Action: bound.Action, Input: input}, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, c.Outcome)
	return CallbackAnchor{Envelope: op.Envelope(), Attempt: c.Attempt()}
}

// EvaluateChecks follows the PolicyRuntime contract: unavailable policy fails
// before resolution, and Disabled returns without resolving or evaluating.
func (f *authorityFixture) EvaluateChecks(resolve func() (authorization.Identity, error), checks []authorization.Check) (authorization.CheckEvaluation, error) {
	if f.policyErr != nil {
		return authorization.CheckEvaluation{Generation: -1}, f.policyErr
	}
	result := authorization.CheckEvaluation{Mode: f.mode, Generation: 1}
	if f.mode == api.UserAuthorizationModeDisabled {
		return result, nil
	}
	if _, err := resolve(); err != nil {
		return result, err
	}
	f.evaluations++
	f.policyChecks = append([]authorization.Check(nil), checks...)
	decisions := make([]authorization.Decision, len(checks))
	for i, check := range checks {
		decisions[i] = authorization.Decision{Check: check, Allowed: !f.denied && !strings.EqualFold(check.Target, f.deniedTarget)}
	}
	if f.onEvaluate != nil {
		f.onEvaluate()
	}
	if !f.incomplete {
		result.Decisions = decisions
	}
	return result, nil
}

// evaluatorPolicy adapts a static evaluator as an Enforce-mode overlay.
type evaluatorPolicy struct{ evaluator *authorization.Evaluator }

func (p evaluatorPolicy) EvaluateChecks(resolve func() (authorization.Identity, error), checks []authorization.Check) (authorization.CheckEvaluation, error) {
	identity, err := resolve()
	if err != nil {
		return authorization.CheckEvaluation{}, err
	}
	decisions, err := p.evaluator.Evaluate(identity, checks)
	return authorization.CheckEvaluation{Mode: api.UserAuthorizationModeEnforce, Decisions: decisions}, err
}

func authorityRequest() *http.Request {
	return httptest.NewRequest(http.MethodPut, authorityTarget, nil)
}

func requireAuthorityCode(t *testing.T, err error, code string) {
	t.Helper()
	var denied *authz.DeniedError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, code, denied.Code)
}

func TestAuthorityExactApprovedWork(t *testing.T) {
	f, a := newAuthorityFixture(t)
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.Equal(t, f.plan.ExpiresAt, record.ExpiresAt)
	require.Equal(t, f.component, record.Approval.Submitter)
	require.NotEqual(t, "alice", record.Approval.Subject)
	require.NotEmpty(t, record.Approval.Bounds)
	before, etag, err := f.store.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))
	require.Equal(t, []authorization.Check{{Permission: "Applications.Core/containers/write", Target: "/planes/radius/local/resourcegroups/dev/providers/applications.core/containers/web"}}, f.policyChecks)
	after, newETag, err := f.store.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, etag, newETag)
}

func TestAuthorityPrerequisitesDoNotAuthorizeRoutes(t *testing.T) {
	f, a := newAuthorityFixture(t)
	f.plan.Checks = []authorization.Check{{Permission: "Applications.Core/applications/write", Target: f.bounds.Application}}
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	anchor := anchorFor(t, a, record.ID)
	require.NoError(t, a.CheckCallback(t.Context(), anchor, authorityRequest()))
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor,
		httptest.NewRequest(http.MethodPut, f.bounds.Application, nil)), v1.CodeGrantScopeExceeded)
	_, etag, err := f.store.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	input := model.Input{Method: http.MethodPut, Path: authorityTarget, APIVersion: "2023-10-01-preview"}
	bound, err := model.BindInput(authorityTarget, "Applications.Core/containers/write", "applications-rp.radius-system.svc", input)
	require.NoError(t, err)
	_, _, err = f.store.CreateOperation(t.Context(), record.ID, etag, bound)
	require.NoError(t, err)
	input.Path = f.bounds.Application
	bound, err = model.BindInput(input.Path, "Applications.Core/applications/write", bound.AssignedComponent, input)
	require.NoError(t, err)
	op, _, err := f.store.CreateOperation(t.Context(), record.ID, etag, bound)
	require.Nil(t, op)
	require.ErrorIs(t, err, &database.ErrInvalid{})
	page, err := f.store.db.Query(t.Context(), database.Query{RootScope: model.RootScope, ResourceType: model.OperationType})
	require.NoError(t, err)
	require.Len(t, page.Items, 2, "only the anchor and the routed container write exist")
	for _, item := range page.Items {
		var op model.Operation
		require.NoError(t, item.As(&op))
		require.NotEqual(t, "Applications.Core/applications/write", op.Approval.Action)
	}
}

func TestCallbackAdmissionAndDeliveryInputAreSeparate(t *testing.T) {
	f, a := newAuthorityFixture(t)
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))
	_, etag, err := f.store.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	input := model.Input{Method: http.MethodPut, Path: authorityTarget, APIVersion: "2023-10-01-preview", Body: []byte(`{"properties":{"image":"approved"}}`)}
	bound, err := model.BindInput(authorityTarget, "Applications.Core/containers/write", "applications-rp.radius-system.svc", input)
	require.NoError(t, err)
	op, _, err := f.store.CreateOperation(t.Context(), record.ID, etag, bound)
	require.NoError(t, err)
	verifier, err := model.NewQueuedWorkVerifier(f.store, func() time.Time { return *f.now }, bound.AssignedComponent)
	require.NoError(t, err)
	work := model.RoutedWork{ResourceID: bound.ResourceID, Action: bound.Action, Input: input}
	_, err = verifier.VerifyQueued(t.Context(), op.Envelope(), work)
	require.NoError(t, err)
	work.Input.Body = []byte(`{"properties":{"image":"substituted"}}`)
	_, err = verifier.VerifyQueued(t.Context(), op.Envelope(), work)
	requireAuthorityCode(t, err, v1.CodeOperationInputMismatch)
}

func TestAuthorityBoundsCompareResourceIDs(t *testing.T) {
	for _, field := range []string{"application", "environment"} {
		t.Run(field, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			record, err := a.Issue(t.Context(), authorityRequest())
			require.NoError(t, err)
			if field == "application" {
				f.bounds.Application = strings.ToLower(f.bounds.Application)
			} else {
				f.bounds.Environment = strings.ToLower(f.bounds.Environment)
			}
			require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))
		})
	}
}

func TestAuthorityRejectsReadRoutesButChecksReadPrerequisites(t *testing.T) {
	f, a := newAuthorityFixture(t)
	f.plan.Checks = []authorization.Check{{Permission: "Applications.Core/containers/read", Target: authorityTarget}}
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))
	f.plan.Requests[0].Method = http.MethodGet
	record, err = a.Issue(t.Context(), authorityRequest())
	require.Nil(t, record)
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
}

type finalReadFailure struct {
	recordStore
	reads int
	err   error
}

// GetOperation fails the callback's final anchor read, after the first read
// and policy evaluation succeeded.
func (s *finalReadFailure) GetOperation(ctx context.Context, recordID, operationID string) (*model.OperationRead, error) {
	s.reads++
	if s.reads > 1 {
		return nil, s.err
	}
	return s.recordStore.GetOperation(ctx, recordID, operationID)
}

func TestAuthorityFinalReadErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"missing", &database.ErrNotFound{}, v1.CodeOperationNotAssigned},
		{"invalid", &database.ErrInvalid{}, v1.CodeOperationNotAssigned},
		{"outage", errors.New("backend unavailable"), v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, a := newAuthorityFixture(t)
			record, err := a.Issue(t.Context(), authorityRequest())
			require.NoError(t, err)
			anchor := anchorFor(t, a, record.ID)
			store := &finalReadFailure{recordStore: a.options.Store, err: tc.err}
			a.options.Store = store
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), tc.code)
			require.Equal(t, 2, store.reads, "the final anchor read failed")
		})
	}
}

func TestAuthorityCallbackDenials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *authorityFixture, *model.Record, *http.Request)
		code   string
	}{
		{"outside targets", func(_ *testing.T, _ *authorityFixture, _ *model.Record, r *http.Request) {
			r.URL.Path = authorityTarget + "2"
		}, v1.CodeGrantScopeExceeded},
		{"outside scope", func(_ *testing.T, _ *authorityFixture, _ *model.Record, r *http.Request) {
			r.URL.Path = "/planes/radius/local/resourceGroups/prod/providers/Applications.Core/containers/web"
		}, v1.CodeGrantScopeExceeded},
		{"wrong component", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) {
			f.component = "applications-rp.radius-system.svc"
		}, v1.CodeAuthorizationFailed},
		{"unverified component", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) { f.verified = false }, v1.CodeInvalidAuthenticationInfo},
		{"expired", func(_ *testing.T, f *authorityFixture, r *model.Record, _ *http.Request) { *f.now = r.ExpiresAt }, v1.CodeExecutionRecordNotActive},
		{"closed", func(t *testing.T, f *authorityFixture, r *model.Record, _ *http.Request) {
			_, etag, err := f.store.GetRecord(t.Context(), r.ID)
			require.NoError(t, err)
			_, err = f.store.EndRecord(t.Context(), r.ID, etag, model.RecordClosed)
			require.NoError(t, err)
		}, v1.CodeExecutionRecordNotActive},
		{"revoked", func(t *testing.T, f *authorityFixture, r *model.Record, _ *http.Request) {
			_, etag, err := f.store.GetRecord(t.Context(), r.ID)
			require.NoError(t, err)
			_, err = f.store.EndRecord(t.Context(), r.ID, etag, model.RecordRevoked)
			require.NoError(t, err)
		}, v1.CodeExecutionRecordNotActive},
		{"current permission denied", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) { f.denied = true }, v1.CodeAuthorizationFailed},
		{"policy unavailable", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) {
			f.policyErr = errors.New("stale policy")
		}, v1.CodeAuthorizationUnavailable},
		{"subject resolver unavailable", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) {
			f.resolveErr = errors.New("identity unavailable")
		}, v1.CodeAuthorizationUnavailable},
		{"subject mismatch", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) {
			f.identity.Principal.Subject = to.Ptr("bob")
		}, v1.CodeInvalidAuthenticationInfo},
		{"issuer mismatch", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) {
			f.identity.Principal.Issuer = to.Ptr("kubernetes:other-cluster")
		}, v1.CodeInvalidAuthenticationInfo},
		{"application changed", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) { f.bounds.Application += "2" }, v1.CodeGrantScopeExceeded},
		{"environment changed", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) { f.bounds.Environment += "2" }, v1.CodeGrantScopeExceeded},
		{"template changed", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) {
			f.bounds.TemplateDigest += "2"
		}, v1.CodeGrantScopeExceeded},
		{"recipe changed", func(_ *testing.T, f *authorityFixture, _ *model.Record, _ *http.Request) { f.bounds.Recipe = nil }, v1.CodeGrantScopeExceeded},
		{"escaped path", func(_ *testing.T, _ *authorityFixture, _ *model.Record, r *http.Request) {
			r.URL.RawPath = authorityTarget + "%2fchild"
			r.URL.Path = authorityTarget + "/child"
		}, v1.CodeGrantScopeExceeded},
		{"traversal", func(_ *testing.T, _ *authorityFixture, _ *model.Record, r *http.Request) {
			r.URL.Path = authorityTarget + "/../other"
		}, v1.CodeGrantScopeExceeded},
		{"wrong action", func(_ *testing.T, _ *authorityFixture, _ *model.Record, r *http.Request) {
			r.Method = http.MethodDelete
		}, v1.CodeGrantScopeExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			record, err := a.Issue(t.Context(), authorityRequest())
			require.NoError(t, err)
			anchor := anchorFor(t, a, record.ID)
			req := authorityRequest()
			tc.change(t, f, record, req)
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, req), tc.code)
		})
	}
}

func TestAuthorityIssuanceFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*authorityFixture)
		code   string
	}{
		{"unverified initiator", func(f *authorityFixture) { f.verified = false }, v1.CodeInvalidAuthenticationInfo},
		{"denied preflight", func(f *authorityFixture) { f.denied = true }, v1.CodeAuthorizationFailed},
		{"unavailable policy", func(f *authorityFixture) { f.policyErr = errors.New("unavailable") }, v1.CodeAuthorizationUnavailable},
		{"missing expansion", func(f *authorityFixture) { f.plan.Requests = nil }, v1.CodeGrantScopeExceeded},
		{"missing bounds", func(f *authorityFixture) { f.plan.Bounds.TemplateDigest = "" }, v1.CodeGrantScopeExceeded},
		{"inconsistent bounds", func(f *authorityFixture) { f.plan.Bounds.Environments = []string{f.plan.Bounds.Application} }, v1.CodeGrantScopeExceeded},
		{"expired", func(f *authorityFixture) { f.plan.ExpiresAt = *f.now }, v1.CodeExecutionRecordNotActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			probe := &authorityStoreProbe{recordStore: a.options.Store}
			a.options.Store = probe
			tc.change(f)
			record, err := a.Issue(t.Context(), authorityRequest())
			require.Nil(t, record)
			requireAuthorityCode(t, err, tc.code)
			require.Equal(t, issuanceReasons[tc.name], reasonOf(err))
			require.Zero(t, probe.creates)
		})
	}
}

// issuanceReasons are the denial reasons of the issuance cases that name one.
var issuanceReasons = map[string]string{
	"missing expansion":   ReasonPlanEmpty,
	"missing bounds":      ReasonBoundsInvalid,
	"inconsistent bounds": ReasonBoundsInvalid,
}

func TestAuthorityPrincipalPreservesUTF8(t *testing.T) {
	for _, field := range []string{"issuer", "subject"} {
		for _, invalid := range []bool{false, true} {
			name := field + "/valid"
			value := "name\ufffd"
			if invalid {
				name = field + "/invalid"
				value = "name\xff"
			}
			t.Run(name, func(t *testing.T) {
				f, a := newAuthorityFixture(t)
				probe := &authorityStoreProbe{recordStore: a.options.Store}
				a.options.Store = probe
				if field == "issuer" {
					f.identity.Principal.Issuer = to.Ptr(value)
				} else {
					f.identity.Principal.Subject = to.Ptr(value)
				}
				record, err := a.Issue(t.Context(), authorityRequest())
				if invalid {
					require.Nil(t, record)
					requireAuthorityCode(t, err, v1.CodeInvalidAuthenticationInfo)
					require.Zero(t, probe.creates)
					return
				}
				require.NoError(t, err)
				require.Equal(t, 1, probe.creates)
				persisted, _, err := f.store.GetRecord(t.Context(), record.ID)
				require.NoError(t, err)
				principal, err := decodeSubject(persisted.Approval.Subject)
				require.NoError(t, err)
				require.Equal(t, f.identity.Principal, principal)
				require.NoError(t, a.CheckCallback(t.Context(), rootAnchor(t, f.store, record.ID), authorityRequest()))
			})
		}
	}
}

func TestAuthorityRejectsProjectedRouteTargets(t *testing.T) {
	for _, tc := range []struct{ name, approved, callback string }{
		{"provider summary", "/planes/radius/local/providers/Applications.Core", "/planes/radius/local/providers/Secret.Provider"},
		{"icon", "/planes/radius/local/providers/System.Resources/resourceproviders/A.B/resourcetypes/t/icons/one", "/planes/radius/local/providers/System.Resources/resourceproviders/A.B/resourcetypes/t/icons/two"},
		{"deployment operation", authorityScope + "/providers/Microsoft.Resources/deployments/d/operations/op1", authorityScope + "/providers/Microsoft.Resources/deployments/d/operations/op2"},
		{"effective access", authorityScope + "/providers/Radius.Core/effectiveAccess", authorityScope + "/providers/Radius.Core/effectiveAccess"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			f.plan.Requests, f.plan.Reads = nil, []Route{{Method: http.MethodGet, Path: tc.approved}}
			probe := &authorityStoreProbe{recordStore: a.options.Store}
			a.options.Store = probe
			record, err := a.Issue(t.Context(), authorityRequest())
			requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
			require.Nil(t, record)
			require.Zero(t, probe.creates)

			// Seed the projected permission directly to test the callback
			// guard independently of issuance.
			mapping, err := a.options.Catalog.MapRequest(http.MethodGet, tc.approved)
			require.NoError(t, err)
			subject, err := encodeSubject(f.identity.Principal)
			require.NoError(t, err)
			approval := model.Approval{Subject: subject, Submitter: f.component,
				Application: f.bounds.Application, Environment: f.bounds.Environment,
				TemplateDigest: f.bounds.TemplateDigest, Recipe: f.bounds.Recipe}
			for _, check := range mapping.Checks {
				approval.Bounds = append(approval.Bounds, model.ActionTarget{Action: check.Permission, Target: check.Target})
				approval.Actions = append(approval.Actions, check.Permission)
				approval.Targets = append(approval.Targets, check.Target)
			}
			// The projected read stays unrouted; a separate executable write
			// route lets the submitter hold the anchoring root operation.
			write, err := a.options.Catalog.MapRequest(http.MethodPut, authorityTarget)
			require.NoError(t, err)
			for _, check := range write.Checks {
				pair := model.ActionTarget{Action: check.Permission, Target: check.Target}
				approval.Bounds = append(approval.Bounds, pair)
				approval.Routes = append(approval.Routes, pair)
				approval.Actions = append(approval.Actions, check.Permission)
				approval.Targets = append(approval.Targets, check.Target)
			}
			record, _, err = f.store.CreateRecord(t.Context(), approval, f.plan.ExpiresAt)
			require.NoError(t, err)
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID),
				httptest.NewRequest(http.MethodGet, tc.callback, nil)), v1.CodeGrantScopeExceeded)
		})
	}
}

func TestAuthorityAcceptsConcretePostAction(t *testing.T) {
	f, a := newAuthorityFixture(t)
	path := authorityScope + "/providers/Radius.Core/applications/app/getGraph"
	f.plan.Requests = []Route{{Method: http.MethodPost, Path: path}}
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), httptest.NewRequest(http.MethodPost, path, nil)))
}

func TestAuthorityNoCartesianWidening(t *testing.T) {
	f, a := newAuthorityFixture(t)
	other := authorityScope + "/providers/Applications.Core/containers/old"
	f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodDelete, Path: other})
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodDelete, authorityTarget, nil)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), req), v1.CodeGrantScopeExceeded)
	req.URL.Path = other
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), req))
}

func TestAuthorityInactiveModesCannotMintAuthority(t *testing.T) {
	// Component Off and DryRun never use records, with or without user policy.
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, ""} {
		for _, user := range []api.UserAuthorizationMode{"", api.UserAuthorizationModeDisabled, api.UserAuthorizationModeEnforce} {
			t.Run(string(mode)+"/"+string(user), func(t *testing.T) {
				f, a := newAuthorityFixture(t)
				probe := &authorityStoreProbe{recordStore: a.options.Store}
				a.options.Store = probe
				a.options.ComponentMode = mode
				f.mode = user
				if user == "" {
					a.options.Policy, a.options.Subjects = nil, nil
				}
				record, err := a.Issue(t.Context(), authorityRequest())
				require.Nil(t, record)
				require.ErrorIs(t, err, ErrEnforcementDisabled)
				require.ErrorIs(t, a.CheckCallback(t.Context(), CallbackAnchor{}, authorityRequest()), ErrEnforcementDisabled)
				require.Zero(t, probe.creates)
				require.Zero(t, f.resolves+f.evaluations)
			})
		}
	}
}

func TestAuthorityWithoutUserPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*authorityFixture, *Authority)
	}{
		{"unconfigured", func(_ *authorityFixture, a *Authority) { a.options.Policy, a.options.Subjects = nil, nil }},
		{"unconfigured runtime", func(_ *authorityFixture, a *Authority) {
			a.options.Policy, a.options.Subjects = (*authorization.PolicyRuntime)(nil), nil
		}},
		{"disabled", func(f *authorityFixture, _ *Authority) { f.mode = api.UserAuthorizationModeDisabled }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			tc.change(f, a)
			// Group resolution and user decisions are irrelevant while the
			// overlay is off: the record binds the verified initiator and bounds.
			f.denied = true
			f.resolveErr = errors.New("groups unavailable")
			record, err := a.Issue(t.Context(), authorityRequest())
			require.NoError(t, err)
			principal, err := decodeSubject(record.Approval.Subject)
			require.NoError(t, err)
			require.Equal(t, f.identity.Principal, principal)
			require.NotEmpty(t, record.Approval.Bounds)
			require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))
			require.Zero(t, f.resolves+f.evaluations)
			// Bounds still constrain the component without user policy.
			outside := authorityRequest()
			outside.URL.Path = authorityTarget + "2"
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), outside), v1.CodeGrantScopeExceeded)
			f.component = "applications-rp.radius-system.svc"
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeAuthorizationFailed)
		})
	}
}

func TestAuthorityUserPolicyDryRun(t *testing.T) {
	f, a := newAuthorityFixture(t)
	f.mode = api.UserAuthorizationModeDryRun
	f.denied = true
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))
	require.Equal(t, 2, f.evaluations)
	require.Equal(t, 1, f.resolves)
	// DryRun cannot decide without fresh policy or current groups.
	f.resolveErr = errors.New("groups unavailable")
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeAuthorizationUnavailable)
	f.resolveErr, f.policyErr = nil, errors.New("stale policy")
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeAuthorizationUnavailable)
	_, err = a.Issue(t.Context(), authorityRequest())
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
}

func TestAuthorityUserPolicyRequiresSubjectResolver(t *testing.T) {
	f, a := newAuthorityFixture(t)
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	a.options.Subjects = nil
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeAuthorizationUnavailable)
	f.mode = api.UserAuthorizationModeDisabled
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))
}

func TestCheckUser(t *testing.T) {
	check := authorization.Check{Permission: "Applications.Core/containers/write", Target: authorityTarget}
	identity := func() (authorization.Identity, error) { return authorization.Identity{}, nil }
	for _, tc := range []struct {
		name    string
		mode    api.UserAuthorizationMode
		change  func(*authorityFixture)
		resolve func() (authorization.Identity, error)
		outcome UserOutcome
		code    string
	}{
		{"disabled", api.UserAuthorizationModeDisabled, nil, nil, UserSkipped, ""},
		{"dry run allow", api.UserAuthorizationModeDryRun, nil, identity, UserAllowed, ""},
		{"dry run deny", api.UserAuthorizationModeDryRun, func(f *authorityFixture) { f.denied = true }, identity, UserWouldDeny, v1.CodeAuthorizationFailed},
		{"enforce allow", api.UserAuthorizationModeEnforce, nil, identity, UserAllowed, ""},
		{"enforce deny", api.UserAuthorizationModeEnforce, func(f *authorityFixture) { f.denied = true }, identity, UserDenied, v1.CodeAuthorizationFailed},
		{"stale", api.UserAuthorizationModeEnforce, func(f *authorityFixture) { f.policyErr = authorization.ErrAuthorizationUnavailable }, nil, UserUnavailable, v1.CodeAuthorizationUnavailable},
		{"resolver error", api.UserAuthorizationModeDryRun, nil, func() (authorization.Identity, error) {
			return authorization.Identity{}, errors.New("groups unavailable")
		}, UserUnavailable, v1.CodeAuthorizationUnavailable},
		{"resolver denial", api.UserAuthorizationModeEnforce, nil, func() (authorization.Identity, error) {
			return authorization.Identity{}, &authz.DeniedError{Code: v1.CodeInvalidAuthenticationInfo}
		}, UserDenied, v1.CodeInvalidAuthenticationInfo},
		{"incomplete", api.UserAuthorizationModeDryRun, func(f *authorityFixture) { f.incomplete = true }, identity, UserUnavailable, v1.CodeAuthorizationUnavailable},
		{"unknown mode", "Audit", nil, identity, UserUnavailable, v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &authorityFixture{mode: tc.mode}
			if tc.change != nil {
				tc.change(f)
			}
			result, err := CheckUser(t.Context(), f, tc.resolve, []authorization.Check{check}, http.MethodPut, authorityTarget)
			require.Equal(t, tc.outcome, result.Outcome)
			require.Equal(t, tc.code, result.Code)
			if tc.outcome == UserDenied || tc.outcome == UserUnavailable {
				requireAuthorityCode(t, err, tc.code)
				require.NotEmpty(t, result.Reason)
				return
			}
			require.NoError(t, err)
			if tc.outcome == UserWouldDeny {
				require.Equal(t, []authorization.Check{check}, result.Denied)
				require.NotEmpty(t, result.Reason)
			}
		})
	}
	result, err := CheckUser(t.Context(), nil, nil, []authorization.Check{check}, http.MethodPut, authorityTarget)
	require.NoError(t, err)
	require.Equal(t, UserSkipped, result.Outcome)
	require.Empty(t, result.Mode)
}

func TestCheckUserRedactsProtectedTargets(t *testing.T) {
	f := &authorityFixture{mode: api.UserAuthorizationModeDryRun, denied: true}
	check := authorization.Check{Permission: "Radius.Core/roleAssignments/read",
		Target: authorityScope + "/providers/Radius.Core/roleAssignments/private-assignment"}
	core, logs := observer.New(zap.InfoLevel)
	ctx := logr.NewContext(t.Context(), zapr.NewLogger(zap.New(core)))
	result, err := CheckUser(ctx, f, func() (authorization.Identity, error) {
		return authorization.Identity{}, nil
	}, []authorization.Check{check}, http.MethodGet, check.Target)
	require.NoError(t, err)
	require.Equal(t, UserWouldDeny, result.Outcome)
	events := logs.All()
	require.Len(t, events, 1)
	require.Equal(t, check.Permission, events[0].ContextMap()["permission"])
	require.Equal(t, "wouldDeny", events[0].ContextMap()["result"])
	data, err := json.Marshal(events)
	require.NoError(t, err)
	require.NotContains(t, string(data), "private-assignment")
	require.Contains(t, string(data), "[redacted]")
}

type authorityReadFailure struct {
	recordStore
	err error
}

type authorityStoreProbe struct {
	recordStore
	creates   int
	createErr error
}

func (s *authorityStoreProbe) CreateRecord(ctx context.Context, approval model.Approval, expiry time.Time) (*model.Record, string, error) {
	s.creates++
	if s.createErr != nil {
		return nil, "", s.createErr
	}
	return s.recordStore.CreateRecord(ctx, approval, expiry)
}

func (s authorityReadFailure) GetRecord(context.Context, string) (*model.Record, string, error) {
	return nil, "", s.err
}

func (s authorityReadFailure) GetOperation(context.Context, string, string) (*model.OperationRead, error) {
	return nil, s.err
}

func TestAuthorityBackendAndDependencyFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"missing operation", &database.ErrNotFound{}, v1.CodeOperationNotAssigned},
		{"backend down", errors.New("backend down"), v1.CodeAuthorizationUnavailable},
		{"invalid anchor", &database.ErrInvalid{}, v1.CodeOperationNotAssigned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, a := newAuthorityFixture(t)
			a.options.Store = authorityReadFailure{recordStore: a.options.Store, err: tc.err}
			anchor := CallbackAnchor{Envelope: model.Envelope{RecordID: "opaque-id", OperationID: "opaque-id"}}
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), tc.code)
		})
	}
	f, a := newAuthorityFixture(t)
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	f.workErr = errors.New("cannot resolve routed body")
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeAuthorizationUnavailable)
	_, err = a.Issue(t.Context(), authorityRequest())
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	f.workErr = nil
	f.incomplete = true
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeAuthorizationUnavailable)
	f.incomplete = false
	f.extra = []authorization.Check{{Permission: "Applications.Core/containers/read", Target: authorityTarget}}
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeGrantScopeExceeded)
}

func TestAuthorityIssuanceExpiryAndWriteFailure(t *testing.T) {
	f, a := newAuthorityFixture(t)
	probe := &authorityStoreProbe{recordStore: a.options.Store}
	a.options.Store = probe
	f.onEvaluate = func() { *f.now = f.plan.ExpiresAt }
	record, err := a.Issue(t.Context(), authorityRequest())
	require.Nil(t, record)
	requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
	require.Zero(t, probe.creates)
	f.onEvaluate = nil
	f.plan.ExpiresAt = f.now.Add(time.Hour)
	probe.createErr = errors.New("backend unavailable on save")
	record, err = a.Issue(t.Context(), authorityRequest())
	require.Nil(t, record)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
	require.Equal(t, 1, probe.creates)
}

func TestAuthorityRechecksAfterPolicy(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(map[bool]string{false: "revoked", true: "expired"}[expired], func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			record, err := a.Issue(t.Context(), authorityRequest())
			require.NoError(t, err)
			f.onEvaluate = func() {
				if expired {
					*f.now = record.ExpiresAt
					return
				}
				_, etag, err := f.store.GetRecord(t.Context(), record.ID)
				require.NoError(t, err)
				_, err = f.store.EndRecord(t.Context(), record.ID, etag, model.RecordRevoked)
				require.NoError(t, err)
			}
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeExecutionRecordNotActive)
		})
	}
}

func TestAuthorityRejectsLegacyParentAndTamperedRecords(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*model.Approval)
		code   string
	}{
		{"legacy subject", func(a *model.Approval) { a.Subject = "alice" }, v1.CodeInvalidAuthenticationInfo},
		{"unknown subject version", func(a *model.Approval) { a.Subject = "principal:v2:{}" }, v1.CodeInvalidAuthenticationInfo},
		{"malformed subject", func(a *model.Approval) { a.Subject = "principal:v1:{" }, v1.CodeInvalidAuthenticationInfo},
		{"unknown subject fields", func(a *model.Approval) { a.Subject = a.Subject[:len(a.Subject)-1] + `,"token":"forged"}` }, v1.CodeInvalidAuthenticationInfo},
		{"missing parent", func(a *model.Approval) { a.ParentRecordID = "00000000-0000-0000-0000-000000000001" }, v1.CodeExecutionRecordNotActive},
		{"missing pairs", func(a *model.Approval) { a.Bounds = nil }, v1.CodeGrantScopeExceeded},
		{"changed pairs", func(a *model.Approval) { a.Bounds[0].Target += "2"; a.Targets[0] += "2" }, v1.CodeGrantScopeExceeded},
		{"ambiguous target", func(a *model.Approval) { a.Bounds[0].Target += "/../web"; a.Targets[0] = a.Bounds[0].Target }, v1.CodeGrantScopeExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			record, err := a.Issue(t.Context(), authorityRequest())
			require.NoError(t, err)
			anchor := anchorFor(t, a, record.ID)
			record, etag, err := f.store.GetRecord(t.Context(), record.ID)
			require.NoError(t, err)
			tc.change(&record.Approval)
			// Bypass writer validation to exercise invalid persisted state.
			key, err := model.RecordKey(record.ID)
			require.NoError(t, err)
			_, err = f.store.save(t.Context(), key, record, database.WithETag(etag))
			require.NoError(t, err)
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), tc.code)
		})
	}
}

func TestAuthorityPrincipalMetadata(t *testing.T) {
	f, a := newAuthorityFixture(t)
	f.identity.Principal.DisplayName = to.Ptr("old label")
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.NotContains(t, record.Approval.Subject, "old label")
	f.identity.Principal.DisplayName = to.Ptr("new label")
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))
}

func TestAuthorityBoundsStoreInvariant(t *testing.T) {
	f, _ := newAuthorityFixture(t)
	value := approval()
	value.Bounds = []model.ActionTarget{{Action: "delete", Target: "/other"}}
	_, _, err := f.store.CreateRecord(t.Context(), value, f.plan.ExpiresAt)
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

func TestAuthorityUsesExistingPolicyAndResolvedGroups(t *testing.T) {
	f, a := newAuthorityFixture(t)
	group := api.Principal{Type: to.Ptr(api.PrincipalTypeGroup), Issuer: to.Ptr("kubernetes:cluster-id"), Subject: to.Ptr("developers")}
	f.identity.Groups = []api.Principal{group}
	evaluator, err := authorization.NewEvaluator(a.options.Catalog, nil, []api.RoleAssignmentResource{{
		ID: to.Ptr(authorityScope + "/providers/Radius.Core/roleAssignments/developer"),
		Properties: &api.RoleAssignmentProperties{
			Principal: &group, RoleDefinitionID: to.Ptr("/providers/Radius.Core/roleDefinitions/application-developer"),
		},
	}})
	require.NoError(t, err)
	a.options.Policy = evaluatorPolicy{evaluator}
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.NotContains(t, record.Approval.Subject, "developers")
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))
	// Only the subject resolver supplies groups on a later callback. This is
	// a unit boundary test, not proof of a real group-refresh implementation.
	f.identity.Groups = nil
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeAuthorizationFailed)
}

func TestAuthorityRejectsIncompleteConfiguration(t *testing.T) {
	for _, change := range []func(*AuthorityOptions){
		func(o *AuthorityOptions) { o.Store = nil },
		func(o *AuthorityOptions) { o.Catalog = nil },
		func(o *AuthorityOptions) { o.Identities = nil },
		func(o *AuthorityOptions) { o.Work = nil },
		func(o *AuthorityOptions) { o.Now = nil },
		func(o *AuthorityOptions) { o.Submitter = "asserted-user" },
	} {
		_, a := newAuthorityFixture(t)
		change(&a.options)
		_, err := NewAuthority(a.options)
		require.Error(t, err)
	}
}

const nestedOther = authorityScope + "/providers/Applications.Core/containers/old"

func TestAuthorityNestedRoutesExcludeParentPrerequisites(t *testing.T) {
	f, a := newAuthorityFixture(t)
	f.plan.Checks = []authorization.Check{{Permission: "Applications.Core/applications/write", Target: f.bounds.Application}}
	parent, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	child, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
	require.NoError(t, err)
	require.Equal(t, parent.Approval.Routes, child.Approval.Routes)
	f.plan.Requests = []Route{{Method: http.MethodPut, Path: f.bounds.Application}}
	_, err = a.IssueNested(t.Context(), parent.ID, authorityRequest())
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
}

// issueParent issues a root record for two routes and narrows the fixture's
// plan to the first one, ready for IssueNested.
func issueParent(t *testing.T, f *authorityFixture, a *Authority) *model.Record {
	t.Helper()
	f.plan.Requests = []Route{{Method: http.MethodPut, Path: authorityTarget}, {Method: http.MethodDelete, Path: nestedOther}}
	parent, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.Len(t, parent.Approval.Bounds, 2)
	f.plan.Requests = f.plan.Requests[:1]
	f.policyChecks = nil
	return parent
}

func TestAuthorityIssueNested(t *testing.T) {
	f, a := newAuthorityFixture(t)
	parent := issueParent(t, f, a)
	f.plan.ExpiresAt = f.now.Add(2 * time.Hour)
	child, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
	require.NoError(t, err)
	require.Equal(t, parent.ID, child.Approval.ParentRecordID)
	require.Equal(t, parent.Approval.Subject, child.Approval.Subject)
	require.Equal(t, parent.Approval.Submitter, child.Approval.Submitter)
	require.Equal(t, parent.ExpiresAt, child.ExpiresAt, "a later plan expiry is clamped to the parent's")
	require.Equal(t, []model.ActionTarget{parent.Approval.Bounds[0]}, child.Approval.Bounds)
	require.Len(t, f.policyChecks, 1, "the user's current permission is rechecked")

	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, child.ID), authorityRequest()))
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, child.ID), httptest.NewRequest(http.MethodDelete, nestedOther, nil)), v1.CodeGrantScopeExceeded)
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, parent.ID), httptest.NewRequest(http.MethodDelete, nestedOther, nil)))

	f.plan.ExpiresAt = f.now.Add(30 * time.Minute)
	grandchild, err := a.IssueNested(t.Context(), child.ID, authorityRequest())
	require.NoError(t, err)
	require.Equal(t, f.plan.ExpiresAt, grandchild.ExpiresAt, "an earlier plan expiry is kept")
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, grandchild.ID), authorityRequest()))

	anchors := map[string]CallbackAnchor{child.ID: anchorFor(t, a, child.ID), grandchild.ID: anchorFor(t, a, grandchild.ID)}
	_, err = f.store.EndRecord(t.Context(), parent.ID, etagOf(t, f.store, parent.ID), model.RecordRevoked)
	require.NoError(t, err)
	for _, id := range []string{child.ID, grandchild.ID} {
		requireAuthorityCode(t, a.CheckCallback(t.Context(), anchors[id], authorityRequest()), v1.CodeExecutionRecordNotActive)
		require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, id))
	}
}

// A nested plan that references the parent's application, which the parent
// may still be deploying, keeps the parent's environment without reading the
// application; any other application is outside the parent.
func TestAuthorityIssueNestedExistingApplication(t *testing.T) {
	other := authorityScope + "/providers/Applications.Core/applications/other"
	for name, tc := range map[string]struct {
		application string // empty for the parent's
		reads       []string
		code        string
	}{
		"parent application": {},
		"other application":  {application: other, code: v1.CodeGrantScopeExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			parent := issueParent(t, f, a)
			environments := &fakeEnvironments{applicationEnvironment: parent.Approval.Environment}
			a.options.Environments = environments
			f.plan.ExistingApplications = []string{f.plan.Bounds.Application}
			if tc.application != "" {
				f.plan.Bounds.Application = tc.application
			}
			child, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
			require.Equal(t, tc.reads, environments.applicationReads)
			if tc.code != "" {
				require.Nil(t, child)
				requireAuthorityCode(t, err, tc.code)
				return
			}
			require.NoError(t, err)
			require.Equal(t, parent.Approval.Environment, child.Approval.Environment)
		})
	}
}

func TestAuthorityIssueNestedDenials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *authorityFixture, *model.Record)
		code   string
	}{
		{"other component", func(_ *testing.T, f *authorityFixture, _ *model.Record) { f.component = "dynamic-rp.radius-system.svc" }, v1.CodeAuthorizationFailed},
		{"unverified component", func(_ *testing.T, f *authorityFixture, _ *model.Record) { f.verified = false }, v1.CodeInvalidAuthenticationInfo},
		{"route outside parent", func(_ *testing.T, f *authorityFixture, _ *model.Record) {
			f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: authorityTarget + "2"})
		}, v1.CodeGrantScopeExceeded},
		{"action outside parent", func(_ *testing.T, f *authorityFixture, _ *model.Record) {
			f.plan.Requests = []Route{{Method: http.MethodDelete, Path: authorityTarget}}
		}, v1.CodeGrantScopeExceeded},
		{"extra check outside parent", func(_ *testing.T, f *authorityFixture, _ *model.Record) {
			f.plan.Checks = []authorization.Check{{Permission: "Applications.Core/containers/read", Target: authorityTarget}}
		}, v1.CodeGrantScopeExceeded},
		{"different template", func(_ *testing.T, f *authorityFixture, _ *model.Record) {
			f.plan.Bounds.TemplateDigest = "sha256:" + strings.Repeat("1", 64)
		}, v1.CodeGrantScopeExceeded},
		{"different recipe", func(_ *testing.T, f *authorityFixture, _ *model.Record) {
			f.plan.Bounds.Recipe = &model.RecipeReference{Reference: "registry/other@sha256:" + strings.Repeat("2", 64)}
		}, v1.CodeGrantScopeExceeded},
		{"no requests", func(_ *testing.T, f *authorityFixture, _ *model.Record) { f.plan.Requests = nil }, v1.CodeGrantScopeExceeded},
		{"expand failure", func(_ *testing.T, f *authorityFixture, _ *model.Record) { f.workErr = errUnavailable }, v1.CodeAuthorizationUnavailable},
		{"policy denied", func(_ *testing.T, f *authorityFixture, _ *model.Record) { f.denied = true }, v1.CodeAuthorizationFailed},
		{"policy failure", func(_ *testing.T, f *authorityFixture, _ *model.Record) { f.policyErr = errUnavailable }, v1.CodeAuthorizationUnavailable},
		{"resolver failure", func(_ *testing.T, f *authorityFixture, _ *model.Record) { f.resolveErr = errUnavailable }, v1.CodeAuthorizationUnavailable},
		{"ended parent", func(t *testing.T, f *authorityFixture, p *model.Record) {
			_, err := f.store.EndRecord(t.Context(), p.ID, etagOf(t, f.store, p.ID), model.RecordClosed)
			require.NoError(t, err)
		}, v1.CodeExecutionRecordNotActive},
		{"expired parent", func(_ *testing.T, f *authorityFixture, p *model.Record) { *f.now = p.ExpiresAt }, v1.CodeExecutionRecordNotActive},
		{"parent revoked during policy", func(t *testing.T, f *authorityFixture, p *model.Record) {
			f.onEvaluate = func() {
				f.onEvaluate = nil
				_, err := f.store.EndRecord(t.Context(), p.ID, etagOf(t, f.store, p.ID), model.RecordRevoked)
				require.NoError(t, err)
			}
		}, v1.CodeExecutionRecordNotActive},
		{"parent expires during policy", func(_ *testing.T, f *authorityFixture, p *model.Record) {
			f.onEvaluate = func() { *f.now = p.ExpiresAt }
		}, v1.CodeExecutionRecordNotActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			parent := issueParent(t, f, a)
			tc.change(t, f, parent)
			_, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
			requireAuthorityCode(t, err, tc.code)
			if reason, ok := nestedReasons[tc.name]; ok {
				require.Equal(t, reason, reasonOf(err))
			}
			*f.now = parent.ExpiresAt.Add(-time.Minute)
			requireNoActiveChild(t, f.store, parent.ID)
		})
	}
}

// nestedReasons are the reasons of the GrantScopeExceeded nested denials.
var nestedReasons = map[string]string{
	"route outside parent":       ReasonRouteNotPlanned,
	"action outside parent":      ReasonRouteNotPlanned,
	"extra check outside parent": ReasonCheckNotApproved,
	"different template":         ReasonBoundsMismatch,
	"different recipe":           ReasonBoundsMismatch,
	"no requests":                ReasonPlanEmpty,
}

func TestAuthorityIssueNestedParentLookup(t *testing.T) {
	f, a := newAuthorityFixture(t)
	_, err := a.IssueNested(t.Context(), uuid.NewString(), authorityRequest())
	requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
	_, err = a.IssueNested(t.Context(), "not-a-uuid", authorityRequest())
	require.Error(t, err)

	parent := issueParent(t, f, a)
	a.options.Store = authorityReadFailure{recordStore: f.store}
	_, err = a.IssueNested(t.Context(), parent.ID, authorityRequest())
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
}

func TestAuthorityIssueNestedRequiresEnforcement(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			parent := issueParent(t, f, a)
			a.options.ComponentMode = mode
			_, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
			require.ErrorIs(t, err, ErrEnforcementDisabled)
			requireNoActiveChild(t, f.store, parent.ID)
		})
	}
}

func TestAuthorityIssueNestedUserOverlay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*authorityFixture, *Authority)
		code   string
	}{
		{"unconfigured", func(_ *authorityFixture, a *Authority) { a.options.Policy, a.options.Subjects = nil, nil }, ""},
		{"disabled", func(f *authorityFixture, _ *Authority) { f.mode = api.UserAuthorizationModeDisabled }, ""},
		{"dry run would deny", func(f *authorityFixture, _ *Authority) {
			f.mode, f.resolveErr = api.UserAuthorizationModeDryRun, nil
		}, ""},
		{"dry run stale", func(f *authorityFixture, _ *Authority) {
			f.mode, f.resolveErr, f.policyErr = api.UserAuthorizationModeDryRun, nil, authorization.ErrAuthorizationUnavailable
		}, v1.CodeAuthorizationUnavailable},
		{"enforce groups unavailable", func(f *authorityFixture, _ *Authority) { f.denied = false }, v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			parent := issueParent(t, f, a)
			resolves := f.resolves
			// The user is denied and groups are unavailable; neither matters
			// unless the overlay is on.
			f.denied, f.resolveErr = true, errors.New("groups unavailable")
			tc.change(f, a)
			child, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
			if tc.code != "" {
				requireAuthorityCode(t, err, tc.code)
				requireNoActiveChild(t, f.store, parent.ID)
				return
			}
			require.NoError(t, err)
			require.Equal(t, parent.Approval.Subject, child.Approval.Subject)
			require.Equal(t, []model.ActionTarget{parent.Approval.Bounds[0]}, child.Approval.Bounds)
			if f.mode != api.UserAuthorizationModeDryRun {
				require.Equal(t, resolves, f.resolves, "no subject is resolved while the overlay is off")
			}
			// The parent's bounds still constrain the child.
			f.plan.Requests = append(f.plan.Requests, Route{Method: http.MethodPut, Path: authorityTarget + "2"})
			_, err = a.IssueNested(t.Context(), parent.ID, authorityRequest())
			requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
		})
	}
}

// TestAuthorityNestedCallbackRechecksAncestors revokes the root while the
// callback's user permission is evaluated; the final reread must deny.
func TestAuthorityNestedCallbackRechecksAncestors(t *testing.T) {
	f, a := newAuthorityFixture(t)
	parent := issueParent(t, f, a)
	child, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
	require.NoError(t, err)
	anchor := anchorFor(t, a, child.ID)
	f.onEvaluate = func() {
		f.onEvaluate = nil
		// End the root without its cascade so only the ancestor check can deny.
		endDirectly(t, f.store, parent.ID, model.RecordRevoked)
	}
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), v1.CodeExecutionRecordNotActive)
	require.Equal(t, model.RecordActive, recordStatus(t, f.store, child.ID))
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), v1.CodeExecutionRecordNotActive)
}

func requireNoActiveChild(t *testing.T, s *Store, parentID string) {
	t.Helper()
	require.NoError(t, s.each(t.Context(), model.RecordType, func(obj database.Object) error {
		var r model.Record
		require.NoError(t, obj.As(&r))
		if r.Approval.ParentRecordID == parentID {
			require.NotEqual(t, model.RecordActive, r.Status, "a denied request must not leave an active child")
		}
		return nil
	}))
}

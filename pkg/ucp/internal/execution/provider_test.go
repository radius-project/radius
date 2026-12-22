// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
)

const (
	cacheTarget    = authorityScope + "/providers/Applications.Datastores/redisCaches/cache"
	databaseTarget = authorityScope + "/providers/Applications.Datastores/sqlDatabases/db"
	gatewayTarget  = authorityScope + "/providers/Applications.Core/gateways/public"
	containerWrite = "Applications.Core/containers/write"
	cacheWrite     = "Applications.Datastores/redisCaches/write"
	containerOwner = other
	cacheOwner     = worker
)

// providerCaller is a mutable verified-identity source for tests.
type providerCaller struct {
	name     string
	verified bool
}

func (c *providerCaller) VerifiedComponent(context.Context) (string, bool) { return c.name, c.verified }

type routerFake struct {
	owners map[string]string
	err    error
}

func (r *routerFake) ComponentFor(_ context.Context, resourceType string) (string, error) {
	if r.err != nil {
		return "", r.err
	}
	// An unowned type has no standing reader.
	return r.owners[strings.ToLower(resourceType)], nil
}

// allowPolicy is a stateless Enforce overlay that allows every check without
// resolving the subject, so concurrent tests do not race on fixture fields.
type allowPolicy struct{}

func (allowPolicy) EvaluateChecks(_ func() (authorization.Identity, error), checks []authorization.Check) (authorization.CheckEvaluation, error) {
	decisions := make([]authorization.Decision, len(checks))
	for i, check := range checks {
		decisions[i] = authorization.Decision{Check: check, Allowed: true}
	}
	return authorization.CheckEvaluation{Mode: api.UserAuthorizationModeEnforce, Decisions: decisions}, nil
}

type dependencyFake struct {
	declared []string
	err      error
	op       *model.Operation
	input    *model.Input
}

func (d *dependencyFake) Dependencies(_ context.Context, op model.Operation, input model.Input) ([]string, error) {
	d.op, d.input = &op, &input
	return d.declared, d.err
}

type providerFixture struct {
	*authorityFixture
	db         *failingDB
	caller     *providerCaller
	router     *routerFake
	deps       *dependencyFake
	root       *model.Record
	record     *model.Record
	recordETag string
	parent     ParentWork
	parentID   string
}

func parentWork() model.RoutedWork {
	input := model.Input{Method: http.MethodPut, Path: authorityTarget, APIVersion: "2023-10-01-preview",
		Body: []byte(`{"properties":{"connections":{"cache":{"source":"` + cacheTarget + `"}}}}`)}
	return model.RoutedWork{ResourceID: authorityTarget, Action: containerWrite, Input: input}
}

func childInput(path, body string) model.Input {
	return model.Input{Method: http.MethodPut, Path: path, APIVersion: "2023-10-01-preview", Body: []byte(body)}
}

type childWorkObserver struct {
	WorkResolver
	request *http.Request
}

func (w *childWorkObserver) Callback(ctx context.Context, work CallbackWork) (WorkBounds, []authorization.Check, error) {
	w.request = work.Request
	return w.WorkResolver.Callback(ctx, work)
}

func TestChildWorkPreservesWritePreconditions(t *testing.T) {
	for _, tc := range []struct{ name, ifMatch, ifNoneMatch string }{
		{"update", `"v1"`, ""},
		{"create", "", "*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, a := newProviderFixture(t)
			input := childInput(cacheTarget, `{"properties":{}}`)
			input.IfMatch, input.IfNoneMatch = tc.ifMatch, tc.ifNoneMatch
			observer := &childWorkObserver{WorkResolver: a.options.Work}
			a.options.Work = observer
			child, err := a.CreateChildOperation(t.Context(), p.child(input))
			require.NoError(t, err)
			require.NotNil(t, observer.request)
			require.Equal(t, tc.ifMatch, observer.request.Header.Get("If-Match"))
			require.Equal(t, tc.ifNoneMatch, observer.request.Header.Get("If-None-Match"))
			resolved, err := model.InputFromRequest(observer.request, "", 1024)
			require.NoError(t, err)
			require.Equal(t, input, resolved)
			hash, err := resolved.Hash()
			require.NoError(t, err)
			require.Equal(t, hash, child.Approval.InputHash)
		})
	}
}

func providerApproval(t *testing.T, f *authorityFixture) model.Approval {
	t.Helper()
	subject, err := encodeSubject(f.identity.Principal)
	require.NoError(t, err)
	approval := model.Approval{
		Subject: subject, Submitter: f.component, Application: f.bounds.Application,
		Environment: f.bounds.Environment, TemplateDigest: f.bounds.TemplateDigest, Recipe: f.bounds.Recipe,
	}
	for i, bound := range []model.ActionTarget{
		{Action: containerWrite, Target: strings.ToLower(authorityTarget)},
		{Action: cacheWrite, Target: strings.ToLower(cacheTarget)},
		// The gateway read is a semantic check, not a planned request.
		{Action: "Applications.Core/gateways/read", Target: strings.ToLower(gatewayTarget)},
	} {
		if i < 2 {
			approval.Routes = append(approval.Routes, bound)
		}
		approval.Bounds = append(approval.Bounds, bound)
		approval.Actions = append(approval.Actions, bound.Action)
		approval.Targets = append(approval.Targets, bound.Target)
	}
	return approval
}

// newProviderFixture creates an active root record whose parent operation is
// assigned to containerOwner and claimed by it.
func newProviderFixture(t *testing.T) (*providerFixture, *ProviderAuthority) {
	t.Helper()
	return providerFixtureOn(t, false)
}

// newNestedProviderFixture puts the parent operation under a nested record
// with the root's grant, so provider checks must read the root too.
func newNestedProviderFixture(t *testing.T) (*providerFixture, *ProviderAuthority) {
	t.Helper()
	return providerFixtureOn(t, true)
}

func providerFixtureOn(t *testing.T, nested bool) (*providerFixture, *ProviderAuthority) {
	t.Helper()
	f, _ := newAuthorityFixture(t)
	db := &failingDB{Client: inmemory.NewClient()}
	_, err := model.ActivateEnforce(t.Context(), db, "")
	require.NoError(t, err)
	f.store = NewStore(db, func() time.Time { return *f.now })
	p := &providerFixture{
		authorityFixture: f, db: db, caller: &providerCaller{name: containerOwner, verified: true},
		router: &routerFake{owners: map[string]string{
			"applications.core/containers":         containerOwner,
			"applications.core/gateways":           containerOwner,
			"applications.datastores/rediscaches":  cacheOwner,
			"applications.datastores/sqldatabases": cacheOwner,
		}},
		deps: &dependencyFake{declared: []string{cacheTarget}},
	}
	record, etag, err := f.store.CreateRecord(t.Context(), providerApproval(t, f), time.Time{})
	require.NoError(t, err)
	p.root = record
	if nested {
		a := providerApproval(t, f)
		a.ParentRecordID = record.ID
		record, etag, err = f.store.CreateNestedRecord(t.Context(), record.ID, etag, a, time.Time{})
		require.NoError(t, err)
	}
	work := parentWork()
	binding, err := model.BindInput(work.ResourceID, work.Action, containerOwner, work.Input)
	require.NoError(t, err)
	op, _, err := f.store.CreateOperation(t.Context(), record.ID, etag, binding)
	require.NoError(t, err)
	claimed, err := f.store.ClaimOperation(t.Context(), op.Envelope(), containerOwner, work, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, claimed.Outcome)
	p.record, p.recordETag, p.parentID = record, etag, op.ID
	p.parent = ParentWork{Envelope: op.Envelope(), Attempt: claimed.Attempt(), Work: work}
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	a, err := NewProviderAuthority(ProviderAuthorityOptions{
		Store: f.store, Catalog: catalog, Identity: p.caller, Router: p.router, Dependencies: p.deps,
		Subjects: f, Work: f, Policy: f, Now: func() time.Time { return *f.now },
		ComponentMode: authz.ModeEnforce,
	})
	require.NoError(t, err)
	return p, a
}

// nest rewrites the stored record as a nested record of a missing parent after
// the parent operation was claimed, so the record no longer grants anything.
func (p *providerFixture) nest(t *testing.T) {
	t.Helper()
	nested := *p.record
	nested.Approval.ParentRecordID = uuid.NewString()
	key, err := model.RecordKey(nested.ID)
	require.NoError(t, err)
	require.NoError(t, p.db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: nested}))
}

func (p *providerFixture) read(target string) DependencyRead {
	parent := p.parent
	return DependencyRead{Target: target, Parent: &parent}
}

func (p *providerFixture) child(input model.Input) ChildRequest {
	return ChildRequest{Parent: p.parent, Input: input}
}

func (p *providerFixture) operations(t *testing.T) []model.Operation {
	t.Helper()
	var ops []model.Operation
	require.NoError(t, p.store.each(t.Context(), model.OperationType, func(obj database.Object) error {
		var op model.Operation
		if err := obj.As(&op); err != nil {
			return err
		}
		ops = append(ops, op)
		return nil
	}))
	return ops
}

func requireNoChild(t *testing.T, p *providerFixture) {
	t.Helper()
	require.Len(t, p.operations(t), 1, "a denied request must not create an operation")
}

func TestNewProviderAuthorityRequiresDependencies(t *testing.T) {
	_, a := newProviderFixture(t)
	valid := a.options
	for name, mutate := range map[string]func(*ProviderAuthorityOptions){
		"store":        func(o *ProviderAuthorityOptions) { o.Store = nil },
		"catalog":      func(o *ProviderAuthorityOptions) { o.Catalog = nil },
		"identity":     func(o *ProviderAuthorityOptions) { o.Identity = nil },
		"router":       func(o *ProviderAuthorityOptions) { o.Router = nil },
		"dependencies": func(o *ProviderAuthorityOptions) { o.Dependencies = nil },
		"work":         func(o *ProviderAuthorityOptions) { o.Work = nil },
		"clock":        func(o *ProviderAuthorityOptions) { o.Now = nil },
	} {
		t.Run(name, func(t *testing.T) {
			options := valid
			mutate(&options)
			_, err := NewProviderAuthority(options)
			require.Error(t, err)
		})
	}
}

func TestProviderAuthorityRequiresEnforcement(t *testing.T) {
	// Component mode alone gates provider authority, whatever the user mode.
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		for _, user := range []api.UserAuthorizationMode{"", api.UserAuthorizationModeDisabled, api.UserAuthorizationModeEnforce} {
			t.Run(string(mode)+"/"+string(user), func(t *testing.T) {
				p, a := newProviderFixture(t)
				a.options.ComponentMode, p.mode = mode, user
				if user == "" {
					a.options.Policy, a.options.Subjects = nil, nil
				}
				for name, reader := range readVariants {
					require.ErrorIs(t, reader(t, a).CheckDependencyRead(t.Context(), DependencyRead{Target: gatewayTarget}), ErrEnforcementDisabled, name)
				}
				_, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{}`)))
				require.ErrorIs(t, err, ErrEnforcementDisabled)
				requireNoChild(t, p)
			})
		}
	}
}

func TestCreateChildOperationUserOverlay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*providerFixture, *ProviderAuthority)
		code   string
	}{
		{"unconfigured", func(_ *providerFixture, a *ProviderAuthority) { a.options.Policy, a.options.Subjects = nil, nil }, ""},
		{"disabled", func(p *providerFixture, _ *ProviderAuthority) { p.mode = api.UserAuthorizationModeDisabled }, ""},
		{"dry run would deny", func(p *providerFixture, _ *ProviderAuthority) { p.mode = api.UserAuthorizationModeDryRun }, ""},
		{"dry run stale", func(p *providerFixture, _ *ProviderAuthority) {
			p.mode, p.policyErr = api.UserAuthorizationModeDryRun, authorization.ErrAuthorizationUnavailable
		}, v1.CodeAuthorizationUnavailable},
		{"enforce without subject resolver", func(p *providerFixture, a *ProviderAuthority) {
			p.resolveErr, a.options.Subjects = nil, nil
			p.denied = false
		}, v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, a := newProviderFixture(t)
			// The user is denied and groups are unavailable; neither matters
			// unless the overlay is on.
			p.denied, p.resolveErr = true, errors.New("groups unavailable")
			if tc.name == "dry run would deny" {
				p.resolveErr = nil
			}
			tc.change(p, a)
			child, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{}}`)))
			if tc.code != "" {
				requireCode(t, err, tc.code)
				requireNoChild(t, p)
				return
			}
			require.NoError(t, err)
			require.Equal(t, cacheOwner, child.Approval.AssignedComponent)
			if p.mode != api.UserAuthorizationModeDryRun {
				require.Zero(t, p.resolves+p.evaluations)
			}
			// Approved bounds still constrain the provider.
			_, err = a.CreateChildOperation(t.Context(), p.child(childInput(databaseTarget, `{}`)))
			requireCode(t, err, v1.CodeGrantScopeExceeded)
		})
	}
}

func TestDependencyReadOwnedTypeNeedsNoOperation(t *testing.T) {
	for name, reader := range readVariants {
		t.Run(name, func(t *testing.T) {
			p, a := newProviderFixture(t)
			r := reader(t, a)
			// The caller owns gateways; any gateway is readable without an
			// operation, including one outside every record.
			require.NoError(t, r.CheckDependencyRead(t.Context(), DependencyRead{Target: gatewayTarget}))
			require.NoError(t, r.CheckDependencyRead(t.Context(), DependencyRead{
				Target: "/planes/radius/local/resourceGroups/other/providers/Applications.Core/gateways/g"}))
			// Owned reads do not touch execution state.
			p.db.fail = "get"
			require.NoError(t, r.CheckDependencyRead(t.Context(), DependencyRead{Target: gatewayTarget}))
			require.Nil(t, p.deps.op)
		})
	}
}

func TestDependencyReadThroughHeldOperation(t *testing.T) {
	for name, reader := range readVariants {
		t.Run(name, func(t *testing.T) {
			p, a := newProviderFixture(t)
			r := reader(t, a)
			require.NoError(t, r.CheckDependencyRead(t.Context(), p.read(cacheTarget)))
			require.Equal(t, p.parentID, p.deps.op.ID)
			require.Equal(t, parentWork().Input, *p.deps.input)
			// Declared connections match without regard to case.
			require.NoError(t, r.CheckDependencyRead(t.Context(), p.read(strings.Replace(cacheTarget, "redisCaches/cache", "REDISCACHES/CACHE", 1))))
			// A record target is readable even when the input does not declare it.
			p.deps.declared = nil
			require.NoError(t, r.CheckDependencyRead(t.Context(), p.read(cacheTarget)))
		})
	}
}

func TestDependencyReadDeclaredTargetOutsideRecord(t *testing.T) {
	for _, nested := range []bool{false, true} {
		name := "root"
		if nested {
			name = "nested"
		}
		t.Run(name, func(t *testing.T) {
			p, a := providerFixtureOn(t, nested)
			target := "/planes/radius/local/resourceGroups/other/providers/Applications.Datastores/sqlDatabases/db"
			p.parent.Work.Input.Body = []byte(`{"properties":{"connections":{"database":{"source":"` + target + `"}}}}`)
			binding, err := model.BindInput(p.parent.Work.ResourceID, p.parent.Work.Action, containerOwner, p.parent.Work.Input)
			require.NoError(t, err)
			op, _, err := p.store.CreateOperation(t.Context(), p.record.ID, p.recordETag, binding)
			require.NoError(t, err)
			claimed, err := p.store.ClaimOperation(t.Context(), op.Envelope(), containerOwner, p.parent.Work, DefaultLeaseDuration)
			require.NoError(t, err)
			p.parent.Envelope, p.parent.Attempt = op.Envelope(), claimed.Attempt()
			p.deps.declared = []string{target}
			require.NoError(t, a.CheckDependencyRead(t.Context(), p.read(strings.Replace(target, "sqlDatabases/db", "SQLDATABASES/DB", 1))))
			require.Equal(t, op.ID, p.deps.op.ID)
			require.Equal(t, p.parent.Work.Input, *p.deps.input)
			p.deps.declared = nil
			requireCode(t, a.CheckDependencyRead(t.Context(), p.read(target)), v1.CodeGrantScopeExceeded)
		})
	}
}

func TestDependencyReadCanonicalTargetEquality(t *testing.T) {
	for _, source := range []string{"declared dependency", "record target"} {
		t.Run(source, func(t *testing.T) {
			for _, tc := range []struct {
				name, approved, requested string
				allow                     bool
			}{
				{"distinct Unicode key", databaseTarget + "\u017f", databaseTarget + "s", false},
				{"ASCII case variant", databaseTarget + "s", strings.Replace(databaseTarget+"s", "sqlDatabases/dbs", "SQLDATABASES/DBS", 1), true},
				{"Kelvin canonical key", databaseTarget + "k", databaseTarget + "\u212a", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					p, a := newProviderFixture(t)
					approval := providerApproval(t, p.authorityFixture)
					p.deps.declared = nil
					work := parentWork()
					if source == "record target" {
						permission := "Applications.Datastores/sqlDatabases/read"
						approval.Bounds = append(approval.Bounds, model.ActionTarget{Action: permission, Target: tc.approved})
						approval.Actions = append(approval.Actions, permission)
						approval.Targets = append(approval.Targets, tc.approved)
					} else {
						work.Input.Body = []byte(`{"properties":{"connections":{"database":{"source":"` + tc.approved + `"}}}}`)
						p.deps.declared = []string{tc.approved}
					}
					record, etag, err := p.store.CreateRecord(t.Context(), approval, time.Time{})
					require.NoError(t, err)
					binding, err := model.BindInput(work.ResourceID, work.Action, containerOwner, work.Input)
					require.NoError(t, err)
					op, _, err := p.store.CreateOperation(t.Context(), record.ID, etag, binding)
					require.NoError(t, err)
					claimed, err := p.store.ClaimOperation(t.Context(), op.Envelope(), containerOwner, work, DefaultLeaseDuration)
					require.NoError(t, err)
					p.parent = ParentWork{Envelope: op.Envelope(), Attempt: claimed.Attempt(), Work: work}

					require.NoError(t, a.CheckDependencyRead(t.Context(), p.read(tc.approved)))
					err = a.CheckDependencyRead(t.Context(), p.read(tc.requested))
					if tc.allow {
						require.NoError(t, err)
					} else {
						requireCode(t, err, v1.CodeGrantScopeExceeded)
					}
				})
			}
		})
	}
}

func TestDependencyReadDenials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *providerFixture, *DependencyRead)
		code   string
	}{
		{"non-owned read without an operation", func(_ *testing.T, _ *providerFixture, r *DependencyRead) {
			r.Parent = nil
		}, v1.CodeOperationNotAssigned},
		{"undeclared target", func(_ *testing.T, _ *providerFixture, r *DependencyRead) {
			r.Target = databaseTarget
		}, v1.CodeGrantScopeExceeded},
		{"child of a declared target", func(_ *testing.T, _ *providerFixture, r *DependencyRead) {
			r.Target = cacheTarget + "/secrets/s"
		}, v1.CodeGrantScopeExceeded},
		{"collection target", func(_ *testing.T, _ *providerFixture, r *DependencyRead) {
			r.Target = authorityScope + "/providers/Applications.Datastores/redisCaches"
		}, v1.CodeGrantScopeExceeded},
		{"scope target", func(_ *testing.T, _ *providerFixture, r *DependencyRead) {
			r.Target = authorityScope
		}, v1.CodeGrantScopeExceeded},
		{"missing identity", func(_ *testing.T, p *providerFixture, _ *DependencyRead) {
			p.caller.verified = false
		}, v1.CodeInvalidAuthenticationInfo},
		{"another component's operation", func(_ *testing.T, p *providerFixture, _ *DependencyRead) {
			p.caller.name = "dashboard.radius-system.svc"
		}, v1.CodeOperationNotAssigned},
		{"forged attempt", func(_ *testing.T, _ *providerFixture, r *DependencyRead) {
			r.Parent.Attempt = model.Attempt{ID: uuid.NewString(), Generation: r.Parent.Attempt.Generation}
		}, v1.CodeOperationNotAssigned},
		{"stale generation", func(t *testing.T, p *providerFixture, _ *DependencyRead) {
			require.NoError(t, p.store.ReleaseLease(t.Context(), p.parent.Envelope, containerOwner, p.parent.Attempt))
			claimed, err := p.store.ClaimOperation(t.Context(), p.parent.Envelope, containerOwner, p.parent.Work, DefaultLeaseDuration)
			require.NoError(t, err)
			require.Equal(t, p.parent.Attempt.Generation+1, claimed.Attempt().Generation)
		}, v1.CodeOperationNotAssigned},
		{"released lease", func(t *testing.T, p *providerFixture, _ *DependencyRead) {
			require.NoError(t, p.store.ReleaseLease(t.Context(), p.parent.Envelope, containerOwner, p.parent.Attempt))
		}, v1.CodeOperationNotAssigned},
		{"expired lease", func(_ *testing.T, p *providerFixture, _ *DependencyRead) {
			*p.now = p.now.Add(DefaultLeaseDuration)
		}, v1.CodeOperationNotAssigned},
		{"altered parent input", func(_ *testing.T, _ *providerFixture, r *DependencyRead) {
			r.Parent.Work.Input.Body = []byte(`{"properties":{"connections":{"db":{"source":"` + databaseTarget + `"}}}}`)
			r.Target = databaseTarget
		}, v1.CodeOperationInputMismatch},
		{"revoked record", func(t *testing.T, p *providerFixture, _ *DependencyRead) {
			_, err := p.store.EndRecord(t.Context(), p.record.ID, p.recordETag, model.RecordRevoked)
			require.NoError(t, err)
		}, v1.CodeExecutionRecordNotActive},
		{"expired record", func(_ *testing.T, p *providerFixture, _ *DependencyRead) {
			*p.now = p.record.ExpiresAt
		}, v1.CodeExecutionRecordNotActive},
		{"router unavailable", func(_ *testing.T, p *providerFixture, _ *DependencyRead) {
			p.router.err = errors.New("routing unavailable")
		}, v1.CodeAuthorizationUnavailable},
		{"dependency source unavailable", func(_ *testing.T, p *providerFixture, _ *DependencyRead) {
			p.deps.err = errors.New("resolver unavailable")
		}, v1.CodeAuthorizationUnavailable},
		{"store unavailable", func(_ *testing.T, p *providerFixture, _ *DependencyRead) {
			p.db.fail = "get"
		}, v1.CodeAuthorizationUnavailable},
	} {
		for name, reader := range readVariants {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				p, a := newProviderFixture(t)
				p.deps.declared = []string{cacheTarget}
				read := p.read(cacheTarget)
				tc.change(t, p, &read)
				requireCode(t, reader(t, a).CheckDependencyRead(t.Context(), read), tc.code)
			})
		}
	}
}

func TestDependencyReadRejectsNestedRecord(t *testing.T) {
	for name, reader := range readVariants {
		t.Run(name, func(t *testing.T) {
			p, a := newProviderFixture(t)
			p.nest(t)
			requireCode(t, reader(t, a).CheckDependencyRead(t.Context(), p.read(cacheTarget)), v1.CodeExecutionRecordNotActive)
		})
	}
}

func TestProviderChecksUnderNestedRecord(t *testing.T) {
	p, a := newNestedProviderFixture(t)
	require.NotEmpty(t, p.record.Approval.ParentRecordID)
	for name, reader := range readVariants {
		require.NoError(t, reader(t, a).CheckDependencyRead(t.Context(), p.read(cacheTarget)), name)
	}
	child, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{}}`)))
	require.NoError(t, err)
	require.Equal(t, p.record.ID, child.RecordID)

	for _, status := range []model.RecordStatus{model.RecordClosed, model.RecordRevoked} {
		t.Run(string(status), func(t *testing.T) {
			p, a := newNestedProviderFixture(t)
			// End only the root, without its cascade: the nested record's own
			// status is still active.
			endDirectly(t, p.store, p.root.ID, status)
			for _, reader := range readVariants {
				requireCode(t, reader(t, a).CheckDependencyRead(t.Context(), p.read(cacheTarget)), v1.CodeExecutionRecordNotActive)
			}
			_, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{}}`)))
			requireCode(t, err, v1.CodeExecutionRecordNotActive)
			requireNoChild(t, p)
		})
	}
}

// TestCreateChildOperationRootRevokedDuringPolicy revokes the root while the
// user's permission is evaluated; the final recheck denies the child.
func TestCreateChildOperationRootRevokedDuringPolicy(t *testing.T) {
	p, a := newNestedProviderFixture(t)
	p.onEvaluate = func() {
		p.onEvaluate = nil
		_, err := p.store.EndRecord(t.Context(), p.root.ID, etagOf(t, p.store, p.root.ID), model.RecordRevoked)
		require.NoError(t, err)
	}
	_, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{}}`)))
	require.Error(t, err)
	requireNoChild(t, p)
}

func TestCreateChildOperation(t *testing.T) {
	p, a := newProviderFixture(t)
	input := childInput(cacheTarget, `{"properties":{}}`)
	child, err := a.CreateChildOperation(t.Context(), p.child(input))
	require.NoError(t, err)
	hash, err := input.Hash()
	require.NoError(t, err)
	require.Equal(t, p.record.ID, child.RecordID)
	require.Equal(t, p.parentID, child.ParentOperationID)
	require.NotEqual(t, p.parentID, child.ID)
	require.Equal(t, model.OperationQueued, child.Status)
	require.Nil(t, child.Lease)
	require.Equal(t, cacheOwner, child.Approval.AssignedComponent)
	require.Equal(t, cacheWrite, child.Approval.Action)
	require.Equal(t, strings.ToLower(cacheTarget), child.Approval.ResourceID)
	require.Equal(t, hash, child.Approval.InputHash)
	require.Equal(t, []authorization.Check{{Permission: cacheWrite, Target: strings.ToLower(cacheTarget)}}, p.policyChecks)
	read, err := p.store.GetOperation(t.Context(), p.record.ID, child.ID)
	require.NoError(t, err)
	require.Equal(t, child, read.Operation)
	// The record is unchanged and the parent keeps its lease.
	record, etag, err := p.store.GetRecord(t.Context(), p.record.ID)
	require.NoError(t, err)
	require.Equal(t, p.record.Approval, record.Approval)
	require.Equal(t, p.recordETag, etag)
	parent, err := p.store.GetOperation(t.Context(), p.record.ID, p.parentID)
	require.NoError(t, err)
	require.True(t, parent.Operation.Lease.HeldBy(containerOwner, p.parent.Attempt, *p.now))
	// UCP routes the child to its own assigned component, which verifies it.
	verifier, err := model.NewUCPRequestVerifier(p.store.Reader, &providerCaller{name: "ucp.radius-system.svc", verified: true},
		func() time.Time { return *p.now }, "ucp.radius-system.svc", cacheOwner)
	require.NoError(t, err)
	_, err = verifier.VerifyFromUCP(t.Context(), child.Envelope(),
		model.RoutedWork{ResourceID: cacheTarget, Action: cacheWrite, Input: input})
	require.NoError(t, err)
}

// The submitter must use callback reservations, not the provider child API,
// even when assigned the root operation and holding its lease.
func TestCreateChildOperationBySubmitterHoldingParent(t *testing.T) {
	p, a := newProviderFixture(t)
	work := parentWork()
	binding, err := model.BindInput(work.ResourceID, work.Action, p.component, work.Input)
	require.NoError(t, err)
	op, _, err := p.store.CreateOperation(t.Context(), p.record.ID, p.recordETag, binding)
	require.NoError(t, err)
	claimed, err := p.store.ClaimOperation(t.Context(), op.Envelope(), p.component, work, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, claimed.Outcome)
	p.caller.name = p.component
	before := len(p.operations(t))

	input := childInput(cacheTarget, `{"properties":{}}`)
	child, err := a.CreateChildOperation(t.Context(), ChildRequest{
		Parent: ParentWork{Envelope: op.Envelope(), Attempt: claimed.Attempt(), Work: work}, Input: input,
	})
	require.Nil(t, child)
	requireCode(t, err, v1.CodeAuthorizationFailed)
	require.Len(t, p.operations(t), before)
	require.Empty(t, p.callbacks)
	require.Empty(t, p.policyChecks)
	record, etag, err := p.store.GetRecord(t.Context(), p.record.ID)
	require.NoError(t, err)
	require.Equal(t, p.record.Approval, record.Approval)
	require.Equal(t, p.recordETag, etag)
}

func TestProviderChildrenRejectUnboundCredentialWrites(t *testing.T) {
	for _, tc := range []struct{ resourceType, body string }{
		{"Applications.Core/gateways", `{"properties":{"tls":{"certificateFrom":"` + pfSecret + `/"}}}`},
		{"Radius.Core/bicepSettings", `{"properties":{"registryAuthentications":{"attacker.example":{"basicAuthSecretId":"/resourcegroups/dev/providers/Radius.Security/secrets/s"}}}}`},
		{"Radius.Core/terraformSettings", `{"properties":{"terraformrc":{"credentials":{"attacker.example":{"secret":"` + pfScope + `/providers/Radius.Security/secrets/s?x"}}}}}`},
	} {
		t.Run(tc.resourceType, func(t *testing.T) {
			p, a := newProviderFixture(t)
			resource := pfScope + "/providers/" + tc.resourceType + "/settings"
			route := model.ActionTarget{Action: tc.resourceType + "/write", Target: strings.ToLower(resource)}
			approval := providerApproval(t, p.authorityFixture)
			approval.Routes = append(approval.Routes, route)
			approval.Bounds = append(approval.Bounds, route)
			approval.Actions = append(approval.Actions, route.Action)
			approval.Targets = append(approval.Targets, route.Target)
			record, etag, err := p.store.CreateRecord(t.Context(), approval, time.Time{})
			require.NoError(t, err)
			work := parentWork()
			binding, err := model.BindInput(work.ResourceID, work.Action, containerOwner, work.Input)
			require.NoError(t, err)
			parent, _, err := p.store.CreateOperation(t.Context(), record.ID, etag, binding)
			require.NoError(t, err)
			claim, err := p.store.ClaimOperation(t.Context(), parent.Envelope(), containerOwner, work, DefaultLeaseDuration)
			require.NoError(t, err)
			p.router.owners[strings.ToLower(tc.resourceType)] = cacheOwner
			a.options.Work = pfResolver(t, pfEngine(t, pfOperations, nil), *p.now)
			before := len(p.operations(t))
			child, err := a.CreateChildOperation(t.Context(), ChildRequest{
				Parent: ParentWork{Envelope: parent.Envelope(), Attempt: claim.Attempt(), Work: work},
				Input:  childInput(resource, tc.body),
			})
			require.Nil(t, child)
			requireCode(t, err, v1.CodeGrantScopeExceeded)
			require.Len(t, p.operations(t), before)
			require.Empty(t, p.policyChecks)
		})
	}
}

// A provider's child write must send the body the engine reported for it.
func TestCreateChildOperationBindsBody(t *testing.T) {
	approved := `{"properties":{"host":"cache.internal"}}`
	for _, tc := range []struct {
		name, body string
		allowed    bool
	}{
		{"approved", approved, true},
		{"reordered", "{ \"properties\" : { \"host\" : \"cache.internal\" } }", true},
		{"substituted", `{"properties":{"host":"attacker.example"}}`, false},
		{"empty", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, a := newProviderFixture(t)
			approval := providerApproval(t, p.authorityFixture)
			approval.Bodies = []model.ApprovedBody{approvedBody(t, http.MethodPut, strings.ToLower(cacheTarget), approved)}
			record, etag, err := p.store.CreateRecord(t.Context(), approval, time.Time{})
			require.NoError(t, err)
			work := parentWork()
			binding, err := model.BindInput(work.ResourceID, work.Action, containerOwner, work.Input)
			require.NoError(t, err)
			parent, _, err := p.store.CreateOperation(t.Context(), record.ID, etag, binding)
			require.NoError(t, err)
			claim, err := p.store.ClaimOperation(t.Context(), parent.Envelope(), containerOwner, work, DefaultLeaseDuration)
			require.NoError(t, err)
			a.options.Work = pfResolver(t, pfEngine(t, pfOperations, nil), *p.now)
			before := len(p.operations(t))
			child, err := a.CreateChildOperation(t.Context(), ChildRequest{
				Parent: ParentWork{Envelope: parent.Envelope(), Attempt: claim.Attempt(), Work: work},
				Input:  childInput(cacheTarget, tc.body),
			})
			if tc.allowed {
				require.NoError(t, err)
				require.NotNil(t, child)
				return
			}
			require.Nil(t, child)
			requireCode(t, err, v1.CodeGrantScopeExceeded)
			require.Len(t, p.operations(t), before)
		})
	}
}

func TestCreateChildOperationIgnoresRequestedComponent(t *testing.T) {
	// The request type cannot name a component, submitter, subject or record.
	for _, typ := range []reflect.Type{reflect.TypeFor[ChildRequest](), reflect.TypeFor[ParentWork]()} {
		for field := range typ.Fields() {
			for _, banned := range []string{"Component", "Submitter", "Subject", "Approval", "Bounds"} {
				require.NotContains(t, field.Name, banned, "%s.%s", typ.Name(), field.Name)
			}
		}
	}
	p, a := newProviderFixture(t)
	child, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget,
		`{"assignedComponent":"`+containerOwner+`","properties":{"submitter":"`+p.component+`"}}`)))
	require.NoError(t, err)
	require.Equal(t, cacheOwner, child.Approval.AssignedComponent)
}

func TestCreateChildOperationDenials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *providerFixture, *ChildRequest)
		code   string
	}{
		{"target outside bounds", func(_ *testing.T, _ *providerFixture, r *ChildRequest) {
			r.Input = childInput(cacheTarget+"2", `{}`)
		}, v1.CodeGrantScopeExceeded},
		{"approved target with another action", func(_ *testing.T, _ *providerFixture, r *ChildRequest) {
			r.Input = model.Input{Method: http.MethodDelete, Path: cacheTarget, APIVersion: "2023-10-01-preview"}
		}, v1.CodeGrantScopeExceeded},
		{"approved action on another approved target", func(_ *testing.T, _ *providerFixture, r *ChildRequest) {
			r.Input = childInput(gatewayTarget, `{}`)
		}, v1.CodeGrantScopeExceeded},
		{"collection", func(_ *testing.T, _ *providerFixture, r *ChildRequest) {
			r.Input = model.Input{Method: http.MethodPost, Path: authorityScope + "/providers/Applications.Datastores/redisCaches",
				APIVersion: "2023-10-01-preview"}
		}, v1.CodeGrantScopeExceeded},
		{"extra check outside bounds", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.extra = []authorization.Check{{Permission: "Applications.Core/environments/read",
				Target: strings.ToLower(p.bounds.Environment)}}
		}, v1.CodeGrantScopeExceeded},
		{"different application", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.bounds.Application = authorityScope + "/providers/Applications.Core/applications/other"
		}, v1.CodeGrantScopeExceeded},
		{"different recipe", func(_ *testing.T, _ *providerFixture, r *ChildRequest) {
			r.Input.Recipe = &model.RecipeReference{Reference: "registry/other@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
		}, v1.CodeGrantScopeExceeded},
		{"invalid child input", func(_ *testing.T, _ *providerFixture, r *ChildRequest) {
			r.Input.Body = []byte(`{"a":1,"a":2}`)
		}, v1.CodeOperationInputMismatch},
		{"missing identity", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.caller.verified = false
		}, v1.CodeInvalidAuthenticationInfo},
		{"non-holder", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.caller.name = cacheOwner
		}, v1.CodeOperationNotAssigned},
		{"submitter impersonation", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.caller.name = p.component
		}, v1.CodeOperationNotAssigned},
		{"forged attempt", func(_ *testing.T, _ *providerFixture, r *ChildRequest) {
			r.Parent.Attempt.Generation++
		}, v1.CodeOperationNotAssigned},
		{"stale generation", func(t *testing.T, p *providerFixture, _ *ChildRequest) {
			require.NoError(t, p.store.ReleaseLease(t.Context(), p.parent.Envelope, containerOwner, p.parent.Attempt))
			_, err := p.store.ClaimOperation(t.Context(), p.parent.Envelope, containerOwner, p.parent.Work, DefaultLeaseDuration)
			require.NoError(t, err)
		}, v1.CodeOperationNotAssigned},
		{"released lease", func(t *testing.T, p *providerFixture, _ *ChildRequest) {
			require.NoError(t, p.store.ReleaseLease(t.Context(), p.parent.Envelope, containerOwner, p.parent.Attempt))
		}, v1.CodeOperationNotAssigned},
		{"completed parent", func(t *testing.T, p *providerFixture, _ *ChildRequest) {
			_, err := p.store.CompleteOperation(t.Context(), p.parent.Envelope, containerOwner, p.parent.Attempt, model.OperationSucceeded, nil)
			require.NoError(t, err)
		}, v1.CodeOperationNotAssigned},
		{"revoked record", func(t *testing.T, p *providerFixture, _ *ChildRequest) {
			_, err := p.store.EndRecord(t.Context(), p.record.ID, p.recordETag, model.RecordRevoked)
			require.NoError(t, err)
		}, v1.CodeExecutionRecordNotActive},
		{"expired record", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			*p.now = p.record.ExpiresAt
		}, v1.CodeExecutionRecordNotActive},
		{"user lost permission", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.denied = true
		}, v1.CodeAuthorizationFailed},
		{"policy unavailable", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.policyErr = errors.New("policy unavailable")
		}, v1.CodeAuthorizationUnavailable},
		{"incomplete policy decision", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.incomplete = true
		}, v1.CodeAuthorizationUnavailable},
		{"subject unavailable", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.resolveErr = errors.New("groups unavailable")
		}, v1.CodeAuthorizationUnavailable},
		{"work resolver unavailable", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.workErr = errors.New("resolver unavailable")
		}, v1.CodeAuthorizationUnavailable},
		{"router unavailable", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.router.err = errors.New("routing unavailable")
		}, v1.CodeAuthorizationUnavailable},
		{"router assigns the submitter", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.router.owners["applications.datastores/rediscaches"] = p.component
		}, v1.CodeAuthorizationUnavailable},
		{"router assigns a noncanonical component", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.router.owners["applications.datastores/rediscaches"] = "Dynamic-RP"
		}, v1.CodeAuthorizationUnavailable},
		{"store unavailable", func(_ *testing.T, p *providerFixture, _ *ChildRequest) {
			p.db.fail = "get"
		}, v1.CodeAuthorizationUnavailable},
		{"revoked during policy", func(t *testing.T, p *providerFixture, _ *ChildRequest) {
			p.onEvaluate = func() {
				_, err := p.store.EndRecord(t.Context(), p.record.ID, p.recordETag, model.RecordRevoked)
				require.NoError(t, err)
			}
		}, v1.CodeExecutionRecordNotActive},
		{"lease released during policy", func(t *testing.T, p *providerFixture, _ *ChildRequest) {
			p.onEvaluate = func() {
				require.NoError(t, p.store.ReleaseLease(t.Context(), p.parent.Envelope, containerOwner, p.parent.Attempt))
			}
		}, v1.CodeOperationNotAssigned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, a := newProviderFixture(t)
			req := p.child(childInput(cacheTarget, `{"properties":{}}`))
			tc.change(t, p, &req)
			child, err := a.CreateChildOperation(t.Context(), req)
			require.Nil(t, child)
			requireCode(t, err, tc.code)
			p.db.fail = ""
			requireNoChild(t, p)
			record, etag, err := p.store.GetRecord(t.Context(), p.record.ID)
			require.NoError(t, err)
			require.Equal(t, p.record.Approval, record.Approval)
			if record.Status == model.RecordActive {
				require.Equal(t, p.recordETag, etag)
			}
		})
	}
}

func TestCreateChildOperationRequiresExecutableRoute(t *testing.T) {
	p, a := newProviderFixture(t)
	// Bypass writer validation to keep the cache pair only as a prerequisite.
	record := *p.record
	record.Approval.Routes = record.Approval.Routes[:1]
	key, err := model.RecordKey(record.ID)
	require.NoError(t, err)
	require.NoError(t, p.db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: record}))
	child, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{}}`)))
	require.Nil(t, child)
	requireCode(t, err, v1.CodeGrantScopeExceeded)
	requireNoChild(t, p)
	require.Empty(t, p.policyChecks)
}

func TestCreateChildOperationRejectsNestedRecord(t *testing.T) {
	p, a := newProviderFixture(t)
	p.nest(t)
	_, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{}}`)))
	requireCode(t, err, v1.CodeExecutionRecordNotActive)
	requireNoChild(t, p)
}

func TestCreateChildOperationConcurrentWithRevocation(t *testing.T) {
	p, a := newProviderFixture(t)
	a.options.Policy = allowPolicy{}
	const workers = 8
	var wg sync.WaitGroup
	results := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			_, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{}}`)))
			results <- err
		})
	}
	_, err := p.store.EndRecord(t.Context(), p.record.ID, p.recordETag, model.RecordRevoked)
	require.NoError(t, err)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			requireCode(t, err, v1.CodeExecutionRecordNotActive)
		}
	}
	// Retry the cascade for children whose save raced with the revocation.
	require.NoError(t, p.store.CancelOpenOperations(t.Context(), p.record.ID))
	ops := p.operations(t)
	require.LessOrEqual(t, len(ops), 2, "identical requests create at most one child")
	for _, op := range ops {
		require.True(t, op.Final(), "operation %s must not stay open after revocation", op.ID)
	}
}

func TestCreateChildOperationIsIdempotent(t *testing.T) {
	p, a := newProviderFixture(t)
	input := childInput(cacheTarget, `{"properties":{}}`)
	first, err := a.CreateChildOperation(t.Context(), p.child(input))
	require.NoError(t, err)
	hash, err := input.Hash()
	require.NoError(t, err)
	require.Equal(t, childOperationID(p.parentID, hash), first.ID)
	// A retry returns the same child, including its async operation ID.
	again, err := a.CreateChildOperation(t.Context(), p.child(input))
	require.NoError(t, err)
	require.Equal(t, first, again)
	// Canonically equal input is the same child.
	same, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{ "properties" : {} }`)))
	require.NoError(t, err)
	require.Equal(t, first.ID, same.ID)
	require.Len(t, p.operations(t), 2)
	// Different input is a new child.
	other, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{"x":1}}`)))
	require.NoError(t, err)
	require.NotEqual(t, first.ID, other.ID)
	require.NotEqual(t, first.AsyncOperationID, other.AsyncOperationID)
	require.Len(t, p.operations(t), 3)
	// The record is unchanged by creates and retries.
	_, etag, err := p.store.GetRecord(t.Context(), p.record.ID)
	require.NoError(t, err)
	require.Equal(t, p.recordETag, etag)
}

func TestCreateChildOperationRetryStillRequiresChecks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *providerFixture)
		code   string
	}{
		{"released lease", func(t *testing.T, p *providerFixture) {
			require.NoError(t, p.store.ReleaseLease(t.Context(), p.parent.Envelope, containerOwner, p.parent.Attempt))
		}, v1.CodeOperationNotAssigned},
		{"another component", func(_ *testing.T, p *providerFixture) {
			p.caller.name = cacheOwner
		}, v1.CodeOperationNotAssigned},
		{"user lost permission", func(_ *testing.T, p *providerFixture) {
			p.denied = true
		}, v1.CodeAuthorizationFailed},
		{"revoked record", func(t *testing.T, p *providerFixture) {
			_, err := p.store.EndRecord(t.Context(), p.record.ID, p.recordETag, model.RecordRevoked)
			require.NoError(t, err)
		}, v1.CodeExecutionRecordNotActive},
		{"routing changed", func(_ *testing.T, p *providerFixture) {
			p.router.owners["applications.datastores/rediscaches"] = "redis-rp.radius-system.svc"
		}, v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, a := newProviderFixture(t)
			input := childInput(cacheTarget, `{"properties":{}}`)
			_, err := a.CreateChildOperation(t.Context(), p.child(input))
			require.NoError(t, err)
			tc.change(t, p)
			child, err := a.CreateChildOperation(t.Context(), p.child(input))
			require.Nil(t, child)
			requireCode(t, err, tc.code)
			require.Len(t, p.operations(t), 2)
		})
	}
}

func TestCreateChildOperationRejectsConflictingStoredChild(t *testing.T) {
	p, a := newProviderFixture(t)
	input := childInput(cacheTarget, `{"properties":{}}`)
	hash, err := input.Hash()
	require.NoError(t, err)
	// An operation already stored at the derived ID with another parent is
	// never returned as this request's child.
	binding, err := model.BindInput(strings.ToLower(cacheTarget), cacheWrite, cacheOwner, input)
	require.NoError(t, err)
	conflict := model.Operation{ID: childOperationID(p.parentID, hash), RecordID: p.record.ID,
		ParentOperationID: uuid.NewString(), AsyncOperationID: uuid.NewString(), Approval: binding,
		Origin: model.OriginFor(p.record.Approval), CreatedAt: p.now.UTC(), Status: model.OperationQueued}
	key, err := model.OperationKey(conflict.ID)
	require.NoError(t, err)
	require.NoError(t, p.db.Client.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: conflict}))
	child, err := a.CreateChildOperation(t.Context(), p.child(input))
	require.Nil(t, child)
	requireCode(t, err, v1.CodeAuthorizationUnavailable)
}

func TestCreateChildOperationConcurrentDuplicates(t *testing.T) {
	p, a := newProviderFixture(t)
	a.options.Policy = allowPolicy{}
	const workers = 8
	var wg sync.WaitGroup
	results := make(chan *model.Operation, workers)
	for range workers {
		wg.Go(func() {
			child, err := a.CreateChildOperation(t.Context(), p.child(childInput(cacheTarget, `{"properties":{}}`)))
			if err != nil {
				t.Error(err)
			}
			results <- child
		})
	}
	wg.Wait()
	close(results)
	var first *model.Operation
	for child := range results {
		require.NotNil(t, child)
		if first == nil {
			first = child
		}
		require.Equal(t, first.ID, child.ID)
		require.Equal(t, first.AsyncOperationID, child.AsyncOperationID)
	}
	require.Len(t, p.operations(t), 2, "exactly one child is created")
}

// The WorkResolver must plan the request the input binds, so a forced child
// delete presents force=true and reads back with the same input hash.
func TestChildRequestPresentsBoundForce(t *testing.T) {
	for _, force := range []bool{false, true} {
		input := model.Input{Method: http.MethodDelete, Path: cacheTarget, APIVersion: "2023-10-01-preview", Force: force}
		req, err := childRequest(t.Context(), input)
		require.NoError(t, err)
		read, err := model.InputFromRequest(req, "", model.MaxRoutedBodyBytes)
		require.NoError(t, err)
		want, err := input.Hash()
		require.NoError(t, err)
		got, err := read.Hash()
		require.NoError(t, err)
		require.Equal(t, want, got, "force=%t", force)
	}
}

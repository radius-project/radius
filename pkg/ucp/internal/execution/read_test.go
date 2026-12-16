// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/dependency"
	"github.com/stretchr/testify/require"
)

type dependencyReader interface {
	CheckDependencyRead(context.Context, DependencyRead) error
}

// readVariants are the two public entry points to the one dependency-read
// evaluator. Each read test runs against both, so they must agree. The
// read-only authority is built from the ProviderAuthority's current options,
// after any test mutation.
var readVariants = map[string]func(*testing.T, *ProviderAuthority) dependencyReader{
	"provider": func(_ *testing.T, a *ProviderAuthority) dependencyReader { return a },
	"read-only": func(t *testing.T, a *ProviderAuthority) dependencyReader {
		t.Helper()
		r, err := NewDependencyReadAuthority(readOptions(a))
		require.NoError(t, err)
		return r
	},
}

func readOptions(a *ProviderAuthority) DependencyReadOptions {
	o := a.options
	return DependencyReadOptions{
		Store: o.Store, Identity: o.Identity, Router: o.Router, Dependencies: o.Dependencies, Now: o.Now,
		ComponentMode: o.ComponentMode, Controller: o.Controller,
	}
}

func TestNewDependencyReadAuthorityRequiresDependencies(t *testing.T) {
	_, a := newProviderFixture(t)
	valid := readOptions(a)
	_, err := NewDependencyReadAuthority(valid)
	require.NoError(t, err)
	for name, mutate := range map[string]func(*DependencyReadOptions){
		"store":        func(o *DependencyReadOptions) { o.Store = nil },
		"store reader": func(o *DependencyReadOptions) { o.Store = &Store{} },
		"identity":     func(o *DependencyReadOptions) { o.Identity = nil },
		"router":       func(o *DependencyReadOptions) { o.Router = nil },
		"dependencies": func(o *DependencyReadOptions) { o.Dependencies = nil },
		"clock":        func(o *DependencyReadOptions) { o.Now = nil },
		"controller without verifier": func(o *DependencyReadOptions) {
			o.Controller = &ControllerSources{Component: controllerComponent, ClusterID: sourceCluster}
		},
		"noncanonical controller": func(o *DependencyReadOptions) {
			o.Controller = &ControllerSources{Component: "controller", ClusterID: sourceCluster, Verifier: &stubVerifier{}}
		},
		"invalid controller cluster": func(o *DependencyReadOptions) {
			o.Controller = &ControllerSources{Component: controllerComponent, ClusterID: "", Verifier: &stubVerifier{}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			options := valid
			mutate(&options)
			r, err := NewDependencyReadAuthority(options)
			require.Error(t, err)
			require.Nil(t, r)
		})
	}
}

func TestDependencyReadAuthorityRequiresEnforcement(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, ""} {
		_, a := newProviderFixture(t)
		options := readOptions(a)
		options.ComponentMode = mode
		r, err := NewDependencyReadAuthority(options)
		require.NoError(t, err)
		require.ErrorIs(t, r.CheckDependencyRead(t.Context(), DependencyRead{Target: gatewayTarget}), ErrEnforcementDisabled)
	}
}

// TestDependencyReadWithoutControllerDeniesProvenance shows the read-only
// authority, like ProviderAuthority, denies work under a record carrying
// provenance when no controller is configured, and admits it only through
// the configured ControllerSources verifier.
func TestDependencyReadWithoutControllerDeniesProvenance(t *testing.T) {
	p, a, v := sourceProviderFixture(t)
	options := readOptions(a)
	require.NotNil(t, options.Controller)
	r, err := NewDependencyReadAuthority(options)
	require.NoError(t, err)
	require.NoError(t, r.CheckDependencyRead(t.Context(), p.read(cacheTarget)))

	v.fail(model.ErrSourceChanged)
	requireAuthorityCode(t, r.CheckDependencyRead(t.Context(), p.read(cacheTarget)), v1.CodeExecutionRecordNotActive)

	options.Controller = nil
	plain, err := NewDependencyReadAuthority(options)
	require.NoError(t, err)
	requireAuthorityCode(t, plain.CheckDependencyRead(t.Context(), p.read(cacheTarget)), v1.CodeGrantScopeExceeded)
	// An owned read never consults the record.
	require.NoError(t, plain.CheckDependencyRead(t.Context(), DependencyRead{Target: gatewayTarget}))
}

// TestDependencyReadWithServerOwnedSources wires the read-only authority and
// ProviderAuthority to UCP's real router and dependency resolver: no fake
// decides the positive path.
func TestDependencyReadWithServerOwnedSources(t *testing.T) {
	f, _ := newAuthorityFixture(t)
	now := func() time.Time { return *f.now }
	f.store = NewStore(inmemory.NewClient(), now)
	router, err := NewConfiguredRouter(routerUCP, []ComponentOwnership{
		{Component: containerOwner, Namespaces: []string{"Applications.Core"}},
		{Component: cacheOwner, Namespaces: []string{"Applications.Datastores"}},
	})
	require.NoError(t, err)

	declaredTarget := databaseTarget + "samplekey"
	recordTarget := cacheTarget + "samplekey"
	foreignTarget := "/planes/aws/aws/radius/local/resourceGroups/dev/providers/Applications.Datastores/sqlDatabases/foreign"
	unqualifiedTarget := "/radius/local/resourceGroups/dev/providers/Applications.Datastores/sqlDatabases/unqualified"
	approval := providerApproval(t, f)
	approval.Targets = append(approval.Targets, strings.ToLower(recordTarget))
	approval.Bounds = append(approval.Bounds, model.ActionTarget{Action: cacheWrite, Target: strings.ToLower(recordTarget)})
	record, etag, err := f.store.CreateRecord(t.Context(), approval, time.Time{})
	require.NoError(t, err)
	require.NotContains(t, record.Approval.Targets, strings.ToLower(declaredTarget), "the database must be readable only through the input")
	work := model.RoutedWork{ResourceID: authorityTarget, Action: containerWrite, Input: model.Input{
		Method: http.MethodPut, Path: authorityTarget, APIVersion: "2023-10-01-preview",
		Body: []byte(`{"properties":{"application":"` + authorityScope + `/providers/Applications.Core/applications/app",` +
			`"container":{"image":"web"},"connections":{"db":{"source":"` + declaredTarget + `"},` +
			`"foreign":{"source":"` + foreignTarget + `"},"unqualified":{"source":"` + unqualifiedTarget + `"}}}}`),
	}}
	binding, err := model.BindInput(work.ResourceID, work.Action, containerOwner, work.Input)
	require.NoError(t, err)
	op, _, err := f.store.CreateOperation(t.Context(), record.ID, etag, binding)
	require.NoError(t, err)
	claimed, err := f.store.ClaimOperation(t.Context(), op.Envelope(), containerOwner, work, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, claimed.Outcome)
	parent := ParentWork{Envelope: op.Envelope(), Attempt: claimed.Attempt(), Work: work}

	caller := &providerCaller{name: containerOwner, verified: true}
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	provider, err := NewProviderAuthority(ProviderAuthorityOptions{
		Store: f.store, Catalog: catalog, Identity: caller, Router: router, Dependencies: dependency.NewResolver(),
		Subjects: f, Work: f, Policy: f, Now: now, ComponentMode: authz.ModeEnforce,
	})
	require.NoError(t, err)
	reader, err := NewDependencyReadAuthority(DependencyReadOptions{
		Store: f.store, Identity: caller, Router: router, Dependencies: dependency.NewResolver(), Now: now,
		ComponentMode: authz.ModeEnforce,
	})
	require.NoError(t, err)

	altered := parent
	altered.Work.Input.Body = []byte(`{}`)
	for _, tc := range []struct {
		name   string
		read   DependencyRead
		code   string
		denied bool
	}{
		{name: "owned type without an operation", read: DependencyRead{Target: gatewayTarget}},
		{name: "declared by the bound input", read: DependencyRead{Target: declaredTarget, Parent: &parent}},
		{name: "declared target ASCII case", read: DependencyRead{Target: strings.Replace(declaredTarget, "sample", "SAMPLE", 1), Parent: &parent}},
		{name: "declared target Kelvin storage equivalent", read: DependencyRead{Target: strings.Replace(declaredTarget, "key", "\u212aey", 1), Parent: &parent}},
		{name: "declared target distinct storage key", denied: true, code: v1.CodeGrantScopeExceeded,
			read: DependencyRead{Target: strings.Replace(declaredTarget, "sample", "\u017fample", 1), Parent: &parent}},
		{name: "connection in a foreign plane with a nested Radius scope", denied: true, code: v1.CodeGrantScopeExceeded,
			read: DependencyRead{Target: foreignTarget, Parent: &parent}},
		{name: "unqualified connection with a Radius scope", denied: true, code: v1.CodeGrantScopeExceeded,
			read: DependencyRead{Target: unqualifiedTarget, Parent: &parent}},
		{name: "record target", read: DependencyRead{Target: cacheTarget, Parent: &parent}},
		{name: "record target ASCII case", read: DependencyRead{Target: strings.Replace(recordTarget, "sample", "SAMPLE", 1), Parent: &parent}},
		{name: "record target Kelvin storage equivalent", read: DependencyRead{Target: strings.Replace(recordTarget, "key", "\u212aey", 1), Parent: &parent}},
		{name: "record target distinct storage key", denied: true, code: v1.CodeGrantScopeExceeded,
			read: DependencyRead{Target: strings.Replace(recordTarget, "sample", "\u017fample", 1), Parent: &parent}},
		{name: "undeclared target", denied: true, code: v1.CodeGrantScopeExceeded,
			read: DependencyRead{Target: authorityScope + "/providers/Applications.Datastores/sqlDatabases/other", Parent: &parent}},
		{name: "unowned type", denied: true, code: v1.CodeGrantScopeExceeded,
			read: DependencyRead{Target: authorityScope + "/providers/Applications.Unowned/things/x", Parent: &parent}},
		{name: "non-owned read without an operation", denied: true, code: v1.CodeOperationNotAssigned,
			read: DependencyRead{Target: declaredTarget}},
		{name: "altered parent input", denied: true, code: v1.CodeOperationInputMismatch,
			read: DependencyRead{Target: declaredTarget, Parent: &altered}},
	} {
		for name, r := range map[string]dependencyReader{"provider": provider, "read-only": reader} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				err := r.CheckDependencyRead(t.Context(), tc.read)
				if !tc.denied {
					require.NoError(t, err)
					return
				}
				requireCode(t, err, tc.code)
			})
		}
	}
}

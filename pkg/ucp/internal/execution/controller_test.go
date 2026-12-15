// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
)

// stubVerifier stands in for the controller host's trusted Kubernetes reads.
type stubVerifier struct {
	err   atomic.Pointer[error]
	calls atomic.Int32
	// terminating fails only the creation-aware check.
	terminating atomic.Pointer[error]
}

func (v *stubVerifier) VerifySource(context.Context, model.Provenance) error {
	v.calls.Add(1)
	if err := v.err.Load(); err != nil {
		return *err
	}
	return nil
}

func (v *stubVerifier) VerifyCreationSource(ctx context.Context, prov model.Provenance) error {
	if err := v.VerifySource(ctx, prov); err != nil {
		return err
	}
	if err := v.terminating.Load(); err != nil {
		return *err
	}
	return nil
}

func (v *stubVerifier) fail(err error) { v.err.Store(&err) }

func (v *stubVerifier) terminate() {
	err := fmt.Errorf("%w: creation source is terminating", model.ErrSourceChanged)
	v.terminating.Store(&err)
}

// newControllerFixture returns an authority that accepts source records from
// controllerComponent on sourceCluster, with the fixture's verified component
// set to that controller.
func newControllerFixture(t *testing.T) (*authorityFixture, *Authority, *stubVerifier) {
	t.Helper()
	f, _ := newAuthorityFixture(t)
	v := &stubVerifier{}
	a := controllerAuthority(t, f, v, f)
	f.component = controllerComponent
	return f, a, v
}

func controllerAuthority(t *testing.T, f *authorityFixture, v model.SourceVerifier, policy PolicyEvaluator) *Authority {
	t.Helper()
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	a, err := NewAuthority(AuthorityOptions{
		Store: f.store, Catalog: catalog, Identities: f, Subjects: f, Work: f, Policy: policy,
		Submitter: "bicep-de.radius-system.svc", Now: func() time.Time { return *f.now },
		ComponentMode: authz.ModeEnforce,
		Controller:    &ControllerSources{Component: controllerComponent, ClusterID: sourceCluster, Verifier: v},
	})
	require.NoError(t, err)
	return a
}

// sourceGeneration returns the current policy generation of a's store,
// advancing it to 1 if it has none, with its mapping publication complete.
func sourceGeneration(t *testing.T, a *Authority) uint64 {
	t.Helper()
	s, ok := a.options.Store.(*Store)
	require.True(t, ok, "the authority must use a *Store")
	return publishedGeneration(t, s)
}

func issueSource(t *testing.T, a *Authority) *model.Record {
	t.Helper()
	r, err := a.IssueSource(t.Context(), authorityRequest(), sourceProvenance(), sourceGeneration(t, a), admitAll)
	require.NoError(t, err)
	return r
}

// subjectApproval is a source approval carrying the fixture's encoded subject
// and bounds, so a derived delete-only record resolves that subject.
func subjectApproval(t *testing.T, f *authorityFixture, p model.Provenance) model.Approval {
	t.Helper()
	subject, err := encodeSubject(f.identity.Principal)
	require.NoError(t, err)
	a := sourceApproval(p)
	a.Subject, a.Application, a.Environment = subject, f.bounds.Application, f.bounds.Environment
	return a
}

func storeRecord(t *testing.T, s *Store, r model.Record) {
	t.Helper()
	key, err := model.RecordKey(r.ID)
	require.NoError(t, err)
	require.NoError(t, s.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: r}))
}

func TestNewAuthorityValidatesController(t *testing.T) {
	f, _ := newAuthorityFixture(t)
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	options := func(c *ControllerSources) AuthorityOptions {
		return AuthorityOptions{
			Store: f.store, Catalog: catalog, Identities: f, Subjects: f, Work: f, Policy: f,
			Now: func() time.Time { return *f.now }, Submitter: f.component,
			ComponentMode: authz.ModeEnforce, Controller: c,
		}
	}
	// Every other dependency is valid, so each failure below comes from
	// controller validation.
	_, err = NewAuthority(options(&ControllerSources{Component: controllerComponent, ClusterID: sourceCluster, Verifier: &stubVerifier{}}))
	require.NoError(t, err)
	for name, c := range map[string]ControllerSources{
		"submitter":     {Component: f.component, ClusterID: sourceCluster, Verifier: &stubVerifier{}},
		"noncanonical":  {Component: "Controller", ClusterID: sourceCluster, Verifier: &stubVerifier{}},
		"no verifier":   {Component: controllerComponent, ClusterID: sourceCluster},
		"no cluster":    {Component: controllerComponent, Verifier: &stubVerifier{}},
		"bad cluster":   {Component: controllerComponent, ClusterID: "Cluster A", Verifier: &stubVerifier{}},
		"control chars": {Component: controllerComponent, ClusterID: "cluster\n", Verifier: &stubVerifier{}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewAuthority(options(&c))
			require.ErrorContains(t, err, "controller sources")
		})
	}
}

func TestIssueSource(t *testing.T) {
	f, a, v := newControllerFixture(t)
	record := issueSource(t, a)
	p := sourceProvenance()
	require.Equal(t, &p, record.Approval.Provenance)
	require.Equal(t, controllerComponent, record.Approval.Submitter)
	require.False(t, record.Approval.DeleteOnly)
	require.Equal(t, int32(4), v.calls.Load(), "the source is verified around policy evaluation and record publication")
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()))

	// A plain Issue is the configured submitter's, never the controller's.
	plain, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.Nil(t, plain.Approval.Provenance)
	require.Equal(t, "bicep-de.radius-system.svc", plain.Approval.Submitter)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, plain.ID), authorityRequest()), v1.CodeAuthorizationFailed)

	// The stored envelope is a copy; the caller cannot rebind it.
	stored, _, err := f.store.GetRecord(t.Context(), record.ID)
	require.NoError(t, err)
	record.Approval.Provenance.Source.UID = ownerUID
	require.Equal(t, sourceUID, stored.Approval.Provenance.Source.UID)
}

func TestIssueSourceDenials(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*authorityFixture, *stubVerifier, *model.Provenance, *Admission)
		code   string
	}{
		"unverified component": {func(f *authorityFixture, _ *stubVerifier, _ *model.Provenance, _ *Admission) { f.verified = false }, v1.CodeInvalidAuthenticationInfo},
		"submitter component": {func(f *authorityFixture, _ *stubVerifier, _ *model.Provenance, _ *Admission) {
			f.component = "bicep-de.radius-system.svc"
		}, v1.CodeAuthorizationFailed},
		"other cluster": {func(_ *authorityFixture, _ *stubVerifier, p *model.Provenance, _ *Admission) {
			p.ClusterID = "cluster-b"
		}, v1.CodeGrantScopeExceeded},
		"malformed": {func(_ *authorityFixture, _ *stubVerifier, p *model.Provenance, _ *Admission) { p.Source.UID = "WEB" }, v1.CodeGrantScopeExceeded},
		"no namespace UID": {func(_ *authorityFixture, _ *stubVerifier, p *model.Provenance, _ *Admission) {
			p.Namespace.UID = ""
		}, v1.CodeGrantScopeExceeded},
		"source changed": {func(_ *authorityFixture, v *stubVerifier, _ *model.Provenance, _ *Admission) {
			v.fail(fmt.Errorf("%w: uid differs", model.ErrSourceChanged))
		}, v1.CodeExecutionRecordNotActive},
		"verifier unavailable": {func(_ *authorityFixture, v *stubVerifier, _ *model.Provenance, _ *Admission) {
			v.fail(errors.New("apiserver unavailable"))
		}, v1.CodeAuthorizationUnavailable},
		"not admitted": {func(_ *authorityFixture, _ *stubVerifier, _ *model.Provenance, admit *Admission) {
			*admit = func(context.Context, model.Approval) error { return errors.New("namespace not mapped") }
		}, v1.CodeAuthorizationFailed},
		"policy denied": {func(f *authorityFixture, _ *stubVerifier, _ *model.Provenance, _ *Admission) { f.denied = true }, v1.CodeAuthorizationFailed},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, v := newControllerFixture(t)
			p, admit := sourceProvenance(), Admission(admitAll)
			tc.change(f, v, &p, &admit)
			_, err := a.IssueSource(t.Context(), authorityRequest(), p, sourceGeneration(t, a), admit)
			requireAuthorityCode(t, err, tc.code)
			require.Empty(t, activeRecords(t, f.store))
		})
	}

	t.Run("no controller configured", func(t *testing.T) {
		f, a := newAuthorityFixture(t)
		_, err := a.IssueSource(t.Context(), authorityRequest(), sourceProvenance(), sourceGeneration(t, a), admitAll)
		requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
		require.Empty(t, activeRecords(t, f.store))
	})
	t.Run("nil admission", func(t *testing.T) {
		f, a, _ := newControllerFixture(t)
		_, err := a.IssueSource(t.Context(), authorityRequest(), sourceProvenance(), sourceGeneration(t, a), nil)
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
		require.Empty(t, activeRecords(t, f.store))
	})
	t.Run("enforcement disabled", func(t *testing.T) {
		f, _ := newAuthorityFixture(t)
		catalog, err := authorization.NewCatalog(nil)
		require.NoError(t, err)
		a, err := NewAuthority(AuthorityOptions{
			Store: f.store, Catalog: catalog, Identities: f, Subjects: f, Work: f, Policy: f,
			Submitter: f.component, Now: func() time.Time { return *f.now }, ComponentMode: authz.ModeDryRun,
			Controller: &ControllerSources{Component: controllerComponent, ClusterID: sourceCluster, Verifier: &stubVerifier{}},
		})
		require.NoError(t, err)
		_, err = a.IssueSource(t.Context(), authorityRequest(), sourceProvenance(), sourceGeneration(t, a), admitAll)
		require.ErrorIs(t, err, ErrEnforcementDisabled)
		_, err = a.DeriveDeleteOnly(t.Context(), sourceProvenance())
		require.ErrorIs(t, err, ErrEnforcementDisabled)
	})
}

func TestIssueSourceRevalidatesAcrossPublication(t *testing.T) {
	for _, phase := range []int{1, 2} {
		for _, change := range []string{"source deleted", "owner deleted", "verifier unavailable"} {
			t.Run(fmt.Sprintf("admission=%d/%s", phase, change), func(t *testing.T) {
				f, a, v := newControllerFixture(t)
				calls := 0
				var sourceErr error = model.ErrSourceChanged
				code := v1.CodeExecutionRecordNotActive
				if change == "verifier unavailable" {
					sourceErr = errors.New("live source read unavailable")
					code = v1.CodeAuthorizationUnavailable
				}
				record, err := a.IssueSource(t.Context(), authorityRequest(), sourceProvenance(), sourceGeneration(t, a),
					func(context.Context, model.Approval) error {
						calls++
						if calls != phase {
							return nil
						}
						v.fail(sourceErr)
						if change != "verifier unavailable" {
							uid := sourceUID
							if change == "owner deleted" {
								uid = ownerUID
							}
							ended, err := f.store.RevokeObject(t.Context(), sourceCluster, sourceProvenance().Namespace, uid)
							require.NoError(t, err)
							if phase == 1 {
								require.Empty(t, ended, "revocation completed before the record was published")
							}
						}
						return nil
					})
				requireAuthorityCode(t, err, code)
				require.ErrorIs(t, err, sourceErr)
				require.Nil(t, record)
				require.Empty(t, activeRecords(t, f.store), "issuance cannot leave returned authority for a disappeared source")
			})
		}
	}
}

func TestSourceCallbackDenials(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*testing.T, *authorityFixture, *stubVerifier, *model.Record)
		code   string
	}{
		"source recreated": {func(_ *testing.T, _ *authorityFixture, v *stubVerifier, _ *model.Record) {
			v.fail(fmt.Errorf("%w: uid differs", model.ErrSourceChanged))
		}, v1.CodeExecutionRecordNotActive},
		"verifier unavailable": {func(_ *testing.T, _ *authorityFixture, v *stubVerifier, _ *model.Record) {
			v.fail(errors.New("apiserver unavailable"))
		}, v1.CodeAuthorizationUnavailable},
		"other component": {func(_ *testing.T, f *authorityFixture, _ *stubVerifier, _ *model.Record) {
			f.component = "bicep-de.radius-system.svc"
		}, v1.CodeAuthorizationFailed},
		// A record without provenance carries no policy generation.
		"provenance removed": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, r *model.Record) {
			r.Approval.Provenance, r.PolicyGeneration = nil, 0
			storeRecord(t, f.store, *r)
		}, v1.CodeGrantScopeExceeded},
		// The anchor's operation can no longer be read under a malformed record.
		"malformed provenance": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, r *model.Record) {
			r.Approval.Provenance.Namespace.UID = "not-a-uid"
			storeRecord(t, f.store, *r)
		}, v1.CodeOperationNotAssigned},
		"other cluster": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, r *model.Record) {
			r.Approval.Provenance.ClusterID = "cluster-b"
			storeRecord(t, f.store, *r)
		}, v1.CodeGrantScopeExceeded},
		"non-controller record with provenance": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, r *model.Record) {
			r.Approval.Submitter = "bicep-de.radius-system.svc"
			storeRecord(t, f.store, *r)
			f.component = "bicep-de.radius-system.svc"
		}, v1.CodeOperationNotAssigned}, // the anchor is the controller's operation
		"source revoked": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, _ *model.Record) {
			_, err := f.store.RevokeObject(t.Context(), sourceCluster, sourceProvenance().Namespace, sourceUID)
			require.NoError(t, err)
		}, v1.CodeExecutionRecordNotActive},
		"owner revoked": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, _ *model.Record) {
			_, err := f.store.RevokeObject(t.Context(), sourceCluster, sourceProvenance().Namespace, ownerUID)
			require.NoError(t, err)
		}, v1.CodeExecutionRecordNotActive},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, v := newControllerFixture(t)
			record := issueSource(t, a)
			anchor := anchorFor(t, a, record.ID)
			tc.change(t, f, v, record)
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), tc.code)
		})
	}

	t.Run("no controller configured", func(t *testing.T) {
		f, a, _ := newControllerFixture(t)
		record := issueSource(t, a)
		pf, plain := newAuthorityFixture(t)
		pf.component = controllerComponent
		plain.options.Store = f.store
		requireAuthorityCode(t, plain.CheckCallback(t.Context(), anchorFor(t, plain, record.ID), authorityRequest()), v1.CodeGrantScopeExceeded)
	})
}

func TestIssueNestedSourceRecord(t *testing.T) {
	f, a, v := newControllerFixture(t)
	f.plan.Requests = []Route{{Method: http.MethodPut, Path: authorityTarget}, {Method: http.MethodDelete, Path: nestedOther}}
	parent := issueSource(t, a)
	f.plan.Requests = f.plan.Requests[:1]
	child, err := a.IssueNested(t.Context(), parent.ID, authorityRequest())
	require.NoError(t, err)
	require.Equal(t, parent.Approval.Provenance, child.Approval.Provenance, "a child keeps the parent's envelope")
	require.Equal(t, controllerComponent, child.Approval.Submitter)
	anchor := anchorFor(t, a, child.ID)
	require.NoError(t, a.CheckCallback(t.Context(), anchor, authorityRequest()))

	v.fail(model.ErrSourceChanged)
	_, err = a.IssueNested(t.Context(), parent.ID, authorityRequest())
	requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), v1.CodeExecutionRecordNotActive)

	// Revoking the source's namespace ends the parent and its child.
	v.err.Store(nil)
	ended, err := f.store.RevokeNamespace(t.Context(), sourceCluster, sourceProvenance().Namespace,
		func(model.Approval) bool { return false })
	require.NoError(t, err)
	require.Contains(t, ended, parent.ID)
	require.Equal(t, model.RecordRevoked, recordStatus(t, f.store, child.ID), "the cascade ends the child")
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), v1.CodeExecutionRecordNotActive)
}

// recordIssued inventories ownedResource as created under record.
func recordIssued(t *testing.T, f *authorityFixture, record *model.Record) {
	t.Helper()
	w := claimOn(t, f.store, record, etagOf(t, f.store, record.ID), ownedWrite, ownedResource)
	w.prepare(t, f.store, ownedResource)
	_, err := f.store.RecordOwnedOutput(t.Context(), w.envelope, worker, w.attempt, ownedResource, w.preparationID, model.OutputScope{})
	require.NoError(t, err)
}

func TestDeriveDeleteOnly(t *testing.T) {
	f, a, _ := newControllerFixture(t)
	source := issueSource(t, a)
	recordIssued(t, f, source)

	// The namespace principal's role assignments narrow: create authority ends,
	// but cleanup can still be derived from its inventory.
	ended, err := f.store.RevokeNamespace(t.Context(), sourceCluster, sourceProvenance().Namespace,
		func(model.Approval) bool { return false })
	require.NoError(t, err)
	require.Equal(t, []string{source.ID}, ended)

	f.policyChecks = nil
	records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
	require.NoError(t, err)
	require.Len(t, records, 1)
	record := records[0]
	p := sourceProvenance()
	require.Equal(t, model.Approval{
		Subject: source.Approval.Subject, Submitter: controllerComponent, Application: f.bounds.Application,
		Environment: f.bounds.Environment, Provenance: &p, DeleteOnly: true,
		TemplateDigest: DeleteOnlyDigest([]string{ownedResource}),
		Actions:        []string{ownedDelete}, Targets: []string{ownedResource},
		Bounds: []model.ActionTarget{{Action: ownedDelete, Target: ownedResource}},
		Routes: []model.ActionTarget{{Action: ownedDelete, Target: ownedResource}},
	}, record.Approval)
	require.Equal(t, f.now.Add(DefaultLifetime), record.ExpiresAt)
	require.Equal(t, []authorization.Check{{Permission: ownedDelete, Target: ownedResource}}, f.policyChecks,
		"the subject's current delete permission is checked")

	again, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
	require.NoError(t, err)
	require.Len(t, again, 1)
	require.Equal(t, record.ID, again[0].ID, "a repeat returns the active record")
	require.Equal(t, []string{record.ID}, activeRecords(t, f.store))

	// The resolver must report the record's delete-only bounds: no template
	// and no recipe.
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), httptest.NewRequest(http.MethodDelete, authorityTarget, nil)), v1.CodeGrantScopeExceeded)
	f.bounds = deleteOnlyBounds(f)
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), httptest.NewRequest(http.MethodDelete, authorityTarget, nil)))
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), authorityRequest()), v1.CodeGrantScopeExceeded)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), httptest.NewRequest(http.MethodDelete, nestedOther, nil)), v1.CodeGrantScopeExceeded)

	// Delete-only records survive a narrowing but not a recreated namespace.
	ended, err = f.store.RevokeNamespace(t.Context(), sourceCluster, sourceProvenance().Namespace,
		func(model.Approval) bool { return false })
	require.NoError(t, err)
	require.Empty(t, ended)
	ended, err = f.store.RevokeNamespace(t.Context(), sourceCluster,
		model.NamespaceKey{Name: "team-a", UID: "99999999-9999-4999-8999-999999999999"}, func(model.Approval) bool { return true })
	require.NoError(t, err)
	require.Equal(t, []string{record.ID}, ended)
}

func TestDeriveDeleteOnlyMixedApprovals(t *testing.T) {
	for _, field := range []string{"environment", "application", "subject"} {
		t.Run(field, func(t *testing.T) {
			f, a, _ := newControllerFixture(t)
			first := subjectApproval(t, f, sourceProvenance())
			second := first
			subjects := &cleanupSubjectResolver{}
			a.options.Subjects = subjects
			switch field {
			case "environment":
				second.Environment += "2"
			case "application":
				second.Application += "2"
			case "subject":
				principal := f.identity.Principal
				principal.Subject = new("bob")
				var err error
				second.Subject, err = encodeSubject(principal)
				require.NoError(t, err)
			}
			recordOutput(t, f.store, first, ownedResource)
			recordOutput(t, f.store, second, ownedResource+"2")
			records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
			require.NoError(t, err, "valid reconciles may leave outputs with different approvals")
			require.Len(t, records, 2)
			require.Equal(t, []string{first.Subject, second.Subject}, subjects.resolved)
			require.Equal(t, 2, f.evaluations, "each partition gets its own policy evaluation")
			for i, expected := range []model.Approval{first, second} {
				record := records[i]
				resourceID := []string{ownedResource, ownedResource + "2"}[i]
				require.Equal(t, expected.Subject, record.Approval.Subject)
				require.Equal(t, expected.Application, record.Approval.Application)
				require.Equal(t, expected.Environment, record.Approval.Environment)
				require.Equal(t, []model.ActionTarget{{Action: ownedDelete, Target: resourceID}}, record.Approval.Bounds)
				require.Equal(t, DeleteOnlyDigest([]string{resourceID}), record.Approval.TemplateDigest)
				require.NoError(t, model.CheckWorkScope(t.Context(), f.store.InventoryReader, record.Approval, ownedDelete, resourceID))
				require.ErrorIs(t, model.CheckWorkScope(t.Context(), f.store.InventoryReader, record.Approval, ownedDelete,
					[]string{ownedResource + "2", ownedResource}[i]), model.ErrOutsideBounds)
			}
			again, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
			require.NoError(t, err)
			require.Len(t, again, 2)
			for i := range records {
				require.Equal(t, records[i].ID, again[i].ID)
			}
		})
	}
}

func TestDeriveDeleteOnlyCanonicalPartitions(t *testing.T) {
	for _, field := range []string{"environment", "application"} {
		t.Run(field, func(t *testing.T) {
			f, a, _ := newControllerFixture(t)
			first := subjectApproval(t, f, sourceProvenance())
			second := first
			switch field {
			case "environment":
				second.Environment = strings.ToUpper(second.Environment)
			case "application":
				second.Application = strings.ToUpper(second.Application)
			}
			require.NotEqual(t, first, second)
			subjects := &cleanupSubjectResolver{}
			a.options.Subjects = subjects
			recordOutput(t, f.store, first, ownedResource)
			recordOutput(t, f.store, second, ownedResource+"2")

			records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
			require.NoError(t, err)
			require.Len(t, records, 1)
			require.Equal(t, []string{first.Subject}, subjects.resolved)
			require.Equal(t, 1, f.evaluations)
			require.Equal(t, first.Application, records[0].Approval.Application)
			require.Equal(t, first.Environment, records[0].Approval.Environment)
			require.Equal(t, []model.ActionTarget{
				{Action: ownedDelete, Target: ownedResource},
				{Action: ownedDelete, Target: ownedResource + "2"},
			}, records[0].Approval.Bounds)
		})
	}
}

type cleanupSubjectResolver struct {
	resolved []string
}

func (s *cleanupSubjectResolver) Resolve(_ context.Context, principal api.Principal) (authorization.Identity, error) {
	subject, err := encodeSubject(principal)
	if err != nil {
		return authorization.Identity{}, err
	}
	s.resolved = append(s.resolved, subject)
	return authorization.Identity{Principal: principal}, nil
}

func TestDeriveDeleteOnlyRevalidatesOtherPartition(t *testing.T) {
	f, a, _ := newControllerFixture(t)
	first := subjectApproval(t, f, sourceProvenance())
	second := first
	second.Environment += "2"
	recordOutput(t, f.store, first, ownedResource)
	recordOutput(t, f.store, second, ownedResource+"2")
	f.onEvaluate = func() {
		f.onEvaluate = nil
		second.Environment += "3"
		recordOutput(t, f.store, second, ownedResource+"2")
	}
	records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.Equal(t, first.Environment, records[0].Approval.Environment)
	require.Equal(t, second.Environment, records[1].Approval.Environment)
}

func deleteOnlyBounds(f *authorityFixture) WorkBounds {
	return WorkBounds{Application: f.bounds.Application, Environment: f.bounds.Environment,
		TemplateDigest: DeleteOnlyDigest([]string{ownedResource})}
}

func TestDeleteOnlyCallbackRechecksInventory(t *testing.T) {
	f, a, _ := newControllerFixture(t)
	recordIssued(t, f, issueSource(t, a))
	records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
	require.NoError(t, err)
	require.Len(t, records, 1)
	record := records[0]
	f.bounds = deleteOnlyBounds(f)
	del := func() *http.Request { return httptest.NewRequest(http.MethodDelete, authorityTarget, nil) }
	require.NoError(t, a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), del()))
	f.plan.Bounds, f.plan.Requests = f.bounds, []Route{{Method: http.MethodDelete, Path: authorityTarget}}
	child, err := a.IssueNested(t.Context(), record.ID, del())
	require.NoError(t, err)
	require.True(t, child.Approval.DeleteOnly)
	require.Equal(t, record.Approval.Provenance, child.Approval.Provenance)
	childAnchor := anchorFor(t, a, child.ID)
	require.NoError(t, a.CheckCallback(t.Context(), childAnchor, del()))
	recordAnchor := anchorFor(t, a, record.ID)

	// Another source proved, by a create-only write, that it now owns the ID.
	recordOutput(t, f.store, sourceApproval(withSource(sourceProvenance(), "api", "77777777-7777-4777-8777-777777777777")), ownedResource)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), recordAnchor, del()), v1.CodeGrantScopeExceeded)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), childAnchor, del()), v1.CodeGrantScopeExceeded)
	_, err = a.IssueNested(t.Context(), record.ID, del())
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
	_, err = a.DeriveDeleteOnly(t.Context(), sourceProvenance())
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
}

func TestDeleteOnlyCallbackRechecksInventoryAfterPolicy(t *testing.T) {
	f, a, _ := newControllerFixture(t)
	source := issueSource(t, a)
	recordIssued(t, f, source)
	writer := claimOn(t, f.store, source, etagOf(t, f.store, source.ID), ownedWrite, ownedResource)
	records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
	require.NoError(t, err)
	require.Len(t, records, 1)
	record := records[0]
	f.bounds = deleteOnlyBounds(f)
	f.onEvaluate = func() { writer.prepare(t, f.store, ownedResource) }
	err = a.CheckCallback(t.Context(), anchorFor(t, a, record.ID), httptest.NewRequest(http.MethodDelete, authorityTarget, nil))
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
}

type inventoryReadHook struct {
	model.InventoryReader
	read func(context.Context, string) (*model.OwnedOutput, string, error)
}

func (r inventoryReadHook) GetOwnedOutput(ctx context.Context, id string) (*model.OwnedOutput, string, error) {
	return r.read(ctx, id)
}

func TestDeleteOnlyChildRechecksInventory(t *testing.T) {
	for _, phase := range []string{"policy", "insertion"} {
		t.Run(phase, func(t *testing.T) {
			p, a, _ := sourceProviderFixture(t)
			prov := sourceProvenance()
			owned := subjectApproval(t, p.authorityFixture, prov)
			targets := []string{strings.ToLower(authorityTarget), strings.ToLower(cacheTarget)}
			for _, target := range targets {
				recordOutput(t, p.store, owned, target)
			}
			writer := claimWrite(t, p.store, owned, cacheWrite, targets[1])
			approval := owned
			approval.DeleteOnly, approval.Recipe = true, nil
			approval.Actions = []string{ownedDelete, "Applications.Datastores/redisCaches/delete"}
			approval.Targets = targets
			approval.Bounds = []model.ActionTarget{
				{Action: approval.Actions[0], Target: targets[0]},
				{Action: approval.Actions[1], Target: targets[1]},
			}
			approval.Routes = approval.Bounds
			approval.TemplateDigest = DeleteOnlyDigest(targets)
			record := createSource(t, p.store, approval)
			input := model.Input{Method: http.MethodDelete, Path: authorityTarget, APIVersion: "2023-10-01-preview"}
			work := model.RoutedWork{ResourceID: authorityTarget, Action: ownedDelete, Input: input}
			binding, err := model.BindInput(work.ResourceID, work.Action, containerOwner, work.Input)
			require.NoError(t, err)
			op, _, err := p.store.CreateOperation(t.Context(), record.ID, etagOf(t, p.store, record.ID), binding)
			require.NoError(t, err)
			claimed, err := p.store.ClaimOperation(t.Context(), op.Envelope(), containerOwner, work, DefaultLeaseDuration)
			require.NoError(t, err)
			p.parent = ParentWork{Envelope: op.Envelope(), Attempt: claimed.Attempt(), Work: work}
			p.bounds = WorkBounds{Application: approval.Application, Environment: approval.Environment, TemplateDigest: approval.TemplateDigest}
			p.extra = []authorization.Check{{Permission: approval.Actions[1], Target: targets[1]}}
			if phase == "policy" {
				p.onEvaluate = func() { writer.prepare(t, p.store, targets[1]) }
			} else {
				original := p.store.InventoryReader
				reads := 0
				p.store.InventoryReader = inventoryReadHook{original, func(ctx context.Context, id string) (*model.OwnedOutput, string, error) {
					if id == targets[0] {
						reads++
						if reads == 3 {
							_, err := p.store.PrepareUnrecordedDelete(ctx, id)
							require.NoError(t, err)
						}
					}
					return original.GetOwnedOutput(ctx, id)
				}}
			}
			before := len(p.operations(t))
			child, err := a.CreateChildOperation(t.Context(), p.child(input))
			require.Nil(t, child)
			requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
			require.Len(t, p.operations(t), before)
			read, err := p.store.GetOperation(t.Context(), op.RecordID, op.ID)
			require.NoError(t, err)
			require.Equal(t, model.OperationRunning, read.Operation.Status)
		})
	}
}

func TestDeriveDeleteOnlyRevalidatesAfterPolicy(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		for _, change := range []string{"source", "approval"} {
			t.Run(fmt.Sprintf("reuse=%t/%s", reuse, change), func(t *testing.T) {
				f, a, v := newControllerFixture(t)
				source := issueSource(t, a)
				recordIssued(t, f, source)
				if reuse {
					_, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
					require.NoError(t, err)
				}
				f.onEvaluate = func() {
					f.onEvaluate = nil
					if change == "source" {
						v.fail(model.ErrSourceChanged)
					} else {
						next := source.Approval
						next.Environment = "/changed-environment"
						recordOutput(t, f.store, next, ownedResource)
					}
				}
				records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
				if change == "source" {
					requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
					require.Nil(t, records)
				} else {
					require.NoError(t, err)
					require.Len(t, records, 1)
					require.Equal(t, "/changed-environment", records[0].Approval.Environment)
				}
			})
		}
	}
}

func TestDeriveDeleteOnlyDenials(t *testing.T) {
	recreated := withSource(sourceProvenance(), "web", "88888888-8888-4888-8888-888888888888")
	for name, tc := range map[string]struct {
		change func(*testing.T, *authorityFixture, *stubVerifier, *model.Provenance)
		code   string
	}{
		"no outputs": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, _ *model.Provenance) {
			require.NoError(t, f.store.db.Delete(t.Context(), mustKey(t, ownedResource)))
		}, v1.CodeGrantScopeExceeded},
		"recreated source": {func(_ *testing.T, _ *authorityFixture, _ *stubVerifier, p *model.Provenance) { *p = recreated }, v1.CodeGrantScopeExceeded},
		"source changed": {func(_ *testing.T, _ *authorityFixture, v *stubVerifier, _ *model.Provenance) {
			v.fail(model.ErrSourceChanged)
		}, v1.CodeExecutionRecordNotActive},
		"other cluster": {func(_ *testing.T, _ *authorityFixture, _ *stubVerifier, p *model.Provenance) {
			p.ClusterID = "cluster-b"
		}, v1.CodeGrantScopeExceeded},
		"malformed": {func(_ *testing.T, _ *authorityFixture, _ *stubVerifier, p *model.Provenance) {
			p.Namespace.Name = "Team-A"
		}, v1.CodeGrantScopeExceeded},
		"policy denied": {func(_ *testing.T, f *authorityFixture, _ *stubVerifier, _ *model.Provenance) { f.denied = true }, v1.CodeAuthorizationFailed},
		"subject renamed": {func(_ *testing.T, f *authorityFixture, _ *stubVerifier, _ *model.Provenance) {
			f.identity.Principal.Subject = new("bob")
		}, v1.CodeInvalidAuthenticationInfo},
		"unmapped output": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, _ *model.Provenance) {
			approval := subjectApproval(t, f, sourceProvenance())
			recordOutput(t, f.store, approval, strings.Replace(ownedResource, "applications.core/containers", "unknown.provider/widgets", 1))
		}, v1.CodeGrantScopeExceeded},
		// A fence that cannot be checked is unavailable, unlike a malformed
		// inventory entry, which is a lack of cleanup authority.
		"fence malformed": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, _ *model.Provenance) {
			require.NoError(t, f.store.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: model.FenceKey()},
				Data: map[string]any{"id": "wrong"}}))
		}, v1.CodeAuthorizationUnavailable},
		"inventory entry under another key": {func(t *testing.T, f *authorityFixture, _ *stubVerifier, _ *model.Provenance) {
			obj, err := f.store.db.Get(t.Context(), mustKey(t, ownedResource))
			require.NoError(t, err)
			require.NoError(t, f.store.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{
				ID: mustKey(t, strings.Replace(ownedResource, "/web", "/web2", 1))}, Data: obj.Data}))
		}, v1.CodeGrantScopeExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, v := newControllerFixture(t)
			recordIssued(t, f, issueSource(t, a))
			p := sourceProvenance()
			tc.change(t, f, v, &p)
			_, err := a.DeriveDeleteOnly(t.Context(), p)
			requireAuthorityCode(t, err, tc.code)
			for _, id := range activeRecords(t, f.store) {
				r, _, err := f.store.GetRecord(t.Context(), id)
				require.NoError(t, err)
				require.False(t, r.Approval.DeleteOnly, "a denied derivation creates nothing")
			}
		})
	}

	t.Run("no controller configured", func(t *testing.T) {
		_, a := newAuthorityFixture(t)
		_, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
		requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
	})
}

func TestDeriveDeleteOnlyUserOverlay(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*authorityFixture, *Authority)
		code   string
	}{
		"unconfigured": {func(_ *authorityFixture, a *Authority) { a.options.Policy, a.options.Subjects = nil, nil }, ""},
		"disabled":     {func(f *authorityFixture, _ *Authority) { f.mode = api.UserAuthorizationModeDisabled }, ""},
		"dry run would deny": {func(f *authorityFixture, _ *Authority) {
			f.mode, f.resolveErr = api.UserAuthorizationModeDryRun, nil
		}, ""},
		"dry run stale": {func(f *authorityFixture, _ *Authority) {
			f.mode, f.resolveErr, f.policyErr = api.UserAuthorizationModeDryRun, nil, authorization.ErrAuthorizationUnavailable
		}, v1.CodeAuthorizationUnavailable},
		"enforce groups unavailable": {func(f *authorityFixture, _ *Authority) { f.denied = false }, v1.CodeAuthorizationUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			f, a, _ := newControllerFixture(t)
			recordIssued(t, f, issueSource(t, a))
			resolves := f.resolves
			// The user is denied and groups are unavailable; neither matters
			// unless the overlay is on.
			f.denied, f.resolveErr = true, errors.New("groups unavailable")
			tc.change(f, a)
			records, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
			if tc.code != "" {
				requireAuthorityCode(t, err, tc.code)
				return
			}
			require.NoError(t, err)
			require.Len(t, records, 1)
			record := records[0]
			require.True(t, record.Approval.DeleteOnly)
			require.Equal(t, []model.ActionTarget{{Action: ownedDelete, Target: ownedResource}}, record.Approval.Bounds)
			if f.mode != api.UserAuthorizationModeDryRun {
				require.Equal(t, resolves, f.resolves, "no subject is resolved while the overlay is off")
			}
		})
	}
}

func mustKey(t *testing.T, resourceID string) string {
	t.Helper()
	key, err := model.OwnedOutputKey(resourceID)
	require.NoError(t, err)
	return key
}

// TestDeriveDeleteOnlyRaceWithRecording runs derivations while new outputs
// are recorded. Every derived record may delete only resources inventoried
// for the source, and a derivation after the race covers them all.
func TestDeriveDeleteOnlyRaceWithRecording(t *testing.T) {
	const outputs = 6
	f, _, _ := newControllerFixture(t)
	a := controllerAuthority(t, f, &stubVerifier{}, allowPolicy{})
	base := subjectApproval(t, f, sourceProvenance())
	resources := []string{ownedResource}
	recordOutput(t, f.store, base, ownedResource)
	writes := map[string]sourceWrite{}
	for i := range outputs {
		id := fmt.Sprintf("%s%d", ownedResource, i)
		resources = append(resources, id)
		w := claimWrite(t, f.store, base, ownedWrite, id)
		w.prepare(t, f.store, id)
		writes[id] = w
	}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		derived []*model.Record
	)
	for id, w := range writes {
		wg.Go(func() {
			if _, err := f.store.RecordOwnedOutput(t.Context(), w.envelope, worker, w.attempt, id, w.preparationID, model.OutputScope{}); err != nil {
				t.Errorf("record output: %v", err)
			}
		})
	}
	for range outputs {
		wg.Go(func() {
			r, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
			if err != nil {
				var denied *authz.DeniedError
				if !errors.As(err, &denied) || denied.Code != v1.CodeAuthorizationUnavailable {
					t.Errorf("derive: %v", err)
				}
				return
			}
			mu.Lock()
			derived = append(derived, r...)
			mu.Unlock()
		})
	}
	wg.Wait()

	final, err := a.DeriveDeleteOnly(t.Context(), sourceProvenance())
	require.NoError(t, err)
	require.Len(t, final, 1)
	require.ElementsMatch(t, resources, final[0].Approval.Targets)
	for _, r := range append(derived, final...) {
		require.True(t, r.Approval.DeleteOnly)
		for _, bound := range r.Approval.Bounds {
			require.Equal(t, ownedDelete, bound.Action)
			out, _, err := f.store.GetOwnedOutput(t.Context(), bound.Target)
			require.NoError(t, err, "a derived record names only inventoried resources")
			require.Equal(t, sourceProvenance().Ref(), out.Origin)
		}
	}
}

// sourceProviderFixture moves the provider fixture's parent operation onto a
// controller record for the source, claimed by containerOwner.
func sourceProviderFixture(t *testing.T) (*providerFixture, *ProviderAuthority, *stubVerifier) {
	t.Helper()
	p, _ := newProviderFixture(t)
	approval := providerApproval(t, p.authorityFixture)
	approval.Submitter = controllerComponent
	prov := sourceProvenance()
	approval.Provenance = &prov
	record, etag, err := p.store.CreateSourceRecord(t.Context(), approval, publishedGeneration(t, p.store), time.Time{}, admitAll)
	require.NoError(t, err)
	work := parentWork()
	binding, err := model.BindInput(work.ResourceID, work.Action, containerOwner, work.Input)
	require.NoError(t, err)
	op, _, err := p.store.CreateOperation(t.Context(), record.ID, etag, binding)
	require.NoError(t, err)
	claimed, err := p.store.ClaimOperation(t.Context(), op.Envelope(), containerOwner, work, DefaultLeaseDuration)
	require.NoError(t, err)
	p.root, p.record, p.recordETag, p.parentID = record, record, etag, op.ID
	p.parent = ParentWork{Envelope: op.Envelope(), Attempt: claimed.Attempt(), Work: work}
	v := &stubVerifier{}
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	a, err := NewProviderAuthority(ProviderAuthorityOptions{
		Store: p.store, Catalog: catalog, Identity: p.caller, Router: p.router, Dependencies: p.deps,
		Subjects: p, Work: p, Policy: p, Now: func() time.Time { return *p.now },
		ComponentMode: authz.ModeEnforce,
		Controller:    &ControllerSources{Component: controllerComponent, ClusterID: sourceCluster, Verifier: v},
	})
	require.NoError(t, err)
	return p, a, v
}

func TestProviderChecksSourceRecord(t *testing.T) {
	input := childInput(cacheTarget, `{"properties":{}}`)
	p, a, v := sourceProviderFixture(t)
	for name, reader := range readVariants {
		require.NoError(t, reader(t, a).CheckDependencyRead(t.Context(), p.read(cacheTarget)), name)
	}
	child, err := a.CreateChildOperation(t.Context(), p.child(input))
	require.NoError(t, err)
	require.Equal(t, p.record.ID, child.RecordID, "child work stays under the source record")

	for name, tc := range map[string]struct {
		err  error
		code string
	}{
		"source recreated":     {model.ErrSourceChanged, v1.CodeExecutionRecordNotActive},
		"verifier unavailable": {errors.New("apiserver unavailable"), v1.CodeAuthorizationUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			p, a, v := sourceProviderFixture(t)
			v.fail(tc.err)
			for _, reader := range readVariants {
				requireAuthorityCode(t, reader(t, a).CheckDependencyRead(t.Context(), p.read(cacheTarget)), tc.code)
			}
			_, err := a.CreateChildOperation(t.Context(), p.child(input))
			requireAuthorityCode(t, err, tc.code)
			for _, op := range p.operations(t) {
				require.Empty(t, op.ParentOperationID, "a denied request must not create a child")
			}
		})
	}
	v.fail(model.ErrSourceChanged)
	_, err = a.CreateChildOperation(t.Context(), p.child(childInput(databaseTarget, `{}`)))
	requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)

	t.Run("no controller configured", func(t *testing.T) {
		p, _, _ := sourceProviderFixture(t)
		_, plain := newProviderFixture(t)
		plain.options.Store = p.store
		for _, reader := range readVariants {
			requireAuthorityCode(t, reader(t, plain).CheckDependencyRead(t.Context(), p.read(cacheTarget)), v1.CodeGrantScopeExceeded)
		}
		_, err := plain.CreateChildOperation(t.Context(), p.child(input))
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
	})
}

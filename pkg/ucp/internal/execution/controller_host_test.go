// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clocktesting "k8s.io/utils/clock/testing"
)

const hostEnvironment = authorityScope + "/providers/Applications.Core/environments/env"

type hostSourceFixture struct {
	*controllerSourceFixture
	mu         sync.Mutex
	namespaces map[string]model.NamespaceKey
	err        error
	lookups    int
	// stale is returned by the next lookup only, as a delayed observation.
	stale *model.NamespaceKey
	// cancel, when set, runs on every lookup, as a shutdown during publication.
	cancel context.CancelFunc
	// hangs is the number of next lookups that wait until their context ends.
	hangs int
}

func newHostSources() *hostSourceFixture {
	prov := sourceProvenance()
	return &hostSourceFixture{
		controllerSourceFixture: &controllerSourceFixture{},
		namespaces:              map[string]model.NamespaceKey{prov.Namespace.Name: prov.Namespace},
	}
}

func (s *hostSourceFixture) NamespaceKey(ctx context.Context, name string) (model.NamespaceKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookups++
	if s.hangs > 0 {
		s.hangs--
		s.mu.Unlock()
		<-ctx.Done()
		s.mu.Lock()
		return model.NamespaceKey{}, ctx.Err()
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.err != nil {
		return model.NamespaceKey{}, s.err
	}
	if stale := s.stale; stale != nil {
		s.stale = nil
		return *stale, nil
	}
	namespace, ok := s.namespaces[name]
	if !ok {
		return model.NamespaceKey{}, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
	}
	return namespace, nil
}

func (s *hostSourceFixture) set(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *hostSourceFixture) lookupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookups
}

func hostMappings(revision int64, groups ...string) authz.NamespaceMappings {
	if len(groups) == 0 {
		groups = []string{authorityScope}
	}
	return authz.NamespaceMappings{"team-a": {Revision: revision, ResourceGroups: groups, Environments: []string{hostEnvironment}}}
}

// emptyMapping explicitly removes team-a's authority at revision.
func emptyMapping(revision int64) authz.NamespaceMappings {
	return authz.NamespaceMappings{"team-a": {Revision: revision}}
}

const otherGroup = "/planes/radius/local/resourceGroups/other"

func newTestHost(t *testing.T, store *Store, sources ControllerHostSources, mode authz.Mode, mappings authz.NamespaceMappings) *ControllerHost {
	t.Helper()
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	h, err := NewControllerHost(ControllerHostOptions{
		Store: store, Catalog: catalog, Sources: sources, ClusterID: sourceCluster, Now: time.Now,
		Authorization: authz.Options{Mode: mode, Namespace: "radius-system", NamespaceMappings: mappings},
	})
	require.NoError(t, err)
	return h
}

// publishedHost publishes mappings from a first replica and creates an active
// team-a controller record that hostMappings admits.
func publishedHost(t *testing.T, mappings authz.NamespaceMappings) (*Store, *hostSourceFixture, *model.Record) {
	t.Helper()
	c3 := newC3RevisionHost(t)
	store, sources := c3.fixture.store, newHostSources()
	require.NoError(t, newTestHost(t, store, sources, authz.ModeEnforce, mappings).publishWith(t.Context(), store))
	return store, sources, createSource(t, store, c3.approval(t))
}

// runHost runs h on a fake clock. step waits until Run blocks on its timer,
// then advances the clock by d; stop cancels Run and checks it returned nil.
func runHost(t *testing.T, h *ControllerHost) (step func(d time.Duration), stop func()) {
	t.Helper()
	clock := clocktesting.NewFakeClock(time.Now())
	h.clock = clock
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()
	return func(d time.Duration) {
			require.Eventually(t, clock.HasWaiters, 5*time.Second, time.Millisecond)
			clock.Step(d)
		}, func() {
			cancel()
			require.NoError(t, <-done)
		}
}

func eventuallyServed(t *testing.T, h *ControllerHost, want bool) {
	t.Helper()
	require.Eventually(t, func() bool { _, err := h.Authority(); return (err == nil) == want }, 5*time.Second, time.Millisecond)
}

func generation(t *testing.T, store *Store) uint64 {
	t.Helper()
	current, err := store.PolicyGeneration(t.Context())
	require.NoError(t, err)
	return current
}

func TestControllerHostRejectsInvalidConfiguration(t *testing.T) {
	store, _ := fixture(t)
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	for name, mutate := range map[string]func(*ControllerHostOptions){
		"missing sources": func(o *ControllerHostOptions) { o.Sources = nil },
		"control-plane mapping": func(o *ControllerHostOptions) {
			o.Authorization.NamespaceMappings = authz.NamespaceMappings{"radius-system": {Revision: 1, ResourceGroups: []string{authorityScope}}}
		},
		"missing revision":  func(o *ControllerHostOptions) { o.Authorization.NamespaceMappings = hostMappings(0) },
		"missing namespace": func(o *ControllerHostOptions) { o.Authorization.Namespace = "" },
		"invalid cluster":   func(o *ControllerHostOptions) { o.ClusterID = "-" },
	} {
		t.Run(name, func(t *testing.T) {
			options := ControllerHostOptions{Store: store, Catalog: catalog, Sources: newHostSources(), Now: time.Now, ClusterID: sourceCluster,
				Authorization: authz.Options{Mode: authz.ModeEnforce, Namespace: "radius-system"}}
			mutate(&options)
			h, err := NewControllerHost(options)
			require.Error(t, err)
			require.Nil(t, h)
		})
	}

	h, err := NewControllerHost(ControllerHostOptions{Authorization: authz.Options{Mode: authz.ModeOff}})
	require.NoError(t, err)
	require.Nil(t, h, "Off constructs nothing, even without dependencies")
}

func TestControllerHostUnavailableUntilPublished(t *testing.T) {
	store, _ := fixture(t)
	h := newTestHost(t, store, newHostSources(), authz.ModeEnforce, hostMappings(1))
	require.Equal(t, "ucp controller execution authority", h.Name())
	requireUnavailable(t, h)
	require.Zero(t, generation(t, store))
	_, err := unavailableControllerWork{}.Expand(t.Context(), nil)
	require.ErrorIs(t, err, errControllerWorkUnavailable)
	_, _, err = unavailableControllerWork{}.Callback(t.Context(), CallbackWork{})
	require.ErrorIs(t, err, errControllerWorkUnavailable, "controller work stays denied until its resolver is installed")

	require.NoError(t, h.publishWith(t.Context(), store))
	a, err := h.Authority()
	require.NoError(t, err)
	require.Same(t, h.authority, a)
	snapshot, err := h.currentPolicy(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(1), snapshot.PolicyGeneration)
	require.Equal(t, uint64(1), generation(t, store))
	_, err = store.CheckControllerMappingRevision(t.Context(), hostMappings(1))
	require.NoError(t, err)
}

// writeCountingStore counts C3 state commits and B generation advances.
type writeCountingStore struct {
	*Store
	writes int
}

func (s *writeCountingStore) CompareAndSwapControllerMappingState(ctx context.Context, etag string, state ControllerMappingState) error {
	s.writes++
	return s.Store.CompareAndSwapControllerMappingState(ctx, etag, state)
}

func (s *writeCountingStore) AdvancePolicyGenerationFrom(ctx context.Context, expected, generation uint64) (uint64, error) {
	s.writes++
	return s.Store.AdvancePolicyGenerationFrom(ctx, expected, generation)
}

func mappingStateETag(t *testing.T, store *Store) string {
	t.Helper()
	_, etag, err := store.ReadControllerMappingState(t.Context())
	require.NoError(t, err)
	return etag
}

// requireUnavailable checks the host serves nothing and installed no policy.
func requireUnavailable(t *testing.T, h *ControllerHost) {
	t.Helper()
	_, err := h.Authority()
	require.ErrorIs(t, err, ErrControllerAuthorityUnavailable)
	_, err = h.currentPolicy(t.Context())
	require.ErrorIs(t, err, ErrControllerAuthorityUnavailable, "a rejected configuration must not install its snapshot")
}

// requireUnchanged checks the published state, generation 1 and record are
// untouched.
func requireUnchanged(t *testing.T, store *Store, etag string, record *model.Record) {
	t.Helper()
	require.Equal(t, etag, mappingStateETag(t, store))
	require.Equal(t, uint64(1), generation(t, store))
	require.Equal(t, model.RecordActive, recordStatus(t, store, record.ID))
	require.NoError(t, store.checkPolicyGeneration(t.Context(), record), "in-flight work survives")
}

func TestControllerHostRestartWithEqualConfigAdoptsWithoutWrites(t *testing.T) {
	store, sources, record := publishedHost(t, hostMappings(1))
	etag := mappingStateETag(t, store)

	// Reordered, duplicated and case-only targets are the same revision content.
	restarted := newTestHost(t, store, sources, authz.ModeEnforce,
		hostMappings(1, "/planes/radius/local/resourcegroups/DEV", authorityScope, authorityScope))
	counting := &writeCountingStore{Store: store}
	lookups := sources.lookupCount()
	require.NoError(t, restarted.publishWith(t.Context(), counting))
	require.Zero(t, counting.writes, "an unchanged restart commits no state and advances no generation")
	require.Greater(t, sources.lookupCount(), lookups, "the startup scan runs even when the mapping is unchanged")
	requireUnchanged(t, store, etag, record)
	_, err := restarted.Authority()
	require.NoError(t, err)

	// After its startup scan, a host adopts matching state at a new
	// generation through the read-only path, with live namespace proof.
	state, stateETag, err := store.ReadControllerMappingState(t.Context())
	require.NoError(t, err)
	state.TargetGeneration = 2
	require.NoError(t, store.CompareAndSwapControllerMappingState(t.Context(), stateETag, state))
	_, err = store.AdvancePolicyGenerationFrom(t.Context(), 1, 2)
	require.NoError(t, err)
	sources.set(errors.New("namespace read unavailable"))
	require.ErrorContains(t, restarted.publishWith(t.Context(), counting), "namespace read unavailable")
	_, err = restarted.Authority()
	require.ErrorIs(t, err, ErrControllerAuthorityUnavailable, "missing namespace proof keeps adoption unavailable")
	sources.set(nil)
	lookups = sources.lookupCount()
	require.NoError(t, restarted.publishWith(t.Context(), counting))
	require.Zero(t, counting.writes)
	require.Greater(t, sources.lookupCount(), lookups, "adoption proves namespace identities live")
	snapshot, err := restarted.currentPolicy(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(2), snapshot.PolicyGeneration)
}

func TestControllerHostStaleOrConflictingReplicaCannotPublish(t *testing.T) {
	for name, test := range map[string]struct {
		mappings authz.NamespaceMappings
		want     error
	}{
		"lower revision":             {hostMappings(1, authorityScope, otherGroup), ErrMappingRevisionStale},
		"published namespace absent": {authz.NamespaceMappings{"team-b": {Revision: 3, ResourceGroups: []string{authorityScope}}}, ErrMappingRevisionStale},
		"same revision, new content": {hostMappings(2, authorityScope, otherGroup), ErrMappingRevisionConflict},
	} {
		t.Run(name, func(t *testing.T) {
			store, sources, record := publishedHost(t, hostMappings(2))
			etag := mappingStateETag(t, store)

			h := newTestHost(t, store, sources, authz.ModeEnforce, test.mappings)
			counting := &writeCountingStore{Store: store}
			for range 2 {
				require.ErrorIs(t, h.publishWith(t.Context(), counting), test.want)
				requireUnavailable(t, h)
			}
			require.Zero(t, counting.writes, "a stale or conflicting replica never republishes or reverts")
			requireUnchanged(t, store, etag, record)
		})
	}
}

// A newer publisher that advanced B's generation and crashed before its scan
// leaves older work for stale replicas to recover, without publishing.
func TestControllerHostStaleReplicaRecoversCommittedNarrowing(t *testing.T) {
	store, sources, old := publishedHost(t, hostMappings(1))
	operation := queueAs(t, store, old.ID, adapterControllerComponent)
	deleteOnly := createSource(t, store, deleteOnlyApproval(*old.Approval.Provenance))
	state, etag, err := store.ReadControllerMappingState(t.Context())
	require.NoError(t, err)
	state.TargetGeneration, state.Namespaces = 2, mappingDigests(emptyMapping(2))
	require.NoError(t, store.CompareAndSwapControllerMappingState(t.Context(), etag, state))
	_, err = store.AdvancePolicyGenerationFrom(t.Context(), 1, 2)
	require.NoError(t, err)
	current := createSource(t, store, old.Approval)
	etag = mappingStateETag(t, store)

	h := newTestHost(t, store, sources, authz.ModeEnforce, hostMappings(1))
	sources.set(errors.New("namespace read unavailable"))
	require.ErrorIs(t, h.publishWith(t.Context(), store), ErrMappingRevisionStale)
	require.Equal(t, model.RecordActive, recordStatus(t, store, old.ID), "recovery needs a verified namespace")

	sources.set(nil)
	counting := &writeCountingStore{Store: store}
	require.ErrorIs(t, h.publishWith(t.Context(), counting), ErrMappingRevisionStale)
	requireUnavailable(t, h)
	require.Zero(t, counting.writes, "a stale replica recovers but never publishes")
	require.Equal(t, etag, mappingStateETag(t, store))
	require.Equal(t, uint64(2), generation(t, store))
	require.Equal(t, model.RecordRevoked, recordStatus(t, store, old.ID))
	ended, err := store.GetOperation(t.Context(), old.ID, operation.OperationID)
	require.NoError(t, err)
	require.Equal(t, model.OperationCancelled, ended.Operation.Status)
	require.Equal(t, model.RecordActive, recordStatus(t, store, current.ID), "committed-generation work survives")
	require.Equal(t, model.RecordActive, recordStatus(t, store, deleteOnly.ID), "delete-only work survives")
}

func TestControllerHostRevokesDeletedNamespaceWork(t *testing.T) {
	store, sources, record := publishedHost(t, hostMappings(1))
	sources.namespaces = nil
	restarted := newTestHost(t, store, sources, authz.ModeEnforce, hostMappings(1))
	require.NoError(t, restarted.publishWith(t.Context(), store))
	require.Equal(t, model.RecordRevoked, recordStatus(t, store, record.ID))
	_, err := restarted.Authority()
	require.NoError(t, err)
}

func TestControllerHostDelayedNamespaceReadKeepsCurrentWork(t *testing.T) {
	store, sources, record := publishedHost(t, hostMappings(1))
	live := record.Approval.Provenance.Namespace
	stale := live
	stale.UID = uuid.NewString()
	sources.stale = &stale

	h := newTestHost(t, store, sources, authz.ModeEnforce, hostMappings(1))
	require.ErrorIs(t, h.publishWith(t.Context(), store), model.ErrSourceChanged)
	require.Equal(t, model.RecordActive, recordStatus(t, store, record.ID), "the live recheck keeps the current namespace's work")
	require.NoError(t, h.publishWith(t.Context(), store))
	require.Equal(t, model.RecordActive, recordStatus(t, store, record.ID))

	require.NoError(t, h.verifyNamespace(t.Context(), live), "the live identity matches")
	sources.set(errors.New("namespace read forbidden"))
	require.ErrorContains(t, h.verifyNamespace(t.Context(), live), "namespace read forbidden", "a failed recheck revokes nothing")
}

func TestControllerHostLookupFailureFailsClosedAndRetries(t *testing.T) {
	store, sources, record := publishedHost(t, hostMappings(1))
	sources.set(errors.New("namespace read forbidden"))
	h := newTestHost(t, store, sources, authz.ModeEnforce, emptyMapping(2))
	require.ErrorContains(t, h.publishWith(t.Context(), store), "namespace read forbidden")
	_, err := h.Authority()
	require.ErrorIs(t, err, ErrControllerAuthorityUnavailable)
	require.Equal(t, model.RecordActive, recordStatus(t, store, record.ID))
	require.Equal(t, uint64(2), generation(t, store))

	sources.set(nil)
	require.NoError(t, h.publishWith(t.Context(), store))
	require.Equal(t, uint64(2), generation(t, store), "a retry reuses the committed revision")
	require.Equal(t, model.RecordRevoked, recordStatus(t, store, record.ID))
	_, err = h.Authority()
	require.NoError(t, err)
}

func TestControllerHostDryRunNeverWrites(t *testing.T) {
	store, sources, record := publishedHost(t, hostMappings(1))
	etag := mappingStateETag(t, store)

	h := newTestHost(t, store, sources, authz.ModeDryRun, emptyMapping(2))
	// DryRun only advises on store errors, so an invalid plan is its only
	// publication failure; it backs off like Enforce until publication succeeds.
	plan := h.plan
	h.plan = &MappingRevocationPlan{}
	step, stop := runHost(t, h)
	clock := h.clock.(*clocktesting.FakeClock)
	step(controllerHostInitialBackoff)
	require.Eventually(t, clock.HasWaiters, 5*time.Second, time.Millisecond)
	eventuallyServed(t, h, false)
	h.plan = plan
	step(2 * controllerHostInitialBackoff)
	eventuallyServed(t, h, true)
	require.Never(t, clock.HasWaiters, 50*time.Millisecond, time.Millisecond, "DryRun never polls")
	stop()
	requireUnchanged(t, store, etag, record)
}

func TestControllerHostRunStopsAndRetriesPollFailures(t *testing.T) {
	store, sources, _ := publishedHost(t, hostMappings(1))
	h := newTestHost(t, store, sources, authz.ModeEnforce, emptyMapping(2))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, h.Run(ctx))
	require.Equal(t, uint64(1), generation(t, store), "a canceled host publishes nothing")

	// A publication that fails because shutdown began is not retried.
	ctx, cancel = context.WithCancel(t.Context())
	sources.set(errors.New("namespace read canceled"))
	sources.cancel = cancel
	require.NoError(t, h.Run(ctx))
	_, err := h.Authority()
	require.ErrorIs(t, err, ErrControllerAuthorityUnavailable)

	// A failed poll read stops serving without republishing; a later
	// successful read restores the authority.
	sources.set(nil)
	sources.cancel = nil
	step, stop := runHost(t, h)
	eventuallyServed(t, h, true)
	step(controllerHostPollInterval)
	require.Eventually(t, h.clock.(*clocktesting.FakeClock).HasWaiters, 5*time.Second, time.Millisecond)
	_, err = h.Authority()
	require.NoError(t, err, "a matching poll keeps serving")
	state, _, err := store.ReadControllerMappingState(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.db.Delete(t.Context(), controllerMappingStateKey))
	step(controllerHostPollInterval)
	eventuallyServed(t, h, false)
	step(controllerHostInitialBackoff)
	require.Eventually(t, h.clock.(*clocktesting.FakeClock).HasWaiters, 5*time.Second, time.Millisecond)
	_, err = h.Authority()
	require.ErrorIs(t, err, ErrControllerAuthorityUnavailable)
	_, _, err = store.ReadControllerMappingState(t.Context())
	require.Error(t, err, "an absent mapping state is never recreated")
	require.NoError(t, store.CompareAndSwapControllerMappingState(t.Context(), "", state))
	step(2 * controllerHostInitialBackoff)
	eventuallyServed(t, h, true)
	stop()
	require.Equal(t, uint64(2), generation(t, store))
}

// A live namespace read that never answers times out, so Run retries with
// backoff instead of waiting forever.
func TestControllerHostBoundsLiveNamespaceReads(t *testing.T) {
	store, sources, record := publishedHost(t, hostMappings(1))
	h := newTestHost(t, store, sources, authz.ModeEnforce, hostMappings(1))
	h.readTimeout = 10 * time.Millisecond
	sources.hangs = 1
	step, stop := runHost(t, h)
	defer stop()
	step(controllerHostInitialBackoff)
	eventuallyServed(t, h, true)
	require.Equal(t, model.RecordActive, recordStatus(t, store, record.ID))
}

// Only the API server's NotFound for the namespace proves deletion. A proxy's
// generic 404 or another object's NotFound keeps the host unavailable and
// keeps stored work.
func TestControllerHostRequiresAuthoritativeNamespaceNotFound(t *testing.T) {
	namespaces := schema.GroupResource{Resource: "namespaces"}
	for name, notFound := range map[string]func(string) error{
		"generic 404": func(name string) error {
			return apierrors.NewGenericServerResponse(http.StatusNotFound, http.MethodGet, namespaces, name, "", 0, true)
		},
		"another namespace": func(string) error { return apierrors.NewNotFound(namespaces, "other") },
		"another resource":  func(name string) error { return apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, name) },
	} {
		t.Run(name, func(t *testing.T) {
			store, sources, record := publishedHost(t, hostMappings(1))
			operation := queueAs(t, store, record.ID, adapterControllerComponent)
			queued, err := store.GetOperation(t.Context(), record.ID, operation.OperationID)
			require.NoError(t, err)
			namespace := record.Approval.Provenance.Namespace
			sources.set(notFound(namespace.Name))

			h := newTestHost(t, store, sources, authz.ModeEnforce, hostMappings(1))
			require.Error(t, h.publishWith(t.Context(), store))
			_, err = h.Authority()
			require.ErrorIs(t, err, ErrControllerAuthorityUnavailable)
			require.Error(t, h.verifyNamespace(t.Context(), model.NamespaceKey{Name: namespace.Name, UID: uuid.NewString()}),
				"the live recheck does not confirm a deletion")
			require.Equal(t, model.RecordActive, recordStatus(t, store, record.ID))
			kept, err := store.GetOperation(t.Context(), record.ID, operation.OperationID)
			require.NoError(t, err)
			require.Equal(t, queued.Operation.Status, kept.Operation.Status)
		})
	}
}

func TestControllerHostRunRepublishesWhenAnotherReplicaChangesMapping(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *Store, ControllerHostSources){
		"completed publication": func(t *testing.T, store *Store, sources ControllerHostSources) {
			reloaded := newTestHost(t, store, sources, authz.ModeEnforce, emptyMapping(2))
			require.NoError(t, reloaded.publishWith(t.Context(), store))
			_, err := reloaded.Authority()
			require.NoError(t, err)
		},
		// The publisher committed its intent and crashed before B's advance, so
		// only the mapping state shows the narrowing.
		"committed intent": func(t *testing.T, store *Store, _ ControllerHostSources) {
			state, etag, err := store.ReadControllerMappingState(t.Context())
			require.NoError(t, err)
			state.TargetGeneration, state.Namespaces = 2, mappingDigests(emptyMapping(2))
			require.NoError(t, store.CompareAndSwapControllerMappingState(t.Context(), etag, state))
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, sources, record := publishedHost(t, hostMappings(1))
			sources.set(errors.New("namespace read unavailable"))
			h := newTestHost(t, store, sources, authz.ModeEnforce, hostMappings(1))
			step, stop := runHost(t, h)

			step(0)
			_, err := h.Authority()
			require.ErrorIs(t, err, ErrControllerAuthorityUnavailable)
			sources.set(nil)
			step(controllerHostInitialBackoff)
			eventuallyServed(t, h, true)

			change(t, store, sources)
			step(controllerHostPollInterval)
			eventuallyServed(t, h, false)
			require.Eventually(t, func() bool { return generation(t, store) == 2 }, 5*time.Second, time.Millisecond)
			etag := mappingStateETag(t, store)
			step(controllerHostInitialBackoff)
			step(2 * controllerHostInitialBackoff)
			step(0)
			_, err = h.Authority()
			require.ErrorIs(t, err, ErrControllerAuthorityUnavailable)
			require.Equal(t, model.RecordRevoked, recordStatus(t, store, record.ID))
			require.Equal(t, etag, mappingStateETag(t, store), "retries never republish the stale revision")
			stop()
		})
	}
}

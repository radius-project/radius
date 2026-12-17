// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestC3MissingMappingStateFailsClosed(t *testing.T) {
	h := newC3RevisionHost(t)
	s := h.fixture.store
	require.NoError(t, h.publish(t, h.config, s))
	narrow := authz.NamespaceMappings{h.source.prov.Namespace.Name: {Revision: 2}}
	require.NoError(t, h.publish(t, narrow, s))
	before, err := s.PolicyGeneration(t.Context())
	require.NoError(t, err)
	require.NoError(t, s.db.Delete(t.Context(), controllerMappingStateKey))
	replica := newRevisionReplica(t, h)
	require.ErrorIs(t, replica.publish(t, h.config, s), ErrMappingStateUnavailable)
	after, err := s.PolicyGeneration(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, _, err = s.ReadControllerMappingState(t.Context())
	require.ErrorIs(t, err, &database.ErrNotFound{})
	_, err = replica.issue(t)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
}

func TestC3MappingDiagnosticsNeverBootstrap(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		for _, scenario := range []string{"pristine", "residue", "lost state", "reader failure"} {
			t.Run(string(mode)+"/"+scenario, func(t *testing.T) {
				h := newC3RevisionHost(t)
				s := h.fixture.store
				if scenario == "lost state" {
					currentGeneration(t, s)
				}
				if scenario == "residue" {
					_, err := s.save(t.Context(), model.RootScope+"/providers/"+model.RecordType+"/orphan", map[string]any{"orphan": true}, database.WithCreateOnly())
					require.NoError(t, err)
				}
				db := s.db
				if scenario == "reader failure" {
					s.db = &getFailureDB{Client: db}
				}
				h.authority.authority.options.ComponentMode = mode
				var logs []string
				ctx := logr.NewContext(t.Context(), funcr.NewJSON(func(line string) { logs = append(logs, line) }, funcr.Options{}))
				plan, err := PlanMappingRevocation(authz.Options{}, nil, h.config)
				require.NoError(t, err)
				_, err = h.authority.RevokeMappingChanges(ctx, plan, h.identities(), s, h.install)
				require.NoError(t, err)
				s.db = db
				text := strings.Join(logs, "\n")
				require.NotContains(t, text, "would deny mapping publication")
				if scenario == "pristine" || scenario == "residue" {
					require.NotContains(t, text, "unavailable")
				} else {
					require.Contains(t, text, "unavailable")
				}
				_, _, err = s.ReadControllerMappingState(t.Context())
				require.ErrorIs(t, err, &database.ErrNotFound{})
				generation, err := s.PolicyGeneration(t.Context())
				require.NoError(t, err)
				if scenario == "lost state" {
					require.Equal(t, uint64(1), generation)
				} else {
					require.Zero(t, generation)
				}
				require.Nil(t, h.snapshot.Policy)
			})
		}
	}
}

// Work written before the first publication, for example after a failed
// first attempt, must not block it at B generation 0.
func TestC3FirstPublicationBootstrapsOverExecutionResidue(t *testing.T) {
	for _, kind := range []string{model.RecordType, model.OperationType, model.InventoryType} {
		for _, crash := range []string{"none", "after state commit"} {
			t.Run(kind+"/"+crash, func(t *testing.T) {
				h := newC3RevisionHost(t)
				s := h.fixture.store
				_, err := s.save(t.Context(), model.RootScope+"/providers/"+kind+"/orphan", map[string]any{"orphan": true}, database.WithCreateOnly())
				require.NoError(t, err)
				require.NoError(t, s.CheckControllerMappingPublication(t.Context(), h.config))
				requireGeneration(t, s, 0)
				if crash == "after state commit" {
					// A bootstrap that committed state but died before
					// advancing B is rolled forward, not recommitted.
					intent := ControllerMappingState{ID: controllerMappingStateID, TargetGeneration: 1, Namespaces: mappingDigests(h.config)}
					require.NoError(t, s.CompareAndSwapControllerMappingState(t.Context(), "", intent))
					_, err = h.issue(t)
					requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
				}
				require.NoError(t, h.publish(t, h.config, s))
				state, err := s.ReadPublishedControllerMappings(t.Context())
				require.NoError(t, err)
				require.Equal(t, ControllerMappingState{ID: controllerMappingStateID, TargetGeneration: 1, Namespaces: mappingDigests(h.config)}, state)
				requireGeneration(t, s, 1)
				require.NoError(t, h.publish(t, h.config, s), "bootstrap is idempotent")
				requireGeneration(t, s, 1)

				// Nothing written before the bootstrap holds generation 1.
				prior := &model.Record{Approval: h.approval(t)}
				requireAuthorityCode(t, checkGeneration(t.Context(), s, prior, "GET", authorityScope), v1.CodeExecutionRecordNotActive)
				issued, err := h.issue(t)
				require.NoError(t, err)
				require.Equal(t, uint64(1), issued.PolicyGeneration)

				stale := newRevisionReplica(t, h)
				require.ErrorIs(t, stale.publish(t, nil, s), ErrMappingRevisionStale)
				conflict := authz.NamespaceMappings{h.source.prov.Namespace.Name: {Revision: 1, ResourceGroups: []string{authorityScope}}}
				require.ErrorIs(t, stale.publish(t, conflict, s), ErrMappingRevisionConflict)
				requireGeneration(t, s, 1)
			})
		}
	}
}

type getFailureDB struct{ database.Client }

func (getFailureDB) Get(context.Context, string, ...database.GetOptions) (*database.Object, error) {
	return nil, errUnavailable
}

func requireGeneration(t *testing.T, s *Store, want uint64, msgAndArgs ...any) {
	t.Helper()
	generation, err := s.PolicyGeneration(t.Context())
	require.NoError(t, err)
	require.Equal(t, want, generation, msgAndArgs...)
}

func TestC3PublicationDiagnosticReadFailureAndStaleRevision(t *testing.T) {
	t.Run("generation read failure", func(t *testing.T) {
		h := newC3RevisionHost(t)
		db := database.NewMockClient(gomock.NewController(t))
		db.EXPECT().Get(gomock.Any(), controllerMappingStateKey).Return(nil, &database.ErrNotFound{})
		db.EXPECT().Get(gomock.Any(), model.PolicyGenerationKey()).Return(nil, errUnavailable)
		h.fixture.store.db = db
		require.ErrorIs(t, h.fixture.store.CheckControllerMappingPublication(t.Context(), h.config), errUnavailable)
	})
	t.Run("stale revision", func(t *testing.T) {
		h := newC3RevisionHost(t)
		require.NoError(t, h.publish(t, h.config, h.fixture.store))
		before, etag, err := h.fixture.store.ReadControllerMappingState(t.Context())
		require.NoError(t, err)
		h.authority.authority.options.ComponentMode = authz.ModeDryRun
		plan, err := PlanMappingRevocation(authz.Options{}, nil, nil)
		require.NoError(t, err)
		var logs []string
		ctx := logr.NewContext(t.Context(), funcr.NewJSON(func(line string) { logs = append(logs, line) }, funcr.Options{}))
		_, err = h.authority.RevokeMappingChanges(ctx, plan, nil, nil, nil)
		require.NoError(t, err)
		require.Contains(t, strings.Join(logs, "\n"), "would deny mapping publication")
		after, afterETag, err := h.fixture.store.ReadControllerMappingState(t.Context())
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.Equal(t, etag, afterETag)
	})
}

type c3RevisionHost struct {
	authority *ControllerAuthority
	fixture   *authorityFixture
	source    *controllerSourceFixture
	config    authz.NamespaceMappings
	snapshot  NamespacePolicySnapshot
}

func newC3RevisionHost(t *testing.T) *c3RevisionHost {
	t.Helper()
	f, core := newAuthorityFixture(t)
	f.bounds.Recipe = nil
	f.plan.Bounds = f.bounds
	core.options.Controller = &ControllerSources{Component: adapterControllerComponent, ClusterID: sourceCluster}
	h := &c3RevisionHost{fixture: f, source: &controllerSourceFixture{prov: sourceProvenance()}}
	h.source.prov.Source.Kind = "DeploymentTemplate"
	h.config = authz.NamespaceMappings{h.source.prov.Namespace.Name: {
		Revision: 1, ResourceGroups: []string{authorityScope}, Environments: []string{f.bounds.Environment},
	}}
	a, err := NewControllerAuthority(core.options, h.source,
		func(context.Context) (NamespacePolicySnapshot, error) { return h.snapshot, nil }, authz.Options{})
	require.NoError(t, err)
	h.authority = a
	a.VerifyNamespace = func(_ context.Context, key model.NamespaceKey) error {
		if key != h.source.prov.Namespace {
			return model.ErrSourceChanged
		}
		return nil
	}
	return h
}

func (h *c3RevisionHost) identities() map[string]model.NamespaceKey {
	return map[string]model.NamespaceKey{h.source.prov.Namespace.Name: h.source.prov.Namespace}
}

func (h *c3RevisionHost) approval(t *testing.T) model.Approval {
	t.Helper()
	approval := sourceApproval(h.source.prov)
	approval.Submitter = adapterControllerComponent
	var err error
	approval.Subject, err = encodeSubject(namespaceIdentity(h.source.prov.Namespace.Name).Principal)
	require.NoError(t, err)
	approval.Application, approval.Environment, approval.Recipe = h.fixture.bounds.Application, h.fixture.bounds.Environment, nil
	return approval
}

func (h *c3RevisionHost) install(_ context.Context, snapshot NamespacePolicySnapshot) error {
	h.snapshot = snapshot
	return nil
}

func (h *c3RevisionHost) publish(t *testing.T, config authz.NamespaceMappings, store MappingRevocationStore) error {
	t.Helper()
	plan, err := PlanMappingRevocation(authz.Options{}, nil, config)
	require.NoError(t, err)
	_, err = h.authority.RevokeMappingChanges(t.Context(), plan, h.identities(), store, h.install)
	return err
}

func (h *c3RevisionHost) issue(t *testing.T) (*model.Record, error) {
	t.Helper()
	ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
	return h.authority.IssueSource(ctx, authorityRequest(), h.source.prov.Source)
}

func TestC3MappingCrashRollForwardAndStaleRecoveryPreservesCurrent(t *testing.T) {
	for _, crash := range []string{"before generation advance", "after generation advance"} {
		t.Run(crash, func(t *testing.T) {
			h := newC3RevisionHost(t)
			store := h.fixture.store
			require.NoError(t, h.publish(t, h.config, store))
			old, err := h.issue(t)
			require.NoError(t, err)
			oldOperation := queueAs(t, store, old.ID, adapterControllerComponent)
			higher := authz.NamespaceMappings{h.source.prov.Namespace.Name: {
				Revision: 2, ResourceGroups: []string{authorityScope}, Environments: []string{h.fixture.bounds.Environment},
			}}
			state, etag, err := store.ReadControllerMappingState(t.Context())
			require.NoError(t, err)
			state.TargetGeneration++
			state.Namespaces = mappingDigests(higher)
			require.NoError(t, store.CompareAndSwapControllerMappingState(t.Context(), etag, state))
			_, err = h.issue(t)
			requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			if crash == "after generation advance" {
				_, err = store.AdvancePolicyGenerationFrom(t.Context(), state.TargetGeneration-1, state.TargetGeneration)
				require.NoError(t, err)
			}
			// A stale replica must finish the committed intent but may not
			// reinstall its old revision.
			require.ErrorIs(t, h.publish(t, h.config, store), ErrMappingRevisionStale)
			published, err := store.ReadPublishedControllerMappings(t.Context())
			require.NoError(t, err)
			require.Equal(t, state, published)
			require.Equal(t, model.RecordRevoked, recordStatus(t, store, old.ID))
			ended, err := store.GetOperation(t.Context(), old.ID, oldOperation.OperationID)
			require.NoError(t, err)
			require.Equal(t, model.OperationCancelled, ended.Operation.Status)

			// An up-to-date host can adopt and issue at TargetGeneration.
			// Retrying stale recovery cannot cancel that host's records.
			current := newRevisionReplica(t, h)
			require.NoError(t, current.authority.AdoptControllerMappings(t.Context(), higher, current.identities(), current.install))
			issued, err := current.issue(t)
			require.NoError(t, err)
			operation := queueAs(t, store, issued.ID, adapterControllerComponent)
			require.ErrorIs(t, h.publish(t, h.config, store), ErrMappingRevisionStale)
			require.Equal(t, model.RecordActive, recordStatus(t, store, issued.ID))
			read, err := store.GetOperation(t.Context(), issued.ID, operation.OperationID)
			require.NoError(t, err)
			require.Equal(t, model.OperationQueued, read.Operation.Status)
			require.NoError(t, current.authority.CheckNamespace(t.Context(), issued.Approval))
		})
	}
}

func newRevisionReplica(t *testing.T, first *c3RevisionHost) *c3RevisionHost {
	t.Helper()
	h := &c3RevisionHost{fixture: first.fixture, source: first.source, config: first.config}
	a, err := NewControllerAuthority(first.authority.authority.options, h.source,
		func(context.Context) (NamespacePolicySnapshot, error) { return h.snapshot, nil }, authz.Options{})
	require.NoError(t, err)
	h.authority = a
	a.VerifyNamespace = first.authority.VerifyNamespace
	return h
}

func TestC3MappingConcurrentRevisionsKeepHighest(t *testing.T) {
	h := newC3RevisionHost(t)
	store := h.fixture.store
	require.NoError(t, h.publish(t, h.config, store))
	replica := newRevisionReplica(t, h)
	var wait sync.WaitGroup
	read, release := make(chan struct{}, 2), make(chan struct{})
	failures := make([]error, 2)
	hosts := []*c3RevisionHost{h, replica}
	for i, revision := range []int64{2, 3} {
		plan, err := PlanMappingRevocation(authz.Options{}, nil, authz.NamespaceMappings{
			h.source.prov.Namespace.Name: {Revision: revision},
		})
		require.NoError(t, err)
		wait.Go(func() {
			_, failures[i] = hosts[i].authority.RevokeMappingChanges(t.Context(), plan, h.identities(),
				&c3StateCASBarrier{Store: store, read: read, release: release}, hosts[i].install)
		})
	}
	<-read
	<-read
	close(release)
	wait.Wait()
	require.NoError(t, failures[1], "the higher administrator revision can always roll forward")
	if failures[0] != nil {
		require.ErrorIs(t, failures[0], ErrMappingRevisionStale)
	}
	state, err := store.ReadPublishedControllerMappings(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(3), state.Namespaces[h.source.prov.Namespace.Name].Revision)
}

type c3StateCASBarrier struct {
	*Store
	read    chan<- struct{}
	release <-chan struct{}
	once    sync.Once
}

func (s *c3StateCASBarrier) CompareAndSwapControllerMappingState(ctx context.Context, etag string, state ControllerMappingState) error {
	s.once.Do(func() { s.read <- struct{}{}; <-s.release })
	return s.Store.CompareAndSwapControllerMappingState(ctx, etag, state)
}

func TestC3MappingStateUnavailableAndAdoption(t *testing.T) {
	for _, failure := range []string{"missing", "behind generation", "ahead by two", "unknown field", "invalid digest", "missing revision"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			store := h.fixture.store
			require.NoError(t, h.publish(t, h.config, store))
			state, etag, err := store.ReadControllerMappingState(t.Context())
			require.NoError(t, err)
			switch failure {
			case "missing":
				require.NoError(t, store.db.Delete(t.Context(), controllerMappingStateKey))
			case "behind generation":
				_, err = store.AdvancePolicyGenerationFrom(t.Context(), state.TargetGeneration, state.TargetGeneration+1)
				require.NoError(t, err)
			case "ahead by two":
				state.TargetGeneration += 2
				require.NoError(t, store.CompareAndSwapControllerMappingState(t.Context(), etag, state))
			default:
				data := map[string]any{"id": state.ID, "targetGeneration": state.TargetGeneration, "namespaces": state.Namespaces}
				if failure == "unknown field" {
					data["unknown"] = true
				} else {
					mapping := state.Namespaces[h.source.prov.Namespace.Name]
					if failure == "invalid digest" {
						mapping.Digest = strings.Repeat("Z", 64)
					} else {
						mapping.Revision = 0
					}
					state.Namespaces[h.source.prov.Namespace.Name] = mapping
				}
				_, err = store.save(t.Context(), controllerMappingStateKey, data, database.WithETag(etag))
				require.NoError(t, err)
			}
			require.Error(t, h.authority.AdoptControllerMappings(t.Context(), h.config, h.identities(), h.install))
			_, err = h.issue(t)
			requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			if failure != "missing" {
				require.ErrorIs(t, h.publish(t, h.config, store), ErrMappingStateUnavailable)
			}
		})
	}
}

func TestC3MappingAdoptionRequiresExactRevisionWithoutRepublishing(t *testing.T) {
	h := newC3RevisionHost(t)
	store := h.fixture.store
	require.NoError(t, h.publish(t, h.config, store))
	state, etag, err := store.ReadControllerMappingState(t.Context())
	require.NoError(t, err)
	for _, scenario := range []string{"same canonical content", "stale", "conflict", "unpublished higher", "absent"} {
		t.Run(scenario, func(t *testing.T) {
			replica := newRevisionReplica(t, h)
			config := authz.NamespaceMappings{h.source.prov.Namespace.Name: h.config[h.source.prov.Namespace.Name]}
			mapping := config[h.source.prov.Namespace.Name]
			switch scenario {
			case "same canonical content":
				mapping.ResourceGroups = []string{strings.ToUpper(authorityScope), authorityScope}
			case "stale":
				// Absence is stale even when this replica never published.
				config = nil
			case "conflict":
				mapping.Environments = nil
			case "unpublished higher":
				mapping.Revision++
			case "absent":
				config = authz.NamespaceMappings{}
			}
			if config != nil && scenario != "absent" {
				config[h.source.prov.Namespace.Name] = mapping
			}
			called := false
			err := replica.authority.AdoptControllerMappings(t.Context(), config, replica.identities(), func(ctx context.Context, snapshot NamespacePolicySnapshot) error {
				called = true
				return replica.install(ctx, snapshot)
			})
			if scenario == "same canonical content" {
				require.NoError(t, err)
				_, err = replica.issue(t)
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.False(t, called)
				_, err = replica.issue(t)
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			}
			next, nextETag, err := store.ReadControllerMappingState(t.Context())
			require.NoError(t, err)
			require.Equal(t, state, next)
			require.Equal(t, etag, nextETag, "adoption must not republish mapping state")
		})
	}
}

func TestC3MappingModesNeverPublishOrAdoptAuthority(t *testing.T) {
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode), func(t *testing.T) {
			h := newC3RevisionHost(t)
			h.authority.authority.options.ComponentMode = mode
			require.NoError(t, h.publish(t, h.config, h.fixture.store))
			require.NoError(t, h.authority.AdoptControllerMappings(t.Context(), h.config, h.identities(), h.install))
			_, _, err := h.fixture.store.ReadControllerMappingState(t.Context())
			require.ErrorIs(t, err, &database.ErrNotFound{})
			require.Nil(t, h.snapshot.Policy)
			_, err = h.issue(t)
			require.ErrorIs(t, err, ErrEnforcementDisabled)
		})
	}
}

func TestC3MappingStateReadFailures(t *testing.T) {
	for _, failure := range []string{"marshal", "decode", "etag", "state", "generation", "scan"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			db := database.NewMockClient(gomock.NewController(t))
			h.fixture.store.db = db
			obj := &database.Object{Metadata: database.Metadata{ETag: "etag"}, Data: ControllerMappingState{
				ID: controllerMappingStateID, TargetGeneration: 1, Namespaces: mappingDigests(h.config),
			}}
			switch failure {
			case "marshal":
				obj.Data = make(chan int)
			case "decode", "scan":
				obj.Data = []string{"not a state"}
			case "etag":
				obj.ETag = ""
			case "state":
				obj.Data = ControllerMappingState{}
			case "generation":
				db.EXPECT().Get(gomock.Any(), gomock.Not(controllerMappingStateKey)).Return(nil, errMappingTest)
			}
			if failure == "scan" {
				db.EXPECT().Query(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(&database.ObjectQueryResult{Items: []database.Object{*obj}}, nil)
				_, err := h.fixture.store.mappingNamespaces(t.Context(), sourceCluster)
				require.ErrorContains(t, err, "decode execution record")
				return
			}
			db.EXPECT().Get(gomock.Any(), controllerMappingStateKey).Return(obj, nil)
			_, err := h.fixture.store.ReadPublishedControllerMappings(t.Context())
			if failure == "generation" {
				require.ErrorIs(t, err, errMappingTest)
			} else {
				require.ErrorIs(t, err, ErrMappingStateUnavailable)
			}
		})
	}
}

func TestC3MappingDryRunPublicationDiagnostics(t *testing.T) {
	for _, failure := range []string{"none", "reader", "state read"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			require.NoError(t, h.publish(t, h.config, h.fixture.store))
			h.authority.authority.options.ComponentMode = authz.ModeDryRun
			if failure == "reader" {
				h.authority.authority.options.Store = &authorityStoreProbe{recordStore: h.fixture.store}
			} else if failure == "state read" {
				db := database.NewMockClient(gomock.NewController(t))
				db.EXPECT().Get(gomock.Any(), controllerMappingStateKey).Return(nil, errMappingTest)
				h.fixture.store.db = db
			}
			plan, err := PlanMappingRevocation(authz.Options{}, nil, h.config)
			require.NoError(t, err)
			_, err = h.authority.RevokeMappingChanges(t.Context(), plan, nil, nil, func(context.Context, NamespacePolicySnapshot) error {
				t.Fatal("DryRun must not publish")
				return nil
			})
			require.NoError(t, err)
		})
	}
}

func TestC3MappingIssuanceRechecksPublicationAfterExpansion(t *testing.T) {
	h := newC3RevisionHost(t)
	require.NoError(t, h.publish(t, h.config, h.fixture.store))
	h.authority.authority.options.Work = &controllerWorkFixture{
		authorityFixture: h.fixture, source: h.source.prov,
		onExpand: func() { require.NoError(t, h.fixture.store.db.Delete(t.Context(), controllerMappingStateKey)) },
	}
	record, err := h.issue(t)
	require.Nil(t, record)
	requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
}

func TestC3MappingInvalidRecoveryInputs(t *testing.T) {
	h := newC3RevisionHost(t)
	store, namespace := h.fixture.store, h.source.prov.Namespace
	require.ErrorIs(t, store.CompareAndSwapControllerMappingState(t.Context(), "", ControllerMappingState{}), ErrMappingStateUnavailable)
	for _, ns := range []model.NamespaceKey{{}, namespace} {
		_, err := store.RevokeControllerMappingBefore(t.Context(), sourceCluster, ns, 0, nil, nil)
		require.Error(t, err)
		_, err = store.recoverControllerMappingBefore(t.Context(), sourceCluster, ns, 0)
		require.Error(t, err)
	}
	require.NoError(t, h.authority.recoverMappingIntent(t.Context(), store, ControllerMappingState{}, nil))
}

func TestC3MappingAdoptionDependencies(t *testing.T) {
	for _, failure := range []string{"mode", "invalid config", "publisher", "publish", "snapshot", "snapshot read"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			require.NoError(t, h.publish(t, h.config, h.fixture.store))
			publish := h.install
			switch failure {
			case "mode":
				h.authority.authority.options.ComponentMode = "invalid"
			case "invalid config":
				h.config["team-invalid"] = authz.NamespaceMapping{}
			case "publisher":
				publish = nil
			case "publish":
				publish = func(context.Context, NamespacePolicySnapshot) error { return errMappingTest }
			case "snapshot":
				publish = func(context.Context, NamespacePolicySnapshot) error { return nil }
			case "snapshot read":
				h.authority.mappings = func(context.Context) (NamespacePolicySnapshot, error) {
					return NamespacePolicySnapshot{}, errMappingTest
				}
			}
			err := h.authority.AdoptControllerMappings(t.Context(), h.config, h.identities(), publish)
			require.Error(t, err)
			if failure == "publish" {
				require.ErrorIs(t, err, errMappingTest)
			}
		})
	}
}

func TestC3MappingPublicationDependencies(t *testing.T) {
	for _, failure := range []string{"plan", "store", "publisher", "controller", "scanner"} {
		t.Run(failure, func(t *testing.T) {
			h := newC3RevisionHost(t)
			plan, err := PlanMappingRevocation(authz.Options{}, nil, h.config)
			require.NoError(t, err)
			var store MappingRevocationStore = h.fixture.store
			publish := h.install
			switch failure {
			case "plan":
				plan = nil
			case "store":
				store = nil
			case "publisher":
				publish = nil
			case "controller":
				h.authority.authority.options.Controller = nil
			case "scanner":
				h.authority.authority.options.Store = &authorityStoreProbe{recordStore: h.fixture.store}
			}
			_, err = h.authority.RevokeMappingChanges(t.Context(), plan, h.identities(), store, publish)
			require.Error(t, err)
		})
	}
}

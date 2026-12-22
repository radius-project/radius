// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/hosting"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/clock"
)

const (
	controllerHostInitialBackoff = time.Second
	controllerHostMaxBackoff     = time.Minute
	controllerHostPollInterval   = 30 * time.Second
	controllerHostReadTimeout    = 30 * time.Second

	// controllerMarkerGCInterval and controllerMarkerGCReads bound how often
	// Run collects released source deletion markers and how many trusted
	// source reads one collection makes.
	controllerMarkerGCInterval = time.Hour
	controllerMarkerGCReads    = 100
)

// ErrControllerAuthorityUnavailable means the host has not completed a
// namespace mapping publication and revocation scan. Controller paths must
// fail closed until it has.
var ErrControllerAuthorityUnavailable = errors.New("controller execution authority is unavailable until the namespace mapping is published and stored work is revalidated")

var errControllerWorkUnavailable = errors.New("controller work requires a captured controller source")

// ControllerHostSources is the uncached control-plane cluster reader.
// NamespaceKey returns the API server's NotFound status for a missing namespace;
// the host treats no other error, including a proxy's generic 404, as deletion.
type ControllerHostSources interface {
	ControllerSourceReader
	NamespaceKey(context.Context, string) (model.NamespaceKey, error)
}

// ControllerHostOptions are UCP-owned dependencies. Authorization's
// administrator-owned mapping is the only grant of controller authority.
type ControllerHostOptions struct {
	Store         *Store
	Catalog       *authorization.Catalog
	Sources       ControllerHostSources
	Authorization authz.Options
	ClusterID     string
	Now           func() time.Time
	Clock         clock.Clock
	// Work is the deployment engine preflight resolver. The host binds it to
	// the controller source; nil leaves controller work unavailable.
	Work WorkResolver
	// SlotKey and Environments are the execution runtime's slot key and
	// environment scope reader. Controller records are planned and bound
	// against the same values; without either, controller work is unavailable.
	SlotKey      []byte
	Environments EnvironmentScopes
	// DefaultKubernetesNamespace is the deployment target's default
	// namespace (see AuthorityOptions).
	DefaultKubernetesNamespace string
	// Policy is the live user-authorization overlay the execution runtime
	// uses. Issuance evaluates it for the namespace principal before creating
	// the source's group or writing a record; nil means no overlay.
	Policy PolicyEvaluator
}

// ControllerHost owns the controller authority and its published namespace
// policy. Run publishes the configured mapping, revalidates stored work and
// retries in the background; Authority fails closed until that completes.
type ControllerHost struct {
	authority  *ControllerAuthority
	store      *Store
	deletions  *ControllerSourceDeletions
	sources    ControllerHostSources
	controller ControllerSources
	plan       *MappingRevocationPlan
	clusterID  string
	mode       authz.Mode
	clock      clock.Clock
	// readTimeout bounds each live namespace read.
	readTimeout time.Duration

	// lastMarkerGC is read and written only by Run.
	lastMarkerGC time.Time

	snapshot atomic.Pointer[NamespacePolicySnapshot]
	ready    atomic.Bool
	// scanned: this process completed a revocation scan, so matching state is adopted.
	scanned atomic.Bool
}

var _ hosting.Service = (*ControllerHost)(nil)

// NewControllerHost returns nil when component authorization is off.
func NewControllerHost(options ControllerHostOptions) (*ControllerHost, error) {
	mode := options.Authorization.EffectiveMode()
	if mode == authz.ModeOff {
		return nil, nil
	}
	if options.Store == nil || options.Catalog == nil || options.Sources == nil || options.Now == nil {
		return nil, fmt.Errorf("controller host requires the execution store, catalog, live sources and clock")
	}
	plan, err := PlanMappingRevocation(options.Authorization, nil, options.Authorization.NamespaceMappings)
	if err != nil {
		return nil, err
	}
	namespace := options.Authorization.Namespace
	h := &ControllerHost{
		store: options.Store, deletions: NewControllerSourceDeletions(options.Store),
		sources: options.Sources, plan: plan, clusterID: options.ClusterID,
		mode: mode, clock: options.Clock, readTimeout: controllerHostReadTimeout,
		controller: ControllerSources{
			Component: authz.Identity{Component: "controller", Namespace: namespace}.String(),
			ClusterID: options.ClusterID,
		},
	}
	// The execution runtime checks delete-only records with the same
	// verifier, so it accepts stored provenance under the same conditions.
	h.controller.Verifier = deletionVerifier{sources: options.Sources, deletions: h.deletions, component: h.controller.Component}
	if h.clock == nil {
		h.clock = clock.RealClock{}
	}
	work := options.Work
	if len(options.SlotKey) < MinSlotKeyBytes || options.Environments == nil {
		work = nil
	}
	h.authority, err = NewControllerAuthority(AuthorityOptions{
		Store: fencedStore{Store: options.Store, deletions: h.deletions}, Catalog: options.Catalog, Work: controllerSourceWork{inner: work, sources: options.Sources},
		Submitter:                  authz.Identity{Component: "bicep-de", Namespace: namespace}.String(),
		Now:                        options.Now,
		ComponentMode:              mode,
		Controller:                 &ControllerSources{Component: h.controller.Component, ClusterID: h.controller.ClusterID},
		SlotKey:                    options.SlotKey,
		Environments:               options.Environments,
		Policy:                     options.Policy,
		DefaultKubernetesNamespace: options.DefaultKubernetesNamespace,
	}, options.Sources, h.currentPolicy, options.Authorization)
	if err != nil {
		return nil, fmt.Errorf("create controller authority: %w", err)
	}
	h.authority.VerifyNamespace = h.verifyNamespace
	h.authority.groups = controllerGroups{db: options.Store.db}
	h.authority.coverage = NewPreviewCoverage(options.Now)
	return h, nil
}

// Coverage returns the dryRun preview coverage the controller authority
// records, which the execution runtime shares (RuntimeOptions.Coverage).
func (h *ControllerHost) Coverage() *PreviewCoverage {
	if h == nil || h.authority == nil {
		return nil
	}
	return h.authority.coverage
}

// verifyNamespace rechecks a replacement identity live before C3 revokes a
// record. An absent namespace confirms resolveNamespace's fresh identity.
func (h *ControllerHost) verifyNamespace(ctx context.Context, want model.NamespaceKey) error {
	got, err := h.readNamespace(ctx, want.Name)
	switch {
	case namespaceNotFound(err, want.Name):
		return nil
	case err == nil && got != want:
		return fmt.Errorf("%w: namespace %s is now %s", model.ErrSourceChanged, want.Name, got.UID)
	}
	return err
}

// Sources returns the controller component, cluster and live verifier this
// host issues source records under. The execution runtime must bind the
// controller's deployment PUT with the same values, so a record issued here
// is checked against the same source. A nil host returns nil, which leaves
// controller source records disabled.
func (h *ControllerHost) Sources() *ControllerSources {
	if h == nil {
		return nil
	}
	controller := h.controller
	return &controller
}

// Name returns the service name.
func (h *ControllerHost) Name() string { return "ucp controller execution authority" }

// Authority returns the controller authority only after a complete publication.
func (h *ControllerHost) Authority() (*ControllerAuthority, error) {
	if h == nil || !h.ready.Load() {
		return nil, ErrControllerAuthorityUnavailable
	}
	return h.authority, nil
}

// Run publishes the configured mapping, retrying with bounded backoff, then
// polls the policy generation and committed mapping target and republishes on
// change. It returns nil when ctx ends, so it never stops UCP.
func (h *ControllerHost) Run(ctx context.Context) error {
	logger := ucplog.FromContextOrDiscard(ctx)
	var delay time.Duration
	backoff := controllerHostInitialBackoff
	for {
		if delay > 0 {
			timer := h.clock.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C():
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if h.ready.Load() {
			// Intent committed by a replica that died before advancing B's
			// generation must still be rolled forward and revoked.
			current, err := h.store.PolicyGeneration(ctx)
			state, _, stateErr := h.store.ReadControllerMappingState(ctx)
			err = errors.Join(err, stateErr)
			published := h.snapshot.Load()
			if err == nil && published != nil && current == published.PolicyGeneration && state.TargetGeneration == current {
				h.collectSourceDeletionMarkers(ctx)
				delay = controllerHostPollInterval
				continue
			}
			// An unreadable publication is not a confirmed match: stop serving
			// until publication succeeds again.
			h.ready.Store(false)
			switch {
			case err == nil:
				logger.Info("Controller policy generation changed; revalidating before serving controller execution", "generation", current)
			case ctx.Err() == nil:
				logger.Error(err, "Read controller mapping publication failed; controller execution authority unavailable until revalidated")
			}
		}
		if err := h.publishWith(ctx, h.store); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, ErrMappingRevisionStale) || errors.Is(err, ErrMappingRevisionConflict) {
				logger.Error(err, "Controller execution authority unavailable: configured namespace mapping is stale or conflicts with the published revision", "retryAfter", backoff.String())
			} else {
				logger.Error(err, "Controller execution authority unavailable; will retry namespace mapping publication", "retryAfter", backoff.String())
			}
			delay, backoff = backoff, min(2*backoff, controllerHostMaxBackoff)
			continue
		}
		// Only Enforce polls for another replica's publication.
		if h.mode != authz.ModeEnforce {
			<-ctx.Done()
			return nil
		}
		delay, backoff = controllerHostPollInterval, controllerHostInitialBackoff
	}
}

// collectSourceDeletionMarkers removes released source deletion markers at
// most once per controllerMarkerGCInterval. Failures are logged and retried
// at the next interval; they never affect the authority's availability.
func (h *ControllerHost) collectSourceDeletionMarkers(ctx context.Context) {
	reader, ok := h.sources.(VanishedSourceReader)
	now := h.clock.Now()
	if !ok || h.deletions == nil || ctx.Err() != nil || !h.lastMarkerGC.IsZero() && now.Sub(h.lastMarkerGC) < controllerMarkerGCInterval {
		return
	}
	h.lastMarkerGC = now
	removed, err := h.deletions.CollectSourceDeletionMarkers(ctx, reader, controllerMarkerGCReads)
	logger := ucplog.FromContextOrDiscard(ctx)
	if err != nil && ctx.Err() == nil {
		logger.Error(err, "Collect released source deletion markers failed; will retry", "retryAfter", controllerMarkerGCInterval.String())
	}
	if removed > 0 {
		logger.Info("Removed released source deletion markers", "count", removed)
	}
}

// publishWith runs RevokeMappingChanges until its first success per process
// (publish, roll forward or rebind, always revalidating stored work); later
// matching state is adopted. A stale or conflicting revision never publishes,
// but each retry still recovers work below the committed generation. Both paths
// use the same live namespace identities; a missing one keeps the host unready.
func (h *ControllerHost) publishWith(ctx context.Context, store MappingRevocationStore) error {
	h.ready.Store(false)
	var namespaces map[string]model.NamespaceKey
	var lookupErr error
	if h.mode == authz.ModeEnforce {
		namespaces, lookupErr = h.namespaceIdentities(ctx)
		if _, err := h.store.CheckControllerMappingRevision(ctx, h.plan.mappings); err == nil && h.scanned.Load() {
			err = errors.Join(h.authority.AdoptControllerMappings(ctx, h.plan.mappings, namespaces, h.publishSnapshot), lookupErr)
			h.ready.Store(err == nil)
			return err
		}
	}
	_, err := h.authority.RevokeMappingChanges(ctx, h.plan, namespaces, store, h.publishSnapshot)
	if err = errors.Join(err, lookupErr); err != nil {
		return err
	}
	h.scanned.Store(true)
	h.ready.Store(true)
	return nil
}

func (h *ControllerHost) currentPolicy(context.Context) (NamespacePolicySnapshot, error) {
	snapshot := h.snapshot.Load()
	if snapshot == nil {
		return NamespacePolicySnapshot{}, ErrControllerAuthorityUnavailable
	}
	return *snapshot, nil
}

func (h *ControllerHost) publishSnapshot(_ context.Context, snapshot NamespacePolicySnapshot) error {
	h.snapshot.Store(&snapshot)
	return nil
}

// namespaceIdentities resolves stored and configured namespaces. A failed
// lookup is omitted and returned, leaving the authority unavailable.
func (h *ControllerHost) namespaceIdentities(ctx context.Context) (map[string]model.NamespaceKey, error) {
	stored, err := h.store.mappingNamespaces(ctx, h.clusterID)
	failures := []error{err}
	namespaces := make(map[string]model.NamespaceKey, len(stored)+len(h.plan.mappings))
	for _, name := range slices.Concat(stored, slices.Collect(maps.Keys(h.plan.mappings))) {
		if _, ok := namespaces[name]; ok {
			continue
		}
		namespace, err := h.resolveNamespace(ctx, name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		namespaces[name] = namespace
	}
	return namespaces, errors.Join(failures...)
}

// resolveNamespace gives a deleted namespace a fresh identity no stored record
// carries, so revocation ends its work.
func (h *ControllerHost) resolveNamespace(ctx context.Context, name string) (model.NamespaceKey, error) {
	namespace, err := h.readNamespace(ctx, name)
	if namespaceNotFound(err, name) {
		return model.NamespaceKey{Name: name, UID: uuid.NewString()}, nil
	}
	return namespace, err
}

// readNamespace bounds a live read so a hung connection fails and is retried.
func (h *ControllerHost) readNamespace(ctx context.Context, name string) (model.NamespaceKey, error) {
	ctx, cancel := context.WithTimeout(ctx, h.readTimeout)
	defer cancel()
	return h.sources.NamespaceKey(ctx, name)
}

// namespaceNotFound accepts only the API server's NotFound status for the
// named core namespace. A generic 404, such as a proxy's, carries a different
// message and an unexpected-response cause.
func namespaceNotFound(err error, name string) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	got, want := status.Status(), apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name).ErrStatus
	return got.Reason == want.Reason && got.Code == want.Code && got.Message == want.Message && got.Details != nil &&
		got.Details.Name == name && got.Details.Group == "" && got.Details.Kind == want.Details.Kind && len(got.Details.Causes) == 0
}

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package execution

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	kubeauthz "github.com/radius-project/radius/pkg/authz/kubernetes"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	api "github.com/radius-project/radius/pkg/ucp/api/authorization/v20250801preview"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/stretchr/testify/require"
)

const adapterControllerComponent = "controller.radius-system.svc"

// adapterSource is a source fixture; deletion tests pass one that also reads
// terminating and vanished sources.
type adapterSource interface {
	ControllerSourceReader
	fixture() *controllerSourceFixture
}

func (s *controllerSourceFixture) fixture() *controllerSourceFixture { return s }

func newControllerAdapter(t *testing.T, f *authorityFixture, reader adapterSource, mappings NamespacePolicySource, options authz.Options) (*ControllerAuthority, *controllerWorkFixture) {
	t.Helper()
	source := reader.fixture()
	f.bounds.Recipe = nil
	f.plan.Bounds = f.bounds
	source.prov.Source.Kind = "DeploymentTemplate"
	namespace := options.Namespace
	if namespace == "" {
		namespace = "radius-system"
	}
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	work := &controllerWorkFixture{authorityFixture: f, source: source.prov}
	a, err := NewControllerAuthority(AuthorityOptions{
		Store: c8Fenced(f.store, NewControllerSourceDeletions(f.store)), Catalog: catalog, Work: work, Policy: f,
		Submitter: "bicep-de." + namespace + ".svc", Now: func() time.Time { return *f.now },
		ComponentMode: authz.ModeEnforce,
		Controller:    &ControllerSources{Component: "controller." + namespace + ".svc", ClusterID: sourceCluster},
	}, reader, mappings, options)
	require.NoError(t, err)
	return a, work
}

type controllerSourceFixture struct {
	stubVerifier
	prov     model.Provenance
	err      error
	config   *sdkclients.ProviderConfig
	inputErr error
	captures int
	loads    int
	onLoad   func(int)
}

type controllerWorkFixture struct {
	*authorityFixture
	source     model.Provenance
	callback   *PreflightResolver
	onExpand   func()
	onCallback func()
}

func (w *controllerWorkFixture) checkSource(ctx context.Context) error {
	prov, ok := ControllerSourceFromContext(ctx)
	if !ok || prov.Source != w.source.Source || prov.Namespace != w.source.Namespace {
		return errors.New("trusted work expansion has no bound source")
	}
	// Work adapters receive copies, not pointers into the authoritative context.
	// Delete-only records carry stored provenance, with no snapshot or audit.
	prov.Owners[0].UID = "00000000-0000-4000-8000-000000000009"
	again, _ := ControllerSourceFromContext(ctx)
	if again.Owners[0] != w.source.Owners[0] {
		return errors.New("work adapter mutated authoritative source")
	}
	if prov.Snapshot == nil || prov.Audit == nil {
		if prov.Snapshot != nil || prov.Audit != nil {
			return errors.New("stored source provenance must carry neither snapshot nor audit")
		}
		return nil
	}
	prov.Snapshot.Generation++
	prov.Audit.GitURL = "https://changed.example"
	again, _ = ControllerSourceFromContext(ctx)
	if *again.Snapshot != *w.source.Snapshot || *again.Audit != *w.source.Audit {
		return errors.New("work adapter mutated authoritative source")
	}
	return nil
}

func (w *controllerWorkFixture) Expand(ctx context.Context, req *http.Request) (DeploymentPlan, error) {
	if err := w.checkSource(ctx); err != nil {
		return DeploymentPlan{}, err
	}
	if w.onExpand != nil {
		w.onExpand()
	}
	return w.authorityFixture.Expand(ctx, req)
}

func (w *controllerWorkFixture) Callback(ctx context.Context, work CallbackWork) (WorkBounds, []authorization.Check, error) {
	if err := w.checkSource(ctx); err != nil {
		return WorkBounds{}, nil, err
	}
	if w.onCallback != nil {
		w.onCallback()
	}
	if w.callback != nil {
		return w.callback.Callback(ctx, work)
	}
	return w.authorityFixture.Callback(ctx, work)
}

func (s *controllerSourceFixture) CaptureSource(context.Context, model.ObjectKey) (model.Provenance, error) {
	s.captures++
	return s.prov, s.err
}

func (s *controllerSourceFixture) LoadDeploymentInputs(context.Context, model.Provenance) (kubeauthz.DeploymentInputs, error) {
	s.loads++
	if s.onLoad != nil {
		s.onLoad(s.loads)
	}
	config := *controllerProviders(authorityScope)
	if s.config != nil {
		config = *s.config
	}
	return kubeauthz.DeploymentInputs{
		Scope:      config.Deployments.Value.Scope,
		Deployment: sdkclients.Deployment{Properties: &sdkclients.DeploymentProperties{ProviderConfig: config}},
	}, s.inputErr
}

func controllerProviders(radius string) *sdkclients.ProviderConfig {
	return &sdkclients.ProviderConfig{
		Deployments: &sdkclients.Deployments{Type: sdkclients.ProviderTypeDeployments, Value: sdkclients.Value{Scope: authorityScope}},
		Radius:      &sdkclients.Radius{Type: sdkclients.ProviderTypeRadius, Value: sdkclients.Value{Scope: radius}},
	}
}

func TestControllerAuthorityRejectsUnsafeSourceInputs(t *testing.T) {
	for _, tc := range []struct {
		name, namespace, deployments, radius string
		az, aws                              string
		code                                 string
		sourceOptions                        authz.Options
		slot, providerType                   string
	}{
		{name: "control-plane source", namespace: "radius-system", code: v1.CodeAdmissionPolicyDenied},
		{name: "custom control-plane source", namespace: "radius-custom", sourceOptions: authz.Options{Namespace: "radius-custom"}, code: v1.CodeAdmissionPolicyDenied},
		{name: "remote target does not exempt source", namespace: "radius-system", sourceOptions: authz.Options{TargetClusterIsDistinct: true}, code: v1.CodeAdmissionPolicyDenied},
		{name: "remote target does not exempt custom source", namespace: "radius-custom", sourceOptions: authz.Options{Namespace: "radius-custom", TargetClusterIsDistinct: true}, code: v1.CodeAdmissionPolicyDenied},
		{name: "unreported deployment scope", deployments: "/planes/radius/local/resourceGroups/forbidden", code: v1.CodeAuthorizationFailed},
		{name: "unreported Radius scope", radius: "/planes/radius/local/resourceGroups/forbidden", code: v1.CodeAuthorizationFailed},
		{name: "Azure provider", az: "/planes/azure/azurecloud/subscriptions/sub/resourceGroups/foreign", code: v1.CodeGrantScopeExceeded},
		{name: "AWS provider", aws: "/planes/aws/aws/accounts/123456789012/regions/us-west-2", code: v1.CodeGrantScopeExceeded},
		{name: "non-Radius deployment scope", deployments: "/planes/azure/azurecloud/subscriptions/sub/resourceGroups/foreign", code: v1.CodeAuthorizationFailed},
		{name: "non-Radius Radius provider scope", radius: "/planes/azure/azurecloud/subscriptions/sub/resourceGroups/foreign", code: v1.CodeAuthorizationFailed},
		{name: "cloud type in deployments", slot: "deployments", providerType: sdkclients.ProviderTypeAzure, code: v1.CodeGrantScopeExceeded},
		{name: "cloud type in Radius", slot: "radius", providerType: sdkclients.ProviderTypeAWS, code: v1.CodeGrantScopeExceeded},
		{name: "missing deployment type", slot: "deployments", code: v1.CodeGrantScopeExceeded},
		{name: "missing Radius type", slot: "radius", code: v1.CodeGrantScopeExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newAuthorityFixture(t)
			source := &controllerSourceFixture{prov: sourceProvenance()}
			if tc.namespace != "" {
				source.prov.Namespace.Name, source.prov.Source.Namespace = tc.namespace, tc.namespace
				source.prov.Owners[0].Namespace = tc.namespace
			}
			config := controllerProviders(authorityScope)
			switch tc.slot {
			case "deployments":
				config.Deployments.Type = tc.providerType
			case "radius":
				config.Radius.Type = tc.providerType
			}
			if tc.deployments != "" {
				config.Deployments.Value.Scope = tc.deployments
			}
			if tc.radius != "" {
				config.Radius.Value.Scope = tc.radius
			}
			if tc.az != "" {
				config.Az = &sdkclients.Az{Value: sdkclients.Value{Scope: tc.az}}
			}
			if tc.aws != "" {
				config.AWS = &sdkclients.AWS{Value: sdkclients.Value{Scope: tc.aws}}
			}
			source.config = config
			sourceOptions := tc.sourceOptions
			namespace := sourceOptions.Namespace
			if namespace == "" {
				namespace = "radius-system"
			}
			mapped := source.prov.Namespace.Name
			if mapped == "radius-system" {
				mapped = "team-a"
			}
			// A supplied policy must not bypass the identity-derived source guard.
			policy, err := authz.NewNamespacePolicy(authz.NamespaceMappings{
				mapped: {Revision: 1, ResourceGroups: []string{authorityScope}, Environments: []string{f.bounds.Environment}},
			})
			require.NoError(t, err)
			mappingReads := 0
			a, _ := newControllerAdapter(t, f, source, func(context.Context) (NamespacePolicySnapshot, error) {
				mappingReads++
				return NamespacePolicySnapshot{Policy: policy, PolicyGeneration: 1}, nil
			}, sourceOptions)
			ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: namespace})
			record, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			require.Nil(t, record)
			requireAuthorityCode(t, err, tc.code)
			require.Empty(t, f.expanded, "source inputs must be admitted before expansion")
			if tc.code == v1.CodeAdmissionPolicyDenied {
				require.Zero(t, source.loads)
				require.Zero(t, mappingReads, "protected sources fail the adapter guard, independently of policy construction")
			}
		})
	}
}

func TestControllerAuthorityPolicyGeneration(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		generation, stored         uint64
		missingPolicy, unavailable bool
		code                       string
	}{
		{name: "current snapshot", generation: 7, stored: 7},
		{name: "stale snapshot", generation: 7, stored: 8, code: v1.CodeAuthorizationUnavailable},
		{name: "missing generation", stored: 7, code: v1.CodeAuthorizationUnavailable},
		{name: "invalid generation", generation: model.MaxPolicyGeneration + 1, stored: 7, code: v1.CodeAuthorizationUnavailable},
		{name: "missing policy", generation: 7, stored: 7, missingPolicy: true, code: v1.CodeAuthorizationUnavailable},
		{name: "unavailable snapshot", generation: 7, stored: 7, unavailable: true, code: v1.CodeAuthorizationUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newAuthorityFixture(t)
			source := &controllerSourceFixture{prov: sourceProvenance()}
			options := authz.Options{NamespaceMappings: authz.NamespaceMappings{
				source.prov.Namespace.Name: {Revision: 1, ResourceGroups: []string{authorityScope}, Environments: []string{f.bounds.Environment}},
			}}
			policy, err := options.NewNamespacePolicy()
			require.NoError(t, err)
			snapshot := NamespacePolicySnapshot{Policy: policy, PolicyGeneration: tc.generation}
			if tc.missingPolicy {
				snapshot.Policy = nil
			}
			_, err = f.store.AdvancePolicyGeneration(t.Context(), tc.stored)
			require.NoError(t, err)
			reads := 0
			a, work := newControllerAdapter(t, f, source, func(context.Context) (NamespacePolicySnapshot, error) {
				reads++
				if tc.unavailable {
					return NamespacePolicySnapshot{}, errors.New("policy publication unavailable")
				}
				return snapshot, nil
			}, options)
			seedC3MappingPublication(t, a, f.store, options.NamespaceMappings, NamespacePolicySnapshot{Policy: policy, PolicyGeneration: tc.stored})
			ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
			record, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			if tc.code != "" {
				require.Nil(t, record)
				requireAuthorityCode(t, err, tc.code)
				require.Empty(t, activeRecords(t, f.store))
				if tc.code == v1.CodeExecutionRecordNotActive {
					require.ErrorIs(t, err, ErrStalePolicyGeneration)
				} else {
					require.Empty(t, f.expanded)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.generation, record.PolicyGeneration)
			require.Equal(t, 1, reads, "issuance must admit against the same immutable snapshot as its generation")
			require.NoError(t, a.CheckNamespace(ctx, record.Approval))
			snapshot.PolicyGeneration = 0
			requireAuthorityCode(t, a.CheckNamespace(ctx, record.Approval), v1.CodeAuthorizationUnavailable)
			snapshot.PolicyGeneration = tc.generation
			held := rootAnchor(t, f.store, record.ID)
			snapshot.PolicyGeneration--
			before := len(f.callbacks)
			requireAuthorityCode(t, a.CheckCallback(ctx, held, authorityRequest()), v1.CodeExecutionRecordNotActive)
			require.Len(t, f.callbacks, before)
			snapshot.PolicyGeneration = tc.generation
			work.onCallback = func() { snapshot.PolicyGeneration++ }
			requireAuthorityCode(t, a.CheckCallback(ctx, held, authorityRequest()), v1.CodeExecutionRecordNotActive)
			snapshot.PolicyGeneration = tc.generation
			work.onCallback = nil
			before = source.loads
			source.onLoad = func(read int) {
				if read == before+2 {
					_, err := f.store.AdvancePolicyGeneration(ctx, tc.generation+1)
					require.NoError(t, err)
				}
			}
			requireAuthorityCode(t, a.CheckCallback(ctx, held, authorityRequest()), v1.CodeExecutionRecordNotActive)
			snapshot.Policy = &authz.NamespacePolicy{}
			snapshot.PolicyGeneration++
			requireAuthorityCode(t, a.CheckCallback(ctx, held, authorityRequest()), v1.CodeExecutionRecordNotActive)
		})
	}
}

func TestControllerAuthorityConfiguration(t *testing.T) {
	for _, change := range []string{
		"conflicting namespaces", "other namespace", "missing controller", "missing sources",
		"missing mappings", "noncanonical identity", "invalid authority",
	} {
		options := AuthorityOptions{
			Controller: &ControllerSources{Component: "controller.radius-custom.svc", ClusterID: sourceCluster},
		}
		var sources ControllerSourceReader = &controllerSourceFixture{}
		var sourceOptions authz.Options
		mappings := func(context.Context) (NamespacePolicySnapshot, error) {
			t.Fatal("invalid configuration must not load policy")
			return NamespacePolicySnapshot{}, nil
		}
		switch change {
		case "conflicting namespaces":
			sourceOptions = authz.Options{Namespace: "radius-custom", ControlPlaneNamespace: "radius-system"}
		case "other namespace":
			sourceOptions.Namespace = "other"
		case "missing controller":
			options.Controller = nil
		case "missing sources":
			sources = nil
		case "missing mappings":
			mappings = nil
		case "noncanonical identity":
			options.Controller.Component = "controller.radius-custom.svc.cluster.local"
		}
		_, err := NewControllerAuthority(options, sources, mappings, sourceOptions)
		require.Error(t, err, change)
		if change == "conflicting namespaces" || change == "other namespace" {
			require.ErrorContains(t, err, "namespace must match the controller identity")
		}
	}
}

func TestControllerAuthorityAdapters(t *testing.T) {
	f, _ := newAuthorityFixture(t)
	f.bounds.Environment = "/planes/radius/local/resourceGroups/platform/providers/Applications.Core/environments/env"
	source := &controllerSourceFixture{prov: sourceProvenance()}
	sourceOptions := authz.Options{NamespaceMappings: authz.NamespaceMappings{
		source.prov.Namespace.Name: {Revision: 1, ResourceGroups: []string{authorityScope}, Environments: []string{f.bounds.Environment}},
	}}
	current, err := sourceOptions.NewNamespacePolicy()
	require.NoError(t, err)
	compilePolicy := func(mappings authz.NamespaceMappings) (*authz.NamespacePolicy, error) {
		options := sourceOptions
		options.NamespaceMappings = mappings
		return options.NewNamespacePolicy()
	}
	var policyErr error
	a, work := newControllerAdapter(t, f, source, func(context.Context) (NamespacePolicySnapshot, error) {
		return NamespacePolicySnapshot{Policy: current, PolicyGeneration: 7}, policyErr
	}, sourceOptions)
	_, err = f.store.AdvancePolicyGeneration(t.Context(), 7)
	require.NoError(t, err)
	seedC3MappingPublication(t, a, f.store, sourceOptions.NamespaceMappings, NamespacePolicySnapshot{Policy: current, PolicyGeneration: 7})
	ctx := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
	record, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
	require.NoError(t, err)
	principal, err := decodeSubject(record.Approval.Subject)
	require.NoError(t, err)
	require.Equal(t, api.PrincipalTypeWorkload, *principal.Type)
	require.Equal(t, "radius-controller", *principal.Issuer)
	require.Equal(t, source.prov.Namespace.Name, *principal.Subject)
	require.Equal(t, adapterControllerComponent, record.Approval.Submitter)
	anchor := rootAnchor(t, f.store, record.ID)
	require.NoError(t, a.CheckCallback(ctx, anchor, authorityRequest()))

	t.Run("stored approval guards", func(t *testing.T) {
		for _, change := range []string{"missing provenance", "malformed subject", "another namespace", "delete-only", "recipe", "malformed application", "unsupported source"} {
			approval := cloneApproval(record.Approval)
			code := v1.CodeGrantScopeExceeded
			switch change {
			case "missing provenance":
				approval.Provenance = nil
			case "malformed subject":
				approval.Subject = "untrusted"
				code = v1.CodeInvalidAuthenticationInfo
			case "another namespace":
				approval.Subject, err = encodeSubject(namespaceIdentity("other").Principal)
				require.NoError(t, err)
				code = v1.CodeInvalidAuthenticationInfo
			case "delete-only":
				approval.DeleteOnly = true
			case "recipe":
				approval.Recipe = &model.RecipeReference{}
			case "malformed application":
				approval.Application = "invalid"
			case "unsupported source":
				approval.Provenance.Source.Kind = "DeploymentResource"
			}
			requireAuthorityCode(t, a.CheckNamespace(ctx, approval), code)
		}
	})
	t.Run("provider request is checked against its owner resource", func(t *testing.T) {
		// A recipe's outputs are not references the source wrote: the
		// mapping admits the owner resource the source deployed instead.
		providerRequest := func(owner string) model.Approval {
			approval := cloneApproval(record.Approval)
			approval.Recipe = &model.RecipeReference{}
			approval.Targets = []string{"/planes/radius/local/resourceGroups/unmapped/providers/Applications.Core/extenders/output"}
			approval.ProviderRequest = &model.ProviderRequest{Kind: model.ProviderRequestRecipe, Resource: owner}
			return approval
		}
		require.NoError(t, a.CheckNamespace(ctx, providerRequest(authorityTarget)))
		requireAuthorityCode(t, a.CheckNamespace(ctx,
			providerRequest("/planes/radius/local/resourceGroups/unmapped/providers/Applications.Core/containers/c")),
			v1.CodeAuthorizationFailed)
	})
	t.Run("capture must return the selected source", func(t *testing.T) {
		selected := source.prov.Source
		selected.Name = "another"
		denied, err := a.IssueSource(ctx, authorityRequest(), selected)
		require.Nil(t, denied)
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
	})
	t.Run("initial missing spec is invalid input", func(t *testing.T) {
		source.err = kubeauthz.ErrInvalidDeploymentInputs
		t.Cleanup(func() { source.err = nil })
		before := len(f.expanded)
		denied, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
		require.Nil(t, denied)
		var invalid *invalidRequestError
		require.ErrorAs(t, err, &invalid)
		require.ErrorIs(t, err, kubeauthz.ErrInvalidDeploymentInputs)
		require.Len(t, f.expanded, before)
	})
	t.Run("final namespace load cannot outlive execution authority", func(t *testing.T) {
		for _, change := range []string{"unchanged", "lease expires", "record revoked", "ancestry changes"} {
			t.Run(change, func(t *testing.T) {
				issued, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
				require.NoError(t, err)
				held := rootAnchor(t, f.store, issued.ID)
				now := *f.now
				before := source.loads
				source.onLoad = func(read int) {
					if read != before+2 {
						return
					}
					switch change {
					case "lease expires":
						op, err := f.store.GetOperation(ctx, held.Envelope.RecordID, held.Envelope.OperationID)
						require.NoError(t, err)
						*f.now = op.Operation.Lease.ExpiresAt
					case "record revoked":
						_, err := f.store.EndRecord(ctx, issued.ID, etagOf(t, f.store, issued.ID), model.RecordRevoked)
						require.NoError(t, err)
					case "ancestry changes":
						issued.Approval.ParentRecordID = "00000000-0000-4000-8000-000000000099"
						storeRecord(t, f.store, *issued)
					}
				}
				err = a.CheckCallback(ctx, held, authorityRequest())
				source.onLoad = nil
				*f.now = now
				switch change {
				case "unchanged":
					require.NoError(t, err)
				case "lease expires":
					requireAuthorityCode(t, err, v1.CodeOperationNotAssigned)
				default:
					requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
				}
			})
		}
	})

	t.Run("callback requires current held root anchor", func(t *testing.T) {
		for _, change := range []string{"missing", "stale attempt", "stale generation", "missing proof", "wrong proof", "stored digest", "expired lease", "queued", "child"} {
			t.Run(change, func(t *testing.T) {
				invalid := anchor
				now := *f.now
				t.Cleanup(func() { *f.now = now })
				switch change {
				case "missing":
					invalid = CallbackAnchor{}
				case "stale attempt":
					invalid.Attempt.ID = "00000000-0000-4000-8000-000000000009"
				case "stale generation":
					invalid.Attempt.Generation++
				case "missing proof":
					invalid.Attempt.Proof = ""
				case "wrong proof":
					invalid.Attempt.Proof = strings.Repeat("A", 43)
				case "stored digest":
					read, err := f.store.GetOperation(ctx, anchor.Envelope.RecordID, anchor.Envelope.OperationID)
					require.NoError(t, err)
					invalid.Attempt.Proof = read.Operation.Lease.ProofDigest
				case "expired lease":
					read, err := f.store.GetOperation(ctx, anchor.Envelope.RecordID, anchor.Envelope.OperationID)
					require.NoError(t, err)
					*f.now = read.Operation.Lease.ExpiresAt
				case "queued":
					invalid.Envelope = queueAs(t, f.store, record.ID, adapterControllerComponent)
				case "child":
					invalid = claimAs(t, f.store, record.ID, adapterControllerComponent, anchor.Envelope.OperationID)
				}
				before := len(f.callbacks)
				requireAuthorityCode(t, a.CheckCallback(ctx, invalid, authorityRequest()), v1.CodeOperationNotAssigned)
				require.Len(t, f.callbacks, before, "invalid anchors cannot reach trusted work resolution")
			})
		}
	})
	t.Run("user overlay does not replace namespace authority", func(t *testing.T) {
		for _, mode := range []api.UserAuthorizationMode{
			api.UserAuthorizationModeDisabled, api.UserAuthorizationModeDryRun, api.UserAuthorizationModeEnforce,
		} {
			f.mode = mode
			f.denied = true
			before := f.resolves
			_, issueErr := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			for _, failure := range []error{issueErr, a.CheckCallback(ctx, anchor, authorityRequest())} {
				if mode == api.UserAuthorizationModeEnforce {
					requireAuthorityCode(t, failure, v1.CodeAuthorizationFailed)
				} else {
					require.NoError(t, failure)
				}
			}
			require.Equal(t, before, f.resolves, "controller subjects come from the verified namespace, not ambient user groups")
			allowed := current
			current, err = compilePolicy(nil)
			require.NoError(t, err)
			requireAuthorityCode(t, a.CheckCallback(ctx, anchor, authorityRequest()), v1.CodeAuthorizationFailed)
			_, issueErr = a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			requireAuthorityCode(t, issueErr, v1.CodeAuthorizationFailed)
			current = allowed
		}
		f.denied = false
		f.mode = api.UserAuthorizationModeEnforce
	})
	t.Run("unconfigured user policy keeps namespace bound", func(t *testing.T) {
		a.authority.options.Policy = nil
		require.NoError(t, a.CheckCallback(ctx, anchor, authorityRequest()))
		_, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
		require.NoError(t, err)
		allowed := current
		current, err = compilePolicy(nil)
		require.NoError(t, err)
		requireAuthorityCode(t, a.CheckCallback(ctx, anchor, authorityRequest()), v1.CodeAuthorizationFailed)
		current = allowed
		a.authority.options.Policy = f
	})
	for _, tc := range []struct {
		name, permission, target string
	}{
		{"exact environment does not require its group", "Applications.Core/environments/read", f.bounds.Environment},
		{"environment group grants no other resource", "Applications.Core/containers/read", "/planes/radius/local/resourceGroups/platform/providers/Applications.Core/containers/not-an-environment"},
		{"cross-scope reference", "Applications.Core/containers/read", "/planes/radius/local/resourceGroups/forbidden/providers/Applications.Core/containers/secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.plan.Checks = []authorization.Check{{Permission: tc.permission, Target: tc.target}}
			defer func() { f.plan.Checks = nil }()
			_, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			if tc.target == f.bounds.Environment {
				require.NoError(t, err)
			} else {
				requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
			}
		})
	}
	t.Run("planned reads remain namespace bounded", func(t *testing.T) {
		t.Cleanup(func() { f.plan.Reads = nil })
		for _, tc := range []struct {
			target  string
			allowed bool
		}{
			{f.bounds.Environment, true},
			{"/planes/radius/local/resourceGroups/forbidden/providers/Applications.Core/containers/private", false},
		} {
			f.plan.Reads = []Route{{Method: http.MethodGet, Path: tc.target}}
			record, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			if tc.allowed {
				require.NoError(t, err)
				require.True(t, model.ContainsPair(record.Approval.Routes, "Applications.Core/environments/read", tc.target))
			} else {
				require.Nil(t, record)
				requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
			}
		}
	})
	t.Run("source changed on callback", func(t *testing.T) {
		source.fail(model.ErrSourceChanged)
		requireAuthorityCode(t, a.CheckCallback(ctx, anchor, authorityRequest()), v1.CodeExecutionRecordNotActive)
		source.stubVerifier.err.Store(nil)
	})
	t.Run("source input bounds apply independently of user mode", func(t *testing.T) {
		source.config = controllerProviders("/planes/radius/local/resourceGroups/forbidden")
		t.Cleanup(func() { source.config = nil; f.mode = api.UserAuthorizationModeEnforce })
		for _, mode := range []api.UserAuthorizationMode{api.UserAuthorizationModeDisabled, api.UserAuthorizationModeDryRun, api.UserAuthorizationModeEnforce} {
			f.mode = mode
			requireAuthorityCode(t, a.CheckNamespace(ctx, record.Approval), v1.CodeAuthorizationFailed)
			before := len(f.callbacks)
			requireAuthorityCode(t, a.CheckCallback(ctx, anchor, authorityRequest()), v1.CodeAuthorizationFailed)
			require.Len(t, f.callbacks, before)
			before = len(f.expanded)
			denied, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			require.Nil(t, denied)
			requireAuthorityCode(t, err, v1.CodeAuthorizationFailed)
			require.Len(t, f.expanded, before)
		}
	})
	t.Run("a source type without an input loader is denied", func(t *testing.T) {
		approval, prov := record.Approval, *record.Approval.Provenance
		prov.Source.Kind = "GitRepository"
		approval.Provenance = &prov
		requireAuthorityCode(t, a.CheckNamespace(ctx, approval), v1.CodeGrantScopeExceeded)
	})
	t.Run("protected source is denied on direct and held checks", func(t *testing.T) {
		saved := a.sourceAdmission
		a.sourceAdmission.ControlPlaneNamespace = source.prov.Namespace.Name
		t.Cleanup(func() { a.sourceAdmission = saved })
		requireAuthorityCode(t, a.CheckNamespace(ctx, record.Approval), v1.CodeAdmissionPolicyDenied)
		requireAuthorityCode(t, a.CheckCallback(ctx, anchor, authorityRequest()), v1.CodeAdmissionPolicyDenied)
	})
	t.Run("input-only provider scope is rechecked after mapping narrowing", func(t *testing.T) {
		const providerScope = "/planes/radius/local/resourceGroups/input-scope"
		h := newC3RevisionHost(t)
		h.source.config = controllerProviders(providerScope)
		broader := authz.NamespaceMappings{
			h.source.prov.Namespace.Name: {
				Revision:       1,
				ResourceGroups: []string{authorityScope, providerScope},
				Environments:   []string{h.fixture.bounds.Environment},
			},
		}
		require.NoError(t, h.publish(t, broader, h.fixture.store))
		issued, err := h.issue(t)
		require.NoError(t, err)
		require.NotContains(t, issued.Approval.Targets, providerScope)
		held := rootAnchor(t, h.fixture.store, issued.ID)
		require.NoError(t, h.authority.CheckCallback(ctx, held, authorityRequest()))
		h.snapshot.Policy, err = authz.NewNamespacePolicy(h.config)
		require.NoError(t, err)
		requireAuthorityCode(t, h.authority.CheckNamespace(ctx, issued.Approval), v1.CodeAuthorizationFailed)
		requireAuthorityCode(t, h.authority.CheckCallback(ctx, held, authorityRequest()), v1.CodeAuthorizationFailed)
	})
	t.Run("source input failures deny issuance and callback", func(t *testing.T) {
		t.Cleanup(func() { work.onExpand = nil; source.inputErr = nil })
		for _, tc := range []struct {
			err            error
			code           string
			afterExpansion bool
		}{
			{model.ErrSourceChanged, v1.CodeExecutionRecordNotActive, false},
			{errors.New("source API unavailable"), v1.CodeAuthorizationUnavailable, false},
			{kubeauthz.ErrInvalidDeploymentInputs, "", false},
			{model.ErrSourceChanged, v1.CodeExecutionRecordNotActive, true},
			{kubeauthz.ErrInvalidDeploymentInputs, "", true},
		} {
			source.inputErr = tc.err
			work.onExpand = nil
			if tc.afterExpansion {
				source.inputErr = nil
				work.onExpand = func() { source.inputErr = tc.err }
			}
			before := source.loads
			denied, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			require.Nil(t, denied)
			if tc.afterExpansion {
				require.GreaterOrEqual(t, source.loads-before, 2)
			}
			for _, failure := range []error{err, a.CheckCallback(ctx, anchor, authorityRequest())} {
				if tc.code == "" {
					var invalid *invalidRequestError
					require.ErrorAs(t, failure, &invalid)
					require.ErrorIs(t, failure, tc.err)
				} else {
					requireAuthorityCode(t, failure, tc.code)
				}
			}
		}
	})
	t.Run("input change during issuance returns no usable record", func(t *testing.T) {
		for _, phase := range []int{1, 2, 3} {
			before, records, expansions := source.loads, activeRecords(t, f.store), len(f.expanded)
			source.onLoad = func(read int) {
				if read == before+phase {
					source.inputErr = model.ErrSourceChanged
				}
			}
			denied, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			require.Nil(t, denied)
			requireAuthorityCode(t, err, v1.CodeExecutionRecordNotActive)
			require.Equal(t, before+phase, source.loads)
			require.ElementsMatch(t, records, activeRecords(t, f.store))
			if phase == 1 {
				require.Len(t, f.expanded, expansions, "termination before admission cannot reach expansion")
			}
			source.onLoad, source.inputErr = nil, nil
		}
	})
	t.Run("inputs are admitted again after callback resolution", func(t *testing.T) {
		work.onCallback = func() { source.inputErr = model.ErrSourceChanged }
		t.Cleanup(func() { work.onCallback = nil; source.inputErr = nil })
		requireAuthorityCode(t, a.CheckCallback(ctx, anchor, authorityRequest()), v1.CodeExecutionRecordNotActive)
	})
	t.Run("unsupported source", func(t *testing.T) {
		for _, kind := range []string{"Pod", "DeploymentResource"} {
			other := source.prov.Source
			other.Kind = kind
			denied, err := a.IssueSource(ctx, authorityRequest(), other)
			require.Nil(t, denied)
			requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
		}
	})
	t.Run("deterministic expansion failures remain caller errors", func(t *testing.T) {
		for _, cause := range []error{
			ErrMalformedDeployment, ErrUnsupportedDeploymentVersion,
			ErrUnboundPropertyWrite, ErrUnreportedBody, ErrRuntimeSlot,
		} {
			t.Run(cause.Error(), func(t *testing.T) {
				f.workErr = cause
				record, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
				require.Nil(t, record)
				var invalid *invalidRequestError
				require.ErrorAs(t, err, &invalid)
				require.ErrorIs(t, err, cause)
			})
		}
		f.workErr = nil
	})
	t.Run("source callbacks retain preflight body pins", func(t *testing.T) {
		body := `{"location":"west","properties":{}}`
		digest, paths, err := preflight.PinBody([]byte(body))
		require.NoError(t, err)
		f.plan.Bodies = []model.ApprovedBody{{
			Method: http.MethodPut, Target: authorityTarget, Digest: digest, SecurePaths: paths,
		}}
		record, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
		require.NoError(t, err)
		require.Equal(t, f.plan.Bodies, record.Approval.Bodies)
		held := rootAnchor(t, f.store, record.ID)
		work.callback = &PreflightResolver{catalog: a.authority.options.Catalog}
		t.Cleanup(func() {
			work.callback = nil
			f.plan.Bodies = nil
		})
		for _, tc := range []struct {
			name, body string
			allowed    bool
		}{
			{"approved", body, true},
			{"changed value", `{"location":"east","properties":{}}`, false},
			{"extra value", `{"location":"west","properties":{},"tags":{"extra":"value"}}`, false},
			{"missing body", "", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := authorityRequest()
				req.Body = http.NoBody
				if tc.body != "" {
					req = req.WithContext(ctx)
					req.Body = io.NopCloser(strings.NewReader(tc.body))
				}
				err := a.CheckCallback(ctx, held, req)
				if tc.allowed {
					require.NoError(t, err)
				} else {
					requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
					require.ErrorIs(t, err, ErrUnplannedBody)
				}
			})
		}
	})
	t.Run("empty expansion", func(t *testing.T) {
		routes := f.plan.Requests
		f.plan.Requests = nil
		_, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
		f.plan.Requests = routes
	})
	t.Run("recipe artifact is not a resolved registration", func(t *testing.T) {
		f.plan.Bounds.Recipe = &model.RecipeReference{Reference: "registry/recipe@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
		_, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
		f.plan.Bounds.Recipe = nil
	})
	for _, unavailable := range []struct {
		name string
		slot *error
	}{{"source unavailable", &source.err}, {"expansion unavailable", &f.workErr}, {"mapping unavailable", &policyErr}} {
		t.Run(unavailable.name, func(t *testing.T) {
			*unavailable.slot = errors.New(unavailable.name)
			defer func() { *unavailable.slot = nil }()
			_, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
			requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
			if unavailable.slot == &policyErr {
				requireAuthorityCode(t, a.CheckCallback(ctx, anchor, authorityRequest()), v1.CodeAuthorizationUnavailable)
			}
		})
	}
	// Runs last: the deletion marker revokes the source's records.
	t.Run("deletion fence reports SourceDeleting", func(t *testing.T) {
		current, err = compilePolicy(sourceOptions.NamespaceMappings)
		require.NoError(t, err)
		seedC3MappingPublication(t, a, f.store, sourceOptions.NamespaceMappings, NamespacePolicySnapshot{Policy: current, PolicyGeneration: 7})
		_, err = a.IssueSource(ctx, authorityRequest(), source.prov.Source)
		require.NoError(t, err, "the fence admits a source with no deletion marker")
		_, err = a.deletions.BeginSourceDeletion(ctx, source.prov)
		require.NoError(t, err)
		_, err = a.IssueSource(ctx, authorityRequest(), source.prov.Source)
		requireAuthorityCode(t, err, v1.CodeSourceDeleting)
		require.ErrorIs(t, err, ErrSourceDeleting)
	})
}

func TestControllerAuthorityRequiresVerifiedController(t *testing.T) {
	verified := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
	prov := sourceProvenance()
	prov.Namespace.Name = "invalid namespace"
	for _, ctx := range []context.Context{t.Context(), verified, context.WithValue(verified, controllerSourceKey{}, prov)} {
		_, ok := (controllerIdentities{component: adapterControllerComponent}).Initiator(ctx)
		require.False(t, ok)
	}
	_, err := (namespaceSubjects{}).Resolve(t.Context(), api.Principal{})
	require.Error(t, err)
	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		t.Run(string(mode), func(t *testing.T) {
			f, _ := newAuthorityFixture(t)
			source := &controllerSourceFixture{prov: sourceProvenance()}
			a, _ := newControllerAdapter(t, f, source, func(context.Context) (NamespacePolicySnapshot, error) {
				return NamespacePolicySnapshot{Policy: &authz.NamespacePolicy{}, PolicyGeneration: 1}, nil
			}, authz.Options{})
			a.authority.options.ComponentMode = mode
			for _, ctx := range []context.Context{
				t.Context(),
				authz.WithIdentity(t.Context(), authz.Identity{Component: "applications-rp", Namespace: "radius-system"}),
				authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "other"}),
			} {
				record, err := a.IssueSource(ctx, authorityRequest(), source.prov.Source)
				require.Nil(t, record)
				for _, failure := range []error{err, a.CheckCallback(ctx, CallbackAnchor{}, authorityRequest())} {
					if mode != authz.ModeEnforce {
						require.ErrorIs(t, failure, ErrEnforcementDisabled)
					} else {
						requireAuthorityCode(t, failure, v1.CodeInvalidAuthenticationInfo)
					}
				}
			}
			if mode != authz.ModeEnforce {
				verified := authz.WithIdentity(t.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
				source.prov.Source.Namespace = "radius-system"
				source.config = &sdkclients.ProviderConfig{
					Deployments: &sdkclients.Deployments{Value: sdkclients.Value{Scope: authorityScope}},
					AWS:         &sdkclients.AWS{Value: sdkclients.Value{Scope: "/planes/aws/aws/accounts/123456789012/regions/us-west-2"}},
				}
				record, err := a.IssueSource(verified, authorityRequest(), source.prov.Source)
				require.Nil(t, record)
				require.ErrorIs(t, err, ErrEnforcementDisabled)
				require.Zero(t, source.loads, "compatibility modes do not acquire enforcement inputs")
			}
		})
	}
}

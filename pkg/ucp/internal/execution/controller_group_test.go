/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
)

func TestControllerGroupsEnsure(t *testing.T) {
	f, _ := newAuthorityFixture(t)
	groups := controllerGroups{db: f.store.db}

	require.NoError(t, groups.Ensure(t.Context(), authorityScope, allowGroup))
	obj, err := f.store.db.Get(t.Context(), authorityScope)
	require.NoError(t, err)
	var group datamodel.ResourceGroup
	require.NoError(t, obj.As(&group))
	// UCP's resource group PUT stores the same ID, name, type and location.
	require.Equal(t, authorityScope, group.ID)
	require.Equal(t, "dev", group.Name)
	require.Equal(t, datamodel.ResourceGroupResourceType, group.Type)
	require.Equal(t, v1.LocationGlobal, group.Location)
	require.Equal(t, v1.ProvisioningStateSucceeded, group.ProvisioningState())

	t.Run("existing group is kept", func(t *testing.T) {
		group.Tags = map[string]string{"owner": "admin"}
		require.NoError(t, f.store.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: authorityScope}, Data: &group}))
		require.NoError(t, groups.Ensure(t.Context(), authorityScope, allowGroup))
		obj, err := f.store.db.Get(t.Context(), authorityScope)
		require.NoError(t, err)
		var kept datamodel.ResourceGroup
		require.NoError(t, obj.As(&kept))
		require.Equal(t, "admin", kept.Tags["owner"])
	})

	t.Run("an unreadable store creates nothing", func(t *testing.T) {
		const broken = "/planes/radius/local/resourceGroups/broken"
		unreadable := controllerGroups{db: &sourceFaultDB{Client: f.store.db, get: broken, getErr: errors.New("down")}}
		require.ErrorContains(t, unreadable.Ensure(t.Context(), broken, allowGroup), "down")
		_, err := f.store.db.Get(t.Context(), broken)
		require.ErrorIs(t, err, &database.ErrNotFound{})
	})

	t.Run("a lost create race still requires the group", func(t *testing.T) {
		raced := controllerGroups{db: concurrentSave{f.store.db}}
		require.ErrorIs(t, raced.Ensure(t.Context(), "/planes/radius/local/resourceGroups/raced", allowGroup), &database.ErrNotFound{})
	})

	for _, scope := range []string{
		"", "/planes/radius/local", authorityTarget, "/planes/aws/aws/resourceGroups/dev",
		"/planes/radius/local/resourceGroups/dev/resourceGroups/nested", "/planes/radius/local/subscriptions/dev",
	} {
		t.Run("rejects "+scope, func(t *testing.T) {
			require.Error(t, groups.Ensure(t.Context(), scope, allowGroup))
		})
	}
}

// groupPolicy allows every planned check but denies, or fails, the resource
// group write that only group creation needs.
type groupPolicy struct {
	inner PolicyEvaluator
	deny  bool
	err   error
	group int
}

func (p *groupPolicy) EvaluateChecks(resolve func() (authorization.Identity, error), checks []authorization.Check) (authorization.CheckEvaluation, error) {
	group := slices.ContainsFunc(checks, func(c authorization.Check) bool {
		return c.Permission == "System.Resources/resourceGroups/write"
	})
	if !group {
		return p.inner.EvaluateChecks(resolve, checks)
	}
	p.group++
	if p.err != nil {
		return authorization.CheckEvaluation{Generation: -1}, p.err
	}
	result, err := p.inner.EvaluateChecks(resolve, checks)
	for i := range result.Decisions {
		result.Decisions[i].Allowed = !p.deny
	}
	return result, err
}

func allowGroup(context.Context, string) error { return nil }

// concurrentSave loses every create race.
type concurrentSave struct{ database.Client }

func (concurrentSave) Save(context.Context, *database.Object, ...database.SaveOptions) error {
	return &database.ErrConcurrency{}
}

// recordingGroups records each ensure and how many records existed then.
type recordingGroups struct {
	store   *Store
	err     error
	scopes  []string
	records []int
}

func (g *recordingGroups) Ensure(ctx context.Context, scope string, authorize func(context.Context, string) error) error {
	g.scopes = append(g.scopes, scope)
	records := 0
	if err := g.store.each(ctx, model.RecordType, func(database.Object) error { records++; return nil }); err != nil {
		return err
	}
	g.records = append(g.records, records)
	if g.err != nil {
		return g.err
	}
	return controllerGroups{db: g.store.db}.Ensure(ctx, scope, authorize)
}

func (g *recordingGroups) Preview(ctx context.Context, scope string, authorize func(context.Context, string) error) error {
	if g.err != nil {
		return g.err
	}
	return controllerGroups{db: g.store.db}.Preview(ctx, scope, authorize)
}

// groupAuthority is a controller authority whose namespace mapping is
// published through C3's mapping state, with a recording group ensurer.
type groupAuthority struct {
	f        *authorityFixture
	a        *ControllerAuthority
	work     *controllerWorkFixture
	groups   *recordingGroups
	mappings authz.NamespaceMappings
	sources  *controllerSourceFixture
	body     []byte
}

func newGroupAuthority(t *testing.T, mapped string) *groupAuthority {
	t.Helper()
	h := newC3RevisionHost(t)
	f, source, a := h.fixture, h.source, h.authority
	mappings := authz.NamespaceMappings{
		source.prov.Namespace.Name: {Revision: 1, ResourceGroups: []string{mapped}, Environments: []string{f.bounds.Environment}},
	}
	policy, err := authz.NewNamespacePolicy(mappings)
	require.NoError(t, err)
	_, err = f.store.AdvancePolicyGeneration(t.Context(), 1)
	require.NoError(t, err)
	h.snapshot = NamespacePolicySnapshot{Policy: policy, PolicyGeneration: 1}
	work := &controllerWorkFixture{authorityFixture: f, source: source.prov}
	a.authority.options.Work = work
	seedC3MappingPublication(t, a, f.store, mappings, h.snapshot)
	groups := &recordingGroups{store: f.store}
	a.groups = groups

	inputs, err := source.LoadDeploymentInputs(t.Context(), source.prov)
	require.NoError(t, err)
	body, err := json.Marshal(inputs.Deployment)
	require.NoError(t, err)
	return &groupAuthority{f: f, a: a, work: work, groups: groups, mappings: mappings, sources: source, body: body}
}

func (g *groupAuthority) issue(req *http.Request) (*model.Record, error) {
	ctx := authz.WithIdentity(req.Context(), authz.Identity{Component: "controller", Namespace: "radius-system"})
	return g.a.IssueSource(ctx, req.WithContext(ctx), g.sources.prov.Source)
}

// Issuance creates the source's resource group only after the namespace
// mapping admits it, and before the record is written.
func TestControllerAuthorityEnsuresMappedGroup(t *testing.T) {
	const other = "/planes/radius/local/resourceGroups/other"
	for _, tc := range []struct {
		name     string
		mapped   string
		groupErr error
		// policy denies group creation, or fails, while allowing the plan.
		policy   groupPolicy
		existing bool
		request  func(t *testing.T, body []byte) *http.Request
		code     string
		ensured  bool
	}{
		{name: "mapped group", mapped: authorityScope, ensured: true},
		{name: "group creation denied", mapped: authorityScope, policy: groupPolicy{deny: true}, code: v1.CodeAuthorizationFailed, ensured: true},
		{name: "group creation policy unavailable", mapped: authorityScope, policy: groupPolicy{err: errors.New("stale")}, code: v1.CodeAuthorizationUnavailable, ensured: true},
		{name: "existing group needs no create permission", mapped: authorityScope, policy: groupPolicy{deny: true}, existing: true, ensured: true},
		{name: "unmapped group", mapped: other, code: v1.CodeAuthorizationFailed},
		{name: "group failure", mapped: authorityScope, groupErr: errors.New("database unavailable"), code: v1.CodeAuthorizationUnavailable, ensured: true},
		{name: "not the source's deployment", mapped: authorityScope, request: func(t *testing.T, body []byte) *http.Request {
			return deploymentRequest(t.Context(), deploymentTarget, `{"properties":{"mode":"Complete"}}`)
		}},
		{name: "another scope's deployment", mapped: authorityScope, request: func(t *testing.T, body []byte) *http.Request {
			return deploymentRequest(t.Context(), other+"/providers/Microsoft.Resources/deployments/app", string(body))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGroupAuthority(t, tc.mapped)
			f, groups := g.f, g.groups
			groups.err = tc.groupErr
			tc.policy.inner = f
			g.a.authority.options.Policy = &tc.policy
			if tc.existing {
				require.NoError(t, controllerGroups{db: f.store.db}.Ensure(t.Context(), authorityScope, allowGroup))
			}
			req := deploymentRequest(t.Context(), deploymentTarget, string(g.body))
			if tc.request != nil {
				req = tc.request(t, g.body)
			}
			record, err := g.issue(req)

			_, getErr := f.store.db.Get(t.Context(), authorityScope)
			if tc.ensured {
				require.Equal(t, []string{authorityScope}, groups.scopes, "the group is ensured once, for the mapped scope")
				require.Equal(t, []int{0}, groups.records, "the group is ensured before any record is written")
			} else {
				require.Empty(t, groups.scopes)
				require.ErrorIs(t, getErr, &database.ErrNotFound{})
			}
			if tc.code == "" && tc.request == nil {
				require.NoError(t, err)
				require.NotNil(t, record)
				require.NoError(t, getErr)
				if tc.existing {
					require.Zero(t, tc.policy.group, "an existing group needs no create permission")
				}
				return
			}
			require.Nil(t, record)
			require.Error(t, err)
			if tc.policy.group > 0 {
				require.ErrorIs(t, getErr, &database.ErrNotFound{}, "a refused group is not created")
			}
			if tc.code != "" {
				requireAuthorityCode(t, err, tc.code)
			} else {
				require.True(t, strings.Contains(err.Error(), "deployment"), err.Error())
			}
			require.Empty(t, activeRecords(t, f.store), "no record is left behind")
		})
	}
	t.Run("group create check needs a routable group and the controller", func(t *testing.T) {
		g := newGroupAuthority(t, authorityScope)
		requireAuthorityCode(t, g.a.authorizeGroupCreate(controllerCtx(t.Context()), "/not-a-resource"), v1.CodeGrantScopeExceeded)
		requireAuthorityCode(t, g.a.authorizeGroupCreate(t.Context(), authorityScope), v1.CodeInvalidAuthenticationInfo)
	})
}

// A preview makes issuance's group-create check for a missing group without
// creating it, and covers nothing when that check fails.
func TestControllerAuthorityPreviewChecksGroupCreate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   groupPolicy
		groupErr error
		existing bool
		code     string
	}{
		{name: "allowed"},
		{name: "group creation denied", policy: groupPolicy{deny: true}, code: v1.CodeAuthorizationFailed},
		{name: "group creation policy unavailable", policy: groupPolicy{err: errors.New("stale")}, code: v1.CodeAuthorizationUnavailable},
		{name: "group read fails", groupErr: errors.New("database unavailable"), code: v1.CodeAuthorizationUnavailable},
		{name: "existing group needs no create permission", policy: groupPolicy{deny: true}, existing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGroupAuthority(t, authorityScope)
			g.groups.err = tc.groupErr
			tc.policy.inner = g.f
			g.a.authority.options.Policy = &tc.policy
			g.a.coverage = NewPreviewCoverage(nil)
			if tc.existing {
				require.NoError(t, controllerGroups{db: g.f.store.db}.Ensure(t.Context(), authorityScope, allowGroup))
			}
			ctx := controllerCtx(t.Context())
			req := deploymentRequest(ctx, deploymentTarget, string(g.body))
			policy, err := authz.NewNamespacePolicy(g.mappings)
			require.NoError(t, err)
			err = g.a.PreviewSource(ctx, req, g.sources.prov.Source, policy)

			_, getErr := g.f.store.db.Get(t.Context(), authorityScope)
			require.Equal(t, tc.existing, getErr == nil, "a preview never creates the group")
			if tc.code == "" {
				require.NoError(t, err)
				require.Len(t, g.a.coverage.entries, 1)
				require.Equal(t, !tc.existing && tc.groupErr == nil, tc.policy.group > 0, "only a missing group needs create permission")
				return
			}
			requireAuthorityCode(t, err, tc.code)
			require.Empty(t, g.a.coverage.entries, "a failed preview covers nothing")
		})
	}
}

// A replica whose published mapping no longer matches C3's persisted state,
// before or during issuance, neither issues a record nor creates a group.
func TestControllerAuthorityGroupRequiresPublishedMapping(t *testing.T) {
	for _, state := range []string{"stale", "conflicting", "missing"} {
		for _, when := range []string{"before issuance", "during planning", "during admission"} {
			t.Run(state+" "+when, func(t *testing.T) {
				g := newGroupAuthority(t, authorityScope)
				namespace := sourceProvenance().Namespace.Name
				replace := func() {
					stored := authz.NamespaceMappings{}
					item := g.mappings[namespace]
					switch state {
					case "stale":
						item.Revision = 2
						stored[namespace] = item
					case "conflicting":
						item.ResourceGroups = []string{authorityScope, otherGroup}
						stored[namespace] = item
					}
					current, etag, err := g.f.store.ReadControllerMappingState(t.Context())
					require.NoError(t, err)
					current.Namespaces = mappingDigests(stored)
					require.NoError(t, g.f.store.CompareAndSwapControllerMappingState(t.Context(), etag, current))
				}
				switch when {
				case "before issuance":
					replace()
				case "during planning":
					g.work.onExpand = replace
				default:
					// Another replica narrows the mapping during admission's
					// live source reads, just before the group would be ensured.
					admission := g.sources.loads + 2
					g.sources.onLoad = func(n int) {
						if n == admission {
							replace()
						}
					}
				}

				record, err := g.issue(deploymentRequest(t.Context(), deploymentTarget, string(g.body)))
				require.Nil(t, record)
				requireAuthorityCode(t, err, v1.CodeAuthorizationUnavailable)
				require.Empty(t, g.groups.scopes, "no group is ensured without a matching published mapping")
				_, getErr := g.f.store.db.Get(t.Context(), authorityScope)
				require.ErrorIs(t, getErr, &database.ErrNotFound{})
				records := 0
				require.NoError(t, g.f.store.each(t.Context(), model.RecordType, func(database.Object) error { records++; return nil }))
				require.Zero(t, records, "no record is written")
			})
		}
	}
}

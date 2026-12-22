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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
)

const (
	recordC    = "00000000-0000-0000-0000-00000000000c"
	readAction = "Applications.Core/containers/read"
	otherPath  = "/planes/radius/local/resourceGroups/rg/providers/Applications.Core/containers/backend"
)

func rootApproval() Approval {
	wait := time.Hour
	return Approval{
		Subject: "principal:v1:alice", Submitter: "bicep-de.radius-system.svc",
		Application: "/app", Environment: "/env", TemplateDigest: "sha256:template", ExpansionDigest: "sha256:expansion",
		PropertyReferences: []PropertyReference{{Source: testPath, Path: "properties.environment", Target: "/env"}},
		Recipe:             &RecipeReference{Reference: approvedRecipe},
		Actions:            []string{writeAction, readAction},
		Targets:            []string{testPath, otherPath},
		Bounds:             []ActionTarget{{Action: writeAction, Target: testPath}, {Action: readAction, Target: otherPath}},
		Routes:             []ActionTarget{{Action: writeAction, Target: testPath}},
		QueueWaitLimit:     &wait,
	}
}

// narrowed returns a child of parent approved only for writes to testPath.
func narrowed(parent string, a Approval) Approval {
	a.ParentRecordID = parent
	a.Actions = []string{writeAction}
	a.Targets = []string{testPath}
	a.Bounds = []ActionTarget{{Action: writeAction, Target: testPath}}
	a.Routes = a.Bounds
	return a
}

func TestValidateNarrowing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	parent := &Record{ID: recordB, Approval: rootApproval(), Status: RecordActive, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	require.NoError(t, ValidateNarrowing(parent, narrowed(recordB, rootApproval()), parent.ExpiresAt))
	require.NoError(t, ValidateNarrowing(parent, narrowed(recordB, rootApproval()), now.Add(time.Minute)))
	equal := rootApproval()
	equal.ParentRecordID = recordB
	require.NoError(t, ValidateNarrowing(parent, equal, parent.ExpiresAt), "an equal grant does not widen")
	routed := &Record{ID: recordB, Approval: rootApproval(), Status: RecordActive, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	routed.Approval.Routes = []ActionTarget{{Action: writeAction, Target: testPath}}
	routedChild := narrowed(recordB, rootApproval())
	routedChild.Routes = []ActionTarget{{Action: writeAction, Target: testPath}}
	require.NoError(t, ValidateNarrowing(routed, routedChild, routed.ExpiresAt), "a child may keep its parent's routes")

	for name, change := range map[string]func(*Approval){
		"no parent":    func(a *Approval) { a.ParentRecordID = "" },
		"other parent": func(a *Approval) { a.ParentRecordID = recordC },
		"subject":      func(a *Approval) { a.Subject = "principal:v1:bob" },
		"submitter":    func(a *Approval) { a.Submitter = "other.radius-system.svc" },
		"application":  func(a *Approval) { a.Application = "/app2" },
		"environment":  func(a *Approval) { a.Environment = "/env2" },
		"template":     func(a *Approval) { a.TemplateDigest = "sha256:other" },
		"expansion":    func(a *Approval) { a.ExpansionDigest = "sha256:other" },
		"no expansion": func(a *Approval) { a.ExpansionDigest = "" },
		"property reference": func(a *Approval) {
			a.PropertyReferences = []PropertyReference{{Source: testPath, Path: "properties.environment", Target: "/env2"}}
		},
		"no property references":     func(a *Approval) { a.PropertyReferences = nil },
		"recipe":                     func(a *Approval) { a.Recipe = &RecipeReference{Reference: approvedRecipe + "2"} },
		"no recipe":                  func(a *Approval) { a.Recipe = nil },
		"kubernetes namespaces":      func(a *Approval) { a.KubernetesNamespaces = []string{"dev"} },
		"planned azure environments": func(a *Approval) { a.PlannedAzureEnvironments = []string{"/env2"} },
		"no bounds":                  func(a *Approval) { a.Bounds = nil },
		"widened bound":              func(a *Approval) { a.Bounds = append(a.Bounds, ActionTarget{Action: readAction, Target: testPath}) },
		"widened route":              func(a *Approval) { a.Routes = append(a.Routes, ActionTarget{Action: readAction, Target: testPath}) },
		"cross product bound":        func(a *Approval) { a.Bounds[0] = ActionTarget{Action: writeAction, Target: otherPath} },
		"extra action":               func(a *Approval) { a.Actions = append(a.Actions, readAction) },
		"extra target":               func(a *Approval) { a.Targets = append(a.Targets, otherPath) },
		"duplicate action":           func(a *Approval) { a.Actions = append(a.Actions, writeAction) },
		"missing action":             func(a *Approval) { a.Actions = nil },
		"case-changed target": func(a *Approval) {
			a.Bounds[0].Target = "/PLANES" + testPath[7:]
			a.Targets = []string{a.Bounds[0].Target}
		},
		"bodies": func(a *Approval) {
			a.Bodies = []ApprovedBody{{Method: "PUT", Target: testPath, Digest: "sha256:" + strings.Repeat("d", 64)}}
		},
		"root input":         func(a *Approval) { a.RootInputHash = InputHashPrefix + strings.Repeat("a", 64) },
		"no queue limit":     func(a *Approval) { a.QueueWaitLimit = nil },
		"longer queue limit": func(a *Approval) { d := 2 * time.Hour; a.QueueWaitLimit = &d },
	} {
		child := narrowed(recordB, rootApproval())
		change(&child)
		require.ErrorIs(t, ValidateNarrowing(parent, child, parent.ExpiresAt), &database.ErrInvalid{}, name)
	}
	child := narrowed(recordB, rootApproval())
	require.ErrorIs(t, ValidateNarrowing(parent, child, parent.ExpiresAt.Add(time.Nanosecond)), &database.ErrInvalid{}, "outlives parent")
	require.ErrorIs(t, ValidateNarrowing(parent, child, time.Time{}), &database.ErrInvalid{}, "no expiry")
	require.ErrorIs(t, ValidateNarrowing(nil, child, parent.ExpiresAt), &database.ErrInvalid{}, "nil parent")
	unrouted := *parent
	unrouted.Approval.Routes = nil
	require.ErrorIs(t, ValidateNarrowing(&unrouted, child, parent.ExpiresAt), &database.ErrInvalid{}, "a child cannot route a parent bound that is not a parent route")
	unbounded := *parent
	unbounded.Approval.Bounds = nil
	require.ErrorIs(t, ValidateNarrowing(&unbounded, child, parent.ExpiresAt), &database.ErrInvalid{}, "legacy parent without pairs")
	shorter := narrowed(recordB, rootApproval())
	d := time.Minute
	shorter.QueueWaitLimit = &d
	require.NoError(t, ValidateNarrowing(parent, shorter, parent.ExpiresAt))
	noLimit := *parent
	noLimit.Approval.QueueWaitLimit = nil
	require.NoError(t, ValidateNarrowing(&noLimit, shorter, parent.ExpiresAt), "a child may add a limit")
}

// A nested deployment record keeps its own pinned digests and a subset of
// its parent's property references, but only for a planned deployment write.
func TestValidateNarrowingNestedDeployment(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	const deployment = "/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/child"
	pinned := "sha256:" + strings.Repeat("a", 64)
	parent := &Record{ID: recordB, Approval: rootApproval(), Status: RecordActive, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	parent.Approval.Routes = []ActionTarget{{Action: writeAction, Target: testPath}, {Action: NestedDeploymentAction, Target: deployment}}
	valid := func() Approval {
		a := narrowed(recordB, rootApproval())
		a.NestedDeployment = "/PLANES" + deployment[7:]
		a.TemplateDigest, a.ExpansionDigest, a.PropertyReferences = pinned, pinned, nil
		return a
	}
	require.NoError(t, ValidateNarrowing(parent, valid(), parent.ExpiresAt))

	for name, change := range map[string]func(*Approval){
		"unplanned deployment": func(a *Approval) { a.NestedDeployment = deployment + "2" },
		"unpinned template":    func(a *Approval) { a.TemplateDigest = "sha256:other" },
		"no expansion":         func(a *Approval) { a.ExpansionDigest = "" },
		"application":          func(a *Approval) { a.Application = "/app2" },
		"recipe":               func(a *Approval) { a.Recipe = nil },
		"widened bound":        func(a *Approval) { a.Bounds = append(a.Bounds, ActionTarget{Action: readAction, Target: testPath}) },
		"foreign reference": func(a *Approval) {
			a.PropertyReferences = []PropertyReference{{Source: testPath, Path: "properties.environment", Target: "/env2"}}
		},
		"foreign body": func(a *Approval) {
			a.Bodies = []ApprovedBody{{Method: "PUT", Target: testPath, Digest: pinned}}
		},
	} {
		child := valid()
		change(&child)
		require.ErrorIs(t, ValidateNarrowing(parent, child, parent.ExpiresAt), &database.ErrInvalid{}, name)
	}
	withBodies := *parent
	body := ApprovedBody{Method: "PUT", Target: testPath, Digest: pinned}
	withBodies.Approval.Bodies = []ApprovedBody{body, {Method: "PUT", Target: otherPath, Digest: pinned}}
	child := valid()
	child.Bodies = []ApprovedBody{body}
	require.NoError(t, ValidateNarrowing(&withBodies, child, parent.ExpiresAt), "a nested deployment may pin a subset of its parent's bodies")
	secured := withBodies
	secured.Approval.Bodies = []ApprovedBody{{Method: "PUT", Target: testPath, Digest: pinned, SecurePaths: []string{"/properties/password"}}}
	child.Bodies = []ApprovedBody{{Method: "PUT", Target: testPath, Digest: pinned, SecurePaths: []string{"/properties/password"}}}
	require.NoError(t, ValidateNarrowing(&secured, child, parent.ExpiresAt), "secure paths are part of a parent body")
	for name, paths := range map[string][]string{"none": nil, "other": {"/properties/image"}, "extra": {"/properties/image", "/properties/password"}} {
		child.Bodies = []ApprovedBody{{Method: "PUT", Target: testPath, Digest: pinned, SecurePaths: paths}}
		require.ErrorIs(t, ValidateNarrowing(&secured, child, parent.ExpiresAt), &database.ErrInvalid{}, "%s secure paths", name)
	}
	child.Bodies = []ApprovedBody{body}
	unrouted := *parent
	unrouted.Approval.Routes = parent.Approval.Routes[:1]
	require.ErrorIs(t, ValidateNarrowing(&unrouted, valid(), parent.ExpiresAt), &database.ErrInvalid{}, "deployment write not a route")
}

func TestValidateNarrowingNestedDeploymentCanonicalIdentity(t *testing.T) {
	t.Parallel()
	const prefix = "/planes/radius/local/resourceGroups/rg/providers/Microsoft.Resources/deployments/"
	for _, tt := range []struct {
		name    string
		planned string
		child   string
		same    bool
	}{
		{name: "ASCII case", planned: "SERVICE", child: "service", same: true},
		{name: "long s child", planned: "service", child: "\u017fervice"},
		{name: "long s parent", planned: "\u017fervice", child: "service"},
		{name: "Kelvin sign child", planned: "kelvin", child: "\u212aelvin", same: true},
		{name: "Kelvin sign parent", planned: "\u212aelvin", child: "kelvin", same: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			planned, childID := prefix+tt.planned, prefix+tt.child
			_, err := resources.ParseResource(planned)
			require.NoError(t, err)
			_, err = resources.ParseResource(childID)
			require.NoError(t, err)
			within, err := authorization.ScopeContains(planned, childID)
			require.NoError(t, err)
			require.Equal(t, tt.same, within, "use the authorization canonical identity")
			require.Equal(t, tt.same, strings.ToLower(planned) == strings.ToLower(childID)) //nolint:staticcheck // SA6005: compare canonical ToLower keys, not Unicode folding.

			pinned := "sha256:" + strings.Repeat("a", 64)
			parent := &Record{ID: recordB, Approval: rootApproval(), ExpiresAt: time.Date(2026, 11, 10, 1, 0, 0, 0, time.UTC)}
			parent.Approval.TemplateDigest, parent.Approval.ExpansionDigest = pinned, pinned
			route := ActionTarget{Action: NestedDeploymentAction, Target: planned}
			parent.Approval.Actions = append(parent.Approval.Actions, route.Action)
			parent.Approval.Targets = append(parent.Approval.Targets, route.Target)
			parent.Approval.Bounds = append(parent.Approval.Bounds, route)
			parent.Approval.Routes = []ActionTarget{route}
			child := narrowed(recordB, parent.Approval)
			child.Routes = nil
			child.NestedDeployment = childID

			err = ValidateNarrowing(parent, child, parent.ExpiresAt)
			if tt.same {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, &database.ErrInvalid{}, "a different canonical deployment must not inherit approval")
			}
		})
	}
}

// chainFixture stores recordC <- recordB <- recordA, each narrowing its parent.
func chainFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	root := rootApproval()
	f.saveRecord(t, Record{ID: recordC, Approval: root, Status: RecordActive, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour)})
	middle := root
	middle.ParentRecordID = recordC
	f.saveRecord(t, Record{ID: recordB, Approval: middle, Status: RecordActive, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour)})
	f.saveRecord(t, Record{ID: recordA, Approval: narrowed(recordB, root), Status: RecordActive, CreatedAt: f.now, ExpiresAt: f.now.Add(30 * time.Minute)})
	f.restampOrigins(t, recordA, operation1, operation2, operation4)
	return f
}

// restampOrigins gives operations the origin UCP derives from their record
// after a fixture replaced the record's approval.
func (f *fixture) restampOrigins(t *testing.T, recordID string, ids ...string) {
	t.Helper()
	origin := OriginFor(f.record(t, recordID).Approval)
	for _, id := range ids {
		key, err := OperationKey(id)
		require.NoError(t, err)
		obj, err := f.db.Get(t.Context(), key)
		require.NoError(t, err)
		var op Operation
		require.NoError(t, obj.As(&op))
		op.Origin = origin
		f.save(t, op)
	}
}

func (f *fixture) record(t *testing.T, id string) *Record {
	t.Helper()
	r, _, err := NewReader(f.db).GetRecord(t.Context(), id)
	require.NoError(t, err)
	return r
}

func (f *fixture) end(t *testing.T, id string, status RecordStatus) {
	t.Helper()
	r := f.record(t, id)
	ended := f.now
	r.Status, r.EndedAt = status, &ended
	f.saveRecord(t, *r)
}

type failParentReader struct {
	Reader
	fail string
	err  error
}

func (r failParentReader) GetRecord(ctx context.Context, id string) (*Record, string, error) {
	if id == r.fail {
		return nil, "", r.err
	}
	return r.Reader.GetRecord(ctx, id)
}

func TestCheckAncestors(t *testing.T) {
	t.Parallel()
	f := chainFixture(t)
	reader := NewReader(f.db)
	depth, err := CheckAncestors(t.Context(), reader, f.record(t, recordA), f.now)
	require.NoError(t, err)
	require.Equal(t, 2, depth)
	depth, err = CheckAncestors(t.Context(), reader, f.record(t, recordC), f.now)
	require.NoError(t, err)
	require.Zero(t, depth)
	_, err = CheckAncestors(t.Context(), reader, nil, f.now)
	require.ErrorIs(t, err, &database.ErrInvalid{})

	for _, status := range []RecordStatus{RecordClosed, RecordRevoked, RecordExpired} {
		t.Run("grandparent "+string(status), func(t *testing.T) {
			f := chainFixture(t)
			f.end(t, recordC, status)
			_, err := CheckAncestors(t.Context(), NewReader(f.db), f.record(t, recordA), f.now)
			require.ErrorIs(t, err, ErrParentNotActive)
			inactive, ok := errors.AsType[*ParentNotActiveError](err)
			require.True(t, ok)
			require.Equal(t, recordC, inactive.ParentRecordID)
			require.Equal(t, status, inactive.Status)
			require.Equal(t, v1.CodeExecutionRecordNotActive, AncestorDenialCode(err))
		})
	}
	t.Run("ancestor past expiry but not materialized", func(t *testing.T) {
		f := chainFixture(t)
		_, err := CheckAncestors(t.Context(), NewReader(f.db), f.record(t, recordA), f.now.Add(time.Hour))
		require.ErrorIs(t, err, ErrParentNotActive)
		inactive, _ := errors.AsType[*ParentNotActiveError](err)
		require.Equal(t, RecordActive, inactive.Status)
	})
	t.Run("missing ancestor", func(t *testing.T) {
		f := chainFixture(t)
		key, err := RecordKey(recordC)
		require.NoError(t, err)
		require.NoError(t, f.db.Delete(t.Context(), key))
		_, err = CheckAncestors(t.Context(), NewReader(f.db), f.record(t, recordA), f.now)
		require.ErrorIs(t, err, ErrParentNotActive)
		require.ErrorIs(t, err, &database.ErrNotFound{})
		inactive, _ := errors.AsType[*ParentNotActiveError](err)
		require.Empty(t, inactive.Status)
	})
	t.Run("ancestor read failure fails closed", func(t *testing.T) {
		f := chainFixture(t)
		backend := errors.New("backend down")
		_, err := CheckAncestors(t.Context(), failParentReader{NewReader(f.db), recordC, backend}, f.record(t, recordA), f.now)
		require.ErrorIs(t, err, backend)
		require.NotErrorIs(t, err, ErrParentNotActive)
		require.Equal(t, v1.CodeAuthorizationUnavailable, AncestorDenialCode(err))
	})
	t.Run("invalid stored ancestor", func(t *testing.T) {
		f := chainFixture(t)
		r := f.record(t, recordC)
		r.EndedAt = &f.now
		f.saveRecord(t, *r)
		_, err := CheckAncestors(t.Context(), NewReader(f.db), f.record(t, recordA), f.now)
		require.ErrorIs(t, err, &database.ErrInvalid{})
		require.Equal(t, v1.CodeGrantScopeExceeded, AncestorDenialCode(err))
	})
	t.Run("child widens its parent", func(t *testing.T) {
		f := chainFixture(t)
		// recordB keeps only the read pair, so recordA's write pair widens it.
		r := f.record(t, recordB)
		r.Approval.Bounds = []ActionTarget{{Action: readAction, Target: otherPath}}
		r.Approval.Actions, r.Approval.Targets = []string{readAction}, []string{otherPath}
		f.saveRecord(t, *r)
		_, err := CheckAncestors(t.Context(), NewReader(f.db), f.record(t, recordA), f.now)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	})
	t.Run("child outlives its parent", func(t *testing.T) {
		f := chainFixture(t)
		r := f.record(t, recordA)
		r.ExpiresAt = f.now.Add(2 * time.Hour)
		f.saveRecord(t, *r)
		_, err := CheckAncestors(t.Context(), NewReader(f.db), r, f.now)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	})
	t.Run("cycle", func(t *testing.T) {
		f := chainFixture(t)
		r := f.record(t, recordC)
		r.Approval.ParentRecordID = recordA
		f.saveRecord(t, *r)
		_, err := CheckAncestors(t.Context(), NewReader(f.db), f.record(t, recordA), f.now)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	})
	t.Run("self parent", func(t *testing.T) {
		f := chainFixture(t)
		r := f.record(t, recordC)
		r.Approval.ParentRecordID = recordC
		_, err := CheckAncestors(t.Context(), NewReader(f.db), r, f.now)
		require.ErrorIs(t, err, &database.ErrInvalid{})
	})
}

func TestCheckAncestorsDepthBound(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := func(i int) string { return fmt.Sprintf("00000000-0000-0000-0001-%012d", i) }
	f.saveRecord(t, Record{ID: id(0), Approval: rootApproval(), Status: RecordActive, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour)})
	for i := 1; i <= MaxNestingDepth+1; i++ {
		a := rootApproval()
		a.ParentRecordID = id(i - 1)
		f.saveRecord(t, Record{ID: id(i), Approval: a, Status: RecordActive, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour)})
	}
	depth, err := CheckAncestors(t.Context(), NewReader(f.db), f.record(t, id(MaxNestingDepth)), f.now)
	require.NoError(t, err)
	require.Equal(t, MaxNestingDepth, depth)
	_, err = CheckAncestors(t.Context(), NewReader(f.db), f.record(t, id(MaxNestingDepth+1)), f.now)
	require.ErrorIs(t, err, &database.ErrInvalid{})
}

func TestVerifyNestedRecordRequiresActiveAncestors(t *testing.T) {
	t.Parallel()
	f := chainFixture(t)
	for name, verify := range f.modes(t) {
		_, err := verify(t.Context(), Envelope{RecordID: recordA, OperationID: operation1}, work(approvedBody))
		require.NoError(t, err, name)
	}
	for _, status := range []RecordStatus{RecordClosed, RecordRevoked, RecordExpired} {
		t.Run(string(status), func(t *testing.T) {
			f := chainFixture(t)
			f.end(t, recordC, status)
			for name, verify := range f.modes(t) {
				_, err := verify(t.Context(), Envelope{RecordID: recordA, OperationID: operation1}, work(approvedBody))
				requireDenied(t, err, v1.CodeExecutionRecordNotActive)
				require.ErrorIs(t, err, ErrParentNotActive, name)
			}
		})
	}
	t.Run("missing grandparent", func(t *testing.T) {
		f := chainFixture(t)
		key, err := RecordKey(recordC)
		require.NoError(t, err)
		require.NoError(t, f.db.Delete(t.Context(), key))
		for _, verify := range f.modes(t) {
			_, err := verify(t.Context(), Envelope{RecordID: recordA, OperationID: operation1}, work(approvedBody))
			requireDenied(t, err, v1.CodeExecutionRecordNotActive)
		}
	})
	t.Run("ancestor read failure", func(t *testing.T) {
		f := chainFixture(t)
		backend := errors.New("backend down")
		v, err := NewQueuedWorkVerifier(failParentReader{NewReader(f.db), recordC, backend}, f.clock, rpComponent)
		require.NoError(t, err)
		_, err = v.VerifyQueued(t.Context(), Envelope{RecordID: recordA, OperationID: operation1}, work(approvedBody))
		requireDenied(t, err, v1.CodeAuthorizationUnavailable)
		require.ErrorIs(t, err, backend)
	})
}

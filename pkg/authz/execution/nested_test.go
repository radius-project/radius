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
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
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
		"no property references": func(a *Approval) { a.PropertyReferences = nil },
		"recipe":                 func(a *Approval) { a.Recipe = &RecipeReference{Reference: approvedRecipe + "2"} },
		"no recipe":              func(a *Approval) { a.Recipe = nil },
		"no bounds":              func(a *Approval) { a.Bounds = nil },
		"widened bound":          func(a *Approval) { a.Bounds = append(a.Bounds, ActionTarget{Action: readAction, Target: testPath}) },
		"cross product bound":    func(a *Approval) { a.Bounds[0] = ActionTarget{Action: writeAction, Target: otherPath} },
		"extra action":           func(a *Approval) { a.Actions = append(a.Actions, readAction) },
		"extra target":           func(a *Approval) { a.Targets = append(a.Targets, otherPath) },
		"duplicate action":       func(a *Approval) { a.Actions = append(a.Actions, writeAction) },
		"missing action":         func(a *Approval) { a.Actions = nil },
		"case-changed target": func(a *Approval) {
			a.Bounds[0].Target = "/PLANES" + testPath[7:]
			a.Targets = []string{a.Bounds[0].Target}
		},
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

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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/stretchr/testify/require"
)

const (
	ucpComponent   = "ucp.radius-system.svc"
	rpComponent    = "applications-rp.radius-system.svc"
	otherComponent = "dynamic-rp.radius-system.svc"
	writeAction    = "Applications.Core/containers/write"
	recordA        = "00000000-0000-0000-0000-00000000000a"
	recordB        = "00000000-0000-0000-0000-00000000000b"
	operation1     = "00000000-0000-0000-0000-000000000001"
	operation2     = "00000000-0000-0000-0000-000000000002"
	operation3     = "00000000-0000-0000-0000-000000000003"
	operation4     = "00000000-0000-0000-0000-000000000004"
	approvedBody   = `{"properties":{"image":"nginx"}}`
	approvedRecipe = "ghcr.io/radius-project/recipes/redis@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	attempt1       = "00000000-0000-0000-0000-0000000000a1"
)

// holder is the attempt the fixture's running operations are leased to.
var holder = Attempt{ID: attempt1, Generation: 1, Proof: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}

// asyncID derives a distinct canonical UUID so tests never rely on equality
// between the execution operation ID and the async operation ID.
func asyncID(id string) string { return "11111111" + id[8:] }

type identity struct {
	name     string
	verified bool
}

func (i identity) VerifiedComponent(context.Context) (string, bool) { return i.name, i.verified }

type failingReader struct{ err error }

func (f failingReader) GetRecord(context.Context, string) (*Record, string, error) {
	return nil, "", f.err
}

func (f failingReader) GetOperation(context.Context, string, string) (*OperationRead, error) {
	return nil, f.err
}

type verifyFunc func(context.Context, Envelope, RoutedWork) (*OperationRead, error)

type fixture struct {
	db  database.Client
	now time.Time
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{db: inmemory.NewClient(), now: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)}
	for _, id := range []string{recordA, recordB} {
		f.saveRecord(t, Record{ID: id, Status: RecordActive, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour),
			Approval: Approval{Actions: []string{writeAction}, Targets: []string{testPath},
				Bounds: []ActionTarget{{Action: writeAction, Target: testPath}}, Routes: []ActionTarget{{Action: writeAction, Target: testPath}}}})
	}
	f.saveOperation(t, recordA, operation1, approvedBody, OperationRunning)
	f.saveOperation(t, recordA, operation2, `{"properties":{"image":"other"}}`, OperationRunning)
	f.saveOperation(t, recordB, operation3, approvedBody, OperationRunning)
	f.saveInput(t, recordA, operation4, recipeWork(&RecipeReference{Reference: approvedRecipe}).Input, OperationRunning)
	return f
}

func (f *fixture) saveRecord(t *testing.T, r Record) {
	key, err := RecordKey(r.ID)
	require.NoError(t, err)
	require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: r}))
}

func (f *fixture) saveOperation(t *testing.T, recordID, id, body string, status OperationStatus) {
	f.saveInput(t, recordID, id, testInput(body), status)
}

func (f *fixture) saveInput(t *testing.T, recordID, id string, in Input, status OperationStatus) {
	approval, err := BindInput(testPath, writeAction, rpComponent, in)
	require.NoError(t, err)
	op := Operation{ID: id, RecordID: recordID, AsyncOperationID: asyncID(id), Approval: approval, CreatedAt: f.now, Status: status}
	if status != OperationQueued {
		op.Lease = &Lease{Holder: rpComponent, AttemptID: holder.ID, Generation: holder.Generation, ExpiresAt: f.now.Add(10 * time.Minute), ProofDigest: holder.ProofDigest()}
	}
	f.save(t, op)
}

// save stores op as UCP would. These fixture records have no recipe, so an
// operation without an explicit origin gets the template origin.
func (f *fixture) save(t *testing.T, op Operation) {
	if op.Origin.Kind == "" {
		op.Origin = OperationOrigin{Kind: OriginTemplate}
	}
	key, err := OperationKey(op.ID)
	require.NoError(t, err)
	require.NoError(t, f.db.Save(t.Context(), &database.Object{Metadata: database.Metadata{ID: key}, Data: op}))
}

func (f *fixture) clock() time.Time { return f.now }

func (f *fixture) fromUCP(t *testing.T, caller identity, self string) verifyFunc {
	v, err := NewUCPRequestVerifier(NewReader(f.db), caller, f.clock, ucpComponent, self)
	require.NoError(t, err)
	return v.VerifyFromUCP
}

func (f *fixture) queued(t *testing.T, self string) verifyFunc {
	v, err := NewQueuedWorkVerifier(NewReader(f.db), f.clock, self)
	require.NoError(t, err)
	return v.VerifyQueued
}

func (f *fixture) assigned(t *testing.T, caller identity) verifyFunc {
	v, err := NewAssignedCallerVerifier(NewReader(f.db), caller, f.clock)
	require.NoError(t, err)
	return func(ctx context.Context, envelope Envelope, w RoutedWork) (*OperationRead, error) {
		return v.VerifyAssignedCaller(ctx, envelope, holder, w)
	}
}

// modes builds each receiver mode with the identity and self name that make
// the stored operations (assigned to rpComponent) acceptable.
func (f *fixture) modes(t *testing.T) map[string]verifyFunc {
	return map[string]verifyFunc{
		"from UCP":        f.fromUCP(t, identity{ucpComponent, true}, rpComponent),
		"queued":          f.queued(t, rpComponent),
		"assigned caller": f.assigned(t, identity{rpComponent, true}),
	}
}

func work(body string) RoutedWork {
	return RoutedWork{ResourceID: testPath, Action: writeAction, Input: testInput(body)}
}

func recipeWork(recipe *RecipeReference) RoutedWork {
	w := work(approvedBody)
	w.Input.Recipe = recipe
	return w
}

func requireDenied(t *testing.T, err error, code string) {
	t.Helper()
	denied, ok := errors.AsType[*authz.DeniedError](err)
	require.True(t, ok, "expected denial, got %v", err)
	require.Equal(t, code, denied.Code)
}

func (f *fixture) operation(t *testing.T, recordID, id string) Operation {
	read, err := NewReader(f.db).GetOperation(t.Context(), recordID, id)
	require.NoError(t, err)
	return *read.Operation
}

func TestVerifierConstructorsRequireExplicitConfiguration(t *testing.T) {
	t.Parallel()
	now := time.Now
	reader := NewReader(inmemory.NewClient())
	caller := identity{ucpComponent, true}

	_, err := NewUCPRequestVerifier(reader, caller, now, ucpComponent, rpComponent)
	require.NoError(t, err)
	for name, args := range map[string]struct {
		reader    Reader
		identity  ComponentIdentity
		now       func() time.Time
		ucp, self string
	}{
		"nil reader":         {nil, caller, now, ucpComponent, rpComponent},
		"nil identity":       {reader, nil, now, ucpComponent, rpComponent},
		"nil clock":          {reader, caller, nil, ucpComponent, rpComponent},
		"missing UCP":        {reader, caller, now, "", rpComponent},
		"noncanonical UCP":   {reader, caller, now, "ucp", rpComponent},
		"missing self":       {reader, caller, now, ucpComponent, ""},
		"noncanonical self":  {reader, caller, now, ucpComponent, "applications-rp"},
		"self is UCP itself": {reader, caller, now, ucpComponent, ucpComponent},
	} {
		_, err := NewUCPRequestVerifier(args.reader, args.identity, args.now, args.ucp, args.self)
		require.Error(t, err, name)
	}

	_, err = NewQueuedWorkVerifier(reader, now, rpComponent)
	require.NoError(t, err)
	for name, args := range map[string]struct {
		reader Reader
		now    func() time.Time
		self   string
	}{
		"nil reader":        {nil, now, rpComponent},
		"nil clock":         {reader, nil, rpComponent},
		"missing self":      {reader, now, ""},
		"noncanonical self": {reader, now, "applications-rp"},
	} {
		_, err := NewQueuedWorkVerifier(args.reader, args.now, args.self)
		require.Error(t, err, name)
	}

	_, err = NewAssignedCallerVerifier(reader, caller, now)
	require.NoError(t, err)
	for name, args := range map[string]struct {
		reader   Reader
		identity ComponentIdentity
		now      func() time.Time
	}{
		"nil reader":   {nil, caller, now},
		"nil identity": {reader, nil, now},
		"nil clock":    {reader, caller, nil},
	} {
		_, err := NewAssignedCallerVerifier(args.reader, args.identity, args.now)
		require.Error(t, err, name)
	}
}

func TestVerifyAcceptsApprovedInputAndRetries(t *testing.T) {
	t.Parallel()
	for mode := range newFixture(t).modes(t) {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			verify := f.modes(t)[mode]
			envelope := Envelope{RecordID: recordA, OperationID: operation1}

			read, err := verify(t.Context(), envelope, work(approvedBody))
			require.NoError(t, err)
			require.Equal(t, operation1, read.Operation.ID)

			// A retry presents the same envelope and identical approved input,
			// including an equivalent encoding with reordered keys and whitespace.
			_, err = verify(t.Context(), envelope, work(` { "properties" : { "image" : "nginx" } } `))
			require.NoError(t, err)

			// Lowercased actions match; the hash still binds exact path bytes.
			w := work(approvedBody)
			w.Action = "applications.core/containers/WRITE"
			_, err = verify(t.Context(), envelope, w)
			require.NoError(t, err)

			require.Equal(t, envelope, read.Operation.Envelope())
		})
	}

}

func TestVerifyRejectsChangedWritePreconditions(t *testing.T) {
	t.Parallel()
	input := func(etag string) Input {
		req := httptest.NewRequest(http.MethodPut, testPath+"?api-version=2023-10-01-preview", strings.NewReader(approvedBody))
		if etag != "" {
			req.Header.Set("If-Match", etag)
		}
		in, err := InputFromRequest(req, "", 1024)
		require.NoError(t, err)
		return in
	}
	f := newFixture(t)
	f.saveInput(t, recordA, operation1, input(`"e1"`), OperationQueued)
	verify := f.fromUCP(t, identity{ucpComponent, true}, rpComponent)
	envelope := Envelope{RecordID: recordA, OperationID: operation1}
	for _, etag := range []string{`"e1"`, "", `"e2"`} {
		w := work(approvedBody)
		w.Input = input(etag)
		_, err := verify(t.Context(), envelope, w)
		if etag == `"e1"` {
			require.NoError(t, err)
		} else {
			requireDenied(t, err, v1.CodeOperationInputMismatch)
		}
	}
}

func TestVerifyResourceIDUsesCanonicalCase(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	resourceID := testPath + "-sk"
	f.saveRecord(t, Record{ID: recordA, Status: RecordActive, ExpiresAt: f.now.Add(time.Hour),
		Approval: Approval{Actions: []string{writeAction}, Targets: []string{resourceID},
			Bounds: []ActionTarget{{Action: writeAction, Target: resourceID}}, Routes: []ActionTarget{{Action: writeAction, Target: resourceID}}}})
	in := testInput(approvedBody)
	in.Path = resourceID
	approval, err := BindInput(resourceID, writeAction, rpComponent, in)
	require.NoError(t, err)
	f.save(t, Operation{
		ID: operation1, RecordID: recordA, AsyncOperationID: asyncID(operation1),
		Approval: approval, CreatedAt: f.now, Status: OperationRunning,
		Lease: &Lease{Holder: rpComponent, AttemptID: holder.ID, Generation: holder.Generation, ExpiresAt: f.now.Add(10 * time.Minute), ProofDigest: holder.ProofDigest()},
	})
	envelope := Envelope{RecordID: recordA, OperationID: operation1}
	for mode, verify := range f.modes(t) {
		for name, resource := range map[string]string{
			"exact":      resourceID,
			"ASCII case": strings.ToUpper(resourceID),
			"long s":     testPath + "-\u017fk",
			"Kelvin":     testPath + "-s\u212a",
		} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				w := RoutedWork{ResourceID: resource, Action: writeAction, Input: in}
				read, err := verify(t.Context(), envelope, w)
				if name != "long s" {
					require.NoError(t, err)
					require.Equal(t, operation1, read.Operation.ID)
				} else {
					require.Nil(t, read)
					requireDenied(t, err, v1.CodeGrantScopeExceeded)
				}
			})
		}
	}
}

func TestVerifyRequiresRecordPair(t *testing.T) {
	for mode := range newFixture(t).modes(t) {
		for _, pairs := range [][]ActionTarget{
			nil,
			{{Action: writeAction, Target: testPath + "2"}},
			{{Action: "Applications.Core/containers/delete", Target: testPath}},
		} {
			f := newFixture(t)
			f.saveRecord(t, Record{ID: recordA, Status: RecordActive, ExpiresAt: f.now.Add(time.Hour),
				Approval: Approval{Actions: []string{writeAction, "Applications.Core/containers/delete"},
					Targets: []string{testPath, testPath + "2"}, Bounds: pairs, Routes: []ActionTarget{{Action: writeAction, Target: testPath}}}})
			read, err := f.modes(t)[mode](t.Context(), Envelope{RecordID: recordA, OperationID: operation1}, work(approvedBody))
			require.Nil(t, read)
			requireDenied(t, err, v1.CodeGrantScopeExceeded)
		}
	}
}

func TestVerifyRequiresExecutableRoute(t *testing.T) {
	for _, routes := range [][]ActionTarget{
		nil,
		{{Action: writeAction, Target: testPath + "2"}},
		{{Action: "Applications.Core/containers/delete", Target: testPath}},
		{{Action: writeAction, Target: testPath}},
	} {
		f := newFixture(t)
		f.saveRecord(t, Record{ID: recordA, Status: RecordActive, ExpiresAt: f.now.Add(time.Hour),
			Approval: Approval{Actions: []string{writeAction}, Targets: []string{testPath},
				Bounds: []ActionTarget{{Action: writeAction, Target: testPath}}, Routes: routes}})
		for mode, verify := range f.modes(t) {
			t.Run(mode+"/"+fmt.Sprint(routes), func(t *testing.T) {
				read, err := verify(t.Context(), Envelope{RecordID: recordA, OperationID: operation1}, work(approvedBody))
				if len(routes) == 1 && routes[0].Action == writeAction && routes[0].Target == testPath {
					require.NoError(t, err)
					require.NotNil(t, read)
				} else {
					require.Nil(t, read)
					requireDenied(t, err, v1.CodeGrantScopeExceeded)
				}
			})
		}
	}
}

func TestVerifyRejectsAlteredAndReplayedWork(t *testing.T) {
	t.Parallel()
	envelope := Envelope{RecordID: recordA, OperationID: operation1}
	cases := map[string]struct {
		envelope Envelope
		mutate   func(*RoutedWork)
		code     string
	}{
		"tampered body": {envelope, func(w *RoutedWork) {
			w.Input.Body = []byte(`{"properties":{"image":"evil"}}`)
		}, v1.CodeOperationInputMismatch},
		"duplicate keys in received body": {envelope, func(w *RoutedWork) {
			w.Input.Body = []byte(`{"properties":{"image":"nginx","image":"evil"}}`)
		}, v1.CodeOperationInputMismatch},
		"tampered api version": {envelope, func(w *RoutedWork) {
			w.Input.APIVersion = "2025-08-01-preview"
		}, v1.CodeOperationInputMismatch},
		"tampered method": {envelope, func(w *RoutedWork) {
			w.Input.Method = "PATCH"
		}, v1.CodeOperationInputMismatch},
		"added recipe reference": {envelope, func(w *RoutedWork) {
			w.Input.Recipe = &RecipeReference{Reference: approvedRecipe}
		}, v1.CodeOperationInputMismatch},
		"different resource": {envelope, func(w *RoutedWork) {
			w.ResourceID = testPath + "2"
		}, v1.CodeGrantScopeExceeded},
		"different action": {envelope, func(w *RoutedWork) {
			w.Action = "Applications.Core/containers/delete"
		}, v1.CodeGrantScopeExceeded},
		"Unicode action alias": {envelope, func(w *RoutedWork) {
			w.Action = "Applications.Core/container\u017f/write"
		}, v1.CodeGrantScopeExceeded},
		"replayed onto another operation": {Envelope{RecordID: recordA, OperationID: operation2}, nil, v1.CodeOperationInputMismatch},
		"operation under another record":  {Envelope{RecordID: recordB, OperationID: operation1}, nil, v1.CodeOperationNotAssigned},
		"unknown operation":               {Envelope{RecordID: recordA, OperationID: "00000000-0000-0000-0000-0000000000ff"}, nil, v1.CodeOperationNotAssigned},
		"malformed envelope":              {Envelope{RecordID: recordA, OperationID: "../" + operation1}, nil, v1.CodeOperationNotAssigned},
	}
	f := newFixture(t)
	for mode, verify := range f.modes(t) {
		for name, tc := range cases {
			t.Run(mode+"/"+name, func(t *testing.T) {
				w := work(approvedBody)
				if tc.mutate != nil {
					tc.mutate(&w)
				}
				_, err := verify(t.Context(), tc.envelope, w)
				requireDenied(t, err, tc.code)
			})
		}
	}
}

func TestVerifyFromUCPRequiresUCPCallerAndSelfAssignment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	envelope := Envelope{RecordID: recordA, OperationID: operation1}

	for name, caller := range map[string]identity{
		"missing context":    {"", false},
		"unverified UCP":     {ucpComponent, false},
		"noncanonical name":  {"ucp", true},
		"asserted but empty": {"", true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.fromUCP(t, caller, rpComponent)(t.Context(), envelope, work(approvedBody))
			requireDenied(t, err, v1.CodeInvalidAuthenticationInfo)
		})
	}
	for name, caller := range map[string]string{
		"assigned component calls directly": rpComponent,
		"another component":                 otherComponent,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.fromUCP(t, identity{caller, true}, rpComponent)(t.Context(), envelope, work(approvedBody))
			requireDenied(t, err, v1.CodeAuthorizationFailed)
		})
	}
	t.Run("misdirected to another provider", func(t *testing.T) {
		_, err := f.fromUCP(t, identity{ucpComponent, true}, otherComponent)(t.Context(), envelope, work(approvedBody))
		requireDenied(t, err, v1.CodeOperationNotAssigned)
	})
}

func TestVerifyQueuedBindsSelfAndRecipeWithoutCaller(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	envelope := Envelope{RecordID: recordA, OperationID: operation4}
	verify := f.queued(t, rpComponent)

	// Queued work has no caller; the context carries no identity at all.
	read, err := verify(t.Context(), envelope, recipeWork(&RecipeReference{Reference: approvedRecipe}))
	require.NoError(t, err)
	require.Equal(t, operation4, read.Operation.ID)

	for name, recipe := range map[string]*RecipeReference{
		"absent recipe":    nil,
		"empty recipe":     {},
		"different recipe": {Reference: "ghcr.io/radius-project/recipes/redis:1.1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := verify(t.Context(), envelope, recipeWork(recipe))
			requireDenied(t, err, v1.CodeOperationInputMismatch)
		})
	}
	t.Run("assigned to another component", func(t *testing.T) {
		_, err := f.queued(t, otherComponent)(t.Context(), envelope, recipeWork(&RecipeReference{Reference: approvedRecipe}))
		requireDenied(t, err, v1.CodeOperationNotAssigned)
	})
}

func TestVerifyBindsResolvedParametersAndHeaders(t *testing.T) {
	for mode := range newFixture(t).modes(t) {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			w := recipeWork(&RecipeReference{Reference: approvedRecipe})
			w.Input.RecipeParameters = []byte(`{"name":"approved","count":1}`)
			w.Input.ContentType = "application/json"
			w.Input.SystemData = `{"lastModifiedBy":"alice"}`
			f.saveInput(t, recordA, operation4, w.Input, OperationRunning)
			verify := f.modes(t)[mode]
			envelope := Envelope{RecordID: recordA, OperationID: operation4}
			_, err := verify(t.Context(), envelope, w)
			require.NoError(t, err)
			w.Input.RecipeParameters = []byte(`{"count":1,"name":"approved"}`)
			_, err = verify(t.Context(), envelope, w)
			require.NoError(t, err)
			for _, mutate := range []func(*Input){
				func(in *Input) { in.RecipeParameters = []byte(`{"name":"changed","count":1}`) },
				func(in *Input) { in.ContentType = "" },
				func(in *Input) { in.SystemData = `{"lastModifiedBy":"mallory"}` },
			} {
				altered := w
				mutate(&altered.Input)
				_, err := verify(t.Context(), envelope, altered)
				requireDenied(t, err, v1.CodeOperationInputMismatch)
			}
		})
	}
}

func TestVerifyAssignedCallerRequiresCallerEqualAssignedComponent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	envelope := Envelope{RecordID: recordA, OperationID: operation1}
	for name, caller := range map[string]identity{
		"missing context":        {"", false},
		"unverified name":        {rpComponent, false},
		"noncanonical component": {"applications-rp", true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.assigned(t, caller)(t.Context(), envelope, work(approvedBody))
			requireDenied(t, err, v1.CodeInvalidAuthenticationInfo)
		})
	}
	for name, caller := range map[string]string{
		"misdirected to another component": otherComponent,
		"UCP is not the assigned caller":   ucpComponent,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.assigned(t, identity{caller, true})(t.Context(), envelope, work(approvedBody))
			requireDenied(t, err, v1.CodeOperationNotAssigned)
		})
	}
}

func TestVerifyFailsClosedOnStoredState(t *testing.T) {
	t.Parallel()
	envelope := Envelope{RecordID: recordA, OperationID: operation1}
	ended := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	cases := map[string]struct {
		mutate func(*testing.T, *fixture)
		code   string
	}{
		"legacy empty hash": {func(t *testing.T, f *fixture) {
			op := f.operation(t, recordA, operation1)
			op.Approval.InputHash = ""
			f.save(t, op)
		}, v1.CodeOperationInputMismatch},
		"legacy opaque hash": {func(t *testing.T, f *fixture) {
			op := f.operation(t, recordA, operation1)
			op.Approval.InputHash = "canonical-input-contract-pending"
			f.save(t, op)
		}, v1.CodeOperationInputMismatch},
		"revoked record": {func(t *testing.T, f *fixture) {
			f.saveRecord(t, Record{ID: recordA, Status: RecordRevoked, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour), EndedAt: &ended})
		}, v1.CodeExecutionRecordNotActive},
		"closed record": {func(t *testing.T, f *fixture) {
			f.saveRecord(t, Record{ID: recordA, Status: RecordClosed, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour), EndedAt: &ended})
		}, v1.CodeExecutionRecordNotActive},
		"expired but not materialized": {func(t *testing.T, f *fixture) {
			f.saveRecord(t, Record{ID: recordA, Status: RecordActive, CreatedAt: f.now.Add(-time.Hour), ExpiresAt: f.now})
		}, v1.CodeExecutionRecordNotActive},
		"nested record that does not narrow its parent": {func(t *testing.T, f *fixture) {
			f.saveRecord(t, Record{ID: recordA, Status: RecordActive, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour),
				Approval: Approval{ParentRecordID: recordB}})
		}, v1.CodeGrantScopeExceeded},
		"cancelled operation": {func(t *testing.T, f *fixture) {
			f.saveOperation(t, recordA, operation1, approvedBody, OperationCancelled)
		}, v1.CodeOperationNotAssigned},
		"missing record": {func(t *testing.T, f *fixture) {
			key, err := RecordKey(recordA)
			require.NoError(t, err)
			require.NoError(t, f.db.Delete(t.Context(), key))
		}, v1.CodeExecutionRecordNotActive},
	}
	for mode := range newFixture(t).modes(t) {
		for name, tc := range cases {
			t.Run(mode+"/"+name, func(t *testing.T) {
				f := newFixture(t)
				tc.mutate(t, f)
				_, err := f.modes(t)[mode](t.Context(), envelope, work(approvedBody))
				requireDenied(t, err, tc.code)
			})
		}
	}
}

func TestVerifyAdmitsCompletedOperationForReplay(t *testing.T) {
	t.Parallel()
	for _, status := range []OperationStatus{OperationSucceeded, OperationFailed} {
		t.Run(string(status), func(t *testing.T) {
			f := newFixture(t)
			f.saveOperation(t, recordA, operation1, approvedBody, status)
			envelope := Envelope{RecordID: recordA, OperationID: operation1}
			for mode, verify := range f.modes(t) {
				t.Run(mode, func(t *testing.T) {
					read, err := verify(t.Context(), envelope, work(approvedBody))
					if mode == "assigned caller" {
						requireDenied(t, err, v1.CodeOperationNotAssigned)
						return
					}
					require.NoError(t, err)
					require.Equal(t, status, read.Operation.Status)
					_, err = verify(t.Context(), envelope, work(`{"properties":{"image":"other"}}`))
					requireDenied(t, err, v1.CodeOperationInputMismatch)
				})
			}
		})
	}
}

func TestVerifyStoreUnavailable(t *testing.T) {
	t.Parallel()
	reader := failingReader{errors.New("backend down")}
	fromUCP, err := NewUCPRequestVerifier(reader, identity{ucpComponent, true}, time.Now, ucpComponent, rpComponent)
	require.NoError(t, err)
	queued, err := NewQueuedWorkVerifier(reader, time.Now, rpComponent)
	require.NoError(t, err)
	assigned, err := NewAssignedCallerVerifier(reader, identity{rpComponent, true}, time.Now)
	require.NoError(t, err)
	assignedFunc := func(ctx context.Context, e Envelope, w RoutedWork) (*OperationRead, error) {
		return assigned.VerifyAssignedCaller(ctx, e, holder, w)
	}
	for mode, verify := range map[string]verifyFunc{
		"from UCP": fromUCP.VerifyFromUCP, "queued": queued.VerifyQueued, "assigned caller": assignedFunc,
	} {
		_, err := verify(t.Context(), Envelope{RecordID: recordA, OperationID: operation1}, work(approvedBody))
		requireDenied(t, err, v1.CodeAuthorizationUnavailable)
		require.ErrorContains(t, err, "backend down", mode)
	}
}

func TestVerifyAssignedCallerRequiresLeaseHolder(t *testing.T) {
	t.Parallel()
	envelope := Envelope{RecordID: recordA, OperationID: operation1}
	lease := func(t *testing.T, f *fixture, mutate func(*Lease)) {
		op := f.operation(t, recordA, operation1)
		mutate(op.Lease)
		f.save(t, op)
	}
	cases := map[string]struct {
		mutate  func(*testing.T, *fixture)
		attempt Attempt
		code    string
	}{
		"current holder": {func(*testing.T, *fixture) {}, holder, ""},
		"queued operation has no holder": {func(t *testing.T, f *fixture) {
			f.saveOperation(t, recordA, operation1, approvedBody, OperationQueued)
		}, holder, v1.CodeOperationNotAssigned},
		"released lease handed back to the queue": {func(t *testing.T, f *fixture) {
			op := f.operation(t, recordA, operation1)
			op.Status = OperationQueued
			f.save(t, op)
		}, holder, v1.CodeOperationNotAssigned},
		"empty attempt":     {func(*testing.T, *fixture) {}, Attempt{}, v1.CodeOperationNotAssigned},
		"another attempt":   {func(*testing.T, *fixture) {}, Attempt{ID: "00000000-0000-0000-0000-0000000000a2", Generation: 1}, v1.CodeOperationNotAssigned},
		"forged generation": {func(*testing.T, *fixture) {}, Attempt{ID: attempt1, Generation: 2}, v1.CodeOperationNotAssigned},
		"stale generation after reclaim": {func(t *testing.T, f *fixture) {
			lease(t, f, func(l *Lease) { l.AttemptID, l.Generation = "00000000-0000-0000-0000-0000000000a2", 2 })
		}, holder, v1.CodeOperationNotAssigned},
		"same attempt with bumped generation": {func(t *testing.T, f *fixture) {
			lease(t, f, func(l *Lease) { l.Generation = 2 })
		}, holder, v1.CodeOperationNotAssigned},
		"lease expired at the boundary": {func(t *testing.T, f *fixture) {
			lease(t, f, func(l *Lease) { l.ExpiresAt = f.now })
		}, holder, v1.CodeOperationNotAssigned},
		"lease still valid just before expiry": {func(t *testing.T, f *fixture) {
			lease(t, f, func(l *Lease) { l.ExpiresAt = f.now.Add(time.Nanosecond) })
		}, holder, ""},
		"lease held by another component is invalid state": {func(t *testing.T, f *fixture) {
			lease(t, f, func(l *Lease) { l.Holder = otherComponent })
		}, holder, v1.CodeOperationNotAssigned},
		"succeeded operation": {func(t *testing.T, f *fixture) {
			f.saveOperation(t, recordA, operation1, approvedBody, OperationSucceeded)
		}, holder, v1.CodeOperationNotAssigned},
		"cancelled by record end": {func(t *testing.T, f *fixture) {
			ended := f.now
			f.saveRecord(t, Record{ID: recordA, Status: RecordRevoked, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour), EndedAt: &ended})
			f.saveOperation(t, recordA, operation1, approvedBody, OperationCancelled)
		}, holder, v1.CodeExecutionRecordNotActive},
		"record revoked while lease held": {func(t *testing.T, f *fixture) {
			ended := f.now
			f.saveRecord(t, Record{ID: recordA, Status: RecordRevoked, CreatedAt: f.now, ExpiresAt: f.now.Add(time.Hour), EndedAt: &ended})
		}, holder, v1.CodeExecutionRecordNotActive},
		"record expired while lease held": {func(t *testing.T, f *fixture) {
			f.saveRecord(t, Record{ID: recordA, Status: RecordActive, CreatedAt: f.now.Add(-time.Hour), ExpiresAt: f.now})
		}, holder, v1.CodeExecutionRecordNotActive},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			tc.mutate(t, f)
			v, err := NewAssignedCallerVerifier(NewReader(f.db), identity{rpComponent, true}, f.clock)
			require.NoError(t, err)
			read, err := v.VerifyAssignedCaller(t.Context(), envelope, tc.attempt, work(approvedBody))
			if tc.code == "" {
				require.NoError(t, err)
				require.True(t, read.Operation.Lease.Matches(rpComponent, tc.attempt))
				return
			}
			requireDenied(t, err, tc.code)
		})
	}
	t.Run("caller other than holder", func(t *testing.T) {
		f := newFixture(t)
		v, err := NewAssignedCallerVerifier(NewReader(f.db), identity{otherComponent, true}, f.clock)
		require.NoError(t, err)
		_, err = v.VerifyAssignedCaller(t.Context(), envelope, holder, work(approvedBody))
		requireDenied(t, err, v1.CodeOperationNotAssigned)
	})
}

// orderDB records the storage keys read, in order.
type orderDB struct {
	database.Client
	keys []string
}

func (d *orderDB) Get(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
	d.keys = append(d.keys, id)
	return d.Client.Get(ctx, id, opts...)
}

func TestVerifyAssignedCallerReadsRecordLast(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	db := &orderDB{Client: f.db}
	v, err := NewAssignedCallerVerifier(NewReader(db), identity{rpComponent, true}, f.clock)
	require.NoError(t, err)
	_, err = v.VerifyAssignedCaller(t.Context(), Envelope{RecordID: recordA, OperationID: operation1}, holder, work(approvedBody))
	require.NoError(t, err)
	recordKey, err := RecordKey(recordA)
	require.NoError(t, err)
	opKey, err := OperationKey(operation1)
	require.NoError(t, err)
	require.Equal(t, []string{opKey, recordKey}, db.keys)
}

func TestLeaseAttemptAndHeldBy(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	a := holder
	a.Generation = 3
	l := Lease{Holder: rpComponent, AttemptID: attempt1, Generation: 3, ExpiresAt: now.Add(time.Minute), ProofDigest: a.ProofDigest()}
	require.True(t, l.HeldBy(rpComponent, a, now))
	require.False(t, l.HeldBy(otherComponent, a, now))
	require.False(t, l.HeldBy(rpComponent, Attempt{ID: attempt1, Generation: 2}, now))
	require.False(t, l.HeldBy(rpComponent, a, l.ExpiresAt))
	require.False(t, Lease{}.HeldBy("", Attempt{}, now), "an empty lease is never held")
}

func envelopeHeader(value string) http.Header {
	header := http.Header{}
	if value != "" {
		header.Set(EnvelopeHeader, value)
	}
	return header
}

func TestVerifyRequestFromUCP(t *testing.T) {
	t.Parallel()
	valid := "v=1;recordId=" + recordA + ";operationId=" + operation1
	for name, tc := range map[string]struct {
		caller   identity
		header   http.Header
		work     RoutedWork
		code     string
		sentinel error
	}{
		// Authentication is checked first, so an unauthenticated caller learns
		// nothing about the header format.
		"unauthenticated with malformed header": {identity{ucpComponent, false}, envelopeHeader("v=9"), work(approvedBody), v1.CodeInvalidAuthenticationInfo, nil},
		"non-UCP caller":                        {identity{otherComponent, true}, envelopeHeader(valid), work(approvedBody), v1.CodeAuthorizationFailed, nil},
		"missing header":                        {identity{ucpComponent, true}, envelopeHeader(""), work(approvedBody), v1.CodeOperationNotAssigned, ErrEnvelopeMissing},
		"malformed header":                      {identity{ucpComponent, true}, envelopeHeader(valid + ";x=y"), work(approvedBody), v1.CodeOperationNotAssigned, ErrEnvelopeMalformed},
		"oversize header":                       {identity{ucpComponent, true}, envelopeHeader(strings.Repeat("v", MaxEnvelopeHeaderBytes+1)), work(approvedBody), v1.CodeOperationNotAssigned, ErrEnvelopeTooLarge},
		"unknown version":                       {identity{ucpComponent, true}, envelopeHeader("v=2;recordId=" + recordA + ";operationId=" + operation1), work(approvedBody), v1.CodeOperationNotAssigned, ErrEnvelopeUnsupportedVersion},
		"envelope for other input":              {identity{ucpComponent, true}, envelopeHeader("v=1;recordId=" + recordA + ";operationId=" + operation2), work(approvedBody), v1.CodeOperationInputMismatch, nil},
		"envelope for other resource":           {identity{ucpComponent, true}, envelopeHeader(valid), RoutedWork{ResourceID: testPath + "2", Action: writeAction, Input: testInput(approvedBody)}, v1.CodeGrantScopeExceeded, nil},
		"operation in other record":             {identity{ucpComponent, true}, envelopeHeader("v=1;recordId=" + recordB + ";operationId=" + operation1), work(approvedBody), v1.CodeOperationNotAssigned, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			v, err := NewUCPRequestVerifier(NewReader(f.db), tc.caller, f.clock, ucpComponent, rpComponent)
			require.NoError(t, err)
			read, err := v.VerifyRequestFromUCP(t.Context(), tc.header, tc.work)
			require.Nil(t, read)
			requireDenied(t, err, tc.code)
			if tc.sentinel != nil {
				require.ErrorIs(t, err, tc.sentinel)
			}
		})
	}

	t.Run("accepts the canonical envelope", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		v, err := NewUCPRequestVerifier(NewReader(f.db), identity{ucpComponent, true}, f.clock, ucpComponent, rpComponent)
		require.NoError(t, err)
		read, err := v.VerifyRequestFromUCP(t.Context(), envelopeHeader(valid), work(approvedBody))
		require.NoError(t, err)
		require.Equal(t, operation1, read.Operation.ID)
	})
}

func TestContextIdentity(t *testing.T) {
	t.Parallel()
	_, ok := ContextIdentity{}.VerifiedComponent(t.Context())
	require.False(t, ok, "missing identity is not authentication")

	_, ok = ContextIdentity{}.VerifiedComponent(authz.WithoutIdentity(authz.WithIdentity(t.Context(), authz.Identity{Component: "ucp", Namespace: "radius-system"})))
	require.False(t, ok, "masked identity is not authentication")

	_, ok = ContextIdentity{}.VerifiedComponent(authz.WithIdentity(t.Context(), authz.Identity{Component: "UCP", Namespace: "radius-system"}))
	require.False(t, ok, "noncanonical identity is rejected")

	name, ok := ContextIdentity{}.VerifiedComponent(authz.WithIdentity(t.Context(), authz.Identity{Component: "ucp", Namespace: "radius-system"}))
	require.True(t, ok)
	require.Equal(t, ucpComponent, name)
}

func TestVerifyDenialNamesReasonAndFields(t *testing.T) {
	t.Parallel()
	envelope := Envelope{RecordID: recordA, OperationID: operation1}
	f := newFixture(t)
	approved := testInput(approvedBody)
	approval, err := BindInput(testPath, writeAction, rpComponent, approved)
	require.NoError(t, err)
	fields, err := approved.FieldDigests()
	require.NoError(t, err)
	f.save(t, Operation{ID: operation1, RecordID: recordA, AsyncOperationID: asyncID(operation1), Approval: approval, InputFields: fields, CreatedAt: f.now, Status: OperationQueued})
	f.saveInput(t, recordA, operation2, approved, OperationQueued)
	verify := f.fromUCP(t, identity{ucpComponent, true}, rpComponent)

	cases := map[string]struct {
		envelope   Envelope
		mutate     func(*RoutedWork)
		wantReason string
		wantFields []string
	}{
		// The body stores only its presence, so a changed precondition
		// explains the mismatch and the body is not named.
		"body and precondition": {envelope, func(w *RoutedWork) {
			w.Input.Body = []byte(`{"properties":{"image":"evil"}}`)
			w.Input.IfMatch = `"e2"`
		}, ReasonInputDiffers, []string{"ifMatch", SensitiveInputField}},
		"operation without digests": {Envelope{RecordID: recordA, OperationID: operation2}, func(w *RoutedWork) {
			w.Input.Body = []byte(`{"properties":{"image":"evil"}}`)
		}, ReasonInputDiffers, nil},
		"different action": {envelope, func(w *RoutedWork) {
			w.Action = "Applications.Core/containers/delete"
		}, ReasonWorkDiffers, nil},
		"invalid input": {envelope, func(w *RoutedWork) {
			w.Input.Method = "get"
		}, ReasonInputInvalid, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := work(approvedBody)
			tc.mutate(&w)
			_, err := verify(t.Context(), tc.envelope, w)
			denied, ok := errors.AsType[*authz.DeniedError](err)
			require.True(t, ok, "expected denial, got %v", err)
			require.Equal(t, tc.wantReason, denied.Reason)
			require.Equal(t, tc.wantFields, denied.Fields)
		})
	}
}

// Force is bound into the input hash, so an unforced delete's approval never
// authorizes a forced delete, nor a forced approval an unforced one.
func TestVerifyDeniesForceChange(t *testing.T) {
	t.Parallel()
	plain := Input{Method: http.MethodDelete, Path: testPath, APIVersion: "2023-10-01-preview"}
	forced := plain
	forced.Force = true
	// The fixture record bounds only writeAction; the input alone differs.
	f := newFixture(t)
	for id, in := range map[string]Input{operation1: plain, operation2: forced} {
		approval, err := BindInput(testPath, writeAction, rpComponent, in)
		require.NoError(t, err)
		fields, err := in.FieldDigests()
		require.NoError(t, err)
		f.save(t, Operation{ID: id, RecordID: recordA, AsyncOperationID: asyncID(id), Approval: approval, InputFields: fields, CreatedAt: f.now, Status: OperationQueued})
	}
	verify := f.fromUCP(t, identity{ucpComponent, true}, rpComponent)

	for name, tc := range map[string]struct {
		operationID string
		delivered   Input
	}{
		"forced delete under an unforced approval": {operation1, forced},
		"unforced delete under a forced approval":  {operation2, plain},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := verify(t.Context(), Envelope{RecordID: recordA, OperationID: tc.operationID},
				RoutedWork{ResourceID: testPath, Action: writeAction, Input: tc.delivered})
			denied, ok := errors.AsType[*authz.DeniedError](err)
			require.True(t, ok, "expected denial, got %v", err)
			require.Equal(t, v1.CodeOperationInputMismatch, denied.Code)
			require.Equal(t, ReasonInputDiffers, denied.Reason)
			require.Equal(t, []string{"force"}, denied.Fields)
		})
	}
	for id, in := range map[string]Input{operation1: plain, operation2: forced} {
		_, err := verify(t.Context(), Envelope{RecordID: recordA, OperationID: id}, RoutedWork{ResourceID: testPath, Action: writeAction, Input: in})
		require.NoError(t, err, "the approved input itself is admitted")
	}
}

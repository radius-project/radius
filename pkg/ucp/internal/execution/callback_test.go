/*
Copyright 2023 The Radius Authors.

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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// queueAs creates an unclaimed root operation of recordID on its first bound,
// assigned to component.
func queueAs(t *testing.T, s *Store, recordID, component string) model.Envelope {
	t.Helper()
	r, etag, err := s.GetRecord(t.Context(), recordID)
	require.NoError(t, err)
	bound := r.Approval.Bounds[0]
	binding, err := model.BindInput(bound.Target, bound.Action, component, writeInput(bound.Target))
	require.NoError(t, err)
	op, _, err := s.createOperation(t.Context(), r.ID, etag, binding, nil, "")
	require.NoError(t, err)
	return op.Envelope()
}

// claimAs creates an operation of recordID on its first bound, assigned to
// component under parentID, and claims it for component.
func claimAs(t *testing.T, s *Store, recordID, component, parentID string) CallbackAnchor {
	t.Helper()
	r, etag, err := s.GetRecord(t.Context(), recordID)
	require.NoError(t, err)
	bound := r.Approval.Bounds[0]
	input := writeInput(bound.Target)
	binding, err := model.BindInput(bound.Target, bound.Action, component, input)
	require.NoError(t, err)
	op, _, err := s.createOperation(t.Context(), r.ID, etag, binding, nil, parentID)
	require.NoError(t, err)
	c, err := s.ClaimOperation(t.Context(), op.Envelope(), component,
		model.RoutedWork{ResourceID: bound.Target, Action: bound.Action, Input: input}, DefaultLeaseDuration)
	require.NoError(t, err)
	require.Equal(t, ClaimAcquired, c.Outcome)
	return CallbackAnchor{Envelope: op.Envelope(), Attempt: c.Attempt()}
}

// A callback is authorized only while its caller holds the lease of the
// record's root operation that UCP assigned to the submitter.
func TestCallbackAnchorDenials(t *testing.T) {
	for name, tc := range map[string]struct {
		anchor func(*testing.T, *authorityFixture, *model.Record) CallbackAnchor
		code   string
	}{
		"stale attempt": {func(t *testing.T, f *authorityFixture, r *model.Record) CallbackAnchor {
			a := rootAnchor(t, f.store, r.ID)
			a.Attempt.Generation++
			return a
		}, v1.CodeOperationNotAssigned},
		"other attempt": {func(t *testing.T, f *authorityFixture, r *model.Record) CallbackAnchor {
			a := rootAnchor(t, f.store, r.ID)
			a.Attempt.ID = uuid.NewString()
			return a
		}, v1.CodeOperationNotAssigned},
		"expired lease": {func(t *testing.T, f *authorityFixture, r *model.Record) CallbackAnchor {
			a := rootAnchor(t, f.store, r.ID)
			*f.now = f.now.Add(DefaultLeaseDuration + time.Second)
			return a
		}, v1.CodeOperationNotAssigned},
		"completed operation": {func(t *testing.T, f *authorityFixture, r *model.Record) CallbackAnchor {
			a := rootAnchor(t, f.store, r.ID)
			_, err := f.store.CompleteOperation(t.Context(), a.Envelope, f.component, a.Attempt, model.OperationSucceeded, nil)
			require.NoError(t, err)
			return a
		}, v1.CodeOperationNotAssigned},
		"queued operation": {func(t *testing.T, f *authorityFixture, r *model.Record) CallbackAnchor {
			a := rootAnchor(t, f.store, r.ID)
			a.Envelope = queueAs(t, f.store, r.ID, f.component)
			return a
		}, v1.CodeOperationNotAssigned},
		"non-root operation": {func(t *testing.T, f *authorityFixture, r *model.Record) CallbackAnchor {
			root := rootAnchor(t, f.store, r.ID)
			return claimAs(t, f.store, r.ID, f.component, root.Envelope.OperationID)
		}, v1.CodeOperationNotAssigned},
		"operation of another component": {func(t *testing.T, f *authorityFixture, r *model.Record) CallbackAnchor {
			return claimAs(t, f.store, r.ID, testOwner, "")
		}, v1.CodeOperationNotAssigned},
		"operation of another record": {func(t *testing.T, f *authorityFixture, r *model.Record) CallbackAnchor {
			a := rootAnchor(t, f.store, r.ID)
			a.Envelope.RecordID = uuid.NewString()
			return a
		}, v1.CodeOperationNotAssigned},
		"missing operation": {func(t *testing.T, f *authorityFixture, r *model.Record) CallbackAnchor {
			a := rootAnchor(t, f.store, r.ID)
			a.Envelope.OperationID = uuid.NewString()
			return a
		}, v1.CodeOperationNotAssigned},
	} {
		t.Run(name, func(t *testing.T) {
			f, a := newAuthorityFixture(t)
			record := issueParent(t, f, a)
			anchor := tc.anchor(t, f, record)
			requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), tc.code)
			require.Empty(t, f.callbacks, "the resolver is not consulted without an anchor")
		})
	}
}

// The resolver receives the anchor operation, and its body verdicts map to
// public codes.
func TestCallbackResolverOutcomes(t *testing.T) {
	f, a := newAuthorityFixture(t)
	record := issueParent(t, f, a)
	anchor := rootAnchor(t, f.store, record.ID)
	require.NoError(t, a.CheckCallback(t.Context(), anchor, authorityRequest()))
	require.Len(t, f.callbacks, 1)
	require.Equal(t, record.ID, f.callbacks[0].Record.ID)
	require.Equal(t, anchor.Envelope.OperationID, f.callbacks[0].Anchor.ID)

	f.workErr = fmt.Errorf("%w: extra ID", ErrUnplannedBody)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), v1.CodeGrantScopeExceeded)
	f.workErr = errors.New("resolver failed")
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), v1.CodeAuthorizationUnavailable)
}

// Semantic checks are bounds but not routes: a callback may not request a
// pair the plan approved only as a property reference, and a resolver's
// extra checks must each be an approved bound.
func TestCallbackRoutesAndSemanticChecks(t *testing.T) {
	f, a := newAuthorityFixture(t)
	read := authorization.Check{Permission: "Applications.Core/containers/read", Target: strings.ToLower(authorityTarget)}
	use := authorization.Check{Permission: "Applications.Core/environments/use/action", Target: strings.ToLower(f.bounds.Environment)}
	f.plan.Requests = []Route{{Method: http.MethodPut, Path: authorityTarget}}
	f.plan.Checks = []authorization.Check{read, use}
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.Equal(t, []model.ActionTarget{{Action: containerWrite, Target: strings.ToLower(authorityTarget)}}, record.Approval.Routes)
	require.Contains(t, record.Approval.Bounds, model.ActionTarget{Action: read.Permission, Target: read.Target})
	anchor := rootAnchor(t, f.store, record.ID)

	// A read is admitted only as implied by a planned write of its target;
	// a read approved only as a semantic bound is not a route.
	get := httptest.NewRequest(http.MethodGet, authorityTarget, nil)
	require.NoError(t, a.CheckCallback(t.Context(), anchor, get), "a planned write implies its read")
	envRead := httptest.NewRequest(http.MethodGet, f.bounds.Environment, nil)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, envRead), v1.CodeGrantScopeExceeded)
	other := httptest.NewRequest(http.MethodGet, authorityScope+"/providers/Applications.Core/containers/other", nil)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, other), v1.CodeGrantScopeExceeded)
	post := httptest.NewRequest(http.MethodPost, authorityTarget+"/listSecrets", nil)
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, post), v1.CodeGrantScopeExceeded)

	f.extra = []authorization.Check{use}
	require.NoError(t, a.CheckCallback(t.Context(), anchor, authorityRequest()))
	f.extra = []authorization.Check{{Permission: use.Permission, Target: strings.ToLower(f.bounds.Application)}}
	requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, authorityRequest()), v1.CodeGrantScopeExceeded)
}

// A nested record approves only routes its parent approved.
func TestIssueNestedNarrowsRoutes(t *testing.T) {
	f, a := newAuthorityFixture(t)
	f.plan.Requests = []Route{{Method: http.MethodPut, Path: authorityTarget}}
	f.plan.Checks = []authorization.Check{{Permission: "Applications.Core/containers/read", Target: strings.ToLower(authorityTarget)}}
	parent, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	require.Len(t, parent.Approval.Routes, 1)
	f.plan.Requests, f.plan.Reads = nil, []Route{{Method: http.MethodGet, Path: authorityTarget}}
	f.plan.Checks = nil
	_, err = a.IssueNested(t.Context(), parent.ID, httptest.NewRequest(http.MethodGet, authorityTarget, nil))
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
	requireNoActiveChild(t, f.store, parent.ID)
}

func TestStoreValidatesRoutes(t *testing.T) {
	s, _ := fixture(t)
	for name, routes := range map[string][]model.ActionTarget{
		"outside bounds": {{Action: "write", Target: "/other"}},
		"duplicate":      {{Action: "write", Target: "/resource"}, {Action: "write", Target: "/resource"}},
	} {
		a := approval()
		a.Routes = routes
		_, _, err := s.CreateRecord(t.Context(), a, time.Time{})
		require.ErrorIs(t, err, &database.ErrInvalid{}, name)
	}
}

func TestStoreValidatesBodies(t *testing.T) {
	s, _ := fixture(t)
	pinned := "sha256:" + strings.Repeat("a", 64)
	body := model.ApprovedBody{Method: http.MethodPut, Target: "/resource", Digest: pinned}
	a := approval()
	a.Bodies = []model.ApprovedBody{body, {Method: http.MethodPost, Target: "/resource/listSecrets", Digest: pinned}}
	_, _, err := s.CreateRecord(t.Context(), a, time.Time{})
	require.NoError(t, err)
	slot := model.BodySlot{Path: "/url", Source: "/RESOURCE", Output: "/properties/url"}
	slotted := func(secure []string, slots ...model.BodySlot) []model.ApprovedBody {
		return []model.ApprovedBody{body, {Method: http.MethodPut, Target: "/web", Digest: pinned, SecurePaths: secure, Slots: slots}}
	}
	a = approval()
	a.Bodies = slotted([]string{"/password"}, slot, model.BodySlot{Path: "/v", Source: "/resource", Output: "/"})
	_, _, err = s.CreateRecord(t.Context(), a, time.Time{})
	require.NoError(t, err)
	withSource := func(source string) model.BodySlot { s := slot; s.Source = source; return s }
	for name, bodies := range map[string][]model.ApprovedBody{
		"empty slots":       {body, {Method: http.MethodPut, Target: "/web", Digest: pinned, Slots: []model.BodySlot{}}},
		"unsorted slots":    slotted(nil, model.BodySlot{Path: "/v", Source: "/resource", Output: "/"}, slot),
		"duplicate slots":   slotted(nil, slot, slot),
		"slot path":         slotted(nil, model.BodySlot{Path: "url", Source: "/resource", Output: "/"}),
		"slot output":       slotted(nil, model.BodySlot{Path: "/url", Source: "/resource", Output: "url"}),
		"unapproved source": slotted(nil, withSource("/other")),
		"POST source":       slotted(nil, withSource("/resource/listSecrets")),
		"secure slot":       slotted([]string{"/url"}, slot),
	} {
		a := approval()
		a.Bodies = bodies
		_, _, err := s.CreateRecord(t.Context(), a, time.Time{})
		require.ErrorIs(t, err, &database.ErrInvalid{}, name)
	}
	for name, bodies := range map[string][]model.ApprovedBody{
		"empty":        {},
		"method":       {{Method: http.MethodDelete, Target: "/resource", Digest: pinned}},
		"no target":    {{Method: http.MethodPut, Digest: pinned}},
		"unpinned":     {{Method: http.MethodPut, Target: "/resource", Digest: "sha256:t"}},
		"duplicate":    {body, body},
		"over bound":   slices.Repeat([]model.ApprovedBody{body}, model.MaxApprovedBodies+1),
		"lower case":   {{Method: "put", Target: "/resource", Digest: pinned}},
		"upper digest": {{Method: http.MethodPut, Target: "/resource", Digest: strings.ToUpper(pinned)}},
		"empty paths":  {{Method: http.MethodPut, Target: "/resource", Digest: pinned, SecurePaths: []string{}}},
		"bad path":     {{Method: http.MethodPut, Target: "/resource", Digest: pinned, SecurePaths: []string{"properties.password"}}},
		"root path":    {{Method: http.MethodPut, Target: "/resource", Digest: pinned, SecurePaths: []string{""}}},
		"dup path":     {{Method: http.MethodPut, Target: "/resource", Digest: pinned, SecurePaths: []string{"/p", "/p"}}},
		"unsorted":     {{Method: http.MethodPut, Target: "/resource", Digest: pinned, SecurePaths: []string{"/q", "/p"}}},
		"many paths": {{Method: http.MethodPut, Target: "/resource", Digest: pinned,
			SecurePaths: slices.Collect(func(yield func(string) bool) {
				for i := range model.MaxSecurePaths + 1 {
					if !yield(fmt.Sprintf("/p%05d", i)) {
						return
					}
				}
			})}},
	} {
		a := approval()
		a.Bodies = bodies
		_, _, err := s.CreateRecord(t.Context(), a, time.Time{})
		require.ErrorIs(t, err, &database.ErrInvalid{}, name)
	}
}

// A callback's copy of an approval cannot change the pinned bodies.
func TestCloneApprovalBodies(t *testing.T) {
	t.Parallel()
	a := model.Approval{Bodies: []model.ApprovedBody{{Method: http.MethodPut, Target: "/resource", Digest: "sha256:a", SecurePaths: []string{"/p"}}}}
	clone := cloneApproval(a)
	clone.Bodies[0].Digest = "sha256:b"
	clone.Bodies[0].SecurePaths[0] = "/q"
	require.Equal(t, "sha256:a", a.Bodies[0].Digest)
	require.Equal(t, []string{"/p"}, a.Bodies[0].SecurePaths)

	a.Bodies[0].Slots = []model.BodySlot{{Path: "/u", Source: "/resource", Output: "/o"}}
	clone = cloneApproval(a)
	clone.Bodies[0].Slots[0].Output = "/x"
	require.Equal(t, "/o", a.Bodies[0].Slots[0].Output)
}

// approvedBody pins body, as the engine reports it with secure values masked,
// as the approved body of method on path.
func approvedBody(t *testing.T, method, path, body string) model.ApprovedBody {
	t.Helper()
	digest, paths, err := preflight.PinBody([]byte(body))
	require.NoError(t, err)
	return model.ApprovedBody{Method: method, Target: path, Digest: digest, SecurePaths: paths}
}

// pinnedRecord is the record "record" whose approval pins body, when it is
// a non-empty canonical JSON value, as the approved body of method on path.
func pinnedRecord(method, path, body string) *model.Record {
	var bodies []model.ApprovedBody
	if digest, err := preflight.Digest([]byte(body)); err == nil && strings.TrimSpace(body) != "" {
		bodies = []model.ApprovedBody{{Method: method, Target: path, Digest: digest}}
	}
	return &model.Record{ID: "record", Approval: model.Approval{Bodies: bodies}}
}

// callbackWork is work whose approval pins body, when it is a non-empty
// canonical JSON object, as the approved body of method on path.
func callbackWork(method, path, body string, refs []model.PropertyReference) CallbackWork {
	id := uuid.NewString()
	return CallbackWork{
		Record:  &model.Record{ID: id, Approval: model.Approval{TemplateDigest: "sha256:t", PropertyReferences: refs, Bodies: pinnedRecord(method, path, body).Approval.Bodies}},
		Anchor:  &model.Operation{ID: uuid.NewString(), RecordID: id},
		Request: httptest.NewRequest(method, path, strings.NewReader(body)),
	}
}

// A callback body must be one the engine reported at preflight: a compromised
// engine cannot change an approved resource's values after approval.
func TestPreflightResolverCallbackBindsBody(t *testing.T) {
	t.Parallel()
	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	approved := `{"properties":{"image":"radius.azurecr.io/app:1","env":{"A":"1"}}}`
	call := func(method, path, sent string, pinned ...model.ApprovedBody) error {
		w := callbackWork(method, path, "", nil)
		w.Record.Approval.Bodies = pinned
		w.Request = httptest.NewRequest(method, path, strings.NewReader(sent))
		_, _, err := r.Callback(t.Context(), w)
		return err
	}
	pin := approvedBody(t, http.MethodPut, pfContainer, approved)
	other := approvedBody(t, http.MethodPut, pfContainer, `{"properties":{"image":"radius.azurecr.io/app:2"}}`)
	action := pfSecret + "/listSecrets"

	require.NoError(t, call(http.MethodPut, pfContainer, approved, pin))
	require.NoError(t, call(http.MethodPut, strings.Replace(pfContainer, "containers", "CONTAINERS", 1), "{ \"properties\": {\"env\": {\"A\": \"1\"}, \"image\": \"radius.azurecr.io/app:1\"}}", pin),
		"member order, whitespace and target case are not part of the binding")
	require.NoError(t, call(http.MethodPut, pfContainer, `{"properties":{"image":"radius.azurecr.io/app:2"}}`, pin, other),
		"any approved body for the route is accepted")
	require.NoError(t, call(http.MethodPost, action, "", pin), "a bodiless action needs no pinned body")
	require.NoError(t, call(http.MethodPost, action, "{}", pin), "an empty object is a bodiless action")

	// The engine reports a secure parameter's value as {"$secure":true}; the
	// callback carries the plaintext, which UCP masks at the pinned paths.
	secured := approvedBody(t, http.MethodPut, pfContainer,
		`{"properties":{"image":"x","password":{"$secure":true},"secrets":{"name":"db-creds"}}}`)
	sent := func(password, image, secretName string) string {
		return `{"properties":{"image":"` + image + `","password":` + password + `,"secrets":{"name":"` + secretName + `"}}}`
	}
	require.NoError(t, call(http.MethodPut, pfContainer, sent(`"s3cret"`, "x", "db-creds"), secured))
	require.NoError(t, call(http.MethodPut, pfContainer, sent(`"other"`, "x", "db-creds"), secured),
		"a swapped secure value is the limitation inputDigest also accepts")
	for name, body := range map[string]string{
		"non-secure change":     sent(`"s3cret"`, "attacker.example/app", "db-creds"),
		"secret reference":      sent(`"s3cret"`, "x", "attacker-creds"),
		"missing secure path":   `{"properties":{"image":"x","secrets":{"name":"db-creds"}}}`,
		"extra secure path":     `{"properties":{"image":{"$secure":true},"password":"s3cret","secrets":{"name":"db-creds"}}}`,
		"secure value as other": `{"properties":{"image":"x","password":"s3cret","secrets":{"name":"db-creds"},"command":["sh"]}}`,
	} {
		err := call(http.MethodPut, pfContainer, body, secured)
		require.ErrorIs(t, err, ErrUnplannedBody, name)
		require.NotContains(t, err.Error(), "s3cret", name)
	}

	for name, tc := range map[string]struct {
		method, path, body string
	}{
		"substituted image":      {http.MethodPut, pfContainer, `{"properties":{"image":"attacker.example/app:1","env":{"A":"1"}}}`},
		"changed nested value":   {http.MethodPut, pfContainer, `{"properties":{"image":"radius.azurecr.io/app:1","env":{"A":"2"}}}`},
		"added property":         {http.MethodPut, pfContainer, `{"properties":{"image":"radius.azurecr.io/app:1","env":{"A":"1"},"command":["sh"]}}`},
		"another route's body":   {http.MethodPut, pfDatabase, approved},
		"another method's body":  {http.MethodPatch, pfContainer, approved},
		"unpinned PUT":           {http.MethodPut, pfApplication, `{}`},
		"unpinned bodied action": {http.MethodPost, action, `{"x":1}`},
		"non-canonical number":   {http.MethodPut, pfContainer, `{"properties":{"image":"radius.azurecr.io/app:1","env":{"A":1e0}}}`},
	} {
		err := call(tc.method, tc.path, tc.body, pin)
		require.ErrorIs(t, err, ErrUnplannedBody, name)
		require.NotContains(t, err.Error(), "attacker", name)
	}
}

func TestPreflightResolverCallback(t *testing.T) {
	t.Parallel()
	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	refs := []model.PropertyReference{
		{Source: pfContainer, Path: "properties.environment", Target: pfEnvironment},
		{Source: pfContainer, Path: "properties.connections.db.source", Target: pfDatabase},
		{Source: pfApplication, Path: "properties.environment", Target: pfEnvironment},
	}
	exact := fmt.Sprintf(`{"properties":{"environment":%q,"connections":{"db":{"source":%q}},"image":"x"}}`, pfEnvironment, pfDatabase)

	bounds, extra, err := r.Callback(t.Context(), callbackWork(http.MethodPut, pfContainer, exact, refs))
	require.NoError(t, err)
	require.Equal(t, refs, bounds.PropertyReferences)
	require.Equal(t, "sha256:t", bounds.TemplateDigest)
	require.Equal(t, []authorization.Check{
		{Permission: "Applications.Core/environments/use/action", Target: strings.ToLower(pfEnvironment)},
		{Permission: "Applications.Datastores/redisCaches/connect/action", Target: strings.ToLower(pfDatabase)},
	}, extra, "only the source's references are checked")

	_, extra, err = r.Callback(t.Context(), callbackWork(http.MethodDelete, pfContainer, "", refs))
	require.NoError(t, err)
	require.Empty(t, extra)

	for name, tc := range map[string]struct{ method, body string }{
		"missing reference": {http.MethodPut, fmt.Sprintf(`{"properties":{"environment":%q}}`, pfEnvironment)},
		"extra reference": {http.MethodPut, fmt.Sprintf(`{"properties":{"environment":%q,"connections":{"db":{"source":%q}},"other":%q}}`,
			pfEnvironment, pfDatabase, pfApplication)},
		"moved reference": {http.MethodPut, fmt.Sprintf(`{"properties":{"environment":%q,"connections":{"cache":{"source":%q}}}}`,
			pfEnvironment, pfDatabase)},
		"other target": {http.MethodPut, fmt.Sprintf(`{"properties":{"environment":%q,"connections":{"db":{"source":%q}}}}`,
			pfEnvironment, pfApplication)},
		"changed case": {http.MethodPut, fmt.Sprintf(`{"properties":{"environment":%q,"connections":{"db":{"source":%q}}}}`,
			strings.ToLower(pfEnvironment), pfDatabase)},
		"outside properties": {http.MethodPut, fmt.Sprintf(`{"tags":{"t":%q},"properties":{"environment":%q,"connections":{"db":{"source":%q}}}}`,
			pfApplication, pfEnvironment, pfDatabase)},
		"duplicate member": {http.MethodPut, fmt.Sprintf(`{"properties":{"environment":%q,"environment":%q,"connections":{"db":{"source":%q}}}}`,
			pfApplication, pfEnvironment, pfDatabase)},
		"trailing value":      {http.MethodPut, exact + `{}`},
		"ID in a POST body":   {http.MethodPost, fmt.Sprintf(`{"target":%q}`, pfEnvironment)},
		"ID in a DELETE body": {http.MethodDelete, fmt.Sprintf(`[%q]`, pfEnvironment)},
	} {
		_, _, err := r.Callback(t.Context(), callbackWork(tc.method, pfContainer, tc.body, refs))
		require.ErrorIs(t, err, ErrUnplannedBody, name)
	}

	// Two approved writes to one resource may carry different references:
	// each body needs only its own, but never an unapproved one.
	envOnly := fmt.Sprintf(`{"properties":{"environment":%q}}`, pfEnvironment)
	twice := callbackWork(http.MethodPut, pfContainer, envOnly, refs)
	twice.Record.Approval.Bodies = append(twice.Record.Approval.Bodies, approvedBody(t, http.MethodPut, pfContainer, exact))
	_, _, err = r.Callback(t.Context(), twice)
	require.NoError(t, err)
	stray := fmt.Sprintf(`{"properties":{"environment":%q,"other":%q}}`, pfEnvironment, pfApplication)
	twice = callbackWork(http.MethodPut, pfContainer, stray, refs)
	twice.Record.Approval.Bodies = append(twice.Record.Approval.Bodies, approvedBody(t, http.MethodPut, pfContainer, exact))
	_, _, err = r.Callback(t.Context(), twice)
	require.ErrorIs(t, err, ErrUnplannedBody, "an unapproved reference is denied")

	escaped := callbackWork(http.MethodPut, pfContainer, exact, refs)
	escaped.Request.URL.RawPath = strings.Replace(pfContainer, "/web", "/w%65b", 1)
	_, _, err = r.Callback(t.Context(), escaped)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnplannedBody)

	unanchored := callbackWork(http.MethodPut, pfContainer, exact, refs)
	unanchored.Anchor.RecordID = uuid.NewString()
	_, _, err = r.Callback(t.Context(), unanchored)
	require.Error(t, err)
	unanchored.Anchor = nil
	_, _, err = r.Callback(t.Context(), unanchored)
	require.Error(t, err)
}

func TestIsResourceID(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]bool{
		pfEnvironment: true,
		"/subscriptions/s/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/a": true,
		"/planes/radius/local/resourceGroups/rg":                                           false,
		"/planes/radius/local/providers/Applications.Core/containers":                      false,
		pfEnvironment + "/": false,
		"/planes//local/resourceGroups/rg/providers/Applications.Core/environments/env": false,
		pfEnvironment + "?x=1": false,
		"planes/radius/local/resourceGroups/rg/providers/Applications.Core/environments/e": false,
		"":             false,
		"not an id":    false,
		"/other/a/b/c": false,
	} {
		require.Equal(t, want, isResourceID(value), value)
	}
}

func TestCallbackRecipeSecretReferences(t *testing.T) {
	t.Parallel()
	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	secret := pfScope + "/providers/Applications.Core/secretStores/store"
	for _, path := range []string{
		"properties.recipeConfig.envSecrets.TOKEN.source",
		"properties.recipeConfig.terraform.authentication.git.pat.github.secret",
		"properties.recipeConfig.terraform.providers.azure[0].secrets.token.source",
		"properties.recipeConfig.bicep.authentication.registry.secret",
	} {
		t.Run(path, func(t *testing.T) {
			ref := model.PropertyReference{Source: pfEnvironment, Path: path, Target: secret}
			approved := []model.PropertyReference{ref}
			for name, tc := range map[string]struct {
				target string
				refs   []model.PropertyReference
				denied bool
			}{
				"approved canonical":   {target: secret, refs: approved},
				"unapproved canonical": {target: secret, denied: true},
				"trailing slash":       {target: secret + "/", denied: true},
				"unqualified scope":    {target: strings.TrimPrefix(secret, statusPlane), denied: true},
			} {
				t.Run(name, func(t *testing.T) {
					body, err := pathBody(path, tc.target)
					require.NoError(t, err)
					wire, err := json.Marshal(body)
					require.NoError(t, err)
					_, checks, err := r.Callback(t.Context(), callbackWork(http.MethodPut, pfEnvironment, string(wire), tc.refs))
					if tc.denied {
						require.ErrorIs(t, err, ErrUnplannedBody)
						return
					}
					require.NoError(t, err)
					require.Equal(t, []authorization.Check{{
						Permission: "Applications.Core/secretStores/use/action", Target: strings.ToLower(secret),
					}}, checks)
				})
			}
		})
	}
	_, checks, err := r.Callback(t.Context(), callbackWork(http.MethodPut, pfEnvironment,
		`{"properties":{"recipeConfig":{"env":{"URL":"https://example.invalid/"}},"largeNumber":9223372036854775807}}`, nil))
	require.NoError(t, err)
	require.Empty(t, checks, "free-form strings are not typed resource references")
	_, _, err = r.Callback(t.Context(), callbackWork(http.MethodPut, pfEnvironment, `{"properties":{"largeNumber":1e400}}`, nil))
	require.ErrorIs(t, err, ErrUnplannedBody, "a body with no canonical form cannot match an approved body")
}

func TestCallbackCanonicalResourceIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, source, requested string
		same                    bool
	}{
		{name: "ASCII case", source: "SERVICE", requested: "service", same: true},
		{name: "distinct long s", source: "service", requested: "\u017fervice"},
		{name: "canonical Kelvin", source: "kelvin", requested: "\u212aelvin", same: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := pfApplication + tc.source
			requested := pfApplication + tc.requested
			ref := model.PropertyReference{Source: source, Path: "properties.environment", Target: pfEnvironment}
			found := sourceReferences([]model.PropertyReference{ref}, requested)
			if tc.same {
				require.Equal(t, []model.PropertyReference{ref}, found)
			} else {
				require.Empty(t, found, "a different resource cannot borrow approved references")
			}
			parent := model.Approval{Application: source, Environment: pfEnvironment}
			bounds := WorkBounds{Application: requested, Environment: pfEnvironment, ExpansionDigest: "sha256:" + strings.Repeat("a", 64)}
			require.Equal(t, tc.same, nestedBounds(parent, bounds, true), "nested scope must use canonical identity")
		})
	}
}

func TestPathBodyRoundTrip(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"properties.environment",
		"properties.connections.db.source",
		"properties.extra['a.b'][0]",
		`properties['it\'s']`,
	} {
		body, err := pathBody(path, pfEnvironment)
		require.NoError(t, err, path)
		data, err := json.Marshal(body)
		require.NoError(t, err)
		found, err := scanBodyReferences(data)
		require.NoError(t, err)
		require.Equal(t, []bodyReference{{Path: path, Target: pfEnvironment}}, found, path)
	}
	_, err := pathBody("tags.x", pfEnvironment)
	require.Error(t, err)
}

// The proxy accepts a callback only with exactly the headers the contract
// names, strips them before forwarding, and serializes a route per record.
func TestBindProxyRequestCallbackHeaders(t *testing.T) {
	_, r := enforcedRuntime(t)
	record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
	submitter := componentContext(t.Context(), "bicep-de")
	body := `{"properties":{}}`

	denied := func(t *testing.T, req *http.Request, status int, code string) {
		t.Helper()
		out, response := bindProxy(r, req)
		require.Nil(t, out)
		require.NotNil(t, response)
		rec := httptest.NewRecorder()
		require.NoError(t, response.Apply(submitter, rec, httptest.NewRequest(http.MethodPut, "/", nil)))
		requireHTTPCode(t, rec, status, code)
	}

	for name, change := range map[string]func(http.Header){
		"no attempt":        func(h http.Header) { h.Del(AttemptHeader) },
		"two attempts":      func(h http.Header) { h.Add(AttemptHeader, h.Get(AttemptHeader)) },
		"malformed attempt": func(h http.Header) { h.Set(AttemptHeader, "generation=1") },
		"proofless v1 attempt": func(h http.Header) {
			a, err := model.ParseAttemptHeader(h.Get(AttemptHeader))
			require.NoError(t, err)
			h.Set(AttemptHeader, fmt.Sprintf("v=1;attemptId=%s;generation=%d", a.ID, a.Generation))
		},
		"wrong proof": func(h http.Header) {
			a, err := model.ParseAttemptHeader(h.Get(AttemptHeader))
			require.NoError(t, err)
			a.Proof = strings.Repeat("B", 42) + "A"
			v, err := model.FormatAttemptHeader(a)
			require.NoError(t, err)
			h.Set(AttemptHeader, v)
		},
		"no envelope":  func(h http.Header) { h.Del(model.EnvelopeHeader) },
		"other record": func(h http.Header) { h.Set(RecordHeader, uuid.NewString()) },
		"two records":  func(h http.Header) { h.Add(RecordHeader, h.Get(RecordHeader)) },
	} {
		t.Run(name, func(t *testing.T) {
			req := callbackRequest(t, submitter, rootAnchor(t, r.options.Store, record.ID), body)
			change(req.Header)
			denied(t, req, http.StatusForbidden, v1.CodeOperationNotAssigned)
		})
	}

	t.Run("record header is optional", func(t *testing.T) {
		record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
		req := callbackRequest(t, submitter, rootAnchor(t, r.options.Store, record.ID), body)
		req.Header.Del(RecordHeader)
		out, response := bindProxy(r, req)
		require.Nil(t, response)
		for _, h := range []string{RecordHeader, AttemptHeader, model.EnvelopeHeader} {
			require.Empty(t, out.Header.Values(h), h)
		}
	})

	t.Run("one open operation per route", func(t *testing.T) {
		record := issueRecord(t, r, requestHeaderContext(t, t.Context(), "alice"))
		anchor := rootAnchor(t, r.options.Store, record.ID)
		out, response := bindProxy(r, callbackRequest(t, submitter, anchor, body))
		require.Nil(t, response)
		first := routedOp(out)
		require.NotNil(t, first)

		denied(t, callbackRequest(t, submitter, anchor, body), http.StatusConflict, v1.CodeConflict)

		require.NoError(t, r.options.Store.cancelOperation(t.Context(), record.ID, first.ID))
		out, response = bindProxy(r, callbackRequest(t, submitter, anchor, body))
		require.Nil(t, response)
		require.NotEqual(t, first.ID, routedOp(out).ID, "a retry after the earlier operation is final gets a new operation")
	})

	t.Run("unplanned route", func(t *testing.T) {
		req := callbackRequest(t, submitter, rootAnchor(t, r.options.Store, record.ID), body)
		req.URL.Path += "2"
		denied(t, req, http.StatusForbidden, v1.CodeGrantScopeExceeded)
	})
}

// A provider child's body must also be the approved work, resolved against
// the provider's parent operation.
func TestCreateChildOperationResolvesBody(t *testing.T) {
	p, a := newProviderFixture(t)
	input := childInput(cacheTarget, `{"properties":{}}`)
	_, err := a.CreateChildOperation(t.Context(), p.child(input))
	require.NoError(t, err)
	require.NotEmpty(t, p.callbacks)
	last := p.callbacks[len(p.callbacks)-1]
	require.Equal(t, p.parentID, last.Anchor.ID)
	require.Equal(t, p.record.ID, last.Record.ID)

	p2, a2 := newProviderFixture(t)
	p2.workErr = fmt.Errorf("%w: extra ID", ErrUnplannedBody)
	_, err = a2.CreateChildOperation(t.Context(), p2.child(input))
	requireAuthorityCode(t, err, v1.CodeGrantScopeExceeded)
	requireNoChild(t, p2)
}

// A nested deployment's control fields are case-insensitive, so aliases of
// them are denied, but the dictionaries the template carries are data: two
// environment variables that differ only in case are both legal.
func TestNestedPreflightRequestDuplicateKeys(t *testing.T) {
	t.Parallel()
	module := func(env, extra string) string {
		return `{"properties":{"mode":"Incremental","template":{"resources":[{"type":"Applications.Core/containers","name":"web",` +
			`"properties":{"container":{"image":"x","env":` + env + `}}}` + extra + `]}}}`
	}
	nested := func(props string) string {
		return `,{"type":"Microsoft.Resources/deployments","name":"inner","properties":` + props + `}`
	}
	request := func(body string) *http.Request {
		return httptest.NewRequest(http.MethodPut, nestedDeploymentPath+"?api-version=2020-10-01", strings.NewReader(body))
	}
	for name, body := range map[string]string{
		"environment variables differing in case": module(`{"HTTP_PROXY":{"value":"a"},"http_proxy":{"value":"b"}}`, ""),
		"inside a nested deployment":              module(`{}`, nested(`{"template":{"variables":{"x":{"A":1,"a":2}}}}`)),
	} {
		_, err := nestedPreflightRequest(request(body))
		require.NoError(t, err, name)
	}
	for name, body := range map[string]string{
		"control alias":           `{"properties":{"template":{},"Template":{"x":1}}}`,
		"exact data duplicate":    module(`{"HTTP_PROXY":{"value":"a"},"HTTP_PROXY":{"value":"b"}}`, ""),
		"resource alias":          module(`{}`, `,{"type":"x","Type":"y"}`),
		"parameter alias":         `{"properties":{"parameters":{"p":{"value":1},"P":{"value":2}},"template":{}}}`,
		"template variable alias": `{"properties":{"template":{"variables":{"v":1,"V":2}}}}`,
		"nested control alias":    module(`{}`, nested(`{"mode":"Incremental","Mode":"Complete"}`)),
		"nested resource alias":   module(`{}`, nested(`{"template":{"resources":[{"name":"a","Name":"b"}]}}`)),
		"symbolic resource alias": `{"properties":{"template":{"resources":{"a":{"type":"x"},"A":{"type":"y"}}}}}`,
		"properties alias":        `{"properties":{"template":{}},"Properties":{"template":{}}}`,
	} {
		_, err := nestedPreflightRequest(request(body))
		require.Error(t, err, name)
	}
}

// The deployment engine and the preflight parser read the properties control
// name without regard to case, so a nested deployment PUT spelled Properties
// is preflighted like one spelled properties, and an inner expression scope
// is removed from it.
func TestNestedPreflightRequestPropertiesCase(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"without options": `{"Properties":{"mode":"Incremental","parameters":{},"template":{}}}`,
		"with options":    `{"Properties":{"mode":"Incremental","expressionEvaluationOptions":{"scope":"inner"},"parameters":{},"template":{}}}`,
	} {
		req := httptest.NewRequest(http.MethodPut, nestedDeploymentPath+"?api-version=2020-10-01", strings.NewReader(body))
		out, err := nestedPreflightRequest(req)
		require.NoError(t, err, name)
		sent, err := io.ReadAll(out.Body)
		require.NoError(t, err)
		require.JSONEq(t, `{"Properties":{"mode":"Incremental","parameters":{},"template":{}}}`, string(sent), name)
		_, err = preflight.ParseInput(sent)
		require.NoError(t, err, "the preflight parser accepts the request %s", name)
	}
	req := httptest.NewRequest(http.MethodPut, nestedDeploymentPath+"?api-version=2020-10-01",
		strings.NewReader(`{"Properties":{"expressionEvaluationOptions":{"scope":"outer"},"template":{}}}`))
	_, err := nestedPreflightRequest(req)
	require.Error(t, err, "an outer scope is denied in any spelling")
}

// A persistent volume source requires connect to the volume, as the catalog
// requires of the same body sent by a user, at issuance and at the callback
// that sends it. A reference the catalog rejects or does not check is denied.
func TestPropertyChecksKeepCatalogSemantics(t *testing.T) {
	t.Parallel()
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	volume := pfScope + "/providers/Applications.Core/volumes/data"
	refs := []model.PropertyReference{{Source: pfContainer, Path: "properties.container.volumes.data.source", Target: volume}}
	connect := []authorization.Check{{Permission: "Applications.Core/volumes/connect/action", Target: strings.ToLower(volume)}}

	checks, _, err := propertyChecks(catalog, refs)
	require.NoError(t, err)
	require.Equal(t, connect, checks, "issuance")

	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	body := fmt.Sprintf(`{"properties":{"container":{"image":"x","volumes":{"data":{"kind":"persistent","source":%q,"mountPath":"/d"}}}}}`, volume)
	_, extra, err := r.Callback(t.Context(), callbackWork(http.MethodPut, pfContainer, body, refs))
	require.NoError(t, err)
	require.Equal(t, connect, extra, "callback")

	_, _, err = propertyChecks(catalog, []model.PropertyReference{{Source: pfContainer, Path: "properties.container.volumes.data.other", Target: volume}})
	require.ErrorIs(t, err, ErrUnboundPropertyWrite, "a volume property the catalog does not check")

	_, _, err = propertyChecks(catalog, []model.PropertyReference{{Source: pfContainer, Path: "properties.environment", Target: pfContainer}})
	require.Error(t, err, "an environment reference to a container is not an environment")
}

// A route's destination container is a property reference that requires read
// on the container, at issuance and at the callback that sends the route.
func TestPropertyChecksRouteDestinations(t *testing.T) {
	t.Parallel()
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	route := pfScope + "/providers/Radius.Compute/routes/ingress"
	frontend := pfScope + "/providers/Radius.Compute/containers/frontend"
	backend := pfScope + "/providers/Radius.Compute/containers/backend"
	refs := []model.PropertyReference{
		{Source: route, Path: "properties.rules[0].destinationContainer.resourceId", Target: frontend},
		{Source: route, Path: "properties.rules[1].destinationContainer.resourceId", Target: backend},
	}
	read := []authorization.Check{
		{Permission: "Radius.Compute/containers/read", Target: strings.ToLower(backend)},
		{Permission: "Radius.Compute/containers/read", Target: strings.ToLower(frontend)},
	}

	checks, _, err := propertyChecks(catalog, refs)
	require.NoError(t, err)
	require.Equal(t, read, checks, "issuance")

	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	body := fmt.Sprintf(`{"properties":{"kind":"HTTP","rules":[`+
		`{"matches":[{"httpPath":"/"}],"destinationContainer":{"resourceId":%q,"containerName":"f","containerPort":3000}},`+
		`{"matches":[{"httpPath":"/b"}],"destinationContainer":{"resourceId":%q,"containerName":"b","containerPort":3000}}]}}`, frontend, backend)
	_, extra, err := r.Callback(t.Context(), callbackWork(http.MethodPut, route, body, refs))
	require.NoError(t, err)
	require.ElementsMatch(t, read, extra, "callback")

	_, _, err = propertyChecks(catalog, []model.PropertyReference{{Source: route, Path: "properties.rules[0].destinationContainer.containerName", Target: frontend}})
	require.ErrorIs(t, err, ErrUnboundPropertyWrite, "a route property the catalog does not check")
}

// A callback body with a malformed resource reference is answered as an
// invalid request, naming the value, and is never forwarded. Wherever
// unplanned bodies are denied it is still one.
func TestCallbackInvalidReference(t *testing.T) {
	t.Parallel()
	body := `{"properties":{"application":"not_an_id","image":"radius.azurecr.io/app:1"}}`
	r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
	_, extra, err := r.Callback(t.Context(), callbackWork(http.MethodPut, pfContainer, body, nil))
	require.Empty(t, extra)
	var invalid *invalidRequestError
	require.ErrorAs(t, err, &invalid)
	require.ErrorIs(t, err, authorization.ErrInvalidReference)
	require.ErrorIs(t, err, ErrUnplannedBody, "a child callback still denies it")

	f, a := newAuthorityFixture(t)
	f.plan.Requests = []Route{{Method: http.MethodPut, Path: pfContainer}}
	f.plan.Bodies = pinnedRecord(http.MethodPut, pfContainer, body).Approval.Bodies
	record, err := a.Issue(t.Context(), authorityRequest())
	require.NoError(t, err)
	anchor := anchorFor(t, a, record.ID)
	a.options.Work = r
	err = a.CheckCallback(t.Context(), anchor, httptest.NewRequest(http.MethodPut, pfContainer, strings.NewReader(body)))
	require.ErrorAs(t, err, &invalid)
	response := bindErrorResponse(httptest.NewRequest(http.MethodPut, pfContainer, nil), err)
	w := httptest.NewRecorder()
	require.NoError(t, response.Apply(t.Context(), w, httptest.NewRequest(http.MethodPut, pfContainer, nil)))
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), `"code": "BadRequest"`)
	require.Contains(t, w.Body.String(), "properties.application: 'not_an_id' is not a valid resource id")
}

func TestCredentialPropertyChecks(t *testing.T) {
	t.Parallel()
	catalog := testCatalog(t)
	secret := pfScope + "/providers/Radius.Security/secrets/credential"
	for _, tc := range []struct {
		name, source, path, target, permission string
	}{
		{"gateway", "Applications.Core/gateways/g", "properties.tls.certificateFrom", pfSecret, "Applications.Core/secretStores/connect/action"},
		{"gateway member spelling", "applications.core/GATEWAYS/g", "properties['TLS']['CertificateFrom']", pfSecret, "Applications.Core/secretStores/connect/action"},
		{"bicep simple host", "Radius.Core/bicepSettings/b", "properties.registryAuthentications.host.basicAuthSecretId", secret, "Radius.Security/secrets/connect/action"},
		{"bicep escaped host", "Radius.Core/bicepSettings/b", `properties.RegistryAuthentications['a.b\\c\'d'].BasicAuthSecretId`, secret, "Radius.Security/secrets/connect/action"},
		{"terraform", "Radius.Core/terraformSettings/t", "properties.terraformrc.credentials.host.secret", secret, "Radius.Security/secrets/connect/action"},
		{"terraform dotted host", "radius.core/TERRAFORMSETTINGS/t", "properties.TerraformRC.Credentials['a.b'].Secret", secret, "Radius.Security/secrets/connect/action"},
		{"bicep secret store", "Radius.Core/bicepSettings/b", "properties.registryAuthentications.host.basicAuthSecretId", pfSecret, "Applications.Core/secretStores/connect/action"},
		{"terraform secret store", "Radius.Core/terraformSettings/t", "properties.terraformrc.credentials.host.secret", pfSecret, "Applications.Core/secretStores/connect/action"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := pfScope + "/providers/" + tc.source
			ref := model.PropertyReference{Source: source, Path: tc.path, Target: tc.target}
			want := []authorization.Check{{Permission: tc.permission, Target: strings.ToLower(tc.target)}}
			got, _, err := propertyChecks(catalog, []model.PropertyReference{ref})
			require.NoError(t, err)
			require.Equal(t, want, got)
			body, err := pathBody(tc.path, tc.target)
			require.NoError(t, err)
			data, err := json.Marshal(body)
			require.NoError(t, err)
			scanned, err := scanBodyReferences(data)
			require.NoError(t, err)
			require.Len(t, scanned, 1)
			ref.Path = scanned[0].Path
			r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
			_, extra, err := r.Callback(t.Context(), callbackWork(http.MethodPut, source, string(data), []model.PropertyReference{ref}))
			require.NoError(t, err, "a credential write with its approved reference")
			require.Equal(t, want, extra)
			for _, approved := range []bool{false, true} {
				f, a := newAuthorityFixture(t)
				f.bounds.PropertyReferences = []model.PropertyReference{ref}
				f.plan.Bounds = f.bounds
				f.plan.Requests = []Route{{Method: http.MethodPut, Path: source}}
				f.plan.Bodies = pinnedRecord(http.MethodPut, source, string(data)).Approval.Bodies
				f.plan.Checks = want
				if !approved {
					f.plan.Checks = []authorization.Check{{Permission: strings.TrimSuffix(tc.permission, "/connect/action") + "/read", Target: strings.ToLower(tc.target)}}
				}
				record, err := a.Issue(t.Context(), authorityRequest())
				require.NoError(t, err)
				anchor := anchorFor(t, a, record.ID)
				a.options.Work = r
				request := func() *http.Request {
					return httptest.NewRequest(http.MethodPut, source, strings.NewReader(string(data)))
				}
				before := f.evaluations
				if approved {
					require.NoError(t, a.CheckCallback(t.Context(), anchor, request()))
					require.Greater(t, f.evaluations, before, "the user's policy checks the credential")
					continue
				}
				requireAuthorityCode(t, a.CheckCallback(t.Context(), anchor, request()), v1.CodeGrantScopeExceeded)
				require.Equal(t, before, f.evaluations)
			}

			accepted := credentialFields[strings.ToLower(resources.MustParse(source).Type())].targetTypes
			for _, wrong := range []string{pfContainer, pfApplication, secret, pfSecret} {
				typ := resources.MustParse(wrong).Type()
				if slices.ContainsFunc(accepted, func(t string) bool { return model.SameID(t, typ) }) {
					continue
				}
				ref.Target = wrong
				_, _, err := propertyChecks(catalog, []model.PropertyReference{ref})
				require.ErrorIs(t, err, ErrInvalidPropertyReference, wrong)
			}
		})
	}
}

func TestCredentialCallbackWriteSpellings(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"Applications.Core/gateways/g", "Radius.Core/bicepSettings/b", "Radius.Core/terraformSettings/t"} {
		t.Run(source, func(t *testing.T) {
			path, target := "properties.tls.certificateFrom", pfSecret
			switch source {
			case "Radius.Core/bicepSettings/b":
				path, target = "properties.registryAuthentications['attacker.example'].basicAuthSecretId", pfScope+"/providers/Radius.Security/secrets/s"
			case "Radius.Core/terraformSettings/t":
				path, target = "properties.terraformrc.credentials['attacker.example'].secret", pfScope+"/providers/Radius.Security/secrets/s"
			}
			r := pfResolver(t, pfEngine(t, pfOperations, nil), time.Now())
			for _, value := range []string{"", target, target + "/", strings.TrimPrefix(target, "/planes/radius/local"), target + " ", target + "?x"} {
				body := map[string]any{"properties": map[string]any{}}
				if value != "" {
					var err error
					body, err = pathBody(path, value)
					require.NoError(t, err)
				}
				data, err := json.Marshal(body)
				require.NoError(t, err)
				for _, method := range []string{http.MethodPut, http.MethodPatch} {
					for _, spelling := range []string{source, strings.ToUpper(source)} {
						_, _, err := r.Callback(t.Context(), callbackWork(method, pfScope+"/providers/"+spelling, string(data), nil))
						if value == "" {
							require.NoError(t, err, "%s %s: a write naming no credential", method, spelling)
							continue
						}
						require.ErrorIs(t, err, ErrUnplannedBody, "%s %s %q", method, spelling, value)
					}
				}
			}
			h := newContractHarness(t)
			resource := pfScope + "/providers/" + source
			h.f.plan.Requests = []Route{{Method: http.MethodPut, Path: resource}}
			record := issueRecord(t, h.r, requestHeaderContext(t, t.Context(), "alice"))
			anchor := rootAnchor(t, h.r.options.Store, record.ID)
			h.r.options.Work = r
			body, err := pathBody(path, target+"/")
			require.NoError(t, err)
			data, err := json.Marshal(body)
			require.NoError(t, err)
			out, status, code := h.send(t, stamped(t, h.submitter, anchor, http.MethodPut,
				"http://applications-rp"+resource+"?api-version="+testAPIVersion, string(data)))
			require.Nil(t, out)
			require.Equal(t, http.StatusForbidden, status, code)
			require.Equal(t, v1.CodeGrantScopeExceeded, code)
			require.Zero(t, h.next.calls)
			var count int
			require.NoError(t, unwrapStore(h.r.options.Store).each(t.Context(), model.OperationType, func(database.Object) error {
				count++
				return nil
			}))
			require.Equal(t, 1, count, "a refused credential write reserves no callback operation")
			_, extra, err := r.Callback(t.Context(), callbackWork(http.MethodGet, pfScope+"/providers/"+source, "", nil))
			require.NoError(t, err, "ordinary reads do not consume a credential")
			require.Empty(t, extra)
		})
	}
}

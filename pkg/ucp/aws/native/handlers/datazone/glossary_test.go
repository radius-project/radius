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

package datazone

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/aws-sdk-go-v2/service/datazone/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
)

// readSchema returns a file of pkg/aws/schemas/handwritten.
func readSchema(t *testing.T, name string) string {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "aws", "schemas", "handwritten", name))
	require.NoError(t, err)
	return string(b)
}

// with returns a copy of properties with changes, where a nil value removes the property.
func with(properties map[string]any, changes map[string]any) map[string]any {
	out := maps.Clone(properties)
	for k, v := range changes {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// splitProperties returns the properties that give a glossary's or term's identifier.
func splitProperties(identifier string) map[string]any {
	domain, id, _ := strings.Cut(identifier, "|")
	return map[string]any{"DomainIdentifier": domain, "Id": id}
}

// requireFailure requires err to be a failure with the outcome, and a client error when client is true, and returns
// its message.
func requireFailure(t *testing.T, err error, outcome native.Outcome, client bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, client, failure.ClientError, failure.Message)
	return failure.Message
}

// glossaryTemplate is a template for a glossary of testDomain.
var glossaryTemplate = map[string]any{
	"DomainIdentifier":        testDomain,
	"OwningProjectIdentifier": testProject,
	"Name":                    "sales",
	"Description":             "Sales terms",
	"Status":                  statusEnabled,
}

// glossarySuite returns the suite for the handler.
func glossarySuite(t *testing.T) nativetest.Suite {
	return nativetest.Suite{
		TypeName:    glossaryType,
		Schema:      readSchema(t, "aws-datazone-glossary.json"),
		Metadata:    readSchema(t, "aws-datazone-glossary.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			return NewGlossary(newFakeAPI(store))
		},
		IdentifierProperty:   "Id",
		Properties:           glossaryTemplate,
		Changed:              with(glossaryTemplate, map[string]any{"Name": "sales-2026", "Description": "Sales terms for 2026", "Status": statusDisabled}),
		CreateOnlyChange:     with(glossaryTemplate, map[string]any{"OwningProjectIdentifier": otherProject}),
		IdentifierProperties: splitProperties,
		Invalid: []map[string]any{
			with(glossaryTemplate, map[string]any{"DomainIdentifier": "domain-1"}),
			with(glossaryTemplate, map[string]any{"OwningProjectIdentifier": "project.1"}),
			with(glossaryTemplate, map[string]any{"Name": long(257)}),
			with(glossaryTemplate, map[string]any{"Description": long(4097)}),
			with(glossaryTemplate, map[string]any{"Status": "enabled"}),
			with(glossaryTemplate, map[string]any{"Name": 5}),
			with(glossaryTemplate, map[string]any{"UsageRestrictions": []any{"ASSET_GOVERNED_TERMS", "ASSET_GOVERNED_TERMS"}}),
			with(glossaryTemplate, map[string]any{"UsageRestrictions": "ASSET_GOVERNED_TERMS"}),
		},
		InvalidUpdate: []map[string]any{with(glossaryTemplate, map[string]any{"Description": nil})},
		EmptyRejected: []string{"DomainIdentifier", "OwningProjectIdentifier", "Name", "Description", "Status"},
		API:           glossaryAPI,
	}
}

func Test_Suite_Glossary(t *testing.T) {
	nativetest.Run(t, glossarySuite(t))
}

// Test_Find_SearchedLate checks that a match Search first shows 45 seconds after the create, longer than a request
// waits and than AWS took in runs against it, is still within the handlers' CreateVisibility: UCP takes a Find that
// misses it as "not shown yet", gets 409, and keeps the record, rather than sending the create again or removing the
// record, and the Find after the lag finds it.
func Test_Find_SearchedLate(t *testing.T) {
	const lag = 45 * time.Second
	start := time.Now()
	now := start
	records.Now = func() time.Time { return now }
	t.Cleanup(func() { records.Now = time.Now })

	_, api, glossary := newGlossary(t, glossaryTemplate)
	api.searchLag = lag
	g := NewGlossary(api)
	_, termAPI, term := newTerm(t, termTemplate)
	termAPI.searchLag = lag
	terms := NewGlossaryTerm(termAPI)
	for name, tc := range map[string]struct {
		handler    native.Handler
		properties map[string]any
		want       string
	}{
		"glossary": {g, glossaryTemplate, glossary},
		"term":     {terms, termTemplate, term},
	} {
		t.Run(name, func(t *testing.T) {
			require.Greater(t, tc.handler.Options().CreateVisibility, lag, "UCP waits for the match for as long as Search can lag")
			find := func(at time.Duration) string {
				now = start.Add(at)
				found, err := tc.handler.(native.Finder).Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: tc.properties, ClientToken: "token-1", FromRecord: true})
				require.NoError(t, err)
				return found
			}
			require.Empty(t, find(30*time.Second), "Search doesn't show the create yet")
			require.Equal(t, tc.want, find(lag+time.Second))
		})
	}
}

// updateRequest returns the update of the resource with the identifier from current, as Read returned it, to desired,
// with the patch UCP computes, without the read-only values.
func updateRequest(t *testing.T, identifier string, current map[string]any, desired map[string]any) native.UpdateRequest {
	a, err := json.Marshal(with(current, map[string]any{"Id": nil, "Revision": nil}))
	require.NoError(t, err)
	b, err := json.Marshal(desired)
	require.NoError(t, err)
	patch, err := jsondiff.CompareJSON(a, b)
	require.NoError(t, err)
	return native.UpdateRequest{Region: testRegion, Identifier: identifier, Current: current, Desired: desired, Patch: patch}
}

// newGlossary returns a glossary handler, its fake, and the identifier of a glossary it made from properties.
func newGlossary(t *testing.T, properties map[string]any) (*Glossary, *fakeAPI, string) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewGlossary(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: "token-1"})
	require.NoError(t, err)
	return h, api, id
}

func Test_Glossary_Create(t *testing.T) {
	h, api, id := newGlossary(t, glossaryTemplate)
	require.Regexp(t, `^`+testDomain+`\|g[0-9]+$`, id)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, with(glossaryTemplate, map[string]any{"Id": strings.TrimPrefix(id, testDomain+"|")}), properties)

	again, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: glossaryTemplate, ClientToken: "token-1"})
	require.NoError(t, err)
	require.Equal(t, id, again, "a create sent again with the same token returns the first glossary")

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(glossaryTemplate, map[string]any{"Description": "Other"}), ClientToken: "token-1"})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "an earlier attempt of this deploy, which AWS doesn't show yet, made the glossary with other values")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: glossaryTemplate, ClientToken: "token-2"})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "the name is taken")
	require.Equal(t, 1, api.store.Count(glossaryType))

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(glossaryTemplate, map[string]any{"Name": nil}), ClientToken: "token-11"})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(glossaryTemplate, map[string]any{"Status": "on"}), ClientToken: "token-12"})
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(glossaryTemplate, map[string]any{"Name": "x", "UsageRestrictions": []any{"NONE"}}), FromRecord: true, ClientToken: "token-13"})
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	require.Equal(t, 4, api.calls["CreateGlossary"], "a template the handler rejects is never sent")

	// A lost create UCP saved before the handler rejected "" sends it as it did then.
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(glossaryTemplate, map[string]any{"Name": "finance", "Status": ""}), FromRecord: true, ClientToken: "token-14"})
	require.NoError(t, err)
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusEnabled, properties["Status"])

	api.errs["CreateGlossary"] = errors.New("connection reset")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(glossaryTemplate, map[string]any{"Name": "hr"}), ClientToken: "token-15"})
	require.ErrorContains(t, err, "connection reset")
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have made the glossary")
}

// Test_Glossary_Restricted creates a restricted glossary, which only a V2 domain takes, and reads its restriction.
func Test_Glossary_Restricted(t *testing.T) {
	restricted := with(glossaryTemplate, map[string]any{"Description": nil, "UsageRestrictions": []any{"ASSET_GOVERNED_TERMS"}})
	h := NewGlossary(newFakeAPI(awsfake.NewCloudControl()))
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: restricted, ClientToken: "token-16"})
	require.ErrorContains(t, err, "only available for V2 domains")

	restricted["DomainIdentifier"] = testDomainV2
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: restricted, ClientToken: "token-17"})
	require.NoError(t, err)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, []any{"ASSET_GOVERNED_TERMS"}, properties["UsageRestrictions"])
	require.NotContains(t, properties, "Description")

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(restricted, map[string]any{"Name": "open", "UsageRestrictions": []any{}}), ClientToken: "token-18"})
	require.NoError(t, err)
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.NotContains(t, properties, "UsageRestrictions", "an empty list restricts nothing")
}

func Test_Glossary_Update(t *testing.T) {
	h, api, id := newGlossary(t, glossaryTemplate)
	current, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)

	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, current, glossaryTemplate)))
	require.Zero(t, api.calls["UpdateGlossary"], "an update that changes nothing sends nothing")

	err = h.Update(t.Context(), updateRequest(t, id, current, with(glossaryTemplate, map[string]any{"Description": nil})))
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "AWS has no call that removes it")
	err = h.Update(t.Context(), updateRequest(t, id, current, with(glossaryTemplate, map[string]any{"Name": ""})))
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	require.Zero(t, api.calls["UpdateGlossary"], "a template the handler rejects is never sent")

	disabled := with(glossaryTemplate, map[string]any{"Status": statusDisabled})
	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, current, disabled)))
	current, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusDisabled, current["Status"])
	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, current, with(glossaryTemplate, map[string]any{"Status": nil}))))
	current, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusEnabled, current["Status"], "a template without Status enables the glossary, as AWS does")

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(glossaryTemplate, map[string]any{"Name": "finance"}), ClientToken: "token-19"})
	require.NoError(t, err)
	err = h.Update(t.Context(), updateRequest(t, id, current, with(glossaryTemplate, map[string]any{"Name": "finance"})))
	require.ErrorContains(t, err, conflictCode)
	err = h.Update(t.Context(), updateRequest(t, testDomain+"|gmissing", current, with(glossaryTemplate, map[string]any{"Name": "hr"})))
	require.ErrorIs(t, err, native.ErrNotFound)
	err = h.Update(t.Context(), updateRequest(t, "gmissing", current, with(glossaryTemplate, map[string]any{"Name": "hr"})))
	_ = requireFailure(t, err, native.OutcomeRejected, true)
}

func Test_Glossary_Delete(t *testing.T) {
	h, api, id := newGlossary(t, glossaryTemplate)
	_, glossary, _ := strings.Cut(id, "|")
	_, err := NewGlossaryTerm(api).Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(termTemplate, map[string]any{
		"GlossaryIdentifier": glossary, "TermRelations": nil,
	}), ClientToken: "term-1"})
	require.NoError(t, err)

	err = h.Delete(t.Context(), testRegion, id)
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "while it has terms")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict, "UCP answers 409, and the caller deletes the terms first")
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusEnabled, properties["Status"], "a delete AWS rejects enables the glossary again")

	api.errs["UpdateGlossary"] = errors.New("connection reset")
	err = h.Delete(t.Context(), testRegion, id)
	require.ErrorContains(t, err, "connection reset")
	require.Equal(t, 1, api.calls["DeleteGlossary"], "a glossary the handler couldn't disable isn't deleted")

	api.errs["UpdateGlossary"] = nil
	restoreFails := &failingRestore{fakeAPI: api}
	err = NewGlossary(restoreFails).Delete(t.Context(), testRegion, id)
	require.Contains(t, requireFailure(t, err, native.OutcomePartial, false), "so it stays disabled")
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict)

	err = h.Delete(t.Context(), testRegion, id)
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "while it has terms")
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusDisabled, properties["Status"], "a glossary that was disabled stays so")

	api.store.Remove(termType, api.store.List(termType)[0])
	enabled := with(glossaryTemplate, map[string]any{"Status": nil})
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, properties, enabled)))
	api.errs["DeleteGlossary"] = errors.New("connection reset")
	err = h.Delete(t.Context(), testRegion, id)
	require.ErrorContains(t, err, "connection reset")
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have deleted the glossary")
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusDisabled, properties["Status"], "a delete that may have reached AWS leaves the glossary disabled")
	api.errs["DeleteGlossary"] = nil
	require.NoError(t, h.Delete(t.Context(), testRegion, id))
	_, err = h.Progress(t.Context(), testRegion, id, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, id), native.ErrNotFound)
	_ = requireFailure(t, h.Delete(t.Context(), testRegion, "x|y"), native.OutcomeRejected, true)
}

// failingRestore fails a call that enables a glossary or a term, as when AWS throttles the call that enables it again
// after a delete AWS rejected.
type failingRestore struct {
	*fakeAPI
}

func (f *failingRestore) UpdateGlossary(ctx context.Context, in *datazone.UpdateGlossaryInput, opts ...func(*datazone.Options)) (*datazone.UpdateGlossaryOutput, error) {
	if in.Status == types.GlossaryStatusEnabled {
		return nil, errors.New("connection reset")
	}
	return f.fakeAPI.UpdateGlossary(ctx, in, opts...)
}

func (f *failingRestore) UpdateGlossaryTerm(ctx context.Context, in *datazone.UpdateGlossaryTermInput, opts ...func(*datazone.Options)) (*datazone.UpdateGlossaryTermOutput, error) {
	if in.Status == types.GlossaryTermStatusEnabled {
		return nil, errors.New("connection reset")
	}
	return f.fakeAPI.UpdateGlossaryTerm(ctx, in, opts...)
}

func Test_Glossary_ReadAndProgress(t *testing.T) {
	h, api, id := newGlossary(t, glossaryTemplate)
	for _, bad := range []string{"", testDomain, testDomain + "|", "|g1", "dzd|g1", testDomain + "|g.1"} {
		_, err := h.Read(t.Context(), testRegion, bad)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
	}
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true, State: statusEnabled}, progress)
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: statusEnabled, Waiting: "deleted"}, progress)

	api.errs["GetGlossary"] = fault("ThrottlingException", "Rate exceeded")
	_, err = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.ErrorContains(t, err, "ThrottlingException")
	require.False(t, errors.As(err, new(*native.Failure)), "a throttled read leaves the operation waiting")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "can't be listed")
	require.Equal(t, native.ListNone, h.Options().List)
}

// heldBy returns a Held that reports the identifiers as held by another alias.
func heldBy(identifiers ...string) func(context.Context, string) (bool, error) {
	return func(_ context.Context, identifier string) (bool, error) {
		return slices.Contains(identifiers, identifier), nil
	}
}

// Test_Glossary_Find checks that UCP finds a lost create by the domain, project, and name it sent, so a template
// changed since, such as one for another domain, never makes a second glossary, and that it takes a match only when
// AWS answers the create, sent again with its client token, with that glossary.
func Test_Glossary_Find(t *testing.T) {
	require.Equal(t, native.RecoverBySearch, NewGlossary(nil).Options().Recovery)
	require.True(t, NewGlossary(nil).Options().FindMayCreate, "Find sends the create again")
	h, api, id := newGlossary(t, glossaryTemplate)
	lost := native.CreateRequest{Region: testRegion, Properties: glossaryTemplate, ClientToken: "token-1", FromRecord: true}
	found, err := h.Find(t.Context(), lost)
	require.NoError(t, err)
	require.Equal(t, id, found, "AWS answers the create sent again with the glossary it made")
	require.Equal(t, 2, api.calls["CreateGlossary"], "Find sends the create again")
	require.Equal(t, 1, api.store.Count(glossaryType))

	lost.Held = heldBy(id)
	found, err = h.Find(t.Context(), lost)
	require.NoError(t, err)
	require.Empty(t, found, "a glossary another alias holds isn't the lost create's")
	require.Equal(t, 2, api.calls["CreateGlossary"], "Find sends no create when AWS has no match")
	lost.Held = func(context.Context, string) (bool, error) { return false, errors.New("the store is down") }
	_, err = h.Find(t.Context(), lost)
	require.ErrorContains(t, err, "the store is down")
	lost.Held = nil

	for name, properties := range map[string]map[string]any{
		"another project": with(glossaryTemplate, map[string]any{"OwningProjectIdentifier": otherProject}),
		"another name":    with(glossaryTemplate, map[string]any{"Name": "Sales"}),
		"another domain":  with(glossaryTemplate, map[string]any{"DomainIdentifier": testDomainV2}),
	} {
		found, err := h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: "token-1"})
		require.NoError(t, err, name)
		require.Empty(t, found, name)
	}
	_, err = h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(glossaryTemplate, map[string]any{"Name": nil})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	_, err = h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(glossaryTemplate, map[string]any{"UsageRestrictions": "x"})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "ASSET_GOVERNED_TERMS")

	// Search still shows a deleted glossary, which Find reads again and leaves out.
	require.NoError(t, h.Delete(t.Context(), testRegion, id))
	found, err = h.Find(t.Context(), lost)
	require.NoError(t, err)
	require.Empty(t, found)

	// Another writer makes a glossary with the lost create's values. AWS answers the lost create's token with the
	// deleted glossary, so this one isn't the create's.
	other, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: glossaryTemplate, ClientToken: "token-2"})
	require.NoError(t, err)
	found, err = h.Find(t.Context(), lost)
	require.NoError(t, err)
	require.Empty(t, found, "a glossary another writer made with the same values isn't the lost create's")
	require.Equal(t, []string{other}, api.store.List(glossaryType))

	api.errs["GetGlossary"] = fault("ThrottlingException", "Rate exceeded")
	_, err = h.Find(t.Context(), lost)
	require.ErrorContains(t, err, "ThrottlingException")
	api.errs["Search"] = fault("ThrottlingException", "Rate exceeded")
	_, err = h.Find(t.Context(), lost)
	require.ErrorContains(t, err, "ThrottlingException")
}

// Test_Find_Unmanaged checks that a glossary or term with every value of a lost create that never reached AWS, such
// as one made outside Radius, gets a conflict and stays as it is, so neither a PUT nor a DELETE takes it, while a
// lost create's own resource, changed since, is still found.
func Test_Find_Unmanaged(t *testing.T) {
	g, glossaryAPI, glossary := newGlossary(t, glossaryTemplate)
	terms, termAPI, term := newTerm(t, termTemplate)
	for name, tc := range map[string]struct {
		handler    native.Finder
		api        *fakeAPI
		typeName   string
		properties map[string]any
		mine       string
		change     map[string]any
	}{
		"glossary": {g, glossaryAPI, glossaryType, glossaryTemplate, glossary, map[string]any{"Description": "Changed outside Radius"}},
		"term":     {terms, termAPI, termType, termTemplate, term, map[string]any{"ShortDescription": "Changed outside Radius"}},
	} {
		t.Run(name, func(t *testing.T) {
			before := tc.api.store.Resource(tc.typeName, tc.mine)
			lost := native.CreateRequest{Region: testRegion, Properties: tc.properties, ClientToken: "token-lost", FromRecord: true}
			_, err := tc.handler.Find(t.Context(), lost)
			require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "an interrupted create of this resource didn't make")
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.True(t, failure.Conflict)
			require.Equal(t, []string{tc.mine}, tc.api.store.List(tc.typeName), "Find makes nothing")
			require.Equal(t, before, tc.api.store.Resource(tc.typeName, tc.mine), "Find changes nothing")

			tc.api.store.Put(tc.typeName, tc.mine, with(before, tc.change))
			lost.ClientToken = "token-1"
			found, err := tc.handler.Find(t.Context(), lost)
			require.NoError(t, err)
			require.Equal(t, tc.mine, found, "the lost create's resource is found, even with values changed since")
		})
	}
}

// Test_Glossary_DeleteToken checks that a delete enables the glossary again when AWS rejects it, if the glossary was
// enabled before the delete's first call, even after an attempt that disabled it and stopped, as when UCP restarts.
func Test_Glossary_DeleteToken(t *testing.T) {
	h, api, id := newGlossary(t, glossaryTemplate)
	_, glossary, _ := strings.Cut(id, "|")
	_, err := NewGlossaryTerm(api).Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "term-1", Properties: with(termTemplate, map[string]any{
		"GlossaryIdentifier": glossary, "TermRelations": nil,
	})})
	require.NoError(t, err)

	token, err := h.DeleteToken(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusEnabled, token)

	// The first attempt disabled the glossary, and UCP stopped before it learned how the delete ended.
	read, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, read, with(glossaryTemplate, map[string]any{"Status": statusDisabled}))))
	err = h.DeleteWithToken(t.Context(), testRegion, id, token)
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "while it has terms")
	read, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusEnabled, read["Status"], "the glossary was enabled before the delete, so it is enabled again")

	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, read, with(glossaryTemplate, map[string]any{"Status": statusDisabled}))))
	token, err = h.DeleteToken(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusDisabled, token)
	_ = requireFailure(t, h.DeleteWithToken(t.Context(), testRegion, id, token), native.OutcomeRejected, true)
	read, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, statusDisabled, read["Status"], "a glossary that was disabled before the delete stays so")

	token, err = h.DeleteToken(t.Context(), testRegion, testDomain+"|gmissing")
	require.NoError(t, err)
	require.Empty(t, token, "UCP saves no token for a glossary AWS doesn't have")
	_, err = h.DeleteToken(t.Context(), testRegion, "gmissing")
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	api.errs["GetGlossary"] = fault("ThrottlingException", "Rate exceeded")
	_, err = h.DeleteToken(t.Context(), testRegion, id)
	require.ErrorContains(t, err, "ThrottlingException")
	_ = requireFailure(t, h.DeleteWithToken(t.Context(), testRegion, "gmissing", ""), native.OutcomeRejected, true)
}

// Test_Glossary_UnmanagedDescription checks that an update of a glossary whose description the template never set,
// such as one set outside Radius, keeps it, while a template that removes the description it set gets 400.
func Test_Glossary_UnmanagedDescription(t *testing.T) {
	h, api, id := newGlossary(t, glossaryTemplate)
	current, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	unmanaged := with(glossaryTemplate, map[string]any{"Description": nil, "Name": "sales-2026"})
	request := native.UpdateRequest{Region: testRegion, Identifier: id, Current: current, Desired: unmanaged, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationReplace, Path: "/Name", Value: "sales-2026"},
	}}
	require.NoError(t, h.Update(t.Context(), request))
	current, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, "Sales terms", current["Description"])
	require.Equal(t, "sales-2026", current["Name"])

	request.Patch = append(request.Patch, jsondiff.Operation{Type: jsondiff.OperationRemove, Path: "/Description"})
	require.Contains(t, requireFailure(t, h.Update(t.Context(), request), native.OutcomeRejected, true), "AWS has no call that removes it")
	require.Equal(t, 1, api.calls["UpdateGlossary"])
}

// noisySearch answers Search with each item twice, and with an item of another name and another kind, as a search
// that matches loosely or shows a resource on two pages may.
type noisySearch struct {
	*fakeAPI
}

func (n *noisySearch) Search(ctx context.Context, in *datazone.SearchInput, opts ...func(*datazone.Options)) (*datazone.SearchOutput, error) {
	out, err := n.fakeAPI.Search(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	items := slices.Clone(out.Items)
	items = append(items, out.Items...)
	items = append(items,
		&types.SearchInventoryResultItemMemberGlossaryItem{Value: types.GlossaryItem{Id: aws.String("gother"), Name: aws.String("other")}},
		&types.SearchInventoryResultItemMemberGlossaryTermItem{Value: types.GlossaryTermItem{Id: aws.String("tother"), Name: aws.String("other")}},
		&types.SearchInventoryResultItemMemberAssetItem{},
	)
	out.Items = items
	return out, nil
}

// Test_Find_NoisySearch checks that Find counts a resource Search shows twice once, and leaves out what isn't a match.
func Test_Find_NoisySearch(t *testing.T) {
	_, api, glossary := newGlossary(t, glossaryTemplate)
	found, err := NewGlossary(&noisySearch{api}).Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: glossaryTemplate, ClientToken: "token-1"})
	require.NoError(t, err)
	require.Equal(t, glossary, found)

	_, termAPI, term := newTerm(t, termTemplate)
	found, err = NewGlossaryTerm(&noisySearch{termAPI}).Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: termTemplate, ClientToken: "token-1"})
	require.NoError(t, err)
	require.Equal(t, term, found)
}

// beforeCreate runs hook before each create a Find sends again, as another writer that changes AWS between Find's
// search and that create.
type beforeCreate struct {
	*fakeAPI
	hook func()
}

func (b *beforeCreate) CreateGlossary(ctx context.Context, in *datazone.CreateGlossaryInput, opts ...func(*datazone.Options)) (*datazone.CreateGlossaryOutput, error) {
	b.hook()
	return b.fakeAPI.CreateGlossary(ctx, in, opts...)
}

func (b *beforeCreate) CreateGlossaryTerm(ctx context.Context, in *datazone.CreateGlossaryTermInput, opts ...func(*datazone.Options)) (*datazone.CreateGlossaryTermOutput, error) {
	b.hook()
	return b.fakeAPI.CreateGlossaryTerm(ctx, in, opts...)
}

// Test_Find_Resend checks how Find goes by AWS's answer to the create it sends again: a glossary or term AWS makes
// then, because the match was deleted after Find read it, is the create's, and an error of the create or of the read
// after it keeps UCP from taking anything.
func Test_Find_Resend(t *testing.T) {
	_, glossaryAPI, glossary := newGlossary(t, glossaryTemplate)
	_, termAPI, term := newTerm(t, termTemplate)
	for name, tc := range map[string]struct {
		finder     func(api *beforeCreate) native.Finder
		api        *fakeAPI
		typeName   string
		properties map[string]any
		other      string
		create     string
		read       string
	}{
		"glossary": {func(api *beforeCreate) native.Finder { return NewGlossary(api) }, glossaryAPI, glossaryType, glossaryTemplate, glossary, "CreateGlossary", "GetGlossary"},
		"term":     {func(api *beforeCreate) native.Finder { return NewGlossaryTerm(api) }, termAPI, termType, termTemplate, term, "CreateGlossaryTerm", "GetGlossaryTerm"},
	} {
		t.Run(name, func(t *testing.T) {
			api := &beforeCreate{fakeAPI: tc.api}
			lost := native.CreateRequest{Region: testRegion, Properties: tc.properties, ClientToken: "token-lost", FromRecord: true}

			api.hook = func() { tc.api.errs[tc.create] = fault("ThrottlingException", "Rate exceeded") }
			_, err := tc.finder(api).Find(t.Context(), lost)
			require.ErrorContains(t, err, "ThrottlingException")
			delete(tc.api.errs, tc.create)

			// Another writer deletes its match after Find read it, so the create Find sends again makes the resource.
			api.hook = func() { tc.api.remove(tc.typeName, tc.other) }
			lost.ClientToken = "token-race-1"
			found, err := tc.finder(api).Find(t.Context(), lost)
			require.NoError(t, err)
			require.Equal(t, tc.api.store.List(tc.typeName), []string{found}, "the resource the create made when sent again is the create's")
			require.NotEqual(t, tc.other, found)

			api.hook = func() {
				tc.api.errs[tc.read] = fault("ThrottlingException", "Rate exceeded")
				tc.api.remove(tc.typeName, found)
			}
			lost.ClientToken = "token-race-2"
			_, err = tc.finder(api).Find(t.Context(), lost)
			require.ErrorContains(t, err, "ThrottlingException", "the read of what the create returned fails")
			delete(tc.api.errs, tc.read)
		})
	}
}

// renamedSearch answers Search with every item named name, as a search index that still has an old name may.
type renamedSearch struct {
	*fakeAPI
	name string
}

func (r *renamedSearch) Search(ctx context.Context, in *datazone.SearchInput, opts ...func(*datazone.Options)) (*datazone.SearchOutput, error) {
	in.Filters = nil
	out, err := r.fakeAPI.Search(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	for _, item := range out.Items {
		switch v := item.(type) {
		case *types.SearchInventoryResultItemMemberGlossaryItem:
			v.Value.Name = aws.String(r.name)
		case *types.SearchInventoryResultItemMemberGlossaryTermItem:
			v.Value.Name = aws.String(r.name)
		}
	}
	return out, nil
}

// Test_Find_ReadBack checks that Find reads each match again and goes by what the read returns: a resource Search
// still shows under an old name isn't a match.
func Test_Find_ReadBack(t *testing.T) {
	restricted := with(glossaryTemplate, map[string]any{"DomainIdentifier": testDomainV2, "UsageRestrictions": []any{"ASSET_GOVERNED_TERMS"}})
	h, api, id := newGlossary(t, restricted)
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "token-2", Properties: with(restricted, map[string]any{"Name": "finance"})})
	require.NoError(t, err)
	found, err := NewGlossary(&renamedSearch{fakeAPI: api, name: "sales"}).Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: restricted, ClientToken: "token-1", FromRecord: true})
	require.NoError(t, err)
	require.Equal(t, id, found)

	terms, termAPI, term := newTerm(t, with(termTemplate, map[string]any{"TermRelations": nil}))
	_, err = terms.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "token-2", Properties: with(termTemplate, map[string]any{"Name": "cost", "TermRelations": nil})})
	require.NoError(t, err)
	found, err = NewGlossaryTerm(&renamedSearch{fakeAPI: termAPI, name: "revenue"}).Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(termTemplate, map[string]any{"TermRelations": nil}), ClientToken: "token-1", FromRecord: true})
	require.NoError(t, err)
	require.Equal(t, term, found)
}

// losingAPI is a fake whose next create, while lose is set, fails with a server error, as a create whose outcome UCP
// doesn't learn. When reached is true, AWS made the resource before the error.
type losingAPI struct {
	*fakeAPI
	lose    bool
	reached bool
}

// lost returns the error of a create UCP lost, after the create when reached is true.
func (l *losingAPI) lost(create func() error) error {
	l.lose = false
	if l.reached {
		if err := create(); err != nil {
			return err
		}
	}
	return &smithy.GenericAPIError{Code: "InternalServerException", Message: "the response was lost", Fault: smithy.FaultServer}
}

func (l *losingAPI) CreateGlossary(ctx context.Context, in *datazone.CreateGlossaryInput, opts ...func(*datazone.Options)) (*datazone.CreateGlossaryOutput, error) {
	if !l.lose {
		return l.fakeAPI.CreateGlossary(ctx, in, opts...)
	}
	return nil, l.lost(func() error {
		_, err := l.fakeAPI.CreateGlossary(ctx, in, opts...)
		return err
	})
}

func (l *losingAPI) CreateGlossaryTerm(ctx context.Context, in *datazone.CreateGlossaryTermInput, opts ...func(*datazone.Options)) (*datazone.CreateGlossaryTermOutput, error) {
	if !l.lose {
		return l.fakeAPI.CreateGlossaryTerm(ctx, in, opts...)
	}
	return nil, l.lost(func() error {
		_, err := l.fakeAPI.CreateGlossaryTerm(ctx, in, opts...)
		return err
	})
}

// Test_LostCreate_Unmanaged deploys a glossary and a term whose create UCP loses, through UCP's controllers and worker.
// When the create never reached AWS and another writer then made one with the same values, a PUT gets 409, and a
// DELETE removes only the record, and both leave it as it is. When the create reached AWS, a DELETE finds and deletes what it made.
func Test_LostCreate_Unmanaged(t *testing.T) {
	for name, tc := range map[string]struct {
		suite      nativetest.Suite
		newAPI     func(store *awsfake.CloudControl) *fakeAPI
		handler    func(api *losingAPI) native.Handler
		properties map[string]any
	}{
		"glossary": {glossarySuite(t), newFakeAPI, func(api *losingAPI) native.Handler { return NewGlossary(api) }, glossaryTemplate},
		"term":     {termSuite(t), newTermAPI, func(api *losingAPI) native.Handler { return NewGlossaryTerm(api) }, termTemplate},
	} {
		deploy := func(t *testing.T, reached bool) (*nativetest.Deployment, *losingAPI) {
			var api *losingAPI
			s := tc.suite
			s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
				api = &losingAPI{fakeAPI: tc.newAPI(store), lose: true, reached: reached}
				return tc.handler(api)
			}
			d := nativetest.NewDeployment(t, s)
			status, identifier := d.Put(tc.properties)
			require.GreaterOrEqual(t, status, http.StatusInternalServerError)
			require.Empty(t, identifier, "UCP doesn't know what the create made")
			return d, api
		}

		t.Run(name+" made outside Radius", func(t *testing.T) {
			d, api := deploy(t, false)
			require.Empty(t, api.store.List(tc.suite.TypeName), "the create never reached AWS")
			outside, err := tc.handler(&losingAPI{fakeAPI: api.fakeAPI}).Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: tc.properties, ClientToken: "outside"})
			require.NoError(t, err)
			before := api.store.Resource(tc.suite.TypeName, outside)

			status, _ := d.Put(tc.properties)
			require.Equal(t, http.StatusConflict, status)
			require.Equal(t, []string{outside}, api.store.List(tc.suite.TypeName), "the PUT takes nothing and makes nothing")
			require.Equal(t, before, api.store.Resource(tc.suite.TypeName, outside), "the PUT changes nothing")

			require.Equal(t, http.StatusNoContent, d.Delete())
			require.Equal(t, []string{outside}, api.store.List(tc.suite.TypeName))
			require.Equal(t, before, api.store.Resource(tc.suite.TypeName, outside), "the DELETE leaves it as it is")
			// The record is gone, so a PUT sends a new create, which AWS rejects because the name is taken, rather than
			// finding the interrupted one.
			status, identifier := d.Put(tc.properties)
			require.Equal(t, http.StatusBadRequest, status)
			require.Empty(t, identifier, "UCP keeps no record of a create AWS rejected")
			require.Equal(t, before, api.store.Resource(tc.suite.TypeName, outside))
		})

		t.Run(name+" made by the lost create", func(t *testing.T) {
			d, api := deploy(t, true)
			require.Len(t, api.store.List(tc.suite.TypeName), 1, "the create reached AWS")
			d.Remove()
			require.Empty(t, api.store.List(tc.suite.TypeName), "the DELETE finds and deletes what the lost create made")
		})

		t.Run(name+" deployed again after the lost create", func(t *testing.T) {
			d, api := deploy(t, true)
			made := api.store.List(tc.suite.TypeName)
			status, identifier := d.Put(tc.properties)
			require.Less(t, status, http.StatusBadRequest)
			require.Equal(t, made, []string{identifier}, "the PUT finds what the lost create made")
		})
	}
}

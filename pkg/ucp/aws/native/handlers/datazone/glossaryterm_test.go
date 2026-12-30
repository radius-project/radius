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
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	// testGlossary and otherGlossary are glossaries of testDomain, and testKind and otherKind terms of the domain
	// that a term can relate to.
	testGlossary  = "gsales"
	otherGlossary = "gfinance"
	testKind      = "tmetric"
	otherKind     = "tmeasure"
)

// newTermAPI returns a fake with testGlossary and otherGlossary in store, and the terms testKind and otherKind, which
// the fake keeps outside store, so the suite counts only the terms the handler makes.
func newTermAPI(store *awsfake.CloudControl) *fakeAPI {
	for id, name := range map[string]string{testGlossary: "sales", otherGlossary: "finance"} {
		store.Put(glossaryType, testDomain+"|"+id, map[string]any{
			"DomainIdentifier": testDomain, "Id": id, "OwningProjectIdentifier": testProject, "Name": name, "Status": statusEnabled,
		})
	}
	f := newFakeAPI(store)
	f.kinds[testDomain+"|"+testKind] = true
	f.kinds[testDomain+"|"+otherKind] = true
	return f
}

// termTemplate is a template for a term of testGlossary.
var termTemplate = map[string]any{
	"DomainIdentifier":   testDomain,
	"GlossaryIdentifier": testGlossary,
	"Name":               "revenue",
	"ShortDescription":   "Money earned",
	"LongDescription":    "Money the business earns from sales",
	"Status":             statusEnabled,
	"TermRelations":      map[string]any{"IsA": []any{testKind, otherKind}},
}

// termSuite returns the suite for the handler.
func termSuite(t *testing.T) nativetest.Suite {
	return nativetest.Suite{
		TypeName:    termType,
		Schema:      readSchema(t, "aws-datazone-glossaryterm.json"),
		Metadata:    readSchema(t, "aws-datazone-glossaryterm.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			return NewGlossaryTerm(newTermAPI(store))
		},
		IdentifierProperty: "Id",
		Properties:         termTemplate,
		Changed: with(termTemplate, map[string]any{
			"GlossaryIdentifier": otherGlossary,
			"Name":               "income",
			"ShortDescription":   "Money in",
			"Status":             statusDisabled,
			"TermRelations":      map[string]any{"Classifies": []any{otherKind}},
		}),
		CreateOnlyChange:     with(termTemplate, map[string]any{"DomainIdentifier": testDomainV2}),
		Removable:            "TermRelations",
		IdentifierProperties: splitProperties,
		OtherForm:            map[string]any{"TermRelations": map[string]any{"IsA": []any{otherKind, testKind}}},
		Invalid: []map[string]any{
			with(termTemplate, map[string]any{"GlossaryIdentifier": "g.1"}),
			with(termTemplate, map[string]any{"Name": long(257)}),
			with(termTemplate, map[string]any{"ShortDescription": long(1025)}),
			with(termTemplate, map[string]any{"LongDescription": long(4097)}),
			with(termTemplate, map[string]any{"Status": "Disabled"}),
			with(termTemplate, map[string]any{"TermRelations": []any{testKind}}),
			with(termTemplate, map[string]any{"TermRelations": map[string]any{"IsA": testKind}}),
			with(termTemplate, map[string]any{"TermRelations": map[string]any{"IsA": []any{testKind, testKind}}}),
			with(termTemplate, map[string]any{"TermRelations": map[string]any{"IsA": []any{"t.1"}}}),
			with(termTemplate, map[string]any{"TermRelations": map[string]any{"PartOf": []any{testKind}}}),
			with(termTemplate, map[string]any{"TermRelations": map[string]any{"IsA": []any{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}}}),
		},
		InvalidUpdate: []map[string]any{
			with(termTemplate, map[string]any{"ShortDescription": nil}),
			with(termTemplate, map[string]any{"LongDescription": nil}),
		},
		EmptyRejected: []string{"DomainIdentifier", "GlossaryIdentifier", "Name", "ShortDescription", "LongDescription", "Status"},
		API:           termAPI,
	}
}

func Test_Suite_GlossaryTerm(t *testing.T) {
	nativetest.Run(t, termSuite(t))
}

// newTerm returns a term handler, its fake, and the identifier of a term it made from properties.
func newTerm(t *testing.T, properties map[string]any) (*GlossaryTerm, *fakeAPI, string) {
	api := newTermAPI(awsfake.NewCloudControl())
	h := NewGlossaryTerm(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties, ClientToken: "token-1"})
	require.NoError(t, err)
	return h, api, id
}

func Test_GlossaryTerm_Create(t *testing.T) {
	h, api, id := newTerm(t, termTemplate)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, with(termTemplate, map[string]any{"Id": strings.TrimPrefix(id, testDomain+"|")}), properties)

	again, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: termTemplate, ClientToken: "token-1"})
	require.NoError(t, err)
	require.Equal(t, id, again, "a create sent again with the same token returns the first term")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(termTemplate, map[string]any{"Name": "cost"}), ClientToken: "token-1"})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "made the glossary term with other values")

	// Empty lists name no terms, so the create sends no relations.
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "token-2", Properties: with(termTemplate, map[string]any{
		"Name": "cost", "Status": nil, "TermRelations": map[string]any{"IsA": []any{}, "Classifies": []any{}},
	})})
	require.NoError(t, err)
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.NotContains(t, properties, "TermRelations")
	require.Equal(t, statusEnabled, properties["Status"])

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "token-3", Properties: with(termTemplate, map[string]any{"GlossaryIdentifier": nil})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "token-6", Properties: with(termTemplate, map[string]any{"Name": ""})})
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "token-4", FromRecord: true, Properties: with(termTemplate, map[string]any{"TermRelations": "x"})})
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "token-5", Properties: with(termTemplate, map[string]any{"GlossaryIdentifier": "gmissing"})})
	require.ErrorContains(t, err, notFoundCode, "AWS's answer for a glossary it doesn't have stands")
	require.Equal(t, 5, api.calls["CreateGlossaryTerm"], "a template the handler rejects is never sent")
}

func Test_GlossaryTerm_Update(t *testing.T) {
	h, api, id := newTerm(t, termTemplate)
	current, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, current, termTemplate)))
	require.Zero(t, api.calls["UpdateGlossaryTerm"], "an update that changes nothing sends nothing")
	for _, name := range termDescriptions {
		err := h.Update(t.Context(), updateRequest(t, id, current, with(termTemplate, map[string]any{name: nil})))
		require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), name)
	}
	err = h.Update(t.Context(), updateRequest(t, id, current, with(termTemplate, map[string]any{"Status": "on"})))
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	require.Zero(t, api.calls["UpdateGlossaryTerm"], "a template the handler rejects is never sent")

	moved := with(termTemplate, map[string]any{"GlossaryIdentifier": otherGlossary, "Status": statusDisabled, "TermRelations": map[string]any{"Classifies": []any{testKind}}})
	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, current, moved)))
	current, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, with(moved, map[string]any{"Id": current["Id"]}), current, "the relations replace the term's as a whole")

	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, current, with(moved, map[string]any{"Status": nil, "TermRelations": nil}))))
	current, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.NotContains(t, current, "TermRelations", "a template without relations removes them")
	require.Equal(t, statusEnabled, current["Status"], "a template without Status enables the term, as AWS does")

	err = h.Update(t.Context(), updateRequest(t, testDomain+"|tmissing", current, with(moved, map[string]any{"Name": "cost"})))
	require.ErrorIs(t, err, native.ErrNotFound)
	err = h.Update(t.Context(), updateRequest(t, "tmissing", current, with(moved, map[string]any{"Name": "cost"})))
	_ = requireFailure(t, err, native.OutcomeRejected, true)
}

func Test_GlossaryTerm_Delete(t *testing.T) {
	h, api, kind := newTerm(t, with(termTemplate, map[string]any{"TermRelations": nil}))
	_, kindID, _ := strings.Cut(kind, "|")
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "token-2", Properties: with(termTemplate, map[string]any{
		"Name": "cost", "TermRelations": map[string]any{"IsA": []any{kindID}},
	})})
	require.NoError(t, err)

	require.ErrorContains(t, h.Delete(t.Context(), testRegion, kind), "is referenced by")
	properties, err := h.Read(t.Context(), testRegion, kind)
	require.NoError(t, err)
	require.Equal(t, statusEnabled, properties["Status"], "a delete AWS rejects enables the term again")

	err = NewGlossaryTerm(&failingRestore{fakeAPI: api}).Delete(t.Context(), testRegion, kind)
	require.Contains(t, requireFailure(t, err, native.OutcomePartial, false), "so it stays disabled")

	api.errs["UpdateGlossaryTerm"] = errors.New("connection reset")
	require.ErrorContains(t, h.Delete(t.Context(), testRegion, kind), "is referenced by", "a disabled term isn't disabled again")
	api.errs["UpdateGlossaryTerm"] = nil

	related := api.store.List(termType)
	for _, id := range related {
		if id != kind {
			api.store.Remove(termType, id)
		}
	}
	require.NoError(t, h.Delete(t.Context(), testRegion, kind))
	_, err = h.Progress(t.Context(), testRegion, kind, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, kind), native.ErrNotFound)
	_ = requireFailure(t, h.Delete(t.Context(), testRegion, "x|y"), native.OutcomeRejected, true)
}

func Test_GlossaryTerm_ReadAndProgress(t *testing.T) {
	h, api, id := newTerm(t, termTemplate)
	_, err := h.Read(t.Context(), testRegion, testDomain+"|t.1")
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true, State: statusEnabled}, progress)
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: statusEnabled, Waiting: "deleted"}, progress)

	api.errs["GetGlossaryTerm"] = fault("ThrottlingException", "Rate exceeded")
	_, err = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.ErrorContains(t, err, "ThrottlingException")
	require.False(t, errors.As(err, new(*native.Failure)), "a throttled read leaves the operation waiting")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "can't be listed")
}

// roundTripper answers HTTP requests with a function.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// sdkTransport returns the config of a DataZone client whose calls answer gives the status and JSON body of, by the
// HTTP method and how many calls with it came before, and the calls by method. The SDK retries a call once, at once.
func sdkTransport(answer func(method string, n int) (int, string)) (aws.Config, map[string]int) {
	calls := map[string]int{}
	transport := roundTripper(func(req *http.Request) (*http.Response, error) {
		status, body := answer(req.Method, calls[req.Method])
		calls[req.Method]++
		header := http.Header{"Content-Type": {"application/json"}}
		if status >= http.StatusBadRequest {
			var e struct{ Type string }
			_ = json.Unmarshal([]byte(body), &e)
			header.Set("X-Amzn-Errortype", e.Type)
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return aws.Config{
		Region:      testRegion,
		Credentials: credentials.NewStaticCredentialsProvider("AKIATEST", "test", ""),
		HTTPClient:  &http.Client{Transport: transport},
		APIOptions:  []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: func() aws.Retryer {
			return awsretry.NewStandard(func(o *awsretry.StandardOptions) {
				o.MaxAttempts = 2
				o.Backoff = awsretry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			})
		},
	}, calls
}

// Test_GlossaryTerm_DeleteRetried checks that a delete whose first attempt may have reached AWS keeps the term
// disabled, even when AWS rejects the SDK's retry, and that a delete AWS rejected at once enables it again.
func Test_GlossaryTerm_DeleteRetried(t *testing.T) {
	term := `{"domainId":"` + testDomain + `","glossaryId":"gsales","id":"t1","name":"revenue","status":"ENABLED"}`
	referenced := `{"Type":"ValidationException","message":"Glossary term 't1' is referenced by these glossary terms: t2."}`
	for name, tc := range map[string]struct {
		deletes  []int
		outcome  native.Outcome
		restored bool
	}{
		"rejected at once":           {deletes: []int{http.StatusBadRequest}, outcome: native.OutcomeRejected, restored: true},
		"rejected after a lost call": {deletes: []int{http.StatusInternalServerError, http.StatusBadRequest}, outcome: native.OutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, calls := sdkTransport(func(method string, n int) (int, string) {
				switch method {
				case http.MethodDelete:
					if tc.deletes[n] == http.StatusInternalServerError {
						return tc.deletes[n], `{"Type":"InternalServerException","message":"m"}`
					}
					return tc.deletes[n], referenced
				}
				return http.StatusOK, term
			})
			err := NewGlossaryTerm(datazone.NewFromConfig(cfg)).Delete(t.Context(), testRegion, testDomain+"|t1")
			var failure *native.Failure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.outcome, failure.Outcome, failure.Message)
			require.Equal(t, len(tc.deletes), calls[http.MethodDelete])
			restores := map[bool]int{true: 2, false: 1}[tc.restored]
			require.Equal(t, restores, calls[http.MethodPatch], "the handler enables the term again only when AWS kept it")
		})
	}
}

// Test_GlossaryTerm_Find checks that UCP finds a lost create by the glossary and name it sent, reading every page of
// the glossary's terms, and takes a match only when AWS answers the create, sent again with its client token, with
// that term.
func Test_GlossaryTerm_Find(t *testing.T) {
	require.Equal(t, native.RecoverBySearch, NewGlossaryTerm(nil).Options().Recovery)
	require.True(t, NewGlossaryTerm(nil).Options().FindMayCreate, "Find sends the create again")
	h, api, id := newTerm(t, termTemplate)
	for i := range 2 * maxSearchResults {
		_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: fmt.Sprint("filler-", i), Properties: with(termTemplate, map[string]any{
			"Name": fmt.Sprint("a", i), "TermRelations": nil,
		})})
		require.NoError(t, err)
	}
	lost := native.CreateRequest{Region: testRegion, Properties: termTemplate, ClientToken: "token-1", FromRecord: true}
	api.calls = map[string]int{}
	found, err := h.Find(t.Context(), lost)
	require.NoError(t, err)
	require.Equal(t, id, found, "AWS answers the create sent again with the term it made")
	require.Equal(t, 3, api.calls["Search"], "Find reads every page")
	require.Equal(t, 1, api.calls["CreateGlossaryTerm"], "Find sends the create again")

	lost.Held = heldBy(id)
	found, err = h.Find(t.Context(), lost)
	require.NoError(t, err)
	require.Empty(t, found, "a term another alias holds isn't the lost create's")
	require.Equal(t, 1, api.calls["CreateGlossaryTerm"], "Find sends no create when AWS has no match")
	lost.Held = func(context.Context, string) (bool, error) { return false, errors.New("the store is down") }
	_, err = h.Find(t.Context(), lost)
	require.ErrorContains(t, err, "the store is down")
	lost.Held = nil

	found, err = h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(termTemplate, map[string]any{"GlossaryIdentifier": otherGlossary}), ClientToken: "token-1"})
	require.NoError(t, err)
	require.Empty(t, found, "a term of another glossary isn't the lost create's")
	_, err = h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(termTemplate, map[string]any{"Name": nil})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	_, err = h.Find(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(termTemplate, map[string]any{"TermRelations": "x"})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "TermRelations")

	require.NoError(t, h.Delete(t.Context(), testRegion, id))
	found, err = h.Find(t.Context(), lost)
	require.NoError(t, err)
	require.Empty(t, found, "Search still shows the deleted term, which Find reads again and leaves out")

	// Another writer makes a term with the lost create's values. AWS answers the lost create's token with the deleted
	// term, so this one isn't the create's.
	other, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: termTemplate, ClientToken: "token-2"})
	require.NoError(t, err)
	found, err = h.Find(t.Context(), lost)
	require.NoError(t, err)
	require.Empty(t, found, "a term another writer made with the same values isn't the lost create's")
	require.Contains(t, api.store.List(termType), other)

	api.errs["GetGlossaryTerm"] = fault("ThrottlingException", "Rate exceeded")
	_, err = h.Find(t.Context(), lost)
	require.ErrorContains(t, err, "ThrottlingException")
	api.errs["Search"] = fault("ThrottlingException", "Rate exceeded")
	_, err = h.Find(t.Context(), lost)
	require.ErrorContains(t, err, "ThrottlingException")
}

// Test_GlossaryTerm_DeleteToken checks that a delete enables the term again when AWS rejects it, if the term was
// enabled before the delete's first call, even after an attempt that disabled it and stopped.
func Test_GlossaryTerm_DeleteToken(t *testing.T) {
	h, _, kind := newTerm(t, with(termTemplate, map[string]any{"TermRelations": nil}))
	_, kindID, _ := strings.Cut(kind, "|")
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, ClientToken: "token-2", Properties: with(termTemplate, map[string]any{
		"Name": "cost", "TermRelations": map[string]any{"IsA": []any{kindID}},
	})})
	require.NoError(t, err)
	token, err := h.DeleteToken(t.Context(), testRegion, kind)
	require.NoError(t, err)
	require.Equal(t, statusEnabled, token)

	current, err := h.Read(t.Context(), testRegion, kind)
	require.NoError(t, err)
	require.NoError(t, h.Update(t.Context(), updateRequest(t, kind, current, with(termTemplate, map[string]any{"TermRelations": nil, "Status": statusDisabled}))))
	require.ErrorContains(t, h.DeleteWithToken(t.Context(), testRegion, kind, token), "is referenced by")
	current, err = h.Read(t.Context(), testRegion, kind)
	require.NoError(t, err)
	require.Equal(t, statusEnabled, current["Status"], "the term was enabled before the delete, so it is enabled again")

	token, err = h.DeleteToken(t.Context(), testRegion, testDomain+"|tmissing")
	require.NoError(t, err)
	require.Empty(t, token)
	_, err = h.DeleteToken(t.Context(), testRegion, "tmissing")
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	_ = requireFailure(t, h.DeleteWithToken(t.Context(), testRegion, "tmissing", ""), native.OutcomeRejected, true)
}

// Test_GlossaryTerm_Unmanaged checks that an update keeps the relations and descriptions of a term that the template
// never set, such as ones set outside Radius, and that a removal the patch makes still clears relations or gets 400.
func Test_GlossaryTerm_Unmanaged(t *testing.T) {
	h, api, id := newTerm(t, with(termTemplate, map[string]any{"TermRelations": map[string]any{"IsA": []any{testKind}, "Classifies": []any{otherKind}}}))
	current, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	// The template manages IsA and leaves out ShortDescription and Classifies, which AWS has.
	desired := with(termTemplate, map[string]any{"ShortDescription": nil, "TermRelations": map[string]any{"IsA": []any{otherKind}}})
	request := native.UpdateRequest{Region: testRegion, Identifier: id, Current: current, Desired: desired, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationReplace, Path: "/TermRelations/IsA/0", Value: otherKind},
	}}
	require.NoError(t, h.Update(t.Context(), request))
	current, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"IsA": []any{otherKind}, "Classifies": []any{otherKind}}, current["TermRelations"], "a relation the template never set stays")
	require.Equal(t, "Money earned", current["ShortDescription"])

	request.Current = current
	request.Patch = jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/TermRelations/Classifies"}}
	require.NoError(t, h.Update(t.Context(), request))
	current, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"IsA": []any{otherKind}}, current["TermRelations"], "a relation the patch removes is cleared")

	request.Patch = jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/ShortDescription"}}
	require.Contains(t, requireFailure(t, h.Update(t.Context(), request), native.OutcomeRejected, true), "ShortDescription")
	request.Patch = jsondiff.Patch{{Type: jsondiff.OperationRemove, Path: "/TermRelations/Missing"}}
	require.Contains(t, requireFailure(t, h.Update(t.Context(), request), native.OutcomeRejected, false), "doesn't apply")
	request.Patch = jsondiff.Patch{{Type: jsondiff.OperationAdd, Path: "/TermRelations/IsA/-", Value: "t.bad"}}
	_ = requireFailure(t, h.Update(t.Context(), request), native.OutcomeRejected, true)
	require.Equal(t, 2, api.calls["UpdateGlossaryTerm"])
}

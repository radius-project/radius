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
	"errors"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// assetTypeTemplate is a template for an asset type of testDomain.
var assetTypeTemplate = map[string]any{
	"DomainIdentifier":        testDomain,
	"Name":                    "SalesReport",
	"OwningProjectIdentifier": testProject,
	"Description":             "A sales report",
	"FormsInput": map[string]any{
		"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4", "Required": true},
		"GlueTable":   map[string]any{"TypeIdentifier": "amazon.datazone.GlueTableFormType", "TypeRevision": "13"},
	},
}

const assetTypeTestID = testDomain + "|SalesReport"

// formsTemplate returns assetTypeTemplate with the forms.
func formsTemplate(forms map[string]any) map[string]any {
	return with(assetTypeTemplate, map[string]any{"FormsInput": forms})
}

func Test_Suite_AssetType(t *testing.T) {
	nativetest.Run(t, assetTypeSuite(t))
}

// assetTypeSuite returns the suite for the handler.
func assetTypeSuite(t *testing.T) nativetest.Suite {
	return nativetest.Suite{
		TypeName:    assetTypeType,
		Schema:      readSchema(t, "aws-datazone-assettype.json"),
		Metadata:    readSchema(t, "aws-datazone-assettype.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			return NewAssetType(newFakeAPI(store))
		},
		Properties: assetTypeTemplate,
		Identifier: assetTypeTestID,
		Changed: with(assetTypeTemplate, map[string]any{
			"OwningProjectIdentifier": otherProject,
			"Description":             "A weekly sales report",
			"FormsInput":              map[string]any{"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "3"}},
		}),
		CreateOnlyChange: with(assetTypeTemplate, map[string]any{"Name": "SalesSummary"}),
		Removable:        "Description",
		IdentifierProperties: func(identifier string) map[string]any {
			p := splitProperties(identifier)
			return map[string]any{"DomainIdentifier": p["DomainIdentifier"], "Name": p["Id"]}
		},
		Invalid: []map[string]any{
			with(assetTypeTemplate, map[string]any{"Name": "S"}),
			with(assetTypeTemplate, map[string]any{"Name": "Sales.Report"}),
			with(assetTypeTemplate, map[string]any{"Name": "1Report"}),
			with(assetTypeTemplate, map[string]any{"Name": "__"}),
			with(assetTypeTemplate, map[string]any{"Name": "R" + long(231)}),
			with(assetTypeTemplate, map[string]any{"Description": long(2049)}),
			with(assetTypeTemplate, map[string]any{"Description": 5}),
			with(assetTypeTemplate, map[string]any{"OwningProjectIdentifier": "project.1"}),
			formsTemplate(map[string]any{commonForm: map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"}}),
			formsTemplate(map[string]any{"F": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"}}),
			formsTemplate(map[string]any{"F" + long(128): map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"}}),
			formsTemplate(map[string]any{"Suggestions": map[string]any{"TypeIdentifier": ".form", "TypeRevision": "4"}}),
			formsTemplate(map[string]any{"Suggestions": map[string]any{"TypeRevision": "4"}}),
			formsTemplate(map[string]any{"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": long(65)}}),
			formsTemplate(map[string]any{"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4", "Required": "yes"}}),
			formsTemplate(map[string]any{"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4", "Hidden": true}}),
			formsTemplate(map[string]any{"Suggestions": "amazon.datazone.SuggestionFormType"}),
			with(assetTypeTemplate, map[string]any{"FormsInput": []any{}}),
			formsTemplate(map[string]any{
				"F01": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"}, "F02": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"},
				"F03": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"}, "F04": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"},
				"F05": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"}, "F06": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"},
				"F07": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"}, "F08": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"},
				"F09": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"}, "F10": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"},
				"F11": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"},
			}),
		},
		EmptyRejected: []string{"DomainIdentifier", "Name", "OwningProjectIdentifier"},
		API:           assetTypeAPI,
	}
}

// newAssetType returns an asset type handler, its fake, and the identifier of an asset type it made from properties.
func newAssetType(t *testing.T, properties map[string]any) (*AssetType, *fakeAPI, string) {
	api := newFakeAPI(awsfake.NewCloudControl())
	h := NewAssetType(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties})
	require.NoError(t, err)
	return h, api, id
}

func Test_AssetType_Create(t *testing.T) {
	h, api, id := newAssetType(t, assetTypeTemplate)
	require.Equal(t, assetTypeTestID, id)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	want := formsTemplate(map[string]any{
		"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4", "Required": true},
		"GlueTable":   map[string]any{"TypeIdentifier": "amazon.datazone.GlueTableFormType", "TypeRevision": "13", "Required": false},
	})
	require.Equal(t, with(want, map[string]any{"Revision": "1"}), properties, "AWS's form AssetCommonDetailsForm is left out")

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(assetTypeTemplate, map[string]any{"Name": "Bare", "FormsInput": nil, "Description": nil})})
	require.NoError(t, err)
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{}, properties["FormsInput"], "a template without forms sends none, and reads as none")
	require.NotContains(t, properties, "Description")

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(assetTypeTemplate, map[string]any{"OwningProjectIdentifier": nil})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(assetTypeTemplate, map[string]any{"Name": "Sales Report"})})
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, FromRecord: true, Properties: formsTemplate(map[string]any{"F": "x"})})
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: with(assetTypeTemplate, map[string]any{"Name": "Other", "OwningProjectIdentifier": "nosuchproject"})})
	require.ErrorContains(t, err, deniedCode, "AWS's answer for a project the caller can't use stands")
	require.Equal(t, 3, api.calls["CreateAssetType"], "a template the handler rejects is never sent")
}

func Test_AssetType_Update(t *testing.T) {
	h, api, id := newAssetType(t, assetTypeTemplate)
	current, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)

	changed := with(assetTypeTemplate, map[string]any{"Description": nil, "FormsInput": map[string]any{}, "OwningProjectIdentifier": otherProject})
	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, current, changed)))
	current, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, with(changed, map[string]any{"Revision": "2"}), current, "the new revision has only the template's values")

	require.NoError(t, h.Update(t.Context(), updateRequest(t, id, current, changed)))
	require.Equal(t, 2, api.calls["CreateAssetType"], "an update whose revision AWS has, such as one sent again, makes no other revision")

	err = h.Update(t.Context(), updateRequest(t, id, current, formsTemplate(map[string]any{commonForm: map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"}})))
	_ = requireFailure(t, err, native.OutcomeRejected, true)
	err = h.Update(t.Context(), updateRequest(t, id, current, with(assetTypeTemplate, map[string]any{"OwningProjectIdentifier": nil})))
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	err = h.Update(t.Context(), updateRequest(t, testDomain+"|Missing", current, assetTypeTemplate))
	require.ErrorIs(t, err, native.ErrNotFound)
	api.errs["GetAssetType"] = fault("ThrottlingException", "Rate exceeded")
	err = h.Update(t.Context(), updateRequest(t, id, current, assetTypeTemplate))
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled, "UCP answers 429 for a throttled read before the update")
	require.Equal(t, 2, api.calls["CreateAssetType"])
}

// Test_AssetType_SameRevision checks each value sameRevision compares, so an update that changes only that value makes
// a new revision.
func Test_AssetType_SameRevision(t *testing.T) {
	h, _, id := newAssetType(t, assetTypeTemplate)
	latest, err := h.get(t.Context(), testRegion, id)
	require.NoError(t, err)
	input, err := createInput(assetTypeTemplate)
	require.NoError(t, err)
	require.True(t, sameRevision(latest, input))
	for name, template := range map[string]map[string]any{
		"owning project": with(assetTypeTemplate, map[string]any{"OwningProjectIdentifier": otherProject}),
		"description":    with(assetTypeTemplate, map[string]any{"Description": "Other"}),
		"one form fewer": formsTemplate(map[string]any{"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4", "Required": true}}),
		"other form name": formsTemplate(map[string]any{
			"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4", "Required": true},
			"Glue":        map[string]any{"TypeIdentifier": "amazon.datazone.GlueTableFormType", "TypeRevision": "13"},
		}),
		"form type": formsTemplate(map[string]any{
			"Suggestions": map[string]any{"TypeIdentifier": "amazon.datazone.GlueTableFormType", "TypeRevision": "4", "Required": true},
			"GlueTable":   map[string]any{"TypeIdentifier": "amazon.datazone.GlueTableFormType", "TypeRevision": "13"},
		}),
		"form revision": formsTemplate(map[string]any{
			"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "3", "Required": true},
			"GlueTable":   map[string]any{"TypeIdentifier": "amazon.datazone.GlueTableFormType", "TypeRevision": "13"},
		}),
		"required": formsTemplate(map[string]any{
			"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "4"},
			"GlueTable":   map[string]any{"TypeIdentifier": "amazon.datazone.GlueTableFormType", "TypeRevision": "13"},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			input, err := createInput(template)
			require.NoError(t, err)
			require.False(t, sameRevision(latest, input))
		})
	}
}

func Test_AssetType_Delete(t *testing.T) {
	h, api, id := newAssetType(t, assetTypeTemplate)
	api.assets[id] = 1
	err := h.Delete(t.Context(), testRegion, id)
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "while it has assets")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict, "UCP answers 409, and the caller deletes the assets first")

	api.assets[id] = 0
	require.NoError(t, h.Delete(t.Context(), testRegion, id))
	_, err = h.Progress(t.Context(), testRegion, id, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, id), native.ErrNotFound)
	_ = requireFailure(t, h.Delete(t.Context(), testRegion, testDomain+"|Sales.Report"), native.OutcomeRejected, true)
}

func Test_AssetType_ReadAndProgress(t *testing.T) {
	h, api, id := newAssetType(t, assetTypeTemplate)
	for _, bad := range []string{testDomain + "|a", testDomain + "|amazon.datazone.RelationalTableAssetType", "SalesReport"} {
		_, err := h.Read(t.Context(), testRegion, bad)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
	}
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true, State: "revision 1"}, progress)
	progress, err = h.Progress(t.Context(), testRegion, id, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "revision 1", Waiting: "deleted"}, progress)

	api.errs["GetAssetType"] = fault("ThrottlingException", "Rate exceeded")
	_, err = h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.ErrorContains(t, err, "ThrottlingException")
	require.False(t, errors.As(err, new(*native.Failure)), "a throttled read leaves the operation waiting")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "can't be listed")
}

// Test_AssetType_UnmanagedForms checks that a new revision keeps the forms and description of the asset type that the
// template never set, such as ones added outside Radius, and leaves out a form the template no longer lists.
func Test_AssetType_UnmanagedForms(t *testing.T) {
	h, _, id := newAssetType(t, assetTypeTemplate)
	current, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	// The template manages only Suggestions, whose revision it changes, and the patch removes GlueTable's values, which
	// the last deploy set, but not Required, which AWS filled in.
	desired := formsTemplate(map[string]any{"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "3", "Required": true}})
	delete(desired, "Description")
	request := native.UpdateRequest{Region: testRegion, Identifier: id, Current: current, Desired: desired, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationReplace, Path: "/FormsInput/Suggestions/TypeRevision", Value: "3"},
		{Type: jsondiff.OperationRemove, Path: "/FormsInput/GlueTable/TypeIdentifier"},
		{Type: jsondiff.OperationRemove, Path: "/FormsInput/GlueTable/TypeRevision"},
	}}
	require.NoError(t, h.Update(t.Context(), request))
	current, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"Suggestions": map[string]any{"TypeIdentifier": testFormType, "TypeRevision": "3", "Required": true}}, current["FormsInput"])
	require.Equal(t, "A sales report", current["Description"], "a description the template never set stays")

	request = native.UpdateRequest{Region: testRegion, Identifier: id, Current: current, Desired: desired, Patch: jsondiff.Patch{
		{Type: jsondiff.OperationRemove, Path: "/Missing"},
	}}
	require.Contains(t, requireFailure(t, h.Update(t.Context(), request), native.OutcomeRejected, false), "doesn't apply")
	require.Equal(t, map[string]any{"FormsInput": "x"}, withoutRemovedForms(map[string]any{"FormsInput": "x"}), "a value that isn't forms is left to the checks")
}

// Test_AssetType_SentOnce checks that CreateAssetType, which takes no idempotency token, is sent once: a create or an
// update whose response was lost may have made a revision, and a retry would make another.
func Test_AssetType_SentOnce(t *testing.T) {
	assetType := `{"domainId":"` + testDomain + `","name":"SalesReport","owningProjectId":"` + testProject + `","revision":"1","formsOutput":{}}`
	cfg, calls := sdkTransport(func(method string, n int) (int, string) {
		if method == http.MethodPost {
			return http.StatusInternalServerError, `{"Type":"InternalServerException","message":"m"}`
		}
		return http.StatusOK, assetType
	})
	h := NewAssetType(datazone.NewFromConfig(cfg))
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assetTypeTemplate})
	require.ErrorContains(t, err, "InternalServerException")
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have made the asset type")
	require.Equal(t, 1, calls[http.MethodPost])

	current := map[string]any{"DomainIdentifier": testDomain, "Name": "SalesReport", "OwningProjectIdentifier": testProject, "FormsInput": map[string]any{}, "Revision": "1"}
	err = h.Update(t.Context(), updateRequest(t, assetTypeTestID, current, assetTypeTemplate))
	require.ErrorContains(t, err, "InternalServerException")
	require.Equal(t, 2, calls[http.MethodPost])
}

// revisionAPI is a fake that answers a read of the latest revision with latest, when set, and a read of a given
// revision with err, when set.
type revisionAPI struct {
	*fakeAPI
	latest string
	err    error
}

func (r *revisionAPI) GetAssetType(ctx context.Context, in *datazone.GetAssetTypeInput, opts ...func(*datazone.Options)) (*datazone.GetAssetTypeOutput, error) {
	if in.Revision != nil && r.err != nil {
		return nil, r.err
	}
	out, err := r.fakeAPI.GetAssetType(ctx, in, opts...)
	if err == nil && in.Revision == nil && r.latest != "" {
		out.Revision = aws.String(r.latest)
	}
	return out, err
}

// Test_AssetType_MadeByCreate checks that an asset type counts as what a lost create made only when its latest
// revision has the create's values and is the first revision AWS has, so a lost create never claims an asset type
// another writer made, to which that create added a revision.
func Test_AssetType_MadeByCreate(t *testing.T) {
	h, api, id := newAssetType(t, assetTypeTemplate)
	made, err := h.MadeByCreate(t.Context(), testRegion, id, assetTypeTemplate)
	require.NoError(t, err)
	require.True(t, made, "the create made the first revision")
	made, err = h.MadeByCreate(t.Context(), testRegion, id, with(assetTypeTemplate, map[string]any{"Description": "Another description"}))
	require.NoError(t, err)
	require.False(t, made, "the latest revision doesn't have the create's values")

	// A lost create that reached AWS after another writer made the asset type added a revision to it.
	other := with(assetTypeTemplate, map[string]any{"Description": "Another description"})
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: other})
	require.NoError(t, err)
	made, err = h.MadeByCreate(t.Context(), testRegion, id, other)
	require.NoError(t, err)
	require.False(t, made, "an earlier revision shows another writer made the asset type")

	// AWS numbers revisions on from those of a deleted asset type, and the create's is then the first AWS has.
	require.NoError(t, h.Delete(t.Context(), testRegion, id))
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: assetTypeTemplate})
	require.NoError(t, err)
	current, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, "4", current["Revision"], "AWS skips a revision for the delete")
	made, err = h.MadeByCreate(t.Context(), testRegion, id, assetTypeTemplate)
	require.NoError(t, err)
	require.True(t, made)

	_, err = h.MadeByCreate(t.Context(), testRegion, testDomain+"|Missing", with(assetTypeTemplate, map[string]any{"Name": "Missing"}))
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.MadeByCreate(t.Context(), testRegion, id, formsTemplate(map[string]any{"Suggestions": "x"}))
	_ = requireFailure(t, err, native.OutcomeRejected, true)

	made, err = NewAssetType(&revisionAPI{fakeAPI: api, latest: "latest"}).MadeByCreate(t.Context(), testRegion, id, assetTypeTemplate)
	require.NoError(t, err)
	require.False(t, made, "a revision that isn't a number shows nothing")
	_, err = NewAssetType(&revisionAPI{fakeAPI: api, err: fault("ThrottlingException", "Rate exceeded")}).MadeByCreate(t.Context(), testRegion, id, assetTypeTemplate)
	require.ErrorContains(t, err, "ThrottlingException")
}

// raceAPI is a fake whose next create, while lose is set, follows another writer's create of the asset type with
// other values, and then fails with a server error after it made its revision, as a create whose response UCP lost.
type raceAPI struct {
	*fakeAPI
	lose bool
}

func (r *raceAPI) CreateAssetType(ctx context.Context, in *datazone.CreateAssetTypeInput, opts ...func(*datazone.Options)) (*datazone.CreateAssetTypeOutput, error) {
	if !r.lose {
		return r.fakeAPI.CreateAssetType(ctx, in, opts...)
	}
	r.lose = false
	other := *in
	other.Description = aws.String("Made outside Radius")
	if _, err := r.fakeAPI.CreateAssetType(ctx, &other, opts...); err != nil {
		return nil, err
	}
	if _, err := r.fakeAPI.CreateAssetType(ctx, in, opts...); err != nil {
		return nil, err
	}
	return nil, &smithy.GenericAPIError{Code: "InternalServerException", Message: "the response was lost", Fault: smithy.FaultServer}
}

// Test_AssetType_LostCreateOnOther deploys an asset type through UCP's controllers and worker, while another writer
// makes one with the same name just before the create reaches AWS, which adds a revision to it, and UCP loses the
// create's response. A DELETE then removes only the record, and a PUT gets 409, both leaving the asset type in AWS.
func Test_AssetType_LostCreateOnOther(t *testing.T) {
	for _, method := range []string{http.MethodDelete, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			var api *raceAPI
			s := assetTypeSuite(t)
			s.NewHandler = func(store *awsfake.CloudControl) native.Handler {
				api = &raceAPI{fakeAPI: newFakeAPI(store), lose: true}
				return NewAssetType(api)
			}
			d := nativetest.NewDeployment(t, s)
			status, _ := d.Put(assetTypeTemplate)
			require.GreaterOrEqual(t, status, http.StatusInternalServerError)
			before := api.store.Resource(assetTypeType, assetTypeTestID)
			require.Equal(t, "2", before["Revision"])

			if method == http.MethodDelete {
				require.Less(t, d.Delete(), http.StatusBadRequest)
				require.Equal(t, before, api.store.Resource(assetTypeType, assetTypeTestID), "the DELETE leaves the asset type")
				status, identifier := d.Put(assetTypeTemplate)
				require.Equal(t, http.StatusOK, status)
				require.Equal(t, assetTypeTestID, identifier, "the record is gone, so a PUT takes the asset type over")
				return
			}
			status, _ = d.Put(assetTypeTemplate)
			require.Equal(t, http.StatusConflict, status)
			require.Equal(t, before, api.store.Resource(assetTypeType, assetTypeTestID), "the PUT changes nothing")
		})
	}
}

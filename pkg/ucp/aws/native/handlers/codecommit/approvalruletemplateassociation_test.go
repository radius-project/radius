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

package codecommit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/codecommit"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
	"github.com/stretchr/testify/require"
)

func Test_Suite_ApprovalRuleTemplateAssociation(t *testing.T) {
	properties := map[string]any{"ApprovalRuleTemplateName": testName, "RepositoryName": testRepository}
	nativetest.Run(t, nativetest.Suite{
		TypeName:    associationType,
		Schema:      readSchema(t, "aws-codecommit-approvalruletemplateassociation.json"),
		Metadata:    readSchema(t, "aws-codecommit-approvalruletemplateassociation.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addRepositories(store)
			for _, name := range []string{testName, "one-approver"} {
				store.Put(templateType, name, map[string]any{"ApprovalRuleTemplateName": name, "ApprovalRuleTemplateContent": testContent})
			}
			return NewApprovalRuleTemplateAssociation(newFake(store))
		},
		Properties:       properties,
		Identifier:       testName + "|" + testRepository,
		Changed:          properties,
		CreateOnlyChange: with(properties, map[string]any{"RepositoryName": testOtherRepository}),
		IdentifierProperties: func(identifier string) map[string]any {
			template, repository, _ := strings.Cut(identifier, "|")
			return map[string]any{"ApprovalRuleTemplateName": template, "RepositoryName": repository}
		},
		Invalid: []map[string]any{
			with(properties, map[string]any{"RepositoryName": "a/b"}),
			with(properties, map[string]any{"RepositoryName": strings.Repeat("r", 101)}),
			with(properties, map[string]any{"RepositoryName": "payments.git"}),
			with(properties, map[string]any{"RepositoryName": 5}),
			with(properties, map[string]any{"ApprovalRuleTemplateName": "a|b"}),
			with(properties, map[string]any{"ApprovalRuleTemplateName": " leading"}),
		},
		EmptyRejected: []string{"ApprovalRuleTemplateName", "RepositoryName"},
		API:           associationAPI,
	})
}

const testAssociation = testName + "|" + testRepository

// newAssociationAPI returns a fake with the fake's repositories and testName.
func newAssociationAPI(t *testing.T) *fake {
	api := newTemplateAPI()
	createTemplate(t, NewApprovalRuleTemplate(api), testTemplate)
	return api
}

// associationProps returns the properties of testAssociation, with changes, where a nil value removes the property.
func associationProps(changes map[string]any) map[string]any {
	return with(map[string]any{"ApprovalRuleTemplateName": testName, "RepositoryName": testRepository}, changes)
}

func Test_ApprovalRuleTemplateAssociation_Identifier(t *testing.T) {
	api := newAssociationAPI(t)
	h := NewApprovalRuleTemplateAssociation(api)
	id, err := h.Identifier(associationProps(nil))
	require.NoError(t, err)
	require.Equal(t, testAssociation, id)
	id, err = h.Identifier(associationProps(map[string]any{"RepositoryName": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without the repository doesn't give the identifier")

	for _, bad := range []string{"", testName, testName + "|", "|" + testRepository, testAssociation + "|x", "a/b|" + testRepository} {
		_, err := h.Read(t.Context(), testRegion, bad)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
		_ = requireFailure(t, h.Delete(t.Context(), testRegion, bad), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), testRegion, bad, native.OperationCreate)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
	}
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(map[string]any{"RepositoryName": nil})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(map[string]any{"RepositoryName": "a/b"})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "RepositoryName")
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testAssociation, Desired: associationProps(nil)}))
	_ = requireFailure(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testAssociation, Desired: associationProps(map[string]any{"RepositoryName": "a/b"})}), native.OutcomeRejected, true)
	require.Zero(t, api.calls["AssociateApprovalRuleTemplateWithRepository"], "nothing is sent for a template the handler rejects")
}

func Test_ApprovalRuleTemplateAssociation_Create(t *testing.T) {
	api := newAssociationAPI(t)
	h := NewApprovalRuleTemplateAssociation(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(nil)})
	require.NoError(t, err)
	require.Equal(t, testAssociation, id)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, associationProps(nil), properties)

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(nil)})
	require.NoError(t, err, "AWS answers an association it has as one it made")
	require.Equal(t, testAssociation, id)

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(map[string]any{"ApprovalRuleTemplateName": "missing"})})
	require.Empty(t, id)
	require.ErrorContains(t, err, templateNotFound)

	api.errs["AssociateApprovalRuleTemplateWithRepository"] = errors.New("connection reset")
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(map[string]any{"RepositoryName": testOtherRepository})})
	require.Equal(t, testName+"|"+testOtherRepository, id, "AWS may have made the association")
	require.False(t, errors.As(err, new(*native.Failure)))
	api.errs["AssociateApprovalRuleTemplateWithRepository"] = apiFault("ThrottlingException", "Rate exceeded")
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(map[string]any{"RepositoryName": testOtherRepository})})
	require.Empty(t, id)
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, false), "limited the rate")
}

func Test_ApprovalRuleTemplateAssociation_Delete(t *testing.T) {
	api := newAssociationAPI(t)
	h := NewApprovalRuleTemplateAssociation(api)
	for _, gone := range []string{"missing|" + testRepository, testName + "|missing"} {
		require.ErrorIs(t, h.Delete(t.Context(), testRegion, gone), native.ErrNotFound)
	}
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(nil)})
	require.NoError(t, err)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(map[string]any{"RepositoryName": testOtherRepository})})
	require.NoError(t, err)

	require.NoError(t, h.Delete(t.Context(), testRegion, testAssociation))
	_, err = h.Progress(t.Context(), testRegion, testAssociation, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Read(t.Context(), testRegion, testName+"|"+testOtherRepository)
	require.NoError(t, err, "a disassociation leaves the template's other repositories")
	require.NoError(t, h.Delete(t.Context(), testRegion, testAssociation), "AWS answers a disassociation that changes nothing as one it made")

	progress, err := h.Progress(t.Context(), testRegion, testName+"|"+testOtherRepository, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "associated", Waiting: "disassociated"}, progress)
}

func Test_ApprovalRuleTemplateAssociation_Read(t *testing.T) {
	api := newAssociationAPI(t)
	h := NewApprovalRuleTemplateAssociation(api)
	_, err := h.Read(t.Context(), testRegion, testAssociation)
	require.ErrorIs(t, err, native.ErrNotFound, "the repository has no templates")
	_, err = h.Read(t.Context(), testRegion, testName+"|missing")
	require.ErrorIs(t, err, native.ErrNotFound, "AWS doesn't have the repository")

	api.errs["ListAssociatedApprovalRuleTemplatesForRepository"] = apiFault("ThrottlingException", "Rate exceeded")
	_, err = h.Progress(t.Context(), testRegion, testAssociation, native.OperationCreate)
	require.ErrorContains(t, err, "ThrottlingException")
	require.False(t, errors.As(err, new(*native.Failure)), "a throttled read leaves the operation waiting")
}

// Test_ApprovalRuleTemplateAssociation_Renamed checks what a rename of the template outside Radius does: AWS keeps
// the association under the new name, so the handler reads the association by the old name as deleted, and a delete
// by the old name removes only the record and leaves the renamed template associated.
func Test_ApprovalRuleTemplateAssociation_Renamed(t *testing.T) {
	api := newAssociationAPI(t)
	h := NewApprovalRuleTemplateAssociation(api)
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: associationProps(nil)})
	require.NoError(t, err)

	api.rename(testName, "renamed")
	_, err = h.Read(t.Context(), testRegion, testAssociation)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, testAssociation), native.ErrNotFound)
	_, err = h.Read(t.Context(), testRegion, "renamed|"+testRepository)
	require.NoError(t, err, "the renamed template stays associated")
}

func Test_ApprovalRuleTemplateAssociation_List(t *testing.T) {
	api := newAssociationAPI(t)
	h := NewApprovalRuleTemplateAssociation(api)
	for i := range 3 {
		name := fmt.Sprintf("t%d", i)
		createTemplate(t, NewApprovalRuleTemplate(api), with(testTemplate, map[string]any{"ApprovalRuleTemplateName": name}))
		for _, repository := range []string{testRepository, testOtherRepository} {
			_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: map[string]any{"ApprovalRuleTemplateName": name, "RepositoryName": repository}})
			require.NoError(t, err)
		}
	}
	resources, err := h.List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 6, "the associations of every template; testName has none")
	require.Contains(t, resources, native.Resource{Identifier: "t1|" + testOtherRepository, Properties: map[string]any{"ApprovalRuleTemplateName": "t1", "RepositoryName": testOtherRepository}})

	resources, err = NewApprovalRuleTemplateAssociation(&deletedOnList{fake: api, name: "t1"}).List(t.Context(), testRegion)
	require.NoError(t, err)
	require.Len(t, resources, 4, "a template deleted since AWS listed it is left out")

	api.errs["ListRepositoriesForApprovalRuleTemplate"] = apiFault("ThrottlingException", "Rate exceeded")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "ThrottlingException")
	api.errs["ListApprovalRuleTemplates"] = apiFault("ThrottlingException", "Rate exceeded")
	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "ThrottlingException")
}

// deletedOnList deletes the template with the name, and its associations, just before AWS lists its repositories.
type deletedOnList struct {
	*fake
	name string
}

func (d *deletedOnList) ListRepositoriesForApprovalRuleTemplate(ctx context.Context, in *codecommit.ListRepositoriesForApprovalRuleTemplateInput, opts ...func(*codecommit.Options)) (*codecommit.ListRepositoriesForApprovalRuleTemplateOutput, error) {
	if aws.ToString(in.ApprovalRuleTemplateName) == d.name {
		for _, repository := range []string{testRepository, testOtherRepository} {
			d.store.Remove(associationType, d.name+"|"+repository)
		}
		d.store.Remove(templateType, d.name)
	}
	return d.fake.ListRepositoriesForApprovalRuleTemplate(ctx, in, opts...)
}

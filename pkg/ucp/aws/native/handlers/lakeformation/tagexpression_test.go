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

package lakeformation

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"

	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativefake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const tagExpressionTestName = "sales-gold"

func handwrittenSchema(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

// lfTag returns an item of Expression.
func lfTag(key string, values ...string) map[string]any {
	return map[string]any{"TagKey": key, "TagValues": list(values...)}
}

// expressionProps returns the properties of the expression tagExpressionTestName, with changes, where a nil value
// removes the property. Its lists are in the order AWS returns them, so the suite can compare what UCP returns with
// them.
func expressionProps(changes map[string]any) map[string]any {
	return with(map[string]any{
		"Name":        tagExpressionTestName,
		"Description": "sales data of the gold tier",
		"Expression":  []any{lfTag(testTagKey2, "gold"), lfTag(testTagKey, "sales")},
	}, changes)
}

func newTagExpression() (*TagExpression, *tagExpressionFake) {
	store := awsfake.NewCloudControl()
	addLFTags(store)
	api := newTagExpressionFake(store)
	return NewTagExpression(api, api), api
}

// requireTagFailure requires err to be a *native.Failure with the outcome and client error, and returns its message.
func requireTagFailure(t *testing.T, err error, outcome native.Outcome, client bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, client, failure.ClientError, failure.Message)
	return failure.Message
}

func Test_Suite_TagExpression(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    tagExpressionType,
		Schema:      handwrittenSchema(t, "aws-lakeformation-tagexpression.json"),
		Metadata:    handwrittenSchema(t, "aws-lakeformation-tagexpression.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addLFTags(store)
			api := newTagExpressionFake(store)
			return NewTagExpression(api, api)
		},
		Properties:       expressionProps(nil),
		Identifier:       tagExpressionTestName,
		Changed:          expressionProps(map[string]any{"Expression": []any{lfTag(testTagKey, "ops", "sales")}}),
		Removable:        "Description",
		CreateOnlyChange: expressionProps(map[string]any{"Name": "sales-silver"}),
		IdentifierProperties: func(identifier string) map[string]any {
			return map[string]any{"Name": identifier}
		},
		SameResource:      []map[string]any{expressionProps(map[string]any{"CatalogId": account})},
		SameResourceNames: []string{account + "|" + tagExpressionTestName},
		Invalid: []map[string]any{
			expressionProps(map[string]any{"Name": "Sales-Gold"}),
			expressionProps(map[string]any{"Name": "sales-gold "}),
			expressionProps(map[string]any{"Name": strings.Repeat("n", 256)}),
			expressionProps(map[string]any{"Name": nil}),
			expressionProps(map[string]any{"CatalogId": "123456789012:s3tablescatalog"}),
			expressionProps(map[string]any{"Description": strings.Repeat("d", 2049)}),
			expressionProps(map[string]any{"Description": "a\x00b"}),
			expressionProps(map[string]any{"Expression": []any{}}),
			expressionProps(map[string]any{"Expression": nil}),
			expressionProps(map[string]any{"Expression": []any{lfTag("Team", "sales")}}),
			expressionProps(map[string]any{"Expression": []any{lfTag(testTagKey, "Sales")}}),
			expressionProps(map[string]any{"Expression": []any{lfTag(testTagKey)}}),
			expressionProps(map[string]any{"Expression": []any{lfTag(testTagKey, "sales", "sales")}}),
			expressionProps(map[string]any{"Expression": []any{lfTag(testTagKey, "sales"), lfTag(testTagKey, "ops")}}),
			expressionProps(map[string]any{"Expression": []any{map[string]any{"TagValues": list("sales")}}}),
			expressionProps(map[string]any{"Expression": []any{"team"}}),
		},
		EmptyRejected: []string{"Name", "CatalogId", "Expression/*/TagKey", "Expression/*/TagValues/*"},
		API:           tagExpressionAPI,
	})
}

func Test_TagExpression_Identifier(t *testing.T) {
	h, api := newTagExpression()
	ctx := t.Context()
	id, err := h.Identifier(expressionProps(nil))
	require.NoError(t, err)
	require.Equal(t, tagExpressionTestName, id)
	id, err = h.Identifier(expressionProps(map[string]any{"CatalogId": "111122223333"}))
	require.NoError(t, err)
	require.Equal(t, "111122223333|"+tagExpressionTestName, id)
	id, err = h.Identifier(expressionProps(map[string]any{"Name": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without Name doesn't give the identifier")

	resolved, err := h.ResolveIdentifier(ctx, region, account+"|"+tagExpressionTestName)
	require.NoError(t, err)
	require.Equal(t, tagExpressionTestName, resolved, "the current account's catalog is left out")
	resolved, err = h.ResolveIdentifier(ctx, region, "111122223333|"+tagExpressionTestName)
	require.NoError(t, err)
	require.Equal(t, "111122223333|"+tagExpressionTestName, resolved)
	calls := api.calls["GetCallerIdentity"]
	resolved, err = h.ResolveIdentifier(ctx, region, tagExpressionTestName)
	require.NoError(t, err)
	require.Equal(t, tagExpressionTestName, resolved)
	require.Equal(t, calls, api.calls["GetCallerIdentity"], "an identifier without a catalog needs no account")

	api.errs["GetCallerIdentity"] = nativefake.ServerError("InternalFailure", "STS failed")
	_, err = h.ResolveIdentifier(ctx, region, account+"|"+tagExpressionTestName)
	require.ErrorContains(t, err, "STS failed")
	delete(api.errs, "GetCallerIdentity")

	for _, bad := range []string{"", "|" + tagExpressionTestName, "1|" + tagExpressionTestName, account + "|", account + "|a|b", "Sales"} {
		_, err := h.Read(ctx, region, bad)
		_ = requireTagFailure(t, err, native.OutcomeRejected, true)
		_ = requireTagFailure(t, h.Delete(ctx, region, bad), native.OutcomeRejected, true)
		_, err = h.ResolveIdentifier(ctx, region, bad)
		_ = requireTagFailure(t, err, native.OutcomeRejected, true)
		_, err = h.Progress(ctx, region, bad, native.OperationCreate)
		_ = requireTagFailure(t, err, native.OutcomeRejected, true)
		_ = requireTagFailure(t, h.Update(ctx, native.UpdateRequest{Region: region, Identifier: bad, Desired: expressionProps(nil)}), native.OutcomeRejected, true)
	}
}

// noAccount answers GetCallerIdentity without an account.
type noAccount struct {
	*tagExpressionFake
}

func (n noAccount) GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, opts ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	return &sts.GetCallerIdentityOutput{}, nil
}

func Test_TagExpression_Create(t *testing.T) {
	h, api := newTagExpression()
	ctx := t.Context()
	id, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"CatalogId": account})})
	require.NoError(t, err)
	require.Equal(t, tagExpressionTestName, id, "Create returns the identifier in its resolved form")
	progress, err := h.Progress(ctx, region, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	properties, err := h.Read(ctx, region, id)
	require.NoError(t, err)
	require.Equal(t, expressionProps(map[string]any{"CatalogId": account}), properties)

	id, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(nil)})
	require.Contains(t, requireTagFailure(t, err, native.OutcomeRejected, true), "already exists", "an expression made in the meantime is AWS's answer")
	require.Empty(t, id, "AWS answered the only attempt, so the expression is another writer's")

	// After an attempt that may have reached AWS, the expression may be the one it made.
	api.errs["CreateLFTagExpression"] = &awsretry.MaxAttemptsError{Attempt: 2, Err: clientError("AlreadyExistsException")}
	id, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(nil)})
	require.Contains(t, requireTagFailure(t, err, native.OutcomeUnknown, false), "an earlier attempt may have reached AWS")
	require.Equal(t, tagExpressionTestName, id)
	delete(api.errs, "CreateLFTagExpression")

	_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "other", "Expression": []any{lfTag("missing", "x")}})})
	require.ErrorContains(t, err, notFoundCode)
	_ = requireTagFailure(t, err, native.OutcomeRejected, true)

	calls := api.calls["CreateLFTagExpression"]
	_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "Other"})})
	_ = requireTagFailure(t, err, native.OutcomeRejected, true)
	require.Equal(t, calls, api.calls["CreateLFTagExpression"], "a template AWS wouldn't read back as it is is never sent")

	// A lost create UCP sends again with its saved values isn't checked again.
	id, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "lost"}), FromRecord: true})
	require.NoError(t, err)
	require.Equal(t, "lost", id)

	api.errs["GetCallerIdentity"] = nativefake.ServerError("InternalFailure", "STS failed")
	_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "third", "CatalogId": account})})
	require.Contains(t, requireTagFailure(t, err, native.OutcomeRejected, false), "created nothing")
	delete(api.errs, "GetCallerIdentity")
	_, err = NewTagExpression(api, noAccount{api}).Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "third", "CatalogId": account})})
	require.Contains(t, requireTagFailure(t, err, native.OutcomeRejected, false), "no account ID")

	api.errs["CreateLFTagExpression"] = errors.New("connection reset")
	id, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "third"})})
	require.Equal(t, "third", id, "AWS may have created the expression")
	require.False(t, errors.As(err, new(*native.Failure)))

	_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": nil}), FromRecord: true})
	require.Contains(t, requireTagFailure(t, err, native.OutcomeRejected, true), "Name")
	_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "Bad"}), FromRecord: true})
	_ = requireTagFailure(t, err, native.OutcomeRejected, true)
	_, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "fourth", "Expression": "team"}), FromRecord: true})
	require.ErrorContains(t, err, "failed to read the properties")

	delete(api.errs, "CreateLFTagExpression")
	id, err = h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "fifth", "Description": nil})})
	require.NoError(t, err)
	properties, err = h.Read(ctx, region, id)
	require.NoError(t, err)
	require.NotContains(t, properties, "Description")
}

// Test_TagExpression_MadeByCreate checks that a lost create's expression is the create's only with the create's
// expression, in any order, and description.
func Test_TagExpression_MadeByCreate(t *testing.T) {
	h, _ := newTagExpression()
	_, err := h.MadeByCreate(t.Context(), region, tagExpressionTestName, expressionProps(nil))
	require.ErrorIs(t, err, native.ErrNotFound)

	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{
		"Description": nil,
		"Expression":  []any{lfTag(testTagKey2, "gold"), lfTag(testTagKey, "ops", "sales")},
	})})
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		changes map[string]any
		made    bool
	}{
		"the create's values":              {changes: map[string]any{"Description": nil, "Expression": []any{lfTag(testTagKey2, "gold"), lfTag(testTagKey, "ops", "sales")}}, made: true},
		"keys and values in another order": {changes: map[string]any{"Description": "", "Expression": []any{lfTag(testTagKey, "sales", "ops"), lfTag(testTagKey2, "gold")}}, made: true},
		"another description":              {changes: map[string]any{"Expression": []any{lfTag(testTagKey2, "gold"), lfTag(testTagKey, "ops", "sales")}}},
		"another value":                    {changes: map[string]any{"Description": nil, "Expression": []any{lfTag(testTagKey2, "gold"), lfTag(testTagKey, "sales")}}},
		"another key":                      {changes: map[string]any{"Description": nil, "Expression": []any{lfTag(testTagKey, "ops", "sales")}}},
	} {
		t.Run(name, func(t *testing.T) {
			made, err := h.MadeByCreate(t.Context(), region, tagExpressionTestName, expressionProps(tc.changes))
			require.NoError(t, err)
			require.Equal(t, tc.made, made)
		})
	}
	_, err = h.MadeByCreate(t.Context(), region, tagExpressionTestName, expressionProps(map[string]any{"Expression": "team"}))
	require.ErrorContains(t, err, "failed to read the properties")
}

func Test_TagExpression_Update(t *testing.T) {
	h, api := newTagExpression()
	ctx := t.Context()
	id, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(nil)})
	require.NoError(t, err)

	// update applies desired as UCP does: with the patch from what AWS has to desired.
	update := func(desired map[string]any) error {
		t.Helper()
		current, err := h.Read(ctx, region, id)
		require.NoError(t, err)
		patch, err := jsondiff.Compare(current, desired)
		require.NoError(t, err)
		return h.Update(ctx, native.UpdateRequest{Region: region, Identifier: id, Current: current, Desired: desired, Patch: patch})
	}
	description := func() any {
		t.Helper()
		properties, err := h.Read(ctx, region, id)
		require.NoError(t, err)
		return properties["Description"]
	}

	// A template that leaves out a description Radius never set, as on a take-over, keeps AWS's: the patch only
	// changes the expression.
	err = h.Update(ctx, native.UpdateRequest{Region: region, Identifier: id, Desired: expressionProps(map[string]any{"Description": nil, "Expression": []any{lfTag(testTagKey, "ops")}}),
		Patch: jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/Expression", Value: []any{lfTag(testTagKey, "ops")}}}})
	require.NoError(t, err)
	require.Equal(t, expressionProps(nil)["Description"], description(), "a description the patch doesn't touch stays")

	require.NoError(t, update(expressionProps(map[string]any{"Description": "new"})))
	require.Equal(t, "new", description())
	require.NoError(t, update(expressionProps(map[string]any{"Description": ""})), "an explicit empty description")
	require.Nil(t, description())
	require.NoError(t, update(expressionProps(map[string]any{"Description": "again"})))
	require.NoError(t, update(expressionProps(map[string]any{"Description": nil, "Expression": []any{lfTag(testTagKey, "*")}})))
	properties, err := h.Read(ctx, region, id)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"Name": tagExpressionTestName, "CatalogId": account, "Expression": []any{lfTag(testTagKey, "*")}}, properties,
		"a patch that removes Description removes it")

	calls := api.calls["UpdateLFTagExpression"]
	_ = requireTagFailure(t, update(expressionProps(map[string]any{"Expression": []any{}})), native.OutcomeRejected, true)
	require.Equal(t, calls, api.calls["UpdateLFTagExpression"], "AWS answers an empty expression with a server error, so it is never sent")

	_, err = h.Read(ctx, region, "gone")
	require.ErrorIs(t, err, native.ErrNotFound)
	err = h.Update(ctx, native.UpdateRequest{Region: region, Identifier: "gone", Desired: expressionProps(map[string]any{"Name": "gone"})})
	require.ErrorIs(t, err, native.ErrNotFound)
}

// Test_TagExpression_NameWithPipe checks that a name with "|" or "%", which AWS takes, has one identifier, which every
// call reads back to the same expression, including a name that starts with an account ID and "|".
func Test_TagExpression_NameWithPipe(t *testing.T) {
	h, _ := newTagExpression()
	ctx := t.Context()
	for name, want := range map[string]string{
		account + "|sales": account + "%7Csales",
		"team|sales":       "team%7Csales",
		"50%|off%7c":       "50%25%7Coff%257c",
	} {
		id, err := h.Identifier(expressionProps(map[string]any{"Name": name}))
		require.NoError(t, err)
		require.Equal(t, want, id)
		resolved, err := h.ResolveIdentifier(ctx, region, id)
		require.NoError(t, err)
		require.Equal(t, id, resolved, "a name is never read as a catalog")
		other, err := h.Identifier(expressionProps(map[string]any{"Name": name, "CatalogId": "111122223333"}))
		require.NoError(t, err)
		require.Equal(t, "111122223333|"+want, other)
		resolved, err = h.ResolveIdentifier(ctx, region, account+"|"+want)
		require.NoError(t, err)
		require.Equal(t, id, resolved, "the current account's catalog is left out, and the name stays escaped")

		created, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": name})})
		require.NoError(t, err)
		require.Equal(t, id, created)
		properties, err := h.Read(ctx, region, id)
		require.NoError(t, err)
		require.Equal(t, name, properties["Name"])
		resources, err := h.List(ctx, region)
		require.NoError(t, err)
		require.Contains(t, resources, native.Resource{Identifier: id, Properties: properties}, "List gives the same identifier")
		require.NoError(t, h.Delete(ctx, region, id))
	}
	for _, bad := range []string{"team|sales|x", "a%7cb", "a%41", "a%", "a%2", account + "|a|b"} {
		_, err := h.Read(ctx, region, bad)
		_ = requireTagFailure(t, err, native.OutcomeRejected, true)
	}
}

func Test_TagExpression_Delete(t *testing.T) {
	h, api := newTagExpression()
	ctx := t.Context()
	require.ErrorIs(t, h.Delete(ctx, region, tagExpressionTestName), native.ErrNotFound)
	id, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(nil)})
	require.NoError(t, err)
	progress, err := h.Progress(ctx, region, id, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "exists", Waiting: "deleted"}, progress)
	require.NoError(t, h.Delete(ctx, region, id))
	_, err = h.Progress(ctx, region, id, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)

	api.errs["DeleteLFTagExpression"] = nativefake.ClientError(accessDeniedCode, "denied")
	_ = requireTagFailure(t, h.Delete(ctx, region, id), native.OutcomeRejected, true)
	_, err = h.Read(ctx, region, "111122223333|"+tagExpressionTestName)
	require.ErrorContains(t, err, accessDeniedCode, "another account's catalog needs that account's permission")
}

func Test_TagExpression_List(t *testing.T) {
	h, api := newTagExpression()
	ctx := t.Context()
	for i := range 3 {
		_, err := h.Create(ctx, native.CreateRequest{Region: region, Properties: expressionProps(map[string]any{"Name": "e" + strconv.Itoa(i)})})
		require.NoError(t, err)
	}
	resources, err := h.List(ctx, region)
	require.NoError(t, err)
	require.Len(t, resources, 3, "every expression, across pages")
	require.Equal(t, "e0", resources[0].Identifier)
	require.Equal(t, "e0", resources[0].Properties["Name"])

	api.errs["ListLFTagExpressions"] = nativefake.ClientError("ThrottlingException", "Rate exceeded")
	_, err = h.List(ctx, region)
	require.ErrorContains(t, err, "ThrottlingException")
}

func Test_TagExpression_Validate(t *testing.T) {
	h, _ := newTagExpression()
	require.NoError(t, h.Validate(expressionProps(map[string]any{"Description": "", "CatalogId": account})))
	require.NoError(t, h.Validate(expressionProps(map[string]any{"Name": "a b\tc", "Description": "line\nline\ttab"})))
	require.NoError(t, h.Validate(expressionProps(map[string]any{"Name": "日本-ü", "Expression": []any{lfTag("区:部/x=y+z@w%v", "*", "a b")}})))
	for name, properties := range map[string]map[string]any{
		"empty name":            expressionProps(map[string]any{"Name": ""}),
		"name not a string":     expressionProps(map[string]any{"Name": 1}),
		"leading tab":           expressionProps(map[string]any{"Name": "\tx"}),
		"value not a string":    expressionProps(map[string]any{"Expression": []any{map[string]any{"TagKey": testTagKey, "TagValues": []any{1}}}}),
		"null value":            expressionProps(map[string]any{"Expression": []any{map[string]any{"TagKey": testTagKey, "TagValues": []any{nil}}}}),
		"51 values":             expressionProps(map[string]any{"Expression": []any{lfTag(testTagKey, strings.Split(strings.Repeat("v,", 51), ",")[:51]...)}}),
		"key too long":          expressionProps(map[string]any{"Expression": []any{lfTag(strings.Repeat("k", 129), "x")}}),
		"value too long":        expressionProps(map[string]any{"Expression": []any{lfTag(testTagKey, strings.Repeat("v", 257))}}),
		"value with a question": expressionProps(map[string]any{"Expression": []any{lfTag(testTagKey, "a?")}}),
	} {
		require.Error(t, h.Validate(properties), name)
	}
	require.Contains(t, requireTagFailure(t, h.Validate(expressionProps(map[string]any{"Name": ""})), native.OutcomeRejected, true), "can't be empty")

	// U+2163 (Ⅳ) is no capital letter to the patterns, but AWS stores it as U+2173 (ⅳ), so a template with both would
	// have one key, or one value, in AWS.
	for name, properties := range map[string]map[string]any{
		"name":            expressionProps(map[string]any{"Name": "zone\u2163"}),
		"duplicate key":   expressionProps(map[string]any{"Expression": []any{lfTag("zone\u2173", "a"), lfTag("zone\u2163", "a")}}),
		"duplicate value": expressionProps(map[string]any{"Expression": []any{lfTag(testTagKey, "\u2173", "\u2163")}}),
	} {
		require.Contains(t, requireTagFailure(t, h.Validate(properties), native.OutcomeRejected, true), "lowercase", name)
	}
	require.NoError(t, h.Validate(expressionProps(map[string]any{"Name": "zone\u2173", "Expression": []any{lfTag("zone\u2173", "\u2173")}})))
}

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
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation"
	"github.com/aws/aws-sdk-go-v2/service/lakeformation/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	lfTagDoc = apiReference + "API_LFTag.html"

	// tagExpressionUnclear is what the pages of the calls that take an expression leave unclear.
	tagExpressionUnclear = "The pages don't say how many keys an expression can have, so the fake takes any number. They don't name the " +
		"error of a value outside a documented length; AWS answered ValidationException in a run against real AWS, and so does the fake. " +
		"They don't say that AWS stores the name, keys, and values in lowercase, sorts the values, keeps only the last entry of a key " +
		"given twice, keeps a value given twice once, returns the keys in its own order, or drops spaces and tabs at either end of a " +
		"new name. AWS did each in a run against real AWS, and so does the fake, which returns the keys in reverse order. They name " +
		"OperationTimeoutException and ResourceNumberLimitExceededException without saying when AWS returns them, so the fake never does."
)

// tagExpressionCall is a call against a fake Lake Formation API for LF-tag expressions, after any calls it needs to set
// up.
type tagExpressionCall func(ctx context.Context, f *tagExpressionFake) error

// tagExpressionAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which
// has the fake's LF-tags. It stops at the first call that fails, and returns its error.
func tagExpressionAgainst(calls ...tagExpressionCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addLFTags(store)
		f := newTagExpressionFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// lfTags returns an expression of key and values, then more keys and values in turn.
func lfTags(pairs ...any) []types.LFTag {
	out := []types.LFTag{}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, types.LFTag{TagKey: aws.String(pairs[i].(string)), TagValues: pairs[i+1].([]string)})
	}
	return out
}

func createExpression(catalog *string, name string, description *string, expression []types.LFTag) tagExpressionCall {
	return func(ctx context.Context, f *tagExpressionFake) error {
		_, err := f.CreateLFTagExpression(ctx, &lakeformation.CreateLFTagExpressionInput{CatalogId: catalog, Name: aws.String(name), Description: description, Expression: expression})
		return err
	}
}

func updateExpression(name string, description *string, expression []types.LFTag) tagExpressionCall {
	return func(ctx context.Context, f *tagExpressionFake) error {
		_, err := f.UpdateLFTagExpression(ctx, &lakeformation.UpdateLFTagExpressionInput{Name: aws.String(name), Description: description, Expression: expression})
		return err
	}
}

func deleteExpression(name string) tagExpressionCall {
	return func(ctx context.Context, f *tagExpressionFake) error {
		_, err := f.DeleteLFTagExpression(ctx, &lakeformation.DeleteLFTagExpressionInput{Name: aws.String(name)})
		return err
	}
}

// getExpression returns a call that reads the expression name, and fails unless AWS returns want for it.
func getExpression(name string, want types.LFTagExpression) tagExpressionCall {
	return func(ctx context.Context, f *tagExpressionFake) error {
		out, err := f.GetLFTagExpression(ctx, &lakeformation.GetLFTagExpressionInput{Name: aws.String(name)})
		if err != nil {
			return err
		}
		got := fmt.Sprint(aws.ToString(out.Name), aws.ToString(out.Description), expressionText(out.Expression))
		if w := fmt.Sprint(aws.ToString(want.Name), aws.ToString(want.Description), expressionText(want.Expression)); got != w {
			return fmt.Errorf("AWS returns %s, not %s", got, w)
		}
		return nil
	}
}

func expressionText(expression []types.LFTag) string {
	parts := []string{}
	for _, tag := range expression {
		parts = append(parts, aws.ToString(tag.TagKey)+"="+strings.Join(tag.TagValues, ","))
	}
	return strings.Join(parts, ";")
}

var (
	teamSales = lfTags(testTagKey, []string{"sales"})
	tooLong   = strings.Repeat("n", 256)
)

// tagExpressionAPI records the Lake Formation and STS calls TagExpression makes.
var tagExpressionAPI = map[string]nativetest.Call{
	"GetCallerIdentity": {
		Doc: "https://docs.aws.amazon.com/STS/latest/APIReference/API_GetCallerIdentity.html",
	},
	"CreateLFTagExpression": {
		Doc: apiReference + "API_CreateLFTagExpression.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the LF-tags of the expression exist",
				Break: tagExpressionAgainst(createExpression(nil, "e", nil, lfTags("missing", []string{"x"}))),
				Code:  notFoundCode,
			},
			{
				Rule:  "each value of the expression is a value of its LF-tag",
				Break: tagExpressionAgainst(createExpression(nil, "e", nil, lfTags(testTagKey, []string{"missing"}))),
				Code:  notFoundCode,
			},
			{
				Rule:  "a create fails when an expression with the name already exists",
				Break: tagExpressionAgainst(createExpression(nil, "e", nil, teamSales), createExpression(nil, "e", nil, teamSales)),
				Code:  invalidInputCode,
			},
			{
				Rule:  "Name is 1 to 255 characters",
				Break: tagExpressionAgainst(createExpression(nil, tooLong, nil, teamSales)),
				Code:  tagValidationCode,
			},
			{
				Rule:  "Name has no control characters other than a tab",
				Break: tagExpressionAgainst(createExpression(nil, "a\nb", nil, teamSales)),
				Code:  tagValidationCode,
			},
			{
				Rule:  "Description is at most 2048 characters",
				Break: tagExpressionAgainst(createExpression(nil, "e", aws.String(strings.Repeat("d", 2049)), teamSales)),
				Code:  tagValidationCode,
			},
			{
				Rule:  "Expression is required, and AWS answers an empty one with InvalidInputException, as a run against real AWS showed",
				Break: tagExpressionAgainst(createExpression(nil, "e", nil, nil)),
				Code:  invalidInputCode,
			},
			{
				Rule:  "TagValues has 1 to 50 items",
				Doc:   lfTagDoc,
				Break: tagExpressionAgainst(createExpression(nil, "e", nil, lfTags(testTagKey, []string{}))),
				Code:  tagValidationCode,
			},
			{
				Rule:  "CatalogId is an AWS account ID, as a run against real AWS showed",
				Break: tagExpressionAgainst(createExpression(aws.String("123456789012:s3tablescatalog"), "e", nil, teamSales)),
				Code:  invalidInputCode,
			},
			{
				Rule:  "the caller can't create an expression in another account's catalog without that account's permission",
				Break: tagExpressionAgainst(createExpression(aws.String("111122223333"), "e", nil, teamSales)),
				Code:  accessDeniedCode,
			},
			{
				Rule: "CatalogId defaults to the account ID",
				Check: tagExpressionAgainst(createExpression(aws.String(account), "e", nil, teamSales),
					failsWith(invalidInputCode, createExpression(nil, "e", nil, teamSales))),
			},
			{
				Rule: "AWS stores the name, keys, and values in lowercase, sorts the values, and keeps the last entry of a key given twice",
				Check: tagExpressionAgainst(createExpression(nil, "Mixed", aws.String("d"), lfTags("Team", []string{"Sales", "analytics", "sales"}, testTagKey, []string{"ops"}, testTagKey2, []string{"silver", "gold"})),
					getExpression("mixed", types.LFTagExpression{Name: aws.String("mixed"), Description: aws.String("d"), Expression: lfTags(testTagKey2, []string{"gold", "silver"}, testTagKey, []string{"ops"})})),
			},
			{
				Rule:  "\"*\" matches every value of a key",
				Check: tagExpressionAgainst(createExpression(nil, "e", nil, lfTags(testTagKey, []string{"*"}))),
			},
		},
		Unclear: tagExpressionUnclear,
	},
	"GetLFTagExpression": {
		Doc: apiReference + "API_GetLFTagExpression.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "an expression AWS doesn't have is EntityNotFoundException, as a run against real AWS showed",
				Break: tagExpressionAgainst(getExpression("missing", types.LFTagExpression{})),
				Code:  notFoundCode,
			},
			{
				Rule:  "the name matches whatever its case",
				Check: tagExpressionAgainst(createExpression(nil, "e", nil, teamSales), getExpression("E", types.LFTagExpression{Name: aws.String("e"), Description: aws.String(""), Expression: teamSales})),
			},
		},
		Unclear: "The page doesn't name the error of an expression AWS doesn't have; AWS answered EntityNotFoundException in a run against real AWS, and so does the fake.",
	},
	"UpdateLFTagExpression": {
		Doc: apiReference + "API_UpdateLFTagExpression.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the expression exists",
				Break: tagExpressionAgainst(updateExpression("missing", nil, teamSales)),
				Code:  notFoundCode,
			},
			{
				Rule:  "the LF-tags of the expression exist",
				Break: tagExpressionAgainst(createExpression(nil, "e", nil, teamSales), updateExpression("e", nil, lfTags("missing", []string{"x"}))),
				Code:  notFoundCode,
			},
			{
				Rule:  "Description is at most 2048 characters",
				Break: tagExpressionAgainst(createExpression(nil, "e", nil, teamSales), updateExpression("e", aws.String(strings.Repeat("d", 2049)), teamSales)),
				Code:  tagValidationCode,
			},
			{
				Rule: "an update that leaves out Description keeps it, as a run against real AWS showed, and an empty one removes it",
				Check: tagExpressionAgainst(createExpression(nil, "e", aws.String("d"), teamSales),
					updateExpression("e", nil, lfTags(testTagKey, []string{"ops"})),
					getExpression("e", types.LFTagExpression{Name: aws.String("e"), Description: aws.String("d"), Expression: lfTags(testTagKey, []string{"ops"})}),
					updateExpression("e", aws.String(""), teamSales),
					getExpression("e", types.LFTagExpression{Name: aws.String("e"), Description: aws.String(""), Expression: teamSales})),
			},
		},
		Unclear: tagExpressionUnclear + " AWS answered an update with an empty expression with InternalServiceException, a server error, so the " +
			"handler never sends one, and the fake answers it the same way.",
	},
	"DeleteLFTagExpression": {
		Doc: apiReference + "API_DeleteLFTagExpression.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the expression exists",
				Break: tagExpressionAgainst(deleteExpression("missing")),
				Code:  notFoundCode,
			},
			{
				Rule:  "a deleted expression is gone",
				Check: tagExpressionAgainst(createExpression(nil, "e", nil, teamSales), deleteExpression("e"), failsWith(notFoundCode, deleteExpression("e"))),
			},
		},
		Unclear: "The page doesn't name the error of an expression AWS doesn't have; AWS answered EntityNotFoundException in a run against real AWS, and so does the fake.",
	},
	"ListLFTagExpressions": {
		Doc: apiReference + "API_ListLFTagExpressions.html",
		Rules: []nativetest.Rule{
			{
				Rule: "MaxResults is from 1 to 1000",
				Break: tagExpressionAgainst(func(ctx context.Context, f *tagExpressionFake) error {
					_, err := f.ListLFTagExpressions(ctx, &lakeformation.ListLFTagExpressionsInput{MaxResults: aws.Int32(1001)})
					return err
				}),
				Code: tagValidationCode,
			},
			{
				Rule: "the list pages with NextToken",
				Check: tagExpressionAgainst(createExpression(nil, "a", nil, teamSales), createExpression(nil, "b", nil, teamSales),
					func(ctx context.Context, f *tagExpressionFake) error {
						names := []string{}
						pages := lakeformation.NewListLFTagExpressionsPaginator(f, &lakeformation.ListLFTagExpressionsInput{})
						for pages.HasMorePages() {
							page, err := pages.NextPage(ctx)
							if err != nil {
								return err
							}
							for _, e := range page.LFTagExpressions {
								names = append(names, aws.ToString(e.Name))
							}
						}
						if !slices.Equal(names, []string{"a", "b"}) {
							return fmt.Errorf("AWS lists %v", names)
						}
						return nil
					}),
			},
		},
	},
}

// failsWith returns call as a call that succeeds only when call fails with code.
func failsWith(code string, call tagExpressionCall) tagExpressionCall {
	return func(ctx context.Context, f *tagExpressionFake) error {
		err := call(ctx, f)
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == code {
			return nil
		}
		return fmt.Errorf("the call should fail with %s, not %v", code, err)
	}
}

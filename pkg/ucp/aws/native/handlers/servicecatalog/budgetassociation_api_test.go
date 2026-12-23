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

package servicecatalog

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/servicecatalog"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// budgetCall is a call against a fake Service Catalog API for budget associations, after any calls it needs to set
// up.
type budgetCall func(ctx context.Context, f *budgetFake) error

// budgetAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has
// the fake's budgets, portfolio, and product. It stops at the first call that fails, and returns its error.
func budgetAgainst(calls ...budgetCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addBudgets(store)
		f := newBudgetFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func associateBudget(name string, resource string) budgetCall {
	return func(ctx context.Context, f *budgetFake) error {
		_, err := f.AssociateBudgetWithResource(ctx, &servicecatalog.AssociateBudgetWithResourceInput{BudgetName: aws.String(name), ResourceId: aws.String(resource)})
		return err
	}
}

func disassociateBudget(name string, resource string) budgetCall {
	return func(ctx context.Context, f *budgetFake) error {
		_, err := f.DisassociateBudgetFromResource(ctx, &servicecatalog.DisassociateBudgetFromResourceInput{BudgetName: aws.String(name), ResourceId: aws.String(resource)})
		return err
	}
}

// listBudgets returns a call that lists the budgets of the resource, and fails unless AWS lists want.
func listBudgets(resource string, want ...string) budgetCall {
	return func(ctx context.Context, f *budgetFake) error {
		out, err := f.ListBudgetsForResource(ctx, &servicecatalog.ListBudgetsForResourceInput{ResourceId: aws.String(resource)})
		if err != nil {
			return err
		}
		got := []string{}
		for _, b := range out.Budgets {
			got = append(got, aws.ToString(b.BudgetName))
		}
		if !slices.Equal(got, want) {
			return fmt.Errorf("AWS lists %v, not %v", got, want)
		}
		return nil
	}
}

// budgetUnclear is what the pages of the calls leave unclear.
const budgetUnclear = "The pages don't give the pattern of BudgetName. AWS answered a name with :, \\, /action/, or a script " +
	"tag with InvalidParametersException in runs against real AWS, which is the pattern of AWS Budgets' BudgetName, and a " +
	"name or an ID longer than 100 characters, or an ID outside its pattern, with ValidationException. The fake does the " +
	"same. The pages don't say that an ID must start with port- or prod-; AWS answered InvalidParametersException for one " +
	"that doesn't in those runs, and ResourceNotFoundException for a portfolio or product it doesn't have, including one " +
	"whose case differs, and so does the fake."

// budgetAPI records the Service Catalog calls BudgetAssociation makes.
var budgetAPI = map[string]nativetest.Call{
	"AssociateBudgetWithResource": {
		Doc: apiReference + "API_AssociateBudgetWithResource.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "BudgetName is 1 to 100 characters",
				Break: budgetAgainst(associateBudget(strings.Repeat("a", 101), budgetTestPortfolio)),
				Code:  budgetValidation,
			},
			{
				Rule:  "ResourceId is 1 to 100 characters",
				Break: budgetAgainst(associateBudget(budgetTestBudget, "port-"+strings.Repeat("a", 96))),
				Code:  budgetValidation,
			},
			{
				Rule:  "ResourceId matches ^[a-zA-Z0-9_\\-]*",
				Break: budgetAgainst(associateBudget(budgetTestBudget, "port-a.b")),
				Code:  budgetValidation,
			},
			{
				Rule:  "ResourceId is a portfolio ID or a product ID",
				Break: budgetAgainst(associateBudget(budgetTestBudget, "abc")),
				Code:  budgetInvalid,
			},
			{
				Rule:  "BudgetName matches the pattern of an AWS Budgets budget name",
				Break: budgetAgainst(associateBudget("a/action/b", budgetTestPortfolio)),
				Code:  budgetInvalid,
				Doc:   "https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_budgets_Budget.html",
			},
			{
				Rule:  "the budget exists",
				Break: budgetAgainst(associateBudget(budgetTestMissing, budgetTestPortfolio)),
				Code:  budgetNotFound,
			},
			{
				Rule:  "the portfolio or product exists",
				Break: budgetAgainst(associateBudget(budgetTestBudget, budgetTestGone)),
				Code:  budgetNotFound,
			},
			{
				Rule:  "an association AWS has is a duplicate",
				Break: budgetAgainst(associateBudget(budgetTestBudget, budgetTestPortfolio), associateBudget(budgetTestBudget, budgetTestPortfolio)),
				Code:  budgetDuplicate,
			},
			{
				Rule:  "a portfolio or product has at most one budget",
				Break: budgetAgainst(associateBudget(budgetTestBudget, budgetTestPortfolio), associateBudget(budgetTestOther, budgetTestPortfolio)),
				Code:  budgetDuplicate,
			},
			{
				Rule: "a budget can be associated with more than one portfolio or product",
				Check: budgetAgainst(associateBudget(budgetTestBudget, budgetTestPortfolio), associateBudget(budgetTestBudget, budgetTestProduct),
					listBudgets(budgetTestPortfolio, budgetTestBudget), listBudgets(budgetTestProduct, budgetTestBudget)),
			},
		},
		Unclear: budgetUnclear + " The page names DuplicateResourceException without saying when; AWS answered it for an " +
			"association it had and for a portfolio or product with another budget in those runs, and so does the fake. The " +
			"page names LimitExceededException without saying when, so the fake never answers it.",
	},
	"DisassociateBudgetFromResource": {
		Doc: apiReference + "API_DisassociateBudgetFromResource.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the budget is associated with the resource",
				Break: budgetAgainst(associateBudget(budgetTestBudget, budgetTestPortfolio), disassociateBudget(budgetTestOther, budgetTestPortfolio)),
				Code:  budgetNotFound,
			},
			{
				Rule:  "ResourceId matches ^[a-zA-Z0-9_\\-]*",
				Break: budgetAgainst(disassociateBudget(budgetTestBudget, "port-a.b")),
				Code:  budgetValidation,
			},
			{
				Rule: "a removed budget is no longer listed, and the resource's other associations stay",
				Check: budgetAgainst(associateBudget(budgetTestBudget, budgetTestPortfolio), associateBudget(budgetTestBudget, budgetTestProduct),
					disassociateBudget(budgetTestBudget, budgetTestPortfolio), listBudgets(budgetTestPortfolio), listBudgets(budgetTestProduct, budgetTestBudget)),
			},
		},
		Unclear: budgetUnclear + " AWS answered a removal for a portfolio it doesn't have with ResourceNotFoundException in " +
			"those runs, naming the budget as not associated, and so does the fake.",
	},
	"ListBudgetsForResource": {
		Doc: apiReference + "API_ListBudgetsForResource.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the portfolio or product exists",
				Break: budgetAgainst(listBudgets(budgetTestGone)),
				Code:  budgetNotFound,
			},
			{
				Rule: "PageSize is from 0 to 20",
				Break: budgetAgainst(func(ctx context.Context, f *budgetFake) error {
					_, err := f.ListBudgetsForResource(ctx, &servicecatalog.ListBudgetsForResourceInput{ResourceId: aws.String(budgetTestPortfolio), PageSize: 21})
					return err
				}),
				Code: budgetValidation,
			},
			{
				Rule: "PageToken is at most 2024 characters",
				Break: budgetAgainst(func(ctx context.Context, f *budgetFake) error {
					_, err := f.ListBudgetsForResource(ctx, &servicecatalog.ListBudgetsForResourceInput{ResourceId: aws.String(budgetTestPortfolio), PageToken: aws.String(strings.Repeat("a", 2025))})
					return err
				}),
				Code: budgetValidation,
			},
			{
				Rule:  "a resource without a budget lists none",
				Check: budgetAgainst(listBudgets(budgetTestProduct)),
			},
		},
		Unclear: budgetUnclear + " The page doesn't say how soon AWS lists a change; AWS listed it at once in those runs, " +
			"and so does the fake. The page doesn't give the code of an invalid PageSize or PageToken; AWS answered a " +
			"PageSize of 21 with ValidationException in those runs, and the fake answers both with it.",
	},
}

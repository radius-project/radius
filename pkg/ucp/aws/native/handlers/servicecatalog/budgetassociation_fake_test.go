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
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/servicecatalog"
	"github.com/aws/aws-sdk-go-v2/service/servicecatalog/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
)

const (
	// budgetTestBudget and budgetTestOther are budgets of the fake, and budgetTestMissing one it doesn't have.
	budgetTestBudget  = "radius-monthly"
	budgetTestOther   = "radius|weekly"
	budgetTestMissing = "radius-missing"

	// budgetTestPortfolio and budgetTestProduct are resources of the fake, and budgetTestGone a portfolio it doesn't
	// have.
	budgetTestPortfolio = "port-abcdefghijklm"
	budgetTestProduct   = "prod-abcdefghijklm"
	budgetTestGone      = "port-zzzzzzzzzzzzz"

	// budgetStoreType and budgetTargetStoreType keep the fake's budgets and portfolios and products in the store,
	// apart from the associations the handler serves.
	budgetStoreType       = "AWS::Budgets::Budget"
	budgetTargetStoreType = "AWS::ServiceCatalog::BudgetTarget"

	// budgetValidation and budgetInvalid are the codes of a value AWS doesn't take: budgetValidation for a length or a
	// resource ID pattern, budgetInvalid for a budget name pattern or a resource ID that names no portfolio or product.
	budgetValidation = "ValidationException"
	budgetInvalid    = "InvalidParametersException"
)

// budgetIDPattern is the pattern AWS documents for ResourceId.
var budgetIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_\-]*$`)

// addBudgets adds the fake's budgets, portfolio, and product to store.
func addBudgets(store *awsfake.CloudControl) {
	for _, name := range []string{budgetTestBudget, budgetTestOther} {
		store.Put(budgetStoreType, name, map[string]any{})
	}
	for _, id := range []string{budgetTestPortfolio, budgetTestProduct} {
		store.Put(budgetTargetStoreType, id, map[string]any{})
	}
}

// budgetFake is an in-memory Service Catalog API for budget associations. It keeps them in an awsfake store, in the
// type's property format, so the suite's Cloud Control sees the same resources. It follows the rules in budgetAPI.
type budgetFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var _ BudgetAPI = (*budgetFake)(nil)

func newBudgetFake(store *awsfake.CloudControl) *budgetFake {
	return &budgetFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func budgetFault(code string, message string) error {
	return &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient}
}

func (f *budgetFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// checkResource returns the error AWS answers a call for the resource ID with, or nil.
func (f *budgetFake) checkResource(id string) error {
	switch {
	case utf8.RuneCountInString(id) < 1 || utf8.RuneCountInString(id) > 100 || !budgetIDPattern.MatchString(id):
		return budgetFault(budgetValidation, "1 validation error detected: Value '"+id+"' at 'resourceId' failed to satisfy constraint")
	case !strings.HasPrefix(id, "port-") && !strings.HasPrefix(id, "prod-"):
		return budgetFault(budgetInvalid, "Resource id "+id+" must start with prod- or port-")
	case f.store.Resource(budgetTargetStoreType, id) == nil:
		return budgetFault(budgetNotFound, "Resource "+id+" not found.")
	}
	return nil
}

// checkName returns the error AWS answers a budget name with, or nil.
func checkName(name string) error {
	switch {
	case utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > 100:
		return budgetFault(budgetValidation, "1 validation error detected: Value at 'budgetName' failed to satisfy constraint: Member must have length less than or equal to 100")
	case !validBudgetName(name):
		return budgetFault(budgetInvalid, "1 validation error detected: Value at 'budgetName' failed to satisfy constraint: Member must satisfy regular expression pattern")
	}
	return nil
}

// budgetOf returns the budget associated with the resource, or "".
func (f *budgetFake) budgetOf(resource string) string {
	for _, id := range f.store.List(budgetAssociationType) {
		if i := strings.LastIndex(id, "|"); id[i+1:] == resource {
			return id[:i]
		}
	}
	return ""
}

func (f *budgetFake) AssociateBudgetWithResource(ctx context.Context, in *servicecatalog.AssociateBudgetWithResourceInput, _ ...func(*servicecatalog.Options)) (*servicecatalog.AssociateBudgetWithResourceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AssociateBudgetWithResource"); err != nil {
		return nil, err
	}
	name, resource := aws.ToString(in.BudgetName), aws.ToString(in.ResourceId)
	if err := checkName(name); err != nil {
		return nil, err
	}
	if err := f.checkResource(resource); err != nil {
		return nil, err
	}
	if f.store.Resource(budgetStoreType, name) == nil {
		return nil, budgetFault(budgetNotFound, "Unable to get budget: "+name+" - the budget doesn't exist.")
	}
	if f.budgetOf(resource) != "" {
		return nil, budgetFault(budgetDuplicate, "BudgetAssociation already exists on resource "+resource)
	}
	f.store.Put(budgetAssociationType, name+"|"+resource, map[string]any{"BudgetName": name, "ResourceId": resource})
	return &servicecatalog.AssociateBudgetWithResourceOutput{}, nil
}

func (f *budgetFake) DisassociateBudgetFromResource(ctx context.Context, in *servicecatalog.DisassociateBudgetFromResourceInput, _ ...func(*servicecatalog.Options)) (*servicecatalog.DisassociateBudgetFromResourceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DisassociateBudgetFromResource"); err != nil {
		return nil, err
	}
	name, resource := aws.ToString(in.BudgetName), aws.ToString(in.ResourceId)
	if err := checkName(name); err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(resource) > 100 || !budgetIDPattern.MatchString(resource) {
		return nil, budgetFault(budgetValidation, "1 validation error detected: Value '"+resource+"' at 'resourceId' failed to satisfy constraint")
	}
	id := name + "|" + resource
	if f.store.Resource(budgetAssociationType, id) == nil {
		return nil, budgetFault(budgetNotFound, "Budget with name "+name+" is not associated with resource "+resource)
	}
	f.store.Remove(budgetAssociationType, id)
	return &servicecatalog.DisassociateBudgetFromResourceOutput{}, nil
}

func (f *budgetFake) ListBudgetsForResource(ctx context.Context, in *servicecatalog.ListBudgetsForResourceInput, _ ...func(*servicecatalog.Options)) (*servicecatalog.ListBudgetsForResourceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListBudgetsForResource"); err != nil {
		return nil, err
	}
	if in.PageSize < 0 || in.PageSize > 20 {
		return nil, budgetFault(budgetValidation, "1 validation error detected: Value at 'pageSize' failed to satisfy constraint: Member must have value less than or equal to 20")
	}
	if utf8.RuneCountInString(aws.ToString(in.PageToken)) > 2024 || !pageTokenPattern.MatchString(aws.ToString(in.PageToken)) {
		return nil, budgetFault(budgetValidation, "1 validation error detected: Value at 'pageToken' failed to satisfy constraint")
	}
	resource := aws.ToString(in.ResourceId)
	if err := f.checkResource(resource); err != nil {
		return nil, err
	}
	out := &servicecatalog.ListBudgetsForResourceOutput{Budgets: []types.BudgetDetail{}}
	if name := f.budgetOf(resource); name != "" {
		out.Budgets = append(out.Budgets, types.BudgetDetail{BudgetName: aws.String(name)})
	}
	return out, nil
}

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
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/servicecatalog"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const budgetAssociationType = "AWS::ServiceCatalog::BudgetAssociation"

// BudgetAPI is the part of the Service Catalog client BudgetAssociation uses.
type BudgetAPI interface {
	AssociateBudgetWithResource(ctx context.Context, params *servicecatalog.AssociateBudgetWithResourceInput, optFns ...func(*servicecatalog.Options)) (*servicecatalog.AssociateBudgetWithResourceOutput, error)
	DisassociateBudgetFromResource(ctx context.Context, params *servicecatalog.DisassociateBudgetFromResourceInput, optFns ...func(*servicecatalog.Options)) (*servicecatalog.DisassociateBudgetFromResourceOutput, error)
	ListBudgetsForResource(ctx context.Context, params *servicecatalog.ListBudgetsForResourceInput, optFns ...func(*servicecatalog.Options)) (*servicecatalog.ListBudgetsForResourceOutput, error)
}

var (
	_ native.Handler           = (*BudgetAssociation)(nil)
	_ native.IdentifierEncoder = (*BudgetAssociation)(nil)
	_ native.Validator         = (*BudgetAssociation)(nil)

	// budgetResourceID is the form of a portfolio or product ID AWS takes. AWS keeps IDs case-sensitive, so one ID
	// names one resource.
	budgetResourceID = regexp.MustCompile(`^(?:port|prod)-[a-zA-Z0-9_-]{1,95}$`)

	// budgetScript is a script tag AWS Budgets doesn't take in a budget name.
	budgetScript = regexp.MustCompile(`(?i)<script>.*</script>`)
)

const (
	// budgetNotFound is the code of a budget, portfolio, or product AWS doesn't have, and of a budget that isn't
	// associated with the resource. budgetDuplicate is the code of an association with a resource that already has a
	// budget, this one or another.
	budgetNotFound  = "ResourceNotFoundException"
	budgetDuplicate = "DuplicateResourceException"

	// budgetCreateVisibility is how long after AssociateBudgetWithResource ListBudgetsForResource may still not list
	// the budget (native.Options.CreateVisibility). AWS listed it at once in runs against real AWS, and its docs don't
	// say, so this is a margin, not a measurement.
	budgetCreateVisibility = 15 * time.Second
)

// BudgetAssociation serves AWS::ServiceCatalog::BudgetAssociation: an AWS Budgets budget associated with a Service
// Catalog portfolio or product, with AssociateBudgetWithResource. Its identifier is BudgetName and ResourceId joined
// with "|", which the template gives. A portfolio or product has at most one budget, and one budget can be associated
// with many. AWS has no call that changes an association, so every property is create-only.
type BudgetAssociation struct {
	api BudgetAPI
}

// NewBudgetAssociation returns the handler for Service Catalog budget associations.
func NewBudgetAssociation(api BudgetAPI) *BudgetAssociation {
	return &BudgetAssociation{api: api}
}

// TypeName returns AWS::ServiceCatalog::BudgetAssociation.
func (h *BudgetAssociation) TypeName() string {
	return budgetAssociationType
}

// Options returns how UCP uses the handler.
func (h *BudgetAssociation) Options() native.Options {
	return native.Options{
		List:             native.ListParent,
		Recovery:         native.RecoverByIdentifier,
		CreateVisibility: budgetCreateVisibility,
	}
}

// validBudgetName reports whether AWS takes the budget name: 1 to 100 characters, without ":" or "\", "/action/", or
// a script tag.
func validBudgetName(s string) bool {
	return utf8.RuneCountInString(s) <= 100 && !strings.ContainsAny(s, `:\`) && !strings.Contains(s, "/action/") && !budgetScript.MatchString(s)
}

// budgetRules are the rules of the template's values, so UCP rejects one AWS wouldn't take, such as "", before any
// AWS call.
var budgetRules = []awsapi.StringRule{
	{Name: "BudgetName", Want: "a budget name of at most 100 characters, without :, \\, /action/, or a script tag", Valid: validBudgetName},
	{Name: "ResourceId", Want: "the ID of a portfolio or product, such as port-abcdefghijklm", Valid: budgetResourceID.MatchString},
}

// Identifier checks the template's values, so UCP rejects one AWS wouldn't take before any AWS call, and returns
// BudgetName and ResourceId joined with "|", or "" when the template leaves either out.
func (h *BudgetAssociation) Identifier(properties map[string]any) (string, error) {
	if err := awsapi.CheckStrings(budgetAssociationType, properties, budgetRules...); err != nil {
		return "", err
	}
	budget, resource := awsapi.String(properties, "BudgetName"), awsapi.String(properties, "ResourceId")
	if budget == "" || resource == "" {
		return "", nil
	}
	return budget + "|" + resource, nil
}

// Validate checks the template's values before UCP reads AWS or saves anything for it, so a template AWS wouldn't take
// never reaches AWS, even for an alias that already has a resource.
func (h *BudgetAssociation) Validate(properties map[string]any) error {
	_, err := h.Identifier(properties)
	return err
}

// splitBudget returns the budget name and the resource ID of an identifier. A budget name can hold "|", and a
// resource ID can't, so the ID is after the last one.
func (h *BudgetAssociation) splitBudget(identifier string) (string, string, error) {
	i := strings.LastIndex(identifier, "|")
	budget, resource := identifier[:max(i, 0)], identifier[i+1:]
	if checked, err := h.Identifier(map[string]any{"BudgetName": budget, "ResourceId": resource}); err != nil || checked != identifier {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be BudgetName|ResourceId", identifier, budgetAssociationType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return budget, resource, nil
}

// budgets returns the names of the budgets associated with the resource, or ErrNotFound when AWS has no such
// resource.
func (h *BudgetAssociation) budgets(ctx context.Context, region string, resource string) ([]string, error) {
	out := []string{}
	pages := servicecatalog.NewListBudgetsForResourcePaginator(h.api, &servicecatalog.ListBudgetsForResourceInput{ResourceId: aws.String(resource)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, inRegion(region))
		if err != nil {
			return nil, awsapi.NotFound(err, budgetNotFound)
		}
		for _, b := range page.Budgets {
			out = append(out, aws.ToString(b.BudgetName))
		}
	}
	return out, nil
}

// Read returns the association's properties, or ErrNotFound when AWS doesn't list the budget for the resource.
func (h *BudgetAssociation) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	budget, resource, err := h.splitBudget(identifier)
	if err != nil {
		return nil, err
	}
	names, err := h.budgets(ctx, region, resource)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if name == budget {
			return map[string]any{"BudgetName": budget, "ResourceId": resource}, nil
		}
	}
	return nil, native.ErrNotFound
}

// duplicateBudget returns the failure of a create AWS answered with DuplicateResourceException on the call's only
// attempt, which AWS answers when the resource has this budget or another. No earlier attempt of the call could have
// associated the budget, so AWS had the association before the create, and the create made nothing: the outcome is
// rejected and the create returns no identifier, so UCP keeps no record that a later delete could use on it. A create
// the SDK sent again gets awsapi.Rejected's unknown outcome instead, because an earlier attempt may have associated it.
func (h *BudgetAssociation) duplicateBudget(ctx context.Context, region string, budget string, resource string, err error) error {
	names, readErr := h.budgets(ctx, region, resource)
	switch {
	case readErr != nil || len(names) == 0:
		return awsapi.Rejected(err)
	case slices.Contains(names, budget):
		return &native.Failure{
			Message:     fmt.Sprintf("AWS already associates the budget %q with %s, which this deploy didn't make, so UCP changed nothing and took nothing. Deploy again to take the association over, or remove it in AWS.", budget, resource),
			ClientError: true,
			Conflict:    true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return awsapi.Invalid(budgetAssociationType, "ResourceId", "a portfolio or product without another budget, because AWS associates at most one budget with each")
}

// Create associates the budget with the resource.
func (h *BudgetAssociation) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier, err := h.Identifier(request.Properties)
	if err != nil {
		return "", err
	}
	if identifier == "" {
		return "", awsapi.Invalid(budgetAssociationType, "BudgetName and ResourceId", "set")
	}
	budget, resource, _ := h.splitBudget(identifier)
	_, err = h.api.AssociateBudgetWithResource(ctx, &servicecatalog.AssociateBudgetWithResourceInput{
		BudgetName: aws.String(budget),
		ResourceId: aws.String(resource),
	}, inRegion(request.Region))
	if awsapi.HasCode(err, budgetDuplicate) && !awsapi.Retried(err) {
		err = h.duplicateBudget(ctx, request.Region, budget, resource, err)
	} else {
		err = awsapi.Rejected(err)
	}
	var failure *native.Failure
	if err == nil || errors.As(err, &failure) && failure.Outcome != native.OutcomeRejected || !errors.As(err, &failure) && !ucp_aws.IsClientFault(err) {
		// AWS may have associated the budget when it didn't reject the call, such as when the response was lost.
		return identifier, err
	}
	return "", err
}

// Update changes nothing: every property identifies the association, so UCP rejects a change to any of them before it
// calls the handler.
func (h *BudgetAssociation) Update(ctx context.Context, request native.UpdateRequest) error {
	_, err := h.Identifier(request.Desired)
	return err
}

// Delete removes the budget from the resource. AWS answers a removal of a budget the resource doesn't have, or of a
// resource it doesn't have, with ResourceNotFoundException.
func (h *BudgetAssociation) Delete(ctx context.Context, region string, identifier string) error {
	budget, resource, err := h.splitBudget(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.DisassociateBudgetFromResource(ctx, &servicecatalog.DisassociateBudgetFromResourceInput{
		BudgetName: aws.String(budget),
		ResourceId: aws.String(resource),
	}, inRegion(region))
	return awsapi.Rejected(awsapi.NotFound(err, budgetNotFound))
}

// List returns an error: AWS lists budgets only for one portfolio or product.
func (h *BudgetAssociation) List(ctx context.Context, region string) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", budgetAssociationType)
}

// Progress reads the association. A create is done once AWS lists the budget for the resource, and a delete once it
// no longer does.
func (h *BudgetAssociation) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	if _, err := h.Read(ctx, region, identifier); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: "associated", Waiting: "removed"}, nil
	}
	return native.Progress{Done: true, State: "associated"}, nil
}

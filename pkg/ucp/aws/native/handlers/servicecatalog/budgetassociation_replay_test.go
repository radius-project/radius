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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/servicecatalog"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsreplay"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

// The recordings need an AWS Budgets budget, RADIUS_REC_BUDGET_NAME, and a Service Catalog portfolio without a budget,
// RADIUS_REC_PORTFOLIO_ID.

// Test_Replay_BudgetAssociation associates a budget with a portfolio and removes it, against AWS's responses. Every
// property is create-only, so there is no update step.
func Test_Replay_BudgetAssociation(t *testing.T) {
	s := awsreplay.New(t, "testdata/budgetassociation.json")
	api := servicecatalog.NewFromConfig(s.Config(t.Context()))
	nativetest.Lifecycle{
		Handler: NewBudgetAssociation(api),
		Session: s,
		Properties: map[string]any{
			"BudgetName": s.Input("RADIUS_REC_BUDGET_NAME"),
			"ResourceId": s.Input("RADIUS_REC_PORTFOLIO_ID"),
		},
		Poll: 5 * time.Second,
	}.Run(t)
}

// Test_Replay_BudgetAssociationRejected associates a budget AWS doesn't have with the portfolio, and removes it. AWS
// answers the association with ResourceNotFoundException, so UCP answers 400, and the removal with
// ResourceNotFoundException too, which is not found, so a delete removes only the record.
func Test_Replay_BudgetAssociationRejected(t *testing.T) {
	s := awsreplay.New(t, "testdata/budgetassociationrejected.json")
	h := NewBudgetAssociation(servicecatalog.NewFromConfig(s.Config(t.Context())))
	budget, portfolio := s.Input("RADIUS_REC_BUDGET_NAME")+"-missing", s.Input("RADIUS_REC_PORTFOLIO_ID")
	end := s.Scope(budgetAssociationType, "create")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: awsreplay.Region, Properties: map[string]any{"BudgetName": budget, "ResourceId": portfolio}})
	end()
	require.Empty(t, id, "AWS associated nothing")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.ClientError)
	require.Equal(t, native.OutcomeRejected, failure.Outcome)
	require.Contains(t, failure.Message, budgetNotFound)

	end = s.Scope(budgetAssociationType, "delete")
	require.ErrorIs(t, h.Delete(t.Context(), awsreplay.Region, budget+"|"+portfolio), native.ErrNotFound)
	end()
}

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
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/servicecatalog"
	"github.com/aws/smithy-go/encoding/cbor"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const budgetTestID = budgetTestBudget + "|" + budgetTestPortfolio

func handwrittenSchema(t *testing.T, file string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + file)
	require.NoError(t, err)
	return string(b)
}

// budgetProps returns the properties of the association of budgetTestBudget with budgetTestPortfolio, with changes,
// where a nil value removes the property.
func budgetProps(changes map[string]any) map[string]any {
	properties := map[string]any{"BudgetName": budgetTestBudget, "ResourceId": budgetTestPortfolio}
	for k, v := range changes {
		if v == nil {
			delete(properties, k)
		} else {
			properties[k] = v
		}
	}
	return properties
}

func newBudgetAPI() *budgetFake {
	store := awsfake.NewCloudControl()
	addBudgets(store)
	return newBudgetFake(store)
}

// requireBudgetFailure checks that err is a native.Failure with the outcome and client error, and returns its message.
func requireBudgetFailure(t *testing.T, err error, outcome native.Outcome, clientError bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, clientError, failure.ClientError, failure.Message)
	return failure.Message
}

func Test_Suite_BudgetAssociation(t *testing.T) {
	nativetest.Run(t, budgetSuite(t))
}

// budgetSuite returns the shared suite's settings for BudgetAssociation.
func budgetSuite(t *testing.T) nativetest.Suite {
	return nativetest.Suite{
		TypeName:    budgetAssociationType,
		Schema:      handwrittenSchema(t, "aws-servicecatalog-budgetassociation.json"),
		Metadata:    handwrittenSchema(t, "aws-servicecatalog-budgetassociation.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addBudgets(store)
			return NewBudgetAssociation(newBudgetFake(store))
		},
		Properties:       budgetProps(nil),
		Identifier:       budgetTestID,
		Changed:          budgetProps(nil),
		CreateOnlyChange: budgetProps(map[string]any{"ResourceId": budgetTestProduct}),
		IdentifierProperties: func(identifier string) map[string]any {
			i := strings.LastIndex(identifier, "|")
			return map[string]any{"BudgetName": identifier[:i], "ResourceId": identifier[i+1:]}
		},
		Invalid: []map[string]any{
			budgetProps(map[string]any{"BudgetName": strings.Repeat("a", 101)}),
			budgetProps(map[string]any{"BudgetName": "a:b"}),
			budgetProps(map[string]any{"BudgetName": `a\b`}),
			budgetProps(map[string]any{"BudgetName": "a/action/b"}),
			budgetProps(map[string]any{"BudgetName": "<SCRIPT>x</script>"}),
			budgetProps(map[string]any{"ResourceId": "abc"}),
			budgetProps(map[string]any{"ResourceId": "port-"}),
			budgetProps(map[string]any{"ResourceId": "port-a.b"}),
			budgetProps(map[string]any{"ResourceId": "port-" + strings.Repeat("a", 96)}),
			budgetProps(map[string]any{"ResourceId": 7}),
		},
		EmptyRejected: []string{"BudgetName", "ResourceId"},
		API:           budgetAPI,
	}
}

// Test_BudgetAssociation_InvalidPut checks that a PUT of an alias that already has a resource, with a value AWS
// wouldn't take, gets 400 before any AWS call.
func Test_BudgetAssociation_InvalidPut(t *testing.T) {
	suite := budgetSuite(t)
	var api *budgetFake
	suite.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		addBudgets(store)
		api = newBudgetFake(store)
		return NewBudgetAssociation(api)
	}
	d := nativetest.NewDeployment(t, suite)
	d.Deploy(budgetProps(nil))
	for _, name := range []string{"a/action/b", "<SCRIPT>x</script>"} {
		clear(api.calls)
		status, id := d.Put(budgetProps(map[string]any{"BudgetName": name}))
		require.Equal(t, http.StatusBadRequest, status)
		require.Equal(t, budgetTestID, id, "the record keeps the resource")
		require.Empty(t, api.calls, "nothing reaches AWS")
	}
}

func Test_BudgetAssociation_Identifier(t *testing.T) {
	h := NewBudgetAssociation(newBudgetAPI())
	id, err := h.Identifier(budgetProps(map[string]any{"BudgetName": budgetTestOther, "ResourceId": budgetTestProduct}))
	require.NoError(t, err)
	require.Equal(t, budgetTestOther+"|"+budgetTestProduct, id)
	_, err = h.Read(t.Context(), region, id)
	require.ErrorIs(t, err, native.ErrNotFound, "a budget name with | splits at the last one")
	id, err = h.Identifier(budgetProps(map[string]any{"ResourceId": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without the resource doesn't give the identifier")

	for _, bad := range []string{"", budgetTestBudget, budgetTestBudget + "|", "|" + budgetTestPortfolio, budgetTestPortfolio + "|" + budgetTestBudget} {
		_, err := h.Read(t.Context(), region, bad)
		_ = requireBudgetFailure(t, err, native.OutcomeRejected, true)
		_ = requireBudgetFailure(t, h.Delete(t.Context(), region, bad), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), region, bad, native.OperationCreate)
		_ = requireBudgetFailure(t, err, native.OutcomeRejected, true)
	}
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(map[string]any{"BudgetName": nil})})
	require.Contains(t, requireBudgetFailure(t, err, native.OutcomeRejected, true), "must be set")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(map[string]any{"BudgetName": "a:b"})})
	_ = requireBudgetFailure(t, err, native.OutcomeRejected, true)
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: budgetTestID, Desired: budgetProps(nil)}))
	_ = requireBudgetFailure(t, h.Update(t.Context(), native.UpdateRequest{Region: region, Identifier: budgetTestID, Desired: budgetProps(map[string]any{"ResourceId": "x"})}), native.OutcomeRejected, true)
}

func Test_BudgetAssociation_Create(t *testing.T) {
	api := newBudgetAPI()
	h := NewBudgetAssociation(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(nil)})
	require.NoError(t, err)
	require.Equal(t, budgetTestID, id)
	progress, err := h.Progress(t.Context(), region, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	properties, err := h.Read(t.Context(), region, id)
	require.NoError(t, err)
	require.Equal(t, budgetProps(nil), properties)

	id, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(nil)})
	require.Empty(t, id, "AWS had the association before the create, which made nothing")
	require.Contains(t, requireBudgetFailure(t, err, native.OutcomeRejected, true), "this deploy didn't make")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Conflict, "UCP answers 409")

	id, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(map[string]any{"BudgetName": budgetTestOther})})
	require.Empty(t, id)
	require.Contains(t, requireBudgetFailure(t, err, native.OutcomeRejected, true), "AWS associates at most one budget with each")

	id, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(map[string]any{"ResourceId": budgetTestProduct})})
	require.NoError(t, err, "one budget can be associated with many resources")
	require.Equal(t, budgetTestBudget+"|"+budgetTestProduct, id)

	for _, properties := range []map[string]any{
		budgetProps(map[string]any{"BudgetName": budgetTestMissing, "ResourceId": budgetTestProduct}),
		budgetProps(map[string]any{"ResourceId": budgetTestGone}),
	} {
		id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: properties})
		require.Empty(t, id, "AWS associated nothing")
		require.ErrorContains(t, err, budgetNotFound)
	}
}

// Test_BudgetAssociation_Duplicate checks what a create returns when AWS answers DuplicateResourceException and the
// read that follows can't tell why.
func Test_BudgetAssociation_Duplicate(t *testing.T) {
	api := newBudgetAPI()
	h := NewBudgetAssociation(api)
	api.errs["AssociateBudgetWithResource"] = budgetFault(budgetDuplicate, "BudgetAssociation already exists")

	id, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(nil)})
	require.Empty(t, id)
	require.ErrorContains(t, err, budgetDuplicate, "AWS's answer stands when the resource lists no budget")

	api.errs["ListBudgetsForResource"] = budgetFault("ThrottlingException", "Rate exceeded")
	id, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(nil)})
	require.Empty(t, id)
	require.ErrorContains(t, err, budgetDuplicate, "AWS's answer stands when the read fails")
}

// associatedFirst is a BudgetAssociation whose create finds the association already made, as when another writer
// associates the budget after UCP read AWS and before its create.
type associatedFirst struct {
	*BudgetAssociation
	api *budgetFake
}

func (h *associatedFirst) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	_, _ = h.api.AssociateBudgetWithResource(ctx, &servicecatalog.AssociateBudgetWithResourceInput{
		BudgetName: aws.String(awsapi.String(request.Properties, "BudgetName")),
		ResourceId: aws.String(awsapi.String(request.Properties, "ResourceId")),
	})
	return h.BudgetAssociation.Create(ctx, request)
}

// Test_BudgetAssociation_DuplicateTakesNothing checks that a create AWS answers, on its only attempt, with an
// association another writer made takes nothing: the PUT gets 409 and UCP keeps no identifier, and a DELETE of the
// alias leaves the association in AWS.
func Test_BudgetAssociation_DuplicateTakesNothing(t *testing.T) {
	suite := budgetSuite(t)
	var api *budgetFake
	suite.NewHandler = func(store *awsfake.CloudControl) native.Handler {
		addBudgets(store)
		api = newBudgetFake(store)
		return &associatedFirst{BudgetAssociation: NewBudgetAssociation(api), api: api}
	}
	d := nativetest.NewDeployment(t, suite)
	status, id := d.Put(budgetProps(nil))
	require.Equal(t, http.StatusConflict, status)
	require.Empty(t, id, "UCP keeps no identifier a later delete could use")

	clear(api.calls)
	require.Less(t, d.Delete(), http.StatusBadRequest)
	require.Zero(t, api.calls["DisassociateBudgetFromResource"], "UCP removes nothing in AWS")
	_, err := NewBudgetAssociation(api).Read(t.Context(), region, budgetTestID)
	require.NoError(t, err, "the association another writer made stays")
}

func Test_BudgetAssociation_Delete(t *testing.T) {
	api := newBudgetAPI()
	h := NewBudgetAssociation(api)
	require.ErrorIs(t, h.Delete(t.Context(), region, budgetTestID), native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), region, budgetTestBudget+"|"+budgetTestGone), native.ErrNotFound)

	_, err := h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(nil)})
	require.NoError(t, err)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(map[string]any{"ResourceId": budgetTestProduct})})
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), region, budgetTestID))
	_, err = h.Progress(t.Context(), region, budgetTestID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Read(t.Context(), region, budgetTestBudget+"|"+budgetTestProduct)
	require.NoError(t, err, "a removal leaves the budget's other associations")

	api.errs["DisassociateBudgetFromResource"] = budgetFault(budgetValidation, "no")
	err = h.Delete(t.Context(), region, budgetTestBudget+"|"+budgetTestProduct)
	require.ErrorContains(t, err, budgetValidation)
	require.NotErrorIs(t, err, native.ErrNotFound)
	progress, err := h.Progress(t.Context(), region, budgetTestBudget+"|"+budgetTestProduct, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "associated", Waiting: "removed"}, progress)
}

func Test_BudgetAssociation_ReadErrors(t *testing.T) {
	api := newBudgetAPI()
	h := NewBudgetAssociation(api)
	_, err := h.Read(t.Context(), region, budgetTestBudget+"|"+budgetTestGone)
	require.ErrorIs(t, err, native.ErrNotFound, "a portfolio AWS doesn't have has no budget")

	api.errs["ListBudgetsForResource"] = budgetFault("ThrottlingException", "Rate exceeded")
	_, err = h.Read(t.Context(), region, budgetTestID)
	require.ErrorContains(t, err, "ThrottlingException")
	require.NotErrorIs(t, err, native.ErrNotFound)

	_, err = h.List(t.Context(), region)
	require.ErrorContains(t, err, "can't be listed")
}

// Test_BudgetAssociation_Retried checks a create that AWS answers with DuplicateResourceException. After a first
// attempt that got a server error, which AWS may have applied, the create keeps the identifier and its outcome is
// unknown, even when AWS lists the budget. Without one, the handler reads the resource to tell why, and a budget AWS
// lists is an association it had before the create: the create is rejected and returns no identifier.
func Test_BudgetAssociation_Retried(t *testing.T) {
	for name, tc := range map[string]struct {
		serverError bool
		listed      bool
		check       func(t *testing.T, id string, err error, calls map[string]int)
	}{
		"after a server error": {
			serverError: true,
			listed:      true,
			check: func(t *testing.T, id string, err error, calls map[string]int) {
				require.Equal(t, budgetTestID, id, "AWS may have associated the budget")
				require.Contains(t, requireBudgetFailure(t, err, native.OutcomeUnknown, false), "an earlier attempt may have reached AWS")
				require.Zero(t, calls["ListBudgetsForResource"], "no read follows a retried call")
			},
		},
		"first answer": {
			check: func(t *testing.T, id string, err error, calls map[string]int) {
				require.Empty(t, id)
				require.ErrorContains(t, err, budgetDuplicate)
				require.Equal(t, 1, calls["ListBudgetsForResource"], "the handler reads why AWS answered with a duplicate")
			},
		},
		"first answer for a budget AWS lists": {
			listed: true,
			check: func(t *testing.T, id string, err error, calls map[string]int) {
				require.Empty(t, id, "AWS had the association before the create")
				require.Contains(t, requireBudgetFailure(t, err, native.OutcomeRejected, true), "this deploy didn't make")
				require.Equal(t, 1, calls["ListBudgetsForResource"])
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			calls := map[string]int{}
			cfg := aws.Config{
				Region:      region,
				Credentials: credentials.NewStaticCredentialsProvider("AKIATEST", "test", ""),
				HTTPClient: &http.Client{Transport: budgetRoundTripper(func(req *http.Request) (*http.Response, error) {
					op := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
					status, body := http.StatusBadRequest, cbor.Map{"__type": cbor.String("com.amazonaws.servicecatalog#" + budgetDuplicate), "Message": cbor.String("m")}
					switch {
					case op == "ListBudgetsForResource" && tc.listed:
						status, body = http.StatusOK, cbor.Map{"Budgets": cbor.List{cbor.Map{"BudgetName": cbor.String(budgetTestBudget)}}}
					case op == "ListBudgetsForResource":
						status, body = http.StatusOK, cbor.Map{"Budgets": cbor.List{}}
					case calls[op] == 0 && tc.serverError:
						status, body = http.StatusInternalServerError, cbor.Map{"__type": cbor.String("InternalFailure"), "Message": cbor.String("m")}
					}
					calls[op]++
					return &http.Response{
						StatusCode: status,
						Header:     http.Header{"Content-Type": {"application/cbor"}, "Smithy-Protocol": {"rpc-v2-cbor"}},
						Body:       io.NopCloser(bytes.NewReader(cbor.Encode(body))),
						Request:    req,
					}, nil
				})},
				APIOptions: []func(*middleware.Stack) error{awsapi.RecordAttempts},
				Retryer: func() aws.Retryer {
					return awsretry.NewStandard(func(o *awsretry.StandardOptions) {
						o.MaxAttempts = 2
						o.Backoff = awsretry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
					})
				},
			}
			id, err := NewBudgetAssociation(servicecatalog.NewFromConfig(cfg)).Create(t.Context(), native.CreateRequest{Region: region, Properties: budgetProps(nil)})
			tc.check(t, id, err, calls)
		})
	}
}

type budgetRoundTripper func(*http.Request) (*http.Response, error)

func (f budgetRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

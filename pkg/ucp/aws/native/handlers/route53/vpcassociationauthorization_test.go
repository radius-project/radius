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

package route53

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	schemaDir = "../../../../../aws/schemas/handwritten/"
	testID    = testZone + "|" + testRegion + "|" + testVPC
)

// props returns the properties of the authorization of the VPC for the zone.
func props(zone string, region string, id string) map[string]any {
	return map[string]any{"HostedZoneId": zone, "VPC": map[string]any{"VPCId": id, "VPCRegion": region}}
}

// withVPC returns the properties of testID with the VPC's key set to value.
func withVPC(key string, value any) map[string]any {
	properties := props(testZone, testRegion, testVPC)
	properties["VPC"].(map[string]any)[key] = value
	return properties
}

func readFile(t *testing.T, name string) string {
	b, err := os.ReadFile(schemaDir + name)
	require.NoError(t, err)
	return string(b)
}

// handlerFor returns a handler backed by api that doesn't wait between lists.
func handlerFor(api API) *VPCAssociationAuthorization {
	h := NewVPCAssociationAuthorization(api)
	h.wait = func(context.Context, time.Duration) {}
	return h
}

// newHandler returns a handler backed by a new fake with the fake's zones, and the fake.
func newHandler() (*VPCAssociationAuthorization, *fake) {
	api := fakeIn(awsfake.NewCloudControl())
	return handlerFor(api), api
}

// requireFailure requires err to be a native.Failure with outcome and clientError, and returns its message.
func requireFailure(t *testing.T, err error, outcome native.Outcome, clientError bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, clientError, failure.ClientError, failure.Message)
	return failure.Message
}

func requireNotReady(t *testing.T, err error) string {
	t.Helper()
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	return notReady.Reason
}

func Test_Suite_VPCAssociationAuthorization(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    authorizationType,
		Schema:      readFile(t, "aws-route53-vpcassociationauthorization.json"),
		Metadata:    readFile(t, "aws-route53-vpcassociationauthorization.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			return handlerFor(fakeIn(store))
		},
		Properties:       props(testZone, testRegion, testVPC),
		Identifier:       testID,
		Changed:          props(testZone, testRegion, testVPC),
		CreateOnlyChange: props(testZone, testRegion, otherVPC),
		IdentifierProperties: func(identifier string) map[string]any {
			parts := strings.Split(identifier, "|")
			return props(parts[0], parts[1], parts[2])
		},
		Invalid: []map[string]any{
			props("/hostedzone/"+testZone, testRegion, testVPC),
			props(strings.ToLower(testZone), testRegion, testVPC),
			props("Z"+strings.Repeat("A", 32), testRegion, testVPC),
			props(testZone+"|x", testRegion, testVPC),
			props(testZone, "US-WEST-2", testVPC),
			props(testZone, "xx-fake-1", testVPC),
			props(testZone, testRegion, "vpc-1234567"),
			props(testZone, testRegion, "vpc-"+strings.Repeat("a", 1021)),
			{"HostedZoneId": testZone, "VPC": testVPC},
			{"HostedZoneId": 1234, "VPC": map[string]any{"VPCId": testVPC, "VPCRegion": testRegion}},
		},
		EmptyRejected:  []string{"HostedZoneId", "VPC/VPCId", "VPC/VPCRegion"},
		BusyOperations: []native.Operation{native.OperationCreate, native.OperationDelete},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			return handler.(*VPCAssociationAuthorization).api.(*fake).hold(properties["HostedZoneId"].(string), concurrentModification)
		},
		API: authorizationAPI,
	})
}

// Test_VPCAssociationAuthorization_Regions checks that the schema lists exactly the values of the SDK's VPCRegion enum,
// which Route 53 takes, and that the handler takes each of them.
func Test_VPCAssociationAuthorization_Regions(t *testing.T) {
	var schema struct {
		Definitions struct {
			VPC struct {
				Properties struct {
					VPCRegion struct {
						Enum []string `json:"enum"`
					} `json:"VPCRegion"`
				} `json:"properties"`
			} `json:"VPC"`
		} `json:"definitions"`
	}
	require.NoError(t, json.Unmarshal([]byte(readFile(t, "aws-route53-vpcassociationauthorization.json")), &schema))
	sdk := []string{}
	for _, region := range types.VPCRegion("").Values() {
		sdk = append(sdk, string(region))
	}
	require.Equal(t, sdk, schema.Definitions.VPC.Properties.VPCRegion.Enum)
	h, _ := newHandler()
	for _, region := range sdk {
		id, err := h.Identifier(props(testZone, region, testVPC))
		require.NoError(t, err)
		require.Equal(t, testZone+"|"+region+"|"+testVPC, id)
	}
}

// Test_VPCAssociationAuthorization_Identifier checks that the handler rejects an identifier it can't split, and a
// template that leaves out part of the identifier, before any call.
func Test_VPCAssociationAuthorization_Identifier(t *testing.T) {
	h, api := newHandler()
	id, err := h.Identifier(withVPC("VPCId", nil))
	require.NoError(t, err)
	require.Empty(t, id, "a template without the VPC's ID doesn't give the identifier")
	id, err = h.Identifier(map[string]any{"HostedZoneId": testZone})
	require.NoError(t, err)
	require.Empty(t, id)

	for _, bad := range []string{"", testZone, testZone + "|" + testRegion, testID + "|x", "/hostedzone/" + testID, testZone + "|" + testVPC + "|" + testRegion} {
		_, err := h.Read(t.Context(), testRegion, bad)
		require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be HostedZoneId|VPCRegion|VPCId")
		_ = requireFailure(t, h.Delete(t.Context(), testRegion, bad), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), testRegion, bad, native.OperationCreate)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
	}
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: withVPC("VPCRegion", nil)})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: withVPC("VPCId", "")})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "VPC/VPCId can't be empty")
	require.Empty(t, api.calls)

	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testID, Desired: props(testZone, testRegion, testVPC)}))
	_ = requireFailure(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testID, Desired: withVPC("VPCRegion", "xx-fake-1")}), native.OutcomeRejected, true)
	progress, err := h.Progress(t.Context(), testRegion, testID, native.OperationUpdate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	require.Empty(t, api.calls, "an update calls nothing")
}

// Test_VPCAssociationAuthorization_Lifecycle creates, reads, and deletes an authorization against the fake, whose lists
// show each change two lists late: a create lists until it shows the authorization, so the next deploy never misses
// it, and a delete's Progress waits until it is gone.
func Test_VPCAssociationAuthorization_Lifecycle(t *testing.T) {
	h, api := newHandler()
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(testZone, testRegion, testVPC)})
	require.NoError(t, err)
	require.Equal(t, testID, id)
	require.Equal(t, []string{"CreateVPCAssociationAuthorization", "ListVPCAssociationAuthorizations", "ListVPCAssociationAuthorizations", "ListVPCAssociationAuthorizations"}, api.calls, "two stale lists, then the authorization")
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, props(testZone, testRegion, testVPC), properties)
	_, err = h.Read(t.Context(), testRegion, testZone+"|eu-west-1|"+testVPC)
	require.ErrorIs(t, err, native.ErrNotFound, "the same VPC ID in another Region is another authorization")

	require.NoError(t, h.Delete(t.Context(), testRegion, id))
	for range staleReads {
		progress, err := h.Progress(t.Context(), testRegion, id, native.OperationDelete)
		require.NoError(t, err)
		require.Equal(t, native.Progress{State: "authorized", Waiting: "deleted"}, progress)
	}
	_, err = h.Progress(t.Context(), testRegion, id, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, id), native.ErrNotFound, "Route 53 answers a delete of no authorization with not found")
}

// Test_VPCAssociationAuthorization_MissingZone checks how the handler reports a zone Route 53 doesn't have: a read and
// a delete find nothing, and a create is a request AWS rejected, which keeps no identifier.
func Test_VPCAssociationAuthorization_MissingZone(t *testing.T) {
	h, _ := newHandler()
	missing := missingZone + "|" + testRegion + "|" + testVPC
	_, err := h.Read(t.Context(), testRegion, missing)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, missing), native.ErrNotFound)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(missingZone, testRegion, testVPC)})
	require.Empty(t, id)
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), noSuchZone)
}

// Test_VPCAssociationAuthorization_ReadsEveryPage checks that a read finds a VPC past the first page, and that a
// failed list is an error, not a missing authorization.
func Test_VPCAssociationAuthorization_ReadsEveryPage(t *testing.T) {
	h, api := newHandler()
	for i := range 2*listPage + 1 {
		_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(testZone, testRegion, fmt.Sprintf("vpc-%08x", i))})
		require.NoError(t, err)
	}
	api.stale = map[string]*staleList{}
	api.calls = nil
	last := fmt.Sprintf("%s|%s|vpc-%08x", testZone, testRegion, 2*listPage)
	_, err := h.Read(t.Context(), testRegion, last)
	require.NoError(t, err)
	require.Len(t, api.calls, 3)
	api.calls = nil
	_, err = h.Read(t.Context(), testRegion, testZone+"|"+testRegion+"|"+otherVPC)
	require.ErrorIs(t, err, native.ErrNotFound)
	require.Len(t, api.calls, 3, "every page is read before the authorization counts as missing")

	api.errs["ListVPCAssociationAuthorizations"] = apiError("ListVPCAssociationAuthorizations", "Throttling", http.StatusBadRequest, "Rate exceeded")
	_, err = h.Read(t.Context(), testRegion, last)
	require.ErrorContains(t, err, "Throttling")
	require.NotErrorIs(t, err, native.ErrNotFound)
}

// Test_VPCAssociationAuthorization_Busy checks that a create and a delete for a zone whose authorizations another
// change is changing, with either code Route 53 gives, wait for the zone, and change nothing.
func Test_VPCAssociationAuthorization_Busy(t *testing.T) {
	for _, code := range []string{concurrentModification, priorRequestNotComplete} {
		t.Run(code, func(t *testing.T) {
			h, api := newHandler()
			_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(testZone, testRegion, otherVPC)})
			require.NoError(t, err)
			free := api.hold(testZone, code)
			id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(testZone, testRegion, testVPC)})
			require.Empty(t, id)
			require.Equal(t, `the Route 53 hosted zone "`+testZone+`" is changing`, requireNotReady(t, err))
			require.Contains(t, requireNotReady(t, h.Delete(t.Context(), testRegion, testZone+"|"+testRegion+"|"+otherVPC)), "is changing")
			free()
			require.Equal(t, []string{testRegion + "|" + otherVPC}, api.authorized(testZone), "AWS changed nothing while the zone was busy")
		})
	}
}

// Test_VPCAssociationAuthorization_CreateUnknown checks that a create whose answer UCP didn't get, or that no list
// shows, because the lists are throttled or never show it, keeps the identifier with an unknown outcome, because Route
// 53 may have made the authorization.
func Test_VPCAssociationAuthorization_CreateUnknown(t *testing.T) {
	h, api := newHandler()
	api.errs["CreateVPCAssociationAuthorization"] = errors.New("connection reset")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(testZone, testRegion, testVPC)})
	require.Equal(t, testID, id)
	require.False(t, errors.As(err, new(*native.Failure)), "the outcome is unknown: %v", err)

	delete(api.errs, "CreateVPCAssociationAuthorization")
	api.errs["ListVPCAssociationAuthorizations"] = apiError("ListVPCAssociationAuthorizations", "Throttling", http.StatusBadRequest, "Rate exceeded")
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(testZone, testRegion, testVPC)})
	require.Equal(t, testID, id)
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled, "UCP answers 429")
	require.Contains(t, requireFailure(t, err, native.OutcomeUnknown, false), "no read showed it")
	require.Len(t, api.authorized(testZone), 1, "Route 53 made the authorization")

	delete(api.errs, "ListVPCAssociationAuthorizations")
	api.calls = nil
	never := handlerFor(&neverListed{fake: api})
	id, err = never.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(otherZone, testRegion, testVPC)})
	require.Equal(t, otherZone+"|"+testRegion+"|"+testVPC, id)
	require.ErrorAs(t, err, &failure)
	require.False(t, failure.Throttled)
	require.Contains(t, requireFailure(t, err, native.OutcomeUnknown, false), "no read showed it")
	require.Len(t, api.calls, 1+confirmReads, "the create, then every list Create makes before it stops waiting")
}

// neverListed lists no authorization for any zone.
type neverListed struct {
	*fake
}

func (n *neverListed) ListVPCAssociationAuthorizations(ctx context.Context, in *route53.ListVPCAssociationAuthorizationsInput, opts ...func(*route53.Options)) (*route53.ListVPCAssociationAuthorizationsOutput, error) {
	out, err := n.fake.ListVPCAssociationAuthorizations(ctx, in, opts...)
	if err == nil {
		out.VPCs = nil
	}
	return out, err
}

func Test_VPCAssociationAuthorization_CantList(t *testing.T) {
	h := NewVPCAssociationAuthorization(nil)
	require.Equal(t, native.ListParent, h.Options().List)
	_, err := h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, authorizationType)
}

// roundTripper answers each request with a function.
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// errorXML is Route 53's error answer with the code.
func errorXML(code string) string {
	return `<ErrorResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><Error><Type>Sender</Type><Code>` + code +
		`</Code><Message>m</Message></Error><RequestId>1</RequestId></ErrorResponse>`
}

// sdkClient returns a Route 53 client for a request in us-west-2 that sends its calls to answer, with the SDK's own
// retries and no waits between them, and the requests it sent.
func sdkClient(t *testing.T, answer func(n int) (int, string)) (*route53.Client, *[]*http.Request) {
	sent := []*http.Request{}
	transport := roundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
		}
		status, body := answer(len(sent))
		sent = append(sent, req)
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return route53.NewFromConfig(aws.Config{
		Region:      testRegion,
		Credentials: credentials.NewStaticCredentialsProvider("AKIATEST", "test", ""),
		HTTPClient:  &http.Client{Transport: transport},
		APIOptions:  []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: func() aws.Retryer {
			return awsretry.NewStandard(func(o *awsretry.StandardOptions) {
				o.Backoff = awsretry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			})
		},
	}), &sent
}

// Test_VPCAssociationAuthorization_SDK checks the handler with the real SDK client, for a request in us-west-2: every
// call goes to Route 53's global endpoint signed for us-east-1; PriorRequestNotComplete, which the SDK retries as a
// throttle, still makes the handler wait for the zone; and a busy answer to a retry after an attempt AWS didn't answer
// leaves the outcome unknown, because that attempt may have made the authorization.
func Test_VPCAssociationAuthorization_SDK(t *testing.T) {
	listed := `<ListVPCAssociationAuthorizationsResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><HostedZoneId>` + testZone +
		`</HostedZoneId><VPCs><VPC><VPCId>` + testVPC + `</VPCId><VPCRegion>` + testRegion + `</VPCRegion></VPC></VPCs></ListVPCAssociationAuthorizationsResponse>`
	created := `<CreateVPCAssociationAuthorizationResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><HostedZoneId>` + testZone +
		`</HostedZoneId><VPC><VPCId>` + testVPC + `</VPCId><VPCRegion>` + testRegion + `</VPCRegion></VPC></CreateVPCAssociationAuthorizationResponse>`
	create := func(client *route53.Client) (string, error) {
		return handlerFor(client).Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(testZone, testRegion, testVPC)})
	}

	client, sent := sdkClient(t, func(n int) (int, string) {
		if n == 0 {
			return http.StatusOK, created
		}
		return http.StatusOK, listed
	})
	id, err := create(client)
	require.NoError(t, err)
	require.Equal(t, testID, id)
	require.Len(t, *sent, 2, "the create, and a list that shows it")
	for _, req := range *sent {
		require.Equal(t, "route53.amazonaws.com", req.URL.Host)
		require.Equal(t, "/2013-04-01/hostedzone/"+testZone+"/authorizevpcassociation", req.URL.Path)
		require.Contains(t, req.Header.Get("Authorization"), "/us-east-1/route53/aws4_request")
	}

	client, sent = sdkClient(t, func(int) (int, string) { return http.StatusBadRequest, errorXML(priorRequestNotComplete) })
	id, err = create(client)
	require.Empty(t, id)
	require.Contains(t, requireNotReady(t, err), "is changing")
	require.Len(t, *sent, 3, "the SDK retries PriorRequestNotComplete as a throttle")

	client, sent = sdkClient(t, func(int) (int, string) { return http.StatusBadRequest, errorXML(concurrentModification) })
	err = handlerFor(client).Delete(t.Context(), testRegion, testID)
	require.Contains(t, requireNotReady(t, err), "is changing")
	require.Len(t, *sent, 1, "the SDK doesn't retry ConcurrentModification")

	client, _ = sdkClient(t, func(n int) (int, string) {
		if n == 0 {
			return http.StatusInternalServerError, errorXML("InternalFailure")
		}
		return http.StatusBadRequest, errorXML(concurrentModification)
	})
	id, err = create(client)
	require.Equal(t, testID, id, "the first attempt may have made the authorization")
	require.Contains(t, requireFailure(t, err, native.OutcomeUnknown, false), concurrentModification)
}

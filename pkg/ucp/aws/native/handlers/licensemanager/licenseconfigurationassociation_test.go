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

package licensemanager

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/licensemanager"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	testRegion = "us-west-2"
	testID     = testAmi + "|" + testConfig
)

func readSchema(t *testing.T, name string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + name)
	require.NoError(t, err)
	return string(b)
}

// props returns the properties of the association of testConfig with testAmi, with changes, where a nil value
// removes the property.
func props(changes map[string]any) map[string]any {
	properties := map[string]any{"ResourceArn": testAmi, "LicenseConfigurationArn": testConfig}
	for k, v := range changes {
		if v == nil {
			delete(properties, k)
		} else {
			properties[k] = v
		}
	}
	return properties
}

func newTestAPI() *fakeAPI {
	store := awsfake.NewCloudControl()
	addResources(store)
	return newFakeAPI(store)
}

// requireFailure checks that err is a native.Failure with the outcome and client error, and returns its message.
func requireFailure(t *testing.T, err error, outcome native.Outcome, clientError bool) string {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, outcome, failure.Outcome, failure.Message)
	require.Equal(t, clientError, failure.ClientError, failure.Message)
	return failure.Message
}

// requireNotReady checks that err is native.NotReady, and returns its reason.
func requireNotReady(t *testing.T, err error) string {
	t.Helper()
	var notReady *native.NotReady
	require.ErrorAs(t, err, &notReady)
	return notReady.Reason
}

func Test_Suite_LicenseConfigurationAssociation(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    associationType,
		Schema:      readSchema(t, "aws-licensemanager-licenseconfigurationassociation.json"),
		Metadata:    readSchema(t, "aws-licensemanager-licenseconfigurationassociation.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addResources(store)
			api := newFakeAPI(store)
			return NewLicenseConfigurationAssociation(api, api)
		},
		Properties:       props(map[string]any{"AmiAssociationScope": crossAccount}),
		Identifier:       testID,
		Changed:          props(map[string]any{"AmiAssociationScope": crossAccount}),
		CreateOnlyChange: props(map[string]any{"LicenseConfigurationArn": testOther, "AmiAssociationScope": crossAccount}),
		IdentifierProperties: func(identifier string) map[string]any {
			resource, config, _ := strings.Cut(identifier, "|")
			return map[string]any{"ResourceArn": resource, "LicenseConfigurationArn": config}
		},
		Invalid: []map[string]any{
			props(map[string]any{"ResourceArn": "arn:aws:ec2:us-west-2:" + testAccount + ":image/ami-0123456789abcdef0"}),
			props(map[string]any{"ResourceArn": "arn:aws:ec2:us-west-2::instance/i-0123456789abcdef0"}),
			props(map[string]any{"ResourceArn": "arn:aws:ec2:us-west-2::image/AMI-0123456789ABCDEF0"}),
			props(map[string]any{"ResourceArn": "arn:aws:rds:us-west-2:" + testAccount + ":db:orders"}),
			props(map[string]any{"LicenseConfigurationArn": strings.ToUpper(testConfig)}),
			props(map[string]any{"LicenseConfigurationArn": "lic-0123456789abcdef0123456789abcdef"}),
			props(map[string]any{"AmiAssociationScope": "Cross-Account"}),
			props(map[string]any{"ResourceArn": testInstance, "AmiAssociationScope": crossAccount}),
			props(map[string]any{"ResourceArn": 7}),
			props(map[string]any{"AmiAssociationScope": true}),
		},
		EmptyRejected:  []string{"ResourceArn", "LicenseConfigurationArn"},
		BusyOperations: []native.Operation{native.OperationCreate, native.OperationDelete},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			return handler.(*LicenseConfigurationAssociation).api.(*fakeAPI).hold(properties["ResourceArn"].(string))
		},
		// Another writer removes the association and adds it again without the scope.
		Replace: func(store *awsfake.CloudControl, identifier string) {
			store.Put(associationType, identifier, props(nil))
		},
		API: associationAPI,
	})
}

func Test_Identifier(t *testing.T) {
	api := newTestAPI()
	h := NewLicenseConfigurationAssociation(api, api)
	for _, resource := range []string{testAmi, testInstance, testHost, "arn:aws:ec2:us-west-2::image/ami-01234567"} {
		id, err := h.Identifier(props(map[string]any{"ResourceArn": resource}))
		require.NoError(t, err)
		require.Equal(t, resource+"|"+testConfig, id)
	}
	id, err := h.Identifier(props(map[string]any{"LicenseConfigurationArn": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without the license configuration doesn't give the identifier")

	for _, bad := range []string{"", testAmi, testAmi + "|", "|" + testConfig, testID + "|x"} {
		_, err := h.Read(t.Context(), testRegion, bad)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
		_ = requireFailure(t, h.Delete(t.Context(), testRegion, bad), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), testRegion, bad, native.OperationCreate)
		_ = requireFailure(t, err, native.OutcomeRejected, true)
	}
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"ResourceArn": nil})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "must be set")
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testID, Desired: props(nil)}))
	_ = requireFailure(t, h.Update(t.Context(), native.UpdateRequest{Region: testRegion, Identifier: testID, Desired: props(map[string]any{"ResourceArn": "x"})}), native.OutcomeRejected, true)

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"ResourceArn": testHost, "AmiAssociationScope": crossAccount})})
	require.Contains(t, requireFailure(t, err, native.OutcomeRejected, true), "AmiAssociationScope of an "+associationType+" must be left out for a resource that isn't an AMI")
}

func Test_Create(t *testing.T) {
	api := newTestAPI()
	h := NewLicenseConfigurationAssociation(api, api)
	_, err := h.Read(t.Context(), testRegion, testID)
	require.ErrorIs(t, err, native.ErrNotFound, "a resource License Manager has never tracked has no associations")

	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"AmiAssociationScope": crossAccount})})
	require.NoError(t, err)
	require.Equal(t, testID, id)
	progress, err := h.Progress(t.Context(), testRegion, id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	properties, err := h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, props(map[string]any{"AmiAssociationScope": crossAccount}), properties)

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"AmiAssociationScope": crossAccount})})
	require.NoError(t, err, "adding an association AWS has with the same scope changes nothing")
	require.Equal(t, testID, id)
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(nil)})
	require.Empty(t, id)
	require.ErrorContains(t, err, "To change the ami association scope")

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"ResourceArn": testInstance})})
	require.NoError(t, err)
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, props(map[string]any{"ResourceArn": testInstance}), properties, "an association without a scope reads without one")

	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"ResourceArn": testHost, "AmiAssociationScope": ""})})
	require.NoError(t, err, "an empty scope is sent as none, which AWS takes for a host")
	properties, err = h.Read(t.Context(), testRegion, id)
	require.NoError(t, err)
	require.Equal(t, props(map[string]any{"ResourceArn": testHost}), properties)

	for _, properties := range []map[string]any{
		props(map[string]any{"ResourceArn": testMissingAmi}),
		props(map[string]any{"LicenseConfigurationArn": testDisabled}),
	} {
		id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: properties})
		require.Empty(t, id, "AWS associated nothing")
		require.ErrorContains(t, err, invalidValue)
	}
}

func Test_Busy(t *testing.T) {
	api := newTestAPI()
	h := NewLicenseConfigurationAssociation(api, api)
	free := api.hold(testAmi)
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(nil)})
	require.Empty(t, id)
	require.Equal(t, `License Manager is changing the license configurations of "`+testAmi+`"`, requireNotReady(t, err))
	free()
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(nil)})
	require.NoError(t, err)

	free = api.hold(testAmi)
	require.Contains(t, requireNotReady(t, h.Delete(t.Context(), testRegion, testID)), "is changing")
	free()

	free = api.hold(testAmi, invalidState)
	require.Contains(t, requireNotReady(t, h.Delete(t.Context(), testRegion, testID)), "is changing", "AWS answers a change during another one this way too, while EC2 reports the AMI available")
	free()
	require.Equal(t, 1, api.calls["DescribeImages"])
}

// Test_InvalidState checks that InvalidResourceStateException for a resource EC2 doesn't report settled, such as an
// instance shutting down, is AWS's rejection, not a resource that is busy for a while.
func Test_InvalidState(t *testing.T) {
	api := newTestAPI()
	h := NewLicenseConfigurationAssociation(api, api)
	api.store.Put(resourceStoreType, testInstance, map[string]any{"State": "shutting-down"})
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"ResourceArn": testInstance})})
	require.Empty(t, id)
	require.False(t, errors.As(err, new(*native.NotReady)))
	require.ErrorContains(t, err, invalidState)
	require.Equal(t, 1, api.calls["DescribeInstances"])

	api.store.Put(resourceStoreType, testInstance, map[string]any{"State": "running"})
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"ResourceArn": testInstance})})
	require.NoError(t, err)
	api.hold(testInstance, invalidState)
	api.errs["DescribeInstances"] = fault("RequestLimitExceeded", "Request limit exceeded.")
	err = h.Delete(t.Context(), testRegion, testInstance+"|"+testConfig)
	require.False(t, errors.As(err, new(*native.NotReady)), "without EC2's state, AWS's answer stands")
	require.ErrorContains(t, err, invalidState)
}

func Test_Delete(t *testing.T) {
	api := newTestAPI()
	h := NewLicenseConfigurationAssociation(api, api)
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, testID), native.ErrNotFound, "a resource License Manager never tracked")

	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(nil)})
	require.NoError(t, err)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"LicenseConfigurationArn": testOther})})
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), testRegion, testID))
	_, err = h.Progress(t.Context(), testRegion, testID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Read(t.Context(), testRegion, testAmi+"|"+testOther)
	require.NoError(t, err, "a removal leaves the resource's other license configurations")
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, testID), native.ErrNotFound, "a tracked resource without the association")
	require.Equal(t, 3, api.calls["UpdateLicenseSpecificationsForResource"], "nothing is sent for an association AWS doesn't have")

	api.errs["UpdateLicenseSpecificationsForResource"] = fault("AccessDeniedException", "no")
	err = h.Delete(t.Context(), testRegion, testAmi+"|"+testOther)
	require.ErrorContains(t, err, "AccessDeniedException")
	require.NotErrorIs(t, err, native.ErrNotFound)
	progress, err := h.Progress(t.Context(), testRegion, testAmi+"|"+testOther, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "associated", Waiting: "removed"}, progress)
	delete(api.errs, "UpdateLicenseSpecificationsForResource")

	api.errs["UpdateLicenseSpecificationsForResource"] = fault(invalidValue, "LicenseConfigurationArns contains an invalid ARN.")
	err = h.Delete(t.Context(), testRegion, testAmi+"|"+testOther)
	require.ErrorContains(t, err, invalidValue)
	require.NotErrorIs(t, err, native.ErrNotFound, "AWS rejected the removal of an AMI EC2 still has")
	delete(api.errs, "UpdateLicenseSpecificationsForResource")

	api.store.Put(resourceStoreType, testAmi, map[string]any{"State": "deregistered"})
	_, err = h.Read(t.Context(), testRegion, testAmi+"|"+testOther)
	require.NoError(t, err, "AWS still lists the association of an AMI that is gone")
	api.errs["DescribeImages"] = fault("RequestLimitExceeded", "Request limit exceeded.")
	err = h.Delete(t.Context(), testRegion, testAmi+"|"+testOther)
	require.ErrorContains(t, err, invalidValue)
	require.NotErrorIs(t, err, native.ErrNotFound, "without EC2's answer, AWS's rejection stands")
	delete(api.errs, "DescribeImages")
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, testAmi+"|"+testOther), native.ErrNotFound, "an AMI EC2 no longer lists")
	require.ErrorIs(t, h.Delete(t.Context(), testRegion, testMissingAmi+"|"+testOther), native.ErrNotFound, "an AMI AWS never tracked")
}

// Test_Gone checks that a removal AWS rejects for an instance or a host is not found once EC2 reports the resource
// gone, by its state or by not having it.
func Test_Gone(t *testing.T) {
	for name, tc := range map[string]struct {
		resource string
		state    string
	}{
		"terminated instance": {testInstance, "terminated"},
		"released host":       {testHost, "released"},
		"instance EC2 forgot": {testInstance, ""},
		"host EC2 forgot":     {testHost, ""},
		"AMI EC2 forgot":      {testAmi, ""},
	} {
		t.Run(name, func(t *testing.T) {
			api := newTestAPI()
			h := NewLicenseConfigurationAssociation(api, api)
			_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"ResourceArn": tc.resource})})
			require.NoError(t, err)
			if tc.state == "" {
				api.store.Remove(resourceStoreType, tc.resource)
			} else {
				api.store.Put(resourceStoreType, tc.resource, map[string]any{"State": tc.state})
			}
			require.ErrorIs(t, h.Delete(t.Context(), testRegion, tc.resource+"|"+testConfig), native.ErrNotFound)
		})
	}
}

func Test_ReadErrors(t *testing.T) {
	api := newTestAPI()
	h := NewLicenseConfigurationAssociation(api, api)
	api.errs["ListLicenseSpecificationsForResource"] = fault("RateLimitExceededException", "Rate exceeded")
	_, err := h.Read(t.Context(), testRegion, testID)
	require.ErrorContains(t, err, "RateLimitExceededException")
	require.NotErrorIs(t, err, native.ErrNotFound)
	requireThrottled(t, err, native.OutcomeRejected)
	err = h.Delete(t.Context(), testRegion, testID)
	require.ErrorContains(t, err, "RateLimitExceededException")
	requireThrottled(t, err, native.OutcomeRejected)
	require.Zero(t, api.calls["UpdateLicenseSpecificationsForResource"])

	// A throttled progress read isn't a failure, which would end the operation, but stays a throttle.
	_, err = h.Progress(t.Context(), testRegion, testID, native.OperationCreate)
	require.ErrorContains(t, err, "RateLimitExceededException")
	require.False(t, errors.As(err, new(*native.Failure)), "the worker reads again later")
	require.True(t, ucp_aws.IsThrottled(err), "UCP answers 429")

	_, err = h.List(t.Context(), testRegion)
	require.ErrorContains(t, err, "can't be listed")
}

// throttledAfterChange is a fake that throttles the reads right after each change AWS accepts, as License Manager can
// while UCP's worker reads the progress of the change.
type throttledAfterChange struct {
	*fakeAPI
	throttled int
}

func (f *throttledAfterChange) UpdateLicenseSpecificationsForResource(ctx context.Context, in *licensemanager.UpdateLicenseSpecificationsForResourceInput, opts ...func(*licensemanager.Options)) (*licensemanager.UpdateLicenseSpecificationsForResourceOutput, error) {
	out, err := f.fakeAPI.UpdateLicenseSpecificationsForResource(ctx, in, opts...)
	if err == nil {
		f.throttled = 1
	}
	return out, err
}

func (f *throttledAfterChange) ListLicenseSpecificationsForResource(ctx context.Context, in *licensemanager.ListLicenseSpecificationsForResourceInput, opts ...func(*licensemanager.Options)) (*licensemanager.ListLicenseSpecificationsForResourceOutput, error) {
	if f.throttled > 0 {
		f.throttled--
		return nil, fault(rateLimit, "Rate exceeded")
	}
	return f.fakeAPI.ListLicenseSpecificationsForResource(ctx, in, opts...)
}

// Test_ThrottledProgress checks that a create and a delete AWS accepted still finish when License Manager throttles
// the worker's read of their progress: the worker reads again later rather than failing the operation.
func Test_ThrottledProgress(t *testing.T) {
	var api *throttledAfterChange
	d := nativetest.NewDeployment(t, nativetest.Suite{
		TypeName:    associationType,
		Schema:      readSchema(t, "aws-licensemanager-licenseconfigurationassociation.json"),
		Metadata:    readSchema(t, "aws-licensemanager-licenseconfigurationassociation.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addResources(store)
			api = &throttledAfterChange{fakeAPI: newFakeAPI(store)}
			return NewLicenseConfigurationAssociation(api, api)
		},
	})
	status, id := d.Put(props(nil))
	require.Less(t, status, http.StatusBadRequest)
	require.Equal(t, testID, id)
	require.Zero(t, api.throttled, "the worker's read was throttled")
	d.DeployStale(props(nil))
	_, found := api.store.Read(associationType, testID)
	require.True(t, found, "AWS keeps the association the create made")

	require.Less(t, d.Delete(), http.StatusBadRequest)
	require.Zero(t, api.throttled, "the worker's read was throttled")
	d.DeleteStale()
	_, found = api.store.Read(associationType, testID)
	require.False(t, found)
}

// Test_MadeByCreate checks that a lost create's association is the create's only with the create's scope.
func Test_MadeByCreate(t *testing.T) {
	api := newTestAPI()
	h := NewLicenseConfigurationAssociation(api, api)
	_, err := h.MadeByCreate(t.Context(), testRegion, testID, props(nil))
	require.ErrorIs(t, err, native.ErrNotFound)

	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"AmiAssociationScope": crossAccount})})
	require.NoError(t, err)
	made, err := h.MadeByCreate(t.Context(), testRegion, testID, props(map[string]any{"AmiAssociationScope": crossAccount}))
	require.NoError(t, err)
	require.True(t, made)
	made, err = h.MadeByCreate(t.Context(), testRegion, testID, props(nil))
	require.NoError(t, err)
	require.False(t, made, "the create had no scope")

	api.store.Put(associationType, testID, props(nil))
	made, err = h.MadeByCreate(t.Context(), testRegion, testID, props(map[string]any{"AmiAssociationScope": ""}))
	require.NoError(t, err)
	require.True(t, made, "an empty scope is none")
}

// Test_Paging checks that a read finds an association on a later page.
func Test_Paging(t *testing.T) {
	api := newTestAPI()
	h := NewLicenseConfigurationAssociation(&smallPages{fakeAPI: api}, api)
	_, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(map[string]any{"LicenseConfigurationArn": testOther})})
	require.NoError(t, err)
	_, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(nil)})
	require.NoError(t, err)
	properties, err := h.Read(t.Context(), testRegion, testAmi+"|"+testOther)
	require.NoError(t, err)
	require.Equal(t, props(map[string]any{"LicenseConfigurationArn": testOther}), properties)
	require.Equal(t, 2, api.calls["ListLicenseSpecificationsForResource"])

	_, err = NewLicenseConfigurationAssociation(&smallPages{fakeAPI: api, failLater: true}, api).Read(t.Context(), testRegion, testAmi+"|"+testOther)
	require.ErrorContains(t, err, invalidValue)
	require.NotErrorIs(t, err, native.ErrNotFound, "an error on a later page doesn't mean the association is gone")
}

// smallPages lists one license configuration per page, and answers a later page with InvalidParameterValueException
// when failLater is set, as AWS would for a token it doesn't take.
type smallPages struct {
	*fakeAPI
	failLater bool
}

func (s *smallPages) ListLicenseSpecificationsForResource(ctx context.Context, in *licensemanager.ListLicenseSpecificationsForResourceInput, opts ...func(*licensemanager.Options)) (*licensemanager.ListLicenseSpecificationsForResourceOutput, error) {
	if s.failLater && in.NextToken != nil {
		return nil, fault(invalidValue, "Invalid NextToken")
	}
	in.MaxResults = aws.Int32(1)
	return s.fakeAPI.ListLicenseSpecificationsForResource(ctx, in, opts...)
}

// Test_Retried checks the answers to a change whose first attempt got a server error, which AWS may have applied: a
// busy answer to the retry isn't NotReady, because UCP would send the change again later as if nothing happened, and
// a create keeps the identifier.
func Test_Retried(t *testing.T) {
	for name, code := range map[string]string{"busy": conflict, "rejected": invalidValue} {
		t.Run(name, func(t *testing.T) {
			cfg, calls := transport(func(n int) (int, string) {
				if n == 0 {
					return http.StatusInternalServerError, `{"__type":"ServerInternalException","message":"m"}`
				}
				return http.StatusBadRequest, `{"__type":"` + code + `","message":"m"}`
			})
			h := NewLicenseConfigurationAssociation(licensemanager.NewFromConfig(cfg), ec2.NewFromConfig(cfg))
			id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(nil)})
			require.Equal(t, testID, id, "AWS may have associated the license configuration")
			require.False(t, errors.As(err, new(*native.NotReady)))
			require.Contains(t, requireFailure(t, err, native.OutcomeUnknown, false), "an earlier attempt may have reached AWS")
			require.Equal(t, 2, calls["UpdateLicenseSpecificationsForResource"])
		})
	}
}

// transport returns an AWS config whose License Manager calls get answer's status and body for the n-th call of the
// operation, and the count of calls of each operation.
func transport(answer func(n int) (int, string)) (aws.Config, map[string]int) {
	calls := map[string]int{}
	return aws.Config{
		Region:      testRegion,
		Credentials: credentials.NewStaticCredentialsProvider("AKIATEST", "test", ""),
		HTTPClient: &http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
			_, op, _ := strings.Cut(req.Header.Get("X-Amz-Target"), ".")
			status, body := answer(calls[op])
			calls[op]++
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/x-amz-json-1.1"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})},
		APIOptions: []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: func() aws.Retryer {
			return awsretry.NewStandard(func(o *awsretry.StandardOptions) {
				o.MaxAttempts = 2
				o.Backoff = awsretry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			})
		},
	}, calls
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// requireThrottled requires err to be a throttle with outcome, which UCP answers with 429.
func requireThrottled(t *testing.T, err error, outcome native.Outcome) {
	t.Helper()
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled)
	require.False(t, failure.ClientError)
	require.Equal(t, outcome, failure.Outcome)
}

// Test_RateLimitedChange checks that License Manager's RateLimitExceededException on a change, which AWS answers with
// status 400, is a throttle that changed nothing, so UCP answers 429 rather than 400.
func Test_RateLimitedChange(t *testing.T) {
	api := newTestAPI()
	h := NewLicenseConfigurationAssociation(api, api)
	api.errs["UpdateLicenseSpecificationsForResource"] = fault("RateLimitExceededException", "Rate exceeded")
	id, err := h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(nil)})
	require.Empty(t, id, "AWS changed nothing")
	requireThrottled(t, err, native.OutcomeRejected)

	// An earlier attempt the SDK sent, whose answer was lost, may have made the change.
	api.errs["UpdateLicenseSpecificationsForResource"] = &awsretry.MaxAttemptsError{Attempt: 2, Err: fault("RateLimitExceededException", "Rate exceeded")}
	id, err = h.Create(t.Context(), native.CreateRequest{Region: testRegion, Properties: props(nil)})
	require.Equal(t, testID, id, "AWS may have made the association")
	requireThrottled(t, err, native.OutcomeUnknown)
}

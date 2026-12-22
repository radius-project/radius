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

package redshift

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsretry "github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
	"github.com/wI2L/jsondiff"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	domainTestRegion = "us-west-2"
	domainTestID     = domainCluster + "|db.example.com"
)

// readSchema returns the hand-written schema file name.
func readSchema(t *testing.T, name string) string {
	b, err := os.ReadFile("../../../../../aws/schemas/handwritten/" + name)
	require.NoError(t, err)
	return string(b)
}

// domainProps returns the properties of db.example.com on the fake's cluster with its first certificate, with
// changes, where a nil value removes the property.
func domainProps(changes map[string]any) map[string]any {
	properties := map[string]any{
		"ClusterIdentifier":          domainCluster,
		"CustomDomainName":           "db.example.com",
		"CustomDomainCertificateArn": domainCertificates[0],
	}
	for k, v := range changes {
		if v == nil {
			delete(properties, k)
		} else {
			properties[k] = v
		}
	}
	return properties
}

func newDomainAPI() *domainFake {
	store := awsfake.NewCloudControl()
	addDomainClusters(store)
	return newDomainFake(store)
}

func Test_Suite_CustomDomainAssociation(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    domainType,
		Schema:      readSchema(t, "aws-redshift-customdomainassociation.json"),
		Metadata:    readSchema(t, "aws-redshift-customdomainassociation.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addDomainClusters(store)
			return NewCustomDomainAssociation(newDomainFake(store))
		},
		Properties:       domainProps(nil),
		Identifier:       domainTestID,
		Changed:          domainProps(map[string]any{"CustomDomainCertificateArn": domainCertificates[1]}),
		CreateOnlyChange: domainProps(map[string]any{"ClusterIdentifier": "reports"}),
		IdentifierProperties: func(identifier string) map[string]any {
			cluster, domain, _ := strings.Cut(identifier, "|")
			return map[string]any{"ClusterIdentifier": cluster, "CustomDomainName": domain}
		},
		Invalid: []map[string]any{
			domainProps(map[string]any{"CustomDomainName": "DB.example.com"}),
			domainProps(map[string]any{"CustomDomainName": "-db.example.com"}),
			domainProps(map[string]any{"ClusterIdentifier": "Analytics"}),
			domainProps(map[string]any{"ClusterIdentifier": "1analytics"}),
			domainProps(map[string]any{"CustomDomainCertificateArn": "arn:aws:iam::123456789012:server-certificate/db"}),
			domainProps(map[string]any{"CustomDomainCertificateArn": 5}),
		},
		EmptyRejected: []string{"ClusterIdentifier", "CustomDomainName", "CustomDomainCertificateArn"},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			return handler.(*CustomDomainAssociation).api.(*domainFake).hold(properties["ClusterIdentifier"].(string))
		},
		API: domainAPI,
	})
}

// createdDomain creates the association properties give and waits until the cluster is free again.
func createdDomain(t *testing.T, h *CustomDomainAssociation, properties map[string]any) {
	t.Helper()
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: properties})
	require.NoError(t, err)
	require.Equal(t, domainTestID, id)
	waitDomain(t, h, id, native.OperationCreate)
}

// waitDomain reads the progress of op until it is done.
func waitDomain(t *testing.T, h *CustomDomainAssociation, identifier string, op native.Operation) {
	t.Helper()
	for range domainBusyReads + 1 {
		progress, err := h.Progress(t.Context(), native.RegionScope(domainTestRegion), identifier, op)
		if op == native.OperationDelete && errors.Is(err, native.ErrNotFound) {
			return
		}
		require.NoError(t, err)
		if progress.Done {
			return
		}
	}
	t.Fatalf("%s of %s didn't finish", op, identifier)
}

// requireDomainFailure checks that err is a failure with the outcome, and whether it is a client error, and returns
// its message.
func requireDomainFailure(t *testing.T, err error, outcome native.Outcome, clientError bool) string {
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

// certificatePatch is the patch of an update to the certificate.
func certificatePatch(certificate string) jsondiff.Patch {
	return jsondiff.Patch{{Type: jsondiff.OperationReplace, Path: "/CustomDomainCertificateArn", Value: certificate}}
}

func Test_CustomDomain_Identifier(t *testing.T) {
	h := NewCustomDomainAssociation(newDomainAPI())
	id, err := h.Identifier(domainProps(nil))
	require.NoError(t, err)
	require.Equal(t, domainTestID, id)
	id, err = h.Identifier(domainProps(map[string]any{"CustomDomainName": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without the domain doesn't give the identifier")

	for _, bad := range []string{"", "analytics", "|db.example.com", "analytics|", "Analytics|db.example.com", domainTestID + "|x"} {
		_, err := h.Read(t.Context(), native.RegionScope(domainTestRegion), bad)
		_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
		_ = requireDomainFailure(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), bad), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), native.RegionScope(domainTestRegion), bad, native.OperationCreate)
		_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
	}
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(map[string]any{"CustomDomainCertificateArn": nil})})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, true), "must be set")
	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: "bad", Desired: domainProps(nil), Patch: certificatePatch(domainCertificates[1])})
	_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
}

func Test_CustomDomain_Create(t *testing.T) {
	api := newDomainAPI()
	h := NewCustomDomainAssociation(api)
	createdDomain(t, h, domainProps(nil))
	properties, err := h.Read(t.Context(), native.RegionScope(domainTestRegion), domainTestID)
	require.NoError(t, err)
	require.Equal(t, domainProps(map[string]any{"CustomDomainCertificateExpiryTime": domainExpiry}), properties)

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(nil)})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeUnknown, true), "an earlier attempt of this deploy may have done", "the association may be the one an earlier attempt made")

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(map[string]any{"CustomDomainName": "other.example.com"})})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, true), "already has the custom domain db.example.com")

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(map[string]any{"ClusterIdentifier": "missing"})})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, true), "a cluster AWS has")

	free := api.hold("reports")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(map[string]any{"ClusterIdentifier": "reports"})})
	require.Equal(t, `the Redshift cluster "reports" is modifying`, requireNotReady(t, err))
	free()
	require.Equal(t, 1, api.calls["CreateCustomDomainAssociation"], "nothing is sent to a busy cluster, a missing one, or one with a domain")
}

// Test_CustomDomain_CreateAnswers checks what a create returns for each answer of AWS's to the create call.
func Test_CustomDomain_CreateAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		check func(t *testing.T, id string, err error)
	}{
		"busy cluster": {
			err: domainAPIFault(domainBusy, "There is an operation running on the Cluster."),
			check: func(t *testing.T, id string, err error) {
				require.Empty(t, id)
				require.Equal(t, `the Redshift cluster "analytics" is busy with another change`, requireNotReady(t, err))
			},
		},
		"association fault": {
			err: domainAPIFault(domainFault, "The certificate doesn't match the domain."),
			check: func(t *testing.T, id string, err error) {
				require.Empty(t, id, "AWS rejected the create, so it made nothing")
				require.ErrorContains(t, err, "doesn't match")
			},
		},
		"throttled": {
			err: domainAPIFault("Throttling", "Rate exceeded"),
			check: func(t *testing.T, id string, err error) {
				require.Empty(t, id)
				var failure *native.Failure
				require.ErrorAs(t, err, &failure)
				require.True(t, failure.Throttled)
			},
		},
		"server error": {
			err: errors.New("connection reset"),
			check: func(t *testing.T, id string, err error) {
				require.Equal(t, domainTestID, id, "AWS may have made the association")
				require.False(t, errors.As(err, new(*native.Failure)))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newDomainAPI()
			api.errs["CreateCustomDomainAssociation"] = tc.err
			id, err := NewCustomDomainAssociation(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(nil)})
			tc.check(t, id, err)
		})
	}
}

// Test_CustomDomain_FaultWhileBusy checks a change AWS answers with CustomCnameAssociationFault while the cluster is
// busy, which the docs leave open: AWS changed nothing, so the change waits for the cluster.
func Test_CustomDomain_FaultWhileBusy(t *testing.T) {
	api := newDomainAPI()
	api.busyCode = domainFault
	_, err := NewCustomDomainAssociation(&busyOnChange{domainFake: api}).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(nil)})
	require.Equal(t, `the Redshift cluster "analytics" is modifying`, requireNotReady(t, err))
}

// busyOnChange makes the cluster busy right after the read before a change, as when another change starts between
// the read and the call.
type busyOnChange struct {
	*domainFake
}

func (b *busyOnChange) CreateCustomDomainAssociation(ctx context.Context, in *redshift.CreateCustomDomainAssociationInput, opts ...func(*redshift.Options)) (*redshift.CreateCustomDomainAssociationOutput, error) {
	b.hold(aws.ToString(in.ClusterIdentifier))
	return b.domainFake.CreateCustomDomainAssociation(ctx, in, opts...)
}

func Test_CustomDomain_Update(t *testing.T) {
	api := newDomainAPI()
	h := NewCustomDomainAssociation(api)
	createdDomain(t, h, domainProps(nil))
	changed := domainProps(map[string]any{"CustomDomainCertificateArn": domainCertificates[1]})

	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: domainTestID, Desired: domainProps(nil)}))
	require.Zero(t, api.calls["ModifyCustomDomainAssociation"], "an unchanged template sends nothing")

	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: domainTestID, Desired: changed, Patch: certificatePatch(domainCertificates[1])}))
	require.Equal(t, domainCertificates[1], api.store.Resource(domainType, domainTestID)["CustomDomainCertificateArn"])
	progress, err := h.Progress(t.Context(), native.RegionScope(domainTestRegion), domainTestID, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "cluster modifying", Waiting: "cluster available"}, progress, "the update leaves the cluster modifying")
	waitDomain(t, h, domainTestID, native.OperationUpdate)

	free := api.hold(domainCluster)
	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: domainTestID, Desired: domainProps(nil), Patch: certificatePatch(domainCertificates[0])})
	require.Equal(t, `the Redshift cluster "analytics" is modifying`, requireNotReady(t, err))
	free()

	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: domainCluster + "|gone.example.com", Desired: domainProps(nil), Patch: certificatePatch(domainCertificates[0])})
	require.ErrorIs(t, err, native.ErrNotFound, "the cluster has another domain")
	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: "missing|db.example.com", Desired: domainProps(nil), Patch: certificatePatch(domainCertificates[0])})
	require.ErrorIs(t, err, native.ErrNotFound, "AWS has no such cluster")

	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: domainTestID, Desired: domainProps(map[string]any{"CustomDomainCertificateArn": nil}), Patch: certificatePatch("")})
	_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: domainTestID, Desired: domainProps(map[string]any{"CustomDomainCertificateArn": 5})})
	_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
	require.Equal(t, 1, api.calls["ModifyCustomDomainAssociation"])

	api.errs["ModifyCustomDomainAssociation"] = domainAPIFault(domainNotFound, "The custom domain name couldn't be found.")
	err = h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: domainTestID, Desired: domainProps(nil), Patch: certificatePatch(domainCertificates[0])})
	require.ErrorIs(t, err, native.ErrNotFound)
}

// Test_CustomDomain_UpdateApplied checks that an update AWS answers with CustomCnameAssociationFault, whose read shows
// the certificate already set, such as by an earlier attempt whose answer was lost, succeeded, and that one whose read
// fails has an unknown outcome.
func Test_CustomDomain_UpdateApplied(t *testing.T) {
	api := newDomainAPI()
	h := NewCustomDomainAssociation(api)
	createdDomain(t, h, domainProps(nil))
	stored := api.store.Resource(domainType, domainTestID)
	stored["CustomDomainCertificateArn"] = domainCertificates[1]
	api.store.Put(domainType, domainTestID, stored)
	api.errs["ModifyCustomDomainAssociation"] = domainAPIFault(domainFault, "nothing to change")
	update := native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: domainTestID, Desired: domainProps(map[string]any{"CustomDomainCertificateArn": domainCertificates[1]}), Patch: certificatePatch(domainCertificates[1])}
	require.NoError(t, h.Update(t.Context(), update))

	err := NewCustomDomainAssociation(&failReadAfterChange{domainFake: api}).Update(t.Context(), update)
	message := requireDomainFailure(t, err, native.OutcomeUnknown, false)
	require.Contains(t, message, "reading the cluster to see why failed")
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.True(t, failure.Throttled, "AWS throttled the read")
}

// failReadAfterChange throttles every read after the first change call.
type failReadAfterChange struct {
	*domainFake
	changed bool
}

func (f *failReadAfterChange) ModifyCustomDomainAssociation(ctx context.Context, in *redshift.ModifyCustomDomainAssociationInput, opts ...func(*redshift.Options)) (*redshift.ModifyCustomDomainAssociationOutput, error) {
	f.changed = true
	return f.domainFake.ModifyCustomDomainAssociation(ctx, in, opts...)
}

func (f *failReadAfterChange) DescribeClusters(ctx context.Context, in *redshift.DescribeClustersInput, opts ...func(*redshift.Options)) (*redshift.DescribeClustersOutput, error) {
	if f.changed {
		return nil, domainAPIFault("Throttling", "Rate exceeded")
	}
	return f.domainFake.DescribeClusters(ctx, in, opts...)
}

func Test_CustomDomain_Delete(t *testing.T) {
	api := newDomainAPI()
	h := NewCustomDomainAssociation(api)
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), domainTestID), native.ErrNotFound)
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), "missing|db.example.com"), native.ErrNotFound)

	createdDomain(t, h, domainProps(nil))
	free := api.hold(domainCluster)
	require.Equal(t, `the Redshift cluster "analytics" is modifying`, requireNotReady(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), domainTestID)))
	free()

	require.NoError(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), domainTestID))
	progress, err := h.Progress(t.Context(), native.RegionScope(domainTestRegion), domainTestID, native.OperationDelete)
	require.NoError(t, err)
	require.False(t, progress.Done, "the cluster is still changing: %v", progress)
	waitDomain(t, h, domainTestID, native.OperationDelete)

	createdDomain(t, h, domainProps(nil))
	api.errs["DeleteCustomDomainAssociation"] = domainAPIFault(domainNotFound, "The custom domain name couldn't be found.")
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), domainTestID), native.ErrNotFound)
	api.errs["DeleteCustomDomainAssociation"] = domainAPIFault(domainFault, "can't remove it")
	err = h.Delete(t.Context(), native.RegionScope(domainTestRegion), domainTestID)
	require.ErrorContains(t, err, "can't remove it", "AWS's answer stands while the cluster is free")
	require.False(t, errors.As(err, new(*native.NotReady)))

	progress, err = h.Progress(t.Context(), native.RegionScope(domainTestRegion), domainTestID, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "associated", Waiting: "deleted"}, progress)
}

func Test_CustomDomain_Progress(t *testing.T) {
	api := newDomainAPI()
	h := NewCustomDomainAssociation(api)
	createdDomain(t, h, domainProps(nil))

	_, err := h.Progress(t.Context(), native.RegionScope(domainTestRegion), domainCluster+"|gone.example.com", native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a create whose association is gone fails")
	_, err = h.Progress(t.Context(), native.RegionScope(domainTestRegion), "missing|db.example.com", native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound)

	api.errs["DescribeClusters"] = domainAPIFault("Throttling", "Rate exceeded")
	_, err = h.Progress(t.Context(), native.RegionScope(domainTestRegion), domainTestID, native.OperationCreate)
	require.ErrorContains(t, err, "Throttling")
	_, err = h.Read(t.Context(), native.RegionScope(domainTestRegion), domainTestID)
	require.ErrorContains(t, err, "Throttling")
	delete(api.errs, "DescribeClusters")

	progress, err := h.Progress(t.Context(), native.RegionScope(domainTestRegion), domainTestID, native.OperationUpdate)
	require.NoError(t, err)
	require.Equal(t, native.Progress{Done: true, State: "available"}, progress)
}

func Test_CustomDomain_List(t *testing.T) {
	api := newDomainAPI()
	for i := range 130 {
		name := "c" + strconv.Itoa(i)
		api.store.Put(domainClusterType, name, map[string]any{"ClusterIdentifier": name})
		if i%2 == 0 {
			api.store.Put(domainType, name+"|db.example.com", map[string]any{"ClusterIdentifier": name, "CustomDomainName": "db.example.com", "CustomDomainCertificateArn": domainCertificates[0]})
		}
	}
	h := NewCustomDomainAssociation(api)
	resources, err := h.List(t.Context(), native.RegionScope(domainTestRegion))
	require.NoError(t, err)
	require.Len(t, resources, 65, "only the clusters with a domain, across pages")
	require.Equal(t, "c0|db.example.com", resources[0].Identifier)
	require.Equal(t, 2, api.calls["DescribeClusters"])

	api.errs["DescribeClusters"] = domainAPIFault("Throttling", "Rate exceeded")
	_, err = h.List(t.Context(), native.RegionScope(domainTestRegion))
	require.ErrorContains(t, err, "Throttling")
}

// domainTransport answers each Redshift call by its Action with answer, called with the action and how many calls of
// it came before, and counts the calls of each action.
func domainTransport(answer func(action string, n int) (int, string)) (aws.Config, map[string]int) {
	calls := map[string]int{}
	transport := roundTripper(func(req *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		form, err := url.ParseQuery(string(b))
		if err != nil {
			return nil, err
		}
		action := form.Get("Action")
		status, body := answer(action, calls[action])
		calls[action]++
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return aws.Config{
		Region:      domainTestRegion,
		Credentials: credentials.NewStaticCredentialsProvider("AKIATEST", "test", ""),
		HTTPClient:  &http.Client{Transport: transport},
		APIOptions:  []func(*middleware.Stack) error{awsapi.RecordAttempts},
		Retryer: func() aws.Retryer {
			return awsretry.NewStandard(func(o *awsretry.StandardOptions) {
				o.Backoff = awsretry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
			})
		},
	}, calls
}

// domainClusterXML is DescribeClusters' answer for the fake's cluster, available and without a domain.
const domainClusterXML = `<DescribeClustersResponse xmlns="http://redshift.amazonaws.com/doc/2012-12-01/"><DescribeClustersResult><Clusters><Cluster>` +
	`<ClusterIdentifier>analytics</ClusterIdentifier><ClusterStatus>available</ClusterStatus></Cluster></Clusters></DescribeClustersResult>` +
	`<ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></DescribeClustersResponse>`

// domainErrorXML is an error answer with the code.
func domainErrorXML(code string) string {
	return `<ErrorResponse><Error><Type>Sender</Type><Code>` + code + `</Code><Message>m</Message></Error><RequestId>1</RequestId></ErrorResponse>`
}

// Test_CustomDomain_ChangesSentOnce checks that a create or an update whose first answer was lost, which AWS may have
// applied, is never sent again, so AWS's answer to a retry, such as InvalidClusterState for the change the first
// attempt started, never reads as AWS rejecting it.
func Test_CustomDomain_ChangesSentOnce(t *testing.T) {
	answer := func(action string, n int) (int, string) {
		if action == "DescribeClusters" {
			return http.StatusOK, domainClusterXML
		}
		if n == 0 {
			return http.StatusInternalServerError, domainErrorXML("InternalFailure")
		}
		return http.StatusBadRequest, domainErrorXML(domainBusy)
	}
	cfg, calls := domainTransport(answer)
	id, err := NewCustomDomainAssociation(redshift.NewFromConfig(cfg)).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(nil)})
	require.Error(t, err)
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have made the association, so the outcome is unknown: %v", err)
	require.Equal(t, domainTestID, id)
	require.Equal(t, 1, calls["CreateCustomDomainAssociation"])
}

// Test_CustomDomain_DeleteRetried checks that a delete the SDK retried, whose retry AWS answers with
// InvalidClusterState, doesn't wait for the cluster: the first attempt, whose answer was lost, may have started the
// delete that left the cluster busy, so the outcome is unknown.
func Test_CustomDomain_DeleteRetried(t *testing.T) {
	answer := func(action string, n int) (int, string) {
		switch {
		case action == "DescribeClusters":
			return http.StatusOK, strings.Replace(domainClusterXML, "<ClusterStatus>", "<CustomDomainName>db.example.com</CustomDomainName><ClusterStatus>", 1)
		case n == 0:
			return http.StatusInternalServerError, domainErrorXML("InternalFailure")
		}
		return http.StatusBadRequest, domainErrorXML(domainBusy)
	}
	cfg, calls := domainTransport(answer)
	err := NewCustomDomainAssociation(redshift.NewFromConfig(cfg)).Delete(t.Context(), native.RegionScope(domainTestRegion), domainTestID)
	require.Equal(t, 2, calls["DeleteCustomDomainAssociation"], "a delete keeps the SDK's retries")
	require.False(t, errors.As(err, new(*native.NotReady)), "the first attempt may have started the delete: %v", err)
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeUnknown, false), "an earlier attempt may have reached AWS")
}

// Test_CustomDomain_Edges checks answers AWS gives in rare cases: a read that lists no such cluster, a cluster deleted
// while a change failed, and a template the create checks before any call.
func Test_CustomDomain_Edges(t *testing.T) {
	api := newDomainAPI()
	_, err := NewCustomDomainAssociation(&otherClusters{domainFake: api}).Read(t.Context(), native.RegionScope(domainTestRegion), domainTestID)
	require.ErrorIs(t, err, native.ErrNotFound, "AWS lists only other clusters")

	api.errs["CreateCustomDomainAssociation"] = domainAPIFault(domainFault, "The cluster is being deleted.")
	h := NewCustomDomainAssociation(&deletedOnChange{domainFake: api})
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(nil)})
	require.Empty(t, id)
	require.ErrorContains(t, err, "being deleted", "AWS's answer stands once the cluster is gone")
	require.False(t, errors.As(err, new(*native.NotReady)))

	calls := api.calls["CreateCustomDomainAssociation"]
	_, err = NewCustomDomainAssociation(api).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: domainProps(map[string]any{"CustomDomainCertificateArn": "arn:aws:acm:us-west-2:123456789012:certificate/" + strings.Repeat("a", domainMaxCertificate)})})
	_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
	require.Equal(t, calls, api.calls["CreateCustomDomainAssociation"], "a certificate AWS wouldn't take is never sent")
}

// otherClusters answers every read with a cluster of another name.
type otherClusters struct {
	*domainFake
}

func (o *otherClusters) DescribeClusters(ctx context.Context, in *redshift.DescribeClustersInput, opts ...func(*redshift.Options)) (*redshift.DescribeClustersOutput, error) {
	return o.domainFake.DescribeClusters(ctx, &redshift.DescribeClustersInput{ClusterIdentifier: aws.String("reports")}, opts...)
}

// deletedOnChange deletes the cluster when a create arrives, as when someone deletes it at the same time.
type deletedOnChange struct {
	*domainFake
}

func (d *deletedOnChange) CreateCustomDomainAssociation(ctx context.Context, in *redshift.CreateCustomDomainAssociationInput, opts ...func(*redshift.Options)) (*redshift.CreateCustomDomainAssociationOutput, error) {
	d.store.Remove(domainClusterType, aws.ToString(in.ClusterIdentifier))
	return d.domainFake.CreateCustomDomainAssociation(ctx, in, opts...)
}

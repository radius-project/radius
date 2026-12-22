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
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/aws-sdk-go-v2/service/redshift/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const snapshotTestID = snapshotTestArn + "|" + snapshotTestConsumer

// snapshotProps returns the properties of the authorization of snapshotTestConsumer for snapshotTestArn, with
// changes, where a nil value removes the property.
func snapshotProps(changes map[string]any) map[string]any {
	properties := map[string]any{"SnapshotArn": snapshotTestArn, "AccountWithRestoreAccess": snapshotTestConsumer}
	for k, v := range changes {
		if v == nil {
			delete(properties, k)
		} else {
			properties[k] = v
		}
	}
	return properties
}

func newSnapshotAPI() *snapshotFake {
	store := awsfake.NewCloudControl()
	addSnapshots(store)
	return newSnapshotFake(store)
}

func Test_Suite_SnapshotAuthorization(t *testing.T) {
	nativetest.Run(t, nativetest.Suite{
		TypeName:    snapshotAuthType,
		Schema:      readSchema(t, "aws-redshift-snapshotauthorization.json"),
		Metadata:    readSchema(t, "aws-redshift-snapshotauthorization.metadata.json"),
		HandWritten: true,
		NewHandler: func(store *awsfake.CloudControl) native.Handler {
			addSnapshots(store)
			return NewSnapshotAuthorization(newSnapshotFake(store))
		},
		Properties:       snapshotProps(nil),
		Identifier:       snapshotTestID,
		Changed:          snapshotProps(nil),
		CreateOnlyChange: snapshotProps(map[string]any{"AccountWithRestoreAccess": snapshotTestOther}),
		IdentifierProperties: func(identifier string) map[string]any {
			arn, account, _ := strings.Cut(identifier, "|")
			return map[string]any{"SnapshotArn": arn, "AccountWithRestoreAccess": account}
		},
		Invalid: []map[string]any{
			snapshotProps(map[string]any{"AccountWithRestoreAccess": "4444-5555"}),
			snapshotProps(map[string]any{"AccountWithRestoreAccess": "amazon-redshift-support"}),
			snapshotProps(map[string]any{"SnapshotArn": "arn:aws:redshift:us-west-2:123456789012:snapshot:Analytics/nightly"}),
			snapshotProps(map[string]any{"SnapshotArn": "arn:aws:redshift-serverless:us-west-2:123456789012:snapshot/0123"}),
			snapshotProps(map[string]any{"SnapshotArn": "nightly"}),
			snapshotProps(map[string]any{"AccountWithRestoreAccess": 444455556666}),
		},
		EmptyRejected:  []string{"SnapshotArn", "AccountWithRestoreAccess"},
		BusyOperations: []native.Operation{native.OperationCreate},
		Busy: func(handler native.Handler, store *awsfake.CloudControl, properties map[string]any) func() {
			return handler.(*SnapshotAuthorization).api.(*snapshotFake).hold(properties["SnapshotArn"].(string))
		},
		API: snapshotAPI,
	})
}

func Test_SnapshotAuthorization_Identifier(t *testing.T) {
	h := NewSnapshotAuthorization(newSnapshotAPI())
	id, err := h.Identifier(snapshotProps(nil))
	require.NoError(t, err)
	require.Equal(t, snapshotTestID, id)
	id, err = h.Identifier(snapshotProps(map[string]any{"AccountWithRestoreAccess": nil}))
	require.NoError(t, err)
	require.Empty(t, id, "a template without the account doesn't give the identifier")

	for _, bad := range []string{"", snapshotTestArn, snapshotTestArn + "|", "|" + snapshotTestConsumer, snapshotTestID + "|x"} {
		_, err := h.Read(t.Context(), native.RegionScope(domainTestRegion), bad)
		_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
		_ = requireDomainFailure(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), bad), native.OutcomeRejected, true)
		_, err = h.Progress(t.Context(), native.RegionScope(domainTestRegion), bad, native.OperationCreate)
		_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
	}
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(map[string]any{"SnapshotArn": nil})})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, true), "must be set")
	require.NoError(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: snapshotTestID, Desired: snapshotProps(nil)}))
	_ = requireDomainFailure(t, h.Update(t.Context(), native.UpdateRequest{Scope: native.RegionScope(domainTestRegion), Identifier: snapshotTestID, Desired: snapshotProps(map[string]any{"SnapshotArn": "x"})}), native.OutcomeRejected, true)
}

func Test_SnapshotAuthorization_Create(t *testing.T) {
	api := newSnapshotAPI()
	h := NewSnapshotAuthorization(api)
	id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(nil)})
	require.NoError(t, err)
	require.Equal(t, snapshotTestID, id)
	progress, err := h.Progress(t.Context(), native.RegionScope(domainTestRegion), id, native.OperationCreate)
	require.NoError(t, err)
	require.True(t, progress.Done)
	properties, err := h.Read(t.Context(), native.RegionScope(domainTestRegion), id)
	require.NoError(t, err)
	require.Equal(t, snapshotProps(nil), properties)

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(nil)})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeUnknown, true), "an earlier attempt of this deploy may have done")

	id, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(map[string]any{"SnapshotArn": snapshotTestShared})})
	require.Empty(t, id)
	require.ErrorContains(t, err, snapshotNotFound, "AWS answers a snapshot another account shared as one it doesn't have")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(map[string]any{"SnapshotArn": "arn:aws:redshift:us-west-2:" + snapshotTestAccount + ":snapshot:analytics/gone"})})
	require.Contains(t, requireDomainFailure(t, err, native.OutcomeRejected, true), "a snapshot AWS has")

	free := api.hold(snapshotTestArn)
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(map[string]any{"AccountWithRestoreAccess": snapshotTestOther})})
	require.Equal(t, `the Redshift snapshot "`+snapshotTestArn+`" is creating`, requireNotReady(t, err))
	free()
	require.Equal(t, 2, api.calls["AuthorizeSnapshotAccess"], "nothing is sent for a snapshot AWS doesn't have, or one AWS is still taking")

	automated := "arn:aws:redshift:us-west-2:" + snapshotTestAccount + ":snapshot:analytics/rs-analytics"
	id, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(map[string]any{"SnapshotArn": automated})})
	require.Empty(t, id)
	require.ErrorContains(t, err, "Automated snapshot", "AWS's answer stands for a snapshot that won't become shareable")
}

// Test_SnapshotAuthorization_CreateAnswers checks what a create returns for each answer of AWS's to the authorize
// call.
func Test_SnapshotAuthorization_CreateAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		creating bool
		check    func(t *testing.T, id string, err error)
	}{
		"already authorized": {
			err: snapshotAPIFault(snapshotAuthExists, "The account is already authorized."),
			check: func(t *testing.T, id string, err error) {
				require.Equal(t, snapshotTestID, id)
				require.Contains(t, requireDomainFailure(t, err, native.OutcomeUnknown, true), "Deploy again to manage it")
			},
		},
		"snapshot started creating": {
			err:      snapshotAPIFault(snapshotState, "The snapshot is not in the available state."),
			creating: true,
			check: func(t *testing.T, id string, err error) {
				require.Empty(t, id)
				require.Contains(t, requireNotReady(t, err), "is creating")
			},
		},
		"snapshot failed": {
			err: snapshotAPIFault(snapshotState, "The snapshot failed."),
			check: func(t *testing.T, id string, err error) {
				require.Empty(t, id)
				require.ErrorContains(t, err, "The snapshot failed")
			},
		},
		"server error": {
			err: errors.New("connection reset"),
			check: func(t *testing.T, id string, err error) {
				require.Equal(t, snapshotTestID, id, "AWS may have authorized the account")
				require.False(t, errors.As(err, new(*native.Failure)))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newSnapshotAPI()
			api.errs["AuthorizeSnapshotAccess"] = tc.err
			h := NewSnapshotAuthorization(&creatingOnAuthorize{snapshotFake: api, creating: tc.creating})
			id, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(nil)})
			tc.check(t, id, err)
		})
	}
}

// creatingOnAuthorize makes the snapshot creating when the authorize call arrives, as when AWS starts taking it again
// between the read and the call.
type creatingOnAuthorize struct {
	*snapshotFake
	creating bool
}

func (c *creatingOnAuthorize) AuthorizeSnapshotAccess(ctx context.Context, in *redshift.AuthorizeSnapshotAccessInput, opts ...func(*redshift.Options)) (*redshift.AuthorizeSnapshotAccessOutput, error) {
	if c.creating {
		c.hold(snapshotTestArn)
	}
	return c.snapshotFake.AuthorizeSnapshotAccess(ctx, in, opts...)
}

func Test_SnapshotAuthorization_Delete(t *testing.T) {
	api := newSnapshotAPI()
	h := NewSnapshotAuthorization(api)
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), snapshotTestID), native.ErrNotFound)
	gone := "arn:aws:redshift:us-west-2:" + snapshotTestAccount + ":snapshot:analytics/gone|" + snapshotTestConsumer
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), gone), native.ErrNotFound)

	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(nil)})
	require.NoError(t, err)
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(map[string]any{"AccountWithRestoreAccess": snapshotTestOther})})
	require.NoError(t, err)
	require.NoError(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), snapshotTestID))
	_, err = h.Progress(t.Context(), native.RegionScope(domainTestRegion), snapshotTestID, native.OperationDelete)
	require.ErrorIs(t, err, native.ErrNotFound)
	_, err = h.Read(t.Context(), native.RegionScope(domainTestRegion), snapshotTestArn+"|"+snapshotTestOther)
	require.NoError(t, err, "a revoke leaves the other accounts")

	api.errs["RevokeSnapshotAccess"] = snapshotAPIFault(snapshotAuthNotFound, "The account is not authorized.")
	require.ErrorIs(t, h.Delete(t.Context(), native.RegionScope(domainTestRegion), snapshotTestArn+"|"+snapshotTestOther), native.ErrNotFound, "the code the API reference names")
	api.errs["RevokeSnapshotAccess"] = snapshotAPIFault("UnsupportedOperation", "no")
	err = h.Delete(t.Context(), native.RegionScope(domainTestRegion), snapshotTestArn+"|"+snapshotTestOther)
	require.ErrorContains(t, err, "UnsupportedOperation")
	progress, err := h.Progress(t.Context(), native.RegionScope(domainTestRegion), snapshotTestArn+"|"+snapshotTestOther, native.OperationDelete)
	require.NoError(t, err)
	require.Equal(t, native.Progress{State: "authorized", Waiting: "revoked"}, progress)
}

func Test_SnapshotAuthorization_Read(t *testing.T) {
	api := newSnapshotAPI()
	h := NewSnapshotAuthorization(api)
	_, err := h.Read(t.Context(), native.RegionScope(domainTestRegion), snapshotTestShared+"|"+snapshotTestConsumer)
	require.ErrorIs(t, err, native.ErrNotFound, "another account's snapshot shows no authorizations")
	_, err = h.Progress(t.Context(), native.RegionScope(domainTestRegion), snapshotTestID, native.OperationCreate)
	require.ErrorIs(t, err, native.ErrNotFound, "a create AWS doesn't list is gone")

	api.errs["DescribeClusterSnapshots"] = snapshotAPIFault("Throttling", "Rate exceeded")
	_, err = h.Read(t.Context(), native.RegionScope(domainTestRegion), snapshotTestID)
	require.ErrorContains(t, err, "Throttling")
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(nil)})
	var failure *native.Failure
	require.ErrorAs(t, err, &failure)
	require.False(t, failure.ClientError)
	_, err = h.List(t.Context(), native.RegionScope(domainTestRegion))
	require.ErrorContains(t, err, "Throttling")
}

func Test_SnapshotAuthorization_List(t *testing.T) {
	api := newSnapshotAPI()
	h := NewSnapshotAuthorization(api)
	for i := range 120 {
		arn := "arn:aws:redshift:us-west-2:" + snapshotTestAccount + ":snapshot:analytics/s" + strconv.Itoa(i)
		api.store.Put(snapshotStoreType, arn, map[string]any{"Owner": snapshotTestAccount, "Type": "manual", "Status": "available"})
		if i%3 == 0 {
			api.store.Put(snapshotAuthType, arn+"|"+snapshotTestConsumer, map[string]any{"SnapshotArn": arn, "AccountWithRestoreAccess": snapshotTestConsumer})
		}
	}
	_, err := h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(nil)})
	require.NoError(t, err)
	resources, err := h.List(t.Context(), native.RegionScope(domainTestRegion))
	require.NoError(t, err)
	require.Len(t, resources, 41, "the authorizations of the account's manual snapshots, across pages")
	require.Contains(t, resources, native.Resource{Identifier: snapshotTestID, Properties: snapshotProps(nil)})
}

// Test_SnapshotAuthorization_SentOnce checks that an authorize whose first answer was lost, which AWS may have
// applied, is never sent again, so AWS's answer to a retry, AuthorizationAlreadyExists, never reads as AWS rejecting
// it.
func Test_SnapshotAuthorization_SentOnce(t *testing.T) {
	describe := `<DescribeClusterSnapshotsResponse xmlns="http://redshift.amazonaws.com/doc/2012-12-01/"><DescribeClusterSnapshotsResult><Snapshots><Snapshot>` +
		`<SnapshotIdentifier>nightly</SnapshotIdentifier><ClusterIdentifier>analytics</ClusterIdentifier><OwnerAccount>` + snapshotTestAccount + `</OwnerAccount>` +
		`<Status>available</Status><SnapshotType>manual</SnapshotType></Snapshot></Snapshots></DescribeClusterSnapshotsResult>` +
		`<ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></DescribeClusterSnapshotsResponse>`
	cfg, calls := domainTransport(func(action string, n int) (int, string) {
		switch {
		case action == "DescribeClusterSnapshots":
			return http.StatusOK, describe
		case n == 0:
			return http.StatusInternalServerError, domainErrorXML("InternalFailure")
		}
		return http.StatusBadRequest, domainErrorXML(snapshotAuthExists)
	})
	id, err := NewSnapshotAuthorization(redshift.NewFromConfig(cfg)).Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(nil)})
	require.Error(t, err)
	require.False(t, errors.As(err, new(*native.Failure)), "AWS may have authorized the account, so the outcome is unknown: %v", err)
	require.Equal(t, snapshotTestID, id)
	require.Equal(t, 1, calls["AuthorizeSnapshotAccess"])
}

// Test_SnapshotAuthorization_Edges checks answers AWS gives in rare cases: a read that lists only other accounts'
// snapshots, a snapshot without an ARN in a list, and a template the create checks before any call.
func Test_SnapshotAuthorization_Edges(t *testing.T) {
	api := newSnapshotAPI()
	_, err := NewSnapshotAuthorization(&sharedOnly{snapshotFake: api}).Read(t.Context(), native.RegionScope(domainTestRegion), snapshotTestID)
	require.ErrorIs(t, err, native.ErrNotFound, "AWS lists only a snapshot another account shared")

	h := NewSnapshotAuthorization(api)
	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(nil)})
	require.NoError(t, err)
	resources, err := NewSnapshotAuthorization(&withoutArns{snapshotFake: api}).List(t.Context(), native.RegionScope(domainTestRegion))
	require.NoError(t, err)
	require.Empty(t, resources, "a snapshot without an ARN can't be named")

	_, err = h.Create(t.Context(), native.CreateRequest{Scope: native.RegionScope(domainTestRegion), Properties: snapshotProps(map[string]any{"AccountWithRestoreAccess": "1"})})
	_ = requireDomainFailure(t, err, native.OutcomeRejected, true)
	require.Equal(t, 1, api.calls["AuthorizeSnapshotAccess"], "an account AWS wouldn't take is never sent")
}

// sharedOnly answers a read of a snapshot with the snapshot another account shared.
type sharedOnly struct {
	*snapshotFake
}

func (s *sharedOnly) DescribeClusterSnapshots(ctx context.Context, in *redshift.DescribeClusterSnapshotsInput, opts ...func(*redshift.Options)) (*redshift.DescribeClusterSnapshotsOutput, error) {
	out, err := s.snapshotFake.DescribeClusterSnapshots(ctx, in, opts...)
	if err == nil {
		out.Snapshots = slices.DeleteFunc(out.Snapshots, func(snapshot types.Snapshot) bool { return aws.ToString(snapshot.OwnerAccount) == snapshotTestAccount })
	}
	return out, err
}

// withoutArns lists snapshots without their ARNs.
type withoutArns struct {
	*snapshotFake
}

func (w *withoutArns) DescribeClusterSnapshots(ctx context.Context, in *redshift.DescribeClusterSnapshotsInput, opts ...func(*redshift.Options)) (*redshift.DescribeClusterSnapshotsOutput, error) {
	out, err := w.snapshotFake.DescribeClusterSnapshots(ctx, in, opts...)
	if err == nil {
		for i := range out.Snapshots {
			out.Snapshots[i].SnapshotArn = nil
		}
	}
	return out, err
}

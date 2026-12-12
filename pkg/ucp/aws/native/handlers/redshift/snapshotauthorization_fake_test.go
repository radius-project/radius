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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/aws-sdk-go-v2/service/redshift/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// snapshotTestAccount owns the fake's snapshots, and snapshotTestConsumer and snapshotTestOther are accounts it
	// authorizes.
	snapshotTestAccount  = "123456789012"
	snapshotTestConsumer = "444455556666"
	snapshotTestOther    = "777788889999"

	// snapshotTestArn is a manual snapshot of the fake, and snapshotTestShared one another account shared with this
	// one, with the same cluster and snapshot identifiers.
	snapshotTestArn    = "arn:aws:redshift:us-west-2:" + snapshotTestAccount + ":snapshot:analytics/nightly"
	snapshotTestShared = "arn:aws:redshift:us-west-2:" + snapshotTestOther + ":snapshot:analytics/nightly"

	// snapshotStoreType keeps the fake's snapshots in the store, apart from the authorizations the handler serves.
	snapshotStoreType = "AWS::Redshift::Snapshot"

	// snapshotQuota is how many accounts AWS authorizes for one snapshot.
	snapshotQuota = 100

	// snapshotValidation is the code of a value AWS doesn't take.
	snapshotValidation = "InvalidParameterValue"
)

// snapshotFakeAccount is the form of an account AWS takes: a 12-digit account ID, or amazon-redshift-support. AWS
// answered 4444-5555 with InvalidParameterValue in a run against real AWS.
var snapshotFakeAccount = regexp.MustCompile(`^([0-9]{12}|amazon-redshift-support)$`)

// snapshotAPIFault returns the client fault AWS returns with the code.
func snapshotAPIFault(code string, message string) error {
	return &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient}
}

// addSnapshots adds the fake's snapshots to store: snapshotTestArn and another manual snapshot of the account, an
// automated snapshot, and one another account shared with this one.
func addSnapshots(store *awsfake.CloudControl) {
	for arn, snapshot := range map[string]map[string]any{
		snapshotTestArn: {"Owner": snapshotTestAccount, "Type": "manual"},
		"arn:aws:redshift:us-west-2:" + snapshotTestAccount + ":snapshot:reports/weekly":         {"Owner": snapshotTestAccount, "Type": "manual"},
		"arn:aws:redshift:us-west-2:" + snapshotTestAccount + ":snapshot:analytics/rs-analytics": {"Owner": snapshotTestAccount, "Type": "automated"},
		snapshotTestShared: {"Owner": snapshotTestOther, "Type": "manual"},
	} {
		snapshot["Status"] = "available"
		store.Put(snapshotStoreType, arn, snapshot)
	}
}

// snapshotFake is an in-memory Redshift API for snapshot authorizations. It keeps them in an awsfake store, in the
// type's property format, so the suite's Cloud Control sees the same resources, and the snapshots under
// snapshotStoreType. It follows the rules in snapshotAPI, and where AWS's docs are silent it takes the side that is
// harder for the handler: a snapshot it holds stays creating until it is released, and a snapshot another account
// shared has the same cluster and snapshot identifiers as the account's own.
type snapshotFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var _ SnapshotAPI = (*snapshotFake)(nil)

func newSnapshotFake(store *awsfake.CloudControl) *snapshotFake {
	return &snapshotFake{store: store, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *snapshotFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// hold keeps the snapshot creating until the returned function releases it.
func (f *snapshotFake) hold(arn string) func() {
	f.setStatus(arn, snapshotCreating)
	return func() { f.setStatus(arn, "available") }
}

func (f *snapshotFake) setStatus(arn string, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	snapshot := f.store.Resource(snapshotStoreType, arn)
	snapshot["Status"] = status
	f.store.Put(snapshotStoreType, arn, snapshot)
}

// accounts returns the accounts the snapshot is authorized for, sorted.
func (f *snapshotFake) accounts(arn string) []string {
	out := []string{}
	for _, id := range f.store.List(snapshotAuthType) {
		if a, account, _ := strings.Cut(id, "|"); a == arn {
			out = append(out, account)
		}
	}
	slices.Sort(out)
	return out
}

// target checks the snapshot and account of an authorize or a revoke, and returns the snapshot. AWS changes only the
// caller's own snapshots.
func (f *snapshotFake) target(arn *string, account *string) (map[string]any, error) {
	if account == nil || arn == nil {
		return nil, snapshotAPIFault(snapshotValidation, "SnapshotArn and AccountWithRestoreAccess are required")
	}
	if !snapshotFakeAccount.MatchString(*account) {
		return nil, snapshotAPIFault(snapshotValidation, "Invalid AccountWithRestoreAccess")
	}
	snapshot := f.store.Resource(snapshotStoreType, *arn)
	if snapshot == nil || snapshot["Owner"] != snapshotTestAccount {
		return nil, snapshotAPIFault(snapshotNotFound, "Snapshot "+*arn+" not found.")
	}
	return snapshot, nil
}

func (f *snapshotFake) AuthorizeSnapshotAccess(ctx context.Context, in *redshift.AuthorizeSnapshotAccessInput, _ ...func(*redshift.Options)) (*redshift.AuthorizeSnapshotAccessOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AuthorizeSnapshotAccess"); err != nil {
		return nil, err
	}
	snapshot, err := f.target(in.SnapshotArn, in.AccountWithRestoreAccess)
	if err != nil {
		return nil, err
	}
	if snapshot["Status"] != "available" {
		return nil, snapshotAPIFault(snapshotState, "The snapshot is not in the available state.")
	}
	if snapshot["Type"] != "manual" {
		return nil, snapshotAPIFault(snapshotValidation, "Cannot authorize access to the snapshot because it is an Automated snapshot")
	}
	accounts := f.accounts(*in.SnapshotArn)
	if slices.Contains(accounts, *in.AccountWithRestoreAccess) {
		return nil, snapshotAPIFault(snapshotAuthExists, "The account is already authorized.")
	}
	if len(accounts) >= snapshotQuota {
		return nil, snapshotAPIFault("AuthorizationQuotaExceeded", "The snapshot is authorized for the most accounts it can be.")
	}
	f.store.Put(snapshotAuthType, *in.SnapshotArn+"|"+*in.AccountWithRestoreAccess, map[string]any{
		"SnapshotArn":              *in.SnapshotArn,
		"AccountWithRestoreAccess": *in.AccountWithRestoreAccess,
	})
	s := f.snapshotOf(*in.SnapshotArn)
	return &redshift.AuthorizeSnapshotAccessOutput{Snapshot: &s}, nil
}

func (f *snapshotFake) RevokeSnapshotAccess(ctx context.Context, in *redshift.RevokeSnapshotAccessInput, _ ...func(*redshift.Options)) (*redshift.RevokeSnapshotAccessOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("RevokeSnapshotAccess"); err != nil {
		return nil, err
	}
	if _, err := f.target(in.SnapshotArn, in.AccountWithRestoreAccess); err != nil {
		return nil, err
	}
	id := *in.SnapshotArn + "|" + *in.AccountWithRestoreAccess
	if f.store.Resource(snapshotAuthType, id) == nil {
		return nil, snapshotAPIFault(snapshotNotShared, "The account is not authorized to access the snapshot.")
	}
	f.store.Remove(snapshotAuthType, id)
	s := f.snapshotOf(*in.SnapshotArn)
	return &redshift.RevokeSnapshotAccessOutput{Snapshot: &s}, nil
}

// snapshotOf returns the snapshot with the ARN as DescribeClusterSnapshots does. AWS shows the accounts a snapshot is
// authorized for only to its owner.
func (f *snapshotFake) snapshotOf(arn string) types.Snapshot {
	stored := f.store.Resource(snapshotStoreType, arn)
	parts := snapshotArn.FindStringSubmatch(arn)
	snapshot := types.Snapshot{
		SnapshotArn:        aws.String(arn),
		OwnerAccount:       aws.String(awsapi.String(stored, "Owner")),
		ClusterIdentifier:  aws.String(parts[2]),
		SnapshotIdentifier: aws.String(parts[3]),
		SnapshotType:       aws.String(awsapi.String(stored, "Type")),
		Status:             aws.String(awsapi.String(stored, "Status")),
	}
	if stored["Owner"] == snapshotTestAccount {
		for _, account := range f.accounts(arn) {
			snapshot.AccountsWithRestoreAccess = append(snapshot.AccountsWithRestoreAccess, types.AccountWithRestoreAccess{AccountId: aws.String(account)})
		}
	}
	return snapshot
}

func (f *snapshotFake) DescribeClusterSnapshots(ctx context.Context, in *redshift.DescribeClusterSnapshotsInput, _ ...func(*redshift.Options)) (*redshift.DescribeClusterSnapshotsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeClusterSnapshots"); err != nil {
		return nil, err
	}
	arns := f.store.List(snapshotStoreType)
	slices.Sort(arns)
	if in.SnapshotArn != nil {
		// A snapshot's ARN names one snapshot, but the page doesn't say whether AWS also lists snapshots of other
		// accounts with the same identifiers, so the fake does.
		parts := snapshotArn.FindStringSubmatch(*in.SnapshotArn)
		if parts == nil || f.store.Resource(snapshotStoreType, *in.SnapshotArn) == nil {
			return nil, snapshotAPIFault(snapshotNotFound, "Snapshot "+*in.SnapshotArn+" not found.")
		}
		arns = slices.DeleteFunc(arns, func(arn string) bool { return !strings.HasSuffix(arn, ":snapshot:"+parts[2]+"/"+parts[3]) })
	}
	if in.SnapshotType != nil {
		arns = slices.DeleteFunc(arns, func(arn string) bool {
			return awsapi.String(f.store.Resource(snapshotStoreType, arn), "Type") != *in.SnapshotType
		})
	}
	limit := 100
	if in.MaxRecords != nil {
		if *in.MaxRecords < 20 || *in.MaxRecords > 100 {
			return nil, snapshotAPIFault(snapshotValidation, "MaxRecords must be between 20 and 100")
		}
		limit = int(*in.MaxRecords)
	}
	start := 0
	if in.Marker != nil {
		var err error
		if start, err = strconv.Atoi(*in.Marker); err != nil {
			return nil, snapshotAPIFault(snapshotValidation, "invalid marker")
		}
	}
	out := &redshift.DescribeClusterSnapshotsOutput{}
	for i := start; i < len(arns) && i < start+limit; i++ {
		out.Snapshots = append(out.Snapshots, f.snapshotOf(arns[i]))
	}
	if start+limit < len(arns) {
		out.Marker = aws.String(strconv.Itoa(start + limit))
	}
	return out, nil
}

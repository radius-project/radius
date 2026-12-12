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
	"fmt"
	"slices"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	snapshotReference = "https://docs.aws.amazon.com/redshift/latest/APIReference/"

	// snapshotChangeUnclear is what the pages of the calls that change an authorization leave unclear.
	snapshotChangeUnclear = "The page doesn't give the error code of an account ID AWS doesn't take; AWS answered " +
		"InvalidParameterValue in a run against real AWS, and so does the fake. It doesn't say what AWS answers for a snapshot another account owns, so the fake " +
		"answers ClusterSnapshotNotFound, as for a snapshot AWS doesn't have. It names UnsupportedOperation, " +
		"DependentServiceRequestThrottlingFault, and LimitExceededFault without saying when AWS returns them, so the fake " +
		"never does."
)

// snapshotCall is a call against a fake Redshift API for snapshot authorizations, after any calls it needs to set up.
type snapshotCall func(ctx context.Context, f *snapshotFake) error

// snapshotAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has
// the fake's snapshots. It stops at the first call that fails, and returns its error.
func snapshotAgainst(calls ...snapshotCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addSnapshots(store)
		f := newSnapshotFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

func authorizeSnapshot(arn string, account string) snapshotCall {
	return func(ctx context.Context, f *snapshotFake) error {
		_, err := f.AuthorizeSnapshotAccess(ctx, &redshift.AuthorizeSnapshotAccessInput{SnapshotArn: aws.String(arn), AccountWithRestoreAccess: aws.String(account)})
		return err
	}
}

func revokeSnapshot(arn string, account string) snapshotCall {
	return func(ctx context.Context, f *snapshotFake) error {
		_, err := f.RevokeSnapshotAccess(ctx, &redshift.RevokeSnapshotAccessInput{SnapshotArn: aws.String(arn), AccountWithRestoreAccess: aws.String(account)})
		return err
	}
}

// holdSnapshot keeps the snapshot creating.
func holdSnapshot(arn string) snapshotCall {
	return func(ctx context.Context, f *snapshotFake) error {
		f.hold(arn)
		return nil
	}
}

// describeSnapshot returns a call that reads the snapshot with the ARN, and fails unless AWS lists want snapshots
// for it, the first authorized for accounts.
func describeSnapshot(arn string, want int, accounts ...string) snapshotCall {
	return func(ctx context.Context, f *snapshotFake) error {
		out, err := f.DescribeClusterSnapshots(ctx, &redshift.DescribeClusterSnapshotsInput{SnapshotArn: aws.String(arn)})
		if err != nil {
			return err
		}
		if len(out.Snapshots) != want {
			return fmt.Errorf("AWS lists %d snapshots, not %d", len(out.Snapshots), want)
		}
		got := []string{}
		for _, a := range out.Snapshots[0].AccountsWithRestoreAccess {
			got = append(got, aws.ToString(a.AccountId))
		}
		if !slices.Equal(got, accounts) {
			return fmt.Errorf("the snapshot is authorized for %v, not %v", got, accounts)
		}
		return nil
	}
}

// snapshotAPI records the Redshift calls SnapshotAuthorization makes.
var snapshotAPI = map[string]nativetest.Call{
	"AuthorizeSnapshotAccess": {
		Doc: snapshotReference + "API_AuthorizeSnapshotAccess.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the snapshot exists",
				Break: snapshotAgainst(authorizeSnapshot("arn:aws:redshift:us-west-2:"+snapshotTestAccount+":snapshot:analytics/missing", snapshotTestConsumer)),
				Code:  snapshotNotFound,
			},
			{
				Rule:  "the snapshot is available",
				Break: snapshotAgainst(holdSnapshot(snapshotTestArn), authorizeSnapshot(snapshotTestArn, snapshotTestConsumer)),
				Code:  snapshotState,
			},
			{
				Rule:  "an account already authorized is an error",
				Break: snapshotAgainst(authorizeSnapshot(snapshotTestArn, snapshotTestConsumer), authorizeSnapshot(snapshotTestArn, snapshotTestConsumer)),
				Code:  snapshotAuthExists,
			},
			{
				Rule:  "only manual snapshots can be shared",
				Break: snapshotAgainst(authorizeSnapshot("arn:aws:redshift:us-west-2:"+snapshotTestAccount+":snapshot:analytics/rs-analytics", snapshotTestConsumer)),
				Code:  snapshotValidation,
				Doc:   "https://docs.aws.amazon.com/redshift/latest/mgmt/managing-snapshots-console.html",
			},
			{
				Rule: "a snapshot is authorized for at most 100 accounts",
				Break: snapshotAgainst(func(ctx context.Context, f *snapshotFake) error {
					for i := range snapshotQuota + 1 {
						if err := authorizeSnapshot(snapshotTestArn, fmt.Sprintf("%012d", i))(ctx, f); err != nil {
							return err
						}
					}
					return nil
				}),
				Code: "AuthorizationQuotaExceeded",
				Doc:  "https://docs.aws.amazon.com/redshift/latest/mgmt/amazon-redshift-limits.html",
			},
			{
				Rule:  "the account is an account ID or amazon-redshift-support",
				Break: snapshotAgainst(authorizeSnapshot(snapshotTestArn, "4444-5555")),
				Code:  snapshotValidation,
			},
			{
				Rule:  "an authorized account is listed on the snapshot, for its owner",
				Check: snapshotAgainst(authorizeSnapshot(snapshotTestArn, snapshotTestConsumer), describeSnapshot(snapshotTestArn, 2, snapshotTestConsumer)),
			},
		},
		Unclear: snapshotChangeUnclear + " The page doesn't say how soon AWS lists an account it authorized; AWS listed it at " +
			"once in a run against real AWS, and so does the fake. The management guide says only manual snapshots can be " +
			"shared, without the error code; AWS answered InvalidParameterValue in that run, and so does the fake. The page " +
			"doesn't say whether sharing an encrypted snapshot needs a KMS permission of the caller; a snapshot encrypted " +
			"with an AWS owned key needed none in that run, and one with a customer managed key wasn't tried.",
	},
	"RevokeSnapshotAccess": {
		Doc: snapshotReference + "API_RevokeSnapshotAccess.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "the snapshot exists",
				Break: snapshotAgainst(revokeSnapshot("arn:aws:redshift:us-west-2:"+snapshotTestAccount+":snapshot:analytics/missing", snapshotTestConsumer)),
				Code:  snapshotNotFound,
			},
			{
				Rule:  "the account is authorized",
				Break: snapshotAgainst(revokeSnapshot(snapshotTestArn, snapshotTestConsumer)),
				Code:  snapshotNotShared,
			},
			{
				Rule: "a revoked account is no longer listed on the snapshot",
				Check: snapshotAgainst(authorizeSnapshot(snapshotTestArn, snapshotTestConsumer), authorizeSnapshot(snapshotTestArn, snapshotTestOther),
					revokeSnapshot(snapshotTestArn, snapshotTestConsumer), describeSnapshot(snapshotTestArn, 2, snapshotTestOther)),
			},
		},
		Unclear: snapshotChangeUnclear + " The page names AuthorizationNotFound for an account the snapshot isn't authorized " +
			"for, but AWS answered AccessToSnapshotDenied in a run against real AWS, and so does the fake. The handler takes " +
			"both as not found.",
	},
	"DescribeClusterSnapshots": {
		Doc: snapshotReference + "API_DescribeClusterSnapshots.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "a snapshot named by ARN exists",
				Break: snapshotAgainst(describeSnapshot("arn:aws:redshift:us-west-2:"+snapshotTestAccount+":snapshot:analytics/missing", 0)),
				Code:  snapshotNotFound,
			},
			{
				Rule: "MaxRecords is from 20 to 100",
				Break: snapshotAgainst(func(ctx context.Context, f *snapshotFake) error {
					_, err := f.DescribeClusterSnapshots(ctx, &redshift.DescribeClusterSnapshotsInput{MaxRecords: aws.Int32(101)})
					return err
				}),
				Code: snapshotValidation,
			},
			{
				Rule: "AWS lists the snapshots other accounts shared with the account, without the accounts they authorized",
				Check: snapshotAgainst(func(ctx context.Context, f *snapshotFake) error {
					out, err := f.DescribeClusterSnapshots(ctx, &redshift.DescribeClusterSnapshotsInput{SnapshotType: aws.String("manual")})
					if err != nil {
						return err
					}
					owners := []string{}
					for _, s := range out.Snapshots {
						owners = append(owners, aws.ToString(s.OwnerAccount))
					}
					if !slices.Contains(owners, snapshotTestOther) {
						return fmt.Errorf("AWS lists snapshots of %v only", owners)
					}
					return nil
				}),
			},
			{
				Rule: "a call with Marker lists the next page",
				Check: snapshotAgainst(func(ctx context.Context, f *snapshotFake) error {
					for i := range 25 {
						f.store.Put(snapshotStoreType, "arn:aws:redshift:us-west-2:"+snapshotTestAccount+":snapshot:c/s"+strconv.Itoa(i), map[string]any{"Owner": snapshotTestAccount, "Type": "manual", "Status": "available"})
					}
					first, err := f.DescribeClusterSnapshots(ctx, &redshift.DescribeClusterSnapshotsInput{MaxRecords: aws.Int32(20)})
					if err != nil {
						return err
					}
					next, err := f.DescribeClusterSnapshots(ctx, &redshift.DescribeClusterSnapshotsInput{MaxRecords: aws.Int32(20), Marker: first.Marker})
					if err != nil {
						return err
					}
					if got := len(first.Snapshots) + len(next.Snapshots); got != 29 || next.Marker != nil {
						return fmt.Errorf("AWS lists %d snapshots across the pages, not 29", got)
					}
					return nil
				}),
			},
		},
		Unclear: "The page doesn't say whether a call with a snapshot's ARN also lists snapshots of other accounts with the " +
			"same cluster and snapshot identifiers, or whether it returns the snapshot's ARN. The fake lists them, and " +
			"the handler matches the ARN's owner, cluster, and snapshot. The page doesn't name the code of an invalid " +
			"MaxRecords; the fake answers InvalidParameterValue.",
	},
}

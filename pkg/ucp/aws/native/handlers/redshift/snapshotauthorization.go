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
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/aws-sdk-go-v2/service/redshift/types"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const snapshotAuthType = "AWS::Redshift::SnapshotAuthorization"

// SnapshotAPI is the part of the Redshift client SnapshotAuthorization uses.
type SnapshotAPI interface {
	AuthorizeSnapshotAccess(ctx context.Context, params *redshift.AuthorizeSnapshotAccessInput, optFns ...func(*redshift.Options)) (*redshift.AuthorizeSnapshotAccessOutput, error)
	RevokeSnapshotAccess(ctx context.Context, params *redshift.RevokeSnapshotAccessInput, optFns ...func(*redshift.Options)) (*redshift.RevokeSnapshotAccessOutput, error)
	DescribeClusterSnapshots(ctx context.Context, params *redshift.DescribeClusterSnapshotsInput, optFns ...func(*redshift.Options)) (*redshift.DescribeClusterSnapshotsOutput, error)
}

var (
	_ native.Handler           = (*SnapshotAuthorization)(nil)
	_ native.IdentifierEncoder = (*SnapshotAuthorization)(nil)

	snapshotRegion = awsapi.InRegion[redshift.Options]

	// snapshotArn is the form of the ARN of a cluster snapshot, in lowercase, as AWS keeps cluster and snapshot
	// identifiers, so one snapshot has one identifier. Its groups are the owner account, the cluster, and the snapshot.
	snapshotArn = regexp.MustCompile(`^arn:aws[a-z-]*:redshift:[a-z0-9-]+:([0-9]{12}):snapshot:([a-z][a-z0-9-]*)/([a-z][a-z0-9-]*)$`)

	// snapshotAccount is the form of an account the handler authorizes: a 12-digit AWS account ID. AWS also takes
	// amazon-redshift-support, but reports it back as an account ID with that alias, so Read wouldn't find it.
	snapshotAccount = regexp.MustCompile(`^[0-9]{12}$`)
)

const (
	// snapshotMaxArn is the longest snapshot ARN the handler takes: a cluster identifier of at most 63 characters and
	// a snapshot identifier of at most 255.
	snapshotMaxArn = 2048

	// snapshotNotFound is the code of a snapshot AWS doesn't have, snapshotAuthExists of an account the snapshot is
	// already authorized for, and snapshotState of a snapshot that isn't available. AWS answers a revoke of an account
	// the snapshot isn't authorized for with snapshotNotShared, as a run against real AWS showed, and the API reference
	// also names snapshotAuthNotFound for it.
	snapshotNotFound     = "ClusterSnapshotNotFound"
	snapshotNotShared    = "AccessToSnapshotDenied"
	snapshotAuthNotFound = "AuthorizationNotFound"
	snapshotAuthExists   = "AuthorizationAlreadyExists"
	snapshotState        = "InvalidClusterSnapshotState"

	// snapshotCreating is the status of a snapshot AWS is still taking, which AWS authorizes no account for until it
	// is available.
	snapshotCreating = "creating"

	// snapshotReadyTimeout is how long UCP waits for a snapshot AWS is still taking before it authorizes an account.
	snapshotReadyTimeout = 30 * time.Minute

	// snapshotCreateVisibility is how long after AuthorizeSnapshotAccess DescribeClusterSnapshots may still not list
	// the account (native.Options.CreateVisibility). AWS doesn't document how soon Redshift lists it, so this is a
	// margin, not a measurement.
	snapshotCreateVisibility = 30 * time.Second
)

// snapshotOnce makes the SDK send an authorization once. One whose response is lost may have taken effect, so a retry
// would get AuthorizationAlreadyExists, which reads as AWS rejecting it. A revoke keeps the SDK's retries: UCP keeps
// the record of a revoke AWS rejected, and the next delete finds the authorization gone.
func snapshotOnce(o *redshift.Options) {
	o.RetryMaxAttempts = 1
}

// SnapshotAuthorization serves AWS::Redshift::SnapshotAuthorization: an account's access to restore a manual snapshot
// of a provisioned cluster, given with AuthorizeSnapshotAccess. Its identifier is SnapshotArn and
// AccountWithRestoreAccess joined with "|", which the template gives. AWS has no call that changes an authorization,
// so every property is create-only. The handler reads it as the account in the snapshot's AccountsWithRestoreAccess.
type SnapshotAuthorization struct {
	api SnapshotAPI
}

// NewSnapshotAuthorization returns the handler for Redshift snapshot authorizations.
func NewSnapshotAuthorization(api SnapshotAPI) *SnapshotAuthorization {
	return &SnapshotAuthorization{api: api}
}

// TypeName returns AWS::Redshift::SnapshotAuthorization.
func (h *SnapshotAuthorization) TypeName() string {
	return snapshotAuthType
}

// Options returns how UCP uses the handler.
func (h *SnapshotAuthorization) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		ReadyTimeout:     snapshotReadyTimeout,
		CreateVisibility: snapshotCreateVisibility,
	}
}

// invalidSnapshotAuth is the failure of a template value the handler can't send. It names the property and what it
// must be, never the value.
func invalidSnapshotAuth(name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, snapshotAuthType, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// snapshotChecks are the rules of the template's values, so UCP rejects one AWS wouldn't take, such as "", before any
// AWS call.
var snapshotChecks = []struct {
	name  string
	want  string
	valid func(string) bool
}{
	{"SnapshotArn", "the ARN of a cluster snapshot, in lowercase", func(s string) bool {
		return len(s) <= snapshotMaxArn && snapshotArn.MatchString(s)
	}},
	{"AccountWithRestoreAccess", "a 12-digit AWS account ID", snapshotAccount.MatchString},
}

// Identifier checks the template's values, so UCP rejects one AWS wouldn't take before any AWS call, and returns
// SnapshotArn and AccountWithRestoreAccess joined with "|", or "" when the template leaves either out.
func (h *SnapshotAuthorization) Identifier(properties map[string]any) (string, error) {
	for _, check := range snapshotChecks {
		value, ok := properties[check.name]
		if !ok || value == nil {
			continue
		}
		s, ok := value.(string)
		switch {
		case ok && s == "":
			return "", awsapi.Empty(check.name, check.want)
		case !ok || !check.valid(s):
			return "", invalidSnapshotAuth(check.name, check.want)
		}
	}
	arn, account := awsapi.String(properties, "SnapshotArn"), awsapi.String(properties, "AccountWithRestoreAccess")
	if arn == "" || account == "" {
		return "", nil
	}
	return arn + "|" + account, nil
}

// splitSnapshotAuth returns the snapshot ARN and the account of an identifier.
func (h *SnapshotAuthorization) splitSnapshotAuth(identifier string) (string, string, error) {
	arn, account, _ := strings.Cut(identifier, "|")
	if checked, err := h.Identifier(map[string]any{"SnapshotArn": arn, "AccountWithRestoreAccess": account}); err != nil || checked != identifier {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be SnapshotArn|AccountWithRestoreAccess", identifier, snapshotAuthType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return arn, account, nil
}

// snapshot returns the snapshot with the ARN, or ErrNotFound. AWS also lists snapshots other accounts shared with this
// one, so the handler matches the owner, cluster, and snapshot of the ARN.
func (h *SnapshotAuthorization) snapshot(ctx context.Context, region string, arn string) (*types.Snapshot, error) {
	out, err := h.api.DescribeClusterSnapshots(ctx, &redshift.DescribeClusterSnapshotsInput{SnapshotArn: aws.String(arn)}, snapshotRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, snapshotNotFound)
	}
	parts := snapshotArn.FindStringSubmatch(arn)
	i := slices.IndexFunc(out.Snapshots, func(s types.Snapshot) bool {
		return aws.ToString(s.OwnerAccount) == parts[1] && aws.ToString(s.ClusterIdentifier) == parts[2] && aws.ToString(s.SnapshotIdentifier) == parts[3]
	})
	if i < 0 {
		return nil, native.ErrNotFound
	}
	return &out.Snapshots[i], nil
}

// authorizes reports whether the snapshot is authorized for the account.
func authorizes(snapshot *types.Snapshot, account string) bool {
	return slices.ContainsFunc(snapshot.AccountsWithRestoreAccess, func(a types.AccountWithRestoreAccess) bool {
		return aws.ToString(a.AccountId) == account
	})
}

// Read returns the authorization's properties, or ErrNotFound when the snapshot isn't authorized for the account.
func (h *SnapshotAuthorization) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	region := native.Region(scope)
	arn, account, err := h.splitSnapshotAuth(identifier)
	if err != nil {
		return nil, err
	}
	snapshot, err := h.snapshot(ctx, region, arn)
	if err != nil {
		return nil, err
	}
	if !authorizes(snapshot, account) {
		return nil, native.ErrNotFound
	}
	return map[string]any{"SnapshotArn": arn, "AccountWithRestoreAccess": account}, nil
}

// alreadyAuthorized is the failure of a create that finds the account already authorized. UCP reads AWS by the
// identifier before it creates an authorization, so it may be one an earlier attempt of this create made, such as
// one whose response was lost. The outcome is unknown, so UCP keeps the record and the next deploy finds it.
func alreadyAuthorized(arn string, account string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("AWS already authorizes %s to restore %s, which an earlier attempt of this deploy may have done. Deploy again to manage it.", account, arn),
		ClientError: true,
		Outcome:     native.OutcomeUnknown,
	}
}

// Create authorizes the account to restore the snapshot, once AWS has finished taking it.
func (h *SnapshotAuthorization) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier, err := h.Identifier(request.Properties)
	if err != nil {
		return "", err
	}
	if identifier == "" {
		return "", invalidSnapshotAuth("SnapshotArn and AccountWithRestoreAccess", "set")
	}
	arn, account, _ := strings.Cut(identifier, "|")
	snapshot, err := h.snapshot(ctx, request.Region(), arn)
	switch {
	case errors.Is(err, native.ErrNotFound):
		return "", invalidSnapshotAuth("SnapshotArn", "a snapshot AWS has")
	case err != nil:
		return "", awsapi.RejectedRead(err)
	case aws.ToString(snapshot.Status) == snapshotCreating:
		return "", &native.NotReady{Reason: fmt.Sprintf("the Redshift snapshot %q is %s", arn, snapshotCreating)}
	case authorizes(snapshot, account):
		return identifier, alreadyAuthorized(arn, account)
	}
	_, err = h.api.AuthorizeSnapshotAccess(ctx, &redshift.AuthorizeSnapshotAccessInput{
		SnapshotArn:              aws.String(arn),
		AccountWithRestoreAccess: aws.String(account),
	}, snapshotRegion(request.Region()), snapshotOnce)
	switch {
	case err == nil:
		return identifier, nil
	case awsapi.HasCode(err, snapshotAuthExists) && !awsapi.Retried(err):
		return identifier, alreadyAuthorized(arn, account)
	case awsapi.HasCode(err, snapshotState) && !awsapi.Retried(err):
		// AWS takes no authorization while it is still taking the snapshot. In any other state, such as failed, AWS's
		// answer stands.
		if snapshot, readErr := h.snapshot(ctx, request.Region(), arn); readErr == nil && aws.ToString(snapshot.Status) == snapshotCreating {
			return "", &native.NotReady{Reason: fmt.Sprintf("the Redshift snapshot %q is %s", arn, snapshotCreating)}
		}
	}
	err = awsapi.Rejected(err)
	var failure *native.Failure
	if errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected || !errors.As(err, &failure) && ucp_aws.IsClientFault(err) {
		return "", err
	}
	// AWS may have authorized the account when it didn't reject the call, such as when the response was lost.
	return identifier, err
}

// Update changes nothing: every property identifies the authorization, so UCP rejects a change to any of them before
// it calls the handler.
func (h *SnapshotAuthorization) Update(ctx context.Context, request native.UpdateRequest) error {
	_, err := h.Identifier(request.Desired)
	return err
}

// Delete revokes the account's access to the snapshot.
func (h *SnapshotAuthorization) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	region := native.Region(scope)
	arn, account, err := h.splitSnapshotAuth(identifier)
	if err != nil {
		return err
	}
	_, err = h.api.RevokeSnapshotAccess(ctx, &redshift.RevokeSnapshotAccessInput{
		SnapshotArn:              aws.String(arn),
		AccountWithRestoreAccess: aws.String(account),
	}, snapshotRegion(region))
	return awsapi.Rejected(awsapi.NotFound(err, snapshotNotFound, snapshotNotShared, snapshotAuthNotFound))
}

// List returns the authorizations of every manual snapshot in the region.
func (h *SnapshotAuthorization) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	region := native.Region(scope)
	out := []native.Resource{}
	pages := redshift.NewDescribeClusterSnapshotsPaginator(h.api, &redshift.DescribeClusterSnapshotsInput{SnapshotType: aws.String("manual")})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, snapshotRegion(region))
		if err != nil {
			return nil, err
		}
		for _, snapshot := range page.Snapshots {
			arn := aws.ToString(snapshot.SnapshotArn)
			if !snapshotArn.MatchString(arn) {
				continue
			}
			for _, a := range snapshot.AccountsWithRestoreAccess {
				account := aws.ToString(a.AccountId)
				out = append(out, native.Resource{
					Identifier: arn + "|" + account,
					Properties: map[string]any{"SnapshotArn": arn, "AccountWithRestoreAccess": account},
				})
			}
		}
	}
	return out, nil
}

// Progress reads the authorization. A create is done once AWS lists the account, and a delete once it no longer does.
func (h *SnapshotAuthorization) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	if _, err := h.Read(ctx, scope, identifier); err != nil {
		return native.Progress{}, err
	}
	if op == native.OperationDelete {
		return native.Progress{State: "authorized", Waiting: "revoked"}, nil
	}
	return native.Progress{Done: true, State: "authorized"}, nil
}

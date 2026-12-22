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

package rds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const tenantDatabaseType = "AWS::RDS::TenantDatabase"

var (
	_ native.Handler           = (*TenantDatabase)(nil)
	_ native.IdentifierEncoder = (*TenantDatabase)(nil)
	_ native.DeletePreparer    = (*TenantDatabase)(nil)
)

// TenantDatabase serves AWS::RDS::TenantDatabase: a tenant database (PDB) in an RDS for Oracle CDB instance that uses
// the multi-tenant configuration. Its identifier is DBInstanceIdentifier and TenantDBName joined with "|", both in
// lowercase, because neither is case-sensitive. Deleting a tenant database takes a final DB snapshot named after it
// and the time of the delete, which Radius never deletes.
type TenantDatabase struct {
	api API

	// now returns the current time, for the name of the final snapshot.
	now func() time.Time
}

// NewTenantDatabase returns the handler for RDS for Oracle tenant databases.
func NewTenantDatabase(api API) *TenantDatabase {
	return &TenantDatabase{api: api, now: time.Now}
}

// whenInstanceFree makes call, a create, update, or delete of a tenant database of instance, when the instance is
// free. RDS changes one tenant database of an instance at a time, and backs the instance up after each change, so it
// rejects such a call with InvalidDBInstanceState until then. A busy instance returns NotReady, and AWS changes
// nothing, so UCP waits and sends the same call again (see native.NotReady). So does that error from AWS (see
// busyAfter). An instance that won't be available without someone acting, such as a stopped one, gets call's error. A
// failed read before the call sends nothing, so AWS applied none of the change.
func (h *TenantDatabase) whenInstanceFree(ctx context.Context, region string, instance string, call func() error) error {
	status, err := h.instanceStatus(ctx, region, instance)
	if err != nil {
		return unsent(awsapi.NotFound(err, "DBInstanceNotFound"))
	}
	if instanceBusyStates.Busy(status) {
		return instanceNotReady(instance, status)
	}
	return h.busyAfter(ctx, region, instance, call())
}

// busyAfter returns NotReady when err is RDS rejecting a call for a tenant database of instance with
// InvalidDBInstanceState, the SDK sent the call once, and new reads show the instance busy, or a tenant database of it,
// this one or another, busy while the instance is available. After a retry, the change that made the instance busy may
// be an earlier attempt of this call, so its error stays (see awsapi.Retried). Otherwise, including when a read fails
// or nothing reads as busy, it returns err, because RDS may reject the call for a state that won't pass on its own.
func (h *TenantDatabase) busyAfter(ctx context.Context, region string, instance string, err error) error {
	if !awsapi.HasCode(err, "InvalidDBInstanceState") || awsapi.Retried(err) {
		return err
	}
	status, readErr := h.instanceStatus(ctx, region, instance)
	switch {
	case readErr != nil:
		return err
	case instanceBusyStates.Busy(status):
		return instanceNotReady(instance, status)
	case !slices.Contains(instanceBusyStates.Available, strings.ToLower(status)):
		return err
	}
	if notReady, readErr := h.busyTenant(ctx, region, instance); readErr == nil && notReady != nil {
		return notReady
	}
	return err
}

// busyTenant returns NotReady when a tenant database of instance is busy (see tenantBusyStates), or nil.
func (h *TenantDatabase) busyTenant(ctx context.Context, region string, instance string) (*native.NotReady, error) {
	input := &rds.DescribeTenantDatabasesInput{DBInstanceIdentifier: aws.String(instance)}
	for {
		page, err := h.api.DescribeTenantDatabases(ctx, input, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, t := range page.TenantDatabases {
			if status := aws.ToString(t.Status); tenantBusyStates.Busy(status) {
				return &native.NotReady{Reason: fmt.Sprintf("the tenant database %q of the DB instance %q is %s, and RDS changes one tenant database of an instance at a time", aws.ToString(t.TenantDBName), instance, status)}, nil
			}
		}
		if input.Marker = page.Marker; input.Marker == nil {
			return nil, nil
		}
	}
}

// instanceStatus returns the status of the DB instance with the identifier, or "" when RDS reports none.
func (h *TenantDatabase) instanceStatus(ctx context.Context, region string, instance string) (string, error) {
	out, err := h.api.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(instance)}, inRegion(region))
	if err != nil || len(out.DBInstances) == 0 {
		return "", err
	}
	return aws.ToString(out.DBInstances[0].DBInstanceStatus), nil
}

// instanceNotReady returns that RDS can't change a tenant database of instance yet, because the instance is status.
func instanceNotReady(instance string, status string) error {
	return &native.NotReady{Reason: fmt.Sprintf("the DB instance %q is %s, and RDS changes its tenant databases only while it is available", instance, status)}
}

// unsent returns err, from a read before any change, as a failure AWS applied none of, because no change was sent. It
// is a client or throttled failure when awsapi.RejectedRead makes it one, and ErrNotFound stays as it is.
func unsent(err error) error {
	if errors.Is(err, native.ErrNotFound) {
		return err
	}
	failure := &native.Failure{}
	errors.As(awsapi.RejectedRead(err), &failure)
	out := &native.Failure{Message: err.Error(), ClientError: failure.ClientError, Throttled: failure.Throttled, Outcome: native.OutcomeRejected}
	if failure.Outcome == native.OutcomeRejected && failure.Message != "" {
		out.Message = failure.Message
	}
	return out
}

// TypeName returns AWS::RDS::TenantDatabase.
func (h *TenantDatabase) TypeName() string {
	return tenantDatabaseType
}

// Options returns how UCP uses the handler. A create, update, or delete while the instance is busy waits up to
// readyTimeout.
func (h *TenantDatabase) Options() native.Options {
	return native.Options{
		List:         native.ListRegion,
		Recovery:     native.RecoverByIdentifier,
		Equivalent:   awsapi.CaseInsensitive("DBInstanceIdentifier", "TenantDBName"),
		ReadyTimeout: readyTimeout,
	}
}

// Identifier returns DBInstanceIdentifier and TenantDBName in lowercase, joined with "|".
func (h *TenantDatabase) Identifier(properties map[string]any) (string, error) {
	instance, name := awsapi.String(properties, "DBInstanceIdentifier"), awsapi.String(properties, "TenantDBName")
	if instance == "" || name == "" {
		return "", nil
	}
	return tenantIdentifier(instance, name), nil
}

func tenantIdentifier(instance string, name string) string {
	return strings.ToLower(instance) + "|" + strings.ToLower(name)
}

// splitTenant returns the instance and the tenant database name of an identifier.
func splitTenant(identifier string) (string, string, error) {
	instance, name, ok := strings.Cut(identifier, "|")
	if !ok || instance == "" || name == "" {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("The AWS identifier %q of a tenant database must be the DB instance identifier and the tenant database name, joined with |.", identifier),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return instance, name, nil
}

// describe returns the tenant database with the identifier, or ErrNotFound.
func (h *TenantDatabase) describe(ctx context.Context, region string, identifier string) (*types.TenantDatabase, error) {
	instance, name, err := splitTenant(identifier)
	if err != nil {
		return nil, err
	}
	out, err := h.api.DescribeTenantDatabases(ctx, &rds.DescribeTenantDatabasesInput{
		DBInstanceIdentifier: aws.String(instance),
		TenantDBName:         aws.String(name),
	}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, "DBInstanceNotFound", "TenantDatabaseNotFound")
	}
	for i := range out.TenantDatabases {
		if strings.EqualFold(aws.ToString(out.TenantDatabases[i].TenantDBName), name) {
			return &out.TenantDatabases[i], nil
		}
	}
	return nil, native.ErrNotFound
}

// Read returns the tenant database's properties.
func (h *TenantDatabase) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	region := native.Region(scope)
	tenant, err := h.describe(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return tenantProperties(tenant), nil
}

func tenantProperties(t *types.TenantDatabase) map[string]any {
	p := map[string]any{"ManageMasterUserPassword": t.MasterUserSecret != nil}
	setString(p, "DBInstanceIdentifier", t.DBInstanceIdentifier)
	setString(p, "TenantDBName", t.TenantDBName)
	setString(p, "MasterUsername", t.MasterUsername)
	setString(p, "CharacterSetName", t.CharacterSetName)
	setString(p, "NcharCharacterSetName", t.NcharCharacterSetName)
	setString(p, "TenantDatabaseARN", t.TenantDatabaseARN)
	setString(p, "TenantDatabaseResourceId", t.TenantDatabaseResourceId)
	setString(p, "DbiResourceId", t.DbiResourceId)
	if t.MasterUserSecret != nil {
		secret := map[string]any{}
		setString(secret, "SecretArn", t.MasterUserSecret.SecretArn)
		setString(secret, "SecretStatus", t.MasterUserSecret.SecretStatus)
		setString(secret, "KmsKeyId", t.MasterUserSecret.KmsKeyId)
		p["MasterUserSecret"] = secret
	}
	// RDS leaves TagList out of a tenant database with no tags, so Read returns an empty list, which a template that
	// sets Tags to one matches.
	p["Tags"] = []any{}
	if tags := awsapi.TagListOf(t.TagList); tags != nil {
		p["Tags"] = tags
	}
	return p
}

// setString sets p[name] to v, unless v is nil or empty.
func setString(p map[string]any, name string, v *string) {
	if aws.ToString(v) != "" {
		p[name] = *v
	}
}

// createFields are the properties CreateTenantDatabase takes. Tags are sent as the SDK's tags.
var createFields = []string{
	"DBInstanceIdentifier", "TenantDBName", "MasterUsername", "MasterUserPassword", "ManageMasterUserPassword",
	"MasterUserSecretKmsKeyId", "CharacterSetName", "NcharCharacterSetName",
}

// Create creates the tenant database.
func (h *TenantDatabase) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	identifier, _ := h.Identifier(request.Properties)
	input := &rds.CreateTenantDatabaseInput{}
	if err := awsapi.Decode(only(request.Properties, createFields), input); err != nil {
		return "", err
	}
	if tags := awsapi.Tags(request.Properties); len(tags) > 0 {
		input.Tags = awsapi.SDKTags[types.Tag](tags)
	}
	err := h.whenInstanceFree(ctx, request.Region(), aws.ToString(input.DBInstanceIdentifier), func() error {
		_, err := h.api.CreateTenantDatabase(ctx, input, inRegion(request.Region()), retryThrottlesOnly)
		return err
	})
	if err != nil {
		return "", awsapi.Rejected(err)
	}
	return identifier, nil
}

// only returns the properties named in names.
func only(properties map[string]any, names []string) map[string]any {
	out := map[string]any{}
	for _, name := range names {
		if v, ok := properties[name]; ok {
			out[name] = v
		}
	}
	return out
}

// Update sets the master user password, or whether RDS manages it, with ModifyTenantDatabase, then removes and adds
// tags. Removing ManageMasterUserPassword turns RDS's management off, AWS's default, which takes MasterUserPassword in
// the same call. A removed password or key stays as AWS has it, because AWS can't clear either. A failed read before
// the calls changed nothing. ModifyTenantDatabase waits while the instance is busy (see whenInstanceFree). Tags don't
// wait for the instance, unless RDS rejects the first call for it (see busyAfter).
func (h *TenantDatabase) Update(ctx context.Context, request native.UpdateRequest) error {
	tenant, err := h.describe(ctx, request.Region(), request.Identifier)
	if err != nil {
		return unsent(err)
	}
	opt := inRegion(request.Region())
	changed := awsapi.Changed(request)
	calls := []func() error{}
	input, err := modifyInput(request, changed, tenant.MasterUserSecret)
	if err != nil {
		return err
	}
	if input != nil {
		input.DBInstanceIdentifier, input.TenantDBName = tenant.DBInstanceIdentifier, tenant.TenantDBName
		// UCP never stores the password or the key, so its worker would send the call without them, and a call that
		// sends one doesn't wait.
		writeOnly := input.MasterUserPassword != nil || input.MasterUserSecretKmsKeyId != nil
		calls = append(calls, func() error {
			err := h.whenInstanceFree(ctx, request.Region(), aws.ToString(tenant.DBInstanceIdentifier), func() error {
				_, err := h.api.ModifyTenantDatabase(ctx, input, opt, retryThrottlesOnly)
				return err
			})
			if writeOnly {
				return cloudresource.MarkWriteOnly(err)
			}
			return err
		})
	}
	if slices.Contains(changed, "Tags") {
		set, remove := awsapi.TagChanges(awsapi.Tags(request.Current), awsapi.Tags(request.Desired))
		arn := tenant.TenantDatabaseARN
		// Removing first keeps the tag set within RDS's 50 tags when the template replaces some.
		if len(remove) > 0 {
			calls = append(calls, func() error {
				_, err := h.api.RemoveTagsFromResource(ctx, &rds.RemoveTagsFromResourceInput{ResourceName: arn, TagKeys: remove}, opt)
				return err
			})
		}
		if len(set) > 0 {
			calls = append(calls, func() error {
				_, err := h.api.AddTagsToResource(ctx, &rds.AddTagsToResourceInput{ResourceName: arn, Tags: awsapi.SDKTags[types.Tag](set)}, opt)
				return err
			})
		}
	}
	if input == nil && len(calls) > 0 {
		// RDS's tag calls list InvalidDBInstanceState too. Only the first call can wait: after it, AWS has changed
		// something.
		first := calls[0]
		calls[0] = func() error {
			return h.busyAfter(ctx, request.Region(), aws.ToString(tenant.DBInstanceIdentifier), first())
		}
	}
	return awsapi.Rejected(awsapi.Calls(calls...))
}

// modifyInput returns the ModifyTenantDatabase input for the changed properties, or nil when none needs the call.
// secret is the secret RDS manages for the password, or nil when it doesn't manage it.
func modifyInput(request native.UpdateRequest, changed []string, secret *types.MasterUserSecret) (*rds.ModifyTenantDatabaseInput, error) {
	input := &rds.ModifyTenantDatabaseInput{}
	send := false
	manage, manageSet := request.Desired["ManageMasterUserPassword"].(bool)
	if slices.Contains(changed, "ManageMasterUserPassword") {
		input.ManageMasterUserPassword = aws.Bool(manageSet && manage)
		send = true
	}
	if password, ok := request.Desired["MasterUserPassword"].(string); ok && (slices.Contains(changed, "MasterUserPassword") || (input.ManageMasterUserPassword != nil && !*input.ManageMasterUserPassword)) {
		input.MasterUserPassword = aws.String(password)
		send = true
	}
	key, ok := request.Desired["MasterUserSecretKmsKeyId"].(string)
	switch {
	case !ok, input.ManageMasterUserPassword != nil && !*input.ManageMasterUserPassword:
		// A call that turns off RDS's management of the password deletes the secret, so the key doesn't apply.
	case aws.ToBool(input.ManageMasterUserPassword) && secret == nil:
		// The key applies only to the call that turns on RDS's management of the password.
		input.MasterUserSecretKmsKeyId = aws.String(key)
		send = true
	case slices.Contains(changed, "MasterUserSecretKmsKeyId") && secret != nil:
		// AWS can't change the key once RDS manages the password. UCP also sends a key it has no fingerprint of,
		// such as after an update whose response was lost, so the key AWS reports decides.
		if err := sameSecretKey(key, aws.ToString(secret.KmsKeyId)); err != nil {
			return nil, err
		}
	case slices.Contains(changed, "MasterUserSecretKmsKeyId"):
		// RDS doesn't manage the password and the call doesn't turn it on, so AWS rejects the key with its error.
		input.MasterUserSecretKmsKeyId = aws.String(key)
		send = true
	}
	if !send {
		return nil, nil
	}
	return input, nil
}

// sameSecretKey returns nil when key, the template's MasterUserSecretKmsKeyId, names current, the key of the secret RDS
// manages, by its ID or ARN, and a rejected failure otherwise. An alias can't be told from another key without asking
// KMS, so it fails too, and the message names the key to set instead.
func sameSecretKey(key string, current string) error {
	if key == current || strings.HasSuffix(current, ":key/"+key) || strings.HasSuffix(key, ":key/"+current) {
		return nil
	}
	return &native.Failure{
		Message: fmt.Sprintf("RDS already manages the master user password with the KMS key %q, and AWS can't change it. "+
			"Set MasterUserSecretKmsKeyId to that key's ID or ARN, or turn off ManageMasterUserPassword first.", current),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// Delete deletes the tenant database with a final snapshot named by DeleteToken. UCP calls DeleteWithToken instead,
// with the name it saved on the record.
func (h *TenantDatabase) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	token, err := h.DeleteToken(ctx, scope, identifier)
	if err != nil {
		return err
	}
	return h.DeleteWithToken(ctx, scope, identifier, token)
}

// nonSnapshotCharacters are the characters a DB snapshot identifier can't have.
var nonSnapshotCharacters = regexp.MustCompile(`[^a-z0-9]+`)

// DeleteToken returns the name of the final snapshot: the instance, the tenant database name, "-final-", the UTC time,
// and a hash of the identifier, such as app-cdb-pdb1-final-20261104-212751-1a2b3c4d. A tenant database name can have
// characters a snapshot identifier can't, such as _, so each run of them becomes one hyphen, and the hash keeps the
// names of two tenant databases deleted in the same second apart, such as pdb_1 and pdb-1. The name starts with the
// instance's identifier, which starts with a letter, and fits a snapshot identifier's 255 characters, because an
// instance identifier has at most 63 and a tenant database name at most 8.
func (h *TenantDatabase) DeleteToken(ctx context.Context, scope cloudresource.Scope, identifier string) (string, error) {
	instance, name, err := splitTenant(identifier)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(strings.ToLower(identifier)))
	parts := []string{}
	for _, part := range []string{instance, name, "final", h.now().UTC().Format("20060102-150405"), hex.EncodeToString(sum[:4])} {
		if part = strings.Trim(nonSnapshotCharacters.ReplaceAllString(strings.ToLower(part), "-"), "-"); part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "-"), nil
}

// DeleteWithToken deletes the tenant database with a final snapshot named token. A tenant database AWS is already
// deleting had a delete reach AWS before, so the delete succeeds. If AWS can't take the snapshot, it rejects the
// delete, and the tenant database stays.
func (h *TenantDatabase) DeleteWithToken(ctx context.Context, scope cloudresource.Scope, identifier string, token string) error {
	region := native.Region(scope)
	tenant, err := h.describe(ctx, region, identifier)
	if err != nil {
		return err
	}
	if deleting(tenant) {
		return nil
	}
	err = h.whenInstanceFree(ctx, region, aws.ToString(tenant.DBInstanceIdentifier), func() error {
		_, err := h.api.DeleteTenantDatabase(ctx, &rds.DeleteTenantDatabaseInput{
			DBInstanceIdentifier:      tenant.DBInstanceIdentifier,
			TenantDBName:              tenant.TenantDBName,
			FinalDBSnapshotIdentifier: aws.String(token),
		}, inRegion(region), retryThrottlesOnly)
		if !awsapi.HasCode(err, "InvalidDBInstanceState") {
			return err
		}
		// A delete may have started since the read, such as a retry of this one.
		current, describeErr := h.describe(ctx, region, identifier)
		switch {
		case describeErr != nil && awsapi.Retried(err) && !errors.Is(describeErr, native.ErrNotFound):
			return awsapi.Unconfirmed("delete", err, describeErr)
		case describeErr != nil:
			return awsapi.RejectedRead(describeErr)
		case deleting(current):
			return nil
		}
		return err
	})
	return awsapi.Rejected(awsapi.NotFound(err, "DBInstanceNotFound", "TenantDatabaseNotFound"))
}

func deleting(t *types.TenantDatabase) bool {
	return strings.EqualFold(aws.ToString(t.Status), "deleting")
}

// List returns every tenant database in the region.
func (h *TenantDatabase) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	region := native.Region(scope)
	out := []native.Resource{}
	var marker *string
	for {
		page, err := h.api.DescribeTenantDatabases(ctx, &rds.DescribeTenantDatabasesInput{Marker: marker}, inRegion(region))
		if err != nil {
			return nil, err
		}
		for i := range page.TenantDatabases {
			t := &page.TenantDatabases[i]
			identifier := tenantIdentifier(aws.ToString(t.DBInstanceIdentifier), aws.ToString(t.TenantDBName))
			out = append(out, native.Resource{Identifier: identifier, Properties: tenantProperties(t)})
		}
		if marker = page.Marker; marker == nil {
			return out, nil
		}
	}
}

// Progress reads the tenant database's status. A create or update waits until it is available, has no pending
// changes, such as a new master user password, and has no secret RDS is still making, and a delete until it is gone.
// RDS changes one tenant database of an instance at a time, and backs the instance up after a change, so each then
// also waits until the instance is free for the next change (see instanceBusyStates).
func (h *TenantDatabase) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	region := native.Region(scope)
	tenant, err := h.describe(ctx, region, identifier)
	if op == native.OperationDelete && errors.Is(err, native.ErrNotFound) {
		return h.instanceProgress(ctx, region, identifier, err)
	}
	if err != nil {
		return native.Progress{}, err
	}
	status := aws.ToString(tenant.Status)
	if op == native.OperationDelete {
		return native.Progress{State: status, Waiting: "deleted"}, nil
	}
	if !strings.EqualFold(status, "available") || pending(tenant) {
		return native.Progress{State: status, Waiting: "available"}, nil
	}
	progress, err := h.instanceProgress(ctx, region, identifier, nil)
	if err != nil || !progress.Done {
		return progress, err
	}
	if secret := tenant.MasterUserSecret; secret != nil && strings.EqualFold(aws.ToString(secret.SecretStatus), secretImpaired) {
		return native.Progress{Done: true, State: "secret " + secretImpaired, Failure: impairedSecret(aws.ToString(tenant.TenantDBName), aws.ToString(secret.SecretArn))}, nil
	}
	return progress, nil
}

// secretImpaired is the status of a secret RDS manages whose credentials work but that RDS can't rotate, such as when
// it lost access to the secret or its KMS key. It doesn't change until someone repairs it.
const secretImpaired = "impaired"

// impairedSecret returns the failure of an operation AWS fully applied on a tenant database whose secret is impaired.
// It is applied, so the record keeps the template's values and the next deploy doesn't send them again, and it is a
// failure, so the user sees what to repair.
func impairedSecret(name string, secretArn string) *native.Failure {
	return &native.Failure{
		Message: fmt.Sprintf("AWS applied the change, but RDS reports the secret %q of the master user password of the tenant database %q as impaired: "+
			"the credentials work, but RDS can't rotate them, usually because it can no longer access the secret or its KMS key. "+
			"Restore RDS's access to them, or set ManageMasterUserPassword to false and deploy, then to true and deploy again.", secretArn, name),
		ClientError: true,
		Outcome:     native.OutcomeApplied,
	}
}

// instanceProgress returns the progress of an operation whose tenant database is done, which done is returned as:
// nil, or ErrNotFound for a delete. It waits while the tenant database's instance is busy, and returns done once the
// instance is free or gone.
func (h *TenantDatabase) instanceProgress(ctx context.Context, region string, identifier string, done error) (native.Progress, error) {
	instance, _, err := splitTenant(identifier)
	if err != nil {
		return native.Progress{}, err
	}
	status, err := h.instanceStatus(ctx, region, instance)
	if err != nil && !awsapi.HasCode(err, "DBInstanceNotFound") {
		return native.Progress{}, err
	}
	if err == nil && instanceBusyStates.Busy(status) {
		return native.Progress{State: "instance " + status, Waiting: "instance available"}, nil
	}
	if done != nil {
		return native.Progress{}, done
	}
	return native.Progress{Done: true, State: "available"}, nil
}

// instanceBusyStates are the statuses of a DB instance that aren't waited for. RDS documents storage-optimization and
// storage-initialization as available for changes, and storage optimization can last more than 24 hours. The settled
// ones won't become available without someone acting, or end with the instance gone, so waiting for them can't help.
// Any other status is busy, such as creating-tenant-database or deleting-tenant-database during a tenant database
// change and backing-up after it (see Test_Replay_BusyTenantDatabase), so a status RDS adds later is waited for rather
// than ignored.
var instanceBusyStates = awsapi.BusyStates{
	Available: []string{"available", "storage-optimization", "storage-initialization"},
	Settled:   []string{"deleting", "delete-precheck", "failed", "restore-error", "stopped", "storage-full", "inaccessible-", "incompatible-", "insufficient-"},
}

// tenantBusyStates are the statuses of a tenant database that aren't waited for. RDS doesn't list them; the guide shows
// creating, modifying, and deleting while a change runs, which are busy, as is any status but the settled ones, such as
// failed, which won't pass without someone acting.
var tenantBusyStates = awsapi.BusyStates{
	Available: []string{"available"},
	Settled:   []string{"failed", "restore-error", "storage-full", "inaccessible-", "incompatible-"},
}

// pending reports whether RDS hasn't applied a change to the tenant database yet: a new password or name it lists as
// pending, or a secret for the password it is still making or rotating. Turning on Secrets Manager management lists
// nothing as pending until RDS starts resetting the credentials, but the secret is creating until it is done. Only
// those secret statuses pass on their own: an impaired secret stays impaired until someone repairs it (see
// impairedSecret), and a status RDS adds later isn't waited for, so it can't hold an operation until its timeout.
func pending(t *types.TenantDatabase) bool {
	if p := t.PendingModifiedValues; p != nil && (p.MasterUserPassword != nil || p.TenantDBName != nil) {
		return true
	}
	return t.MasterUserSecret != nil && slices.Contains(transientSecretStates, strings.ToLower(aws.ToString(t.MasterUserSecret.SecretStatus)))
}

// transientSecretStates are the statuses of a secret RDS manages that pass on their own, from the MasterUserSecret data
// type's documentation.
var transientSecretStates = []string{"creating", "rotating"}

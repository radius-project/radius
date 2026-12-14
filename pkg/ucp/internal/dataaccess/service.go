// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/queue"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
)

// Options are trusted dependencies, not caller-supplied request configuration.
// Identity must be backed by verified authentication before any production wiring.
type Options struct {
	Database database.Client
	Reader   execution.Reader
	// Inventory is the actual UCP-owned execution store. All operation-bound
	// create-only writes use its prepare/confirm/definitive-conflict protocol.
	Inventory *executionstore.Store
	Identity  execution.ComponentIdentity
	Catalog   *authorization.Catalog
	Location  string
	Now       func() time.Time
	// Queues are trusted startup routes indexed by assigned component.
	Queues map[string]queue.Client
}

// Service is the always-checking provider-state mutation authority.
// Each call admits the current holder using the real execution verifier. An
// admitted call may finish; authority is checked again on the next call.
// It exposes no generic reads, approval writes or authorization-mode bypass.
// Queue publication is scoped to the holder and configured component route.
// Ancestor authority is checked by the
// shared execution verifier, not by a separate data-access policy.
type Service struct {
	database  database.Client
	inventory *executionstore.Store
	verifier  *execution.AssignedCallerVerifier
	catalog   *authorization.Catalog
	location  string
	now       func() time.Time
	queues    map[string]queue.Client
}

// NewService rejects missing dependencies and non-segment locations.
func NewService(options Options) (*Service, error) {
	if options.Database == nil || options.Catalog == nil || options.Inventory == nil {
		return nil, errors.New("data access requires a database, execution inventory and authorization catalog")
	}
	if options.Location == "" || strings.TrimSpace(options.Location) != options.Location ||
		strings.ContainsAny(options.Location, "/\\?#%") || options.Location == "." || options.Location == ".." {
		return nil, errors.New("data access requires a location path segment")
	}
	verifier, err := execution.NewAssignedCallerVerifier(options.Reader, options.Identity, options.Now)
	if err != nil {
		return nil, fmt.Errorf("create data access verifier: %w", err)
	}
	queues := make(map[string]queue.Client, len(options.Queues))
	for component, client := range options.Queues {
		if !execution.ValidComponentName(component) || client == nil {
			return nil, errors.New("data access queue routes require canonical components and clients")
		}
		queues[component] = client
	}
	return &Service{
		database: options.Database, inventory: options.Inventory, verifier: verifier, catalog: options.Catalog,
		location: options.Location, now: options.Now, queues: queues,
	}, nil
}

// SaveResource persists output for the exact operation resource using the
// target's normal concurrency options. Output is not the approved input body.
// Create-only saves prepare inventory first, then confirm successful creation
// or abort only a definitive conflict. Other errors leave pending inventory.
// Confirmation failure reports the saved resource and preserves the cause;
// this method never retries or rolls back Save.
// Exactly one condition is required: CreateOnly or a nonempty ETag for a
// genuine existing-target update. Unconditional upserts are not supported.
func (s *Service) SaveResource(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork, obj *database.Object, options ...database.SaveOptions) error {
	read, err := s.verifier.VerifyAssignedCaller(ctx, envelope, attempt, work)
	if err != nil {
		return err
	}
	if obj == nil {
		return &database.ErrInvalid{Message: "resource object is required"}
	}
	if err := CheckMutation(s.catalog, read.Operation.Approval, obj.ID, SaveResource); err != nil {
		return err
	}
	config := database.NewSaveConfig(options...)
	if config.CreateOnly == (config.ETag != "") {
		return &database.ErrInvalid{Message: "data access save requires exactly one of create-only or a nonempty ETag"}
	}
	createOnly := config.CreateOnly
	component, target := read.Operation.Approval.AssignedComponent, read.Operation.Approval.ResourceID
	var preparation string
	var scope execution.OutputScope
	if createOnly {
		if scope, err = s.ownedOutputScope(ctx, read.Record.Approval, obj.Data); err != nil {
			return err
		}
		if preparation, err = s.inventory.PrepareCreate(ctx, envelope, component, attempt, target); err != nil {
			return fmt.Errorf("prepare create inventory before resource save: %w", err)
		}
	}
	if err := s.database.Save(ctx, obj, options...); err != nil {
		if createOnly {
			if !errors.Is(err, &database.ErrConcurrency{}) {
				return fmt.Errorf("resource create outcome unknown; inventory remains pending (no abort or resource retry): %w", err)
			}
			if abortErr := s.inventory.AbortCreate(ctx, envelope, component, attempt, target, preparation, err); abortErr != nil {
				return fmt.Errorf("resource create conflicted; inventory abort failed: %w", errors.Join(err, abortErr))
			}
		}
		return err
	}
	if createOnly {
		_, err := s.inventory.RecordOwnedOutput(ctx, envelope, component, attempt, target, preparation, scope)
		if err != nil {
			return fmt.Errorf("resource saved but owned-output inventory failed (no rollback or resource retry): %w", err)
		}
	}
	return nil
}

// DeleteResource deletes only the exact persisted operation resource incarnation.
// Exactly one conditional delete is issued with the caller's nonempty ETag,
// which the caller read before deciding to delete. The backend outcome is
// returned unchanged: ErrConcurrency means nothing was deleted. This method
// never refetches the ETag or retries.
func (s *Service) DeleteResource(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork, target string, options ...database.DeleteOptions) error {
	_, err := s.admit(ctx, envelope, attempt, work, target, DeleteResource)
	if err != nil {
		return err
	}
	if database.NewDeleteConfig(options...).ETag == "" {
		return &database.ErrInvalid{Message: "data access delete requires the nonempty ETag of the resource read before deleting"}
	}
	return s.database.Delete(ctx, target, options...)
}

// UpdateProvisioningState changes only the worker's top-level provisioningState
// projection, preserving provider-specific fields and the target's ETag.
func (s *Service) UpdateProvisioningState(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork, target string, state v1.ProvisioningState) error {
	_, err := s.UpdateProvisioningStateIf(ctx, envelope, attempt, work, target, "", state)
	return err
}

// UpdateProvisioningStateIf is UpdateProvisioningState conditioned on etag,
// the caller's last read, when it is nonempty. A changed resource fails with
// ErrConcurrency and is not written. It returns the resource's new ETag.
func (s *Service) UpdateProvisioningStateIf(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork, target, etag string, state v1.ProvisioningState) (string, error) {
	read, err := s.admit(ctx, envelope, attempt, work, target, SetProvisioningState)
	if err != nil {
		return "", err
	}
	if err := validateState(state); err != nil {
		return "", err
	}
	obj, err := s.database.Get(ctx, target)
	if err != nil {
		return "", err
	}
	if obj == nil || obj.ETag == "" || !execution.SameID(obj.ID, read.Operation.Approval.ResourceID) {
		return "", &database.ErrInvalid{Message: "resource store returned invalid metadata"}
	}
	if etag != "" && obj.ETag != etag {
		return "", &database.ErrConcurrency{}
	}
	if err := s.patch(ctx, obj, map[string]any{"provisioningState": state}); err != nil {
		return "", err
	}
	return obj.ETag, nil
}

// UpdateCleanupInventory replaces only properties.status.outputResources and
// properties.status.pendingRecipeDeployments on the held delete's exact target,
// preserving every other field. etag must match the stored resource, so a
// concurrent change is a conflict rather than an overwrite. Returns the new ETag.
func (s *Service) UpdateCleanupInventory(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork, target, etag string, outputs []rpv1.OutputResource, pending []string) (string, error) {
	read, err := s.admit(ctx, envelope, attempt, work, target, UpdateCleanupInventory)
	if err != nil {
		return "", err
	}
	if etag == "" {
		return "", &database.ErrInvalid{Message: "cleanup inventory update requires the ETag of the resource read before updating"}
	}
	if slices.Contains(pending, "") {
		return "", &database.ErrInvalid{Message: "pending recipe deployments must be nonempty"}
	}
	obj, err := s.database.Get(ctx, target)
	if err != nil {
		return "", err
	}
	if obj == nil || obj.ETag == "" || !execution.SameID(obj.ID, read.Operation.Approval.ResourceID) {
		return "", &database.ErrInvalid{Message: "resource store returned invalid metadata"}
	}
	if obj.ETag != etag {
		return "", &database.ErrConcurrency{}
	}
	var document map[string]json.RawMessage
	if err := reencode(obj.Data, &document); err != nil {
		return "", fmt.Errorf("decode stored object: %w", err)
	}
	var properties, status map[string]json.RawMessage
	if err := json.Unmarshal(document["properties"], &properties); err != nil || properties == nil {
		return "", &database.ErrInvalid{Message: "stored resource properties must be a JSON object"}
	}
	if raw, ok := properties["status"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &status); err != nil || status == nil {
			return "", &database.ErrInvalid{Message: "stored resource status must be a JSON object"}
		}
	}
	if status == nil {
		status = map[string]json.RawMessage{}
	}
	// Mirror ResourceStatus's omitempty fields, so an emptied inventory is removed.
	if err := setOrDelete(status, "outputResources", outputs, len(outputs)); err != nil {
		return "", err
	}
	if err := setOrDelete(status, "pendingRecipeDeployments", pending, len(pending)); err != nil {
		return "", err
	}
	if properties["status"], err = json.Marshal(status); err != nil {
		return "", fmt.Errorf("encode status update: %w", err)
	}
	if document["properties"], err = json.Marshal(properties); err != nil {
		return "", fmt.Errorf("encode properties update: %w", err)
	}
	obj.Data = document
	if err := s.database.Save(ctx, obj, database.WithETag(etag)); err != nil {
		return "", err
	}
	return obj.ETag, nil
}

// setOrDelete encodes value into fields[field], or removes the field when it has no elements.
func setOrDelete(fields map[string]json.RawMessage, field string, value any, length int) error {
	if length == 0 {
		delete(fields, field)
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode %s update: %w", field, err)
	}
	fields[field] = encoded
	return nil
}

// StatusUpdate exposes lifecycle fields only. Status IDs, links, location,
// request identity, start time and timestamps are never supplied by the caller.
type StatusUpdate struct {
	State      v1.ProvisioningState
	Error      *v1.ErrorDetails
	Properties map[string]any
}

// CreateStatus creates the current operation's server-derived Accepted status.
// It requires a real holder and never overwrites an existing status, enqueues
// work, retries a save or deletes status after an ambiguous backend failure.
func (s *Service) CreateStatus(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork) error {
	op, statusID, err := s.admitStatus(ctx, envelope, attempt, work)
	if err != nil {
		return err
	}
	// Record the resource version the frontend just wrote so queue-wait
	// recovery never fails a newer operation's resource.
	resource, err := s.database.Get(ctx, op.Approval.ResourceID)
	if err != nil && !errors.Is(err, &database.ErrNotFound{}) {
		return fmt.Errorf("read operation resource version: %w", err)
	}
	resourceETag := ""
	if err == nil && resource != nil {
		resourceETag = resource.ETag
	}
	now := s.now().UTC()
	status := &boundStatus{Status: statusmanager.Status{
		AsyncOperationStatus: v1.AsyncOperationStatus{
			ID: statusID, Name: op.AsyncOperationID, Status: v1.ProvisioningStateAccepted, StartTime: now,
		},
		LinkedResourceID: op.Approval.ResourceID, Location: s.location, LastUpdatedTime: now,
		RetryAfter: v1.DefaultRetryAfterDuration,
	}, ResourceETag: resourceETag}
	if err := s.database.Save(ctx, &database.Object{Metadata: database.Metadata{ID: statusID}, Data: status}, database.WithCreateOnly()); err != nil {
		return fmt.Errorf("create async status failed; outcome may be unknown (no retry or cleanup): %w", err)
	}
	return nil
}

// admit verifies that the caller holds the operation and that its approval
// permits mutation of target.
func (s *Service) admit(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork, target string, mutation Mutation) (*execution.OperationRead, error) {
	read, err := s.verifier.VerifyAssignedCaller(ctx, envelope, attempt, work)
	if err != nil {
		return nil, err
	}
	return read, CheckMutation(s.catalog, read.Operation.Approval, target, mutation)
}

// admitStatus admits a lifecycle update of the held operation and returns the
// operation and its server-derived status ID.
func (s *Service) admitStatus(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork) (*execution.Operation, string, error) {
	read, err := s.verifier.VerifyAssignedCaller(ctx, envelope, attempt, work)
	if err != nil {
		return nil, "", err
	}
	op := read.Operation
	if err := CheckMutation(s.catalog, op.Approval, op.Approval.ResourceID, SetProvisioningState); err != nil {
		return nil, "", err
	}
	statusID, err := s.statusID(op.Approval.ResourceID, op.AsyncOperationID)
	return op, statusID, err
}

func (s *Service) statusID(resourceID, operationID string) (string, error) {
	id, err := resources.ParseResource(resourceID)
	if err != nil {
		return "", fmt.Errorf("parse operation resource: %w", err)
	}
	return fmt.Sprintf("%s/providers/%s/locations/%s/operationstatuses/%s",
		id.PlaneScope(), strings.ToLower(id.ProviderNamespace()), s.location, operationID), nil
}

// UpdateStatus updates an existing status associated with the persisted
// AsyncOperationID. It neither creates status nor grants preclaim authority.
func (s *Service) UpdateStatus(ctx context.Context, envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork, update StatusUpdate) error {
	op, statusID, err := s.admitStatus(ctx, envelope, attempt, work)
	if err != nil {
		return err
	}
	if err := validateState(update.State); err != nil {
		return err
	}
	obj, err := s.database.Get(ctx, statusID)
	if err != nil {
		return err
	}
	if obj == nil || obj.ETag == "" || !execution.SameID(obj.ID, statusID) {
		return &database.ErrInvalid{Message: "status store returned invalid metadata"}
	}
	var status statusmanager.Status
	if err := reencode(obj.Data, &status); err != nil {
		return fmt.Errorf("decode stored status: %w", err)
	}
	if !execution.SameID(status.ID, statusID) || status.Name != op.AsyncOperationID ||
		!execution.SameID(status.LinkedResourceID, op.Approval.ResourceID) || status.Location != s.location {
		return &authz.DeniedError{Code: v1.CodeGrantScopeExceeded, Action: op.Approval.Action, Target: statusID}
	}
	now := s.now().UTC()
	fields := map[string]any{"status": update.State, "lastUpdatedTime": now}
	if update.State.IsTerminal() {
		fields["endTime"] = now
	}
	if update.Error != nil {
		fields["error"] = update.Error
	}
	if update.Properties != nil {
		fields["properties"] = update.Properties
	}
	return s.patch(ctx, obj, fields)
}

// patch retains unknown properties and JSON number precision instead of
// projecting a provider resource through a lossy common base-resource model.
func (s *Service) patch(ctx context.Context, obj *database.Object, fields map[string]any) error {
	var document map[string]json.RawMessage
	if err := reencode(obj.Data, &document); err != nil {
		return fmt.Errorf("decode stored object: %w", err)
	}
	if document == nil {
		return &database.ErrInvalid{Message: "stored object must be a JSON object"}
	}
	for field, value := range fields {
		encoded, err := json.Marshal(value)
		if err != nil {
			return fmt.Errorf("encode %s update: %w", field, err)
		}
		document[field] = encoded
	}
	obj.Data = document
	return s.database.Save(ctx, obj, database.WithETag(obj.ETag))
}

// reencode converts stored data to out through its JSON encoding.
func reencode(in, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func validateState(state v1.ProvisioningState) error {
	switch state {
	case v1.ProvisioningStateNone, v1.ProvisioningStateUpdating, v1.ProvisioningStateDeleting,
		v1.ProvisioningStateAccepted, v1.ProvisioningStateSucceeded, v1.ProvisioningStateProvisioning,
		v1.ProvisioningStateProvisioned, v1.ProvisioningStateFailed, v1.ProvisioningStateCanceled,
		v1.ProvisioningStateNotSpecified:
		return nil
	default:
		return &database.ErrInvalid{Message: "unknown provisioning state"}
	}
}

// ownedOutputScope returns the scope to inventory for a created output. An
// output that names only its application, under an approval that does not
// fix one environment, takes the environment its application's stored
// record names: cleanup needs that environment to scope its credential.
// It reads before any write, so a failed read leaves nothing to undo.
func (s *Service) ownedOutputScope(ctx context.Context, approval execution.Approval, data any) (execution.OutputScope, error) {
	scope := outputScope(data)
	if approval.Provenance == nil || scope.Application == "" || scope.Environment != "" || approval.Environment != "" {
		return scope, nil
	}
	app, err := s.database.Get(ctx, scope.Application)
	switch {
	case errors.Is(err, &database.ErrNotFound{}):
		return scope, nil
	case err != nil:
		return execution.OutputScope{}, fmt.Errorf("read the output's application environment before resource save: %w", err)
	}
	scope.Environment = outputScope(app.Data).Environment
	return scope, nil
}

// outputScope returns the application and environment a saved resource names.
// A resource whose data names neither has an empty scope.
func outputScope(data any) execution.OutputScope {
	raw, err := json.Marshal(data)
	if err != nil {
		return execution.OutputScope{}
	}
	var refs struct {
		Properties struct {
			Application string `json:"application"`
			Environment string `json:"environment"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &refs); err != nil {
		return execution.OutputScope{}
	}
	return execution.OutputScope{Application: refs.Properties.Application, Environment: refs.Properties.Environment}
}

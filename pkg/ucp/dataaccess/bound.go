// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	rpv1 "github.com/radius-project/radius/pkg/rp/v1"
)

// Caller is the record-bound subset of Client used by provider stores.
type Caller interface {
	Get(ctx context.Context, request Read) (*Object, error)
	Save(ctx context.Context, request Save) (*Object, error)
	Delete(ctx context.Context, request Target) error
}

var _ Caller = (*Client)(nil)

// CleanupCaller is the optional field-limited cleanup inventory update.
type CleanupCaller interface {
	UpdateCleanupInventory(ctx context.Context, request CleanupInventory) (*Object, error)
}

var _ CleanupCaller = (*Client)(nil)

// CleanupInventoryStore persists only a resource's recipe cleanup inventory,
// conditioned on etag, and returns the new ETag. Record-bound stores implement
// it because a held delete may update this inventory but not replace the resource.
type CleanupInventoryStore interface {
	SaveCleanupInventory(ctx context.Context, id, etag string, outputs []rpv1.OutputResource, pending []string) (string, error)
}

type operationKey struct{}

// WithOperation returns ctx carrying the held operation a worker claimed. Install
// it only after a successful claim; it is the sole source of binding for stores.
func WithOperation(ctx context.Context, op Operation) context.Context {
	return context.WithValue(ctx, operationKey{}, op)
}

// OperationFromContext returns the held operation installed by WithOperation.
// It reports false when none is installed or the operation has no claimed attempt.
func OperationFromContext(ctx context.Context) (Operation, bool) {
	op, ok := ctx.Value(operationKey{}).(Operation)
	if !ok || op.Envelope.RecordID == "" || op.Envelope.OperationID == "" || op.Attempt.ID == "" || op.Attempt.Generation == 0 {
		return Operation{}, false
	}
	return op, true
}

// Resolver chooses the provider store for one call. Off and dryRun keep the
// direct store, because dryRun issues no execution records. Enforce uses only
// the record-bound client: a missing client or held operation is denied and
// never falls back to direct storage.
type Resolver struct {
	Mode   authz.Mode
	Client Caller
	Direct database.Client
}

// CheckDelegationAccess rejects grouped provisioning under a single-resource operation.
// A later publication PUT cannot authorize earlier writes to the owner or its members.
func CheckDelegationAccess(ctx context.Context, mode authz.Mode, resolver *Resolver, target string) error {
	held, bound := OperationFromContext(ctx)
	direct := func(m authz.Mode) bool { return m == "" || m == authz.ModeOff || m == authz.ModeDryRun }
	if !bound && direct(mode) && (resolver == nil || direct(resolver.Mode)) {
		return nil
	}
	action := "delegate"
	if bound {
		action, target = held.Work.Action, held.Work.ResourceID
	}
	return fmt.Errorf("grouped provisioning requires multi-resource authorization: %w", &authz.DeniedError{
		Code: v1.CodeAuthorizationUnavailable, Action: action, Target: target,
	})
}

// Store returns the database client for ctx.
func (r *Resolver) Store(ctx context.Context) (database.Client, error) {
	if r == nil {
		return nil, errors.New("data access resolver is not configured")
	}
	if r.Mode != authz.ModeEnforce {
		if r.Direct == nil {
			return nil, fmt.Errorf("data access resolver has no direct store for %s mode", (authz.Options{Mode: r.Mode}).EffectiveMode())
		}
		return r.Direct, nil
	}
	op, ok := OperationFromContext(ctx)
	if !ok {
		return nil, &authz.DeniedError{Code: v1.CodeOperationNotAssigned, Action: "write", Target: "provider-state"}
	}
	if client, typed := r.Client.(*Client); r.Client == nil || (typed && client == nil) {
		return nil, &authz.DeniedError{Code: v1.CodeAuthorizationUnavailable, Action: op.Work.Action, Target: op.Work.ResourceID}
	}
	return NewOperationStore(r.Client, op), nil
}

// NewOperationStore adapts caller to database.Client for one held operation.
// Saves must be create-only or ETag-conditioned; unconditional upserts and
// queries are rejected locally before any request is sent. Deletes forward an
// optional ETag; UCP authorizes the exact target against the held operation.
func NewOperationStore(caller Caller, op Operation) database.Client {
	return &operationStore{caller: caller, op: op}
}

type operationStore struct {
	caller Caller
	op     Operation
}

func (s *operationStore) Query(context.Context, database.Query, ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	return nil, &database.ErrInvalid{Message: "query is not supported by the record-bound data-access store"}
}

func (s *operationStore) Get(ctx context.Context, id string, _ ...database.GetOptions) (*database.Object, error) {
	parent := s.op
	obj, err := s.caller.Get(ctx, Read{Target: id, Parent: &parent})
	if err != nil {
		return nil, storeError(id, err)
	}
	return databaseObject(obj)
}

func (s *operationStore) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if obj == nil {
		return &database.ErrInvalid{Message: "invalid argument. 'obj' is required"}
	}
	cfg := database.NewSaveConfig(options...)
	if cfg.CreateOnly == (cfg.ETag != "") {
		return &database.ErrInvalid{Message: "record-bound save requires exactly one of create-only or an ETag"}
	}
	data, err := json.Marshal(obj.Data)
	if err != nil {
		return &database.ErrInvalid{Message: fmt.Sprintf("invalid resource data: %v", err)}
	}
	saved, err := s.caller.Save(ctx, Save{
		Operation:  s.op,
		Object:     Object{ID: obj.ID, Data: data},
		CreateOnly: cfg.CreateOnly,
		ETag:       cfg.ETag,
	})
	if err != nil {
		return storeError(obj.ID, err)
	}
	obj.ETag = saved.ETag
	return nil
}

func (s *operationStore) Delete(ctx context.Context, id string, options ...database.DeleteOptions) error {
	cfg := database.NewDeleteConfig(options...)
	return storeError(id, s.caller.Delete(ctx, Target{Operation: s.op, Target: id, ETag: cfg.ETag}))
}

// SaveCleanupInventory sends the field-limited cleanup inventory update for the held operation.
func (s *operationStore) SaveCleanupInventory(ctx context.Context, id, etag string, outputs []rpv1.OutputResource, pending []string) (string, error) {
	if etag == "" {
		return "", &database.ErrInvalid{Message: "cleanup inventory update requires an ETag"}
	}
	caller, ok := s.caller.(CleanupCaller)
	if !ok {
		return "", &authz.DeniedError{Code: v1.CodeAuthorizationUnavailable, Action: s.op.Work.Action, Target: id}
	}
	saved, err := caller.UpdateCleanupInventory(ctx, CleanupInventory{
		Operation: s.op, Target: id, ETag: etag, OutputResources: outputs, PendingRecipeDeployments: pending,
	})
	if err != nil {
		return "", storeError(id, err)
	}
	return saved.ETag, nil
}

// storeError converts UCP's mapped store failures to the concrete database
// errors, because callers such as GetResource match them with
// errors.Is(&database.ErrNotFound{...}, err), which never consults RemoteError.Is.
func storeError(id string, err error) error {
	remote, ok := errors.AsType[*RemoteError](err)
	if !ok {
		return err
	}
	switch remote.Details.Code {
	case v1.CodeNotFound:
		return &database.ErrNotFound{ID: id}
	case "Conflict":
		return &database.ErrConcurrency{}
	case v1.CodeInvalidRequestContent:
		return &database.ErrInvalid{Message: remote.Details.Message}
	}
	return err
}

func databaseObject(obj *Object) (*database.Object, error) {
	var data any
	if len(obj.Data) > 0 {
		if err := json.Unmarshal(obj.Data, &data); err != nil {
			return nil, &database.ErrInvalid{Message: fmt.Sprintf("data access returned invalid data: %v", err)}
		}
	}
	return &database.Object{Metadata: database.Metadata{ID: obj.ID, ETag: obj.ETag}, Data: data}, nil
}

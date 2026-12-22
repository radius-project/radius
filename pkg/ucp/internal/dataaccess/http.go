// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package dataaccess

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/authz/records"
	"github.com/radius-project/radius/pkg/components/database"
	wire "github.com/radius-project/radius/pkg/ucp/dataaccess"
	executionstore "github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"uuid"
)

// maxRequestBytes budgets the wire envelope, not the decoded payloads that
// validateRequest limits: base64 expands routed input bodies by 4/3, and /save
// also carries a provider document of up to maxObjectBytes.
const (
	maxObjectBytes  = execution.MaxRoutedBodyBytes
	maxRequestBytes = (execution.MaxRoutedBodyBytes+2)/3*4 + maxObjectBytes + 256<<10
)

// Handler accepts only typed provider operations after component authentication.
type Handler struct {
	service  *Service
	reader   *ResourceReader
	identity *ContextIdentity
	leases   *executionstore.WorkerLeaseAPI
}

// NewHandler requires actual state authorities and the trusted context adapter.
func NewHandler(service *Service, reader *ResourceReader, identity *ContextIdentity) (*Handler, error) {
	if service == nil || reader == nil || identity == nil {
		return nil, errors.New("data access HTTP requires mutation, read and identity authorities")
	}
	leases, err := executionstore.NewWorkerLeaseAPI(service.inventory, identity, executionstore.DefaultLeaseDuration)
	if err != nil {
		return nil, err
	}
	return &Handler{service: service, reader: reader, identity: identity, leases: leases}, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	serve(w, r, h.identity, func() (any, error) { return h.dispatch(w, r) })
}

func (h *Handler) dispatch(w http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	switch r.URL.Path {
	case wire.Path + "/extend":
		return call(w, r, func(request wire.Operation) (any, error) {
			_, err := h.leases.Extend(ctx, request.Envelope, request.Attempt)
			return nil, err
		})
	case wire.Path + "/complete":
		return call(w, r, func(request wire.Complete) (any, error) {
			_, err := h.leases.Complete(ctx, request.Envelope, request.Attempt, request.State, request.Result)
			return nil, err
		})
	case wire.Path + "/claim":
		return call(w, r, func(request wire.ClaimRequest) (any, error) {
			claim, err := h.claim(ctx, request)
			if err != nil {
				return nil, err
			}
			if claim.Outcome == executionstore.ClaimCompleted {
				if err := h.service.RepairFinishedDeleteStatus(ctx, claim.Operation); err != nil {
					return nil, err
				}
			}
			return &wire.ClaimResult{Outcome: string(claim.Outcome), Attempt: claim.Attempt(),
				AsyncOperationID: claim.Operation.AsyncOperationID, Result: claim.Operation.Result}, nil
		})
	case wire.Path + "/release":
		return call(w, r, func(request wire.Operation) (any, error) {
			// Record the version this attempt leaves behind while it still
			// holds the lease; on failure the lease expires instead.
			if err := h.service.RecordResourceVersion(ctx, request.Envelope, request.Attempt, request.Work); err != nil {
				return nil, err
			}
			return nil, h.leases.Release(ctx, request.Envelope, request.Attempt)
		})
	case wire.Path + "/enqueue":
		// PROTOTYPE: the verified provider caller forwards UCP's user-RBAC record IDs; UCP checks
		// them again when the worker presents them on a recipe deployment.
		ids := records.IDs{RecordID: r.Header.Get(records.HeaderRecord), OperationID: r.Header.Get(records.HeaderOperation)}
		return call(w, r, func(request wire.Enqueue) (any, error) {
			return nil, h.service.Enqueue(records.WithIDs(ctx, ids), request)
		})
	case wire.Path + "/get":
		return call(w, r, func(request wire.Read) (any, error) {
			if request.Target == "" {
				return nil, &database.ErrInvalid{Message: "target is required"}
			}
			read := executionstore.DependencyRead{Target: request.Target}
			if request.Parent != nil {
				read.Parent = &executionstore.ParentWork{Envelope: request.Parent.Envelope, Attempt: request.Parent.Attempt, Work: request.Parent.Work}
			}
			return wireObject(h.reader.GetResource(ctx, read))
		})
	case wire.Path + "/save":
		return call(w, r, func(request wire.Save) (any, error) {
			if len(request.Object.Data) == 0 || bytes.Equal(bytes.TrimSpace(request.Object.Data), []byte("null")) || request.Object.ETag != "" {
				return nil, &database.ErrInvalid{Message: "object data is required; concurrency belongs in the save condition"}
			}
			obj := &database.Object{Metadata: database.Metadata{ID: request.Object.ID}, Data: request.Object.Data}
			opts := []database.SaveOptions{}
			if request.CreateOnly {
				opts = append(opts, database.WithCreateOnly())
			}
			if request.ETag != "" {
				opts = append(opts, database.WithETag(request.ETag))
			}
			return wireObject(obj, h.service.SaveResource(ctx, request.Envelope, request.Attempt, request.Work, obj, opts...))
		})
	case wire.Path + "/delete":
		return call(w, r, func(request wire.Target) (any, error) {
			opts := []database.DeleteOptions{}
			if request.ETag != "" {
				opts = append(opts, database.WithETag(request.ETag))
			}
			return nil, h.service.DeleteResource(ctx, request.Envelope, request.Attempt, request.Work, request.Target, opts...)
		})
	case wire.Path + "/cleanup":
		return call(w, r, func(request wire.CleanupInventory) (any, error) {
			etag, err := h.service.UpdateCleanupInventory(ctx, request.Envelope, request.Attempt, request.Work, request.Target, request.ETag, request.OutputResources, request.PendingRecipeDeployments)
			if err != nil {
				return nil, err
			}
			return wire.Object{ID: request.Target, ETag: etag}, nil
		})
	case wire.Path + "/state":
		return call(w, r, func(request wire.State) (any, error) {
			etag, err := h.service.UpdateProvisioningStateIf(ctx, request.Envelope, request.Attempt, request.Work, request.Target, request.ETag, request.State)
			if err != nil {
				return nil, err
			}
			return &wire.Object{ID: request.Target, ETag: etag}, nil
		})
	case wire.Path + "/status/create":
		return call(w, r, func(request wire.Operation) (any, error) {
			return nil, h.service.CreateStatus(ctx, request.Envelope, request.Attempt, request.Work)
		})
	case wire.Path + "/status/update":
		return call(w, r, func(request wire.Status) (any, error) {
			return nil, h.service.UpdateStatus(ctx, request.Envelope, request.Attempt, request.Work,
				StatusUpdate{State: request.State, Error: request.Error, Properties: request.Properties})
		})
	}
	return nil, errUnknownOperation
}

// errUnknownOperation is answered with 404 after the shared request checks.
var errUnknownOperation = errors.New("unknown data access operation")

// serve applies the shared authentication, method and response contract of
// the data-access routes around one operation.
func serve(w http.ResponseWriter, r *http.Request, identity *ContextIdentity, operation func() (any, error)) {
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := identity.VerifiedComponent(r.Context()); !ok {
		writeError(w, r, &authz.DeniedError{Code: v1.CodeInvalidAuthenticationInfo, Action: r.Method, Target: r.URL.Path})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, r, http.StatusMethodNotAllowed, v1.ErrorResponse{Error: &v1.ErrorDetails{Code: "MethodNotAllowed", Message: "POST is required"}})
		return
	}
	if r.URL.RawQuery != "" {
		writeError(w, r, &database.ErrInvalid{Message: "query parameters are not supported"})
		return
	}
	result, err := operation()
	switch {
	case errors.Is(err, errUnknownOperation):
		writeJSON(w, r, http.StatusNotFound, v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeNotFound, Message: "Unknown data access operation"}})
	case err != nil:
		writeError(w, r, err)
	case result == nil:
		writeJSON(w, r, http.StatusOK, struct{}{})
	default:
		writeJSON(w, r, http.StatusOK, result)
	}
}

// call decodes and validates a request of type T before running do.
func call[T any](w http.ResponseWriter, r *http.Request, do func(T) (any, error)) (any, error) {
	var request T
	if err := decodeRequest(w, r, &request); err != nil {
		return nil, err
	}
	return do(request)
}

func decodeRequest(w http.ResponseWriter, r *http.Request, dst any) error {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || r.Header.Get("Content-Encoding") != "" {
		return &database.ErrInvalid{Message: "unencoded application/json is required"}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return &database.ErrInvalid{Message: "request body exceeds limit or could not be read"}
	}
	if len(bytes.TrimSpace(body)) == 0 || bytes.TrimSpace(body)[0] != '{' {
		return &database.ErrInvalid{Message: "request must be a JSON object"}
	}
	if _, err := execution.CanonicalJSON(body); err != nil {
		return &database.ErrInvalid{Message: "request JSON is ambiguous or invalid"}
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return &database.ErrInvalid{Message: "request fields are invalid: " + err.Error()}
	}
	return validateRequest(r, dst)
}

// Shape checks precede authority reads. The shared evaluator still decides
// whether this authenticated caller holds this exact operation.
func validateRequest(r *http.Request, dst any) error {
	var held *wire.Operation
	var work *execution.RoutedWork
	var envelope *execution.Envelope
	var target *string
	switch request := dst.(type) {
	case *wire.Save:
		held = &request.Operation
		target = &request.Object.ID
		if int64(len(request.Object.Data)) > maxObjectBytes {
			return &database.ErrInvalid{Message: "object data exceeds the size limit"}
		}
	case *wire.Target:
		held = &request.Operation
		target = &request.Target
	case *wire.State:
		held = &request.Operation
		target = &request.Target
	case *wire.CleanupInventory:
		held = &request.Operation
		target = &request.Target
	case *wire.Status:
		held = &request.Operation
	case *wire.Operation:
		held = request
	case *wire.Enqueue:
		held = &request.Operation
	case *wire.Complete:
		held = &request.Operation
	case *wire.Read:
		target = &request.Target
		held = request.Parent
	case *wire.ClaimRequest:
		envelope = &request.Envelope
		work = &request.Work
	case *wire.OwnedRead:
		target = &request.Target
	case *wire.List:
		if request.ResourceType == "" || request.RootScope == "" {
			return &database.ErrInvalid{Message: "list requires a root scope and resource type"}
		}
	case *wire.StatusDelete:
		held = &request.Operation
		target = &request.Target
	case *wire.AuthorityRequest:
		envelope = &request.Envelope
	default:
		return &database.ErrInvalid{Message: "unsupported data-access request"}
	}
	if target != nil {
		if _, err := resources.ParseResource(*target); err != nil {
			return &database.ErrInvalid{Message: "resource target is malformed"}
		}
	}
	if held != nil {
		envelope = &held.Envelope
		work = &held.Work
		id, err := uuid.Parse(held.Attempt.ID)
		if err != nil || id.String() != held.Attempt.ID || held.Attempt.Generation == 0 {
			return &database.ErrInvalid{Message: "canonical attempt and positive generation are required"}
		}
		if r.URL.Path == wire.Path+"/release" || r.URL.Path == wire.Path+"/extend" {
			work = nil
		}
	}
	if envelope != nil {
		if _, err := execution.RecordKey(envelope.RecordID); err != nil {
			return err
		}
		if _, err := execution.OperationKey(envelope.OperationID); err != nil {
			return err
		}
	}
	if work != nil {
		if work.ResourceID == "" || work.Action == "" {
			return &database.ErrInvalid{Message: "routed work target and action are required"}
		}
		if _, err := work.Input.Hash(); err != nil {
			return &database.ErrInvalid{Message: "routed input is malformed"}
		}
		if int64(len(work.Input.Body)) > execution.MaxRoutedBodyBytes {
			return &database.ErrInvalid{Message: "routed input body exceeds the routed body limit"}
		}
	}
	return nil
}

// wireObject encodes obj unless err reports that the operation producing it failed.
func wireObject(obj *database.Object, err error) (*wire.Object, error) {
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(obj.Data)
	if err != nil {
		return nil, fmt.Errorf("encode provider state: %w", err)
	}
	return &wire.Object{ID: obj.ID, ETag: obj.ETag, Data: data}, nil
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	ucplog.FromContextOrDiscard(r.Context()).Error(err, "Data access request failed")
	var denied *authz.DeniedError
	if errors.As(err, &denied) {
		body, convErr := denied.ErrorResponse()
		if convErr == nil {
			writeJSON(w, r, authz.StatusForCode(denied.Code), body)
			return
		}
	}
	status, code, message := http.StatusInternalServerError, v1.CodeInternal, "Data access failed; the operation may have partially completed. Do not replay blindly."
	switch {
	case errors.Is(err, executionstore.ErrUnauthenticated):
		status, code, message = http.StatusUnauthorized, v1.CodeInvalidAuthenticationInfo, "Authentication failed"
	case errors.Is(err, executionstore.ErrNotAssigned), errors.Is(err, executionstore.ErrNotLeaseHolder), errors.Is(err, executionstore.ErrLeaseExpired):
		status, code, message = http.StatusForbidden, v1.CodeOperationNotAssigned, "Operation is not held by caller"
	case errors.Is(err, executionstore.ErrInputMismatch):
		status, code, message = http.StatusConflict, v1.CodeOperationInputMismatch, "Operation input mismatch"
	case errors.Is(err, executionstore.ErrQueueWaitExceeded):
		status, code, message = authz.StatusForCode(v1.CodeQueueWaitLimitExceeded), v1.CodeQueueWaitLimitExceeded, "Operation exceeded its queue-wait limit and can never run"
	case errors.Is(err, executionstore.ErrNotActive):
		status, code, message = authz.StatusForCode(v1.CodeExecutionRecordNotActive), v1.CodeExecutionRecordNotActive, "Operation's execution record is not active"
	case errors.Is(err, executionstore.ErrOperationCancelled):
		status, code, message = http.StatusConflict, v1.CodeOperationCanceled, "Operation was cancelled"
	case errors.Is(err, executionstore.ErrLeaseHeld):
		status, code, message = http.StatusConflict, v1.CodeOperationNotAssigned, "Operation is held by another attempt"
	case errors.Is(err, &database.ErrInvalid{}):
		status, code, message = http.StatusBadRequest, v1.CodeInvalidRequestContent, "Invalid data access request"
	case errors.Is(err, &database.ErrNotFound{}):
		status, code, message = http.StatusNotFound, v1.CodeNotFound, "Resource not found"
	case errors.Is(err, &database.ErrConcurrency{}):
		status, code, message = http.StatusConflict, "Conflict", "Resource concurrency conflict"
	}
	writeJSON(w, r, status, v1.ErrorResponse{Error: &v1.ErrorDetails{Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "Response encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		ucplog.FromContextOrDiscard(r.Context()).Error(err, "Write data access response failed")
	}
}

// IsPath identifies only the dedicated internal data-access route.
func IsPath(path string) bool { return path == wire.Path || strings.HasPrefix(path, wire.Path+"/") }

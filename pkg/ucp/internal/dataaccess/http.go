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
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := h.identity.VerifiedComponent(r.Context()); !ok {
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
	var result any
	var err error
	switch r.URL.Path {
	case wire.Path + "/extend":
		var request wire.Operation
		if err = decodeRequest(w, r, &request); err == nil {
			_, err = h.leases.Extend(r.Context(), request.Envelope, request.Attempt)
		}
	case wire.Path + "/complete":
		var request wire.Complete
		if err = decodeRequest(w, r, &request); err == nil {
			_, err = h.leases.Complete(r.Context(), request.Envelope, request.Attempt, request.State, request.Result)
		}
	case wire.Path + "/claim":
		var request wire.ClaimRequest
		if err = decodeRequest(w, r, &request); err == nil {
			var claim *executionstore.Claim
			claim, err = h.claim(r.Context(), request)
			if err == nil {
				result = &wire.ClaimResult{Outcome: string(claim.Outcome), Attempt: claim.Attempt(),
					AsyncOperationID: claim.Operation.AsyncOperationID, Result: claim.Operation.Result}
			}
		}
	case wire.Path + "/release":
		var request wire.Operation
		if err = decodeRequest(w, r, &request); err == nil {
			// Record the version this attempt leaves behind while it still
			// holds the lease; on failure the lease expires instead.
			if err = h.service.RecordResourceVersion(r.Context(), request.Envelope, request.Attempt, request.Work); err == nil {
				err = h.leases.Release(r.Context(), request.Envelope, request.Attempt)
			}
		}
	case wire.Path + "/enqueue":
		var request wire.Enqueue
		if err = decodeRequest(w, r, &request); err == nil {
			err = h.service.Enqueue(r.Context(), request)
		}
	case wire.Path + "/get":
		var request wire.Read
		if err = decodeRequest(w, r, &request); err == nil {
			if request.Target == "" {
				err = &database.ErrInvalid{Message: "target is required"}
			} else {
				read := executionstore.DependencyRead{Target: request.Target}
				if request.Parent != nil {
					read.Parent = &executionstore.ParentWork{Envelope: request.Parent.Envelope, Attempt: request.Parent.Attempt, Work: request.Parent.Work}
				}
				var obj *database.Object
				obj, err = h.reader.GetResource(r.Context(), read)
				if err == nil {
					result, err = wireObject(obj)
				}
			}
		}
	case wire.Path + "/save":
		var request wire.Save
		if err = decodeRequest(w, r, &request); err == nil {
			if len(request.Object.Data) == 0 || bytes.Equal(bytes.TrimSpace(request.Object.Data), []byte("null")) || request.Object.ETag != "" {
				err = &database.ErrInvalid{Message: "object data is required; concurrency belongs in the save condition"}
			} else {
				obj := &database.Object{Metadata: database.Metadata{ID: request.Object.ID}, Data: request.Object.Data}
				opts := []database.SaveOptions{}
				if request.CreateOnly {
					opts = append(opts, database.WithCreateOnly())
				}
				if request.ETag != "" {
					opts = append(opts, database.WithETag(request.ETag))
				}
				err = h.service.SaveResource(r.Context(), request.Envelope, request.Attempt, request.Work, obj, opts...)
				if err == nil {
					result, err = wireObject(obj)
				}
			}
		}
	case wire.Path + "/delete":
		var request wire.Target
		if err = decodeRequest(w, r, &request); err == nil {
			opts := []database.DeleteOptions{}
			if request.ETag != "" {
				opts = append(opts, database.WithETag(request.ETag))
			}
			err = h.service.DeleteResource(r.Context(), request.Envelope, request.Attempt, request.Work, request.Target, opts...)
		}
	case wire.Path + "/cleanup":
		var request wire.CleanupInventory
		if err = decodeRequest(w, r, &request); err == nil {
			var etag string
			etag, err = h.service.UpdateCleanupInventory(r.Context(), request.Envelope, request.Attempt, request.Work, request.Target, request.ETag, request.OutputResources, request.PendingRecipeDeployments)
			if err == nil {
				result = wire.Object{ID: request.Target, ETag: etag}
			}
		}
	case wire.Path + "/state":
		var request wire.State
		if err = decodeRequest(w, r, &request); err == nil {
			var etag string
			etag, err = h.service.UpdateProvisioningStateIf(r.Context(), request.Envelope, request.Attempt, request.Work, request.Target, request.ETag, request.State)
			if err == nil {
				result = &wire.Object{ID: request.Target, ETag: etag}
			}
		}
	case wire.Path + "/status/create":
		var request wire.Operation
		if err = decodeRequest(w, r, &request); err == nil {
			err = h.service.CreateStatus(r.Context(), request.Envelope, request.Attempt, request.Work)
		}
	case wire.Path + "/status/update":
		var request wire.Status
		if err = decodeRequest(w, r, &request); err == nil {
			err = h.service.UpdateStatus(r.Context(), request.Envelope, request.Attempt, request.Work, StatusUpdate{State: request.State, Error: request.Error})
		}
	default:
		writeJSON(w, r, http.StatusNotFound, v1.ErrorResponse{Error: &v1.ErrorDetails{Code: v1.CodeNotFound, Message: "Unknown data access operation"}})
		return
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	if result == nil {
		result = struct{}{}
	}
	writeJSON(w, r, http.StatusOK, result)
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

func wireObject(obj *database.Object) (*wire.Object, error) {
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

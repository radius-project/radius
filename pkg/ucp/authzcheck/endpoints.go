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

package authzcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/records"
	"github.com/radius-project/radius/pkg/components/database"
)

const (
	// recordsPath is the prototype test hook for execution records, relative to the path base.
	recordsPath = records.RootScope + "/providers/" + records.RecordResourceType
)

// Endpoints serves the prototype records test hook, which is not an ARM resource.
type Endpoints struct {
	PathBase string
	DB       func(ctx context.Context) (database.Client, error)
}

// Middleware routes authorization endpoint requests and passes everything else to next.
// It must run inside the authentication middleware.
func (e *Endpoints) Middleware(next http.Handler) http.Handler {
	base := strings.TrimSuffix(strings.ToLower(e.PathBase), "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authz.ProcessMode() == authz.ModeOff {
			next.ServeHTTP(w, r)
			return
		}
		path := strings.ToLower(r.URL.Path)
		switch {
		case strings.HasPrefix(path, base+strings.ToLower(recordsPath)):
			e.serveRecords(w, r, strings.TrimPrefix(r.URL.Path[len(base):], recordsPath))
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// recordRequest is the body of a test hook PUT.
type recordRequest struct {
	Submitter  string   `json:"submitter"`
	Actions    []string `json:"actions"`
	Targets    []string `json:"targets"`
	TTL        string   `json:"ttl,omitempty"`
	Operations []struct {
		ResourceID        string          `json:"resourceId"`
		Action            string          `json:"action"`
		AssignedComponent string          `json:"assignedComponent"`
		Body              json.RawMessage `json:"body,omitempty"`
	} `json:"operations,omitempty"`
}

type recordResponse struct {
	*records.Record
	Operations []*records.Operation `json:"operations,omitempty"`
}

// serveRecords is the PROTOTYPE test hook for execution records. Users may list, read,
// create, and close records. Created records may include operations, so testers can
// call providers the way UCP would.
func (e *Endpoints) serveRecords(w http.ResponseWriter, r *http.Request, rest string) {
	ctx := r.Context()
	caller, _ := CallerFromContext(ctx)
	if caller.Kind != CallerUser {
		err := authz.Apply(ctx, authz.ModeEnforce, authz.Decision{Code: v1.CodeAuthorizationFailed, Action: r.Method, Target: r.URL.Path})
		authz.WriteDenied(ctx, w, r, err)
		return
	}
	db, err := e.DB(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody("Internal", err.Error()))
		return
	}
	store := records.NewStore(db)
	name := strings.Trim(rest, "/")

	switch {
	case r.Method == http.MethodGet && name == "":
		all, err := store.ListRecords(ctx)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorBody("Internal", err.Error()))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"value": all})

	case r.Method == http.MethodGet:
		rec, _, err := store.GetRecord(ctx, records.RecordID(name))
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, rec)

	case r.Method == http.MethodDelete && name != "":
		if err := store.CloseRecord(ctx, records.RecordID(name), records.RecordRevoked); err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": string(records.RecordRevoked)})

	case r.Method == http.MethodPut && name != "":
		var body recordRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody("BadRequest", err.Error()))
			return
		}
		rec := store.NewRecord(records.Record{
			Subject:   "user:" + caller.Name,
			Submitter: body.Submitter,
			Actions:   body.Actions,
			Targets:   body.Targets,
		})
		rec.ID = records.RecordID(name)
		if body.TTL != "" {
			ttl, err := time.ParseDuration(body.TTL)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, errorBody("BadRequest", err.Error()))
				return
			}
			rec.ExpiresAt = rec.CreatedAt.Add(ttl)
		}
		if _, err := store.SaveRecord(ctx, rec, ""); err != nil {
			writeStoreError(w, err)
			return
		}
		resp := recordResponse{Record: rec}
		for _, o := range body.Operations {
			op := &records.Operation{RecordID: rec.ID, ResourceID: o.ResourceID, Action: o.Action, AssignedComponent: o.AssignedComponent, InputHash: records.InputHash(o.Body)}
			if err := store.CreateOperation(ctx, op); err != nil {
				writeStoreError(w, err)
				return
			}
			resp.Operations = append(resp.Operations, op)
		}
		writeJSON(w, http.StatusOK, resp)

	default:
		writeJSON(w, http.StatusMethodNotAllowed, errorBody("MethodNotAllowed", fmt.Sprintf("%s is not supported", r.Method)))
	}
}

// writeStoreError maps a records store error to an HTTP response.
func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, &database.ErrNotFound{}):
		writeJSON(w, http.StatusNotFound, errorBody("NotFound", err.Error()))
	case errors.Is(err, &database.ErrConcurrency{}):
		writeJSON(w, http.StatusPreconditionFailed, errorBody("PreconditionFailed", err.Error()))
	case errors.Is(err, &database.ErrInvalid{}):
		writeJSON(w, http.StatusBadRequest, errorBody("BadRequest", err.Error()))
	default:
		writeJSON(w, http.StatusInternalServerError, errorBody("Internal", err.Error()))
	}
}

func errorBody(code, message string) v1.ErrorResponse {
	return v1.ErrorResponse{Error: &v1.ErrorDetails{Code: code, Message: message}}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package broker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// maxRequestBytes bounds a token request. A grant carries the operation's
// request body and recipe parameters, each bounded by MaxRoutedBodyBytes and
// base64-encoded on the wire, plus the grant's metadata.
const maxRequestBytes = 2*((execution.MaxRoutedBodyBytes+2)/3*4) + 64<<10

// NewHandler serves the broker's token endpoints. It must be mounted only
// behind verified component authentication that populates the identity the
// broker was built with; the handler itself performs no authentication.
func NewHandler(broker *Broker) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(credentialbroker.AWSTokenPath, func(w http.ResponseWriter, r *http.Request) {
		var request credentialbroker.AWSTokenRequest
		if !decode(w, r, &request) {
			return
		}
		token, err := broker.AWSToken(r.Context(), request.Grant)
		respond(w, r, token, err)
	})
	mux.HandleFunc(credentialbroker.AzureTokenPath, func(w http.ResponseWriter, r *http.Request) {
		var request credentialbroker.AzureTokenRequest
		if !decode(w, r, &request) {
			return
		}
		token, err := broker.AzureToken(r.Context(), request.Grant, request.Scope)
		respond(w, r, token, err)
	})
	mux.HandleFunc(credentialbroker.KubernetesTokenPath, func(w http.ResponseWriter, r *http.Request) {
		var request credentialbroker.KubernetesTokenRequest
		if !decode(w, r, &request) {
			return
		}
		token, err := broker.KubernetesToken(r.Context(), request.Grant)
		respond(w, r, token, err)
	})
	mux.HandleFunc(credentialbroker.KubernetesNamespacePath, func(w http.ResponseWriter, r *http.Request) {
		var request credentialbroker.KubernetesNamespaceRequest
		if !decode(w, r, &request) {
			return
		}
		namespace, err := broker.EnsureKubernetesNamespace(r.Context(), request)
		respond(w, r, namespace, err)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Tokens and denials are per operation attempt; nothing is cacheable.
		w.Header().Set("Cache-Control", "no-store")
		if _, pattern := mux.Handler(r); pattern == "" {
			writeError(w, http.StatusNotFound, v1.CodeNotFound, "credential endpoint not found")
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, v1.CodeInvalidRequestContent, "credential endpoints accept POST only")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		writeError(w, http.StatusBadRequest, v1.CodeInvalidRequestContent, "credential request is not valid")
		return false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, v1.CodeInvalidRequestContent, "credential request is not valid")
		return false
	}
	return true
}

func respond(w http.ResponseWriter, r *http.Request, token any, err error) {
	if err == nil {
		writeJSON(w, http.StatusOK, token)
		return
	}
	var denied *authz.DeniedError
	if errors.As(err, &denied) {
		ucplog.FromContextOrDiscard(r.Context()).Info("credential issuance denied", "code", denied.Code, "reason", err.Error())
		if body, convErr := denied.ErrorResponse(); convErr == nil {
			writeJSON(w, authz.StatusForCode(denied.Code), body)
			return
		}
		writeError(w, authz.StatusForCode(denied.Code), denied.Code, authz.GenericMessageForCode(denied.Code))
		return
	}
	// Issuer errors can carry cloud provider detail; log, never return them.
	ucplog.FromContextOrDiscard(r.Context()).Error(err, "credential issuance failed")
	writeError(w, http.StatusInternalServerError, v1.CodeInternal, "credential issuance failed")
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, v1.ErrorResponse{Error: &v1.ErrorDetails{Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		status, data = http.StatusInternalServerError, []byte(fmt.Sprintf(`{"error":{"code":%q,"message":"credential issuance failed"}}`, v1.CodeInternal))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

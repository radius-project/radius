// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package preflighttest serves the deployment engine preflight contract for tests.
package preflighttest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/radius-project/radius/pkg/ucp/internal/execution/preflight"
)

// Operation is a PreflightOperation as the engine serializes it: camelCase
// with nulls included.
type Operation struct {
	OperationID  string      `json:"operationId"`
	SymbolicName *string     `json:"symbolicName"`
	Kind         string      `json:"kind"`
	Method       *string     `json:"method"`
	Type         *string     `json:"type"`
	APIVersion   *string     `json:"apiVersion"`
	ID           *string     `json:"id"`
	ActionName   *string     `json:"actionName"`
	Extension    *string     `json:"extension"`
	DependsOn    []string    `json:"dependsOn"`
	References   []Reference `json:"references"`
	Unknown      *Unknown    `json:"unknown"`
	Children     []Operation `json:"children"`
	// Body is omitted when nil, as an engine that predates bodies sends.
	Body *Body `json:"body,omitempty"`
}

// Body is a PreflightOperationBody.
type Body struct {
	Content      json.RawMessage `json:"content"`
	RuntimeSlots []RuntimeSlot   `json:"runtimeSlots"`
}

// RuntimeSlot is a PreflightRuntimeSlot: a whole value with Source and
// Output, or a combined value with Parts and Render.
type RuntimeSlot struct {
	Path   string     `json:"path"`
	Source string     `json:"source,omitempty"`
	Output string     `json:"output,omitempty"`
	Parts  []SlotPart `json:"parts,omitempty"`
	Render string     `json:"render,omitempty"`
}

// SlotPart is a PreflightRuntimeSlotPart: Text, or Source and Output.
type SlotPart struct {
	Text   string `json:"text,omitempty"`
	Source string `json:"source,omitempty"`
	Output string `json:"output,omitempty"`
}

// WithBody returns op reporting content as its exact request body.
func (op Operation) WithBody(content string) Operation {
	op.Body = &Body{Content: json.RawMessage(content), RuntimeSlots: []RuntimeSlot{}}
	return op
}

// Reference is a PreflightReference.
type Reference struct {
	ID           *string  `json:"id"`
	SymbolicName *string  `json:"symbolicName"`
	Kind         string   `json:"kind"`
	ActionName   *string  `json:"actionName"`
	Path         *string  `json:"path"`
	Unknown      *Unknown `json:"unknown"`
}

// Unknown is a PreflightUnknown.
type Unknown struct {
	Reason     string  `json:"reason"`
	KnownScope *string `json:"knownScope"`
	Detail     *string `json:"detail"`
}

// Deployment is a PreflightDeployment.
type Deployment struct {
	ID         string      `json:"id"`
	Scope      string      `json:"scope"`
	Operations []Operation `json:"operations"`
}

// Result is a DeploymentPreflightResult.
type Result struct {
	InputDigest          string     `json:"inputDigest"`
	ExpansionDigest      string     `json:"expansionDigest"`
	SecureParameterNames []string   `json:"secureParameterNames"`
	Complete             bool       `json:"complete"`
	Deployment           Deployment `json:"deployment"`
}

// Op returns an operation of kind on id. A write or nested deployment reports
// an empty object body. The method and type follow the kind
// and id.
func Op(kind, id string) Operation {
	method := map[string]string{
		preflight.KindWrite: http.MethodPut, preflight.KindRead: http.MethodGet,
		preflight.KindAction: http.MethodPost, preflight.KindNestedDeployment: http.MethodPut,
	}[kind]
	op := Operation{OperationID: kind + ":" + id, Kind: kind, ID: &id, DependsOn: []string{}, References: []Reference{}, Children: []Operation{}}
	if method != "" {
		op.Method = &method
	}
	if kind == preflight.KindWrite || kind == preflight.KindNestedDeployment {
		op = op.WithBody(`{}`)
	}
	if i := strings.LastIndex(id, "/providers/"); i >= 0 {
		if parts := strings.Split(id[i+len("/providers/"):], "/"); len(parts) >= 3 {
			typ := parts[0] + "/" + parts[1]
			op.Type = &typ
		}
	}
	return op
}

// Ref returns a reference of kind to id.
func Ref(kind, id string) Reference { return Reference{ID: &id, Kind: kind} }

// Prop returns a property reference to id at path in a write body.
func Prop(path, id string) Reference {
	return Reference{ID: &id, Kind: preflight.ReferenceProperty, Path: &path}
}

// UnknownProp returns a property reference at path whose value preflight
// cannot evaluate for reason.
func UnknownProp(path, reason string) Reference {
	return Reference{Kind: preflight.ReferenceProperty, Path: &path, Unknown: &Unknown{Reason: reason}}
}

// Respond returns the result the engine computes for the deployment PUT body
// at deployment with operations. It panics if body is not a valid input.
func Respond(deployment string, body []byte, operations []Operation) Result {
	input, err := preflight.ParseInput(body)
	if err != nil {
		panic(err)
	}
	scope := deployment[:strings.Index(strings.ToLower(deployment), "/providers/")]
	result := Result{
		InputDigest: input.Digest, SecureParameterNames: input.SecureParameterNames, Complete: !hasUnknown(operations),
		Deployment: Deployment{ID: deployment, Scope: scope, Operations: operations},
	}
	result.Seal()
	return result
}

// Seal recomputes ExpansionDigest over Deployment.
func (r *Result) Seal() {
	data, err := json.Marshal(r.Deployment)
	if err != nil {
		panic(err)
	}
	if r.ExpansionDigest, err = preflight.Digest(data); err != nil {
		panic(err)
	}
}

func hasUnknown(operations []Operation) bool {
	for _, op := range operations {
		if op.Unknown != nil || hasUnknown(op.Children) {
			return true
		}
		for _, ref := range op.References {
			if ref.Unknown != nil {
				return true
			}
		}
	}
	return false
}

// Request is a preflight request the server received.
type Request struct {
	Method      string
	Path        string
	Query       string
	ContentType string
	Body        []byte
	// AzureMetadata is every AzureMetadataHeader value, or nil.
	AzureMetadata []string
}

// Server is a fake deployment engine. Handle writes each response.
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	requests []Request
	handle   func(w http.ResponseWriter, req Request)
}

// NewServer starts a fake engine that answers with handle. It stops at the end
// of the test.
func NewServer(t *testing.T, handle func(w http.ResponseWriter, req Request)) *Server {
	s := &Server{handle: handle}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req := Request{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, ContentType: r.Header.Get("Content-Type"), Body: body,
			AzureMetadata: r.Header.Values("X-Radius-Azure-Metadata")}
		s.mu.Lock()
		s.requests = append(s.requests, req)
		s.mu.Unlock()
		s.handle(w, req)
	}))
	t.Cleanup(s.Close)
	return s
}

// Requests returns the requests received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// JSON writes status and value as an application/json response.
func JSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// InvalidDeployment writes the engine's 400 response with detail code.
func InvalidDeployment(w http.ResponseWriter, code string) {
	JSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
		"code": "InvalidDeployment", "message": "invalid", "details": []any{map[string]any{"code": code, "message": "invalid"}},
	}})
}

// AzureMetadataRequired writes the engine's 400 response asking for the Azure
// metadata of pairs, each a subscription and resource group name.
func AzureMetadataRequired(w http.ResponseWriter, pairs ...[2]string) {
	targets := make([]any, 0, len(pairs))
	for _, pair := range pairs {
		targets = append(targets, map[string]any{"subscriptionId": pair[0], "resourceGroupName": pair[1]})
	}
	JSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
		"code": "InvalidDeployment", "message": "invalid", "details": []any{map[string]any{
			"code": "AzureMetadataRequired", "message": "invalid",
			"additionalInfo": []any{map[string]any{"type": "RadiusAzureMetadataTargets", "info": map[string]any{"version": 1, "targets": targets}}},
		}},
	}})
}

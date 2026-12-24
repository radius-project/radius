/*
Copyright 2026 The Radius Authors.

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

// Package adapter is UCP's side of the Cloud Provider Protocol: a cloudresource.Handler for each type a plugin
// serves, which calls the plugin. UCP's engine, worker, and records use it as they use an in-process handler, so a
// cloud served by a plugin needs no code in UCP.
package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/radius-project/radius/pkg/cloudprovider/protocol"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// Credentials returns the credential to send on a call in scope, or nil when none is registered.
type Credentials func(ctx context.Context, scope cloudresource.Scope) (*protocol.Credential, error)

// Plugin is a connected plugin and what it described.
type Plugin struct {
	Server   protocol.Server
	Describe *protocol.DescribeResponse
}

// Connect asks the plugin what it serves, and checks that it speaks this protocol version.
func Connect(ctx context.Context, server protocol.Server) (*Plugin, error) {
	described, err := server.Describe(ctx, &protocol.DescribeRequest{ProtocolVersion: protocol.Version})
	if err != nil {
		return nil, err
	}
	if described.ProtocolVersion != protocol.Version {
		return nil, fmt.Errorf("the cloud provider speaks protocol %q, and UCP speaks %q", described.ProtocolVersion, protocol.Version)
	}
	if described.Plane.Type == "" || len(described.Plane.ScopeSegments) == 0 {
		return nil, fmt.Errorf("the cloud provider describes no plane type or scope")
	}
	return &Plugin{Server: server, Describe: described}, nil
}

// Plane returns the cloudresource.Plane of the plugin, whose handlers call it.
func (p *Plugin) Plane(credentials Credentials, fingerprintKey func() (*cloudresource.FingerprintKey, error)) (*cloudresource.Plane, error) {
	types := []*cloudresource.Type{}
	for _, info := range p.Describe.Types {
		schema := &cloudresource.Schema{}
		if err := json.Unmarshal(info.Schema, schema); err != nil {
			return nil, fmt.Errorf("the cloud provider described a schema UCP can't read: %w", err)
		}
		types = append(types, &cloudresource.Type{Schema: schema, Handler: &Handler{
			server: p.Server, schema: schema, options: info.Options.Options(), capabilities: info.Capabilities, credentials: credentials,
		}})
	}
	registry, err := cloudresource.NewRegistry(types...)
	if err != nil {
		return nil, err
	}
	display := p.Describe.Plane.DisplayName
	if display == "" {
		display = strings.ToUpper(p.Describe.Plane.Type)
	}
	return &cloudresource.Plane{
		Type:           p.Describe.Plane.Type,
		DisplayName:    display,
		ScopeSegments:  slices.Clone(p.Describe.Plane.ScopeSegments),
		Registry:       registry,
		FingerprintKey: fingerprintKey,
	}, nil
}

// Handler is a cloudresource.Handler that calls a plugin. It implements the optional Validator, Resetter, and Finder
// too, and answers them itself for a type whose plugin doesn't implement them.
type Handler struct {
	server       protocol.Server
	schema       *cloudresource.Schema
	options      cloudresource.Options
	capabilities protocol.Capabilities
	credentials  Credentials
}

var (
	_ cloudresource.Handler   = (*Handler)(nil)
	_ cloudresource.Validator = (*Handler)(nil)
	_ cloudresource.Resetter  = (*Handler)(nil)
	_ cloudresource.Finder    = (*Handler)(nil)
)

// TypeName returns the type the handler serves.
func (h *Handler) TypeName() string { return h.schema.TypeName }

// Options returns the options the plugin described.
func (h *Handler) Options() cloudresource.Options { return h.options }

func (h *Handler) target(ctx context.Context, scope cloudresource.Scope) (protocol.Target, error) {
	target := protocol.Target{TypeName: h.schema.TypeName, Scope: protocol.ScopeOf(scope)}
	if h.credentials != nil {
		credential, err := h.credentials(ctx, scope)
		if err != nil {
			return target, err
		}
		target.Credential = credential
	}
	return target, nil
}

// Read calls the plugin's Read.
func (h *Handler) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	target, err := h.target(ctx, scope)
	if err != nil {
		return nil, err
	}
	response, err := h.server.Read(ctx, &protocol.ReadRequest{Target: target, Identifier: identifier})
	if err != nil {
		return nil, err
	}
	if response.Error != nil {
		return nil, response.Error.Err()
	}
	return response.Properties, nil
}

func started(response *protocol.StartedResponse, err error) (cloudresource.Started, error) {
	if err != nil {
		return cloudresource.Started{}, err
	}
	if response.Error != nil {
		return cloudresource.Started{}, response.Error.Err()
	}
	return cloudresource.Started{Identifier: response.Identifier, Token: response.Token}, nil
}

func (h *Handler) createRequest(ctx context.Context, request cloudresource.CreateRequest) (*protocol.CreateRequest, error) {
	target, err := h.target(ctx, request.Scope)
	if err != nil {
		return nil, err
	}
	return &protocol.CreateRequest{Target: target, Identifier: request.Identifier, Properties: request.Properties, ClientToken: request.ClientToken, FromRecord: request.FromRecord}, nil
}

// Create calls the plugin's Create.
func (h *Handler) Create(ctx context.Context, request cloudresource.CreateRequest) (cloudresource.Started, error) {
	r, err := h.createRequest(ctx, request)
	if err != nil {
		return cloudresource.Started{}, err
	}
	return started(h.server.Create(ctx, r))
}

// Update calls the plugin's Update.
func (h *Handler) Update(ctx context.Context, request cloudresource.UpdateRequest) (cloudresource.Started, error) {
	target, err := h.target(ctx, request.Scope)
	if err != nil {
		return cloudresource.Started{}, err
	}
	patch, err := json.Marshal(request.Patch)
	if err != nil {
		return cloudresource.Started{}, err
	}
	return started(h.server.Update(ctx, &protocol.UpdateRequest{
		Target: target, Identifier: request.Identifier, Current: request.Current, Desired: request.Desired, Patch: patch, Token: request.Token,
	}))
}

// Delete calls the plugin's Delete.
func (h *Handler) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) (cloudresource.Started, error) {
	target, err := h.target(ctx, scope)
	if err != nil {
		return cloudresource.Started{}, err
	}
	return started(h.server.Delete(ctx, &protocol.IdentifierRequest{Target: target, Identifier: identifier}))
}

// Reset calls the plugin's Reset, or fails when the plugin has none for the type.
func (h *Handler) Reset(ctx context.Context, scope cloudresource.Scope, identifier string) (cloudresource.Started, error) {
	if !h.capabilities.Reset {
		return cloudresource.Started{}, fmt.Errorf("the cloud provider can't reset %s", h.schema.TypeName)
	}
	target, err := h.target(ctx, scope)
	if err != nil {
		return cloudresource.Started{}, err
	}
	return started(h.server.Reset(ctx, &protocol.IdentifierRequest{Target: target, Identifier: identifier}))
}

// List calls the plugin's List.
func (h *Handler) List(ctx context.Context, scope cloudresource.Scope) ([]cloudresource.Resource, error) {
	target, err := h.target(ctx, scope)
	if err != nil {
		return nil, err
	}
	response, err := h.server.List(ctx, &protocol.ListRequest{Target: target})
	if err != nil {
		return nil, err
	}
	if response.Error != nil {
		return nil, response.Error.Err()
	}
	out := []cloudresource.Resource{}
	for _, r := range response.Resources {
		out = append(out, cloudresource.Resource{Identifier: r.Identifier, Properties: r.Properties})
	}
	return out, nil
}

// Progress calls the plugin's Progress.
func (h *Handler) Progress(ctx context.Context, request cloudresource.ProgressRequest) (cloudresource.Progress, error) {
	target, err := h.target(ctx, request.Scope)
	if err != nil {
		return cloudresource.Progress{}, err
	}
	response, err := h.server.Progress(ctx, &protocol.ProgressRequest{
		Target: target, Identifier: request.Identifier, Operation: string(request.Operation), Token: request.Token, Since: request.Since,
	})
	if err != nil {
		return cloudresource.Progress{}, err
	}
	if response.Error != nil {
		return cloudresource.Progress{}, response.Error.Err()
	}
	return cloudresource.Progress{
		Done: response.Done, Failure: response.Failure.Failure(), Identifier: response.Identifier, State: response.State, Waiting: response.Waiting,
	}, nil
}

// Validate calls the plugin's Validate, when it has one for the type.
func (h *Handler) Validate(properties map[string]any) error {
	if !h.capabilities.Validate {
		return nil
	}
	response, err := h.server.Validate(context.Background(), &protocol.ValidateRequest{TypeName: h.schema.TypeName, Properties: properties})
	if err != nil {
		return err
	}
	return response.Error.Err()
}

// Find calls the plugin's Find, or fails when the plugin has none for the type.
func (h *Handler) Find(ctx context.Context, request cloudresource.CreateRequest) (string, error) {
	if !h.capabilities.Find {
		return "", fmt.Errorf("the cloud provider can't search for %s", h.schema.TypeName)
	}
	r, err := h.createRequest(ctx, request)
	if err != nil {
		return "", err
	}
	response, err := h.server.Find(ctx, r)
	if err != nil {
		return "", err
	}
	if response.Error != nil {
		return "", response.Error.Err()
	}
	return response.Identifier, nil
}

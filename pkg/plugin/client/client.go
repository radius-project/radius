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

// Package client is UCP's side of the plugin protocol: a cloudresource.Handler for each type a plugin serves, which
// calls the plugin over gRPC. UCP's engine, worker, and records use it as they would any handler, so a plugin's cloud
// needs no code in UCP.
//
// The connection is made when a call needs it and comes back by itself after the plugin restarts. Every call has a
// deadline, and a plugin that is down fails only its own cloud's calls, with a message that says so.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/radius-project/radius/pkg/plugin/protocol"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// CallTimeout is the deadline of each call to a plugin. A plugin that waits for a busy cloud gives up before it.
var CallTimeout = 60 * time.Second

// Conn is a connection to a plugin.
type Conn struct {
	cc     *grpc.ClientConn
	client protocol.PluginClient

	// Name is the cloud's name in messages, such as GCP, and Target the plugin's address.
	Name   string
	Target string
}

// Dial returns a connection to the plugin at target, such as plugin-gcp.radius-system:50051. It doesn't wait for the
// plugin: the connection is made when a call needs it, and remade after the plugin restarts.
func Dial(target string, name string) (*Conn, error) {
	cc, err := grpc.NewClient(target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: 200 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 5 * time.Second},
			MinConnectTimeout: 5 * time.Second,
		}))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the %s plugin at %s: %w", name, target, err)
	}
	return &Conn{cc: cc, client: protocol.NewPluginClient(cc), Name: name, Target: target}, nil
}

// Close closes the connection.
func (c *Conn) Close() error { return c.cc.Close() }

// Describe asks the plugin what it serves, and checks that it speaks this protocol version. Like GetType, it waits
// within CallTimeout for the plugin to be reachable, since install calls it right after the plugin's pod starts.
func (c *Conn) Describe(ctx context.Context) (*protocol.DescribeResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	response, err := c.client.Describe(ctx, &protocol.DescribeRequest{ProtocolVersion: protocol.Version}, grpc.WaitForReady(true))
	if err != nil {
		return nil, c.transportError(err)
	}
	if response.GetProtocolVersion() != protocol.Version {
		return nil, fmt.Errorf("the plugin at %s speaks protocol %q, and Radius speaks %q", c.Target, response.GetProtocolVersion(), protocol.Version)
	}
	return response, nil
}

// GetType asks the plugin for one type.
func (c *Conn) GetType(ctx context.Context, name string) (*protocol.Type, error) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	t, err := c.client.GetType(ctx, &protocol.GetTypeRequest{Name: name}, grpc.WaitForReady(true))
	if err != nil {
		return nil, c.transportError(err)
	}
	return t, nil
}

// transportError says the plugin couldn't be reached or didn't answer in time. It isn't a verdict on the call: a
// start call's outcome is then unknown, and a progress step is tried again.
func (c *Conn) transportError(err error) error {
	switch status.Code(err) {
	case codes.Unavailable:
		return &cloudresource.Unreachable{Err: fmt.Errorf("the %s plugin isn't reachable at %s. Check that its pod is running in radius-system: %w", c.Name, c.Target, err)}
	case codes.DeadlineExceeded:
		return fmt.Errorf("the %s plugin at %s didn't answer within %s: %w", c.Name, c.Target, CallTimeout, err)
	}
	return fmt.Errorf("the call to the %s plugin at %s failed: %w", c.Name, c.Target, err)
}

// SignIn is what a call to the cloud signs in with: a header, such as Authorization or X-Auth-Token, with its value,
// and the credential's fields that its kind sends the plugin, if any.
type SignIn struct {
	Header string
	Value  string
	Fields map[string]string
}

// AuthFunc returns what a call to the cloud signs in with in scope.
type AuthFunc func(ctx context.Context, scope cloudresource.Scope) (SignIn, error)

// Handler calls a plugin for one type.
type Handler struct {
	conn    *Conn
	schema  *cloudresource.Schema
	options cloudresource.Options
	auth    AuthFunc
}

var (
	_ cloudresource.Handler = (*Handler)(nil)
	_ cloudresource.Finder  = (*Handler)(nil)
)

// NewHandler returns the handler of a type the plugin described.
func NewHandler(conn *Conn, schema *cloudresource.Schema, options cloudresource.Options, auth AuthFunc) *Handler {
	return &Handler{conn: conn, schema: schema, options: options, auth: auth}
}

// TypeName returns the type the handler serves.
func (h *Handler) TypeName() string { return h.schema.TypeName }

// Options returns the options the plugin described.
func (h *Handler) Options() cloudresource.Options { return h.options }

// call returns the call message of scope, with the header the plugin signs in to the cloud with, and a context
// with the call's deadline.
func (h *Handler) call(ctx context.Context, scope cloudresource.Scope) (context.Context, context.CancelFunc, *protocol.Call, error) {
	call := &protocol.Call{TypeName: h.schema.TypeName, Scope: protocol.ScopeOf(scope)}
	if properties := cloudresource.RadiusOnly(ctx); len(properties) > 0 {
		var err error
		if call.RadiusOnlyJson, err = json.Marshal(properties); err != nil {
			return ctx, func() {}, nil, err
		}
	}
	if h.auth != nil {
		signIn, err := h.auth(ctx, scope)
		if err != nil {
			return ctx, func() {}, nil, &cloudresource.CredentialError{Err: err}
		}
		call.AuthHeader, call.AccessToken, call.CredentialFields = signIn.Header, signIn.Value, signIn.Fields
	}
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	return ctx, cancel, call, nil
}

// Read calls the plugin's Read. A resource the plugin says doesn't exist is cloudresource.ErrNotFound; one with no
// properties is an empty map.
func (h *Handler) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	ctx, cancel, call, err := h.call(ctx, scope)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := h.conn.client.Read(ctx, &protocol.ReadRequest{Call: call, Identifier: identifier})
	if err != nil {
		return nil, h.conn.transportError(err)
	}
	if err := response.GetError().Err(); err != nil {
		return nil, err
	}
	if !response.GetExists() {
		return nil, cloudresource.ErrNotFound
	}
	return protocol.Unmarshal(response.GetPropertiesJson())
}

// List calls the plugin's List.
func (h *Handler) List(ctx context.Context, scope cloudresource.Scope) ([]cloudresource.Resource, error) {
	ctx, cancel, call, err := h.call(ctx, scope)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := h.conn.client.List(ctx, &protocol.ListRequest{Call: call})
	if err != nil {
		return nil, h.conn.transportError(err)
	}
	if err := response.GetError().Err(); err != nil {
		return nil, err
	}
	out := []cloudresource.Resource{}
	for _, r := range response.GetResources() {
		properties, err := protocol.Unmarshal(r.GetPropertiesJson())
		if err != nil {
			return nil, err
		}
		out = append(out, cloudresource.Resource{Identifier: r.GetIdentifier(), Properties: properties})
	}
	return out, nil
}

// started returns what a start call returned. An identifier the cloud assigned is returned with an error too.
func (h *Handler) started(response *protocol.StepResponse, err error) (cloudresource.Started, error) {
	if err != nil {
		return cloudresource.Started{}, h.conn.transportError(err)
	}
	return cloudresource.Started{Identifier: response.GetIdentifier(), Token: response.GetNextStep()}, response.GetError().Err()
}

// Create calls the plugin's Create.
func (h *Handler) Create(ctx context.Context, request cloudresource.CreateRequest) (cloudresource.Started, error) {
	ctx, cancel, call, err := h.call(ctx, request.Scope)
	if err != nil {
		return cloudresource.Started{}, err
	}
	defer cancel()
	properties, err := protocol.Marshal(request.Properties)
	if err != nil {
		return cloudresource.Started{}, err
	}
	return h.started(h.conn.client.Create(ctx, &protocol.CreateRequest{
		Call: call, Identifier: request.Identifier, PropertiesJson: properties, RequestKey: request.ClientToken, FromRecord: request.FromRecord,
	}))
}

// Update calls the plugin's Update.
func (h *Handler) Update(ctx context.Context, request cloudresource.UpdateRequest) (cloudresource.Started, error) {
	ctx, cancel, call, err := h.call(ctx, request.Scope)
	if err != nil {
		return cloudresource.Started{}, err
	}
	defer cancel()
	current, err := protocol.Marshal(request.Current)
	if err != nil {
		return cloudresource.Started{}, err
	}
	desired, err := protocol.Marshal(request.Desired)
	if err != nil {
		return cloudresource.Started{}, err
	}
	patch, err := json.Marshal(request.Patch)
	if err != nil {
		return cloudresource.Started{}, err
	}
	return h.started(h.conn.client.Update(ctx, &protocol.UpdateRequest{
		Call: call, Identifier: request.Identifier, CurrentJson: current, DesiredJson: desired, PatchJson: patch, RequestKey: request.Token,
	}))
}

// Delete calls the plugin's Delete.
func (h *Handler) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) (cloudresource.Started, error) {
	ctx, cancel, call, err := h.call(ctx, scope)
	if err != nil {
		return cloudresource.Started{}, err
	}
	defer cancel()
	return h.started(h.conn.client.Delete(ctx, &protocol.DeleteRequest{Call: call, Identifier: identifier}))
}

// Progress calls the plugin's Progress with the saved step.
func (h *Handler) Progress(ctx context.Context, request cloudresource.ProgressRequest) (cloudresource.Progress, error) {
	ctx, cancel, call, err := h.call(ctx, request.Scope)
	if err != nil {
		return cloudresource.Progress{}, err
	}
	defer cancel()
	response, err := h.conn.client.Progress(ctx, &protocol.ProgressRequest{
		Call: call, Identifier: request.Identifier, Operation: protocol.OperationOf(request.Operation),
		Step: request.Token, RequestKey: request.RequestKey, Since: timestamppb.New(request.Since),
	})
	if err != nil {
		return cloudresource.Progress{}, h.conn.transportError(err)
	}
	progress := cloudresource.Progress{
		Done: response.GetDone(), Next: response.GetNextStep(), Identifier: response.GetIdentifier(),
		State: response.GetState(), Waiting: response.GetWaiting(),
	}
	if err := response.GetError().Err(); err != nil {
		var failure *cloudresource.Failure
		if errors.As(err, &failure) && response.GetDone() {
			progress.Failure = failure
			return progress, nil
		}
		return progress, err
	}
	return progress, nil
}

// Find calls the plugin's Find.
func (h *Handler) Find(ctx context.Context, request cloudresource.CreateRequest) (string, error) {
	ctx, cancel, call, err := h.call(ctx, request.Scope)
	if err != nil {
		return "", err
	}
	defer cancel()
	properties, err := protocol.Marshal(request.Properties)
	if err != nil {
		return "", err
	}
	message := &protocol.FindRequest{Call: call, PropertiesJson: properties, RequestKey: request.ClientToken}
	if !request.IntentAt.IsZero() {
		message.IntentAt = timestamppb.New(request.IntentAt)
	}
	response, err := h.conn.client.Find(ctx, message)
	if err != nil {
		return "", h.conn.transportError(err)
	}
	if err := response.GetError().Err(); err != nil {
		return "", err
	}
	return response.GetIdentifier(), nil
}

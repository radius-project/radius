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

// Package server is a plugin's side of the protocol: it builds the types from the plugin's files, serves each with
// the REST handler or with Go code the plugin registers, and answers Radius's calls. It saves nothing: Radius keeps
// every step, so the plugin can stop and start at any time.
//
// A plugin with only files runs cmd/plugin. A plugin with Go code registers handlers in init functions of its code/
// package, and rad cloud publish builds them into the same binary:
//
//	func init() {
//		server.Register("GCP.Compute/Instance", func(schema *rest.Schema, client *rest.Client) cloudresource.Handler {
//			return &instance{rest: rest.NewHandler(schema, client)}
//		})
//	}
package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"sort"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/protocol"
	"github.com/radius-project/radius/pkg/plugin/rest"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/wI2L/jsondiff"
)

const (
	// EnvDir is the folder of the plugin's files. Default /plugin/files.
	EnvDir = "RADIUS_PLUGIN_DIR"

	// EnvPort is the port the plugin serves on. Default 50051.
	EnvPort = "RADIUS_PLUGIN_PORT"

	// EnvCloudEndpoint, when set, sends the cloud's calls there instead, such as to a fake. Never set it for a real
	// cloud.
	EnvCloudEndpoint = "RADIUS_PLUGIN_CLOUD_ENDPOINT"

	// EnvIncludeUntested, when true, serves types that have no test too. rad cloud test --live sets it, to record one.
	EnvIncludeUntested = "RADIUS_PLUGIN_INCLUDE_UNTESTED"

	// DefaultPort is the port a plugin serves on.
	DefaultPort = 50051

	// DefaultDir is where a plugin's image holds its files.
	DefaultDir = "/plugin/files"
)

// HandlerFunc makes the handler of a type that needs Go code. It gets the type's schema and the REST client, so it
// can wrap the REST handler and add only what files can't say.
type HandlerFunc func(schema *rest.Schema, client *rest.Client) cloudresource.Handler

var (
	registeredMu sync.Mutex
	registered   = map[string]HandlerFunc{}
)

// Register registers Go code for a type. A plugin's code/ package calls it from init.
func Register(typeName string, f HandlerFunc) {
	registeredMu.Lock()
	defer registeredMu.Unlock()
	registered[strings.ToLower(typeName)] = f
}

// Options configure a plugin.
type Options struct {
	// Dir is the folder of the plugin's files.
	Dir string

	// Endpoint, when set, sends the cloud's calls there, such as to a fake.
	Endpoint string

	// Handlers are Go code for types, by type name, in addition to the registered ones.
	Handlers map[string]HandlerFunc

	// Logf logs each call. nil means no logs.
	Logf func(format string, args ...any)

	// IncludeUntested serves types that have no test too, for tests of Radius itself.
	IncludeUntested bool
}

// Plugin serves a plugin's types.
type Plugin struct {
	protocol.UnimplementedPluginServer

	plugin   *folder.Plugin
	types    map[string]*cloudresource.Type
	untested []string
	logf     func(format string, args ...any)
}

var _ protocol.PluginServer = (*Plugin)(nil)

// New builds the plugin's types from its files. A type with no test is left out, so Radius never installs it.
func New(options Options) (*Plugin, error) {
	repo, err := folder.Load(options.Dir)
	if err != nil {
		return nil, err
	}
	built, err := repo.Build()
	if err != nil {
		return nil, err
	}
	tests, err := repo.Tests()
	if err != nil {
		return nil, err
	}
	untested := []string{}
	if !options.IncludeUntested {
		built, untested = built.WithoutUntested(tests)
	}
	client := &rest.Client{Endpoint: options.Endpoint, CloudName: built.DisplayName, Auth: rest.ContextAuth}
	p := &Plugin{plugin: built, types: map[string]*cloudresource.Type{}, untested: untested, logf: options.Logf}
	registeredMu.Lock()
	code := map[string]HandlerFunc{}
	for k, v := range registered {
		code[k] = v
	}
	registeredMu.Unlock()
	for k, v := range options.Handlers {
		code[strings.ToLower(k)] = v
	}
	for _, s := range built.Types {
		var handler cloudresource.Handler = rest.NewHandler(s, client)
		if f := code[strings.ToLower(s.TypeName)]; f != nil {
			handler = f(s, client)
		} else if s.API.Host == "" {
			return nil, fmt.Errorf("the type %s has no API calls, so the plugin needs Go code that registers it", s.TypeName)
		}
		p.types[strings.ToLower(s.TypeName)] = &cloudresource.Type{Schema: &s.Schema, Handler: handler}
	}
	return p, nil
}

// Plugin returns what the plugin serves.
func (p *Plugin) Plugin() *folder.Plugin { return p.plugin }

// Untested returns the types the plugin left out because they have no test.
func (p *Plugin) Untested() []string { return p.untested }

// Serve answers calls on listener until it closes.
func (p *Plugin) Serve(listener net.Listener) error {
	server := grpc.NewServer()
	protocol.RegisterPluginServer(server, p)
	healthpb.RegisterHealthServer(server, health.NewServer())
	return server.Serve(listener)
}

// Main runs the plugin in its pod: it reads its files from EnvDir and serves on EnvPort.
func Main() {
	dir := os.Getenv(EnvDir)
	if dir == "" {
		dir = DefaultDir
	}
	p, err := New(Options{Dir: dir, Endpoint: os.Getenv(EnvCloudEndpoint), IncludeUntested: os.Getenv(EnvIncludeUntested) == "true", Logf: log.Printf})
	if err != nil {
		log.Fatalf("failed to start the plugin: %v", err)
	}
	port := os.Getenv(EnvPort)
	if port == "" {
		port = fmt.Sprint(DefaultPort)
	}
	listener, err := net.Listen("tcp", ":"+port)
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}
	if endpoint := os.Getenv(EnvCloudEndpoint); endpoint != "" {
		log.Printf("sending the cloud's calls to %s", endpoint)
	}
	log.Printf("the %s plugin serves protocol %s on %s with %d types (%d left out with no test)", p.plugin.DisplayName, protocol.Version, listener.Addr(), len(p.types), len(p.untested))
	if err := p.Serve(listener); err != nil {
		log.Fatal(err)
	}
}

func (p *Plugin) log(method string, call *protocol.Call, identifier string, err *protocol.Error) {
	if p.logf == nil {
		return
	}
	outcome := "ok"
	if err != nil {
		outcome = err.GetKind().String() + ": " + err.GetMessage()
	}
	p.logf("%s %s %s: %s", method, call.GetTypeName(), identifier, outcome)
}

// handler returns the handler of a call's type, and the context the call signs in with.
func (p *Plugin) handler(ctx context.Context, call *protocol.Call) (context.Context, cloudresource.Handler, *protocol.Error) {
	t := p.types[strings.ToLower(call.GetTypeName())]
	if t == nil {
		return ctx, nil, &protocol.Error{Kind: protocol.ErrorKind_ERROR_KIND_FAILURE, Message: fmt.Sprintf("the %s plugin has no type %s", p.plugin.DisplayName, call.GetTypeName()), ClientError: true, Outcome: protocol.Outcome_OUTCOME_REJECTED}
	}
	return callContext(ctx, call), t.Handler, nil
}

// callContext returns the context of a call: the header and the credential's fields to sign in with, and the resource's
// Radius-only properties.
func callContext(ctx context.Context, call *protocol.Call) context.Context {
	if call.GetAccessToken() != "" {
		ctx = rest.WithAuth(ctx, call.GetAuthHeader(), call.GetAccessToken())
	}
	if len(call.GetCredentialFields()) > 0 {
		ctx = rest.WithCredentialFields(ctx, call.GetCredentialFields())
	}
	if len(call.GetRadiusOnlyJson()) > 0 {
		properties := map[string]any{}
		_ = json.Unmarshal(call.GetRadiusOnlyJson(), &properties)
		ctx = cloudresource.WithRadiusOnly(ctx, properties)
	}
	return ctx
}

// Describe returns the plugin's settings and the names and digests of its types.
func (p *Plugin) Describe(ctx context.Context, request *protocol.DescribeRequest) (*protocol.DescribeResponse, error) {
	credentials, err := json.Marshal(p.plugin.Credentials)
	if err != nil {
		return nil, err
	}
	settings := &protocol.Settings{
		Name: p.plugin.Name, DisplayName: p.plugin.DisplayName, Namespace: p.plugin.Namespace,
		ScopeSegments: p.plugin.Scope, ConsoleUrl: p.plugin.ConsoleURL, CredentialsJson: credentials,
	}
	if tf := p.plugin.Terraform; tf != nil {
		settings.Terraform = &protocol.Terraform{Source: tf.Source, Version: tf.Version, Config: tf.Config}
	}
	response := &protocol.DescribeResponse{ProtocolVersion: protocol.Version, Settings: settings}
	names := []string{}
	for k := range p.types {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, key := range names {
		t, err := p.typeMessage(key)
		if err != nil {
			return nil, err
		}
		response.Types = append(response.Types, &protocol.TypeSummary{Name: p.types[key].Schema.TypeName, Digest: t.GetDigest()})
	}
	return response, nil
}

// GetType returns one type's schema and options.
func (p *Plugin) GetType(ctx context.Context, request *protocol.GetTypeRequest) (*protocol.Type, error) {
	key := strings.ToLower(request.GetName())
	if p.types[key] == nil {
		return nil, status.Errorf(codes.NotFound, "the %s plugin has no type %s", p.plugin.DisplayName, request.GetName())
	}
	return p.typeMessage(key)
}

// typeMessage returns the message of a type, with the digest of its schema and options.
func (p *Plugin) typeMessage(key string) (*protocol.Type, error) {
	t := p.types[key]
	data, err := json.Marshal(p.plugin.Type(t.Schema.TypeName))
	if err != nil {
		return nil, err
	}
	options := protocol.OptionsOf(t.Handler.Options())
	optionsJSON, err := proto.MarshalOptions{Deterministic: true}.Marshal(options)
	if err != nil {
		return nil, err
	}
	sum := sha256.New()
	sum.Write(data)
	sum.Write(optionsJSON)
	return &protocol.Type{SchemaJson: data, Options: options, Digest: hex.EncodeToString(sum.Sum(nil))}, nil
}

// Read reads a resource.
func (p *Plugin) Read(ctx context.Context, request *protocol.ReadRequest) (*protocol.ReadResponse, error) {
	ctx, h, perr := p.handler(ctx, request.GetCall())
	if perr != nil {
		return &protocol.ReadResponse{Error: perr}, nil
	}
	properties, err := h.Read(ctx, request.GetCall().GetScope().ToScope(), request.GetIdentifier())
	switch {
	case err == nil:
		data, err := protocol.Marshal(properties)
		if err != nil {
			return nil, err
		}
		return &protocol.ReadResponse{Exists: true, PropertiesJson: data}, nil
	case protocol.ErrorOf(err).GetKind() == protocol.ErrorKind_ERROR_KIND_NOT_FOUND:
		return &protocol.ReadResponse{Exists: false}, nil
	}
	perr = protocol.ErrorOf(err)
	p.log("Read", request.GetCall(), request.GetIdentifier(), perr)
	return &protocol.ReadResponse{Error: perr}, nil
}

// List lists the resources of a type in a scope.
func (p *Plugin) List(ctx context.Context, request *protocol.ListRequest) (*protocol.ListResponse, error) {
	ctx, h, perr := p.handler(ctx, request.GetCall())
	if perr != nil {
		return &protocol.ListResponse{Error: perr}, nil
	}
	resources, err := h.List(ctx, request.GetCall().GetScope().ToScope())
	if err != nil {
		return &protocol.ListResponse{Error: protocol.ErrorOf(err)}, nil
	}
	response := &protocol.ListResponse{}
	for _, r := range resources {
		data, err := protocol.Marshal(r.Properties)
		if err != nil {
			return nil, err
		}
		response.Resources = append(response.Resources, &protocol.Resource{Identifier: r.Identifier, PropertiesJson: data})
	}
	return response, nil
}

// started returns the response of a start call. The identifier is kept with an error.
func (p *Plugin) started(method string, call *protocol.Call, identifier string, started cloudresource.Started, err error) *protocol.StepResponse {
	perr := protocol.ErrorOf(err)
	p.log(method, call, identifier, perr)
	return &protocol.StepResponse{NextStep: started.Token, Identifier: started.Identifier, Error: perr}
}

// Create takes the first step of a create.
func (p *Plugin) Create(ctx context.Context, request *protocol.CreateRequest) (*protocol.StepResponse, error) {
	ctx, h, perr := p.handler(ctx, request.GetCall())
	if perr != nil {
		return &protocol.StepResponse{Error: perr}, nil
	}
	properties, err := protocol.Unmarshal(request.GetPropertiesJson())
	if err != nil {
		return nil, err
	}
	s, err := h.Create(ctx, cloudresource.CreateRequest{
		Scope: request.GetCall().GetScope().ToScope(), Identifier: request.GetIdentifier(), Properties: properties,
		ClientToken: request.GetRequestKey(), FromRecord: request.GetFromRecord(),
	})
	return p.started("Create", request.GetCall(), request.GetIdentifier(), s, err), nil
}

// Update takes the first step of an update.
func (p *Plugin) Update(ctx context.Context, request *protocol.UpdateRequest) (*protocol.StepResponse, error) {
	ctx, h, perr := p.handler(ctx, request.GetCall())
	if perr != nil {
		return &protocol.StepResponse{Error: perr}, nil
	}
	current, err := protocol.Unmarshal(request.GetCurrentJson())
	if err != nil {
		return nil, err
	}
	desired, err := protocol.Unmarshal(request.GetDesiredJson())
	if err != nil {
		return nil, err
	}
	patch := jsondiff.Patch{}
	if len(request.GetPatchJson()) > 0 {
		if err := json.Unmarshal(request.GetPatchJson(), &patch); err != nil {
			return nil, err
		}
	}
	s, err := h.Update(ctx, cloudresource.UpdateRequest{
		Scope: request.GetCall().GetScope().ToScope(), Identifier: request.GetIdentifier(),
		Current: current, Desired: desired, Patch: patch, Token: request.GetRequestKey(),
	})
	return p.started("Update", request.GetCall(), request.GetIdentifier(), s, err), nil
}

// Delete takes the first step of a delete.
func (p *Plugin) Delete(ctx context.Context, request *protocol.DeleteRequest) (*protocol.StepResponse, error) {
	ctx, h, perr := p.handler(ctx, request.GetCall())
	if perr != nil {
		return &protocol.StepResponse{Error: perr}, nil
	}
	s, err := h.Delete(ctx, request.GetCall().GetScope().ToScope(), request.GetIdentifier())
	return p.started("Delete", request.GetCall(), request.GetIdentifier(), s, err), nil
}

// Progress takes the next step of an operation.
func (p *Plugin) Progress(ctx context.Context, request *protocol.ProgressRequest) (*protocol.StepResponse, error) {
	ctx, h, perr := p.handler(ctx, request.GetCall())
	if perr != nil {
		return &protocol.StepResponse{Error: perr}, nil
	}
	since := request.GetSince().AsTime()
	if request.GetSince() == nil {
		since = timestamppb.Now().AsTime()
	}
	progress, err := h.Progress(ctx, cloudresource.ProgressRequest{
		Scope: request.GetCall().GetScope().ToScope(), Identifier: request.GetIdentifier(),
		Operation: request.GetOperation().ToOperation(), Token: request.GetStep(), RequestKey: request.GetRequestKey(), Since: since,
	})
	if err != nil {
		perr := protocol.ErrorOf(err)
		p.log("Progress", request.GetCall(), request.GetIdentifier(), perr)
		return &protocol.StepResponse{Error: perr}, nil
	}
	response := &protocol.StepResponse{Done: progress.Done, NextStep: progress.Next, Identifier: progress.Identifier, State: progress.State, Waiting: progress.Waiting}
	if progress.Failure != nil {
		response.Error = protocol.ErrorOf(progress.Failure)
	}
	if progress.Done || progress.Next != "" {
		p.log("Progress", request.GetCall(), request.GetIdentifier(), response.Error)
	}
	return response, nil
}

// Find looks for the resource a create made when Radius lost its reply.
func (p *Plugin) Find(ctx context.Context, request *protocol.FindRequest) (*protocol.FindResponse, error) {
	ctx, h, perr := p.handler(ctx, request.GetCall())
	if perr != nil {
		return &protocol.FindResponse{Error: perr}, nil
	}
	finder, ok := h.(cloudresource.Finder)
	if !ok {
		return &protocol.FindResponse{Error: &protocol.Error{Message: fmt.Sprintf("the %s plugin can't look for a %s by its properties", p.plugin.DisplayName, request.GetCall().GetTypeName())}}, nil
	}
	properties, err := protocol.Unmarshal(request.GetPropertiesJson())
	if err != nil {
		return nil, err
	}
	request2 := cloudresource.CreateRequest{Scope: request.GetCall().GetScope().ToScope(), Properties: properties, ClientToken: request.GetRequestKey(), FromRecord: true}
	if request.GetIntentAt() != nil {
		request2.IntentAt = request.GetIntentAt().AsTime()
	}
	identifier, err := finder.Find(ctx, request2)
	perr = protocol.ErrorOf(err)
	p.log("Find", request.GetCall(), identifier, perr)
	return &protocol.FindResponse{Identifier: identifier, Error: perr}, nil
}

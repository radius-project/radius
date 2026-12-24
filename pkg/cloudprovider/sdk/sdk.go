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

// Package sdk is the cloud provider SDK: what a provider's main package calls to serve the Cloud Provider Protocol
// from its manifest, its type schemas, and the hooks of the few types the generic REST handler can't serve alone.
//
//	//go:embed cloud.yaml types
//	var files embed.FS
//
//	func main() { sdk.Main(sdk.Options{Files: files}) }
package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/wI2L/jsondiff"
	"google.golang.org/grpc"

	"github.com/radius-project/radius/pkg/cloudprovider/manifest"
	"github.com/radius-project/radius/pkg/cloudprovider/protocol"
	"github.com/radius-project/radius/pkg/cloudprovider/sdk/auth"
	"github.com/radius-project/radius/pkg/cloudprovider/sdk/rest"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

// Environment variables a provider reads, so the same image runs against the cloud or a fake.
const (
	// EnvPort is the port to serve the protocol on. Default: the manifest's provider.port.
	EnvPort = "RADIUS_CLOUD_PORT"

	// EnvEndpoint replaces https://{host} of every API call, such as http://stackit-fake:8080.
	EnvEndpoint = "RADIUS_CLOUD_ENDPOINT"

	// EnvTokenURL replaces every jwtBearer token URL.
	EnvTokenURL = "RADIUS_CLOUD_TOKEN_URL"

	// EnvStaticToken is the token of a call that has no credential, such as a fake's.
	EnvStaticToken = "RADIUS_CLOUD_STATIC_TOKEN"
)

// Options configure a provider.
type Options struct {
	// Files holds cloud.yaml and the manifest's types directory.
	Files fs.FS

	// Hooks are the generic REST handler's hooks, by type name.
	Hooks map[string]rest.Hooks

	// Handlers replace the generic REST handler for a type, by type name, for a type it can't serve.
	Handlers map[string]func(schema *rest.Schema, client *rest.Client) cloudresource.Handler

	// Endpoint, TokenURL, and StaticToken override the environment variables, for tests.
	Endpoint    string
	TokenURL    string
	StaticToken string
}

// Provider serves the protocol for one cloud.
type Provider struct {
	manifest *manifest.Manifest
	types    map[string]*cloudresource.Type
	names    []string
}

var _ protocol.Server = (*Provider)(nil)

// New creates a provider from its files.
func New(options Options) (*Provider, error) {
	data, err := fs.ReadFile(options.Files, manifest.FileName)
	if err != nil {
		return nil, err
	}
	m, err := manifest.Parse(data)
	if err != nil {
		return nil, err
	}
	schemas, err := rest.LoadFS(options.Files, m.Types)
	if err != nil {
		return nil, err
	}
	endpoint := firstOf(options.Endpoint, os.Getenv(EnvEndpoint))
	client := &rest.Client{
		Endpoint:  endpoint,
		CloudName: m.DisplayName,
		Tokens: &auth.Tokens{
			Manifest: m,
			Ambient:  firstOf(options.StaticToken, os.Getenv(EnvStaticToken)),
			TokenURL: firstOf(options.TokenURL, os.Getenv(EnvTokenURL)),
		},
	}
	p := &Provider{manifest: m, types: map[string]*cloudresource.Type{}}
	for key, s := range schemas {
		if !strings.HasPrefix(s.TypeName, m.Namespace+".") {
			return nil, fmt.Errorf("the type %s is not in the namespace %s", s.TypeName, m.Namespace)
		}
		var handler cloudresource.Handler = rest.NewHandler(s, client, options.Hooks[s.TypeName])
		if custom := options.Handlers[s.TypeName]; custom != nil {
			handler = custom(s, client)
		}
		p.types[key] = &cloudresource.Type{Schema: &s.Schema, Handler: handler}
		p.names = append(p.names, key)
	}
	sort.Strings(p.names)
	return p, nil
}

// Manifest returns the provider's manifest.
func (p *Provider) Manifest() *manifest.Manifest { return p.manifest }

// Main serves the provider on the port EnvPort or the manifest gives, and exits when serving fails.
func Main(options Options) {
	p, err := New(options)
	if err != nil {
		log.Fatalf("failed to start the cloud provider: %v", err)
	}
	port := p.manifest.Provider.Port
	if v := os.Getenv(EnvPort); v != "" {
		if port, err = strconv.Atoi(v); err != nil {
			log.Fatalf("%s is not a port: %v", EnvPort, err)
		}
	}
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}
	log.Printf("the %s cloud provider serves protocol %s on %s with %d types", p.manifest.DisplayName, protocol.Version, listener.Addr(), len(p.types))
	if err := p.Serve(listener); err != nil {
		log.Fatal(err)
	}
}

// Serve serves the protocol on listener.
func (p *Provider) Serve(listener net.Listener) error {
	server := grpc.NewServer(grpc.UnaryInterceptor(logCalls))
	protocol.Register(server, p)
	return server.Serve(listener)
}

func logCalls(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	response, err := handler(ctx, req)
	method := info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]
	if method != "Describe" {
		typeName := ""
		if t, ok := req.(interface{ GetTypeName() string }); ok {
			typeName = t.GetTypeName()
		}
		log.Printf("%s %s", method, typeName)
	}
	return response, err
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// Describe returns the plane and the types.
func (p *Provider) Describe(ctx context.Context, request *protocol.DescribeRequest) (*protocol.DescribeResponse, error) {
	response := &protocol.DescribeResponse{
		ProtocolVersion: protocol.Version,
		Plane: protocol.Plane{
			Type:            p.manifest.Name,
			DisplayName:     p.manifest.DisplayName,
			ScopeSegments:   p.manifest.Scope,
			CredentialKinds: p.manifest.CredentialKinds(),
			ConsoleURL:      p.manifest.ConsoleURL,
		},
	}
	if tf := p.manifest.Terraform; tf != nil && tf.Source != "" {
		response.Plane.Terraform = &protocol.Terraform{Source: tf.Source, Version: tf.Version, Config: tf.Config}
	}
	for _, key := range p.names {
		t := p.types[key]
		schema, err := json.Marshal(t.Schema)
		if err != nil {
			return nil, err
		}
		_, validates := t.Handler.(cloudresource.Validator)
		_, resets := t.Handler.(cloudresource.Resetter)
		_, finds := t.Handler.(cloudresource.Finder)
		response.Types = append(response.Types, protocol.TypeInfo{
			Schema:       schema,
			Options:      protocol.OptionsOf(t.Handler.Options()),
			Capabilities: protocol.Capabilities{Validate: validates, Reset: resets, Find: finds},
		})
	}
	return response, nil
}

// handler returns the handler of a call's type, and a context with the call's credential.
func (p *Provider) handler(ctx context.Context, target protocol.Target) (context.Context, cloudresource.Handler, *protocol.Error) {
	t := p.types[strings.ToLower(target.TypeName)]
	if t == nil {
		return ctx, nil, &protocol.Error{Kind: protocol.ErrorFailure, Message: fmt.Sprintf("the %s provider has no type %s", p.manifest.DisplayName, target.TypeName), ClientError: true, Outcome: int(cloudresource.OutcomeRejected)}
	}
	return auth.WithCredential(ctx, target.Credential), t.Handler, nil
}

func startedResponse(started cloudresource.Started, err error) (*protocol.StartedResponse, error) {
	return &protocol.StartedResponse{Identifier: started.Identifier, Token: started.Token, Error: protocol.ErrorOf(err)}, nil
}

func (p *Provider) Read(ctx context.Context, r *protocol.ReadRequest) (*protocol.ReadResponse, error) {
	ctx, h, perr := p.handler(ctx, r.Target)
	if perr != nil {
		return &protocol.ReadResponse{Error: perr}, nil
	}
	properties, err := h.Read(ctx, r.Scope.Scope(), r.Identifier)
	return &protocol.ReadResponse{Properties: properties, Error: protocol.ErrorOf(err)}, nil
}

func (p *Provider) Create(ctx context.Context, r *protocol.CreateRequest) (*protocol.StartedResponse, error) {
	ctx, h, perr := p.handler(ctx, r.Target)
	if perr != nil {
		return &protocol.StartedResponse{Error: perr}, nil
	}
	return startedResponse(h.Create(ctx, createRequest(r)))
}

func createRequest(r *protocol.CreateRequest) cloudresource.CreateRequest {
	return cloudresource.CreateRequest{Scope: r.Scope.Scope(), Identifier: r.Identifier, Properties: r.Properties, ClientToken: r.ClientToken, FromRecord: r.FromRecord}
}

func (p *Provider) Update(ctx context.Context, r *protocol.UpdateRequest) (*protocol.StartedResponse, error) {
	ctx, h, perr := p.handler(ctx, r.Target)
	if perr != nil {
		return &protocol.StartedResponse{Error: perr}, nil
	}
	patch := jsondiff.Patch{}
	if len(r.Patch) > 0 {
		if err := json.Unmarshal(r.Patch, &patch); err != nil {
			return &protocol.StartedResponse{Error: &protocol.Error{Kind: protocol.ErrorFailure, Message: "the update's patch is not a JSON Patch: " + err.Error(), Outcome: int(cloudresource.OutcomeRejected)}}, nil
		}
	}
	return startedResponse(h.Update(ctx, cloudresource.UpdateRequest{
		Scope: r.Scope.Scope(), Identifier: r.Identifier, Current: r.Current, Desired: r.Desired, Patch: patch, Token: r.Token,
	}))
}

func (p *Provider) Delete(ctx context.Context, r *protocol.IdentifierRequest) (*protocol.StartedResponse, error) {
	ctx, h, perr := p.handler(ctx, r.Target)
	if perr != nil {
		return &protocol.StartedResponse{Error: perr}, nil
	}
	return startedResponse(h.Delete(ctx, r.Scope.Scope(), r.Identifier))
}

func (p *Provider) Reset(ctx context.Context, r *protocol.IdentifierRequest) (*protocol.StartedResponse, error) {
	ctx, h, perr := p.handler(ctx, r.Target)
	if perr != nil {
		return &protocol.StartedResponse{Error: perr}, nil
	}
	resetter, ok := h.(cloudresource.Resetter)
	if !ok {
		return &protocol.StartedResponse{Error: &protocol.Error{Kind: protocol.ErrorOther, Message: "the type can't be reset"}}, nil
	}
	return startedResponse(resetter.Reset(ctx, r.Scope.Scope(), r.Identifier))
}

func (p *Provider) List(ctx context.Context, r *protocol.ListRequest) (*protocol.ListResponse, error) {
	ctx, h, perr := p.handler(ctx, r.Target)
	if perr != nil {
		return &protocol.ListResponse{Error: perr}, nil
	}
	resources, err := h.List(ctx, r.Scope.Scope())
	response := &protocol.ListResponse{Error: protocol.ErrorOf(err)}
	for _, resource := range resources {
		response.Resources = append(response.Resources, protocol.Resource{Identifier: resource.Identifier, Properties: resource.Properties})
	}
	return response, nil
}

func (p *Provider) Progress(ctx context.Context, r *protocol.ProgressRequest) (*protocol.ProgressResponse, error) {
	ctx, h, perr := p.handler(ctx, r.Target)
	if perr != nil {
		return &protocol.ProgressResponse{Error: perr}, nil
	}
	progress, err := h.Progress(ctx, cloudresource.ProgressRequest{
		Scope: r.Scope.Scope(), Identifier: r.Identifier, Operation: cloudresource.Operation(r.Operation), Token: r.Token, Since: r.Since,
	})
	if err != nil {
		return &protocol.ProgressResponse{Error: protocol.ErrorOf(err)}, nil
	}
	return &protocol.ProgressResponse{
		Done: progress.Done, Failure: protocol.FailureOf(progress.Failure), Identifier: progress.Identifier, State: progress.State, Waiting: progress.Waiting,
	}, nil
}

func (p *Provider) Validate(ctx context.Context, r *protocol.ValidateRequest) (*protocol.ErrorResponse, error) {
	_, h, perr := p.handler(ctx, protocol.Target{TypeName: r.TypeName})
	if perr != nil {
		return &protocol.ErrorResponse{Error: perr}, nil
	}
	if validator, ok := h.(cloudresource.Validator); ok {
		return &protocol.ErrorResponse{Error: protocol.ErrorOf(validator.Validate(r.Properties))}, nil
	}
	return &protocol.ErrorResponse{}, nil
}

func (p *Provider) Find(ctx context.Context, r *protocol.CreateRequest) (*protocol.FindResponse, error) {
	ctx, h, perr := p.handler(ctx, r.Target)
	if perr != nil {
		return &protocol.FindResponse{Error: perr}, nil
	}
	finder, ok := h.(cloudresource.Finder)
	if !ok {
		return &protocol.FindResponse{Error: &protocol.Error{Kind: protocol.ErrorOther, Message: "the type can't be searched"}}, nil
	}
	identifier, err := finder.Find(ctx, createRequest(r))
	return &protocol.FindResponse{Identifier: identifier, Error: protocol.ErrorOf(err)}, nil
}

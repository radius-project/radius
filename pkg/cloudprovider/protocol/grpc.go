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

package protocol

import (
	"context"
	"encoding/json"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
)

// codecName is the gRPC content-subtype of the protocol's JSON codec.
const codecName = "json"

func init() {
	encoding.RegisterCodec(jsonCodec{})
}

type jsonCodec struct{}

func (jsonCodec) Marshal(v any) ([]byte, error)      { return json.Marshal(v) }
func (jsonCodec) Unmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }
func (jsonCodec) Name() string                       { return codecName }

// Server is what a plugin implements to serve the protocol.
type Server interface {
	Describe(ctx context.Context, request *DescribeRequest) (*DescribeResponse, error)
	Read(ctx context.Context, request *ReadRequest) (*ReadResponse, error)
	Create(ctx context.Context, request *CreateRequest) (*StartedResponse, error)
	Update(ctx context.Context, request *UpdateRequest) (*StartedResponse, error)
	Delete(ctx context.Context, request *IdentifierRequest) (*StartedResponse, error)
	Reset(ctx context.Context, request *IdentifierRequest) (*StartedResponse, error)
	List(ctx context.Context, request *ListRequest) (*ListResponse, error)
	Progress(ctx context.Context, request *ProgressRequest) (*ProgressResponse, error)
	Validate(ctx context.Context, request *ValidateRequest) (*ErrorResponse, error)
	Find(ctx context.Context, request *CreateRequest) (*FindResponse, error)
}

// method returns the descriptor of a unary method that decodes a Req and calls call.
func method[Req any, Resp any](name string, call func(Server, context.Context, *Req) (*Resp, error)) grpc.MethodDesc {
	return grpc.MethodDesc{
		MethodName: name,
		Handler: func(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
			request := new(Req)
			if err := dec(request); err != nil {
				return nil, err
			}
			if interceptor == nil {
				return call(srv.(Server), ctx, request)
			}
			info := &grpc.UnaryServerInfo{Server: srv, FullMethod: "/" + ServiceName + "/" + name}
			return interceptor(ctx, request, info, func(ctx context.Context, req any) (any, error) {
				return call(srv.(Server), ctx, req.(*Req))
			})
		},
	}
}

// ServiceDesc is the gRPC service descriptor of the protocol.
var ServiceDesc = grpc.ServiceDesc{
	ServiceName: ServiceName,
	HandlerType: (*Server)(nil),
	Methods: []grpc.MethodDesc{
		method("Describe", Server.Describe),
		method("Read", Server.Read),
		method("Create", Server.Create),
		method("Update", Server.Update),
		method("Delete", Server.Delete),
		method("Reset", Server.Reset),
		method("List", Server.List),
		method("Progress", Server.Progress),
		method("Validate", Server.Validate),
		method("Find", Server.Find),
	},
	Metadata: "radius/cloudprovider/v1",
}

// Register registers a plugin's Server with a gRPC server.
func Register(s *grpc.Server, server Server) {
	s.RegisterService(&ServiceDesc, server)
}

// Client calls a plugin.
type Client struct {
	conn *grpc.ClientConn
}

// Dial returns a client of the plugin at target, such as stackit-provider.radius-system:50051. The connection is
// lazy: Dial doesn't wait for the plugin.
func Dial(target string) (*Client, error) {
	conn, err := grpc.NewClient(target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.CallContentSubtype(codecName)))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the cloud provider at %s: %w", target, err)
	}
	return &Client{conn: conn}, nil
}

// Close closes the connection.
func (c *Client) Close() error {
	return c.conn.Close()
}

func invoke[Resp any](ctx context.Context, c *Client, name string, request any) (*Resp, error) {
	response := new(Resp)
	if err := c.conn.Invoke(ctx, "/"+ServiceName+"/"+name, request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) Describe(ctx context.Context, r *DescribeRequest) (*DescribeResponse, error) {
	return invoke[DescribeResponse](ctx, c, "Describe", r)
}

func (c *Client) Read(ctx context.Context, r *ReadRequest) (*ReadResponse, error) {
	return invoke[ReadResponse](ctx, c, "Read", r)
}

func (c *Client) Create(ctx context.Context, r *CreateRequest) (*StartedResponse, error) {
	return invoke[StartedResponse](ctx, c, "Create", r)
}

func (c *Client) Update(ctx context.Context, r *UpdateRequest) (*StartedResponse, error) {
	return invoke[StartedResponse](ctx, c, "Update", r)
}

func (c *Client) Delete(ctx context.Context, r *IdentifierRequest) (*StartedResponse, error) {
	return invoke[StartedResponse](ctx, c, "Delete", r)
}

func (c *Client) Reset(ctx context.Context, r *IdentifierRequest) (*StartedResponse, error) {
	return invoke[StartedResponse](ctx, c, "Reset", r)
}

func (c *Client) List(ctx context.Context, r *ListRequest) (*ListResponse, error) {
	return invoke[ListResponse](ctx, c, "List", r)
}

func (c *Client) Progress(ctx context.Context, r *ProgressRequest) (*ProgressResponse, error) {
	return invoke[ProgressResponse](ctx, c, "Progress", r)
}

func (c *Client) Validate(ctx context.Context, r *ValidateRequest) (*ErrorResponse, error) {
	return invoke[ErrorResponse](ctx, c, "Validate", r)
}

func (c *Client) Find(ctx context.Context, r *CreateRequest) (*FindResponse, error) {
	return invoke[FindResponse](ctx, c, "Find", r)
}

var _ Server = (*Client)(nil)

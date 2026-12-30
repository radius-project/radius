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


package client

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/radius-project/radius/pkg/plugin/protocol"
)

type describer struct {
	protocol.UnimplementedPluginServer
}

func (describer) Describe(context.Context, *protocol.DescribeRequest) (*protocol.DescribeResponse, error) {
	return &protocol.DescribeResponse{ProtocolVersion: protocol.Version}, nil
}

// Install describes a plugin right after its pod starts, so Describe waits for the plugin to be reachable.
func Test_Describe_WaitsForThePlugin(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	conn, err := Dial(address, "test")
	require.NoError(t, err)
	defer conn.Close()

	server := grpc.NewServer()
	protocol.RegisterPluginServer(server, describer{})
	defer server.Stop()
	go func() {
		time.Sleep(500 * time.Millisecond)
		listener, err := net.Listen("tcp", address)
		if err == nil {
			_ = server.Serve(listener)
		}
	}()

	_, err = conn.Describe(context.Background())
	require.NoError(t, err)
}

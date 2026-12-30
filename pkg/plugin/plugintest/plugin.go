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

package plugintest

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/radius-project/radius/pkg/plugin/build"
	"github.com/radius-project/radius/pkg/plugin/folder"
	"github.com/radius-project/radius/pkg/plugin/server"
)

// StartPlugin runs the plugin of the repo in dir, with its cloud's calls sent to cloudEndpoint, and returns its
// address. A plugin with only files runs in process. One with Go code is built and runs as its own process, as it
// does in its pod.
func StartPlugin(ctx context.Context, dir string, cloudEndpoint string) (string, func(), error) {
	if build.HasCode(dir) {
		return startProcess(ctx, dir, cloudEndpoint)
	}
	return startInProcess(server.Options{Dir: dir, Endpoint: cloudEndpoint})
}

func startInProcess(options server.Options) (string, func(), error) {
	p, err := server.New(options)
	if err != nil {
		return "", nil, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	go func() { _ = p.Serve(listener) }()
	return listener.Addr().String(), func() { _ = listener.Close() }, nil
}

func startProcess(ctx context.Context, dir string, cloudEndpoint string) (string, func(), error) {
	tmp, err := os.MkdirTemp("", "rad-cloud-plugin-*")
	if err != nil {
		return "", nil, err
	}
	binary := filepath.Join(tmp, "plugin")
	repo, err := folder.Load(dir)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return "", nil, err
	}
	if err := build.Binary(ctx, dir, repo.Cloud.Name, runtime.GOOS, runtime.GOARCH, binary); err != nil {
		_ = os.RemoveAll(tmp)
		return "", nil, err
	}
	address, stop, err := startBinary(binary, dir, cloudEndpoint)
	return address, func() { stop(); _ = os.RemoveAll(tmp) }, err
}

// startBinary runs a plugin's binary on the files in dir, and waits until it serves.
func startBinary(binary string, dir string, cloudEndpoint string, env ...string) (string, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", func() {}, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	abs, _ := filepath.Abs(dir)
	cmd := exec.Command(binary)
	cmd.Env = append(append(os.Environ(), server.EnvDir+"="+abs, fmt.Sprintf("%s=%d", server.EnvPort, port), server.EnvCloudEndpoint+"="+cloudEndpoint), env...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		return "", func() {}, err
	}
	stop := func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	address := fmt.Sprintf("127.0.0.1:%d", port)
	for deadline := time.Now().Add(20 * time.Second); ; {
		conn, err := net.Dial("tcp", address)
		if err == nil {
			_ = conn.Close()
			return address, stop, nil
		}
		if time.Now().After(deadline) {
			stop()
			return "", func() {}, fmt.Errorf("the plugin didn't start: %w", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

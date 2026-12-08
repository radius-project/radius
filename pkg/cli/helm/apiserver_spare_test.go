//go:build !windows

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

package helm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The API server tests in this package run one at a time, because they set KUBECONFIG, and starting an API server
// takes a few seconds. So while a test runs, the server for the next test starts in the background. Each test
// still gets its own new server, and stops it when it ends.
var spareAPIServer struct {
	mu    sync.Mutex
	ready <-chan startedAPIServer
}

type startedAPIServer struct {
	environment *envtest.Environment
	config      *rest.Config
	err         error
}

// startAPIServer starts a private API server. It never uses an existing cluster, whatever the environment says.
func startAPIServer() startedAPIServer {
	useExistingCluster := false
	environment := &envtest.Environment{UseExistingCluster: &useExistingCluster}
	config, err := startEnvironment(environment)
	return startedAPIServer{environment: environment, config: config, err: err}
}

// startEnvironment starts environment, and stops it if the start fails. envtest returns some errors, such as a
// default namespace that does not appear in time, after etcd and kube-apiserver are already running.
func startEnvironment(environment *envtest.Environment) (*rest.Config, error) {
	config, err := environment.Start()
	if err != nil {
		return nil, errors.Join(err, environment.Stop())
	}
	return config, nil
}

// takeAPIServer returns the server that was started in the background, or starts one, and then starts the next one.
func takeAPIServer() startedAPIServer {
	spareAPIServer.mu.Lock()
	defer spareAPIServer.mu.Unlock()

	var server startedAPIServer
	if spareAPIServer.ready != nil {
		server = <-spareAPIServer.ready
	} else {
		server = startAPIServer()
	}
	ready := make(chan startedAPIServer, 1)
	go func() { ready <- startAPIServer() }()
	spareAPIServer.ready = ready
	return server
}

// stopSpareAPIServer stops the server that no test took. If a test panics or the run times out, TestMain does not
// run, so the spare server keeps running, as the server of the test that timed out already does.
func stopSpareAPIServer() error {
	spareAPIServer.mu.Lock()
	defer spareAPIServer.mu.Unlock()

	if spareAPIServer.ready == nil {
		return nil
	}
	server := <-spareAPIServer.ready
	spareAPIServer.ready = nil
	if server.err != nil {
		return nil
	}
	return server.environment.Stop()
}

func TestMain(m *testing.M) {
	code := m.Run()
	if err := stopSpareAPIServer(); err != nil {
		fmt.Fprintf(os.Stderr, "stopping the spare test API server: %v\n", err)
		code = 1
	}
	os.Exit(code) //nolint:forbidigo // This is OK inside the TestMain function.
}

func TestStartEnvironmentStopsAfterFailedStart(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Run make test or set KUBEBUILDER_ASSETS to run the isolated API-server regression.")
	}
	useExistingCluster := false
	// Installing CRDs from a missing path fails after etcd and kube-apiserver are running.
	environment := &envtest.Environment{
		UseExistingCluster:    &useExistingCluster,
		CRDDirectoryPaths:     []string{filepath.Join(t.TempDir(), "missing")},
		ErrorIfCRDPathMissing: true,
	}
	t.Cleanup(func() { _ = environment.Stop() })
	_, err := startEnvironment(environment)
	require.ErrorContains(t, err, "unable to install CRDs")

	client, err := kubernetes.NewForConfig(environment.Config)
	require.NoError(t, err)
	_, err = client.Discovery().ServerVersion()
	require.Error(t, err, "the API server must be stopped after a failed start")
}

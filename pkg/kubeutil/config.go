/*
Copyright 2023 The Radius Authors.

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

package kubeutil

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// DefaultServerBurst is the default number of queries per second for server.
	DefaultServerQPS float32 = 200.0
	// DefaultServerBurst is the default number of queries k8sclient handles concurrently for server.
	DefaultServerBurst int = 200

	// DefaultCLIQPS is the default number of queries per second for CLI.
	DefaultCLIQPS float32 = 50.0
	// DefaultCLIBurst is the default number of queries k8sclient handles concurrently for CLI.
	DefaultCLIBurst int = 100

	// TargetKubeconfigEnvVar is the environment variable that points at a kubeconfig
	// file for an external target cluster. When set, Radius deploys application
	// resources (both recipe-provisioned and directly-rendered output resources) to
	// that cluster instead of the control-plane cluster it runs on. This is the
	// multi-cluster v1 contract; the kubeconfig is supplied (and refreshed) out of
	// band by the workflow that mounts it.
	TargetKubeconfigEnvVar = "RADIUS_TARGET_KUBECONFIG"
)

// ConfigOptions is custom options to configure kubernetes client config.
type ConfigOptions struct {
	ConfigFilePath string
	QPS            float32
	Burst          int
	ContextName    string
}

func buildConfigOptions(options *ConfigOptions) *ConfigOptions {
	if options == nil {
		options = &ConfigOptions{}
	}

	if options.ConfigFilePath == "" {
		options.ConfigFilePath = clientcmd.RecommendedHomeFile
	}

	return options
}

// LoadConfigFile loads the Kubernetes config file from the given path, or will load the default
// config from the home directory if no path is provided.
func LoadConfigFile(configFilePath string) (*api.Config, error) {
	if configFilePath == "" {
		configFilePath = clientcmd.RecommendedHomeFile
	}

	return clientcmd.LoadFromFile(configFilePath)
}

// ApplyQPSAndBurst sets the QPS and Burst values on config when they are greater than zero. The
// RADIUS_QPS_AND_BURST environment variable overrides each value that is set.
func ApplyQPSAndBurst(config *rest.Config, qps float32, burst int) {
	if qps > 0.0 {
		if envQPS := os.Getenv("RADIUS_QPS_AND_BURST"); envQPS != "" {
			if parsedQPS, err := strconv.ParseFloat(envQPS, 32); err == nil {
				qps = float32(parsedQPS)
			}
		}
		config.QPS = qps
	}

	if burst > 0 {
		if envBurst := os.Getenv("RADIUS_QPS_AND_BURST"); envBurst != "" {
			if parsedBurst, err := strconv.Atoi(envBurst); err == nil {
				burst = parsedBurst
			}
		}
		config.Burst = burst
	}
}

// NewClientConfig builds a Kubernetes client config from either in-cluster or local configuration, and sets the QPS and
// Burst values if provided. It returns an error if the config cannot be built.
func NewClientConfig(options *ConfigOptions) (*rest.Config, error) {
	options = buildConfigOptions(options)

	var config *rest.Config
	var err error

	config, err = rest.InClusterConfig()
	if errors.Is(err, rest.ErrNotInCluster) {
		config, err = NewClientConfigFromLocal(options)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, fmt.Errorf("failed to initialize Kubernetes client config: %w", err)
	}

	ApplyQPSAndBurst(config, options.QPS, options.Burst)
	return config, nil
}

// NewClientConfigFromLocal builds a Kubernetes client config from a ConfigOptions instance, loading the config file from the
// ConfigFilePath and setting the QPS and Burst values if specified. It returns an error if the config file cannot be loaded
// or the client config cannot be initialized.
func NewClientConfigFromLocal(options *ConfigOptions) (*rest.Config, error) {
	options = buildConfigOptions(options)

	cfg, err := LoadConfigFile(options.ConfigFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Kubernetes client config: %w", err)
	}

	contextName := options.ContextName
	if contextName == "" {
		contextName = cfg.CurrentContext
	}

	merged, err := clientcmd.NewNonInteractiveClientConfig(*cfg, contextName, nil, nil).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Kubernetes client config: %w", err)
	}

	ApplyQPSAndBurst(merged, options.QPS, options.Burst)
	return merged, nil
}

// NewClientConfigForTargetCluster builds a Kubernetes client config from the
// kubeconfig file at kubeconfigPath, using its current context and the server
// QPS/Burst defaults. It is used to target an external cluster (for example an
// AKS or EKS cluster) when the Radius control plane runs on a separate cluster.
func NewClientConfigForTargetCluster(kubeconfigPath string) (*rest.Config, error) {
	return NewClientConfigFromLocal(&ConfigOptions{
		ConfigFilePath: kubeconfigPath,
		QPS:            DefaultServerQPS,
		Burst:          DefaultServerBurst,
	})
}

// DeploymentTargetRuntimeClient returns the controller-runtime client that
// application resources (including the application namespace) should be created
// with. It returns controlPlane unchanged unless RADIUS_TARGET_KUBECONFIG is set,
// in which case it builds a runtime client for the external cluster named by that
// kubeconfig. This keeps application namespaces on the same cluster the
// application's resources deploy to, so in multi-cluster mode the control-plane
// cluster is not populated with per-application namespaces.
func DeploymentTargetRuntimeClient(controlPlane runtimeclient.Client) (runtimeclient.Client, error) {
	targetKubeconfigPath := os.Getenv(TargetKubeconfigEnvVar)
	if targetKubeconfigPath == "" {
		return controlPlane, nil
	}

	targetConfig, err := NewClientConfigForTargetCluster(targetKubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load target kubeconfig from %s=%q: %w", TargetKubeconfigEnvVar, targetKubeconfigPath, err)
	}

	return NewRuntimeClient(targetConfig)
}

// TargetClusterDefaultNamespace returns the namespace that application resources
// should default to on the deployment-target cluster when the environment does
// not specify one. When RADIUS_TARGET_KUBECONFIG is set, it is the namespace
// pinned by that kubeconfig's current context (an operator may scope the target
// credential to a namespace); otherwise, or when the context pins no namespace or
// the kubeconfig cannot be read, it falls back to "default", which exists on every
// Kubernetes cluster.
func TargetClusterDefaultNamespace() string {
	return KubeconfigDefaultNamespace(os.Getenv(TargetKubeconfigEnvVar))
}

// KubeconfigDefaultNamespace returns the namespace pinned by the current context
// of the kubeconfig at path, or "default" when path is empty, the kubeconfig
// cannot be read, or its current context pins no namespace.
func KubeconfigDefaultNamespace(path string) string {
	const fallback = "default"

	if path == "" {
		return fallback
	}

	cfg, err := LoadConfigFile(path)
	if err != nil {
		return fallback
	}

	if kubeContext, ok := cfg.Contexts[cfg.CurrentContext]; ok && kubeContext != nil && kubeContext.Namespace != "" {
		return kubeContext.Namespace
	}

	return fallback
}

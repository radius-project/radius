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

package kubernetes

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/radius-project/radius/pkg/kubeutil"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

// loadCLIConfig loads the kubeconfig for the rad CLI. Like kubectl and Helm, it merges the files listed in KUBECONFIG,
// or it loads ~/.kube/config when KUBECONFIG is not set, and it skips missing files. It returns an error when the
// merged kubeconfig is empty.
func loadCLIConfig() (*api.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := rules.Load()
	if err != nil {
		return nil, err
	}

	if api.IsConfigEmpty(cfg) {
		return nil, noUsableKubeconfigError(rules)
	}

	return cfg, nil
}

// unnamedKubeContext is what ResolveKubeContext returns when the kubeconfig selects no current context. A flag value
// cannot contain a NUL byte, so it never names a kubeconfig context.
const unnamedKubeContext = "\x00unnamed"

// ResolveKubeContext captures the current context when contextName is omitted. Callers must
// pass the result to every step of a command so a current-context switch cannot retarget it.
// When the kubeconfig selects no context, the result keeps client-go's default target, such as
// the in-cluster fallback, and IsUnnamedKubeContext reports true for it.
func ResolveKubeContext(contextName string) (string, error) {
	if contextName != "" {
		return contextName, nil
	}
	config, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		return "", fmt.Errorf("failed to resolve kubeconfig context: %w", err)
	}
	if config.CurrentContext == "" {
		return unnamedKubeContext, nil
	}
	return config.CurrentContext, nil
}

// IsUnnamedKubeContext reports whether kubeContext names no kubeconfig context, either because it is empty or because
// ResolveKubeContext found no current context.
func IsUnnamedKubeContext(kubeContext string) bool {
	return kubeContext == "" || kubeContext == unnamedKubeContext
}

// KubeContextName returns the kubeconfig context name that kubeContext selects, or "" when it names none.
func KubeContextName(kubeContext string) string {
	if kubeContext == unnamedKubeContext {
		return ""
	}
	return kubeContext
}

// SelectKubeContext returns the context name a client config should use for kubeContext, like KubeContextName.
// For the unnamed value from ResolveKubeContext, client-go would use whatever current context the kubeconfig
// selects when the config loads, so SelectKubeContext fails if the kubeconfig now selects one. A context chosen
// after the command started then cannot retarget it.
func SelectKubeContext(kubeContext string) (string, error) {
	return selectKubeContext(clientcmd.NewDefaultClientConfigLoadingRules(), kubeContext)
}

func selectKubeContext(rules *clientcmd.ClientConfigLoadingRules, kubeContext string) (string, error) {
	if kubeContext != unnamedKubeContext {
		return kubeContext, nil
	}
	config, err := rules.Load()
	if err != nil {
		return "", fmt.Errorf("failed to resolve kubeconfig context: %w", err)
	}
	if config.CurrentContext != "" {
		return "", fmt.Errorf("the kubeconfig selected no current context when this command started, but now selects %q; rerun the command, and pass --kubecontext to choose the cluster", config.CurrentContext)
	}
	return "", nil
}

// NewCLIClientConfig builds a Kubernetes client config for the rad CLI with the CLI QPS and Burst defaults. It selects
// the kubeconfig files the same way as loadCLIConfig and uses contextName, or the current context when contextName is
// empty.
//
// Inside a pod, client-go uses the pod's service account when the only problem with the kubeconfig is that no cluster
// server is selected. That includes an empty kubeconfig and a kubeconfig with no current context. A kubeconfig that
// selects a cluster server always wins. Helm does the same, so rad and Helm use the same cluster and credentials.
// Outside a pod, Helm falls back to http://localhost:8080 in those cases, and NewCLIClientConfig returns an error.
func NewCLIClientConfig(contextName string) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	contextName, err := selectKubeContext(rules, contextName)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Kubernetes client config: %w", err)
	}
	config, err := newCLIClientConfigLoader(rules, contextName).ClientConfig()
	if clientcmd.IsEmptyConfig(err) {
		// Keep client-go's error when kubeconfig files exist but no context is selected.
		if raw, loadErr := rules.Load(); loadErr == nil && api.IsConfigEmpty(raw) {
			err = noUsableKubeconfigError(rules)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Kubernetes client config: %w", err)
	}

	kubeutil.ApplyQPSAndBurst(config, kubeutil.DefaultCLIQPS, kubeutil.DefaultCLIBurst)
	return config, nil
}

// newCLIClientConfigLoader resolves kubeconfig files and contexts the same way as kubectl and Helm, including the
// service account fallback that NewCLIClientConfig describes.
func newCLIClientConfigLoader(rules *clientcmd.ClientConfigLoadingRules, contextName string) clientcmd.ClientConfig {
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{CurrentContext: contextName})
}

func noUsableKubeconfigError(rules *clientcmd.ClientConfigLoadingRules) error {
	return fmt.Errorf("no usable kubeconfig found (checked: %s)", strings.Join(rules.GetLoadingPrecedence(), string(filepath.ListSeparator)))
}

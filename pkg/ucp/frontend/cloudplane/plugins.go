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

package cloudplane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/radius-project/radius/pkg/cloudprovider/adapter"
	"github.com/radius-project/radius/pkg/cloudprovider/protocol"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/ucp"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
	"github.com/radius-project/radius/pkg/ucp/frontend/controller/credentials"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// ConnectTimeout is how long UCP waits at startup for a plugin to answer Describe. A plugin that doesn't answer in
// time gets no plane until UCP restarts, and UCP serves the others.
var ConnectTimeout = 2 * time.Minute

// DefaultCredentialName is the credential UCP sends on a plane's calls.
const DefaultCredentialName = "default"

// Providers returns the plugins the config lists, including those in its directory.
func Providers(config ucp.CloudProvidersConfig) ([]ucp.CloudProviderConfig, error) {
	providers := append([]ucp.CloudProviderConfig{}, config.Providers...)
	if config.Directory == "" {
		return providers, nil
	}
	entries, err := os.ReadDir(config.Directory)
	if errors.Is(err, os.ErrNotExist) {
		return providers, nil
	} else if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		// A ConfigMap mount holds each key as a link next to ..data and other hidden entries.
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(config.Directory, entry.Name()))
		if err != nil {
			return nil, err
		}
		p := ucp.CloudProviderConfig{}
		if err := yaml.Unmarshal(data, &p); err != nil {
			return nil, fmt.Errorf("failed to read the cloud provider %s: %w", entry.Name(), err)
		}
		providers = append(providers, p)
	}
	return providers, nil
}

// Initialize connects to every plugin the config lists and sets options.CloudPlanes, unless it is set already. The
// server calls it before the frontend and backend start, so both use the same planes.
func Initialize(ctx context.Context, options *ucp.Options) error {
	if options.CloudPlanes != nil {
		return nil
	}
	logger := ucplog.FromContextOrDiscard(ctx)
	providers, err := Providers(options.Config.CloudProviders)
	if err != nil {
		return err
	}
	options.CloudPlanes = []*ucp.CloudPlane{}
	if len(providers) == 0 {
		return nil
	}
	secretClient, err := options.SecretProvider.GetClient(ctx)
	if err != nil {
		return err
	}

	planes := make([]*ucp.CloudPlane, len(providers))
	keys := fingerprintKeyLoader(ctx, options)
	var wg sync.WaitGroup
	for i, provider := range providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			plane, err := connect(ctx, provider, secretClient, keys)
			if err != nil {
				logger.Error(err, "UCP serves no plane for the cloud provider", "cloud", provider.Name, "endpoint", provider.Endpoint)
				return
			}
			logger.Info("Connected to the cloud provider", "cloud", provider.Name, "endpoint", provider.Endpoint)
			planes[i] = plane
		}()
	}
	wg.Wait()

	for _, plane := range planes {
		if plane != nil {
			options.CloudPlanes = append(options.CloudPlanes, plane)
		}
	}
	return nil
}

// connect asks the plugin at provider.Endpoint what it serves, retrying until ConnectTimeout.
func connect(ctx context.Context, provider ucp.CloudProviderConfig, secretClient secret.Client, fingerprintKey func() (*cloudresource.FingerprintKey, error)) (*ucp.CloudPlane, error) {
	client, err := protocol.Dial(provider.Endpoint)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(ConnectTimeout)
	for {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		plugin, err := adapter.Connect(callCtx, client)
		cancel()
		if err == nil {
			return Plane(plugin, provider.Name, secretClient, fingerprintKey)
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, fmt.Errorf("the cloud provider didn't answer: %w", err)
		}
		time.Sleep(2 * time.Second)
	}
}

// Plane returns the plane of a connected plugin, whose calls send the plane's default credential.
func Plane(plugin *adapter.Plugin, name string, secretClient secret.Client, fingerprintKey func() (*cloudresource.FingerprintKey, error)) (*ucp.CloudPlane, error) {
	if name != "" && !strings.EqualFold(name, plugin.Describe.Plane.Type) {
		return nil, fmt.Errorf("the cloud provider configured as %s serves the plane type %s", name, plugin.Describe.Plane.Type)
	}
	plane, err := plugin.Plane(credentialLoader(plugin.Describe.Plane.Type, secretClient), fingerprintKey)
	if err != nil {
		return nil, err
	}
	return &ucp.CloudPlane{Plane: plane, CredentialKinds: plugin.Describe.Plane.CredentialKinds, ConsoleURL: plugin.Describe.Plane.ConsoleURL}, nil
}

// CredentialID returns the ID of a plane's credential.
func CredentialID(planeType, planeName, name string) resources.ID {
	return resources.MustParse(fmt.Sprintf("/planes/%s/%s/providers/System.Cloud/credentials/%s", planeType, planeName, name))
}

// credentialLoader returns a function that reads the default credential of a call's plane from the secret store,
// caching it for a short time. A plane with no credential sends none, and the plugin uses its ambient identity.
func credentialLoader(planeType string, secretClient secret.Client) adapter.Credentials {
	type cached struct {
		credential *protocol.Credential
		read       time.Time
	}
	var mu sync.Mutex
	cache := map[string]cached{}
	return func(ctx context.Context, scope cloudresource.Scope) (*protocol.Credential, error) {
		id := CredentialID(planeType, scope.PlaneName, DefaultCredentialName)
		mu.Lock()
		c, ok := cache[id.String()]
		mu.Unlock()
		if ok && time.Since(c.read) < 30*time.Second {
			return c.credential, nil
		}
		credential, err := secret.GetSecret[protocol.Credential](ctx, secretClient, credentials.GetSecretName(id))
		var result *protocol.Credential
		switch {
		case errors.Is(err, &secret.ErrNotFound{}):
		case err != nil:
			return nil, fmt.Errorf("failed to read the credential of %s: %w", scope.PlaneName, err)
		default:
			result = &credential
		}
		mu.Lock()
		cache[id.String()] = cached{credential: result, read: time.Now()}
		mu.Unlock()
		return result, nil
	}
}

// fingerprintKeyLoader returns a function that loads the HMAC key for fingerprints of write-only values once. Every
// cloud plane reads the key the AWS plane reads; each plane's fingerprints use their own domain.
func fingerprintKeyLoader(ctx context.Context, options *ucp.Options) func() (*cloudresource.FingerprintKey, error) {
	var once sync.Once
	var key *cloudresource.FingerprintKey
	var keyErr error
	return func() (*cloudresource.FingerprintKey, error) {
		once.Do(func() {
			path := options.Config.AWS.FingerprintKeyFile
			if path == "" {
				path = ucp_aws.DefaultFingerprintKeyFile
			}
			key, keyErr = cloudresource.LoadFingerprintKey(path)
			if keyErr != nil {
				ucplog.FromContextOrDiscard(ctx).Error(keyErr, "The fingerprint key is not available; cloud resource PUTs that set a write-only value will fail")
			}
		})
		return key, keyErr
	}
}
